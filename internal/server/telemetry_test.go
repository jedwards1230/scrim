package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/telemetry"
)

// measured starts telemetry on s, as NewHub does, and returns a function that
// stops it and gives all it sent.
func measured(t *testing.T, s *Server) func() string {
	t.Helper()
	var sent bytes.Buffer
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(&sent, r.Body) // the exporter sends one request at a time
	}))
	t.Cleanup(collector.Close)
	s.startTelemetry(telemetry.Config{MetricsURL: collector.URL, TracesURL: collector.URL, Browser: true, Service: "scrim-hub", SampleRatio: 1})
	return func() string {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s.telemetry.Run(ctx)
		return sent.String()
	}
}

func sendMeasured(s *Server, body string, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, telemetryPath, strings.NewReader(body))
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// TestTelemetryNamesNobodyAndNothing drives a hub through reads, writes and
// refusals that all carry something private, and looks for it in every byte
// that is sent.
func TestTelemetryNamesNobodyAndNothing(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	sent := measured(t, s)
	cookie := idp.Login(t, auth, "/")
	writeCanvasFile(t, s, "private-canvas", "private-file.md", "# private-text\n")
	accounts, err := s.accounts.List()
	if err != nil {
		t.Fatal(err)
	}
	me := accounts[0]

	do := func(method, url, body string, headers map[string]string) int {
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.AddCookie(cookie)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("User-Agent", "private-agent")
		req.RemoteAddr = "203.0.113.77:1234"
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		return rec.Code
	}
	admin := map[string]string{"Authorization": "Bearer test-push-token"}
	if code := do("POST", "/api/canvases/private-canvas/grants", `{"kind":"user","target":"`+me.Email+`","role":"editor"}`, admin); code/100 != 2 {
		t.Fatalf("granting = %d", code)
	}
	if code := do("GET", "/c/private-canvas/?k=private-key", "", nil); code != 200 {
		t.Fatalf("the page = %d", code)
	}
	do("GET", "/c/private-canvas/private-file.md?q=private-query", "", nil)
	do("GET", "/private-nowhere", "", nil)
	do("PRIVATE-METHOD", "/", "", nil)
	do("GET", "/c/private-other/", "", nil)
	do("PUT", "/api/canvases/private-canvas/files/private-file.md", "# private-new\n", map[string]string{"If-Match": `"private-tag"`})
	do("PATCH", "/api/canvases/private-canvas/files/private-file.md", "{private-json", admin)
	rec := sendMeasured(s, `{"device":"private-device","active":{"read":1}}`, cookie, nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("an unknown device = %d, want 400", rec.Code)
	}
	rec = sendMeasured(s, `{"device":"phone","private":1,"active":{"private-activity":5,"read":3},"timed":[
		{"name":"private-name","ms":1},{"name":"editor.save","ms":20,"outcome":"private-outcome","bytes":123456},
		{"name":"editor.save","ms":30,"trace":"private-trace"}]}`, cookie, nil)
	if rec.Code != http.StatusNoContent {
		t.Errorf("a batch with unknown parts = %d, want 204", rec.Code)
	}

	got := sent()
	for _, private := range []string{"private", "PRIVATE", me.Email, me.Subject, "203.0.113", "test-push-token", cookie.Value, "123456"} {
		if strings.Contains(got, private) {
			at := strings.Index(got, private)
			t.Errorf("sent %q: …%s…", private, got[max(0, at-150):min(len(got), at+80)])
		}
	}
	for _, want := range []string{
		`"http.route","value":{"stringValue":"/c/{id}/"}`,
		`"http.route","value":{"stringValue":"/api/canvases/{id}/files/{path...}"}`,
		`"name":"GET /c/{id}/"`,
		`"stringValue":"_OTHER"`,
		`"intValue":"404"`,
		`"name":"scrim.browser.active.time"`,
		`"scrim.file.size","value":{"stringValue":"200KB"}`,
		`"name":"scrim.viewers"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("sent nothing with %s", want)
		}
	}
}

// A save's span is part of the one the page began, and says how long the
// snapshot in it took.
func TestTelemetryFollowsASave(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
	sent := measured(t, s)
	writeCanvasFile(t, s, "doc", "a.md", "# a\n")
	read := getWithHeaders(t, s, "/api/canvases/doc/files/a.md", nil, map[string]string{"Authorization": "Bearer test-push-token"})
	req := httptest.NewRequest(http.MethodPut, "/api/canvases/doc/files/a.md", strings.NewReader("# b\n"))
	req.Header.Set("Authorization", "Bearer test-push-token")
	req.Header.Set("If-Match", read.Header().Get("ETag"))
	req.Header.Set("traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code/100 != 2 {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	if rec := sendMeasured(s, `{"device":"desktop","timed":[{"name":"editor.save","ms":50,"ago":10,"outcome":"ok","bytes":4,"trace":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}]}`, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("sending = %d", rec.Code)
	}

	type sp struct{ TraceID, SpanID, ParentSpanID, Name string }
	spans := make(map[string]sp)
	dec := json.NewDecoder(strings.NewReader(sent()))
	for {
		var body struct {
			ResourceSpans []struct {
				Resource struct {
					Attributes []struct{ Value struct{ StringValue string } }
				}
				ScopeSpans []struct{ Spans []sp }
			}
		}
		if err := dec.Decode(&body); err != nil {
			break
		}
		for _, r := range body.ResourceSpans {
			for _, one := range r.ScopeSpans[0].Spans {
				spans[r.Resource.Attributes[0].Value.StringValue+": "+one.Name] = one
			}
		}
	}
	page, hub, part := spans["scrim-hub-browser: save"], spans["scrim-hub: PUT /api/canvases/{id}/files/{path...}"], spans["scrim-hub: save the previous canvas"]
	if page.SpanID != "b7ad6b7169203331" || hub.ParentSpanID != page.SpanID || part.ParentSpanID != hub.SpanID || part.TraceID != page.TraceID || part.SpanID == "" {
		t.Errorf("not one trace:\npage %+v\nhub  %+v\npart %+v", page, hub, part)
	}
}

func TestTelemetryTakesOnlyWhatAPageOfTheHubSends(t *testing.T) {
	const batch = `{"device":"desktop","active":{"read":5}}`
	s, auth, idp := newOIDCHub(t)
	sent := measured(t, s)
	cookie := idp.Login(t, auth, "/")
	for name, tc := range map[string]struct {
		cookie  *http.Cookie
		headers map[string]string
		want    int
	}{
		"nobody signed in":      {nil, nil, http.StatusUnauthorized},
		"another site":          {cookie, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		"a sibling site":        {cookie, map[string]string{"Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
		"the admin token alone": {nil, map[string]string{"Authorization": "Bearer test-push-token"}, http.StatusForbidden},
	} {
		if rec := sendMeasured(s, batch, tc.cookie, tc.headers); rec.Code != tc.want {
			t.Errorf("%s: %d, want %d", name, rec.Code, tc.want)
		}
	}
	if got := sent(); strings.Contains(got, "scrim.browser") {
		t.Errorf("took in a refused batch: %s", got)
	}
	limited := 0
	for range 40 {
		if sendMeasured(s, batch, cookie, nil).Code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Error("40 batches at once are all taken")
	}

	// An Open hub has no sessions: its network is the gate, as for its pages.
	open, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
	measured(t, open)
	if rec := sendMeasured(open, batch, nil, nil); rec.Code != http.StatusNoContent {
		t.Errorf("an open hub: %d, want 204", rec.Code)
	}
	far, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	measured(t, far)
	if rec := sendMeasured(far, batch, nil, nil); rec.Code != http.StatusForbidden {
		t.Errorf("an open hub, from outside its network: %d, want 403", rec.Code)
	}
}

func TestTelemetryDropsImpossibleValues(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
	sent := measured(t, s)
	rec := sendMeasured(s, `{"device":"desktop","active":{"read":-5,"edit":1e9},"errors":-1,"timed":[
		{"name":"editor.save","ms":-1},{"name":"editor.save","ms":1e300},
		{"name":"page.open","ms":5,"ago":1e300,"trace":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}]}`, nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	got := sent()
	for _, name := range []string{"active.time", "browser.errors", "editor.save", "open canvas"} {
		if strings.Contains(got, name) {
			t.Errorf("took in an impossible %s", name)
		}
	}
	if rec := sendMeasured(s, `{"device":"desktop","active":{"`+strings.Repeat("x", maxTelemetryBytes)+`":1}}`, nil, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("a batch over the limit = %d, want 400", rec.Code)
	}
}

// Without telemetry a hub has neither the route nor the script, and a page of
// one that has it gets the script only for somebody who may send something.
func TestTelemetryIsOffByDefault(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	cookie := idp.Login(t, auth, "/")
	writeCanvas(t, s, "page", "<h1>Hi</h1>")
	linkID, link, err := canvas.NewLink()
	if err != nil {
		t.Fatal(err)
	}
	if err := canvas.AddGrant(s.metaDir, "page", canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(link)}); err != nil {
		t.Fatal(err)
	}
	const script = "scrimMeasure = "
	page := func(url string, cookie *http.Cookie) string {
		rec := getWithHeaders(t, s, url, cookie, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", url, rec.Code)
		}
		return rec.Body.String()
	}
	withLink := "/c/page/?k=" + link
	if strings.Contains(page(withLink, cookie), script) {
		t.Error("the page measures on a hub that wasn't asked to")
	}
	if rec := sendMeasured(s, `{"device":"desktop"}`, cookie, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("sending to it = %d, want 401 as for any unknown write", rec.Code)
	}
	measured(t, s)
	if body := page(withLink, cookie); !strings.Contains(body, script) || !strings.Contains(body, `var page = "00-`) {
		t.Error("the page doesn't measure on a hub that was asked to")
	}
	if strings.Contains(page(withLink, nil), script) {
		t.Error("the page measures for somebody with only a share link")
	}
}

// Pages in a canvas's frame tell the shell they are used only where it measures
// that, whichever way they are made.
func TestFramesTellOfTheirUseOnlyWhenMeasured(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
	writeCanvas(t, s, "page", "<h1>Hi</h1>")
	writeCanvasFile(t, s, "page", "notes.md", "# Notes\n")
	writeCanvasFile(t, s, "document", "plan.md", "# Plan\n")
	html, document := frameURL(t, s, "page"), frameURL(t, s, "document")
	check := func(want int) {
		t.Helper()
		for _, url := range []string{html, html + "notes.md?view", document} {
			rec := getWithHeaders(t, s, url, nil, nil)
			if got := strings.Count(rec.Body.String(), frameActiveScriptLean); rec.Code != http.StatusOK || got != want {
				t.Errorf("GET %s = %d with the script %d times, want 200 and %d", url, rec.Code, got, want)
			}
		}
	}
	check(0)
	measured(t, s)
	check(1)
}

// The live-reload stream needs the connection itself, and lasts as long as its
// page is open.
func TestTelemetryLeavesTheStreamAlone(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8", "::1/128"}, "")
	sent := measured(t, s)
	writeCanvas(t, s, "page", "<h1>Hi</h1>")
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/c/page/__events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck // test
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != 200 || !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("stream = %d %s", resp.StatusCode, ct)
	}
	if got := sent(); strings.Contains(got, "__events") || !strings.Contains(got, `"scrim.viewers"`) {
		t.Errorf("sent %s", got)
	}
}
