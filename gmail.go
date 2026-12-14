package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/gmail/v1"
)

// mailbox wraps the Gmail service with the active profile. Every method that
// returns message content checks withheld() before returning it.
type mailbox struct {
	svc         *gmail.Service
	profile     *Profile
	profileName string
	roots       map[string]string // download root name -> absolute path

	mu       sync.Mutex
	labels   map[string]string // id -> name
	labelsAt time.Time

	pendingMu sync.Mutex
	pending   map[string]*pendingBulk // confirm_token -> preview

	ixMu sync.Mutex
	ix   *index // opened on first use, one file per profile
}

// labelTTL bounds how long a restricted profile trusts the label names it
// has: a label renamed in Gmail changes what is withheld.
const labelTTL = time.Minute

var errWithheld = errors.New("withheld by the active l0-mail profile")

func (mb *mailbox) labelNames(ctx context.Context, refresh bool) (map[string]string, error) {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	stale := mb.profile != nil && time.Since(mb.labelsAt) > labelTTL
	if mb.labels != nil && !refresh && !stale {
		return mb.labels, nil
	}
	res, err := mb.svc.Users.Labels.List("me").Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(res.Labels))
	for _, l := range res.Labels {
		m[l.Id] = l.Name
	}
	if mb.labels == nil && mb.profile != nil {
		for _, d := range unmatchedLabels(mb.profile, m) {
			auditf("profile %s: deny_labels %q matches no label", mb.profileName, d)
			fmt.Fprintf(os.Stderr, "l0-mail: profile %s: deny_labels %q matches no label in this mailbox\n", mb.profileName, d)
		}
	}
	mb.labels, mb.labelsAt = m, time.Now()
	return m, nil
}

// fetch reads one message for display or for a check. Under a restricted
// profile it is always the full message, because withheld() has to see the
// body, the file names and the attached messages; Gmail charges the same
// quota for both formats. The full profile needs the headers only.
func (mb *mailbox) fetch(ctx context.Context, id string, headers []string) (*gmail.Message, error) {
	call := mb.svc.Users.Messages.Get("me", id).Context(ctx)
	if mb.profile != nil {
		return call.Format("full").Do()
	}
	return call.Format("metadata").MetadataHeaders(headers...).Do()
}

// narrow adds the exclusions of the active profile to a search.
func (mb *mailbox) narrow(ctx context.Context, q string) (string, error) {
	if mb.profile == nil {
		return q, nil
	}
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return "", err
	}
	return narrowQuery(q, searchSuffix(mb.profile, names))
}

func (mb *mailbox) visible(ctx context.Context, m *gmail.Message) (bool, error) {
	if mb.profile == nil {
		return true, nil
	}
	names, err := mb.labelNames(ctx, false)
	if err != nil {
		return false, err
	}
	return !withheld(mb.profile, m, names), nil
}

func header(m *gmail.Message, name string) string {
	if m.Payload == nil {
		return ""
	}
	for _, h := range m.Payload.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

func decodeB64(s string) ([]byte, error) {
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(s)
}

// bodyText returns the text/plain part, or a tag-stripped text/html part,
// with LF line ends (mail bodies arrive with CRLF).
func bodyText(p *gmail.MessagePart) string {
	return strings.ReplaceAll(rawBodyText(p), "\r\n", "\n")
}

func rawBodyText(p *gmail.MessagePart) string {
	var plain, htm string
	var walk func(*gmail.MessagePart)
	walk = func(p *gmail.MessagePart) {
		if p == nil {
			return
		}
		if p.Filename == "" && p.Body != nil && p.Body.Data != "" {
			b, err := decodeB64(p.Body.Data)
			if err == nil {
				switch {
				case strings.HasPrefix(p.MimeType, "text/plain") && plain == "":
					plain = string(b)
				case strings.HasPrefix(p.MimeType, "text/html") && htm == "":
					htm = string(b)
				}
			}
		}
		for _, c := range p.Parts {
			walk(c)
		}
	}
	walk(p)
	if strings.TrimSpace(plain) != "" {
		return plain
	}
	return stripHTML(htm)
}

var (
	reScript = regexp.MustCompile(`(?is)<(script|style|head)[^>]*>.*?</(script|style|head)>`)
	reBreak  = regexp.MustCompile(`(?i)<(br|/p|/div|/tr|/li|/h[1-6])[^>]*>`)
	reTag    = regexp.MustCompile(`(?s)<[^>]+>`)
	reBlank  = regexp.MustCompile(`\n[ \t\r\n]*\n`)
	reSpace  = regexp.MustCompile(`[ \t]+`)
)

func stripHTML(s string) string { return stripHTMLWith(s, "") }

// stripHTMLWith puts sep where a tag was.
func stripHTMLWith(s, sep string) string {
	s = reScript.ReplaceAllString(s, "")
	s = reBreak.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, sep)
	s = html.UnescapeString(s)
	s = reSpace.ReplaceAllString(s, " ")
	s = reBlank.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

type attachmentRef struct {
	Filename     string `json:"filename"`
	MimeType     string `json:"mime_type"`
	Size         int64  `json:"size"`
	attachmentID string
	inlineData   string
}

func attachments(p *gmail.MessagePart) []attachmentRef {
	var out []attachmentRef
	var walk func(*gmail.MessagePart)
	walk = func(p *gmail.MessagePart) {
		if p == nil {
			return
		}
		if p.Filename != "" && p.Body != nil {
			out = append(out, attachmentRef{
				Filename: p.Filename, MimeType: p.MimeType, Size: p.Body.Size,
				attachmentID: p.Body.AttachmentId, inlineData: p.Body.Data,
			})
		}
		for _, c := range p.Parts {
			walk(c)
		}
	}
	walk(p)
	return out
}

func truncate(s string, n int) (string, bool) {
	if n <= 0 || len(s) <= n {
		return s, false
	}
	// Cut on a rune boundary.
	for n > 0 && !isRuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
