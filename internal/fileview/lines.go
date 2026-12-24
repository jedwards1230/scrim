package fileview

import (
	"bytes"
	"strconv"
	"strings"
)

// textEscaper escapes text content. Quotes are left alone: nothing written
// through it lands inside an attribute.
var textEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// lineWriter writes text as HTML, one source line per output line. Numbered,
// each line starts with an empty <a id=L42></a>: the page's CSS draws the
// number from a counter, so it is never part of a selection or a copy, and
// #L42 works without a script. A styled run never spans a line break.
type lineWriter struct {
	buf      bytes.Buffer
	numbered bool
	line     int  // lines started
	open     bool // the current line has been started
}

func (w *lineWriter) begin() {
	if w.open {
		return
	}
	w.open = true
	w.line++
	if w.numbered {
		w.buf.WriteString("<a id=L")
		w.buf.WriteString(strconv.Itoa(w.line))
		w.buf.WriteString("></a>")
	}
}

// write appends s, wrapping each line's part of it in a <span> with the given
// attributes (trusted markup, "" for no span).
func (w *lineWriter) write(attrs, s string) {
	for s != "" {
		part, rest, newline := strings.Cut(s, "\n")
		w.begin()
		if part != "" {
			if attrs != "" {
				w.buf.WriteString("<span " + attrs + ">")
			}
			_, _ = textEscaper.WriteString(&w.buf, part)
			if attrs != "" {
				w.buf.WriteString("</span>")
			}
		}
		if newline {
			w.buf.WriteByte('\n')
			w.open = false
		}
		s = rest
	}
}

// Body is rendered file text: the contents of the page's <pre>.
type Body struct {
	HTML []byte
	// CSS holds the rules HTML's classes need, "" when it uses none.
	CSS string
	// Lines is the number of source lines.
	Lines int
}

func (w *lineWriter) body(css string) Body {
	return Body{HTML: w.buf.Bytes(), CSS: css, Lines: w.line}
}

// Plain renders text as numbered lines with no color.
func Plain(text string) Body {
	w := lineWriter{numbered: true}
	w.write("", text)
	return w.body("")
}
