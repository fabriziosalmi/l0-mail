package main

import (
	"bytes"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// retryTransport retries requests Gmail rejected for rate or quota reasons
// (429, or 403 with a rate/quota reason). A rejected request was not
// executed, so retrying a POST is safe. It sits above the guard, so a
// retried request is checked again.
type retryTransport struct {
	next  http.RoundTripper
	waits []time.Duration
	sleep func(time.Duration)
}

func newRetry(next http.RoundTripper) *retryTransport {
	return &retryTransport{
		next:  next,
		waits: []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second},
		sleep: time.Sleep,
	}
}

func (t *retryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return nil, err
		}
		body = b
	}
	for attempt := 0; ; attempt++ {
		if body != nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		resp, err := t.next.RoundTrip(r)
		if err != nil || attempt >= len(t.waits) || !rateLimited(resp) {
			return resp, err
		}
		reason := limitReason(resp)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		auditf("rate limited (%d %s) %s %s, retry %d in %s", resp.StatusCode, reason, r.Method, r.URL.Path, attempt+1, t.waits[attempt])
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		default:
		}
		t.sleep(t.waits[attempt])
	}
}

func rateLimited(resp *http.Response) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	s := string(b)
	return strings.Contains(s, "rateLimitExceeded") || strings.Contains(s, "userRateLimitExceeded") ||
		strings.Contains(s, "Quota exceeded") || strings.Contains(s, "RATE_LIMIT_EXCEEDED")
}

var (
	reReason  = regexp.MustCompile(`"reason":\s*"([A-Za-z]+)"`)
	reMessage = regexp.MustCompile(`"message":\s*"([^"]{1,200})`)
)

// limitReason names which Gmail limit was hit (rateLimitExceeded,
// userRateLimitExceeded, ...), for the audit log. It only reads a body
// rateLimited already buffered.
func limitReason(resp *http.Response) string {
	if resp.StatusCode != http.StatusForbidden {
		return "429"
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body = io.NopCloser(bytes.NewReader(b))
	reason := "unknown"
	if m := reReason.FindSubmatch(b); m != nil {
		reason = string(m[1])
	}
	if m := reMessage.FindSubmatch(b); m != nil {
		reason += ": " + string(m[1])
	}
	return reason
}
