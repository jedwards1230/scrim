package fileview

import (
	"bytes"
	_ "embed"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"
)

//go:embed assets/page.css
var pageCSS string

//go:embed assets/lines.css
var linesCSS string

//go:embed assets/lines.js
var linesJS string

// CopyJS adds a copy button to each code block of a rendered markdown page. It
// is needed only when the page has one.
//
//go:embed assets/copy.js
var CopyJS string

// CopyCSS styles CopyJS's buttons.
//
//go:embed assets/copy.css
var CopyCSS string

// File describes the file a page is about.
type File struct {
	// Name is the file's base name.
	Name string
	// Size is its size on disk, in bytes.
	Size int64
	// RawURL is where its bytes are, relative to the page.
	RawURL string
	// Notice is an optional sentence above the content.
	Notice string
	// Preview omits controls and scripts from a passive gallery thumbnail.
	Preview bool
}

// RelativeURL returns the URL of a canvas-relative slash path as seen from the
// directory it is relative to. The leading "./" keeps a name like
// "javascript:x" from being read as a scheme.
func RelativeURL(rel string) string {
	segs := strings.Split(rel, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "./" + strings.Join(segs, "/")
}

// LinesPage is the page for a code or log file. wrap is whether long lines
// start out wrapped.
func LinesPage(f File, b Body, wrap bool) []byte {
	checked := ""
	if wrap {
		checked = " checked"
	}
	var p bytes.Buffer
	p.Grow(len(b.HTML) + 4096)
	css := linesCSS + b.CSS
	controls := "<label><input type=checkbox id=w" + checked + ">Wrap</label>"
	if f.Preview {
		controls = ""
		css += "\nbody{width:auto}pre{white-space:pre-wrap;overflow-wrap:anywhere}\n"
	}
	header(&p, f, css, controls)
	// The gutter is as wide as the last line's number.
	fmt.Fprintf(&p, "<pre style=--d:%d>", len(strconv.Itoa(b.Lines)))
	p.Write(b.HTML)
	p.WriteString("</pre>\n")
	if !f.Preview {
		p.WriteString("<script>\n" + linesJS + "</script>\n")
	}
	return p.Bytes()
}

// ImagePage is the page for an image.
func ImagePage(f File) []byte {
	var p bytes.Buffer
	header(&p, f, "", "")
	fmt.Fprintf(&p, "<p><img src=\"%s\" alt=\"%s\"></p>\n", html.EscapeString(f.RawURL), html.EscapeString(f.Name))
	return p.Bytes()
}

// DownloadPage is the page for a file with no text view.
func DownloadPage(f File) []byte {
	var p bytes.Buffer
	header(&p, f, "", "")
	if f.Preview {
		p.WriteString("<p>Open the canvas to download this file.</p>\n")
	} else {
		fmt.Fprintf(&p, "<p>This file can't be shown as text. <a href=\"%s\" download=\"%s\">Download it</a>.</p>\n",
			html.EscapeString(f.RawURL), html.EscapeString(f.Name))
	}
	return p.Bytes()
}

func header(p *bytes.Buffer, f File, css, controls string) {
	name := html.EscapeString(f.Name)
	fmt.Fprintf(p, `<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>%s</title>
<style>
%s%s</style>
<header><b>%s</b><span>%s</span>%s`, name, pageCSS, css, name, FormatSize(f.Size), controls)
	if !f.Preview {
		fmt.Fprintf(p, `<a href="%s">Raw</a>`, html.EscapeString(f.RawURL))
	}
	p.WriteString("</header>\n")
	if f.Notice != "" {
		fmt.Fprintf(p, "<p role=note>%s</p>\n", html.EscapeString(f.Notice))
	}
}

// FormatSize renders a byte count for a person.
func FormatSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}
