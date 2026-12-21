package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// corruptMarker is written into a store file to corrupt it. No /readyz body may
// echo it: the route is unauthenticated and names a broken store, nothing more.
const corruptMarker = "{not json SECRET-STORE-CONTENTS"

// newHubWithMetaFiles starts a hub whose meta dir already holds files, as a hub
// restarted over an existing data dir would. With oidcIdP set the hub has OIDC
// (and so a session registry).
func newHubWithMetaFiles(t *testing.T, files map[string]string, idp *oidctest.IdP) *Server {
	t.Helper()
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}
	if err := os.MkdirAll(cfg.MetaDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(cfg.MetaDir(), name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	opts := HubOptions{PushToken: "test-push-token", AllowCIDRs: []string{"127.0.0.0/8"}}
	if idp != nil {
		opts.AllowCIDRs = nil
		opts.OIDC = &oidc.Config{
			IssuerURL:     idp.Issuer(),
			ClientID:      idp.ClientID(),
			ClientSecret:  idp.ClientSecret(),
			RedirectURL:   "https://hub.test/auth/callback",
			SessionSecret: oidcTestSecret,
		}
	}
	s, err := NewHub(cfg, opts)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	return s
}

// probe sends an unauthenticated GET from outside any allowlist, exactly as a
// kubelet probe arrives.
func probe(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "203.0.113.7:54321"
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

func decodeReadyz(t *testing.T, rec *httptest.ResponseRecorder) readyzResponse {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var got readyzResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding /readyz body %q: %v", rec.Body.String(), err)
	}
	return got
}

func TestReadyzHealthyHub(t *testing.T) {
	for _, tc := range []struct {
		name string
		idp  *oidctest.IdP
	}{
		{"open hub", nil},
		{"accounts hub", oidctest.New(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newHubWithMetaFiles(t, nil, tc.idp)
			rec := probe(t, s, readyzPath)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /readyz = %d, want 200 (gate-exempt, every store readable)", rec.Code)
			}
			if got := decodeReadyz(t, rec); got.Status != "ready" || len(got.FailedStores) != 0 {
				t.Errorf("body = %+v, want status ready and no failed stores", got)
			}
		})
	}
}

// TestReadyzNamesACorruptStore corrupts each fail-closed store in turn: /readyz
// answers 503 naming exactly that file and nothing of its contents or error,
// while /healthz stays 200.
func TestReadyzNamesACorruptStore(t *testing.T) {
	for _, tc := range []struct {
		file string
		oidc bool
	}{
		{"accounts.json", false},
		{"tokens.json", false},
		{"agent-connections.json", false},
		{"sessions.json", true},
	} {
		t.Run(tc.file, func(t *testing.T) {
			var idp *oidctest.IdP
			if tc.oidc {
				idp = oidctest.New(t)
			}
			s := newHubWithMetaFiles(t, map[string]string{tc.file: corruptMarker}, idp)

			rec := probe(t, s, readyzPath)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("GET /readyz = %d, want 503 with %s corrupt", rec.Code, tc.file)
			}
			got := decodeReadyz(t, rec)
			if got.Status != "unavailable" || !slices.Equal(got.FailedStores, []string{tc.file}) {
				t.Errorf("body = %+v, want status unavailable, failed_stores [%s]", got, tc.file)
			}
			body := rec.Body.String()
			for _, leak := range []string{"SECRET-STORE-CONTENTS", "invalid character", s.metaDir} {
				if strings.Contains(body, leak) {
					t.Errorf("/readyz body %q leaks %q", body, leak)
				}
			}

			if h := probe(t, s, healthzPath); h.Code != http.StatusOK {
				t.Errorf("GET /healthz = %d, want 200: liveness must not depend on the stores", h.Code)
			}
		})
	}
}

// TestReadyzRecoversWhenTokensRestored proves a restored tokens.json reads as
// ready again without a restart (the device store retries its load), once the
// cached check expires, and not before: within the TTL /readyz does not
// re-check the store.
func TestReadyzRecoversWhenTokensRestored(t *testing.T) {
	s := newHubWithMetaFiles(t, map[string]string{"tokens.json": corruptMarker}, nil)
	// A TTL no test run can outlast, expired by hand below, so neither
	// assertion depends on timing.
	s.hubCfg.readyz.ttl = time.Hour
	if rec := probe(t, s, readyzPath); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz = %d, want 503 while tokens.json is corrupt", rec.Code)
	}
	if err := os.WriteFile(filepath.Join(s.metaDir, "tokens.json"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := probe(t, s, readyzPath); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz = %d within the cache TTL, want the cached 503", rec.Code)
	}
	s.hubCfg.readyz.mu.Lock()
	s.hubCfg.readyz.at = time.Now().Add(-2 * time.Hour)
	s.hubCfg.readyz.mu.Unlock()
	if rec := probe(t, s, readyzPath); rec.Code != http.StatusOK {
		t.Fatalf("GET /readyz = %d after the TTL, want 200 once tokens.json is restored", rec.Code)
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestLogBrokenStoresRepeats proves a broken store keeps being logged, once per
// interval, and a healthy hub logs nothing.
func TestLogBrokenStoresRepeats(t *testing.T) {
	var out syncBuffer
	logging.SetOutput(&out)
	t.Cleanup(func() { logging.SetOutput(nil) })

	healthy := newHubWithMetaFiles(t, nil, nil)
	broken := newHubWithMetaFiles(t, map[string]string{"accounts.json": corruptMarker}, nil)
	before := strings.Count(out.String(), "\n") // NewHub's own startup line

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	go func() { healthy.logBrokenStores(ctx, 5*time.Millisecond); done <- struct{}{} }()
	go func() { broken.logBrokenStores(ctx, 5*time.Millisecond); done <- struct{}{} }()

	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(out.String(), "state store accounts.json is still unreadable") < 3 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("broken store logged fewer than 3 times; log:\n%s", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	<-done

	logged := out.String()
	if n := strings.Count(logged, "\n") - before; n != strings.Count(logged, "state store accounts.json is still unreadable") {
		t.Errorf("logged %d lines after startup, want only the accounts.json reminder; log:\n%s", n, logged)
	}
}

// TestHubRunLogsBrokenStores proves Run starts the reminder on a hub.
func TestHubRunLogsBrokenStores(t *testing.T) {
	var out syncBuffer
	logging.SetOutput(&out)
	t.Cleanup(func() { logging.SetOutput(nil) })

	s := newHubWithMetaFiles(t, map[string]string{"tokens.json": corruptMarker}, nil)
	s.hubCfg.storeLogEvery = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "state store tokens.json is still unreadable") {
		if time.Now().After(deadline) {
			cancel()
			if err := <-runErr; err != nil {
				t.Logf("Run: %v", err)
			}
			t.Fatalf("Run never logged the broken store; log:\n%s", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Run waits for the logger, so once it has returned no line can follow:
	// give it many intervals and expect none.
	before := strings.Count(out.String(), "is still unreadable")
	time.Sleep(100 * time.Millisecond)
	if after := strings.Count(out.String(), "is still unreadable"); after != before {
		t.Fatalf("logger kept running after Run returned: %d lines before, %d after", before, after)
	}
}
