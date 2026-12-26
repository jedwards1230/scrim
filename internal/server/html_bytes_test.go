package server

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"testing"
)

// volatileBytes are the parts of an HTML canvas's responses that differ on
// every run: the frame token, the storage bridge nonce derived from it, the
// canvas's state, and when it last changed.
var volatileBytes = []*regexp.Regexp{
	regexp.MustCompile(`(/__raw/)[A-Za-z0-9_-]{43}`),
	regexp.MustCompile(`(data-storage-bridge=")[^"]*`),
	regexp.MustCompile(`(var BRIDGE = ")[^"]*`),
	regexp.MustCompile(`(data-events-state=")[^"]*`),
	regexp.MustCompile(`(class="updated" datetime=")[^"]*`),
}

// TestHTMLCanvasResponsesAreByteIdentical compares every response an HTML
// canvas's viewer loads (the shell, the framed page, the deep page) with a
// recording (size and SHA-256) made before rendered file views existed. An HTML canvas must never
// pay for them: not one byte of highlight CSS, script or markup. A deliberate
// change to the shell or the skeleton re-records with
// SCRIM_UPDATE_GOLDEN=1 go test ./internal/server -run ByteIdentical.
func TestHTMLCanvasResponsesAreByteIdentical(t *testing.T) {
	const goldenPath = "testdata/html-canvas.json"
	want, got := map[string]string{}, map[string]string{}
	update := os.Getenv("SCRIM_UPDATE_GOLDEN") != ""
	if !update {
		data, err := os.ReadFile(goldenPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &want); err != nil {
			t.Fatal(err)
		}
	}

	daemon, _ := newTestServer(t)
	hub, _ := newHubTestServer(t, []string{"127.0.0.0/8", "192.0.2.0/24"}, "")
	for name, s := range map[string]*Server{"daemon": daemon, "hub": hub} {
		writeCanvas(t, s, "document", "<!doctype html><html><head><title>d</title></head><body><pre><code>x := 1</code></pre></body></html>\n")
		writeCanvas(t, s, "fragment", "<h1>Hi</h1><table><tr><td>1</td></tr></table><pre><code>x := 1</code></pre>\n")
		writeCanvasFile(t, s, "document", "page2.html", "<p>second <a href=\"notes.md\">notes</a></p>\n")
		writeCanvasFile(t, s, "document", "notes.md", "# notes\n")
		for _, id := range []string{"document", "fragment"} {
			frame := frameURL(t, s, id)
			urls := map[string]string{
				"shell":      "/c/" + id + "/",
				"frame":      frame,
				"deep":       "/c/" + id + "/index.html",
				"deep-query": "/c/" + id + "/index.html?view=grid",
				"deep-view":  "/c/" + id + "/index.html?view",
			}
			if id == "document" {
				urls["frame-page2"] = frame + "page2.html"
			}
			for kind, u := range urls {
				t.Run(name+"/"+id+"/"+kind, func(t *testing.T) {
					rec := getWithHeaders(t, s, u, nil, map[string]string{"Accept-Encoding": "gzip"})
					if rec.Code != http.StatusOK {
						t.Fatalf("GET %s = %d", u, rec.Code)
					}
					if enc := rec.Header().Get("Content-Encoding"); enc != "" {
						t.Errorf("Content-Encoding = %q, want none, as before", enc)
					}
					body := rec.Body.Bytes()
					for _, re := range volatileBytes {
						body = re.ReplaceAll(body, []byte("${1}X"))
					}
					key := name + "/" + id + "/" + kind
					got[key] = fmt.Sprintf("%d bytes, sha256 %x", len(body), sha256.Sum256(body))
					if !update && got[key] != want[key] {
						t.Errorf("GET %s: %s\nwant %s", u, got[key], want[key])
					}
				})
			}
		}
	}
	if len(got) != len(want) && !update {
		t.Errorf("%d responses checked, %d recorded", len(got), len(want))
	}
	if update {
		data, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenPath, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
