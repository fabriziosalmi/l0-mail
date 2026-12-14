package main

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/gmail/v1"
)

// Headers fetched in metadata mode. They must include every header the
// profile filter inspects, or withheld() would judge on partial data.
var metaHeaders = append([]string{"Subject", "Date"}, filterHeaders...)

type msgSummary struct {
	ID      string   `json:"id"`
	From    string   `json:"from"`
	To      string   `json:"to,omitempty"`
	Subject string   `json:"subject"`
	Date    string   `json:"date"`
	Snippet string   `json:"snippet"`
	Labels  []string `json:"labels,omitempty"`
}

type threadSummary struct {
	ThreadID     string     `json:"thread_id"`
	MessageCount int        `json:"message_count"`
	Last         msgSummary `json:"last"`
}

type searchIn struct {
	Query     string `json:"query" jsonschema:"Gmail search syntax, e.g. from:hosting.example has:attachment after:2026/03/16"`
	Max       int    `json:"max,omitempty" jsonschema:"threads to return, default 20, max 100"`
	PageToken string `json:"page_token,omitempty"`
}

type searchOut struct {
	Threads       []threadSummary `json:"threads"`
	Withheld      int             `json:"withheld"`
	NextPageToken string          `json:"next_page_token,omitempty"`
}

type idIn struct {
	ID             string `json:"id" jsonschema:"message or thread id"`
	MaxBodyChars   int    `json:"max_body_chars,omitempty" jsonschema:"body truncation, default 20000"`
	IncludeHeaders bool   `json:"include_headers,omitempty" jsonschema:"return every raw header (routing, forwarding, authentication)"`
}

type fullMessage struct {
	msgSummary
	Cc            string          `json:"cc,omitempty"`
	ThreadID      string          `json:"thread_id"`
	Body          string          `json:"body"`
	BodyTruncated bool            `json:"body_truncated,omitempty"`
	Attachments   []attachmentRef `json:"attachments,omitempty"`
	Headers       [][2]string     `json:"headers,omitempty"`
}

type threadOut struct {
	ThreadID string        `json:"thread_id"`
	Messages []fullMessage `json:"messages"`
}

type labelsOut struct {
	Labels []labelInfo `json:"labels"`
}

type labelInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type downloadIn struct {
	MessageID string   `json:"message_id"`
	Root      string   `json:"root,omitempty" jsonschema:"name of a configured download root, e.g. spese or work; may be omitted only for invoice types, which then go to spese"`
	DestDir   string   `json:"dest_dir" jsonschema:"directory relative to the chosen root, e.g. hosting"`
	MimeTypes []string `json:"mime_types,omitempty" jsonschema:"default: PDF and FatturaPA (application/pdf, application/xml, application/pkcs7-mime); use [\"*\"] for every attachment (needs root)"`
}

type savedFile struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int    `json:"size"`
	Existed bool   `json:"already_present"`
}

type downloadOut struct {
	Root    string      `json:"root"`
	Dir     string      `json:"dir"`
	Files   []savedFile `json:"files"`
	Skipped []string    `json:"skipped,omitempty"`
}

func readOnly(title string) *mcp.ToolAnnotations {
	f := false
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &f}
}

func registerTools(s *mcp.Server, mb *mailbox) {
	registerLabelTools(s, mb)
	registerBulkTools(s, mb)
	registerCountTools(s, mb)
	registerFilterTools(s, mb)
	registerDraftTools(s, mb)
	registerTriageTools(s, mb)
	registerClusterModifyTool(s, mb)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_threads",
		Description: "Search Gmail threads with Gmail query syntax. Returns the latest message of each thread (sender, subject, date, snippet).",
		Annotations: readOnly("Search threads"),
	}, mb.searchThreads)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_thread",
		Description: "Read every message of a thread: headers, plain-text body, attachment list.",
		Annotations: readOnly("Read thread"),
	}, mb.getThread)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_message",
		Description: "Read one message: headers, plain-text body, attachment list.",
		Annotations: readOnly("Read message"),
	}, mb.getMessage)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_labels",
		Description: "List Gmail labels (system and user).",
		Annotations: readOnly("List labels"),
	}, mb.listLabels)
	f := false
	mcp.AddTool(s, &mcp.Tool{
		Name: "download_attachments",
		Description: "Save a message's attachments (PDF and FatturaPA XML/P7M by default) under <root>/dest_dir, " +
			"where root names one of the configured download roots. Without root, invoice types go to spese; " +
			"any other mime_types (including [\"*\"]) needs root. Returns the root used and the absolute directory. " +
			"Never overwrites; identical files are reported as already present.",
		Annotations: &mcp.ToolAnnotations{Title: "Download attachments", IdempotentHint: true, DestructiveHint: &f, OpenWorldHint: &f},
	}, mb.downloadAttachments)
}

func summarize(m *gmail.Message, names map[string]string) msgSummary {
	s := msgSummary{
		ID: m.Id, From: header(m, "From"), To: header(m, "To"),
		Subject: header(m, "Subject"), Date: header(m, "Date"), Snippet: snippetText(m),
	}
	for _, id := range m.LabelIds {
		if n, ok := names[id]; ok {
			s.Labels = append(s.Labels, n)
		} else {
			s.Labels = append(s.Labels, id)
		}
	}
	return s
}

func (mb *mailbox) searchThreads(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
	max := in.Max
	if max <= 0 {
		max = 20
	}
	if max > 100 {
		max = 100
	}
	q, err := mb.narrow(ctx, in.Query)
	if err != nil {
		return nil, searchOut{}, err
	}
	call := mb.svc.Users.Threads.List("me").Q(q).MaxResults(int64(max)).Context(ctx)
	if in.PageToken != "" {
		call = call.PageToken(in.PageToken)
	}
	res, err := call.Do()
	if err != nil {
		return nil, searchOut{}, err
	}
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return nil, searchOut{}, err
	}

	out := searchOut{NextPageToken: res.NextPageToken}
	results := make([]*threadSummary, len(res.Threads))
	errs := make([]error, len(res.Threads))
	withheldFlags := make([]bool, len(res.Threads))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, t := range res.Threads {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			get := mb.svc.Users.Threads.Get("me", id).Context(ctx)
			if mb.profile != nil {
				get = get.Format("full") // see mailbox.fetch
			} else {
				get = get.Format("metadata").MetadataHeaders(metaHeaders...)
			}
			th, err := get.Do()
			if err != nil {
				errs[i] = err
				return
			}
			for _, m := range th.Messages {
				if withheld(mb.profile, m, names) {
					withheldFlags[i] = true
					return
				}
			}
			if len(th.Messages) == 0 {
				return
			}
			results[i] = &threadSummary{ThreadID: th.Id, MessageCount: len(th.Messages), Last: summarize(th.Messages[len(th.Messages)-1], names)}
		}(i, t.Id)
	}
	wg.Wait()
	for i := range results {
		if errs[i] != nil {
			return nil, searchOut{}, errs[i]
		}
		if withheldFlags[i] {
			out.Withheld++
			continue
		}
		if results[i] != nil {
			out.Threads = append(out.Threads, *results[i])
		}
	}
	return nil, out, nil
}

func (mb *mailbox) full(ctx context.Context, m *gmail.Message, maxBody int, names map[string]string) fullMessage {
	if maxBody <= 0 {
		maxBody = 20000
	}
	body, cut := truncate(bodyText(m.Payload), maxBody)
	return fullMessage{
		msgSummary: summarize(m, names), Cc: header(m, "Cc"), ThreadID: m.ThreadId,
		Body: body, BodyTruncated: cut, Attachments: attachments(m.Payload),
	}
}

func (mb *mailbox) getMessage(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, fullMessage, error) {
	m, err := mb.svc.Users.Messages.Get("me", in.ID).Format("full").Context(ctx).Do()
	if err != nil {
		return nil, fullMessage{}, err
	}
	ok, err := mb.visible(ctx, m)
	if err != nil {
		return nil, fullMessage{}, err
	}
	if !ok {
		return nil, fullMessage{}, errWithheld
	}
	names, _ := mb.labelNames(ctx, false)
	out := mb.full(ctx, m, in.MaxBodyChars, names)
	if in.IncludeHeaders && m.Payload != nil {
		if anyHeaderDenied(mb.profile, m) {
			return nil, fullMessage{}, errWithheld
		}
		for _, h := range m.Payload.Headers {
			out.Headers = append(out.Headers, [2]string{h.Name, h.Value})
		}
	}
	return nil, out, nil
}

func (mb *mailbox) getThread(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, threadOut, error) {
	th, err := mb.svc.Users.Threads.Get("me", in.ID).Format("full").Context(ctx).Do()
	if err != nil {
		return nil, threadOut{}, err
	}
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return nil, threadOut{}, err
	}
	out := threadOut{ThreadID: th.Id}
	for _, m := range th.Messages {
		if withheld(mb.profile, m, names) {
			return nil, threadOut{}, errWithheld
		}
		out.Messages = append(out.Messages, mb.full(ctx, m, in.MaxBodyChars, names))
	}
	return nil, out, nil
}

func (mb *mailbox) listLabels(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, labelsOut, error) {
	res, err := mb.svc.Users.Labels.List("me").Context(ctx).Do()
	if err != nil {
		return nil, labelsOut{}, err
	}
	var out labelsOut
	for _, l := range res.Labels {
		if mb.profile != nil && labelDenied(mb.profile, l.Name) {
			continue
		}
		out.Labels = append(out.Labels, labelInfo{ID: l.Id, Name: l.Name, Type: l.Type})
	}
	return nil, out, nil
}

// defaultMimes covers invoices: the PDF and the Italian FatturaPA, which is
// an .xml file or a signed .xml.p7m.
var defaultMimes = []string{"application/pdf", "application/xml", "application/pkcs7-mime"}

// effectiveMime trusts the file extension for the formats we care about,
// because senders often label them application/octet-stream or text/xml.
func effectiveMime(filename, declared string) string {
	f := strings.ToLower(filename)
	switch {
	case strings.HasSuffix(f, ".pdf"):
		return "application/pdf"
	case strings.HasSuffix(f, ".xml"):
		return "application/xml"
	case strings.HasSuffix(f, ".p7m"):
		return "application/pkcs7-mime"
	}
	return strings.ToLower(declared)
}

func mimeWanted(want []string, mime string) bool {
	if len(want) == 0 {
		want = defaultMimes
	}
	for _, w := range want {
		if w == "*" || strings.EqualFold(w, mime) {
			return true
		}
	}
	return false
}

func (mb *mailbox) downloadAttachments(ctx context.Context, _ *mcp.CallToolRequest, in downloadIn) (*mcp.CallToolResult, downloadOut, error) {
	rootName, rootPath, err := chooseRoot(mb.roots, in.Root, in.MimeTypes)
	if err != nil {
		return nil, downloadOut{}, err
	}
	dest, err := resolveDest(rootPath, in.DestDir)
	if err != nil {
		return nil, downloadOut{}, err
	}
	m, err := mb.svc.Users.Messages.Get("me", in.MessageID).Format("full").Context(ctx).Do()
	if err != nil {
		return nil, downloadOut{}, err
	}
	ok, err := mb.visible(ctx, m)
	if err != nil {
		return nil, downloadOut{}, err
	}
	if !ok {
		return nil, downloadOut{}, errWithheld
	}
	out := downloadOut{Root: rootName, Dir: dest}
	for _, a := range attachments(m.Payload) {
		mime := effectiveMime(a.Filename, a.MimeType)
		if !mimeWanted(in.MimeTypes, mime) {
			out.Skipped = append(out.Skipped, fmt.Sprintf("%s (%s)", a.Filename, a.MimeType))
			continue
		}
		data := a.inlineData
		if a.attachmentID != "" {
			body, err := mb.svc.Users.Messages.Attachments.Get("me", m.Id, a.attachmentID).Context(ctx).Do()
			if err != nil {
				return nil, out, err
			}
			data = body.Data
		}
		raw, err := decodeB64(data)
		if err != nil {
			return nil, out, fmt.Errorf("%s: %w", a.Filename, err)
		}
		path, sum, existed, err := writeUnique(dest, withExtension(safeFilename(a.Filename), mime), raw)
		if err != nil {
			return nil, out, err
		}
		if !existed {
			auditf("download message=%s root=%s file=%s sha256=%s bytes=%d", m.Id, rootName, path, sum, len(raw))
		}
		out.Files = append(out.Files, savedFile{Path: path, SHA256: sum, Size: len(raw), Existed: existed})
	}
	return nil, out, nil
}
