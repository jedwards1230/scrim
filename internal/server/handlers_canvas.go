package server

import (
	"bytes"
	_ "embed"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jedwards1230/scrim/internal/canvas"
)

//go:embed assets/reload.js
var reloadScriptTemplate string

//go:embed assets/frame.js
var frameScript string

//go:embed assets/frame-storage.js
var frameStorageScript string

// frameSandboxPolicy is the sandbox both halves of the framed canvas carry: the
// shell's iframe `sandbox` attribute and the Content-Security-Policy `sandbox`
// directive on every framed response. Deliberately WITHOUT allow-same-origin
// (the canvas must run on an opaque origin, #138), allow-top-navigation (the
// canvas must not be able to send the viewer's tab to a hub page that runs its
// script unsandboxed), or allow-popups-to-escape-sandbox (same reason, through a
// new window). See handleCanvasShell for why each granted token is there.
const frameSandboxPolicy = "allow-scripts allow-forms allow-popups allow-modals allow-downloads"

// handleCanvasRedirect sends /c/<id> (no trailing slash) to /c/<id>/, which
// is what the static-serving pattern actually matches.
func (s *Server) handleCanvasRedirect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		http.NotFound(w, r)
		return
	}
	//nolint:gosec // G710 false positive: the target is the relative "/c/<id>/", and ValidateID has already 404'd anything that isn't a plain canvas id.
	http.Redirect(w, r, "/c/"+id+"/", http.StatusMovedPermanently)
}

// handleCanvasIndexRedirect sends the bare canvas prefix -- /c and /c/, a
// canvas URL with no id, which nothing under /c/{id} can serve -- to the
// gallery index at / instead of dead-ending in a 404.
//
// 302, not the 301 handleCanvasRedirect uses: /c/<id> -> /c/<id>/ is a
// permanent normalization of a real resource, whereas /c is not a resource at
// all. A permanent redirect is cached by browsers indefinitely and is
// effectively impossible to revoke once served, which would foreclose ever
// giving /c its own meaning (a canvas listing, say) for anyone who visited it
// first.
//
// The target is a bare "/" with no query carried over. The only query
// parameters these paths meaningfully take are credentials (?t=, ?k=), and the
// gate has already consumed a valid ?t= before the mux is reached (see
// checkToken's token-stripping redirect) -- copying a query string into this
// Location could only put a credential back into the URL bar that redirect
// exists to keep it out of.
func (s *Server) handleCanvasIndexRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/", http.StatusFound)
}

// handleCanvas serves static files from a canvas's directory, injecting the
// SSE live-reload script into any HTML response.
func (s *Server) handleCanvas(w http.ResponseWriter, r *http.Request) {
	s.serveCanvas(w, r, false)
}

// handleCanvasFrame serves /c/{id}/__raw/{token}/{rest...}: the canvas as the
// shell frames it. The gate has already checked the frame token (see
// frameAuthorized); this handler only shapes the response for an opaque-origin
// document:
//
//   - Content-Security-Policy: sandbox puts the document on an opaque origin
//     even when it is NOT loaded through the shell's sandboxed iframe -- opened
//     in its own tab, say -- so canvas script never runs on the hub's origin
//     from this path. It is a no-op on non-document responses.
//   - Access-Control-Allow-Origin: * lets the framed canvas read its own files
//     with fetch()/XHR. Those requests come from origin "null" and carry no
//     cookies; the frame token in the path is what authorizes them, so the
//     wildcard (never combined with credentials) grants nothing a holder of
//     the URL could not already fetch.
//   - HTML gets the postMessage reload listener (assets/frame.js) instead of
//     the EventSource script: the shell owns the SSE connection.
func (s *Server) handleCanvasFrame(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "sandbox "+frameSandboxPolicy)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	s.serveCanvas(w, r, true)
}

// handleRawRootRedirect sends the pre-frame-token raw URL, /c/{id}/__raw/, to
// the canvas shell. That URL used to serve the canvas root unframed; the frame
// now needs a token in its path, so a bookmark of the old form lands on the
// shell (which mints one) instead of a 404.
func (s *Server) handleRawRootRedirect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		http.NotFound(w, r)
		return
	}
	//nolint:gosec // G710 false positive: the target is the relative "/c/<id>/", and ValidateID has already 404'd anything that isn't a plain canvas id.
	http.Redirect(w, r, "/c/"+id+"/", http.StatusFound)
}

// serveCanvas is the shared body of handleCanvas and handleCanvasFrame. framed
// selects which reload mechanism an HTML response gets.
func (s *Server) serveCanvas(w http.ResponseWriter, r *http.Request, framed bool) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		http.NotFound(w, r)
		return
	}
	root := canvas.Dir(s.canvasesDir, id)
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		http.NotFound(w, r)
		return
	}

	target, viaIndex, err := resolveServablePath(root, r.PathValue("rest"))
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, errOutsideRoot) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	ext := strings.ToLower(filepath.Ext(target))
	switch {
	case ext == ".html" || ext == ".htm":
		s.serveHTML(w, r, id, target, framed)
		return
	case viaIndex && ext == ".md":
		// Only the index.md-as-directory-index case renders markdown; a
		// directly-requested notes.md falls through to raw static serving
		// below, same as any other non-HTML file. indexFileNames (see
		// staticpath.go) only ever yields "index.html"/"index.md", never
		// "index.markdown", so there's no ".markdown" case to handle here.
		s.serveMarkdownIndex(w, r, id, target, framed)
		return
	}

	f, err := os.Open(target) //nolint:gosec // target is resolved+validated by resolveServablePath
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close() //nolint:errcheck // read-only handle, close error not actionable

	fi, err := f.Stat()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// Canvas content is agent-authored and potentially sensitive; no-store
	// keeps it (and the Last-Modified/ETag http.ServeContent would
	// otherwise let a cache retain and later revalidate against) out of any
	// browser disk/memory cache entirely, not just marked stale.
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, target, fi.ModTime(), f)
}

// serveHTML serves an .html/.htm file. A complete document (one already
// containing <!doctype or <html) is served as-is aside from reload-script
// injection; a bare fragment is first wrapped in scrim's default skeleton
// (see wrapInSkeleton) so it gets a sensible presentation.
func (s *Server) serveHTML(w http.ResponseWriter, r *http.Request, id, target string, framed bool) {
	data, err := os.ReadFile(target) //nolint:gosec // target is resolved+validated by resolveServablePath
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !looksLikeCompleteHTMLDocument(data) {
		data = wrapInSkeleton(data)
	}
	s.writeHTML(w, r, id, data, framed)
}

// serveMarkdownIndex renders an index.md (reached via directory-index
// fallback, never a direct .md request -- see resolveServablePath) to HTML
// via goldmark and wraps it in scrim's default skeleton.
func (s *Server) serveMarkdownIndex(w http.ResponseWriter, r *http.Request, id, target string, framed bool) {
	source, err := os.ReadFile(target) //nolint:gosec // target is resolved+validated by resolveServablePath
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rendered, err := renderMarkdown(source)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.writeHTML(w, r, id, wrapInSkeleton(rendered), framed)
}

// writeHTML injects the live-reload script into html and writes it as the
// response body. A framed response gets the postMessage listener instead (see
// handleCanvasFrame).
func (s *Server) writeHTML(w http.ResponseWriter, r *http.Request, id string, html []byte, framed bool) {
	var injected []byte
	if framed {
		injected = injectFrameScript(html)
		// A hub's frame also gets the scrim.storage client (#200), at the top
		// of <head> so it exists before any canvas script runs. The default
		// daemon has no storage, so its frames are left exactly as they were.
		// The client carries this frame's bridge nonce, so the shell answers it
		// and not a foreign page later navigated into the same frame.
		if s.isHub() {
			client := strings.Replace(frameStorageScript, "__SCRIM_BRIDGE_NONCE__", s.storageBridgeNonce(r.PathValue("frame")), 1)
			injected = injectAtHeadStart(injected, []byte("<script>\n"+client+"</script>\n"))
		}
	} else {
		injected = injectReloadScript(html, id)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// no-store rather than no-cache: canvas content is agent-authored and
	// potentially sensitive, so it shouldn't be retained by any cache at
	// all, not just revalidated before reuse.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(injected)
}

// injectReloadScript appends a small <script> that opens an EventSource
// against the canvas's SSE endpoint and reloads on any message, plus a
// <link rel="icon"> pointing at the canvas's favicon (see
// handleCanvasFavicon) -- browsers honor an icon link anywhere in the
// document, not just <head>, so it rides along with the reload script
// rather than needing a separate injection point. Both are inserted before
// </body> when present, or at the end of the document otherwise.
func injectReloadScript(html []byte, id string) []byte {
	script := strings.ReplaceAll(reloadScriptTemplate, "__SCRIM_EVENTS_URL__", "/c/"+id+"/__events")
	snippet := []byte("<link rel=\"icon\" href=\"/c/" + id + "/favicon.ico\">\n<script>\n" + script + "</script>\n")
	return injectBeforeBodyEnd(html, snippet)
}

// injectFrameScript appends the framed canvas's postMessage reload listener
// (assets/frame.js). No favicon link: a framed document's icon is never shown,
// the shell's is.
func injectFrameScript(html []byte) []byte {
	return injectBeforeBodyEnd(html, []byte("<script>\n"+frameScript+"</script>\n"))
}

// injectBeforeBodyEnd inserts snippet before the last </body>, or appends it
// when the document has none.
func injectBeforeBodyEnd(html, snippet []byte) []byte {
	lower := bytes.ToLower(html)
	if idx := bytes.LastIndex(lower, []byte("</body>")); idx != -1 {
		out := make([]byte, 0, len(html)+len(snippet))
		out = append(out, html[:idx]...)
		out = append(out, snippet...)
		out = append(out, html[idx:]...)
		return out
	}
	out := make([]byte, 0, len(html)+len(snippet))
	out = append(out, html...)
	out = append(out, snippet...)
	return out
}

// injectAtHeadStart inserts snippet as early in the document as a script can
// go without changing how the browser parses it: just after the opening <head>
// tag; failing that, after <html>; failing that, after the doctype (inserting
// ahead of one would drop the page into quirks mode); and otherwise at the very
// start.
func injectAtHeadStart(html, snippet []byte) []byte {
	lower := bytes.ToLower(html)
	at := -1
	for _, tag := range [][]byte{[]byte("<head"), []byte("<html"), []byte("<!doctype")} {
		if end := openTagEnd(lower, tag); end >= 0 {
			at = end
			break
		}
	}
	if at < 0 {
		at = 0
	}
	out := make([]byte, 0, len(html)+len(snippet))
	out = append(out, html[:at]...)
	out = append(out, snippet...)
	out = append(out, html[at:]...)
	return out
}

// openTagEnd returns the index just past the '>' closing the first occurrence
// of tag (lowercase) that is followed by a tag boundary -- so "<head" never
// matches "<header" -- or -1 when there is none.
func openTagEnd(lower, tag []byte) int {
	from := 0
	for {
		i := bytes.Index(lower[from:], tag)
		if i < 0 {
			return -1
		}
		i += from
		next := i + len(tag)
		if next < len(lower) {
			switch lower[next] {
			case '>', ' ', '\t', '\n', '\r', '\f', '/':
				if gt := bytes.IndexByte(lower[next:], '>'); gt >= 0 {
					return next + gt + 1
				}
				return -1
			}
		}
		from = next
	}
}
