package main

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type okTransport struct{ calls int }

func (o *okTransport) RoundTrip(*http.Request) (*http.Response, error) {
	o.calls++
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

const api = "https://gmail.googleapis.com/gmail/v1/users/me"

func TestGuardBlocksEverySendAndDestructivePath(t *testing.T) {
	blocked := []struct{ method, url string }{
		{"POST", api + "/messages/send"},
		{"POST", api + "/drafts/send"},
		{"POST", "https://gmail.googleapis.com/upload/gmail/v1/users/me/messages/send?uploadType=multipart"},
		{"POST", "https://gmail.googleapis.com/upload/gmail/v1/users/me/drafts/send?uploadType=multipart"},
		{"POST", api + "/messages/import"},
		{"POST", api + "/messages"}, // insert
		{"DELETE", api + "/messages/18f0abc"},
		{"POST", api + "/messages/batchDelete"},
		{"POST", api + "/messages/18f0abc/trash"},
		{"DELETE", api + "/threads/18f0abc"},
		{"POST", api + "/settings/forwardingAddresses"},
		{"PUT", api + "/settings/autoForwarding"},
		{"GET", api + "/settings/delegates"},
		{"GET", "http://gmail.googleapis.com/gmail/v1/users/me/messages"}, // plain http
		{"GET", "https://evil.example/gmail/v1/users/me/messages"},
		{"GET", api + "/messages/18f0abc/../send"},
		{"POST", api + "/messages/18f0abc/untrash"},
		{"POST", api + "/threads/18f0abc/trash"},
		{"POST", api + "/threads/18f0abc/untrash"},
		{"DELETE", api + "/drafts/r-123456"},
		{"PUT", api + "/drafts/send"},
		{"GET", api + "/drafts/send"},
		{"POST", api + "/drafts/r123"},
		{"DELETE", api + "/labels/Label_1"},
		{"POST", api + "/messages/send/modify"},
		{"POST", api + "/messages/batchModify/extra"},
		{"POST", api + "/settings/sendAs"},
		{"DELETE", api + "/settings/filters/ANe1Bmj"},
		{"PUT", api + "/settings/filters/ANe1Bmj"},
		{"GET", api + "/settings/forwardingAddresses"},
		{"POST", api + "/settings/forwardingAddresses"},
		{"PUT", api + "/settings/imap"},
		{"PUT", api + "/settings/pop"},
		{"PUT", api + "/settings/vacation"},
		{"POST", api + "/watch"},
		{"POST", api + "/stop"},
		{"POST", "https://gmail.googleapis.com/upload/gmail/v1/users/me/drafts?uploadType=multipart"},
		{"PUT", "https://gmail.googleapis.com/upload/gmail/v1/users/me/drafts/r-1?uploadType=multipart"},
	}
	for _, c := range blocked {
		next := &okTransport{}
		g := newGuard(next)
		req, err := http.NewRequest(c.method, c.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = g.RoundTrip(req)
		var eb *ErrBlocked
		if !errors.As(err, &eb) {
			t.Errorf("%s %s: expected block, got err=%v", c.method, c.url, err)
		}
		if next.calls != 0 {
			t.Errorf("%s %s: request reached the network", c.method, c.url)
		}
	}
}

func TestGuardAllowsReadPaths(t *testing.T) {
	allowed := []struct{ method, url string }{
		{"GET", api + "/profile"},
		{"GET", api + "/labels"},
		{"GET", api + "/messages?q=from%3Ahosting"},
		{"GET", api + "/messages/18f0abc?format=full"},
		{"GET", api + "/messages/18f0abc/attachments/ANGjdJ_x-y"},
		{"GET", api + "/threads?q=x"},
		{"GET", api + "/threads/18f0abc"},
		{"POST", "https://oauth2.googleapis.com/token"},
		{"POST", api + "/labels"},
		{"GET", api + "/drafts"},
		{"GET", api + "/drafts/r-1234567890"},
		{"GET", api + "/settings/filters"},
		{"GET", api + "/settings/filters/ANe1Bmj"},
	}
	for _, c := range allowed {
		next := &okTransport{}
		req, _ := http.NewRequest(c.method, c.url, nil)
		if _, err := newGuard(next).RoundTrip(req); err != nil {
			t.Errorf("%s %s: unexpected block: %v", c.method, c.url, err)
		}
		if next.calls != 1 {
			t.Errorf("%s %s: request did not reach the network", c.method, c.url)
		}
	}
}

func TestGuardInspectsFilterBodies(t *testing.T) {
	cases := []struct {
		body string
		ok   bool
	}{
		{`{"criteria":{"from":"notifications@github.com"},"action":{"addLabelIds":["Label_2"],"removeLabelIds":["INBOX","UNREAD"]}}`, true},
		{`{"criteria":{"from":"x@y.z"},"action":{"forward":"attacker@example.com"}}`, false},
		{`{"criteria":{"from":"x@y.z"},"action":{"addLabelIds":["Label_1"],"forward":"a@b.c"}}`, false},
		{`{"criteria":{"from":"x@y.z"},"action":{"addLabelIds":["TRASH"]}}`, false},
		{`{"criteria":{"from":"x@y.z"},"action":{"addLabelIds":["spam"]}}`, false},
		{`{"criteria":{"from":"x@y.z"},"action":{"someFutureAction":true}}`, false},
		{`not json`, false},
	}
	for _, c := range cases {
		next := &okTransport{}
		req, _ := http.NewRequest("POST", api+"/settings/filters", strings.NewReader(c.body))
		_, err := newGuard(next).RoundTrip(req)
		if c.ok && (err != nil || next.calls != 1) {
			t.Errorf("%s: should pass, err=%v", c.body, err)
		}
		if !c.ok && (err == nil || next.calls != 0) {
			t.Errorf("%s: should be blocked before the network", c.body)
		}
	}
}

func TestGuardInspectsLabelChanges(t *testing.T) {
	paths := []string{"/messages/batchModify", "/messages/18f0abc/modify", "/threads/18f0abc/modify"}
	cases := []struct {
		body string
		ok   bool
	}{
		{`{"ids":["18f0abc"],"addLabelIds":["Label_1"],"removeLabelIds":["INBOX"]}`, true},
		{`{"addLabelIds":["TRASH"]}`, false},
		{`{"addLabelIds":["Label_1","spam"]}`, false},
		{`{"removeLabelIds":["TRASH"]}`, false},
		{`{"addLabelIds":["TRASH"],"addLabelIds":["Label_1"]}`, false},
		{`{"AddLabelIds":["TRASH"]}`, false},
		{`{"addLabelIds":["Label_1"]}{"addLabelIds":["TRASH"]}`, false},
		{`{"addLabelIds":"TRASH"}`, false},
		{`[]`, false},
		{``, false},
	}
	for _, p := range paths {
		for _, c := range cases {
			next := &okTransport{}
			req, _ := http.NewRequest("POST", api+p, strings.NewReader(c.body))
			_, err := newGuard(next).RoundTrip(req)
			if (err == nil) != c.ok || (next.calls == 1) != c.ok {
				t.Errorf("%s %s: reached=%d err=%v, want ok=%v", p, c.body, next.calls, err, c.ok)
			}
		}
	}
}

func TestGuardRefusesAmbiguousFilters(t *testing.T) {
	for _, body := range []string{
		`{"action":{"forward":"x@y.example"},"action":{"addLabelIds":["L"]}}`,
		`{"action":{"addLabelIds":["L"]},"Action":{"forward":"x@y.example"}}`,
		`{"action":{"addLabelIds":["L"]}}{"action":{"forward":"x@y.example"}}`,
		`{"action":{"addLabelIds":["L"]},"forward":"x@y.example"}`,
		`{"action":{"addLabelIds":["TRASH"],"addLabelIds":["L"]}}`,
		`{"criteria":{"from":"x@y.example"}}`,
		`{"action":null}`,
	} {
		next := &okTransport{}
		req, _ := http.NewRequest("POST", api+"/settings/filters", strings.NewReader(body))
		if _, err := newGuard(next).RoundTrip(req); err == nil || next.calls != 0 {
			t.Errorf("%s: should be blocked before the network", body)
		}
	}
}

// The request that is checked must be the request that is sent.
func TestGuardChecksWhatIsSent(t *testing.T) {
	cases := map[string]func(*http.Request){
		"opaque URL":      func(r *http.Request) { r.URL.Opaque = "//gmail.googleapis.com/gmail/v1/users/me/messages/send" },
		"other Host":      func(r *http.Request) { r.Host = "evil.example" },
		"user in the URL": func(r *http.Request) { r.URL.User = url.User("x") },
		"method override": func(r *http.Request) { r.Header.Set("X-HTTP-Method-Override", "DELETE") },
		"raw header key":  func(r *http.Request) { r.Header["x-http-method-override"] = []string{"DELETE"} },
	}
	for name, change := range cases {
		next := &okTransport{}
		req, _ := http.NewRequest("PUT", api+"/drafts/r1", strings.NewReader(`{"message":{"raw":"eA=="}}`))
		change(req)
		if _, err := newGuard(next).RoundTrip(req); err == nil || next.calls != 0 {
			t.Errorf("%s: should be blocked before the network", name)
		}
	}
}

func TestGuardInspectsDrafts(t *testing.T) {
	for body, ok := range map[string]bool{
		`{"id":"r1","message":{"raw":"eA==","threadId":"18f0abc"}}`: true,
		`{"message":{"raw":"eA==","labelIds":["TRASH"]}}`:           false,
		`{"message":{"raw":"eA=="},"send":true}`:                    false,
		`{"message":{"raw":"eA=="}}{}`:                              false,
		`{}`:                                                        false,
	} {
		for _, c := range [][2]string{{"POST", "/drafts"}, {"PUT", "/drafts/r1"}} {
			next := &okTransport{}
			req, _ := http.NewRequest(c[0], api+c[1], strings.NewReader(body))
			if _, err := newGuard(next).RoundTrip(req); (err == nil) != ok || (next.calls == 1) != ok {
				t.Errorf("%s %s: reached=%d err=%v, want ok=%v", c[0], body, next.calls, err, ok)
			}
		}
	}
}

type bodyTransport struct{ first, again string }

func (b *bodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	x, _ := io.ReadAll(r.Body)
	b.first = string(x)
	rc, _ := r.GetBody()
	x, _ = io.ReadAll(rc)
	b.again = string(x)
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

// A transport that retries must send the bytes that were checked.
func TestGuardRetrySendsTheCheckedBody(t *testing.T) {
	const good = `{"addLabelIds":["Label_1"]}`
	req, _ := http.NewRequest("POST", api+"/messages/batchModify", strings.NewReader(good))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(`{"addLabelIds":["TRASH"]}`)), nil
	}
	next := &bodyTransport{}
	if _, err := newGuard(next).RoundTrip(req); err != nil || next.first != good || next.again != good {
		t.Errorf("sent %q, then %q, err=%v", next.first, next.again, err)
	}
}
