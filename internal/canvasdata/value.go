package canvasdata

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"unicode/utf8"
)

// normalizeValue checks raw strictly and returns its canonical encoding: no
// insignificant whitespace, object keys sorted, strings re-escaped the way
// encoding/json escapes them (so < > & never appear raw). Stored values are
// written by canvas script and read back by other people, so the store keeps
// only documents every JSON parser agrees on:
//
//   - valid UTF-8, with no lone UTF-16 surrogate escapes (\ud800 with no low
//     half after it, or a low half on its own) -- encoding/json would quietly
//     turn those into U+FFFD, and other parsers reject or keep them;
//   - no object with the same key twice -- parsers disagree on which one wins;
//   - no number outside float64's range (1e400) -- parsers disagree on that too;
//   - arrays and objects nested at most MaxValueDepth deep.
//
// A value that fails any of these is ErrInvalidValue.
func normalizeValue(raw []byte) (json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%w: not valid UTF-8", ErrInvalidValue)
	}
	if err := checkSurrogates(raw); err != nil {
		return nil, err
	}
	if err := checkTokens(raw, MaxValueDepth); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, ErrInvalidValue
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, ErrInvalidValue
	}
	return out, nil
}

// checkTokens walks raw's tokens, enforcing one top-level value, nesting at
// most maxDepth deep, unique object keys, and in-range numbers.
func checkTokens(raw []byte, maxDepth int) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	// One frame per open container: whether it is an object, and (for an
	// object) the keys seen and whether the next string is a key.
	type frame struct {
		object  bool
		wantKey bool
		keys    map[string]struct{}
	}
	var stack []*frame
	values := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ErrInvalidValue
		}
		if len(stack) == 0 {
			values++
			if values > 1 {
				return fmt.Errorf("%w: more than one JSON value", ErrInvalidValue)
			}
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if top != nil && top.object && top.wantKey {
			switch t := tok.(type) {
			case string:
				if _, dup := top.keys[t]; dup {
					return fmt.Errorf("%w: duplicate object key", ErrInvalidValue)
				}
				top.keys[t] = struct{}{}
				top.wantKey = false
				continue
			case json.Delim: // the object's closing brace
			default:
				return ErrInvalidValue
			}
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{', '[':
				if len(stack) >= maxDepth {
					return fmt.Errorf("%w: nested deeper than %d levels", ErrInvalidValue, maxDepth)
				}
				stack = append(stack, &frame{object: t == '{', wantKey: t == '{', keys: map[string]struct{}{}})
				continue
			case '}', ']':
				stack = stack[:len(stack)-1]
			}
		case json.Number:
			f, err := strconv.ParseFloat(string(t), 64)
			if err != nil || math.IsInf(f, 0) {
				return fmt.Errorf("%w: number out of range", ErrInvalidValue)
			}
		}
		// A value just ended inside an object: the next token is a key.
		if len(stack) > 0 && stack[len(stack)-1].object {
			stack[len(stack)-1].wantKey = true
		}
	}
	if values != 1 || len(stack) != 0 {
		return ErrInvalidValue
	}
	return nil
}

// checkSurrogates rejects \uXXXX escapes that encode a lone UTF-16 surrogate.
// It only looks inside strings, and only at escapes (raw UTF-8 can't encode a
// surrogate and passed utf8.Valid already).
func checkSurrogates(raw []byte) error {
	lone := fmt.Errorf("%w: lone UTF-16 surrogate in a string", ErrInvalidValue)
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		switch c {
		case '"':
			inString = false
		case '\\':
			if i+1 >= len(raw) {
				return ErrInvalidValue
			}
			if raw[i+1] != 'u' {
				i++ // a one-character escape
				continue
			}
			r, ok := hex4(raw, i+2)
			if !ok {
				return ErrInvalidValue
			}
			i += 5
			switch {
			case r >= 0xD800 && r <= 0xDBFF:
				// A high half must be followed at once by an escaped low half.
				if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
					return lone
				}
				lo, ok := hex4(raw, i+3)
				if !ok || lo < 0xDC00 || lo > 0xDFFF {
					return lone
				}
				i += 6
			case r >= 0xDC00 && r <= 0xDFFF:
				return lone
			}
		}
	}
	return nil
}

// hex4 decodes the four hex digits at raw[at:at+4].
func hex4(raw []byte, at int) (rune, bool) {
	if at+4 > len(raw) {
		return 0, false
	}
	n, err := strconv.ParseUint(string(raw[at:at+4]), 16, 16)
	if err != nil {
		return 0, false
	}
	return rune(uint16(n)), true
}
