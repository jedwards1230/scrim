package server

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/identity"
)

// claimsCtxKey is the private context key under which withHubGate stashes the
// request's resolved identity.Claims, read back by handlers via claimsFrom.
type claimsCtxKey struct{}

// deviceCtxKey is the private context key under which withHubGate stashes the
// device whose token resolved the request's claims (nil for admin/session/
// anonymous), so the canvas shell can bind the frame token it mints to it.
type deviceCtxKey struct{}

// sessionIDCtxKey is the private context key under which withHubGate stashes
// the id of the browser session that authenticated the request, so the canvas
// shell can bind the frame token it mints to that session (see frames.go).
type sessionIDCtxKey struct{}

// withSessionID returns ctx carrying the authenticating session's id.
func withSessionID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionIDCtxKey{}, id)
}

// sessionIDFrom returns the id of the browser session that authenticated the
// request, or "" when it was not session-authenticated.
func sessionIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(sessionIDCtxKey{}).(string)
	return id
}

// withDevice returns ctx carrying the resolving device.
func withDevice(ctx context.Context, tok *device.Device) context.Context {
	return context.WithValue(ctx, deviceCtxKey{}, tok)
}

// deviceFrom returns the device that resolved the request's claims, or nil
// when the caller is admin, an OIDC session, or anonymous.
func deviceFrom(ctx context.Context) *device.Device {
	tok, _ := ctx.Value(deviceCtxKey{}).(*device.Device)
	return tok
}

// withClaims returns ctx carrying c. The hub gate calls this once per request
// after resolving identity, so every downstream handler reads the same claims
// without re-deriving them.
func withClaims(ctx context.Context, c identity.Claims) context.Context {
	return context.WithValue(ctx, claimsCtxKey{}, c)
}

// claimsFrom returns the claims stashed by withHubGate, or the zero
// (anonymous) Claims when none are present -- e.g. the default daemon, whose
// withAuth gate never stashes claims, or a direct handler call in a unit test.
func claimsFrom(ctx context.Context) identity.Claims {
	c, _ := ctx.Value(claimsCtxKey{}).(identity.Claims)
	return c
}

// ownerFromClaims derives the owner id to stamp on a canvas created/pushed by
// the given claims: the principal's email when it has one (an OIDC session, a
// user token, or a gateway-forwarded actor), otherwise "admin" -- the id
// legacy/bootstrap canvases and the global push token own.
func ownerFromClaims(c identity.Claims) string {
	if c.Email != "" {
		return c.Email
	}
	return "admin"
}

// adminLabel is the owner label recorded for what the admin push token made,
// and what an empty (legacy) owner is treated as.
const adminLabel = "admin"

// ownerOrAdmin normalizes a stored owner for an enforcement decision: an empty
// owner (a legacy canvas whose meta predates ownership, before the #55 startup
// migration writes it) is treated as admin-owned, matching the post-migration
// state so enforcement is correct even before that sweep runs.
func ownerOrAdmin(owner canvas.Ref) canvas.Ref {
	if owner.Address == "" {
		return canvas.Ref{Address: adminLabel}
	}
	return owner
}

// isAdminOwner reports whether owner names the admin principal, compared the
// way the actor check does (trimmed, case-folded): "Admin" and " admin " are
// the admin principal too wherever it is refused or held to the recovery
// rule, so a near-miss spelling cannot slip past either.
func isAdminOwner(owner string) bool {
	return strings.EqualFold(strings.TrimSpace(owner), adminLabel)
}

// actorHeaderIssuer carries the issuer (`iss`) of the token scrim mcp
// validated for a forwarded actor (OAuth plane only). It is deliberately not
// in actorHeaders: it never makes a request a forwarded one, and on its own it
// changes nothing.
const actorHeaderIssuer = "X-Scrim-Actor-Issuer"

// attestedAccount returns subject when an attestor-forwarded actor may be
// taken for that account (#208): only on the OAuth plane -- a client id is
// present -- and only when the token's issuer is this hub's own OIDC issuer,
// compared exactly, as OIDC compares issuers, and named once. Any other actor (an HMAC-plane
// one, a token from another issuer, or one with no issuer) is no account, so
// nothing records a subject for it.
func (s *Server) attestedAccount(r *http.Request, subject string) string {
	if s.hubCfg == nil || s.hubCfg.oidcIssuer == "" {
		return ""
	}
	if strings.TrimSpace(r.Header.Get(actorHeaderClientID)) == "" {
		return ""
	}
	// Exactly one issuer: with several, which one the token carried is not
	// known.
	if iss := r.Header.Values(actorHeaderIssuer); len(iss) != 1 || iss[0] != s.hubCfg.oidcIssuer {
		return ""
	}
	return subject
}

// withAccount fills the account fields of a person's claims (#208): on an
// Accounts hub, Account and Addresses from the account store's record for
// subject -- the session's IdP subject, the account a device acts as
// (deviceAccount), or an attested forwarded actor's id (attestedAccount) --
// when it has one; on an Open hub, EmailMatch. A subject with no record, or a
// store that cannot be read, leaves them empty: the credential then acts as no
// account, which the gate refuses (admitAccountless) or, for a browser
// session, treats as anonymous (resolveClaims); an unreadable store is
// answered 503 before either (admitAccount).
func (s *Server) withAccount(c identity.Claims, subject string) identity.Claims {
	if s.HubMode() != HubModeAccounts {
		c.EmailMatch = true
		return c
	}
	if subject == "" || s.accounts == nil {
		return c
	}
	rec, ok, err := s.accounts.Lookup(subject)
	if err != nil || !ok {
		return c
	}
	c.Account = rec.Subject
	c.Addresses = rec.BoundEmails
	return c
}

// deviceAccount is the account device d acts as on an Accounts hub (#208):
// the one it was minted from, else the one the identity migration pinned it
// to, else -- for a device minted with no subject (by the admin token, or
// before devices recorded one) -- the account its address is bound to now.
// The admin label names no account. A store that cannot be read gives none.
func (s *Server) deviceAccount(d device.Device) string {
	if sub := d.AccountSubject(); sub != "" {
		return sub
	}
	if s.accounts == nil || isAdminOwner(d.OwnerEmail) {
		return ""
	}
	rec, ok, err := s.accounts.ResolveEmail(d.OwnerEmail)
	if err != nil || !ok {
		return ""
	}
	return rec.Subject
}

// personKey is what a person-only rule keys on: on an Accounts hub the
// account the credential acts as, elsewhere its email. Empty for a
// credential that names no person (anonymous, or the admin push token).
func (s *Server) personKey(c identity.Claims) string {
	if s.HubMode() == HubModeAccounts {
		return c.Account
	}
	return c.Email
}

// ownerLabel is the owner label to record on a canvas c creates on an
// Accounts hub, and whether c may own one at all. The label is display only
// (the account decides, identity.Claims.Is), but it is also what an older
// scrim matches if the hub is rolled back, so it is an address the account
// holds: c's email when it is bound to c's account, else the account's first
// bound address, else c's email when it is bound to nobody (an account whose
// identity provider never verified it). An email bound to another account, or
// the admin label, with no bound address to fall back on, is no label: such a
// credential creates nothing, as it created nothing before enforcement moved
// onto the account. A credential with no account owns nothing either.
func (s *Server) ownerLabel(c identity.Claims) (string, bool) {
	if c.Account == "" {
		return "", false
	}
	email := strings.TrimSpace(c.Email)
	key := account.NormalizeEmail(email)
	if key != "" && slices.Contains(c.Addresses, key) {
		return email, true
	}
	if len(c.Addresses) > 0 {
		return c.Addresses[0], true
	}
	if key == "" || isAdminOwner(key) || s.accounts == nil {
		return "", false
	}
	_, bound, err := s.accounts.ResolveEmail(key)
	if err != nil || bound {
		return "", false
	}
	return email, true
}

// ownerRef is the owner to record on a canvas the given claims create. On an
// Accounts hub it is the account the credential acts as
// (identity.Claims.Account) with its ownerLabel; a credential with no label
// is refused before anything is created (recoveryOnly). Elsewhere it is the
// label ownerFromClaims derives and no subject: an Open hub records none.
func (s *Server) ownerRef(c identity.Claims) canvas.Ref {
	if s.HubMode() != HubModeAccounts {
		return canvas.Ref{Address: ownerFromClaims(c)}
	}
	if c.Admin {
		return canvas.Ref{Address: adminLabel}
	}
	label, ok := s.ownerLabel(c)
	if !ok {
		return canvas.Ref{Address: adminLabel}
	}
	return canvas.Ref{Subject: c.Account, Address: label}
}

// maxLinkSecretLen bounds the `?k=` value scrim will treat as a share-link
// secret. canvas.NewLink mints 43-character secrets, so nothing longer can
// open a link grant; the slack is headroom, not a format promise.
const maxLinkSecretLen = 128

// linkSecretFrom returns the raw share-link secret presented on the request as
// the `?k=` query parameter, or "" when none was given -- or when the value is
// longer than any secret scrim mints, which is ignored rather than hashed and
// compared against every link grant.
func linkSecretFrom(r *http.Request) string {
	k := r.URL.Query().Get("k")
	if len(k) > maxLinkSecretLen {
		return ""
	}
	return k
}

// canvasIDFromURLPath extracts the canvas id a request path addresses, for the two
// path families that carry one: the browser view paths (`/c/{id}`, `/c/{id}/…`,
// SSE, favicon) and the per-canvas machine-API paths (`/api/canvases/{id}/…`).
// It returns ok=false for any other path (the index, the `/api/canvases` list,
// `/api/status`) or an invalid id, so the gate can tell a per-canvas visibility
// check apart from a general authenticated read.
func canvasIDFromURLPath(p string) (string, bool) {
	var rest string
	switch {
	case strings.HasPrefix(p, "/c/"):
		rest = p[len("/c/"):]
	case strings.HasPrefix(p, "/api/canvases/"):
		rest = p[len("/api/canvases/"):]
	default:
		return "", false
	}
	id := rest
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		id = rest[:i]
	}
	if id == "" || canvas.ValidateID(id) != nil {
		return "", false
	}
	return id, true
}

// visibleTo filters infos to the canvases the request's claims may view. On a
// hub with no OIDC (or the default daemon), enforcement is off -- the CIDR /
// capability gate is the whole read security -- so every canvas is returned
// unchanged, preserving the pre-identity behavior exactly. Under OIDC it is the
// gallery/list/status privacy filter: private by default, owner + grants only.
func (s *Server) visibleTo(infos []canvas.Info, r *http.Request) []canvas.Info {
	if s.oidcAuth == nil {
		return infos
	}
	c := claimsFrom(r.Context())
	key := linkSecretFrom(r)
	out := make([]canvas.Info, 0, len(infos))
	for _, info := range infos {
		if info.MetaErr != nil {
			// Unreadable metadata is not the admin's canvas: only the bare
			// admin token, which needs no owner, still sees it (and can so
			// find what to repair).
			if c.Admin {
				out = append(out, info)
			}
			continue
		}
		if identity.CanView(ownerOrAdmin(info.Owner), info.Grants, c, key) {
			out = append(out, info)
		}
	}
	return out
}
