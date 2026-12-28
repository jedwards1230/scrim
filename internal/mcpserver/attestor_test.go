package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jedwards1230/scrim/internal/config"
)

// TestHubBackendRefusesActorOnAnotherToken: an actor goes to the hub only on
// the attestor credential (#215). On any other hub token -- which speaks for its
// own owner -- the call is refused here, naming the attestor, and is never sent
// without the actor either: that would run it as the token's owner.
func TestHubBackendRefusesActorOnAnotherToken(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer ts.Close()
	_, be := newServerWithBackend(config.Config{Dir: t.TempDir()}, "test", &HubTarget{BaseURL: ts.URL, Token: "hub-token"}, nil)
	b, ok := be.(*hubBackend)
	if !ok {
		t.Fatalf("backend = %T, want *hubBackend", be)
	}
	ctx := ctxWithActor(context.Background(), actor{ID: "sub-alice", Email: "alice@example.com", ClientID: "claude-desktop"})
	if _, err := b.List(ctx); err == nil || !strings.Contains(err.Error(), "--hub-attestor-file") {
		t.Errorf("List with an actor on a hub token = %v, want an error pointing at --hub-attestor-file", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("hub received %d request(s), want none", n)
	}
	if _, err := b.List(context.Background()); err != nil {
		t.Errorf("List with no actor on a hub token: %v, want it to work", err)
	}
}

// TestHubBackendAttestor proves the attestor-holding backend (#190) only ever
// speaks for someone: a call with a complete actor carries the attestor bearer
// plus the actor headers, and a call with no actor is refused locally before
// any request reaches the hub -- the hub would refuse it too, but scrim mcp
// should say why rather than relay a bare 403.
func TestHubBackendAttestor(t *testing.T) {
	var hits atomic.Int32
	var gotAuth, gotSub, gotEmail atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		gotSub.Store(r.Header.Get(hdrActorID))
		gotEmail.Store(r.Header.Get(hdrActorEmail))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer ts.Close()

	_, be := newServerWithBackend(config.Config{Dir: t.TempDir()}, "test", &HubTarget{BaseURL: ts.URL, Token: "attestor-secret", Attestor: true}, nil)
	b, ok := be.(*hubBackend)
	if !ok {
		t.Fatalf("backend = %T, want *hubBackend", be)
	}

	cases := []struct {
		name     string
		ctx      context.Context
		wantErr  string
		wantHits int32
	}{
		{"complete actor is forwarded", ctxWithActor(context.Background(), actor{ID: "sub-alice", Email: "alice@example.com"}), "", 1},
		{"no actor is refused locally", context.Background(), "attestor", 0},
		{"actor without email is refused locally", ctxWithActor(context.Background(), actor{ID: "sub-alice"}), "email", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			_, err := b.List(tc.ctx)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("List: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("List err = %v, want one mentioning %q", err, tc.wantErr)
			}
			if n := hits.Load(); n != tc.wantHits {
				t.Errorf("hub received %d request(s), want %d", n, tc.wantHits)
			}
			if tc.wantHits == 1 {
				if got := gotAuth.Load(); got != "Bearer attestor-secret" {
					t.Errorf("Authorization = %v, want the attestor bearer", got)
				}
				if gotSub.Load() != "sub-alice" || gotEmail.Load() != "alice@example.com" {
					t.Errorf("actor headers = %v/%v, want sub-alice/alice@example.com", gotSub.Load(), gotEmail.Load())
				}
			}
		})
	}
}
