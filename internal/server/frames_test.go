package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/agentconn"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/usertoken"
)

// frameURL mints a frame token for canvas id with no bound credential (the
// local daemon / non-OIDC hub case) and returns the framed path for its root.
func frameURL(t *testing.T, s *Server, id string) string {
	t.Helper()
	tok, err := s.mintFrameToken(id, identity.Claims{}, "", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return "/c/" + id + "/" + framePathSegment + "/" + tok + "/"
}

// fakeClock is a settable time source for the frame store.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newClockedFrameStore() (*frameStore, *fakeClock) {
	clk := &fakeClock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	fs := newFrameStore()
	fs.now = clk.now
	return fs, clk
}

func TestFrameStoreLookup(t *testing.T) {
	fs, clk := newClockedFrameStore()
	tok, err := fs.mint(frameGrant{canvasID: "a", sessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tok) != frameTokenLen {
		t.Fatalf("token length = %d, want %d", len(tok), frameTokenLen)
	}

	tests := []struct {
		name     string
		tok, id  string
		advance  time.Duration
		wantLive bool
	}{
		{name: "fresh token, its canvas", tok: tok, id: "a", wantLive: true},
		{name: "another canvas never matches", tok: tok, id: "b"},
		{name: "unknown token", tok: strings.Repeat("A", frameTokenLen), id: "a"},
		{name: "wrong length", tok: tok[:10], id: "a"},
		{name: "use slides the idle window", tok: tok, id: "a", advance: frameIdleTTL - time.Minute, wantLive: true},
		{name: "and again", tok: tok, id: "a", advance: frameIdleTTL - time.Minute, wantLive: true},
		{name: "idle past the window", tok: tok, id: "a", advance: frameIdleTTL + time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk.t = clk.t.Add(tt.advance)
			g, ok := fs.lookup(tt.tok, tt.id)
			if ok != tt.wantLive {
				t.Fatalf("lookup live = %v, want %v", ok, tt.wantLive)
			}
			if ok && g.sessionID != "s1" {
				t.Errorf("grant sessionID = %q, want s1", g.sessionID)
			}
		})
	}
}

func TestFrameStoreLifetimeCap(t *testing.T) {
	fs, clk := newClockedFrameStore()
	tok, err := fs.mint(frameGrant{canvasID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	// Used often enough never to go idle, it still dies at the lifetime cap.
	for elapsed := time.Duration(0); elapsed < frameMaxLifetime; elapsed += time.Hour {
		if _, ok := fs.lookup(tok, "a"); !ok {
			t.Fatalf("token died after %v of steady use, before the %v cap", elapsed, frameMaxLifetime)
		}
		clk.t = clk.t.Add(time.Hour)
	}
	clk.t = clk.t.Add(time.Hour)
	if _, ok := fs.lookup(tok, "a"); ok {
		t.Error("token outlived frameMaxLifetime")
	}
}

func TestFrameStoreReusesTokenPerViewer(t *testing.T) {
	fs, clk := newClockedFrameStore()
	alice := frameGrant{canvasID: "a", sessionID: "s1", claims: identity.Claims{Email: "alice@example.com"}}
	t1, _ := fs.mint(alice)
	t2, _ := fs.mint(alice)
	if t1 != t2 {
		t.Error("a second shell load by the same session minted a new token; it should reuse the live one")
	}
	other := alice
	other.sessionID = "s2"
	if t3, _ := fs.mint(other); t3 == t1 {
		t.Error("a different session got the same token")
	}
	otherCanvas := alice
	otherCanvas.canvasID = "b"
	if t4, _ := fs.mint(otherCanvas); t4 == t1 {
		t.Error("a different canvas got the same token")
	}
	// Once the reused token has expired, minting issues a fresh one.
	clk.t = clk.t.Add(frameIdleTTL + time.Minute)
	if t5, _ := fs.mint(alice); t5 == t1 {
		t.Error("minting reused an expired token")
	}
	if _, ok := fs.lookup(t1, "a"); ok {
		t.Error("the expired token still resolves")
	}
}

func TestFrameStoreEvictsLeastRecentlyUsedAtCap(t *testing.T) {
	fs, clk := newClockedFrameStore()
	first, _ := fs.mint(frameGrant{canvasID: "a", sessionID: "first"})
	second, _ := fs.mint(frameGrant{canvasID: "a", sessionID: "second"})
	clk.t = clk.t.Add(time.Second)
	if _, ok := fs.lookup(first, "a"); !ok { // touch first: second is now the LRU
		t.Fatal("first token not live")
	}
	for i := 2; i < frameStoreCap; i++ {
		if _, err := fs.mint(frameGrant{canvasID: "a", sessionID: "filler-" + string(rune('a'+i%26)) + strings.Repeat("x", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(fs.grants); got != frameStoreCap {
		t.Fatalf("store holds %d grants, want %d", got, frameStoreCap)
	}
	if _, err := fs.mint(frameGrant{canvasID: "a", sessionID: "one-too-many"}); err != nil {
		t.Fatal(err)
	}
	if got := len(fs.grants); got != frameStoreCap {
		t.Errorf("store holds %d grants after a mint at the cap, want %d", got, frameStoreCap)
	}
	if _, ok := fs.lookup(second, "a"); ok {
		t.Error("the least-recently-used token survived eviction")
	}
	if _, ok := fs.lookup(first, "a"); !ok {
		t.Error("a recently-used token was evicted instead of the LRU one")
	}
}

func TestFramePathParts(t *testing.T) {
	tok := strings.Repeat("A", frameTokenLen)
	tests := []struct {
		path        string
		wantID      string
		wantTok     string
		wantIsFrame bool
	}{
		{path: "/c/demo/__raw/" + tok + "/", wantID: "demo", wantTok: tok, wantIsFrame: true},
		{path: "/c/demo/__raw/" + tok + "/a/b.png", wantID: "demo", wantTok: tok, wantIsFrame: true},
		// Any token-position segment makes it a frame path, malformed or not:
		// the gates refuse it rather than falling back to cookie auth.
		{path: "/c/demo/__raw/assets/app.js", wantID: "demo", wantTok: "assets", wantIsFrame: true},
		{path: "/c/demo/__raw/"},
		{path: "/c/demo/__raw/index.html"},
		{path: "/c/demo/__raw"},
		{path: "/c/demo/index.html"},
		{path: "/c/demo/"},
		{path: "/c/../__raw/" + tok + "/"},
		{path: "/api/canvases/demo/__raw/" + tok + "/"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			id, gotTok, isFrame := framePathParts(tt.path)
			if isFrame != tt.wantIsFrame || id != tt.wantID || gotTok != tt.wantTok {
				t.Errorf("framePathParts(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tt.path, id, gotTok, isFrame, tt.wantID, tt.wantTok, tt.wantIsFrame)
			}
		})
	}
}

// TestLocalDaemonFrameIsTokenOnly covers the default daemon's capability-token
// gate: the frame path is served on a frame token with no cookie (the
// opaque-origin frame sends none), refuses a bad token even alongside a valid
// cookie, and accepts reads only.
func TestLocalDaemonFrameIsTokenOnly(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour}
	s := New(cfg)
	s.token = "daemon-capability-token"
	writeCanvas(t, s, "local", "<html><body>local</body></html>")
	frame := frameURL(t, s, "local")
	cookie := &http.Cookie{Name: authCookieName, Value: s.token}

	tests := []struct {
		name   string
		method string
		path   string
		cookie *http.Cookie
		want   int
	}{
		{"token, no cookie", http.MethodGet, frame, nil, http.StatusOK},
		{"token, HEAD", http.MethodHead, frame, nil, http.StatusOK},
		{"bad token, valid cookie", http.MethodGet, "/c/local/__raw/" + strings.Repeat("A", frameTokenLen) + "/", cookie, http.StatusNotFound},
		{"token on another canvas", http.MethodGet, strings.Replace(frame, "/c/local/", "/c/elsewhere/", 1), nil, http.StatusNotFound},
		{"write with a token", http.MethodPost, frame, nil, http.StatusMethodNotAllowed},
		{"OPTIONS preflight", http.MethodOptions, frame, nil, http.StatusMethodNotAllowed},
		// The rest of the daemon is unchanged: a deeper path still needs the
		// capability cookie.
		{"deep path, no cookie", http.MethodGet, "/c/local/index.html", nil, http.StatusUnauthorized},
		{"deep path, cookie", http.MethodGet, "/c/local/index.html", cookie, http.StatusOK},
	}
	h := s.routes()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			if tt.cookie != nil {
				req.AddCookie(tt.cookie)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Errorf("%s %s = %d, want %d", tt.method, tt.path, rec.Code, tt.want)
			}
		})
	}
}

// TestHubFrameStillCIDRGated: on a non-OIDC hub the CIDR allowlist is the
// whole read boundary, and a frame token must not route around it.
func TestHubFrameStillCIDRGated(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"10.0.0.0/8"}, "")
	writeCanvas(t, s, "cidr", "<html><body>x</body></html>")
	frame := frameURL(t, s, "cidr")

	for _, tc := range []struct {
		remote string
		want   int
	}{
		{"10.1.2.3:5000", http.StatusOK},
		{"192.0.2.1:5000", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, frame, nil)
		req.RemoteAddr = tc.remote
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("frame GET from %s = %d, want %d", tc.remote, rec.Code, tc.want)
		}
	}
}

// TestOIDCFrameFollowsTheShellCredential proves the frame token is never
// broader than the shell request that minted it: signing the session out,
// unsharing the canvas, or revoking the user token that loaded the shell each
// cut the frame off on its very next request.
func TestOIDCFrameFollowsTheShellCredential(t *testing.T) {
	t.Run("session signed out", func(t *testing.T) {
		s, auth, idp := newOIDCHub(t)
		ownedCanvas(t, s, "mine", "alice@example.com")
		alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
		src := iframeSrc(t, getAs(t, s, "/c/mine/", alice, "text/html").Body.String())
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusOK {
			t.Fatalf("frame before sign-out = %d, want 200", rec.Code)
		}
		recs, err := s.sessions.List("sub-alice")
		if err != nil || len(recs) == 0 {
			t.Fatalf("listing alice's sessions: %v (%d)", err, len(recs))
		}
		for _, r := range recs {
			if _, err := s.sessions.Revoke(r.ID, "sub-alice"); err != nil {
				t.Fatal(err)
			}
		}
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusNotFound {
			t.Errorf("frame after sign-out = %d, want 404", rec.Code)
		}
	})

	t.Run("canvas unshared", func(t *testing.T) {
		s, auth, idp := newOIDCHub(t)
		ownedCanvas(t, s, "shared", "alice@example.com")
		if err := canvas.AddGrant(s.metaDir, "shared", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
			t.Fatal(err)
		}
		bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
		src := iframeSrc(t, getAs(t, s, "/c/shared/", bob, "text/html").Body.String())
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusOK {
			t.Fatalf("bob's frame while shared = %d, want 200", rec.Code)
		}
		if _, err := canvas.RemoveGrant(s.metaDir, "shared", func(g canvas.Grant) bool { return g.Target == "bob@example.com" }); err != nil {
			t.Fatal(err)
		}
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusNotFound {
			t.Errorf("bob's frame after unsharing = %d, want 404", rec.Code)
		}
	})

	t.Run("user token revoked", func(t *testing.T) {
		s, _, _ := newOIDCHub(t)
		ownedCanvas(t, s, "tokened", "alice@example.com")
		raw, tok, err := s.tokens.Mint("laptop", "alice@example.com", nil, usertoken.Allowance{})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/c/tokened/", nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("shell via user token = %d, want 200", rec.Code)
		}
		src := iframeSrc(t, rec.Body.String())
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusOK {
			t.Fatalf("frame before revocation = %d, want 200", rec.Code)
		}
		if _, err := s.tokens.Revoke(tok.ID, "alice@example.com"); err != nil {
			t.Fatal(err)
		}
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusNotFound {
			t.Errorf("frame after revoking the user token = %d, want 404", rec.Code)
		}
	})

	// An agent reaching the shell as a forwarded actor (admin bearer plus the
	// verified X-Scrim-Actor-* headers) is an agent connection; revoking it on
	// the devices page must cut its frame off as well as its /api calls.
	t.Run("agent connection revoked", func(t *testing.T) {
		s, _, _ := newOIDCHub(t)
		ownedCanvas(t, s, "agented", "alice@example.com")
		req := httptest.NewRequest(http.MethodGet, "/c/agented/", nil)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Authorization", "Bearer test-push-token")
		req.Header.Set("X-Scrim-Actor-Id", "sub-alice")
		req.Header.Set("X-Scrim-Actor-Email", "alice@example.com")
		req.Header.Set("X-Scrim-Actor-Client-Id", "claude-desktop")
		req.Header.Set("X-Scrim-Actor-Token-Issued-At", strconv.FormatInt(time.Now().Unix(), 10))
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("shell as a forwarded agent = %d, want 200", rec.Code)
		}
		src := iframeSrc(t, rec.Body.String())
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusOK {
			t.Fatalf("agent's frame before revocation = %d, want 200", rec.Code)
		}
		if ok, err := s.agents.Revoke(agentconn.RecordID("sub-alice", "claude-desktop"), "sub-alice"); err != nil || !ok {
			t.Fatalf("revoking the agent connection: ok=%v err=%v", ok, err)
		}
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusNotFound {
			t.Errorf("agent's frame after revocation = %d, want 404", rec.Code)
		}
	})
}

// TestFrameStoreReuseTracksGroups pins that a reused token never carries a
// group membership the latest shell load no longer presents: groups are part
// of the reuse key (order-insensitive), and a reuse hit refreshes the stored
// claims from the minting request.
func TestFrameStoreReuseTracksGroups(t *testing.T) {
	fs, _ := newClockedFrameStore()
	mint := func(c identity.Claims) string {
		t.Helper()
		tok, err := fs.mint(frameGrant{canvasID: "a", sessionID: "s1", claims: c})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	both := mint(identity.Claims{Email: "bob@example.com", Groups: []string{"g2", "g1"}})
	if again := mint(identity.Claims{Email: "bob@example.com", Groups: []string{"g1", "g2"}}); again != both {
		t.Error("same groups in another order minted a new token, want reuse")
	}
	dropped := mint(identity.Claims{Email: "bob@example.com", Groups: []string{"g1"}})
	if dropped == both {
		t.Fatal("a viewer dropped from g2 reused the token minted while in g2")
	}
	if g, ok := fs.lookup(dropped, "a"); !ok || slices.Contains(g.claims.Groups, "g2") {
		t.Errorf("new token's groups = %v (live %v), want no g2", g.claims.Groups, ok)
	}

	// A reuse hit replaces the stored claims with the latest request's.
	mint(identity.Claims{Email: "bob@example.com", Name: "Old", Groups: []string{"g1"}})
	mint(identity.Claims{Email: "bob@example.com", Name: "New", Groups: []string{"g1"}})
	if g, ok := fs.lookup(dropped, "a"); !ok || g.claims.Name != "New" {
		t.Errorf("reused grant's claims name = %q (live %v), want the latest request's", g.claims.Name, ok)
	}
}

// TestFrameReuseKeyIsInjective pins that no field value can forge the key of a
// different grant: linkKey is attacker-controlled (a percent-decoded ?k=) and
// may carry the delimiter bytes, so two tuples that would collide under a
// naive join must still mint different tokens.
func TestFrameReuseKeyIsInjective(t *testing.T) {
	// Under the old bare "\x00" join both of these encoded to the same key.
	victim := frameGrant{canvasID: "a", linkKey: "x", claims: identity.Claims{Subject: "y", Groups: []string{"false\x00"}}}
	forged := frameGrant{canvasID: "a", linkKey: "x\x00y", claims: identity.Claims{Email: "false"}}
	tests := []struct {
		name string
		a, b frameGrant
	}{
		{name: "NUL in linkKey shifts fields", a: victim, b: forged},
		{name: "quote and comma in linkKey", a: frameGrant{canvasID: "a", linkKey: `x","y`}, b: frameGrant{canvasID: "a", linkKey: "x", sessionID: "y"}},
		{name: "group spills into agent", a: frameGrant{canvasID: "a", claims: identity.Claims{Groups: []string{"agent"}}},
			b: frameGrant{canvasID: "a", agent: &agentActor{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.a.reuseKey() == tt.b.reuseKey() {
				t.Fatalf("distinct grants share reuse key %q", tt.a.reuseKey())
			}
			fs, _ := newClockedFrameStore()
			ta, err := fs.mint(tt.a)
			if err != nil {
				t.Fatal(err)
			}
			tb, err := fs.mint(tt.b)
			if err != nil {
				t.Fatal(err)
			}
			if ta == tb {
				t.Error("a different grant was handed the first grant's token")
			}
		})
	}
}
