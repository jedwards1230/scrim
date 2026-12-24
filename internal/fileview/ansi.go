package fileview

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ANSI renders text as numbered lines, turning SGR escape sequences (colors,
// bold, underline, ...) into styled spans and dropping every other escape
// sequence and control character. It is one linear pass that keeps no more
// than the current style, whatever it is fed:
//
//   - a sequence cut short, by the end of the text or by a byte that cannot
//     belong to it, is dropped up to that byte and the text goes on there;
//   - a string sequence (an OSC title or hyperlink, a DCS) that is never
//     terminated ends at the end of its line, so it cannot swallow the file.
func ANSI(text string) Body {
	w := lineWriter{numbered: true}
	var st sgr
	used := map[string]bool{}
	attrs := ""
	for i := 0; i < len(text); {
		if text[i] == 0x1b {
			var params string
			var isSGR bool
			i, params, isSGR = skipEscape(text, i)
			if isSGR {
				st.apply(params)
				attrs = st.attrs(used)
			}
			continue
		}
		end := i
		for end < len(text) && !isDropped(text[end]) {
			end++
		}
		w.write(attrs, text[i:end])
		if end < len(text) && text[end] != 0x1b {
			end++ // some other control character: drop it
		}
		i = end
	}
	return w.body(ansiCSS(used))
}

func isDropped(c byte) bool {
	return (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f
}

// skipEscape returns the index just past the escape sequence at text[i] (an
// ESC), and its parameters when it is an SGR sequence.
func skipEscape(text string, i int) (next int, params string, isSGR bool) {
	i++
	if i >= len(text) {
		return i, "", false
	}
	switch text[i] {
	case '[': // CSI: parameters, intermediates, one final byte
		start := i + 1
		j := start
		for j < len(text) && text[j] >= 0x30 && text[j] <= 0x3f {
			j++
		}
		endParams := j
		for j < len(text) && text[j] >= 0x20 && text[j] <= 0x2f {
			j++
		}
		if j >= len(text) || text[j] < 0x40 || text[j] > 0x7e {
			return j, "", false
		}
		return j + 1, text[start:endParams], text[j] == 'm' && j == endParams
	case ']', 'P', 'X', '^', '_': // OSC, DCS, SOS, PM, APC: a string up to ST
		for j := i + 1; j < len(text); j++ {
			switch text[j] {
			case '\n':
				return j, "", false
			case 0x07:
				return j + 1, "", false
			case 0x1b:
				if j+1 < len(text) && text[j+1] == '\\' {
					return j + 2, "", false
				}
				return j, "", false
			}
		}
		return len(text), "", false
	}
	// ESC, intermediates, one final byte.
	for i < len(text) && text[i] >= 0x20 && text[i] <= 0x2f {
		i++
	}
	if i < len(text) && text[i] >= 0x30 && text[i] <= 0x7e {
		i++
	}
	return i, "", false
}

// color is one SGR color: unset, one of the 16 palette entries, or an exact
// RGB value.
type color struct {
	kind byte // 0 unset, 'p' palette, 'r' RGB
	v    uint32
}

// sgr is the current text style.
type sgr struct {
	fg, bg                                     color
	bold, dim, italic, underline, strike, swap bool
}

// apply updates the style from an SGR sequence's parameters. An unknown or
// malformed parameter is ignored.
func (s *sgr) apply(params string) {
	if params != "" && params[0] >= '<' {
		return // a private sequence that merely ends in "m"
	}
	for more := true; more; {
		var p string
		p, params, more = strings.Cut(params, ";")
		// The colon form keeps a color's arguments inside one parameter.
		if head, args, ok := strings.Cut(p, ":"); ok {
			switch head {
			case "38", "48":
				if c, ok := colonColor(args); ok {
					s.setColor(head, c)
				}
			case "4":
				s.underline = args != "0"
			}
			continue
		}
		n := 0
		if p != "" {
			var err error
			if n, err = strconv.Atoi(p); err != nil {
				continue
			}
		}
		switch {
		case n == 0:
			*s = sgr{}
		case n == 1:
			s.bold = true
		case n == 2:
			s.dim = true
		case n == 3:
			s.italic = true
		case n == 4 || n == 21:
			s.underline = true
		case n == 7:
			s.swap = true
		case n == 9:
			s.strike = true
		case n == 22:
			s.bold, s.dim = false, false
		case n == 23:
			s.italic = false
		case n == 24:
			s.underline = false
		case n == 27:
			s.swap = false
		case n == 29:
			s.strike = false
		case n >= 30 && n <= 37:
			s.fg = palette(n - 30)
		case n >= 40 && n <= 47:
			s.bg = palette(n - 40)
		case n >= 90 && n <= 97:
			s.fg = palette(n - 82)
		case n >= 100 && n <= 107:
			s.bg = palette(n - 92)
		case n == 39:
			s.fg = color{}
		case n == 49:
			s.bg = color{}
		case n == 38 || n == 48 || n == 58:
			// The semicolon form spreads the arguments over the parameters
			// that follow, so they are consumed even for 58 (the underline
			// color), which is not shown.
			var mode string
			mode, params, more = strings.Cut(params, ";")
			want := map[string]int{"5": 1, "2": 3}[mode]
			args := make([]string, 0, 3)
			for len(args) < want && more {
				var a string
				a, params, more = strings.Cut(params, ";")
				args = append(args, a)
			}
			if c, ok := extColor(mode, args); ok {
				s.setColor(p, c)
			}
		}
	}
}

func (s *sgr) setColor(which string, c color) {
	switch which {
	case "38":
		s.fg = c
	case "48":
		s.bg = c
	}
}

// colonColor parses "5:n", "2:r:g:b" and "2:colorspace:r:g:b".
func colonColor(args string) (color, bool) {
	parts := strings.SplitN(args, ":", 8)
	rest := parts[1:]
	if parts[0] == "2" && len(rest) > 3 {
		rest = rest[1:4]
	}
	return extColor(parts[0], rest)
}

// extColor builds the color of a 256-color ("5", index) or RGB ("2", r g b)
// parameter list.
func extColor(mode string, args []string) (color, bool) {
	var v [3]uint32
	if len(args) > len(v) {
		return color{}, false
	}
	for i, a := range args {
		if a == "" {
			continue
		}
		n, err := strconv.ParseUint(a, 10, 8)
		if err != nil {
			return color{}, false
		}
		v[i] = uint32(n)
	}
	switch {
	case mode == "2" && len(args) == 3:
		return color{'r', v[0]<<16 | v[1]<<8 | v[2]}, true
	case mode == "5" && len(args) == 1:
		return color256(v[0]), true
	}
	return color{}, false
}

// palette is one of the 16 basic colors. Callers have already bounded n to 0-15.
func palette(n int) color {
	return color{'p', uint32(n)} // #nosec G115 -- 0-15, see above
}

// color256 maps an xterm 256-color index: 16 palette entries, a 6x6x6 cube and
// a 24-step gray ramp.
func color256(n uint32) color {
	switch {
	case n < 16:
		return color{'p', n}
	case n < 232:
		n -= 16
		level := func(i uint32) uint32 {
			if i == 0 {
				return 0
			}
			return 55 + 40*i
		}
		return color{'r', level(n/36)<<16 | level(n/6%6)<<8 | level(n%6)}
	default:
		g := 8 + 10*(n-232)
		return color{'r', g<<16 | g<<8 | g}
	}
}

// attrs returns the span attributes for the style, recording the classes it
// uses. Every value in it is built from numbers, never copied from the text.
func (s *sgr) attrs(used map[string]bool) string {
	var classes, vars []string
	add := func(c string) {
		classes = append(classes, c)
		used[c] = true
	}
	fg, bg := s.fg, s.bg
	if s.swap {
		fg, bg = bg, fg
		if bg.kind == 0 {
			add("v")
		}
	}
	switch fg.kind {
	case 'p':
		add("f" + strconv.Itoa(int(fg.v)))
	case 'r':
		add("fx")
		vars = append(vars, fmt.Sprintf("--f:#%06x", fg.v))
	}
	switch bg.kind {
	case 'p':
		add("b" + strconv.Itoa(int(bg.v)))
	case 'r':
		add("bx")
		vars = append(vars, fmt.Sprintf("--b:#%06x", bg.v))
	}
	for _, a := range []struct {
		on    bool
		class string
	}{{s.bold, "bo"}, {s.dim, "di"}, {s.italic, "it"}, {s.underline, "un"}, {s.strike, "st"}} {
		if a.on {
			add(a.class)
		}
	}
	if len(classes) == 0 {
		return ""
	}
	out := `class="` + strings.Join(classes, " ") + `"`
	if len(vars) > 0 {
		out += ` style="` + strings.Join(vars, ";") + `"`
	}
	return out
}

// ansiPalette is the 16 terminal colors as "light,dark" pairs, chosen to read
// on the page's own background rather than on a black terminal: "white" is the
// strongest text color in either scheme.
var ansiPalette = [16]string{
	"#24292f,#8b949e", "#cf222e,#ff7b72", "#116329,#3fb950", "#7d4e00,#d29922",
	"#0969da,#58a6ff", "#8250df,#bc8cff", "#1b7c83,#39c5cf", "#59636e,#b1bac4",
	"#57606a,#8b949e", "#a40e26,#ffa198", "#1a7f37,#56d364", "#633c01,#e3b341",
	"#0550ae,#79c0ff", "#6639ba,#d2a8ff", "#136061,#56d4dd", "#1f2328,#ffffff",
}

var ansiRules = map[string]string{
	// An exact color is pulled toward the readable end of the scheme, since
	// it was picked for someone's terminal.
	"fx": "color:light-dark(color-mix(in srgb,var(--f) 60%,#000),color-mix(in srgb,var(--f) 75%,#fff))",
	"bx": "background:color-mix(in srgb,var(--b) 25%,transparent)",
	"v":  "color:light-dark(#fff,#121212);background:light-dark(#1f2328,#e8e8e8)",
	"bo": "font-weight:700",
	"di": "opacity:.7",
	"it": "font-style:italic",
	"un": "text-decoration:underline",
	"st": "text-decoration:line-through",
}

// ansiCSS returns the rules for the classes in used, and no others.
// Backgrounds are tints, so any text color stays readable on them.
func ansiCSS(used map[string]bool) string {
	names := make([]string, 0, len(used))
	for c := range used {
		names = append(names, c)
	}
	slices.Sort(names)
	var b strings.Builder
	for _, c := range names {
		rule, ok := ansiRules[c]
		if !ok {
			n, err := strconv.Atoi(c[1:])
			if err != nil {
				continue
			}
			pair := "light-dark(" + ansiPalette[n] + ")"
			if c[0] == 'f' {
				rule = "color:" + pair
			} else {
				rule = "background:color-mix(in srgb," + pair + " 25%,transparent)"
			}
		}
		b.WriteString("." + c + "{" + rule + "}\n")
	}
	return b.String()
}
