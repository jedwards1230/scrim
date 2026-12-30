package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/agentconn"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/identity"
)

// frameURL mints a frame token for canvas id with no bound credential (the
// local daemon / non-OIDC hub case) and returns the framed path for its root.
func frameURL(t *testing.T, s *Server, id string) string {
	t.Helper()
	tok, err := s.mintFrameToken(id, canvas.Ref{}, identity.Claims{}, "", "", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return "/c/" + id + "/" + framePathSegment + "/" + tok + "/"
}

// fakeClock is a settable time source for the frame store.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

// Each fresh mint scans for expiry. Exercise the same full-store transitions
// at a smaller scale in the fast lanes, preserving the 16:1 budget ratio.
// make test-stress runs these assertions unchanged at production capacity.
func scaleFrameStore(fs *frameStore) {
	if os.Getenv("SCRIM_TEST_STRESS") != "1" {
		fs.capacity, fs.principalCap = 64, 4
	}
}

func newClockedFrameStore() (*frameStore, *fakeClock) {
	clk := &fakeClock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	fs := newFrameStore()
	scaleFrameStore(fs)
	fs.now = clk.now
	return fs, clk
}

// TestFrameTokenIsForOneContent: a canvas that reads tools gets a new token with
// each change, and the page of the old one a while to save what it has.
func TestFrameTokenIsForOneContent(t *testing.T) {
	fs, clk := newClockedFrameStore()
	mint := func(content string) string {
		t.Helper()
		tok, err := fs.mint(frameGrant{canvasID: "a", sessionID: "s1", blocked: true, content: content})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	has := func(tok, content string) bool {
		g, ok := fs.lookup(tok, "a")
		return ok && g.content == content
	}
	first := mint("one")
	if mint("one") != first {
		t.Error("the same content got another token")
	}
	second := mint("two")
	if second == first || !has(first, "one") || !has(second, "two") || mint("two") != second {
		t.Error("a change must make another token, and leave the first as it was")
	}
	clk.t = clk.t.Add(frameOutdatedTTL + time.Second)
	if _, ok := fs.lookup(first, "a"); ok {
		t.Error("the first one still works")
	}
	if !has(second, "two") {
		t.Error("the second one went too")
	}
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

// TestFrameStoreEvictsLeastRecentlyUsedAtCap pins eviction within one
// principal: a principal at fs.principalCap gives up its own
// least-recently-used entry to mint another, whichever canvas it is on.
func TestFrameStoreEvictsLeastRecentlyUsedAtCap(t *testing.T) {
	fs, clk := newClockedFrameStore()
	sub := identity.Claims{Subject: "sub-a"}
	first, _ := fs.mint(frameGrant{canvasID: "c0", claims: sub})
	second, _ := fs.mint(frameGrant{canvasID: "c1", claims: sub})
	other, _ := fs.mint(frameGrant{canvasID: "c0", sessionID: "other"})
	clk.t = clk.t.Add(time.Second)
	if _, ok := fs.lookup(first, "c0"); !ok { // touch first: second is now sub-a's LRU
		t.Fatal("first token not live")
	}
	for i := 2; i < fs.principalCap; i++ {
		if _, err := fs.mint(frameGrant{canvasID: "c" + strconv.Itoa(i), claims: sub}); err != nil {
			t.Fatal(err)
		}
	}
	key := frameGrant{claims: sub}.principal()
	if got := fs.counts[key]; got != fs.principalCap {
		t.Fatalf("sub-a holds %d grants, want %d", got, fs.principalCap)
	}
	if _, err := fs.mint(frameGrant{canvasID: "one-too-many", claims: sub}); err != nil {
		t.Fatal(err)
	}
	if got := fs.counts[key]; got != fs.principalCap {
		t.Errorf("sub-a holds %d grants after a mint at its cap, want %d", got, fs.principalCap)
	}
	if _, ok := fs.lookup(second, "c1"); ok {
		t.Error("the least-recently-used token survived eviction")
	}
	if _, ok := fs.lookup(first, "c0"); !ok {
		t.Error("a recently-used token was evicted instead of the LRU one")
	}
	if _, ok := fs.lookup(other, "c0"); !ok {
		t.Error("another principal's token paid for sub-a's cap")
	}
}

// TestFrameStoreFullEvictsFromTheHeaviestPrincipal pins eviction across
// principals: a full store takes its victim from the principal holding the
// most entries, so many principals each filled to their own cap cannot evict
// a light viewer's token.
func TestFrameStoreFullEvictsFromTheHeaviestPrincipal(t *testing.T) {
	fs, clk := newClockedFrameStore()
	light, _ := fs.mint(frameGrant{canvasID: "light", sessionID: "viewer"})
	clk.t = clk.t.Add(time.Second)
	// More principals, each filled to its own cap, than the store holds.
	for p := range fs.capacity/fs.principalCap + 2 {
		for i := range fs.principalCap {
			g := frameGrant{canvasID: "c" + strconv.Itoa(i), sessionID: "flood-" + strconv.Itoa(p)}
			if _, err := fs.mint(g); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := len(fs.grants); got > fs.capacity {
		t.Errorf("store holds %d grants, over its cap %d", got, fs.capacity)
	}
	if _, ok := fs.lookup(light, "light"); !ok {
		t.Error("the light viewer's token was evicted; the heaviest principal should pay")
	}
}

// TestFrameStoreFullBreaksTiesByRecency fills the store with principals that
// hold one entry each, all tied for heaviest, and proves each mint at the cap
// evicts the stalest of them: a viewer whose token is in use survives every
// round, and the entries go oldest first.
func TestFrameStoreFullBreaksTiesByRecency(t *testing.T) {
	fs, clk := newClockedFrameStore()
	toks := make([]string, 0, fs.capacity)
	for i := range fs.capacity - 1 {
		tok, err := fs.mint(frameGrant{canvasID: "c", sessionID: "single-" + strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		toks = append(toks, tok)
		clk.t = clk.t.Add(time.Millisecond)
	}
	victim, err := fs.mint(frameGrant{canvasID: "v", sessionID: "victim"})
	if err != nil {
		t.Fatal(err)
	}
	for round := range 8 {
		clk.t = clk.t.Add(time.Second)
		if _, ok := fs.lookup(victim, "v"); !ok {
			t.Fatalf("round %d: the in-use viewer's token was evicted", round)
		}
		if _, err := fs.mint(frameGrant{canvasID: "c", sessionID: "new-" + strconv.Itoa(round)}); err != nil {
			t.Fatal(err)
		}
		if _, ok := fs.grants[toks[round]]; ok {
			t.Fatalf("round %d: the stalest entry survived a mint at the cap", round)
		}
		if _, ok := fs.grants[toks[round+1]]; !ok {
			t.Fatalf("round %d: a fresher entry was evicted before the stalest", round)
		}
	}
	if _, ok := fs.lookup(victim, "v"); !ok {
		t.Error("the in-use viewer's token was evicted")
	}
}

// fillFrameStore mints n entries, each its own single-entry principal, so a
// test can start from a store at its cap: the spread that follows must then
// evict to mint at all.
func fillFrameStore(t *testing.T, fs *frameStore, n int) {
	t.Helper()
	for i := range n {
		if _, err := fs.mint(frameGrant{canvasID: "filler", sessionID: "filler-" + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
}

// Measure steady-state eviction separately from the cost of filling the store.
func BenchmarkFrameStoreMintAtCapacity(b *testing.B) {
	for _, size := range []int{64, 512, frameStoreCap} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			fs := newFrameStore()
			fs.capacity = size
			for i := range size {
				if _, err := fs.mint(frameGrant{canvasID: "c", sessionID: strconv.Itoa(i)}); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			i := size
			for b.Loop() {
				if _, err := fs.mint(frameGrant{canvasID: "c", sessionID: strconv.Itoa(i)}); err != nil {
					b.Fatal(err)
				}
				i++
			}
		})
	}
}

// TestFrameStoreTiesBreakByUseOrder freezes the clock, so every entry shares
// one lastUsed instant, and proves a mint at the cap still evicts the entry
// used longest ago -- the first minted -- and nothing else.
func TestFrameStoreTiesBreakByUseOrder(t *testing.T) {
	fs, _ := newClockedFrameStore()
	toks := make([]string, 0, fs.capacity)
	for i := range fs.capacity {
		tok, err := fs.mint(frameGrant{canvasID: "c", sessionID: "tied-" + strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		toks = append(toks, tok)
	}
	if _, ok := fs.lookup(toks[0], "c"); !ok { // the first is now the most recent use
		t.Fatal("first token not live")
	}
	for round := range 2 {
		if _, err := fs.mint(frameGrant{canvasID: "c", sessionID: "new-" + strconv.Itoa(round)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := fs.grants[toks[0]]; !ok {
		t.Error("the most recently used entry was evicted")
	}
	for i := 1; i <= 2; i++ {
		if _, ok := fs.grants[toks[i]]; ok {
			t.Errorf("entry %d, among the longest unused, survived", i)
		}
	}
	if len(fs.grants) != fs.capacity {
		t.Errorf("store holds %d grants, want %d", len(fs.grants), fs.capacity)
	}
}

// TestFrameStoreRechargeAtTheNewPrincipalsCap reuses a token whose canvas now
// belongs to a principal already at fs.principalCap: the token moves to that
// principal, which then gives up its own least-recently-used entry, so it
// stays at its cap, the old principal's count drops by one, nothing new is
// minted, and the reused token still resolves.
func TestFrameStoreRechargeAtTheNewPrincipalsCap(t *testing.T) {
	fs, clk := newClockedFrameStore()
	p := ownerPrincipal(canvas.Ref{Address: "p@example.com"})
	q := ownerPrincipal(canvas.Ref{Address: "q@example.com"})
	for i := range fs.principalCap {
		if _, err := fs.mint(frameGrant{canvasID: "p-" + strconv.Itoa(i), ownerPrincipal: p}); err != nil {
			t.Fatal(err)
		}
	}
	moved, err := fs.mint(frameGrant{canvasID: "moved", ownerPrincipal: q})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.mint(frameGrant{canvasID: "q-other", ownerPrincipal: q}); err != nil {
		t.Fatal(err)
	}
	before := len(fs.grants)
	if fs.counts[p] != fs.principalCap || fs.counts[q] != 2 {
		t.Fatalf("before: p %d, q %d; want %d, 2", fs.counts[p], fs.counts[q], fs.principalCap)
	}

	clk.t = clk.t.Add(time.Second)
	// The same anonymous viewer reloads "moved", which now belongs to p.
	tok, err := fs.mint(frameGrant{canvasID: "moved", ownerPrincipal: p})
	if err != nil {
		t.Fatal(err)
	}
	if tok != moved {
		t.Fatal("the reload minted a new token instead of reusing the viewer's")
	}
	if fs.counts[p] != fs.principalCap {
		t.Errorf("p holds %d entries after the recharge, want its cap %d", fs.counts[p], fs.principalCap)
	}
	if fs.counts[q] != 1 {
		t.Errorf("q holds %d entries after the recharge, want 1", fs.counts[q])
	}
	// The move adds nothing; p's eviction removes one of its own.
	if got := len(fs.grants); got != before-1 {
		t.Errorf("store holds %d grants, want %d", got, before-1)
	}
	if _, ok := fs.lookup(tok, "moved"); !ok {
		t.Error("the recharged token no longer resolves")
	}
}

// TestShellRechargesAReusedTokenToTheNewOwner moves a canvas to a new owner
// after an anonymous link viewer has loaded it, reloads, and proves the reused
// token is now charged to the new owner and no longer to the old one.
func TestShellRechargesAReusedTokenToTheNewOwner(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "moved", "alice@example.com")
	linkID, secret, err := canvas.NewLink()
	if err != nil {
		t.Fatal(err)
	}
	if err := canvas.AddGrant(s.metaDir, "moved", canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)}); err != nil {
		t.Fatal(err)
	}
	load := func() string {
		t.Helper()
		rec := getAs(t, s, "/c/moved/?k="+secret, nil, "text/html")
		if rec.Code != http.StatusOK {
			t.Fatalf("link viewer shell = %d", rec.Code)
		}
		return frameTokenOf(t, iframeSrc(t, rec.Body.String()))
	}
	counts := func() (alice, bob int) {
		s.frames.mu.Lock()
		defer s.frames.mu.Unlock()
		return s.frames.counts[ownerPrincipal(canvas.Ref{Address: "alice@example.com"})],
			s.frames.counts[ownerPrincipal(canvas.Ref{Address: "bob@example.com"})]
	}
	before := load()
	if a, b := counts(); a != 1 || b != 0 {
		t.Fatalf("before the move: alice %d, bob %d; want 1, 0", a, b)
	}
	if err := canvas.SetOwner(s.metaDir, "moved", canvas.Ref{Address: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if after := load(); after != before {
		t.Fatal("the reload minted a new token instead of reusing the viewer's")
	}
	if a, b := counts(); a != 0 || b != 1 {
		t.Errorf("after the move: alice %d, bob %d; want 0, 1", a, b)
	}
}

// TestFrameStoreOnePrincipalCannotEvictOthers proves that under store
// pressure one principal cannot evict other principals' recently used
// tokens: with the store full, one signed-in principal mints a token on more
// canvases than the store holds, and every token of four in-use viewers --
// four separate signed-in principals -- survives. The viewers are minted
// before the fillers, so only their use (lookup) makes them the freshest.
// Once the spread principal holds the most entries, each further mint evicts
// its own, so it settles at two.
func TestFrameStoreOnePrincipalCannotEvictOthers(t *testing.T) {
	fs, clk := newClockedFrameStore()
	var mine []string
	for i := range 4 {
		tok, err := fs.mint(frameGrant{canvasID: "busy", sessionID: "viewer-" + strconv.Itoa(i), claims: identity.Claims{Subject: "sub-viewer-" + strconv.Itoa(i)}})
		if err != nil {
			t.Fatal(err)
		}
		mine = append(mine, tok)
	}
	fillFrameStore(t, fs, fs.capacity-4)
	if got := len(fs.grants); got != fs.capacity {
		t.Fatalf("store holds %d grants before the spread, want it full (%d)", got, fs.capacity)
	}
	clk.t = clk.t.Add(time.Second)
	for i, tok := range mine { // in use: the lookup makes them fresher than every filler
		if _, ok := fs.lookup(tok, "busy"); !ok {
			t.Fatalf("viewer %d's token is not live", i)
		}
	}
	spread := identity.Claims{Subject: "sub-spread"}
	for i := range fs.capacity + 16 {
		if _, err := fs.mint(frameGrant{canvasID: "c" + strconv.Itoa(i), claims: spread}); err != nil {
			t.Fatal(err)
		}
	}
	if got := fs.counts[frameGrant{claims: spread}.principal()]; got != 2 {
		t.Errorf("the spread principal holds %d entries, want 2: past that it should pay for itself", got)
	}
	if got := len(fs.grants); got > fs.capacity {
		t.Errorf("store holds %d grants after the spread, over its cap %d", got, fs.capacity)
	}
	for i, tok := range mine {
		if _, ok := fs.lookup(tok, "busy"); !ok {
			t.Errorf("viewer %d's token was evicted by another principal", i)
		}
	}
}

// TestFrameStoreOneOwnerCannotEvictAnother proves the same for anonymous
// viewers charged to one owner: with the store full, they spread over more
// canvases than the store holds, every token of the in-use viewers survives,
// and the owner -- one principal for all of them -- settles at two entries,
// each further mint evicting its own.
func TestFrameStoreOneOwnerCannotEvictAnother(t *testing.T) {
	fs, clk := newClockedFrameStore()
	var mine []string
	for i := range 4 { // minted before the fillers: only their use makes them fresh
		tok, err := fs.mint(frameGrant{canvasID: "busy", sessionID: "viewer-" + strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		mine = append(mine, tok)
	}
	fillFrameStore(t, fs, fs.capacity-4)
	if got := len(fs.grants); got != fs.capacity {
		t.Fatalf("store holds %d grants before the spread, want it full (%d)", got, fs.capacity)
	}
	clk.t = clk.t.Add(time.Second)
	for i, tok := range mine { // in use: the lookup makes them fresher than every filler
		if _, ok := fs.lookup(tok, "busy"); !ok {
			t.Fatalf("viewer %d's token is not live", i)
		}
	}
	owner := ownerPrincipal(canvas.Ref{Address: "mallory@example.com"})
	for i := range fs.capacity + 16 {
		if _, err := fs.mint(frameGrant{canvasID: "c" + strconv.Itoa(i), linkID: "l", ownerPrincipal: owner}); err != nil {
			t.Fatal(err)
		}
	}
	if got := fs.counts[owner]; got != 2 {
		t.Errorf("the owner's anonymous viewers hold %d entries, want 2: past that they should pay for themselves", got)
	}
	if got := len(fs.grants); got > fs.capacity {
		t.Errorf("store holds %d grants after the spread, over its cap %d", got, fs.capacity)
	}
	for i, tok := range mine {
		if _, ok := fs.lookup(tok, "busy"); !ok {
			t.Errorf("viewer %d's token was evicted by another owner's anonymous viewers", i)
		}
	}
}

// TestShellChargesAnonymousViewersToTheOwner loads link viewers of several
// canvases with one owner through the shell and proves the hub charges every
// one of them to that owner's principal.
func TestShellChargesAnonymousViewersToTheOwner(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	const n = 5
	for i := range n {
		id := "shared-" + strconv.Itoa(i)
		ownedCanvas(t, s, id, "mallory@example.com")
		linkID, secret, err := canvas.NewLink()
		if err != nil {
			t.Fatal(err)
		}
		if err := canvas.AddGrant(s.metaDir, id, canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)}); err != nil {
			t.Fatal(err)
		}
		if rec := getAs(t, s, "/c/"+id+"/?k="+secret, nil, "text/html"); rec.Code != http.StatusOK {
			t.Fatalf("link viewer shell = %d", rec.Code)
		}
	}
	info, err := canvas.Get(s.canvasesDir, s.metaDir, "shared-0")
	if err != nil {
		t.Fatal(err)
	}
	s.frames.mu.Lock()
	got := s.frames.counts[ownerPrincipal(info.Owner)]
	s.frames.mu.Unlock()
	if got != n {
		t.Errorf("the owner's principal holds %d entries, want all %d link viewers", got, n)
	}
}

// TestLocalDaemonChargesFramesPerCanvas pins that the local daemon keeps
// charging its anonymous frame entries per canvas: owner budgets are hub-only.
func TestLocalDaemonChargesFramesPerCanvas(t *testing.T) {
	s := New(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour})
	for _, id := range []string{"one", "two"} {
		if _, err := s.mintFrameToken(id, canvas.Ref{}, identity.Claims{}, "", "", "", nil, false); err != nil {
			t.Fatal(err)
		}
	}
	s.frames.mu.Lock()
	defer s.frames.mu.Unlock()
	if len(s.frames.counts) != 2 {
		t.Errorf("the local daemon charged two canvases' frames to %d principals, want one each", len(s.frames.counts))
	}
}

// TestOpenHubFramesSurviveManyCanvases views 300 canvases of one owner once
// each on an Open (CIDR-gated) hub and proves every frame still resolves.
// Every viewer there is anonymous, so charging owners would put the whole hub
// in one principal's budget; the store itself is far from full.
func TestOpenHubFramesSurviveManyCanvases(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
	const n = 300
	frames := make([]string, 0, n)
	for i := range n {
		id := "open-" + strconv.Itoa(i)
		ownedCanvas(t, s, id, "alice@example.com")
		rec := getAs(t, s, "/c/"+id+"/", nil, "text/html")
		if rec.Code != http.StatusOK {
			t.Fatalf("shell %s = %d", id, rec.Code)
		}
		frames = append(frames, iframeSrc(t, rec.Body.String()))
	}
	for i, src := range frames {
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusOK {
			t.Errorf("frame %d = %d, want 200", i, rec.Code)
		}
	}
}

// TestFramePrincipal pins who an entry is charged to.
func TestFramePrincipal(t *testing.T) {
	a := frameGrant{canvasID: "x", sessionID: "s1", claims: identity.Claims{Subject: "sub"}}
	b := frameGrant{canvasID: "y", userTokenID: "t1", claims: identity.Claims{Subject: "sub"}}
	if a.principal() != b.principal() {
		t.Error("one subject's session and token are charged to different principals")
	}
	// Local daemon: no owner principal, so anonymous viewers are per canvas.
	anonX, anonY := frameGrant{canvasID: "x", linkID: "l1"}, frameGrant{canvasID: "y", linkID: "l1"}
	if anonX.principal() != (frameGrant{canvasID: "x"}).principal() || anonX.principal() == anonY.principal() {
		t.Error("the local daemon's anonymous viewers are not one principal per canvas")
	}
	// Hub: anonymous viewers are charged to the canvas owner, across canvases.
	mallory := ownerPrincipal(canvas.Ref{Address: "mallory@example.com"})
	if (frameGrant{canvasID: "x", linkID: "l1", ownerPrincipal: mallory}).principal() != (frameGrant{canvasID: "y", ownerPrincipal: mallory}).principal() {
		t.Error("one owner's anonymous viewers on two canvases are charged to different principals")
	}
	if mallory == ownerPrincipal(canvas.Ref{Address: "alice@example.com"}) {
		t.Error("two owners share a principal")
	}
	if ownerPrincipal(canvas.Ref{}) != "" || ownerPrincipal(canvas.Ref{Address: "Admin"}) != "" {
		t.Error("an ownerless or admin-owned canvas's anonymous viewers are charged to a shared owner")
	}
	device := frameGrant{canvasID: "x", userTokenID: "d1", claims: identity.Claims{Account: "acct-1", Email: "p@example.com"}}
	session := frameGrant{canvasID: "y", sessionID: "s9", claims: identity.Claims{Account: "acct-1", Subject: "idp-1"}}
	if device.principal() != session.principal() {
		t.Error("a person's device and session are charged to different principals")
	}
	if ownerPrincipal(canvas.Ref{Subject: "s", Address: "m@example.com"}) == (frameGrant{claims: identity.Claims{Subject: "s"}}).principal() {
		t.Error("an owner principal collides with a signed-in one")
	}
	if (frameGrant{canvasID: "x", sessionID: "s1"}).principal() == (frameGrant{canvasID: "x", sessionID: "s2"}).principal() {
		t.Error("two subject-less sessions share a principal")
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
		{path: "/c/demo/__raw//x/", wantID: "demo", wantIsFrame: true},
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
		// What the shell asks after a reconnect (shell.html.tmpl, checkFrame).
		{"bad token, HEAD", http.MethodHead, "/c/local/__raw/" + strings.Repeat("A", frameTokenLen) + "/", cookie, http.StatusNotFound},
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
		bindAccount(t, s, "sub-alice", "alice@example.com", true)
		raw, tok, err := s.devices.Mint("laptop", "alice@example.com", "")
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
		if _, err := s.devices.Revoke(tok.ID, "alice@example.com"); err != nil {
			t.Fatal(err)
		}
		if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusNotFound {
			t.Errorf("frame after revoking the user token = %d, want 404", rec.Code)
		}
	})

	// An agent reaching the shell as a forwarded actor (the attestor plus the
	// verified X-Scrim-Actor-* headers) is an agent connection; revoking it on
	// the devices page must cut its frame off as well as its /api calls.
	t.Run("agent connection revoked", func(t *testing.T) {
		s, _, _ := newOIDCHub(t)
		withAttestor(t, s)
		ownedCanvas(t, s, "agented", "alice@example.com")
		bindAccount(t, s, "sub-alice", "alice@example.com", true)
		req := httptest.NewRequest(http.MethodGet, "/c/agented/", nil)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Authorization", "Bearer "+testAttestorToken)
		for k, v := range attestedActor(s, "sub-alice", "alice@example.com") {
			req.Header.Set(k, v)
		}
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
// different grant: claims and agent fields come from IdP and forwarded headers
// and may carry the delimiter bytes, so two tuples that would collide under a
// naive join must still mint different tokens.
func TestFrameReuseKeyIsInjective(t *testing.T) {
	// Under the old bare "\x00" join both of these encoded to the same key.
	victim := frameGrant{canvasID: "a", linkID: "x", claims: identity.Claims{Subject: "y", Groups: []string{"false\x00"}}}
	forged := frameGrant{canvasID: "a", linkID: "x\x00y", claims: identity.Claims{Email: "false"}}
	tests := []struct {
		name string
		a, b frameGrant
	}{
		{name: "NUL in linkID shifts fields", a: victim, b: forged},
		{name: "quote and comma in linkID", a: frameGrant{canvasID: "a", linkID: `x","y`}, b: frameGrant{canvasID: "a", linkID: "x", sessionID: "y"}},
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

// frameTokenOf returns the frame token in a shell's iframe src.
func frameTokenOf(t *testing.T, src string) string {
	t.Helper()
	_, tok, ok := framePathParts(strings.SplitN(src, "?", 2)[0])
	if !ok {
		t.Fatalf("iframe src %q is not a frame path", src)
	}
	return tok
}

func frameStoreLen(s *Server) int {
	s.frames.mu.Lock()
	defer s.frames.mu.Unlock()
	return len(s.frames.grants)
}

// TestShellBindsOnlyAMatchingLink pins what a shell's ?k= puts in the frame
// store: a secret that opens one of the canvas's link grants binds that
// grant's id (never the secret), and anything else -- a value that opens
// nothing, or one longer than any secret scrim mints -- binds and forwards
// nothing, so it cannot mint store entries of its own.
func TestShellBindsOnlyAMatchingLink(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "mine", "alice@example.com")
	linkID, secret, err := canvas.NewLink()
	if err != nil {
		t.Fatal(err)
	}
	if err := canvas.AddGrant(s.metaDir, "mine", canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)}); err != nil {
		t.Fatal(err)
	}
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)

	t.Run("matching secret binds the link id", func(t *testing.T) {
		rec := getAs(t, s, "/c/mine/?k="+secret, nil, "text/html")
		if rec.Code != http.StatusOK {
			t.Fatalf("shell via link = %d", rec.Code)
		}
		g, ok := s.frames.lookup(frameTokenOf(t, iframeSrc(t, rec.Body.String())), "mine")
		if !ok || g.linkID != linkID {
			t.Fatalf("bound link = %q (live %v), want %q", g.linkID, ok, linkID)
		}
		if strings.Contains(g.reuseKey(), secret) {
			t.Error("the frame store holds the raw link secret")
		}
	})

	before := frameStoreLen(s)
	var first string
	for i, k := range []string{"not-a-link", "another-unmatched-value", strings.Repeat("k", 64<<10)} {
		rec := getAs(t, s, "/c/mine/?k="+k, alice, "text/html")
		if rec.Code != http.StatusOK {
			t.Fatalf("shell with unmatched k = %d", rec.Code)
		}
		body := rec.Body.String()
		tok := frameTokenOf(t, iframeSrc(t, body))
		if i == 0 {
			first = tok
		} else if tok != first {
			t.Errorf("unmatched k %d minted its own token; it must not vary the store", i)
		}
		if g, _ := s.frames.lookup(tok, "mine"); g.linkID != "" {
			t.Errorf("unmatched k bound link %q", g.linkID)
		}
		if strings.Contains(body, "k="+k[:min(len(k), 16)]) {
			t.Errorf("unmatched k %d was forwarded into the shell", i)
		}
	}
	if got := frameStoreLen(s); got != before+1 {
		t.Errorf("store grew by %d entries for one viewer and canvas, want 1", got-before)
	}
}

// TestLinkSecretFromIgnoresOversize pins the ?k= length cap: a value longer
// than any secret scrim mints is treated as no secret at all.
func TestLinkSecretFromIgnoresOversize(t *testing.T) {
	ok := strings.Repeat("a", maxLinkSecretLen)
	if got := linkSecretFrom(httptest.NewRequest(http.MethodGet, "/c/x/?k="+ok, nil)); got != ok {
		t.Errorf("a %d-byte k = %q, want it kept", len(ok), got)
	}
	if got := linkSecretFrom(httptest.NewRequest(http.MethodGet, "/c/x/?k="+ok+"a", nil)); got != "" {
		t.Errorf("an over-cap k was kept (%d bytes)", len(got))
	}
}

// TestFrameStoreFloodCannotEvictAnotherViewer pins that shell loads carrying
// caller-chosen ?k= values cannot push another viewer's live frame token out
// of the store: more loads than the store holds, each with a distinct value,
// leave the first viewer's frame working.
func TestFrameStoreFloodCannotEvictAnotherViewer(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	fs := s.frames
	scaleFrameStore(fs)
	ownedCanvas(t, s, "mine", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "mine", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	src := iframeSrc(t, getAs(t, s, "/c/mine/", alice, "text/html").Body.String())

	for i := range fs.capacity + 16 {
		if rec := getAs(t, s, "/c/mine/?k=flood-"+strconv.Itoa(i), bob, "text/html"); rec.Code != http.StatusOK {
			t.Fatalf("flood load %d = %d", i, rec.Code)
		}
	}
	if got := frameStoreLen(s); got > 2 {
		t.Errorf("store holds %d entries after the flood, want one per viewer", got)
	}
	if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusOK {
		t.Errorf("alice's frame after the flood = %d, want 200 (evicted)", rec.Code)
	}
}

// TestGrantRouteCapsLinks proves the grants route refuses a share link past
// canvas.MaxLinkGrants with 409, so no canvas can hold more links (and so
// more anonymous frame-store entries) than that.
func TestGrantRouteCapsLinks(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases", []byte(`{"id":"c1"}`))); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d", rec.Code)
	}
	for i := range canvas.MaxLinkGrants {
		if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/c1/grants", []byte(`{"kind":"link"}`))); rec.Code != http.StatusCreated {
			t.Fatalf("link %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/c1/grants", []byte(`{"kind":"link"}`)))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "share links") {
		t.Errorf("link past the cap = %d %s, want 409 naming the cap", rec.Code, rec.Body)
	}
}

// TestCopiedLinksCountTowardTheCap copies a canvas holding the maximum of
// share links and proves the copy can add no more: it carries the links.
func TestCopiedLinksCountTowardTheCap(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases", []byte(`{"id":"src"}`))); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d", rec.Code)
	}
	for i := range canvas.MaxLinkGrants {
		if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/src/grants", []byte(`{"kind":"link"}`))); rec.Code != http.StatusCreated {
			t.Fatalf("link %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/src/copy", []byte(`{"to":"dst"}`))); rec.Code != http.StatusOK {
		t.Fatalf("copy = %d %s", rec.Code, rec.Body)
	}
	rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/dst/grants", []byte(`{"kind":"link"}`)))
	if rec.Code != http.StatusConflict {
		t.Errorf("link on a copy at the cap = %d %s, want 409", rec.Code, rec.Body)
	}
}

// TestLegacyLinksOverCapStillOpen writes metadata holding more links than the
// cap allows, as a canvas shared before the cap could, and proves its last
// link still opens the canvas while the grants route refuses another.
func TestLegacyLinksOverCapStillOpen(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "old", "alice@example.com")
	var last string
	for range canvas.MaxLinkGrants {
		linkID, secret, err := canvas.NewLink()
		if err != nil {
			t.Fatal(err)
		}
		if err := canvas.AddGrant(s.metaDir, "old", canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)}); err != nil {
			t.Fatal(err)
		}
	}
	// Past the cap, by hand, as metadata from before it.
	metaFile := filepath.Join(s.metaDir, "old.json")
	raw, err := os.ReadFile(metaFile)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	grants, _ := m["grants"].([]any)
	for range 4 {
		linkID, secret, err := canvas.NewLink()
		if err != nil {
			t.Fatal(err)
		}
		g := canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)}
		b, _ := json.Marshal(g)
		var gm map[string]any
		_ = json.Unmarshal(b, &gm)
		grants = append(grants, gm)
		last = secret
	}
	m["grants"] = grants
	raw, _ = json.Marshal(m)
	if err := os.WriteFile(metaFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, got, _ := canvas.LoadOwnerGrants(s.metaDir, "old"); len(got) != canvas.MaxLinkGrants+4 {
		t.Fatalf("legacy meta holds %d grants, want %d", len(got), canvas.MaxLinkGrants+4)
	}

	rec := getAs(t, s, "/c/old/?k="+last, nil, "text/html")
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy link shell = %d", rec.Code)
	}
	if frame := getAs(t, s, iframeSrc(t, rec.Body.String()), nil, ""); frame.Code != http.StatusOK {
		t.Errorf("legacy link frame = %d, want 200", frame.Code)
	}
	if err := canvas.AddGrant(s.metaDir, "old", canvas.Grant{Kind: canvas.GrantLink, LinkID: "more"}); !errors.Is(err, canvas.ErrTooManyLinks) {
		t.Errorf("link on legacy meta over the cap = %v, want ErrTooManyLinks", err)
	}
}

// TestLinkViewersShareOneEntryPerLink loads every share link of a canvas as
// an anonymous viewer, twice over, and proves the store holds one entry per
// link: a reload reuses the link's entry instead of adding one.
func TestLinkViewersShareOneEntryPerLink(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "flood", "mallory@example.com")
	secrets := make([]string, canvas.MaxLinkGrants)
	for i := range secrets {
		linkID, secret, err := canvas.NewLink()
		if err != nil {
			t.Fatal(err)
		}
		if err := canvas.AddGrant(s.metaDir, "flood", canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)}); err != nil {
			t.Fatal(err)
		}
		secrets[i] = secret
	}
	for range 2 {
		for _, secret := range secrets {
			if rec := getAs(t, s, "/c/flood/?k="+secret, nil, "text/html"); rec.Code != http.StatusOK {
				t.Fatalf("link viewer shell = %d", rec.Code)
			}
		}
	}
	if got := frameStoreLen(s); got != canvas.MaxLinkGrants {
		t.Errorf("store holds %d entries, want one per link (%d)", got, canvas.MaxLinkGrants)
	}
}

// TestSignedInViewerWithMatchingLink pins a signed-in viewer who also presents
// a matching ?k=: the frame binds both, so it lives as long as either the
// viewer's own grant or the link does.
func TestSignedInViewerWithMatchingLink(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "mine", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "mine", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	linkID, secret, err := canvas.NewLink()
	if err != nil {
		t.Fatal(err)
	}
	if err := canvas.AddGrant(s.metaDir, "mine", canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)}); err != nil {
		t.Fatal(err)
	}
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	src := iframeSrc(t, getAs(t, s, "/c/mine/?k="+secret, bob, "text/html").Body.String())
	if g, ok := s.frames.lookup(frameTokenOf(t, src), "mine"); !ok || g.linkID != linkID || g.sessionID == "" {
		t.Fatalf("frame grant = link %q session %q (live %v), want both bound", g.linkID, g.sessionID, ok)
	}
	if _, err := canvas.RemoveGrant(s.metaDir, "mine", func(g canvas.Grant) bool { return g.LinkID == linkID }); err != nil {
		t.Fatal(err)
	}
	if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusOK {
		t.Errorf("frame after the link was deleted = %d, want 200 (bob's own grant still admits him)", rec.Code)
	}
	if _, err := canvas.RemoveGrant(s.metaDir, "mine", func(g canvas.Grant) bool { return g.Target == "bob@example.com" }); err != nil {
		t.Fatal(err)
	}
	if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusNotFound {
		t.Errorf("frame after both were removed = %d, want 404", rec.Code)
	}
}

// TestIDlessLinkGrantOpensNothing pins that the gate and the frame agree on a
// link grant with no id: neither admits it, rather than the shell answering
// 200 for a frame that then refuses the viewer.
func TestIDlessLinkGrantOpensNothing(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "mine", "alice@example.com")
	const secret = "legacy-secret" //nolint:gosec // a test fixture, not a credential
	if err := canvas.AddGrant(s.metaDir, "mine", canvas.Grant{Kind: canvas.GrantLink, LinkSecretHash: canvas.HashLinkSecret(secret)}); err != nil {
		t.Fatal(err)
	}
	without := getAs(t, s, "/c/mine/", nil, "text/html").Code
	if got := getAs(t, s, "/c/mine/?k="+secret, nil, "text/html").Code; got == http.StatusOK || got != without {
		t.Errorf("shell via an id-less link grant = %d, want %d, as with no secret at all", got, without)
	}
}
