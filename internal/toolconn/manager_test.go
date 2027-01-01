package toolconn

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

const testOrigin = "https://hub.example.com"

// hub is a Manager with everything a real hub gives it, faked.
type hub struct {
	t   *testing.T
	m   *Manager
	cfg Config
	dir string

	mu       sync.Mutex
	sessions map[string]string // subject by session
	until    time.Time
	liveErr  error
	reports  []string
}

// newHub starts a hub that lists every site under its name.
func newHub(t *testing.T, sites map[string]*toolconntest.Site) *hub {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	secret := write("client-secret", toolconntest.ClientSecret+"\n")
	var servers []map[string]any
	for name, site := range sites {
		servers = append(servers, map[string]any{
			"name": name, "url": site.URL(), "issuer": site.Issuer(),
			"client_id": toolconntest.ClientID, "client_secret_file": secret,
			"tools": []string{"search", "missing", "write", toolconntest.PersonTool("alice"), toolconntest.PersonTool("bob")},
		})
	}
	list, err := json.Marshal(map[string]any{"servers": servers})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(write("servers.json", string(list)), write("tool-secret", strings.Repeat("s", 40)))
	if err != nil {
		t.Fatal(err)
	}
	h := &hub{t: t, cfg: *cfg, dir: filepath.Join(dir, "meta"), sessions: map[string]string{}, until: time.Now().Add(time.Hour)}
	h.start()
	return h
}

func TestCatalogCapacitySharedAcrossSessions(t *testing.T) {
	h, _, alice := oneSite(t)
	ctx := t.Context()
	srv, stamp, err := h.m.server(alice.Subject, "notes")
	if err != nil {
		t.Fatal(err)
	}
	permit := func(c Caller) *op {
		t.Helper()
		active, err := h.m.start(ctx, &op{place: place{c.Session, "notes"}, subject: c.Subject, stamp: stamp, check: true}, srv, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.m.finish(active) })
		return active
	}
	const notes = "notes"
	var first *op
	for i := range maxAccountChecks {
		held := permit(h.signIn("alice-"+strconv.Itoa(i), alice.Subject))
		if i == 0 {
			first = held
		}
	}
	if _, err := h.m.CheckTools(ctx, alice, notes); !errors.Is(err, ErrBusy) {
		t.Fatalf("next session on saturated account: %v", err)
	}
	for i := maxAccountChecks; i < maxHubChecks; i++ {
		c := "other-" + strconv.Itoa(i)
		permit(h.signIn(c, c))
	}
	bob := h.signIn("bob-browser", "bob")
	if _, err := h.m.CheckTools(ctx, bob, notes); !errors.Is(err, ErrBusy) {
		t.Fatalf("new account on saturated hub: %v", err)
	}
	h.m.finish(first)
	permit(bob)
}

func startSite(t *testing.T) *toolconntest.Site {
	t.Helper()
	site := toolconntest.Start("search")
	t.Cleanup(site.Close)
	site.Set(func(k *toolconntest.Knobs) { k.Person = "alice" })
	return site
}

func oneSite(t *testing.T) (*hub, *toolconntest.Site, Caller) {
	t.Helper()
	site := startSite(t)
	h := newHub(t, map[string]*toolconntest.Site{"notes": site})
	return h, site, h.signIn("session-a", "alice")
}

// start starts the hub, or starts it again on the same disk.
func (h *hub) start() {
	h.m = New(Options{
		Config: h.cfg, MetaDir: h.dir, Origin: testOrigin,
		Live: func(session, subject string) (time.Time, bool, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.until, h.sessions[session] == subject && time.Now().Before(h.until), h.liveErr
		},
		Report: func(server, doing string, _ time.Duration, err error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			line := server + ": " + doing
			if err != nil {
				line += ": " + err.Error()
			}
			h.reports = append(h.reports, line)
		},
	})
	m := h.m
	h.t.Cleanup(m.work.Wait)
}

func (h *hub) signIn(session, subject string) Caller {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessions[session] = subject
	return Caller{Session: session, Subject: subject, Key: h.m.ReadKey(session, h.m.NewKey(session))}
}

func (h *hub) signOut(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, session)
}

// answer starts a sign-in and returns what its server sends the browser back
// with.
func (h *hub) answer(c Caller, server string) url.Values {
	h.t.Helper()
	to, err := h.m.Connect(context.Background(), c, server, "")
	if err != nil {
		h.t.Fatalf("Connect: %v", err)
	}
	back, err := toolconntest.SignIn(to)
	if err != nil {
		h.t.Fatal(err)
	}
	if got, want := back.Scheme+"://"+back.Host+back.Path, testOrigin+CallbackPath(server); got != want {
		h.t.Fatalf("sent back to %s, want %s", got, want)
	}
	return back.Query()
}

func (h *hub) connect(c Caller, server string) {
	h.t.Helper()
	if err := h.finish(c, server, h.answer(c, server)); err != nil {
		h.t.Fatalf("Callback: %v", err)
	}
}

func (h *hub) finish(c Caller, server string, q url.Values) error {
	_, err := h.m.Callback(context.Background(), c, server, q)
	return err
}

func (h *hub) call(c Caller, server string) error {
	_, err := h.m.CheckTools(context.Background(), c, server)
	return err
}

func (h *hub) state(c Caller, server string) State {
	h.t.Helper()
	all, err := h.m.List(c)
	if err != nil {
		h.t.Fatalf("List: %v", err)
	}
	for _, st := range all {
		if st.Server.Name == server {
			return st.State
		}
	}
	h.t.Fatalf("no server %q", server)
	return ""
}

func (h *hub) file() string { return filepath.Join(h.dir, FileName) }

func (h *hub) disk() string {
	h.t.Helper()
	data, err := os.ReadFile(h.file())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		h.t.Fatal(err)
	}
	return string(data)
}

// sealed counts the logins on disk.
func (h *hub) sealed() int { return strings.Count(h.disk(), `"sealed"`) }

func wantErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got error %v, want %v", got, want)
	}
}

func wantFault(t *testing.T, err error, text string) {
	t.Helper()
	var f *Fault
	if !errors.As(err, &f) || !strings.Contains(f.Error(), text) {
		t.Fatalf("got error %v, want a fault with %q", err, text)
	}
}

func TestConnectAndCheckTools(t *testing.T) {
	h, site, alice := oneSite(t)
	if got := h.state(alice, "notes"); got != StateDisconnected {
		t.Fatalf("state before = %q", got)
	}
	wantErr(t, h.call(alice, "notes"), ErrNotConnected)
	h.connect(alice, "notes")
	if got := h.state(alice, "notes"); got != StateConnected {
		t.Fatalf("state after = %q", got)
	}
	found, err := h.m.CheckTools(context.Background(), alice, "notes")
	if err != nil {
		t.Fatal(err)
	}
	// Of the listed five, "missing" and bob's don't exist and "write" isn't
	// marked as only reading.
	if got := strings.Join(found.Usable, ","); found.Listed != 5 || got != "login-of-alice,search" {
		t.Fatalf("CheckTools = %d listed, usable %s", found.Listed, got)
	}
	for path, want := range map[string]int{"/authorize": 1, "/token": 1} {
		requests := site.Requests(path)
		if len(requests) != want {
			t.Fatalf("%s got %d requests, want %d", path, len(requests), want)
		}
		if got := requests[0].Form.Get("resource"); got != site.URL() {
			t.Errorf("%s had resource %q, want %q", path, got, site.URL())
		}
	}
}

func TestPeopleAndServersNeverCross(t *testing.T) {
	sites := map[string]*toolconntest.Site{"notes": startSite(t), "tasks": startSite(t)}
	h := newHub(t, sites)
	people := map[string]Caller{"alice": h.signIn("session-a", "alice"), "bob": h.signIn("session-b", "bob")}
	for person, c := range people {
		for name, site := range sites {
			// Every call below then renews first, so logins are rewritten throughout.
			site.Set(func(k *toolconntest.Knobs) { k.Person, k.Lifetime = person, 1 })
			h.connect(c, name)
		}
	}
	var wg sync.WaitGroup
	for person, c := range people {
		for name := range sites {
			for range maxAccountChecks / len(sites) {
				wg.Go(func() {
					for range 4 {
						found, err := h.m.CheckTools(context.Background(), c, name)
						if err != nil {
							t.Errorf("%s at %s: %v", person, name, err)
							return
						}
						if got := strings.Join(found.Usable, ","); got != toolconntest.PersonTool(person)+",search" {
							t.Errorf("%s at %s got the tools of %s", person, name, got)
						}
					}
				})
			}
		}
	}
	wg.Wait()
	// No server ever saw a token another one issued.
	for name, site := range sites {
		for other, otherSite := range sites {
			if other == name {
				continue
			}
			for _, r := range site.Requests("/mcp") {
				if token := strings.TrimPrefix(r.Authorization, "Bearer "); token != "" && otherSite.PersonOf(token) != "" {
					t.Errorf("%s was sent a login of %s", name, other)
				}
			}
		}
	}
	// Nor does a person's key open what another has, in either's name.
	alice, bob := people["alice"], people["bob"]
	for what, c := range map[string]Caller{
		"bob's key":              {Session: alice.Session, Subject: "alice", Key: bob.Key},
		"alice's session as bob": {Session: alice.Session, Subject: "bob", Key: alice.Key},
		"another session":        {Session: bob.Session, Subject: "alice", Key: alice.Key},
	} {
		if h.call(c, "notes") == nil {
			t.Errorf("%s opened alice's login", what)
		}
	}
}

func TestTabsRefreshOnce(t *testing.T) {
	h, site, alice := oneSite(t)
	site.Set(func(k *toolconntest.Knobs) { k.Lifetime = 1 })
	h.connect(alice, "notes")
	var wg sync.WaitGroup
	for range maxAccountChecks {
		wg.Go(func() {
			if err := h.call(alice, "notes"); err != nil {
				t.Errorf("a tab's check failed: %v", err)
			}
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, r := range site.Requests("/token") {
		if r.Form.Get("grant_type") != "refresh_token" {
			continue
		}
		if r.Form.Get("resource") != site.URL() {
			t.Errorf("a refresh had resource %q", r.Form.Get("resource"))
		}
		if r.Form.Has("scope") {
			t.Error("a refresh asked for a scope")
		}
		if seen[r.Form.Get("refresh_token")] {
			t.Fatal("a refresh token was used twice")
		}
		seen[r.Form.Get("refresh_token")] = true
	}
	if len(seen) == 0 {
		t.Fatal("nothing was refreshed")
	}
}

func TestRefusedLoginIsRenewedOnce(t *testing.T) {
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	site.ExpireAccess()
	if err := h.call(alice, "notes"); err != nil {
		t.Fatalf("a call after the server ended the access token: %v", err)
	}
	// A server that refuses every login must not have it renewed for ever.
	site.Set(func(k *toolconntest.Knobs) { k.Tool = func(context.Context) { site.ExpireAccess() } })
	before := len(site.Requests("/token"))
	wantFault(t, h.call(alice, "notes"), "does not accept the login")
	if got := len(site.Requests("/token")) - before; got != 1 {
		t.Fatalf("%d renewals for one call", got)
	}
}

func TestRestartKeepsConnections(t *testing.T) {
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	h.start()
	if got := h.state(alice, "notes"); got != StateConnected {
		t.Fatalf("state after a restart = %q", got)
	}
	for range 2 {
		if err := h.call(alice, "notes"); err != nil {
			t.Fatalf("call after a restart: %v", err)
		}
	}
	// The old access token was still good, but the login is checked once.
	if got := len(site.Requests("/token")); got != 2 {
		t.Fatalf("%d token requests, want the sign-in and one renewal", got)
	}
}

func TestCrashBetweenRotationAndSave(t *testing.T) {
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	before := h.disk()
	h.start()
	if err := h.call(alice, "notes"); err != nil { // rotates and saves
		t.Fatal(err)
	}
	if err := os.WriteFile(h.file(), []byte(before), 0o600); err != nil { // as if the save never happened
		t.Fatal(err)
	}
	h.start()
	wantErr(t, h.call(alice, "notes"), ErrReconnect)
	asked := len(site.Requests("/token"))
	for range 3 {
		wantErr(t, h.call(alice, "notes"), ErrReconnect)
	}
	if got := len(site.Requests("/token")); got != asked {
		t.Fatalf("a login known to be over was tried %d more times", got-asked)
	}
	if h.sealed() != 0 {
		t.Fatal("a login that is over is still on disk")
	}
	if got := h.state(alice, "notes"); got != StateReconnect {
		t.Fatalf("state = %q", got)
	}
	h.connect(alice, "notes")
	if err := h.call(alice, "notes"); err != nil {
		t.Fatalf("call after connecting again: %v", err)
	}
}

func TestRenewedLoginIsSavedBeforeUse(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes everywhere")
	}
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	h.start()
	if err := os.Chmod(h.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.dir, 0o700) }) //nolint:gosec // a directory needs its x bit
	calls := len(site.Requests("/mcp"))
	for range 2 {
		wantErr(t, h.call(alice, "notes"), ErrStore)
	}
	if got := len(site.Requests("/mcp")); got != calls {
		t.Fatal("a login was used before it was saved")
	}
	renewals := len(site.Requests("/token"))
	if err := os.Chmod(h.dir, 0o700); err != nil { //nolint:gosec // as above
		t.Fatal(err)
	}
	if err := h.call(alice, "notes"); err != nil {
		t.Fatalf("call once the disk works again: %v", err)
	}
	if got := len(site.Requests("/token")); got != renewals {
		t.Fatal("the renewed login was thrown away")
	}
}

func TestPassingErrorsKeepTheLogin(t *testing.T) {
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	h.start()
	for _, answer := range []func(http.ResponseWriter){
		func(w http.ResponseWriter) { http.Error(w, "busy", http.StatusServiceUnavailable) },
		func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"temporarily_unavailable"}`)
		},
		func(http.ResponseWriter) { panic(http.ErrAbortHandler) },
	} {
		site.Set(func(k *toolconntest.Knobs) {
			k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, "/token") {
					return false
				}
				answer(w)
				return true
			}
		})
		var f *Fault
		if err := h.call(alice, "notes"); !errors.As(err, &f) {
			t.Fatalf("call = %v, want a fault", err)
		}
		if got := h.state(alice, "notes"); got != StateConnected {
			t.Fatalf("state after a passing error = %q", got)
		}
	}
	site.Set(func(k *toolconntest.Knobs) { k.Serve = nil })
	if err := h.call(alice, "notes"); err != nil {
		t.Fatalf("call once the server is back: %v", err)
	}
}

func TestNoRefreshToken(t *testing.T) {
	h, site, alice := oneSite(t)
	site.Set(func(k *toolconntest.Knobs) { k.NoRefresh = true })
	h.connect(alice, "notes")
	h.start()
	if err := h.call(alice, "notes"); err != nil {
		t.Fatal(err)
	}
	h.m.now = func() time.Time { return time.Now().Add(time.Hour) }
	wantErr(t, h.call(alice, "notes"), ErrReconnect)
	if h.sealed() != 0 {
		t.Fatal("a login that ended is still on disk")
	}
}

func TestDiskAndSecretOpenNothing(t *testing.T) {
	h, site, alice := oneSite(t)
	site.Set(func(k *toolconntest.Knobs) { k.NoRefresh = true }) // so that a restart doesn't need the server
	cookie := h.m.NewKey(alice.Session)
	alice.Key = h.m.ReadKey(alice.Session, cookie)
	h.connect(alice, "notes")
	seed, _ := base64.RawURLEncoding.DecodeString(cookie)
	err := filepath.WalkDir(filepath.Dir(h.dir), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // the test's own files
		for _, secret := range [][]byte{[]byte(toolconntest.Canary), []byte(cookie), seed[:seedBytes], seed[seedBytes:]} {
			for _, form := range [][]byte{secret, []byte(base64.StdEncoding.EncodeToString(secret)), []byte(hex.EncodeToString(secret))} {
				if bytes.Contains(data, form) {
					t.Errorf("%s holds a secret", filepath.Base(path))
				}
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	// Somebody with the disk and the hub's secret can even mint a cookie the hub
	// takes for this session. It is the wrong one.
	h.start()
	thief := alice
	thief.Key = h.m.ReadKey(alice.Session, h.m.NewKey(alice.Session))
	if !thief.Key.Valid() {
		t.Fatal("the test has no valid key")
	}
	wantErr(t, h.call(thief, "notes"), ErrReconnect)
	thief.Key = Key{}
	wantErr(t, h.call(thief, "notes"), ErrNoKey)

	// The cookie without the hub's secret opens nothing either.
	h.cfg.Secret = []byte(strings.Repeat("x", 40))
	h.start()
	if h.m.ReadKey(alice.Session, cookie).Valid() {
		t.Error("a cookie made with another secret was taken")
	}
	wantErr(t, h.call(alice, "notes"), ErrReconnect)
}

func TestKeyIsNeededForEveryUse(t *testing.T) {
	h, _, alice := oneSite(t)
	h.connect(alice, "notes")
	if err := h.call(alice, "notes"); err != nil {
		t.Fatal(err)
	}
	if h.m.opened[place{alice.Session, "notes"}] == nil {
		t.Fatal("the login isn't open in memory, so this shows nothing")
	}
	other := alice
	other.Key = Key{}
	wantErr(t, h.call(other, "notes"), ErrNoKey)
	other.Key = h.m.ReadKey(alice.Session, h.m.NewKey(alice.Session))
	wantErr(t, h.call(other, "notes"), ErrReconnect)
	if got := h.state(other, "notes"); got != StateReconnect {
		t.Errorf("state without the key = %q", got)
	}
	if err := h.call(alice, "notes"); err != nil {
		t.Fatalf("the right key no longer works: %v", err)
	}
	if h.m.ReadKey("session-b", h.m.NewKey(alice.Session)).Valid() {
		t.Error("a key was taken for another session")
	}
}

func TestOpenedLoginIsForgottenWhenIdle(t *testing.T) {
	h, _, alice := oneSite(t)
	h.connect(alice, "notes")
	h.m.sweep()
	if len(h.m.opened) != 1 {
		t.Fatal("forgotten too early")
	}
	h.m.now = func() time.Time { return time.Now().Add(idleTTL + time.Second) }
	h.m.sweep()
	if len(h.m.opened) != 0 {
		t.Fatal("still open in memory after the idle time")
	}
	if err := h.call(alice, "notes"); err != nil {
		t.Fatalf("call afterwards: %v", err)
	}
}

// endings are the ways access ends that the Manager is told about. The hub's
// tests check that each of its routes uses one.
var endings = map[string]func(*hub, Caller) error{
	"disconnect":   func(h *hub, c Caller) error { return h.m.Disconnect(c, "notes") },
	"sign-out":     func(h *hub, c Caller) error { return h.m.EndSession(c.Session, c.Key) },
	"ended remote": func(h *hub, c Caller) error { return h.m.EndSession(c.Session, Key{}) },
	"disabled":     func(h *hub, c Caller) error { return h.m.EndSubject(c.Subject) },
}

func TestEveryEndingStopsCalls(t *testing.T) {
	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			h, site, alice := oneSite(t)
			h.connect(alice, "notes")
			bob := h.signIn("session-b", "bob")
			site.Set(func(k *toolconntest.Knobs) { k.Person = "bob" })
			h.connect(bob, "notes")

			inside, stopped := make(chan struct{}, 1), make(chan struct{})
			site.Set(func(k *toolconntest.Knobs) {
				k.Tool = func(ctx context.Context) {
					inside <- struct{}{}
					<-ctx.Done()
					close(stopped)
				}
			})
			result := make(chan error, 1)
			go func() { result <- h.call(alice, "notes") }()
			<-inside
			if err := end(h, alice); err != nil {
				t.Fatal(err)
			}
			if h.sealed() != 1 { // bob's
				t.Fatal("the login is still on disk")
			}
			select {
			case err := <-result:
				wantErr(t, err, ErrEnded)
			case <-time.After(5 * time.Second):
				t.Fatal("the call goes on")
			}
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("the request to the server goes on")
			}
			site.Set(func(k *toolconntest.Knobs) { k.Tool = nil })
			wantErr(t, h.call(alice, "notes"), ErrNotConnected)
			if err := h.call(bob, "notes"); err != nil {
				t.Fatalf("somebody else's connection ended too: %v", err)
			}
		})
	}
}

func TestSessionExpiryStopsCalls(t *testing.T) {
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	h.mu.Lock()
	h.until = time.Now().Add(300 * time.Millisecond)
	h.mu.Unlock()
	site.Set(func(k *toolconntest.Knobs) { k.Tool = func(ctx context.Context) { <-ctx.Done() } })
	started := time.Now()
	if h.call(alice, "notes") == nil {
		t.Fatal("a call outlived its session")
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the call went on for %s", took)
	}
	wantErr(t, h.call(alice, "notes"), ErrEnded)
	if h.sealed() != 1 {
		t.Fatal("removed before the sweep, so the next check shows nothing")
	}
	h.m.sweep()
	if h.sealed() != 0 {
		t.Fatal("an expired session's login is still on disk")
	}
}

func TestUnknownSessionStateDeniesAndKeeps(t *testing.T) {
	h, _, alice := oneSite(t)
	h.connect(alice, "notes")
	h.mu.Lock()
	h.liveErr = errors.New("the store can't be read")
	h.mu.Unlock()
	wantErr(t, h.call(alice, "notes"), ErrStore)
	h.m.sweep()
	h.start()
	if h.sealed() != 1 {
		t.Fatal("a login was removed though nobody could tell that its session is over")
	}
	h.signOut(alice.Session)
	h.mu.Lock()
	h.liveErr = nil
	h.mu.Unlock()
	h.start()
	if h.sealed() != 0 {
		t.Fatal("a session that ended while the hub was down kept its login")
	}
}

// hold makes the token endpoint wait before it answers, once the grant is used
// up there.
func hold(site *toolconntest.Site) (inside, release chan struct{}) {
	inside, release = make(chan struct{}, 1), make(chan struct{})
	site.Set(func(k *toolconntest.Knobs) {
		k.Token = func(http.ResponseWriter, url.Values) bool {
			inside <- struct{}{}
			<-release
			return false
		}
	})
	return inside, release
}

// A person who leaves the page while a server takes its time is no news about
// that server, so nothing calls it a fault.
func TestLeavingIsNotTheServersFault(t *testing.T) {
	for _, what := range []string{"sign-in", "callback", "refresh", "check", "call"} {
		t.Run(what, func(t *testing.T) {
			h, site, alice := oneSite(t)
			var work func(context.Context) error
			switch what {
			case "sign-in":
				work = func(ctx context.Context) error {
					_, err := h.m.Connect(ctx, alice, "notes", "")
					return err
				}
			case "callback":
				q := h.answer(alice, "notes")
				work = func(ctx context.Context) error { _, err := h.m.Callback(ctx, alice, "notes", q); return err }
			case "call":
				h.connect(alice, "notes")
				work = func(ctx context.Context) error {
					_, err := h.m.Call(ctx, alice, "notes", "search", nil)
					return err
				}
			default:
				h.connect(alice, "notes")
				work = func(ctx context.Context) error {
					_, err := h.m.CheckTools(ctx, alice, "notes")
					return err
				}
			}
			var inside, release chan struct{}
			if what == "callback" || what == "refresh" {
				if what == "refresh" {
					h.start()
				}
				inside, release = hold(site)
			} else {
				inside, release = make(chan struct{}, 1), make(chan struct{})
				site.Set(func(k *toolconntest.Knobs) {
					k.Serve = func(http.ResponseWriter, *http.Request) bool {
						select {
						case inside <- struct{}{}:
						default:
						}
						<-release
						return false
					}
				})
			}
			ctx, leave := context.WithCancel(context.Background())
			result := make(chan error, 1)
			go func() { result <- work(ctx) }()
			<-inside
			leave()
			err := <-result
			close(release)
			h.m.work.Wait()
			wantErr(t, err, context.Canceled)
			h.mu.Lock()
			defer h.mu.Unlock()
			if all := strings.Join(h.reports, "\n"); strings.Contains(all, "reached") {
				t.Errorf("reported as the server's fault:\n%s", all)
			}
		})
	}
}

func TestLateAnswersBringNothingBack(t *testing.T) {
	for name, end := range endings {
		for _, what := range []string{"callback", "refresh"} {
			t.Run(name+" during a "+what, func(t *testing.T) {
				h, site, alice := oneSite(t)
				var work func() error
				if what == "callback" {
					q := h.answer(alice, "notes")
					work = func() error { return h.finish(alice, "notes", q) }
				} else {
					h.connect(alice, "notes")
					h.start()
					work = func() error { return h.call(alice, "notes") }
				}
				inside, release := hold(site)
				result := make(chan error, 1)
				go func() { result <- work() }()
				<-inside
				if err := end(h, alice); err != nil {
					t.Fatal(err)
				}
				close(release)
				wantErr(t, <-result, ErrEnded)
				h.m.work.Wait()
				if h.sealed() != 0 || h.state(alice, "notes") != StateDisconnected {
					t.Fatal("a late answer brought the connection back")
				}
				h.start()
				if h.state(alice, "notes") != StateDisconnected {
					t.Fatal("a late answer brought the connection back after a restart")
				}
			})
		}
	}
}

// TestEndingJustBeforeTheSave ends the access in the moment between a login
// arriving and being saved, when nothing is left to cancel.
func TestEndingJustBeforeTheSave(t *testing.T) {
	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			h, site, alice := oneSite(t)
			q := h.answer(alice, "notes")
			var once sync.Once
			h.m.now = func() time.Time { // read after the login arrived, outside the lock
				if len(site.Requests("/token")) > 0 {
					once.Do(func() { _ = end(h, alice) })
				}
				return time.Now()
			}
			wantErr(t, h.finish(alice, "notes", q), ErrEnded)
			h.m.work.Wait()
			if h.sealed() != 0 {
				t.Fatal("the login was saved")
			}
			if len(site.Requests("/revoke")) == 0 {
				t.Error("the login nobody will use wasn't revoked")
			}
		})
	}
}

func TestLateRefreshDoesNotReplaceANewLogin(t *testing.T) {
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	h.start()
	inside, release := hold(site)
	result := make(chan error, 1)
	go func() { result <- h.call(alice, "notes") }()
	<-inside
	site.Set(func(k *toolconntest.Knobs) { k.Token = nil })
	h.connect(alice, "notes")
	id := h.m.store.records[place{alice.Session, "notes"}].ID
	saved := h.disk()
	// This provider takes one login's end for the end of them all.
	site.Set(func(k *toolconntest.Knobs) {
		k.Serve = func(_ http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/revoke") {
				site.EndLogins()
			}
			return false
		}
	})
	close(release)
	wantErr(t, <-result, ErrEnded)
	h.m.work.Wait()
	if h.m.store.records[place{alice.Session, "notes"}].ID != id || h.disk() != saved {
		t.Fatal("the old login's refresh wrote over the new one")
	}
	if err := h.call(alice, "notes"); err != nil {
		t.Fatalf("the new login afterwards: %v", err)
	}
}

// TestLateRefreshOfARemovedLoginIsRevoked ends the access in the moment between
// a renewed login arriving and being saved.
func TestLateRefreshOfARemovedLoginIsRevoked(t *testing.T) {
	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			h, site, alice := oneSite(t)
			h.connect(alice, "notes")
			h.start()
			var once sync.Once
			h.m.now = func() time.Time { // read after the login arrived, outside the lock
				if len(site.Requests("/token")) > 1 {
					once.Do(func() { _ = end(h, alice) })
				}
				return time.Now()
			}
			wantErr(t, h.call(alice, "notes"), ErrEnded)
			h.m.work.Wait()
			revoked := map[string]bool{}
			for _, r := range site.Requests("/revoke") {
				revoked[r.Form.Get("token")] = true
			}
			if len(revoked) != 4 {
				t.Errorf("%d tokens revoked, want both of the old login and both of the new one", len(revoked))
			}
			if h.sealed() != 0 {
				t.Error("the login was saved")
			}
		})
	}
}

// TestLoginThatCannotBeSaved: it is revoked, unless an older one is still there.
func TestLoginThatCannotBeSaved(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes everywhere")
	}
	for _, older := range []bool{false, true} {
		h, site, alice := oneSite(t)
		if older {
			h.connect(alice, "notes")
		}
		q := h.answer(alice, "notes")
		if err := os.MkdirAll(h.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(h.dir, 0o500); err != nil { //nolint:gosec // a directory needs its x bit
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(h.dir, 0o700) }) //nolint:gosec // as above
		wantErr(t, h.finish(alice, "notes", q), ErrStore)
		h.m.work.Wait()
		if got := len(site.Requests("/revoke")); (got == 0) != older {
			t.Errorf("with an older login %v: %d revocations", older, got)
		}
		if older {
			// Calling an already-approved read only needs the existing grant;
			// checking the tool catalog also writes its discovery snapshot.
			if _, err := h.run(alice, "search", `{}`); err != nil {
				t.Errorf("the older login afterwards: %v", err)
			}
		}
	}
}

func TestSessionWorkIsCapped(t *testing.T) {
	site := startSite(t)
	sites := map[string]*toolconntest.Site{}
	for i := range maxSessionOps + 1 {
		sites["s"+strconv.Itoa(i)] = site
	}
	h := newHub(t, sites)
	alice, bob := h.signIn("session-a", "alice"), h.signIn("session-b", "bob")
	for name := range sites {
		h.connect(alice, name)
	}
	h.connect(bob, "s0")
	h.start()

	// As many calls as one session may make at once, each of which renews first.
	inside, release := make(chan struct{}, maxSessionOps), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	site.Set(func(k *toolconntest.Knobs) {
		k.Token = func(http.ResponseWriter, url.Values) bool {
			inside <- struct{}{}
			<-release
			return false
		}
	})
	call := func(c Caller, server string) error {
		_, err := h.m.Call(t.Context(), c, server, "search", nil)
		return err
	}
	results := make(chan error, maxSessionOps)
	for i := range maxSessionOps {
		go func() { results <- call(alice, "s"+strconv.Itoa(i)) }()
	}
	for range maxSessionOps {
		select {
		case <-inside:
		case err := <-results:
			t.Fatalf("a call within the cap ended with %v", err)
		}
	}
	wantErr(t, call(alice, "s"+strconv.Itoa(maxSessionOps)), ErrBusy)
	site.Set(func(k *toolconntest.Knobs) { k.Token = nil })
	if err := call(bob, "s0"); err != nil {
		t.Errorf("somebody else's call: %v", err)
	}
	letGo()
	for range maxSessionOps {
		if err := <-results; err != nil {
			t.Errorf("a call within the cap: %v", err)
		}
	}
	if err := call(alice, "s"+strconv.Itoa(maxSessionOps)); err != nil {
		t.Errorf("a call after the others: %v", err)
	}
}

func TestEndedSignInCannotBeFinished(t *testing.T) {
	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			h, _, alice := oneSite(t)
			q := h.answer(alice, "notes")
			if err := end(h, alice); err != nil {
				t.Fatal(err)
			}
			wantErr(t, h.finish(alice, "notes", q), ErrFlow)
		})
	}
}

func TestRevocation(t *testing.T) {
	t.Run("with the browser's key", func(t *testing.T) {
		for name, end := range endings {
			if name == "ended remote" || name == "disabled" {
				continue // those have no key, so only what is open already
			}
			h, site, alice := oneSite(t)
			h.connect(alice, "notes")
			h.start() // nothing is open now
			if err := end(h, alice); err != nil {
				t.Fatal(err)
			}
			h.m.work.Wait()
			if got := len(site.Requests("/revoke")); got != 2 {
				t.Errorf("%s: %d revocations, want one per token", name, got)
			}
		}
	})
	t.Run("without it", func(t *testing.T) {
		h, site, alice := oneSite(t)
		h.connect(alice, "notes") // still open
		if err := h.m.EndSubject("alice"); err != nil {
			t.Fatal(err)
		}
		h.m.work.Wait()
		if got := len(site.Requests("/revoke")); got != 2 {
			t.Errorf("%d revocations of an open login, want one per token", got)
		}
	})
	t.Run("a stuck server holds nothing up", func(t *testing.T) {
		h, site, alice := oneSite(t)
		h.connect(alice, "notes")
		release := make(chan struct{})
		site.Set(func(k *toolconntest.Knobs) {
			k.Serve = func(_ http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/revoke") {
					<-release
				}
				return false
			}
		})
		defer close(release)
		started := time.Now()
		if err := h.m.EndSession(alice.Session, alice.Key); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(started); took > 2*time.Second {
			t.Fatalf("a sign-out waited %s for a server", took)
		}
	})
}

func TestRestoredBackupBringsNothingBack(t *testing.T) {
	h, _, alice := oneSite(t)
	h.connect(alice, "notes")
	backup := h.disk()
	if err := h.m.Disconnect(alice, "notes"); err != nil {
		t.Fatal(err)
	}
	h.m.work.Wait()
	if err := os.WriteFile(h.file(), []byte(backup), 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	wantErr(t, h.call(alice, "notes"), ErrReconnect)
	if h.sealed() != 0 {
		t.Fatal("the restored login is still on disk")
	}
}

func TestStore(t *testing.T) {
	good := `{"version":1,"grants":[]}`
	for name, content := range map[string]string{
		"empty file": "", "not JSON": "nonsense", "cut off": good[:12], "other version": `{"version":2,"grants":[]}`,
		"no id": `{"version":1,"grants":[{"session":"s","subject":"p","server":"notes"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, _, alice := oneSite(t)
			if err := os.MkdirAll(h.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(h.file(), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			h.start()
			if h.m.Err() == nil {
				t.Fatal("the store counts as usable")
			}
			if _, err := h.m.List(alice); !errors.Is(err, ErrStore) {
				t.Errorf("List = %v", err)
			}
			if _, err := h.m.Connect(context.Background(), alice, "notes", ""); !errors.Is(err, ErrStore) {
				t.Errorf("Connect = %v", err)
			}
			_ = h.m.EndSession(alice.Session, Key{})
			h.m.sweep()
			if h.disk() != content {
				t.Error("the file was written over")
			}
		})
	}
	t.Run("leftovers", func(t *testing.T) {
		h, _, alice := oneSite(t)
		h.connect(alice, "notes")
		left := filepath.Join(h.dir, tempPrefix+"1")
		if err := os.WriteFile(left, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.start()
		if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
			t.Error("a half-written file was left")
		}
		info, err := os.Stat(h.file())
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != storeFileMode && runtime.GOOS != "windows" {
			t.Errorf("mode %v", info.Mode())
		}
	})
	t.Run("a removal that can't be written", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root writes everywhere")
		}
		h, _, alice := oneSite(t)
		h.connect(alice, "notes")
		if err := os.Chmod(h.dir, 0o500); err != nil { //nolint:gosec // a directory needs its x bit
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(h.dir, 0o700) }) //nolint:gosec // as above
		wantErr(t, h.m.Disconnect(alice, "notes"), ErrStore)
		wantErr(t, h.call(alice, "notes"), ErrNotConnected)
		if err := os.Chmod(h.dir, 0o700); err != nil { //nolint:gosec // as above
			t.Fatal(err)
		}
		h.m.sweep()
		if h.sealed() != 0 {
			t.Fatal("the sweep didn't write the removal")
		}
	})
}

func TestGrantIsBoundToWhereItBelongs(t *testing.T) {
	key := derive([]byte("seed"), []byte("secret"), grantLabel)
	r := record{Session: "s", Subject: "p", Server: "notes", ID: "1"}
	srv := Server{Name: "notes", URL: "https://notes.example.com/mcp", Issuer: "https://login.example.com", ClientID: "c"}
	sealed, err := seal(key, r, &srv, token{Access: "a"})
	if err != nil {
		t.Fatal(err)
	}
	r.Sealed = sealed
	if _, err := unseal(key, r, &srv); err != nil {
		t.Fatalf("where it belongs: %v", err)
	}
	for name, change := range map[string]func(*record, *Server){
		"session": func(r *record, _ *Server) { r.Session = "x" },
		"subject": func(r *record, _ *Server) { r.Subject = "x" },
		"login":   func(r *record, _ *Server) { r.ID = "2" },
		"server":  func(_ *record, s *Server) { s.Name = "tasks" },
		"address": func(_ *record, s *Server) { s.URL = "https://other.example.com/mcp" },
		"issuer":  func(_ *record, s *Server) { s.Issuer = "https://other.example.com" },
		"client":  func(_ *record, s *Server) { s.ClientID = "x" },
		"content": func(r *record, _ *Server) { r.Sealed = append([]byte{r.Sealed[0] ^ 1}, r.Sealed[1:]...) },
		"length":  func(r *record, _ *Server) { r.Sealed = r.Sealed[:4] },
	} {
		moved, at := r, srv
		change(&moved, &at)
		if _, err := unseal(key, moved, &at); err == nil {
			t.Errorf("opens with another %s", name)
		}
	}
}
