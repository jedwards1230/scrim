package oidc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// newAuthWith is newAuth with changes to the config.
func newAuthWith(t *testing.T, edit func(*oidc.Config)) (*oidc.Authenticator, *oidctest.IdP) {
	t.Helper()
	idp := oidctest.New(t)
	cfg := oidc.Config{
		IssuerURL:     idp.Issuer(),
		ClientID:      idp.ClientID(),
		ClientSecret:  idp.ClientSecret(),
		RedirectURL:   testRedirectURL,
		SessionSecret: []byte("deterministic-test-session-secret"),
	}
	edit(&cfg)
	auth, err := oidc.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return auth, idp
}

// callback delivers a login's callback with extra cookies.
func callback(t *testing.T, auth *oidc.Authenticator, idp *oidctest.IdP, extra ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	flow, query := idp.CallbackLocation(t, auth)
	req := httptest.NewRequest(http.MethodGet, oidc.CallbackPath+"?"+query, nil)
	req.AddCookie(flow)
	for _, c := range extra {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	auth.HandleCallback(rec, req)
	return rec
}

// TestCallbackRefusesBadIDTokens: each check on an ID token fails the login on
// its own.
func TestCallbackRefusesBadIDTokens(t *testing.T) {
	for name, edit := range map[string]func(*oidctest.IdP){
		"another issuer":   func(i *oidctest.IdP) { i.EditClaims = func(c map[string]any) { c["iss"] = "https://evil.test" } },
		"another audience": func(i *oidctest.IdP) { i.EditClaims = func(c map[string]any) { c["aud"] = "another-client" } },
		"expired": func(i *oidctest.IdP) {
			i.EditClaims = func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() }
		},
		"no subject":          func(i *oidctest.IdP) { i.EditClaims = func(c map[string]any) { delete(c, "sub") } },
		"unknown signing key": func(i *oidctest.IdP) { i.BreakSignature = true },
		"algorithm none":      func(i *oidctest.IdP) { i.EditHeader = func(h map[string]any) { h["alg"] = "none" } },
		"symmetric algorithm": func(i *oidctest.IdP) { i.EditHeader = func(h map[string]any) { h["alg"] = "HS256" } },
		"key id never published": func(i *oidctest.IdP) {
			i.EditHeader = func(h map[string]any) { h["kid"] = "nope" }
			i.BreakSignature = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			auth, idp := newAuth(t)
			edit(idp)
			rec := callback(t, auth, idp)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("callback = %d, want 401", rec.Code)
			}
			if c := findCookie(rec.Result().Cookies(), "scrim_session"); c != nil {
				t.Error("callback set a session cookie")
			}
		})
	}
}

// TestCallbackFollowsKeyRotation: a new signing key works without a restart.
func TestCallbackFollowsKeyRotation(t *testing.T) {
	auth, idp := newAuth(t)
	idp.Login(t, auth, "")
	idp.RotateKey(t)
	idp.Login(t, auth, "")
}

// TestSecureCookiesAreHostOnly: with secure cookies every name has the __Host-
// prefix, a cookie under the plain name (which another host of the parent
// domain can plant) is ignored, and a login clears an old one.
func TestSecureCookiesAreHostOnly(t *testing.T) {
	auth, idp := newAuthWith(t, func(c *oidc.Config) { c.SecureCookies = true })
	cookie, all := idp.LoginCookies(t, auth, "")
	for _, c := range all {
		if !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || c.Path != "/" || c.Domain != "" {
			t.Errorf("cookie %+v does not meet the __Host- rules", c)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	planted := &http.Cookie{Name: "scrim_session", Value: cookie.Value}
	req.AddCookie(planted)
	if _, ok := auth.SessionFromRequest(req); ok {
		t.Error("a session under the plain name was accepted")
	}
	req.AddCookie(cookie)
	if _, ok := auth.SessionFromRequest(req); !ok {
		t.Error("the real session was refused next to a planted one")
	}

	login := httptest.NewRequest(http.MethodGet, oidc.LoginPath, nil)
	login.AddCookie(planted)
	rec := httptest.NewRecorder()
	auth.HandleLogin(rec, login)
	if c := findCookie(rec.Result().Cookies(), "scrim_session"); c == nil || c.MaxAge >= 0 {
		t.Errorf("login left the old cookie (%+v)", c)
	}
}

// TestLogoutFromAnotherSite: another host under the same parent domain gets the
// cookies sent along, but may not sign the visitor out.
func TestLogoutFromAnotherSite(t *testing.T) {
	for site, want := range map[string]int{
		"same-origin": http.StatusFound, "none": http.StatusFound, "": http.StatusFound,
		"same-site": http.StatusForbidden, "cross-site": http.StatusForbidden,
	} {
		t.Run("Sec-Fetch-Site "+site, func(t *testing.T) {
			ended := 0
			auth, idp := newAuthWith(t, func(c *oidc.Config) { c.EndSession = func(string) { ended++ } })
			_, all := idp.LoginCookies(t, auth, "")
			req := httptest.NewRequest(http.MethodPost, oidc.LogoutPath, nil)
			if site != "" {
				req.Header.Set("Sec-Fetch-Site", site)
			}
			for _, c := range all {
				req.AddCookie(c)
			}
			rec := httptest.NewRecorder()
			auth.HandleLogout(rec, req)
			if rec.Code != want {
				t.Errorf("logout = %d, want %d", rec.Code, want)
			}
			refused := want == http.StatusForbidden
			if refused == (ended == 1) || refused == (len(rec.Result().Cookies()) > 0) {
				t.Errorf("refused = %v, but %d sessions ended and cookies %v", refused, ended, rec.Result().Cookies())
			}
		})
	}
}

// TestSecondLoginEndsTheFirst: the browser's old session is unreachable once
// its cookie is replaced, so it must not stay live.
func TestSecondLoginEndsTheFirst(t *testing.T) {
	var made, ended []string
	auth, idp := newAuthWith(t, func(c *oidc.Config) {
		c.RegisterSession = func(s oidc.Session, _ string, _ time.Time) error { made = append(made, s.ID); return nil }
		c.EndSession = func(id string) { ended = append(ended, id) }
	})
	first := idp.Login(t, auth, "")
	if len(ended) != 0 {
		t.Fatalf("the first login ended %v", ended)
	}
	if rec := callback(t, auth, idp, first); rec.Code != http.StatusFound {
		t.Fatalf("second login = %d", rec.Code)
	}
	if len(made) != 2 || len(ended) != 1 || ended[0] != made[0] {
		t.Errorf("made %v, ended %v; want the first ended", made, ended)
	}
}

// TestLoginFitsItsCookies: a browser silently drops a cookie over 4 KB, so
// neither a long address nor many groups may make one.
func TestLoginFitsItsCookies(t *testing.T) {
	auth, idp := newAuth(t)
	req := httptest.NewRequest(http.MethodGet, oidc.LoginPath+"?return_to=/c/x/?q="+strings.Repeat("a", 6000), nil)
	rec := httptest.NewRecorder()
	auth.HandleLogin(rec, req)
	if c := findCookie(rec.Result().Cookies(), "scrim_oidc_flow"); c == nil || len(c.Value) > 3500 {
		t.Errorf("flow cookie missing or too large")
	}

	for i := range 200 {
		idp.Groups = append(idp.Groups, "/team/with/a/long/name/"+strings.Repeat("x", i%10))
	}
	cookie := idp.Login(t, auth, "")
	if len(cookie.Value) > 3500 {
		t.Errorf("session cookie is %d bytes", len(cookie.Value))
	}
	get := httptest.NewRequest(http.MethodGet, "/", nil)
	get.AddCookie(cookie)
	if sess, ok := auth.SessionFromRequest(get); !ok || !sess.GroupsOmitted || len(sess.Groups) != 0 {
		t.Errorf("session = %+v, %v; want one that says its groups were left out", sess, ok)
	}
}

// TestLongProfileCanSignIn: a name or address too long for the cookie must not
// lock the person out, and must not reach the account record either.
func TestLongProfileCanSignIn(t *testing.T) {
	var saved oidc.Profile
	auth, idp := newAuthWith(t, func(c *oidc.Config) {
		c.UpsertAccount = func(p oidc.Profile) error { saved = p; return nil }
	})
	idp.Name = strings.Repeat("é", 3000)
	idp.Email = strings.Repeat("a", 5000) + "@example.com"
	for i := range 400 {
		idp.Groups = append(idp.Groups, "/team/"+strings.Repeat("x", i%10))
	}
	get := httptest.NewRequest(http.MethodGet, "/", nil)
	get.AddCookie(idp.Login(t, auth, ""))
	sess, ok := auth.SessionFromRequest(get)
	if want := strings.Repeat("é", 128); !ok || sess.Name != want || saved.Name != want {
		t.Errorf("session name = %q (%v), account name = %q, want 128 letters", sess.Name, ok, saved.Name)
	}
	if sess.Email != "" || saved.Email != "" {
		t.Errorf("kept an address that is too long: session %d bytes, account %d bytes", len(sess.Email), len(saved.Email))
	}
}

// TestEscapedProfileCanSignIn: "&" takes six bytes in the cookie's JSON, so a
// name and address within their limits can still be too long together.
func TestEscapedProfileCanSignIn(t *testing.T) {
	auth, idp := newAuthWith(t, func(*oidc.Config) {})
	idp.Name = strings.Repeat("&", 256)
	idp.Email = strings.Repeat("&", 242) + "@example.com"
	get := httptest.NewRequest(http.MethodGet, "/", nil)
	get.AddCookie(idp.Login(t, auth, ""))
	if sess, ok := auth.SessionFromRequest(get); !ok || sess.Email != idp.Email || sess.Name != "" {
		t.Errorf("session = %+v (%v), want one with the address and no name", sess, ok)
	}
}
