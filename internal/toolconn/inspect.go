package toolconn

import (
	"context"
	"errors"
	"net/http"
)

// maxIssuers bounds how many of an address's issuers Inspect asks.
const maxIssuers = 4

// Inspection is what an address needs to become a personal server.
type Inspection struct {
	// Auth is "none" or "oauth", as in PersonalServer.
	Auth   string `json:"auth"`
	Issuer string `json:"issuer,omitempty"`
	// NeedsClientID is set if the issuer registers no clients by itself, so the
	// person has to register scrim there first.
	NeedsClientID bool `json:"needs_client_id"`
	// Problem is what the issuer lacks that a personal server needs, if none of
	// the address's issuers will do. Connect would refuse each of them too,
	// whatever a person enters by hand.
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
	// Before pages: gateways send theirs with these.
	case said.status >= 500, said.status == http.StatusForbidden, said.status == http.StatusTooManyRequests:
		return Inspection{}, fault("it turned the hub's request away")
	case said.page, said.status == http.StatusNotFound, said.status == http.StatusMethodNotAllowed:
		return Inspection{}, fault("there is no MCP server at this address")
	}
	prm, err := m.resourceMetadata(o.ctx, srv, said.metadataURL)
	switch {
	case errors.Is(err, errUndescribed) && said.status != http.StatusUnauthorized:
		return Inspection{Auth: authNone}, nil
	case err != nil:
		return Inspection{}, m.unless(o, err)
	case len(prm.AuthorizationServers) == 0:
		return Inspection{}, fault("it does not say where to sign in")
	case len(prm.AuthorizationServers) > maxIssuers:
		return Inspection{}, fault("it names too many issuers to try them all")
	}
	// The first issuer that will do. Failing that, one that may do later matters
	// more than what another one lacks.
	var lacking Inspection
	var passing error
	for _, name := range prm.AuthorizationServers {
		found, err := m.inspectIssuer(o.ctx, spec, name)
		switch {
		case m.isOver(o):
			return Inspection{}, ErrEnded
		case err != nil && passing == nil:
			passing = err
		case err == nil && found.Problem == "":
			return found, nil
		case err == nil && lacking.Problem == "":
			lacking = found
		}
	}
	return lacking, passing
}

func (m *Manager) inspectIssuer(ctx context.Context, spec PersonalServer, name string) (Inspection, error) {
	found := Inspection{Auth: "oauth", Issuer: name}
	spec.Auth, spec.Issuer = found.Auth, name
	srv, err := spec.server("")
	if err != nil {
		found.Problem = "its issuer is not on public HTTPS"
		return found, nil
	}
	is, err := m.issuerOf(ctx, srv, true)
	var lacks *Fault
	switch {
	case errors.As(err, &lacks) && lacks.gap:
		found.Problem = lacks.Error()
	case err != nil:
		return Inspection{}, err
	default:
		found.NeedsClientID = is.registration == ""
	}
	return found, nil
}
