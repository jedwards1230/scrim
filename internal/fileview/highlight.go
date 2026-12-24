package fileview

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
)

// HighlightCSS styles the token classes. It is needed only on a page where
// something was highlighted.
//
//go:embed assets/highlight.css
var HighlightCSS string

// ErrNoLexer reports that no language matches, so there is nothing to
// highlight and the text should be shown plain.
var ErrNoLexer = errors.New("fileview: no lexer for this language")

// HighlightFile renders text as numbered, highlighted lines, choosing the
// language from the file name. It stops with ctx's error once ctx is done,
// checked between tokens: a single regular-expression match can outlive ctx by
// chroma's own per-match timeout (250 ms, per rule tried).
func HighlightFile(ctx context.Context, name, text string) (Body, error) {
	w := lineWriter{numbered: true}
	if err := highlight(ctx, &w, lexerFor(name), text); err != nil {
		return Body{}, err
	}
	return w.body(HighlightCSS), nil
}

// Fences highlights the fenced code blocks of one markdown document. It
// remembers languages, because looking one up walks every lexer's file
// patterns.
type Fences struct {
	known map[string]chroma.Lexer
}

// Highlight returns text highlighted as lang, without line numbers, ready to
// go inside <pre><code>. See HighlightFile for ctx.
func (f *Fences) Highlight(ctx context.Context, lang, text string) ([]byte, error) {
	l, ok := f.known[lang]
	if !ok {
		l = useful(lexers.Get(lang))
		if f.known == nil {
			f.known = map[string]chroma.Lexer{}
		}
		f.known[lang] = l
	}
	var w lineWriter
	if err := highlight(ctx, &w, l, text); err != nil {
		return nil, err
	}
	return w.buf.Bytes(), nil
}

func highlight(ctx context.Context, w *lineWriter, l chroma.Lexer, text string) (err error) {
	if l == nil {
		return ErrNoLexer
	}
	// A lexer panics on a broken rule rather than returning an error. That is
	// chroma's bug, not a reason to fail the page.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("fileview: lexer panicked: %v", r)
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	next, err := l.Tokenise(&chroma.TokeniseOptions{State: "root"}, text)
	if err != nil {
		return fmt.Errorf("fileview: highlighting: %w", err)
	}
	for t := next(); t != chroma.EOF; t = next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		attrs := ""
		if c := tokenClass(t.Type); c != "" {
			attrs = "class=" + c
		}
		w.write(attrs, t.Value)
	}
	return nil
}

// tokenClass folds chroma's ~90 token types into the few classes
// assets/highlight.css styles. Plain names, operators and punctuation get
// none, which is what keeps the page small: most tokens need no tag at all.
func tokenClass(t chroma.TokenType) string {
	switch t {
	case chroma.KeywordType, chroma.NameClass, chroma.NameException, chroma.NameBuiltin, chroma.NameBuiltinPseudo:
		return "t"
	case chroma.KeywordConstant, chroma.NameConstant, chroma.LiteralDate:
		return "n"
	case chroma.NameTag, chroma.OperatorWord, chroma.OperatorReserved, chroma.NameKeyword, chroma.GenericHeading, chroma.GenericSubheading:
		return "k"
	case chroma.NameAttribute, chroma.NameDecorator, chroma.NameProperty:
		return "f"
	case chroma.GenericInserted:
		return "i"
	case chroma.GenericDeleted:
		return "d"
	}
	switch {
	case t.InCategory(chroma.Keyword):
		return "k"
	case t.InCategory(chroma.Comment):
		return "c"
	case t.InSubCategory(chroma.NameFunction):
		return "f"
	case t.InSubCategory(chroma.LiteralString):
		return "s"
	case t.InSubCategory(chroma.LiteralNumber):
		return "n"
	}
	return ""
}
