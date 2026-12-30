package server

import (
	"context"
	"net/http"

	"github.com/jedwards1230/scrim/internal/canvas"
)

const previewQuery = "__scrim_preview"

// Keep local artwork and styles, but never start scripts, third-party loads,
// or nested documents just because the gallery opened. This response policy
// also applies outside the gallery's scriptless iframe.
var previewCSP = previewCSPAt("'self'")

// previewCSPAt is the policy with own as the only place to load from. For a
// blocked canvas that is its frame address, as on its page (pagetools_block.go).
func previewCSPAt(own string) string {
	return "sandbox; default-src 'none'; img-src " + own + " data:; style-src " + own + " 'unsafe-inline'; font-src " + own +
		" data:; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"
}

func (s *Server) wantsCanvasPreview(r *http.Request) bool {
	return s.isHub() && r.URL.RawQuery == previewQuery
}

// Only a thumbnail the browser actually loads mints a frame token. Reuse the
// normal canvas capability so revocation applies to previews and their assets.
func (s *Server) redirectCanvasPreview(w http.ResponseWriter, r *http.Request, info canvas.Info) {
	token, err := s.mintViewerFrameToken(r, info, "", true)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	allowFraming(w)
	location := canvasFrameRoot(info.ID, token) + "?" + previewQuery
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	//nolint:gosec // G710 false positive: relative path built from a validated ID and a server-minted token.
	http.Redirect(w, r, location, http.StatusFound)
}

func (s *Server) serveCanvasPreview(w http.ResponseWriter, r *http.Request) {
	csp := previewCSP
	if _, ok := blockedPolicy(r); ok {
		csp = previewCSPAt(s.frameAddress(r, r.PathValue("id"), r.PathValue("frame")))
	}
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-DNS-Prefetch-Control", "off")
	// It runs no script, not the guard's either, so the page's frame never gets it.
	r = r.WithContext(context.WithValue(r.Context(), blockedFrameKey{}, nil))
	s.serveCanvas(w, r, servePreview)
}
