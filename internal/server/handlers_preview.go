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
const previewCSP = "sandbox; default-src 'none'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; font-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"

func (s *Server) wantsCanvasPreview(r *http.Request) bool {
	return s.isHub() && r.URL.RawQuery == previewQuery
}

// Only a thumbnail the browser actually loads mints a frame token. Reuse the
// normal canvas capability so revocation applies to previews and their assets.
func (s *Server) redirectCanvasPreview(w http.ResponseWriter, r *http.Request, info canvas.Info) {
	token, err := s.mintViewerFrameToken(r, info, "")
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
	w.Header().Set("Content-Security-Policy", previewCSP)
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-DNS-Prefetch-Control", "off")
	// This policy is stricter than a blocked page's, which would replace it.
	r = r.WithContext(context.WithValue(r.Context(), blockedFrameKey{}, nil))
	s.serveCanvas(w, r, servePreview)
}
