package fileview

import (
	"context"
	"errors"
	"html"
	"regexp"
	"strings"
	"testing"
)

const hostile = `</pre></script><script>alert(1)</script><img src=x onerror=alert(1)>&"'`

var tagRe = regexp.MustCompile(`<[^>]*>`)

// textOf is what a browser shows for (and copies from) a body.
func textOf(b Body) string { return html.UnescapeString(tagRe.ReplaceAllString(string(b.HTML), "")) }

// checkOnlyOurTags fails if the body has any tag but the ones lineWriter writes.
func checkOnlyOurTags(t *testing.T, b Body) {
	t.Helper()
	ours := regexp.MustCompile(`^(<a id=L\d+>|</a>|</span>|<span class=[a-z]>|<span class="[a-z0-9 ]+"( style="(--[fb]:#[0-9a-f]{6};?)+")?>)$`)
	for _, tag := range tagRe.FindAllString(string(b.HTML), -1) {
		if !ours.MatchString(tag) {
			t.Errorf("unexpected tag %q", tag)
		}
	}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		name, content string
		want          Kind
	}{
		{"a.go", "package a\n", Code},
		{"README.MD", "# hi", Markdown},
		{"a.markdown", "# hi", Markdown},
		{"build.log", "plain", Log},
		{"build.log.1", "plain", Log},
		{"out.txt", "\x1b[31mred\x1b[0m", Log},
		{"out.txt", "plain", Code},
		{"noext", "", Code},
		{"escapes.go", "var x = \"\x1b[31m\"", Code},
		{"a.png", "\x89PNG", Image},
		{"a.svg", "<svg/>", Image},
		{"a.md", "\x00\x01\x02", Binary},
		{"a.log", "text\x00", Binary},
		{"a.bin", "\x7fELF\x01\x02\x03", Binary},
		{"a.pdf", "%PDF-1.4\n", Binary},
		{"a.txt", strings.Repeat("\xff\xfe\xfd", 50), Binary},
		{"latin1.txt", "caf\xe9 au lait, s'il vous pla\xeet, merci beaucoup", Code},
		{"page.txt", "<!doctype html><p>", Code},
	}
	for _, tc := range tests {
		if got := Classify(tc.name, []byte(tc.content)); got != tc.want {
			t.Errorf("Classify(%q, %q) = %d, want %d", tc.name, tc.content, got, tc.want)
		}
	}
}

func TestText(t *testing.T) {
	for in, want := range map[string]string{
		"\xef\xbb\xbfa\r\nb\rc\n": "a\nb\nc\n",
		"caf\xe9":                 "caf\uFFFD",
		"":                        "",
	} {
		if got := Text([]byte(in)); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPlainNumbersLines(t *testing.T) {
	b := Plain("one\n\nthree <b>\n")
	if want := "<a id=L1></a>one\n<a id=L2></a>\n<a id=L3></a>three &lt;b&gt;\n"; string(b.HTML) != want || b.Lines != 3 {
		t.Errorf("Plain = %q (%d lines), want %q (3)", b.HTML, b.Lines, want)
	}
	if b := Plain(""); len(b.HTML) != 0 || b.Lines != 0 {
		t.Errorf("Plain(empty) = %q", b.HTML)
	}
}

// TestHighlightKeepsTheText checks that highlighting changes only the looks:
// the text, line for line, is the file's, whatever is in it.
func TestHighlightKeepsTheText(t *testing.T) {
	for name, src := range map[string]string{
		"a.go":       "package a\n\n/* two\nlines */\nfunc f() string { return `x\ny` }\n",
		"a.py":       "def f():\n    '''doc\n    " + hostile + "'''\n    return 1\n",
		"a.js":       "const a = `" + hostile + "`\n",
		"a.html":     hostile + "\n<style>a{}</style>\n",
		"a.yaml":     "a: 1\nb: [x, 'y']\n",
		"Dockerfile": "FROM scratch\nRUN echo hi",
		"a.json":     `{"a": [1, true, null]}`,
	} {
		b, err := HighlightFile(t.Context(), name, src)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := textOf(b); got != src {
			t.Errorf("%s: text = %q, want %q", name, got, src)
		}
		if !strings.Contains(string(b.HTML), "<span class=") {
			t.Errorf("%s: nothing highlighted: %s", name, b.HTML)
		}
		if want := strings.Count(strings.TrimSuffix(src, "\n"), "\n") + 1; b.Lines != want {
			t.Errorf("%s: %d lines, want %d", name, b.Lines, want)
		}
		for i, line := range strings.Split(strings.TrimSuffix(string(b.HTML), "\n"), "\n") {
			if !strings.HasPrefix(line, "<a id=L") || strings.Count(line, "<span") != strings.Count(line, "</span>") {
				t.Errorf("%s line %d: a span crosses it: %q", name, i+1, line)
			}
		}
		checkOnlyOurTags(t, b)
	}
}

func TestHighlightStops(t *testing.T) {
	if _, err := HighlightFile(t.Context(), "notes.unknownext", "x"); !errors.Is(err, ErrNoLexer) {
		t.Errorf("unknown language: %v, want ErrNoLexer", err)
	}
	if _, err := HighlightFile(t.Context(), "a.txt", "x"); !errors.Is(err, ErrNoLexer) {
		t.Errorf("plain text: %v, want ErrNoLexer", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := HighlightFile(ctx, "a.go", "package a"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v, want context.Canceled", err)
	}
	var f Fences
	if _, err := f.Highlight(t.Context(), "no-such-language", "x"); !errors.Is(err, ErrNoLexer) {
		t.Errorf("unknown fence: %v, want ErrNoLexer", err)
	}
	if out, err := f.Highlight(t.Context(), "go", "package a"); err != nil || !strings.Contains(string(out), "<span class=k>package</span>") {
		t.Errorf("go fence = %q, %v", out, err)
	}
}

func TestANSI(t *testing.T) {
	const esc = "\x1b"
	tests := []struct {
		name, in, want string
	}{
		{"none", "a\nb", "<a id=L1></a>a\n<a id=L2></a>b"},
		{"color and reset", esc + "[31mred" + esc + "[0m ok", `<a id=L1></a><span class="f1">red</span> ok`},
		{"bare m resets", esc + "[1mb" + esc + "[mx", `<a id=L1></a><span class="bo">b</span>x`},
		{"combined", esc + "[1;92;41mx", `<a id=L1></a><span class="f10 b1 bo">x</span>`},
		{"style carries over lines", esc + "[31ma\nb", `<a id=L1></a><span class="f1">a</span>` + "\n" + `<a id=L2></a><span class="f1">b</span>`},
		{"256 palette", esc + "[38;5;1mx", `<a id=L1></a><span class="f1">x</span>`},
		{"256 cube", esc + "[38;5;196mx", `<a id=L1></a><span class="fx" style="--f:#ff0000">x</span>`},
		{"256 gray", esc + "[48;5;232mx", `<a id=L1></a><span class="bx" style="--b:#080808">x</span>`},
		{"rgb", esc + "[38;2;1;2;3;1mx", `<a id=L1></a><span class="fx bo" style="--f:#010203">x</span>`},
		{"rgb with colons", esc + "[38:2::1:2:3mx", `<a id=L1></a><span class="fx" style="--f:#010203">x</span>`},
		{"underline color is consumed", esc + "[58;5;31mx", "<a id=L1></a>x"},
		{"rgb out of range", esc + "[38;2;999;0;0mx", "<a id=L1></a>x"},
		{"rgb cut short", esc + "[38;2;1mx", "<a id=L1></a>x"},
		{"huge parameter", esc + "[99999999999999999999mx", "<a id=L1></a>x"},
		{"inverse", esc + "[7mx", `<a id=L1></a><span class="v">x</span>`},
		{"cursor movement", "a" + esc + "[2K" + esc + "[1Gb" + esc + "[?25l", "<a id=L1></a>ab"},
		{"private m", esc + "[>4;2mx", "<a id=L1></a>x"},
		{"title", esc + "]0;title\x07x", "<a id=L1></a>x"},
		{"hyperlink", esc + "]8;;javascript:alert(1)" + esc + "\\text" + esc + "]8;;" + esc + "\\", "<a id=L1></a>text"},
		{"unterminated title ends with its line", esc + "]0;title\nnext", "<a id=L1></a>\n<a id=L2></a>next"},
		{"unterminated title at the end", "x" + esc + "]0;title", "<a id=L1></a>x"},
		{"CSI cut by a newline", esc + "[31\nx", "<a id=L1></a>\n<a id=L2></a>x"},
		{"CSI cut by text", esc + "[3\u00e9x", "<a id=L1></a>\u00e9x"},
		{"lone escapes", "a" + esc + esc + esc, "<a id=L1></a>a"},
		{"charset selection", esc + "(Bx", "<a id=L1></a>x"},
		{"control characters", "a\x00\x07\x08b\x7f", "<a id=L1></a>ab"},
		{"markup inside color", esc + "[31m<script>" + esc + "[0m", `<a id=L1></a><span class="f1">&lt;script&gt;</span>`},
		{"markup in parameters", esc + "[31;\"><script>mx", "<a id=L1></a>&gt;&lt;script&gt;mx"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := ANSI(tc.in)
			if string(b.HTML) != tc.want {
				t.Errorf("ANSI(%q)\n got %s\nwant %s", tc.in, b.HTML, tc.want)
			}
			checkOnlyOurTags(t, b)
		})
	}
	// Only the rules in use.
	if css := ANSI(esc + "[31mx").CSS; strings.Count(css, "{") != 1 || !strings.HasPrefix(css, ".f1{color:") {
		t.Errorf("CSS = %q, want one rule", css)
	}
	if css := ANSI("x").CSS; css != "" {
		t.Errorf("CSS without color = %q, want none", css)
	}
}

func FuzzANSI(f *testing.F) {
	f.Add("\x1b[31mred\x1b[0m\x1b]0;t\x07<b>\n\x1b[38;2;1;2;3mx")
	f.Add("\x1b[38;5\x1b[48:2::1\x1bP\x1b\\\x1b")
	f.Fuzz(func(t *testing.T, s string) {
		s = Text([]byte(s))
		b := ANSI(s)
		checkOnlyOurTags(t, b)
		if got, want := strings.Count(string(b.HTML), "\n"), strings.Count(s, "\n"); got != want {
			t.Errorf("%d line breaks, want %d", got, want)
		}
	})
}

// TestLineNumbersCount: without a reset on the <pre>, every line starts a
// counter of its own and is numbered 1.
func TestLineNumbersCount(t *testing.T) {
	page := string(LinesPage(File{Name: "a"}, Plain("a\nb\n"), false))
	for _, want := range []string{"pre{counter-reset:l;", "counter-increment:l;content:counter(l)"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

// TestPagesEscapeNames puts markup in everything a page takes from outside.
func TestPagesEscapeNames(t *testing.T) {
	name := `"><script>alert(1)</script>.log`
	f := File{Name: name, Size: 3, RawURL: RelativeURL(name), Notice: "<i>n</i>"}
	for kind, page := range map[string]string{
		"lines":    string(LinesPage(f, Plain(hostile), true)),
		"image":    string(ImagePage(f)),
		"download": string(DownloadPage(f)),
	} {
		if strings.Contains(page, "<script>alert") || strings.Contains(page, "<i>") || strings.Contains(page, "<img src=x") {
			t.Errorf("%s page lets markup through:\n%s", kind, page)
		}
		if !strings.Contains(page, html.EscapeString(name)) {
			t.Errorf("%s page doesn't show the name", kind)
		}
	}
}

func TestRelativeURL(t *testing.T) {
	for in, want := range map[string]string{
		"a.md":             "./a.md",
		"javascript:alert": "./javascript:alert",
		"a b/c?d#e.md":     "./a%20b/c%3Fd%23e.md",
		`"><x>.log`:        "./%22%3E%3Cx%3E.log",
	} {
		if got := RelativeURL(in); got != want {
			t.Errorf("RelativeURL(%q) = %q, want %q", in, got, want)
		}
	}
}
