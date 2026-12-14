package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"
	_ "modernc.org/sqlite"
)

// The index is a local SQLite copy of message metadata (no bodies, no
// snippets) so triage questions over tens of thousands of messages are
// answered without spending Gmail quota. One file per profile: a restricted
// profile never reads rows a full sync wrote, and withheld messages are not
// stored in its file at all.
//
// The first sync walks messages.list newest first over a window (default
// 24 months) and is resumable: the page token is saved after every page.
// The history id is taken before the walk starts, so the incremental sync
// that follows also replays every change made during the walk.

const (
	defaultWindowMonths = 24
	listPageSize        = 500
	fetchWorkers        = 4
	// Measured on one personal OAuth project (2026-11-12): 4 metadata
	// reads per second run with no rate-limit retries, 5 per second get a
	// few, 8 and 18 per second hit "Units per minute per user" constantly
	// and end up slower because of the backoff. 4 also leaves room for the
	// other tools, which spend the same per-user quota.
	fetchPerSecond = 4
)

var indexHeaders = append(append([]string{}, metaHeaders...), "List-Id", "List-Unsubscribe")

func indexDir() string {
	if d := os.Getenv("L0_MAIL_INDEX_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "l0-mail")
}

func indexPath(profileName string) string {
	if profileName == "" {
		profileName = "full"
	}
	return filepath.Join(indexDir(), "index-"+profileName+".db")
}

const schema = `
CREATE TABLE IF NOT EXISTS messages (
	id           TEXT PRIMARY KEY,
	thread_id    TEXT NOT NULL,
	date_ms      INTEGER NOT NULL,
	from_addr    TEXT NOT NULL,
	from_name    TEXT NOT NULL,
	from_domain  TEXT NOT NULL,
	to_addrs     TEXT NOT NULL,
	subject      TEXT NOT NULL,
	subject_tpl  TEXT NOT NULL,
	list_id      TEXT NOT NULL,
	unsubscribe  INTEGER NOT NULL,
	mime_type    TEXT NOT NULL,
	size         INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_date ON messages(date_ms);
CREATE INDEX IF NOT EXISTS messages_from ON messages(from_addr);
CREATE INDEX IF NOT EXISTS messages_domain ON messages(from_domain);
CREATE INDEX IF NOT EXISTS messages_list ON messages(list_id);
CREATE INDEX IF NOT EXISTS messages_subject_tpl ON messages(subject_tpl);
CREATE TABLE IF NOT EXISTS message_labels (
	message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
	label_id   TEXT NOT NULL,
	PRIMARY KEY (message_id, label_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS message_labels_label ON message_labels(label_id, message_id);
CREATE TABLE IF NOT EXISTS labels (id TEXT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS state (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

type index struct {
	db   *sql.DB
	path string
}

func openIndex(profileName string) (*index, error) {
	p := indexPath(profileName)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	// Create the file with 0600 before SQLite does, so it never exists
	// with a wider mode.
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	if err := os.Chmod(p, 0o600); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+p+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=secure_delete(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &index{db: db, path: p}, nil
}

func (ix *index) Close() error { return ix.db.Close() }

func (ix *index) get(key string) (string, error) {
	var v string
	err := ix.db.QueryRow(`SELECT value FROM state WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (ix *index) set(key, value string) error {
	_, err := ix.db.Exec(`INSERT INTO state(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// indexRow is one message as stored.
type indexRow struct {
	id, threadID                            string
	dateMs                                  int64
	fromAddr, fromName, fromDomain, toAddrs string
	subject, subjectTpl, listID, mimeType   string
	unsubscribe                             bool
	size                                    int64
	labels                                  []string
}

func rowFromMessage(m *gmail.Message) indexRow {
	r := indexRow{id: m.Id, threadID: m.ThreadId, dateMs: m.InternalDate, size: m.SizeEstimate, labels: m.LabelIds}
	if a, err := mail.ParseAddress(header(m, "From")); err == nil {
		r.fromAddr, r.fromName = strings.ToLower(a.Address), a.Name
	} else {
		r.fromAddr = strings.ToLower(strings.TrimSpace(header(m, "From")))
	}
	if at := strings.LastIndex(r.fromAddr, "@"); at >= 0 {
		r.fromDomain = strings.TrimSuffix(r.fromAddr[at+1:], ">")
	}
	r.toAddrs = strings.Join(addressesIn(header(m, "To")), ",")
	r.subject = header(m, "Subject")
	r.subjectTpl = subjectTemplate(r.subject)
	r.listID = listID(header(m, "List-Id"))
	r.unsubscribe = header(m, "List-Unsubscribe") != ""
	if m.Payload != nil {
		r.mimeType = strings.ToLower(m.Payload.MimeType)
	}
	return r
}

var (
	reReplyPrefix = regexp.MustCompile(`(?i)^\s*((re|r|fw|fwd|i|aw|wg|sv|rif)\s*(\[\d+\])?\s*:\s*)+`)
	reToken       = regexp.MustCompile(`[A-Za-z0-9_\-./:]*[0-9][A-Za-z0-9_\-./:]*`)
	reNumeric     = regexp.MustCompile(`^[0-9/.:\-]+$`)
	reHex         = regexp.MustCompile(`^[0-9a-fA-F]{7,}$`)
	reSpaces      = regexp.MustCompile(`\s+`)
)

// subjectTemplate groups subjects that differ only by numbers and ids:
// "Invoice 2026-11 #12345" and "Invoice 2026-10 #12001" share "invoice # ##".
// A token with a digit is an id when it is numeric (dates, amounts), hex of
// 7+ characters (commit and message ids) or at least half digits; names
// like "l0-mail" or "2FA" stay. Reply and forward prefixes are dropped.
func subjectTemplate(s string) string {
	s = reReplyPrefix.ReplaceAllString(s, "")
	s = reToken.ReplaceAllStringFunc(s, func(tok string) string {
		digits := 0
		for _, r := range tok {
			if r >= '0' && r <= '9' {
				digits++
			}
		}
		if reNumeric.MatchString(tok) || reHex.MatchString(tok) || 2*digits >= len(tok) {
			return "#"
		}
		return tok
	})
	s = reSpaces.ReplaceAllString(strings.ToLower(s), " ")
	return strings.TrimSpace(s)
}

// listID extracts the id from "Name <id.example.com>" or a bare id.
func listID(v string) string {
	v = strings.TrimSpace(v)
	if i, j := strings.LastIndex(v, "<"), strings.LastIndex(v, ">"); i >= 0 && j > i {
		v = v[i+1 : j]
	}
	return strings.ToLower(v)
}

func (ix *index) upsert(tx *sql.Tx, r indexRow) error {
	unsub := 0
	if r.unsubscribe {
		unsub = 1
	}
	if _, err := tx.Exec(`INSERT INTO messages(id, thread_id, date_ms, from_addr, from_name, from_domain, to_addrs, subject, subject_tpl, list_id, unsubscribe, mime_type, size)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET thread_id=excluded.thread_id, date_ms=excluded.date_ms, from_addr=excluded.from_addr, from_name=excluded.from_name,
		from_domain=excluded.from_domain, to_addrs=excluded.to_addrs, subject=excluded.subject, subject_tpl=excluded.subject_tpl, list_id=excluded.list_id,
		unsubscribe=excluded.unsubscribe, mime_type=excluded.mime_type, size=excluded.size`,
		r.id, r.threadID, r.dateMs, r.fromAddr, r.fromName, r.fromDomain, r.toAddrs, r.subject, r.subjectTpl, r.listID, unsub, r.mimeType, r.size); err != nil {
		return err
	}
	return setLabels(tx, r.id, r.labels)
}

func setLabels(tx *sql.Tx, id string, labels []string) error {
	if _, err := tx.Exec(`DELETE FROM message_labels WHERE message_id = ?`, id); err != nil {
		return err
	}
	for _, l := range labels {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO message_labels(message_id, label_id) VALUES(?, ?)`, id, l); err != nil {
			return err
		}
	}
	return nil
}

// syncReport is what one sync call did.
type syncReport struct {
	Mode           string  `json:"mode"`
	Fetched        int     `json:"fetched"`
	Stored         int     `json:"stored"`
	Removed        int     `json:"removed"`
	LabelChanges   int     `json:"label_changes"`
	WithheldSkip   int     `json:"withheld_not_indexed"`
	BackfillDone   bool    `json:"backfill_done"`
	Indexed        int     `json:"indexed_messages"`
	Oldest         string  `json:"oldest,omitempty"`
	Newest         string  `json:"newest,omitempty"`
	ElapsedSeconds float64 `json:"elapsed_seconds"`
	Note           string  `json:"note,omitempty"`
}

// syncer fills an index from Gmail under the mailbox's profile.
type syncer struct {
	mb      *mailbox
	ix      *index
	limiter *rate.Limiter
	// progress, if set, is called after every stored page.
	progress func(syncReport)
}

func newSyncer(mb *mailbox, ix *index) *syncer {
	return &syncer{mb: mb, ix: ix, limiter: rate.NewLimiter(rate.Limit(fetchPerSecond), fetchWorkers)}
}

func (s *syncer) refreshLabels(ctx context.Context) (map[string]string, error) {
	names, err := s.mb.labelNames(ctx, true)
	if err != nil {
		return nil, err
	}
	tx, err := s.ix.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM labels`); err != nil {
		return nil, err
	}
	for id, n := range names {
		if s.mb.profile != nil && labelDenied(s.mb.profile, n) {
			// The label may have been renamed since its messages were stored.
			if _, err := tx.Exec(`DELETE FROM messages WHERE id IN (SELECT message_id FROM message_labels WHERE label_id = ?)`, id); err != nil {
				return nil, err
			}
			continue
		}
		if _, err := tx.Exec(`INSERT INTO labels(id, name) VALUES(?, ?)`, id, n); err != nil {
			return nil, err
		}
	}
	return names, tx.Commit()
}

// sync runs the backfill until it is done or max messages were fetched,
// then the incremental sync. max <= 0 means no limit.
func (s *syncer) sync(ctx context.Context, months, max int) (syncReport, error) {
	start := time.Now()
	rep := syncReport{Mode: "backfill"}
	names, err := s.refreshLabels(ctx)
	if err != nil {
		return rep, err
	}
	done, err := s.ix.get("backfill_done")
	if err != nil {
		return rep, err
	}
	if done == "1" {
		rep.Mode, rep.BackfillDone = "incremental", true
	} else if err := s.backfill(ctx, months, max, names, &rep); err != nil {
		return rep, err
	} else if rep.BackfillDone {
		rep.Mode = "backfill+incremental"
	}
	if rep.BackfillDone {
		if err := s.incremental(ctx, names, &rep); err != nil {
			return rep, err
		}
	}
	rep.ElapsedSeconds = time.Since(start).Round(100 * time.Millisecond).Seconds()
	return rep, s.fillCoverage(&rep)
}

func (s *syncer) fillCoverage(rep *syncReport) error {
	var n int
	var lo, hi sql.NullInt64
	if err := s.ix.db.QueryRow(`SELECT COUNT(*), MIN(date_ms), MAX(date_ms) FROM messages`).Scan(&n, &lo, &hi); err != nil {
		return err
	}
	rep.Indexed = n
	if lo.Valid {
		rep.Oldest, rep.Newest = msDate(lo.Int64), msDate(hi.Int64)
	}
	return nil
}

func msDate(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02") }

func (s *syncer) backfill(ctx context.Context, months, max int, names map[string]string, rep *syncReport) error {
	q, err := s.ix.get("backfill_query")
	if err != nil {
		return err
	}
	if q == "" {
		if months <= 0 {
			months = defaultWindowMonths
		}
		// History id first: the incremental sync after the walk replays
		// whatever changes while the walk runs.
		p, err := s.mb.svc.Users.GetProfile("me").Context(ctx).Do()
		if err != nil {
			return err
		}
		if q, err = s.mb.narrow(ctx, "after:"+time.Now().AddDate(0, -months, 0).Format("2006/01/02")); err != nil {
			return err
		}
		for k, v := range map[string]string{"history_id": strconv.FormatUint(p.HistoryId, 10), "backfill_query": q, "window_months": strconv.Itoa(months)} {
			if err := s.ix.set(k, v); err != nil {
				return err
			}
		}
	}
	token, err := s.ix.get("backfill_page")
	if err != nil {
		return err
	}
	for {
		call := s.mb.svc.Users.Messages.List("me").Q(q).MaxResults(listPageSize).Context(ctx)
		if token != "" {
			call = call.PageToken(token)
		}
		res, err := call.Do()
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(res.Messages))
		for _, m := range res.Messages {
			ids = append(ids, m.Id)
		}
		// A resumed page is fetched again; skip what is already stored.
		todo, err := s.ix.missing(ids)
		if err != nil {
			return err
		}
		if err := s.fetchAndStore(ctx, todo, names, rep); err != nil {
			return err
		}
		token = res.NextPageToken
		if err := s.ix.set("backfill_page", token); err != nil {
			return err
		}
		if s.progress != nil {
			r := *rep
			s.fillCoverage(&r)
			s.progress(r)
		}
		if token == "" {
			rep.BackfillDone = true
			return s.ix.set("backfill_done", "1")
		}
		if max > 0 && rep.Fetched >= max {
			rep.Note = "backfill paused after the requested number of messages: call again to continue"
			return nil
		}
	}
}

func (ix *index) missing(ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		var one int
		err := ix.db.QueryRow(`SELECT 1 FROM messages WHERE id = ?`, id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			out = append(out, id)
		} else if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// fetchAndStore reads the messages with bounded concurrency and stores their
// metadata in one transaction. A restricted profile reads them in full, and
// each body is judged and dropped at once: memory stays at one page of
// metadata.
func (s *syncer) fetchAndStore(ctx context.Context, ids []string, names map[string]string, rep *syncReport) error {
	msgs := make([]*gmail.Message, len(ids))
	errs := make([]error, len(ids))
	hidden := make([]bool, len(ids))
	sem := make(chan struct{}, fetchWorkers)
	var wg sync.WaitGroup
	for i, id := range ids {
		if err := s.limiter.Wait(ctx); err != nil {
			return err
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, id string) {
			defer wg.Done()
			defer func() { <-sem }()
			m, err := s.mb.fetch(ctx, id, indexHeaders)
			var gerr *googleapi.Error
			if errors.As(err, &gerr) && gerr.Code == 404 {
				return // deleted since it was listed
			}
			if err != nil {
				errs[i] = err
				return
			}
			hidden[i] = withheld(s.mb.profile, m, names)
			if m.Payload != nil {
				m.Payload.Body, m.Payload.Parts = nil, nil
			}
			m.Snippet = ""
			msgs[i] = m
		}(i, id)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	tx, err := s.ix.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, m := range msgs {
		if m == nil {
			continue
		}
		rep.Fetched++
		if slices.Contains(m.LabelIds, "DRAFT") {
			continue
		}
		if hidden[i] {
			rep.WithheldSkip++
			if _, err := tx.Exec(`DELETE FROM messages WHERE id = ?`, m.Id); err != nil {
				return err
			}
			continue
		}
		if err := s.ix.upsert(tx, rowFromMessage(m)); err != nil {
			return err
		}
		rep.Stored++
	}
	return tx.Commit()
}

type labelDelta struct {
	id          string
	add, remove []string
}

var errHistoryExpired = errors.New("the saved history id is too old for Gmail: run `l0-mail sync --reset` to rebuild the index")

// incremental replays Gmail history since the saved history id: new
// messages are fetched, deleted ones removed, label changes applied.
func (s *syncer) incremental(ctx context.Context, names map[string]string, rep *syncReport) error {
	hs, err := s.ix.get("history_id")
	if err != nil {
		return err
	}
	start, err := strconv.ParseUint(hs, 10, 64)
	if err != nil {
		return fmt.Errorf("index state: history_id %q: %w", hs, err)
	}
	var added []string
	seen := map[string]bool{}
	removed := map[string]bool{}
	var deltas []labelDelta
	last := start
	token := ""
	for {
		call := s.mb.svc.Users.History.List("me").StartHistoryId(start).MaxResults(500).Context(ctx)
		if token != "" {
			call = call.PageToken(token)
		}
		res, err := call.Do()
		var gerr *googleapi.Error
		if errors.As(err, &gerr) && gerr.Code == 404 {
			return errHistoryExpired
		}
		if err != nil {
			return err
		}
		for _, h := range res.History {
			for _, a := range h.MessagesAdded {
				if a.Message != nil && !seen[a.Message.Id] {
					seen[a.Message.Id] = true
					added = append(added, a.Message.Id)
				}
			}
			for _, d := range h.MessagesDeleted {
				if d.Message != nil {
					removed[d.Message.Id] = true
				}
			}
			for _, l := range h.LabelsAdded {
				if l.Message != nil {
					deltas = append(deltas, labelDelta{id: l.Message.Id, add: l.LabelIds})
				}
			}
			for _, l := range h.LabelsRemoved {
				if l.Message != nil {
					deltas = append(deltas, labelDelta{id: l.Message.Id, remove: l.LabelIds})
				}
			}
		}
		if res.HistoryId > last {
			last = res.HistoryId
		}
		if token = res.NextPageToken; token == "" {
			break
		}
	}

	var fresh []string
	for _, id := range added {
		if !removed[id] {
			fresh = append(fresh, id)
		}
	}
	if err := s.fetchAndStore(ctx, fresh, names, rep); err != nil {
		return err
	}
	tx, err := s.ix.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for id := range removed {
		res, err := tx.Exec(`DELETE FROM messages WHERE id = ?`, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		rep.Removed += int(n)
	}
	for _, d := range deltas {
		if seen[d.id] || removed[d.id] {
			continue // fetched fresh above, labels already current
		}
		for _, l := range d.add {
			if s.mb.profile != nil && labelIDDenied(s.mb.profile, l, names) {
				// Withheld from now on: it leaves the restricted index.
				if _, err := tx.Exec(`DELETE FROM messages WHERE id = ?`, d.id); err != nil {
					return err
				}
				rep.Removed++
				break
			}
			res, err := tx.Exec(`INSERT OR IGNORE INTO message_labels(message_id, label_id) SELECT id, ? FROM messages WHERE id = ?`, l, d.id)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			rep.LabelChanges += int(n)
		}
		for _, l := range d.remove {
			res, err := tx.Exec(`DELETE FROM message_labels WHERE message_id = ? AND label_id = ?`, d.id, l)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			rep.LabelChanges += int(n)
		}
	}
	if _, err := tx.Exec(`INSERT INTO state(key, value) VALUES('history_id', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, strconv.FormatUint(last, 10)); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO state(key, value) VALUES('last_sync', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	return tx.Commit()
}

// reset empties the index so the next sync starts a new backfill. The file
// is rewritten too: deleted rows must not stay readable in its free pages.
// The rules of the profile are recorded under the same lock, so a server that
// still runs with the old ones cannot fill it in between.
func (ix *index) reset(p *Profile) error {
	unlock, err := ix.lock()
	if err != nil {
		return err
	}
	defer unlock()
	_, err = ix.db.Exec(`DELETE FROM message_labels; DELETE FROM messages; DELETE FROM labels; DELETE FROM state; VACUUM; PRAGMA wal_checkpoint(TRUNCATE);`)
	if err != nil || p == nil {
		return err
	}
	return ix.set("profile_rules", p.rules())
}

// checkRules ties a restricted index to the deny rules that filled it. After
// a change of the rules it can hold mail that is now withheld, so it is
// refused until it is built again.
func (ix *index) checkRules(p *Profile, profileName string) error {
	if p == nil {
		return nil
	}
	have, err := ix.get("profile_rules")
	if err != nil {
		return err
	}
	if have == p.rules() {
		return nil
	}
	started, err := ix.get("history_id")
	if err != nil {
		return err
	}
	if have != "" || started != "" {
		return fmt.Errorf("the index of profile %q was built with other deny rules than this process has: run `l0-mail sync --profile %s --reset`, and restart the MCP clients if config.json changed while they ran", profileName, profileName)
	}
	return ix.set("profile_rules", p.rules())
}
