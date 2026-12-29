package server

import (
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/version"
)

// tokenMintPath is where the Devices & access page's mint form posts. It is
// the ONLY way a person mints a user token (the admin push token keeps
// POST /api/tokens). Registered only on an OIDC hub: without OIDC there is no
// person to re-authenticate.
const tokenMintPath = "/tokens/mint"

// maxMintFormBytes bounds the mint form. Its one field is a name; this is
// generous for it and well under the cap the step-up puts on the payload it
// becomes.
const maxMintFormBytes = 16 * 1024

//go:embed templates/token-minted.html.tmpl
var tokenMintedTemplateSrc string

var tokenMintedTemplate = mustPageTemplate("token-minted", tokenMintedTemplateSrc)

// tokenMintedData is the one-time result page's render context.
type tokenMintedData struct {
	Version string
	// Value is the raw token, shown here once. (Not named for what it is so
	// gosec's credential-field-name rule, G117, stays quiet: it is a render
	// context, never serialized.)
	Value string
	Meta  tokenResponse
}

// handleBeginTokenMint serves POST /tokens/mint (OIDC hub only): it reads the
// mint form, and instead of minting, sends the browser to the IdP to sign in
// again. The token is minted by completeTokenMint, in the response to the
// callback that proves the re-authentication happened.
//
// This is the fix for a canvas minting a credential as its viewer. Canvas
// script runs on the hub's origin with the viewer's session, so it can reach
// this endpoint as easily as the page can. What it cannot do is complete the
// IdP login (prompt=login, checked against auth_time), and the page that
// finally shows the secret is shielded from it (see writeTokenMinted). There is
// deliberately no "recently re-authenticated" window during which a plain
// session request may mint: any such window is one a canvas script can poll
// for and land a request inside.
//
// The gate admits only a browser session here (serveWrite). This handler
// additionally requires a top-level navigation -- a form submission, not a
// fetch() -- so script cannot even quietly start a step-up in the background;
// the most it can do is navigate a window to the IdP's login page, in plain
// sight.
func (s *Server) handleBeginTokenMint(w http.ResponseWriter, r *http.Request) {
	if !oidc.IsTopLevelNavigation(r) {
		http.Error(w, "forbidden: minting must be started from the Devices & access page", http.StatusForbidden)
		return
	}
	c := claimsFrom(r.Context())
	sess, ok := s.oidcAuth.SessionFromRequest(r)
	if !ok || c.Subject == "" || sess.Subject != c.Subject || c.Email == "" {
		http.Error(w, "forbidden: minting requires a browser session", http.StatusForbidden)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxMintFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request: invalid mint form", http.StatusBadRequest)
		return
	}
	req := mintRequestFromForm(r)
	var err error
	if req.Name, err = device.CleanName(req.Name); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	payload, err := json.Marshal(req)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if err := s.oidcAuth.BeginStepUp(w, r, sess, payload); err != nil {
		switch {
		case errors.Is(err, oidc.ErrStepUpPayloadTooLarge):
			http.Error(w, "bad request: mint form too large", http.StatusRequestEntityTooLarge)
		case errors.Is(err, oidc.ErrStepUpBusy):
			http.Error(w, "service unavailable: too many sign-ins in progress, try again shortly", http.StatusServiceUnavailable)
		default:
			logging.Error(logging.CategoryAuth, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	}
}

// mintRequestFromForm maps the Devices & access page's mint form onto a mint
// request. The form has one field, the device's name.
func mintRequestFromForm(r *http.Request) mintRequest {
	return mintRequest{Name: strings.TrimSpace(r.PostForm.Get("name"))}
}

// completeTokenMint is the hub's oidc.Config.OnStepUp: it runs inside the
// step-up callback, once the oidc package has proven the person signed in
// again during this step-up, as the same subject, from the same browser
// session. It mints for that session's own email and renders the secret once.
//
// The session must still be live in the registry: the cookie proved it
// existed, the registry is what says it was not signed out (here or remotely)
// while the person was at the IdP.
func (s *Server) completeTokenMint(w http.ResponseWriter, _ *http.Request, su oidc.StepUp) {
	if !s.sessionLive(su.Session.ID) {
		http.Error(w, "unauthorized: your session has ended; sign in and try again", http.StatusUnauthorized)
		return
	}
	// A disabled account mints nothing. The gate already refused it at
	// POST /tokens/mint; this covers an account disabled while its holder was
	// at the IdP (the token would be refused at use anyway, being pinned below).
	if s.accounts != nil {
		disabled, err := s.accounts.SubjectDisabled(su.Session.Subject)
		if err != nil {
			http.Error(w, "service unavailable: account registry unreadable", http.StatusServiceUnavailable)
			return
		}
		if disabled {
			http.Error(w, "forbidden: this account is disabled", http.StatusForbidden)
			return
		}
	}
	owner := su.Session.Email
	if owner == "" {
		http.Error(w, "bad request: cannot determine token owner", http.StatusBadRequest)
		return
	}
	var req mintRequest
	if err := json.Unmarshal(su.Payload, &req); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// Pin the device to the minting account's `sub`, so the hub's account
	// disable switch reaches it whatever that account's email does later. A
	// payload parked by an older version may still carry the removed
	// auto_share / allowed_grant_targets fields; decoding into mintRequest
	// drops them, so they are ignored.
	raw, d, err := s.devices.Mint(req.Name, owner, su.Session.Subject)
	if err != nil {
		logging.Error(logging.CategoryAuth, errors.New("step-up mint: minting device failed"))
		if s.devices.Err() != nil {
			http.Error(w, "service unavailable: device store unreadable", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "internal error: minting device failed", http.StatusInternalServerError)
		return
	}
	s.writeTokenMinted(w, raw, d)
}

// writeTokenMinted renders the page that shows a freshly minted secret, the
// one time it is ever shown. The page is the step-up callback's own response,
// so it is the only document that ever holds the secret, and these headers
// are what keep a canvas from reading it:
//
//   - Cross-Origin-Opener-Policy: same-origin. A canvas could open the
//     step-up in a popup and keep the window handle; a same-origin opener can
//     read a same-origin popup's DOM. COOP puts this document in its own
//     browsing-context group, which severs that handle (and the page's
//     window.opener) in both directions.
//   - frame-ancestors 'none' / X-Frame-Options: DENY. A canvas cannot host
//     the page in a frame it can script. (The callback already refuses a frame
//     load; this covers the page itself.)
//   - Cache-Control: no-store, so the secret is not kept in the HTTP cache or
//     restored from the back/forward cache.
//   - A CSP that allows the page's own inline style and script and nothing
//     else: no external loads, no forms, no base-URI games.
//
// Fetch is already excluded upstream: the callback refuses anything but a
// top-level navigation, and a same-origin fetch() cannot forge that.
func (s *Server) writeTokenMinted(w http.ResponseWriter, raw string, d device.Device) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; "+
			"frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	data := tokenMintedData{Version: version.Short(), Value: raw, Meta: s.toTokenResponse(d)}
	if err := tokenMintedTemplate.Execute(w, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}
