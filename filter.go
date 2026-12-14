package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/mail"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/unicode/norm"
	"google.golang.org/api/gmail/v1"
)

// Headers that can carry a denied address. Forwarded mail keeps the original
// From, so the forwarding account only shows up in the delivery headers.
var filterHeaders = []string{
	"From", "To", "Cc", "Bcc", "Reply-To", "Sender", "Return-Path",
	"Delivered-To", "X-Forwarded-For", "X-Forwarded-To", "X-Original-To",
	"Resent-From", "Resent-To", "Resent-Cc",
}

// textHeaders are shown to the client, or name the sender, so deny_terms
// covers them besides the address headers.
var textHeaders = []string{"Subject", "List-Id"}

// filterVersion changes when withheld() starts to hide mail that it showed
// before: an index built under the older rules is then refused.
const filterVersion = "2"

// withheld reports whether a message must not be shown under profile p.
// labelNames maps label IDs to display names. It judges what it is given, so
// the message must be in full format (see mailbox.fetch); whatever it cannot
// read counts as denied.
func withheld(p *Profile, m *gmail.Message, labelNames map[string]string) bool {
	if p == nil {
		return false
	}
	for _, id := range m.LabelIds {
		if labelIDDenied(p, id, labelNames) {
			return true
		}
	}
	if m.Payload == nil {
		// Without headers we cannot prove the message is clean.
		return true
	}
	// Gmail HTML-escapes snippets ("l&#39;agenda"), so they are unescaped
	// before matching.
	if textDenied(p, snippetText(m)) {
		return true
	}
	return partWithheld(p, m.Payload)
}

// partWithheld checks one MIME part and everything inside it: an attached
// message has headers and a body of its own.
func partWithheld(p *Profile, part *gmail.MessagePart) bool {
	if part == nil {
		return false
	}
	for _, h := range part.Headers {
		address := isOneOf(h.Name, filterHeaders)
		if address && addressesDenied(p, h.Value) {
			return true
		}
		if (address || isOneOf(h.Name, textHeaders)) && headerTextDenied(p, h.Value) {
			return true
		}
	}
	if textDenied(p, part.Filename) {
		return true
	}
	if len(p.DenyTerms) > 0 && strings.HasPrefix(strings.ToLower(part.MimeType), "text/") && part.Body != nil {
		if part.Body.Data == "" && part.Body.AttachmentId != "" && part.Filename == "" {
			return true // a body too large to come inline: not read, so not clean
		}
		b, err := decodeB64(part.Body.Data)
		if err != nil {
			return true
		}
		body := string(b)
		if !utf8.ValidString(body) {
			// Not UTF-8 as it should be: read it as the common Western charset.
			if d, err := charmap.Windows1252.NewDecoder().String(body); err == nil {
				body += "\n" + d
			}
		}
		// Removing the tags joins words in some messages and splits them in
		// others ("<td>project</td><td>x</td>", "pro<b>ject</b>").
		if textDenied(p, body) || textDenied(p, stripHTML(body)) || textDenied(p, stripHTMLWith(body, " ")) {
			return true
		}
	}
	for _, c := range part.Parts {
		if partWithheld(p, c) {
			return true
		}
	}
	return false
}

// anyHeaderDenied checks every header of a message, for a client that asks
// for the raw ones.
func anyHeaderDenied(p *Profile, m *gmail.Message) bool {
	if p == nil || m.Payload == nil {
		return false
	}
	for _, h := range m.Payload.Headers {
		if headerTextDenied(p, h.Value) || addressesDenied(p, h.Value) {
			return true
		}
	}
	return false
}

func headerTextDenied(p *Profile, v string) bool {
	if len(p.DenyTerms) == 0 {
		return false
	}
	d, ok := decodeWords(v)
	return !ok || textDenied(p, v) || textDenied(p, d)
}

func textDenied(p *Profile, s string) bool {
	if len(p.DenyTerms) == 0 || s == "" {
		return false
	}
	s = normalizeText(s)
	for _, t := range p.DenyTerms {
		if t = normalizeText(t); t != "" && strings.Contains(s, t) {
			return true
		}
	}
	return false
}

// normalizeText makes a term and a text comparable: one Unicode form, lower
// case, no invisible characters, and any run of white space (a wrapped line,
// a no-break space) as one space.
func normalizeText(s string) string {
	s = strings.ToLower(norm.NFKC.String(s))
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.In(r, unicode.Cf, unicode.Cc, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point), r == 0x2800:
			return -1 // soft hyphen, zero-width characters, blank fillers
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

var wordDecoder = mime.WordDecoder{CharsetReader: func(charset string, r io.Reader) (io.Reader, error) {
	enc, err := htmlindex.Get(charset)
	if err != nil {
		return nil, err
	}
	return enc.NewDecoder().Reader(r), nil
}}

// decodeWords decodes RFC 2047 encoded words. ok is false when a charset is
// unknown: the text cannot be read, so it cannot be called clean.
func decodeWords(v string) (text string, ok bool) {
	d, err := wordDecoder.DecodeHeader(v)
	return d, err == nil
}

// snippetText is the snippet as plain text: Gmail returns it HTML-escaped.
func snippetText(m *gmail.Message) string { return html.UnescapeString(m.Snippet) }

func isOneOf(name string, list []string) bool {
	for _, f := range list {
		if strings.EqualFold(name, f) {
			return true
		}
	}
	return false
}

// labelDenied reports whether a label name is denied: "Clients" covers the
// labels nested under it ("Clients/North"), and a denied term in the name of
// a label denies the label.
func labelDenied(p *Profile, name string) bool {
	n := normalizeText(name)
	for _, d := range p.DenyLabels {
		if d = normalizeText(d); n == d || strings.HasPrefix(n, d+"/") {
			return true
		}
	}
	return textDenied(p, name)
}

// unmatchedLabels returns the deny_labels that no label of the mailbox
// matches: a typo there would withhold nothing without a word.
func unmatchedLabels(p *Profile, names map[string]string) []string {
	var out []string
	for _, d := range p.DenyLabels {
		one, found := &Profile{DenyLabels: []string{d}}, false
		for id, n := range names {
			found = found || labelDenied(one, n) || labelDenied(one, id)
		}
		if !found {
			out = append(out, d)
		}
	}
	return out
}

// labelIDDenied judges a label id. A user label whose name is not known yet
// (created after the names were read) counts as denied.
func labelIDDenied(p *Profile, id string, names map[string]string) bool {
	if len(p.DenyLabels) == 0 && len(p.DenyTerms) == 0 {
		return false
	}
	name, known := names[id]
	if !known && strings.HasPrefix(id, "Label_") {
		return true
	}
	return labelDenied(p, name) || labelDenied(p, id)
}

func addressesIn(v string) []string {
	list, err := mail.ParseAddressList(v)
	if err != nil {
		// Unparseable header: take whatever looks like an address.
		return addressTokens(v)
	}
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, strings.ToLower(a.Address))
	}
	return out
}

// addressTokens returns everything that looks like an address, in a display
// name or in a malformed header too.
func addressTokens(v string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(v, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(".!#$%&*+-/=?^_{|}~@", r)
	}) {
		if strings.Contains(f, "@") {
			out = append(out, strings.ToLower(strings.Trim(f, ".")))
		}
	}
	return out
}

func addressesDenied(p *Profile, v string) bool {
	if len(p.DenyAddresses) == 0 {
		return false
	}
	d, ok := decodeWords(v)
	if !ok {
		return true
	}
	for _, a := range append(addressesIn(v), addressTokens(v+"\n"+d)...) {
		if addressDenied(p, a) {
			return true
		}
	}
	return false
}

func addressDenied(p *Profile, addr string) bool {
	at := strings.LastIndex(addr, "@")
	domain := addr[at+1:]
	for _, d := range p.DenyAddresses {
		if strings.HasPrefix(d, "@") {
			// "@example.com" denies the domain and all its subdomains.
			if domain == d[1:] || strings.HasSuffix(domain, "."+d[1:]) {
				return true
			}
		} else if addr == d || canonicalAddress(addr, !strings.Contains(d, "+")) == canonicalAddress(d, false) {
			return true
		}
	}
	return false
}

// canonicalAddress drops the dots that Gmail ignores and, if asked, the +tag:
// those spellings reach the same mailbox. A denied address that has a tag
// means that tag only.
func canonicalAddress(a string, dropTag bool) string {
	at := strings.LastIndex(a, "@")
	if at <= 0 {
		return a
	}
	local, domain := a[:at], a[at+1:]
	if plus := strings.Index(local, "+"); dropTag && plus > 0 {
		local = local[:plus]
	}
	if domain == "gmail.com" || domain == "googlemail.com" {
		local, domain = strings.ReplaceAll(local, ".", ""), "gmail.com"
	}
	return local + "@" + domain
}

// searchSuffix narrows Gmail searches so denied mail is not even listed.
// It is a convenience only; withheld() is the check that counts. names adds
// the labels nested under a denied one.
func searchSuffix(p *Profile, names map[string]string) string {
	if p == nil {
		return ""
	}
	unquote := func(s string) string { return strings.ReplaceAll(s, `"`, "") }
	var b strings.Builder
	for _, a := range p.DenyAddresses {
		term := strings.TrimPrefix(a, "@")
		for _, op := range []string{"from", "to", "cc", "bcc", "deliveredto"} {
			b.WriteString(" -" + op + ":" + term)
		}
	}
	labels := append([]string{}, p.DenyLabels...)
	for _, n := range names {
		if labelDenied(p, n) && !isOneOf(n, p.DenyLabels) {
			labels = append(labels, n)
		}
	}
	sort.Strings(labels)
	for _, l := range labels {
		b.WriteString(` -label:"` + unquote(l) + `"`)
	}
	for _, t := range p.DenyTerms {
		b.WriteString(` -"` + unquote(t) + `"`)
	}
	return b.String()
}

// narrowQuery puts the client's query in parentheses before the exclusions.
// Gmail's OR joins the two terms next to it: an OR left at the end of the
// query would take the first exclusion as its other side.
func narrowQuery(q, suffix string) (string, error) {
	if suffix == "" {
		return q, nil
	}
	if strings.TrimSpace(q) == "" {
		return strings.TrimSpace(suffix), nil
	}
	if err := checkQuery(q); err != nil {
		return "", err
	}
	return "(" + q + ")" + suffix, nil
}

// checkQuery refuses a query that would not stay inside parentheses.
func checkQuery(q string) error {
	var stack []rune
	var word strings.Builder
	last := "" // last token, "(" for an open group
	endWord := func() error {
		if word.Len() == 0 {
			return nil
		}
		w := word.String()
		word.Reset()
		if isOperator(w) && (last == "" || last == "(" || isOperator(last)) {
			return fmt.Errorf("the query has %s with nothing before it", w)
		}
		last = w
		return nil
	}
	closing := func() error {
		if isOperator(last) || last == "-" || strings.HasSuffix(last, ":") {
			return fmt.Errorf("the query has %q with nothing after it", last)
		}
		return nil
	}
	quoted := false
	for _, r := range q {
		if quoted {
			word.WriteRune(r)
			if quoted = r != '"'; !quoted {
				if err := endWord(); err != nil {
					return err
				}
			}
			continue
		}
		switch r {
		case '"':
			quoted = true
			word.WriteRune(r)
		case '“', '”', '„':
			return errors.New(`the query has typographic quotes: use "`)
		case '|':
			if err := endWord(); err != nil {
				return err
			}
			word.WriteRune(r)
			if err := endWord(); err != nil {
				return err
			}
		case '(', '{':
			if err := endWord(); err != nil {
				return err
			}
			stack = append(stack, r)
			last = "("
		case ')', '}':
			if err := endWord(); err != nil {
				return err
			}
			open := map[rune]rune{')': '(', '}': '{'}[r]
			if len(stack) == 0 || stack[len(stack)-1] != open {
				return fmt.Errorf("the query has an unmatched %c", r)
			}
			if err := closing(); err != nil {
				return err
			}
			stack = stack[:len(stack)-1]
			last = ")"
		default:
			if unicode.IsSpace(r) {
				if err := endWord(); err != nil {
					return err
				}
				continue
			}
			word.WriteRune(r)
		}
	}
	if quoted {
		return errors.New("the query has an unclosed quote")
	}
	if err := endWord(); err != nil {
		return err
	}
	if len(stack) > 0 {
		return fmt.Errorf("the query has an unclosed %c", stack[len(stack)-1])
	}
	return closing()
}

func isOperator(w string) bool { return w == "OR" || w == "AND" || w == "|" }

// rules identifies what a profile withholds, so that an index built under
// other rules is recognised.
func (p *Profile) rules() string {
	b, _ := json.Marshal([]any{filterVersion, p.DenyAddresses, p.DenyLabels, p.DenyTerms})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
