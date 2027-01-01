package toolconn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// RegistryFileName contains account settings and discovered names, not grants.
	RegistryFileName        = "tool-servers-by-account.json"
	maxRegistryBytes        = 32 << 20
	maxRegistryGrowthBytes  = 8 << 20
	maxAccountRegistryBytes = 512 << 10
	maxAccountServers       = 20
	maxCatalogTools         = 1024
)

// PersonalServer is the public connection information a person can register.
// OAuth requires an issuer and either a public client ID or public registration.
type PersonalServer struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Auth     string `json:"auth"`
	Issuer   string `json:"issuer,omitempty"`
	ClientID string `json:"client_id,omitempty"`
}

// Offer is a server with an account's settings for its tools, at one moment.
// Server is immutable and must not be changed by the caller.
type Offer struct {
	Server *Server
	// Consent names the connector that a person allows a page to use. It stays the
	// same when they change their settings or the server its tools.
	Consent string
	// Stamp names the settings too, for one call.
	Stamp string
	Tools []AvailableTool
}

// CallPermit binds a canvas call to the settings it was checked under, and a
// call that may change something also to the browser login it goes out with.
type CallPermit struct {
	Stamp          string
	ConnectionID   string
	BeforeDispatch func() error
}

// ConnectedServer is non-secret information for recreating one's own connector.
// Tools are the names, without the blocked ones, last known to the hub, not a fresh upstream check.
type ConnectedServer struct {
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Transport string   `json:"transport"`
	Auth      string   `json:"auth"`
	Issuer    string   `json:"issuer,omitempty"`
	Tools     []string `json:"tools"`
}

type registryEntry struct {
	Personal  *PersonalServer `json:"personal,omitempty"`
	Identity  string          `json:"identity,omitempty"`
	Revision  string          `json:"revision,omitempty"`
	Dismissed bool            `json:"dismissed,omitempty"`
	Tools     []string        `json:"tools"` // nil is unchecked; an empty checked catalog stays empty
	Reads     []string        `json:"reads"` // those of Tools the server marks as only reading; nil is unknown
	ReadMode  Mode            `json:"read_mode,omitempty"`
	WriteMode Mode            `json:"write_mode,omitempty"`
	Modes     map[string]Mode `json:"modes,omitempty"`    // of single tools
	Disabled  []string        `json:"disabled,omitempty"` // only read, from before there were modes
	server    *Server
}

type registry struct {
	path     string
	epoch    string
	accounts map[string]map[string]registryEntry
	err      error
}

func validToolName(name string) bool {
	return name != "" && len(name) <= 256 && utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) < 0
}

func (p PersonalServer) server(identity string) (*Server, error) {
	invalid := func(m string) (*Server, error) { return nil, fmt.Errorf("%w: %s", ErrInvalid, m) }
	if !serverName.MatchString(p.Name) || len(p.URL) > 2048 || len(p.Issuer) > 2048 || len(p.ClientID) > 500 || strings.ContainsAny(p.ClientID, "\r\n\t") {
		return invalid("use a short lowercase name and bounded connection details")
	}
	for _, raw := range []string{p.URL, p.Issuer} {
		if raw == "" && p.Auth == authNone && p.URL != "" {
			continue
		}
		u, err := endpoint(raw)
		if err != nil || checkPersonalURL(u) != nil {
			return invalid("the endpoint and OAuth issuer must use public HTTPS")
		}
	}
	s := &Server{Name: p.Name, URL: p.URL, Issuer: p.Issuer, ClientID: p.ClientID,
		Personal: true, DiscoverTools: true, epoch: identity}
	switch p.Auth {
	case authNone:
		s.Auth = authNone
	case "oauth":
	default:
		return invalid("choose OAuth or no authentication")
	}
	if err := s.complete(); err != nil {
		return invalid("check the authentication settings")
	}
	return s, nil
}

func newEpoch() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func openRegistry(metaDir string) *registry {
	r := &registry{path: filepath.Join(metaDir, RegistryFileName), accounts: map[string]map[string]registryEntry{}}
	r.err = r.load()
	return r
}

func (r *registry) load() error {
	f, err := os.Open(r.path) //nolint:gosec // path is always the hub's own registry
	if errors.Is(err, fs.ErrNotExist) {
		// A fresh file gets a new epoch; deleting or restoring the registry
		// without it can never restore previously issued canvas approvals.
		r.epoch = newEpoch()
		return r.save(false)
	}
	if err != nil {
		return errUnreadable
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxRegistryBytes+1))
	if err != nil {
		return errUnreadable
	}
	var disk struct {
		Version  int                                 `json:"version"`
		Epoch    string                              `json:"epoch"`
		Accounts map[string]map[string]registryEntry `json:"accounts"`
	}
	if len(data) > maxRegistryBytes || json.Unmarshal(data, &disk) != nil || disk.Version != 1 || disk.Epoch == "" || disk.Accounts == nil {
		return errCorrupt
	}
	for subject, entries := range disk.Accounts {
		if subject == "" || len(entries) > maxServers+maxAccountServers {
			return errCorrupt
		}
		personal := 0
		for alias, e := range entries {
			if !serverName.MatchString(alias) || len(e.Tools) > maxCatalogTools || len(e.Reads) > maxCatalogTools ||
				!validCatalog(e.Tools) || !e.validModes() {
				return errCorrupt
			}
			if e.Personal != nil {
				personal++
				if e.Personal.Name != alias || e.Identity == "" || e.Dismissed {
					return errCorrupt
				}
				e.server, err = e.Personal.server(e.Identity)
				if err != nil {
					return errCorrupt
				}
			}
			entries[alias] = e
		}
		if personal > maxAccountServers {
			return errCorrupt
		}
	}
	r.epoch, r.accounts = disk.Epoch, disk.Accounts
	return nil
}

func validCatalog(names []string) bool {
	return slices.IsSorted(names) && !slices.ContainsFunc(names, func(n string) bool { return !validToolName(n) })
}

// put replaces a single entry. Manager.mu guards all registry access.
func (r *registry) put(subject, name string, entry *registryEntry, restrict bool) error {
	if r.err != nil {
		return ErrStore
	}
	entries := r.accounts[subject]
	if entries == nil {
		entries = map[string]registryEntry{}
		r.accounts[subject] = entries
	}
	old, had := entries[name]
	if entry == nil {
		delete(entries, name)
	} else {
		entries[name] = *entry
	}
	if len(entries) == 0 {
		delete(r.accounts, subject)
	}
	err := ErrBusy
	if len(entries) <= maxServers+maxAccountServers {
		if restrict {
			account, marshalErr := json.Marshal(entries)
			if marshalErr != nil {
				err = ErrStore
			} else if len(account) <= maxAccountRegistryBytes {
				err = r.save(true)
			}
		} else {
			err = r.save(false)
		}
	}
	if err == nil {
		return nil
	}
	if had {
		entries[name] = old
	} else {
		delete(entries, name)
	}
	if len(entries) == 0 {
		delete(r.accounts, subject)
	} else {
		r.accounts[subject] = entries
	}
	if errors.Is(err, ErrBusy) {
		return ErrBusy
	}
	return ErrStore
}

func (r *registry) save(restrict bool) error {
	data, err := json.Marshal(struct {
		Version  int                                 `json:"version"`
		Epoch    string                              `json:"epoch"`
		Accounts map[string]map[string]registryEntry `json:"accounts"`
	}{1, r.epoch, r.accounts})
	if err != nil {
		return errNotWritten
	}
	// Keep space for disabling and removing entries even when discovery or
	// registration is at capacity. One account cannot consume the growth limit.
	if len(data) > maxRegistryBytes || restrict && len(data) > maxRegistryGrowthBytes {
		return ErrBusy
	}
	return writeStoreFile(r.path, ".tool-registry-", data)
}

// SettingsToken binds a rendered control to the browser and connector
// identity. It is not a credential and cannot replace the browser session.
func (m *Manager) SettingsToken(c Caller, name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settingsToken(c, name)
}

func (m *Manager) settingsToken(c Caller, name string) string {
	e := m.registry.accounts[c.Subject][name]
	address := ""
	if srv, _ := m.serverLocked(c.Subject, name); srv != nil {
		address = srv.URL
	}
	return base64.RawURLEncoding.EncodeToString(m.keyProof("connector-settings:"+c.Session,
		fields(m.registry.epoch, c.Subject, name, address, e.Identity)))
}

// admitChangeLocked is called while we hold the lock also used to stop an
// account's sessions and operations. The HTTP gate also checks origin.
func (m *Manager) admitChangeLocked(c Caller, name string) error {
	until, live, err := m.live(c.Session, c.Subject)
	if err != nil || m.registry.err != nil {
		return ErrStore
	}
	if c.Subject == "" || c.Session == "" || !live || !m.now().Before(until) {
		return ErrEnded
	}
	if c.SettingsToken != "" && !hmac.Equal([]byte(c.SettingsToken), []byte(m.settingsToken(c, name))) {
		return ErrSettingsChanged
	}
	return nil
}

// PersonalServersEnabled reports whether this operator accepts personal URLs.
func (m *Manager) PersonalServersEnabled() bool { return m.allowPersonal }

// AddServer registers a personal endpoint without reaching out to it.
func (m *Manager) AddServer(c Caller, spec PersonalServer) error {
	if !m.allowPersonal || c.Subject == "" {
		return ErrNoAccess
	}
	id := newEpoch()
	srv, err := spec.server(id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.admitChangeLocked(c, ""); err != nil {
		return err
	}
	// Only an active suggestion or a personal registration reserves the name.
	if m.registry.accounts[c.Subject][srv.Name].Personal != nil || m.operatorServer(srv.Name) != nil {
		return ErrConflict
	}
	n := 0
	for _, e := range m.registry.accounts[c.Subject] {
		if e.Personal != nil {
			n++
		}
	}
	if n >= maxAccountServers {
		return ErrBusy
	}
	return m.registry.put(c.Subject, srv.Name, &registryEntry{Personal: &spec, Identity: id, Revision: id, server: srv}, true)
}

// RemoveServer drops a personal endpoint or dismisses an operator suggestion.
// It ends access to that endpoint from all browsers for this account only.
func (m *Manager) RemoveServer(c Caller, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.admitChangeLocked(c, name); err != nil {
		return err
	}
	srv, err := m.serverLocked(c.Subject, name)
	if err != nil {
		return err
	}
	var entry *registryEntry
	if !srv.Personal {
		id := newEpoch()
		entry = &registryEntry{Dismissed: true, Identity: id, Revision: id}
	}
	if err := m.registry.put(c.Subject, name, entry, false); err != nil {
		return err
	}
	return m.endLocked(func(p place, s string) bool { return s == c.Subject && p.server == name }, c, srv)
}

// RestoreDefault restores one of the account's dismissed suggestions. Old
// browser logins and canvas approvals cannot be restored by this operation.
func (m *Manager) RestoreDefault(c Caller, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.admitChangeLocked(c, name); err != nil {
		return err
	}
	if m.operatorServer(name) == nil || !m.registry.accounts[c.Subject][name].Dismissed {
		return ErrUnknown
	}
	e := m.registry.accounts[c.Subject][name]
	e.Dismissed = false
	e.Revision = newEpoch()
	return m.registry.put(c.Subject, name, &e, true)
}

// DismissedDefaults returns aliases and mutation tags for dismissed suggestions.
func (m *Manager) DismissedDefaults(c Caller) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.registry.err != nil {
		return nil, ErrStore
	}
	out := map[string]string{}
	for i := range m.servers {
		name := m.servers[i].Name
		if m.registry.accounts[c.Subject][name].Dismissed {
			out[name] = m.settingsToken(c, name)
		}
	}
	return out, nil
}

func (e registryEntry) names(srv *Server) []string {
	if srv.DiscoverTools {
		return e.Tools
	}
	return srv.Tools
}

func (e registryEntry) options(srv *Server) []AvailableTool {
	names := e.names(srv)
	out := make([]AvailableTool, 0, len(names))
	for _, name := range names {
		out = append(out, e.option(srv, name))
	}
	return out
}

// consent names the connector itself: who keeps this registry, where the
// requests go, whose login goes along, and who says what its tools are. Adding a
// server again, or taking back a dismissed one, makes another connector of it.
func (m *Manager) consent(e registryEntry, srv *Server) string {
	return digest(m.registry.epoch, srv.URL, srv.Issuer, srv.ClientID, strconv.FormatBool(srv.DiscoverTools), e.Identity)
}

// stamp names the connector with its tools and the account's settings for them.
func (m *Manager) stamp(e registryEntry, srv *Server) string {
	return digest(m.consent(e, srv), e.Revision)
}

func digest(parts ...string) string {
	sum := sha256.Sum256(fields(parts...))
	return hex.EncodeToString(sum[:])
}

func (m *Manager) offer(e registryEntry, srv *Server) Offer {
	return Offer{Server: srv, Consent: m.consent(e, srv), Stamp: m.stamp(e, srv), Tools: e.options(srv)}
}

// Available is the current account's catalog for canvas grants. A broken
// registry isn't grounds to fall back to the operator's prior policy.
func (m *Manager) Available(subject string) []Offer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.availableLocked(subject)
}

func (m *Manager) availableLocked(subject string) []Offer {
	if subject == "" || m.registry.err != nil || m.store.err != nil {
		return nil
	}
	entries := m.registry.accounts[subject]
	out := make([]Offer, 0, len(m.servers)+len(entries))
	for i := range m.servers {
		srv := &m.servers[i]
		e := entries[srv.Name]
		if !e.Dismissed && e.server == nil {
			out = append(out, m.offer(e, srv))
		}
	}
	if m.allowPersonal {
		for _, e := range entries {
			if e.server != nil {
				out = append(out, m.offer(e, e.server))
			}
		}
	}
	slices.SortFunc(out, func(a, b Offer) int { return strings.Compare(a.Server.Name, b.Server.Name) })
	return out
}

// ConnectedServers lists public connection details for this account. An agent
// cannot use the browser's grants or refresh the catalog with this information.
func (m *Manager) ConnectedServers(subject string) ([]ConnectedServer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.registry.err != nil || m.store.err != nil {
		return nil, ErrStore
	}
	connected := map[string]bool{}
	for _, record := range m.store.records {
		if record.Subject != subject || len(record.Sealed) == 0 {
			continue
		}
		if srv, err := m.serverLocked(subject, record.Server); err == nil && record.Connector == m.entry(subject, srv).Identity {
			connected[record.Server] = true
		}
	}
	out := []ConnectedServer{}
	for _, o := range m.availableLocked(subject) {
		srv := o.Server
		if srv.SignIn() && !connected[srv.Name] {
			continue
		}
		auth := "oauth"
		if !srv.SignIn() {
			auth = authNone
		}
		row := ConnectedServer{Name: srv.Name, URL: srv.URL, Transport: "streamable-http", Auth: auth, Issuer: srv.Issuer, Tools: []string{}}
		e := m.entry(subject, srv)
		for _, tool := range o.Tools {
			if tool.Mode != ModeBlock && (srv.DiscoverTools || e.Tools == nil || slices.Contains(e.Tools, tool.Name)) {
				row.Tools = append(row.Tools, tool.Name)
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// ConnectionID binds action consent to this browser grant, not just the server.
func (m *Manager) ConnectionID(c Caller, name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if srv, err := m.serverLocked(c.Subject, name); err == nil {
		return m.connectionIDLocked(c, srv)
	}
	return ""
}

func (m *Manager) connectionIDLocked(c Caller, srv *Server) string {
	if !srv.SignIn() {
		return "public"
	}
	r := m.store.records[place{c.Session, srv.Name}]
	if r.Subject != c.Subject || r.Connector != m.entry(c.Subject, srv).Identity || !c.Key.ok || len(r.Sealed) == 0 {
		return ""
	}
	return r.ID
}

func (m *Manager) cancelCalls(subject, name string) {
	for o := range m.ops {
		if o.subject == subject && o.server == name && o.call {
			o.over = true
			o.cancel()
		}
	}
}

// publishCatalog saves the tools a server listed, and which of them only read.
// Both are sorted.
func (m *Manager) publishCatalog(o *op, srv *Server, names, reads []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o.over || o.ctx.Err() != nil || o.login != "" && srv.SignIn() && m.store.records[o.place].ID != o.login {
		return ErrEnded
	}
	e := m.entry(o.subject, srv)
	if e.Tools != nil && slices.Equal(e.Tools, names) && (!srv.DiscoverTools || e.Reads != nil && slices.Equal(e.Reads, reads)) {
		return nil
	}
	e.list(srv, names, reads)
	if srv.DiscoverTools {
		e.Revision = newEpoch()
	}
	if err := m.registry.put(o.subject, srv.Name, &e, true); err != nil {
		return err
	}
	if srv.DiscoverTools {
		m.cancelCalls(o.subject, srv.Name)
	}
	return nil
}
