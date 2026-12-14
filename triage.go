package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"
)

// Triage tools answer from the local index only: no Gmail quota, and the
// server only counts. The LLM decides what to do with a cluster and goes
// through bulk_modify, whose preview shows the real matching set.

type syncIn struct {
	MaxMessages int `json:"max_messages,omitempty" jsonschema:"backfill messages to fetch in this call, default 500 (about 2 minutes); the incremental sync has no limit"`
}

// clusterScope selects indexed messages; clusters and modify_cluster share
// it so a cluster is the same set in both.
type clusterScope struct {
	By            string `json:"by" jsonschema:"sender, domain, list or subject (subject template: numbers and ids normalised)"`
	Label         string `json:"label,omitempty" jsonschema:"only messages with this label, e.g. INBOX"`
	UnreadOnly    bool   `json:"unread_only,omitempty"`
	Domain        string `json:"domain,omitempty" jsonschema:"only messages from this sender domain"`
	OlderThanDays int    `json:"older_than_days,omitempty"`
	NewerThanDays int    `json:"newer_than_days,omitempty"`
}

type clustersIn struct {
	clusterScope
	MinCount int `json:"min_count,omitempty" jsonschema:"smallest cluster to return, default 2"`
	Limit    int `json:"limit,omitempty" jsonschema:"clusters to return, default 50, max 500"`
}

type cluster struct {
	Key            string   `json:"key"`
	Count          int      `json:"count"`
	Unread         int      `json:"unread"`
	Oldest         string   `json:"oldest"`
	Newest         string   `json:"newest"`
	SampleIDs      []string `json:"sample_ids"`
	SampleSubjects []string `json:"sample_subjects"`
	Query          string   `json:"query,omitempty" jsonschema:"Gmail search approximating the cluster, for bulk_modify; its preview shows the real count"`
}

type coverage struct {
	Indexed      int    `json:"indexed_messages"`
	Oldest       string `json:"oldest,omitempty"`
	Newest       string `json:"newest,omitempty"`
	WindowMonths string `json:"window_months,omitempty"`
	BackfillDone bool   `json:"backfill_done"`
	LastSync     string `json:"last_sync,omitempty"`
	Note         string `json:"note,omitempty"`
}

type clustersOut struct {
	InScope  int       `json:"messages_in_scope"`
	Clusters []cluster `json:"clusters"`
	Coverage coverage  `json:"index"`
}

type categoryStat struct {
	Category string `json:"category"`
	InInbox  int    `json:"in_inbox"`
	Unread   int    `json:"unread_in_inbox"`
}

type senderStat struct {
	Sender  string `json:"sender"`
	Count   int    `json:"count"`
	InInbox int    `json:"in_inbox"`
	Unread  int    `json:"unread"`
	Newest  string `json:"newest"`
}

type statsOut struct {
	Coverage          coverage       `json:"index"`
	Inbox             int            `json:"inbox"`
	InboxUnread       int            `json:"inbox_unread"`
	OldestUnreadInbox string         `json:"oldest_unread_in_inbox,omitempty"`
	Unread            int            `json:"unread"`
	Categories        []categoryStat `json:"inbox_categories"`
	TopSenders        []senderStat   `json:"top_senders"`
}

func registerTriageTools(s *mcp.Server, mb *mailbox) {
	f := false
	mcp.AddTool(s, &mcp.Tool{
		Name: "sync_index",
		Description: "Update the local metadata index (no bodies). While the first sync is incomplete, fetches up to max_messages more " +
			"(the full first sync is faster from a terminal: l0-mail sync); then replays Gmail history since the last sync.",
		Annotations: &mcp.ToolAnnotations{Title: "Sync index", IdempotentHint: true, DestructiveHint: &f, OpenWorldHint: &f},
	}, mb.syncIndex)
	mcp.AddTool(s, &mcp.Tool{
		Name: "clusters",
		Description: "Group indexed messages by sender, domain, mailing list or subject template, with counts, unread, dates and samples. " +
			"Answers from the local index only (see index coverage in the result); run sync_index first for fresh numbers.",
		Annotations: readOnly("Clusters"),
	}, mb.clusters)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "inbox_stats",
		Description: "Inbox totals, unread, oldest unread, inbox categories and the top 20 senders, from the local index.",
		Annotations: readOnly("Inbox stats"),
	}, mb.inboxStats)
}

func (mb *mailbox) index() (*index, error) {
	mb.ixMu.Lock()
	defer mb.ixMu.Unlock()
	if mb.ix == nil {
		ix, err := openIndex(mb.profileName)
		if err != nil {
			return nil, err
		}
		mb.ix = ix
	}
	// On every use: another process can have built the index again.
	if err := mb.ix.checkRules(mb.profile, mb.profileName); err != nil {
		return nil, err
	}
	return mb.ix, nil
}

// readIndex is the index for the tools that show it. Under a restricted
// profile the latest changes are replayed first, because a label applied in
// Gmail since the last sync can have withheld a message that is still stored.
func (mb *mailbox) readIndex(ctx context.Context) (*index, error) {
	ix, err := mb.index()
	if err != nil || mb.profile == nil {
		return ix, err
	}
	if done, err := ix.get("backfill_done"); err != nil {
		return nil, err
	} else if done != "1" {
		return nil, fmt.Errorf("under a restricted profile the first sync must be complete: run `l0-mail sync --profile %s`", mb.profileName)
	}
	if _, err := runSync(ctx, mb, ix, defaultWindowMonths, 0, 0, nil); err != nil {
		return nil, fmt.Errorf("index sync before reading it: %w", err)
	}
	return ix, nil
}

var errSyncRunning = errors.New("another sync of this index is running (l0-mail sync in a terminal?): try again when it ends")

// lock takes the exclusive lock of this index file, or errSyncRunning.
func (ix *index) lock() (unlock func(), err error) {
	lf, err := os.OpenFile(ix.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lf.Close()
		return nil, errSyncRunning
	}
	return func() {
		syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		lf.Close()
	}, nil
}

// runSync holds an exclusive lock on the index so a terminal sync and a
// tool call never walk Gmail at the same time.
func runSync(ctx context.Context, mb *mailbox, ix *index, months, max int, perSecond float64, progress func(syncReport)) (syncReport, error) {
	unlock, err := ix.lock()
	if err != nil {
		return syncReport{}, err
	}
	defer unlock()
	// Under the lock: this process may be older than the rules in the file.
	if err := ix.checkRules(mb.profile, mb.profileName); err != nil {
		return syncReport{}, err
	}
	s := newSyncer(mb, ix)
	if perSecond > 0 {
		s.limiter.SetLimit(rate.Limit(perSecond))
	}
	s.progress = progress
	rep, err := s.sync(ctx, months, max)
	if err == nil {
		auditf("sync_index profile=%s mode=%s fetched=%d stored=%d removed=%d labels=%d", profileKey(mb.profileName), rep.Mode, rep.Fetched, rep.Stored, rep.Removed, rep.LabelChanges)
	}
	return rep, err
}

func (mb *mailbox) syncIndex(ctx context.Context, _ *mcp.CallToolRequest, in syncIn) (*mcp.CallToolResult, syncReport, error) {
	ix, err := mb.index()
	if err != nil {
		return nil, syncReport{}, err
	}
	max := in.MaxMessages
	if max <= 0 {
		max = 500
	}
	rep, err := runSync(ctx, mb, ix, defaultWindowMonths, max, 0, nil)
	if errors.Is(err, errSyncRunning) {
		if c, cerr := ix.coverage(); cerr == nil {
			err = fmt.Errorf("%w. Index so far: %d messages, %s to %s", err, c.Indexed, c.Oldest, c.Newest)
		}
	}
	return nil, rep, err
}

func (ix *index) coverage() (coverage, error) {
	var c coverage
	var lo, hi sql.NullInt64
	if err := ix.db.QueryRow(`SELECT COUNT(*), MIN(date_ms), MAX(date_ms) FROM messages`).Scan(&c.Indexed, &lo, &hi); err != nil {
		return c, err
	}
	if lo.Valid {
		c.Oldest, c.Newest = msDate(lo.Int64), msDate(hi.Int64)
	}
	done, err := ix.get("backfill_done")
	if err != nil {
		return c, err
	}
	c.BackfillDone = done == "1"
	if c.WindowMonths, err = ix.get("window_months"); err != nil {
		return c, err
	}
	if c.LastSync, err = ix.get("last_sync"); err != nil {
		return c, err
	}
	switch {
	case c.Indexed == 0:
		c.Note = "the index is empty: run `l0-mail sync` in a terminal (or sync_index) first"
	case !c.BackfillDone:
		c.Note = "first sync incomplete: numbers cover only " + c.Oldest + " to " + c.Newest + ", not the whole window"
	}
	return c, nil
}

// labelID resolves a label name (or id) from the index's label table.
func (ix *index) labelID(name string) (string, error) {
	var id string
	err := ix.db.QueryRow(`SELECT id FROM labels WHERE id = ? OR lower(name) = lower(?) LIMIT 1`, name, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("label %q is not in the index (run sync_index, or check list_labels)", name)
	}
	return id, err
}

const unreadExpr = `EXISTS(SELECT 1 FROM message_labels u WHERE u.message_id = m.id AND u.label_id = 'UNREAD')`

func hasLabel(id string) (string, []any) {
	return `EXISTS(SELECT 1 FROM message_labels l WHERE l.message_id = m.id AND l.label_id = ?)`, []any{id}
}

// scopeSQL turns a scope into the grouping column, a WHERE condition over
// messages m with its arguments, and the matching Gmail search terms.
func (ix *index) scopeSQL(in clusterScope) (col, cond string, args []any, q []string, err error) {
	keys := map[string]string{"sender": "from_addr", "domain": "from_domain", "list": "list_id", "subject": "subject_tpl"}
	col, ok := keys[in.By]
	if !ok {
		return "", "", nil, nil, errors.New("by must be one of sender, domain, list, subject")
	}
	where := []string{col + " != ''"}
	if in.Label != "" {
		id, err := ix.labelID(in.Label)
		if err != nil {
			return "", "", nil, nil, err
		}
		w, a := hasLabel(id)
		where, args = append(where, w), append(args, a...)
		if id == "INBOX" {
			q = append(q, "in:inbox")
		} else {
			q = append(q, `label:"`+strings.ReplaceAll(in.Label, `"`, "")+`"`)
		}
	}
	if in.UnreadOnly {
		where = append(where, unreadExpr)
		q = append(q, "is:unread")
	}
	if in.Domain != "" {
		where, args = append(where, "from_domain = ?"), append(args, strings.ToLower(in.Domain))
	}
	if in.OlderThanDays > 0 {
		where, args = append(where, "date_ms < ?"), append(args, time.Now().AddDate(0, 0, -in.OlderThanDays).UnixMilli())
		q = append(q, fmt.Sprintf("older_than:%dd", in.OlderThanDays))
	}
	if in.NewerThanDays > 0 {
		where, args = append(where, "date_ms >= ?"), append(args, time.Now().AddDate(0, 0, -in.NewerThanDays).UnixMilli())
		q = append(q, fmt.Sprintf("newer_than:%dd", in.NewerThanDays))
	}
	return col, strings.Join(where, " AND "), args, q, nil
}

func (mb *mailbox) clusters(ctx context.Context, _ *mcp.CallToolRequest, in clustersIn) (*mcp.CallToolResult, clustersOut, error) {
	ix, err := mb.readIndex(ctx)
	if err != nil {
		return nil, clustersOut{}, err
	}
	col, cond, args, q, err := ix.scopeSQL(in.clusterScope)
	if err != nil {
		return nil, clustersOut{}, err
	}
	minCount, limit := in.MinCount, in.Limit
	if minCount <= 0 {
		minCount = 2
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	out := clustersOut{Clusters: []cluster{}}
	if out.Coverage, err = ix.coverage(); err != nil {
		return nil, clustersOut{}, err
	}
	if err := ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages m WHERE `+cond, args...).Scan(&out.InScope); err != nil {
		return nil, clustersOut{}, err
	}
	rows, err := ix.db.QueryContext(ctx, `SELECT `+col+`, COUNT(*), SUM(`+unreadExpr+`), MIN(date_ms), MAX(date_ms)
		FROM messages m WHERE `+cond+` GROUP BY `+col+` HAVING COUNT(*) >= ? ORDER BY COUNT(*) DESC, `+col+` LIMIT ?`,
		append(append([]any{}, args...), minCount, limit)...)
	if err != nil {
		return nil, clustersOut{}, err
	}
	for rows.Next() {
		var c cluster
		var lo, hi int64
		if err := rows.Scan(&c.Key, &c.Count, &c.Unread, &lo, &hi); err != nil {
			rows.Close()
			return nil, clustersOut{}, err
		}
		c.Oldest, c.Newest = msDate(lo), msDate(hi)
		out.Clusters = append(out.Clusters, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, clustersOut{}, err
	}
	for i := range out.Clusters {
		c := &out.Clusters[i]
		c.SampleIDs, c.SampleSubjects = []string{}, []string{}
		srows, err := ix.db.QueryContext(ctx, sampleSQL(col, cond), append(append([]any{}, args...), c.Key)...)
		if err != nil {
			return nil, clustersOut{}, err
		}
		for srows.Next() {
			var id, subj string
			if err := srows.Scan(&id, &subj); err != nil {
				srows.Close()
				return nil, clustersOut{}, err
			}
			c.SampleIDs, c.SampleSubjects = append(c.SampleIDs, id), append(c.SampleSubjects, subj)
		}
		srows.Close()
		c.Query = clusterQuery(in.By, c.Key, q)
	}
	return nil, out, nil
}

// sampleSQL selects the newest 3 messages of one cluster. It runs once per
// cluster, so the grouping column needs an index (messages_subject_tpl for
// by=subject).
func sampleSQL(col, cond string) string {
	return `SELECT id, subject FROM messages m WHERE ` + cond + ` AND ` + col + ` = ? ORDER BY date_ms DESC LIMIT 3`
}

// clusterQuery approximates a cluster as a Gmail search. Gmail's from:
// matches substrings, so from:github.com also matches subdomains: the
// bulk_modify preview is where the real count comes from.
func clusterQuery(by, key string, scope []string) string {
	var head string
	switch by {
	case "sender", "domain":
		head = "from:" + key
	case "list":
		head = "list:" + key
	default:
		return ""
	}
	return strings.Join(append([]string{head}, scope...), " ")
}

func (mb *mailbox) inboxStats(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, statsOut, error) {
	ix, err := mb.readIndex(ctx)
	if err != nil {
		return nil, statsOut{}, err
	}
	var out statsOut
	if out.Coverage, err = ix.coverage(); err != nil {
		return nil, statsOut{}, err
	}
	inbox, _ := hasLabel("INBOX")
	var oldest sql.NullInt64
	if err := ix.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(`+unreadExpr+`), 0), MIN(CASE WHEN `+unreadExpr+` THEN date_ms END) FROM messages m WHERE `+inbox, "INBOX").
		Scan(&out.Inbox, &out.InboxUnread, &oldest); err != nil {
		return nil, statsOut{}, err
	}
	if oldest.Valid {
		out.OldestUnreadInbox = msDate(oldest.Int64)
	}
	if err := ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages m WHERE `+unreadExpr).Scan(&out.Unread); err != nil {
		return nil, statsOut{}, err
	}
	cat, _ := hasLabel("")
	for _, c := range []string{"CATEGORY_PERSONAL", "CATEGORY_UPDATES", "CATEGORY_PROMOTIONS", "CATEGORY_SOCIAL", "CATEGORY_FORUMS"} {
		s := categoryStat{Category: strings.ToLower(strings.TrimPrefix(c, "CATEGORY_"))}
		if err := ix.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(`+unreadExpr+`), 0) FROM messages m WHERE `+inbox+` AND `+cat, "INBOX", c).
			Scan(&s.InInbox, &s.Unread); err != nil {
			return nil, statsOut{}, err
		}
		out.Categories = append(out.Categories, s)
	}
	rows, err := ix.db.QueryContext(ctx, `SELECT from_addr, COUNT(*), COALESCE(SUM(`+inbox+`), 0), COALESCE(SUM(`+unreadExpr+`), 0), MAX(date_ms)
		FROM messages m WHERE from_addr != '' GROUP BY from_addr ORDER BY COUNT(*) DESC, from_addr LIMIT 20`, "INBOX")
	if err != nil {
		return nil, statsOut{}, err
	}
	defer rows.Close()
	out.TopSenders = []senderStat{}
	for rows.Next() {
		var s senderStat
		var hi int64
		if err := rows.Scan(&s.Sender, &s.Count, &s.InInbox, &s.Unread, &hi); err != nil {
			return nil, statsOut{}, err
		}
		s.Newest = msDate(hi)
		out.TopSenders = append(out.TopSenders, s)
	}
	return nil, out, rows.Err()
}
