package server

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

// The canvas shell frames a canvas in an iframe sandboxed WITHOUT
// allow-same-origin, so the canvas document runs on an opaque origin and its
// script cannot act as the viewer against the hub (#138). An opaque-origin
// document's subresource requests carry no cookies, though: the session and
// capability cookies are SameSite=Lax, and a browser treats a request from an
// opaque origin as cross-site. Without something else to authorize them, every
// image, stylesheet and relative fetch() inside the frame would be refused.
//
// A frame token is that something else. The shell mints one per (viewer,
// canvas) and puts it in the iframe's PATH -- /c/{id}/__raw/{token}/ -- so every
// relative URL the framed document resolves carries it without the canvas
// doing anything. It is a narrow capability:
//
//   - one canvas: a token minted for canvas A authorizes nothing under B;
//   - reads only: the gates accept it for GET/HEAD and nothing else;
//   - re-checked on every request: the grant remembers the credential the shell
//     request authenticated with, and the gate re-runs that credential's
//     liveness and, on an OIDC hub, the canvas's CURRENT visibility each time,
//     so a sign-out, a revoked user token, a revoked agent connection or a
//     removed share grant cuts the frame off on its next request rather than
//     when the token lapses. The two credentials it does NOT re-check are fixed
//     for the daemon's lifetime -- the local daemon's capability token and a
//     non-OIDC hub's --read-token are flags, so rotating either means a restart,
//     and a restart forgets every frame token anyway;
//   - retired when somebody loses the canvas (see retireFrames): the canvas's
//     script can read its own frame URL, so whoever wrote that script may hold
//     its viewers' tokens. Losing Edit, or the canvas itself, ends them all;
//   - opaque: random bytes, never a signed copy of the viewer's identity, so the
//     canvas script that can read its own URL learns nothing about the viewer.
//
// Tokens live in memory only. A restarted daemon has forgotten them, which the
// shell recovers from on its own (see shell.html.tmpl). When its event stream
// comes back it reloads the frame if the daemon restarted, and otherwise asks
// whether the token still works. A frame that then fails to load sends no
// "ready", so the shell reloads itself, which mints a fresh token.
const (
	// framePathSegment is the literal path segment that marks a framed-canvas
	// request: /c/{id}/__raw/{token}/{rest...}. The name predates frame tokens
	// (it was the shell's unsandboxed raw path), and is kept so the one canvas
	// file name scrim reserves does not change.
	framePathSegment = "__raw"

	// frameIdleTTL is how long a frame token survives without being used. Every
	// authorized request slides it forward, so an open tab whose canvas keeps
	// loading assets or reloading on edits keeps its token.
	frameIdleTTL = 12 * time.Hour
	// frameMaxLifetime caps a token however busy it is, so no token outlives
	// a working week.
	frameMaxLifetime = 7 * 24 * time.Hour
	// frameOutdatedTTL is what is left of that for a token whose canvas has
	// changed since, once the same viewer got a new one. Its page may still have
	// something to save.
	frameOutdatedTTL = 10 * time.Minute
	// frameStoreCap bounds the store's memory. Minting reuses a live token for
	// the same viewer and canvas, so the store grows with distinct
	// (viewer, canvas) pairs, not with page loads. Every field of that pair
	// comes from an authenticated credential or one of the canvas's own link
	// grants -- never from a caller-chosen value such as an unmatched `?k=`.
	// A store at the cap evicts the least-recently-used entry among the
	// principals (see frameGrant.principal) holding the most -- the stalest
	// of them when several tie -- so whoever fills it pays for it, not a
	// lighter viewer. Evicted tabs recover through the
	// same shell reload a restart triggers.
	frameStoreCap = 4096
	// framePrincipalCap is one principal's share of the store: a principal at
	// it evicts its OWN least-recently-used entry to mint, however many
	// canvases its entries are spread over. A signed-in person is one
	// principal. On an Accounts hub, anonymous viewers of a person's canvas
	// are charged to that owner -- one principal across all of the owner's
	// canvases, each holding at most one entry per live link
	// (canvas.MaxLinkGrants) plus one without a link -- so sharing many
	// canvases fills the owner's budget, not the store. Anonymous viewers of
	// any other canvas are charged per canvas. Entries of a deleted link are not purged but age out at
	// frameIdleTTL.
	framePrincipalCap = 256
	// frameTokenBytes is the token's entropy before encoding.
	frameTokenBytes = 32
)

// frameTokenLen is the encoded length of a frame token: frameTokenBytes of
// unpadded base64url.
var frameTokenLen = base64.RawURLEncoding.EncodedLen(frameTokenBytes)

// frameGrant is what a frame token stands for: the canvas it may read and the
// credential the shell request presented, kept so the gate can re-check that
// credential on every framed request.
type frameGrant struct {
	canvasID string
	// snapshot names the one saved version the token reads, and nothing live;
	// empty for the canvas itself. An old version can hold what was taken out
	// before the canvas was shared, so it takes Edit, not View.
	snapshot string
	// claims are the shell request's resolved identity, re-run through
	// identity.Claims.Can against the canvas's current owner and grants.
	claims identity.Claims
	// sessionID is the browser session that loaded the shell ("" when the
	// shell request was not session-authenticated). The gate requires it to
	// still be live.
	sessionID string
	// userTokenID is the user token that loaded the shell ("" when none). The
	// gate requires it to still exist unrevoked.
	userTokenID string
	// linkID names the link grant the shell request's share-link secret
	// opened ("" when it presented none, or one that opened no link grant of
	// this canvas). The gate requires that grant to still exist, so a
	// link-grant viewer keeps access exactly as long as the link does. The
	// secret itself is never stored: it is the viewer's credential, and an
	// unmatched one is just caller-chosen bytes.
	linkID string
	// agent is the agent connection a forwarded-actor shell request spoke for
	// (nil otherwise). The gate re-runs agentconn admission for it, so revoking
	// the agent from the devices page cuts its frame off too.
	agent *agentActor
	// blocked is whether the frame is served with the block (pagetools_block.go).
	// The gate refuses the token once the canvas's answer is another one, so no
	// document from before is ever taken for one that has it.
	blocked bool
	// content is a blocked canvas's contentMark when the token was minted, on a
	// hub with tool servers. A page reads tools only while the canvas is still
	// that (mayCallPageTool). It is "" for a saved version and for a preview.
	content string
	// preview is set on a token for the gallery's preview, which only that one
	// loads on a blocked canvas (handleCanvasFrame).
	preview bool

	// ownerPrincipal is the principal an anonymous viewer of this canvas is
	// charged to (see ownerPrincipal): the canvas owner's, on an Accounts
	// hub. Empty elsewhere, and for an admin-owned or ownerless canvas, whose
	// anonymous viewers are charged per canvas.
	ownerPrincipal string
	// principalKey is who the entry is charged to (see principal). It is set
	// at mint and recomputed on every reuse hit, whose request may resolve to
	// another principal -- an anonymous viewer's canvas transferred to a new
	// owner -- with the store's counts moved along.
	principalKey string

	created  time.Time
	lastUsed time.Time
	// seq is the store's use counter at the entry's latest mint, reuse or
	// lookup: it orders uses that share a lastUsed instant, so eviction ties
	// break the same way every time (see staler).
	seq uint64
}

// staler reports whether g was last used before o: by lastUsed, then, for
// uses at the same instant, by seq.
func (g *frameGrant) staler(o *frameGrant) bool {
	if !g.lastUsed.Equal(o.lastUsed) {
		return g.lastUsed.Before(o.lastUsed)
	}
	return g.seq < o.seq
}

// frameStore holds the live frame tokens. It is safe for concurrent use.
type frameStore struct {
	mu     sync.Mutex
	grants map[string]*frameGrant // token -> grant
	byKey  map[string]string      // reuse key -> token
	counts map[string]int         // principal -> live entries
	seq    uint64                 // use counter, see frameGrant.seq
	now    func() time.Time

	capacity, principalCap int
}

// touchLocked marks g used now.
func (fs *frameStore) touchLocked(g *frameGrant, now time.Time) {
	fs.seq++
	g.lastUsed, g.seq = now, fs.seq
}

func newFrameStore() *frameStore {
	return &frameStore{
		grants:       make(map[string]*frameGrant),
		byKey:        make(map[string]string),
		counts:       make(map[string]int),
		now:          time.Now,
		capacity:     frameStoreCap,
		principalCap: framePrincipalCap,
	}
}

// reuseKey identifies "the same viewer looking at the same canvas", so reloads
// and extra tabs share one token instead of growing the store per page view.
// Every field the gate re-checks is part of it, so two requests only ever share
// a token when they would be authorized identically.
//
// The claims' groups, account and bound addresses are part of the key too,
// and a reuse hit still replaces the stored claims with the minting request's
// (see mint): Can reads them (#208), so a viewer dropped from a group at the
// IdP, or whose account gained a binding, must not keep a token that remembers
// the old identity.
func (g frameGrant) reuseKey() string {
	groups := slices.Clone(g.claims.Groups)
	slices.Sort(groups)
	addresses := slices.Clone(g.claims.Addresses)
	slices.Sort(addresses)
	parts := []string{
		g.canvasID, g.snapshot, g.sessionID, g.userTokenID, g.linkID,
		g.claims.Subject, g.claims.Email, fmt.Sprint(g.claims.Admin),
		g.claims.Account, fmt.Sprint(g.claims.EmailMatch), fmt.Sprint(g.blocked), fmt.Sprint(g.preview),
		fmt.Sprint(len(groups)),
	}
	parts = append(parts, groups...)
	parts = append(parts, fmt.Sprint(len(addresses)))
	parts = append(parts, addresses...)
	if g.agent != nil {
		parts = append(parts, "agent", g.agent.subject, g.agent.clientID)
	}
	// Quote every field: claims and agent fields come from IdP and forwarded
	// headers and can hold any byte, so a bare delimiter could be forged to
	// make two different tuples collide. strconv.Quote escapes the delimiter,
	// keeping the encoding injective. The group count above keeps the variable-length
	// group list from bleeding into the agent fields.
	for i, p := range parts {
		parts[i] = strconv.Quote(p)
	}
	return strings.Join(parts, ",")
}

// principal names who g is minted for, for the store's budgets: the hub
// account the credential acts as, else the signed-in subject (either way all
// of a person's sessions, devices and agent connections together), else the
// session, user token, agent connection or admin credential. On an Accounts
// hub an anonymous viewer (a share link, or a public canvas) of a canvas with
// a person as owner is charged to that owner, so an owner who spreads
// anonymous viewers over many canvases fills one budget, not one per canvas;
// any other anonymous viewer is charged to the canvas. Every field comes from an
// authenticated credential or from the canvas's own record.
func (g frameGrant) principal() string {
	switch {
	case g.claims.Account != "":
		return "sub:" + strconv.Quote(g.claims.Account)
	case g.claims.Subject != "":
		return "sub:" + strconv.Quote(g.claims.Subject)
	case g.sessionID != "":
		return "session:" + strconv.Quote(g.sessionID)
	case g.userTokenID != "":
		return "token:" + strconv.Quote(g.userTokenID)
	case g.agent != nil:
		return "agent:" + strconv.Quote(g.agent.subject) + "," + strconv.Quote(g.agent.clientID)
	case g.claims.Admin:
		return "admin"
	case g.ownerPrincipal != "":
		return g.ownerPrincipal
	default:
		return "anon:" + strconv.Quote(g.canvasID)
	}
}

// ownerPrincipal is the principal an Accounts hub charges anonymous viewers
// of a canvas owned by owner to: the owner's account when one is recorded,
// else its address. An admin-owned or ownerless canvas has no person to
// charge, so it returns "" and its viewers stay charged per canvas -- one
// shared bucket for all of them would hold far fewer tokens than the store.
// Kept apart from the signed-in principals by its prefix.
func ownerPrincipal(owner canvas.Ref) string {
	switch {
	case owner.Subject != "":
		return "owner:sub:" + strconv.Quote(owner.Subject)
	case owner.Address == "" || isAdminOwner(owner.Address):
		return ""
	default:
		return "owner:addr:" + strconv.Quote(strings.ToLower(strings.TrimSpace(owner.Address)))
	}
}

// expired reports whether g has passed its idle window or its lifetime cap.
func (g *frameGrant) expired(now time.Time) bool {
	return now.Sub(g.lastUsed) > frameIdleTTL || now.Sub(g.created) > frameMaxLifetime
}

// mint returns a token for g: the live token already issued for the same
// viewer and canvas when there is one, otherwise a fresh one.
func (fs *frameStore) mint(g frameGrant) (string, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	now := fs.now()
	key := g.reuseKey()

	if tok, ok := fs.byKey[key]; ok {
		existing, ok := fs.grants[tok]
		live := ok && !existing.expired(now)
		if live && existing.content == g.content {
			// Refresh what the gate re-checks from THIS request, so a token
			// is never authorized on claims older than the latest shell load.
			existing.claims = g.claims
			existing.agent = g.agent
			existing.ownerPrincipal = g.ownerPrincipal
			fs.touchLocked(existing, now)
			// Charge it to whoever it now belongs to: the canvas may have
			// changed owners since the token was minted.
			if p := existing.principal(); p != existing.principalKey {
				fs.uncountLocked(existing.principalKey)
				existing.principalKey = p
				fs.counts[p]++
				if fs.counts[p] > fs.principalCap {
					fs.evictLRULocked(p)
				}
			}
			return tok, nil
		}
		if live {
			existing.created = now.Add(frameOutdatedTTL - frameMaxLifetime)
		} else {
			fs.removeLocked(tok)
		}
	}

	fs.pruneLocked(now)
	g.principalKey = g.principal()
	switch {
	case fs.counts[g.principalKey] >= fs.principalCap:
		fs.evictLRULocked(g.principalKey)
	case len(fs.grants) >= fs.capacity:
		fs.evictHeaviestLocked()
	}

	buf := make([]byte, frameTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("minting frame token: %w", err)
	}
	tok := base64.RawURLEncoding.EncodeToString(buf)
	g.created = now
	fs.touchLocked(&g, now)
	fs.grants[tok] = &g
	fs.byKey[key] = tok
	fs.counts[g.principalKey]++
	return tok, nil
}

// lookup returns the grant behind tok when it is live and was minted for
// canvasID, sliding its idle window forward. A token for another canvas is a
// miss, never a partial match.
func (fs *frameStore) lookup(tok, canvasID string) (frameGrant, bool) {
	if len(tok) != frameTokenLen {
		return frameGrant{}, false
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	g, ok := fs.grants[tok]
	if !ok {
		return frameGrant{}, false
	}
	now := fs.now()
	if g.expired(now) {
		fs.removeLocked(tok)
		return frameGrant{}, false
	}
	if g.canvasID != canvasID {
		return frameGrant{}, false
	}
	fs.touchLocked(g, now)
	return *g, true
}

// dropCanvas removes every token of canvasID and returns how many there were.
func (fs *frameStore) dropCanvas(canvasID string) int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	n := 0
	for tok, g := range fs.grants {
		if g.canvasID == canvasID {
			fs.removeLocked(tok)
			n++
		}
	}
	return n
}

// canvases returns the ids that have a token.
func (fs *frameStore) canvases() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	ids := map[string]struct{}{}
	for _, g := range fs.grants {
		ids[g.canvasID] = struct{}{}
	}
	return slices.Collect(maps.Keys(ids))
}

func (fs *frameStore) removeLocked(tok string) {
	if g, ok := fs.grants[tok]; ok {
		if fs.byKey[g.reuseKey()] == tok {
			delete(fs.byKey, g.reuseKey())
		}
		delete(fs.grants, tok)
		fs.uncountLocked(g.principalKey)
	}
}

// uncountLocked drops one entry from principal's count.
func (fs *frameStore) uncountLocked(principal string) {
	if fs.counts[principal]--; fs.counts[principal] <= 0 {
		delete(fs.counts, principal)
	}
}

func (fs *frameStore) pruneLocked(now time.Time) {
	for tok, g := range fs.grants {
		if g.expired(now) {
			fs.removeLocked(tok)
		}
	}
}

// evictHeaviestLocked removes the least-recently-used entry among the
// principals holding the most entries. When several tie -- every principal
// holding one entry, say -- the stalest of their entries goes (staler: by
// lastUsed, then by use order), never one picked by map order, so a light
// viewer's fresh token outlives stale ones.
func (fs *frameStore) evictHeaviestLocked() {
	most := 0
	for _, n := range fs.counts {
		most = max(most, n)
	}
	var oldest string
	for tok, g := range fs.grants {
		if fs.counts[g.principalKey] != most {
			continue
		}
		if oldest == "" || g.staler(fs.grants[oldest]) {
			oldest = tok
		}
	}
	if oldest != "" {
		fs.removeLocked(oldest)
	}
}

// evictLRULocked removes principal's least-recently-used entry.
func (fs *frameStore) evictLRULocked(principal string) {
	var oldest string
	for tok, g := range fs.grants {
		if g.principalKey != principal {
			continue
		}
		if oldest == "" || g.staler(fs.grants[oldest]) {
			oldest = tok
		}
	}
	if oldest != "" {
		fs.removeLocked(oldest)
	}
}

// framePathParts reports whether p addresses the framed-canvas route,
// /c/{id}/__raw/{token}/{rest...}, returning the canvas id and the token
// segment. isFrame is true for ANY path with that /c/{id}/__raw/<segment>/
// shape, whether or not the segment is a well-formed token: the gates treat
// the whole family as token-only, so a malformed token is a refusal rather
// than a fall-through to cookie auth. That includes an empty one: "__raw/%2Fx/"
// is "__raw//x/" here but reaches the frame route as the token "/x". The bare /c/{id}/__raw/ (no token
// segment) is not a frame path -- it is the pre-token URL, redirected to the
// shell.
func framePathParts(p string) (id, tok string, isFrame bool) {
	rest, ok := strings.CutPrefix(p, "/c/")
	if !ok {
		return "", "", false
	}
	id, rest, ok = strings.Cut(rest, "/")
	if !ok || canvas.ValidateID(id) != nil {
		return "", "", false
	}
	rest, ok = strings.CutPrefix(rest, framePathSegment+"/")
	if !ok {
		return "", "", false
	}
	tok, _, ok = strings.Cut(rest, "/")
	if !ok {
		return "", "", false
	}
	return id, tok, true
}

// mintFrameToken issues the frame token the shell embeds in its iframe URL,
// bound to the credential the shell request authenticated with.
// linkID must name one of the canvas's link grants (matchingLink), never be
// derived from an unmatched secret.
func (s *Server) mintFrameToken(id string, owner canvas.Ref, c identity.Claims, sessionID, userTokenID, linkID string, agent *agentActor, preview bool) (string, error) {
	return s.mintFrame(frameGrant{
		canvasID:    id,
		preview:     preview,
		claims:      c,
		sessionID:   sessionID,
		userTokenID: userTokenID,
		linkID:      linkID,
		agent:       agent,
	}, owner)
}

func (s *Server) mintFrame(g frameGrant, owner canvas.Ref) (string, error) {
	g.blocked = s.blocks(g.canvasID)
	g.preview = g.preview && g.blocked // any other canvas's is served from the page's own
	if g.blocked && g.snapshot == "" && !g.preview && s.tools != nil {
		unlock := s.lockCanvas(g.canvasID)
		content, err := s.contentMark(g.canvasID)
		unlock()
		if err != nil { // the page shows, and reads no tools
			logging.Error(logging.CategoryConfig, fmt.Errorf("minting a frame token: %w", fsCause(err)))
		}
		g.content = content
	}
	// Only an Accounts hub has owners who are distinct people. On an Open
	// hub every viewer is anonymous and most canvases are admin-owned, so
	// charging owners would fold the whole hub into one budget.
	if s.HubMode() == HubModeAccounts {
		g.ownerPrincipal = ownerPrincipal(owner)
	}
	return s.frames.mint(g)
}

// retireFrames ends every frame token of canvas id. It is called when somebody
// who could write the canvas no longer can, and when the id passes to another
// canvas. A token is checked against the viewer it was minted for, not against
// whoever presents it, and the canvas's script can read it and send it on, so
// without this a former editor could go on reading as one of the viewers.
//
// Open shells are told to reload: their frame then fails to load, and the shell
// reloads itself, which mints a new token if the viewer still has access.
func (s *Server) retireFrames(id string) {
	if s.frames.dropCanvas(id) > 0 {
		s.hub.broadcast(id)
	}
}

// retireFramesEditableBy is retireFrames for every canvas c may edit, for an
// account that is switched off. A canvas whose metadata can't be read counts,
// and so does one with a group for an Editor: c holds the groups of the last
// sign-in the hub recorded, and the account may have edited with others.
func (s *Server) retireFramesEditableBy(c identity.Claims) {
	for _, id := range s.frames.canvases() {
		owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
		groupEditor := slices.ContainsFunc(grants, func(g canvas.Grant) bool {
			return g.Kind == canvas.GrantGroup && g.EffectiveRole() == canvas.RoleEditor
		})
		if err != nil || groupEditor || c.Can(identity.Edit, ownerOrAdmin(owner), grants) {
			s.retireFrames(id)
		}
	}
}

// frameAccess reports whether tok authorizes a read of canvas id right
// now. Beyond the token being live and minted for this canvas, it re-checks
// the credential the shell was loaded with, so the frame loses access the
// moment the shell itself would:
//
//   - a session that has since signed out (or been signed out remotely);
//   - a user token that has since been revoked;
//   - an agent connection that has since been revoked (or whose registry can
//     no longer be read -- fail closed, as admitAgentConn does);
//   - an account an admin has since disabled (or an unreadable account store
//     -- fail closed, as admitAccount does), through the same accountDisabled
//     decision the gate uses;
//   - on an OIDC hub, a viewer the canvas's CURRENT owner and grants no longer
//     admit (an unshared canvas, a deleted link grant), or whose metadata can
//     no longer be read (fail closed, as serveOIDCRead does);
//   - for a saved version, on either hub mode, a viewer who may no longer edit
//     the canvas.
//
// The local daemon and a non-OIDC hub have no per-canvas visibility to
// re-check -- their read gate is the capability token / CIDR allowlist, which
// the caller still applies -- so past the credential checks a live token is
// the whole answer there. Only independently authorized browser sessions
// get the HTML element-review helper. The grant is what the token may read.
func (s *Server) frameAccess(id, tok string) (g frameGrant, allowed, review bool) {
	g, ok := s.frames.lookup(tok, id)
	if !ok {
		return g, false, false
	}
	allowed, review = s.frameGrantAccess(g)
	return g, allowed, review
}

// requestGrant is what r's own credential may be re-checked with later, for
// canvas id: a stream or an upload can outlast the credential that began it.
func (s *Server) requestGrant(r *http.Request, id, linkID string) frameGrant {
	c, dev := claimsFrom(r.Context()), deviceFrom(r.Context())
	g := frameGrant{canvasID: id, claims: c, sessionID: sessionIDFrom(r.Context()), linkID: linkID, agent: s.agentActorOf(r, c, dev)}
	if dev != nil {
		g.userTokenID = dev.ID
	}
	return g
}

// credentialLive reports whether the credential behind g is still good: not
// signed out, revoked or expired, and its account not disabled. A store that
// cannot be read counts as not. It returns the claims the credential has now.
func (s *Server) credentialLive(g frameGrant) (identity.Claims, bool) {
	if g.agent != nil {
		if ok, err := s.admitAgent(*g.agent); err != nil || !ok {
			return g.claims, false
		}
	}
	if g.sessionID != "" && !s.sessionLive(g.sessionID) {
		return g.claims, false
	}
	var userTok *device.Device
	if g.userTokenID != "" {
		if s.devices == nil {
			return g.claims, false
		}
		d, ok, err := s.devices.Active(g.userTokenID)
		if err != nil || !ok {
			return g.claims, false
		}
		userTok = &d
		if s.HubMode() == HubModeAccounts {
			current := s.withAccount(identity.Claims{Email: d.OwnerEmail}, s.deviceAccount(d))
			if current.Account == "" || current.Account != g.claims.Account {
				return g.claims, false
			}
			g.claims = current
		}
	}
	if disabled, err := s.accountDisabled(g.claims, userTok, g.sessionID != "", g.agent != nil); err != nil || disabled {
		return g.claims, false
	}
	return g.claims, true
}

func (s *Server) frameGrantAccess(g frameGrant) (allowed, review bool) {
	id := g.canvasID
	claims, live := s.credentialLive(g)
	if !live {
		return false, false
	}
	g.claims = claims
	if s.HubMode() != HubModeAccounts && g.snapshot == "" {
		return true, false
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		// Unreadable metadata admits nobody but the bare admin token, which
		// needs no owner or grant -- as at the gate.
		return g.claims.Admin, false
	}
	owner = ownerOrAdmin(owner)
	if g.snapshot != "" {
		return g.claims.Can(identity.Edit, owner, grants), false
	}
	if g.claims.Can(identity.View, owner, grants) {
		review := g.sessionID != "" && s.enabled(id, canvas.Comments) &&
			g.claims.Can(identity.ReadComments, owner, grants)
		return true, review
	}
	return g.linkID != "" && hasLinkGrant(grants, g.linkID), false
}

// hasLinkGrant reports whether grants still hold the link grant named linkID.
func hasLinkGrant(grants []canvas.Grant, linkID string) bool {
	for _, g := range grants {
		if g.Kind == canvas.GrantLink && g.LinkID == linkID {
			return true
		}
	}
	return false
}
