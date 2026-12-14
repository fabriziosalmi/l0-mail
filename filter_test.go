package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/api/gmail/v1"
)

func TestMain(m *testing.M) {
	dir, _ := os.MkdirTemp("", "l0-mail-test")
	os.Setenv("L0_MAIL_AUDIT", filepath.Join(dir, "audit.log"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func msg(labels []string, headers map[string]string) *gmail.Message {
	m := &gmail.Message{LabelIds: labels, Payload: &gmail.MessagePart{}}
	for k, v := range headers {
		m.Payload.Headers = append(m.Payload.Headers, &gmail.MessagePartHeader{Name: k, Value: v})
	}
	return m
}

// Gmail HTML-escapes snippets; a term with an apostrophe or & must still
// match.
func TestDenyTermMatchesEscapedSnippet(t *testing.T) {
	p := &Profile{DenyTerms: []string{"l'azienda", "r&d"}}
	for _, snip := range []string{"report per l&#39;azienda cliente", "budget R&amp;D 2026"} {
		m := msg(nil, map[string]string{"From": "a@example.com"})
		m.Snippet = snip
		if !withheld(p, m, nil) {
			t.Errorf("snippet %q not withheld", snip)
		}
	}
	m := msg(nil, map[string]string{"From": "a@example.com"})
	m.Snippet = "l&#39;agenda"
	if withheld(p, m, nil) || summarize(m, nil).Snippet != "l'agenda" {
		t.Errorf("snippet %q: withheld or not unescaped", summarize(m, nil).Snippet)
	}
}

func withBody(m *gmail.Message, body string) *gmail.Message {
	m.Payload.MimeType = "text/plain"
	m.Payload.Body = &gmail.MessagePartBody{Data: base64.URLEncoding.EncodeToString([]byte(body))}
	return m
}

func withSnippet(m *gmail.Message, s string) *gmail.Message {
	m.Snippet = s
	return m
}

func TestSearchSuffixExcludesTerms(t *testing.T) {
	got := searchSuffix(&Profile{DenyTerms: []string{"projectx", `bad"quote`}}, nil)
	if !strings.Contains(got, ` -"projectx"`) || !strings.Contains(got, ` -"badquote"`) {
		t.Errorf("suffix %q", got)
	}
}

func TestWithheld(t *testing.T) {
	p := &Profile{DenyAddresses: []string{"boss@freemail.example", "@clientco.example"}, DenyLabels: []string{"Clients"}, DenyTerms: []string{"projectx", "clientco"}}
	names := map[string]string{"Label_7": "Clients"}
	cases := []struct {
		name string
		m    *gmail.Message
		want bool
	}{
		{"clean", msg([]string{"INBOX"}, map[string]string{"From": "Hosting <billing@hosting.example>", "To": "me@example.com"}), false},
		{"forwarded via delivery header", msg(nil, map[string]string{"From": "someone@other.example", "X-Forwarded-For": "boss@freemail.example me@example.com"}), true},
		{"domain in cc", msg(nil, map[string]string{"From": "a@vendor.example", "Cc": "Ufficio <amm@clientco.example>"}), true},
		{"case insensitive", msg(nil, map[string]string{"From": "Boss@Freemail.example"}), true},
		{"denied label", msg([]string{"Label_7"}, map[string]string{"From": "a@vendor.example"}), true},
		{"malformed header", msg(nil, map[string]string{"To": "broken;; boss@freemail.example,,"}), true},
		{"no payload fails closed", &gmail.Message{}, true},
		{"subdomain", msg(nil, map[string]string{"From": "a@mail.clientco.example"}), true},
		{"term in subject", msg(nil, map[string]string{"From": "me@example.com", "Subject": "[ProjectX] build report"}), true},
		{"term in body", withBody(msg(nil, map[string]string{"From": "info@vendor.example", "Subject": "Notice"}), "Dear CLIENTCO team"), true},
		{"term in snippet", withSnippet(msg(nil, map[string]string{"From": "reports@vendor.example", "Subject": "Report"}), "Weekly numbers for Clientco"), true},
		{"term in an address", msg(nil, map[string]string{"From": "x@notclientco.example.org"}), true},
	}
	for _, c := range cases {
		if got := withheld(p, c.m, names); got != c.want {
			t.Errorf("%s: withheld=%v want %v", c.name, got, c.want)
		}
	}
	onlyDomain := &Profile{DenyAddresses: []string{"@clientco.example"}}
	if withheld(onlyDomain, msg(nil, map[string]string{"From": "x@notclientco.example, y@clientco.example.org"}), nil) {
		t.Error("a lookalike domain is not the denied one")
	}
	if withheld(nil, cases[1].m, names) {
		t.Error("full profile must not filter")
	}
}

func TestEmptyRestrictedProfileRefused(t *testing.T) {
	c := &Config{Profiles: map[string]Profile{"restricted": {}}}
	if _, err := c.resolveProfile("restricted"); err == nil {
		t.Fatal("empty restricted profile must be refused")
	}
	if _, err := c.resolveProfile("missing"); err == nil {
		t.Fatal("unknown profile must be refused")
	}
	if p, err := c.resolveProfile("full"); err != nil || p != nil {
		t.Fatal("full profile resolves to no filter")
	}
}
