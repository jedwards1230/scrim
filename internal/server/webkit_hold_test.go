package server

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

const (
	safari  = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15"
	iPad    = "Mozilla/5.0 (iPad; CPU OS 18_7 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/140.0.0.0 Mobile/15E148 Safari/604.1"
	chrome  = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	firefox = "Mozilla/5.0 (X11; Linux x86_64; rv:142.0) Gecko/20100101 Firefox/142.0"
)

func TestHubHoldsWebKitNavigations(t *testing.T) {
	hub := newDeepHub(t)
	local, _ := newTestServer(t)
	frame := maps.Clone(navigate)
	frame["Sec-Fetch-Dest"] = "iframe"
	for name, tt := range map[string]struct {
		s       *Server
		agent   string
		headers map[string]string
		want    time.Duration
	}{
		"Safari":            {hub, safari, navigate, webkitHold},
		"Chrome on an iPad": {hub, iPad, navigate, webkitHold},
		"Chrome":            {hub, chrome, navigate, 0},
		"Firefox":           {hub, firefox, navigate, 0},
		"a frame":           {hub, safari, frame, 0},
		"a fetch":           {hub, safari, map[string]string{"Sec-Fetch-Dest": "empty", "Sec-Fetch-Mode": "cors"}, 0},
		"plain HTTP":        {hub, safari, nil, 0},
		"the local daemon":  {local, safari, navigate, 0},
	} {
		t.Run(name, func(t *testing.T) {
			handler := tt.s.routes()
			synctest.Test(t, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/c/deep", nil)
				req.Header.Set("User-Agent", tt.agent)
				for k, v := range tt.headers {
					req.Header.Set(k, v)
				}
				start := time.Now()
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if got := time.Since(start); got != tt.want || rec.Body.Len() == 0 {
					t.Errorf("answered %d after %v, want after %v", rec.Code, got, tt.want)
				}
			})
		})
	}
}

func TestWebKitHoldEndsWithTheRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	req.Header = http.Header{"User-Agent": {safari}, "Sec-Fetch-Dest": {"document"}, "Sec-Fetch-Mode": {"navigate"}}
	withWebKitHold(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the handler ran for a browser that has gone")
	})).ServeHTTP(httptest.NewRecorder(), req)
}
