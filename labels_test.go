package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

// fakeGmail answers the handful of endpoints the label tools use and
// records every request.
type fakeGmail struct {
	mu       sync.Mutex
	labels   map[string]string   // id -> name
	msgs     map[string][]string // id -> labelIds
	from     map[string]string   // id -> From header
	requests []string
	batches  []gmail.BatchModifyMessagesRequest
	filters  []gmail.Filter
	parts    map[string][]*gmail.MessagePart // id -> attachment parts
}

func (f *fakeGmail) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	p := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me")
	reply := func(v any) (*http.Response, error) {
		b, _ := json.Marshal(v)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	}
	switch {
	case r.Method == "GET" && p == "/labels":
		var ls []*gmail.Label
		for id, n := range f.labels {
			ls = append(ls, &gmail.Label{Id: id, Name: n})
		}
		return reply(&gmail.ListLabelsResponse{Labels: ls})
	case r.Method == "POST" && p == "/labels":
		var l gmail.Label
		json.NewDecoder(r.Body).Decode(&l)
		l.Id = "Label_new"
		f.labels[l.Id] = l.Name
		return reply(&l)
	case r.Method == "POST" && p == "/settings/filters":
		var fl gmail.Filter
		json.NewDecoder(r.Body).Decode(&fl)
		fl.Id = "ANe1Bmj_test"
		f.filters = append(f.filters, fl)
		return reply(&fl)
	case r.Method == "GET" && p == "/settings/filters":
		res := &gmail.ListFiltersResponse{}
		for i := range f.filters {
			res.Filter = append(res.Filter, &f.filters[i])
		}
		return reply(res)
	case r.Method == "GET" && strings.HasPrefix(p, "/labels/"):
		id := strings.TrimPrefix(p, "/labels/")
		l := &gmail.Label{Id: id, Name: f.labels[id]}
		for _, ls := range f.msgs {
			if contains(ls, id) {
				l.MessagesTotal++
				if contains(ls, "UNREAD") {
					l.MessagesUnread++
				}
			}
		}
		return reply(l)
	case r.Method == "GET" && p == "/messages":
		want := r.URL.Query().Get("labelIds")
		var ids []string
		for id, ls := range f.msgs {
			if want == "" || contains(ls, want) {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		res := &gmail.ListMessagesResponse{}
		for _, id := range ids {
			res.Messages = append(res.Messages, &gmail.Message{Id: id})
		}
		return reply(res)
	case r.Method == "GET" && strings.HasPrefix(p, "/messages/"):
		id := strings.TrimPrefix(p, "/messages/")
		m := &gmail.Message{Id: id, LabelIds: f.msgs[id], Payload: &gmail.MessagePart{Headers: []*gmail.MessagePartHeader{{Name: "From", Value: f.from[id]}}, Parts: f.parts[id]}}
		return reply(asFormat(m, r.URL.Query().Get("format")))
	case r.Method == "POST" && p == "/messages/batchModify":
		var req gmail.BatchModifyMessagesRequest
		json.NewDecoder(r.Body).Decode(&req)
		f.batches = append(f.batches, req)
		for _, id := range req.Ids {
			ls := f.msgs[id]
			for _, a := range req.AddLabelIds {
				if !contains(ls, a) {
					ls = append(ls, a)
				}
			}
			var kept []string
			for _, l := range ls {
				if !contains(req.RemoveLabelIds, l) {
					kept = append(kept, l)
				}
			}
			f.msgs[id] = kept
		}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	}
	return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"error":{"code":404}}`))}, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func newFakeMailbox(t *testing.T, p *Profile) (*mailbox, *fakeGmail) {
	t.Helper()
	t.Setenv("L0_MAIL_AUDIT", t.TempDir()+"/audit.log")
	f := &fakeGmail{
		labels: map[string]string{"INBOX": "INBOX", "UNREAD": "UNREAD", "TRASH": "TRASH", "SPAM": "SPAM", "Label_1": "Fatture", "Label_9": "Clients"},
		msgs:   map[string][]string{"aa1": {"INBOX", "UNREAD"}, "aa2": {"INBOX"}, "bb1": {"INBOX"}},
		from:   map[string]string{"aa1": "billing@hosting.example", "aa2": "noreply@registrar.example", "bb1": "x@clientco.example"},
	}
	svc, err := gmail.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: f}))
	if err != nil {
		t.Fatal(err)
	}
	return &mailbox{svc: svc, profile: p}, f
}

func TestModifyLabelsLogsBeforeState(t *testing.T) {
	mb, f := newFakeMailbox(t, nil)
	_, out, err := mb.modifyLabels(context.Background(), nil, modifyIn{MessageIDs: []string{"aa1", "aa2", "aa1"}, Add: []string{"fatture"}, Remove: []string{"INBOX"}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Messages != 2 || len(f.batches) != 1 {
		t.Fatalf("out=%+v batches=%d", out, len(f.batches))
	}
	b := f.batches[0]
	if strings.Join(b.AddLabelIds, ",") != "Label_1" || strings.Join(b.RemoveLabelIds, ",") != "INBOX" {
		t.Errorf("batch %+v", b)
	}
	fh, err := os.Open(opsPath())
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	var rec opRecord
	sc := bufio.NewScanner(fh)
	sc.Scan()
	if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.OpID != out.OpID || strings.Join(rec.Before["aa1"], ",") != "INBOX,UNREAD" || time.Since(rec.Time) > time.Minute {
		t.Errorf("ops record %+v", rec)
	}
}

func TestModifyLabelsRefusals(t *testing.T) {
	mb, f := newFakeMailbox(t, nil)
	ctx := context.Background()
	cases := []modifyIn{
		{MessageIDs: []string{"aa1"}, Add: []string{"TRASH"}},
		{MessageIDs: []string{"aa1"}, Add: []string{"spam"}},
		{MessageIDs: []string{"aa1"}, Remove: []string{"TRASH"}},
		{MessageIDs: []string{"aa1"}, Add: []string{"does-not-exist"}},
		{MessageIDs: []string{"aa1"}},
		{Add: []string{"Fatture"}},
	}
	for _, c := range cases {
		if _, _, err := mb.modifyLabels(ctx, nil, c); err == nil {
			t.Errorf("%+v should be refused", c)
		}
	}
	var many []string
	for i := 0; i < maxDirectModify+1; i++ {
		many = append(many, strings.Repeat("a", 3)+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	if _, _, err := mb.modifyLabels(ctx, nil, modifyIn{MessageIDs: many, Add: []string{"Fatture"}}); err == nil || !strings.Contains(err.Error(), "bulk_modify") {
		t.Errorf("over the limit should point to bulk_modify, got %v", err)
	}
	if len(f.batches) != 0 {
		t.Errorf("refused calls reached batchModify: %d", len(f.batches))
	}
}

func TestModifyLabelsRestrictedProfile(t *testing.T) {
	mb, f := newFakeMailbox(t, &Profile{DenyAddresses: []string{"@clientco.example"}, DenyLabels: []string{"Clients"}})
	ctx := context.Background()
	if _, _, err := mb.modifyLabels(ctx, nil, modifyIn{MessageIDs: []string{"aa1", "bb1"}, Remove: []string{"INBOX"}}); err == nil {
		t.Error("a withheld message in the set must abort the call")
	}
	if _, _, err := mb.modifyLabels(ctx, nil, modifyIn{MessageIDs: []string{"aa1"}, Add: []string{"Clients"}}); err == nil {
		t.Error("a withheld label must be refused")
	}
	if len(f.batches) != 0 {
		t.Errorf("withheld data reached batchModify")
	}
}

func TestCreateLabel(t *testing.T) {
	mb, _ := newFakeMailbox(t, nil)
	ctx := context.Background()
	_, out, err := mb.createLabel(ctx, nil, createLabelIn{Name: "fatture"})
	if err != nil || !out.Existed || out.ID != "Label_1" {
		t.Errorf("existing label: %+v %v", out, err)
	}
	_, out, err = mb.createLabel(ctx, nil, createLabelIn{Name: "projects/to-do"})
	if err != nil || out.Existed || out.ID != "Label_new" {
		t.Errorf("new label: %+v %v", out, err)
	}
	for _, bad := range []string{"", "TRASH", "spam", "INBOX"} {
		if _, _, err := mb.createLabel(ctx, nil, createLabelIn{Name: bad}); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

type countingTransport struct {
	statuses []int
	bodies   []string
	calls    int
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	i := c.calls
	c.calls++
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		if string(b) != "payload" {
			return nil, io.ErrUnexpectedEOF
		}
	}
	return &http.Response{StatusCode: c.statuses[i], Body: io.NopCloser(strings.NewReader(c.bodies[i]))}, nil
}

func TestRetryOnQuota(t *testing.T) {
	ct := &countingTransport{statuses: []int{403, 429, 200}, bodies: []string{`{"error":{"message":"Quota exceeded for quota metric"}}`, "", "ok"}}
	rt := newRetry(ct)
	var slept []time.Duration
	rt.sleep = func(d time.Duration) { slept = append(slept, d) }
	req, _ := http.NewRequest("POST", "https://gmail.googleapis.com/x", strings.NewReader("payload"))
	resp, err := rt.RoundTrip(req)
	if err != nil || resp.StatusCode != 200 || ct.calls != 3 || len(slept) != 2 {
		t.Fatalf("resp=%v err=%v calls=%d slept=%v", resp, err, ct.calls, slept)
	}
	// A plain 403 (permission) is not retried.
	ct2 := &countingTransport{statuses: []int{403}, bodies: []string{`{"error":{"message":"Insufficient Permission"}}`}}
	rt2 := newRetry(ct2)
	rt2.sleep = func(time.Duration) { t.Error("must not sleep") }
	req2, _ := http.NewRequest("GET", "https://gmail.googleapis.com/x", nil)
	resp2, _ := rt2.RoundTrip(req2)
	if resp2.StatusCode != 403 || ct2.calls != 1 {
		t.Errorf("permission 403 retried: calls=%d", ct2.calls)
	}
}
