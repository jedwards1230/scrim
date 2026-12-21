package loginclient

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestFlow drives the client half of the browser login against a fake hub:
// the auth URL carries an S256 challenge, a loopback redirect URI and a state;
// a redirect with the wrong state is refused without ending the wait; the
// right one is exchanged with a verifier that hashes to the challenge, sent to
// the same redirect URI.
func TestFlow(t *testing.T) {
	var challenge, redirectURI string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != cliTokenPath {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
			http.Error(w, `{"error":"code_verifier does not match"}`, http.StatusBadRequest)
			return
		}
		if r.PostForm.Get("code") != "the-code" || r.PostForm.Get("redirect_uri") != redirectURI {
			http.Error(w, `{"error":"bad code"}`, http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("the exchange sent a bearer")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"scrim_dev_x","account":{"email":"a@example.com","subject":"sub-a"},"device":{"id":"d1","name":"laptop scrim cli","created_at":"2026-12-20T00:00:00Z"}}`))
	}))
	defer hub.Close()

	f, err := Begin(hub.URL+"/", "laptop scrim cli")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	auth, err := url.Parse(f.AuthURL())
	if err != nil {
		t.Fatal(err)
	}
	q := auth.Query()
	if auth.Path != cliLoginPath || q.Get("code_challenge_method") != "S256" || q.Get("name") != "laptop scrim cli" || q.Get("state") == "" {
		t.Fatalf("auth URL = %s", f.AuthURL())
	}
	challenge, redirectURI = q.Get("code_challenge"), q.Get("redirect_uri")
	if redirectURI != f.RedirectURI() || !strings.HasPrefix(redirectURI, "http://127.0.0.1:") && !strings.HasPrefix(redirectURI, "http://[::1]:") {
		t.Fatalf("redirect URI %q is not a loopback address", redirectURI)
	}

	// A forged redirect (wrong state) is refused and does not end the wait.
	resp, err := http.Get(redirectURI + "?code=evil&state=wrong")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("wrong-state redirect = %d, want 400", resp.StatusCode)
	}

	resp, err = http.Get(redirectURI + "?code=the-code&state=" + url.QueryEscape(q.Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("redirect = %d, want 200", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	login, err := f.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if login.Token != "scrim_dev_x" || login.Account.Email != "a@example.com" || login.Device.ID != "d1" {
		t.Errorf("login = %+v", login)
	}
}

// TestWaitHonorsContext: no redirect, no hang.
func TestWaitHonorsContext(t *testing.T) {
	f, err := Begin("http://127.0.0.1:1", "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := f.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Wait = %v, want a deadline error", err)
	}
}

// TestWhoamiAndLogoutStatusMapping: 401 is ErrUnauthorized for both, and
// another failure carries the hub's own message.
func TestWhoamiAndLogoutStatusMapping(t *testing.T) {
	status := http.StatusUnauthorized
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("%s %s sent Authorization %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"store unavailable"}`))
	}))
	defer hub.Close()
	ctx := context.Background()
	if _, err := Whoami(ctx, hub.URL, "tok"); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("Whoami 401 = %v", err)
	}
	if err := Logout(ctx, hub.URL, "tok"); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("Logout 401 = %v", err)
	}
	status = http.StatusServiceUnavailable
	if _, err := Whoami(ctx, hub.URL, "tok"); err == nil || !strings.Contains(err.Error(), "store unavailable") {
		t.Errorf("Whoami 503 = %v", err)
	}
	if err := Logout(ctx, hub.URL, "tok"); err == nil || !strings.Contains(err.Error(), "store unavailable") {
		t.Errorf("Logout 503 = %v", err)
	}
}
