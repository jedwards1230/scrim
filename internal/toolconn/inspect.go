package toolconn

import (
	"context"
	"errors"
	"net/http"
)

// Inspection is what an address needs to become a personal server.
type Inspection struct {
	// Auth is "none" or "oauth", as in PersonalServer.
	Auth   string `json:"auth"`
	Issuer string `json:"issuer,omitempty"`
	// NeedsClientID is set if the issuer registers no clients by itself, so the
	// person has to register scrim there first.
	NeedsClientID bool `json:"needs_client_id"`
	// Problem is what the issuer lacks that a personal server needs. Connect would
	// refuse it for the same reason, whatever a person enters by hand.
	Problem string `json:"problem,omitempty"`
}

// Inspect finds out how people sign in at address, so that nobody has to know its
// issuer. It saves nothing. An issuer it returns without a Problem is one Connect
// can work with, and the person sees it before AddServer pins it.
func (m *Manager) Inspect(ctx context.Context, c Caller, address string) (Inspection, error) {
	if !m.allowPersonal || c.Subject == "" {
		return Inspection{}, ErrNoAccess
	}
	spec := PersonalServer{Name: "new", URL: address, Auth: authNone}
	srv, err := spec.server("")
	if err != nil {
		return Inspection{}, err
	}
	m.mu.Lock()
	err = m.admitChangeLocked(c, "")
	m.mu.Unlock()
	if err != nil {
		return Inspection{}, err
	}
	// It counts as a check: both make the hub contact a server of a person's choice.
	o, err := m.start(ctx, &op{place: place{session: c.Session}, subject: c.Subject, check: true, inspects: true}, srv, connectTimeout)
	if err != nil {
		return Inspection{}, err
	}
	defer m.finish(o)
	said, err := m.challenge(o.ctx, srv)
	if err != nil {
		return Inspection{}, m.unless(o, err)
	}
	switch {
	case said.status == http.StatusUnauthorized:
	case said.page, said.status == http.StatusNotFound, said.status == http.StatusMethodNotAllowed:
		return Inspection{}, fault("there is no MCP server at this address")
	case said.status >= 500, said.status == http.StatusForbidden, said.status == http.StatusTooManyRequests:
		return Inspection{}, fault("it turned the hub's request away")
	}
	prm, err := m.resourceMetadata(o.ctx, srv, said.metadataURL)
	switch {
	case err != nil && said.status != http.StatusUnauthorized && o.ctx.Err() == nil:
		return Inspection{Auth: authNone}, nil
	case err != nil:
		return Inspection{}, m.unless(o, err)
	case len(prm.AuthorizationServers) == 0:
		return Inspection{}, fault("it does not say where to sign in")
	}
	spec.Auth, spec.Issuer = "oauth", prm.AuthorizationServers[0]
	if srv, err = spec.server(""); err != nil {
		return Inspection{}, err
	}
	is, err := m.issuerOf(o.ctx, srv, true)
	found := Inspection{Auth: spec.Auth, Issuer: spec.Issuer}
	if err != nil {
		err = m.unless(o, err)
		var lacks *Fault
		if !errors.As(err, &lacks) || lacks == errTimeout || lacks == errUnreachable {
			return Inspection{}, err
		}
		found.Problem = lacks.Error()
		return found, nil
	}
	found.NeedsClientID = is.registration == ""
	return found, nil
}
