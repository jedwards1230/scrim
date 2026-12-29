package oidc_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// freshRig is an Authenticator with OnFreshLogin wired to record what it is
// handed and UpsertAccount wired to a switchable disabled flag.
type freshRig struct {
	auth     *oidc.Authenticator
	idp      *oidctest.IdP
	got      []oidc.FreshLogin
	disabled bool
	upserted []oidc.Profile
}

func newFreshRig(t *testing.T) *freshRig {
	t.Helper()
	rig := &freshRig{idp: oidctest.New(t)}
	auth, err := oidc.New(context.Background(), oidc.Config{
		IssuerURL:     rig.idp.Issuer(),
		ClientID:      rig.idp.ClientID(),
		ClientSecret:  rig.idp.ClientSecret(),
		RedirectURL:   testRedirectURL,
		SessionSecret: []byte("deterministic-test-session-secret"),
		UpsertAccount: func(p oidc.Profile) error {
			rig.upserted = append(rig.upserted, p)
			if rig.disabled {
				return fmt.Errorf("account: %w", oidc.ErrAccountDisabled)
			}
			return nil
		},
		OnFreshLogin: func(w http.ResponseWriter, _ *http.Request, fl oidc.FreshLogin) {
			rig.got = append(rig.got, fl)
			w.WriteHeader(http.StatusTeapot)
		},
	})
	if err != nil {
		t.Fatalf("oidc.New error = %v", err)
	}
	rig.auth = auth
	rig.idp.Subject, rig.idp.Email = "user-fresh", "fresh@example.com"
	return rig
}

// begin starts a fresh login and returns the IdP redirect and the flow cookie.
func (rig *freshRig) begin(t *testing.T, payload string) (string, *http.Cookie) {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := rig.auth.BeginFreshLogin(rec, httptest.NewRequest(http.MethodPost, "/cli/login", nil), []byte(payload)); err != nil {
		t.Fatalf("BeginFreshLogin error = %v", err)
	}
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("BeginFreshLogin status = %d, want 303", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "scrim_oidc_fresh" {
			if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
				t.Errorf("fresh-login cookie HttpOnly=%v SameSite=%v, want HttpOnly Lax", c.HttpOnly, c.SameSite)
			}
			return rec.Header().Get("Location"), c
		}
	}
	t.Fatal("BeginFreshLogin set no fresh-login cookie")
	return "", nil
}

func (rig *freshRig) callback(query string, cookie *http.Cookie, prepare func(*http.Request)) *httptest.ResponseRecorder {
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

func TestBeginFreshLoginAsksForAFreshLogin(t *testing.T) {
	rig := newFreshRig(t)
	loc, _ := rig.begin(t, `{}`)
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	for param, want := range map[string]string{"prompt": "login", "max_age": "0", "code_challenge_method": "S256"} {
		if got := q.Get(param); got != want {
			t.Errorf("authorize %s = %q, want %q", param, got, want)
		}
	}
}

// TestFreshLoginCallback: only a fresh authentication, completed by the
// browser that started it as a top-level navigation, reaches OnFreshLogin --
// and none of them mints a session.
func TestFreshLoginCallback(t *testing.T) {
	tests := []struct {
		name string
		// setup adjusts the IdP before the round trip.
		setup func(rig *freshRig)
		// deliver sends the callback; nil sends it as the starting browser.
		deliver  func(rig *freshRig, query string, cookie *http.Cookie) *httptest.ResponseRecorder
		wantCode int
		wantHook bool
	}{
		{name: "fresh sign-in completes", wantCode: http.StatusTeapot, wantHook: true},
		{
			name:     "reused IdP session (stale auth_time) is refused",
			setup:    func(rig *freshRig) { rig.idp.AuthTime = time.Now().Add(-10 * time.Minute) },
			wantCode: http.StatusUnauthorized,
		},
		{
			name:     "missing auth_time is refused",
			setup:    func(rig *freshRig) { rig.idp.OmitAuthTime = true },
			wantCode: http.StatusUnauthorized,
		},
		{
			name:     "nonce mismatch is refused",
			setup:    func(rig *freshRig) { rig.idp.ForceNonce = "attacker-nonce" },
			wantCode: http.StatusUnauthorized,
		},
		{
			name:     "disabled account is refused",
			setup:    func(rig *freshRig) { rig.disabled = true },
			wantCode: http.StatusForbidden,
		},
		{
			name: "fetch() instead of a navigation is refused",
			deliver: func(rig *freshRig, query string, cookie *http.Cookie) *httptest.ResponseRecorder {
				return rig.callback(query, cookie, func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "cors") })
			},
			wantCode: http.StatusForbidden,
		},
		{
			// Another browser (no fresh-login cookie) gets an ordinary failed
			// login, not the fresh login.
			name: "a different browser cannot complete it",
			deliver: func(rig *freshRig, query string, _ *http.Cookie) *httptest.ResponseRecorder {
				return rig.callback(query, nil, nil)
			},
			wantCode: http.StatusBadRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rig := newFreshRig(t)
			if tt.setup != nil {
				tt.setup(rig)
			}
			loc, cookie := rig.begin(t, `{"cli":"payload"}`)
			query := rig.idp.Authorize(t, loc)
			var rec *httptest.ResponseRecorder
			if tt.deliver != nil {
				rec = tt.deliver(rig, query, cookie)
			} else {
				rec = rig.callback(query, cookie, nil)
			}
			if rec.Code != tt.wantCode {
				t.Fatalf("callback = %d, want %d (body %q)", rec.Code, tt.wantCode, rec.Body.String())
			}
			if got := len(rig.got) == 1; got != tt.wantHook {
				t.Fatalf("OnFreshLogin called %d times, want hook=%v", len(rig.got), tt.wantHook)
			}
			for _, c := range rec.Result().Cookies() {
				if c.Name == oidc.SessionCookieName && c.MaxAge >= 0 {
					t.Error("a fresh login set a session cookie")
				}
			}
			if !tt.wantHook {
				return
			}
			fl := rig.got[0]
			if fl.Profile.Subject != "user-fresh" || fl.Profile.Email != "fresh@example.com" || string(fl.Payload) != `{"cli":"payload"}` {
				t.Errorf("OnFreshLogin got %+v", fl)
			}
			if len(rig.upserted) != 1 {
				t.Errorf("UpsertAccount called %d times, want 1", len(rig.upserted))
			}
		})
	}
}

// TestFreshLoginBoundsTheProfile: scrim login and a browser login write the same
// account record, so both apply the same limits.
func TestFreshLoginBoundsTheProfile(t *testing.T) {
	rig := newFreshRig(t)
	rig.idp.Name = strings.Repeat("n", 300)
	rig.idp.Email = strings.Repeat("a", 300) + "@example.com"
	loc, cookie := rig.begin(t, "{}")
	if rec := rig.callback(rig.idp.Authorize(t, loc), cookie, nil); rec.Code != http.StatusTeapot {
		t.Fatalf("callback = %d, want the hook's answer", rec.Code)
	}
	if got := rig.upserted[0]; len(got.Name) != 256 || got.Email != "" {
		t.Errorf("account gets a name of %d bytes and address %q, want 256 and none", len(got.Name), got.Email)
	}
}

// TestFreshLoginIsSingleUse: replaying the same callback with the same cookie
// does not reach the hook a second time.
func TestFreshLoginIsSingleUse(t *testing.T) {
	rig := newFreshRig(t)
	loc, cookie := rig.begin(t, `{}`)
	query := rig.idp.Authorize(t, loc)
	if rec := rig.callback(query, cookie, nil); rec.Code != http.StatusTeapot {
		t.Fatalf("first callback = %d", rec.Code)
	}
	if rec := rig.callback(query, cookie, nil); rec.Code == http.StatusTeapot {
		t.Fatal("replayed callback reached OnFreshLogin again")
	}
	if len(rig.got) != 1 {
		t.Errorf("OnFreshLogin called %d times, want 1", len(rig.got))
	}
}

func TestBeginFreshLoginRefusals(t *testing.T) {
	rig := newFreshRig(t)
	rec := httptest.NewRecorder()
	err := rig.auth.BeginFreshLogin(rec, httptest.NewRequest(http.MethodPost, "/", nil), []byte(strings.Repeat("x", oidc.MaxFreshLoginPayload+1)))
	if !errors.Is(err, oidc.ErrFreshLoginPayloadTooLarge) {
		t.Errorf("oversized payload error = %v", err)
	}

	idp := oidctest.New(t)
	plain, err := oidc.New(context.Background(), oidc.Config{
		IssuerURL: idp.Issuer(), ClientID: idp.ClientID(), ClientSecret: idp.ClientSecret(), RedirectURL: testRedirectURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.BeginFreshLogin(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil), nil); !errors.Is(err, oidc.ErrFreshLoginUnavailable) {
		t.Errorf("BeginFreshLogin without a hook error = %v, want ErrFreshLoginUnavailable", err)
	}
}

// TestLoginCallbackUnaffectedByFreshLogin: an ordinary login still completes
// on an Authenticator that has fresh logins enabled.
func TestLoginCallbackUnaffectedByFreshLogin(t *testing.T) {
	rig := newFreshRig(t)
	if c := rig.idp.Login(t, rig.auth, "/"); c == nil {
		t.Fatal("no session cookie")
	}
	if len(rig.got) != 0 {
		t.Error("a plain login reached OnFreshLogin")
	}
}
