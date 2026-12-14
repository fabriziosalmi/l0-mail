package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

// asFormat returns what Gmail sends for a format: metadata has headers but
// no body and no parts, minimal has no payload at all. A fake that always
// sent the full message would hide a check that never sees the body.
func asFormat(m *gmail.Message, format string) *gmail.Message {
	b, _ := json.Marshal(m)
	var c gmail.Message
	json.Unmarshal(b, &c)
	switch {
	case c.Payload == nil:
	case format == "metadata":
		c.Payload.Body, c.Payload.Parts = nil, nil
	case format == "minimal":
		c.Payload = nil
	}
	return &c
}

// fullGmail is a small Gmail behind the real guard: messages, threads,
// labels, drafts, filters and history.
type fullGmail struct {
	mu      sync.Mutex
	labels  map[string]string
	msgs    map[string]*gmail.Message
	drafts  map[string]*gmail.Message
	filters []*gmail.Filter
	history []*gmail.History
	hid     uint64
	next    int
	queries []string
	writes  []string // method, path and body of every write
}

func (f *fullGmail) ids() []string {
	var ids []string
	for id := range f.msgs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (f *fullGmail) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	js := func(code int, v any) (*http.Response, error) {
		b, _ := json.Marshal(v)
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(b))}, nil
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	p := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me")
	if r.Method != "GET" {
		f.writes = append(f.writes, r.Method+" "+p+" "+string(body))
	}
	q := r.URL.Query()
	if _, ok := q["q"]; ok {
		f.queries = append(f.queries, q.Get("q"))
	}
	_, id, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	switch {
	case r.Method == "GET" && p == "/labels":
		res := &gmail.ListLabelsResponse{}
		for id, n := range f.labels {
			res.Labels = append(res.Labels, &gmail.Label{Id: id, Name: n, Type: "user"})
		}
		return js(200, res)
	case r.Method == "POST" && p == "/labels":
		var l gmail.Label
		json.Unmarshal(body, &l)
		f.next++
		l.Id = fmt.Sprintf("Label_%d", 100+f.next)
		f.labels[l.Id] = l.Name
		return js(200, &l)
	case p == "/profile":
		return js(200, &gmail.Profile{EmailAddress: "me@example.com", HistoryId: f.hid})
	case p == "/history":
		return js(200, &gmail.ListHistoryResponse{History: f.history, HistoryId: f.hid})
	case p == "/messages":
		res := &gmail.ListMessagesResponse{}
		want := q.Get("labelIds")
		for _, id := range f.ids() {
			if want == "" || contains(f.msgs[id].LabelIds, want) {
				res.Messages = append(res.Messages, &gmail.Message{Id: id})
			}
		}
		return js(200, res)
	case p == "/messages/batchModify":
		var req gmail.BatchModifyMessagesRequest
		json.Unmarshal(body, &req)
		for _, id := range req.Ids {
			var kept []string
			for _, l := range append(f.msgs[id].LabelIds, req.AddLabelIds...) {
				if !contains(req.RemoveLabelIds, l) && !contains(kept, l) {
					kept = append(kept, l)
				}
			}
			f.msgs[id].LabelIds = kept
		}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	case strings.HasPrefix(p, "/messages/"):
		if m := f.msgs[id]; m != nil {
			return js(200, asFormat(m, q.Get("format")))
		}
	case p == "/threads":
		res := &gmail.ListThreadsResponse{}
		seen := map[string]bool{}
		for _, id := range f.ids() {
			if t := f.msgs[id].ThreadId; !seen[t] {
				seen[t] = true
				res.Threads = append(res.Threads, &gmail.Thread{Id: t})
			}
		}
		return js(200, res)
	case strings.HasPrefix(p, "/threads/"):
		th := &gmail.Thread{Id: id}
		for _, mid := range f.ids() {
			if f.msgs[mid].ThreadId == id {
				th.Messages = append(th.Messages, asFormat(f.msgs[mid], q.Get("format")))
			}
		}
		return js(200, th)
	case r.Method == "GET" && p == "/settings/filters":
		return js(200, &gmail.ListFiltersResponse{Filter: f.filters})
	case p == "/settings/filters":
		var fl gmail.Filter
		json.Unmarshal(body, &fl)
		fl.Id = "ANe9"
		f.filters = append(f.filters, &fl)
		return js(200, &fl)
	case r.Method == "GET" && p == "/drafts":
		res := &gmail.ListDraftsResponse{}
		for id := range f.drafts {
			res.Drafts = append(res.Drafts, &gmail.Draft{Id: id})
		}
		return js(200, res)
	case r.Method == "GET" && strings.HasPrefix(p, "/drafts/"):
		if m := f.drafts[id]; m != nil {
			return js(200, &gmail.Draft{Id: id, Message: asFormat(m, q.Get("format"))})
		}
	case strings.HasPrefix(p, "/drafts"):
		var d gmail.Draft
		json.Unmarshal(body, &d)
		m, err := parseRaw(d.Message.Raw)
		if err != nil {
			return nil, err
		}
		f.next++
		if d.Id = id; d.Id == "" {
			d.Id = fmt.Sprintf("r%d", f.next)
		}
		m.Id, m.ThreadId, m.LabelIds = fmt.Sprintf("dd%d", f.next), "ee1", []string{"DRAFT"}
		f.drafts[d.Id] = m
		return js(200, &gmail.Draft{Id: d.Id, Message: &gmail.Message{Id: m.Id, ThreadId: m.ThreadId}})
	}
	return js(404, map[string]any{"error": map[string]any{"code": 404}})
}

func newFullMailbox(t *testing.T, p *Profile) (*mailbox, *fullGmail) {
	t.Helper()
	t.Setenv("L0_MAIL_AUDIT", t.TempDir()+"/audit.log")
	t.Setenv("L0_MAIL_INDEX_DIR", t.TempDir())
	f := &fullGmail{
		hid: 10, msgs: map[string]*gmail.Message{}, drafts: map[string]*gmail.Message{},
		labels: map[string]string{"INBOX": "INBOX", "UNREAD": "UNREAD", "TRASH": "TRASH", "SPAM": "SPAM",
			"Label_1": "Invoices", "Label_5": "Clients", "Label_6": "Clients/North", "Label_7": "Clientship"},
	}
	svc, err := gmail.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: newGuard(f)}))
	if err != nil {
		t.Fatal(err)
	}
	name := "full"
	if p != nil {
		name = "restricted"
	}
	mb := &mailbox{svc: svc, profile: p, profileName: name}
	t.Cleanup(func() {
		if mb.ix != nil {
			mb.ix.Close()
		}
	})
	return mb, f
}

func connect(t *testing.T, mb *mailbox) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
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
	t.Cleanup(func() { cs.Close() })
	return cs
}

func b64(s string) *gmail.MessagePartBody {
	return &gmail.MessagePartBody{Data: base64.URLEncoding.EncodeToString([]byte(s))}
}

func textMsg(id, thread, from, subject, snippet, body string) *gmail.Message {
	m := hdrMsg(id, thread, []string{"INBOX"}, "From", from, "To", "me@example.com", "Subject", subject)
	m.Snippet = snippet
	m.Payload.Body = b64(body)
	return m
}
