package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"unicode/utf8"
)

const maxPageToolArgDepth = 64

var (
	errPageArgsObject = &pageToolRefusal{http.StatusBadRequest, "invalid_request", "a call's arguments must be a JSON object"}
	errPageArgsKey    = &pageToolRefusal{http.StatusBadRequest, "invalid_request", "a call's arguments must not repeat object keys"}
	errPageArgsDepth  = &pageToolRefusal{http.StatusBadRequest, "invalid_request", "a call's arguments are nested too deeply"}
)

// normalizePageToolArgs produces the same unambiguous JSON for the confirmation
// and for dispatch. Keys are decoded before comparing them, and numbers keep
// their original digits rather than passing through floating point.
func normalizePageToolArgs(raw json.RawMessage) (json.RawMessage, error) {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	if len(raw) == 0 || raw[0] != '{' || !utf8.Valid(raw) {
		return nil, errPageArgsObject
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	value, err := readPageToolArg(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errPageArgsObject
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // JSON is sent as data, and the shell displays it in a text node.
	if err := enc.Encode(value); err != nil {
		return nil, errPageArgsObject
	}
	out := buf.Bytes()[:buf.Len()-1] // Encoder adds a newline.
	if len(out) > maxPageToolArgs {
		return nil, errArgsTooLarge
	}
	return out, nil
}

func readPageToolArg(dec *json.Decoder, depth int) (any, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, errPageArgsObject
	}
	kind, composite := token.(json.Delim)
	if !composite {
		return token, nil
	}
	if depth >= maxPageToolArgDepth {
		return nil, errPageArgsDepth
	}
	var value any
	switch kind {
	case '{':
		fields := map[string]any{}
		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return nil, errPageArgsObject
			}
			if _, duplicate := fields[name]; duplicate {
				return nil, errPageArgsKey
			}
			result, err := readPageToolArg(dec, depth+1)
			if err != nil {
				return nil, err
			}
			fields[name] = result
		}
		value = fields
	case '[':
		items := []any{}
		for dec.More() {
			result, err := readPageToolArg(dec, depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, result)
		}
		value = items
	default:
		return nil, errPageArgsObject
	}
	if _, err := dec.Token(); err != nil { // closing delimiter
		return nil, errPageArgsObject
	}
	return value, nil
}
