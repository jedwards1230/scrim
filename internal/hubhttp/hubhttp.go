// Package hubhttp is the HTTP client for requests that carry a hub credential.
// It never follows a redirect: net/http sends the Authorization header along to
// another port or a subdomain of the same host, and to plain http, and a
// redirected upload would hand the canvas over too.
package hubhttp

import (
	"fmt"
	"net/http"
)

// Client sends a request to a hub and returns a redirect as the answer. Pass
// the answer to Redirected. Bound each request with its context.
var Client = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Redirected returns an error when resp is a redirect, saying what to do.
func Redirected(resp *http.Response) error {
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return nil
	}
	to := "elsewhere"
	if loc, err := resp.Location(); err == nil {
		to = fmt.Sprintf("to %q", loc.Scheme+"://"+loc.Host)
	}
	return fmt.Errorf("%s redirects %s, and scrim does not send a hub login through a redirect; use the hub's own URL", resp.Request.URL.Host, to)
}
