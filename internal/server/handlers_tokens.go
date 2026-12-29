package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/identity"
)

// tokenResponse is the secret-free view of a device returned by the
// /api/tokens endpoints (the route keeps its name; what it lists are the
// person's devices). It NEVER carries the hash or the raw secret -- the raw
// value is returned exactly once, by mint, in mintResponse. ExpiresAt is when
// the device stops working if nothing else happens (90 days after its last
// use, capped by its absolute lifetime); Expired says it already has.
type tokenResponse struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	OwnerEmail string     `json:"owner_email"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsed   *time.Time `json:"last_used,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Expired    bool       `json:"expired,omitempty"`
	Revoked    bool       `json:"revoked,omitempty"`
}

// mintResponse is the one-time result of minting a device: the raw token plus
// its metadata. The raw value is shown here and never again.
type mintResponse struct {
	Token string        `json:"token"` // raw secret, shown ONCE
	Meta  tokenResponse `json:"meta"`
}

func (s *Server) toTokenResponse(d device.Device) tokenResponse {
	out := tokenResponse{
		ID:         d.ID,
		Name:       d.Name,
		OwnerEmail: d.OwnerEmail,
		CreatedAt:  d.CreatedAt,
		LastUsed:   d.LastUsed,
		Revoked:    d.Revoked,
		Expired:    s.devices.Expired(d),
	}
	if exp := s.devices.ExpiresAt(d); !exp.IsZero() {
		out.ExpiresAt = &exp
	}
	return out
}

// mintRequest is what a mint asks for, whichever path it arrives by: the
// admin's JSON body on POST /api/tokens, or the browser's form on
// POST /tokens/mint (carried through the step-up as its payload). A device
// acts fully as its owner, so a name is all there is to choose.
type mintRequest struct {
	Name string `json:"name"`
}

// removedMintFields are the per-token policy fields the device model dropped
// (#184): a device acts fully as its owner, and revocation is the control. A
// mint that still sends one is refused rather than silently minting a device
// broader than its caller asked for.
var removedMintFields = []string{"auto_share", "allowed_grant_targets"}

// handleCreateToken serves POST /api/tokens (hub mode only), which is now the
// ADMIN's minting endpoint on an Open hub: the admin push token mints a named
// token for a named owner (defaulting to "admin"). An Accounts hub refuses it:
// there a device is minted by its person, never for them.
//
// A browser session can no longer mint here. A canvas is served from the
// hub's own origin, so its script holds the viewer's session; minting on the
// session alone handed any canvas a long-lived credential acting as whoever
// opened it. A person mints through POST /tokens/mint instead, which
// re-authenticates them at the IdP and mints inside that step-up's callback
// (see handlers_token_mint.go). The gate refuses a session here with 403
// before this handler runs; the Admin check below keeps that true even if the
// gate's branch is ever reordered.
func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	c := claimsFrom(r.Context())
	if !c.Admin {
		writeJSONError(w, http.StatusForbidden, "minting requires re-authentication: use the Devices & access page")
		return
	}
	// On an Accounts hub a device comes from the person it acts as (#192);
	// the gate refuses this already (recoveryOnlyRefusal), this is the second
	// guard.
	if s.HubMode() == HubModeAccounts {
		writeNeedsLogin(w, http.StatusForbidden, adminMintRefusal)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	for _, f := range removedMintFields {
		if _, ok := raw[f]; ok {
			writeJSONError(w, http.StatusBadRequest, f+" is no longer supported: a device acts fully as its owner; revoke it to cut it off")
			return
		}
	}
	var body struct {
		mintRequest
		OwnerEmail string `json:"owner_email"`
	}
	if err := remarshal(raw, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	var err error
	if body.Name, err = device.CleanName(body.Name); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// An absent owner is the admin; a present one is trimmed, and one that is
	// blank after trimming is refused rather than silently becoming the admin.
	// Any spelling of "admin" is recorded as "admin" itself.
	owner := strings.TrimSpace(body.OwnerEmail)
	if _, given := raw["owner_email"]; given && owner == "" {
		writeJSONError(w, http.StatusBadRequest, "owner_email must not be blank: omit it to mint a device owned by admin")
		return
	}
	if owner == "" || isAdminOwner(owner) {
		owner = adminLabel
	}

	// An admin-minted device names its owner by email only and carries no
	// subject: the account disable switch matches it by that email (see
	// admitAccount). Session mints are pinned to a sub in completeTokenMint.
	secret, d, err := s.devices.Mint(body.Name, owner, "")
	if err != nil {
		writeDeviceStoreError(w, s.devices, "minting device failed")
		return
	}
	writeJSON(w, http.StatusCreated, mintResponse{Token: secret, Meta: s.toTokenResponse(d)})
}

// handleListTokens serves GET /api/tokens (hub mode only): the caller's own
// devices, revoked and expired ones included as history, never hashes or raw
// secrets. On an Accounts hub they are the devices that act as the caller's
// account (ownsDevice), whatever address each was minted under; on an Open hub,
// the ones minted for the caller's email.
func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	c := claimsFrom(r.Context())
	// Admin is no person (it mints on behalf of named owners), so it lists
	// nothing here.
	if s.personKey(c) == "" {
		writeJSON(w, http.StatusOK, []tokenResponse{})
		return
	}
	devices, err := s.devices.ListFunc(func(d device.Device) bool { return s.ownsDevice(c, d) })
	if err != nil {
		writeDeviceStoreError(w, s.devices, "listing devices failed")
		return
	}
	out := make([]tokenResponse, 0, len(devices))
	for _, d := range devices {
		out = append(out, s.toTokenResponse(d))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRevokeToken serves DELETE /api/tokens/{id} (hub mode only): a principal
// revokes its OWN device; admin may revoke any. It takes effect on the
// device's very next request. Revoking an already-revoked device is a 204 on
// both paths (idempotent). A miss (or another principal's token) is a 404 --
// never revealing that a token it can't touch exists.
func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	c := claimsFrom(r.Context())
	id := r.PathValue("id")

	if c.Admin {
		d, ok, err := s.devices.Get(id)
		if err != nil {
			writeDeviceStoreError(w, s.devices, "revoking device failed")
			return
		}
		if !ok {
			writeJSONError(w, http.StatusNotFound, "token not found")
			return
		}
		if _, err := s.devices.Revoke(id, d.OwnerEmail); err != nil {
			writeDeviceStoreError(w, s.devices, "revoking device failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	revoked := false
	var err error
	if s.personKey(c) != "" {
		revoked, err = s.devices.RevokeIf(id, func(d device.Device) bool { return s.ownsDevice(c, d) })
	}
	if err != nil {
		writeDeviceStoreError(w, s.devices, "revoking device failed")
		return
	}
	if !revoked {
		writeJSONError(w, http.StatusNotFound, "token not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ownsDevice reports whether d is one of c's devices: on an Accounts hub, one
// that acts as c's account (deviceAccount -- minted from it, pinned to it, or
// minted with no subject for an address bound to it); on an Open hub, one
// minted for c's email.
func (s *Server) ownsDevice(c identity.Claims, d device.Device) bool {
	if s.HubMode() == HubModeAccounts {
		return c.Account != "" && s.deviceAccount(d) == c.Account
	}
	return c.Email != "" && d.OwnerEmail == c.Email
}

// writeDeviceStoreError answers a device-store failure: 503 when the store is
// in its fail-closed state (an unreadable file -- the store re-reads it on
// every request while broken, so a retry after the operator repairs it
// succeeds with no restart), otherwise 500 with msg.
func writeDeviceStoreError(w http.ResponseWriter, store *device.Store, msg string) {
	if store.Err() != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device store unreadable")
		return
	}
	writeJSONError(w, http.StatusInternalServerError, msg)
}

// remarshal decodes an already-parsed JSON object into out.
func remarshal(raw map[string]json.RawMessage, out any) error {
	data, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
