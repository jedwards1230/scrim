package oidc_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// stepUpRig is an Authenticator with OnStepUp wired to record what it is
// handed, plus the fake IdP and a signed-in session cookie for its subject.
type stepUpRig struct {
	auth    *oidc.Authenticator
	idp     *oidctest.IdP
	session *http.Cookie
	got     []oidc.StepUp
}

func newStepUpRig(t *testing.T) *stepUpRig {
	t.Helper()
	rig := &stepUpRig{idp: oidctest.New(t)}
	auth, err := oidc.New(context.Background(), oidc.Config{
		IssuerURL:     rig.idp.Issuer(),
		ClientID:      rig.idp.ClientID(),
		ClientSecret:  rig.idp.ClientSecret(),
		RedirectURL:   testRedirectURL,
		SessionSecret: []byte("deterministic-test-session-secret"),
		OnStepUp: func(w http.ResponseWriter, _ *http.Request, su oidc.StepUp) {
			rig.got = append(rig.got, su)
			w.WriteHeader(http.StatusOK)
		},
	})
	if err != nil {
		t.Fatalf("oidc.New error = %v", err)
	}
	rig.auth = auth
	rig.idp.Subject = "user-stepup"
	rig.session = rig.idp.Login(t, auth, "/")
	return rig
}

func navigate(req *http.Request) {
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
}

// begin starts a step-up with the rig's session and returns the IdP redirect.
func (rig *stepUpRig) begin(t *testing.T, payload string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/tokens/mint", nil)
	req.AddCookie(rig.session)
	sess, ok := rig.auth.SessionFromRequest(req)
	if !ok {
		t.Fatal("rig session does not authenticate")
	}
	rec := httptest.NewRecorder()
	if err := rig.auth.BeginStepUp(rec, req, sess, []byte(payload)); err != nil {
		t.Fatalf("BeginStepUp error = %v", err)
	}
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("BeginStepUp status = %d, want 303", rec.Code)
	}
	return rec.Header().Get("Location")
}

// callback delivers a callback query to HandleCallback.
func (rig *stepUpRig) callback(query string, cookie *http.Cookie, prepare func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, oidc.CallbackPath+"?"+query, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	navigate(req)
	if prepare != nil {
		prepare(req)
	}
	rec := httptest.NewRecorder()
	rig.auth.HandleCallback(rec, req)
	return rec
}

// TestBeginStepUpAsksForAFreshLogin pins the request half of the step-up: both
// standard re-authentication levers go to the IdP, alongside the same
// state/nonce/PKCE protections a login carries.
func TestBeginStepUpAsksForAFreshLogin(t *testing.T) {
	rig := newStepUpRig(t)
	loc := rig.begin(t, `{}`)
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	for param, want := range map[string]string{
		"prompt":                "login",
		"max_age":               "0",
		"code_challenge_method": "S256",
	} {
		if got := q.Get(param); got != want {
			t.Errorf("authorize %s = %q, want %q", param, got, want)
		}
	}
	for _, param := range []string{"state", "nonce", "code_challenge"} {
		if q.Get(param) == "" {
			t.Errorf("authorize request carries no %s", param)
		}
	}
	// It is a step-up, not a login: nothing is handed to the browser.
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.AddCookie(rig.session)
	sess, _ := rig.auth.SessionFromRequest(req)
	rec := httptest.NewRecorder()
	if err := rig.auth.BeginStepUp(rec, req, sess, nil); err != nil {
		t.Fatal(err)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("BeginStepUp set cookies %v, want none (state lives server-side)", rec.Result().Cookies())
	}
}

// TestStepUpCallback is the table of ways a step-up callback can arrive and
// what each must do. Only the first row may reach OnStepUp.
func TestStepUpCallback(t *testing.T) {
	tests := []struct {
		name string
		// idp mutates the IdP between begin and authorize -- i.e. what the IdP
		// does when the person signs in.
		idp func(*oidctest.IdP)
		// cookie picks the session cookie the callback arrives with.
		cookie func(t *testing.T, rig *stepUpRig) *http.Cookie
		// prepare adjusts the callback request (headers, query).
		prepare  func(*http.Request)
		wantCode int
	}{
		{
			name:     "fresh re-authentication completes",
			wantCode: http.StatusOK,
		},
		{
			name:     "auth_time older than the step-up is refused",
			idp:      func(i *oidctest.IdP) { i.AuthTime = time.Now().Add(-10 * time.Minute) },
			wantCode: http.StatusUnauthorized,
		},
		{
			name:     "missing auth_time is refused",
			idp:      func(i *oidctest.IdP) { i.OmitAuthTime = true },
			wantCode: http.StatusUnauthorized,
		},
		{
			name:     "re-authenticating as someone else is refused",
			idp:      func(i *oidctest.IdP) { i.Subject = "someone-else" },
			wantCode: http.StatusForbidden,
		},
		{
			name:     "nonce mismatch is refused",
			idp:      func(i *oidctest.IdP) { i.ForceNonce = "not-the-nonce" },
			wantCode: http.StatusUnauthorized,
		},
		{
			name:     "no session cookie is refused",
			cookie:   func(*testing.T, *stepUpRig) *http.Cookie { return nil },
			wantCode: http.StatusForbidden,
		},
		{
			name: "a different session of the same subject is refused",
			cookie: func(t *testing.T, rig *stepUpRig) *http.Cookie {
				return rig.idp.Login(t, rig.auth, "/")
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "a same-origin fetch() is refused",
			prepare: func(r *http.Request) {
				r.Header.Set("Sec-Fetch-Mode", "cors")
				r.Header.Set("Sec-Fetch-Dest", "empty")
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:     "a load into a frame is refused",
			prepare:  func(r *http.Request) { r.Header.Set("Sec-Fetch-Dest", "iframe") },
			wantCode: http.StatusForbidden,
		},
		{
			name: "a request without Fetch Metadata is refused",
			prepare: func(r *http.Request) {
				r.Header.Del("Sec-Fetch-Mode")
				r.Header.Del("Sec-Fetch-Dest")
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "an IdP error is refused",
			prepare: func(r *http.Request) {
				q := r.URL.Query()
				q.Set("error", "access_denied")
				r.URL.RawQuery = q.Encode()
			},
			wantCode: http.StatusUnauthorized,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rig := newStepUpRig(t)
			loc := rig.begin(t, `{"name":"x"}`)
			if tt.idp != nil {
				tt.idp(rig.idp)
			}
			query := rig.idp.Authorize(t, loc)
			cookie := rig.session
			if tt.cookie != nil {
				cookie = tt.cookie(t, rig)
			}
			rec := rig.callback(query, cookie, tt.prepare)
			if rec.Code != tt.wantCode {
				t.Fatalf("callback status = %d, want %d (body %q)", rec.Code, tt.wantCode, rec.Body.String())
			}
			if tt.wantCode != http.StatusOK {
				if len(rig.got) != 0 {
					t.Fatalf("OnStepUp ran %d times on a refused callback", len(rig.got))
				}
				assertNoSession(t, rec, tt.name)
				return
			}
			if len(rig.got) != 1 {
				t.Fatalf("OnStepUp ran %d times, want 1", len(rig.got))
			}
			su := rig.got[0]
			if string(su.Payload) != `{"name":"x"}` {
				t.Errorf("payload = %q, want it carried through unchanged", su.Payload)
			}
			if su.Session.Subject != "user-stepup" {
				t.Errorf("step-up session subject = %q, want user-stepup", su.Session.Subject)
			}
			if time.Since(su.AuthTime) > time.Minute {
				t.Errorf("auth_time = %v, want the fresh re-authentication", su.AuthTime)
			}
			// Completing a step-up must not touch the login session: no new
			// session cookie, no retained id token.
			if cs := rec.Result().Cookies(); len(cs) != 0 {
				t.Errorf("step-up callback set cookies %v, want none", cs)
			}
		})
	}
}

// TestStepUpStateIsSingleUse proves a step-up's state completes at most once:
// replaying a callback that already succeeded, or one that already failed, is
// refused, and never reaches OnStepUp again.
func TestStepUpStateIsSingleUse(t *testing.T) {
	t.Run("replay after success", func(t *testing.T) {
		rig := newStepUpRig(t)
		query := rig.idp.Authorize(t, rig.begin(t, `{}`))
		if rec := rig.callback(query, rig.session, nil); rec.Code != http.StatusOK {
			t.Fatalf("first callback = %d, want 200", rec.Code)
		}
		if rec := rig.callback(query, rig.session, nil); rec.Code == http.StatusOK {
			t.Fatal("replayed callback = 200, want a refusal")
		}
		if len(rig.got) != 1 {
			t.Fatalf("OnStepUp ran %d times, want exactly 1", len(rig.got))
		}
	})
	t.Run("retry after a refused attempt", func(t *testing.T) {
		rig := newStepUpRig(t)
		query := rig.idp.Authorize(t, rig.begin(t, `{}`))
		// First delivered by script (fetch): refused, and the state is spent.
		if rec := rig.callback(query, rig.session, func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Mode", "cors")
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("fetch callback = %d, want 403", rec.Code)
		}
		// The same callback as a real navigation must not now succeed.
		if rec := rig.callback(query, rig.session, nil); rec.Code == http.StatusOK {
			t.Fatal("callback retried after a refusal = 200, want a refusal")
		}
		if len(rig.got) != 0 {
			t.Fatalf("OnStepUp ran %d times, want 0", len(rig.got))
		}
	})
}

// TestLoginCallbackUnaffectedByStepUp proves an ordinary login still completes
// on an Authenticator with step-up enabled: the shared callback dispatches on
// the state, and a login's state is never a pending step-up's.
func TestLoginCallbackUnaffectedByStepUp(t *testing.T) {
	rig := newStepUpRig(t)
	_ = rig.begin(t, `{}`) // a step-up in flight alongside the login
	if c := rig.idp.Login(t, rig.auth, "/"); c == nil {
		t.Fatal("login with a step-up pending minted no session")
	}
	if len(rig.got) != 0 {
		t.Fatalf("a login callback reached OnStepUp %d times", len(rig.got))
	}
}

func TestBeginStepUpRefusals(t *testing.T) {
	t.Run("no OnStepUp hook", func(t *testing.T) {
		auth, idp := newAuth(t)
		cookie := idp.Login(t, auth, "/")
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.AddCookie(cookie)
		sess, _ := auth.SessionFromRequest(req)
		rec := httptest.NewRecorder()
		if err := auth.BeginStepUp(rec, req, sess, nil); !errors.Is(err, oidc.ErrStepUpUnavailable) {
			t.Fatalf("BeginStepUp error = %v, want ErrStepUpUnavailable", err)
		}
		if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" {
			t.Error("a refused BeginStepUp wrote a response")
		}
	})
	t.Run("payload too large", func(t *testing.T) {
		rig := newStepUpRig(t)
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.AddCookie(rig.session)
		sess, _ := rig.auth.SessionFromRequest(req)
		big := []byte(strings.Repeat("x", oidc.MaxStepUpPayload+1))
		if err := rig.auth.BeginStepUp(httptest.NewRecorder(), req, sess, big); !errors.Is(err, oidc.ErrStepUpPayloadTooLarge) {
			t.Fatalf("BeginStepUp error = %v, want ErrStepUpPayloadTooLarge", err)
		}
	})
}

func TestIsTopLevelNavigation(t *testing.T) {
	tests := []struct {
		name, mode, dest string
		want             bool
	}{
		{"document navigation", "navigate", "document", true},
		{"fetch", "cors", "empty", false},
		{"same-origin fetch", "same-origin", "empty", false},
		{"iframe navigation", "navigate", "iframe", false},
		{"no metadata", "", "", false},
		{"mode only", "navigate", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.mode != "" {
				r.Header.Set("Sec-Fetch-Mode", tt.mode)
			}
			if tt.dest != "" {
				r.Header.Set("Sec-Fetch-Dest", tt.dest)
			}
			if got := oidc.IsTopLevelNavigation(r); got != tt.want {
				t.Errorf("IsTopLevelNavigation = %v, want %v", got, tt.want)
			}
		})
	}
}
