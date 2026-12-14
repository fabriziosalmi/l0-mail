package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/gmail/v1"
)

// gmail.modify covers reading, labels and drafts, but also sending: no Gmail
// scope separates drafts from send. guard.go is what keeps send out.
// gmail.settings.basic is for filters (v0.3); forwarding needs
// settings.sharing, which is never requested.
var scopes = []string{gmail.GmailModifyScope, gmail.GmailSettingsBasicScope}

const (
	kcClient = "oauth-client"
	kcToken  = "token"
)

// cmdAuth imports the OAuth client JSON into the keychain (when given) and
// runs the loopback consent flow with PKCE.
func cmdAuth(ctx context.Context, clientFile string) error {
	if clientFile != "" {
		b, err := os.ReadFile(clientFile)
		if err != nil {
			return err
		}
		if _, err := google.ConfigFromJSON(b, scopes...); err != nil {
			return fmt.Errorf("%s is not a Google OAuth client JSON: %w", clientFile, err)
		}
		if err := keychainSet(kcClient, b); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "OAuth client stored in keychain. You can delete %s now.\n", clientFile)
	}
	cfg, err := oauthConfig()
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	cfg.RedirectURL = fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)

	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		return err
	}
	state := hex.EncodeToString(stateBytes)
	verifier := oauth2.GenerateVerifier()

	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	var once sync.Once
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		res := result{code: q.Get("code")}
		switch {
		case q.Get("state") != state:
			res = result{err: errors.New("state mismatch")}
		case q.Get("error") != "":
			res = result{err: fmt.Errorf("consent denied: %s", q.Get("error"))}
		case res.code == "":
			res = result{err: errors.New("no code in callback")}
		}
		if res.err != nil {
			http.Error(w, res.err.Error(), http.StatusBadRequest)
		} else {
			fmt.Fprintln(w, "l0-mail: authorised. You can close this tab.")
		}
		once.Do(func() { done <- res })
	})}
	go srv.Serve(ln)
	defer srv.Shutdown(context.Background())

	url := cfg.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.S256ChallengeOption(verifier))
	fmt.Fprintf(os.Stderr, "Opening browser for Google consent. If it does not open, visit:\n%s\n", url)
	_ = exec.Command("open", url).Start()

	var res result
	select {
	case res = <-done:
	case <-time.After(5 * time.Minute):
		return errors.New("timed out waiting for consent")
	case <-ctx.Done():
		return ctx.Err()
	}
	if res.err != nil {
		return res.err
	}
	tok, err := cfg.Exchange(oauthCtx(ctx), res.code, oauth2.VerifierOption(verifier))
	if err != nil {
		return fmt.Errorf("token exchange: %w", err)
	}
	if tok.RefreshToken == "" {
		return errors.New("Google returned no refresh token; revoke the app at myaccount.google.com/permissions and retry")
	}
	if err := saveToken(tok); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Token stored in keychain.")
	return nil
}

func oauthConfig() (*oauth2.Config, error) {
	b, err := keychainGet(kcClient)
	if err != nil {
		return nil, err
	}
	return google.ConfigFromJSON(b, scopes...)
}

// oauthCtx makes token exchange and refresh go through the guard too.
func oauthCtx(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Transport: newGuard(nil), Timeout: 30 * time.Second})
}

func saveToken(t *oauth2.Token) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return keychainSet(kcToken, b)
}

func loadToken() (*oauth2.Token, error) {
	b, err := keychainGet(kcToken)
	if err != nil {
		return nil, err
	}
	var t oauth2.Token
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("keychain token is corrupt: %w", err)
	}
	return &t, nil
}

// persistingSource writes refreshed tokens back to the keychain.
type persistingSource struct {
	mu   sync.Mutex
	src  oauth2.TokenSource
	last string
}

func (p *persistingSource) Token() (*oauth2.Token, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, err := p.src.Token()
	if err != nil {
		return nil, err
	}
	if t.AccessToken != p.last {
		p.last = t.AccessToken
		if err := saveToken(t); err != nil {
			auditf("token refresh not persisted: %v", err)
		}
	}
	return t, nil
}

// gmailHTTPClient returns a client whose every request, API and token
// refresh alike, passes through the guard.
func gmailHTTPClient(ctx context.Context) (*http.Client, error) {
	cfg, err := oauthConfig()
	if err != nil {
		return nil, err
	}
	tok, err := loadToken()
	if err != nil {
		return nil, err
	}
	src := &persistingSource{src: cfg.TokenSource(oauthCtx(ctx), tok), last: tok.AccessToken}
	return &http.Client{
		Transport: &oauth2.Transport{Source: src, Base: newRetry(newGuard(nil))},
		Timeout:   60 * time.Second,
	}, nil
}
