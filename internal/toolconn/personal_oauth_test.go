package toolconn

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

const (
	personalTestResource = "https://mcp.example.com/mcp"
	personalTestIssuer   = "https://auth.example.com/team"
	personalTestCallback = "https://hub.example.com/tool-connections/notes/callback"
	personalIssuerPath   = "/.well-known/oauth-authorization-server/team"
)

type personalTestHTTP func(*http.Request) (*http.Response, error)

func (f personalTestHTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func personalTestServer() *Server {
	return &Server{
		Personal: true, Name: "notes", URL: personalTestResource, Issuer: personalTestIssuer,
		origin: "https://mcp.example.com:443", issuerOrigin: "https://auth.example.com:443",
	}
}

func personalTestManager(t *testing.T, remote personalTestHTTP) *Manager {
	t.Helper()
	return &Manager{
		now: time.Now, personalTransport: remote,
		transport: personalTestHTTP(func(r *http.Request) (*http.Response, error) {
			t.Fatalf("personal request to %v went through the operator transport", r.URL)
			return nil, errOffHost
		}),
	}
}

func personalResponse(t *testing.T, status int, payload any) *http.Response {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func personalIssuerDocument() map[string]any {
	return map[string]any{
		"issuer":                                         personalTestIssuer,
		"authorization_endpoint":                         "https://auth.example.com/authorize?scope=offline_access&request_uri=untrusted&access_type=offline",
		"token_endpoint":                                 "https://auth.example.com/token",
		"revocation_endpoint":                            "https://auth.example.com/revoke",
		"registration_endpoint":                          "https://auth.example.com/register",
		"jwks_uri":                                       "https://auth.example.com/jwks",
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	}
}

func personalSigner(t *testing.T) (jose.Signer, jose.JSONWebKeySet) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("at+jwt"))
	if err != nil {
		t.Fatal(err)
	}
	return signer, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Use: "sig", Algorithm: "ES256"}}}
}

func personalAccess(t *testing.T, signer jose.Signer, client, issuer string, audience []string, expiry time.Time) string {
	t.Helper()
	raw, err := josejwt.Signed(signer).Claims(josejwt.Claims{
		Issuer: issuer, Audience: josejwt.Audience(audience), Expiry: josejwt.NewNumericDate(expiry),
	}).Claims(map[string]any{"client_id": client}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestPersonalOAuthUsesSamePublicClientForCodeRefreshAndRevoke(t *testing.T) {
	for _, mode := range []string{"registered", "dynamic"} {
		t.Run(mode, func(t *testing.T) {
			srv := personalTestServer()
			clientID := "registered-client"
			if mode == "registered" {
				srv.ClientID = clientID
			} else {
				clientID = "dynamically-issued-client"
			}
			signer, keys := personalSigner(t)
			access := personalAccess(t, signer, clientID, srv.Issuer, []string{srv.URL}, time.Now().Add(time.Hour))
			var registrations int
			var grantTypes, revoked []string
			m := personalTestManager(t, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/mcp":
					if r.Header.Get("Authorization") != "" {
						t.Error("the resource discovery request received a login")
					}
					resp := personalResponse(t, http.StatusUnauthorized, nil)
					resp.Header.Set("WWW-Authenticate", `Bearer scope="read offline_access"`)
					return resp, nil
				case "/.well-known/oauth-protected-resource/mcp":
					return personalResponse(t, http.StatusNotFound, nil), nil
				case "/.well-known/oauth-protected-resource":
					return personalResponse(t, http.StatusOK, map[string]any{"resource": srv.URL, "authorization_servers": []string{srv.Issuer}}), nil
				case personalIssuerPath:
					return personalResponse(t, http.StatusOK, personalIssuerDocument()), nil
				case "/jwks":
					return personalResponse(t, http.StatusOK, keys), nil
				case "/register":
					registrations++
					var proposed oauthex.ClientRegistrationMetadata
					defer func() { _ = r.Body.Close() }()
					if err := json.NewDecoder(r.Body).Decode(&proposed); err != nil {
						t.Fatal(err)
					}
					if r.Header.Get("Authorization") != "" || proposed.TokenEndpointAuthMethod != "none" || proposed.Scope != "" ||
						!slices.Equal(proposed.RedirectURIs, []string{personalTestCallback}) ||
						!slices.Equal(proposed.GrantTypes, []string{"authorization_code", "refresh_token"}) ||
						!slices.Equal(proposed.ResponseTypes, []string{"code"}) {
						t.Errorf("unexpected public registration: %+v", proposed)
					}
					return personalResponse(t, http.StatusCreated, &oauthex.ClientRegistrationResponse{
						ClientID: clientID, ClientRegistrationMetadata: proposed,
					}), nil
				case "/token", "/revoke":
					if err := r.ParseForm(); err != nil {
						t.Fatal(err)
					}
					form := r.PostForm
					if r.Header.Get("Authorization") != "" || form.Has("client_secret") || form.Get("client_id") != clientID {
						t.Errorf("wrong public client authentication at %s: %v", r.URL.Path, form)
					}
					if r.URL.Path == "/revoke" {
						revoked = append(revoked, form.Get("token"))
						return personalResponse(t, http.StatusOK, nil), nil
					}
					grantTypes = append(grantTypes, form.Get("grant_type"))
					if form.Get("resource") != personalTestResource || form.Has("scope") {
						t.Errorf("wrong grant resource or scope: %v", form)
					}
					return personalResponse(t, http.StatusOK, map[string]string{
						"access_token": access, "refresh_token": "refresh", "token_type": "Bearer",
					}), nil
				default:
					t.Fatalf("unexpected request to %v", r.URL)
					return nil, errOffHost
				}
			})

			resource, scopes, err := m.resourceOf(t.Context(), srv)
			if err != nil {
				t.Fatal(err)
			}
			is, err := m.issuerOf(t.Context(), srv, true)
			if err != nil {
				t.Fatal(err)
			}
			f := &flow{resource: resource, redirect: personalTestCallback, verifier: oauth2.GenerateVerifier()}
			is, err = m.prepareClient(t.Context(), srv, is, f.redirect)
			if err != nil {
				t.Fatal(err)
			}
			to, err := authorizeURL(srv, is, f, "state", scopes)
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(to)
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			if q.Get("client_id") != clientID || q.Get("redirect_uri") != personalTestCallback || q.Get("state") != "state" ||
				q.Get("response_type") != "code" || q.Get("scope") != "read" || q.Get("resource") != personalTestResource ||
				q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != oauth2.S256ChallengeFromVerifier(f.verifier) ||
				q.Has("request_uri") || q.Has("access_type") {
				t.Errorf("wrong authorization request: %s", to)
			}
			if err := checkCallback(url.Values{"code": {"code"}}, srv, is); err == nil {
				t.Error("accepted a callback that did not identify its issuer")
			}
			if err := checkCallback(url.Values{"iss": {"https://other.example.com"}, "code": {"code"}}, srv, is); err == nil {
				t.Error("accepted a callback from another issuer")
			}
			if err := checkCallback(url.Values{"iss": {srv.Issuer}, "code": {"code"}, "state": {"state"}}, srv, is); err != nil {
				t.Fatal(err)
			}
			grant, err := m.tokenFor(t.Context(), srv, is, resource, url.Values{
				"grant_type": {"authorization_code"}, "code": {"code"}, "redirect_uri": {f.redirect}, "code_verifier": {f.verifier},
			})
			if err != nil || grant.ClientID != clientID {
				t.Fatalf("client bound to authorization code grant = %q, err = %v", grant.ClientID, err)
			}
			refreshIssuer, err := m.issuerForGrant(t.Context(), srv, grant)
			if err != nil {
				t.Fatal(err)
			}
			grant, err = m.tokenFor(t.Context(), srv, refreshIssuer, grant.Resource, url.Values{
				"grant_type": {"refresh_token"}, "refresh_token": {grant.Refresh},
			})
			if err != nil || grant.ClientID != clientID {
				t.Fatalf("client bound to renewed grant = %q, err = %v", grant.ClientID, err)
			}
			if err := m.revoke(t.Context(), srv, grant); err != nil {
				t.Fatal(err)
			}
			if registrations != map[string]int{"registered": 0, "dynamic": 1}[mode] ||
				!slices.Equal(grantTypes, []string{"authorization_code", "refresh_token"}) ||
				!slices.Equal(revoked, []string{"refresh", access}) {
				t.Errorf("registrations = %d, grant types = %v, revoked = %v", registrations, grantTypes, revoked)
			}
		})
	}
}

func TestPersonalOAuthPinsMetadataResourceAndIssuer(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"no S256", "code_challenge_methods_supported", []string{"plain"}},
		{"no code grant", "grant_types_supported", []string{"client_credentials"}},
		{"issuer mix-up", "authorization_response_iss_parameter_supported", false},
		{"confidential only", "token_endpoint_auth_methods_supported", []string{"client_secret_basic"}},
		{"different issuer", "issuer", "https://auth.example.com/other"},
		{"different authorize origin", "authorization_endpoint", "https://other.example.com/authorize"},
		{"different token origin", "token_endpoint", "https://other.example.com/token"},
		{"different revocation origin", "revocation_endpoint", "https://other.example.com/revoke"},
		{"different registration origin", "registration_endpoint", "https://other.example.com/register"},
		{"different signing-key origin", "jwks_uri", "https://other.example.com/jwks"},
		{"missing signing keys", "jwks_uri", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := personalTestManager(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != personalIssuerPath {
					t.Errorf("unexpected issuer request at %v", r.URL)
				}
				meta := personalIssuerDocument()
				meta[tc.field] = tc.value
				return personalResponse(t, http.StatusOK, meta), nil
			})
			if _, err := m.issuerOf(t.Context(), personalTestServer(), true); err == nil {
				t.Error("accepted unbound or incompatible issuer metadata")
			}
		})
	}
	t.Run("wrong resource or issuer advertised", func(t *testing.T) {
		for _, doc := range []struct{ resource, issuer string }{
			{"https://mcp.example.com", personalTestIssuer},
			{personalTestResource, "https://other.example.com"},
		} {
			m := personalTestManager(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/mcp" {
					return personalResponse(t, http.StatusUnauthorized, nil), nil
				}
				return personalResponse(t, http.StatusOK, map[string]any{"resource": doc.resource, "authorization_servers": []string{doc.issuer}}), nil
			})
			if _, _, err := m.resourceOf(t.Context(), personalTestServer()); err == nil {
				t.Errorf("accepted resource %q with issuer %q", doc.resource, doc.issuer)
			}
		}
	})
	t.Run("metadata redirected off origin", func(t *testing.T) {
		srv := personalTestServer()
		m := personalTestManager(t, func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/mcp":
				resp := personalResponse(t, http.StatusUnauthorized, nil)
				resp.Header.Set("WWW-Authenticate", `Bearer resource_metadata="https://mcp.example.com/suggested"`)
				return resp, nil
			case "/suggested", personalIssuerPath:
				resp := personalResponse(t, http.StatusFound, nil)
				resp.Header.Set("Location", "https://other.example.com/elsewhere")
				return resp, nil
			default:
				t.Fatalf("followed a metadata redirect to %v", r.URL)
				return nil, errOffHost
			}
		})
		if _, _, err := m.resourceOf(t.Context(), srv); err == nil {
			t.Error("accepted cross-origin resource metadata")
		}
		if _, err := m.issuerOf(t.Context(), srv, true); err == nil {
			t.Error("accepted cross-origin issuer metadata")
		}
	})
	t.Run("access token binding", func(t *testing.T) {
		srv := personalTestServer()
		signer, keys := personalSigner(t)
		unknownSigner, _ := personalSigner(t)
		as := issuer{clientID: "public-client", jwks: "https://auth.example.com/jwks"}
		m := personalTestManager(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != as.jwks || r.Header.Get("Authorization") != "" {
				t.Fatal("unexpected request for public signing keys")
			}
			return personalResponse(t, http.StatusOK, keys), nil
		})
		now := time.Now()
		exp := now.Add(time.Hour)
		valid := []string{srv.URL}
		for _, tc := range []struct{ name, raw string }{
			{"opaque", "opaque login"},
			{"root audience", personalAccess(t, signer, as.clientID, srv.Issuer, []string{"https://mcp.example.com"}, exp)},
			{"extra URL audience", personalAccess(t, signer, as.clientID, srv.Issuer, []string{srv.URL, "https://other.example.com"}, exp)},
			{"extra client audience", personalAccess(t, signer, as.clientID, srv.Issuer, []string{srv.URL, "account"}, exp)},
			{"no audience", personalAccess(t, signer, as.clientID, srv.Issuer, nil, exp)},
			{"wrong client", personalAccess(t, signer, "another-client", srv.Issuer, valid, exp)},
			{"wrong issuer", personalAccess(t, signer, as.clientID, "https://other.example.com", valid, exp)},
			{"expired within clock leeway", personalAccess(t, signer, as.clientID, srv.Issuer, valid, now.Add(-5*time.Second))},
			{"wrong signing key", personalAccess(t, unknownSigner, as.clientID, srv.Issuer, valid, exp)},
		} {
			if _, err := m.verifyPersonalAccess(t.Context(), srv, as, tc.raw); err == nil {
				t.Errorf("accepted %s", tc.name)
			}
		}
		raw := personalAccess(t, signer, as.clientID, srv.Issuer, valid, exp)
		got, err := m.verifyPersonalAccess(t.Context(), srv, as, raw)
		if err != nil || !got.Equal(exp.Truncate(time.Second)) {
			t.Fatalf("exact audience did not verify: %v", err)
		}
	})
}

func TestPersonalOAuthKeepsRotatedRefreshAfterKeyFetchFailure(t *testing.T) {
	h, _, alice := oneSite(t)
	h.cfg.AllowPersonalServers = true
	h.start()
	const client = "public-client"
	spec := PersonalServer{Name: "personal", URL: personalTestResource, Auth: "oauth", Issuer: personalTestIssuer, ClientID: client}
	if err := h.m.AddServer(alice, spec); err != nil {
		t.Fatal(err)
	}
	srv, _, err := h.m.server(alice.Subject, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	signer, keys := personalSigner(t)
	access := personalAccess(t, signer, client, srv.Issuer, []string{srv.URL}, time.Now().Add(time.Hour))
	var refreshes []string
	transport := personalTestHTTP(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case personalIssuerPath:
			return personalResponse(t, http.StatusOK, personalIssuerDocument()), nil
		case "/token":
			if err := r.ParseForm(); err != nil {
				return nil, err
			}
			refreshes = append(refreshes, r.PostForm.Get("refresh_token"))
			return personalResponse(t, http.StatusOK, map[string]string{
				"access_token": access, "refresh_token": "rotated-refresh", "token_type": "Bearer",
			}), nil
		case "/jwks":
			if len(refreshes) == 1 {
				return personalResponse(t, http.StatusServiceUnavailable, nil), nil
			}
			return personalResponse(t, http.StatusOK, keys), nil
		default:
			return nil, errOffHost
		}
	})
	h.m.personalTransport = transport
	start := func() *op {
		t.Helper()
		req, beginErr := h.m.begin(t.Context(), alice.Session, alice.Subject, spec.Name, callTimeout)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		return req
	}
	initial := start()
	if err := h.m.connected(initial, alice, srv, token{
		Access: "expired-access", Refresh: "original-refresh", ClientID: client,
		Resource: srv.URL, Expiry: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	h.m.finish(initial)
	use := func() (string, error) {
		req := start()
		defer h.m.finish(req)
		target, _, lookupErr := h.m.server(alice.Subject, spec.Name)
		if lookupErr != nil {
			return "", lookupErr
		}
		return h.m.access(req, alice, target, "")
	}
	if got, err := use(); err == nil || got != "" {
		t.Fatal("unverified refreshed access was admitted")
	}
	h.m.work.Wait()

	// A process restart must not undo the switch to the rotated credential.
	h.start()
	h.m.personalTransport = transport
	if got, err := use(); err != nil || got != access {
		t.Fatalf("the subsequent refresh did not recover: %v", err)
	}
	h.m.work.Wait()
	if !slices.Equal(refreshes, []string{"original-refresh", "rotated-refresh"}) {
		t.Fatal("refresh replayed an already-spent grant")
	}
}

func TestPersonalOAuthDoesNotFollowCredentialRedirects(t *testing.T) {
	srv := personalTestServer()
	is := issuer{token: "https://auth.example.com/token", revoke: "https://auth.example.com/revoke", registration: "https://auth.example.com/register", clientID: "public-client"}
	for _, path := range []string{"/register", "/token", "/revoke", "/mcp"} {
		t.Run(path, func(t *testing.T) {
			m := personalTestManager(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != path {
					t.Fatalf("request followed redirect to %v", r.URL)
				}
				resp := personalResponse(t, http.StatusTemporaryRedirect, nil)
				resp.Header.Set("Location", "/redirected")
				return resp, nil
			})
			var err error
			switch path {
			case "/register":
				pending := is
				pending.clientID = ""
				_, err = m.prepareClient(t.Context(), srv, pending, personalTestCallback)
			case "/mcp":
				b := &bearer{m: m, op: &op{ctx: t.Context()}, srv: srv, access: "access", limit: maxAnswerBytes}
				req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader(`{}`))
				if reqErr != nil {
					t.Fatal(reqErr)
				}
				_, err = b.client().Do(req)
			default:
				_, err = m.postForm(t.Context(), srv, is, "https://auth.example.com"+path, url.Values{"token": {"access"}})
			}
			if !errors.Is(err, errRedirect) {
				t.Errorf("request error = %v, want redirect refusal", err)
			}
		})
	}
}

func TestPersonalRegistrationCannotBecomeConfidential(t *testing.T) {
	srv := personalTestServer()
	for _, change := range []func(*oauthex.ClientRegistrationResponse){
		func(reg *oauthex.ClientRegistrationResponse) { reg.TokenEndpointAuthMethod = "client_secret_basic" },
		func(reg *oauthex.ClientRegistrationResponse) { reg.ClientSecret = "unwanted" },
		func(reg *oauthex.ClientRegistrationResponse) {
			reg.RedirectURIs = []string{"https://other.example.com/callback"}
		},
	} {
		m := personalTestManager(t, func(_ *http.Request) (*http.Response, error) {
			reg := &oauthex.ClientRegistrationResponse{
				ClientID: "public-client", ClientRegistrationMetadata: oauthex.ClientRegistrationMetadata{
					RedirectURIs: []string{personalTestCallback}, TokenEndpointAuthMethod: "none",
				},
			}
			change(reg)
			return personalResponse(t, http.StatusCreated, reg), nil
		})
		if _, err := m.prepareClient(t.Context(), srv, issuer{registration: "https://auth.example.com/register"}, personalTestCallback); err == nil {
			t.Error("accepted a reconfigured registration")
		}
	}
}
