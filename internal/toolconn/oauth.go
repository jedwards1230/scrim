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
	authorize, token, revoke, registration, jwks string
	clientID                                     string
	canRefresh                                   bool
	// namesItself says that it puts `iss` in every callback (RFC 9207).
	namesItself bool
	// secretInBody is for a server that doesn't take the client's secret as HTTP
	// Basic.
	secretInBody bool
	readAt       time.Time
}

// resourceOf asks srv what its logins are for, and which scopes to ask for.
func (m *Manager) resourceOf(ctx context.Context, srv *Server) (resource string, scopes []string, err error) {
	if srv.Personal && srv.Issuer == "" {
		return "", nil, fault("list its OAuth issuer before connecting")
	}
	said, err := m.challenge(ctx, srv)
	if err != nil {
		return "", nil, err
	}
	prm, err := m.resourceMetadata(ctx, srv, said.metadataURL)
	if err != nil {
		return "", nil, err
	}
	if !slices.Contains(prm.AuthorizationServers, srv.Issuer) {
		return "", nil, fault("it does not name the listed issuer")
	}
	if said.scopes != nil {
		scopes = said.scopes
	} else if !srv.Personal {
		// Operator suggestions keep their existing provider-specific defaults.
		// A personal server's supported scopes are not all required scopes.
		scopes = prm.ScopesSupported
	}
	// Split them again: one entry of the metadata can hold several.
	scopes = slices.DeleteFunc(strings.Fields(strings.Join(scopes, " ")), func(s string) bool { return s == offlineAccess })
	return prm.Resource, scopes, nil
}

// resourceMetadata reads srv's description of its sign-in, at the address it
// gave or else at the standard places. It is errUndescribed only if each of them
// answered that there is nothing.
func (m *Manager) resourceMetadata(ctx context.Context, srv *Server, at string) (prm *oauthex.ProtectedResourceMetadata, err error) {
	client := m.metadataClient(srv, srv.origin)
	last := &lastAnswer{next: client.Transport}
	client.Transport = last
	undescribed := true
	for _, at := range metadataPlaces(srv, at) {
		last.nothing = false
		if prm, err = oauthex.GetProtectedResourceMetadata(ctx, at.url, at.resource, client); err == nil {
			return prm, nil
		}
		undescribed = undescribed && last.nothing
	}
	var known *Fault
	switch {
	case errors.As(err, &known) || ctx.Err() != nil:
		return nil, reach(err)
	case undescribed:
		return nil, errUndescribed
	}
	return nil, fault("it does not describe its sign-in in a way the hub can use")
}

// lastAnswer notes whether the last answer said that nothing is there. An outage,
// a limit or a refusal doesn't say that.
type lastAnswer struct {
	next    http.RoundTripper
	nothing bool
}

func (l *lastAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	l.nothing = false
	resp, err := l.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusGone:
		l.nothing = true
	case http.StatusOK: // a site that answers every address with its page
		l.nothing = isPage(resp)
	}
	return resp, nil
}

func isPage(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html")
}

// answer is what a server said to a request without a login.
type answer struct {
	status      int
	page        bool // a web page, which no MCP server answers with
	metadataURL string
	scopes      []string
}

// challenge makes one request without a login to see what the server asks for.
// A server that doesn't say is not an error: its metadata has standard places.
func (m *Manager) challenge(ctx context.Context, srv *Server) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		return answer{}, reach(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := m.credentialClient(srv, srv.origin).Do(req)
	if err != nil {
		return answer{}, reach(err)
	}
	_ = resp.Body.Close()
	said := answer{status: resp.StatusCode, page: isPage(resp)}
	if resp.StatusCode != http.StatusUnauthorized {
		return said, nil
	}
	challenges, err := oauthex.ParseWWWAuthenticate(resp.Header.Values("WWW-Authenticate"))
	if err != nil {
		return said, nil //nolint:nilerr // the standard places are left
	}
	for _, c := range challenges {
		if c.Scheme != "bearer" {
			continue
		}
		if scope, ok := c.Params["scope"]; ok {
			said.scopes = strings.Fields(scope)
		}
		said.metadataURL = c.Params["resource_metadata"]
		return said, nil
	}
	return said, nil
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
	rootResource := root
	if srv.Personal {
		// The root location can describe the MCP endpoint, but must not swap
		// its exact resource indicator for a grant to the entire origin.
		rootResource = srv.URL
	}
	places := []metadataPlace{{root + wellKnown, rootResource}}
	if path := strings.TrimSuffix(u.EscapedPath(), "/"); path != "" {
		places = append([]metadataPlace{{root + wellKnown + path, srv.URL}}, places...)
	} else if !srv.Personal {
		places = append([]metadataPlace{{root + wellKnown, srv.URL}}, places...)
	}
	return places
}

// issuerOf reads the metadata of srv's authorization server.
func (m *Manager) issuerOf(ctx context.Context, srv *Server, fresh bool) (issuer, error) {
	if srv.Personal {
		if srv.clientSecret != "" || srv.ClientSecretFile != "" {
			return issuer{}, fault("personal connectors cannot use a client secret")
		}
	} else if !fresh {
		m.mu.Lock()
		known, ok := m.issuers[srv.Name]
		m.mu.Unlock()
		if ok && m.now().Sub(known.readAt) < issuerTTL {
			return known, nil
		}
	}
	meta, err := auth.GetAuthServerMetadata(ctx, srv.Issuer, m.metadataClient(srv, srv.issuerOrigin))
	switch {
	case err != nil:
		return issuer{}, reach(err)
	case meta == nil:
		return issuer{}, fault("its issuer publishes no metadata")
	case meta.Issuer != srv.Issuer:
		return issuer{}, fault("its issuer calls itself something else")
	case !slices.Contains(meta.CodeChallengeMethodsSupported, "S256"):
		return issuer{}, gap("its issuer does not support PKCE with S256")
	}
	if meta.AuthorizationEndpoint == "" || meta.TokenEndpoint == "" {
		return issuer{}, gap("its issuer's metadata lacks an authorization or token endpoint")
	}
	// The issuer is where the client's secret and every login may go, so its
	// endpoints have to be on it.
	endpoints := []string{meta.AuthorizationEndpoint, meta.TokenEndpoint, meta.RevocationEndpoint}
	var registration string
	if srv.Personal {
		if meta.JWKSURI == "" {
			return issuer{}, gap("its issuer does not publish a signing key set")
		}
		endpoints = append(endpoints, meta.JWKSURI)
	}
	if srv.Personal && fresh && srv.ClientID == "" {
		// One the hub must not use is as good as none: a person can still
		// register a client there by hand.
		u, err := url.Parse(meta.RegistrationEndpoint)
		if err == nil && u.User == nil && originOf(u) == srv.issuerOrigin && checkPersonalURL(u) == nil {
			registration = meta.RegistrationEndpoint
		}
	}
	for _, raw := range endpoints {
		if raw == "" {
			continue // revoking is optional
		}
		u, err := url.Parse(raw)
		if err != nil || u.User != nil || originOf(u) != srv.issuerOrigin {
			return issuer{}, gap("its issuer's endpoints are on another host")
		}
		if srv.Personal {
			if err := checkPersonalURL(u); err != nil {
				return issuer{}, err
			}
		}
	}
	methods := meta.TokenEndpointAuthMethodsSupported
	found := issuer{
		authorize:    meta.AuthorizationEndpoint,
		token:        meta.TokenEndpoint,
		revoke:       meta.RevocationEndpoint,
		jwks:         meta.JWKSURI,
		clientID:     srv.ClientID,
		namesItself:  meta.AuthorizationResponseIssParameterSupported,
		secretInBody: len(methods) > 0 && !slices.Contains(methods, "client_secret_basic"),
		readAt:       m.now(),
	}
	if srv.Personal {
		if !found.namesItself {
			return issuer{}, gap("its issuer does not identify itself in sign-in responses (RFC 9207)")
		}
		if !slices.Contains(methods, "none") {
			return issuer{}, gap("its issuer does not support public OAuth clients")
		}
		if len(meta.GrantTypesSupported) > 0 && !slices.Contains(meta.GrantTypesSupported, "authorization_code") {
			return issuer{}, gap("its issuer does not support authorization code grants")
		}
		found.registration = registration
		found.canRefresh = slices.Contains(meta.GrantTypesSupported, "refresh_token")
		// User-controlled metadata is not shared or cached by connector name.
		return found, nil
	}
	m.mu.Lock()
	m.issuers[srv.Name] = found
	m.mu.Unlock()
	return found, nil
}

// prepareClient selects a public client for one sign-in. The chosen ID goes
// into this flow and, after the exchange, into the encrypted grant.
func (m *Manager) prepareClient(ctx context.Context, srv *Server, is issuer, redirect string) (issuer, error) {
	if !srv.Personal || is.clientID != "" {
		return is, nil
	}
	if is.registration == "" {
		return issuer{}, fault("its issuer does not offer dynamic registration: enter a registered public client ID")
	}
	grantTypes := []string{"authorization_code"}
	if is.canRefresh {
		grantTypes = append(grantTypes, "refresh_token")
	}
	reg, err := oauthex.RegisterClient(ctx, is.registration, &oauthex.ClientRegistrationMetadata{
		ClientName:              "Scrim",
		RedirectURIs:            []string{redirect},
		TokenEndpointAuthMethod: "none",
		GrantTypes:              grantTypes,
		ResponseTypes:           []string{"code"},
	}, m.credentialClient(srv, srv.issuerOrigin))
	if err != nil {
		var known *Fault
		if errors.As(err, &known) || ctx.Err() != nil {
			return issuer{}, reach(err)
		}
		return issuer{}, fault("its issuer did not register a public client: enter a registered public client ID")
	}
	if reg.TokenEndpointAuthMethod != "none" || reg.ClientSecret != "" ||
		len(reg.ClientID) > 1024 || !slices.Equal(reg.RedirectURIs, []string{redirect}) {
		return issuer{}, fault("its issuer did not register the requested public client")
	}
	is.clientID = reg.ClientID
	return is, nil
}

// issuerForGrant uses the ID from this grant, never creates a registration on
// refresh or revoke, and never uses one connector's ID for another.
func (m *Manager) issuerForGrant(ctx context.Context, srv *Server, t token) (issuer, error) {
	if srv.Personal && (t.Resource != srv.URL || t.ClientID == "" || srv.ClientID != "" && t.ClientID != srv.ClientID) {
		return issuer{}, ErrReconnect
	}
	is, err := m.issuerOf(ctx, srv, false)
	if err == nil && srv.Personal {
		is.clientID = t.ClientID
	}
	return is, err
}

// authorizeURL is where the person's browser goes to sign in.
func authorizeURL(srv *Server, is issuer, f *flow, state string, scopes []string) (string, error) {
	u, err := url.Parse(is.authorize)
	if err != nil {
		return "", fault("its issuer's endpoints are not valid")
	}
	q := u.Query()
	if srv.Personal {
		// Don't let server-supplied query parameters prefill scope, supply a
		// request object that overrides ours, or ask for offline access.
		q = make(url.Values)
	}
	q.Set("response_type", "code")
	q.Set("client_id", is.clientID)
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
	for _, name := range []string{"state", "iss", "code", "error"} {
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
	if srv.Personal && resource != srv.URL {
		return token{}, ErrReconnect
	}
	personalRefresh := srv.Personal && form.Get("grant_type") == "refresh_token"
	form.Set("resource", resource)
	resp, err := m.postForm(ctx, srv, is, is.token, form)
	if err != nil {
		return token{}, reach(err)
	}
	body, err := readAll(resp)
	if err != nil {
		if personalRefresh && resp.StatusCode == http.StatusOK {
			return token{}, errGrantOver // the accepted refresh may have been spent
		}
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
			if srv.Personal {
				return token{}, fault("its issuer refused the public client: check its client ID and redirect URL")
			}
			return token{}, fault("its issuer refused scrim's client: check client_id and client_secret_file")
		case "invalid_target":
			return token{}, fault("its issuer does not give logins for this address")
		default:
			return token{}, fault("its issuer did not give a login")
		}
	}
	var got struct {
		Access    string      `json:"access_token"` //nolint:gosec // G117: only read here, never encoded
		Type      string      `json:"token_type"`
		Refresh   string      `json:"refresh_token"` //nolint:gosec // G117: as above
		ExpiresIn json.Number `json:"expires_in"`
	}
	if json.Unmarshal(body, &got) != nil || (srv.Personal && len(got.Refresh) > maxTokenBytes) {
		if personalRefresh {
			return token{}, errGrantOver // reject replay after an unreadable accepted refresh
		}
		return token{}, fault("its issuer did not give a login scrim can use")
	}
	// A successful refresh can rotate the refresh token before access token
	// verification. In that case persist only the refresh material so the
	// next request doesn't replay the old token or send unverified access.
	var pending token
	if personalRefresh {
		pending = token{Refresh: got.Refresh, Resource: resource, ClientID: is.clientID}
	}
	if got.Access == "" || (srv.Personal && len(got.Access) > maxTokenBytes) || !strings.EqualFold(got.Type, "Bearer") {
		return pending, fault("its issuer did not give a login scrim can use")
	}
	t := token{Access: got.Access, Refresh: got.Refresh, Resource: resource}
	if srv.Personal {
		expiry, err := m.verifyPersonalAccess(ctx, srv, is, got.Access)
		if err != nil {
			return pending, err
		}
		t.Expiry, t.ClientID = expiry, is.clientID
	} else if err := m.checkMeantFor(got.Access, resource, srv); err != nil {
		return token{}, err
	}
	if seconds, err := got.ExpiresIn.Float64(); err == nil && seconds > 0 {
		expiry := m.now().Add(time.Duration(min(seconds, 1e8)) * time.Second)
		if t.Expiry.IsZero() || expiry.Before(t.Expiry) {
			t.Expiry = expiry
		}
	}
	return t, nil
}

// checkMeantFor refuses an access token that says it is for something else, or
// for another listed server too: srv could use it there as the person.
//
// Most tokens say nothing a client can read, and an audience can be any name an
// authorization server knows its resource by. So only an issuer and audiences
// that are addresses tell anything, and the tool server has to check the rest.
//
// Servers on one origin count as one here. They are paths of one gateway, which
// gets every login for any of them anyway, and may well have one audience list.
func (m *Manager) checkMeantFor(access, resource string, srv *Server) error {
	iss, audiences := claimsOf(access)
	elsewhere := fault("its issuer gave a login that is for something else")
	if iss != "" && iss != srv.Issuer {
		return elsewhere
	}
	var addresses []string
	for _, a := range audiences {
		u, err := url.Parse(a)
		if err != nil || u.Host == "" {
			continue
		}
		addresses = append(addresses, a)
		for i := range m.servers {
			if other := &m.servers[i]; other.origin != srv.origin && other.takes(u) {
				return fault("its issuer gave a login that is for another listed server too")
			}
		}
	}
	if len(addresses) > 0 && !oauthex.MatchesResource(addresses, resource) {
		return elsewhere
	}
	return nil
}

// takes reports whether an audience is s's address, or the root of its host,
// which is what a server that describes its sign-in there goes by.
func (s *Server) takes(audience *url.URL) bool {
	own, err := url.Parse(s.URL)
	if err != nil || originOf(audience) != s.origin {
		return false
	}
	path := strings.TrimSuffix(audience.EscapedPath(), "/")
	return path == "" || path == strings.TrimSuffix(own.EscapedPath(), "/")
}

// claimsOf reads the issuer and audiences of an access token, as far as it is a
// JWT that has them. Nothing here checks its signature.
func claimsOf(access string) (iss string, audiences []string) {
	parts := strings.Split(access, ".")
	if len(parts) != 3 {
		return "", nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", nil
	}
	var claims struct {
		Issuer   string          `json:"iss"`
		Audience json.RawMessage `json:"aud"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", nil
	}
	if json.Unmarshal(claims.Audience, &audiences) != nil {
		var one string
		if json.Unmarshal(claims.Audience, &one) != nil {
			return claims.Issuer, nil
		}
		audiences = []string{one}
	}
	return claims.Issuer, audiences
}

// revoke tells the authorization server that a login is over (RFC 7009). It is
// a courtesy to the person: by now the hub can no longer use it.
func (m *Manager) revoke(ctx context.Context, srv *Server, t token) error {
	is, err := m.issuerForGrant(ctx, srv, t)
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
	secret := srv.clientSecret
	if srv.Personal {
		if is.clientID == "" || secret != "" {
			return nil, fault("its public OAuth client is not configured")
		}
	}
	basic := secret != "" && !is.secretInBody
	if !basic {
		form.Set("client_id", is.clientID)
		if secret != "" {
			form.Set("client_secret", secret)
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
		req.SetBasicAuth(url.QueryEscape(is.clientID), url.QueryEscape(secret))
	}
	return m.credentialClient(srv, srv.issuerOrigin).Do(req)
}
