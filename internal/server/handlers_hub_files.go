package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/fileedit"
	"github.com/jedwards1230/scrim/internal/gzipx"
	"github.com/jedwards1230/scrim/internal/identity"
)

// maxFileBytes bounds a single file written through PUT
// /api/canvases/{id}/files/{path...}. Canvas files are agent-authored HTML/JS/
// CSS/markdown -- 2 MiB is generous headroom for any single one while still
// capping a malicious or buggy client's per-request write. It is deliberately
// far below maxPushBytes (a whole-canvas archive), since this endpoint writes
// exactly one file per call.
const maxFileBytes = 2 * 1024 * 1024 // 2 MiB

// maxEditBodyBytes bounds a PATCH edit's JSON body: old_string and new_string
// can EACH legitimately approach a whole file's size (maxFileBytes), and JSON
// string escaping inflates them further -- so budget two file-sized strings
// plus a whole extra file's worth of escaping/envelope headroom. The cap on
// the edited RESULT is separate and stays maxFileBytes (fileedit.Apply).
const maxEditBodyBytes = 3 * maxFileBytes // 6 MiB

// verifyResolvedWithin defends the file endpoints against symlinks planted
// inside a canvas directory: safeJoin's containment check is lexical only, so
// after it passes, the already-existing portion of the path is resolved with
// EvalSymlinks and re-checked against the resolved root -- the same
// defense-in-depth resolveStaticPath and resolveSnapshotDir apply. A p that
// doesn't exist yet is checked via its deepest existing ancestor, so a
// symlinked parent directory can't redirect a write outside the canvas.
// (Symlinks can't normally enter a canvas -- push extraction refuses them and
// PUT writes regular files -- so this guards out-of-band tampering.)
func verifyResolvedWithin(root, p string) error {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	// Walk up from p to the deepest component that exists, then resolve it.
	probe := p
	for {
		if _, err := os.Lstat(probe); err == nil {
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	resolved, err := filepath.EvalSymlinks(probe)
	if err != nil {
		return err
	}
	if resolved != resolvedRoot && !filepath.IsLocal(mustRel(resolvedRoot, resolved)) {
		return errPushBadEntry
	}
	return nil
}

// mustRel returns the relative path from base to target, or a marker that
// fails filepath.IsLocal when target is not under base.
func mustRel(base, target string) string {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return ".." // not relative -> fails IsLocal
	}
	return rel
}

// handleListCanvasFiles serves GET /api/canvases/{id}/files (hub mode only,
// see routes.go): it returns a JSON array of {path, size, modified_at} for
// every regular file in the canvas, recursively, as canvas-relative paths --
// no content, so the response stays small and discloses no file bytes.
// Bearer-gated by withHubGate like every hub machine endpoint. It shares
// canvas.Files with the local MCP backend so both list the exact same shape.
func (s *Server) handleListCanvasFiles(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	unlock, ok := s.lockContentRead(w, r, id)
	if !ok {
		return
	}
	if !canvas.Exists(s.canvasesDir, id) {
		unlock()
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}
	files, err := canvas.Files(s.canvasesDir, id)
	if err == nil && !s.setCanvasETag(w, id) {
		unlock()
		return
	}
	unlock()
	if err != nil {
		// Generic on purpose: raw walk/os errors can embed absolute server
		// paths, and this surface hides paths everywhere else.
		writeJSONError(w, http.StatusInternalServerError, "listing files failed")
		return
	}
	// canvas.Files already sorts by path and returns a JSON-tagged shape; a
	// nil slice would marshal as null, so ensure an empty canvas serializes
	// as [].
	if files == nil {
		files = []canvas.FileMeta{}
	}
	writeJSON(w, http.StatusOK, files)
}

// handleReadCanvasFile serves GET /api/canvases/{id}/files/{path...} (hub mode
// only, see routes.go): it returns one file's raw bytes from within a canvas
// directory. Bearer-gated by withHubGate like every hub machine endpoint --
// reads included -- so canvas content is never served to an unauthenticated
// caller. The {path...} is resolved under the canvas root via safeJoin (the
// same traversal guard handlePush uses), so it can never escape the canvas.
func (s *Server) handleReadCanvasFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rel := r.PathValue("path")
	if rel == "" {
		writeJSONError(w, http.StatusBadRequest, "file path is required")
		return
	}

	f := s.openVersionedFile(w, r, id, rel)
	if f == nil {
		return
	}
	defer f.Close() //nolint:errcheck // read-only handle, close error not actionable
	serveRawFile(w, r, f, 0)
}

// serveRawFile answers with one canvas file's bytes, live or from a snapshot.
// A limit above 0 refuses a larger file.
func serveRawFile(w http.ResponseWriter, r *http.Request, f *os.File, limit int64) {
	fi, err := f.Stat()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "stat file failed")
		return
	}
	if fi.IsDir() {
		writeJSONError(w, http.StatusNotFound, "file not found")
		return
	}
	if limit > 0 && fi.Size() > limit {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmtFileTooLarge())
		return
	}

	if ct := mime.TypeByExtension(filepath.Ext(f.Name())); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// This read also accepts a browser session, and a canvas file opened here
	// directly (evil.html, an SVG) would otherwise be a document on the hub's
	// origin running with the viewer's session. A bare sandbox -- no scripts
	// at all, since nothing legitimately renders the machine API -- puts any
	// such document on an opaque origin. A no-op for API clients.
	w.Header().Set("Content-Security-Policy", "sandbox")
	// Canvas content is agent-authored and potentially sensitive: keep it out
	// of every cache entirely, matching the static canvas handler's policy.
	w.Header().Set("Cache-Control", "no-store")

	// Compress the response only when the client asked for it (scrim mcp --hub
	// sets Accept-Encoding: gzip) AND the file is large enough to be worth it
	// -- tiny files gzip to more bytes than they save. Streamed through a
	// gzip.Writer so a large file never buffers whole in memory.
	if fi.Size() >= gzipReadMinBytes && clientAcceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		gz := gzip.NewWriter(w)
		_, _ = io.Copy(gz, f)
		_ = gz.Close()
		return
	}

	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

// Hub writers replace files by rename, never in place. Pin the file descriptor
// and its ETag together, then release the lock before streaming to the client.
func (s *Server) openVersionedFile(w http.ResponseWriter, r *http.Request, id, rel string) *os.File {
	unlock, ok := s.lockContentRead(w, r, id)
	if !ok {
		return nil
	}
	defer unlock()
	root := canvas.Dir(s.canvasesDir, id)
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return nil
	}
	f := openWithin(w, root, rel)
	if f != nil && !s.setCanvasETag(w, id) {
		_ = f.Close()
		return nil
	}
	return f
}

// openWithin opens the file rel names under root, a canvas's directory or one
// of its snapshots, and answers the request itself when it can't.
func openWithin(w http.ResponseWriter, root, rel string) *os.File {
	target, err := safeJoin(root, rel)
	if err != nil || verifyResolvedWithin(root, target) != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid file path")
		return nil
	}
	f, err := os.Open(target) //nolint:gosec // target is validated by safeJoin to stay within root
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, "file not found")
		} else {
			writeJSONError(w, http.StatusInternalServerError, "opening file failed")
		}
		return nil
	}
	return f
}

// gzipReadMinBytes is the file-size floor below which handleReadCanvasFile
// serves identity even to a gzip-accepting client: below ~1 KiB, gzip's header
// and framing overhead outweighs any saving.
const gzipReadMinBytes = 1024

// clientAcceptsGzip reports whether r's Accept-Encoding lists gzip. A simple
// substring check is enough here: the only caller that sets it is scrim mcp
// --hub, which sends a bare "gzip"; scrim never negotiates q-values.
func clientAcceptsGzip(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip")
}

// handleWriteCanvasFile serves PUT /api/canvases/{id}/files/{path...} (hub mode
// only): it writes one file's raw body into an EXISTING canvas directory. The
// canvas must already exist (the client adds it first via POST /api/canvases);
// a missing canvas is a 404 rather than being created implicitly. The body is
// capped at maxFileBytes via http.MaxBytesReader and the write is atomic (temp
// file in the same canvas dir, then rename over the target), so the fsnotify
// watcher observes one clean event and broadcasts a single SSE reload -- never
// a partial file.
func (s *Server) handleWriteCanvasFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rel := r.PathValue("path")
	if rel == "" {
		writeJSONError(w, http.StatusBadRequest, "file path is required")
		return
	}

	// Read the body fully BEFORE taking the per-canvas lock (mirroring
	// handlePush, which extracts the tar into staging first), so a slow
	// client can't hold the lock across its upload.
	r.Body = http.MaxBytesReader(w, r.Body, maxFileBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge,
				fmtFileTooLarge())
			return
		}
		writeJSONError(w, http.StatusBadRequest, "reading request body: "+err.Error())
		return
	}

	// A gzip-compressed body (Content-Encoding: gzip, sent by scrim mcp --hub's
	// write path for large files) is inflated here, with the per-file cap
	// applied to the DECODED size -- the gzip-bomb guard, since the compressed
	// body could be far under maxFileBytes yet inflate past it. Absent the
	// header the bytes are written verbatim, so a plain PUT is unchanged.
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		inflated, err := gzipx.Inflate(data, maxFileBytes)
		if err != nil {
			if errors.Is(err, gzipx.ErrTooLarge) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, fmtFileTooLarge())
				return
			}
			writeJSONError(w, http.StatusBadRequest, "invalid gzip request body")
			return
		}
		data = inflated
	}

	// Serialize with handlePush's rename-aside/swap sequence (and the other
	// mutating machine-API handlers) on the same canvas id: without the lock
	// a PUT landing between push's two renames would write into a directory
	// about to be swapped away, leaving the served canvas holding only the
	// PUT file (or losing the PUT entirely). lockForWrite also re-checks the
	// gate's authorization under the lock, so a canvas that changed hands while
	// the body was read is refused rather than written.
	unlock, ok := s.lockForWrite(w, r, identity.Edit, id)
	if !ok {
		return
	}
	defer unlock()

	root := canvas.Dir(s.canvasesDir, id)
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id+" (add it before writing files)")
		return
	}

	target, err := safeJoin(root, rel)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid file path")
		return
	}

	// safeJoin guarantees target stays lexically within root; the resolved
	// re-check refuses a path routed through a planted symlink before any
	// directory is created or byte written.
	if err := verifyResolvedWithin(root, target); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid file path")
		return
	}
	// A person editing in the browser changes a file they have open. They have
	// always read a version of it, and never create one.
	if sessionIDFrom(r.Context()) != "" {
		if r.Header.Get("If-Match") == "" {
			writeJSONError(w, http.StatusPreconditionRequired, "saving from the browser needs the ETag you read in If-Match")
			return
		}
		if fi, err := os.Lstat(target); err != nil || !fi.Mode().IsRegular() {
			writeJSONError(w, http.StatusNotFound, "file not found")
			return
		}
	}
	current, ok := s.checkCanvasVersion(w, r, id, true)
	if !ok {
		return
	}
	if s.writeVersionedFile(w, r, id, current, target, data) == "" {
		return
	}

	// 204: the write succeeded and the fsnotify watcher will broadcast the
	// SSE reload; no body.
	w.WriteHeader(http.StatusNoContent)
}

// handleEditCanvasFile serves PATCH /api/canvases/{id}/files/{path...} (hub
// mode only): it applies an exact-string replacement (fileedit.Apply) to one
// EXISTING file server-side, so a remote MCP client's edit costs bytes
// proportional to the change, not the file. Same guards as the PUT handler
// (canvas-must-exist 404, safeJoin + resolved re-check), plus file-must-exist
// 404 -- an edit never creates a file. The write is the same atomic
// temp+rename, so fsnotify observes one clean event and broadcasts a single
// SSE reload. Conflict outcomes (old_string absent / ambiguous) are 409s with
// fileedit's path-free messages.
func (s *Server) handleEditCanvasFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rel := r.PathValue("path")
	if rel == "" {
		writeJSONError(w, http.StatusBadRequest, "file path is required")
		return
	}

	// Decode the body fully BEFORE taking the per-canvas lock (mirroring
	// handlePush, which extracts the tar into staging first), so a slow
	// client can't hold the lock across its upload.
	r.Body = http.MaxBytesReader(w, r.Body, maxEditBodyBytes)
	var body struct {
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
		// Edits, when non-empty, is a transactional batch applied in order --
		// mutually exclusive with the single-edit fields above (see #41). It
		// shares fileedit.ApplyBatch with the MCP edit_file batch path, so the
		// two can't drift.
		Edits []struct {
			OldString  string `json:"old_string"`
			NewString  string `json:"new_string"`
			ReplaceAll bool   `json:"replace_all"`
		} `json:"edits"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmtEditBodyTooLarge())
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}

	// The single-edit fields and the edits array are mutually exclusive: a
	// request that sets both is ambiguous and rejected before any file read.
	singleGiven := body.OldString != "" || body.NewString != "" || body.ReplaceAll
	if len(body.Edits) > 0 && singleGiven {
		writeJSONError(w, http.StatusBadRequest,
			"edits is mutually exclusive with old_string/new_string/replace_all")
		return
	}
	// Each edit scans the whole file, so the batch length bounds the work
	// done under the canvas's write lock; refuse an oversize batch before
	// taking it.
	if len(body.Edits) > fileedit.MaxEdits {
		writeJSONError(w, http.StatusBadRequest, fileedit.ErrTooManyEdits.Error())
		return
	}

	// Serialize with handlePush's rename-aside/swap sequence (and the other
	// mutating machine-API handlers) on the same canvas id, so the
	// read-modify-write below can't interleave with a push swapping the
	// canvas directory out from under it -- and re-check the gate's
	// authorization under that lock (lockForWrite).
	unlock, ok := s.lockForWrite(w, r, identity.Edit, id)
	if !ok {
		return
	}
	defer unlock()

	root := canvas.Dir(s.canvasesDir, id)
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}

	target, err := safeJoin(root, rel)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid file path")
		return
	}
	if err := verifyResolvedWithin(root, target); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid file path")
		return
	}

	current, ok := s.checkCanvasVersion(w, r, id, true)
	if !ok {
		return
	}
	fi, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, "file not found")
			return
		}
		// Generic message on purpose: raw os errors can embed absolute
		// server-side paths, and this surface hides paths everywhere else.
		writeJSONError(w, http.StatusInternalServerError, "stat file failed")
		return
	}
	if fi.IsDir() {
		writeJSONError(w, http.StatusNotFound, "file not found")
		return
	}
	// Mirror the read/write cap on the edit source: the whole file is read
	// into memory to apply the replacement.
	if fi.Size() > maxFileBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmtFileTooLarge())
		return
	}

	data, err := os.ReadFile(target) //nolint:gosec // target is validated by safeJoin to stay within the canvas root
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "reading file failed")
		return
	}
	var edited []byte
	var replacements int
	if len(body.Edits) > 0 {
		edits := make([]fileedit.Edit, len(body.Edits))
		for i, e := range body.Edits {
			edits[i] = fileedit.Edit{OldString: e.OldString, NewString: e.NewString, ReplaceAll: e.ReplaceAll}
		}
		edited, replacements, err = fileedit.ApplyBatch(r.Context(), data, edits, maxFileBytes)
	} else {
		edited, replacements, err = fileedit.Apply(data, body.OldString, body.NewString, body.ReplaceAll, maxFileBytes)
	}
	if errors.Is(err, context.Canceled) {
		return // the client is gone; there is nobody to answer
	}
	if err != nil {
		// fileedit messages are path-free by construction (a BatchError adds
		// only the failing index), so they are safe to serve verbatim.
		writeJSONError(w, editApplyStatus(err), err.Error())
		return
	}

	version := s.writeVersionedFile(w, r, id, current, target, edited)
	if version == "" {
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"path": rel, "replacements": replacements, "version": version})
}

// writeVersionedFile returns the new version, or answers the failure and returns "".
func (s *Server) writeVersionedFile(w http.ResponseWriter, r *http.Request, id, current, target string, data []byte) string {
	operation := "file.edit"
	if r.Method == http.MethodPut {
		operation = "file.write"
		if sessionIDFrom(r.Context()) != "" {
			operation = editorSave
		}
	}
	change, ok := s.startChange(w, r, id, current, operation)
	if !ok {
		return ""
	}
	parent := filepath.Dir(target)
	if r.Method == http.MethodPut {
		// Capture the base before creating even an empty subdirectory.
		if err := os.MkdirAll(parent, 0o755); err != nil { //nolint:gosec // parent lives under the canvas working dir, within-root per safeJoin
			s.rollbackChange(change)
			writeJSONError(w, http.StatusInternalServerError, "creating parent directory failed")
			return ""
		}
		// Re-check the exact directory created by MkdirAll.
		if err := verifyResolvedWithin(canvas.Dir(s.canvasesDir, id), parent); err != nil {
			s.rollbackChange(change)
			writeJSONError(w, http.StatusBadRequest, "invalid file path")
			return ""
		}
	}
	if err := atomicWriteFile(target, parent, data); err != nil {
		s.rollbackChange(change)
		writeJSONError(w, http.StatusInternalServerError, "writing file failed")
		return ""
	}
	if !s.commitChange(w, change) {
		return ""
	}
	return change.result
}

// editApplyStatus maps a fileedit.Apply failure to its HTTP status: 409 for
// an edit conflict (old_string absent, or ambiguous without replace_all), 413
// when the edited result would exceed the per-file cap, and 400 for the pure
// input errors (empty old_string, old_string == new_string).
func editApplyStatus(err error) int {
	var multi *fileedit.MultipleMatchesError
	var large *fileedit.TooLargeError
	switch {
	case errors.Is(err, fileedit.ErrNotFound), errors.As(err, &multi):
		return http.StatusConflict
	case errors.As(err, &large):
		return http.StatusRequestEntityTooLarge
	default:
		return http.StatusBadRequest
	}
}

// atomicWriteFile writes data to a temp file created in dir (the target's own
// directory, so the final rename is same-filesystem and therefore atomic) and
// renames it over target. The temp file is removed on any error path so a
// failed write never leaves debris beside the canvas file.
func atomicWriteFile(target, dir string, data []byte) (err error) {
	tmp, err := os.CreateTemp(dir, ".scrim-write-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	// Owned until the rename succeeds: every early return removes it.
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Chmod(tmpPath, 0o644); err != nil { //nolint:gosec // canvas content is not sensitive
		return err
	}
	if err = os.Rename(tmpPath, target); err != nil {
		return err
	}
	renamed = true
	return nil
}

// fmtFileTooLarge is the 413 message for an oversize PUT body, stated in
// bytes so the caller can size a retry.
func fmtFileTooLarge() string {
	return "file exceeds the 2097152-byte (2 MiB) per-file limit"
}

// fmtEditBodyTooLarge is the 413 message for an oversize PATCH edit body --
// deliberately distinct from fmtFileTooLarge: it's the edit REQUEST that blew
// the maxEditBodyBytes cap, not a file exceeding the per-file limit.
func fmtEditBodyTooLarge() string {
	return "edit request body exceeds the 6291456-byte (6 MiB) limit"
}
