package oidc

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// TestExpiredStepUpIsRefused proves a step-up whose callback arrives after
// stepUpTTL is refused without reaching OnStepUp -- and that the expired entry
// is consumed, not left behind.
func TestExpiredStepUpIsRefused(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	called := false
	a := &Authenticator{
		now:      func() time.Time { return start.Add(stepUpTTL + time.Second) },
		onStepUp: func(http.ResponseWriter, *http.Request, StepUp) { called = true },
	}
	a.stepUps.m = map[string]pendingStepUp{
		"st": {sessionID: "sid", subject: "sub", started: start, expires: start.Add(stepUpTTL)},
	}

	req := httptest.NewRequest(http.MethodGet, CallbackPath+"?state=st&code=c", nil)
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	a.HandleCallback(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expired step-up callback = %d, want 400", rec.Code)
	}
	if called {
		t.Fatal("OnStepUp ran for an expired step-up")
	}
	if _, ok := a.stepUps.m["st"]; ok {
		t.Error("expired step-up left in the pending store")
	}
}

func TestStepUpStoreBounds(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	entry := func(sid string, offset time.Duration) pendingStepUp {
		return pendingStepUp{sessionID: sid, started: now.Add(offset), expires: now.Add(offset + stepUpTTL)}
	}

	t.Run("a session's oldest is evicted past its cap", func(t *testing.T) {
		var s stepUpStore
		for i := 0; i < maxPendingStepUpsPerSession; i++ {
			if err := s.put(fmt.Sprintf("s%d", i), entry("one", time.Duration(i)*time.Second), now); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.put("newest", entry("one", time.Minute), now); err != nil {
			t.Fatal(err)
		}
		if _, ok := s.m["s0"]; ok {
			t.Error("oldest step-up of the session survived past the per-session cap")
		}
		if _, ok := s.m["newest"]; !ok {
			t.Error("newest step-up was not stored")
		}
		if len(s.m) != maxPendingStepUpsPerSession {
			t.Errorf("store holds %d, want %d", len(s.m), maxPendingStepUpsPerSession)
		}
	})

	t.Run("another session is untouched by one session's cap", func(t *testing.T) {
		var s stepUpStore
		if err := s.put("theirs", entry("two", 0), now); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < maxPendingStepUpsPerSession+3; i++ {
			if err := s.put(fmt.Sprintf("m%d", i), entry("one", time.Duration(i)*time.Second), now); err != nil {
				t.Fatal(err)
			}
		}
		if _, ok := s.m["theirs"]; !ok {
			t.Error("one session's step-ups evicted another session's")
		}
	})

	t.Run("expired entries are pruned", func(t *testing.T) {
		var s stepUpStore
		if err := s.put("old", entry("one", -2*stepUpTTL), now); err != nil {
			t.Fatal(err)
		}
		if err := s.put("new", entry("two", 0), now); err != nil {
			t.Fatal(err)
		}
		if _, ok := s.m["old"]; ok {
			t.Error("expired step-up was not pruned")
		}
	})

	t.Run("a full store refuses", func(t *testing.T) {
		var s stepUpStore
		for i := 0; i < maxPendingStepUps; i++ {
			if err := s.put(fmt.Sprintf("k%d", i), entry(fmt.Sprintf("sid%d", i), 0), now); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.put("over", entry("late", 0), now); !errors.Is(err, ErrStepUpBusy) {
			t.Fatalf("put into a full store error = %v, want ErrStepUpBusy", err)
		}
	})
}

// The origin goes into a CSP header, so an endpoint that could add a source or
// a directive there gives none.
func TestAuthorizationOrigin(t *testing.T) {
	for authURL, want := range map[string]string{
		"https://idp.example/realms/x/auth?a=b":   "https://idp.example",
		"http://127.0.0.1:9000/authorize":         "http://127.0.0.1:9000",
		"https://user:pass@idp.example/authorize": "https://idp.example",
		"https://idp.example;script-src/auth":     "",
		"https://idp.example,evil.example/auth":   "",
		"https://*.example/auth":                  "",
		"https://*/auth":                          "",
		"https://idp.example:/auth":               "",
		"https://'self'/auth":                     "",
		"https://[::1]:9000/auth":                 "",
		"javascript://idp.example/auth":           "",
		"https:///auth":                           "",
		"/auth":                                   "",
		"":                                        "",
	} {
		a := &Authenticator{oauth2: oauth2.Config{Endpoint: oauth2.Endpoint{AuthURL: authURL}}}
		if got := a.AuthorizationOrigin(); got != want {
			t.Errorf("AuthorizationOrigin for %q = %q, want %q", authURL, got, want)
		}
	}
}
