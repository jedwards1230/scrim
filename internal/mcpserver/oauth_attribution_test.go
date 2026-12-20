package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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

// TestActorFromToken maps a validated JWT's sub/email/groups (and the
// agent-connection pair, client id + issued-at) onto an actor.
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
			name: "email is canonicalized once by trimming surrounding whitespace",
			opts: mintOpts{aud: testAudience, sub: "u-10", extra: map[string]any{
				"email": "  padded@example.com ",
			}},
			want: actor{ID: "u-10", Email: "padded@example.com"},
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
			// Every minted token carries an `iat`, so the derived actor must be
			// dated -- that timestamp is what lets a re-authorized client past a
			// revocation, so an actor with no IssuedAt is a real defect.
			if got.IssuedAt.IsZero() {
				t.Error("actor.IssuedAt is zero, want the token's iat")
			}
			if d := time.Since(got.IssuedAt); d < -time.Minute || d > time.Minute {
				t.Errorf("actor.IssuedAt = %v, want ~now (the minted iat)", got.IssuedAt)
			}
			got.IssuedAt = time.Time{} // compared above; the rest is exact
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("actorFromToken = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestActorFromTokenWithoutIat pins the fail-closed half: a token carrying no
// `iat` still validates (coreoidc does not require the claim), and yields an
// actor with a ZERO IssuedAt rather than a fabricated one. The hub reads that
// zero as "cannot prove this token postdates a revocation" -- see
// agentconn.Admit -- so inventing a timestamp here would silently defeat a
// revocation.
func TestActorFromTokenWithoutIat(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")

	token := as.mint(t, mintOpts{aud: testAudience, sub: "u-noiat", noIat: true, extra: map[string]any{
		"azp": "claude-desktop",
	}})
	got := verifyToken(t, v, token)
	if !got.IssuedAt.IsZero() {
		t.Errorf("actor.IssuedAt = %v for a token with no iat, want the zero time", got.IssuedAt)
	}
	if got.ClientID != "claude-desktop" {
		t.Errorf("actor.ClientID = %q, want claude-desktop", got.ClientID)
	}
}

// TestActorContextOAuthPrecedence proves the JWT-derived OAuth actor is
// authoritative over the HMAC header plane, that the HMAC plane still works when
// no OAuth actor is present (OAuth-off behaviour), and that neither present
// leaves the request anonymous.
func TestActorContextOAuthPrecedence(t *testing.T) {
	const secret = "s3cr3t"
	s := &server{identitySecret: secret}

	// A request carrying validly-signed HMAC X-Forwarded-User-* headers for a
	// DIFFERENT principal than the OAuth actor, so precedence is observable.
	hmacReq := func() *mcp.CallToolRequest {
		return &mcp.CallToolRequest{Extra: &mcp.RequestExtra{
			Header: signedHeaders("hmac-user", "hmac@example.com", "hmac-group", secret),
		}}
	}

	t.Run("OAuth actor wins over a valid HMAC actor", func(t *testing.T) {
		ctx := ctxWithOAuthActor(context.Background(), actor{ID: "jwt-user", Email: "jwt@example.com", Groups: []string{"jwt-group"}})
		ctx = s.actorContext(ctx, hmacReq())
		a, ok := actorFromContext(ctx)
		if !ok {
			t.Fatal("expected an actor in context")
		}
		want := actor{ID: "jwt-user", Email: "jwt@example.com", Groups: []string{"jwt-group"}}
		if !reflect.DeepEqual(a, want) {
			t.Errorf("actor = %+v, want the JWT actor %+v (HMAC must be ignored)", a, want)
		}
	})

	t.Run("no OAuth actor falls back to the HMAC plane", func(t *testing.T) {
		ctx := s.actorContext(context.Background(), hmacReq())
		a, ok := actorFromContext(ctx)
		if !ok {
			t.Fatal("expected the HMAC actor in context")
		}
		if a.ID != "hmac-user" || a.Email != "hmac@example.com" {
			t.Errorf("actor = %+v, want the HMAC-derived actor", a)
		}
	})

	t.Run("neither OAuth nor HMAC leaves ctx anonymous", func(t *testing.T) {
		req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{}}}
		ctx := s.actorContext(context.Background(), req)
		if _, ok := actorFromContext(ctx); ok {
			t.Error("no identity at all must stay anonymous")
		}
	})
}

// bearerRoundTripper adds an Authorization bearer (and any extra headers) to
// every outbound request, so the MCP streamable-HTTP client presents the
// minted OAuth token (and optionally spoofed HMAC identity headers) the way a
// real client would.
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
	// The agent-connection pair: the OAuth client the token was minted for and
	// its iat, as the hub receives them. Both are empty on the HMAC plane.
	clientID, issuedAt string
}

// runListOverHTTP stands up the full streamable-HTTP stack (newHTTPHandler with
// a real oauthValidator, hub mode pointed at a recording fake hub), drives a
// real MCP `list` tools/call over HTTP presenting the given bearer token and
// extra headers (e.g. spoofed HMAC identity), and returns the attribution the
// hub recorded. The HMAC plane is armed with hmacSecret so precedence is
// exercised end-to-end. This proves empirically that the go-sdk's
// StreamableHTTPHandler derives the tool-call handler ctx from the inbound HTTP
// r.Context() -- the whole design hinges on it.
func runListOverHTTP(t *testing.T, as *fakeAS, v *oauthValidator, hmacSecret, token string, extra http.Header) capturedActor {
	t.Helper()
	t.Setenv(IdentitySecretEnv, hmacSecret) // arm the HMAC plane so precedence is meaningful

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
			issuedAt: r.Header.Get(hdrActorIssuedAt),
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer hub.Close()

	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	handler := newHTTPHandler(cfg, "test", &HubTarget{BaseURL: hub.URL, Token: "admin-token"}, v)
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
// The client additionally presents valid HMAC X-Forwarded-User-* headers for a
// different principal, so precedence (JWT wins) is exercised end-to-end.
func TestOAuthAttributionEndToEnd(t *testing.T) {
	const hmacSecret = "integration-hmac-secret"
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")

	token := as.mint(t, mintOpts{aud: testAudience, sub: "jwt-user", scope: scopeRead, extra: map[string]any{
		"email":  "jwt@example.com",
		"groups": []string{"eng", "sre"},
		"azp":    "claude-desktop",
	}})
	// Validly-signed HMAC headers for a DIFFERENT principal; the JWT actor must win.
	spoof := signedHeaders("hmac-user", "hmac@example.com", "hmac-group", hmacSecret)

	got := runListOverHTTP(t, as, v, hmacSecret, token, spoof)

	if got.auth != "Bearer admin-token" {
		t.Errorf("hub Authorization = %q, want Bearer admin-token", got.auth)
	}
	// If this fails with an empty actor id, the SDK did NOT propagate r.Context()
	// into the handler ctx -- the design's core assumption is broken.
	if got.id != "jwt-user" {
		t.Fatalf("X-Scrim-Actor-Id = %q, want jwt-user (SDK must propagate r.Context() into the tool-call ctx)", got.id)
	}
	if got.email != "jwt@example.com" {
		t.Errorf("X-Scrim-Actor-Email = %q, want jwt@example.com (JWT actor must win over HMAC)", got.email)
	}
	if got.groups != "eng,sre" {
		t.Errorf("X-Scrim-Actor-Groups = %q, want eng,sre", got.groups)
	}
	// The agent-connection pair: without the client id reaching the hub there is
	// nothing to name a connection by, and without the iat a revocation could
	// never be lifted by re-authorizing.
	if got.clientID != "claude-desktop" {
		t.Errorf("X-Scrim-Actor-Client-Id = %q, want claude-desktop (from the token azp)", got.clientID)
	}
	secs, err := strconv.ParseInt(got.issuedAt, 10, 64)
	if err != nil {
		t.Fatalf("X-Scrim-Actor-Token-Issued-At = %q, want the token iat as Unix seconds: %v", got.issuedAt, err)
	}
	if d := time.Since(time.Unix(secs, 0)); d < -time.Minute || d > time.Minute {
		t.Errorf("forwarded iat = %v, want ~now", time.Unix(secs, 0))
	}
}

// TestOAuthEmptySubDoesNotShadowHMAC proves the sub-guard: a valid token whose
// `sub` is empty must NOT stash an (empty-ID) OAuth actor, since precedence is
// absolute and doing so would shadow a valid HMAC actor with blank
// X-Scrim-Actor-* headers -- an attribution downgrade. With a sub-less token
// present AND valid HMAC headers, the HMAC actor must win.
func TestOAuthEmptySubDoesNotShadowHMAC(t *testing.T) {
	const hmacSecret = "integration-hmac-secret"
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")

	// A valid token (sig/iss/aud/exp all check out) but with NO subject. It
	// carries an email, since a token without one is refused outright (see
	// TestOAuthMiddleware); this test is about the subject guard alone.
	token := as.mint(t, mintOpts{aud: testAudience, sub: "", scope: scopeRead, extra: map[string]any{"email": "jwt@example.com"}})
	hmac := signedHeaders("hmac-user", "hmac@example.com", "hmac-group", hmacSecret)

	got := runListOverHTTP(t, as, v, hmacSecret, token, hmac)

	if got.id != "hmac-user" || got.email != "hmac@example.com" {
		t.Fatalf("actor = {id:%q email:%q}, want the HMAC actor (empty-sub OAuth token must not shadow it)", got.id, got.email)
	}
	if got.groups != "hmac-group" {
		t.Errorf("X-Scrim-Actor-Groups = %q, want hmac-group", got.groups)
	}
	// The HMAC plane has no JWT, so it asserts neither half of the
	// agent-connection pair. Sending an EMPTY client id header would be an
	// assertion ("this connection has no client") rather than an absence; the
	// hub reads absence as fail-closed, so the headers must simply not be set.
	if got.clientID != "" || got.issuedAt != "" {
		t.Errorf("HMAC-plane actor forwarded client=%q iat=%q, want both absent", got.clientID, got.issuedAt)
	}
}

// TestOAuthEmaillessTokenIsRefusedEvenWithHMAC pins that a validated token with
// no email claim is refused at the bearer gate even when the request also
// carries a validly signed HMAC X-Forwarded-User-* identity. Before the email
// rule, a sub-less token fell through to that HMAC identity; now the bearer
// that authenticates the connection must itself be attributable, so the
// request never reaches a handler and so never consults the HMAC plane.
func TestOAuthEmaillessTokenIsRefusedEvenWithHMAC(t *testing.T) {
	const hmacSecret = "integration-hmac-secret"
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")

	for _, sub := range []string{"", "u-1"} {
		t.Run("sub="+sub, func(t *testing.T) {
			token := as.mint(t, mintOpts{aud: testAudience, sub: sub, scope: scopeRead})
			var reached bool
			h := v.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodPost, "https://scrim-mcp.example"+mcpPath, strings.NewReader(rpcBody("list")))
			req.Header.Set("Authorization", "Bearer "+token)
			for k, vs := range signedHeaders("hmac-user", "hmac@example.com", "hmac-group", hmacSecret) {
				req.Header[k] = vs
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if reached || rec.Code != http.StatusUnauthorized {
				t.Fatalf("code = %d reached = %v, want 401 and not reached", rec.Code, reached)
			}
			assertChallenge(t, rec, "invalid_token", "", "https://scrim-mcp.example"+protectedResourceMetadataPath)
		})
	}
}
