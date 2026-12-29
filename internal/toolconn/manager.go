package toolconn

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

const (
	// connectTimeout bounds each half of a sign-in, and refreshTimeout and
	// revokeTimeout what their names say, all requests included.
	connectTimeout = 20 * time.Second
	refreshTimeout = 15 * time.Second
	revokeTimeout  = 10 * time.Second
	// flowTTL is how long a person has to sign in at the server.
	flowTTL = 10 * time.Minute
	// maxFlows and maxSessionFlows cap the sign-ins under way.
	maxFlows        = 1000
	maxSessionFlows = 20
	// maxSessionOps caps what one browser session can have the hub do at once.
	// Renewing a login isn't counted: there is one at a time for each connection,
	// always for something that is. The Devices & access page asks for a few
	// servers at a time (toolconns.html.tmpl), so several tabs fit.
	maxSessionOps = 32
	// idleTTL is how long an opened grant stays in memory after its last use.
	idleTTL = 5 * time.Minute
	// refreshEarly renews a login this long before it ends.
	refreshEarly = 30 * time.Second
	// sweepEvery is how often Run looks for what expired.
	sweepEvery = 30 * time.Second
)

// Caller is one person in one browser session, with that browser's key.
type Caller struct {
	Session string
	Subject string
	Key     Key
}

// Options is what a Manager needs from the hub.
type Options struct {
	Config  Config
	MetaDir string
	// Origin is the hub's own address, scheme and host, for the callback.
	Origin string
	// Live says until when a session is signed in as subject with an account that
	// is allowed in. An error means it can't be told: nothing works then, and
	// nothing is removed.
	Live func(session, subject string) (until time.Time, live bool, err error)
	// Report, if set, is told how each contact with a server went: its name, what
	// was done, how long it took, and an error that is safe to log.
	Report func(server, doing string, took time.Duration, err error)
	// SweepEvery is how often Run looks for what expired, if not every 30 seconds.
	SweepEvery time.Duration
}

// Manager holds everybody's connections. Create it with New.
type Manager struct {
	servers   []Server
	secret    []byte
	cookieKey []byte
	origin    string
	live      func(session, subject string) (time.Time, bool, error)
	report    func(server, doing string, took time.Duration, err error)
	transport http.RoundTripper
	sweeps    time.Duration
	now       func() time.Time
	// work is refreshes and revocations that outlive the request that began them.
	work sync.WaitGroup
	// callLimits bound each tool call.
	callLimits limits

	// mu guards everything below, the store and the fields of every op, flow and
	// opened.
	mu      sync.Mutex
	store   *store
	issuers map[string]issuer
	flows   map[string]*flow
	opened  map[place]*opened
	ops     map[*op]struct{}
	// current are the grants, by ID, whose login was issued or renewed since the
	// hub started.
	current map[string]bool
}

// op is one piece of work under a person's session: a sign-in, a call or a
// refresh. Ending the access ends it.
type op struct {
	place
	subject string
	ctx     context.Context
	cancel  context.CancelFunc
	over    bool
	// renews is a refresh, which doesn't count towards maxSessionOps.
	renews bool
}

// flow is a sign-in under way, from Connect to its callback.
type flow struct {
	place
	subject  string
	verifier string
	redirect string
	resource string
	back     string
	issuer   issuer
	started  time.Time
}

// opened is a decrypted grant. A use still has to bring the browser's key.
type opened struct {
	id    string
	key   []byte
	token token
	used  time.Time
	// renewing is the refresh under way, which everyone who needs one waits for.
	renewing *renewal
	// unsaved is a renewed login that isn't on disk yet, so it can't be used yet
	// either.
	unsaved bool
}

type renewal struct {
	done chan struct{}
	err  error
}

// New opens the grant store. A store that can't be used is not an error here:
// Err reports it, and every use of it fails until the hub starts again.
func New(o Options) *Manager {
	m := &Manager{
		servers:   o.Config.Servers,
		secret:    o.Config.Secret,
		cookieKey: derive(o.Config.Secret, nil, cookieLabel),
		origin:    o.Origin,
		live:      o.Live,
		report:    o.Report,
		transport: newTransport(),
		sweeps:    cmp.Or(o.SweepEvery, sweepEvery),
		now:       time.Now,
		store:     openStore(o.MetaDir),
		issuers:   map[string]issuer{},
		flows:     map[string]*flow{},
		opened:    map[place]*opened{},
		ops:       map[*op]struct{}{},
		current:   map[string]bool{},

		callLimits: limits{callTimeout, maxResultBytes},
	}
	if m.report == nil {
		m.report = func(string, string, time.Duration, error) {}
	}
	m.sweep()
	return m
}

// Err is why the grant store can't be used, or nil.
func (m *Manager) Err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.err
}

// Servers returns what the operator listed. It is not for changing.
func (m *Manager) Servers() []Server { return m.servers }

func (m *Manager) server(name string) (*Server, error) {
	i := slices.IndexFunc(m.servers, func(s Server) bool { return s.Name == name })
	if i < 0 {
		return nil, ErrUnknown
	}
	return &m.servers[i], nil
}

// State is where a person stands with one server.
type State string

// The states.
const (
	StateOpen         State = "no_sign_in" // the server needs none
	StateConnected    State = "connected"
	StateDisconnected State = "disconnected"
	StateReconnect    State = "reconnect" // the login ended, or this browser can't open it
)

// Status is one listed server, for one caller.
type Status struct {
	Server      *Server
	State       State
	ConnectedAt time.Time
}

// List returns every listed server and the caller's state at each. It contacts
// none of them.
func (m *Manager) List(c Caller) ([]Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store.err != nil {
		return nil, ErrStore
	}
	out := make([]Status, 0, len(m.servers))
	for i := range m.servers {
		srv := &m.servers[i]
		st := Status{Server: srv, State: StateDisconnected}
		r, ok := m.store.records[place{c.Session, srv.Name}]
		switch {
		case !srv.SignIn():
			st.State = StateOpen
		case !ok || r.Subject != c.Subject:
		case !c.Key.ok || !m.opens(c.Key, r, srv):
			st.State = StateReconnect
		default:
			st.State, st.ConnectedAt = StateConnected, r.ConnectedAt
		}
		out = append(out, st)
	}
	return out, nil
}

func (m *Manager) opens(k Key, r record, srv *Server) bool {
	_, err := unseal(m.grantKey(k), r, srv)
	return err == nil
}

// begin starts work under a session, which ends when the access does: at the
// latest when the session does.
func (m *Manager) begin(ctx context.Context, session, subject, server string, timeout time.Duration) (*op, error) {
	return m.start(ctx, &op{place: place{session, server}, subject: subject}, timeout)
}

func (m *Manager) start(ctx context.Context, o *op, timeout time.Duration) (*op, error) {
	o.ctx, o.cancel = context.WithTimeout(ctx, timeout)
	// Listed first and checked second: whoever ends the access either finds o or
	// has already made the check fail.
	m.mu.Lock()
	busy := 0
	for other := range m.ops {
		if other.session == o.session && !other.renews {
			busy++
		}
	}
	m.ops[o] = struct{}{}
	m.mu.Unlock()
	if busy >= maxSessionOps && !o.renews {
		m.finish(o)
		return nil, ErrBusy
	}
	until, live, err := m.live(o.session, o.subject)
	if err != nil {
		m.finish(o)
		return nil, ErrStore
	}
	if !live || o.session == "" || o.subject == "" {
		m.finish(o)
		return nil, ErrEnded
	}
	var endSession context.CancelFunc
	cancel := o.cancel
	o.ctx, endSession = context.WithDeadline(o.ctx, until)
	m.mu.Lock()
	o.cancel = func() { endSession(); cancel() }
	over := o.over
	m.mu.Unlock()
	if over {
		m.finish(o)
		return nil, ErrEnded
	}
	return o, nil
}

func (m *Manager) finish(o *op) {
	m.mu.Lock()
	delete(m.ops, o)
	cancel := o.cancel
	m.mu.Unlock()
	cancel()
}

func (m *Manager) isOver(o *op) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return o.over
}

// CallbackPath is where server's authorization server sends people back to. Each
// server has its own, so an answer meant for one can't be taken for another's
// even when its authorization server doesn't say who it is.
func CallbackPath(server string) string { return "/tool-connections/" + server + "/callback" }

// Connect starts a sign-in and returns the address to send the person's browser
// to. back is for the hub: the callback that ends this sign-in returns it.
func (m *Manager) Connect(ctx context.Context, c Caller, name, back string) (_ string, err error) {
	srv, err := m.server(name)
	if err != nil {
		return "", err
	}
	if !srv.SignIn() {
		return "", ErrUnknown
	}
	if m.Err() != nil {
		return "", ErrStore
	}
	if !c.Key.ok {
		return "", ErrNoKey
	}
	defer m.timed(ctx, name, "starting a sign-in", &err)()
	o, err := m.begin(ctx, c.Session, c.Subject, name, connectTimeout)
	if err != nil {
		return "", err
	}
	defer m.finish(o)
	resource, scopes, err := m.resourceOf(o.ctx, srv)
	if err != nil {
		return "", m.unless(o, err)
	}
	is, err := m.issuerOf(o.ctx, srv, true)
	if err != nil {
		return "", m.unless(o, err)
	}
	state := oauth2.GenerateVerifier() // 32 random bytes, which is all a state is
	f := &flow{
		place: o.place, subject: c.Subject, verifier: oauth2.GenerateVerifier(),
		redirect: m.origin + CallbackPath(name), resource: resource, issuer: is, started: m.now(), back: back,
	}
	to, err := authorizeURL(srv, is, f, state, scopes)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if o.over {
		return "", ErrEnded
	}
	m.makeRoom(c.Session)
	m.flows[state] = f
	return to, nil
}

// makeRoom drops the oldest sign-ins under way beyond the caps: session's own
// first, so one browser can't push out everybody else's.
func (m *Manager) makeRoom(session string) {
	oldest := func(within func(*flow) bool, limit int) {
		var states []string
		for state, f := range m.flows {
			if within(f) {
				states = append(states, state)
			}
		}
		slices.SortFunc(states, func(a, b string) int { return m.flows[a].started.Compare(m.flows[b].started) })
		for len(states) >= limit {
			delete(m.flows, states[0])
			states = states[1:]
		}
	}
	oldest(func(f *flow) bool { return f.session == session }, maxSessionFlows)
	oldest(func(*flow) bool { return true }, maxFlows)
}

// Callback finishes the sign-in that q, the callback's query, answers. It returns
// what Connect was given as back, also with an error, once q is an answer to a
// sign-in this caller started.
func (m *Manager) Callback(ctx context.Context, c Caller, name string, q url.Values) (back string, err error) {
	srv, err := m.server(name)
	if err != nil {
		return "", err
	}
	// Whatever happens next, this state is used up.
	m.mu.Lock()
	f := m.flows[q.Get("state")]
	delete(m.flows, q.Get("state"))
	m.mu.Unlock()
	if f == nil || m.now().Sub(f.started) > flowTTL || f.place != (place{c.Session, name}) || f.subject != c.Subject {
		return "", ErrFlow
	}
	return f.back, m.finishFlow(ctx, c, srv, f, q)
}

func (m *Manager) finishFlow(ctx context.Context, c Caller, srv *Server, f *flow, q url.Values) (err error) {
	if !c.Key.ok {
		return ErrNoKey
	}
	defer m.timed(ctx, srv.Name, "finishing a sign-in", &err)()
	if err := checkCallback(q, srv, f.issuer); err != nil {
		return err
	}
	if q.Has("error") {
		return ErrDenied
	}
	if q.Get("code") == "" {
		return ErrFlow
	}
	o, err := m.begin(ctx, c.Session, c.Subject, srv.Name, connectTimeout)
	if err != nil {
		return err
	}
	defer m.finish(o)
	t, err := m.tokenFor(o.ctx, srv, f.issuer, f.resource, url.Values{
		"grant_type": {"authorization_code"}, "code": {q.Get("code")},
		"redirect_uri": {f.redirect}, "code_verifier": {f.verifier},
	})
	if errors.Is(err, errGrantOver) {
		return ErrFlow
	}
	if err != nil {
		return m.unless(o, err)
	}
	if err := m.connected(o, c, srv, t); err != nil {
		m.mu.Lock()
		m.revokeUnused(o.place, srv, t)
		m.mu.Unlock()
		return err
	}
	return nil
}

// connected saves a new login, unless the access ended while it was fetched.
func (m *Manager) connected(o *op, c Caller, srv *Server, t token) error {
	key := m.grantKey(c.Key)
	r := record{Session: c.Session, Subject: c.Subject, Server: srv.Name, ID: oauth2.GenerateVerifier(), ConnectedAt: m.now().UTC()}
	sealed, err := seal(key, r, srv, t)
	if err != nil {
		return ErrStore
	}
	r.Sealed = sealed
	m.mu.Lock()
	defer m.mu.Unlock()
	if o.over || o.ctx.Err() != nil {
		return ErrEnded
	}
	old := m.store.records[o.place].ID
	if m.store.put(r) != nil {
		return ErrStore
	}
	// The login this replaces isn't revoked, for revokeUnused's reason.
	delete(m.current, old)
	m.current[r.ID] = true
	m.opened[o.place] = &opened{id: r.ID, key: key, token: t, used: m.now()}
	return nil
}

// access returns the login to send for o, renewed first if it has to be. stale
// is one the server just refused.
func (m *Manager) access(o *op, c Caller, srv *Server, stale string) (string, error) {
	for renewed := false; ; renewed = true {
		m.mu.Lock()
		access, wait, err := m.accessLocked(o, c, srv, stale, renewed)
		m.mu.Unlock()
		if wait == nil {
			return access, err
		}
		select {
		case <-wait.done:
			if wait.err != nil {
				return "", wait.err
			}
		case <-o.ctx.Done():
			return "", m.unless(o, reach(o.ctx.Err()))
		}
	}
}

func (m *Manager) accessLocked(o *op, c Caller, srv *Server, stale string, renewed bool) (string, *renewal, error) {
	r, ok := m.store.records[o.place]
	switch {
	case o.over:
		return "", nil, ErrEnded
	case m.store.err != nil:
		return "", nil, ErrStore
	case !c.Key.ok:
		return "", nil, ErrNoKey
	case !ok || r.Subject != c.Subject:
		return "", nil, ErrNotConnected
	case len(r.Sealed) == 0:
		return "", nil, ErrReconnect
	}
	key := m.grantKey(c.Key)
	e := m.opened[o.place]
	if e == nil || e.id != r.ID {
		t, err := unseal(key, r, srv)
		if err != nil {
			return "", nil, ErrReconnect
		}
		e = &opened{id: r.ID, key: key, token: t}
		m.opened[o.place] = e
	} else if subtle.ConstantTimeCompare(e.key, key) != 1 {
		return "", nil, ErrReconnect
	}
	e.used = m.now()
	if e.renewing != nil {
		return "", e.renewing, nil
	}
	if e.unsaved && m.saveRenewed(o.place, srv, e) != nil {
		return "", nil, ErrStore
	}
	left := e.token.Expiry.Sub(m.now())
	ends := !e.token.Expiry.IsZero()
	if e.token.Refresh == "" {
		if ends && left <= 0 || e.token.Access == stale {
			m.loginOver(r)
			return "", nil, ErrReconnect
		}
		return e.token.Access, nil, nil
	}
	// A login from before the hub started is renewed before it is used. The
	// server refuses that if the login was ended since, so a store that was put
	// back from a backup doesn't bring an ended connection back.
	if !renewed && (ends && left < refreshEarly || e.token.Access == stale || !m.current[r.ID]) {
		return "", m.renew(o, srv, e), nil
	}
	return e.token.Access, nil, nil
}

// renew refreshes an opened grant. It doesn't stop when the request that needed
// it goes away: others may be waiting, and a login that was replaced at the
// server but not saved here would be lost. Only ending the access stops it.
func (m *Manager) renew(by *op, srv *Server, e *opened) *renewal {
	w := &renewal{done: make(chan struct{})}
	e.renewing = w
	refresh, resource, session, subject := e.token.Refresh, e.token.Resource, by.session, by.subject
	m.work.Go(func() {
		started := time.Now()
		t, err := m.refreshed(session, subject, srv, refresh, resource)

		m.mu.Lock()
		r, ok := m.store.records[place{session, srv.Name}]
		switch {
		case !ok || r.ID != e.id:
			// The connection ended, or was made anew, meanwhile.
			if err == nil {
				m.revokeUnused(place{session, srv.Name}, srv, t)
			}
			err = ErrEnded
		case errors.Is(err, errGrantOver):
			m.loginOver(r)
			err = ErrReconnect
		case err == nil:
			if t.Refresh == "" {
				t.Refresh = refresh // not replaced
			}
			e.token, e.unsaved = t, true
			m.current[r.ID] = true
			if m.saveRenewed(r.place(), srv, e) != nil {
				err = ErrStore
			}
		}
		e.renewing = nil
		m.mu.Unlock()

		w.err = err
		close(w.done)
		m.report(srv.Name, "renewing a login", time.Since(started), err)
	})
	return w
}

func (m *Manager) refreshed(session, subject string, srv *Server, refresh, resource string) (token, error) {
	o, err := m.start(context.Background(), &op{place: place{session, srv.Name}, subject: subject, renews: true}, refreshTimeout)
	if err != nil {
		return token{}, err
	}
	defer m.finish(o)
	is, err := m.issuerOf(o.ctx, srv, false)
	if err != nil {
		return token{}, m.unless(o, err)
	}
	// No scope: the login keeps the ones it has.
	t, err := m.tokenFor(o.ctx, srv, is, resource, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if err != nil {
		return token{}, m.unless(o, err)
	}
	return t, nil
}

// saveRenewed puts e's login on disk. Until that worked it isn't used: a crash
// after using it would leave only the old one, which the server may no longer
// take.
func (m *Manager) saveRenewed(p place, srv *Server, e *opened) error {
	r := m.store.records[p]
	sealed, err := seal(e.key, r, srv, e.token)
	if err != nil {
		return err
	}
	r.Sealed = sealed
	if err := m.store.put(r); err != nil {
		return err
	}
	e.unsaved = false
	return nil
}

// loginOver removes a login its server ended and leaves the note that says so.
func (m *Manager) loginOver(r record) {
	delete(m.opened, r.place())
	delete(m.current, r.ID)
	_ = m.store.empty(r) // sweep tries again
}

// Disconnect ends the caller's connection to one server.
func (m *Manager) Disconnect(c Caller, name string) error {
	srv, err := m.server(name)
	if err != nil {
		return err
	}
	if !srv.SignIn() {
		return ErrUnknown
	}
	return m.end(func(p place, subject string) bool {
		return p == place{c.Session, name} && subject == c.Subject
	}, c)
}

// EndSession ends everything one browser session had. key is that session's own
// if the browser is here to bring it, else the zero Key.
func (m *Manager) EndSession(session string, key Key) error {
	return m.end(func(p place, _ string) bool { return p.session == session }, Caller{Session: session, Key: key})
}

// EndSubject ends everything a person had, in every browser.
func (m *Manager) EndSubject(subject string) error {
	return m.end(func(_ place, s string) bool { return s == subject }, Caller{})
}

// end removes what match picks and stops the work under it, at once. Logins the
// hub can still open are then revoked at their servers, without waiting for it.
// An error means that the file still has something that was removed.
func (m *Manager) end(match func(p place, subject string) bool, by Caller) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for o := range m.ops {
		if match(o.place, o.subject) {
			o.over = true
			o.cancel()
		}
	}
	for state, f := range m.flows {
		if match(f.place, f.subject) {
			delete(m.flows, state)
		}
	}
	var ended []place
	for p, r := range m.store.records {
		if !match(p, r.Subject) {
			continue
		}
		ended = append(ended, p)
		if srv, err := m.server(p.server); err == nil {
			if t, ok := m.stillOpens(r, srv, by); ok {
				m.revokeLater(srv, t)
			}
		}
		delete(m.opened, p)
		delete(m.current, r.ID)
	}
	if err := m.store.drop(ended...); err != nil {
		return ErrStore
	}
	return nil
}

// stillOpens returns r's login if it is open already or by's key opens it.
func (m *Manager) stillOpens(r record, srv *Server, by Caller) (token, bool) {
	if e := m.opened[r.place()]; e != nil && e.id == r.ID {
		return e.token, true
	}
	if !by.Key.ok || by.Session != r.Session {
		return token{}, false
	}
	t, err := unseal(m.grantKey(by.Key), r, srv)
	return t, err == nil
}

// revokeUnused revokes a login that came too late to be kept, so that it doesn't
// stay valid with nobody to use it. Not while there is another one at p: a
// provider may count both as one, and end the good one with it.
func (m *Manager) revokeUnused(p place, srv *Server, t token) {
	if r, ok := m.store.records[p]; !ok || len(r.Sealed) == 0 {
		m.revokeLater(srv, t)
	}
}

func (m *Manager) revokeLater(srv *Server, t token) {
	m.work.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), revokeTimeout)
		defer cancel()
		started := time.Now()
		err := m.revoke(ctx, srv, t)
		m.report(srv.Name, "revoking a login", time.Since(started), err)
	})
}

// Run removes what expired, until ctx ends. It then waits a little for
// refreshes under way, so that a restart doesn't lose the logins they bring.
func (m *Manager) Run(ctx context.Context) {
	tick := time.NewTicker(m.sweeps)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			m.sweep()
		case <-ctx.Done():
			done := make(chan struct{})
			go func() { m.work.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
			return
		}
	}
}

// sweep ends the connections of sessions that are over, forgets logins nobody
// used for a while, and tries again what couldn't be written.
func (m *Manager) sweep() {
	m.mu.Lock()
	who := map[string]string{} // subject by session
	for p, r := range m.store.records {
		who[p.session] = r.Subject
	}
	for state, f := range m.flows {
		if m.now().Sub(f.started) > flowTTL {
			delete(m.flows, state)
		}
	}
	for p, e := range m.opened {
		if e.unsaved && e.renewing == nil {
			if srv, err := m.server(p.server); err == nil {
				_ = m.saveRenewed(p, srv, e)
			}
		}
		if m.now().Sub(e.used) > idleTTL && e.renewing == nil && !e.unsaved {
			delete(m.opened, p)
		}
	}
	_ = m.store.flush()
	m.mu.Unlock()

	for session, subject := range who {
		if _, live, err := m.live(session, subject); err == nil && !live {
			_ = m.EndSession(session, Key{})
		}
	}
}

// unless prefers saying that the access ended over what that did to the work.
func (m *Manager) unless(o *op, err error) error {
	if m.isOver(o) {
		return ErrEnded
	}
	return err
}

// timed reports how the work between it and the returned call went. When ctx, the
// request it was for, is gone by then, the person left. That says nothing about
// the server, so a Fault is not one.
func (m *Manager) timed(ctx context.Context, server, doing string, err *error) func() {
	started := time.Now()
	return func() {
		var fault *Fault
		if ctx.Err() != nil && errors.As(*err, &fault) {
			*err = ctx.Err()
		}
		m.report(server, doing, time.Since(started), *err)
	}
}
