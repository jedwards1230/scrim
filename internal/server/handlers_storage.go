package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

// Canvas storage (#200): the hub API behind the shell's scrim.storage bridge.
//
//	GET    /api/canvases/{id}/data/{scope}         list the scope's keys
//	GET    /api/canvases/{id}/data/{scope}/{key}   read one value
//	PUT    /api/canvases/{id}/data/{scope}/{key}   write one value (the JSON body)
//	DELETE /api/canvases/{id}/data/{scope}/{key}   remove one value
//	DELETE /api/canvases/{id}/data/viewers         clear every viewer's scope
//
// A canvas's localStorage is a second private store per viewer, under the same
// rules as the viewer scope: see handlers_local.go.
//
// Hub-only (routes.go), like every other per-canvas machine-API route. The
// canvas itself never calls these: it runs on an opaque origin, so a request it
// made would carry no cookie and could not read the response. The SHELL page
// calls them with the viewer's own credential and relays the result into the
// frame by postMessage (shell.html.tmpl, assets/frame-storage.js).
//
// Who may do what:
//
//   - shared: anyone who may VIEW the canvas reads it (the gate's ordinary
//     per-canvas read check); writing is the owner's (and the admin push
//     token's): identity.WriteShared, checked for a browser session in
//     serveWrite's storage branch and for a device token or a forwarded actor
//     by the usual machine-plane rule. That is the machine API: an agent can
//     seed or read a canvas's shared data with the credential it already
//     pushes with.
//   - viewer: one private key space per signed-in viewer, keyed by the typed
//     principal "sub:<base64url(IdP subject)>" (viewerKey), NOT the email: a subject is the IdP's
//     stable, never-reassigned id, while an email can be reused or (with an
//     IdP that lets users edit it) claimed by someone else. It is the same key
//     the account record (internal/account) uses, so the data already belongs
//     to the account when ownership moves onto `sub` (#192), and a disabled
//     account is refused by the gate (admitAccount) before it gets here. Only a
//     BROWSER SESSION has one: it is a person's own state in a page, so a
//     credential that is not a person at a browser (the admin push token, a
//     device token, a forwarded agent) is refused, and so is a viewer with no
//     principal at all (a share-link visitor, every visitor to a hub without
//     OIDC). Reading or writing it needs view access to the canvas. It is
//     private from every other viewer -- not from the canvas's author, whose
//     script runs in the viewer's browser and can read it, nor from the hub's
//     operator.
//   - viewers (DELETE only): clears every viewer's scope without reading it,
//     so an owner whose viewers filled the canvas's viewer quota can free it.
//     The canvas's owner in a browser session, or the bare admin push token;
//     no device token or forwarded agent.
//
// Both scopes are last-write-wins unless the writer supplies a precondition.
// GET and PUT return a key-specific ETag. PUT and DELETE accept that tag in
// If-Match; PUT also accepts If-None-Match: * to create without overwriting.
//
// A viewer's scope lives exactly as long as their access. Removing a grant
// drops the scope of every viewer it leaves unable to view the canvas
// (reconcileViewerStorage), and a canvas that changes hands (transfer) or has
// its content replaced by an overwrite-copy starts with no stored data at all:
// a new author's script must not inherit data viewers gave the old one.
//
// Storage writes do NOT take the per-canvas write lock (lockForWrite). That lock
// serializes changes to a canvas's FILES and metadata; this data is neither, and
// taking it would queue every scrim.storage.set behind a whole push or copy of
// the canvas. Instead each write re-decides its authorization under the
// canvas's DATA lock (canvasdata's per-canvas mutex, via the Authorize
// callback), against the canvas's current owner, grants and existence. Every
// change that narrows access -- deletion, a grant removed, a new owner -- makes
// its metadata change first and then purges under that same data lock, so a
// write racing it either lands before the purge (and is purged with it) or runs
// its re-check after the change (and is refused): no write can leave data
// behind for someone who no longer has access.

// storageSegment is the path segment that marks a storage request under a
// canvas: /api/canvases/{id}/data/...
const storageSegment = "data"

// viewersScope is the pseudo-scope DELETE /api/canvases/{id}/data/viewers
// addresses: every viewer's scope at once.
const viewersScope = "viewers"

// storagePathOf parses a storage path, /api/canvases/{id}/data/{scope}[/{key}],
// returning the canvas id, the raw scope segment and the key ("" when the path
// has none). ok is false for any path that is not a storage path.
func storagePathOf(p string) (id, scope, key string, ok bool) {
	rest, found := strings.CutPrefix(p, "/api/canvases/")
	if !found {
		return "", "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || len(parts) > 4 || parts[1] != storageSegment || canvas.ValidateID(parts[0]) != nil {
		return "", "", "", false
	}
	if len(parts) == 4 {
		key = parts[3]
	}
	return parts[0], parts[2], key, true
}

// storageBridgeNonce is the secret a frame's storage client must present to the
// shell's bridge, derived from the frame token so the shell (which minted the
// token) and the framed HTML (served under it) agree without shared state.
//
// The bridge cannot tell documents apart by event.source: an iframe's
// contentWindow is the same WindowProxy after the frame navigates, and every
// document in a sandboxed frame has the same opaque "null" origin. So a page
// the canvas links to, loaded INTO the frame, would otherwise pass the source
// check and read and write this canvas's storage as the viewer. Only HTML the
// hub itself served under the frame URL carries the nonce, and the hub sends
// Referrer-Policy: no-referrer everywhere, so a foreign page never learns the
// frame token it is derived from.
func (s *Server) storageBridgeNonce(frameTok string) string {
	mac := hmac.New(sha256.New, s.storageBridgeKey)
	mac.Write([]byte(frameTok))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// storageHeaders marks a storage response as inert data. Stored values are
// written by canvas script, so a response must never be cached, sniffed into
// HTML, framed, or run as a document if a browser is pointed at it directly:
// nosniff pins application/json, and the CSP denies every fetch, framing, and
// gives any document an opaque sandbox. JSON encoding already escapes < > &.
func storageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; sandbox")
}

// storageError is the JSON error body every storage response carries: a human
// message plus a stable code the shell relays to the canvas.
func storageError(w http.ResponseWriter, status int, code, msg string) {
	storageHeaders(w)
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// storageBucket resolves the bucket a storage request addresses, writing the
// refusal itself when there is none.
func (s *Server) storageBucket(w http.ResponseWriter, r *http.Request) (canvasdata.Bucket, bool) {
	scope, ok := canvasdata.ParseScope(r.PathValue("scope"))
	if !ok {
		storageError(w, http.StatusBadRequest, "invalid_scope", `scope must be "shared" or "viewer"`)
		return canvasdata.Bucket{}, false
	}
	if scope == canvasdata.Shared {
		return canvasdata.Bucket{Scope: scope}, true
	}
	viewer, ok := s.storageViewer(w, r)
	return canvasdata.Bucket{Scope: scope, Viewer: viewer}, ok
}

// storageViewer names whose private data a request may reach, writing the
// refusal itself when it is nobody's.
func (s *Server) storageViewer(w http.ResponseWriter, r *http.Request) (string, bool) {
	c := claimsFrom(r.Context())
	if sessionIDFrom(r.Context()) == "" || c.Subject == "" {
		if !c.Authenticated() {
			storageError(w, http.StatusUnauthorized, "login_required", "viewer storage needs a signed-in viewer")
			return "", false
		}
		storageError(w, http.StatusForbidden, "viewer_unavailable", "viewer storage is only available to a signed-in browser session")
		return "", false
	}
	return viewerKey(c), true
}

// viewerKey is the typed key a session's viewer scope is stored under:
// "sub:" and the IdP subject, base64url-encoded without padding. Typed so
// principals that are not an IdP subject (#188) get their own namespace;
// encoded because a subject may hold any character (a space, non-ASCII) and
// the store's key grammar stays narrow rather than widening to match.
func viewerKey(c identity.Claims) string {
	return viewerKeyPrefix + base64.RawURLEncoding.EncodeToString([]byte(c.Subject))
}

// viewerKeyPrefix is the kind of a viewer key that names an IdP subject.
const viewerKeyPrefix = "sub:"

// viewerSubject is viewerKey's inverse: the IdP subject a viewer key names,
// or false for a key of another kind or a malformed one.
func viewerSubject(viewer string) (string, bool) {
	enc, ok := strings.CutPrefix(viewer, viewerKeyPrefix)
	if !ok {
		return "", false
	}
	sub, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil || len(sub) == 0 {
		return "", false
	}
	return string(sub), true
}

// storagePrelude runs the checks every storage handler shares: a valid id, a
// canvas that exists, the rate limit, and a bucket. ok=false means the response
// has been written.
func (s *Server) storagePrelude(w http.ResponseWriter, r *http.Request) (id string, b canvasdata.Bucket, ok bool) {
	storageHeaders(w)
	id = r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		storageError(w, http.StatusBadRequest, "invalid_id", "invalid canvas id")
		return "", canvasdata.Bucket{}, false
	}
	if !s.storageRateAllowed(w, r, id, false) || !s.storageCanvasExists(w, id) {
		return "", canvasdata.Bucket{}, false
	}
	b, ok = s.storageBucket(w, r)
	if ok && b.Scope == canvasdata.Viewer && !s.framesBlocked(r, id) {
		refuseStale(w)
		return "", canvasdata.Bucket{}, false
	}
	return id, b, ok
}

func refuseStale(w http.ResponseWriter) {
	storageError(w, http.StatusConflict, errPageChanged.code, errPageChanged.msg)
}

// storageRateAllowed spends one request from the canvas's rate limits,
// writing the 429 itself when one is empty. Every caller spends from their
// own bucket on the canvas -- keyed on the PERSON (storagePrincipal), so one
// person's devices, agents and browser share one -- and signed-in callers
// also from the canvas-wide bucket, which bounds a crowd. Not from that one:
//
//   - anonymous callers: they are already ONE caller with one bucket, which is
//     their whole share, so a share-link visitor looping on the bridge can
//     drain only the anonymous bucket, never the pool signed-in viewers use;
//   - the bare admin token, the canvas's writers (its owner, the admin), and
//     the viewer purge: recovery must work while viewers are hammering the
//     canvas, and a writer is trusted with the canvas already.
func (s *Server) storageRateAllowed(w http.ResponseWriter, r *http.Request, id string, purge bool) bool {
	who := s.storagePrincipal(r)
	wait, allowed := s.storageLimiter.allow(who + "|" + id)
	if allowed && who != storageAnon && !purge && !s.storageWriter(r, id) {
		wait, allowed = s.storageCanvasLimiter.allow(id)
	}
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Round(time.Second)/time.Second)+1))
		storageError(w, http.StatusTooManyRequests, "rate_limited", "too many storage requests; slow down")
	}
	return allowed
}

// storageWriter reports whether the caller may write canvas id -- the admin
// token, or its owner -- for the rate limit only. Any doubt (unreadable
// metadata) is "no", which just means the canvas-wide bucket applies.
func (s *Server) storageWriter(r *http.Request, id string) bool {
	c := claimsFrom(r.Context())
	if c.Admin {
		return true
	}
	if !c.Authenticated() {
		return false
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	return err == nil && c.Can(identity.WriteShared, ownerOrAdmin(owner), grants)
}

// storageCanvasExists writes the 404 itself when canvas id does not exist.
func (s *Server) storageCanvasExists(w http.ResponseWriter, id string) bool {
	if !canvas.Exists(s.canvasesDir, id) {
		storageError(w, http.StatusNotFound, "not_found", "canvas not found")
		return false
	}
	return true
}

// handleListStorage serves GET /api/canvases/{id}/data/{scope}.
func (s *Server) handleListStorage(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.storagePrelude(w, r)
	if !ok {
		return
	}
	keys, err := s.canvasData.Bind(id, b).List()
	if err != nil {
		s.storageFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, storageListResponse{Scope: string(b.Scope), Keys: keys})
}

// storageListResponse is GET /api/canvases/{id}/data/{scope}'s body.
type storageListResponse struct {
	Scope string               `json:"scope"`
	Keys  []canvasdata.KeyInfo `json:"keys"`
}

// storageValueResponse is GET /api/canvases/{id}/data/{scope}/{key}'s body.
type storageValueResponse struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

// handleGetStorage serves GET /api/canvases/{id}/data/{scope}/{key}.
func (s *Server) handleGetStorage(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.storagePrelude(w, r)
	if !ok {
		return
	}
	key := r.PathValue("key")
	val, found, err := s.canvasData.Bind(id, b).Get(key)
	if err != nil {
		s.storageFailure(w, err)
		return
	}
	if !found {
		storageError(w, http.StatusNotFound, "key_not_found", "no value stored under that key")
		return
	}
	setVersionHeader(w, val.Version)
	writeJSON(w, http.StatusOK, storageValueResponse{Key: key, Value: val.RawMessage})
}

// handlePutStorage serves PUT /api/canvases/{id}/data/{scope}/{key}. The body is
// the value itself, any JSON document up to canvasdata.MaxValueBytes.
func (s *Server) handlePutStorage(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.storagePrelude(w, r)
	if !ok {
		return
	}
	key := r.PathValue("key")
	if err := canvasdata.ValidateKey(key); err != nil {
		s.storageFailure(w, err)
		return
	}
	opts, ok := s.storageWriteOptions(w, r, id, b.Scope)
	if !ok {
		return
	}
	// Read one byte past the cap so an oversized body is told apart from one
	// that compacts to fit; the store re-checks the compact size.
	body, err := io.ReadAll(io.LimitReader(r.Body, canvasdata.MaxValueBytes+1))
	if err != nil {
		storageError(w, http.StatusBadRequest, "invalid_value", "could not read the request body")
		return
	}
	if len(body) > canvasdata.MaxValueBytes {
		s.storageFailure(w, canvasdata.ErrValueTooLarge)
		return
	}
	version, err := s.canvasData.Bind(id, b).Set(key, body, opts)
	if err != nil {
		s.storageFailure(w, err)
		return
	}
	if b.Scope == canvasdata.Shared {
		s.hub.notifyCanvasData(id, false)
	}
	setVersionHeader(w, version)
	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteStorage serves DELETE /api/canvases/{id}/data/{scope}/{key}. It
// answers 204 even on a miss unless the caller required a matching version.
func (s *Server) handleDeleteStorage(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.storagePrelude(w, r)
	if !ok {
		return
	}
	opts, ok := s.storageWriteOptions(w, r, id, b.Scope)
	if !ok {
		return
	}
	removed, err := s.canvasData.Bind(id, b).Delete(r.PathValue("key"), opts)
	if err != nil {
		s.storageFailure(w, err)
		return
	}
	if removed && b.Scope == canvasdata.Shared {
		s.hub.notifyCanvasData(id, false)
	}
	w.WriteHeader(http.StatusNoContent)
}

// Exactly one strong entity tag from the provider's token alphabet. A stale
// but well-formed token is the provider's decision under lock, not a 400.
var storageTag = regexp.MustCompile(`^"[A-Za-z0-9_-]{1,128}"$`)

func (s *Server) storageWriteOptions(w http.ResponseWriter, r *http.Request, id string, scope canvasdata.Scope) (canvasdata.WriteOptions, bool) {
	opts, ok := parseStorageConditions(w, r)
	if ok {
		opts.Authorize = s.storageWriteCheck(r, id, scope, claimsFrom(r.Context()))
	}
	return opts, ok
}

func parseStorageConditions(w http.ResponseWriter, r *http.Request) (canvasdata.WriteOptions, bool) {
	var opts canvasdata.WriteOptions
	match, none := r.Header.Values("If-Match"), r.Header.Values("If-None-Match")
	switch {
	case len(match) == 0 && len(none) == 0:
		// Unconditional.
	case len(match) == 1 && len(none) == 0 && storageTag.MatchString(match[0]):
		opts.IfMatch = match[0][1 : len(match[0])-1]
	case r.Method == http.MethodPut && len(none) == 1 && len(match) == 0 && none[0] == "*":
		opts.CreateOnly = true
	default:
		storageError(w, http.StatusBadRequest, "invalid_precondition", "use one strong ETag in If-Match, or If-None-Match: * on PUT")
		return opts, false
	}
	return opts, true
}

// Sentinels the under-lock re-check returns, mapped by storageFailure.
var (
	errStorageCanvasGone = errors.New("canvas not found")
	errStorageForbidden  = errors.New("forbidden")
)

// storageWriteCheck returns the re-authorization a storage write runs under the
// canvas's data lock (see the comment at the top of this file): the canvas must
// still exist, and the caller must still have the access the gate granted --
// write access for shared, view access for viewer -- against the canvas's
// CURRENT owner and grants. It decides exactly as the gate did when nothing
// changed, so it only ever narrows. For a viewer whose only access is the share
// link they presented, it names that link, so the store can record it.
func (s *Server) storageWriteCheck(r *http.Request, id string, scope canvasdata.Scope, c identity.Claims) canvasdata.Authorize {
	linkKey := linkSecretFrom(r)
	return func() (string, error) {
		if _, live := s.credentialLive(s.requestGrant(r, id, "")); !live {
			return "", errStorageForbidden
		}
		if !canvas.Exists(s.canvasesDir, id) {
			return "", errStorageCanvasGone
		}
		owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err != nil {
			return "", err
		}
		owner = ownerOrAdmin(owner)
		if scope == canvasdata.Shared {
			if !c.Can(identity.WriteShared, owner, grants) {
				return "", errStorageForbidden
			}
			return "", nil
		}
		if c.Can(identity.View, owner, grants) {
			return "", nil
		}
		if link := matchingLink(grants, linkKey); link != "" {
			return link, nil
		}
		return "", errStorageCanvasGone
	}
}

// matchingLink returns the id of the link grant secret opens, or "".
func matchingLink(grants []canvas.Grant, secret string) string {
	if secret == "" {
		return ""
	}
	presenter := identity.Claims{}.WithLink(secret)
	for _, g := range grants {
		if g.Kind == canvas.GrantLink && g.LinkID != "" && presenter.Can(identity.View, canvas.Ref{}, []canvas.Grant{g}) {
			return g.LinkID
		}
	}
	return ""
}

// storageFailure maps a store or re-check error to its response.
func (s *Server) storageFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errStorageCanvasGone):
		storageError(w, http.StatusNotFound, "not_found", "canvas not found")
	case errors.Is(err, errStorageForbidden):
		storageError(w, http.StatusForbidden, "forbidden", "you may not write this canvas's shared data")
	case errors.Is(err, canvasdata.ErrPrecondition):
		storageError(w, http.StatusPreconditionFailed, "precondition_failed", "the key no longer meets the precondition; read it again before retrying")
	case errors.Is(err, canvasdata.ErrInvalidKey):
		storageError(w, http.StatusBadRequest, "invalid_key", err.Error())
	case errors.Is(err, canvasdata.ErrInvalidScope):
		storageError(w, http.StatusBadRequest, "invalid_scope", err.Error())
	case errors.Is(err, canvasdata.ErrInvalidValue):
		storageError(w, http.StatusBadRequest, "invalid_value", "the value must be a JSON document")
	case errors.Is(err, canvasdata.ErrValueTooLarge):
		storageError(w, http.StatusRequestEntityTooLarge, "value_too_large",
			"a value may be at most "+strconv.Itoa(canvasdata.MaxValueBytes)+" bytes")
	case errors.Is(err, canvasdata.ErrQuota):
		storageError(w, http.StatusRequestEntityTooLarge, "quota_exceeded", err.Error())
	case canvasdata.IsUnavailable(err):
		// Fail closed: this canvas's data file is unreadable. Logged once per
		// request with no id or path; the response names nothing either.
		logging.Error(logging.CategoryConfig, err)
		storageError(w, http.StatusServiceUnavailable, "storage_unavailable", "this canvas's stored data cannot be read")
	default:
		logging.Error(logging.CategoryConfig, errors.New("canvas data: storage request failed"))
		storageError(w, http.StatusInternalServerError, "internal", "storage request failed")
	}
}

// serveStorageSessionWrite authorizes a storage write (PUT/DELETE under
// /api/canvases/{id}/data/) from a browser session -- serveWrite's storage
// branch. Like a read, a canvas the session may not view answers 404, so a
// write never reveals that a canvas exists.
//
// serveWrite has already required the write to come from this hub's own
// origin (sameOrigin), as it does for every session-plane write.
func (s *Server) serveStorageSessionWrite(w http.ResponseWriter, r *http.Request, next http.Handler, c identity.Claims, id, rawScope, key string) {
	purge := rawScope == viewersScope && key == "" && r.Method == http.MethodDelete
	local := rawScope == localScope && key == "" && r.Method == http.MethodPost
	scope, ok := canvasdata.ParseScope(rawScope)
	if !ok && !purge && !local {
		storageError(w, http.StatusBadRequest, "invalid_scope", `scope must be "shared" or "viewer"`)
		return
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		storageError(w, http.StatusForbidden, "forbidden", "cannot determine canvas ownership")
		return
	}
	owner = ownerOrAdmin(owner)
	if !canvas.Exists(s.canvasesDir, id) || !c.WithLink(linkSecretFrom(r)).Can(identity.View, owner, grants) {
		storageError(w, http.StatusNotFound, "not_found", "canvas not found")
		return
	}
	if (purge && !c.Can(identity.Manage, owner, grants)) ||
		(scope == canvasdata.Shared && !c.Can(identity.WriteShared, owner, grants)) {
		storageError(w, http.StatusForbidden, "forbidden", "you may not write this canvas's shared data")
		return
	}
	// What a page with tools read must not end up where its author reads it.
	if scope == canvasdata.Shared && s.blocks(id) {
		storageError(w, http.StatusForbidden, "forbidden", "a page that reads tools can't write shared data")
		return
	}
	next.ServeHTTP(w, r)
}

// sameOrigin reports whether a cookie-authenticated write provably comes from
// this hub's own origin: Fetch Metadata says so, or -- from a browser too old
// to send it -- an Origin header naming this hub's origin does, scheme, host
// and port alike. A request carrying neither is refused (fail closed): every
// browser that runs the shell sends at least one of them on a fetch() PUT or
// DELETE, and on a same-origin form POST.
func (s *Server) sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin"
	}
	origin := canonicalOrigin(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	want := s.publicOrigin
	if want == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		want = canonicalOrigin(scheme + "://" + r.Host)
	}
	return want != "" && origin == want
}

// canonicalOrigin reduces an absolute http(s) URL to scheme://host:port,
// lowercased and with the scheme's default port made explicit, so two
// spellings of one origin compare equal. Anything else -- "null", a relative
// or opaque URL, another scheme -- is "".
func canonicalOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	switch {
	case scheme == "https" && port == "":
		port = "443"
	case scheme == "http" && port == "":
		port = "80"
	case scheme != "https" && scheme != "http":
		return ""
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// handlePurgeViewerStorage serves DELETE /api/canvases/{id}/data/viewers: it
// clears every viewer's scope of the canvas, leaving shared, and never returns
// what was in them. Allowed to the canvas's owner in a browser session and to
// the bare admin push token -- not to a device token or a forwarded agent, which
// act for a person on the machine plane and have no business erasing other
// people's data in bulk. Answers 204 whether or not there was any.
func (s *Server) handlePurgeViewerStorage(w http.ResponseWriter, r *http.Request) {
	storageHeaders(w)
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		storageError(w, http.StatusBadRequest, "invalid_id", "invalid canvas id")
		return
	}
	if !s.storageRateAllowed(w, r, id, true) || !s.storageCanvasExists(w, id) {
		return
	}
	c := claimsFrom(r.Context())
	session := sessionIDFrom(r.Context()) != "" && deviceFrom(r.Context()) == nil && !c.Admin
	if !c.Admin && !session {
		storageError(w, http.StatusForbidden, "forbidden", "only the canvas's owner, signed in, or the hub's admin token may clear viewer storage")
		return
	}
	err := s.canvasData.PurgeViewers(id, func() error {
		if _, live := s.credentialLive(s.requestGrant(r, id, "")); !live {
			return errStorageForbidden
		}
		if !canvas.Exists(s.canvasesDir, id) {
			return errStorageCanvasGone
		}
		owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err != nil {
			return err
		}
		if !c.Can(identity.Manage, ownerOrAdmin(owner), grants) {
			return errStorageForbidden
		}
		return nil
	})
	if err != nil {
		s.storageFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// reconcileViewerStorage drops the stored scope of every viewer of canvas id
// who can no longer view it, after its grants shrank. A viewer is kept while
// they can view the canvas on their account's current identity (owner, user,
// group or everyone grant) or while a share link their writes came through
// still exists. The account record is read for that identity; a viewer with no
// record left is dropped. The caller holds id's write lock, after committing
// the grant change, so a racing write re-checks against the new grants.
//
// Dropping data needs a positive "no longer has access", never the absence of
// an answer: when the canvas's owner and grants cannot be read
// (canvas.LoadOwnerGrants, unlike GetOwnerGrants, reports an unreadable or
// corrupt metadata file), or the account store is failing, nothing is dropped
// and the error is returned.
func (s *Server) reconcileViewerStorage(id string) error {
	if s.canvasData == nil {
		return nil
	}
	if s.accounts != nil {
		if err := s.accounts.Err(); err != nil {
			return err
		}
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		return err
	}
	owner = ownerOrAdmin(owner)
	return s.canvasData.ReconcileViewers(id, func(viewer string, links []string) bool {
		for _, l := range links {
			for _, g := range grants {
				if g.Kind == canvas.GrantLink && g.LinkID == l {
					return true
				}
			}
		}
		sub, ok := viewerSubject(viewer)
		if !ok || s.accounts == nil {
			return false
		}
		rec, found, err := s.accounts.Lookup(sub)
		if err != nil || !found {
			return false
		}
		// The claims the viewer's browser session resolves to (resolveClaims):
		// matched on the account, never on its current email.
		c := s.withAccount(identity.Claims{Subject: rec.Subject, Email: rec.Email, Groups: rec.Groups}, rec.Subject)
		return c.Can(identity.View, owner, grants)
	})
}

// clearForCreate makes sure a canvas about to be created as id inherits
// nothing a deleted canvas left under the id: its stored data is moved aside
// and, on a hub, its snapshots are removed. It answers 500 itself (and returns
// false) when either cannot be cleared: the create must not go ahead, or the
// new canvas -- quite possibly someone else's -- would inherit them. The
// caller holds id's write lock and has seen no canvas directory for id.
//
// A canvas a change moved aside and never put back (putBackSetAside) is put
// back first, and the create answers 409: the id is a canvas again, so the
// caller retries against it rather than creating over it.
//
// A metadata record that still names an owner, unmarked and with no files
// moved aside, means the canvas is stranded, not deleted: its directory went
// missing while no delete ran. Only someone who may write it gets here
// (canIfExists), and the create keeps that owner (CreateStrict; a copy,
// CopyMetaKeepOwner), so it keeps the canvas's data and history too; clearing
// them would destroy the owner's only copy. A record a delete marked is the
// delete's leftovers, which are wiped.
// A no-op on the default daemon, which has no store and keeps snapshots.
func (s *Server) clearForCreate(w http.ResponseWriter, id string) bool {
	if !s.isHub() {
		return true
	}
	// Only a directory stat says is absent counts: one that cannot be
	// inspected may be a live canvas, whose history and data stay.
	if gone, err := canvas.Gone(s.canvasesDir, id); err != nil || !gone {
		if err != nil {
			logging.Error(logging.CategoryConfig, fmt.Errorf("create canvas: %w", fsCause(err)))
			writeJSONError(w, http.StatusInternalServerError, "failed to check the canvas directory")
			return false
		}
		return true
	}
	switch restored, ok := s.putBackSetAside(w, id); {
	case !ok:
		return false
	case restored:
		writeJSONError(w, http.StatusConflict, "the canvas was put back after a change to it was interrupted; retry")
		return false
	}
	s.endPageTools(ofCanvas(id)) // of a canvas removed on disk
	owner, _, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("create canvas: %w: %w", canvas.ErrMetaUnreadable, fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas owner")
		return false
	}
	deleting, err := canvas.Deleting(s.metaDir, id)
	if err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("create canvas: %w: %w", canvas.ErrMetaUnreadable, fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas owner")
		return false
	}
	if owner.Address != "" && !deleting {
		// Stranded: keep the snapshots and the stored data. Only the recorded
		// owner or the admin token can get here (canIfExists), and the
		// canvas keeps that owner, so its data stays with the same principal
		// -- unlike an overwrite by someone else, which purges it.
		return true
	}
	// No record at all (anyone gets here), an ownerless one (the admin's:
	// only the admin gets here) or a record a failed delete marked (only its
	// owner gets here) means deleted, not stranded: whatever is left under
	// the id is wiped rather than handed to the new creator: stored data,
	// snapshots, and the record itself (its grants and previous owner).
	if s.canvasData != nil {
		if err := s.canvasData.ClearForCreate(id); err != nil {
			logging.Error(logging.CategoryConfig, fmt.Errorf("create canvas: clearing stored data left under the id: %w", fsCause(err)))
			writeJSONError(w, http.StatusInternalServerError, "clearing stored data left under this canvas id failed")
			return false
		}
	}
	if err := canvas.RemoveTombstones(s.canvasesDir, id); err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("create canvas: removing files a delete left under the id: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "clearing files left under this canvas id failed")
		return false
	}
	if err := snapshot.DeleteAll(s.cfg.VersionsDir(), id, logTombstoneError); err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("create canvas: removing snapshots left under the id: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "clearing snapshots left under this canvas id failed")
		return false
	}
	if err := s.removeComments(id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "clearing comments left under this canvas id failed")
		return false
	}
	if err := canvas.Delete(s.canvasesDir, s.metaDir, id); err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("create canvas: removing the record left under the id: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "clearing the record left under this canvas id failed")
		return false
	}
	// Tokens are normally gone with the delete; a canvas removed on disk leaves
	// them.
	s.retireFrames(id)
	return true
}

// putBackSetAside puts back canvas id's directory when a change to it was
// interrupted: a push, overwrite copy or revert moved it aside
// (canvas.MoveAside) and then could neither land the new one nor move it back,
// or crashed between the two; or a delete moved it aside and could neither
// mark the record nor move it back. Either way the record is not marked as
// deleting, so no delete took effect, and the newest tombstone holds the
// canvas as it was; it is renamed back into place. A marked record is a
// delete in progress instead, and its tombstones are left for the delete's
// retry or the next create to remove (finishDelete, clearForCreate). Older
// tombstones are superseded copies, removed by the next swap or delete.
//
// It reports whether it put a canvas back; when ok is false it has answered
// 500. The caller holds id's write lock and has seen no canvas directory for
// id; canIfExists already limited it to the record's owner, or the
// admin when there is none.
func (s *Server) putBackSetAside(w http.ResponseWriter, id string) (restored, ok bool) {
	deleting, err := canvas.Deleting(s.metaDir, id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("put back canvas: %w: %w", canvas.ErrMetaUnreadable, fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas owner")
		return false, false
	}
	if deleting {
		return false, true
	}
	tomb, err := canvas.NewestTombstone(s.canvasesDir, id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("put back canvas: listing canvases: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "failed to check the canvas directory")
		return false, false
	}
	if tomb == "" {
		return false, true
	}
	if err := putCanvasBack(tomb, canvas.Dir(s.canvasesDir, id)); err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("put back canvas: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "putting back a canvas an interrupted change moved aside failed")
		return false, false
	}
	return true, true
}

// logTombstoneError logs a deleted canvas history that snapshot.DeleteAll
// moved out of reach but could not remove: its cause only, like every other
// file error here (fsCause).
func logTombstoneError(err error) {
	logging.Error(logging.CategoryConfig, fmt.Errorf("snapshots: removing a deleted history: %w", fsCause(err)))
}

// fsCause reduces an error from reading or removing a canvas's files to its
// cause (permission denied, read-only file system, not valid JSON), dropping
// the path and canvas id the wrapping messages carry, and the byte of content
// a JSON syntax error quotes: logging never records any of them, so the line
// says what failed and why, not where.
func fsCause(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err
	}
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return errors.New("not valid JSON")
	}
	return errors.New("cause withheld")
}

// storageAnon is the one rate-limit identity every anonymous caller shares.
const storageAnon = "anon"

// errResponded is returned by a change passed to withStorageHeld that has
// already written its own response.
var errResponded = errors.New("response written")

// noData is the held handle on a server without storage.
type noData struct{}

func (noData) Purge() error { return nil }
func (noData) FailClosed()  {}

// withStorageHeld runs fn -- a canvas changing hands or content -- with canvas
// id's data lock held throughout (#200). Every change of an existing canvas's
// owner or content (a transfer, an overwrite copy) runs under it, so fn decides on state no
// other such change can move, and purges only once it knows its change goes
// ahead: a change that loses its race purges nothing. A storage request racing
// fn waits, then re-checks against the result. A purge that fails leaves the
// data as it was, and fn must then abort or undo its change. It returns fn's
// error, logging a failed purge.
func (s *Server) withStorageHeld(id string, fn func(canvasdata.Held) error) error {
	if s.canvasData == nil {
		return fn(noData{})
	}
	err := s.canvasData.Hold(id, fn)
	if canvasdata.IsPurgeFailed(err) {
		logging.Error(logging.CategoryConfig, fmt.Errorf("purging stored data: %w", fsCause(err)))
	}
	return err
}

// storagePrincipal is who a storage request is rate-limited as: the PERSON,
// not the credential (#202 review), so minting more devices buys no more
// requests. On an Accounts hub that is the account the credential acts as
// ("sub:<subject>": a browser session, its devices and its agents together);
// on an Open hub, which has no accounts, a device keys on its email and a
// forwarded actor on its subject. The admin push token is "admin".
// Every anonymous caller (a share-link visitor, a visitor to a hub without
// OIDC) is ONE caller, deliberately not told apart by client address: behind a
// reverse proxy every request has the proxy's address, and an address is cheap
// to vary anyway.
func (s *Server) storagePrincipal(r *http.Request) string {
	c := claimsFrom(r.Context())
	switch tok := deviceFrom(r.Context()); {
	case c.Admin:
		return "admin"
	case s.HubMode() == HubModeAccounts:
		if c.Account != "" {
			return "sub:" + c.Account
		}
	case tok != nil:
		return "email:" + account.NormalizeEmail(tok.OwnerEmail)
	case s.hasValidAttestor(r):
		// The gate admits the attestor only with a complete actor, so the
		// subject is always there.
		return "sub:" + c.Subject
	}
	return storageAnon
}

// Storage rate limits: a token bucket per (caller, canvas), and one per canvas
// across every caller. A canvas that saves on every keystroke or reads a dozen
// keys on load stays well inside both; a script hammering the bridge in a loop
// does not, and neither do many callers (or one anonymous crowd) at once.
const (
	storageRateBurst    = 120
	storageRatePerSec   = 20
	storageCanvasBurst  = 600
	storageCanvasPerSec = 100
	storageLimiterKeys  = 4096
)

// rateLimiter is a per-key token bucket. Safe for concurrent use.
type rateLimiter struct {
	mu      sync.Mutex
	burst   float64
	perSec  float64
	maxKeys int
	buckets map[string]*tokenBucket
	now     func() time.Time
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(burst, perSec float64, maxKeys int) *rateLimiter {
	return &rateLimiter{
		burst:   burst,
		perSec:  perSec,
		maxKeys: maxKeys,
		buckets: make(map[string]*tokenBucket),
		now:     time.Now,
	}
}

// allow spends one token for key, reporting whether there was one and, when
// there was not, how long until there will be.
func (l *rateLimiter) allow(key string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxKeys {
			l.pruneLocked(now)
		}
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * l.perSec
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	if b.tokens < 1 {
		return time.Duration((1 - b.tokens) / l.perSec * float64(time.Second)), false
	}
	b.tokens--
	return 0, true
}

// pruneLocked drops every bucket that has refilled completely (it would start
// full again anyway), and if that frees nothing, the stalest one, so the map
// stays bounded under a flood of distinct callers.
func (l *rateLimiter) pruneLocked(now time.Time) {
	var stalest string
	var stalestAt time.Time
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.perSec >= l.burst {
			delete(l.buckets, k)
			continue
		}
		if stalest == "" || b.last.Before(stalestAt) {
			stalest, stalestAt = k, b.last
		}
	}
	if len(l.buckets) >= l.maxKeys && stalest != "" {
		delete(l.buckets, stalest)
	}
}
