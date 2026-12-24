// Package fileview renders one text file as HTML: source code highlighted by
// chroma, a log with its ANSI colors, or plain numbered lines, and wraps the
// result in a small self-contained page. It is a pure leaf package -- no HTTP,
// no filesystem -- used by internal/server for `?view` pages, for a canvas
// that is a single posted file, and for the code blocks in markdown.
//
// Everything it is given (file contents, names) is untrusted: text is escaped
// on the way out, and no input can add a tag, an attribute or a CSS rule.
//
// Pages carry only what they use: the highlight rules only when something was
// highlighted, one ANSI rule per color that appears. Nothing is fetched from
// anywhere else.
package fileview

import (
	"bytes"
	"net/http"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
)

const (
	// MaxHighlightBytes is the most source text highlighted for one page.
	// Beyond it a file is shown as plain numbered lines: highlighting costs up
	// to about 1.5 ms per KB, and multiplies the size several times over.
	MaxHighlightBytes = 512 * 1024
	// MaxRenderBytes is the most of a file any page shows. It matches the
	// machine API's per-file cap; only a push can put a larger file in a
	// canvas. The rest is one link away, in the raw file.
	MaxRenderBytes = 2 * 1024 * 1024
)

// Kind is how a file is shown.
type Kind int

const (
	// Code is text, highlighted when its name maps to a known language.
	Code Kind = iota
	// Log is text whose ANSI escape sequences are interpreted.
	Log
	// Markdown is rendered as a document (by internal/server).
	Markdown
	// Image is shown as an image.
	Image
	// Binary has no text view, only a download link.
	Binary
)

// sniffBytes is how much of a file Classify looks at.
const sniffBytes = 8000

var logName = regexp.MustCompile(`(?i)\.(log|ansi)(\.\d+)?$`)

// Classify decides how to show the file called name whose contents start with
// content.
func Classify(name string, content []byte) Kind {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".svg", ".ico", ".bmp":
		return Image
	}
	if isBinary(content) {
		return Binary
	}
	if IsMarkdown(name) {
		return Markdown
	}
	if logName.MatchString(name) || (bytes.Contains(content, []byte("\x1b[")) && lexerFor(name) == nil) {
		return Log
	}
	return Code
}

// IsMarkdown reports whether name is a markdown file's.
func IsMarkdown(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown":
		return true
	}
	return false
}

// isBinary reports whether content is not worth showing as text: it has a NUL,
// is a recognized binary format, or is more than a tenth control characters
// and invalid UTF-8. (Text in some other single-byte encoding stays under
// that; its unreadable characters are shown as U+FFFD.)
func isBinary(content []byte) bool {
	head := content[:min(len(content), sniffBytes)]
	if bytes.IndexByte(head, 0) >= 0 {
		return true
	}
	if ct := http.DetectContentType(head); !strings.HasPrefix(ct, "text/") && ct != "application/octet-stream" {
		return true
	}
	bad := 0
	for i := 0; i < len(head); {
		r, n := utf8.DecodeRune(head[i:])
		if (r == utf8.RuneError && n == 1) || (r < ' ' && !strings.ContainsRune("\t\n\r\f\b\x1b", r)) {
			bad++
		}
		i += n
	}
	return bad*10 > len(head)
}

// Text prepares raw file bytes for rendering: no byte-order mark, valid UTF-8,
// and "\n" line endings. A browser turns a lone CR into a line break as well,
// so counting it as one here keeps the line numbers in step with the text.
func Text(content []byte) string {
	content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
	s := strings.ToValidUTF8(string(content), "\uFFFD")
	if strings.IndexByte(s, '\r') < 0 {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// lexerFor returns the chroma lexer for a file name, or nil when there is none
// that would highlight anything.
func lexerFor(name string) chroma.Lexer {
	return useful(lexers.Match(path.Base(name)))
}

// useful maps the plaintext lexer to nil: running it only costs time.
func useful(l chroma.Lexer) chroma.Lexer {
	if l == nil || l.Config().Name == "plaintext" {
		return nil
	}
	return chroma.Coalesce(l)
}
