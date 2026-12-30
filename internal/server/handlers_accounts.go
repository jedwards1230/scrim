package server

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/identity"
)

// accountsPath is the account collection route, shared by routes.go and the
// tests so the two cannot drift.
const accountsPath = "/api/accounts"

// accountResponse is the admin view of one account record (internal/account).
// It carries no credential of any kind.
type accountResponse struct {
	Subject       string     `json:"sub"`
	Email         string     `json:"email,omitempty"`
	EmailVerified bool       `json:"email_verified"`
	Name          string     `json:"name,omitempty"`
	Groups        []string   `json:"groups"`
	BoundEmails   []string   `json:"bound_emails"`
	SeenEmails    []string   `json:"seen_emails"`
	Disabled      bool       `json:"disabled"`
	DisabledAt    *time.Time `json:"disabled_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	LastLoginAt   time.Time  `json:"last_login_at"`
}

func toAccountResponse(rec account.Record) accountResponse {
	out := accountResponse{
		Subject:       rec.Subject,
		Email:         rec.Email,
		EmailVerified: rec.EmailVerified,
		Name:          rec.Name,
		Groups:        rec.Groups,
		BoundEmails:   rec.BoundEmails,
		SeenEmails:    rec.SeenEmails,
		Disabled:      rec.Disabled,
		DisabledAt:    rec.DisabledAt,
		CreatedAt:     rec.CreatedAt,
		UpdatedAt:     rec.UpdatedAt,
		LastLoginAt:   rec.LastLoginAt,
	}
	if out.Groups == nil {
		out.Groups = []string{}
	}
	if out.BoundEmails == nil {
		out.BoundEmails = []string{}
	}
	if out.SeenEmails == nil {
		out.SeenEmails = []string{}
	}
	return out
}

// requireAccountAdmin answers 403 unless the caller is the bare admin push
// token, and reports whether it may proceed. The account surface is an
// operator control: a person must not be able to list everyone who has signed
// in, nor re-enable their own disabled account. The gate lets the admin bearer
// through unconditionally and routes every other caller here (a read) or to a
// write refusal (serveWrite has no branch for this path), so this check is the
// read side's only guard and the write side's second one.
func (s *Server) requireAccountAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !claimsFrom(r.Context()).Admin {
		writeJSONError(w, http.StatusForbidden, "account administration requires the admin push token")
		return false
	}
	if s.accounts == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "account registry unavailable")
		return false
	}
	return true
}

// handleListAccounts serves GET /api/accounts (hub mode only, admin only):
// every account record, sorted by email. A registry in its fail-closed state
// answers 503 rather than an empty list, so "unreadable" never looks like
// "nobody has signed in".
func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.requireAccountAdmin(w, r) {
		return
	}
	recs, err := s.accounts.List()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "account registry unavailable")
		return
	}
	out := make([]accountResponse, 0, len(recs))
	for _, rec := range recs {
		out = append(out, toAccountResponse(rec))
	}
	writeJSON(w, http.StatusOK, out)
}

// handlePatchAccount serves PATCH /api/accounts/{sub} (hub mode only, admin
// only) with a body of {"disabled": true|false}: the hub-side switch that
// refuses -- or restores -- every session, user token, and agent connection of
// that person at the gate, independently of the IdP. Disabling deletes nothing,
// so re-enabling restores access on the next request. An unknown subject is a
// 404: an account is created by a login, never by this endpoint.
func (s *Server) handlePatchAccount(w http.ResponseWriter, r *http.Request) {
	if !s.requireAccountAdmin(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var body struct {
		Disabled *bool `json:"disabled"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if body.Disabled == nil {
		writeJSONError(w, http.StatusBadRequest, `invalid request body: "disabled" is required`)
		return
	}

	rec, found, err := s.accounts.SetDisabled(r.PathValue("sub"), *body.Disabled)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "account registry unavailable")
		return
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, "account not found")
		return
	}
	if rec.Disabled {
		s.retireFramesEditableBy(s.withAccount(identity.Claims{Subject: rec.Subject, Email: rec.Email, Groups: rec.Groups}, rec.Subject))
		s.endToolSubject(rec.Subject)
		s.endPageTools(func(subject, _ string) bool { return subject == rec.Subject })
		s.reconcileAllPageTools() // they may be a trusted page author
	}
	writeJSON(w, http.StatusOK, toAccountResponse(rec))
}
