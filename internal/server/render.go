package server

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/jedwards1230/scrim/internal/fileview"
)

//go:embed assets/skeleton.html
var skeletonTemplate string

// markdown converts GitHub-flavored markdown (tables, task lists,
// strikethrough, bare links) to HTML. html.WithUnsafe lets raw HTML embedded in
// a canvas's markdown pass through: scrim already serves agent-authored HTML
// documents unsanitized (see serveHTML), so stripping raw HTML only inside
// markdown would be an inconsistent, surprising exception rather than a
// meaningful security boundary.
var markdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	goldmark.WithRendererOptions(html.WithUnsafe()),
)

const (
	// proseCSS breaks a word that is wider than the page, such as a long bare
	// link, which would otherwise make the whole page scroll sideways.
	proseCSS = "body{overflow-wrap:break-word}\n"
	tableCSS = `table{display:block;overflow-x:auto;border-collapse:collapse}
th,td{border:1px solid light-dark(#d1d9e0,#3d444d);padding:.3rem .7rem}
`
	taskListCSS = `li:has(>[type=checkbox]){list-style:none}
li>[type=checkbox]{margin:0 .3em 0 -1.4em}
`
)

var markdownCopyScript = []byte("<script>\n" + withoutComments(fileview.CopyJS) + "</script>\n")

// renderMarkdown renders markdown source to an HTML fragment that carries the
// styles and script it needs, and only those: word breaking always, table rules
// when it has a table, highlight rules when a code block was highlighted, the
// copy button when it has a code block at all. ctx bounds the highlighting; a code block it does
// not reach is left plain.
func renderMarkdown(ctx context.Context, source []byte) ([]byte, error) {
	doc := markdown.Parser().Parse(text.NewReader(source))

	var hasTable, hasTask, hasCode bool
	var fenced []*ast.FencedCodeBlock
	err := ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *extast.Table:
			hasTable = true
		case *extast.TaskCheckBox:
			hasTask = true
		case *ast.CodeBlock:
			hasCode = true
		case *ast.FencedCodeBlock:
			hasCode = true
			fenced = append(fenced, n)
		case *ast.Link:
			n.Destination = viewLink(n.Destination)
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return nil, fmt.Errorf("walking markdown: %w", err)
	}

	// Highlighting gets half the time that is left, so a document with a lot of
	// code still comes out as a document, with its last blocks plain.
	hctx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		hctx, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		defer cancel()
	}
	highlighted := highlightFences(hctx, source, fenced)

	var buf bytes.Buffer
	css := proseCSS
	if hasTable {
		css += tableCSS
	}
	if hasTask {
		css += taskListCSS
	}
	if highlighted {
		css += fileview.HighlightCSS
	}
	if hasCode {
		css += fileview.CopyCSS
	}
	buf.WriteString("<style>\n" + css + "</style>\n")
	if err := markdown.Renderer().Render(&buf, source, doc); err != nil {
		return nil, fmt.Errorf("rendering markdown: %w", err)
	}
	if hasCode {
		buf.Write(markdownCopyScript)
	}
	return buf.Bytes(), nil
}

// highlightFences swaps each fenced code block whose language is known for its
// highlighted HTML, up to fileview.MaxHighlightBytes for the whole document,
// and reports whether it swapped any.
func highlightFences(ctx context.Context, source []byte, blocks []*ast.FencedCodeBlock) (any bool) {
	var fences fileview.Fences
	left := fileview.MaxHighlightBytes
	for _, b := range blocks {
		lang := b.Language(source)
		if len(lang) == 0 {
			continue
		}
		code := b.Lines().Value(source)
		if left -= len(code); left < 0 {
			return any
		}
		out, err := fences.Highlight(ctx, string(lang), string(code))
		if ctx.Err() != nil {
			return any
		}
		if err != nil {
			continue
		}
		// A code String is written out verbatim, so this is the block's final
		// HTML; the shape is the one goldmark gives a fenced block.
		node := ast.NewString(fmt.Appendf(nil, "<pre><code class=\"language-%s\">%s</code></pre>\n", util.EscapeHTML(lang), out))
		node.SetCode(true)
		b.Parent().ReplaceChild(b.Parent(), b, node)
		any = true
	}
	return any
}

// viewLink points a relative link to another markdown file at its rendered
// page. Everything else is returned as it is: other sites, absolute paths,
// anchors, other file types, and a link that already has a query.
func viewLink(dest []byte) []byte {
	u, err := url.Parse(string(dest))
	if err != nil || u.IsAbs() || u.Host != "" || u.RawQuery != "" || u.ForceQuery ||
		strings.HasPrefix(u.Path, "/") || !fileview.IsMarkdown(u.Path) {
		return dest
	}
	file, fragment, hasFragment := strings.Cut(string(dest), "#")
	file += "?" + viewParam
	if hasFragment {
		file += "#" + fragment
	}
	return []byte(file)
}

// looksLikeCompleteHTMLDocument reports whether content already contains a
// "<!doctype" or "<html" tag (case-insensitive) at a proper tag boundary,
// meaning it's a deliberately-authored complete HTML document. Such
// documents pass through untouched (aside from reload-script injection)
// rather than being wrapped in scrim's default skeleton -- see
// wrapInSkeleton.
func looksLikeCompleteHTMLDocument(content []byte) bool {
	lower := bytes.ToLower(content)
	return hasBoundedTagPrefix(lower, []byte("<!doctype")) || hasBoundedTagPrefix(lower, []byte("<html"))
}

// hasBoundedTagPrefix reports whether lower contains prefix immediately
// followed by a tag boundary -- whitespace, '>', '/', or the end of
// content -- rather than another character. A bare substring match would
// false-positive on a custom element or longer tag/declaration name that
// merely starts with the same characters, e.g. "<html-widget>" or
// "<htmlx>" both contain "<html" but are not an "<html>" tag; the same
// reasoning applies to a hypothetical "<!doctype-ish>" for consistency.
func hasBoundedTagPrefix(lower, prefix []byte) bool {
	search := lower
	offset := 0
	for {
		i := bytes.Index(search, prefix)
		if i == -1 {
			return false
		}
		end := i + len(prefix)
		if end >= len(search) || isTagBoundaryByte(search[end]) {
			return true
		}
		offset += i + 1
		search = lower[offset:]
	}
}

// isTagBoundaryByte reports whether b can legally follow a tag/declaration
// name in HTML: whitespace, the end of an opening tag ('>'), or the start
// of a self-closing slash ('/').
func isTagBoundaryByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\f', '\v', '>', '/':
		return true
	default:
		return false
	}
}

// wrapInSkeleton embeds fragment (an HTML fragment, or goldmark-rendered
// markdown) into scrim's default presentation skeleton: a minimal CSS
// reset, prefers-color-scheme light/dark theming, and a responsive viewport
// meta tag. The result is a complete HTML document ready for
// injectReloadScript.
func wrapInSkeleton(fragment []byte) []byte {
	return []byte(strings.Replace(skeletonTemplate, "__SCRIM_CONTENT__", string(fragment), 1))
}
