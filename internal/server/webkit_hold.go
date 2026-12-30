package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/oidc"
)

// webkitHold is how long the hub waits before it answers a WebKit browser that
// goes to a page. Between a page with a Cross-Origin-Opener-Policy and one
// without, WebKit moves the tab to another process. An answer that comes before
// the browser has noted the start of the navigation can cancel it, and then the
// page never shows: https://bugs.webkit.org/show_bug.cgi?id=325840
//
// We saw that with answers within 5 ms, and never from 10 ms on. This can go once
// the Safari versions in use have the fix.
const webkitHold = 50 * time.Millisecond

// withWebKitHold holds every page, not only those with the header, since leaving
// one hangs too. Over plain HTTP a browser sends no Sec-Fetch-*, but ignores the
// header as well.
func withWebKitHold(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if oidc.IsTopLevelNavigation(r) && isWebKit(r.UserAgent()) {
			select {
			case <-time.After(webkitHold):
			case <-r.Context().Done():
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// isWebKit reports whether a User-Agent is Safari's engine, which every browser
// on iOS has. Chromium's claims to be AppleWebKit too, but also names Chrome.
func isWebKit(agent string) bool {
	return strings.Contains(agent, "AppleWebKit/") && !strings.Contains(agent, "Chrome/")
}
