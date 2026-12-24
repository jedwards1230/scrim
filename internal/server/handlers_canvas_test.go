package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests exercise canvas CONTENT serving, which since the canvas shell
// (#126) lives at the framed path /c/{id}/__raw/{frame token}/ -- the canvas
// root itself renders scrim's chrome around a sandboxed iframe pointing here
// (see handlers_shell_test.go). Skeleton wrapping and markdown rendering behave
// exactly as they did when this was the root path; the one difference is the
// injected script, which on the framed path is the postMessage reload listener
// (assets/frame.js) rather than the EventSource client (#138).

func TestHandleCanvasRendersIndexMarkdown(t *testing.T) {
	s, ts := newTestServer(t)
	canvasDir := filepath.Join(s.canvasesDir, "notes")
	if err := os.MkdirAll(canvasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canvasDir, "index.md"), []byte("# Hello Markdown\n\nSome *body* text."), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.URL + frameURL(t, s, "notes"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET framed notes status = %d, want 200", resp.StatusCode)
	}
	body := readBody(t, resp)
	if !strings.Contains(body, `<h1 id="hello-markdown">Hello Markdown</h1>`) {
		t.Errorf("response missing rendered markdown heading: %s", body)
	}
	if !strings.Contains(body, "<em>body</em>") {
		t.Errorf("response missing rendered markdown emphasis: %s", body)
	}
	if !strings.Contains(body, "scrim:skeleton") {
		t.Errorf("response missing skeleton wrapper: %s", body)
	}
	if !strings.Contains(body, frameScript) {
		t.Errorf("response missing injected frame reload listener: %s", body)
	}
	if strings.Contains(body, "/c/notes/__events") {
		t.Errorf("framed response carries the EventSource script; the shell owns SSE: %s", body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html prefix", ct)
	}
}

func TestHandleCanvasDirectMarkdownRequestServedRaw(t *testing.T) {
	// A direct request for a non-index .md file is not rendered -- it's
	// served as a raw static file, same as today, per the non-goal in the
	// design (only index.md-as-directory-index renders).
	s, ts := newTestServer(t)
	canvasDir := filepath.Join(s.canvasesDir, "notes2")
	if err := os.MkdirAll(canvasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	source := "# Raw Please\n"
	if err := os.WriteFile(filepath.Join(canvasDir, "notes.md"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.URL + "/c/notes2/notes.md")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	body := readBody(t, resp)
	if body != source {
		t.Errorf("direct .md request body = %q, want raw file content %q", body, source)
	}
	if strings.Contains(body, "scrim:skeleton") {
		t.Errorf("direct .md request should not be wrapped in skeleton: %s", body)
	}
}

func TestHandleCanvasWrapsHTMLFragment(t *testing.T) {
	s, ts := newTestServer(t)
	canvasDir := filepath.Join(s.canvasesDir, "fragment")
	if err := os.MkdirAll(canvasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fragment := "<h1>Just a fragment</h1><p>no doctype or html tag here</p>"
	if err := os.WriteFile(filepath.Join(canvasDir, "index.html"), []byte(fragment), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.URL + frameURL(t, s, "fragment"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	body := readBody(t, resp)
	if !strings.Contains(body, "Just a fragment") {
		t.Errorf("response missing fragment content: %s", body)
	}
	if !strings.Contains(body, "scrim:skeleton") {
		t.Errorf("response missing skeleton wrapper: %s", body)
	}
	if !strings.Contains(body, `name="viewport"`) {
		t.Errorf("response missing viewport meta tag: %s", body)
	}
	if !strings.Contains(body, frameScript) {
		t.Errorf("response missing injected frame reload listener: %s", body)
	}
	if strings.Contains(body, "/c/fragment/__events") {
		t.Errorf("framed response carries the EventSource script; the shell owns SSE: %s", body)
	}
}

func TestHandleCanvasCompleteDocumentNotWrapped(t *testing.T) {
	s, ts := newTestServer(t)
	canvasDir := filepath.Join(s.canvasesDir, "complete")
	if err := os.MkdirAll(canvasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := "<!doctype html>\n<html><head><title>t</title></head><body><h1>Complete</h1></body></html>"
	if err := os.WriteFile(filepath.Join(canvasDir, "index.html"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.URL + frameURL(t, s, "complete"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	body := readBody(t, resp)

	// A complete document must be byte-identical to what the frame-script
	// injection alone would produce from the raw file -- no skeleton
	// wrapping, no goldmark involvement, nothing else touching it.
	want := string(injectFrameScript([]byte(doc)))
	if body != want {
		t.Errorf("complete document body = %q, want exactly injectFrameScript(original) = %q", body, want)
	}
}
