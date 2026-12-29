package server

import (
	"bytes"
	_ "embed"
	"net/http"
	"path"
	"regexp"
	"strings"
)

// The block: what a page with tools is served with, so that what it reads can't
// leave the page. Its author wrote the page and may want that data, so nothing
// here relies on the page's own code. What each part is for:
//
//   - The sandbox has no forms, pop-ups or downloads.
//   - The Content-Security-Policy names the page's own frame address and not
//     'self', which is the whole hub: another address there can take data for
//     whoever holds a link or token to it. The shell's frame-src names the same
//     address, which is what stops the frame from navigating away.
//   - A policy ignores the path after a redirect, so nothing below the frame
//     address redirects (cleanPath).
//   - The guard (assets/frame-guard.js) runs before the page's own code. It takes
//     away what no policy covers in every browser, WebRTC above all.
//   - Only HTML pages get to run script, because only they have the guard. Every
//     other file, whatever a browser would make of it, is served without.
//   - Connection-Allowlist repeats the limit where a browser knows it.
//
// The shell in turn offers the frame nothing that reaches another person. See
// docs/threat-model.md for what this does not stop.

//go:embed assets/frame-guard.js
var frameGuardScript string

//go:embed assets/frame-tools.js
var frameToolsScript string

const (
	// blockedSandbox is frameSandboxPolicy on a blocked canvas.
	blockedSandbox = "allow-scripts allow-modals"
	// blockedFileCSP is for everything but the page itself: no script.
	blockedFileCSP = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:; media-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"
)

// blockedFrameKey carries the policy of a blocked canvas's pages from the gate
// to the handlers. Its absence means that the canvas isn't blocked.
type blockedFrameKey struct{}

// blockedPageCSP is the policy of a blocked page served below root, its frame
// address with the origin.
func blockedPageCSP(root, sandbox string) string {
	return "sandbox " + sandbox + "; default-src " + root + " data: blob: 'unsafe-inline' 'unsafe-eval'; " +
		"connect-src " + root + " data: blob:; frame-src 'none'; object-src 'none'; form-action 'none'; base-uri 'none'; " +
		"frame-ancestors 'self'; require-trusted-types-for 'script'"
}

// blockedShellCSP is shellCSP where the frame may hold this one canvas only.
func blockedShellCSP(root string) string {
	return "frame-src " + root + "; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"
}

// setBlockedShellPolicy is for a page of scrim's own that frames a blocked
// canvas. Cutting it off from the window that opened it keeps that one from
// reaching the frame.
func (s *Server) setBlockedShellPolicy(w http.ResponseWriter, r *http.Request, id, tok string) {
	w.Header().Set("Content-Security-Policy", blockedShellCSP(s.frameAddress(r, id, tok)))
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
}

// framesBlocked reports whether r, a storage request of a browser session, comes
// from a shell whose frame has the block, or canvas id needs none. A tab from
// before the block may still hold a page that can pass on what it reads.
func (s *Server) framesBlocked(r *http.Request, id string) bool {
	if !s.blocks(id) {
		return true
	}
	g, ok := s.frames.lookup(r.Header.Get(frameHeader), id)
	return ok && g.blocked && g.snapshot == "" && g.sessionID == sessionIDFrom(r.Context())
}

// frameHeader carries the shell's frame token to the storage API.
const frameHeader = "X-Scrim-Frame"

// frameAddress is canvasFrameRoot with the hub's origin, for a policy to name.
func (s *Server) frameAddress(r *http.Request, id, tok string) string {
	origin := s.publicOrigin
	if origin == "" {
		// Only what a policy can hold as a host, or a header could add to it.
		if !hostPattern.MatchString(r.Host) {
			return "'none'"
		}
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		origin = scheme + "://" + r.Host
	}
	return origin + canvasFrameRoot(id, tok)
}

var hostPattern = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9.-]+)(:[0-9]+)?$`)

// blockedPolicy returns the policy for a page of a blocked canvas, or false for
// a request that isn't for one.
func blockedPolicy(r *http.Request) (string, bool) {
	csp, ok := r.Context().Value(blockedFrameKey{}).(string)
	return csp, ok
}

// framedCSP is the policy a framed response starts with. A blocked canvas's is the
// strictest one, which openPage replaces for a page.
func framedCSP(r *http.Request, sandbox string) string {
	if _, ok := blockedPolicy(r); ok {
		return blockedFileCSP
	}
	return "sandbox " + sandbox
}

// unframedCSP is the policy of canvas id's files outside the shell's frame, where
// nothing holds a page.
func (s *Server) unframedCSP(id string) string {
	if s.blocks(id) {
		return blockedFileCSP
	}
	return "sandbox " + frameSandboxPolicy
}

// cleanPath reports whether the mux takes p as it is. It redirects any other
// path to the clean one, which may be anywhere on the hub.
func cleanPath(p string) bool {
	clean := path.Clean(p)
	if strings.HasSuffix(p, "/") {
		clean += "/"
	}
	return clean == p
}

// shadowRootMode finds the attribute that makes the parser build a shadow root.
// In a closed one, no script can look for a nested frame.
var shadowRootMode = regexp.MustCompile(`(?i)([\s/"'])shadowrootmode`)

// openPage lets an HTML page of a blocked canvas run its script, now that page
// has the guard: it sets the page's policy and returns the page with the guard
// ahead of everything. On any other canvas it returns page as it is.
func openPage(w http.ResponseWriter, r *http.Request, page []byte) []byte {
	csp, ok := blockedPolicy(r)
	if !ok {
		return page
	}
	setPagePolicy(w, csp)
	return guarded(page)
}

func setPagePolicy(w http.ResponseWriter, csp string) {
	h := w.Header()
	h.Set("Content-Security-Policy", csp)
	h.Set("Connection-Allowlist", "(response-origin)")
}

func guarded(page []byte) []byte {
	page = bytes.TrimPrefix(page, []byte("\xef\xbb\xbf")) // text by now, which would end the head
	page = shadowRootMode.ReplaceAll(page, []byte("${1}data-shadowrootmode"))
	// The page's own doctype and opening tags still work after this one.
	return append([]byte("<!doctype html>\n<script>\n"+frameGuardLean+"</script>\n"), page...)
}

var (
	frameGuardLean = withoutComments(frameGuardScript)
	frameToolsLean = withoutComments(frameToolsScript)
)

// injectTools adds scrim.use("tools") to a page that lists tools. proof is this
// document's documentProof.
func injectTools(page []byte, bridge, proof string) []byte {
	js := strings.NewReplacer("__SCRIM_BRIDGE_NONCE__", bridge, "__SCRIM_PAGE_PROOF__", proof).Replace(frameToolsLean)
	return injectAtHeadStart(page, []byte(placeholderStyle+"<script>\n"+js+"</script>\n"))
}

// placeholderStyle is the ready-made look of a part of a page that has no data
// yet. :where() keeps it weaker than anything the page says.
const placeholderStyle = `<style>
:where(.scrim-placeholder) {
  display: block; box-sizing: border-box; padding: 0.75em 1em; border-radius: 0.5rem;
  border: 1px dashed rgb(128 128 128 / 0.6); background: rgb(128 128 128 / 0.1); opacity: 0.85;
}
</style>
`
