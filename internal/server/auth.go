package server

import (
	"context"
	"crypto/subtle"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/hostcheck"
	"github.com/jedwards1230/scrim/internal/mdns"
)

const (
	// tokenQueryParam is the query parameter a fresh browser hit (or the
	// CLI's own apiclient calls) presents the capability token in.
	tokenQueryParam = "t"
	// authCookieName is the cookie set on a valid ?t= hit so subsequent
	// requests from the same browser (including the SSE endpoint's own
	// EventSource request and injected static assets) don't need the query
	// param repeated.
	authCookieName = "scrim_token"
	// authCookieMaxAge is how long the auth cookie is valid for once set.
	// It doesn't need to survive a daemon restart -- a fresh daemon mints a
	// fresh token and the old cookie simply fails validation -- so this is
	// a generous but bounded lifetime rather than a persistent session.
	authCookieMaxAge = 24 * time.Hour
)

// apiRoutePrefix is the control-surface prefix exempted from the
// redirect-after-query-token behavior below (see withAuth): it's
// programmatic traffic from the CLI's own apiclient, which presents the
// token on every single call and expects a direct response, not a 302 --
// redirecting would silently turn a POST/DELETE into a GET (browsers and
// Go's http.Client alike drop the body and switch method on a 301/302/303
// redirect), and apiclient's http.Client has no cookie jar to carry the
// cookie across the hop anyway.
const apiRoutePrefix = "/api/"

// withAuth wraps next with capability-token gating. Unless the daemon was
// started with --no-auth, every request to every route it serves -- the
// index page, static canvas assets, the per-canvas SSE endpoint, and the
// /api/* control surface alike -- must present a valid token, either as a
// "?t=" query parameter or as a previously-set cookie. Anything else gets
// 401.
//
// A valid "?t=" hit against a browser-facing route (anything other than
// /api/*) sets the cookie and then redirects to the same URL with the
// token stripped from the query string, rather than serving the request
// directly -- so the token doesn't linger in the URL bar, browser history,
// or a copied/shared link. The redirected request then serves normally,
// authenticated by the cookie set moments earlier.
//
// Two more checks concern a browser on the same machine or network:
//
//   - a write another origin asks for is refused, whatever it carries. A cookie
//     belongs to a host and not to a port, so a page from any other server on
//     localhost sends this daemon's cookie along;
//   - with --no-auth, only hostnames known to be this machine's are answered
//     (see hostcheck), or a web page could point its own hostname here and read
//     everything. With a token there is nothing to check: such a page has none.
func (s *Server) withAuth(next http.Handler) http.Handler {
	gate := func(w http.ResponseWriter, r *http.Request) {
		// secure=false: the default daemon serves plain HTTP on localhost (or
		// the LAN) and never terminates TLS, so a Secure cookie would simply
		// never be sent back -- auth would break outright rather than harden.
		// The hub's caller passes true (see hubgate.go); that asymmetry is the
		// whole reason this is a parameter and not a constant.
		checkToken(w, r, next, s.token, false)
	}
	if s.cfg.NoAuth {
		// The CLI and the printed URLs use the name the daemon binds to.
		names := append(strings.Split(s.cfg.AllowHost, ","), s.cfg.Host)
		if mdns.Advertises(s.cfg.Host, s.cfg.NoMDNS) {
			names = append(names, mdns.ServiceHost)
		}
		hosts := hostcheck.New(names)
		gate = func(w http.ResponseWriter, r *http.Request) {
			if !hosts.Allows(r.Host) {
				hostcheck.Refused(w, "--allow-host")
				return
			}
			next.ServeHTTP(w, r)
		}
	}
	return refuseCrossOriginWrites(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The shell's sandboxed canvas frame runs on an opaque origin, so its
		// requests carry no cookie; its frame token (in the path) is the whole
		// credential there. Token-only on purpose: a frame path never falls
		// back to the cookie, so canvas content under __raw is never served on
		// any other basis. --no-auth needs the token too: these routes let any
		// origin read the answer.
		if id, tok, ok := framePathParts(r.URL.Path); ok {
			s.serveFrameRead(w, r, next, id, tok)
			return
		}
		gate(w, r)
	}))
}

// refuseCrossOriginWrites answers 403 to an unsafe method a browser sends on
// behalf of another origin, going by Sec-Fetch-Site and Origin. Clients that are
// not browsers send neither and pass.
func refuseCrossOriginWrites(next http.Handler) http.Handler {
	origins := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origins.Check(r) != nil {
			http.Error(w, "forbidden: this request came from another site", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// checkToken implements the capability-token check shared by withAuth (the
// default daemon's own token) and withHubGate's read gate (the hub's
// separate, optional read token, see hubgate.go): a valid "?t=" hit against
// a browser-facing route sets the cookie and redirects to a token-stripped
// URL (see withAuth's doc comment for the full rationale); an "?api/*" hit
// serves directly instead, since a redirect would silently turn a
// POST/DELETE into a GET; a valid cookie with no query token serves
// directly; anything else is a 401. It's factored out purely so both
// callers reuse this exact battle-tested logic against a different expected
// token, not because the two auth models are otherwise related.
//
// secure sets the cookie's Secure attribute, and is a parameter rather than a
// constant because the two callers sit behind genuinely different transports:
// the local daemon (withAuth) serves plain HTTP, where a Secure cookie is
// never sent back at all, while the hub (withHubGate) is fronted by an HTTPS
// reverse proxy and must have it. Deciding it here from r.TLS would be exactly
// backwards -- the proxy terminates TLS, so r.TLS is nil on precisely the
// requests that need Secure set. It is an operator flag instead
// (--oidc-secure-cookies, the same one governing the OIDC cookies).
func checkToken(w http.ResponseWriter, r *http.Request, next http.Handler, expectedToken string, secure bool) {
	if queryToken := r.URL.Query().Get(tokenQueryParam); queryToken != "" {
		// A present-but-wrong "?t=" is a hard 401, even if the request also
		// carries a valid session cookie from an earlier hit: an explicit
		// bad token in the query string is deliberately not silently
		// ignored in favor of falling back to cookie auth.
		if !constantTimeEqual(queryToken, expectedToken) {
			http.Error(w, "unauthorized: invalid token", http.StatusUnauthorized)
			return
		}
		//nolint:gosec // G124 false positive: HttpOnly/SameSite are set and Secure is the runtime `secure` parameter, which gosec can't evaluate -- it only accepts a literal true, which is precisely what the local daemon must not have.
		http.SetCookie(w, &http.Cookie{
			Name:     authCookieName,
			Value:    expectedToken,
			Path:     "/",
			MaxAge:   int(authCookieMaxAge.Seconds()),
			HttpOnly: true,
			Secure:   secure,
			SameSite: http.SameSiteLaxMode,
		})
		if strings.HasPrefix(r.URL.Path, apiRoutePrefix) {
			next.ServeHTTP(w, r)
			return
		}
		//nolint:gosec // G710 false positive: urlWithoutToken returns u.EscapedPath() plus query -- a path only, no scheme or host, so it can't leave this origin.
		http.Redirect(w, r, urlWithoutToken(r.URL), http.StatusFound)
		return
	}

	if cookie, err := r.Cookie(authCookieName); err == nil && constantTimeEqual(cookie.Value, expectedToken) {
		next.ServeHTTP(w, r)
		return
	}

	http.Error(w, "unauthorized: missing or invalid token", http.StatusUnauthorized)
}

// urlWithoutToken returns the path (and any other query parameters) of u,
// with the "t" capability-token query parameter removed -- the redirect
// target for a request that just proved it holds a valid token via the
// query string.
func urlWithoutToken(u *url.URL) string {
	q := u.Query()
	q.Del(tokenQueryParam)
	target := u.EscapedPath()
	if encoded := q.Encode(); encoded != "" {
		target += "?" + encoded
	}
	return target
}

// constantTimeEqual reports whether a and b are equal, using
// crypto/subtle.ConstantTimeCompare rather than a plain string/byte-slice
// comparison, so that checking a guessed token against the real one can't be
// timed to find where they first diverge. ConstantTimeCompare itself
// returns 0 immediately (without an early byte-content comparison) when the
// two inputs have different lengths, so this leaks only the token's length,
// never any of its content.
func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// serveFrameRead authorizes a request on the framed-canvas path
// (/c/{id}/__raw/{token}/...) by its frame token alone -- see frames.go. Only
// GET/HEAD: the token is a read capability, and nothing under the path accepts
// a write. A refused token is a plain 404, never a login redirect: the request
// comes from inside a frame (or a copied frame URL), where a login page would
// only render inside the canvas area. The shell recovers a dead frame on its
// own by reloading itself, which mints a fresh token.
func (s *Server) serveFrameRead(w http.ResponseWriter, r *http.Request, next http.Handler, id, tok string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	g, allowed, review := s.frameAccess(id, tok)
	if !allowed {
		http.NotFound(w, r)
		return
	}
	// A document that was served without the block can't be given it any more, nor
	// the other way around. The shell reloads itself, and so mints another token.
	if g.blocked != s.blocks(id) || g.blocked && !cleanPath(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	if g.blocked {
		if s.isDocumentNavigation(r) { // in a tab of its own, with no shell to hold it
			http.Redirect(w, r, "/c/"+id+"/", http.StatusFound) //nolint:gosec // a validated id under a fixed path on this hub
			return
		}
		sandbox := blockedSandbox
		if g.snapshot != "" {
			sandbox = historySandboxPolicy
		}
		csp := blockedPageCSP(s.frameAddress(r, id, tok), sandbox)
		r = r.WithContext(context.WithValue(r.Context(), blockedFrameKey{}, csp))
		w.Header().Set("X-DNS-Prefetch-Control", "off")
		review = false // it tells the shell what a page says about itself
	}
	if g.snapshot != "" {
		r = r.WithContext(context.WithValue(r.Context(), historyFrameKey{}, g.snapshot))
	}
	if review && r.Method == http.MethodGet {
		r = r.WithContext(context.WithValue(r.Context(), reviewFrameKey{}, true))
	}
	next.ServeHTTP(w, r)
}
