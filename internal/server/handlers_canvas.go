package server

import (
	"bytes"
	_ "embed"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/mdns"
)

//go:embed assets/frame.js
var frameScript string

//go:embed assets/frame-active.js
var frameActiveScript string

//go:embed assets/frame-storage.js
var frameStorageScript string

//go:embed assets/frame-data.js
var frameDataScript string

// frameSandboxPolicy is the sandbox both halves of the framed canvas carry: the
// shell's iframe `sandbox` attribute and the Content-Security-Policy `sandbox`
// directive on every framed response. Deliberately WITHOUT allow-same-origin
// (the canvas must run on an opaque origin, #138), allow-top-navigation (the
// canvas must not be able to send the viewer's tab to a hub page that runs its
// script unsandboxed), or allow-popups-to-escape-sandbox (same reason, through a
// new window). See handleCanvasShell for why each granted token is there.
const frameSandboxPolicy = "allow-scripts allow-forms allow-popups allow-modals allow-downloads"

// handleCanvasRedirect sends /c/<id> (no trailing slash) to /c/<id>/, which
// is what the static-serving pattern actually matches. A share link's ?k= comes
// along: without it the viewer would have no access there.
func (s *Server) handleCanvasRedirect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		http.NotFound(w, r)
		return
	}
	target := "/c/" + id + "/"
	if k := r.URL.Query().Get("k"); k != "" {
		target += "?" + url.Values{"k": {k}}.Encode()
	}
	//nolint:gosec // G710 false positive: the target is the relative "/c/<id>/", and ValidateID has already 404'd anything that isn't a plain canvas id.
	http.Redirect(w, r, target, http.StatusMovedPermanently)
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

// handleCanvas serves /c/{id}/{rest...}: a canvas's files at any path below
// the shell and outside the frame route.
//
// Canvas content is never served on scrim's own origin. The canvas is
// agent-authored and untrusted, and a deep path is cookie-authenticated, so a
// page served here unsandboxed would run its script with the viewer's session
// -- able to call everything the viewer can. So:
//
//   - a browser's top-level navigation to an HTML page (Sec-Fetch-Dest:
//     document) is redirected into the shell, which frames that page in its
//     sandboxed iframe (see handleCanvasShell's page parameter). The viewer
//     gets the chrome and live reload, and the page runs on an opaque origin;
//   - every other response -- a client that sends no Sec-Fetch-Dest (curl, an
//     agent verifying its output), a non-HTML file, an HTML page loaded into
//     some other frame -- carries the same Content-Security-Policy: sandbox as
//     the frame route, so any document it turns into (HTML, SVG, XML, a file
//     whose type is sniffed) is on an opaque origin too, plus
//     X-Content-Type-Options: nosniff. The CSP is a no-op on images, CSS,
//     scripts and JSON loaded as subresources, so the bytes stay addressable.
//
// The CSP sandbox, not the redirect, is the security boundary: a client that
// is not redirected still gets the bytes only on an opaque origin.
func (s *Server) handleCanvas(w http.ResponseWriter, r *http.Request) {
	allowFraming(w)
	w.Header().Set("Content-Security-Policy", s.unframedCSP(r.PathValue("id")))
	s.serveCanvas(w, r, serveDeep)
}

// canvasServeMode selects how serveCanvas shapes a response.
type canvasServeMode int

const (
	// serveFramed is the shell's frame route (/c/{id}/__raw/{token}/...):
	// HTML gets the postMessage reload listener, since the shell holds SSE.
	serveFramed canvasServeMode = iota
	// serveDeep is a path below the shell: sandboxed (handleCanvas sets the
	// CSP), with an HTML document navigation redirected into the shell.
	serveDeep
	// servePreview is a hub gallery thumbnail. It uses the canvas's usual root
	// rendering with no interactive helpers or network access off the hub.
	servePreview
	// serveHistory is a saved version in its frame. It is a still copy: no live
	// reload and no storage client, so it cannot touch the canvas's data.
	serveHistory
)

// handleCanvasFrame serves /c/{id}/__raw/{token}/{rest...}: the canvas as the
// shell frames it. The gate has already checked the frame token (see
// frameAccess); this handler only shapes the response for an opaque-origin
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
//   - HTML gets the postMessage reload listener (assets/frame.js): the shell
//     owns the SSE connection.
func (s *Server) handleCanvasFrame(w http.ResponseWriter, r *http.Request) {
	if name, ok := r.Context().Value(historyFrameKey{}).(string); ok {
		s.serveHistoryFrame(w, r, name)
		return
	}
	if r.PathValue("rest") == "" && s.wantsCanvasPreview(r) && s.mayPreview(r) {
		s.serveCanvasPreview(w, r)
		return
	}
	w.Header().Set("Content-Security-Policy", framedCSP(r, frameSandboxPolicy))
	w.Header().Set("Access-Control-Allow-Origin", "*")
	s.serveCanvas(w, r, serveFramed)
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

// serveCanvas is the shared body of handleCanvas and handleCanvasFrame; mode
// selects how the response is shaped (see canvasServeMode).
func (s *Server) serveCanvas(w http.ResponseWriter, r *http.Request, mode canvasServeMode) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		http.NotFound(w, r)
		return
	}
	s.serveFiles(w, r, id, canvas.Dir(s.canvasesDir, id), mode)
}

// serveFiles serves the requested path of canvas id out of root, which holds
// the canvas's live files or one of its saved versions.
func (s *Server) serveFiles(w http.ResponseWriter, r *http.Request, id, root string, mode canvasServeMode) {
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		http.NotFound(w, r)
		return
	}

	sv, err := resolveServable(root, r.PathValue("rest"), wantsView(r))
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, errOutsideRoot) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Never let a browser sniff canvas bytes into a type the file's extension
	// did not declare.
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if mode == serveDeep && sv.isPage() && s.isDocumentNavigation(r) {
		//nolint:gosec // G710 false positive: shellPageURL builds a same-origin path from a validated canvas id; the page and query ride only in its query string.
		http.Redirect(w, r, shellPageURL(id, r), http.StatusFound)
		return
	}
	if sv.waiting {
		if mode == serveHistory && len(sv.files) == 0 {
			s.writeHTML(w, r, id, wrapInSkeleton([]byte("<p>This version has no files.</p>")), mode)
			return
		}
		page, err := waitingPage(sv.files, sv.more)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		s.writeHTML(w, r, id, page, mode)
		return
	}
	target := sv.target
	if isHTMLFile(target) {
		s.serveHTML(w, r, id, target, mode)
		return
	}
	if sv.isPage() {
		// An index.md, a file asked for with ?view, or a canvas's only file. A
		// plain request for a file falls through to its raw bytes below.
		s.serveFileView(w, r, id, sv, mode)
		return
	}

	f, err := os.Open(target) //nolint:gosec // target is resolved+validated by resolveServable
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
	if mode == serveDeep && !s.isHub() && strings.EqualFold(filepath.Ext(target), ".pdf") {
		// Chrome's PDF viewer doesn't open in a sandboxed document, and opening
		// a PDF by its URL has always worked here. With its type declared and
		// never sniffed, a file with this name can't be a page.
		w.Header().Del("Content-Security-Policy")
		w.Header().Set("Content-Type", "application/pdf")
	}
	setFrameType(w, r, target)
	http.ServeContent(w, r, target, fi.ModTime(), f)
}

// serveHTML serves an .html/.htm file. A complete document (one already
// containing <!doctype or <html) is served as-is aside from reload-script
// injection; a bare fragment is first wrapped in scrim's default skeleton
// (see wrapInSkeleton) so it gets a sensible presentation.
func (s *Server) serveHTML(w http.ResponseWriter, r *http.Request, id, target string, mode canvasServeMode) {
	page := r.PathValue("rest")
	_, blocked := blockedPolicy(r)
	reads := blocked && mode == serveFramed && s.tools != nil && len(s.declaredTools(id)) > 0
	var unlock func()
	if mode == serveFramed && r.Context().Value(reviewFrameKey{}) == true && validAnchorPage(page) {
		// Read the bytes and stamp under the same lock as a hub edit. A
		// document still on screen after a commit must never claim that
		// its DOM belongs to the new revision.
		unlock = s.lockCanvas(id)
	}
	data, err := os.ReadFile(target) //nolint:gosec // resolved+validated by resolveServable
	var revision string
	if unlock != nil {
		if err == nil {
			revision, _ = s.canvasVersion(id)
		}
		unlock()
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !looksLikeCompleteHTMLDocument(data) {
		data = wrapInSkeleton(data)
	}
	if revision != "" {
		data = injectElementReview(data, page, revision)
	}
	if reads {
		data = injectTools(data, s.storageBridgeNonce(r.PathValue("frame")))
	}
	s.writeHTML(w, r, id, data, mode)
}

// writeHTML injects the live-reload script into html and writes it as the
// response body.
func (s *Server) writeHTML(w http.ResponseWriter, r *http.Request, id string, html []byte, mode canvasServeMode) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// no-store rather than no-cache: canvas content is agent-authored and
	// potentially sensitive, so it shouldn't be retained by any cache at
	// all, not just revalidated before reuse.
	w.Header().Set("Cache-Control", "no-store")
	html = openPage(w, r, s.injectScripts(r, id, html, mode))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(html)
}

// injectScripts adds the scripts a canvas page gets in mode. A canvas page runs
// on an opaque origin, where an EventSource of its own would carry no cookie and
// fail CORS, so it gets the postMessage listener (see handleCanvasFrame), which
// does nothing in a page the shell doesn't frame.
func (s *Server) injectScripts(r *http.Request, id string, html []byte, mode canvasServeMode) []byte {
	if mode == servePreview || mode == serveHistory {
		return html
	}
	injected := s.injectActiveScript(r, injectFrameScript(html), mode)
	// A hub's frame also gets the scrim.storage client (#200) and its
	// localStorage (handlers_local.go), at the top of <head> so both exist
	// before any canvas script runs. The default
	// daemon has no storage, so its frames are left exactly as they were.
	// The client carries this frame's bridge nonce, so the shell answers it
	// and not a foreign page later navigated into the same frame. Only the
	// frame route has a frame token to derive that nonce from and a shell
	// to answer it: a hub's unframed deep page gets no client.
	if s.isHub() && mode == serveFramed {
		nonce := s.storageBridgeNonce(r.PathValue("frame"))
		client := strings.Replace(frameStorageScript, "__SCRIM_BRIDGE_NONCE__", nonce, 1)
		if s.HubMode() == HubModeAccounts {
			client += strings.Replace(frameDataScript, "__SCRIM_BRIDGE_NONCE__", nonce, 1)
		}
		injected = injectAtHeadStart(injected, []byte("<script>\n"+client+"</script>\n"+frameLocalTag(id, r.PathValue("frame"))))
	}
	return injected
}

// injectFrameScript appends the framed canvas's postMessage reload listener
// (assets/frame.js). No favicon link: a framed document's icon is never shown,
// the shell's is.
func injectFrameScript(html []byte) []byte {
	return injectBeforeBodyEnd(html, []byte("<script>\n"+frameScript+"</script>\n"))
}

// injectActiveScript has a framed page tell the shell that somebody is using it
// (assets/frame-active.js), on a hub that measures that.
func (s *Server) injectActiveScript(r *http.Request, html []byte, mode canvasServeMode) []byte {
	if _, blocked := blockedPolicy(r); blocked || mode != serveFramed || !s.telemetry.Browser() {
		return html
	}
	return injectBeforeBodyEnd(html, []byte("<script>\n"+frameActiveScriptLean+"</script>\n"))
}

// lowerASCII returns a copy of b with A-Z lowercased and every other byte as it
// was, so an offset into the copy is the same place in b. bytes.ToLower gives
// no such promise: it changes the length of invalid UTF-8 and of some letters.
func lowerASCII(b []byte) []byte {
	out := bytes.Clone(b)
	for i, c := range out {
		if 'A' <= c && c <= 'Z' {
			out[i] = c + ('a' - 'A')
		}
	}
	return out
}

// injectBeforeBodyEnd inserts snippet before the last </body>, or appends it
// when the document has none.
func injectBeforeBodyEnd(html, snippet []byte) []byte {
	lower := lowerASCII(html)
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
	lower := lowerASCII(html)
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

// isDocumentNavigation reports whether r is a browser loading a page into a
// top-level window: the request the shell should answer instead. Fetch
// Metadata is the signal -- a client that sends no Sec-Fetch-Dest (curl, an
// agent fetching its own output) is not redirected, so the raw bytes stay
// addressable; it still gets them only under the CSP sandbox (see
// handleCanvas).
//
// Browsers leave the header out on plain HTTP beyond loopback, which is how a
// local daemon is reached from the LAN. There, an Accept that starts with
// text/html stands in for it.
func (s *Server) isDocumentNavigation(r *http.Request) bool {
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" {
		return dest == "document"
	}
	if s.isHub() || isLoopbackRequestHost(r.Host) {
		return false
	}
	return strings.HasPrefix(r.Header.Get("Accept"), "text/html")
}

// isLoopbackRequestHost reports whether a Host header names this machine.
func isLoopbackRequestHost(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	return mdns.IsLoopbackHost(strings.Trim(host, "[]"))
}

// shellPageURL is where a top-level navigation to a deep canvas
// page goes: the canvas shell, told which page to frame. The sub-path and the
// request's own query string travel as two parameters (page, pq), so a file
// name containing a literal "?" is never re-split, and a page that reads its
// query keeps it. The share-link secret is kept apart as the shell's own ?k=,
// since the shell request is what it authenticates.
func shellPageURL(id string, r *http.Request) string {
	q := r.URL.Query()
	k := q.Get("k")
	q.Del("k")
	v := url.Values{shellPageParam: {r.PathValue("rest")}}
	if enc := q.Encode(); enc != "" {
		v.Set(shellPageQueryParam, enc)
	}
	if k != "" {
		v.Set("k", k)
	}
	return "/c/" + id + "/?" + v.Encode()
}
