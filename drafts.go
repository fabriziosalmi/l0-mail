package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
)

// Drafts are written, never sent: the guard has no rule for drafts/send or
// messages/send, and the user sends from Gmail. update_draft only touches drafts
// l0-mail created and that nobody edited since (drafts.jsonl records the
// message id l0-mail last wrote), so a draft the user is writing by hand is never
// overwritten.

type draftIn struct {
	To               string `json:"to,omitempty" jsonschema:"comma-separated addresses; when replying, defaults to the Reply-To or From of the message"`
	Cc               string `json:"cc,omitempty"`
	Bcc              string `json:"bcc,omitempty"`
	Subject          string `json:"subject,omitempty" jsonschema:"when replying, defaults to Re: and the original subject"`
	Body             string `json:"body,omitempty" jsonschema:"plain text"`
	ReplyToMessageID string `json:"reply_to_message_id,omitempty" jsonschema:"message to reply to: the draft joins its thread"`
}

type updateDraftIn struct {
	DraftID string `json:"draft_id"`
	draftIn
}

type draftIDIn struct {
	DraftID      string `json:"draft_id"`
	MaxBodyChars int    `json:"max_body_chars,omitempty" jsonschema:"body truncation, default 20000"`
}

type draftOut struct {
	DraftID       string `json:"draft_id"`
	MessageID     string `json:"message_id"`
	ThreadID      string `json:"thread_id,omitempty"`
	To            string `json:"to,omitempty"`
	Cc            string `json:"cc,omitempty"`
	Bcc           string `json:"bcc,omitempty"`
	Subject       string `json:"subject"`
	InReplyTo     string `json:"in_reply_to,omitempty"`
	Body          string `json:"body,omitempty"`
	BodyTruncated bool   `json:"body_truncated,omitempty"`
	EditableByMCP bool   `json:"editable_by_l0_mail"`
}

type listDraftsIn struct {
	Query string `json:"query,omitempty" jsonschema:"Gmail search syntax"`
	Max   int    `json:"max,omitempty" jsonschema:"drafts to return, default 20, max 100"`
}

type draftSummary struct {
	DraftID  string `json:"draft_id"`
	ThreadID string `json:"thread_id,omitempty"`
	msgSummary
	EditableByMCP bool `json:"editable_by_l0_mail"`
}

type listDraftsOut struct {
	Drafts   []draftSummary `json:"drafts"`
	Withheld int            `json:"withheld"`
}

func registerDraftTools(s *mcp.Server, mb *mailbox) {
	f, t := false, true
	mcp.AddTool(s, &mcp.Tool{
		Name: "create_draft",
		Description: "Create a Gmail draft (plain text). With reply_to_message_id the draft joins that thread with In-Reply-To and References set. " +
			"l0-mail never sends: the user reviews and sends from Gmail.",
		Annotations: &mcp.ToolAnnotations{Title: "Create draft", DestructiveHint: &f, OpenWorldHint: &f},
	}, mb.createDraft)
	mcp.AddTool(s, &mcp.Tool{
		Name: "update_draft",
		Description: "Replace the content of a draft created by l0-mail. Omitted fields keep their current value. " +
			"Refused for drafts written by hand or edited in Gmail since l0-mail last wrote them.",
		Annotations: &mcp.ToolAnnotations{Title: "Update draft", DestructiveHint: &t, IdempotentHint: true, OpenWorldHint: &f},
	}, mb.updateDraft)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_draft",
		Description: "Read one draft: recipients, subject, plain-text body, thread.",
		Annotations: readOnly("Read draft"),
	}, mb.getDraft)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_drafts",
		Description: "List drafts, optionally filtered with Gmail search syntax.",
		Annotations: readOnly("List drafts"),
	}, mb.listDrafts)
}

// replyContext is what a reply inherits from the message it answers.
type replyContext struct {
	threadID, to, subject, inReplyTo, references string
}

// checkThread applies the rule of get_thread before a draft is written on a
// thread: one withheld message withholds the thread.
func (mb *mailbox) checkThread(ctx context.Context, id string) error {
	if mb.profile == nil {
		return nil
	}
	th, err := mb.svc.Users.Threads.Get("me", id).Format("full").Context(ctx).Do()
	if err != nil {
		return err
	}
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return err
	}
	for _, m := range th.Messages {
		if withheld(mb.profile, m, names) {
			return errWithheld
		}
	}
	return nil
}

func (mb *mailbox) replyTo(ctx context.Context, id string) (*replyContext, error) {
	m, err := mb.svc.Users.Messages.Get("me", id).Format("full").Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if err := mb.checkThread(ctx, m.ThreadId); err != nil {
		return nil, err
	}
	rc := &replyContext{threadID: m.ThreadId, to: header(m, "Reply-To"), subject: header(m, "Subject")}
	if rc.to == "" {
		rc.to = header(m, "From")
	}
	if !strings.HasPrefix(strings.ToLower(rc.subject), "re:") {
		rc.subject = "Re: " + rc.subject
	}
	if msgID := header(m, "Message-ID"); msgID != "" {
		rc.inReplyTo = msgID
		rc.references = strings.TrimSpace(header(m, "References") + " " + msgID)
	}
	return rc, nil
}

// draftContent is a draft before it is encoded.
type draftContent struct {
	to, cc, bcc, subject, body string
	threadID, inReplyTo, refs  string
}

func (mb *mailbox) createDraft(ctx context.Context, _ *mcp.CallToolRequest, in draftIn) (*mcp.CallToolResult, draftOut, error) {
	c := draftContent{to: in.To, cc: in.Cc, bcc: in.Bcc, subject: in.Subject, body: in.Body}
	if in.ReplyToMessageID != "" {
		rc, err := mb.replyTo(ctx, in.ReplyToMessageID)
		if err != nil {
			return nil, draftOut{}, err
		}
		c.threadID, c.inReplyTo, c.refs = rc.threadID, rc.inReplyTo, rc.references
		if c.to == "" {
			c.to = rc.to
		}
		if c.subject == "" {
			c.subject = rc.subject
		}
	}
	msg, err := mb.encodeDraft(ctx, &c)
	if err != nil {
		return nil, draftOut{}, err
	}
	d, err := mb.svc.Users.Drafts.Create("me", &gmail.Draft{Message: msg}).Context(ctx).Do()
	if err != nil {
		return nil, draftOut{}, err
	}
	return mb.wroteDraft("create_draft", d, c)
}

func (mb *mailbox) updateDraft(ctx context.Context, _ *mcp.CallToolRequest, in updateDraftIn) (*mcp.CallToolResult, draftOut, error) {
	cur, err := mb.svc.Users.Drafts.Get("me", in.DraftID).Format("full").Context(ctx).Do()
	if err != nil {
		return nil, draftOut{}, err
	}
	if cur.Message == nil {
		return nil, draftOut{}, errors.New("draft has no message")
	}
	if ok, err := mb.visible(ctx, cur.Message); err != nil {
		return nil, draftOut{}, err
	} else if !ok {
		return nil, draftOut{}, errWithheld
	}
	if err := mb.checkThread(ctx, cur.Message.ThreadId); err != nil {
		return nil, draftOut{}, err
	}
	last, err := lastDraftWrite(in.DraftID)
	if err != nil {
		return nil, draftOut{}, err
	}
	switch {
	case last == "":
		return nil, draftOut{}, errors.New("this draft was not created by l0-mail: edit it in Gmail")
	case last != cur.Message.Id:
		return nil, draftOut{}, errors.New("this draft was edited in Gmail after l0-mail wrote it: edit it in Gmail, or create a new draft")
	}
	m := cur.Message
	c := draftContent{
		to: header(m, "To"), cc: header(m, "Cc"), bcc: header(m, "Bcc"), subject: header(m, "Subject"),
		body: bodyText(m.Payload), threadID: m.ThreadId,
		inReplyTo: header(m, "In-Reply-To"), refs: header(m, "References"),
	}
	if in.ReplyToMessageID != "" {
		rc, err := mb.replyTo(ctx, in.ReplyToMessageID)
		if err != nil {
			return nil, draftOut{}, err
		}
		c.threadID, c.inReplyTo, c.refs = rc.threadID, rc.inReplyTo, rc.references
	}
	for _, kv := range []struct {
		dst *string
		v   string
	}{{&c.to, in.To}, {&c.cc, in.Cc}, {&c.bcc, in.Bcc}, {&c.subject, in.Subject}, {&c.body, in.Body}} {
		if kv.v != "" {
			*kv.dst = kv.v
		}
	}
	msg, err := mb.encodeDraft(ctx, &c)
	if err != nil {
		return nil, draftOut{}, err
	}
	d, err := mb.svc.Users.Drafts.Update("me", in.DraftID, &gmail.Draft{Id: in.DraftID, Message: msg}).Context(ctx).Do()
	if err != nil {
		return nil, draftOut{}, err
	}
	return mb.wroteDraft("update_draft", d, c)
}

func (mb *mailbox) wroteDraft(tool string, d *gmail.Draft, c draftContent) (*mcp.CallToolResult, draftOut, error) {
	if d.Message == nil {
		return nil, draftOut{}, errors.New("Gmail returned a draft without a message")
	}
	if err := recordDraftWrite(tool, d.Id, d.Message.Id); err != nil {
		// The draft exists; only the ownership record failed.
		return nil, draftOut{}, fmt.Errorf("draft %s written, but recording it failed (update_draft will refuse it): %w", d.Id, err)
	}
	auditf("%s draft=%s message=%s thread=%s", tool, d.Id, d.Message.Id, d.Message.ThreadId)
	threadID := d.Message.ThreadId
	if threadID == "" {
		threadID = c.threadID
	}
	return nil, draftOut{
		DraftID: d.Id, MessageID: d.Message.Id, ThreadID: threadID,
		To: c.to, Cc: c.cc, Bcc: c.bcc, Subject: c.subject, InReplyTo: c.inReplyTo,
		EditableByMCP: true,
	}, nil
}

// encodeDraft builds the RFC 5322 message. From is left out: Gmail fills in
// the account's default address.
// The address fields of c are rewritten in the normalised form that was
// written, so the tool output shows what the draft really contains.
func (mb *mailbox) encodeDraft(ctx context.Context, c *draftContent) (*gmail.Message, error) {
	if strings.TrimSpace(c.to+c.cc+c.bcc+c.subject+c.body) == "" {
		return nil, errors.New("an empty draft: give at least a recipient, a subject or a body")
	}
	var hdrs []*gmail.MessagePartHeader
	var b bytes.Buffer
	for _, h := range []struct{ name, v string }{{"To", c.to}, {"Cc", c.cc}, {"Bcc", c.bcc}, {"Subject", c.subject}, {"In-Reply-To", c.inReplyTo}, {"References", c.refs}} {
		if strings.ContainsAny(h.v, "\r\n") {
			return nil, fmt.Errorf("%s must be a single line", h.name)
		}
	}
	for _, h := range []struct {
		name, v string
		dst     *string
	}{{"To", c.to, &c.to}, {"Cc", c.cc, &c.cc}, {"Bcc", c.bcc, &c.bcc}} {
		if strings.TrimSpace(h.v) == "" {
			continue
		}
		list, err := mail.ParseAddressList(h.v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", h.name, err)
		}
		parts := make([]string, len(list))
		for i, a := range list {
			parts[i] = a.Address
			if a.Name != "" {
				parts[i] = a.String()
			}
		}
		v := strings.Join(parts, ", ")
		*h.dst = v
		hdrs = append(hdrs, &gmail.MessagePartHeader{Name: h.name, Value: v})
		fmt.Fprintf(&b, "%s: %s\r\n", h.name, v)
	}
	subject := mime.QEncoding.Encode("utf-8", c.subject)
	fmt.Fprintf(&b, "Subject: %s\r\n", subject)
	hdrs = append(hdrs, &gmail.MessagePartHeader{Name: "Subject", Value: c.subject})
	if c.inReplyTo != "" {
		fmt.Fprintf(&b, "In-Reply-To: %s\r\n", c.inReplyTo)
	}
	if c.refs != "" {
		fmt.Fprintf(&b, "References: %s\r\n", c.refs)
	}
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=\"UTF-8\"\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	body := strings.ReplaceAll(strings.ReplaceAll(c.body, "\r\n", "\n"), "\n", "\r\n")
	qp := quotedprintable.NewWriter(&b)
	qp.Write([]byte(body))
	qp.Close()

	if mb.profile != nil {
		// The draft is checked like a received message: a denied address in
		// any recipient field, or a denied term in subject or body.
		names, err := mb.labelNames(ctx, false)
		if err != nil {
			return nil, err
		}
		probe := &gmail.Message{Payload: &gmail.MessagePart{
			MimeType: "text/plain", Headers: hdrs,
			Body: &gmail.MessagePartBody{Data: base64.URLEncoding.EncodeToString([]byte(c.body))},
		}}
		if withheld(mb.profile, probe, names) {
			return nil, errWithheld
		}
	}
	return &gmail.Message{Raw: base64.URLEncoding.EncodeToString(b.Bytes()), ThreadId: c.threadID}, nil
}

func (mb *mailbox) getDraft(ctx context.Context, _ *mcp.CallToolRequest, in draftIDIn) (*mcp.CallToolResult, draftOut, error) {
	d, err := mb.svc.Users.Drafts.Get("me", in.DraftID).Format("full").Context(ctx).Do()
	if err != nil {
		return nil, draftOut{}, err
	}
	if d.Message == nil {
		return nil, draftOut{}, errors.New("draft has no message")
	}
	m := d.Message
	if ok, err := mb.visible(ctx, m); err != nil {
		return nil, draftOut{}, err
	} else if !ok {
		return nil, draftOut{}, errWithheld
	}
	max := in.MaxBodyChars
	if max <= 0 {
		max = 20000
	}
	body, cut := truncate(bodyText(m.Payload), max)
	last, err := lastDraftWrite(d.Id)
	if err != nil {
		return nil, draftOut{}, err
	}
	return nil, draftOut{
		DraftID: d.Id, MessageID: m.Id, ThreadID: m.ThreadId,
		To: header(m, "To"), Cc: header(m, "Cc"), Bcc: header(m, "Bcc"), Subject: header(m, "Subject"),
		InReplyTo: header(m, "In-Reply-To"), Body: body, BodyTruncated: cut,
		EditableByMCP: last != "" && last == m.Id,
	}, nil
}

func (mb *mailbox) listDrafts(ctx context.Context, _ *mcp.CallToolRequest, in listDraftsIn) (*mcp.CallToolResult, listDraftsOut, error) {
	max := in.Max
	if max <= 0 {
		max = 20
	}
	if max > 100 {
		max = 100
	}
	call := mb.svc.Users.Drafts.List("me").MaxResults(int64(max)).Context(ctx)
	q, err := mb.narrow(ctx, strings.TrimSpace(in.Query))
	if err != nil {
		return nil, listDraftsOut{}, err
	}
	if q != "" {
		call = call.Q(q)
	}
	res, err := call.Do()
	if err != nil {
		return nil, listDraftsOut{}, err
	}
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return nil, listDraftsOut{}, err
	}
	owned, err := draftWrites()
	if err != nil {
		return nil, listDraftsOut{}, err
	}
	results := make([]*draftSummary, len(res.Drafts))
	errs := make([]error, len(res.Drafts))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, d := range res.Drafts {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			get := mb.svc.Users.Drafts.Get("me", id).Format("metadata").Context(ctx)
			if mb.profile != nil {
				get = get.Format("full") // see mailbox.fetch
			}
			full, err := get.Do()
			if err != nil {
				errs[i] = err
				return
			}
			if full.Message == nil || withheld(mb.profile, full.Message, names) {
				return
			}
			m := full.Message
			results[i] = &draftSummary{DraftID: full.Id, ThreadID: m.ThreadId, msgSummary: summarize(m, names), EditableByMCP: owned[full.Id] == m.Id}
		}(i, d.Id)
	}
	wg.Wait()
	out := listDraftsOut{Drafts: []draftSummary{}}
	for i := range results {
		if errs[i] != nil {
			return nil, listDraftsOut{}, errs[i]
		}
		if results[i] == nil {
			out.Withheld++
			continue
		}
		out.Drafts = append(out.Drafts, *results[i])
	}
	return nil, out, nil
}

// drafts.jsonl records, for every draft l0-mail writes, the id of the
// message it wrote. Gmail gives a draft a new message id on every save, so
// a different current id means someone edited the draft elsewhere.

type draftRecord struct {
	Time      string `json:"time"`
	Tool      string `json:"tool"`
	DraftID   string `json:"draft_id"`
	MessageID string `json:"message_id"`
}

var draftsMu sync.Mutex

func draftsPath() string {
	return filepath.Join(filepath.Dir(auditPath()), "drafts.jsonl")
}

func recordDraftWrite(tool, draftID, messageID string) error {
	draftsMu.Lock()
	defer draftsMu.Unlock()
	p := draftsPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := json.Marshal(draftRecord{Time: time.Now().UTC().Format(time.RFC3339), Tool: tool, DraftID: draftID, MessageID: messageID})
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

// draftWrites maps each draft id to the message id l0-mail last wrote.
func draftWrites() (map[string]string, error) {
	draftsMu.Lock()
	defer draftsMu.Unlock()
	out := map[string]string{}
	f, err := os.Open(draftsPath())
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r draftRecord
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.DraftID != "" {
			out[r.DraftID] = r.MessageID
		}
	}
	return out, sc.Err()
}

func lastDraftWrite(draftID string) (string, error) {
	m, err := draftWrites()
	if err != nil {
		return "", err
	}
	return m[draftID], nil
}
