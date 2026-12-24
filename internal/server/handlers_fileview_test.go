package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/fileview"
)

const (
	goSource  = "package main\n\nfunc main() { println(\"<b>&\") }\n"
	logSource = "start\n\x1b[31mfailed\x1b[0m <script>alert(1)</script>\n"
	mdSource  = "# Title\n\n- [x] done\n- [ ] open\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n~~old~~ https://example.com\n\n" +
		"[other](other.md) [part](sub/deep.md#x) [code](main.go) [site](https://example.com/a.md) [top](#title) [abs](/c/x/a.md) [q](a.md?x=1)\n\n```go\nfunc f() {}\n```\n"
)

// fileViewServers returns the local daemon and a hub, each holding canvas
// "files" with several files and no index.
func fileViewServers(t *testing.T) map[string]*Server {
	t.Helper()
	daemon, _ := newTestServer(t)
	hub, _ := newHubTestServer(t, []string{"127.0.0.0/8", "192.0.2.0/24"}, "")
	servers := map[string]*Server{"daemon": daemon, "hub": hub}
	for _, s := range servers {
		writeCanvasFile(t, s, "files", "main.go", goSource)
		writeCanvasFile(t, s, "files", "build.log", logSource)
		writeCanvasFile(t, s, "files", "notes.md", mdSource)
		writeCanvasFile(t, s, "files", "plain.txt", "just text\n")
		writeCanvasFile(t, s, "files", "blob.bin", "\x00\x01\x02")
		writeCanvasFile(t, s, "files", "pic.png", "\x89PNG\r\n\x1a\n")
	}
	return servers
}

// TestFileViews checks what ?view answers for each kind of file, on every route
// a page is served on.
func TestFileViews(t *testing.T) {
	for name, s := range fileViewServers(t) {
		frame := frameURL(t, s, "files")
		for _, prefix := range []string{"/c/files/", frame} {
			tests := []struct {
				file      string
				want, not []string
			}{
				{"main.go", []string{"<span class=k>func</span>", "<a id=L3></a>", "&lt;b&gt;&amp;", `<a href="./main.go">Raw</a>`, "id=w>"}, []string{"<b>&", ".f1{"}},
				{"build.log", []string{`<span class="f1">failed</span>`, "&lt;script&gt;alert", ".f1{", "id=w checked>"}, []string{"<script>alert", "\x1b", ".k{"}},
				{"notes.md", []string{`<h1 id="title">`, "<table>", `type="checkbox"`, "<del>old</del>", `<a href="https://example.com">`, "<span class=k>func</span>", "scrim-copy"}, []string{"Raw</a>"}},
				{"plain.txt", []string{"<a id=L1></a>just text"}, []string{".k{", "<span class"}},
				{"blob.bin", []string{`download="blob.bin"`}, []string{"<pre", "\x00"}},
				{"pic.png", []string{`<img src="./pic.png"`}, []string{"<pre"}},
			}
			for _, tc := range tests {
				t.Run(name+" "+strings.SplitN(prefix, "/", 5)[3]+" "+tc.file, func(t *testing.T) {
					for _, q := range []string{"?view", "?view="} {
						rec := getWithHeaders(t, s, prefix+tc.file+q, nil, nil)
						body := rec.Body.String()
						if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
							t.Fatalf("GET %s%s = %d %s", tc.file, q, rec.Code, rec.Header().Get("Content-Type"))
						}
						for _, want := range tc.want {
							if !strings.Contains(body, want) {
								t.Errorf("page lacks %q:\n%s", want, body)
							}
						}
						for _, not := range tc.not {
							if strings.Contains(body, not) {
								t.Errorf("page has %q", not)
							}
						}
						if !strings.Contains(body, "location.reload()") {
							t.Error("page has no live reload")
						}
						if strings.Contains(body, "scrim.storage") {
							t.Error("a file view carries the storage client")
						}
						if name == "hub" {
							if got := rec.Header().Get("Content-Security-Policy"); got != "sandbox "+frameSandboxPolicy {
								t.Errorf("CSP = %q, want the sandbox", got)
							}
							if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
								t.Errorf("X-Content-Type-Options = %q", got)
							}
						}
					}
				})
			}
		}
	}
}

// TestRawFilesAreUnchanged: without ?view, and with a ?view that means
// something else, a file is its own bytes, uncompressed, and ranges work.
func TestRawFilesAreUnchanged(t *testing.T) {
	for name, s := range fileViewServers(t) {
		for file, want := range map[string]string{"main.go": goSource, "build.log": logSource, "notes.md": mdSource, "blob.bin": "\x00\x01\x02"} {
			for _, q := range []string{"", "?view=raw", "?view=1", "?view&view", "?x=view"} {
				rec := getWithHeaders(t, s, "/c/files/"+file+q, nil, map[string]string{"Accept-Encoding": "gzip"})
				if rec.Code != http.StatusOK || rec.Body.String() != want || rec.Header().Get("Content-Encoding") != "" {
					t.Errorf("%s: GET %s%s = %d, %q", name, file, q, rec.Code, rec.Body.String())
				}
			}
		}
		rec := getWithHeaders(t, s, "/c/files/main.go", nil, map[string]string{"Range": "bytes=0-6", "Accept-Encoding": "gzip"})
		if rec.Code != http.StatusPartialContent || rec.Body.String() != "package" {
			t.Errorf("%s: range request = %d %q", name, rec.Code, rec.Body.String())
		}
	}
}

func TestMarkdownLinksLeadToViews(t *testing.T) {
	s, _ := newTestServer(t)
	writeCanvasFile(t, s, "files", "notes.md", mdSource)
	writeCanvasFile(t, s, "files", "x.txt", "")
	body := getWithHeaders(t, s, "/c/files/notes.md?view", nil, nil).Body.String()
	for _, want := range []string{
		`href="other.md?view"`, `href="sub/deep.md?view#x"`, `href="main.go"`, `href="https://example.com/a.md"`,
		`href="#title"`, `href="/c/x/a.md"`, `href="a.md?x=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
}

// TestSoleFileIsTheCanvasPage covers what /c/<id>/ shows by what the canvas
// holds.
func TestSoleFileIsTheCanvasPage(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  string // "" is a 404
	}{
		{"one code file", map[string]string{"main.go": goSource}, "<span class=k>package</span>"},
		{"one log", map[string]string{"b.log": logSource}, `<span class="f1">failed</span>`},
		{"one markdown file", map[string]string{"n.md": "# Hi"}, `<h1 id="hi">Hi</h1>`},
		{"one html file", map[string]string{"page.html": "<p>frag</p>"}, "<p>frag</p>"},
		{"one nested file", map[string]string{"sub/a b.txt": "x"}, `href="./sub/a%20b.txt"`},
		{"dotfiles don't count", map[string]string{"a.txt": "shown", ".env": "hidden", ".git/config": "hidden"}, "shown"},
		{"only a dotfile", map[string]string{".env": "hidden"}, waitingHeading},
		{"two files", map[string]string{"a.txt": "a", "b.txt": "b"}, ""},
		{"an index wins", map[string]string{"index.html": "<p>app</p>", "a.txt": "a"}, "<p>app</p>"},
		{"index.md wins", map[string]string{"index.md": "# App", "a.md": "a"}, `<h1 id="app">`},
	}
	servers := fileViewServers(t)
	for _, tc := range tests {
		for name, s := range servers {
			t.Run(tc.name+" "+name, func(t *testing.T) {
				if err := os.RemoveAll(filepath.Join(s.canvasesDir, "one")); err != nil {
					t.Fatal(err)
				}
				for f, body := range tc.files {
					writeCanvasFile(t, s, "one", f, body)
				}
				shell := getWithHeaders(t, s, "/c/one/", nil, navigate)
				if tc.want == "" {
					if shell.Code != http.StatusNotFound {
						t.Errorf("shell = %d, want 404", shell.Code)
					}
					if rec := getWithHeaders(t, s, frameURL(t, s, "one"), nil, nil); rec.Code != http.StatusNotFound {
						t.Errorf("frame = %d, want 404", rec.Code)
					}
					return
				}
				if shell.Code != http.StatusOK {
					t.Fatalf("shell = %d, want 200", shell.Code)
				}
				frame := getWithHeaders(t, s, iframeSrc(t, shell.Body.String()), nil, nil)
				if frame.Code != http.StatusOK || !strings.Contains(frame.Body.String(), tc.want) {
					t.Errorf("frame = %d, want it to contain %q:\n%s", frame.Code, tc.want, frame.Body.String())
				}
			})
		}
	}
}

// TestSoleFileSymlinkStaysInside: the only entry being a link out of the canvas
// must not turn into a page.
func TestSoleFileSymlinkStaysInside(t *testing.T) {
	s, _ := newTestServer(t)
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("top secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.canvasesDir, "link"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(s.canvasesDir, "link", "a.txt")); err != nil {
		t.Skip(err)
	}
	for _, u := range []string{"/c/link/", frameURL(t, s, "link"), "/c/link/a.txt?view", "/c/link/..%2f..%2fsecret.txt?view", "/c/link/.env?view"} {
		if rec := getWithHeaders(t, s, u, nil, nil); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "top secret") {
			t.Errorf("GET %s = %d, want 404", u, rec.Code)
		}
	}
}

// TestNamedPipeIsNotViewed: opening a pipe with no writer blocks, which would
// hold a view slot for good.
func TestNamedPipeIsNotViewed(t *testing.T) {
	s, _ := newTestServer(t)
	writeCanvasFile(t, s, "pipe", "a.txt", "shown")
	fifo := filepath.Join(s.canvasesDir, "pipe", "p.log")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if rec := getWithHeaders(t, s, "/c/pipe/p.log?view", nil, nil); rec.Code != http.StatusNotFound {
			t.Errorf("view of a pipe = %d, want 404", rec.Code)
		}
		if rec := getWithHeaders(t, s, frameURL(t, s, "pipe"), nil, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "shown") {
			t.Errorf("a pipe beside the only file: %d, want that file's page", rec.Code)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("viewing a pipe blocked")
	}
}

// TestIndexMarkdownAlwaysRenders: index.md is the canvas's page, so odd bytes
// in it don't turn it into a download.
func TestIndexMarkdownAlwaysRenders(t *testing.T) {
	s, _ := newTestServer(t)
	writeCanvasFile(t, s, "odd", "index.md", "# Title\n\na\x00b \xff\xfe\n")
	rec := getWithHeaders(t, s, frameURL(t, s, "odd"), nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<h1 id="title">Title</h1>`) {
		t.Errorf("index.md with a NUL = %d:\n%s", rec.Code, rec.Body.String())
	}
}

// TestHubFileViewThroughTheShell follows the redirect a viewer's browser does:
// the address bar ends on the shell, the page in the sandboxed frame. A
// share-link viewer keeps their link all the way.
func TestHubFileViewThroughTheShell(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, "shared", "", "", "", canvas.Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	writeCanvasFile(t, s, "shared", "main.go", goSource)
	writeCanvasFile(t, s, "shared", "notes.md", "[code](other.md)\n")
	linkID, secret, err := canvas.NewLink()
	if err != nil {
		t.Fatal(err)
	}
	if err := canvas.AddGrant(s.metaDir, "shared", canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)}); err != nil {
		t.Fatal(err)
	}

	if rec := getWithHeaders(t, s, "/c/shared/main.go?view", nil, map[string]string{"Accept": "*/*"}); rec.Code == http.StatusOK {
		t.Errorf("a viewer with no access got %d", rec.Code)
	}
	nav := getWithHeaders(t, s, "/c/shared/main.go?view&k="+url.QueryEscape(secret), nil, navigate)
	if nav.Code != http.StatusFound {
		t.Fatalf("navigation = %d, want a redirect into the shell", nav.Code)
	}
	loc, err := url.Parse(nav.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if loc.Path != "/c/shared/" || loc.Query().Get("k") != secret || loc.Query().Get(shellPageParam) != "main.go" {
		t.Errorf("Location = %q", loc)
	}
	shell := getWithHeaders(t, s, loc.String(), nil, navigate)
	if shell.Code != http.StatusOK {
		t.Fatalf("shell = %d", shell.Code)
	}
	if !strings.Contains(shell.Body.String(), `d.scrim === "line"`) {
		t.Error("the shell of a code view doesn't carry line links")
	}
	src := iframeSrc(t, shell.Body.String())
	if strings.Contains(src, secret) || !strings.HasSuffix(src, "/main.go?view=") {
		t.Errorf("iframe src = %q", src)
	}
	frame := getWithHeaders(t, s, src, nil, map[string]string{"Sec-Fetch-Dest": "iframe"})
	if frame.Code != http.StatusOK || !strings.Contains(frame.Body.String(), "<span class=k>package</span>") {
		t.Errorf("frame = %d", frame.Code)
	}
	// A plain navigation to the file still gets its bytes.
	if raw := getWithHeaders(t, s, "/c/shared/main.go?k="+url.QueryEscape(secret), nil, navigate); raw.Body.String() != goSource {
		t.Errorf("raw = %d %q", raw.Code, raw.Body.String())
	}
}

// TestHostileFileViews puts markup in contents and names together.
func TestHostileFileViews(t *testing.T) {
	const evil = `</pre></script></style><script>alert(1)</script><img src=x onerror=alert(1)>`
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
	for _, ext := range []string{".log", ".go", ".html.txt", ".unknown", ".js", ".bin", ".png"} {
		name := `"onload=alert(1) '<script>alert(2)<` + ext // no slash: a file name can't have one
		content := "\x1b[31m" + evil + "\n" + evil
		if ext == ".bin" {
			content = "\x00" + content
		}
		writeCanvasFile(t, s, "evil", name, content)
		rec := getWithHeaders(t, s, "/c/evil/"+url.PathEscape(name)+"?view", nil, nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", ext, rec.Code)
		}
		for _, bad := range []string{"<script>alert", "<img src=x", `""onload`, "</pre></script>"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s: page has %q", ext, bad)
			}
		}
	}
	writeCanvasFile(t, s, "evil", "fence.md", "```\"><script>alert(1)</script>\nx\n```\n\n```go\n"+evil+"\n```\n")
	body := getWithHeaders(t, s, "/c/evil/fence.md?view", nil, nil).Body.String()
	if strings.Contains(body, "<script>alert") || strings.Contains(body, "<img src=x") {
		t.Errorf("a code block lets markup through:\n%s", body)
	}
}

func TestRenderedPagesAreCompressed(t *testing.T) {
	s, _ := newTestServer(t)
	writeCanvasFile(t, s, "one", "main.go", strings.Repeat(goSource, 200))
	plain := getWithHeaders(t, s, "/c/one/main.go?view", nil, nil)
	for accept, want := range map[string]bool{"gzip": true, "br, GZIP;q=0.5": true, "gzip;q=0": false, "gzip; q=0.0, br": false, "br": false, "": false} {
		rec := getWithHeaders(t, s, "/c/one/main.go?view", nil, map[string]string{"Accept-Encoding": accept})
		if got := rec.Header().Get("Content-Encoding") == "gzip"; got != want {
			t.Errorf("Accept-Encoding %q: gzip = %v, want %v", accept, got, want)
			continue
		}
		if rec.Header().Get("Vary") != "Accept-Encoding" {
			t.Errorf("Vary = %q", rec.Header().Get("Vary"))
		}
		body := rec.Body.Bytes()
		if want {
			zr, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if body, err = io.ReadAll(zr); err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(body, plain.Body.Bytes()) {
			t.Errorf("Accept-Encoding %q: a different page", accept)
		}
	}
}

// TestFileViewSizeCaps checks what gives at each size limit, and that every page
// says so and links to the whole file.
func TestFileViewSizeCaps(t *testing.T) {
	s, _ := newTestServer(t)
	line := "x := 1 // padding padding padding\n"
	big := strings.Repeat(line, fileview.MaxHighlightBytes/len(line)+1)
	huge := strings.Repeat(line, fileview.MaxRenderBytes/len(line)+1000)
	for _, tc := range []struct {
		name, content, notice string
		highlighted           bool
	}{
		{"small.go", line, "", true},
		{"big.go", big, "over 512.0 KB", false},
		{"huge.go", huge, "too large to show in full", false},
		{"huge.md", huge, "too large to show in full", false},
		{"huge.log", huge, "too large to show in full", false},
		{"oneline.txt", strings.Repeat("x", fileview.MaxRenderBytes+5), "too large to show in full", false},
	} {
		writeCanvasFile(t, s, "caps", tc.name, tc.content)
		body := getWithHeaders(t, s, "/c/caps/"+tc.name+"?view", nil, nil).Body.String()
		if tc.notice == "" && strings.Contains(body, "role=note") || !strings.Contains(body, tc.notice) {
			t.Errorf("%s: want notice %q in %.900q", tc.name, tc.notice, body)
		}
		if got := strings.Contains(body, "<span class="); got != tc.highlighted {
			t.Errorf("%s: highlighted = %v, want %v", tc.name, got, tc.highlighted)
		}
		if !strings.Contains(body, `href="./`+tc.name+`"`) {
			t.Errorf("%s: no raw link", tc.name)
		}
		if limit := 2 * fileview.MaxRenderBytes; len(body) > limit {
			t.Errorf("%s: page is %d bytes, over %d", tc.name, len(body), limit)
		}
	}
}

// TestPageBudgets holds each kind of page to a size, before compression, beyond
// the file's own text. The numbers are the sizes when written plus about 10%;
// raise one only on purpose.
func TestPageBudgets(t *testing.T) {
	for name, tc := range map[string]struct {
		file, content string
		budget        int
	}{
		"code":                   {"a.go", "package a\n", 3750},
		"plain text":             {"a.txt", "hello\n", 3300},
		"log without color":      {"a.log", "hello\n", 3300},
		"log with one color":     {"a.log", "\x1b[31mhello\x1b[0m\n", 3400},
		"image":                  {"a.png", "\x89PNG", 1400},
		"download":               {"a.bin", "\x00", 1400},
		"markdown, prose only":   {"a.md", "# hello\n\nworld\n", 1700},
		"markdown with a table":  {"a.md", "|a|\n|-|\n|1|\n", 1950},
		"markdown, plain code":   {"a.md", "```\nx\n```\n", 2600},
		"markdown, colored code": {"a.md", "```go\npackage a\n```\n", 3100},
	} {
		s, _ := newTestServer(t)
		writeCanvasFile(t, s, "b", tc.file, tc.content)
		body := getWithHeaders(t, s, frameURL(t, s, "b"), nil, nil).Body.String()
		t.Logf("%-24s %d bytes", name, len(body))
		if len(body) > tc.budget {
			t.Errorf("%s: page is %d bytes, over its %d budget", name, len(body), tc.budget)
		}
		// Nothing from anywhere else.
		if m := regexp.MustCompile(`(?i)(src|href)="?(https?:)?//|@import|url\(`).FindString(body); m != "" {
			t.Errorf("%s: page asks for something outside: %q", name, m)
		}
		// Only what the page uses.
		for part, needs := range map[string]bool{
			".k{":        strings.Contains(body, "<span class=k>"),
			"scrim-copy": strings.Contains(tc.content, "```"),
			"th,td{":     strings.Contains(tc.content, "|-|"),
			"[type=chec": false,
		} {
			if got := strings.Contains(body, part); got != needs {
				t.Errorf("%s: page has %q = %v, want %v", name, part, got, needs)
			}
		}
	}
}

// TestRenderLimits drives the limiter with work that behaves like chroma or
// goldmark on input built to be slow: it can't be interrupted.
func TestRenderLimits(t *testing.T) {
	newLimits := func() *renderLimits {
		l := newRenderLimits()
		l.heavy = make(chan struct{}, 1)
		l.wait, l.budget = 30*time.Millisecond, 30*time.Millisecond
		return l
	}
	key := func(s string) renderKey { return newRenderKey("t", "", s) }
	ok := func(context.Context) (string, error) { return "ok", nil }

	t.Run("overrun", func(t *testing.T) {
		l, release := newLimits(), make(chan struct{})
		runs := 0
		stuck := func(context.Context) (string, error) { runs++; <-release; return "late", nil }
		start := time.Now()
		if _, err := runHeavy(t.Context(), l, key("slow"), stuck); !errors.Is(err, errRenderSlow) {
			t.Fatalf("overrun: %v", err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("the caller waited %s for stuck work", d)
		}
		// The slot is still taken, so other work is turned away, not piled up.
		if _, err := runHeavy(t.Context(), l, key("other"), ok); !errors.Is(err, errRenderBusy) {
			t.Errorf("with every slot stuck: %v, want errRenderBusy", err)
		}
		close(release)
		l.heavy <- struct{}{} // the stuck work gives its slot back
		<-l.heavy
		if v, err := runHeavy(t.Context(), l, key("other"), ok); v != "ok" || err != nil {
			t.Errorf("after recovery: %q, %v", v, err)
		}
		// The slow content is not tried again.
		if _, err := runHeavy(t.Context(), l, key("slow"), stuck); !errors.Is(err, errRenderSlow) || runs != 1 {
			t.Errorf("slow content: %v after %d runs, want errRenderSlow after 1", err, runs)
		}
	})
	t.Run("same content runs once", func(t *testing.T) {
		l, started, release := newLimits(), make(chan struct{}), make(chan struct{})
		l.wait, l.budget = time.Minute, time.Minute
		results := make(chan string, 2)
		get := func(work func(context.Context) (string, error)) {
			v, _ := runHeavy(t.Context(), l, key("same"), work)
			results <- v
		}
		go get(func(context.Context) (string, error) { close(started); <-release; return "first", nil })
		<-started
		f, err := l.join(key("same"), func(context.Context) (any, error) { return "second", nil })
		if err != nil {
			t.Fatal(err)
		}
		close(release)
		<-f.done
		if v := <-results; v != "first" || f.v != "first" {
			t.Errorf("got %q and %v, want one shared run", v, f.v)
		}
	})
	t.Run("panic", func(t *testing.T) {
		l := newLimits()
		if _, err := runHeavy(t.Context(), l, key("p"), func(context.Context) (string, error) { panic("boom") }); err == nil {
			t.Error("a panic was not reported")
		}
		if v, _ := runHeavy(t.Context(), l, key("q"), ok); v != "ok" {
			t.Error("a panic kept its slot")
		}
	})
}

// TestSlowContentStillGetsAPage: when the rich form can't be had, the page shows
// the text plain, and when no page can be built the answer is 503, soon.
func TestSlowContentStillGetsAPage(t *testing.T) {
	s, _ := newTestServer(t)
	writeCanvasFile(t, s, "slow", "a.go", goSource)
	writeCanvasFile(t, s, "slow", "a.md", "# Hi\n")
	s.render.wait = 10 * time.Millisecond
	for range cap(s.render.heavy) {
		s.render.heavy <- struct{}{}
	}
	for file, want := range map[string]string{"a.go": "<a id=L1></a>package main", "a.md": "<a id=L1></a># Hi"} {
		rec := getWithHeaders(t, s, "/c/slow/"+file+"?view", nil, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) || !strings.Contains(rec.Body.String(), "role=note") {
			t.Errorf("%s with no slot = %d:\n%s", file, rec.Code, rec.Body.String())
		}
	}
	for range cap(s.render.views) {
		s.render.views <- struct{}{}
	}
	rec := getWithHeaders(t, s, "/c/slow/a.go?view", nil, nil)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("saturated = %d, want 503 with Retry-After", rec.Code)
	}
	// Raw files never wait for rendering.
	if rec := getWithHeaders(t, s, "/c/slow/a.go", nil, nil); rec.Body.String() != goSource {
		t.Errorf("raw while saturated = %d", rec.Code)
	}
}

// TestPathologicalInput feeds real renderers input that takes them minutes. The
// page must come within the budget, plain.
func TestPathologicalInput(t *testing.T) {
	s, _ := newTestServer(t)
	s.render.budget = 200 * time.Millisecond
	for name, content := range map[string]string{
		"a.html.erb": strings.Repeat("<script>", 4000),
		"a.md":       strings.Repeat("[a](", 40000),
	} {
		writeCanvasFile(t, s, "path", name, content)
		start := time.Now()
		rec := getWithHeaders(t, s, "/c/path/"+name+"?view", nil, nil)
		if d := time.Since(start); d > 10*time.Second || rec.Code != http.StatusOK {
			t.Errorf("%s: %d after %s", name, rec.Code, d)
		}
	}
}

// TestFileViewReadRulesMatchTheRawFile: whoever may read a file may read its
// rendered page, and nobody else -- in every role, through a share link, and
// after access is taken away, including a frame opened before that.
func TestFileViewReadRulesMatchTheRawFile(t *testing.T) {
	f := newStorageFixture(t)
	writeCanvasFile(t, f.s, "notes", "main.go", goSource)
	const path = "/c/notes/main.go"
	get := func(c storageCaller, view string) *httptest.ResponseRecorder {
		q := []string{}
		if view != "" {
			q = append(q, view)
		}
		if c.linkKey != "" {
			q = append(q, "k="+c.linkKey)
			c.linkKey = ""
		}
		return c.do(t, f.s, http.MethodGet, path+"?"+strings.Join(q, "&"), "")
	}
	check := func(when string, c storageCaller, readable bool) {
		t.Helper()
		raw, view := get(c, ""), get(c, "view")
		if raw.Code != view.Code || (view.Code == http.StatusOK) != readable {
			t.Errorf("%s, %s: raw = %d, ?view = %d, want readable %v", when, c.name, raw.Code, view.Code, readable)
		}
		if leaked := strings.Contains(view.Body.String(), "package"); leaked != readable {
			t.Errorf("%s, %s: ?view shows the file = %v", when, c.name, leaked)
		}
		if readable && view.Header().Get("Content-Security-Policy") != raw.Header().Get("Content-Security-Policy") {
			t.Errorf("%s, %s: ?view CSP %q, raw %q", when, c.name, view.Header().Get("Content-Security-Policy"), raw.Header().Get("Content-Security-Policy"))
		}
	}
	for _, role := range []string{canvas.RoleViewer, canvas.RoleCommenter, canvas.RoleEditor} {
		mustStatus(t, "grant", f.owner.do(t, f.s, "POST", "/api/canvases/notes/grants", `{"kind":"user","target":"bob@example.com","role":"`+role+`"}`), http.StatusOK)
		for _, c := range []storageCaller{f.grantee, f.granteeToken, f.owner, f.ownerToken, f.groupMember, f.link, f.strangerWithLink} {
			check(role, c, true)
		}
		for _, c := range []storageCaller{f.stranger, f.anon, f.forged} {
			check(role, c, false)
		}
	}

	shell := f.grantee.do(t, f.s, http.MethodGet, "/c/notes/", "")
	frame := iframeSrc(t, shell.Body.String()) + "main.go"
	if rec := getWithHeaders(t, f.s, frame+"?view", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("frame before revocation = %d", rec.Code)
	}
	mustStatus(t, "revoke", f.owner.do(t, f.s, "DELETE", "/api/canvases/notes/grants/bob@example.com", ""), http.StatusNoContent)
	check("revoked", f.grantee, false)
	raw, view := getWithHeaders(t, f.s, frame, nil, nil), getWithHeaders(t, f.s, frame+"?view", nil, nil)
	if raw.Code != view.Code || view.Code == http.StatusOK {
		t.Errorf("a frame after revocation: raw = %d, ?view = %d", raw.Code, view.Code)
	}
}

// TestQueuedFileViewServesWhatWasAuthorized: a view waiting for a render slot
// was authorized when it arrived, so it must not show what was written later,
// by which time the reader may have lost access. Every way a hub changes a
// canvas is tried, for each kind of URL a view has.
func TestQueuedFileViewServesWhatWasAuthorized(t *testing.T) {
	const before, after = "# written-before\n", "# written-after\n"
	archive := func(name string) string { return string(buildTar(t, []tarEntry{regFile(name, after)})) }
	changes := map[string]func(f storageFixture, name string){
		"file write": func(f storageFixture, name string) {
			mustStatus(t, "write", f.ownerToken.do(t, f.s, "PUT", "/api/canvases/notes/files/"+name, after), 204)
		},
		"file edit": func(f storageFixture, name string) {
			mustStatus(t, "edit", f.ownerToken.do(t, f.s, "PATCH", "/api/canvases/notes/files/"+name, `{"old_string":"before","new_string":"after"}`), 200)
		},
		"push": func(f storageFixture, name string) {
			mustStatus(t, "push", f.ownerToken.do(t, f.s, "POST", "/api/push/notes", archive(name)), 200)
		},
		"delete and recreate": func(f storageFixture, name string) {
			mustStatus(t, "delete", f.ownerToken.do(t, f.s, "DELETE", "/api/canvases/notes", ""), 204)
			mustStatus(t, "recreate", f.ownerToken.do(t, f.s, "POST", "/api/push/notes", archive(name)), 200)
		},
		"revert": func(f storageFixture, name string) {
			mustStatus(t, "write", f.ownerToken.do(t, f.s, "PUT", "/api/canvases/notes/files/"+name, after), 204)
			rec := f.ownerToken.do(t, f.s, "POST", "/api/canvases/notes/snapshots", "{}")
			var snap struct{ Name string }
			if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil || snap.Name == "" {
				t.Fatalf("snapshot: %d %s", rec.Code, rec.Body)
			}
			mustStatus(t, "revert", f.ownerToken.do(t, f.s, "POST", "/api/canvases/notes/snapshots/"+snap.Name+"/revert", ""), 200)
		},
		"overwriting copy": func(f storageFixture, name string) {
			mustStatus(t, "push source", f.ownerToken.do(t, f.s, "POST", "/api/push/source", archive(name)), 200)
			mustStatus(t, "copy", f.ownerToken.do(t, f.s, "POST", "/api/canvases/source/copy", `{"to":"notes","overwrite":true}`), 200)
		},
	}
	for how, change := range changes {
		for _, file := range []struct{ name, url string }{{"doc.md", "doc.md?view"}, {"doc.md", ""}, {"index.md", ""}} {
			t.Run(how+"/"+file.name+"/"+file.url, func(t *testing.T) {
				f := newStorageFixture(t)
				s := f.s
				s.render.wait = time.Minute
				dir := canvas.Dir(s.canvasesDir, "notes")
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				writeCanvasFile(t, s, "notes", file.name, before)

				frame := iframeSrc(t, f.grantee.do(t, s, "GET", "/c/notes/", "").Body.String())
				reads := map[string]func() *httptest.ResponseRecorder{
					"frame": func() *httptest.ResponseRecorder { return getWithHeaders(t, s, frame+file.url, nil, nil) },
				}
				if file.url != "" { // the root of a deep path is the shell
					reads["deep path"] = func() *httptest.ResponseRecorder {
						return f.granteeToken.do(t, s, "GET", "/c/notes/"+file.url, "")
					}
					reads["share link"] = func() *httptest.ResponseRecorder {
						return f.anon.do(t, s, "GET", "/c/notes/"+file.url+"&k="+f.linkSecret, "")
					}
				}

				for range cap(s.render.views) {
					s.render.views <- struct{}{}
				}
				type result struct {
					how string
					rec *httptest.ResponseRecorder
				}
				got := make(chan result, len(reads))
				for name, read := range reads {
					go func() { got <- result{name, read()} }()
				}
				waitFor(t, func() bool { return len(s.render.requests) == len(reads) })
				time.Sleep(50 * time.Millisecond) // from the count to the open

				if _, err := canvas.RemoveGrant(s.metaDir, "notes", func(canvas.Grant) bool { return true }); err != nil {
					t.Fatal(err)
				}
				change(f, file.name)
				for range cap(s.render.views) {
					<-s.render.views
				}
				for range reads {
					r := <-got
					body := r.rec.Body.String()
					if strings.Contains(body, "written-after") || !strings.Contains(body, "written-before") {
						t.Errorf("%s: a view queued before the change = %d %q", r.how, r.rec.Code, body)
					}
				}
				waitFor(t, func() bool { return len(s.render.requests) == 0 })
			})
		}
	}
}

// TestFileViewQueueIsBounded: waiting views hold their file open, so only so
// many may wait. The rest are turned away at once, and other files still serve.
func TestFileViewQueueIsBounded(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
	writeCanvasFile(t, s, "c", "a.go", goSource)
	for range cap(s.render.requests) {
		s.render.requests <- struct{}{}
	}
	start := time.Now()
	rec := getWithHeaders(t, s, "/c/c/a.go?view", nil, nil)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || time.Since(start) > time.Second {
		t.Errorf("view over the limit = %d after %s, want an immediate 503", rec.Code, time.Since(start))
	}
	if rec := getWithHeaders(t, s, "/c/c/a.go", nil, nil); rec.Code != http.StatusOK {
		t.Errorf("raw file while views are full = %d", rec.Code)
	}
	<-s.render.requests
	if rec := getWithHeaders(t, s, "/c/c/a.go?view", nil, nil); rec.Code != http.StatusOK || len(s.render.requests) != cap(s.render.requests)-1 {
		t.Errorf("view after one left = %d, %d held", rec.Code, len(s.render.requests))
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
	}
}
