package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

// fakeDrafts answers the endpoints the draft tools use. It sits behind the
// real guard, so a draft tool that reached for an endpoint outside the
// allowlist would fail these tests.
type fakeDrafts struct {
	mu       sync.Mutex
	msgs     map[string]*gmail.Message // received mail, by id
	drafts   map[string]*gmail.Message // draft id -> message as Gmail returns it
	raw      map[string]string         // draft id -> raw RFC 5322 as written
	next     int
	requests []string
}

func (f *fakeDrafts) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	p := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me")
	reply := func(v any) (*http.Response, error) {
		b, _ := json.Marshal(v)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(b))}, nil
	}
	switch {
	case r.Method == "GET" && p == "/labels":
		return reply(&gmail.ListLabelsResponse{Labels: []*gmail.Label{{Id: "INBOX", Name: "INBOX"}, {Id: "Label_5", Name: "Clientco"}}})
	case r.Method == "GET" && strings.HasPrefix(p, "/messages/"):
		if m := f.msgs[strings.TrimPrefix(p, "/messages/")]; m != nil {
			return reply(asFormat(m, r.URL.Query().Get("format")))
		}
	case r.Method == "GET" && strings.HasPrefix(p, "/threads/"):
		id := strings.TrimPrefix(p, "/threads/")
		th := &gmail.Thread{Id: id}
		for _, m := range f.msgs {
			if m.ThreadId == id {
				th.Messages = append(th.Messages, asFormat(m, r.URL.Query().Get("format")))
			}
		}
		return reply(th)
	case (r.Method == "POST" && p == "/drafts") || (r.Method == "PUT" && strings.HasPrefix(p, "/drafts/")):
		var d gmail.Draft
		json.NewDecoder(r.Body).Decode(&d)
		if r.Method == "POST" {
			f.next++
			d.Id = fmt.Sprintf("r%d", 100+f.next)
		} else {
			d.Id = strings.TrimPrefix(p, "/drafts/")
			if f.drafts[d.Id] == nil {
				break
			}
		}
		m, err := parseRaw(d.Message.Raw)
		if err != nil {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":{"code":400}}`))}, nil
		}
		f.next++
		m.Id = fmt.Sprintf("dd%d", f.next)
		m.ThreadId = d.Message.ThreadId
		if m.ThreadId == "" {
			m.ThreadId = "ee" + m.Id
		}
		m.LabelIds = []string{"DRAFT"}
		f.drafts[d.Id], f.raw[d.Id] = m, d.Message.Raw
		return reply(&gmail.Draft{Id: d.Id, Message: &gmail.Message{Id: m.Id, ThreadId: m.ThreadId, LabelIds: m.LabelIds}})
	case r.Method == "GET" && strings.HasPrefix(p, "/drafts/"):
		id := strings.TrimPrefix(p, "/drafts/")
		if m := f.drafts[id]; m != nil {
			return reply(&gmail.Draft{Id: id, Message: asFormat(m, r.URL.Query().Get("format"))})
		}
	case r.Method == "GET" && p == "/drafts":
		res := &gmail.ListDraftsResponse{}
		for id, m := range f.drafts {
			res.Drafts = append(res.Drafts, &gmail.Draft{Id: id, Message: &gmail.Message{Id: m.Id}})
		}
		return reply(res)
	}
	return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"error":{"code":404}}`))}, nil
}

// parseRaw turns a raw message into the decoded form Gmail returns.
func parseRaw(raw string) (*gmail.Message, error) {
	b, err := base64.URLEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	msg, err := mail.ReadMessage(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		return nil, err
	}
	dec := new(mime.WordDecoder)
	part := &gmail.MessagePart{MimeType: "text/plain", Body: &gmail.MessagePartBody{Data: base64.URLEncoding.EncodeToString(body)}}
	for name, vs := range msg.Header {
		for _, v := range vs {
			if d, err := dec.DecodeHeader(v); err == nil {
				v = d
			}
			part.Headers = append(part.Headers, &gmail.MessagePartHeader{Name: name, Value: v})
		}
	}
	return &gmail.Message{Payload: part, Snippet: string(body)}, nil
}

func hdrMsg(id, thread string, labels []string, kv ...string) *gmail.Message {
	m := &gmail.Message{Id: id, ThreadId: thread, LabelIds: labels, Payload: &gmail.MessagePart{MimeType: "text/plain", Body: &gmail.MessagePartBody{}}}
	for i := 0; i+1 < len(kv); i += 2 {
		m.Payload.Headers = append(m.Payload.Headers, &gmail.MessagePartHeader{Name: kv[i], Value: kv[i+1]})
	}
	return m
}

func newDraftMailbox(t *testing.T, p *Profile) (*mailbox, *fakeDrafts) {
	t.Helper()
	t.Setenv("L0_MAIL_AUDIT", t.TempDir()+"/audit.log")
	f := &fakeDrafts{
		msgs: map[string]*gmail.Message{
			"aa1": hdrMsg("aa1", "ff1", []string{"INBOX"}, "From", "Hosting <billing@hosting.example>", "Reply-To", "support@hosting.example",
				"Subject", "Fattura 2026-11", "Message-ID", "<inv-11@hosting.example>", "References", "<inv-10@hosting.example>"),
			"bb1": hdrMsg("bb1", "ff2", []string{"INBOX"}, "From", "me@example.com", "To", "noreply@registrar.example", "Subject", "Domanda", "Message-ID", "<q@example.com>"),
			"bb2": hdrMsg("bb2", "ff2", []string{"INBOX"}, "From", "x@clientco.example", "Subject", "Re: Domanda", "Message-ID", "<a@clientco.example>"),
		},
		drafts: map[string]*gmail.Message{},
		raw:    map[string]string{},
	}
	svc, err := gmail.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: newGuard(f)}))
	if err != nil {
		t.Fatal(err)
	}
	return &mailbox{svc: svc, profile: p}, f
}

func rawOf(t *testing.T, f *fakeDrafts, id string) string {
	t.Helper()
	b, err := base64.URLEncoding.DecodeString(f.raw[id])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCreateDraftReplyJoinsThread(t *testing.T) {
	mb, f := newDraftMailbox(t, nil)
	body := "Ciao,\nla fattura è intestata al privato: serve la P.IVA 01234567890.\n" + strings.Repeat("riga lunga ", 20)
	_, out, err := mb.createDraft(context.Background(), nil, draftIn{ReplyToMessageID: "aa1", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if out.ThreadID != "ff1" || out.To != "support@hosting.example" || out.Subject != "Re: Fattura 2026-11" || !out.EditableByMCP {
		t.Errorf("out %+v", out)
	}
	raw := rawOf(t, f, out.DraftID)
	for _, want := range []string{"In-Reply-To: <inv-11@hosting.example>\r\n", "References: <inv-10@hosting.example> <inv-11@hosting.example>\r\n", "Subject: Re: Fattura 2026-11\r\n"} {
		if !strings.Contains(raw, want) {
			t.Errorf("raw lacks %q:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "From:") {
		t.Errorf("raw sets From; Gmail must fill it:\n%s", raw)
	}
	if got := bodyText(f.drafts[out.DraftID].Payload); got != body {
		t.Errorf("body round trip:\n got %q\nwant %q", got, body)
	}
	for _, r := range f.requests {
		if strings.Contains(r, "send") {
			t.Errorf("request %s", r)
		}
	}
}

func TestCreateDraftEncodesNonASCIISubject(t *testing.T) {
	mb, f := newDraftMailbox(t, nil)
	_, out, err := mb.createDraft(context.Background(), nil, draftIn{To: "Gianni Rossi <g@example.com>, b@example.com", Subject: "Attività di marzo", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	raw := rawOf(t, f, out.DraftID)
	if !strings.Contains(raw, "Subject: =?utf-8?q?Attivit=C3=A0_di_marzo?=\r\n") || !strings.Contains(raw, `To: "Gianni Rossi" <g@example.com>, b@example.com`) {
		t.Errorf("raw:\n%s", raw)
	}
	if got := header(f.drafts[out.DraftID], "Subject"); got != "Attività di marzo" {
		t.Errorf("decoded subject %q", got)
	}
}

func TestDraftRefusesHeaderInjection(t *testing.T) {
	mb, f := newDraftMailbox(t, nil)
	for _, in := range []draftIn{
		{To: "a@example.com", Subject: "ciao\r\nBcc: spy@evil.example"},
		{To: "a@example.com\nBcc: spy@evil.example", Subject: "ciao"},
		{To: "a@example.com", Cc: "b@example.com\r\n", Subject: "ciao"},
		{To: "not an address", Subject: "ciao"},
		{},
	} {
		if _, _, err := mb.createDraft(context.Background(), nil, in); err == nil {
			t.Errorf("accepted %+v", in)
		}
	}
	if len(f.drafts) != 0 {
		t.Errorf("drafts written: %d", len(f.drafts))
	}
}

func TestUpdateDraftOnlyOwnUneditedDrafts(t *testing.T) {
	ctx := context.Background()
	mb, f := newDraftMailbox(t, nil)

	// A draft the user wrote by hand.
	f.drafts["r9"] = hdrMsg("dd9", "ee9", []string{"DRAFT"}, "To", "a@example.com", "Subject", "a mano")
	if _, _, err := mb.updateDraft(ctx, nil, updateDraftIn{DraftID: "r9", draftIn: draftIn{Body: "sovrascritto"}}); err == nil || !strings.Contains(err.Error(), "not created by l0-mail") {
		t.Errorf("hand-written draft: err=%v", err)
	}

	_, c, err := mb.createDraft(ctx, nil, draftIn{ReplyToMessageID: "aa1", Cc: "c@example.com", Body: "prima"})
	if err != nil {
		t.Fatal(err)
	}
	_, u, err := mb.updateDraft(ctx, nil, updateDraftIn{DraftID: c.DraftID, draftIn: draftIn{Body: "seconda"}})
	if err != nil {
		t.Fatal(err)
	}
	if u.DraftID != c.DraftID || u.MessageID == c.MessageID || u.To != c.To || u.Cc != "c@example.com" || u.Subject != c.Subject || u.ThreadID != "ff1" {
		t.Errorf("update kept fields wrong:\n c=%+v\n u=%+v", c, u)
	}
	raw := rawOf(t, f, c.DraftID)
	if !strings.Contains(raw, "In-Reply-To: <inv-11@hosting.example>") || !strings.Contains(raw, "seconda") || strings.Contains(raw, "prima") {
		t.Errorf("raw after update:\n%s", raw)
	}
	_, g, err := mb.getDraft(ctx, nil, draftIDIn{DraftID: c.DraftID})
	if err != nil || !g.EditableByMCP || g.Body != "seconda" {
		t.Errorf("get_draft %+v err=%v", g, err)
	}

	// The user edits it in Gmail: Gmail saves it as a new message.
	f.drafts[c.DraftID].Id = "dd999"
	if _, _, err := mb.updateDraft(ctx, nil, updateDraftIn{DraftID: c.DraftID, draftIn: draftIn{Body: "terza"}}); err == nil || !strings.Contains(err.Error(), "edited in Gmail") {
		t.Errorf("edited draft: err=%v", err)
	}
	if strings.Contains(rawOf(t, f, c.DraftID), "terza") {
		t.Error("edited draft was overwritten")
	}
}

func TestDraftsUnderRestrictedProfile(t *testing.T) {
	ctx := context.Background()
	p := &Profile{DenyAddresses: []string{"@clientco.example"}, DenyLabels: []string{"Clientco"}, DenyTerms: []string{"projectx"}}
	mb, f := newDraftMailbox(t, p)

	refused := []draftIn{
		{To: "x@clientco.example", Subject: "ciao"},
		{To: "a@example.com", Bcc: "x@sub.clientco.example", Subject: "ciao"},
		{To: "a@example.com", Subject: "ciao", Body: "the ProjectX numbers"},
		{ReplyToMessageID: "bb1", Body: "the thread holds a withheld message"},
	}
	for _, in := range refused {
		if _, _, err := mb.createDraft(ctx, nil, in); !errors.Is(err, errWithheld) {
			t.Errorf("%+v: err=%v, want withheld", in, err)
		}
	}
	if len(f.drafts) != 0 {
		t.Fatalf("drafts written: %d", len(f.drafts))
	}
	if _, _, err := mb.createDraft(ctx, nil, draftIn{ReplyToMessageID: "aa1", Body: "ok"}); err != nil {
		t.Fatal(err)
	}

	// A draft written in Gmail to a denied address is invisible.
	f.drafts["r7"] = hdrMsg("dd7", "ee7", []string{"DRAFT"}, "To", "s@clientco.example", "Subject", "report")
	_, l, err := mb.listDrafts(ctx, nil, listDraftsIn{})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Drafts) != 1 || l.Withheld != 1 || l.Drafts[0].Subject != "Re: Fattura 2026-11" {
		t.Errorf("list %+v", l)
	}
	if _, _, err := mb.getDraft(ctx, nil, draftIDIn{DraftID: "r7"}); !errors.Is(err, errWithheld) {
		t.Errorf("get_draft r7: err=%v", err)
	}
}

// Through the protocol, so the SDK validates the output schemas.
func TestDraftToolsThroughProtocol(t *testing.T) {
	ctx := context.Background()
	mb, _ := newDraftMailbox(t, nil)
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
	call := func(name string, args map[string]any) map[string]any {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError {
			t.Fatalf("%s: tool error %+v", name, res.Content[0])
		}
		m, _ := res.StructuredContent.(map[string]any)
		return m
	}
	call("list_drafts", map[string]any{})
	d := call("create_draft", map[string]any{"to": "a@example.com", "subject": "s", "body": "b"})
	id, _ := d["draft_id"].(string)
	call("get_draft", map[string]any{"draft_id": id})
	call("update_draft", map[string]any{"draft_id": id, "body": "c"})
	if l := call("list_drafts", map[string]any{}); len(l["drafts"].([]any)) != 1 {
		t.Errorf("list %+v", l)
	}
}
