package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/api/gmail/v1"
)

const secret = "secretproject"

func restrictedProfile() *Profile {
	return &Profile{DenyTerms: []string{secret}, DenyAddresses: []string{"@client.example"}, DenyLabels: []string{"Clients"}}
}

// deepMsg carries the denied term past the end of the snippet: only a read
// of the whole body can see it.
func deepMsg(id, thread string) *gmail.Message {
	return textMsg(id, thread, "boss@vendor.example", "Offer", "Dear all", "Dear all, the price of SecretProject is 10")
}

// Every way to reach a message must see the term in its body.
func TestTermInBodyIsWithheldEverywhere(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	f.msgs["a1"] = textMsg("a1", "b1", "x@vendor.example", "Offer", "hi", "hi")
	f.msgs["a2"] = deepMsg("a2", "b1")
	f.drafts["r1"] = deepMsg("dd1", "ee1")

	_, s, err := mb.searchThreads(ctx, nil, searchIn{Query: "subject:offer"})
	if err != nil || len(s.Threads) != 0 || s.Withheld != 1 {
		t.Errorf("search_threads: %+v %v", s, err)
	}
	if _, _, err := mb.getThread(ctx, nil, idIn{ID: "b1"}); !errors.Is(err, errWithheld) {
		t.Errorf("get_thread: %v", err)
	}
	if _, _, err := mb.getMessage(ctx, nil, idIn{ID: "a2"}); !errors.Is(err, errWithheld) {
		t.Errorf("get_message: %v", err)
	}
	if _, out, err := mb.bulkModify(ctx, nil, bulkIn{Query: "x", Remove: []string{"INBOX"}}); !errors.Is(err, errWithheld) {
		t.Errorf("bulk_modify: %+v %v", out, err)
	}
	if _, _, err := mb.modifyLabels(ctx, nil, modifyIn{MessageIDs: []string{"a2"}, Remove: []string{"INBOX"}}); !errors.Is(err, errWithheld) {
		t.Errorf("modify_labels: %v", err)
	}
	if _, l, err := mb.listDrafts(ctx, nil, listDraftsIn{}); err != nil || len(l.Drafts) != 0 || l.Withheld != 1 {
		t.Errorf("list_drafts: %+v %v", l, err)
	}
	if len(f.writes) != 0 {
		t.Errorf("a refused call wrote: %v", f.writes)
	}
}

// Mail that is not withheld stays usable under a restricted profile.
func TestCleanMailIsUsableUnderARestrictedProfile(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	f.msgs["a1"] = textMsg("a1", "b1", "x@vendor.example", "Offer", "hi", "hi")
	if _, s, err := mb.searchThreads(ctx, nil, searchIn{Query: "x"}); err != nil || len(s.Threads) != 1 || s.Threads[0].Last.Subject != "Offer" {
		t.Errorf("search_threads: %+v %v", s, err)
	}
	if _, m, err := mb.modifyLabels(ctx, nil, modifyIn{MessageIDs: []string{"a1"}, Remove: []string{"INBOX"}}); err != nil || m.Messages != 1 || len(f.msgs["a1"].LabelIds) != 0 {
		t.Errorf("modify_labels: %+v %v", m, err)
	}
	_, p, err := mb.bulkModify(ctx, nil, bulkIn{Query: "x", Add: []string{"Invoices"}})
	if err != nil || len(p.Samples) != 1 {
		t.Fatalf("bulk_modify preview: %+v %v", p, err)
	}
	if _, done, err := mb.bulkModify(ctx, nil, bulkIn{Query: "x", Add: []string{"Invoices"}, ConfirmToken: p.ConfirmToken}); err != nil || done.Count != 1 {
		t.Errorf("bulk_modify: %+v %v", done, err)
	}
}

// The first sync and the incremental one must both keep it out of the file.
func TestIndexNeverStoresTermInBody(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	f.msgs["a1"] = textMsg("a1", "b1", "x@vendor.example", "Weekly", "hi", "hi")
	f.msgs["a2"] = deepMsg("a2", "b2")
	if _, rep, err := mb.syncIndex(ctx, nil, syncIn{}); err != nil || rep.Stored != 1 || rep.WithheldSkip != 1 {
		t.Fatalf("first sync: %+v %v", rep, err)
	}
	f.msgs["a3"] = deepMsg("a3", "b3")
	f.history = []*gmail.History{{MessagesAdded: []*gmail.HistoryMessageAdded{{Message: &gmail.Message{Id: "a3"}}}}}
	f.hid = 20
	if _, rep, err := mb.syncIndex(ctx, nil, syncIn{}); err != nil || rep.Stored != 0 || rep.WithheldSkip != 1 {
		t.Fatalf("incremental sync: %+v %v", rep, err)
	}
	_, out, err := mb.clusters(ctx, nil, clustersIn{clusterScope: clusterScope{By: "sender"}, MinCount: 1})
	if err != nil || len(out.Clusters) != 1 || out.Clusters[0].Key != "x@vendor.example" {
		t.Errorf("clusters: %+v %v", out.Clusters, err)
	}
}

// An index filled under other rules may hold mail that is now withheld.
func TestIndexBuiltWithOtherRulesIsRefused(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, &Profile{DenyLabels: []string{"Clients"}})
	f.msgs["a1"] = deepMsg("a1", "b1")
	if _, rep, err := mb.syncIndex(ctx, nil, syncIn{}); err != nil || rep.Stored != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	mb.ix.Close()
	mb.ix = nil
	mb.profile = restrictedProfile()
	scope := clustersIn{clusterScope: clusterScope{By: "sender"}, MinCount: 1}
	for name, call := range map[string]func() error{
		"clusters":    func() error { _, _, err := mb.clusters(ctx, nil, scope); return err },
		"inbox_stats": func() error { _, _, err := mb.inboxStats(ctx, nil, struct{}{}); return err },
		"sync_index":  func() error { _, _, err := mb.syncIndex(ctx, nil, syncIn{}); return err },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "--reset") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The reset builds it again, and leaves nothing of the old rows on disk.
	if err := cmdSync(ctx, mb, 24, 0, true, 100); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(indexDir(), "*"))
	for _, p := range files {
		if b, _ := os.ReadFile(p); strings.Contains(string(b), "boss@vendor.example") {
			t.Errorf("%s still holds a withheld sender", filepath.Base(p))
		}
	}
	mb.ix = nil
	if _, c, err := mb.clusters(ctx, nil, scope); err != nil || len(c.Clusters) != 0 {
		t.Errorf("after the reset: %+v %v", c, err)
	}
}

func TestIndexWithoutRulesIsRefused(t *testing.T) {
	mb, _ := newFullMailbox(t, restrictedProfile())
	ix, err := openIndex(mb.profileName)
	if err != nil {
		t.Fatal(err)
	}
	ix.set("history_id", "5") // as an older l0-mail left it
	ix.Close()
	if _, err := mb.index(); err == nil {
		t.Error("an index from before the rules were recorded must be refused")
	}
}

func TestWithheldReadsTheWholeMessage(t *testing.T) {
	// Characters that a reader does not see, built from their numbers.
	noBreakSpace, softHyphen, graveAccent := string(rune(0xA0)), string(rune(0xAD)), string(rune(0x300))
	p := &Profile{
		DenyTerms:     []string{secret, "two words", "societ" + string(rune(0xE0))},
		DenyAddresses: []string{"boss@client.example", "a.b@gmail.com"},
	}
	parts := func(ps ...*gmail.MessagePart) *gmail.Message {
		m := hdrMsg("a1", "b1", nil, "From", "v@vendor.example", "Subject", "Report")
		m.Payload.MimeType, m.Payload.Parts = "multipart/mixed", ps
		return m
	}
	part := func(mimeType, body string) *gmail.MessagePart {
		return &gmail.MessagePart{MimeType: mimeType, Body: b64(body)}
	}
	hdr := func(k, v string) *gmail.Message {
		return hdrMsg("a1", "b1", nil, "From", "v@vendor.example", k, v)
	}
	text := func(body string) *gmail.Message { return textMsg("a1", "b1", "v@vendor.example", "s", "", body) }
	plain := part("text/plain", "see the HTML version")
	cases := []struct {
		name string
		m    *gmail.Message
		want bool
	}{
		{"clean", parts(plain), false},
		{"html next to a plain part", parts(plain, part("text/html", "<p>SecretProject</p>")), true},
		{"second plain part", parts(plain, part("text/plain", secret)), true},
		{"html split by a tag", parts(part("text/html", "Secret<b>Project</b>")), true},
		{"html cells", parts(part("text/html", "<td>two</td><td>words</td>")), true},
		{"attachment name", parts(plain, &gmail.MessagePart{Filename: "SecretProject.pdf", MimeType: "application/pdf", Body: &gmail.MessagePartBody{AttachmentId: "x"}}), true},
		{"attached message", parts(plain, &gmail.MessagePart{MimeType: "message/rfc822", Parts: []*gmail.MessagePart{
			{Headers: []*gmail.MessagePartHeader{{Name: "From", Value: "boss@client.example"}}}}}), true},
		{"body too large to come inline", parts(&gmail.MessagePart{MimeType: "text/plain", Body: &gmail.MessagePartBody{AttachmentId: "x", Size: 9}}), true},
		{"unreadable body", parts(&gmail.MessagePart{MimeType: "text/plain", Body: &gmail.MessagePartBody{Data: "*"}}), true},
		{"wrapped line", text("the two\r\n  words"), true},
		{"no-break space", text("two" + noBreakSpace + "words"), true},
		{"soft hyphen", text("secret" + softHyphen + "project"), true},
		{"decomposed accent", text("Societa" + graveAccent + " x"), true},
		{"sender name", textMsg("a1", "b1", "SecretProject <v@vendor.example>", "s", "", ""), true},
		{"encoded subject", hdr("Subject", "=?utf-8?q?Secret=50roject?="), true},
		{"address in a display name", hdr("Cc", `"boss@client.example" <list@vendor.example>`), true},
		{"quoted address in a broken header", hdr("To", `;; "boss@client.example",,`), true},
		{"address with a tag", hdr("Cc", "boss+news@client.example"), true},
		{"gmail dots", hdr("Cc", "ab@googlemail.com"), true},
		{"subject in another charset", hdr("Subject", "=?windows-1252?Q?Secret=50roject?="), true},
		{"unknown charset", hdr("Subject", "=?x-unknown?Q?hello?="), true},
		{"encoded address", hdr("Cc", "=?iso-8859-1?Q?boss=40client.example?= <list@vendor.example>"), true},
		{"body that is not UTF-8", text("societ" + string([]byte{0xE0})), true},
		{"variation selector", text("secret" + string(rune(0xFE0F)) + "project"), true},
		{"blank filler", text("secret" + string(rune(0x3164)) + "project"), true},
		{"control character", text("secret" + string(rune(8)) + "project"), true},
		{"sender header", hdr("Sender", "boss@client.example"), true},
		{"other address of the domain", hdr("Cc", "other@client.example"), false},
	}
	for _, c := range cases {
		if got := withheld(p, c.m, nil); got != c.want {
			t.Errorf("%s: withheld=%v want %v", c.name, got, c.want)
		}
	}
}

func TestRawHeadersAreChecked(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	f.msgs["a1"] = hdrMsg("a1", "b1", nil, "From", "v@vendor.example", "X-Campaign", "SecretProject")
	if _, _, err := mb.getMessage(ctx, nil, idIn{ID: "a1"}); err != nil {
		t.Errorf("without raw headers nothing denied is shown: %v", err)
	}
	if _, _, err := mb.getMessage(ctx, nil, idIn{ID: "a1", IncludeHeaders: true}); !errors.Is(err, errWithheld) {
		t.Errorf("include_headers: %v", err)
	}
}

func TestDeniedLabelCoversNestedOnes(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	for id, want := range map[string]bool{"Label_5": true, "Label_6": true, "Label_7": false, "Label_404": true} {
		f.msgs["a1"] = textMsg("a1", "b1", "v@vendor.example", "s", "", "b")
		f.msgs["a1"].LabelIds = []string{id}
		_, _, err := mb.getMessage(ctx, nil, idIn{ID: "a1"})
		if errors.Is(err, errWithheld) != want {
			t.Errorf("label %s: %v, want withheld=%v", id, err, want)
		}
	}
	_, l, err := mb.listLabels(ctx, nil, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range l.Labels {
		if x.Name == "Clients" || x.Name == "Clients/North" {
			t.Errorf("list_labels shows %s", x.Name)
		}
	}
	for _, n := range []string{"clients", "Clients/north", "Clients/New"} {
		if _, out, err := mb.createLabel(ctx, nil, createLabelIn{Name: n}); err == nil || out.ID != "" {
			t.Errorf("create_label %s: %+v %v", n, out, err)
		}
	}
	mb.searchThreads(ctx, nil, searchIn{Query: "x"})
	if q := f.queries[len(f.queries)-1]; !strings.Contains(q, `-label:"Clients/North"`) || strings.Contains(q, "Clientship") {
		t.Errorf("search sent: %s", q)
	}
}

// A label renamed in Gmail after its messages were stored.
func TestRenamedLabelLeavesTheIndex(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	f.msgs["a1"] = textMsg("a1", "b1", "v@vendor.example", "s", "", "b")
	f.msgs["a1"].LabelIds = []string{"Label_7"}
	if _, rep, err := mb.syncIndex(ctx, nil, syncIn{}); err != nil || rep.Indexed != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	f.labels["Label_7"] = "Clients/South"
	if _, rep, err := mb.syncIndex(ctx, nil, syncIn{}); err != nil || rep.Indexed != 0 {
		t.Errorf("%+v %v", rep, err)
	}
}

func TestQueryCannotEscapeTheExclusions(t *testing.T) {
	suffix := " -from:client.example"
	for _, q := range []string{
		"from:a OR", "OR from:a", "from:a |", "from:a|", `"a"OR`, "from:a AND", "{from:a", "from:a}", "(from:a", "from:a)", "from:a (subject:b OR",
		"(from:a OR)", "(OR from:a)", "from:a OR OR from:b", "(from:a}", `"from:a`, `from:a "`, "from:a -", "from:a from:", "x) OR (y",
		string(rune(0x201C)) + "x" + string(rune(0x201D)),
	} {
		if got, err := narrowQuery(q, suffix); err == nil {
			t.Errorf("%s: accepted as %s", q, got)
		}
	}
	for q, want := range map[string]string{
		"from:a OR from:b":              "(from:a OR from:b)" + suffix,
		"{from:a from:b} -(c d)":        "({from:a from:b} -(c d))" + suffix,
		`subject:(a b) "x OR (" or not`: `(subject:(a b) "x OR (" or not)` + suffix,
		"  ":                            "-from:client.example",
	} {
		if got, err := narrowQuery(q, suffix); err != nil || got != want {
			t.Errorf("%s: %q %v", q, got, err)
		}
	}
	if got, err := narrowQuery("anything OR", ""); err != nil || got != "anything OR" {
		t.Errorf("the full profile sends the query as it is: %q %v", got, err)
	}
}

// Every tool that takes a query must go through narrow().
func TestEveryQueryIsNarrowed(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	calls := map[string]func(q string) error{
		"search_threads": func(q string) error { _, _, err := mb.searchThreads(ctx, nil, searchIn{Query: q}); return err },
		"count_messages": func(q string) error {
			_, out, err := mb.countMessages(ctx, nil, countIn{Queries: []string{q}})
			if err == nil && out.Note == "" {
				t.Error("count_messages: no note under a restricted profile")
			}
			return err
		},
		"bulk_modify": func(q string) error {
			_, _, err := mb.bulkModify(ctx, nil, bulkIn{Query: q, Remove: []string{"INBOX"}})
			return err
		},
		"list_drafts": func(q string) error { _, _, err := mb.listDrafts(ctx, nil, listDraftsIn{Query: q}); return err },
	}
	for name, call := range calls {
		f.queries = nil
		if err := call("a OR"); err == nil || len(f.queries) != 0 {
			t.Errorf("%s: a dangling OR was sent: %v %v", name, f.queries, err)
		}
		if err := call("a OR b"); err != nil || len(f.queries) != 1 || !strings.HasPrefix(f.queries[0], "(a OR b) -from:client.example") {
			t.Errorf("%s: sent %v %v", name, f.queries, err)
		}
	}
}

func TestProfilesFailClosed(t *testing.T) {
	bad := map[string]Profile{
		"blank term":     {DenyTerms: []string{""}},
		"quotes only":    {DenyTerms: []string{`"" `}},
		"one blank term": {DenyTerms: []string{"x", "  "}},
		"blank label":    {DenyLabels: []string{" / "}},
		"blank address":  {DenyAddresses: []string{""}},
		"bare domain":    {DenyAddresses: []string{"client.example"}},
		"only @":         {DenyAddresses: []string{"@"}},
		"two addresses":  {DenyAddresses: []string{"a@x.example, b@x.example"}},
		"wildcard":       {DenyAddresses: []string{"*@client.example"}},
		"wild domain":    {DenyAddresses: []string{"@*.client.example"}},
		"trailing dot":   {DenyAddresses: []string{"@client.example."}},
		"leading dot":    {DenyAddresses: []string{"@.client.example"}},
		"mailto":         {DenyAddresses: []string{"mailto:boss@client.example"}},
		"quoted":         {DenyAddresses: []string{"'boss@client.example'"}},
	}
	for name, p := range bad {
		if _, err := (&Config{Profiles: map[string]Profile{"r": p}}).resolveProfile("r"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := Profile{DenyAddresses: []string{" Boss@Client.example"}, DenyLabels: []string{"Clients/"}, DenyTerms: []string{" Two  Words"}}
	p, err := (&Config{Profiles: map[string]Profile{"r": ok}}).resolveProfile("r")
	if err != nil || p.DenyAddresses[0] != "boss@client.example" || p.DenyLabels[0] != "Clients" || p.DenyTerms[0] != "two words" {
		t.Errorf("%+v %v", p, err)
	}
	for _, n := range []string{"full", "Full"} {
		if _, err := (&Config{Profiles: map[string]Profile{n: ok}}).resolveProfile(n); err == nil {
			t.Errorf("a profile named %s would be ignored, or share the index of the full one", n)
		}
	}
	if _, err := (&Config{Profiles: map[string]Profile{"r": ok, "R": ok}}).resolveProfile("r"); err == nil {
		t.Error("two names that share one index file must be refused")
	}
	if _, err := (&Config{Profiles: map[string]Profile{"../x": ok}}).resolveProfile("../x"); err == nil {
		t.Error("a profile name is part of a file name")
	}
}

func TestConfigRefusesUnknownKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	for body, ok := range map[string]bool{
		`{"profiles":{"r":{"deny_terms":["x"]}}}`:                       true,
		`{"profiles":{"r":{"deny_terms":["x"],"deny_adresses":["y"]}}}`: false,
		`{"profile":{"r":{}}}`:                                          false,
		`{} {}`:                                                         false,
	} {
		os.WriteFile(p, []byte(body), 0o600)
		if _, err := loadConfig(p); (err == nil) != ok {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestCommandLine(t *testing.T) {
	ctx := context.Background()
	cfg := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(map[string]any{"profiles": map[string]any{"r": map[string]any{"deny_terms": []string{"x"}}}})
	os.WriteFile(cfg, b, 0o600)
	t.Setenv("L0_MAIL_CONFIG", cfg)
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}, {"sync", "--help"}} {
		if err := run(ctx, args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	// None of these may reach the keychain or Gmail.
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "restricted profiles"},
		{[]string{"serve"}, "restricted profiles"},
		{[]string{"serve", "r"}, "unexpected argument"},
		{[]string{"sync", "--reset", "r"}, "unexpected argument"},
		{[]string{"serve", "--nope"}, "see l0-mail help"},
		{[]string{"nope"}, "unknown command"},
		{[]string{"serve", "--profile", "missing"}, `"missing" not found`},
	} {
		if err := run(ctx, c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
	}
}

// Mail can become withheld after a change, and the undo must see that.
func TestUndoLeavesWithheldMailAlone(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	f.msgs["a1"] = textMsg("a1", "b1", "x@vendor.example", "Offer", "hi", "hi")
	_, m, err := mb.modifyLabels(ctx, nil, modifyIn{MessageIDs: []string{"a1"}, Remove: []string{"INBOX"}})
	if err != nil {
		t.Fatal(err)
	}
	f.msgs["a1"].LabelIds = []string{"Label_5"}
	if _, _, err := mb.undo(ctx, nil, undoIn{OpID: m.OpID}); !errors.Is(err, errWithheld) || len(f.msgs["a1"].LabelIds) != 1 {
		t.Errorf("undo: %v, labels %v", err, f.msgs["a1"].LabelIds)
	}
	f.msgs["a1"].LabelIds = nil
	if _, _, err := mb.undo(ctx, nil, undoIn{OpID: m.OpID}); err != nil || !contains(f.msgs["a1"].LabelIds, "INBOX") {
		t.Errorf("undo of visible mail: %v, labels %v", err, f.msgs["a1"].LabelIds)
	}
}

// A server that still has the old rules must not touch the rebuilt index.
func TestOldServerCannotFillTheRebuiltIndex(t *testing.T) {
	ctx := context.Background()
	old, f := newFullMailbox(t, &Profile{DenyLabels: []string{"Clients"}})
	f.msgs["a1"] = textMsg("a1", "b1", "x@vendor.example", "Weekly", "hi", "hi")
	if _, _, err := old.syncIndex(ctx, nil, syncIn{}); err != nil {
		t.Fatal(err)
	}
	oldIx := old.ix
	now := &mailbox{svc: old.svc, profile: restrictedProfile(), profileName: "restricted"}
	if err := cmdSync(ctx, now, 24, 0, true, 100); err != nil {
		t.Fatal(err)
	}
	f.msgs["a2"] = deepMsg("a2", "b2")
	f.history = []*gmail.History{{MessagesAdded: []*gmail.HistoryMessageAdded{{Message: &gmail.Message{Id: "a2"}}}}}
	f.hid = 20
	if _, rep, err := old.syncIndex(ctx, nil, syncIn{}); err == nil {
		t.Errorf("sync_index of the old server: %+v", rep)
	}
	// Even a call that already passed the first check is stopped by the lock.
	if rep, err := runSync(ctx, old, oldIx, 24, 0, 0, nil); err == nil || rep.Stored != 0 {
		t.Errorf("sync under the lock: %+v %v", rep, err)
	}
	if _, c, err := old.clusters(ctx, nil, clustersIn{clusterScope: clusterScope{By: "sender"}, MinCount: 1}); err == nil {
		t.Errorf("clusters of the old server: %+v", c)
	}
}

// A label applied in Gmail since the last sync counts for the index too.
func TestIndexToolsReplayChangesFirst(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	scope := clustersIn{clusterScope: clusterScope{By: "sender"}, MinCount: 1}
	if _, _, err := mb.clusters(ctx, nil, scope); err == nil {
		t.Error("clusters before the first sync must be refused under a restricted profile")
	}
	f.msgs["a1"] = textMsg("a1", "b1", "x@vendor.example", "Offer", "hi", "hi")
	if _, _, err := mb.syncIndex(ctx, nil, syncIn{}); err != nil {
		t.Fatal(err)
	}
	if _, c, err := mb.clusters(ctx, nil, scope); err != nil || len(c.Clusters) != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	f.history = []*gmail.History{{LabelsAdded: []*gmail.HistoryLabelAdded{{Message: &gmail.Message{Id: "a1"}, LabelIds: []string{"Label_5"}}}}}
	f.hid = 20
	if _, c, err := mb.clusters(ctx, nil, scope); err != nil || len(c.Clusters) != 0 {
		t.Errorf("clusters: %+v %v", c, err)
	}
	if _, s, err := mb.inboxStats(ctx, nil, struct{}{}); err != nil || len(s.TopSenders) != 0 {
		t.Errorf("inbox_stats: %+v %v", s, err)
	}
}

func TestDeniedTagMeansThatTagOnly(t *testing.T) {
	p := &Profile{DenyAddresses: []string{"a.b+client@gmail.com"}}
	for to, want := range map[string]bool{"ab+client@gmail.com": true, "a.b@gmail.com": false, "a.b+shop@gmail.com": false} {
		if got := withheld(p, hdrMsg("a1", "b1", nil, "From", "x@vendor.example", "To", to), nil); got != want {
			t.Errorf("%s: withheld=%v want %v", to, got, want)
		}
	}
}

func TestLabelNames(t *testing.T) {
	composed, decomposed := "Caff"+string(rune(0xE8)), "Caffe"+string(rune(0x300))
	p := &Profile{DenyLabels: []string{composed, "Promotions"}, DenyTerms: []string{secret}}
	names := map[string]string{"Label_1": decomposed, "Label_2": "SecretProject/2", "CATEGORY_PROMOTIONS": "CATEGORY_PROMOTIONS"}
	if !labelDenied(p, decomposed) {
		t.Error("the same name in another Unicode form must match")
	}
	if !labelIDDenied(p, "Label_2", names) {
		t.Error("a denied term in a label name must deny the label")
	}
	if got := unmatchedLabels(p, names); len(got) != 1 || got[0] != "Promotions" {
		t.Errorf("unmatched: %v", got)
	}
}

func TestUpdateDraftOnAWithheldThread(t *testing.T) {
	ctx := context.Background()
	mb, f := newFullMailbox(t, restrictedProfile())
	_, d, err := mb.createDraft(ctx, nil, draftIn{To: "x@vendor.example", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	f.msgs["a2"] = deepMsg("a2", "ee1") // the client answers on the thread of the draft
	if _, _, err := mb.updateDraft(ctx, nil, updateDraftIn{DraftID: d.DraftID, draftIn: draftIn{Body: "c"}}); !errors.Is(err, errWithheld) {
		t.Errorf("update_draft: %v", err)
	}
}
