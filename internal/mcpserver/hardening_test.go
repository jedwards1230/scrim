package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
)

// countKeyFetches puts a counter in front of the AS, which can also be told to
// fail its key requests.
func countKeyFetches(as *fakeAS) (fetches *atomic.Int32, down *atomic.Bool) {
	fetches, down = new(atomic.Int32), new(atomic.Bool)
	next := as.server.Config.Handler
	as.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/jwks" {
			fetches.Add(1)
			if down.Load() {
				http.Error(w, "down", http.StatusBadGateway)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
	return fetches, down
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// testKeySet replaces v's key set with one on a clock the test moves.
func testKeySet(t *testing.T, as *fakeAS) (verify func(string) error, now *time.Time) {
	t.Helper()
	start := time.Now()
	now = &start
	k := newKeySet(as.server.URL+"/jwks", &http.Client{Timeout: 5 * time.Second})
	k.now = func() time.Time { return *now }
	return func(raw string) error {
		_, err := k.VerifySignature(context.Background(), raw)
		return err
	}, now
}

func TestWithdrawnKeyStopsWorking(t *testing.T) {
	as := newFakeAS(t)
	_, down := countKeyFetches(as)
	verify, now := testKeySet(t, as)
	old := as.mint(t, mintOpts{aud: testAudience})
	if err := verify(old); err != nil {
		t.Fatal(err)
	}
	as.key, as.kid = newKey(t), "test-key-2"
	if err := verify(old); err != nil {
		t.Fatalf("refused before the keys are due again: %v", err)
	}

	// While the authorization server is down, the keys here still count.
	*now = now.Add(keyMaxAge)
	down.Store(true)
	if err := verify(old); err != nil {
		t.Fatalf("refused while the keys can't be fetched: %v", err)
	}
	down.Store(false)
	*now = now.Add(keyFetchEvery)
	if err := verify(old); err == nil {
		t.Error("a token signed with a withdrawn key was accepted")
	}
	if err := verify(as.mint(t, mintOpts{aud: testAudience})); err != nil {
		t.Errorf("the new key: %v", err)
	}
}

// TestBadKeyAnswersKeepTheOldKeys: only an answer with usable keys may replace
// the ones here, and an unanswered request must not hold up every token.
func TestBadKeyAnswersKeepTheOldKeys(t *testing.T) {
	as := newFakeAS(t)
	var answer atomic.Pointer[http.HandlerFunc]
	next := as.server.Config.Handler
	var asked atomic.Int32
	as.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := answer.Load(); h != nil && r.URL.Path == "/jwks" {
			asked.Add(1)
			(*h)(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
	verify, now := testKeySet(t, as)
	good := as.mint(t, mintOpts{aud: testAudience})
	if err := verify(good); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(keyMaxAge)
	for _, body := range []string{"<html>", `{}`, `{"keys":[]}`, `{"keys":[{"kty":"RSA"}]}`} {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
		answer.Store(&h)
		before := asked.Load()
		for range 2 {
			if err := verify(good); err != nil {
				t.Errorf("after the answer %s: %v", body, err)
			}
		}
		if got := asked.Load() - before; got != 1 {
			t.Errorf("answer %s: asked %d times for two tokens, want once", body, got)
		}
		*now = now.Add(keyFetchEvery)
	}

	hang := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	answer.Store(&hang)
	if err := verify(good); err != nil {
		t.Errorf("while the server hangs: %v", err)
	}
	start := time.Now()
	for range 5 {
		if err := verify(good); err != nil {
			t.Errorf("while the server hangs: %v", err)
		}
	}
	if took := time.Since(start); took >= keyRefreshWait {
		t.Errorf("five more tokens took %s, want no further wait", took)
	}
}

func TestUnknownKeyIDsAreRateLimited(t *testing.T) {
	as := newFakeAS(t)
	fetches, _ := countKeyFetches(as)
	verify, now := testKeySet(t, as)
	good := as.mint(t, mintOpts{aud: testAudience})
	for range 20 {
		if err := verify(as.mint(t, mintOpts{aud: testAudience, kid: rand.Text()})); err == nil {
			t.Fatal("an unknown key id was accepted")
		}
	}
	if got := fetches.Load(); got != keyFetchBurst {
		t.Errorf("%d fetches for 20 unknown key ids, want %d", got, keyFetchBurst)
	}
	if err := verify(good); err != nil {
		t.Errorf("a good token was refused meanwhile: %v", err)
	}
	as.key, as.kid = newKey(t), "test-key-2"
	*now = now.Add(keyFetchEvery)
	if err := verify(as.mint(t, mintOpts{aud: testAudience})); err != nil {
		t.Errorf("a rotated key is not picked up after %s: %v", keyFetchEvery, err)
	}
}

// TestHopelessTokensFetchNoKeys: a token that can't pass must not make the
// server ask for keys, whatever key id it names.
func TestHopelessTokensFetchNoKeys(t *testing.T) {
	as := newFakeAS(t)
	fetches, _ := countKeyFetches(as)
	v := newTestValidator(t, as, "")
	for name, o := range map[string]mintOpts{
		"issuer":   {aud: testAudience, iss: "https://other.example"},
		"audience": {aud: "somebody-else"},
		"expired":  {aud: testAudience, exp: time.Now().Add(-time.Minute)},
		"ID":       {aud: testAudience, extra: map[string]any{"typ": "ID"}},
		"refresh":  {aud: testAudience, extra: map[string]any{"typ": "Refresh"}},
		"offline":  {aud: testAudience, extra: map[string]any{"typ": "Offline"}},
		"logout":   {aud: testAudience, extra: map[string]any{"typ": "Logout"}},
	} {
		if _, err := v.verify(context.Background(), as.mint(t, o)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, raw := range []string{"", "a.b", "a.%%%.c", "a.e30.c"} {
		if _, err := v.verify(context.Background(), raw); err == nil {
			t.Errorf("%q: accepted", raw)
		}
	}
	if got := fetches.Load(); got != 0 {
		t.Errorf("%d key fetches, want none", got)
	}
	for _, extra := range []map[string]any{nil, {"typ": "Bearer"}, {"aud": []string{"x", testAudience}}} {
		if _, err := v.verify(context.Background(), as.mint(t, mintOpts{aud: testAudience, extra: extra})); err != nil {
			t.Errorf("access token with %v: %v", extra, err)
		}
	}
}

func TestForwardableGroups(t *testing.T) {
	groups, dropped := forwardableGroups([]string{"team", "a,admins", "bad\r\nX-Evil: 1", " admins", "admins ", "Größe", "two words"})
	if want := []string{"team", "Größe", "two words"}; !slices.Equal(groups, want) || dropped != 4 {
		t.Errorf("forwardableGroups = %q, %d, want %q, 4", groups, dropped, want)
	}
	var log strings.Builder
	v := &oauthValidator{logTo: &log}
	v.noteDroppedGroups(2)
	v.noteDroppedGroups(2)
	if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "2 group(s)") {
		t.Errorf("log = %q, want one line", got)
	}
}

func TestUnauthenticatedEndpointChecksWhereRequestsComeFrom(t *testing.T) {
	h := newHTTPHandlerWith(config.Config{Dir: t.TempDir()}, "test", nil, nil, withBindHost([]string{"mcp.example"}, "bind.example:7799"), defaultAdmissionLimits, nil)
	status := func(host string, header map[string]string) int {
		req := httptest.NewRequest(http.MethodPost, mcpPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, host := range []string{"192.168.1.20:7799", "localhost:7799", "mcp.example", "bind.example:7799"} {
		if got := status(host, nil); got != http.StatusOK {
			t.Errorf("Host %s = %d, want 200", host, got)
		}
	}
	if got := status("rebound.example:7799", nil); got != http.StatusForbidden {
		t.Errorf("another site's name = %d, want 403", got)
	}
	for _, header := range []map[string]string{{"Origin": "https://evil.example"}, {"Sec-Fetch-Site": "cross-site"}} {
		if got := status("192.168.1.20:7799", header); got != http.StatusForbidden {
			t.Errorf("%v = %d, want 403", header, got)
		}
	}
	if got := status("192.168.1.20:7799", map[string]string{"Origin": "http://192.168.1.20:7799"}); got != http.StatusOK {
		t.Errorf("same origin = %d, want 200", got)
	}
	req := httptest.NewRequest(http.MethodGet, healthPath, nil)
	req.Host = "whatever.example"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("health probe = %d, want 200", rec.Code)
	}
}

func TestSharedHubServerHasNoPush(t *testing.T) {
	hub := &HubTarget{BaseURL: "http://127.0.0.1:1", Token: "t"}
	for name, tc := range map[string]struct {
		hub  *HubTarget
		want bool
	}{"for a hub": {hub, false}, "local": {nil, true}} {
		ts := httptest.NewServer(newHTTPHandler(config.Config{Dir: t.TempDir()}, "test", tc.hub, nil))
		defer ts.Close()
		if got := slices.Contains(toolNames(t, connectHTTP(t, ts.URL+mcpPath)), "push"); got != tc.want {
			t.Errorf("HTTP server %s has push = %v, want %v", name, got, tc.want)
		}
	}
	if !slices.Contains(toolNames(t, connectInMemory(t, NewServer(config.Config{Dir: t.TempDir()}, "test", hub))), "push") {
		t.Error("stdio server for a hub lost push")
	}
}

// TestLocalFileToolsStayInTheCanvas: a symlink inside a canvas must not lead a
// tool to a file elsewhere.
func TestLocalFileToolsStayInTheCanvas(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir()}
	b := newLocalBackend(cfg)
	ctx := context.Background()
	if _, err := canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), "c", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	root, outside := canvas.Dir(cfg.CanvasesDir(), "c"), t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "real.txt"), []byte("real"), 0o600); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{"file.txt": secret, "dir": outside, "inside.txt": "real.txt"} {
		if err := os.Symlink(to, filepath.Join(root, link)); err != nil {
			t.Skip("no symlinks here:", err)
		}
	}
	for _, path := range []string{"file.txt", "dir/secret.txt"} {
		if data, err := b.ReadFile(ctx, "c", path); err == nil {
			t.Errorf("read_file %s returned %q", path, data)
		}
		if _, err := b.EditFile(ctx, "c", path, "secret", "changed", false); err == nil {
			t.Errorf("edit_file %s went through", path)
		}
	}
	for _, path := range []string{"dir/new.txt", "dir/sub/new.txt"} {
		if err := b.WriteFile(ctx, "c", path, []byte("x")); err == nil {
			t.Errorf("write_file %s went through", path)
		}
	}
	// Writing over the link replaces the link, not what it points to.
	if err := b.WriteFile(ctx, "c", "file.txt", []byte("mine")); err != nil {
		t.Error(err)
	}
	if data, err := os.ReadFile(secret); err != nil || string(data) != "secret" {
		t.Errorf("the file outside is now %q, %v", data, err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 1 {
		t.Errorf("files appeared outside the canvas: %v, %v", entries, err)
	}
	if data, err := b.ReadFile(ctx, "c", "inside.txt"); err != nil || string(data) != "real" {
		t.Errorf("a link inside the canvas = %q, %v", data, err)
	}
}

// connectHTTP opens an MCP session over HTTP without a token.
func connectHTTP(t *testing.T, url string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: url, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func toolNames(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// TestRedirectedKeysCountAsOneFetch: with one fetch left, a key set that moved
// must still arrive.
func TestRedirectedKeysCountAsOneFetch(t *testing.T) {
	as := newFakeAS(t)
	moved := httptest.NewServer(http.RedirectHandler(as.server.URL+"/jwks", http.StatusFound))
	t.Cleanup(moved.Close)
	k := newKeySet(moved.URL, &http.Client{Timeout: 5 * time.Second})
	k.tokens = 1
	if _, err := k.VerifySignature(t.Context(), as.mint(t, mintOpts{aud: testAudience})); err != nil {
		t.Errorf("keys behind a redirect: %v", err)
	}
}

// TestLateKeysAgeToo: keys that arrive after the wait for them was given up are
// as old as any others when they are next used.
func TestLateKeysAgeToo(t *testing.T) {
	as := newFakeAS(t)
	now := time.Now()
	k := newKeySet(as.server.URL+"/jwks", &http.Client{Timeout: 5 * time.Second})
	k.now = func() time.Time { return now }
	old := as.mint(t, mintOpts{aud: testAudience})
	if _, err := k.VerifySignature(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	k.next = k.generation()
	if _, err := k.next.set.VerifySignature(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	as.key, as.kid = newKey(t), "test-key-2"
	now = now.Add(keyMaxAge)
	if _, err := k.VerifySignature(t.Context(), old); err == nil {
		t.Error("a withdrawn key was accepted from an hour-old set")
	}
}
