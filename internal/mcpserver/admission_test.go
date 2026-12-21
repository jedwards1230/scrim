package mcpserver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/config"
)

// countingReader yields n bytes of 'A' and records how many were read, so a
// test can prove a body was refused without being buffered.
type countingReader struct {
	left int64
	read atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > c.left {
		n = c.left
	}
	for i := range p[:n] {
		p[i] = 'A'
	}
	c.left -= n
	c.read.Add(n)
	return int(n), nil
}

// holdingHandler blocks every request it serves until release is closed, and
// signals each arrival on entered.
type holdingHandler struct {
	entered chan struct{}
	release chan struct{}
}

func newHoldingHandler() *holdingHandler {
	return &holdingHandler{entered: make(chan struct{}, 16), release: make(chan struct{})}
}

func (h *holdingHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.entered <- struct{}{}
	<-h.release
	w.WriteHeader(http.StatusOK)
}

// post sends a POST with a body of the given declared length (-1 = unknown,
// as for a chunked body) through h and returns the recorder.
func post(h http.Handler, declared int64, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://scrim-mcp.test"+mcpPath, body)
	req.ContentLength = declared
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// startHeld serves one request through h in the background and waits until it
// holds its slot in hold.
func startHeld(t *testing.T, h http.Handler, hold *holdingHandler, declared int64) <-chan *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- post(h, declared, strings.NewReader("{}")) }()
	select {
	case <-hold.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("held request never reached the handler")
	}
	return done
}

// assertBusy sends a request through h that must be refused as busy. A
// request that is admitted instead would block in the holding handler, so it
// is bounded: the test fails rather than hangs.
func assertBusy(t *testing.T, h http.Handler, declared int64) {
	t.Helper()
	got := make(chan *httptest.ResponseRecorder, 1)
	go func() { got <- post(h, declared, strings.NewReader("{}")) }()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("request was admitted while every slot was taken")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 while saturated", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want %q", got, "2")
	}
}

func TestAdmissionSaturation(t *testing.T) {
	t.Run("every slot taken: busy with Retry-After", func(t *testing.T) {
		hold := newHoldingHandler()
		h := newAdmission(1, 1, 20*time.Millisecond).wrap(hold)
		done := startHeld(t, h, hold, 2)

		assertBusy(t, h, 2)

		close(hold.release)
		if rec := <-done; rec.Code != http.StatusOK {
			t.Fatalf("held request code = %d, want 200", rec.Code)
		}
		// The slot is released: the next request is served.
		if rec := post(h, 2, strings.NewReader("{}")); rec.Code != http.StatusOK {
			t.Fatalf("after release code = %d, want 200", rec.Code)
		}
	})

	t.Run("large slots taken: a large body is busy, a small one is served", func(t *testing.T) {
		hold := newHoldingHandler()
		h := newAdmission(4, 1, 20*time.Millisecond).wrap(hold)
		done := startHeld(t, h, hold, largeBodyBytes+1)

		assertBusy(t, h, largeBodyBytes+1)
		// A body of unknown length counts as large.
		assertBusy(t, h, -1)

		small := make(chan *httptest.ResponseRecorder, 1)
		go func() { small <- post(h, 2, strings.NewReader("{}")) }()
		select {
		case <-hold.entered:
		case rec := <-small:
			t.Fatalf("small request was refused (%d) though only large slots were full", rec.Code)
		}
		close(hold.release)
		<-done
		if rec := <-small; rec.Code != http.StatusOK {
			t.Fatalf("small request code = %d, want 200", rec.Code)
		}
	})

	t.Run("large requests waiting for a large slot do not starve small ones", func(t *testing.T) {
		hold := newHoldingHandler()
		h := newAdmission(2, 1, 2*time.Second).wrap(hold)
		done := startHeld(t, h, hold, largeBodyBytes+1)

		// A second large request queues for the one large slot.
		queued := make(chan *httptest.ResponseRecorder, 1)
		go func() { queued <- post(h, largeBodyBytes+1, strings.NewReader("{}")) }()
		time.Sleep(50 * time.Millisecond)

		// The second general slot must still be free for a small request.
		small := make(chan *httptest.ResponseRecorder, 1)
		go func() { small <- post(h, 2, strings.NewReader("{}")) }()
		select {
		case <-hold.entered:
		case rec := <-small:
			t.Fatalf("small request was refused (%d) while a large one only queued", rec.Code)
		case <-time.After(time.Second):
			t.Fatal("small request was not admitted while a large one only queued")
		}
		close(hold.release)
		for _, ch := range []<-chan *httptest.ResponseRecorder{done, queued, small} {
			if rec := <-ch; rec.Code != http.StatusOK {
				t.Errorf("code = %d, want 200 once slots free up", rec.Code)
			}
		}
	})

	t.Run("a short burst waits for a slot rather than failing", func(t *testing.T) {
		hold := newHoldingHandler()
		h := newAdmission(1, 1, 5*time.Second).wrap(hold)
		done := startHeld(t, h, hold, 2)

		queued := make(chan *httptest.ResponseRecorder, 1)
		go func() { queued <- post(h, 2, strings.NewReader("{}")) }()
		time.Sleep(20 * time.Millisecond)
		close(hold.release)
		<-done
		if rec := <-queued; rec.Code != http.StatusOK {
			t.Fatalf("queued request code = %d, want 200", rec.Code)
		}
	})
}

// TestAdmissionOversizeBody proves an oversize body is refused 413 without
// being buffered: on its declared length before a byte is read, and, when no
// length is declared, as soon as it passes the cap.
func TestAdmissionOversizeBody(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}

	t.Run("declared length over the cap: nothing read", func(t *testing.T) {
		h := newHTTPHandler(cfg, "test", nil, nil)
		body := &countingReader{left: maxRPCBodyBytes + 1}
		rec := post(h, maxRPCBodyBytes+1, body)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("code = %d, want 413", rec.Code)
		}
		if n := body.read.Load(); n != 0 {
			t.Fatalf("read %d body bytes before refusing, want 0", n)
		}
	})

	// A body that declares no length is cut off at the cap by whichever
	// reader meets it first: the OAuth scope pre-check, or the go-sdk.
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	tok := as.mint(t, mintOpts{aud: testAudience, scope: scopeWrite, sub: "s1",
		extra: map[string]any{"email": "a@example.com"}})
	for _, tc := range []struct {
		name   string
		oauth  *oauthValidator
		bearer string
	}{
		{"OAuth on: the scope pre-check stops reading at the cap", v, tok},
		{"OAuth off: the go-sdk stops reading at the cap", nil, ""},
	} {
		t.Run("undeclared length over the cap, "+tc.name, func(t *testing.T) {
			h := newHTTPHandler(cfg, "test", nil, tc.oauth)
			const size = 3 * maxRPCBodyBytes
			body := &countingReader{left: size}
			req := httptest.NewRequest(http.MethodPost, "https://scrim-mcp.example"+mcpPath, body)
			req.ContentLength = -1
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("code = %d, want 413", rec.Code)
			}
			// The read may run one buffer past the cap, never to the end
			// of the body.
			if n := body.read.Load(); n > maxRPCBodyBytes+64<<10 {
				t.Fatalf("read %d of %d body bytes; the cap is %d", n, size, maxRPCBodyBytes)
			}
		})
	}
}
