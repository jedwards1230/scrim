package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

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

// limits builds admission limits for a test: inFlight general slots, large
// large-body slots, one heavy slot, the given wait, and short body reads.
func limits(inFlight, large int, wait time.Duration) admissionLimits {
	return admissionLimits{
		inFlight: inFlight, largeInFlight: large, heavyInFlight: 1,
		wait: wait, smallRead: 300 * time.Millisecond, largeRead: 300 * time.Millisecond,
	}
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
func assertBusy(t *testing.T, h http.Handler, declared int64, body string) {
	t.Helper()
	got := make(chan *httptest.ResponseRecorder, 1)
	go func() { got <- post(h, declared, strings.NewReader(body)) }()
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

// assertServed sends a request through h that must reach the holding handler.
func assertServed(t *testing.T, h http.Handler, hold *holdingHandler, declared int64, body string) <-chan *httptest.ResponseRecorder {
	t.Helper()
	got := make(chan *httptest.ResponseRecorder, 1)
	go func() { got <- post(h, declared, strings.NewReader(body)) }()
	select {
	case <-hold.entered:
	case rec := <-got:
		t.Fatalf("request was refused (%d), want it admitted", rec.Code)
	case <-time.After(3 * time.Second):
		t.Fatal("request was never admitted")
	}
	return got
}

func TestAdmissionSaturation(t *testing.T) {
	t.Run("every slot taken: busy with Retry-After", func(t *testing.T) {
		hold := newHoldingHandler()
		h := newAdmission(limits(1, 1, 20*time.Millisecond), nil).wrap(hold)
		done := startHeld(t, h, hold, 2)

		assertBusy(t, h, 2, "{}")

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
		h := newAdmission(limits(4, 1, 20*time.Millisecond), nil).wrap(hold)
		done := startHeld(t, h, hold, largeBodyBytes+1)

		assertBusy(t, h, largeBodyBytes+1, "{}")
		// A body of unknown length is classed by what arrives: past the
		// threshold it needs a large slot...
		assertBusy(t, h, -1, strings.Repeat("A", largeBodyBytes+1))
		// ...and a small one does not.
		small := assertServed(t, h, hold, -1, "{}")
		declared := assertServed(t, h, hold, 2, "{}")

		close(hold.release)
		for _, ch := range []<-chan *httptest.ResponseRecorder{done, small, declared} {
			if rec := <-ch; rec.Code != http.StatusOK {
				t.Errorf("code = %d, want 200", rec.Code)
			}
		}
	})

	t.Run("an unknown-length body that turns out large waits for a large slot", func(t *testing.T) {
		hold := newHoldingHandler()
		h := newAdmission(limits(2, 1, 5*time.Second), nil).wrap(hold)
		done := startHeld(t, h, hold, largeBodyBytes+1)

		big := make(chan *httptest.ResponseRecorder, 1)
		go func() { big <- post(h, -1, strings.NewReader(strings.Repeat("A", largeBodyBytes+10))) }()
		time.Sleep(50 * time.Millisecond)
		// While it waits it has given its general slot back: a small
		// request still gets the other one.
		small := assertServed(t, h, hold, 2, "{}")

		close(hold.release)
		for _, ch := range []<-chan *httptest.ResponseRecorder{done, big, small} {
			if rec := <-ch; rec.Code != http.StatusOK {
				t.Errorf("code = %d, want 200", rec.Code)
			}
		}
	})

	t.Run("large requests waiting for a large slot do not starve small ones", func(t *testing.T) {
		hold := newHoldingHandler()
		h := newAdmission(limits(2, 1, 2*time.Second), nil).wrap(hold)
		done := startHeld(t, h, hold, largeBodyBytes+1)

		// A second large request queues for the one large slot.
		queued := make(chan *httptest.ResponseRecorder, 1)
		go func() { queued <- post(h, largeBodyBytes+1, strings.NewReader("{}")) }()
		time.Sleep(50 * time.Millisecond)

		// The second general slot must still be free for a small request.
		small := assertServed(t, h, hold, 2, "{}")
		close(hold.release)
		for _, ch := range []<-chan *httptest.ResponseRecorder{done, queued, small} {
			if rec := <-ch; rec.Code != http.StatusOK {
				t.Errorf("code = %d, want 200 once slots free up", rec.Code)
			}
		}
	})

	t.Run("a short burst waits for a slot rather than failing", func(t *testing.T) {
		hold := newHoldingHandler()
		h := newAdmission(limits(1, 1, 5*time.Second), nil).wrap(hold)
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

	t.Run("a call waiting for a file-tool slot holds no general slot", func(t *testing.T) {
		hold := newHoldingHandler()
		h := newAdmission(limits(2, 1, 2*time.Second), nil).wrap(hold)
		heavy := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_file"}}`
		light := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"status"}}`
		first := assertServed(t, h, hold, int64(len(heavy)), heavy)

		// The second heavy call waits for the one heavy slot...
		queued := make(chan *httptest.ResponseRecorder, 1)
		go func() { queued <- post(h, int64(len(heavy)), strings.NewReader(heavy)) }()
		time.Sleep(50 * time.Millisecond)
		select {
		case <-hold.entered:
			t.Fatal("a second heavy call was admitted while the one heavy slot was taken")
		default:
		}
		// ...without the second general slot, which a light call gets.
		lightDone := assertServed(t, h, hold, int64(len(light)), light)

		close(hold.release)
		for _, ch := range []<-chan *httptest.ResponseRecorder{first, queued, lightDone} {
			if rec := <-ch; rec.Code != http.StatusOK {
				t.Errorf("code = %d, want 200 once slots free up", rec.Code)
			}
		}
	})

	t.Run("a panicking handler releases its slots", func(t *testing.T) {
		calls := 0
		h := newAdmission(limits(1, 1, 20*time.Millisecond), nil).wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if calls == 1 {
				panic("boom")
			}
			w.WriteHeader(http.StatusOK)
		}))
		func() {
			defer func() { _ = recover() }()
			post(h, largeBodyBytes+1, strings.NewReader("{}"))
		}()
		// Both the general and the large slot are free again.
		if rec := post(h, largeBodyBytes+1, strings.NewReader("{}")); rec.Code != http.StatusOK {
			t.Fatalf("after a panic code = %d, want 200", rec.Code)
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

	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	tok := as.mint(t, mintOpts{aud: testAudience, scope: scopeWrite, sub: "s1",
		extra: map[string]any{"email": "a@example.com"}})
	for _, tc := range []struct {
		name   string
		oauth  *oauthValidator
		bearer string
	}{
		{"OAuth on", v, tok},
		{"OAuth off", nil, ""},
	} {
		t.Run("undeclared length over the cap, "+tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			h := newHTTPHandlerWith(cfg, "test", nil, tc.oauth, defaultAdmissionLimits, &logged)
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
			// Admission stops one byte past the cap, never at the end.
			if n := body.read.Load(); n > maxRPCBodyBytes+1 {
				t.Fatalf("read %d of %d body bytes; the cap is %d", n, size, maxRPCBodyBytes)
			}
			if !strings.Contains(logged.String(), refusedOversize) {
				t.Fatalf("refusal log = %q, want it to name %q", logged.String(), refusedOversize)
			}
			if tc.bearer != "" && strings.Contains(logged.String(), tc.bearer) {
				t.Fatal("refusal log carries the bearer token")
			}
		})
	}
}

// rawRequest opens a TCP connection to srv and writes head (the request line
// and headers, without the final blank line) followed by body, then leaves the
// connection open. It returns a reader for the response.
func rawRequest(t *testing.T, srv *httptest.Server, head, body string) (*bufio.Reader, net.Conn) {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, head+"\r\n\r\n"+body); err != nil {
		t.Fatal(err)
	}
	return bufio.NewReader(conn), conn
}

// TestAdmissionSlowBody proves a request whose body stops arriving frees its
// slot in the body read timeout, over a real http.Server, for a declared
// length and for a chunked body.
func TestAdmissionSlowBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		head string
		body string
	}{
		{"declared length, nothing sent", "POST /mcp HTTP/1.1\r\nHost: x\r\nContent-Length: 100", ""},
		{"chunked, one chunk then nothing", "POST /mcp HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked", "2\r\n{}\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served := make(chan struct{}, 4)
			h := newAdmission(limits(1, 1, 5*time.Second), nil).wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				served <- struct{}{}
				w.WriteHeader(http.StatusOK)
			}))
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)

			start := time.Now()
			br, conn := rawRequest(t, srv, tc.head, tc.body)
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("no response to a stalled body: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("code = %d, want 408", resp.StatusCode)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("slot held %v by a stalled body; the read timeout is 300ms", d)
			}
			select {
			case <-served:
				t.Fatal("a stalled request reached the handler")
			default:
			}
			// The one slot is free again.
			resp2, err := srv.Client().Post(srv.URL+mcpPath, "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			_ = resp2.Body.Close()
			if resp2.StatusCode != http.StatusOK {
				t.Fatalf("next request code = %d, want 200", resp2.StatusCode)
			}
		})
	}
}

// TestAdmissionChunkedOverRealServer drives chunked bodies through a real
// http.Server: a small one is served while the large slot is taken, a large
// one is refused, and the handler sees the whole body.
func TestAdmissionChunkedOverRealServer(t *testing.T) {
	hold := newHoldingHandler()
	var gotLen atomic.Int64
	h := newAdmission(limits(4, 1, 50*time.Millisecond), nil).wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotLen.Store(int64(len(b)))
		if r.Header.Get("X-Hold") != "" {
			hold.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	chunked := func(n int, holdIt bool) (*http.Response, error) {
		// An io.Reader with no length makes the client send it chunked.
		req, _ := http.NewRequest(http.MethodPost, srv.URL+mcpPath, io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("A"), n))))
		if holdIt {
			req.Header.Set("X-Hold", "1")
		}
		return srv.Client().Do(req)
	}

	// Take the one large slot with a chunked large body.
	held := make(chan *http.Response, 1)
	go func() {
		resp, err := chunked(largeBodyBytes+1, true)
		if err == nil {
			held <- resp
		}
		close(held)
	}()
	select {
	case <-hold.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("large chunked request never reached the handler")
	}
	if n := gotLen.Load(); n != largeBodyBytes+1 {
		t.Fatalf("handler read %d bytes, want the whole %d", n, largeBodyBytes+1)
	}

	resp, err := chunked(largeBodyBytes+1, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("second large chunked code = %d, want 503", resp.StatusCode)
	}

	resp, err = chunked(10, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("small chunked code = %d, want 200 while only the large slot is taken", resp.StatusCode)
	}

	close(hold.release)
	if r, ok := <-held; ok {
		_ = r.Body.Close()
	}
}

// heavyCall builds a tools/call request for the receiving middleware.
func heavyCall(name string) mcp.Request {
	return &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: name}}
}

func TestHeavyToolMiddleware(t *testing.T) {
	a := newAdmission(limits(4, 1, 30*time.Millisecond), nil)
	ok := func(context.Context, string, mcp.Request) (mcp.Result, error) {
		return &mcp.CallToolResult{}, nil
	}
	mw := a.heavyToolMiddleware(ok)
	isBusy := func(res mcp.Result) bool {
		r, _ := res.(*mcp.CallToolResult)
		return r != nil && r.IsError
	}

	// Over HTTP the slot joins the request's hold and outlives the call.
	hold := &heavyHold{sem: a.heavy}
	ctx := context.WithValue(context.Background(), heavyHoldKey{}, hold)
	if res, _ := mw(ctx, "tools/call", heavyCall("read_file")); isBusy(res) {
		t.Fatal("first heavy call refused")
	}
	if res, _ := mw(context.Background(), "tools/call", heavyCall("write_file")); !isBusy(res) {
		t.Fatal("a second heavy call was admitted while the hold still has the one slot")
	}
	// A tool outside heavyTools, and anything that is not a call, is never held.
	if res, _ := mw(context.Background(), "tools/call", heavyCall("status")); isBusy(res) {
		t.Fatal("a light tool was refused")
	}
	if res, _ := mw(context.Background(), "tools/list", &mcp.ListToolsRequest{}); isBusy(res) {
		t.Fatal("tools/list was refused")
	}
	hold.release()

	// A slot taken after the hold was released is the call's own to release,
	// not lost to a count nothing drains.
	if res, _ := mw(ctx, "tools/call", heavyCall("read_file")); isBusy(res) {
		t.Fatal("heavy call after the hold's release refused")
	}
	if res, _ := mw(context.Background(), "tools/call", heavyCall("read_file")); isBusy(res) {
		t.Fatal("a call after an add-after-release was refused: that slot leaked")
	}

	// A slot admission prepaid is claimed, not taken a second time.
	prepaid := &heavyHold{sem: a.heavy}
	a.heavy <- struct{}{}
	prepaid.prepaid()
	pctx := context.WithValue(context.Background(), heavyHoldKey{}, prepaid)
	if res, _ := mw(pctx, "tools/call", heavyCall("write_file")); isBusy(res) {
		t.Fatal("call with a prepaid slot refused: it tried to take another")
	}
	prepaid.release()

	// With no hold (stdio) the slot is released when the call returns.
	for i := range 3 {
		if res, _ := mw(context.Background(), "tools/call", heavyCall("edit_file")); isBusy(res) {
			t.Fatalf("call %d refused: the previous call kept its slot", i)
		}
	}
}

func TestSubjectLimiter(t *testing.T) {
	hold := newHoldingHandler()
	lim := newSubjectLimiter(1, 30*time.Millisecond, nil)
	h := lim.wrap(hold)
	as := func(sub string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://scrim-mcp.test"+mcpPath, strings.NewReader("{}"))
		return r.WithContext(ctxWithOAuthActor(r.Context(), actor{ID: sub, Email: sub + "@example.com"}))
	}
	serve := func(r *http.Request) <-chan *httptest.ResponseRecorder {
		ch := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			ch <- rec
		}()
		return ch
	}

	first := serve(as("alice"))
	<-hold.entered

	select {
	case rec := <-serve(as("alice")):
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "2" {
			t.Fatalf("second alice request = %d (Retry-After %q), want 429 with Retry-After 2", rec.Code, rec.Header().Get("Retry-After"))
		}
	case <-hold.entered:
		t.Fatal("alice got a second request in past her limit of one")
	case <-time.After(3 * time.Second):
		t.Fatal("second alice request neither refused nor admitted")
	}

	bob := serve(as("bob"))
	select {
	case <-hold.entered:
	case rec := <-bob:
		t.Fatalf("bob refused (%d) because of alice's requests", rec.Code)
	}
	close(hold.release)
	<-first
	<-bob

	// Released: alice is served again, and her entry is gone from the map.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, as("alice"))
	if rec.Code != http.StatusOK {
		t.Fatalf("alice after release = %d, want 200", rec.Code)
	}
	lim.mu.Lock()
	n := len(lim.sems)
	lim.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d subjects still tracked with nothing in flight, want 0", n)
	}
}

func TestRefusalLog(t *testing.T) {
	var buf bytes.Buffer
	now := time.Unix(1000, 0)
	l := newRefusalLog(&buf, time.Minute)
	l.now = func() time.Time { return now }

	l.note(refusedAll)
	if got := strings.Count(buf.String(), "\n"); got != 1 {
		t.Fatalf("first refusal wrote %d lines, want 1", got)
	}
	for range 5 {
		l.note(refusedLarge)
	}
	l.note(refusedOversize)
	if got := strings.Count(buf.String(), "\n"); got != 1 {
		t.Fatalf("refusals inside the interval wrote %d lines, want still 1", got)
	}
	now = now.Add(time.Minute)
	l.note(refusedSubject)
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2 after the interval:\n%s", len(lines), buf.String())
	}
	want := fmt.Sprintf("refused 7 /mcp request(s) since the last report (%s: 5, %s: 1, %s: 1)", refusedLarge, refusedOversize, refusedSubject)
	if !strings.Contains(lines[1], want) {
		t.Fatalf("summary = %q, want it to contain %q", lines[1], want)
	}
}

// TestHTTPHandlerAdmissionOrder checks the composed /mcp handler with OAuth on:
// a request is authenticated before it takes a slot, and one subject's
// requests are capped before they reach admission.
func TestHTTPHandlerAdmissionOrder(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	mint := func(sub string) string {
		return as.mint(t, mintOpts{aud: testAudience, scope: scopeWrite, sub: sub,
			extra: map[string]any{"email": sub + "@example.com"}})
	}

	t.Run("no slots at all: unauthenticated is 401, authenticated is busy", func(t *testing.T) {
		// A general pool of size zero never admits anything.
		h := newHTTPHandlerWith(cfg, "test", nil, v, limits(0, 1, 20*time.Millisecond), nil)
		req := httptest.NewRequest(http.MethodPost, "https://scrim-mcp.example"+mcpPath, strings.NewReader(rpcBody("status")))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated code = %d, want 401 before admission", rec.Code)
		}
		req = httptest.NewRequest(http.MethodPost, "https://scrim-mcp.example"+mcpPath, strings.NewReader(rpcBody("status")))
		req.Header.Set("Authorization", "Bearer "+mint("s1"))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("authenticated code = %d, want 503 with no slots", rec.Code)
		}
	})

	t.Run("one subject cannot take every slot", func(t *testing.T) {
		l := limits(maxInFlight, 1, 200*time.Millisecond)
		l.smallRead = 3 * time.Second
		srv := httptest.NewServer(newHTTPHandlerWith(cfg, "test", nil, v, l, nil))
		t.Cleanup(srv.Close)
		alice := mint("alice")
		// maxPerSubject requests whose bodies never arrive: each holds a
		// subject slot and a general slot while admission waits for it.
		for range maxPerSubject {
			rawRequest(t, srv, "POST /mcp HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer "+alice+"\r\nContent-Length: 100", "")
		}
		time.Sleep(100 * time.Millisecond)

		send := func(tok string) int {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+mcpPath, strings.NewReader(rpcBody("status")))
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		if code := send(alice); code != http.StatusTooManyRequests {
			t.Fatalf("alice's next request = %d, want 429 at her limit", code)
		}
		if code := send(mint("bob")); code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable {
			t.Fatalf("bob's request = %d, refused because of alice's", code)
		}
	})
}

func TestCallsHeavyTool(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_file"}}`, true},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"status"}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, false},
		{`[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"status"}},{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"push"}}]`, true},
		{`[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}]`, false},
		{`not json`, false},
		{``, false},
	} {
		if got := callsHeavyTool([]byte(tc.body)); got != tc.want {
			t.Errorf("callsHeavyTool(%s) = %v, want %v", tc.body, got, tc.want)
		}
	}
}

const heavyBody = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_file"}}`

// TestHeavyWriteDeadline proves a client that never reads its response
// cannot pin a heavy slot, and that the deadline does not outlive its
// response on a kept-alive connection.
func TestHeavyWriteDeadline(t *testing.T) {
	l := limits(4, 1, 3*time.Second)
	l.writeIdle = 300 * time.Millisecond
	big := bytes.Repeat([]byte("x"), 64<<20)
	h := newAdmission(l, nil).wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Big") == "" {
			w.WriteHeader(http.StatusOK)
			return
		}
		// A large response, far more than the socket buffers hold, in one
		// Write as the go-sdk writes one.
		_, _ = w.Write(big)
	}))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	t.Run("a stalled reader releases its slot", func(t *testing.T) {
		// A stalled reader takes the one heavy slot.
		rawRequest(t, srv, fmt.Sprintf("POST /mcp HTTP/1.1\r\nHost: x\r\nX-Big: 1\r\nContent-Length: %d", len(heavyBody)), heavyBody)
		time.Sleep(100 * time.Millisecond)

		start := time.Now()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+mcpPath, strings.NewReader(heavyBody))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("heavy call behind a stalled reader = %d, want 200 once its slot is released", resp.StatusCode)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("waited %v for the stalled reader's slot; the write deadline is 300ms", d)
		}
	})

	t.Run("the deadline ends with its response", func(t *testing.T) {
		// A fresh server, so the test can fill the slots and get a refusal,
		// the one response written without arming a deadline of its own.
		l := limits(4, 1, 50*time.Millisecond)
		l.writeIdle = 300 * time.Millisecond
		a := newAdmission(l, nil)
		srv := httptest.NewServer(a.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})))
		t.Cleanup(srv.Close)
		client := srv.Client()
		do := func(body string) int {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+mcpPath, strings.NewReader(body))
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request on a reused connection failed: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		if code := do(heavyBody); code != http.StatusOK {
			t.Fatalf("first = %d", code)
		}
		// Past the first response's deadline, on the same kept-alive
		// connection, later responses are still written: the deadline is
		// cleared when the response ends (by wrap, and by net/http too).
		time.Sleep(500 * time.Millisecond)
		if code := do("{}"); code != http.StatusOK {
			t.Fatalf("light call after the deadline = %d, want 200", code)
		}
		time.Sleep(500 * time.Millisecond)
		for range cap(a.all) {
			a.all <- struct{}{}
		}
		if code := do("{}"); code != http.StatusServiceUnavailable {
			t.Fatalf("refusal after the deadline = %d, want 503", code)
		}
	})
}

// TestHeavyPerSubject proves one account holds at most one file-tool slot.
func TestHeavyPerSubject(t *testing.T) {
	hold := newHoldingHandler()
	h := newAdmission(limits(8, 2, 50*time.Millisecond), nil)
	h.heavy = make(chan struct{}, 2)
	wrapped := h.wrap(hold)
	as := func(sub string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://scrim-mcp.test"+mcpPath, strings.NewReader(heavyBody))
		return r.WithContext(ctxWithOAuthActor(r.Context(), actor{ID: sub, Email: sub + "@example.com"}))
	}
	serve := func(r *http.Request) <-chan *httptest.ResponseRecorder {
		ch := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, r)
			ch <- rec
		}()
		return ch
	}
	first := serve(as("alice"))
	<-hold.entered

	select {
	case rec := <-serve(as("alice")):
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "2" {
			t.Fatalf("alice's second file call = %d (Retry-After %q), want 429", rec.Code, rec.Header().Get("Retry-After"))
		}
	case <-hold.entered:
		t.Fatal("alice ran two file calls at once")
	case <-time.After(3 * time.Second):
		t.Fatal("alice's second file call neither refused nor admitted")
	}
	bob := serve(as("bob"))
	select {
	case <-hold.entered:
	case rec := <-bob:
		t.Fatalf("bob refused (%d) because of alice's file call", rec.Code)
	}
	close(hold.release)
	<-first
	<-bob
	// Released with the hold: alice can run one again.
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, as("alice"))
	if rec.Code != http.StatusOK {
		t.Fatalf("alice after release = %d, want 200", rec.Code)
	}
}

// TestHeavyBatchPerSubject: a batch's second file call for the same account
// is refused at once, with a message saying why.
func TestHeavyBatchPerSubject(t *testing.T) {
	a := newAdmission(limits(4, 1, 2*time.Second), nil)
	a.heavy = make(chan struct{}, 2)
	ok := func(context.Context, string, mcp.Request) (mcp.Result, error) { return &mcp.CallToolResult{}, nil }
	mw := a.heavyToolMiddleware(ok)
	hold := &heavyHold{sem: a.heavy}
	ctx := ctxWithOAuthActor(context.WithValue(context.Background(), heavyHoldKey{}, hold), actor{ID: "alice", Email: "a@example.com"})

	if res, _ := mw(ctx, "tools/call", heavyCall("read_file")); res.(*mcp.CallToolResult).IsError {
		t.Fatal("first file call refused")
	}
	start := time.Now()
	res, _ := mw(ctx, "tools/call", heavyCall("write_file"))
	r := res.(*mcp.CallToolResult)
	if !r.IsError {
		t.Fatal("a second file call in one batch ran for the same account")
	}
	if txt := r.Content[0].(*mcp.TextContent).Text; !strings.Contains(txt, "batch") {
		t.Errorf("refusal %q does not say a batch carries only one", txt)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("refusal took %v; it should not wait on its own request", d)
	}
	hold.release()
	if len(a.heavy) != 0 {
		t.Fatalf("%d heavy slots still held after release", len(a.heavy))
	}
}

// TestHeavyGeneralRetakeOwnWait: a file call that waited most of its budget
// for a heavy slot still gets a full wait for its general slot.
func TestHeavyGeneralRetakeOwnWait(t *testing.T) {
	const wait = time.Second
	a := newAdmission(limits(1, 1, wait), nil)
	h := a.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	a.heavy <- struct{}{} // the one heavy slot is taken

	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://scrim-mcp.test"+mcpPath, strings.NewReader(heavyBody)))
		done <- rec.Code
	}()
	// The request drops its general slot to wait for the heavy one; take
	// that general slot so it is full when the heavy slot frees.
	time.Sleep(100 * time.Millisecond)
	a.all <- struct{}{}
	time.Sleep(500 * time.Millisecond)
	<-a.heavy // heavy frees at ~0.6s: most of the heavy wait is spent
	time.Sleep(600 * time.Millisecond)
	<-a.all // general frees at ~1.2s: past the heavy wait's end, within its own

	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("file call = %d, want 200: the general slot's wait was cut short by the heavy one", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("file call neither served nor refused")
	}
}

// TestHeavyMiddlewareWithHoldDoesNotWait: over HTTP the request holds a
// general slot while dispatched, so a file call that finds no slot is
// refused at once rather than waiting while holding it.
func TestHeavyMiddlewareWithHoldDoesNotWait(t *testing.T) {
	a := newAdmission(limits(4, 1, 2*time.Second), nil)
	ok := func(context.Context, string, mcp.Request) (mcp.Result, error) {
		return &mcp.CallToolResult{}, nil
	}
	mw := a.heavyToolMiddleware(ok)
	a.heavy <- struct{}{} // all heavy slots are taken

	hold := &heavyHold{sem: a.heavy}
	ctx := context.WithValue(context.Background(), heavyHoldKey{}, hold)
	start := time.Now()
	res, _ := mw(ctx, "tools/call", heavyCall("read_file"))
	if r, _ := res.(*mcp.CallToolResult); r == nil || !r.IsError {
		t.Fatal("file call admitted with no heavy slot free")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("file call with a hold waited %v for a heavy slot; it must not wait", d)
	}

	// Same for the per-subject slot, held elsewhere by the same account,
	// with a heavy slot free.
	<-a.heavy
	sctx := ctxWithOAuthActor(context.Background(), actor{ID: "alice", Email: "alice@example.com"})
	release, got := a.heavySubjects.acquire(sctx, "alice")
	if !got {
		t.Fatal("setup: alice's subject slot")
	}
	defer release()
	hctx := context.WithValue(sctx, heavyHoldKey{}, &heavyHold{sem: a.heavy})
	start = time.Now()
	res, _ = mw(hctx, "tools/call", heavyCall("read_file"))
	if r, _ := res.(*mcp.CallToolResult); r == nil || !r.IsError {
		t.Fatal("alice's second file call admitted")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("file call with a hold waited %v for the subject slot; it must not wait", d)
	}
	if n := len(a.heavy); n != 0 {
		t.Fatalf("%d heavy slots taken after a refused call, want 0", n)
	}
}

// bigResponseServer serves a 64 MiB response to a heavy call, far more than
// the socket buffers hold, in one Write as the go-sdk writes a response,
// behind admission with the given write bounds.
func bigResponseServer(t *testing.T, idle, ceiling time.Duration) *httptest.Server {
	t.Helper()
	l := limits(4, 1, 3*time.Second)
	l.writeIdle, l.writeCeiling = idle, ceiling
	big := bytes.Repeat([]byte("x"), 64<<20)
	srv := httptest.NewServer(newAdmission(l, nil).wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(big)
	})))
	t.Cleanup(srv.Close)
	return srv
}

// slowRead reads a heavy call's response 1 MiB at a time with a pause after
// each, until the server closes the connection, and returns the bytes read.
func slowRead(t *testing.T, srv *httptest.Server, pause time.Duration) int {
	t.Helper()
	br, _ := rawRequest(t, srv, fmt.Sprintf("POST /mcp HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: %d", len(heavyBody)), heavyBody)
	buf := make([]byte, 1<<20)
	total := 0
	for {
		n, err := io.ReadFull(br, buf)
		total += n
		if err != nil {
			return total
		}
		time.Sleep(pause)
	}
}

// TestHeavyWriteIdle: the write deadline is an idle one. A reader that is
// slow but keeps reading gets its whole response, though it takes several
// idle periods; the ceiling still ends one that takes too long.
func TestHeavyWriteIdle(t *testing.T) {
	const want = 64 << 20
	t.Run("a slow but progressing reader finishes", func(t *testing.T) {
		srv := bigResponseServer(t, 300*time.Millisecond, 20*time.Second)
		start := time.Now()
		got := slowRead(t, srv, 30*time.Millisecond)
		if got < want {
			t.Fatalf("read %d bytes in %v, want the whole %d-byte response", got, time.Since(start), want)
		}
		if d := time.Since(start); d < 600*time.Millisecond {
			t.Fatalf("read took %v; the test needs it to span several idle periods", d)
		}
	})
	t.Run("the ceiling ends a response that takes too long", func(t *testing.T) {
		srv := bigResponseServer(t, 300*time.Millisecond, 700*time.Millisecond)
		if got := slowRead(t, srv, 30*time.Millisecond); got >= want {
			t.Fatalf("read the whole response (%d bytes) past a 700ms ceiling", got)
		}
	})
}

// TestLightWriteDeadline: a light request holds a general slot too, so a
// client that stops reading its response frees that slot within the idle
// bound, like a file-tool call's.
func TestLightWriteDeadline(t *testing.T) {
	l := limits(1, 1, 3*time.Second)
	l.writeIdle = 300 * time.Millisecond
	big := bytes.Repeat([]byte("x"), 64<<20)
	srv := httptest.NewServer(newAdmission(l, nil).wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Big") != "" {
			_, _ = w.Write(big) // far more than the socket buffers hold
			return
		}
		w.WriteHeader(http.StatusOK)
	})))
	t.Cleanup(srv.Close)

	// A light call (no file tool) that never reads takes the one general slot.
	rawRequest(t, srv, "POST /mcp HTTP/1.1\r\nHost: x\r\nX-Big: 1\r\nContent-Length: 2", "{}")
	time.Sleep(100 * time.Millisecond)

	start := time.Now()
	resp, err := srv.Client().Post(srv.URL+mcpPath, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("light call behind a stalled reader = %d, want 200 once its slot is released", resp.StatusCode)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("waited %v for the stalled reader's general slot; the idle bound is 300ms", d)
	}
}

// TestHeavySubjectReleasedWithoutHold: a call that cannot leave its subject
// slot to a hold (none, or one already released) releases it itself.
func TestHeavySubjectReleasedWithoutHold(t *testing.T) {
	a := newAdmission(limits(4, 1, 30*time.Millisecond), nil)
	mw := a.heavyToolMiddleware(func(context.Context, string, mcp.Request) (mcp.Result, error) {
		return &mcp.CallToolResult{}, nil
	})
	sctx := ctxWithOAuthActor(context.Background(), actor{ID: "alice", Email: "alice@example.com"})
	released := &heavyHold{sem: a.heavy}
	released.release()
	for name, ctx := range map[string]context.Context{
		"no hold":       sctx,
		"released hold": context.WithValue(sctx, heavyHoldKey{}, released),
	} {
		if res, _ := mw(ctx, "tools/call", heavyCall("write_file")); res.(*mcp.CallToolResult).IsError {
			t.Fatalf("%s: file call refused", name)
		}
		a.heavySubjects.mu.Lock()
		n := len(a.heavySubjects.sems)
		a.heavySubjects.mu.Unlock()
		if n != 0 {
			t.Fatalf("%s: alice's subject slot still held after the call", name)
		}
	}
}

// TestAdmissionOwnWaitPerSlot: a request that spent most of its wait on its
// large slot still gets a full wait for its general one, for a declared
// length and for an unknown length promoted once it turned out large.
func TestAdmissionOwnWaitPerSlot(t *testing.T) {
	const wait = time.Second
	largeBody := `{"jsonrpc":"2.0","id":1,"method":"tools/list","pad":"` + strings.Repeat("x", largeBodyBytes) + `"}`
	for _, tc := range []struct {
		name     string
		inFlight int
		req      func() *http.Request
	}{
		{"declared length", 1, func() *http.Request {
			return httptest.NewRequest(http.MethodPost, "http://scrim-mcp.test"+mcpPath, strings.NewReader(largeBody))
		}},
		// Unknown length: it takes a general slot, reads the prefix, then
		// drops that slot to wait for a large one. The second general slot
		// is the one the test holds.
		{"promoted", 2, func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "http://scrim-mcp.test"+mcpPath, io.MultiReader(strings.NewReader(largeBody)))
			r.ContentLength = -1
			return r
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAdmission(limits(tc.inFlight, 1, wait), nil)
			h := a.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
			a.large <- struct{}{} // the one large slot is taken
			for range tc.inFlight - 1 {
				a.all <- struct{}{}
			}
			done := make(chan int, 1)
			go func() {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, tc.req())
				done <- rec.Code
			}()
			// While the request waits for its large slot, fill the general
			// pool so it is full when the large slot frees.
			time.Sleep(100 * time.Millisecond)
			a.all <- struct{}{}
			time.Sleep(500 * time.Millisecond)
			<-a.large // large frees at ~0.6s: most of the large wait is spent
			time.Sleep(600 * time.Millisecond)
			<-a.all // general frees at ~1.2s: past the large wait's end, within its own

			select {
			case code := <-done:
				if code != http.StatusOK {
					t.Fatalf("request = %d, want 200: the general slot's wait was cut short by the large one", code)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("request neither served nor refused")
			}
		})
	}
}

// TestHeavyWaitersBounded: file-tool calls waiting for their heavy slot give
// up their general slot but keep their body, so their number is bounded on
// its own. With OAuth off, calls past the bound are refused at once, and the
// bound is released on every path.
func TestHeavyWaitersBounded(t *testing.T) {
	heavyReq := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "http://scrim-mcp.test"+mcpPath, strings.NewReader(heavyBody))
	}
	t.Run("excess waiters are refused and the bound is released", func(t *testing.T) {
		const inFlight, calls = 2, 5
		hold := newHoldingHandler()
		a := newAdmission(limits(inFlight, 1, 3*time.Second), nil)
		h := a.wrap(hold)
		a.heavy <- struct{}{} // the one heavy slot is taken: every call waits

		codes := make(chan int, calls)
		for range calls {
			go func() {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, heavyReq())
				codes <- rec.Code
			}()
		}
		// Every call past the bound is refused 503 at once, not after the wait.
		deadline := time.After(time.Second)
		for range calls - inFlight {
			select {
			case code := <-codes:
				if code != http.StatusServiceUnavailable {
					t.Fatalf("excess waiter = %d, want 503", code)
				}
			case <-deadline:
				t.Fatalf("waiters past the bound of %d were not refused at once", inFlight)
			}
		}
		if n := len(a.heavyWaiting); n != inFlight {
			t.Fatalf("%d waiting, want the bound of %d", n, inFlight)
		}
		// A waiter takes its place in the bound just before it drops its
		// general slot, so give the last drop a moment.
		for end := time.Now().Add(time.Second); len(a.all) != 0 && time.Now().Before(end); {
			time.Sleep(5 * time.Millisecond)
		}
		if n := len(a.all); n != 0 {
			t.Fatalf("waiters hold %d general slots, want 0", n)
		}

		// A waiter that gets its heavy slot stops counting as waiting.
		<-a.heavy
		<-hold.entered
		if n := len(a.heavyWaiting); n != inFlight-1 {
			t.Fatalf("%d waiting once one call is running, want %d", n, inFlight-1)
		}
		close(hold.release)
		for range inFlight {
			if code := <-codes; code != http.StatusOK {
				t.Fatalf("waiter = %d, want 200", code)
			}
		}
		if w, g, hv := len(a.heavyWaiting), len(a.all), len(a.heavy); w+g+hv != 0 {
			t.Fatalf("after every call: %d waiting, %d general, %d heavy slots still taken", w, g, hv)
		}
	})
	t.Run("a wait that ends without a slot releases it", func(t *testing.T) {
		a := newAdmission(limits(2, 1, 50*time.Millisecond), nil)
		h := a.wrap(newHoldingHandler())
		a.heavy <- struct{}{}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, heavyReq())
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("= %d, want 503", rec.Code)
		}
		if n := len(a.heavyWaiting); n != 0 {
			t.Fatalf("%d still waiting after the wait ended", n)
		}
	})
	t.Run("a per-subject refusal releases it", func(t *testing.T) {
		a := newAdmission(limits(2, 1, 50*time.Millisecond), nil)
		h := a.wrap(newHoldingHandler())
		release, ok := a.heavySubjects.acquire(context.Background(), "alice")
		if !ok {
			t.Fatal("setup: alice's subject slot")
		}
		defer release()
		r := heavyReq()
		r = r.WithContext(ctxWithOAuthActor(r.Context(), actor{ID: "alice", Email: "alice@example.com"}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("= %d, want 429", rec.Code)
		}
		if n := len(a.heavyWaiting); n != 0 {
			t.Fatalf("%d still waiting after the per-subject refusal", n)
		}
	})
}

// flushRecorder records which slots were still held when the response was
// last flushed.
type flushRecorder struct {
	*httptest.ResponseRecorder
	a          *admission
	heavy, all int
	flushes    int
}

func (f *flushRecorder) Flush() {
	f.flushes++
	f.heavy, f.all = len(f.a.heavy), len(f.a.all)
	f.ResponseRecorder.Flush()
}

// TestFinalFlushHoldsSlots: the final flush of a response happens while its
// heavy and general slots are still held, so a slot is never freed before
// the last bytes are written.
func TestFinalFlushHoldsSlots(t *testing.T) {
	a := newAdmission(limits(4, 1, time.Second), nil)
	h := a.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("tail")) // buffered until the final flush
	}))
	rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder(), a: a}
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://scrim-mcp.test"+mcpPath, strings.NewReader(heavyBody)))
	if rec.flushes == 0 {
		t.Fatal("the response was never flushed")
	}
	if rec.heavy != 1 || rec.all != 1 {
		t.Fatalf("at the final flush %d heavy and %d general slots were held, want 1 and 1", rec.heavy, rec.all)
	}
	if len(a.heavy)+len(a.all) != 0 {
		t.Fatal("slots still held after the request")
	}
}
