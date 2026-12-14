package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// The Gmail OAuth scopes cannot express "drafts but never send": gmail.compose
// and gmail.modify both allow messages.send. The guarantee therefore lives
// here, below the Gmail client: every outgoing request must match an
// allowlist entry or it never leaves the process. Nothing is allowed by
// default; adding a tool that needs a new endpoint means adding a rule here
// and a case to guard_test.go.

type rule struct {
	method string
	host   string
	path   *regexp.Regexp
}

const gmailUser = `^/gmail/v1/users/me`

// Gmail message and thread ids are hex; draft ids are "r" followed by an
// optionally negative number. Keeping the id patterns this narrow means a
// path segment like "send" can never pass as an id.
const (
	hexID   = `[0-9a-fA-F]+`
	draftID = `r-?[0-9]+`
)

var readRules = []rule{
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/profile$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/labels(/[A-Za-z0-9_-]+)?$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/messages$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/messages/` + hexID + `$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/messages/` + hexID + `/attachments/[A-Za-z0-9_-]+$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/threads$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/threads/` + hexID + `$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/history$`)},
	// Token refresh.
	{"POST", "oauth2.googleapis.com", regexp.MustCompile(`^/token$`)},
}

// writeRules are the v0.2 write tier: labels and drafts. Sending, deleting,
// trashing, importing, inserting and every settings endpoint stay outside.
var writeRules = []rule{
	{"POST", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/labels$`)},
	{"POST", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/messages/` + hexID + `/modify$`)},
	{"POST", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/messages/batchModify$`)},
	{"POST", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/threads/` + hexID + `/modify$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/drafts$`)},
	{"POST", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/drafts$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/drafts/` + draftID + `$`)},
	{"PUT", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/drafts/` + draftID + `$`)},
}

// filterRules are the v0.3 tier: read and create Gmail filters. Filter
// removal and every other settings endpoint (forwarding, sendAs,
// delegates, auto-forwarding, IMAP/POP) stay outside. A created filter is
// also inspected by checkFilterBody.
var filterRules = []rule{
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/settings/filters$`)},
	{"GET", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/settings/filters/[A-Za-z0-9_-]+$`)},
	{"POST", "gmail.googleapis.com", regexp.MustCompile(gmailUser + `/settings/filters$`)},
}

var filterCreatePath = regexp.MustCompile(gmailUser + `/settings/filters$`)

// modifyPath matches the endpoints that change the labels of messages.
var modifyPath = regexp.MustCompile(gmailUser + `/(messages/batchModify|(messages|threads)/` + hexID + `/modify)$`)

// strictObject decodes one JSON object and nothing else. A repeated key is
// refused, because two parsers can disagree on which value counts.
func strictObject(body []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil {
		return nil, err
	} else if t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := t.(string)
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("repeated key %q", k)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the JSON object")
	}
	return out, nil
}

// checkLabelIDs refuses a list that names a label l0-mail must not touch.
func checkLabelIDs(key string, v json.RawMessage) error {
	var ids []string
	if err := json.Unmarshal(v, &ids); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	for _, id := range ids {
		if forbiddenLabels[strings.ToUpper(id)] {
			return fmt.Errorf("%s %s is not allowed", key, id)
		}
	}
	return nil
}

// checkModifyBody refuses a label change that moves mail to or from Trash or
// Spam. The tools refuse those labels too; this is the check that a mistake
// in a tool cannot get past.
func checkModifyBody(body []byte) error {
	f, err := strictObject(body)
	if err != nil {
		return fmt.Errorf("unreadable label change: %w", err)
	}
	for k, v := range f {
		switch k {
		case "ids":
		case "addLabelIds", "removeLabelIds":
			if err := checkLabelIDs(k, v); err != nil {
				return err
			}
		default:
			return fmt.Errorf("label change field %q is not allowed", k)
		}
	}
	return nil
}

var draftPath = regexp.MustCompile(gmailUser + `/drafts(/` + draftID + `)?$`)

// checkDraftBody lets a draft carry its text and its thread, nothing else:
// labelIds would be a way to set TRASH.
func checkDraftBody(body []byte) error {
	d, err := strictObject(body)
	if err != nil {
		return fmt.Errorf("unreadable draft: %w", err)
	}
	for k := range d {
		if k != "id" && k != "message" {
			return fmt.Errorf("draft field %q is not allowed", k)
		}
	}
	m, err := strictObject(d["message"])
	if err != nil {
		return fmt.Errorf("unreadable draft message: %w", err)
	}
	for k := range m {
		if k != "raw" && k != "threadId" {
			return fmt.Errorf("draft message field %q is not allowed", k)
		}
	}
	return nil
}

// checkFilterBody refuses a filter that forwards mail or moves it towards
// deletion. Unknown fields are refused too: a future API field must be
// reviewed before it can pass.
func checkFilterBody(body []byte) error {
	f, err := strictObject(body)
	if err != nil {
		return fmt.Errorf("unreadable filter body: %w", err)
	}
	for k := range f {
		if k != "criteria" && k != "action" {
			return fmt.Errorf("filter field %q is not allowed", k)
		}
	}
	if f["action"] == nil {
		return errors.New("filter without an action")
	}
	action, err := strictObject(f["action"])
	if err != nil {
		return fmt.Errorf("unreadable filter action: %w", err)
	}
	for k, v := range action {
		switch k {
		case "addLabelIds", "removeLabelIds":
			if err := checkLabelIDs("filter action "+k, v); err != nil {
				return err
			}
		default:
			// "forward" lands here, as does anything Gmail adds later.
			return fmt.Errorf("filter action %q is not allowed", k)
		}
	}
	return nil
}

// ErrBlocked is returned for any request outside the allowlist.
type ErrBlocked struct {
	Method, URL string
}

func (e *ErrBlocked) Error() string {
	return fmt.Sprintf("l0-mail guard: blocked %s %s (not in allowlist)", e.Method, e.URL)
}

type guardTransport struct {
	rules []rule
	next  http.RoundTripper
}

func newGuard(next http.RoundTripper) *guardTransport {
	if next == nil {
		next = http.DefaultTransport
	}
	rules := append(append([]rule{}, readRules...), writeRules...)
	return &guardTransport{rules: append(rules, filterRules...), next: next}
}

// overrideHeaders ask a server to treat the request as another method.
var overrideHeaders = []string{"X-HTTP-Method-Override", "X-HTTP-Method", "X-Method-Override"}

func (g *guardTransport) allowed(r *http.Request) bool {
	// What is checked must be what is sent: Opaque replaces the path on the
	// wire, and Host replaces the host that Google sees.
	if r.URL.Scheme != "https" || r.URL.Opaque != "" || r.URL.User != nil || (r.Host != "" && r.Host != r.URL.Host) {
		return false
	}
	for k := range r.Header {
		if isOneOf(k, overrideHeaders) {
			return false
		}
	}
	for _, ru := range g.rules {
		if r.Method == ru.method && r.URL.Host == ru.host && ru.path.MatchString(r.URL.Path) {
			return true
		}
	}
	return false
}

// bodyCheck returns the check for the body of an allowed request, or nil.
func bodyCheck(r *http.Request) func([]byte) error {
	switch {
	case (r.Method == "POST" || r.Method == "PUT") && draftPath.MatchString(r.URL.Path):
		return checkDraftBody
	case r.Method != "POST":
		return nil
	case filterCreatePath.MatchString(r.URL.Path):
		return checkFilterBody
	case modifyPath.MatchString(r.URL.Path):
		return checkModifyBody
	}
	return nil
}

func (g *guardTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !g.allowed(r) {
		auditf("blocked %s %s", r.Method, r.URL.Redacted())
		return nil, &ErrBlocked{Method: r.Method, URL: r.URL.Redacted()}
	}
	if check := bodyCheck(r); check != nil {
		var body []byte
		if r.Body != nil {
			b, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil {
				return nil, err
			}
			body = b
		}
		if err := check(body); err != nil {
			auditf("blocked %s %s: %v", r.Method, r.URL.Path, err)
			return nil, &ErrBlocked{Method: r.Method, URL: r.URL.Redacted() + " (" + err.Error() + ")"}
		}
		// The bytes that were checked are the ones sent.
		r = r.Clone(r.Context())
		r.Body = io.NopCloser(bytes.NewReader(body))
		// A transport retry reads the body again from here.
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		r.ContentLength = int64(len(body))
	}
	return g.next.RoundTrip(r)
}
