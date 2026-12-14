package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

// fakeIndexGmail serves profile, labels, a paged messages.list (two ids per
// page, newest first), metadata gets and history. It sits behind the guard.
type fakeIndexGmail struct {
	mu        sync.Mutex
	msgs      map[string]*gmail.Message
	history   []*gmail.History
	historyID uint64
	expired   bool
	gets      map[string]int
	queries   []string
	batches   []gmail.BatchModifyMessagesRequest
}

func (f *fakeIndexGmail) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me")
	reply := func(v any) (*http.Response, error) {
		b, _ := json.Marshal(v)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	}
	notFound := &http.Response{StatusCode: 404, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":404,"message":"not found"}}`))}
	switch {
	case p == "/profile":
		return reply(&gmail.Profile{EmailAddress: "me@example.com", HistoryId: f.historyID})
	case p == "/labels":
		return reply(&gmail.ListLabelsResponse{Labels: []*gmail.Label{
			{Id: "INBOX", Name: "INBOX"}, {Id: "UNREAD", Name: "UNREAD"}, {Id: "CATEGORY_UPDATES", Name: "CATEGORY_UPDATES"},
			{Id: "Label_5", Name: "Clientco"}, {Id: "Label_7", Name: "pulizia/github"},
		}})
	case p == "/messages":
		f.queries = append(f.queries, r.URL.Query().Get("q"))
		var ids []string
		for id, m := range f.msgs {
			if !strings.Contains(r.URL.Query().Get("q"), "-from:clientco.example") || !strings.Contains(header(m, "From"), "clientco.example") {
				ids = append(ids, id)
			}
		}
		sort.Slice(ids, func(i, j int) bool { return f.msgs[ids[i]].InternalDate > f.msgs[ids[j]].InternalDate })
		start, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
		end := min(start+2, len(ids))
		res := &gmail.ListMessagesResponse{}
		for _, id := range ids[start:end] {
			res.Messages = append(res.Messages, &gmail.Message{Id: id})
		}
		if end < len(ids) {
			res.NextPageToken = strconv.Itoa(end)
		}
		return reply(res)
	case p == "/messages/batchModify":
		var req gmail.BatchModifyMessagesRequest
		json.NewDecoder(r.Body).Decode(&req)
		f.batches = append(f.batches, req)
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	case strings.HasPrefix(p, "/messages/"):
		id := strings.TrimPrefix(p, "/messages/")
		f.gets[id]++
		if m := f.msgs[id]; m != nil {
			return reply(asFormat(m, r.URL.Query().Get("format")))
		}
		return notFound, nil
	case p == "/history":
		if f.expired {
			return notFound, nil
		}
		return reply(&gmail.ListHistoryResponse{History: f.history, HistoryId: f.historyID})
	}
	return notFound, nil
}

func idxMsg(id string, daysAgo int, labels []string, from, subject string, extra ...string) *gmail.Message {
	m := hdrMsg(id, "t"+id, labels, append([]string{"From", from, "To", "me@example.com", "Subject", subject}, extra...)...)
	m.InternalDate = time.Now().AddDate(0, 0, -daysAgo).UnixMilli()
	m.SizeEstimate = 1000
	m.Snippet = subject
	return m
}

func newIndexMailbox(t *testing.T, profileName string, p *Profile) (*mailbox, *fakeIndexGmail) {
	t.Helper()
	t.Setenv("L0_MAIL_AUDIT", t.TempDir()+"/audit.log")
	t.Setenv("L0_MAIL_INDEX_DIR", t.TempDir())
	f := &fakeIndexGmail{
		historyID: 1000,
		gets:      map[string]int{},
		msgs: map[string]*gmail.Message{
			"a1": idxMsg("a1", 1, []string{"INBOX", "UNREAD", "CATEGORY_UPDATES"}, "GitHub <notifications@github.com>", "[me/l0-mail] Run failed: CI - main (a1b2c3d)",
				"List-Id", "me/l0-mail <l0-mail.me.github.com>", "List-Unsubscribe", "<mailto:x@github.com>"),
			"a2": idxMsg("a2", 2, []string{"INBOX", "UNREAD", "CATEGORY_UPDATES"}, "GitHub <notifications@github.com>", "[me/l0-mail] Run failed: CI - main (9f8e7d6)",
				"List-Id", "me/l0-mail <l0-mail.me.github.com>"),
			"a3": idxMsg("a3", 3, []string{"INBOX"}, "Hosting <billing@hosting.example>", "Invoice 000000000101"),
			"a4": idxMsg("a4", 4, []string{"INBOX", "Label_5"}, "Report <reports@vendor.example>", "Weekly numbers"),
			"a5": idxMsg("a5", 5, []string{"INBOX"}, "Carol <c@clientco.example>", "Re: schedule"),
			"a6": idxMsg("a6", 6, []string{"DRAFT"}, "me@example.com", "draft"),
		},
	}
	svc, err := gmail.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: newGuard(f)}))
	if err != nil {
		t.Fatal(err)
	}
	mb := &mailbox{svc: svc, profile: p, profileName: profileName}
	t.Cleanup(func() {
		if mb.ix != nil {
			mb.ix.Close()
		}
	})
	return mb, f
}

var clientProfile = &Profile{DenyAddresses: []string{"@clientco.example"}, DenyLabels: []string{"Clientco"}, DenyTerms: []string{"projectx"}}

func TestBackfillPagesResumesAndWithholds(t *testing.T) {
	ctx := context.Background()
	mb, f := newIndexMailbox(t, "restricted", clientProfile)
	ix, err := mb.index()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runSync(ctx, mb, ix, 24, 2, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.BackfillDone || rep.Fetched != 2 || rep.Note == "" {
		t.Fatalf("first call should pause after one page: %+v", rep)
	}
	if c, _ := ix.coverage(); !strings.Contains(c.Note, "first sync incomplete") {
		t.Errorf("partial note %q", c.Note)
	}
	// Simulate a stop after the page was stored but before its token was
	// saved: the resumed walk lists that page again and must not refetch it.
	if err := ix.set("backfill_page", ""); err != nil {
		t.Fatal(err)
	}
	rep, err = runSync(ctx, mb, ix, 24, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.BackfillDone || rep.Mode != "backfill+incremental" {
		t.Fatalf("second call %+v", rep)
	}
	// a5 never listed (search suffix), a4 listed but withheld by label, a6 is a draft.
	var ids []string
	rows, _ := ix.db.Query(`SELECT id FROM messages ORDER BY id`)
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	if strings.Join(ids, ",") != "a1,a2,a3" {
		t.Errorf("indexed %v", ids)
	}
	for id, n := range f.gets {
		if n != 1 {
			t.Errorf("%s fetched %d times", id, n)
		}
	}
	if !strings.Contains(f.queries[0], "after:") || !strings.Contains(f.queries[0], "-from:clientco.example") {
		t.Errorf("backfill query %q", f.queries[0])
	}
	if h, _ := ix.get("history_id"); h != "1000" {
		t.Errorf("history id %q", h)
	}
	st, err := os.Stat(ix.path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("index mode %v err=%v", st.Mode().Perm(), err)
	}
	if indexPath("restricted") == indexPath("full") || indexPath("") != indexPath("full") {
		t.Error("profiles must have separate index files")
	}
}

func TestIncrementalReplaysHistory(t *testing.T) {
	ctx := context.Background()
	mb, f := newIndexMailbox(t, "restricted", clientProfile)
	ix, _ := mb.index()
	if _, err := runSync(ctx, mb, ix, 24, 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	f.msgs["b1"] = idxMsg("b1", 0, []string{"INBOX", "UNREAD"}, "billing@hosting.example", "Invoice 000000000203")
	f.msgs["b2"] = idxMsg("b2", 0, []string{"INBOX"}, "x@clientco.example", "nuovo")
	f.historyID = 1200
	f.history = []*gmail.History{
		{MessagesAdded: []*gmail.HistoryMessageAdded{{Message: &gmail.Message{Id: "b1"}}, {Message: &gmail.Message{Id: "b2"}}}},
		{LabelsRemoved: []*gmail.HistoryLabelRemoved{{Message: &gmail.Message{Id: "a1"}, LabelIds: []string{"INBOX", "UNREAD"}}}},
		{LabelsAdded: []*gmail.HistoryLabelAdded{{Message: &gmail.Message{Id: "a2"}, LabelIds: []string{"Label_7"}}}},
		{LabelsAdded: []*gmail.HistoryLabelAdded{{Message: &gmail.Message{Id: "a3"}, LabelIds: []string{"Label_5"}}}},
		{MessagesDeleted: []*gmail.HistoryMessageDeleted{{Message: &gmail.Message{Id: "zz9"}}}},
	}
	rep, err := runSync(ctx, mb, ix, 24, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mode != "incremental" || rep.Stored != 1 || rep.WithheldSkip != 1 || rep.LabelChanges != 3 || rep.Removed != 1 {
		t.Errorf("report %+v", rep)
	}
	labels := func(id string) string {
		var ls []string
		rows, _ := ix.db.Query(`SELECT label_id FROM message_labels WHERE message_id = ? ORDER BY label_id`, id)
		for rows.Next() {
			var l string
			rows.Scan(&l)
			ls = append(ls, l)
		}
		rows.Close()
		return strings.Join(ls, ",")
	}
	if got := labels("a1"); got != "CATEGORY_UPDATES" {
		t.Errorf("a1 labels %q", got)
	}
	if got := labels("a2"); got != "CATEGORY_UPDATES,INBOX,Label_7,UNREAD" {
		t.Errorf("a2 labels %q", got)
	}
	var n int
	ix.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id IN ('a3', 'b2')`).Scan(&n)
	if n != 0 {
		t.Error("a3 got a denied label and b2 is from a denied address: both must be out of the restricted index")
	}
	if h, _ := ix.get("history_id"); h != "1200" {
		t.Errorf("history id %q", h)
	}

	f.expired = true
	if _, err := runSync(ctx, mb, ix, 24, 0, 0, nil); !errors.Is(err, errHistoryExpired) {
		t.Errorf("expired history: %v", err)
	}
}

func TestSyncLockRefusesSecondSync(t *testing.T) {
	mb, _ := newIndexMailbox(t, "full", nil)
	ix, _ := mb.index()
	lf, err := os.OpenFile(ix.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := runSync(context.Background(), mb, ix, 24, 0, 0, nil); !errors.Is(err, errSyncRunning) {
		t.Errorf("err=%v", err)
	}
	if _, _, err := mb.syncIndex(context.Background(), nil, syncIn{}); !errors.Is(err, errSyncRunning) || !strings.Contains(err.Error(), "Index so far: 0 messages") {
		t.Errorf("tool err=%v", err)
	}
	if c, _ := ix.coverage(); !strings.Contains(c.Note, "index is empty") {
		t.Errorf("empty note %q", c.Note)
	}
}

func TestSubjectTemplate(t *testing.T) {
	for in, want := range map[string]string{
		"[me/l0-mail] Run failed: CI - main (a1b2c3d)":  "[me/l0-mail] run failed: ci - main (#)",
		"Re: R: Fwd: Invoice 000000000101":              "invoice #",
		"La tua fattura nr. 1000000000000001 del 31/10": "la tua fattura nr. # del #",
		"  Weekly   numbers ":                           "weekly numbers",
		"RE[2]: Domanda":                                "domanda",
	} {
		if got := subjectTemplate(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	if listID("me/l0-mail <l0-mail.me.github.com>") != "l0-mail.me.github.com" || listID("<X.example>") != "x.example" {
		t.Error("listID")
	}
}

func TestClustersAndStats(t *testing.T) {
	ctx := context.Background()
	mb, _ := newIndexMailbox(t, "full", nil)
	ix, _ := mb.index()
	if _, err := runSync(ctx, mb, ix, 24, 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	_, out, err := mb.clusters(ctx, nil, clustersIn{clusterScope: clusterScope{By: "sender", Label: "inbox", UnreadOnly: true}})
	if err != nil {
		t.Fatal(err)
	}
	if out.InScope != 2 || len(out.Clusters) != 1 {
		t.Fatalf("%+v", out)
	}
	c := out.Clusters[0]
	if c.Key != "notifications@github.com" || c.Count != 2 || c.Unread != 2 || c.SampleIDs[0] != "a1" || c.Query != "from:notifications@github.com in:inbox is:unread" {
		t.Errorf("cluster %+v", c)
	}
	_, out, _ = mb.clusters(ctx, nil, clustersIn{clusterScope: clusterScope{By: "subject"}, MinCount: 1})
	if out.Clusters[0].Key != "[me/l0-mail] run failed: ci - main (#)" || out.Clusters[0].Count != 2 || out.Clusters[0].Query != "" {
		t.Errorf("subject clusters %+v", out.Clusters)
	}
	_, out, _ = mb.clusters(ctx, nil, clustersIn{clusterScope: clusterScope{By: "list"}})
	if len(out.Clusters) != 1 || out.Clusters[0].Key != "l0-mail.me.github.com" {
		t.Errorf("list clusters %+v", out.Clusters)
	}
	_, out, _ = mb.clusters(ctx, nil, clustersIn{clusterScope: clusterScope{By: "domain", OlderThanDays: 3}, MinCount: 1})
	if out.InScope != 3 { // a3 (3 days and a few ms), a4, a5; a1 and a2 are newer
		t.Errorf("older_than scope %d: %+v", out.InScope, out.Clusters)
	}
	if _, _, err := mb.clusters(ctx, nil, clustersIn{clusterScope: clusterScope{By: "body"}}); err == nil {
		t.Error("by=body accepted")
	}
	if _, _, err := mb.clusters(ctx, nil, clustersIn{clusterScope: clusterScope{By: "sender", Label: "nope"}}); err == nil {
		t.Error("unknown label accepted")
	}

	_, st, err := mb.inboxStats(ctx, nil, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Inbox != 5 || st.InboxUnread != 2 || st.Unread != 2 || st.OldestUnreadInbox != msDate(f2ms(2)) || st.Coverage.Indexed != 5 || !st.Coverage.BackfillDone {
		t.Errorf("stats %+v", st)
	}
	if st.TopSenders[0].Sender != "notifications@github.com" || st.TopSenders[0].Count != 2 || st.TopSenders[0].InInbox != 2 {
		t.Errorf("top %+v", st.TopSenders)
	}
	for _, c := range st.Categories {
		if c.Category == "updates" && (c.InInbox != 2 || c.Unread != 2) {
			t.Errorf("updates %+v", c)
		}
	}
}

// The per-cluster sample query must look the key up through an index for
// every grouping column, or each cluster costs a scan of the whole index.
func TestClusterSamplesUseAnIndex(t *testing.T) {
	mb, _ := newIndexMailbox(t, "full", nil)
	ix, _ := mb.index()
	if _, err := runSync(context.Background(), mb, ix, 24, 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"sender": "messages_from", "domain": "messages_domain", "list": "messages_list", "subject": "messages_subject_tpl"}
	for by, idx := range want {
		col, cond, args, _, err := ix.scopeSQL(clusterScope{By: by, Label: "inbox"})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := ix.db.Query(`EXPLAIN QUERY PLAN `+sampleSQL(col, cond), append(args, "key")...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		if !strings.Contains(strings.Join(plan, "; "), "USING INDEX "+idx) {
			t.Errorf("by=%s: plan %q does not use %s", by, plan, idx)
		}
	}
}

func f2ms(daysAgo int) int64 { return time.Now().AddDate(0, 0, -daysAgo).UnixMilli() }

func TestTriageToolsThroughProtocol(t *testing.T) {
	ctx := context.Background()
	mb, _ := newIndexMailbox(t, "full", nil)
	s := mcp.NewServer(&mcp.Implementation{Name: "l0-mail", Version: "test"}, nil)
	registerTools(s, mb)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for _, c := range []struct {
		name string
		args map[string]any
	}{
		{"inbox_stats", map[string]any{}}, // empty index
		{"sync_index", map[string]any{}},
		{"clusters", map[string]any{"by": "sender"}},
		{"inbox_stats", map[string]any{}},
	} {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: c.name, Arguments: c.args})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if res.IsError {
			t.Errorf("%s: tool error %+v", c.name, res.Content[0])
		}
	}
}
