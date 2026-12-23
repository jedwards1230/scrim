package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// attestorBackend is a hubBackend holding the attestor credential, the only
// one that carries an actor.
func attestorBackend(baseURL string) *hubBackend {
	b := newHubBackend(baseURL, "", "attestor-secret")
	b.attestor = true
	return b
}

// TestHubBackendAttachesActorHeaders proves the hubBackend names a verified
// actor in X-Scrim-Actor-* on top of the attestor bearer, and that a call with
// no actor on a server holding a push or device token sends that token alone.
func TestHubBackendAttachesActorHeaders(t *testing.T) {
	var gotAuth, gotActorEmail, gotActorGroups string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotActorEmail = r.Header.Get(hdrActorEmail)
		gotActorGroups = r.Header.Get(hdrActorGroups)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer ts.Close()

	t.Run("actor in ctx is forwarded", func(t *testing.T) {
		b := attestorBackend(ts.URL)
		ctx := ctxWithActor(context.Background(), actor{ID: "u-1", Email: "alice@example.com", Groups: []string{"eng", "sre"}})
		if _, err := b.List(ctx); err != nil {
			t.Fatalf("List: %v", err)
		}
		if gotAuth != "Bearer attestor-secret" {
			t.Errorf("Authorization = %q, want the attestor bearer", gotAuth)
		}
		if gotActorEmail != "alice@example.com" {
			t.Errorf("actor email header = %q, want alice@example.com", gotActorEmail)
		}
		if gotActorGroups != "eng,sre" {
			t.Errorf("actor groups header = %q, want eng,sre", gotActorGroups)
		}
	})

	t.Run("no actor in ctx omits the headers", func(t *testing.T) {
		gotActorEmail, gotActorGroups = "", ""
		if _, err := newHubBackend(ts.URL, "", "device-token").List(context.Background()); err != nil {
			t.Fatalf("List: %v", err)
		}
		if gotAuth != "Bearer device-token" {
			t.Errorf("Authorization = %q, want Bearer device-token", gotAuth)
		}
		if gotActorEmail != "" || gotActorGroups != "" {
			t.Errorf("actor headers leaked without an actor: email=%q groups=%q", gotActorEmail, gotActorGroups)
		}
	})
}

// TestHubBackendRefusesActorWithoutEmail proves a verified actor with no email
// (or no subject) is never forwarded: the hub used to read an actor-headered
// request with an empty email as the bare admin bearer, so the call would run
// as the admin superuser, and an actor with no subject is a connection the hub
// can never revoke. In no case may a request reach the hub.
func TestHubBackendRefusesActorWithoutEmail(t *testing.T) {
	// Atomic: the handler runs on the server's goroutine, so a regression
	// that DOES reach the hub must fail the test, not race it.
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer ts.Close()
	b := attestorBackend(ts.URL)

	cases := []struct {
		name    string
		actor   actor
		missing string
	}{
		{"actor with subject but no email", actor{ID: "u-1", Groups: []string{"eng"}}, "email"},
		{"actor with a whitespace email", actor{ID: "u-1", Email: "  "}, "email"},
		{"actor with email but no subject", actor{Email: "alice@example.com"}, "subject"},
		{"actor with a whitespace subject", actor{ID: "  ", Email: "alice@example.com"}, "subject"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			_, err := b.List(ctxWithActor(context.Background(), tc.actor))
			if err == nil {
				t.Fatal("List succeeded, want an error refusing the partial actor")
			}
			if !strings.Contains(err.Error(), tc.missing) {
				t.Errorf("error = %q, want it to name the missing %s", err, tc.missing)
			}
			if n := hits.Load(); n != 0 {
				t.Errorf("hub received %d request(s), want none", n)
			}
		})
	}
}

// TestHubBackendSendsActorIssuer: an OAuth-derived actor carries the
// validated token's iss to the hub as X-Scrim-Actor-Issuer (#208), and an
// actor with none sends no such header at all.
func TestHubBackendSendsActorIssuer(t *testing.T) {
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Values(hdrActorIssuer)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer ts.Close()
	b := attestorBackend(ts.URL)

	ctx := ctxWithActor(context.Background(), actor{ID: "u-1", Email: "alice@example.com", Issuer: "https://idp.example/realms/home"})
	if _, err := b.List(ctx); err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0] != "https://idp.example/realms/home" {
		t.Errorf("%s = %q, want the actor's issuer", hdrActorIssuer, got)
	}

	ctx = ctxWithActor(context.Background(), actor{ID: "u-1", Email: "alice@example.com"})
	if _, err := b.List(ctx); err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("%s = %q for an actor with no issuer, want the header absent", hdrActorIssuer, got)
	}
}
