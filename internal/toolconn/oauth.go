package toolconn

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

// The sign-in at a tool server, by the MCP authorization specification. The
// SDK's lower-level pieces read the metadata. Its AuthorizationCodeHandler isn't
// used: it holds one login for the whole process, and its refresh neither sends
// `resource` nor says when a refresh token was replaced.

// issuerTTL is how long an authorization server's metadata is reused for
// refreshing. A new sign-in always reads it again.
const issuerTTL = time.Hour

// offlineAccess asks for a login that outlives the person's own session at the
// authorization server. scrim never wants one, whatever a server suggests.
const offlineAccess = "offline_access"

// issuer is what the hub needs to know of an authorization server.
type issuer struct {
	authorize, token, revoke string
	// namesItself says that it puts `iss` in every callback (RFC 9207).
	namesItself bool
	// secretInBody is for a server that doesn't take the client's secret as HTTP
	// Basic.
	secretInBody bool
	readAt       time.Time
}

// resourceOf asks srv what its logins are for, and which scopes to ask for.
func (m *Manager) resourceOf(ctx context.Context, srv *Server) (resource string, scopes []string, err error) {
	client := m.metadataClient(srv.origin)
	metadataURL, challenged, err := m.challenge(ctx, srv)
	if err != nil {
		return "", nil, err
	}
	var prm *oauthex.ProtectedResourceMetadata
	for _, at := range metadataPlaces(srv, metadataURL) {
		if prm, err = oauthex.GetProtectedResourceMetadata(ctx, at.url, at.resource, client); err == nil {
			break
		}
	}
	if err != nil {
		var known *Fault
		if errors.As(err, &known) || ctx.Err() != nil {
			return "", nil, reach(err)
		}
		return "", nil, fault("it does not describe its sign-in for this address")
	}
	if !slices.Contains(prm.AuthorizationServers, srv.Issuer) {
		return "", nil, fault("it does not name the listed issuer")
	}
	if challenged != nil {
		scopes = challenged
	} else {
		scopes = prm.ScopesSupported
	}
	scopes = slices.DeleteFunc(slices.Clone(scopes), func(s string) bool { return s == "" || s == offlineAccess })
	return prm.Resource, scopes, nil
}

// challenge makes one request without a login to see what the server asks for.
// A server that doesn't say is not an error: its metadata has standard places.
func (m *Manager) challenge(ctx context.Context, srv *Server) (metadataURL string, scopes []string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		return "", nil, reach(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := m.credentialClient(srv.origin).Do(req)
	if err != nil {
		return "", nil, reach(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		return "", nil, nil
	}
	challenges, err := oauthex.ParseWWWAuthenticate(resp.Header.Values("WWW-Authenticate"))
	if err != nil {
		return "", nil, nil
	}
	for _, c := range challenges {
		if c.Scheme != "bearer" {
			continue
		}
		if scope, ok := c.Params["scope"]; ok {
			scopes = strings.Fields(scope)
		}
		return c.Params["resource_metadata"], scopes, nil
	}
	return "", nil, nil
}

type metadataPlace struct{ url, resource string }

// metadataPlaces lists where srv's protected-resource metadata may be: where it
// said, or else the two standard places (RFC 9728, section 3.1).
func metadataPlaces(srv *Server, said string) []metadataPlace {
	if said != "" {
		return []metadataPlace{{said, srv.URL}}
	}
	const wellKnown = "/.well-known/oauth-protected-resource"
	u, _ := url.Parse(srv.URL) // checked when the config was read
	root := u.Scheme + "://" + u.Host
	places := []metadataPlace{{root + wellKnown, root}}
	if path := strings.TrimSuffix(u.EscapedPath(), "/"); path != "" {
		places = append([]metadataPlace{{root + wellKnown + path, srv.URL}}, places...)
	} else {
		places = append([]metadataPlace{{root + wellKnown, srv.URL}}, places...)
	}
	return places
}

// issuerOf reads the metadata of srv's authorization server.
func (m *Manager) issuerOf(ctx context.Context, srv *Server, fresh bool) (issuer, error) {
	m.mu.Lock()
	known, ok := m.issuers[srv.Name]
	m.mu.Unlock()
	if ok && !fresh && m.now().Sub(known.readAt) < issuerTTL {
		return known, nil
	}
	meta, err := auth.GetAuthServerMetadata(ctx, srv.Issuer, m.metadataClient(srv.issuerOrigin))
	switch {
	case err != nil:
		return issuer{}, reach(err)
	case meta == nil:
		return issuer{}, fault("its issuer publishes no metadata")
	case meta.Issuer != srv.Issuer:
		return issuer{}, fault("its issuer calls itself something else")
	case !slices.Contains(meta.CodeChallengeMethodsSupported, "S256"):
		return issuer{}, fault("its issuer does not support PKCE with S256")
	}
	// The issuer is where the client's secret and every login may go, so its
	// endpoints have to be on it.
	for _, raw := range []string{meta.AuthorizationEndpoint, meta.TokenEndpoint, meta.RevocationEndpoint} {
		if raw == "" && raw == meta.RevocationEndpoint {
			continue // optional
		}
		u, err := url.Parse(raw)
		if err != nil || u.User != nil || originOf(u) != srv.issuerOrigin {
			return issuer{}, fault("its issuer's endpoints are on another host")
		}
	}
	methods := meta.TokenEndpointAuthMethodsSupported
	found := issuer{
		authorize:    meta.AuthorizationEndpoint,
		token:        meta.TokenEndpoint,
		revoke:       meta.RevocationEndpoint,
		namesItself:  meta.AuthorizationResponseIssParameterSupported,
		secretInBody: len(methods) > 0 && !slices.Contains(methods, "client_secret_basic"),
		readAt:       m.now(),
	}
	m.mu.Lock()
	m.issuers[srv.Name] = found
	m.mu.Unlock()
	return found, nil
}

// authorizeURL is where the person's browser goes to sign in.
func authorizeURL(srv *Server, is issuer, f *flow, state string, scopes []string) (string, error) {
	u, err := url.Parse(is.authorize)
	if err != nil {
		return "", fault("its issuer's endpoints are not valid")
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", srv.ClientID)
	q.Set("redirect_uri", f.redirect)
	q.Set("state", state)
	q.Set("code_challenge", oauth2.S256ChallengeFromVerifier(f.verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("resource", f.resource)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// checkCallback decides whether a callback came from the authorization server
// this sign-in went to (RFC 9207), before anything else in it is believed.
func checkCallback(q url.Values, srv *Server, is issuer) error {
	for _, name := range []string{"iss", "code", "error"} {
		if len(q[name]) > 1 {
			return ErrFlow
		}
	}
	iss, given := q.Get("iss"), q.Has("iss")
	if given && iss != srv.Issuer || !given && is.namesItself {
		return fault("the sign-in was answered by another issuer")
	}
	return nil
}

// errGrantOver is an authorization server saying that a login is over for good.
var errGrantOver = errors.New("toolconn: invalid_grant")

// tokenFor trades a code or a refresh token for a login to resource.
func (m *Manager) tokenFor(ctx context.Context, srv *Server, is issuer, resource string, form url.Values) (token, error) {
	form.Set("resource", resource)
	resp, err := m.postForm(ctx, srv, is, is.token, form)
	if err != nil {
		return token{}, reach(err)
	}
	body, err := readAll(resp)
	if err != nil {
		return token{}, reach(err)
	}
	if resp.StatusCode != http.StatusOK {
		var said struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &said)
		switch said.Error {
		case "invalid_grant":
			return token{}, errGrantOver
		case "invalid_client", "unauthorized_client":
			return token{}, fault("its issuer refused scrim's client: check client_id and client_secret_file")
		case "invalid_target":
			return token{}, fault("its issuer does not give logins for this address")
		default:
			return token{}, fault("its issuer did not give a login")
		}
	}
	var got struct {
		Access    string      `json:"access_token"`
		Type      string      `json:"token_type"`
		Refresh   string      `json:"refresh_token"`
		ExpiresIn json.Number `json:"expires_in"`
	}
	if json.Unmarshal(body, &got) != nil || got.Access == "" || !strings.EqualFold(got.Type, "Bearer") {
		return token{}, fault("its issuer did not give a login scrim can use")
	}
	if !meantFor(got.Access, resource, srv.Issuer) {
		return token{}, fault("its issuer gave a login that is for something else")
	}
	t := token{Access: got.Access, Refresh: got.Refresh, Resource: resource}
	if seconds, err := got.ExpiresIn.Float64(); err == nil && seconds > 0 {
		t.Expiry = m.now().Add(time.Duration(min(seconds, 1e8)) * time.Second)
	}
	return t, nil
}

// meantFor reports false for an access token that says it is for something
// else. Most say nothing a client can read, and an audience can be any name an
// authorization server knows its resource by, so only two things tell: another
// issuer, and audiences that are addresses of which none is the resource. The
// tool server is what has to check the rest.
func meantFor(access, resource, iss string) bool {
	parts := strings.Split(access, ".")
	if len(parts) != 3 {
		return true
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return true
	}
	var claims struct {
		Issuer   string          `json:"iss"`
		Audience json.RawMessage `json:"aud"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return true
	}
	if claims.Issuer != "" && claims.Issuer != iss {
		return false
	}
	var audiences []string
	if json.Unmarshal(claims.Audience, &audiences) != nil {
		var one string
		if json.Unmarshal(claims.Audience, &one) != nil {
			return true
		}
		audiences = []string{one}
	}
	addresses := slices.DeleteFunc(slices.Clone(audiences), func(a string) bool {
		u, err := url.Parse(a)
		return err != nil || u.Host == ""
	})
	return len(addresses) == 0 || oauthex.MatchesResource(addresses, resource)
}

// revoke tells the authorization server that a login is over (RFC 7009). It is
// a courtesy to the person: by now the hub can no longer use it.
func (m *Manager) revoke(ctx context.Context, srv *Server, t token) error {
	is, err := m.issuerOf(ctx, srv, false)
	if err != nil || is.revoke == "" {
		return err
	}
	// The access token too: revoking a refresh token need not end it.
	for _, one := range []struct{ value, kind string }{{t.Refresh, "refresh_token"}, {t.Access, "access_token"}} {
		if one.value == "" {
			continue
		}
		resp, postErr := m.postForm(ctx, srv, is, is.revoke, url.Values{"token": {one.value}, "token_type_hint": {one.kind}})
		if postErr != nil {
			err = reach(postErr)
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			err = fault("its issuer did not revoke the login")
		}
	}
	return err
}

// postForm sends form to one of the issuer's endpoints as scrim's client there.
func (m *Manager) postForm(ctx context.Context, srv *Server, is issuer, to string, form url.Values) (*http.Response, error) {
	basic := srv.clientSecret != "" && !is.secretInBody
	if !basic {
		form.Set("client_id", srv.ClientID)
		if srv.clientSecret != "" {
			form.Set("client_secret", srv.clientSecret)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if basic {
		// Both halves are form-encoded first (RFC 6749, section 2.3.1).
		req.SetBasicAuth(url.QueryEscape(srv.ClientID), url.QueryEscape(srv.clientSecret))
	}
	return m.credentialClient(srv.issuerOrigin).Do(req)
}
