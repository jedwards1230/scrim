package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/hubconn"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

// Hub connections: the API behind the shell's scrim.connections bridge. A
// connection (internal/hubconn) is an HTTP service the operator lets ONE
// canvas's owner reach from that canvas; the hub holds the service's token.
//
//	GET      /api/canvases/{id}/connections                   list the names
//	GET|POST /api/canvases/{id}/connections/{name}/{path...}  forward a request
//
// Registered only on a hub started with a connections file, which has to be an
// Accounts hub (NewHub). As with canvas storage, the canvas itself never calls
// these: the shell does, and relays the answer into the frame.
//
// One rule decides who may use a connection, for both methods: the canvas's
// current owner, signed in to a browser session, on this hub's own pages, while
// that same account holds the address the operator configured. So a transferred
// canvas, or somebody else's new one under a deleted id, never gets it. The
// admin push token, a device token, a forwarded agent, a grantee and a share
// link are all refused. So is everyone while somebody else may edit the canvas:
// an Editor writes script that runs in the owner's page, with the owner's
// connections. Only current grants count, so a removed Editor's script is the
// owner's to find (docs/threat-model.md).
//
// What this does not prove is a person's intent: the canvas's own script can
// send any allowed request while its owner has the page open.

// connectionsSegment marks a connection request under a canvas.
const connectionsSegment = "connections"

// relayedHeader marks an answer the service gave, so the shell can tell it from
// one of the hub's own refusals with the same status.
const relayedHeader = "X-Scrim-Connection"

// Limits on a request's query, checked before it is re-encoded for the service.
const (
	maxConnectionQueryBytes  = 2048
	maxConnectionQueryParams = 32
)

// Connection rate limit: a token bucket per (owner, canvas), like storage's.
const (
	connectionRateBurst  = 120
	connectionRatePerSec = 20
)

// isConnectionPath reports whether p is, or tries to be, a connection request.
// It reads the decoded path, so an encoded spelling can't slip past the gate.
func isConnectionPath(p string) bool {
	rest, ok := strings.CutPrefix(p, "/api/canvases/")
	if !ok {
		return false
	}
	_, rest, ok = strings.Cut(rest, "/")
	seg, _, _ := strings.Cut(rest, "/")
	return ok && seg == connectionsSegment
}

// connectionPathOf splits a connection request's URL. path keeps its leading
// slash and is "" for the list. ok is false for anything but plain segments
// (hubconn.CleanPath): the rule covers the whole URL path, so neither the mux
// nor a proxy can have read it another way.
func connectionPathOf(u *url.URL) (id, name, path string, ok bool) {
	rest, found := strings.CutPrefix(u.Path, "/api/canvases/")
	if !found || u.RawPath != "" || !hubconn.CleanPath(u.Path) {
		return "", "", "", false
	}
	parts := strings.SplitN(rest, "/", 4)
	if len(parts) < 2 || len(parts) == 3 || parts[1] != connectionsSegment || canvas.ValidateID(parts[0]) != nil {
		return "", "", "", false
	}
	if len(parts) == 4 {
		name, path = parts[2], "/"+parts[3]
	}
	return parts[0], name, path, true
}

// handleConnections serves both connection routes. It decides everything
// itself and relies on no earlier check: the gate passes connection requests
// straight here, whatever their credential.
func (s *Server) handleConnections(w http.ResponseWriter, r *http.Request) {
	storageHeaders(w)
	id, name, path, ok := connectionPathOf(r.URL)
	if !ok {
		storageError(w, http.StatusBadRequest, "invalid_path", "a connection path is plain segments of letters, digits and - . _ ~")
		return
	}
	// A GET pattern also matches HEAD.
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		storageError(w, http.StatusMethodNotAllowed, "invalid_method", "connections answer GET and POST only")
		return
	}
	if !s.connectionSession(w, r) || !s.connectionOwner(w, r, id) {
		return
	}
	c := claimsFrom(r.Context())
	if wait, allowed := s.connectionLimiter.allow(c.Account + "|" + id); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Round(time.Second)/time.Second)+1))
		storageError(w, http.StatusTooManyRequests, "rate_limited", "too many connection requests; slow down")
		return
	}
	isOwner := func(address string) bool { return c.Is(canvas.Ref{Address: address}) }
	if path == "" {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			storageError(w, http.StatusMethodNotAllowed, "invalid_method", "the list of connections answers GET only")
			return
		}
		writeJSON(w, http.StatusOK, connectionListResponse{Connections: s.connections.Names(id, isOwner)})
		return
	}
	conn := s.connections.Find(id, name, isOwner)
	if conn == nil {
		storageError(w, http.StatusNotFound, "connection_not_found", "this canvas has no such connection")
		return
	}
	if !conn.Allows(r.Method, path) {
		storageError(w, http.StatusForbidden, "request_not_allowed", "this connection does not allow that method and path")
		return
	}
	req, ok := connectionRequest(w, r, conn)
	if !ok {
		return
	}
	req.Path = path
	// Reading the body may have taken a while: ask again before anything leaves.
	if !s.connectionOwner(w, r, id) {
		return
	}
	resp, err := conn.Do(r.Context(), req)
	if err != nil {
		connectionFailure(w, r, conn, err)
		return
	}
	defer resp.Close()
	relayConnection(w, r, conn, resp)
}

// connectionListResponse is GET /api/canvases/{id}/connections' body.
type connectionListResponse struct {
	Connections []string `json:"connections"`
}

// connectionSession admits a signed-in person's own browser session on one of
// this hub's pages, writing the refusal itself. The origin check covers GET
// too: a connection's reads are the owner's, not the canvas's viewers'.
func (s *Server) connectionSession(w http.ResponseWriter, r *http.Request) bool {
	c := claimsFrom(r.Context())
	switch {
	case !c.Authenticated():
		storageError(w, http.StatusUnauthorized, "login_required", "connections need the canvas's owner, signed in")
	case sessionIDFrom(r.Context()) == "" || deviceFrom(r.Context()) != nil || c.Admin || c.Account == "":
		storageError(w, http.StatusForbidden, "session_required", "connections are only available to a signed-in browser session")
	case !s.sameOrigin(r):
		storageError(w, http.StatusForbidden, "cross_origin", "connection requests must come from this hub's own pages")
	default:
		return true
	}
	return false
}

// connectionOwner admits the current owner of a canvas nobody else can edit,
// writing the refusal itself. To someone who can't view the canvas it does not
// exist.
func (s *Server) connectionOwner(w http.ResponseWriter, r *http.Request, id string) bool {
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		storageError(w, http.StatusServiceUnavailable, "unavailable", "cannot determine canvas ownership")
		return false
	}
	owner = ownerOrAdmin(owner)
	c := claimsFrom(r.Context())
	if !canvas.Exists(s.canvasesDir, id) || !identity.CanView(owner, grants, c, linkSecretFrom(r)) {
		storageError(w, http.StatusNotFound, "not_found", "canvas not found")
		return false
	}
	if !c.Is(owner) {
		storageError(w, http.StatusForbidden, "owner_only", "only the canvas's owner may use its connections")
		return false
	}
	for _, g := range grants {
		if g.EffectiveRole() == canvas.RoleEditor {
			storageError(w, http.StatusForbidden, "shared_editing", "connections are off while anyone else can edit this canvas")
			return false
		}
	}
	return true
}

// connectionRequest checks what a request adds to its method and path: its
// query, JSON body and If-None-Match. Nothing else of it is ever forwarded.
func connectionRequest(w http.ResponseWriter, r *http.Request, conn *hubconn.Connection) (hubconn.Request, bool) {
	req := hubconn.Request{Method: r.Method}
	var ok bool
	if req.Query, ok = connectionQuery(r.URL.RawQuery); !ok {
		storageError(w, http.StatusBadRequest, "invalid_query", "a query is at most 32 distinct parameters and 2048 bytes of printable text")
		return req, false
	}
	if tags := r.Header.Values("If-None-Match"); len(tags) > 0 {
		if len(tags) > 1 || !hubconn.ValidETag(tags[0]) || r.Method != http.MethodGet {
			storageError(w, http.StatusBadRequest, "invalid_etag", "If-None-Match takes one entity tag, on GET")
			return req, false
		}
		req.ETag = tags[0]
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, conn.MaxRequestBytes()+1))
	if err != nil {
		storageError(w, http.StatusBadRequest, "invalid_body", "could not read the request body")
		return req, false
	}
	if int64(len(body)) > conn.MaxRequestBytes() {
		storageError(w, http.StatusRequestEntityTooLarge, "request_too_large", "the request body is over this connection's limit")
		return req, false
	}
	if len(body) > 0 && (r.Method != http.MethodPost || !json.Valid(body)) {
		storageError(w, http.StatusBadRequest, "invalid_body", "a body must be a JSON document, on POST")
		return req, false
	}
	req.Body = body
	return req, true
}

// connectionQuery parses a query strictly. The service gets it re-encoded from
// the parsed values, so it can't be split or read differently there.
func connectionQuery(raw string) (url.Values, bool) {
	if len(raw) > maxConnectionQueryBytes {
		return nil, false
	}
	q, err := url.ParseQuery(raw)
	if err != nil || len(q) > maxConnectionQueryParams {
		return nil, false
	}
	plain := func(s string) bool {
		return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
	}
	for k, v := range q {
		if len(v) != 1 || k == "" || !plain(k) || !plain(v[0]) {
			return nil, false
		}
	}
	return q, true
}

// connectionFailure answers a request the service gave no usable answer to. The
// page learns that much and no more; the log also says why, naming the
// connection by its position in the operator's file.
func connectionFailure(w http.ResponseWriter, r *http.Request, conn *hubconn.Connection, err error) {
	if errors.Is(err, hubconn.ErrBusy) {
		w.Header().Set("Retry-After", "1")
		storageError(w, http.StatusTooManyRequests, "busy", "too many requests in flight on this connection")
		return
	}
	if r.Context().Err() != nil {
		return // the viewer left
	}
	logConnection(conn, err)
	switch {
	case errors.Is(err, hubconn.ErrTimeout):
		storageError(w, http.StatusGatewayTimeout, "connection_timeout", "the connected service took too long")
	case errors.Is(err, hubconn.ErrResponseSize):
		storageError(w, http.StatusBadGateway, "response_too_large", "the connected service's answer is over this connection's limit")
	default:
		storageError(w, http.StatusBadGateway, "connection_error", "the connected service could not be used")
	}
}

func logConnection(conn *hubconn.Connection, err error) {
	logging.Error(logging.CategoryHTTP, fmt.Errorf("connections[%d]: %w", conn.Index(), err))
}

// connectionWriteTimeout bounds how long a viewer may take to read an answer,
// past which it no longer holds a place on the connection.
const connectionWriteTimeout = hubconn.MaxTimeout + 10*time.Second

// relayConnection passes the service's answer back: status, content type, ETag,
// Retry-After and body, under the headers that make a storage response inert.
//
// The body is streamed, so an 8 MiB model is not held in memory. An answer that
// breaks off after its first part can no longer become an error status; the
// connection is cut instead, and the shell's read of the body fails.
func relayConnection(w http.ResponseWriter, r *http.Request, conn *hubconn.Connection, resp *hubconn.Response) {
	h := w.Header()
	h.Set(relayedHeader, "relayed")
	if resp.ContentType != "" {
		h.Set("Content-Type", resp.ContentType)
	} else {
		h["Content-Type"] = nil // no sniffing: there is no body
	}
	if resp.ETag != "" {
		h.Set("ETag", resp.ETag)
	}
	if resp.RetryAfter >= 0 {
		h.Set("Retry-After", strconv.Itoa(resp.RetryAfter))
	}
	if resp.Length >= 0 && resp.Status != http.StatusNoContent && resp.Status != http.StatusNotModified {
		h.Set("Content-Length", strconv.FormatInt(resp.Length, 10))
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(connectionWriteTimeout))
	defer rc.SetWriteDeadline(time.Time{}) //nolint:errcheck // unsupported only by a test recorder
	w.WriteHeader(resp.Status)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // the viewer left
			}
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			if r.Context().Err() == nil {
				logConnection(conn, err)
			}
			panic(http.ErrAbortHandler)
		}
	}
}
