package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

// Canvas storage (#200): the hub API behind the shell's scrim.storage bridge.
//
//	GET    /api/canvases/{id}/data/{scope}         list the scope's keys
//	GET    /api/canvases/{id}/data/{scope}/{key}   read one value
//	PUT    /api/canvases/{id}/data/{scope}/{key}   write one value (the JSON body)
//	DELETE /api/canvases/{id}/data/{scope}/{key}   remove one value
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
//     per-canvas read check); writing needs WRITE access to the canvas --
//     CanWrite for a browser session (serveWrite's storage branch), and the
//     usual machine-plane rule for the admin push token, a user token or a
//     forwarded actor. That is the machine API: an agent can seed or read a
//     canvas's shared data with the credential it already pushes with.
//   - viewer: one private key space per signed-in viewer, keyed by the
//     session's IdP subject (`sub`), NOT its email: a subject is the IdP's
//     stable, never-reassigned id, while an email can be reused or (with an
//     IdP that lets users edit it) claimed by someone else. It is the same key
//     the account record (internal/account) uses, so the data already belongs
//     to the account when ownership moves onto `sub` (#192), and a disabled
//     account is refused by the gate (admitAccount) before it gets here. Only a
//     BROWSER SESSION has one: it is the localStorage replacement, so a
//     credential that is not a person at a browser (the admin push token, a
//     user token, a forwarded agent) is refused, and so is a viewer with no
//     principal at all (a share-link visitor, every visitor to a hub without
//     OIDC). Reading or writing it needs view access to the canvas.
//
// Storage writes do NOT take the per-canvas write lock (lockForWrite). That lock
// serializes changes to a canvas's FILES and metadata; this data is neither, and
// taking it would queue every scrim.storage.set behind a whole push or copy of
// the canvas. Instead each write re-decides its authorization under the
// canvas's DATA lock (canvasdata's per-canvas mutex, via the authorize
// callback), against the canvas's current owner, grants and existence. Canvas
// deletion removes the files first and then purges the data under that same
// data lock, so a write racing a delete either lands before the purge (and is
// purged with it) or runs its re-check after the files are gone (and is
// refused): no write can leave data behind for a later canvas with the same id.

// storageSegment is the path segment that marks a storage request under a
// canvas: /api/canvases/{id}/data/...
const storageSegment = "data"

// storageScopeOf parses a storage path, /api/canvases/{id}/data/{scope}[/{key}],
// returning the canvas id and the raw scope segment. ok is false for any path
// that is not a storage path.
func storageScopeOf(p string) (id, scope string, ok bool) {
	rest, found := strings.CutPrefix(p, "/api/canvases/")
	if !found {
		return "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || len(parts) > 4 || parts[1] != storageSegment || canvas.ValidateID(parts[0]) != nil {
		return "", "", false
	}
	return parts[0], parts[2], true
}

// pruneOrphanedCanvasData moves aside the stored data of canvases that are
// confirmed gone (see canvasdata.Store.PruneOrphans). It sweeps nothing when
// the canvases directory cannot be listed -- an unmounted or unreadable volume
// at boot must not read as "every canvas was deleted" -- and a canvas whose
// directory stat fails for any reason other than not-existing is kept.
func (s *Server) pruneOrphanedCanvasData() error {
	if _, err := os.ReadDir(s.canvasesDir); err != nil {
		return errors.New("canvas data: canvases directory unreadable; orphan sweep skipped")
	}
	return s.canvasData.PruneOrphans(func(id string) bool {
		_, err := os.Stat(canvas.Dir(s.canvasesDir, id))
		return !errors.Is(err, fs.ErrNotExist)
	})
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
	c := claimsFrom(r.Context())
	if sessionIDFrom(r.Context()) == "" || c.Subject == "" {
		if !c.Authenticated() {
			storageError(w, http.StatusUnauthorized, "login_required", "viewer storage needs a signed-in viewer")
			return canvasdata.Bucket{}, false
		}
		storageError(w, http.StatusForbidden, "viewer_unavailable", "viewer storage is only available to a signed-in browser session")
		return canvasdata.Bucket{}, false
	}
	return canvasdata.Bucket{Scope: scope, Viewer: c.Subject}, true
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
	if wait, allowed := s.storageLimiter.allow(storageRateKey(r)); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Round(time.Second)/time.Second)+1))
		storageError(w, http.StatusTooManyRequests, "rate_limited", "too many storage requests; slow down")
		return "", canvasdata.Bucket{}, false
	}
	if !canvas.Exists(s.canvasesDir, id) {
		storageError(w, http.StatusNotFound, "not_found", "canvas not found")
		return "", canvasdata.Bucket{}, false
	}
	b, ok = s.storageBucket(w, r)
	return id, b, ok
}

// handleListStorage serves GET /api/canvases/{id}/data/{scope}.
func (s *Server) handleListStorage(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.storagePrelude(w, r)
	if !ok {
		return
	}
	keys, err := s.canvasData.List(id, b)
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
	val, found, err := s.canvasData.Get(id, b, key)
	if err != nil {
		s.storageFailure(w, err)
		return
	}
	if !found {
		storageError(w, http.StatusNotFound, "key_not_found", "no value stored under that key")
		return
	}
	writeJSON(w, http.StatusOK, storageValueResponse{Key: key, Value: val})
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
	c := claimsFrom(r.Context())
	err = s.canvasData.Set(id, b, key, body, s.storageWriteCheck(r, id, b.Scope, c))
	if err != nil {
		s.storageFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteStorage serves DELETE /api/canvases/{id}/data/{scope}/{key}. It
// answers 204 whether or not the key existed.
func (s *Server) handleDeleteStorage(w http.ResponseWriter, r *http.Request) {
	id, b, ok := s.storagePrelude(w, r)
	if !ok {
		return
	}
	c := claimsFrom(r.Context())
	if _, err := s.canvasData.Delete(id, b, r.PathValue("key"), s.storageWriteCheck(r, id, b.Scope, c)); err != nil {
		s.storageFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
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
// changed, so it only ever narrows.
func (s *Server) storageWriteCheck(r *http.Request, id string, scope canvasdata.Scope, c identity.Claims) func() error {
	linkKey := linkSecretFrom(r)
	return func() error {
		if !canvas.Exists(s.canvasesDir, id) {
			return errStorageCanvasGone
		}
		owner, grants, err := canvas.GetOwnerGrants(s.metaDir, id)
		if err != nil {
			return err
		}
		owner = ownerOrAdmin(owner)
		switch scope {
		case canvasdata.Shared:
			if !identity.CanWrite(owner, c) {
				return errStorageForbidden
			}
		default:
			if !identity.CanView(owner, grants, c, linkKey) {
				return errStorageCanvasGone
			}
		}
		return nil
	}
}

// storageFailure maps a store or re-check error to its response.
func (s *Server) storageFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errStorageCanvasGone):
		storageError(w, http.StatusNotFound, "not_found", "canvas not found")
	case errors.Is(err, errStorageForbidden):
		storageError(w, http.StatusForbidden, "forbidden", "you may not write this canvas's shared data")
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
// branch. Like grant mutation and canvas deletion it is CSRF-safe because the
// session cookie is HttpOnly + SameSite=Lax: no cross-site PUT/DELETE carries
// it. And like a read, a canvas the session may not view answers 404, so a
// write never reveals that a canvas exists.
func (s *Server) serveStorageSessionWrite(w http.ResponseWriter, r *http.Request, next http.Handler, c identity.Claims, id, rawScope string) {
	scope, ok := canvasdata.ParseScope(rawScope)
	if !ok {
		storageError(w, http.StatusBadRequest, "invalid_scope", `scope must be "shared" or "viewer"`)
		return
	}
	owner, grants, err := canvas.GetOwnerGrants(s.metaDir, id)
	if err != nil {
		storageError(w, http.StatusForbidden, "forbidden", "cannot determine canvas ownership")
		return
	}
	owner = ownerOrAdmin(owner)
	if !canvas.Exists(s.canvasesDir, id) || !identity.CanView(owner, grants, c, linkSecretFrom(r)) {
		storageError(w, http.StatusNotFound, "not_found", "canvas not found")
		return
	}
	if scope == canvasdata.Shared && !identity.CanWrite(owner, c) {
		storageError(w, http.StatusForbidden, "forbidden", "you may not write this canvas's shared data")
		return
	}
	next.ServeHTTP(w, r)
}

// storageRateKey is who a storage request is rate-limited as: the principal
// when there is one, the admin push token as one caller, and otherwise the
// client address.
func storageRateKey(r *http.Request) string {
	c := claimsFrom(r.Context())
	switch {
	case c.Email != "":
		return "p:" + c.Email
	case c.Admin:
		return "admin"
	}
	if ip, err := clientIP(r); err == nil {
		return "ip:" + ip.String()
	}
	return "ip:?"
}

// Storage rate limit: a token bucket per caller. A canvas that saves on every
// keystroke or reads a dozen keys on load stays well inside it; a script
// hammering the bridge in a loop does not.
const (
	storageRateBurst   = 120
	storageRatePerSec  = 20
	storageLimiterKeys = 4096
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
