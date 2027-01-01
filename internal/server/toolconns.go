package server

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/toolconn"
)

// Tool connections: the logins people give the hub for the remote MCP servers
// its operator listed (internal/toolconn). This file ties them to the hub's
// sessions and accounts; handlers_toolconns.go has the routes. s.tools is nil
// unless the operator configured it, and everything here then does nothing.

const (
	// toolConnsPath lists the servers, and toolConnsPath/{server} is one.
	toolConnsPath        = "/api/tool-connections"
	connectedServersPath = "/api/connected-servers"
	// toolSignInPrefix starts the two routes a browser navigates to.
	toolSignInPrefix = "/tool-connections/"
)

// toolKeyCookie names the cookie with the browser's half of the key. Where it
// can be, it is bound to this host, so that no other site on the same domain
// can set it.
func (s *Server) toolKeyCookie() string {
	if s.hubCfg.secureCookies {
		return "__Host-scrim_tools"
	}
	return "scrim_tools"
}

// checkTools refuses a config tool connections can't be safe with.
func (o HubOptions) checkTools(mode HubMode) error {
	if o.Tools == nil {
		return nil
	}
	if mode != HubModeAccounts {
		return errors.New("hub: tool servers need people to sign in: configure OIDC, or leave the tool servers file out")
	}
	for _, other := range [][]byte{o.OIDC.SessionSecret, []byte(o.PushToken), []byte(o.AttestorToken), []byte(o.ReadToken)} {
		if bytes.Equal(o.Tools.Secret, other) {
			return errors.New("hub: the tool secret must be one of its own, not the session secret or a token")
		}
	}
	return nil
}

// startTools sets tool connections up. The session and account stores have to
// be open already.
func (s *Server) startTools(cfg toolconn.Config, redirectURL string) error {
	u, err := url.Parse(redirectURL)
	if err != nil || u.Host == "" {
		return errors.New("hub: tool servers need the hub's own address: set the OIDC redirect URL")
	}
	s.tools = toolconn.New(toolconn.Options{
		Config:  cfg,
		MetaDir: s.metaDir,
		Origin:  u.Scheme + "://" + u.Host,
		Live:    s.toolSessionLive,
		Report:  reportTools,

		SweepEvery: s.hubCfg.toolSweepEvery,
	})
	if err := s.tools.Err(); err != nil {
		logging.Error(logging.CategoryAuth, err)
	}
	return nil
}

// reportTools logs what went wrong at a tool server: its name, what was tried,
// how long that took and one of toolconn's own texts. Nothing in it is a
// person's, a server's or a secret.
func reportTools(server, doing string, took time.Duration, err error) {
	var fault *toolconn.Fault
	if errors.As(err, &fault) || errors.Is(err, toolconn.ErrStore) {
		logging.Error(logging.CategoryAuth, fmt.Errorf("tool server %s: %s failed after %s: %w", server, doing, took.Round(time.Millisecond), err))
	}
}

// toolSessionLive is toolconn's view of the session and account stores.
func (s *Server) toolSessionLive(id, subject string) (time.Time, bool, error) {
	rec, ok, err := s.sessions.Lookup(id)
	if err != nil || !ok || rec.Subject != subject {
		return time.Time{}, false, err
	}
	disabled, err := s.accounts.SubjectDisabled(subject)
	return rec.ExpiresAt, err == nil && !disabled, err
}

// giveToolKey is oidc.Config.SessionStarted: every sign-in gets its key here and
// nowhere else, so two tabs can never each make one. It replaces the key of the
// session the browser came with, if any, whose logins nothing could open or
// revoke after that. So they end now.
func (s *Server) giveToolKey(w http.ResponseWriter, r *http.Request, sess oidc.Session, expiry time.Time) {
	if old, ok := s.oidcAuth.SessionFromRequest(r); ok && old.ID != sess.ID {
		s.endToolSession(old.ID, s.toolKey(r, old.ID))
	}
	s.setToolKey(w, s.tools.NewKey(sess.ID), expiry)
}

// keepToolKey lets the key last as long as its session, which was just extended.
func (s *Server) keepToolKey(w http.ResponseWriter, r *http.Request, session string, expiry time.Time) {
	if s.tools == nil {
		return
	}
	if c, err := r.Cookie(s.toolKeyCookie()); err == nil && s.toolKey(r, session).Valid() {
		s.setToolKey(w, c.Value, expiry)
	}
}

// setToolKey sets the key's cookie, or clears it with an empty value.
func (s *Server) setToolKey(w http.ResponseWriter, value string, expiry time.Time) {
	maxAge := -1
	if value != "" {
		maxAge = int(time.Until(expiry).Seconds())
	}
	//nolint:gosec // G124 false positive: Secure is a field gosec can't evaluate, as for the hub's other cookies.
	http.SetCookie(w, &http.Cookie{
		Name: s.toolKeyCookie(), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.hubCfg.secureCookies, SameSite: http.SameSiteLaxMode,
	})
}

// toolKey is session's key, if r's browser brought it.
func (s *Server) toolKey(r *http.Request, session string) toolconn.Key {
	c, err := r.Cookie(s.toolKeyCookie())
	if err != nil {
		return toolconn.Key{}
	}
	return s.tools.ReadKey(session, c.Value)
}

// toolCaller is the person and browser session behind a request that
// admitToolConn let in.
func (s *Server) toolCaller(r *http.Request) toolconn.Caller {
	session := sessionIDFrom(r.Context())
	return toolconn.Caller{Session: session, Subject: claimsFrom(r.Context()).Subject, Key: s.toolKey(r, session)}
}

// endToolSession ends what a browser session was connected to. Call it once the
// session itself is over, so nothing new can start under it.
func (s *Server) endToolSession(id string, key toolconn.Key) {
	if s.tools == nil {
		return
	}
	if err := s.tools.EndSession(id, key); err != nil {
		logging.Error(logging.CategoryAuth, fmt.Errorf("ending a session's tool connections: %w", err))
	}
}

// endToolSubject ends what a person was connected to, in every browser.
func (s *Server) endToolSubject(subject string) {
	if s.tools == nil {
		return
	}
	if err := s.tools.EndSubject(subject); err != nil {
		logging.Error(logging.CategoryAuth, fmt.Errorf("ending an account's tool connections: %w", err))
	}
}

// handleToolLogin is the login of a hub with tool connections. Signing in again
// ends the connections of the session it replaces (giveToolKey), and a provider
// that still knows the person does that without asking them. So another site
// can't start it for somebody who is signed in. A session the gate sends here
// for want of an account doesn't count as signed in, or it would go in circles.
func (s *Server) handleToolLogin(w http.ResponseWriter, r *http.Request) {
	site := r.Header.Get("Sec-Fetch-Site")
	if site == "cross-site" || site == "same-site" {
		if sess, ok := s.oidcAuth.SessionFromRequest(r); ok && s.sessionLive(sess.ID) && !s.sessionHasNoAccount(sess.Subject) {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
	}
	s.oidcAuth.HandleLogin(w, r)
}

// handleToolLogout is the logout of a hub with tool connections. The browser is
// here with its key, so this is the moment its logins can be revoked at their
// servers. Whatever happens here, oidc's logout ends the session and then
// EndSession removes what is left.
func (s *Server) handleToolLogout(w http.ResponseWriter, r *http.Request) {
	if sess, ok := s.oidcAuth.SessionFromRequest(r); ok && s.sameOrigin(r) {
		s.endToolSession(sess.ID, s.toolKey(r, sess.ID))
		s.setToolKey(w, "", time.Time{})
	}
	s.oidcAuth.HandleLogout(w, r)
}

// isToolConnPath reports whether path is one of tool connections' routes.
func isToolConnPath(path string) bool {
	return path == toolConnsPath || strings.HasPrefix(path, toolConnsPath+"/") || strings.HasPrefix(path, toolSignInPrefix)
}

// admitToolConn lets only a person's own browser session reach their tool
// connections, and writes the refusal otherwise. No other credential will do:
// not the admin push token, a device token or a forwarded agent, which all act
// for somebody without being their browser. A change must come from the hub's
// own pages. A sign-in's callback without a session gets a plain refusal and no
// login redirect, which would carry its code along.
func (s *Server) admitToolConn(w http.ResponseWriter, r *http.Request, c identity.Claims, sess *oidc.Session) bool {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case (sess == nil || c.Subject == "") && (c.Admin || c.Authenticated()):
		http.Error(w, "forbidden: this requires a browser session", http.StatusForbidden)
	case sess == nil || c.Subject == "":
		http.Error(w, "unauthorized: login required", http.StatusUnauthorized)
	case r.Method != http.MethodGet && r.Method != http.MethodHead && !s.sameOrigin(r):
		http.Error(w, "forbidden: this must come from the hub's own pages", http.StatusForbidden)
	default:
		return true
	}
	return false
}
