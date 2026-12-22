package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/fileedit"
)

// hubDo issues an authenticated (or, when token=="", unauthenticated) request
// against a hub test server and returns the response. body may be nil.
func hubDo(t *testing.T, method, url, token string, body []byte) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

const hubToken = "test-push-token"

// TestHubMachineAPIBearerGated is the CRITICAL fail-closed test: with
// AllowCIDRs nil (deny-all browser reads -- loopback would otherwise be
// allowed by a permissive allowlist and mask the gate), every machine
// endpoint IN THE TABLE BELOW, reads included, must reject a request with no
// bearer token and accept one that carries the push token. This proves the
// machine API is bearer-gated end to end, not just for writes. The table is a
// sample of the surface, not the whole of it -- list-files, copy, the grants
// routes, transfer, /api/tokens*, principals, push, and canvas delete are not in
// it.
func TestHubMachineAPIBearerGated(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")

	// Seed one canvas + file + snapshot so the read endpoints have something
	// to return once authorized (all via the bearer path).
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed create canvas status = %d, want 201", resp.StatusCode)
	}
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", hubToken, []byte("<h1>hi</h1>"))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("seed write file status = %d, want 204", resp.StatusCode)
	}
	resp = hubDo(t, http.MethodPost, ts.URL+"/api/canvases/c1/snapshots", hubToken, []byte(`{"label":"seed"}`))
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed snapshot status = %d, want 201, body: %s", resp.StatusCode, body)
	}
	snapName := extractJSONField(t, body, "name")

	endpoints := []struct {
		name   string
		method string
		path   string
		body   []byte
		wantOK int
	}{
		{"status", http.MethodGet, "/api/status", nil, http.StatusOK},
		{"list canvases", http.MethodGet, "/api/canvases", nil, http.StatusOK},
		{"read file", http.MethodGet, "/api/canvases/c1/files/index.html", nil, http.StatusOK},
		{"write file", http.MethodPut, "/api/canvases/c1/files/notes.txt", []byte("x"), http.StatusNoContent},
		{"edit file", http.MethodPatch, "/api/canvases/c1/files/notes.txt", []byte(`{"old_string":"x","new_string":"y"}`), http.StatusOK},
		{"list snapshots", http.MethodGet, "/api/canvases/c1/snapshots", nil, http.StatusOK},
		{"create snapshot", http.MethodPost, "/api/canvases/c1/snapshots", []byte(`{}`), http.StatusCreated},
		{"revert snapshot", http.MethodPost, "/api/canvases/c1/snapshots/" + snapName + "/revert", nil, http.StatusOK},
	}

	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			// No bearer: fail closed. AllowCIDRs is nil, so a GET falls to the
			// browser read gate's CIDR check and is 403'd; a write with no
			// bearer is 401'd. Either way it's NOT served.
			noAuth := hubDo(t, ep.method, ts.URL+ep.path, "", ep.body)
			_ = noAuth.Body.Close()
			if noAuth.StatusCode != http.StatusUnauthorized && noAuth.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s without bearer status = %d, want 401 or 403 (fail closed)", ep.method, ep.path, noAuth.StatusCode)
			}

			// With bearer: served.
			ok := hubDo(t, ep.method, ts.URL+ep.path, hubToken, ep.body)
			okBody, _ := io.ReadAll(ok.Body)
			_ = ok.Body.Close()
			if ok.StatusCode != ep.wantOK {
				t.Errorf("%s %s with bearer status = %d, want %d, body: %s", ep.method, ep.path, ok.StatusCode, ep.wantOK, okBody)
			}
		})
	}
}

// TestHubWriteReadRoundTrip proves an atomic write is durable and reads back
// byte-for-byte, and that a write creates nested parent directories under the
// canvas root.
func TestHubWriteReadRoundTrip(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")

	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create canvas status = %d, want 201", resp.StatusCode)
	}

	const content = "console.log('nested')"
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/assets/js/app.js", hubToken, []byte(content))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("nested write status = %d, want 204", resp.StatusCode)
	}

	got := hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files/assets/js/app.js", hubToken, nil)
	gotBody, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if got.StatusCode != http.StatusOK {
		t.Fatalf("read back status = %d, want 200", got.StatusCode)
	}
	if string(gotBody) != content {
		t.Errorf("round-trip content = %q, want %q", gotBody, content)
	}
	if cc := got.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

// TestHubWriteRequiresExistingCanvas asserts a write to a canvas that was
// never added is a 404, not an implicit create.
func TestHubWriteRequiresExistingCanvas(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPut, ts.URL+"/api/canvases/ghost/files/index.html", hubToken, []byte("x"))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("write to missing canvas status = %d, want 404", resp.StatusCode)
	}
}

// TestHubReadMissingFile asserts a read of a non-existent file within an
// existing canvas is a 404.
func TestHubReadMissingFile(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()

	resp = hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files/nope.html", hubToken, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("read missing file status = %d, want 404", resp.StatusCode)
	}
}

// TestHubWriteSizeCap asserts a body over maxFileBytes is rejected with 413.
func TestHubWriteSizeCap(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()

	big := bytes.Repeat([]byte("x"), maxFileBytes+1)
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/big.txt", hubToken, big)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize write status = %d, want 413", resp.StatusCode)
	}
}

// TestHubEditFile exercises the PATCH edit endpoint end to end: a unique-hit
// edit and a replace_all edit both succeed with the right replacement count in
// the JSON response, and the edited content reads back through the files API.
func TestHubEditFile(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")

	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", hubToken, []byte("<h1>alpha</h1><p>beta beta</p>"))
	_ = resp.Body.Close()

	// Unique hit, no replace_all.
	resp = hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken,
		[]byte(`{"old_string":"alpha","new_string":"gamma"}`))
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("edit status = %d, want 200, body: %s", resp.StatusCode, body)
	}
	var out struct {
		Path         string `json:"path"`
		Replacements int    `json:"replacements"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode edit response: %v (body: %s)", err, body)
	}
	if out.Path != "index.html" || out.Replacements != 1 {
		t.Errorf("edit response = %+v, want path index.html, 1 replacement", out)
	}

	// replace_all replaces both occurrences and reports the count.
	resp = hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken,
		[]byte(`{"old_string":"beta","new_string":"delta","replace_all":true}`))
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replace_all edit status = %d, want 200, body: %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode replace_all response: %v", err)
	}
	if out.Replacements != 2 {
		t.Errorf("replace_all replacements = %d, want 2", out.Replacements)
	}

	// The edited content reads back.
	got := hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files/index.html", hubToken, nil)
	gotBody, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if want := "<h1>gamma</h1><p>delta delta</p>"; string(gotBody) != want {
		t.Errorf("edited content = %q, want %q", gotBody, want)
	}
}

// TestHubEditFileNotFound asserts the two 404 shapes: a canvas that was never
// added, and a file that doesn't exist in an existing canvas (an edit never
// creates a file).
func TestHubEditFileNotFound(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	editBody := []byte(`{"old_string":"a","new_string":"b"}`)

	resp := hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/ghost/files/index.html", hubToken, editBody)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("edit in missing canvas status = %d, want 404", resp.StatusCode)
	}

	resp = hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	resp = hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/nope.html", hubToken, editBody)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("edit of missing file status = %d, want 404", resp.StatusCode)
	}
}

// TestHubEditFileConflicts asserts the 409 outcomes carry fileedit's helpful,
// path-free messages: old_string absent, and old_string ambiguous without
// replace_all (naming the occurrence count).
func TestHubEditFileConflicts(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", hubToken, []byte("dup dup"))
	_ = resp.Body.Close()

	for _, tc := range []struct {
		name     string
		body     string
		wantMsg  string
		wantCode int
	}{
		{"old_string absent", `{"old_string":"absent","new_string":"x"}`, "old_string not found in file", http.StatusConflict},
		{"ambiguous without replace_all", `{"old_string":"dup","new_string":"x"}`, "old_string occurs 2 times; set replace_all or use a more unique string", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken, []byte(tc.body))
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("status = %d, want %d, body: %s", resp.StatusCode, tc.wantCode, body)
			}
			var je struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(body, &je); err != nil {
				t.Fatalf("decode error body: %v (body: %s)", err, body)
			}
			if je.Error != tc.wantMsg {
				t.Errorf("error = %q, want %q", je.Error, tc.wantMsg)
			}
		})
	}
}

// TestHubEditFileOversizeBody asserts a PATCH body over maxEditBodyBytes is a
// 413, enforced by http.MaxBytesReader before any decode work.
func TestHubEditFileOversizeBody(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", hubToken, []byte("x"))
	_ = resp.Body.Close()

	big := append([]byte(`{"old_string":"`), bytes.Repeat([]byte("a"), maxEditBodyBytes)...)
	big = append(big, []byte(`","new_string":"b"}`)...)
	resp = hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken, big)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize edit body status = %d, want 413", resp.StatusCode)
	}
	// The 413 must name the edit REQUEST cap, not misreport the per-FILE
	// limit (the file here is one byte).
	if !strings.Contains(string(body), "edit request body") {
		t.Errorf("oversize edit body message = %s, want it to name the edit request body cap", body)
	}
}

// TestHubEditFileBodyBetweenCaps proves the edit body cap really budgets two
// file-sized strings: a PATCH whose old_string+new_string total ~2.5 MiB --
// over the per-file cap (2 MiB), under maxEditBodyBytes (6 MiB) -- succeeds,
// as long as the edited RESULT stays within the per-file cap.
func TestHubEditFileBodyBetweenCaps(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()

	oldStr := strings.Repeat("a", 3*maxFileBytes/4) // 1.5 MiB, the whole file
	newStr := strings.Repeat("b", maxFileBytes/2)   // 1 MiB replacement
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", hubToken, []byte(oldStr))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("seed write status = %d, want 204", resp.StatusCode)
	}

	editBody, err := json.Marshal(map[string]any{"old_string": oldStr, "new_string": newStr})
	if err != nil {
		t.Fatal(err)
	}
	if len(editBody) <= maxFileBytes || len(editBody) >= maxEditBodyBytes {
		t.Fatalf("test body size %d must sit between maxFileBytes (%d) and maxEditBodyBytes (%d)", len(editBody), maxFileBytes, maxEditBodyBytes)
	}
	resp = hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken, editBody)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("between-caps edit status = %d, want 200, body: %s", resp.StatusCode, body[:min(len(body), 200)])
	}

	resp = hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files/index.html", hubToken, nil)
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(got) != newStr {
		t.Errorf("edited file length = %d, want the %d-byte replacement", len(got), len(newStr))
	}
}

// TestHubEditFilePathTraversalOverWire mirrors the GET/PUT traversal test for
// PATCH: a "..%2f"-encoded payload reaches the handler intact and is rejected
// by safeJoin with a 400.
func TestHubEditFilePathTraversalOverWire(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()

	resp = hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/..%2f..%2fescape.txt", hubToken,
		[]byte(`{"old_string":"a","new_string":"b"}`))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("PATCH ..%%2f traversal status = %d, want 400", resp.StatusCode)
	}
}

// TestHubFilePathTraversalOverWire proves a "..%2f"-encoded traversal payload,
// which decodes to "../" and DOES reach the handler with the path segment
// intact (unlike a literal "../" that the HTTP client collapses before
// sending), is rejected by safeJoin with a 400 -- and never escapes the canvas
// root onto disk.
func TestHubFilePathTraversalOverWire(t *testing.T) {
	s, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			var body []byte
			if method == http.MethodPut {
				body = []byte("payload")
			}
			resp := hubDo(t, method, ts.URL+"/api/canvases/c1/files/..%2f..%2fescape.txt", hubToken, body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s ..%%2f traversal status = %d, want 400", method, resp.StatusCode)
			}
		})
	}

	// And the escape never landed on disk, at either level the payload aimed
	// for (canvases root and the data dir above it).
	for _, p := range []string{
		filepath.Join(s.canvasesDir, "escape.txt"),
		filepath.Join(s.canvasesDir, "..", "escape.txt"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("traversal artifact exists at %s (stat err=%v), want absent", p, err)
		}
	}
}

// TestHubFileSymlinkEscapeRejected proves the resolved-containment check: a
// symlink planted inside a canvas dir (out-of-band -- push refuses symlink
// entries and PUT writes regular files) cannot be used to read or write
// outside the canvas root through the files API.
func TestHubFileSymlinkEscapeRejected(t *testing.T) {
	s, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()

	outside := t.TempDir() // a directory entirely outside the hub data dir
	secret := filepath.Join(outside, "secret.html")
	if err := os.WriteFile(secret, []byte("outside"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	canvasDir := filepath.Join(s.canvasesDir, "c1")

	// A symlinked FILE inside the canvas pointing outside: reads must refuse.
	if err := os.Symlink(secret, filepath.Join(canvasDir, "leak.html")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	resp = hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files/leak.html", hubToken, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("GET through symlinked file status = %d, want 400", resp.StatusCode)
	}

	// A symlinked DIRECTORY inside the canvas pointing outside: writes through
	// it must refuse, and nothing may land in the outside dir.
	if err := os.Symlink(outside, filepath.Join(canvasDir, "evil")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/evil/planted.txt", hubToken, []byte("x"))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("PUT through symlinked dir status = %d, want 400", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(outside, "planted.txt")); !os.IsNotExist(err) {
		t.Errorf("write escaped through symlink to %s, want absent", filepath.Join(outside, "planted.txt"))
	}
}

// TestHubFilePathTraversalAtHandler exercises safeJoin's rejection directly at
// the handler for the traversal payloads an HTTP client would otherwise
// collapse before they reach the wire (a literal "../" and an absolute path),
// by setting the path value the way ServeMux would.
func TestHubFilePathTraversalAtHandler(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	for _, tc := range []struct {
		name string
		path string
	}{
		{"parent traversal", "../escape.txt"},
		{"nested parent traversal", "a/../../escape.txt"},
		{"absolute path", "/etc/passwd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/api/canvases/c1/files/x", bytes.NewReader([]byte("x")))
			req.SetPathValue("id", "c1")
			req.SetPathValue("path", tc.path)
			rec := httptest.NewRecorder()
			s.handleWriteCanvasFile(rec, req)
			if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
				t.Errorf("write %q status = %d, want 400 (or 404 for a missing canvas)", tc.path, rec.Code)
			}
		})
	}
}

// TestHubEmptyFilePathRejected asserts an empty path value is a 400 at the
// handler (the route can't match an empty {path...} over the wire, but the
// handler guards it explicitly).
func TestHubEmptyFilePathRejected(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	req := httptest.NewRequest(http.MethodGet, "/api/canvases/c1/files/", nil)
	req.SetPathValue("id", "c1")
	req.SetPathValue("path", "")
	rec := httptest.NewRecorder()
	s.handleReadCanvasFile(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty path status = %d, want 400", rec.Code)
	}
}

// extractJSONField pulls a top-level string field out of a small JSON object
// body without a struct, for tests that only need one value.
func extractJSONField(t *testing.T, body []byte, field string) string {
	t.Helper()
	key := `"` + field + `":"`
	i := strings.Index(string(body), key)
	if i < 0 {
		t.Fatalf("field %q not in body: %s", field, body)
	}
	rest := string(body)[i+len(key):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		t.Fatalf("unterminated field %q in body: %s", field, body)
	}
	return rest[:j]
}

// TestHubListFiles proves GET /api/canvases/{id}/files returns every regular
// file as {path,size,modified_at}, recursive and sorted, with no content, and
// 404s for an unknown canvas.
func TestHubListFiles(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")

	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create canvas status = %d", resp.StatusCode)
	}
	for _, f := range []struct{ path, body string }{
		{"index.html", "<h1>hi</h1>"},
		{"assets/js/app.js", "x=1"},
	} {
		r := hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/"+f.path, hubToken, []byte(f.body))
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNoContent {
			t.Fatalf("seed write %s status = %d", f.path, r.StatusCode)
		}
	}

	got := hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files", hubToken, nil)
	body, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if got.StatusCode != http.StatusOK {
		t.Fatalf("list files status = %d, body: %s", got.StatusCode, body)
	}
	var files []struct {
		Path       string `json:"path"`
		Size       int64  `json:"size"`
		ModifiedAt string `json:"modified_at"`
	}
	if err := json.Unmarshal(body, &files); err != nil {
		t.Fatalf("unmarshal: %v; body: %s", err, body)
	}
	if len(files) != 2 {
		t.Fatalf("got %d files, want 2: %+v", len(files), files)
	}
	if files[0].Path != "assets/js/app.js" || files[1].Path != "index.html" {
		t.Errorf("paths = %q, %q (want sorted, slash-separated)", files[0].Path, files[1].Path)
	}
	if files[1].Size != int64(len("<h1>hi</h1>")) {
		t.Errorf("index.html size = %d", files[1].Size)
	}
	// No content field is present anywhere in the response.
	if strings.Contains(string(body), "<h1>") {
		t.Errorf("listing leaked file content: %s", body)
	}

	// Unknown canvas -> 404.
	missing := hubDo(t, http.MethodGet, ts.URL+"/api/canvases/nope/files", hubToken, nil)
	_ = missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Errorf("list files for unknown canvas status = %d, want 404", missing.StatusCode)
	}
}

// TestHubListFilesEmptyCanvasIsEmptyArray proves an empty canvas serializes as
// [] (not null), so a client can iterate it unconditionally.
func TestHubListFilesEmptyCanvasIsEmptyArray(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"empty"}`))
	_ = resp.Body.Close()
	got := hubDo(t, http.MethodGet, ts.URL+"/api/canvases/empty/files", hubToken, nil)
	body, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if strings.TrimSpace(string(body)) != "[]" {
		t.Errorf("empty canvas listing = %s, want []", body)
	}
}

// TestHubBatchEdit proves PATCH with an edits array applies transactionally,
// and that a failing edit leaves the file untouched with a 409 naming the
// failing index.
func TestHubBatchEdit(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	r := hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", hubToken, []byte("alpha beta gamma"))
	_ = r.Body.Close()

	// Successful batch.
	patch := hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken,
		[]byte(`{"edits":[{"old_string":"alpha","new_string":"one"},{"old_string":"gamma","new_string":"three"}]}`))
	pbody, _ := io.ReadAll(patch.Body)
	_ = patch.Body.Close()
	if patch.StatusCode != http.StatusOK {
		t.Fatalf("batch edit status = %d, body: %s", patch.StatusCode, pbody)
	}
	got := hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files/index.html", hubToken, nil)
	gotBody, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if string(gotBody) != "one beta three" {
		t.Errorf("after batch = %q, want %q", gotBody, "one beta three")
	}

	// Failing batch: second edit not found -> 409, file untouched.
	fail := hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken,
		[]byte(`{"edits":[{"old_string":"one","new_string":"X"},{"old_string":"nope","new_string":"Y"}]}`))
	fbody, _ := io.ReadAll(fail.Body)
	_ = fail.Body.Close()
	if fail.StatusCode != http.StatusConflict {
		t.Fatalf("failing batch status = %d, want 409, body: %s", fail.StatusCode, fbody)
	}
	if !strings.Contains(string(fbody), "edit 1") {
		t.Errorf("409 body %q does not name the failing index", fbody)
	}
	after := hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files/index.html", hubToken, nil)
	afterBody, _ := io.ReadAll(after.Body)
	_ = after.Body.Close()
	if string(afterBody) != "one beta three" {
		t.Errorf("file changed after failed batch = %q, want untouched", afterBody)
	}
}

// TestHubBatchEditMutuallyExclusive proves supplying both the edits array and
// the single-edit fields is a 400.
func TestHubBatchEditMutuallyExclusive(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	r := hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", hubToken, []byte("data"))
	_ = r.Body.Close()

	both := hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken,
		[]byte(`{"old_string":"data","new_string":"x","edits":[{"old_string":"data","new_string":"y"}]}`))
	_ = both.Body.Close()
	if both.StatusCode != http.StatusBadRequest {
		t.Errorf("both single + edits status = %d, want 400", both.StatusCode)
	}
}

// TestHubGzipWriteRead proves a PUT with Content-Encoding: gzip inflates
// server-side, and a GET with Accept-Encoding: gzip returns a compressed body
// that round-trips.
func TestHubGzipWriteRead(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()

	raw := []byte(strings.Repeat("<div>content</div>", 500)) // >1KiB, compressible
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", bytes.NewReader(gzipBytes(t, raw)))
	req.Header.Set("Authorization", "Bearer "+hubToken)
	req.Header.Set("Content-Encoding", "gzip")
	put, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("gzip PUT: %v", err)
	}
	_ = put.Body.Close()
	if put.StatusCode != http.StatusNoContent {
		t.Fatalf("gzip PUT status = %d, want 204", put.StatusCode)
	}
	// The bytes on disk are the inflated original -- read back identity.
	plain := hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files/index.html", hubToken, nil)
	plainBody, _ := io.ReadAll(plain.Body)
	_ = plain.Body.Close()
	if !bytes.Equal(plainBody, raw) {
		t.Errorf("identity read-back mismatch (%d vs %d bytes)", len(plainBody), len(raw))
	}

	// GET with Accept-Encoding: gzip -> compressed response.
	greq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/canvases/c1/files/index.html", nil)
	greq.Header.Set("Authorization", "Bearer "+hubToken)
	greq.Header.Set("Accept-Encoding", "gzip")
	// Disable the transport's own gzip handling by setting the header ourselves.
	gresp, err := http.DefaultClient.Do(greq)
	if err != nil {
		t.Fatalf("gzip GET: %v", err)
	}
	defer func() { _ = gresp.Body.Close() }()
	if gresp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", gresp.Header.Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(gresp.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	dec, _ := io.ReadAll(zr)
	if !bytes.Equal(dec, raw) {
		t.Errorf("gzip GET round-trip mismatch (%d vs %d bytes)", len(dec), len(raw))
	}
}

// TestHubGzipBombRejected proves a small gzip body that inflates past the
// per-file cap is refused (413), not written.
func TestHubGzipBombRejected(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()

	bomb := gzipBytes(t, bytes.Repeat([]byte("A"), maxFileBytes+1))
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", bytes.NewReader(bomb))
	req.Header.Set("Authorization", "Bearer "+hubToken)
	req.Header.Set("Content-Encoding", "gzip")
	put, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("gzip bomb PUT: %v", err)
	}
	_ = put.Body.Close()
	if put.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("gzip bomb status = %d, want 413", put.StatusCode)
	}
}

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestHubEditFileOverCapReplaceAllIsRefused proves the PATCH route refuses an
// over-cap replace_all with 413 and leaves the file as it was. That the
// result is never built is pinned in fileedit
// (TestApplyRefusesOversizeWithoutBuildingIt), away from process-wide
// allocation counters.
func TestHubEditFileOverCapReplaceAllIsRefused(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", hubToken, bytes.Repeat([]byte("a"), maxFileBytes))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT = %d", resp.StatusCode)
	}

	body := []byte(`{"old_string":"a","new_string":"` + strings.Repeat("b", 32) + `","replace_all":true}`)
	resp = hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken, body)
	msg, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-cap replace_all = %d %s, want 413", resp.StatusCode, msg)
	}
	resp = hubDo(t, http.MethodGet, ts.URL+"/api/canvases/c1/files/index.html", hubToken, nil)
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(got, bytes.Repeat([]byte("a"), maxFileBytes)) {
		t.Error("a refused edit changed the file")
	}
}

// TestHubEditFileBatchCap proves a batch is capped at fileedit.MaxEdits: one
// over is a 400 naming the cap, and exactly the cap applies.
func TestHubEditFileBatchCap(t *testing.T) {
	_, ts := newHubTestServer(t, nil, "")
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases", hubToken, []byte(`{"id":"c1"}`))
	_ = resp.Body.Close()
	var content strings.Builder
	for i := range fileedit.MaxEdits + 1 {
		fmt.Fprintf(&content, "<w%d>", i)
	}
	resp = hubDo(t, http.MethodPut, ts.URL+"/api/canvases/c1/files/index.html", hubToken, []byte(content.String()))
	_ = resp.Body.Close()
	batch := func(n int) []byte {
		edits := make([]map[string]string, n)
		for i := range edits {
			edits[i] = map[string]string{"old_string": fmt.Sprintf("<w%d>", i), "new_string": fmt.Sprintf("<v%d>", i)}
		}
		b, err := json.Marshal(map[string]any{"edits": edits})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	for _, file := range []string{"index.html", "missing.html"} {
		// Refused before the lock and the file read: a missing file is the
		// same 400, not a 404.
		resp = hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/"+file, hubToken, batch(fileedit.MaxEdits+1))
		msg, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(msg), "more than 256") {
			t.Errorf("over-cap batch on %s = %d %s, want 400 naming the cap", file, resp.StatusCode, msg)
		}
	}
	resp = hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/c1/files/index.html", hubToken, batch(fileedit.MaxEdits))
	msg, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("batch at the cap = %d %s, want 200", resp.StatusCode, msg)
	}
}

// TestHubEditFileCancelledBatch proves a PATCH whose client has gone away
// mid-batch writes nothing: no response and the file byte-identical.
func TestHubEditFileCancelledBatch(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases", []byte(`{"id":"c1"}`))); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d", rec.Code)
	}
	if rec := do(t, s, adminReq(http.MethodPut, "/api/canvases/c1/files/index.html", []byte("<p>keep</p>"))); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT = %d", rec.Code)
	}
	target := filepath.Join(canvas.Dir(s.canvasesDir, "c1"), "index.html")
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"edits":[{"old_string":"<","new_string":"[","replace_all":true}]}`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := do(t, s, adminReq(http.MethodPatch, "/api/canvases/c1/files/index.html", body).WithContext(ctx))
	if rec.Body.Len() != 0 {
		t.Errorf("cancelled batch answered %d %s, want no response", rec.Code, rec.Body)
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a cancelled batch changed the file")
	}
}
