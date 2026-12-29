package oidc

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	coreoidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Fresh login.
//
// A fresh login is an authorization-code round trip that does NOT need, and
// does NOT create, a browser session. It asks the IdP to authenticate the
// person right now (prompt=login, max_age=0), proves it did from the ID
// token's auth_time, and hands the verified identity to Config.OnFreshLogin
// inside the callback's own response. The hub uses it to sign a CLI in as a
// device of the person (`scrim login`).
//
// It clears the same bar as a step-up (stepup.go) -- the person typed their
// credentials at the IdP during THIS flow, checked against auth_time, and the
// gated action completes in the callback rather than in a later request a
// script could time -- without requiring a session first. A step-up is bound
// to a live session because it extends one; a CLI login starts from a browser
// that may never have signed in to the hub, and would otherwise make the
// person sign in twice in a row (once for a session, once for the step-up).
//
// Like the login flow (HandleLogin), its per-attempt state travels in a
// signed, short-lived cookie rather than in server memory: the start of a
// fresh login is reachable without any credential, so a server-side pending
// store would be something an anonymous caller could fill. The cookie also
// binds the callback to the browser that started it.

const (
	// freshCookieName carries the signed per-attempt fresh-login state between
	// BeginFreshLogin and the callback. Cleared the moment the callback
	// consumes it.
	freshCookieName = "scrim_oidc_fresh"

	// MaxFreshLoginPayload caps the opaque payload a fresh login carries. It
	// rides in a cookie, which a browser drops silently past ~4KB.
	MaxFreshLoginPayload = 1024
)

// ErrFreshLoginUnavailable is returned by BeginFreshLogin when the
// Authenticator was built without a Config.OnFreshLogin hook.
var ErrFreshLoginUnavailable = errors.New("oidc: fresh login is not configured")

// ErrFreshLoginPayloadTooLarge is returned by BeginFreshLogin for a payload
// over MaxFreshLoginPayload.
var ErrFreshLoginPayloadTooLarge = errors.New("oidc: fresh login payload too large")

// FreshLogin is what a completed fresh login hands Config.OnFreshLogin: the
// identity the verified ID token asserts (already recorded through
// Config.UpsertAccount, and not disabled), the instant the person
// authenticated, and the payload BeginFreshLogin was given, byte for byte.
type FreshLogin struct {
	Profile  Profile
	AuthTime time.Time
	Payload  []byte
}

// freshFlow is the signed cookie payload of one fresh login in flight.
type freshFlow struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Started  int64  `json:"started"` // unix seconds
	Payload  []byte `json:"payload"`
	Expiry   int64  `json:"exp"` // unix seconds
}

// encodeFresh signs ff valid until expiry.
func (s signer) encodeFresh(ff freshFlow, expiry time.Time) string {
	ff.Expiry = expiry.Unix()
	payload, _ := json.Marshal(ff)
	return s.sign(payload)
}

// decodeFresh verifies value's signature and returns the flow. Unlike the
// other decoders it does NOT refuse an expired flow: the callback reports that
// one as an expired fresh login rather than mistaking it for some other
// callback. Callers check Expiry themselves.
func (s signer) decodeFresh(value string) (freshFlow, error) {
	payload, err := s.verify(value)
	if err != nil {
		return freshFlow{}, err
	}
	var ff freshFlow
	if err := json.Unmarshal(payload, &ff); err != nil || ff.State == "" {
		return freshFlow{}, errBadCookie
	}
	return ff, nil
}

// BeginFreshLogin starts a fresh login and redirects the browser to the IdP.
// payload is carried, signed, to Config.OnFreshLogin once the login completes.
//
// The redirect asks for a fresh authentication with prompt=login and
// max_age=0, and the callback does not trust either to have been honoured: it
// checks auth_time against the moment this call ran.
//
// On error nothing has been written; the caller answers the request. The
// redirect is a 303 so a form POST that starts it becomes a GET at the IdP.
func (a *Authenticator) BeginFreshLogin(w http.ResponseWriter, r *http.Request, payload []byte) error {
	if a.onFreshLogin == nil {
		return ErrFreshLoginUnavailable
	}
	if len(payload) > MaxFreshLoginPayload {
		return ErrFreshLoginPayloadTooLarge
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
	ff := freshFlow{
		State:    state,
		Nonce:    nonce,
		Verifier: verifier,
		Started:  now.Unix(),
		Payload:  append([]byte(nil), payload...),
	}
	a.setCookie(w, freshCookieName, a.freshSigner.encodeFresh(ff, now.Add(flowTTL)), flowTTL)

	authURL := a.oauth2.AuthCodeURL(state,
		coreoidc.Nonce(nonce),
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("prompt", "login"),
		oauth2.SetAuthURLParam("max_age", "0"),
	)
	http.Redirect(w, r, authURL, http.StatusSeeOther)
	return nil
}

// freshFlowFor returns the fresh login r's callback completes: the browser
// carries a validly signed fresh-login cookie whose state is the one the IdP
// returned. Anything else is not a fresh-login callback.
func (a *Authenticator) freshFlowFor(r *http.Request) (freshFlow, bool) {
	cookie, err := r.Cookie(a.cookieName(freshCookieName))
	if err != nil {
		return freshFlow{}, false
	}
	ff, err := a.freshSigner.decodeFresh(cookie.Value)
	if err != nil {
		return freshFlow{}, false
	}
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(ff.State)) != 1 {
		return freshFlow{}, false
	}
	return ff, true
}

// completeFreshLogin finishes the fresh login ff. The cookie is cleared first,
// so whether it succeeds or not the attempt cannot be replayed (and the IdP's
// code is single-use besides). Every check fails closed.
//
// What it proves before handing over to OnFreshLogin:
//
//   - the callback is a top-level document navigation, not a fetch() or a
//     frame load a canvas controls;
//   - the code exchange, ID token, and nonce verify exactly as a login does,
//     and the token names a subject;
//   - auth_time is present and no earlier than the flow's start (less
//     stepUpClockSkew): the person authenticated during THIS flow;
//   - the account is recorded and not disabled (Config.UpsertAccount).
func (a *Authenticator) completeFreshLogin(w http.ResponseWriter, r *http.Request, ff freshFlow) {
	a.clearCookie(w, freshCookieName)

	if !IsTopLevelNavigation(r) {
		a.freshFail(w, http.StatusForbidden, "fresh login: callback is not a top-level navigation")
		return
	}
	now := a.now()
	if now.Unix() >= ff.Expiry {
		a.freshFail(w, http.StatusBadRequest, "fresh login: expired")
		return
	}
	if r.URL.Query().Get("error") != "" {
		a.freshFail(w, http.StatusUnauthorized, "fresh login: identity provider returned an error")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		a.freshFail(w, http.StatusBadRequest, "fresh login: missing authorization code")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	token, err := a.oauth2.Exchange(ctx, code, oauth2.VerifierOption(ff.Verifier))
	if err != nil {
		a.freshFail(w, http.StatusUnauthorized, "fresh login: token exchange failed")
		return
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		a.freshFail(w, http.StatusUnauthorized, "fresh login: no id_token in token response")
		return
	}
	idToken, err := a.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		a.freshFail(w, http.StatusUnauthorized, "fresh login: id_token verification failed")
		return
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(ff.Nonce)) != 1 {
		a.freshFail(w, http.StatusUnauthorized, "fresh login: nonce mismatch")
		return
	}
	if idToken.Subject == "" {
		a.freshFail(w, http.StatusUnauthorized, "fresh login: id_token has no subject")
		return
	}

	var claims struct {
		Email         string    `json:"email"`
		EmailVerified claimBool `json:"email_verified"`
		Name          string    `json:"name"`
		Groups        []string  `json:"groups"`
		AuthTime      *float64  `json:"auth_time"`
	}
	if err := idToken.Claims(&claims); err != nil || claims.AuthTime == nil {
		a.freshFail(w, http.StatusUnauthorized, "fresh login: id_token has no auth_time")
		return
	}
	authTime := time.Unix(int64(*claims.AuthTime), 0)
	if authTime.Before(time.Unix(ff.Started, 0).Add(-stepUpClockSkew)) {
		a.freshFail(w, http.StatusUnauthorized, "fresh login: authentication predates the login")
		return
	}

	claims.Name, claims.Email = boundProfile(claims.Name, claims.Email)
	profile := Profile{
		Subject:       idToken.Subject,
		Email:         claims.Email,
		EmailVerified: bool(claims.EmailVerified),
		Name:          claims.Name,
		Groups:        claims.Groups,
	}
	// The same account rule a browser login applies: record (or refresh) the
	// person, and refuse a disabled account, before anything is handed out.
	if a.upsertAccount != nil {
		err := a.upsertAccount(profile)
		if errors.Is(err, ErrAccountDisabled) {
			a.freshFail(w, http.StatusForbidden, "fresh login: account is disabled")
			return
		}
		if err != nil {
			a.freshFail(w, http.StatusInternalServerError, "fresh login: recording account failed")
			return
		}
	}

	a.onFreshLogin(w, r, FreshLogin{Profile: profile, AuthTime: authTime, Payload: ff.Payload})
}

// freshFail logs a coarse reason and answers with a plain error that tells
// the person what to do next. The response carries no internal detail and the
// reason no request-derived data.
func (a *Authenticator) freshFail(w http.ResponseWriter, status int, reason string) {
	if a.logFailure != nil {
		a.logFailure(reason)
	}
	http.Error(w, "sign-in failed: nothing was created. Run scrim login again.", status)
}
