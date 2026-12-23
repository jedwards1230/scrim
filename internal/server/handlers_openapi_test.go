package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/api"
	"github.com/jedwards1230/scrim/internal/agentconn"
	"github.com/jedwards1230/scrim/internal/version"
)

// TestOpenAPISpecServedInHubMode confirms the hub serves the embedded spec at
// GET /api/openapi.yaml with the right content type, byte-for-byte, and that it
// is gate-exempt: reachable with NO push token AND from a non-loopback
// RemoteAddr outside the (loopback-only) CIDR allowlist, since the spec is
// public. A read-token hub must serve it without the read token too.
func TestOpenAPISpecServedInHubMode(t *testing.T) {
	// A read token would normally gate reads; the spec must bypass it.
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "test-read-token")
	routes := s.routes()

	req := httptest.NewRequest(http.MethodGet, "/api/openapi.yaml", nil)
	// Deliberately outside the loopback allowlist and with no bearer/read token:
	// a gate-exempt path must still be served.
	req.RemoteAddr = "203.0.113.7:54321"
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/openapi.yaml status = %d, want 200 (gate-exempt public spec)", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/yaml" {
		t.Errorf("Content-Type = %q, want application/yaml", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), api.OpenAPISpecYAML) {
		t.Errorf("served spec body does not match the embedded api.OpenAPISpecYAML")
	}
	if len(api.OpenAPISpecYAML) == 0 {
		t.Fatal("api.OpenAPISpecYAML is empty -- the spec was not embedded")
	}
}

// TestOpenAPISpecExemptionIsExactMatch confirms the gate exemption is an exact
// path match, not a prefix: a look-alike path under the same prefix is NOT
// exempt and still falls to the read gate (a non-loopback RemoteAddr with no
// token is forbidden), so the exemption can't be used to reach anything else.
func TestOpenAPISpecExemptionIsExactMatch(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	routes := s.routes()

	// A path that merely shares the prefix must not inherit the exemption. It
	// isn't a registered route, but the gate runs first: from a non-loopback
	// address it must be refused by the CIDR check (403), never served.
	req := httptest.NewRequest(http.MethodGet, "/api/openapi.yaml/extra", nil)
	req.RemoteAddr = "203.0.113.7:54321"
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("GET /api/openapi.yaml/extra from non-loopback status = %d, want 403 (exemption must be exact-match, not prefix)", rec.Code)
	}
}

// stampRelease makes this test binary report v as its version, as the release
// linker flag would, until the test ends.
func stampRelease(t *testing.T, v string) {
	t.Helper()
	previous := version.Version
	t.Cleanup(func() { version.Version = previous })
	version.Version = v
}

// specLabeled is the embedded spec with only info.version changed to v.
func specLabeled(t *testing.T, v string) string {
	t.Helper()
	const placeholder = "\n  version: 0.0.0-dev\n"
	src := string(api.OpenAPISpecYAML)
	if !strings.Contains(src, placeholder) {
		t.Fatal("the embedded spec does not carry the placeholder version")
	}
	return strings.Replace(src, placeholder, "\n  version: "+v+"\n", 1)
}

// TestOpenAPISpecReleaseVersionByCaller: a hub without OIDC tells its exact
// release only to a credential that names someone. The route is gate-exempt, so
// everyone else still gets the document, with the placeholder version.
func TestOpenAPISpecReleaseVersionByCaller(t *testing.T) {
	stampRelease(t, "v9.9.9")
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "test-read-token")
	withAttestor(t, s)
	stamped, placeholder := specLabeled(t, "9.9.9"), string(api.OpenAPISpecYAML)

	for _, tc := range []struct {
		name  string
		creds apiCreds
		want  string
	}{
		{"signed out", apiCreds{}, placeholder},
		{"wrong bearer", apiCreds{bearer: "nope"}, placeholder},
		{"read token cookie", apiCreds{cookie: &http.Cookie{Name: authCookieName, Value: "test-read-token"}}, placeholder},
		{"admin push token naming an actor", apiCreds{bearer: "test-push-token", actorSub: "sub-alice", actorEmail: "alice@example.com"}, placeholder},
		{"bare attestor", apiCreds{bearer: testAttestorToken}, placeholder},
		{"admin push token", apiCreds{bearer: "test-push-token"}, stamped},
		{"device token", apiCreds{bearer: mintDevice(t, s, "laptop", "alice@example.com")}, stamped},
		{"attestor with an actor", apiCreds{bearer: testAttestorToken, actorSub: "sub-alice", actorEmail: "alice@example.com"}, stamped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := apiRequest(t, s, http.MethodGet, openAPISpecPath, tc.creds, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if rec.Body.String() != tc.want {
				t.Errorf("served the wrong document: stamped = %v, want stamped = %v", rec.Body.String() == stamped, tc.want == stamped)
			}
			// One URL, two bodies: no cache may mix them up.
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", cc)
			}
			if v := rec.Header().Get("Vary"); v != "Authorization" {
				t.Errorf("Vary = %q, want Authorization", v)
			}
		})
	}
}

// TestOpenAPISpecReleaseVersionNeedsAnAdmittedCredential: the route skips the
// gate, but a credential the gate would refuse does not learn the release.
func TestOpenAPISpecReleaseVersionNeedsAnAdmittedCredential(t *testing.T) {
	stampRelease(t, "v9.9.9")
	stamped := specLabeled(t, "9.9.9")
	device := func(t *testing.T, s *Server) apiCreds {
		return apiCreds{bearer: mintDevice(t, s, "laptop", "alice@example.com")}
	}
	actor := func(t *testing.T, s *Server) apiCreds {
		withAttestor(t, s)
		return apiCreds{bearer: testAttestorToken, actorSub: "sub-alice", actorEmail: "alice@example.com", actorClientID: "claude-desktop"}
	}
	disableAccount := func(t *testing.T, s *Server) {
		if _, _, err := s.accounts.SetDisabled("sub-alice", true); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name  string
		creds func(*testing.T, *Server) apiCreds
		cut   func(*testing.T, *Server)
	}{
		{"device of a disabled account", device, disableAccount},
		{"actor with a disabled account", actor, disableAccount},
		{"revoked agent connection", actor, func(t *testing.T, s *Server) {
			if ok, err := s.agents.Revoke(agentconn.RecordID("sub-alice", "claude-desktop"), "sub-alice"); err != nil || !ok {
				t.Fatalf("revoke = %v, %v", ok, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
			bindAccount(t, s, "sub-alice", "alice@example.com", true)
			creds := tc.creds(t, s)
			if rec := apiRequest(t, s, http.MethodGet, openAPISpecPath, creds, ""); rec.Body.String() != stamped {
				t.Fatal("before the cut-off: want the spec labeled with the release")
			}
			tc.cut(t, s)
			rec := apiRequest(t, s, http.MethodGet, openAPISpecPath, creds, "")
			if rec.Code != http.StatusOK || rec.Body.String() != string(api.OpenAPISpecYAML) {
				t.Errorf("after the cut-off: status %d, stamped = %v; want 200 with the placeholder", rec.Code, rec.Body.String() == stamped)
			}
		})
	}

	for file, creds := range map[string]func(*testing.T, *Server) apiCreds{
		"accounts.json":          device,
		"agent-connections.json": actor,
	} {
		t.Run("unreadable "+file, func(t *testing.T) {
			s := newHubWithMetaFiles(t, map[string]string{file: corruptMarker}, nil)
			rec := apiRequest(t, s, http.MethodGet, openAPISpecPath, creds(t, s), "")
			if rec.Code != http.StatusOK || rec.Body.String() != string(api.OpenAPISpecYAML) {
				t.Errorf("status %d, stamped = %v; want 200 with the placeholder", rec.Code, rec.Body.String() == stamped)
			}
		})
	}
}

// TestOpenAPISpecReleaseVersionOnOIDCHub: an OIDC hub shows its release to
// everyone on /logged-out, so the spec does not withhold it from anyone.
func TestOpenAPISpecReleaseVersionOnOIDCHub(t *testing.T) {
	stampRelease(t, "v9.9.9")
	s, _, _ := newOIDCHub(t)

	if rec := apiRequest(t, s, http.MethodGet, loggedOutPath, apiCreds{}, ""); !strings.Contains(rec.Body.String(), "v9.9.9") {
		t.Error("/logged-out no longer shows the release: withhold it from signed-out callers of the spec too (mayKnowRelease)")
	}
	if rec := apiRequest(t, s, http.MethodGet, openAPISpecPath, apiCreds{}, ""); rec.Body.String() != specLabeled(t, "9.9.9") {
		t.Error("signed-out caller on an OIDC hub did not get the spec labeled with the release")
	}
}

// TestOpenAPISpecStampedOnce: the labeled spec is built when the hub is, not on
// each request, so a version changed afterwards is never picked up.
func TestOpenAPISpecStampedOnce(t *testing.T) {
	stampRelease(t, "v9.9.9")
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	version.Version = "v8.8.8"

	rec := apiRequest(t, s, http.MethodGet, openAPISpecPath, apiCreds{bearer: "test-push-token"}, "")
	if rec.Body.String() != specLabeled(t, "9.9.9") {
		t.Error("the spec was labeled again while serving a request; it must be built once, in NewHub")
	}
}
