package oidc

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"sync"
	"time"

	coreoidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Step-up re-authentication.
//
// A step-up is a second authorization-code round trip, started by an
// already-signed-in browser, that asks the IdP to authenticate the person
// AGAIN (prompt=login, max_age=0) and then proves it did, from the ID token's
// auth_time. The hub uses it to gate an action a live session alone must not
// be able to perform: minting a persistent credential.
//
// Why the session alone is not enough: a canvas is agent-authored HTML served
// from the hub's own origin, so its script runs with the viewer's session and
// can call any same-origin endpoint the viewer could. Anything gated on "has a
// session" is therefore reachable by whoever wrote the canvas. A step-up adds
// the one thing that script cannot produce by itself -- the person typing their
// credentials into the IdP -- and the action is COMPLETED inside the callback
// that proves it, never in a later request a script could time to land inside
// a freshness window.
//
// Everything here is IdP-agnostic: prompt, max_age, and auth_time are all
// standard OpenID Connect Core 1.0 (§3.1.2.1, §2), and nothing below is
// specific to any one provider.

const (
	// stepUpTTL bounds how long a started step-up may sit before its callback --
	// the same budget a login gets (flowTTL): enough for a human to complete an
	// IdP login, MFA included.
	stepUpTTL = flowTTL

	// stepUpClockSkew is how far the IdP's clock may run behind the hub's
	// before a genuinely fresh auth_time reads as predating the step-up. The
	// two normally share NTP; this only absorbs drift. It is deliberately
	// small: it is also the slack an IdP that ignored prompt=login would get
	// on a login the person had made just before.
	stepUpClockSkew = 30 * time.Second

	// MaxStepUpPayload caps the opaque payload a step-up carries from its start
	// to its completion, so the pending store's memory stays bounded by its
	// entry count.
	MaxStepUpPayload = 8 * 1024

	// maxPendingStepUps bounds the pending store as a whole, and
	// maxPendingStepUpsPerSession bounds what one session may hold in it, so a
	// script hammering the start endpoint cannot crowd out anyone else: past its
	// own cap a session's OLDEST pending step-up is dropped, and the global cap
	// is reached only by hundreds of sessions at once.
	maxPendingStepUps           = 1024
	maxPendingStepUpsPerSession = 4
)

// ErrStepUpUnavailable is returned by BeginStepUp when the Authenticator was
// built without a Config.OnStepUp hook: a step-up that could never complete is
// refused at its start rather than sending the person to the IdP for nothing.
var ErrStepUpUnavailable = errors.New("oidc: step-up is not configured")

// ErrStepUpPayloadTooLarge is returned by BeginStepUp for a payload over
// MaxStepUpPayload.
var ErrStepUpPayloadTooLarge = errors.New("oidc: step-up payload too large")

// ErrStepUpBusy is returned by BeginStepUp when the pending store is full.
var ErrStepUpBusy = errors.New("oidc: too many step-ups in progress")

// StepUp is what a completed step-up hands Config.OnStepUp: the browser
// session that started AND finished it (the same one, checked), the instant
// the person re-authenticated at the IdP, and the payload BeginStepUp was
// given, byte for byte.
type StepUp struct {
	Session  Session
	AuthTime time.Time
	Payload  []byte
}

// pendingStepUp is one started-but-not-completed step-up. It lives only in
// the Authenticator's memory, keyed by its state: nothing about it is handed
// to the browser except that state (in the IdP redirect), so there is no
// cookie to steal or replay, and taking it out of the store is what makes it
// single-use.
type pendingStepUp struct {
	nonce     string
	verifier  string
	sessionID string
	subject   string
	payload   []byte
	started   time.Time
	expires   time.Time
}

// stepUpStore is the in-memory pending set. A hub restart drops it, which
// fails any step-up in flight; the person simply starts again.
type stepUpStore struct {
	mu sync.Mutex
	m  map[string]pendingStepUp
}

// put records p under state. It prunes expired entries, keeps the session
// under its own cap by evicting that session's oldest entry, and refuses only
// when the store as a whole is full.
func (s *stepUpStore) put(state string, p pendingStepUp, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]pendingStepUp)
	}
	var (
		mine        int
		oldestState string
		oldest      time.Time
	)
	for k, v := range s.m {
		if !now.Before(v.expires) {
			delete(s.m, k)
			continue
		}
		if v.sessionID != p.sessionID {
			continue
		}
		mine++
		if oldestState == "" || v.started.Before(oldest) {
			oldestState, oldest = k, v.started
		}
	}
	if mine >= maxPendingStepUpsPerSession {
		delete(s.m, oldestState)
	}
	if len(s.m) >= maxPendingStepUps {
		return ErrStepUpBusy
	}
	s.m[state] = p
	return nil
}

// take removes and returns the entry for state. It reports found even for an
// expired entry, so the caller can fail it as a step-up rather than mistake it
// for some other callback; either way the entry is gone afterwards.
func (s *stepUpStore) take(state string) (pendingStepUp, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.m[state]
	if ok {
		delete(s.m, state)
	}
	return p, ok
}

// IsTopLevelNavigation reports whether r is a browser loading a document into
// a top-level window -- a link followed, a form submitted, a redirect from the
// IdP -- as opposed to a fetch()/XMLHttpRequest or a load into a frame.
//
// It reads the Fetch Metadata headers (Sec-Fetch-Mode, Sec-Fetch-Dest), which
// script cannot set: they are forbidden request headers the browser fills in
// itself. A same-origin script calling fetch() always sends a Mode other than
// "navigate", and a document loaded into an <iframe> sends Dest "iframe".
//
// It FAILS CLOSED on their absence. Every current browser sends them, and the
// only caller that legitimately reaches a step-up endpoint is a browser; a
// request without them is either a very old browser or not a browser at all.
func IsTopLevelNavigation(r *http.Request) bool {
	return r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
}

// BeginStepUp starts a step-up for sess and redirects the browser to the IdP.
// payload is carried server-side, untouched, to Config.OnStepUp once the step-up
// completes; it never leaves the hub.
//
// The redirect asks for a fresh authentication with BOTH standard levers:
// prompt=login (re-prompt even with a live IdP session) and max_age=0 (which
// additionally obliges the IdP to put auth_time in the ID token -- OIDC Core
// §3.1.2.1). The callback does not trust either to have been honoured: it
// checks auth_time against the moment the step-up started.
//
// On error nothing has been written; the caller answers the request. The
// redirect is a 303 so a form POST that starts it becomes a GET at the IdP.
func (a *Authenticator) BeginStepUp(w http.ResponseWriter, r *http.Request, sess Session, payload []byte) error {
	if a.onStepUp == nil {
		return ErrStepUpUnavailable
	}
	if len(payload) > MaxStepUpPayload {
		return ErrStepUpPayloadTooLarge
	}
	state, err := randToken()
	if err != nil {
		return err
	}
	nonce, err := randToken()
	if err != nil {
		return err
	}
	verifier := oauth2.GenerateVerifier()
	now := a.now()
	p := pendingStepUp{
		nonce:     nonce,
		verifier:  verifier,
		sessionID: sess.ID,
		subject:   sess.Subject,
		payload:   append([]byte(nil), payload...),
		started:   now,
		expires:   now.Add(stepUpTTL),
	}
	if err := a.stepUps.put(state, p, now); err != nil {
		return err
	}
	authURL := a.oauth2.AuthCodeURL(state,
		coreoidc.Nonce(nonce),
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("prompt", "login"),
		oauth2.SetAuthURLParam("max_age", "0"),
	)
	http.Redirect(w, r, authURL, http.StatusSeeOther)
	return nil
}

// completeStepUp finishes the step-up p, whose state the callback just took
// out of the pending store. Every check below fails closed, and the pending
// entry is already gone, so a failed attempt cannot be retried with the same
// state -- the person starts again.
//
// What it proves before handing over to OnStepUp:
//
//   - the callback is a top-level document navigation, so the response --
//     which OnStepUp uses to show a one-time secret -- is not being read by a
//     same-origin fetch() or rendered into a frame a canvas controls;
//   - the browser presenting it still holds the SAME session that started it
//     (an attacker's own step-up callback delivered to a victim fails here);
//   - the code exchange, ID token, and nonce verify exactly as a login does;
//   - the ID token names the same subject the session does;
//   - auth_time is present and no earlier than the step-up's start (less
//     stepUpClockSkew) -- i.e. the person authenticated during THIS step-up,
//     whatever the IdP did with prompt and max_age.
func (a *Authenticator) completeStepUp(w http.ResponseWriter, r *http.Request, p pendingStepUp) {
	if !IsTopLevelNavigation(r) {
		a.stepUpFail(w, http.StatusForbidden, "step-up: callback is not a top-level navigation")
		return
	}
	now := a.now()
	if !now.Before(p.expires) {
		a.stepUpFail(w, http.StatusBadRequest, "step-up: expired")
		return
	}
	if r.URL.Query().Get("error") != "" {
		a.stepUpFail(w, http.StatusUnauthorized, "step-up: identity provider returned an error")
		return
	}
	sess, ok := a.SessionFromRequest(r)
	if !ok || subtle.ConstantTimeCompare([]byte(sess.ID), []byte(p.sessionID)) != 1 || sess.Subject != p.subject {
		a.stepUpFail(w, http.StatusForbidden, "step-up: session does not match the one that started it")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		a.stepUpFail(w, http.StatusBadRequest, "step-up: missing authorization code")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	token, err := a.oauth2.Exchange(ctx, code, oauth2.VerifierOption(p.verifier))
	if err != nil {
		a.stepUpFail(w, http.StatusUnauthorized, "step-up: token exchange failed")
		return
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		a.stepUpFail(w, http.StatusUnauthorized, "step-up: no id_token in token response")
		return
	}
	idToken, err := a.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		a.stepUpFail(w, http.StatusUnauthorized, "step-up: id_token verification failed")
		return
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(p.nonce)) != 1 {
		a.stepUpFail(w, http.StatusUnauthorized, "step-up: nonce mismatch")
		return
	}
	if idToken.Subject != p.subject {
		a.stepUpFail(w, http.StatusForbidden, "step-up: re-authenticated as a different subject")
		return
	}

	// auth_time is a JSON number of seconds since the epoch. It is decoded as
	// a float so an IdP that emits a fractional value still parses; absence (or
	// a non-number) is a refusal, because a step-up the hub cannot date is one
	// it cannot tell apart from a reused IdP session.
	var claims struct {
		AuthTime *float64 `json:"auth_time"`
	}
	if err := idToken.Claims(&claims); err != nil || claims.AuthTime == nil {
		a.stepUpFail(w, http.StatusUnauthorized, "step-up: id_token has no auth_time")
		return
	}
	authTime := time.Unix(int64(*claims.AuthTime), 0)
	if authTime.Before(p.started.Add(-stepUpClockSkew)) {
		a.stepUpFail(w, http.StatusUnauthorized, "step-up: authentication predates the step-up")
		return
	}

	a.onStepUp(w, r, StepUp{Session: sess, AuthTime: authTime, Payload: p.payload})
}

// stepUpFail logs a coarse reason and answers with a plain error that tells
// the person what to do next. Like fail, the response carries no internal
// detail and the reason no request-derived data.
func (a *Authenticator) stepUpFail(w http.ResponseWriter, status int, reason string) {
	if a.logFailure != nil {
		a.logFailure(reason)
	}
	http.Error(w, "re-authentication failed: nothing was created. Go back to Devices & access and try again.", status)
}
