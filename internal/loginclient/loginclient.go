// Package loginclient is the client side of a hub's device login (#189):
// `scrim login`'s loopback-redirect + PKCE flow against the hub's /cli/login
// and /cli/token, and the whoami / self-logout calls `scrim whoami`, `scrim
// logout` and `scrim login --token-stdin` make with a device token.
//
// Like pushclient it is self-contained: it speaks the hub's HTTP surface and
// does not import internal/server. It never launches a browser and never
// stores anything; the cli package does both.
package loginclient

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/hubhttp"
)

// Hub routes this package calls. They mirror internal/server's constants.
const (
	cliLoginPath = "/cli/login"
	cliTokenPath = "/cli/token" //nolint:gosec // G101: a route path, not a credential
	whoamiPath   = "/api/whoami"
	logoutPath   = "/api/logout"

	// callbackPath is the loopback listener's redirect path.
	callbackPath = "/callback"

	// requestTimeout bounds each call to the hub.
	requestTimeout = 30 * time.Second
)

// ErrUnauthorized is returned when the hub refuses the token: unknown,
// revoked, or expired.
var ErrUnauthorized = errors.New("the hub does not accept this token (revoked, expired, or never valid)")

// Account is the person a device belongs to.
type Account struct {
	Email   string `json:"email"`
	Subject string `json:"subject,omitempty"`
}

// Device is the hub's secret-free description of a device.
type Device struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	CreatedAt time.Time  `json:"created_at"`
	LastUsed  *time.Time `json:"last_used,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Identity is what GET /api/whoami says about a bearer. Kind is "device" or
// "admin" (the hub's admin push token, which has no Account or Device).
type Identity struct {
	Kind    string   `json:"kind"`
	HubMode string   `json:"hub_mode"`
	Account *Account `json:"account,omitempty"`
	Device  *Device  `json:"device,omitempty"`
}

// Login is the result of a completed exchange: the device token, once, and
// what it is.
type Login struct {
	Token   string  `json:"token"`
	Account Account `json:"account"`
	Device  Device  `json:"device"`
}

// Flow is one browser login in progress: a loopback listener waiting for the
// hub's redirect, and the PKCE verifier and state that redirect must match.
type Flow struct {
	hubURL      string
	verifier    string
	state       string
	redirectURI string
	authURL     string

	ln     net.Listener
	srv    *http.Server
	result chan callbackResult
	once   sync.Once
}

type callbackResult struct {
	code string
	err  error
}

// Begin starts a browser login against hubURL for a device called name: it
// listens on a random loopback port, makes a PKCE verifier and state, and
// returns the flow, whose AuthURL the person opens. Close it when done.
func Begin(hubURL, name string) (*Flow, error) {
	base := strings.TrimRight(hubURL, "/")
	verifier, err := randString(32)
	if err != nil {
		return nil, err
	}
	state, err := randString(16)
	if err != nil {
		return nil, err
	}
	// 127.0.0.1 first, the IPv6 loopback only where there is no IPv4 one.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	host := "127.0.0.1"
	if err != nil {
		ln, err = net.Listen("tcp", "[::1]:0")
		host = "[::1]"
		if err != nil {
			return nil, fmt.Errorf("listening on a loopback port for the login redirect: %w", err)
		}
	}
	port := ln.Addr().(*net.TCPAddr).Port
	f := &Flow{
		hubURL:      base,
		verifier:    verifier,
		state:       state,
		redirectURI: fmt.Sprintf("http://%s:%d%s", host, port, callbackPath),
		ln:          ln,
		result:      make(chan callbackResult, 1),
	}
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"redirect_uri":          {f.redirectURI},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
		"state":                 {state},
		"name":                  {name},
	}
	f.authURL = base + cliLoginPath + "?" + q.Encode()

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+callbackPath, f.handleCallback)
	f.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = f.srv.Serve(ln) }()
	return f, nil
}

// AuthURL is the page the person opens to approve the login.
func (f *Flow) AuthURL() string { return f.authURL }

// RedirectURI is the loopback address the hub returns to.
func (f *Flow) RedirectURI() string { return f.redirectURI }

// handleCallback receives the hub's redirect. Only a request carrying this
// flow's state counts; anything else (a stray request to the port, a forged
// redirect) is refused without ending the wait.
func (f *Flow) handleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.state)) != 1 {
		http.Error(w, "this is not the sign-in scrim login is waiting for", http.StatusBadRequest)
		return
	}
	code := q.Get("code")
	res := callbackResult{code: code}
	if code == "" {
		res.err = errors.New("the hub returned no authorization code")
	}
	f.once.Do(func() { f.result <- res })
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>scrim login</title>`+
		`<body style="font-family:system-ui,sans-serif;padding:2rem">`+
		`<h1 style="font-size:1.2rem">scrim is signing in</h1>`+
		`<p>You can close this tab and return to your terminal.</p></body>`)
}

// Wait blocks until the hub redirects back (or ctx ends), then exchanges the
// code and verifier for the device token.
func (f *Flow) Wait(ctx context.Context) (Login, error) {
	var res callbackResult
	select {
	case <-ctx.Done():
		return Login{}, fmt.Errorf("waiting for the browser sign-in: %w", ctx.Err())
	case res = <-f.result:
	}
	if res.err != nil {
		return Login{}, res.err
	}
	return Exchange(ctx, f.hubURL, res.code, f.verifier, f.redirectURI)
}

// Close stops the loopback listener.
func (f *Flow) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return f.srv.Shutdown(ctx)
}

// Exchange trades an authorization code and its PKCE verifier for a device
// token at the hub's /cli/token.
func Exchange(ctx context.Context, hubURL, code, verifier, redirectURI string) (Login, error) {
	form := url.Values{"code": {code}, "code_verifier": {verifier}, "redirect_uri": {redirectURI}}
	resp, err := do(ctx, http.MethodPost, strings.TrimRight(hubURL, "/")+cliTokenPath, "", strings.NewReader(form.Encode()),
		"application/x-www-form-urlencoded")
	if err != nil {
		return Login{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Login{}, hubError(resp, "exchanging the sign-in for a device token")
	}
	var out Login
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return Login{}, fmt.Errorf("decoding the hub's token response: %w", err)
	}
	if out.Token == "" {
		return Login{}, errors.New("the hub's token response carried no token")
	}
	return out, nil
}

// Whoami asks the hub who token is.
func Whoami(ctx context.Context, hubURL, token string) (Identity, error) {
	resp, err := do(ctx, http.MethodGet, strings.TrimRight(hubURL, "/")+whoamiPath, token, nil, "")
	if err != nil {
		return Identity{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return Identity{}, ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return Identity{}, hubError(resp, "asking the hub who this token is")
	}
	var out Identity
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return Identity{}, fmt.Errorf("decoding the hub's whoami response: %w", err)
	}
	return out, nil
}

// Logout revokes the device token belongs to, on the hub. A token the hub
// already refuses is ErrUnauthorized: there is nothing left to revoke.
func Logout(ctx context.Context, hubURL, token string) error {
	resp, err := do(ctx, http.MethodPost, strings.TrimRight(hubURL, "/")+logoutPath, token, nil, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return ErrUnauthorized
	default:
		return hubError(resp, "revoking the device")
	}
}

// do sends one request to the hub with a bounded timeout.
func do(ctx context.Context, method, target, token string, body io.Reader, contentType string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("building request: %w", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := hubhttp.Client.Do(req) //nolint:gosec // G704: the target is the hub URL the person passed
	if err != nil {
		cancel()
		return nil, fmt.Errorf("reaching the hub: %w", err)
	}
	resp.Body = cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	if err := hubhttp.Redirected(resp); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// cancelOnClose releases a request's timeout context when its body closes.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// hubError turns a non-success response into an error carrying the hub's own
// message (JSON {"error":...} or plain text), bounded.
func hubError(resp *http.Response, doing string) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(raw))
	var j struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &j) == nil && j.Error != "" {
		msg = j.Error
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return fmt.Errorf("%s: hub answered %d: %s", doing, resp.StatusCode, msg)
}

// randString returns n random bytes, base64url-encoded.
func randString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("reading randomness: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
