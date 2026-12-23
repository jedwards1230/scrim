package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/config"
)

// verifyToken runs a minted token through the validator's real coreoidc verifier
// so the returned *coreoidc.IDToken is exactly what the middleware feeds
// actorFromToken -- the derivation is tested against a genuinely-verified token,
// never a hand-built one.
func verifyToken(t *testing.T, v *oauthValidator, token string) actor {
	t.Helper()
	idt, err := v.verifier.Verify(context.Background(), token)
	if err != nil {
		t.Fatalf("verifying token: %v", err)
	}
	return actorFromToken(idt)
}

// TestActorFromToken maps a validated JWT's sub/email/groups (and the OAuth
// client id that names the agent connection) onto an actor.
func TestActorFromToken(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")

	cases := []struct {
		name string
		opts mintOpts
		want actor
	}{
		{
			name: "sub email and groups array",
			opts: mintOpts{aud: testAudience, sub: "u-1", extra: map[string]any{
				"email":  "alice@example.com",
				"groups": []string{"eng", "sre"},
			}},
			want: actor{ID: "u-1", Email: "alice@example.com", Groups: []string{"eng", "sre"}},
		},
		{
			name: "sub only yields id with empty email and nil groups",
			opts: mintOpts{aud: testAudience, sub: "u-2"},
			want: actor{ID: "u-2"},
		},
		{
			name: "email present groups absent leaves groups nil",
			opts: mintOpts{aud: testAudience, sub: "u-3", extra: map[string]any{
				"email": "bob@example.com",
			}},
			want: actor{ID: "u-3", Email: "bob@example.com"},
		},
		{
			name: "empty groups array leaves groups nil",
			opts: mintOpts{aud: testAudience, sub: "u-4", extra: map[string]any{
				"email":  "carol@example.com",
				"groups": []string{},
			}},
			want: actor{ID: "u-4", Email: "carol@example.com"},
		},
		{
			name: "defensive: groups as a comma-delimited string is split",
			opts: mintOpts{aud: testAudience, sub: "u-5", extra: map[string]any{
				"email":  "dave@example.com",
				"groups": "eng, sre ,ops",
			}},
			want: actor{ID: "u-5", Email: "dave@example.com", Groups: []string{"eng", "sre", "ops"}},
		},
		{
			name: "exotic groups shape does not cost the email",
			opts: mintOpts{aud: testAudience, sub: "u-6", extra: map[string]any{
				"email":  "erin@example.com",
				"groups": []int{1, 2}, // neither a string array nor a string
			}},
			want: actor{ID: "u-6", Email: "erin@example.com"}, // email recovered, groups nil
		},
		{
			name: "padded email is dropped, not trimmed (the middleware then refuses it)",
			opts: mintOpts{aud: testAudience, sub: "u-10", extra: map[string]any{
				"email": "victim@example.com ",
			}},
			want: actor{ID: "u-10"},
		},
		{
			name: "azp names the OAuth client the connection is listed as",
			opts: mintOpts{aud: testAudience, sub: "u-7", extra: map[string]any{
				"azp": "claude-desktop",
			}},
			want: actor{ID: "u-7", ClientID: "claude-desktop"},
		},
		{
			name: "client_id is the fallback when azp is absent",
			opts: mintOpts{aud: testAudience, sub: "u-8", extra: map[string]any{
				"client_id": "some-agent",
			}},
			want: actor{ID: "u-8", ClientID: "some-agent"},
		},
		{
			name: "azp wins over client_id when both are present",
			opts: mintOpts{aud: testAudience, sub: "u-9", extra: map[string]any{
				"azp":       "claude-desktop",
				"client_id": "some-agent",
			}},
			want: actor{ID: "u-9", ClientID: "claude-desktop"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := verifyToken(t, v, as.mint(t, tc.opts))
			// The verified issuer rides along for the hub (#208).
			if got.Issuer != as.server.URL {
				t.Errorf("actor.Issuer = %q, want the token's iss %q", got.Issuer, as.server.URL)
			}
			got.Issuer = ""
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("actorFromToken = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestActorFromTokenWithoutIat: a token carrying no `iat` still validates
// (coreoidc does not require the claim) and yields the same actor -- nothing
// here or at the hub depends on when a token was issued.
func TestActorFromTokenWithoutIat(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")

	token := as.mint(t, mintOpts{aud: testAudience, sub: "u-noiat", noIat: true, extra: map[string]any{
		"azp": "claude-desktop",
	}})
	got := verifyToken(t, v, token)
	if got.ID != "u-noiat" || got.ClientID != "claude-desktop" {
		t.Errorf("actor = %+v, want u-noiat / claude-desktop", got)
	}
}

// bearerRoundTripper adds an Authorization bearer (and any extra headers) to
// every outbound request, so the MCP streamable-HTTP client presents the
// minted OAuth token (and optionally spoofed actor headers) the way a real
// client would.
type bearerRoundTripper struct {
	base   http.RoundTripper
	bearer string
	extra  http.Header
}

func (rt bearerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	r.Header.Set("Authorization", "Bearer "+rt.bearer)
	for k, vs := range rt.extra {
		for _, v := range vs {
			r.Header.Set(k, v)
		}
	}
	return rt.base.RoundTrip(r)
}

// capturedActor is the X-Scrim-Actor-* attribution the recording fake hub saw
// on a hubBackend request, plus the bearer it rode.
type capturedActor struct {
	auth, id, email, groups string
	// The OAuth client the token was minted for, as the hub receives it, and any
	// token issued-at header -- which scrim mcp no longer sends.
	clientID, issuedAt string
	// issuer is X-Scrim-Actor-Issuer: the validated token's iss (#208).
	issuer string
}

// runListOverHTTP stands up the full streamable-HTTP stack (newHTTPHandler with
// a real oauthValidator, hub mode pointed at a recording fake hub), drives a
// real MCP `list` tools/call over HTTP presenting the given bearer token and
// extra headers, and returns the attribution the hub recorded. This proves
// empirically that the go-sdk's StreamableHTTPHandler derives the tool-call
// handler ctx from the inbound HTTP r.Context() -- the whole design hinges on it.
func runListOverHTTP(t *testing.T, target *HubTarget, v *oauthValidator, token string, extra http.Header) capturedActor {
	t.Helper()

	var mu sync.Mutex
	var got capturedActor
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = capturedActor{
			auth:   r.Header.Get("Authorization"),
			id:     r.Header.Get(hdrActorID),
			email:  r.Header.Get(hdrActorEmail),
			groups: r.Header.Get(hdrActorGroups),

			clientID: r.Header.Get(hdrActorClientID),
			issuedAt: r.Header.Get("X-Scrim-Actor-Token-Issued-At"),
			issuer:   r.Header.Get(hdrActorIssuer),
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer hub.Close()

	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	target.BaseURL = hub.URL
	handler := newHTTPHandler(cfg, "test", target, v)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	transport := &mcp.StreamableClientTransport{
		Endpoint: ts.URL + mcpPath,
		HTTPClient: &http.Client{Transport: bearerRoundTripper{
			base:   http.DefaultTransport,
			bearer: token,
			extra:  extra,
		}},
		DisableStandaloneSSE: true,
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	session, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("client Connect over streamable-HTTP: %v", err)
	}
	defer func() { _ = session.Close() }()

	if _, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list"}); err != nil {
		t.Fatalf("CallTool(list): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	return got
}

// TestOAuthAttributionEndToEnd is the LOAD-BEARING integration test: it drives a
// real MCP `list` tools/call over the full streamable-HTTP stack and asserts the
// JWT-derived actor propagated all the way to the hub's X-Scrim-Actor-* headers.
// The client additionally presents actor headers of its own for a different
// person: they are never taken for who the caller is.
func TestOAuthAttributionEndToEnd(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")

	token := as.mint(t, mintOpts{aud: testAudience, sub: "jwt-user", scope: scopeRead, extra: map[string]any{
		"email":  "jwt@example.com",
		"groups": []string{"eng", "sre"},
		"azp":    "claude-desktop",
	}})
	got := runListOverHTTP(t, &HubTarget{Token: "attestor-secret", Attestor: true}, v, token, spoofedActor())

	if got.auth != "Bearer attestor-secret" {
		t.Errorf("hub Authorization = %q, want the attestor bearer", got.auth)
	}
	// If this fails with an empty actor id, the SDK did NOT propagate r.Context()
	// into the handler ctx -- the design's core assumption is broken.
	if got.id != "jwt-user" {
		t.Fatalf("X-Scrim-Actor-Id = %q, want jwt-user (SDK must propagate r.Context() into the tool-call ctx)", got.id)
	}
	if got.email != "jwt@example.com" {
		t.Errorf("X-Scrim-Actor-Email = %q, want jwt@example.com (the token's, not the client's own header)", got.email)
	}
	if got.groups != "eng,sre" {
		t.Errorf("X-Scrim-Actor-Groups = %q, want eng,sre", got.groups)
	}
	// Without the client id reaching the hub there is nothing to name a
	// connection by.
	if got.clientID != "claude-desktop" {
		t.Errorf("X-Scrim-Actor-Client-Id = %q, want claude-desktop (from the token azp)", got.clientID)
	}
	if got.issuedAt != "" {
		t.Errorf("X-Scrim-Actor-Token-Issued-At = %q, want it not sent", got.issuedAt)
	}
	// The issuer the hub will check before taking the actor id for one of its
	// accounts' subjects (#208).
	if got.issuer != as.server.URL {
		t.Errorf("X-Scrim-Actor-Issuer = %q, want the token's iss %q", got.issuer, as.server.URL)
	}
}

// spoofedActor is a set of actor headers a client made up.
func spoofedActor() http.Header {
	h := http.Header{}
	h.Set(hdrActorID, "spoofed-user")
	h.Set(hdrActorEmail, "spoofed@example.com")
	h.Set(hdrActorGroups, "spoofed-group")
	h.Set(hdrActorClientID, "spoofed-client")
	h.Set(hdrActorIssuer, "https://spoofed.example")
	return h
}

// TestWithoutOAuthTheHubTokenGoesAlone: with OAuth off scrim mcp knows no
// caller, so a call reaches the hub on the hub token alone (it acts as that
// token's owner), and actor headers the client sent are not passed on.
func TestWithoutOAuthTheHubTokenGoesAlone(t *testing.T) {
	got := runListOverHTTP(t, &HubTarget{Token: "device-token"}, nil, "client-bearer", spoofedActor())
	if want := (capturedActor{auth: "Bearer device-token"}); got != want {
		t.Errorf("hub saw %+v, want only the hub token", got)
	}
}

// TestOAuthUnattributableTokenIsRefused pins that a validated token missing its
// subject or its email is refused at the bearer gate (401 invalid_token, no
// handler reached), whatever actor headers the client adds itself. Either gap
// used to end in the admin superuser: an emailless actor fell through the hub's
// gate to Admin, and a subjectless token was never stashed, so the call went out
// on the bare admin bearer.
func TestOAuthUnattributableTokenIsRefused(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")

	cases := []struct {
		name    string
		sub     string
		email   string
		spoofed bool
	}{
		{"no sub, email", "", "jwt@example.com", false},
		{"whitespace sub, email", "  ", "jwt@example.com", false},
		{"no sub, email, client sends actor headers", "", "jwt@example.com", true},
		{"no sub, no email, client sends actor headers", "", "", true},
		{"sub, no email", "u-1", "", false},
		{"sub, no email, client sends actor headers", "u-1", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var extra map[string]any
			if tc.email != "" {
				extra = map[string]any{"email": tc.email}
			}
			token := as.mint(t, mintOpts{aud: testAudience, sub: tc.sub, scope: scopeRead, extra: extra})
			var reached bool
			h := v.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodPost, "https://scrim-mcp.example"+mcpPath, strings.NewReader(rpcBody("list")))
			req.Header.Set("Authorization", "Bearer "+token)
			if tc.spoofed {
				for k, vs := range spoofedActor() {
					req.Header[k] = vs
				}
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if reached || rec.Code != http.StatusUnauthorized {
				t.Fatalf("code = %d reached = %v, want 401 and not reached", rec.Code, reached)
			}
			assertExactChallenge(t, rec, `Bearer error="invalid_token", scope="scrim:read scrim:write", resource_metadata="https://scrim-mcp.example`+protectedResourceMetadataPath+`"`)
			// Refused by the attribution check, not by signature/claims
			// verification failing for some other reason.
			if !strings.Contains(rec.Body.String(), "claim; scrim requires one") {
				t.Errorf("body = %q, want the missing-claim refusal", rec.Body.String())
			}
		})
	}
}
