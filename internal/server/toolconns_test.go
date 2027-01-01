package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
	"github.com/jedwards1230/scrim/internal/toolconn"
	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

// toolHub is a running Accounts hub with two tool servers, each with its own
// login system, neither of them the hub's.
type toolHub struct {
	t            *testing.T
	s            *Server
	idp          *oidctest.IdP
	url          string
	cfg          toolconn.Config
	notes, tasks *toolconntest.Site

	mu     sync.Mutex
	bodies strings.Builder // everything the hub answered, headers included
}

func toolConfig(t *testing.T, sites map[string]*toolconntest.Site, tools ...string) *toolconn.Config {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	client := write("client", toolconntest.ClientSecret)
	var servers []map[string]any
	for name, site := range sites {
		servers = append(servers, map[string]any{
			"name": name, "url": site.URL(), "issuer": site.Issuer(), "tools": tools,
			"client_id": toolconntest.ClientID, "client_secret_file": client,
		})
	}
	list, err := json.Marshal(map[string]any{"servers": servers})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := toolconn.Load(write("servers", string(list)), write("secret", strings.Repeat("t", 40)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newToolHub(t *testing.T) *toolHub {
	t.Helper()
	return newToolHubWith(t, "search", "missing")
}

// newToolHubWith lists these tools of either server.
func newToolHubWith(t *testing.T, tools ...string) *toolHub {
	t.Helper()
	h := &toolHub{t: t, idp: oidctest.New(t), notes: toolconntest.Start("search"), tasks: toolconntest.Start("search")}
	t.Cleanup(h.notes.Close)
	t.Cleanup(h.tasks.Close)
	h.idp.EmailVerified = true
	// The hub has to know its own address before it starts.
	ts := httptest.NewUnstartedServer(nil)
	h.url = "http://" + ts.Listener.Addr().String()
	h.cfg = *toolConfig(t, map[string]*toolconntest.Site{"notes": h.notes, "tasks": h.tasks}, tools...)
	s, err := NewHub(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}, HubOptions{
		PushToken: "test-push-token", AttestorToken: "test-attestor-token",
		OIDC: &oidc.Config{
			IssuerURL: h.idp.Issuer(), ClientID: h.idp.ClientID(), ClientSecret: h.idp.ClientSecret(),
			RedirectURL: h.url + "/auth/callback", SessionSecret: oidcTestSecret,
		},
		Tools: &h.cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.s = s
	ts.Config.Handler = s.routes()
	ts.Start()
	t.Cleanup(ts.Close)
	return h
}

// browser is a person's browser: it keeps cookies and sends Fetch Metadata.
type browser struct {
	h      *toolHub
	client *http.Client
}

func (h *toolHub) signIn(subject string) *browser {
	h.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		h.t.Fatal(err)
	}
	b := &browser{h: h, client: &http.Client{Jar: jar, Timeout: 20 * time.Second}}
	h.idp.Subject, h.idp.Email = subject, subject+"@example.com"
	if resp := b.navigate(http.MethodGet, "/auth/login"); resp.StatusCode != http.StatusOK {
		h.t.Fatalf("signing in ended with %d at %s", resp.StatusCode, resp.Request.URL)
	}
	if b.cookie("scrim_tools") == "" {
		h.t.Fatal("signing in set no key cookie")
	}
	return b
}

func (b *browser) cookie(name string) string {
	u, _ := url.Parse(b.h.url)
	for _, c := range b.client.Jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func (b *browser) do(method, path string, header http.Header, follow bool) *http.Response {
	b.h.t.Helper()
	to := path
	if strings.HasPrefix(path, "/") {
		to = b.h.url + path
	}
	req, err := http.NewRequest(method, to, nil)
	if err != nil {
		b.h.t.Fatal(err)
	}
	req.Header = header
	client := *b.client
	if !follow {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	resp, err := client.Do(req)
	if err != nil {
		b.h.t.Fatalf("%s %s: %v", method, path, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		b.h.t.Fatal(err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if strings.HasPrefix(resp.Request.URL.String(), b.h.url) {
		b.h.mu.Lock()
		_, _ = fmt.Fprintf(&b.h.bodies, "%v\n%s\n", resp.Header, body)
		b.h.mu.Unlock()
	}
	return resp
}

func navigation() http.Header {
	return http.Header{"Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"document"}, "Sec-Fetch-Site": {"same-origin"}, "Accept": {"text/html"}}
}

func (b *browser) navigate(method, path string) *http.Response {
	b.h.t.Helper()
	return b.do(method, path, navigation(), true)
}

// fetch is a request by one of the hub's pages.
func (b *browser) fetch(method, path string) (int, string) {
	b.h.t.Helper()
	resp := b.do(method, path, http.Header{"Sec-Fetch-Mode": {"cors"}, "Sec-Fetch-Site": {"same-origin"}}, false)
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// connect presses Connect as person at server, and returns the page it ends on.
func (b *browser) connect(server, person string) *url.URL {
	b.h.t.Helper()
	map[string]*toolconntest.Site{"notes": b.h.notes, "tasks": b.h.tasks}[server].Set(func(k *toolconntest.Knobs) { k.Person = person })
	return b.navigate(http.MethodPost, "/tool-connections/"+server+"/connect").Request.URL
}

func (b *browser) mustConnect(server, person string) {
	b.h.t.Helper()
	if at := b.connect(server, person); at.Path != "/tokens" || at.Query().Get("result") != "connected" || at.Query().Get("tool") != server {
		b.h.t.Fatalf("connecting ended at %s", at)
	}
}

func (b *browser) state(server string) toolconn.State {
	b.h.t.Helper()
	status, body := b.fetch(http.MethodGet, "/api/tool-connections")
	var got toolConnsResponse
	if err := json.Unmarshal([]byte(body), &got); err != nil || status != http.StatusOK {
		b.h.t.Fatalf("GET /api/tool-connections = %d %s", status, body)
	}
	i := slices.IndexFunc(got.Servers, func(s toolConnResponse) bool { return s.Name == server })
	return got.Servers[i].State
}

func (h *toolHub) grants() string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.s.metaDir, toolconn.FileName))
	if err != nil && !os.IsNotExist(err) {
		h.t.Fatal(err)
	}
	return string(data)
}

// restart starts tool connections over from what is on disk.
func (h *toolHub) restart() {
	h.t.Helper()
	if err := h.s.startTools(h.cfg, h.url+"/auth/callback"); err != nil {
		h.t.Fatal(err)
	}
}

func (h *toolHub) admin(method, path, body string) int {
	h.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-push-token")
	rec := httptest.NewRecorder()
	h.s.routes().ServeHTTP(rec, req)
	return rec.Code
}

func TestToolConnectAndDisconnect(t *testing.T) {
	h := newToolHub(t)
	alice := h.signIn("alice")
	if got := alice.state("notes"); got != toolconn.StateDisconnected {
		t.Fatalf("state = %q", got)
	}
	alice.mustConnect("notes", "alice")
	if alice.state("notes") != toolconn.StateConnected || alice.state("tasks") != toolconn.StateDisconnected {
		t.Fatal("connecting one server didn't connect just that one")
	}
	if resp := alice.do(http.MethodGet, "/api/tool-connections", http.Header{}, false); resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v", resp.Header)
	}
	status, checkBody := alice.fetch(http.MethodPost, "/api/tool-connections/notes/check")
	var check toolCheckResponse
	if status != http.StatusOK || json.Unmarshal([]byte(checkBody), &check) != nil ||
		check.Listed != 2 || check.Usable != 1 || len(check.Tools) != 1 ||
		check.Tools[0].Name != "search" || check.Tools[0].Mode != toolconn.ModeAllow || !check.Tools[0].ReadOnly {
		t.Fatalf("check = %d %s", status, checkBody)
	}
	if status, _ := alice.fetch(http.MethodPost, "/api/tool-connections/tasks/check"); status != http.StatusConflict {
		t.Errorf("checking a server that isn't connected = %d", status)
	}
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Serve = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusForbidden); return true }
	})
	if status, body := alice.fetch(http.MethodPost, "/api/tool-connections/notes/check"); status != http.StatusBadGateway || !strings.Contains(body, toolconn.ErrNoAccess.Error()) {
		t.Errorf("checking a server that refuses = %d %s", status, body)
	}
	h.notes.Set(func(k *toolconntest.Knobs) { k.Serve = nil })
	// The other browser of the same person has none of it.
	if got := h.signIn("alice").state("notes"); got != toolconn.StateDisconnected {
		t.Errorf("another browser's state = %q", got)
	}
	if status, _ := alice.fetch(http.MethodDelete, "/api/tool-connections/notes"); status != http.StatusNoContent {
		t.Fatalf("disconnect = %d", status)
	}
	if alice.state("notes") != toolconn.StateDisconnected || strings.Contains(h.grants(), "sealed") {
		t.Fatal("still connected")
	}
	for _, r := range []struct{ method, path string }{
		{http.MethodPost, "/api/tool-connections/other/check"}, {http.MethodDelete, "/api/tool-connections/other"},
	} {
		if status, _ := alice.fetch(r.method, r.path); status != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", r.method, r.path, status)
		}
	}
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Serve = func(w http.ResponseWriter, _ *http.Request) bool { http.Error(w, "down", 500); return true }
	})
	if at := alice.connect("notes", "alice"); at.Path != "/tokens" || at.Query().Get("result") != "failed" {
		t.Errorf("a server that is down ended at %s", at)
	}
}

// toolRoutes are all of tool connections' routes.
var toolRoutes = []struct{ method, path string }{
	{http.MethodGet, "/api/tool-connections"},
	{http.MethodPost, "/api/tool-connections/inspect"},
	{http.MethodPost, "/api/tool-connections/notes/check"},
	{http.MethodDelete, "/api/tool-connections/notes"},
	{http.MethodPost, "/tool-connections/notes/connect"},
	{http.MethodGet, "/tool-connections/notes/callback?code=c&state=s"},
}

func TestToolRoutesTakeOnlyABrowserSession(t *testing.T) {
	h := newToolHub(t)
	alice := h.signIn("alice")
	alice.mustConnect("notes", "alice")
	secret, _, err := h.s.devices.Mint("laptop", "alice@example.com", "alice")
	if err != nil {
		t.Fatal(err)
	}
	person := func(token string) http.Header {
		return http.Header{
			"Authorization": {"Bearer " + token}, actorHeaderID: {"alice"}, actorHeaderEmail: {"alice@example.com"}, actorHeaderIssuer: {h.idp.Issuer()},
		}
	}
	for name, header := range map[string]http.Header{
		"nobody":            {},
		"admin push token":  {"Authorization": {"Bearer test-push-token"}},
		"device token":      {"Authorization": {"Bearer " + secret}},
		"forwarded agent":   person("test-attestor-token"),
		"actor on admin":    person("test-push-token"),
		"actor on nothing":  person("wrong"),
		"a made-up session": {"Cookie": {"scrim_session=x; scrim_tools=y"}},
	} {
		for _, route := range toolRoutes {
			req := httptest.NewRequest(route.method, route.path, nil)
			req.Header = navigation()
			for k, v := range header {
				req.Header[k] = v
			}
			rec := httptest.NewRecorder()
			h.s.routes().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s: %s %s = %d, want 401 or 403", name, route.method, route.path, rec.Code)
			}
			if rec.Header().Get("Location") != "" {
				t.Errorf("%s: %s redirected to %s", name, route.path, rec.Header().Get("Location"))
			}
		}
	}
	// A credential beside a session decides, and is refused too.
	for _, token := range []string{"test-push-token", secret} {
		resp := alice.do(http.MethodGet, "/api/tool-connections", http.Header{"Authorization": {"Bearer " + token}}, false)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("a token beside a session = %d", resp.StatusCode)
		}
	}
}

func TestToolChangesNeedTheHubsOwnPage(t *testing.T) {
	h := newToolHub(t)
	alice := h.signIn("alice")
	alice.mustConnect("notes", "alice")
	for name, change := range map[string]func(http.Header){
		"cross-site": func(h http.Header) { h.Set("Sec-Fetch-Site", "cross-site") },
		"sibling":    func(h http.Header) { h.Set("Sec-Fetch-Site", "same-site") },
		"other origin": func(h http.Header) {
			h.Del("Sec-Fetch-Site")
			h.Set("Origin", "https://evil.example.com")
		},
		"no word of it": func(h http.Header) { h.Del("Sec-Fetch-Site") },
	} {
		for _, route := range toolRoutes[1:5] {
			header := navigation()
			change(header)
			if resp := alice.do(route.method, route.path, header, false); resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s: %s %s = %d, want 403", name, route.method, route.path, resp.StatusCode)
			}
		}
	}
	// Script, even on the hub's own origin, can neither start nor finish one.
	for _, route := range toolRoutes[4:] {
		if status, _ := alice.fetch(route.method, route.path); status != http.StatusForbidden {
			t.Errorf("fetching %s = %d, want 403", route.path, status)
		}
	}
	if alice.state("notes") != toolconn.StateConnected {
		t.Fatal("one of those disconnected it")
	}
}

// TestToolSignInStaysWithItsBrowser has one browser finish what another began.
func TestToolSignInStaysWithItsBrowser(t *testing.T) {
	h := newToolHub(t)
	alice, bob := h.signIn("alice"), h.signIn("bob")
	h.notes.Set(func(k *toolconntest.Knobs) { k.Person = "alice" })
	to, err := alice.do(http.MethodPost, "/tool-connections/notes/connect", navigation(), false).Location()
	if err != nil {
		t.Fatal(err)
	}
	back, err := toolconntest.SignIn(to.String())
	if err != nil {
		t.Fatal(err)
	}
	// Bob cannot connect Alice's login or consume state belonging to her browser.
	for _, tc := range []struct {
		person *browser
		result string
		state  toolconn.State
	}{
		{bob, "expired", toolconn.StateDisconnected},
		{alice, "connected", toolconn.StateConnected},
		{alice, "expired", toolconn.StateConnected}, // a replay cannot replace the login
	} {
		at := tc.person.navigate(http.MethodGet, back.String()).Request.URL
		if at.Path != "/tokens" || at.Query().Get("result") != tc.result || strings.Contains(at.String(), "code") {
			t.Errorf("expected %s, ended at %s", tc.result, at)
		}
		if got := tc.person.state("notes"); got != tc.state {
			t.Errorf("%s: got %q, want %q", tc.result, got, tc.state)
		}
	}
}

func TestToolConnectionsEndWithTheirSession(t *testing.T) {
	for name, end := range map[string]func(*toolHub, *browser){
		"disconnect": func(_ *toolHub, b *browser) { b.fetch(http.MethodDelete, "/api/tool-connections/notes") },
		"sign-out":   func(_ *toolHub, b *browser) { b.navigate(http.MethodPost, "/auth/logout") },
		"ended from another browser": func(h *toolHub, b *browser) {
			other := h.signIn("alice")
			_, body := other.fetch(http.MethodGet, "/api/sessions")
			var sessions []sessionResponse
			if err := json.Unmarshal([]byte(body), &sessions); err != nil {
				h.t.Fatal(err)
			}
			for _, s := range sessions {
				if !s.Current {
					if status, _ := other.fetch(http.MethodDelete, "/api/sessions/"+s.ID); status != http.StatusNoContent {
						h.t.Fatalf("ending the session = %d", status)
					}
				}
			}
		},
		"signed in again": func(h *toolHub, b *browser) {
			if resp := b.navigate(http.MethodGet, "/auth/login"); resp.StatusCode != http.StatusOK {
				h.t.Fatalf("signing in again = %d", resp.StatusCode)
			}
		},
		"account disabled": func(h *toolHub, _ *browser) {
			if status := h.admin(http.MethodPatch, "/api/accounts/alice", `{"disabled":true}`); status != http.StatusOK {
				h.t.Fatalf("disabling = %d", status)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newToolHub(t)
			alice := h.signIn("alice")
			alice.mustConnect("notes", "alice")
			inside, stopped := make(chan struct{}, 1), make(chan struct{})
			h.notes.Set(func(k *toolconntest.Knobs) {
				k.Tool = func(ctx context.Context) {
					inside <- struct{}{}
					<-ctx.Done()
					close(stopped)
				}
			})
			result := make(chan int, 1)
			go func() {
				status, _ := alice.fetch(http.MethodPost, "/api/tool-connections/notes/check")
				result <- status
			}()
			<-inside
			end(h, alice)
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("the call goes on at the server")
			}
			if status := <-result; status != http.StatusConflict {
				t.Errorf("the call under way ended with %d", status)
			}
			h.notes.Set(func(k *toolconntest.Knobs) { k.Tool = nil })
			calls := len(h.notes.Requests("/mcp"))
			if status, _ := alice.fetch(http.MethodPost, "/api/tool-connections/notes/check"); status == http.StatusOK {
				t.Error("the next call worked")
			}
			if len(h.notes.Requests("/mcp")) != calls {
				t.Error("the next call reached the server")
			}
			if strings.Contains(h.grants(), "sealed") {
				t.Fatal("the login is still on disk")
			}
		})
	}
}

// TestToolSessionEndThatCannotBeSaved: the session is over in memory, so the
// calls under it have to stop now. Asking again would find no session.
func TestToolSessionEndThatCannotBeSaved(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes everywhere")
	}
	h := newToolHub(t)
	alice, bob := h.signIn("alice"), h.signIn("bob")
	alice.mustConnect("notes", "alice")
	recs, err := h.s.sessions.List("alice")
	if err != nil || len(recs) != 1 {
		t.Fatalf("sessions = %v, %v", recs, err)
	}
	other := h.signIn("alice")
	inside, stopped := make(chan struct{}, 1), make(chan struct{})
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Tool = func(ctx context.Context) {
			inside <- struct{}{}
			<-ctx.Done()
			close(stopped)
		}
	})
	result := make(chan int, 1)
	go func() {
		status, _ := alice.fetch(http.MethodPost, "/api/tool-connections/notes/check")
		result <- status
	}()
	<-inside
	if err := os.Chmod(h.s.metaDir, 0o500); err != nil { //nolint:gosec // a directory needs its x bit
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.s.metaDir, 0o700) }) //nolint:gosec // as above

	if status, _ := bob.fetch(http.MethodDelete, "/api/sessions/"+recs[0].ID); status != http.StatusNotFound {
		t.Errorf("somebody else ending it = %d, want 404", status)
	}
	select {
	case <-stopped:
		t.Fatal("somebody else stopped the call")
	case <-time.After(50 * time.Millisecond):
	}
	if status, _ := other.fetch(http.MethodDelete, "/api/sessions/"+recs[0].ID); status != http.StatusServiceUnavailable {
		t.Errorf("ending it = %d, want 503", status)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the call goes on")
	}
	if status := <-result; status != http.StatusConflict {
		t.Errorf("the call ended with %d", status)
	}
}

// TestSigningInAgainEndsToolConnections: the new sign-in replaces the browser's
// key, so the old session's logins are revoked while it still has the old one.
func TestSigningInAgainEndsToolConnections(t *testing.T) {
	h := newToolHub(t)
	alice, other := h.signIn("alice"), h.signIn("alice")
	alice.mustConnect("notes", "alice")
	other.mustConnect("tasks", "alice")
	before, err := h.s.sessions.List("alice")
	if err != nil {
		t.Fatal(err)
	}
	key := alice.cookie("scrim_tools")
	h.restart() // so that only the old key can revoke
	if resp := alice.navigate(http.MethodGet, "/auth/login"); resp.StatusCode != http.StatusOK {
		t.Fatalf("signing in again = %d", resp.StatusCode)
	}
	if got := alice.cookie("scrim_tools"); got == key || got == "" {
		t.Error("the new session has the old key, or none")
	}
	waitFor(t, func() bool { return len(h.notes.Requests("/revoke")) == 2 }) // both tokens
	if got := strings.Count(h.grants(), "sealed"); got != 1 {
		t.Errorf("%d logins on disk, want the other browser's", got)
	}
	if other.state("tasks") != toolconn.StateConnected || len(h.tasks.Requests("/revoke")) != 0 {
		t.Error("the other browser's connection ended")
	}
	// The new session took the old one's place.
	if after, err := h.s.sessions.List("alice"); err != nil || len(after) != len(before) {
		t.Errorf("%d sessions, then %d, %v", len(before), len(after), err)
	}
	alice.mustConnect("notes", "alice")
}

// TestAnotherSiteCannotSignInAgain: signing in again ends connections, and the
// provider here never asks, so a page elsewhere mustn't be able to start it.
func TestAnotherSiteCannotSignInAgain(t *testing.T) {
	h := newToolHub(t)
	alice := h.signIn("alice")
	alice.mustConnect("notes", "alice")
	from := func(site string) *http.Response {
		header := navigation()
		header.Set("Sec-Fetch-Site", site)
		return alice.do(http.MethodGet, "/auth/login?return_to=/tokens", header, true)
	}
	for _, site := range []string{"cross-site", "same-site"} {
		if at := from(site).Request.URL.Path; at != "/" {
			t.Errorf("%s: ended at %s", site, at)
		}
		if alice.state("notes") != toolconn.StateConnected {
			t.Fatalf("%s: the connection ended", site)
		}
	}
	// Somebody whose account or session is gone still gets in by a link elsewhere.
	accounts := h.s.accounts
	h.s.accounts = account.New(t.TempDir())
	if resp := from("cross-site"); resp.StatusCode != http.StatusOK || resp.Request.URL.Path != "/tokens" {
		t.Errorf("without an account: %d at %s", resp.StatusCode, resp.Request.URL)
	}
	h.s.accounts = accounts
	live, err := h.s.sessions.List("alice")
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range live {
		if _, err := h.s.sessions.Revoke(rec.ID, "alice"); err != nil {
			t.Fatal(err)
		}
	}
	if resp := from("cross-site"); resp.StatusCode != http.StatusOK || resp.Request.URL.Path != "/tokens" {
		t.Errorf("without a session: %d at %s", resp.StatusCode, resp.Request.URL)
	}
}

// TestRunLooksAfterToolConnections: a running hub removes what a session left
// behind when it ran out, with nobody asking for anything, and keeps what a
// library logs away from its log.
func TestRunLooksAfterToolConnections(t *testing.T) {
	var logs syncBuffer
	logging.SetOutput(&logs)
	t.Cleanup(func() { logging.SetOutput(nil) })
	h := newToolHub(t)
	alice := h.signIn("alice")
	alice.mustConnect("notes", "alice")
	recs, err := h.s.sessions.List("alice")
	if err != nil || len(recs) != 1 {
		t.Fatalf("sessions = %v, %v", recs, err)
	}
	h.s.hubCfg.toolSweepEvery = 5 * time.Millisecond
	h.restart()
	ctx, stop := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- h.s.Run(ctx) }()
	t.Cleanup(stop)
	waitForState(t, h.s.cfg.StateFilePath())
	if !strings.Contains(h.grants(), "sealed") {
		t.Fatal("removed before the session ran out, so this shows nothing")
	}
	stale(t, h.s, oidc.Session{ID: recs[0].ID, Subject: "alice"}, -time.Minute)
	waitFor(t, func() bool { return !strings.Contains(h.grants(), "sealed") })

	log.Printf("a library got %q from a server", toolconntest.Canary)
	waitFor(t, func() bool { return strings.Contains(logs.String(), "a library got") })
	stop()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), toolconntest.Canary) {
		t.Errorf("the log has what the server sent:\n%s", logs.String())
	}
}

// TestToolSessionLive: tool connections' own look at the stores, which is what
// ends one whose session ran out with nobody asking for it.
func TestToolSessionLive(t *testing.T) {
	h := newToolHub(t)
	h.signIn("alice")
	recs, err := h.s.sessions.List("alice")
	if err != nil || len(recs) != 1 {
		t.Fatalf("sessions = %v, %v", recs, err)
	}
	id := recs[0].ID
	check := func(when, id, subject string, want bool) {
		t.Helper()
		if until, live, err := h.s.toolSessionLive(id, subject); live != want || err != nil || live && !until.Equal(recs[0].ExpiresAt) {
			t.Errorf("%s: live until %v = %v, %v, want %v", when, until, live, err, want)
		}
	}
	check("signed in", id, "alice", true)
	check("somebody else", id, "bob", false)
	if status := h.admin(http.MethodPatch, "/api/accounts/alice", `{"disabled":true}`); status != http.StatusOK {
		t.Fatalf("disabling = %d", status)
	}
	check("disabled", id, "alice", false)
	if status := h.admin(http.MethodPatch, "/api/accounts/alice", `{"disabled":false}`); status != http.StatusOK {
		t.Fatalf("enabling = %d", status)
	}
	check("enabled again", id, "alice", true)
	stale(t, h.s, oidc.Session{ID: id, Subject: "alice"}, -time.Minute)
	check("expired", id, "alice", false)
}

func TestToolKeyCookie(t *testing.T) {
	h := newToolHub(t)
	alice := h.signIn("alice")
	key := alice.cookie("scrim_tools")
	alice.mustConnect("notes", "alice")
	if alice.cookie("scrim_tools") != key {
		t.Fatal("connecting changed the key")
	}
	if strings.Contains(h.grants(), key) {
		t.Fatal("the hub kept the key")
	}

	// It slides with the session, unchanged.
	recs, err := h.s.sessions.List("alice")
	if err != nil || len(recs) != 1 {
		t.Fatalf("sessions = %v, %v", recs, err)
	}
	stale(t, h.s, oidc.Session{ID: recs[0].ID, Subject: "alice"}, time.Hour)
	c := setCookieNamed(alice.do(http.MethodGet, "/api/canvases", http.Header{}, false), "scrim_tools")
	if c == nil || c.Value != key || c.MaxAge < 2*3600 || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("renewed cookie = %v", c)
	}
	until := time.Now().Add(48 * time.Hour)
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: "scrim_tools", Value: key})
	h.s.keepToolKey(rec, r, "another session", until)
	if got := rec.Result().Cookies(); len(got) != 0 {
		t.Errorf("another session's key was renewed: %v", got)
	}

	h.s.hubCfg.secureCookies = true
	rec = httptest.NewRecorder()
	h.s.setToolKey(rec, "v", until)
	if c := rec.Result().Cookies()[0]; c.Name != "__Host-scrim_tools" || !c.Secure || c.Path != "/" || c.Domain != "" {
		t.Errorf("over HTTPS the cookie is %v", c)
	}
	h.s.hubCfg.secureCookies = false

	// After a restart nothing is open, so revoking takes the browser's key.
	h.restart()
	alice.navigate(http.MethodPost, "/auth/logout")
	if got := alice.cookie("scrim_tools"); got != "" {
		t.Error("signing out left the key in the browser")
	}
	// Revoking doesn't hold up the sign-out, so give it a moment.
	waitFor(t, func() bool { return len(h.notes.Requests("/revoke")) > 0 })
}

// TestToolLogoutFromAnotherSite: another site must not get logins revoked. If
// it does get the session ended, what the session had goes with it.
func TestToolLogoutFromAnotherSite(t *testing.T) {
	h := newToolHub(t)
	alice := h.signIn("alice")
	alice.mustConnect("notes", "alice")
	h.restart() // so that only alice's key could revoke
	header := navigation()
	header.Set("Sec-Fetch-Site", "cross-site")
	alice.do(http.MethodPost, "/auth/logout", header, false)
	recs, err := h.s.sessions.List("alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) == 0 && strings.Contains(h.grants(), "sealed") {
		t.Error("the session ended and its login is still on disk")
	}
	time.Sleep(200 * time.Millisecond) // revoking would be in the background
	if n := len(h.notes.Requests("/revoke")); n != 0 {
		t.Errorf("%d logins were revoked", n)
	}
}

// TestCorruptToolStoreFailsClosed: the file is left alone, tool connections
// answer 503, and the hub is not ready.
func TestCorruptToolStoreFailsClosed(t *testing.T) {
	h := newToolHub(t)
	alice := h.signIn("alice")
	if err := os.WriteFile(filepath.Join(h.s.metaDir, toolconn.FileName), []byte("{ corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.restart()
	if status, _ := alice.fetch(http.MethodGet, "/api/tool-connections"); status != http.StatusServiceUnavailable {
		t.Errorf("listing = %d, want 503", status)
	}
	if status, _ := alice.fetch(http.MethodDelete, "/api/tool-connections/notes"); status != http.StatusServiceUnavailable {
		t.Errorf("disconnecting = %d, want 503", status)
	}
	if status, _ := alice.fetch(http.MethodGet, "/readyz"); status != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d, want 503", status)
	}
	if h.grants() != "{ corrupt" {
		t.Error("the file was changed")
	}
}

func TestSessionFromBeforeToolsHasToSignInAgain(t *testing.T) {
	h := newToolHub(t)
	alice := h.signIn("alice")
	u, _ := url.Parse(h.url)
	alice.client.Jar.SetCookies(u, []*http.Cookie{{Name: "scrim_tools", MaxAge: -1, Path: "/"}})
	if _, body := alice.fetch(http.MethodGet, "/api/tool-connections"); !strings.Contains(body, `"needs_sign_in":true`) {
		t.Errorf("list = %s", body)
	}
	if at := alice.connect("notes", "alice"); at.Query().Get("result") != "sign-in" {
		t.Errorf("connecting ended at %s", at)
	}
}

func TestToolSecretsNeverShow(t *testing.T) {
	var logs syncBuffer
	logging.SetOutput(&logs)
	t.Cleanup(func() { logging.SetOutput(nil) })
	std := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(std) })
	h := newToolHub(t)
	alice := h.signIn("alice")
	key := alice.cookie("scrim_tools")
	alice.mustConnect("notes", "alice")
	alice.fetch(http.MethodPost, "/api/tool-connections/notes/check")
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, `{"error":"`+toolconntest.Canary+`"}`+r.Header.Get("Authorization"), http.StatusBadRequest)
			return true
		}
	})
	alice.fetch(http.MethodPost, "/api/tool-connections/notes/check")
	alice.connect("notes", "alice")
	alice.navigate(http.MethodGet, "/tool-connections/notes/callback?state="+toolconntest.Canary+"&code="+toolconntest.Canary+"&error="+toolconntest.Canary)
	alice.navigate(http.MethodPost, "/auth/logout")
	waitFor(t, func() bool { return strings.Contains(logs.String(), "revoking a login failed") })
	h.mu.Lock()
	defer h.mu.Unlock()
	if !strings.Contains(logs.String(), "tool server notes: ") {
		t.Fatalf("nothing was logged, so this shows nothing:\n%s", logs.String())
	}
	answers := strings.ReplaceAll(h.bodies.String(), "scrim_tools="+key, "") // the browser's own cookie
	for name, text := range map[string]string{"the log": logs.String(), "an answer": answers, "the file": h.grants()} {
		for _, secret := range []string{toolconntest.Canary, key, toolconntest.ClientSecret, strings.Repeat("t", 40)} {
			if strings.Contains(text, secret) {
				t.Errorf("%s shows a secret", name)
			}
		}
	}
	if strings.Contains(logs.String(), "alice") {
		t.Error("the log names a person")
	}
}

func TestToolConfigIsRefused(t *testing.T) {
	site := toolconntest.Start("search")
	t.Cleanup(site.Close)
	idp := oidctest.New(t)
	hub := func(change func(*HubOptions)) error {
		o := HubOptions{
			PushToken: strings.Repeat("p", 40), AttestorToken: strings.Repeat("a", 40), ReadToken: strings.Repeat("r", 40), Tools: toolConfig(t, map[string]*toolconntest.Site{"notes": site}, "search"),
			OIDC: &oidc.Config{IssuerURL: idp.Issuer(), ClientID: idp.ClientID(), ClientSecret: idp.ClientSecret(), RedirectURL: "https://hub.test/auth/callback", SessionSecret: oidcTestSecret},
		}
		change(&o)
		_, err := NewHub(config.Config{Dir: t.TempDir(), NoAuth: true}, o)
		return err
	}
	if err := hub(func(*HubOptions) {}); err != nil {
		t.Fatalf("a good config: %v", err)
	}
	for name, change := range map[string]func(*HubOptions){
		"open hub":           func(o *HubOptions) { o.OIDC = nil },
		"the session secret": func(o *HubOptions) { o.Tools.Secret = o.OIDC.SessionSecret },
		"the push token":     func(o *HubOptions) { o.Tools.Secret = []byte(o.PushToken) },
		"the attestor token": func(o *HubOptions) { o.Tools.Secret = []byte(o.AttestorToken) },
		"the read token":     func(o *HubOptions) { o.Tools.Secret = []byte(o.ReadToken) },
	} {
		if err := hub(change); err == nil || !strings.Contains(err.Error(), "tool se") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestNoToolsNoRoutes: without the config a hub is as it was.
func TestNoToolsNoRoutes(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	session := idp.Login(t, auth, "")
	// The hub answers as it does for an address nobody ever thought of. A person's
	// session gets no further than the gate with a change, and the admin token does.
	ask := func(method, path string, header http.Header) string {
		req := httptest.NewRequest(method, path, nil)
		req.Header = navigation()
		for k, v := range header {
			req.Header[k] = v
		}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		return fmt.Sprintf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	for who, header := range map[string]http.Header{
		"nobody":   {},
		"a person": {"Cookie": {session.Name + "=" + session.Value}},
		"admin":    {"Authorization": {"Bearer test-push-token"}},
	} {
		for _, route := range toolRoutes {
			got := ask(route.method, route.path, header)
			want := ask(route.method, strings.Replace(route.path, "tool-connections", "made-up-address", 1), header)
			if got = strings.ReplaceAll(got, "tool-connections", "made-up-address"); got != want {
				t.Errorf("%s: %s %s = %s, want %s", who, route.method, route.path, got, want)
			}
			if who == "admin" && !strings.HasPrefix(got, "404 ") && !strings.HasPrefix(got, "405 ") {
				t.Errorf("%s %s = %s: is there a route?", route.method, route.path, got)
			}
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/tokens", nil)
	req.AddCookie(session)
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "tool-connections") {
		t.Errorf("the page = %d, with tool connections: %v", rec.Code, strings.Contains(rec.Body.String(), "tool-connections"))
	}
}
