package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/config"
)

// listenEnv is the production /mcp handler with OAuth on, and tokens for it.
type listenEnv struct {
	srv *httptest.Server
	as  *fakeAS
}

func newListenEnv(t *testing.T, l admissionLimits) *listenEnv {
	t.Helper()
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	srv := httptest.NewServer(newHTTPHandlerWith(cfg, "test", nil, v, nil, l, nil))
	t.Cleanup(srv.Close)
	return &listenEnv{srv: srv, as: as}
}

func (e *listenEnv) token(t *testing.T, sub string) string {
	t.Helper()
	return e.as.mint(t, mintOpts{aud: testAudience, scope: scopeWrite, sub: sub,
		extra: map[string]any{"email": sub + "@example.com"}})
}

// modernRequest builds a 2026-07-28 request: method in the body, header in
// Mcp-Method. An honest client sends the same in both.
func (e *listenEnv) modernRequest(t *testing.T, ctx context.Context, tok, method, header string, params map[string]any) *http.Request {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{
		mcp.MetaKeyProtocolVersion:    modernProtocol,
		mcp.MetaKeyClientCapabilities: map[string]any{},
		mcp.MetaKeyClientInfo:         map[string]any{"name": "scrim-listen-test", "version": "0.0.0"},
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.srv.URL+mcpPath, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", modernProtocol)
	req.Header.Set("Mcp-Method", header)
	if name, ok := params["name"].(string); ok {
		req.Header.Set("Mcp-Name", name)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	return req
}

func (e *listenEnv) do(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s: %v", req.Header.Get("Mcp-Method"), err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// call sends one ordinary request and returns its status.
func (e *listenEnv) call(t *testing.T, tok, method string, params map[string]any) int {
	t.Helper()
	resp := e.do(t, e.modernRequest(t, t.Context(), tok, method, method, params))
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// listen opens a subscriptions/listen stream as a 2026-07-28 client does. On a
// 200 it returns once the server has acknowledged the subscription, so the
// stream is parked; the returned func disconnects.
func (e *listenEnv) listen(t *testing.T, tok string) (*http.Response, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	resp := e.do(t, e.modernRequest(t, ctx, tok, methodListen, methodListen,
		map[string]any{"notifications": map[string]any{"toolsListChanged": true}}))
	if resp.StatusCode == http.StatusOK {
		line := ""
		for sc := bufio.NewScanner(resp.Body); !strings.HasPrefix(line, "data:") && sc.Scan(); {
			line = sc.Text()
		}
		if !strings.Contains(line, "notifications/subscriptions/acknowledged") {
			t.Fatalf("listen stream opened with %q, want the acknowledgment", line)
		}
	}
	return resp, cancel
}

// listenTestLimits are the production limits with a short slot wait.
func listenTestLimits() admissionLimits {
	l := defaultAdmissionLimits
	l.wait = 300 * time.Millisecond
	return l
}

// TestListenLeavesOrdinarySlots: listen streams one person holds open leave
// that person's ordinary requests alone. Before listens had slots of their
// own, four of them made every other request from the same account a 429.
func TestListenLeavesOrdinarySlots(t *testing.T) {
	e := newListenEnv(t, listenTestLimits())
	alice := e.token(t, "alice")
	for open := 1; open <= maxPerSubject+2; open++ {
		if resp, _ := e.listen(t, alice); resp.StatusCode != http.StatusOK {
			t.Fatalf("alice's listen %d = %d, want 200", open, resp.StatusCode)
		}
		if open < maxPerSubject {
			continue
		}
		for _, method := range []string{"server/discover", "tools/list"} {
			if code := e.call(t, alice, method, nil); code != http.StatusOK {
				t.Fatalf("alice's %s with %d listens open = %d, want 200", method, open, code)
			}
		}
		if code := e.call(t, alice, "tools/call", pathCallParams()); code != http.StatusOK {
			t.Fatalf("alice's tools/call with %d listens open = %d, want 200", open, code)
		}
	}
}

func pathCallParams() map[string]any {
	return map[string]any{"name": "path", "arguments": map[string]any{"id": pathTestCanvasID}}
}

// TestListenLeavesGeneralSlots: as many listens as there are general slots,
// across accounts, still leave every general slot free.
func TestListenLeavesGeneralSlots(t *testing.T) {
	e := newListenEnv(t, listenTestLimits())
	for i := range maxInFlight {
		tok := e.token(t, "user"+string(rune('a'+i/maxPerSubject)))
		if resp, _ := e.listen(t, tok); resp.StatusCode != http.StatusOK {
			t.Fatalf("listen %d = %d, want 200", i+1, resp.StatusCode)
		}
	}
	if code := e.call(t, e.token(t, "someone-else"), "server/discover", nil); code != http.StatusOK {
		t.Fatalf("server/discover with %d listens open = %d, want 200", maxInFlight, code)
	}
}

// TestGETStreamIsNotServed: the standalone GET stream of older protocol
// revisions is refused at once, so it can never hold a slot.
func TestGETStreamIsNotServed(t *testing.T) {
	e := newListenEnv(t, listenTestLimits())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.srv.URL+mcpPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", legacyProtocol)
	req.Header.Set("Authorization", "Bearer "+e.token(t, "alice"))
	if resp := e.do(t, req); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp = %d, want 405", resp.StatusCode)
	}
}

// TestListenPerSubjectLimit: one person's listens stop at
// maxListensPerSubject, a disconnect frees the slot, another person is
// unaffected, and at the limit the person's client still connects and calls
// tools.
func TestListenPerSubjectLimit(t *testing.T) {
	e := newListenEnv(t, listenTestLimits())
	alice, bob := e.token(t, "alice"), e.token(t, "bob")
	var disconnect func()
	for i := range maxListensPerSubject {
		resp, cancel := e.listen(t, alice)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("alice's listen %d = %d, want 200", i+1, resp.StatusCode)
		}
		disconnect = cancel
	}
	resp, _ := e.listen(t, alice)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "2" {
		t.Fatalf("alice's listen past her limit = %d (Retry-After %q), want 429 with Retry-After 2", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if resp, _ := e.listen(t, bob); resp.StatusCode != http.StatusOK {
		t.Fatalf("bob's listen = %d, want 200 with only alice at her limit", resp.StatusCode)
	}

	// A real client that wants a listen it cannot have.
	client := mcp.NewClient(&mcp.Implementation{Name: "at-the-limit", Version: "0"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {},
	})
	seen := &listenStatuses{tok: alice, got: make(chan int, 8)}
	sess, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: e.srv.URL + mcpPath, HTTPClient: &http.Client{Transport: seen},
	}, nil)
	if err != nil {
		t.Fatalf("connect at the listen limit: %v", err)
	}
	defer func() { _ = sess.Close() }()
	select {
	case code := <-seen.got:
		if code != http.StatusTooManyRequests {
			t.Fatalf("the client's own listen = %d, want 429", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client never tried to listen, so this proves nothing")
	}
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "path", Arguments: map[string]any{"id": pathTestCanvasID}})
	if err != nil || res.IsError {
		t.Fatalf("tool call after the client's listen was refused: %v, %+v", err, res)
	}

	disconnect()
	e.listenEventually(t, alice)
}

// listenStatuses is a client transport that adds a bearer token and reports
// the status each subscriptions/listen got.
type listenStatuses struct {
	tok string
	got chan int
}

func (l *listenStatuses) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+l.tok)
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && r.Header.Get("Mcp-Method") == methodListen {
		select {
		case l.got <- resp.StatusCode:
		default: // the test reads only the first
		}
	}
	return resp, err
}

// listenEventually opens a listen, retrying while the server notices a
// disconnect that has just happened.
func (e *listenEnv) listenEventually(t *testing.T, tok string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, _ := e.listen(t, tok)
		if resp.StatusCode == http.StatusOK {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("listen = %d, want a freed slot to be usable again", resp.StatusCode)
		}
	}
}

// TestListenTotalLimit: listens across accounts stop at the total, which
// refuses further listens only, and a disconnect frees a slot.
func TestListenTotalLimit(t *testing.T) {
	l := listenTestLimits()
	l.listens = 2
	e := newListenEnv(t, l)
	_, disconnect := e.listen(t, e.token(t, "alice"))
	if resp, _ := e.listen(t, e.token(t, "bob")); resp.StatusCode != http.StatusOK {
		t.Fatalf("second listen = %d, want 200", resp.StatusCode)
	}
	carol := e.token(t, "carol")
	resp, _ := e.listen(t, carol)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "2" {
		t.Fatalf("listen past the total = %d (Retry-After %q), want 503 with Retry-After 2", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if code := e.call(t, carol, "tools/call", pathCallParams()); code != http.StatusOK {
		t.Fatalf("carol's tools/call with every listen taken = %d, want 200", code)
	}
	disconnect()
	e.listenEventually(t, carol)
}

// TestListenEndsAtCeiling: a stream nobody closes ends by itself, cleanly, and
// gives its slot back.
func TestListenEndsAtCeiling(t *testing.T) {
	l := listenTestLimits()
	l.listens = 1
	l.writeCeiling = 500 * time.Millisecond
	e := newListenEnv(t, l)
	alice := e.token(t, "alice")
	start := time.Now()
	resp, _ := e.listen(t, alice)
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("stream was cut off: %v, want it ended", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("stream lasted %v, want about %v", d, l.writeCeiling)
	}
	e.listenEventually(t, alice)
}

// TestMislabelledRequestIsStillLimited: calling an ordinary request a listen
// in Mcp-Method gets it refused, not served, whatever protocol version it
// claims; an unlabelled listen counts as an ordinary request.
func TestMislabelledRequestIsStillLimited(t *testing.T) {
	e := newListenEnv(t, listenTestLimits())
	alice := e.token(t, "alice")

	for _, version := range []string{modernProtocol, legacyProtocol, ""} {
		req := e.modernRequest(t, t.Context(), alice, "tools/call", methodListen, pathCallParams())
		req.Header.Set("Mcp-Protocol-Version", version)
		if version == "" {
			req.Header.Del("Mcp-Protocol-Version")
		}
		if resp := e.do(t, req); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("tools/call labelled as a listen (version %q) = %d, want 400", version, resp.StatusCode)
		}
	}

	// Four listens that do not say so take her four ordinary slots.
	for range maxPerSubject {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		// 2026-07-28 requires the header, so only an older version gets this far.
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.srv.URL+mcpPath, strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true}}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", legacyProtocol)
		req.Header.Set("Authorization", "Bearer "+alice)
		if resp := e.do(t, req); resp.StatusCode != http.StatusOK {
			t.Fatalf("unlabelled listen = %d, want 200", resp.StatusCode)
		}
	}
	if code := e.call(t, alice, "tools/list", nil); code != http.StatusTooManyRequests {
		t.Errorf("tools/list with four unlabelled listens open = %d, want 429", code)
	}
	req := e.modernRequest(t, t.Context(), alice, "tools/list", methodListen, nil)
	if resp := e.do(t, req); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("tools/list labelled as a listen at the ordinary limit = %d, want 400", resp.StatusCode)
	}
}

// TestListenLane checks what the listen lane admits, without a server under
// it: anything but one small subscriptions/listen message never reaches the
// handler.
func TestListenLane(t *testing.T) {
	const listen = `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{}}`
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_file"}}`
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"a listen", listen, http.StatusOK},
		{"another method", call, http.StatusBadRequest},
		{"a batch", "[" + listen + "," + call + "]", http.StatusBadRequest},
		{"a batch of one listen", "[" + listen + "]", http.StatusBadRequest},
		{"two methods", `{"method":"subscriptions/listen","method":"tools/call"}`, http.StatusBadRequest},
		{"a case variant", `{"method":"subscriptions/listen","Method":"tools/call"}`, http.StatusBadRequest},
		{"data after it", listen + call, http.StatusBadRequest},
		{"no body", "", http.StatusBadRequest},
		{"not JSON", "subscriptions/listen", http.StatusBadRequest},
		{"over the listen cap", listen + strings.Repeat(" ", maxListenBodyBytes), http.StatusRequestEntityTooLarge},
	} {
		for _, declared := range []int64{int64(len(tc.body)), -1} {
			served := false
			a := newAdmission(limits(1, 1, time.Second), nil)
			h := a.wrapListen(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served = true }))
			rec := post(h, declared, strings.NewReader(tc.body))
			if rec.Code != tc.want || served != (tc.want == http.StatusOK) {
				t.Errorf("%s (length %d): code %d, served %v; want %d", tc.name, declared, rec.Code, served, tc.want)
			}
			if len(a.listens) != 0 || len(a.all) != 0 {
				t.Errorf("%s (length %d): kept a slot", tc.name, declared)
			}
		}
	}
}

// TestListenSlowBody: a listen whose body stops arriving frees its slot at the
// read deadline.
func TestListenSlowBody(t *testing.T) {
	a := newAdmission(limits(1, 1, 20*time.Millisecond), nil)
	srv := httptest.NewServer(a.wrapListen(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	t.Cleanup(srv.Close)
	br, _ := rawRequest(t, srv, "POST /mcp HTTP/1.1\r\nHost: x\r\nContent-Length: 100", "{")
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("code = %d, want 408", resp.StatusCode)
	}
}

func TestLabelledListen(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		header []string
		want   bool
	}{
		{"listen", http.MethodPost, []string{methodListen}, true},
		{"none", http.MethodPost, nil, false},
		{"another method", http.MethodPost, []string{"tools/call"}, false},
		{"repeated", http.MethodPost, []string{methodListen, "tools/call"}, false},
		{"GET", http.MethodGet, []string{methodListen}, false},
	} {
		r := httptest.NewRequest(tc.method, mcpPath, nil)
		r.Header["Mcp-Method"] = tc.header
		if got := labelledListen(r); got != tc.want {
			t.Errorf("%s: labelledListen = %v, want %v", tc.name, got, tc.want)
		}
	}
}
