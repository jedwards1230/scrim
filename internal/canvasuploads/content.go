package canvasuploads

import (
	"bufio"
	"bytes"
	"errors"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NameType accepts a display filename and optional media type. Content still
// has to pass inspection; the supplied type is never used in a download.
func NameType(name, declared string) (string, error) {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) || strings.TrimSpace(name) != name ||
		strings.ContainsAny(name, `/\:`) || strings.IndexFunc(name, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) >= 0 {
		return "", ErrName
	}
	ext := filepath.Ext(name)
	if ext == name {
		return "", ErrName
	}
	var typ string
	switch strings.ToLower(ext) {
	case ".png":
		typ = "image/png"
	case ".jpg", ".jpeg":
		typ = "image/jpeg"
	case ".pdf":
		typ = "application/pdf"
	case ".csv":
		typ = "text/csv"
	default:
		return "", ErrType
	}
	if declared != "" {
		mt, _, err := mime.ParseMediaType(declared)
		csvAlias := typ == "text/csv" && (mt == "text/plain" || mt == "application/vnd.ms-excel" || mt == "application/csv")
		if err != nil || mt != typ && mt != "application/octet-stream" && !csvAlias {
			return "", ErrType
		}
	}
	return typ, nil
}

func inspect(f *os.File, typ string, size int64) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	switch typ {
	case "image/png":
		if c, err := png.DecodeConfig(f); err == nil && c.Width > 0 && c.Height > 0 {
			return nil
		}
	case "image/jpeg":
		if c, err := jpeg.DecodeConfig(f); err == nil && c.Width > 0 && c.Height > 0 {
			return nil
		}
	case "application/pdf":
		var head [8]byte
		if _, err := f.ReadAt(head[:], 0); err == nil && (bytes.HasPrefix(head[:], []byte("%PDF-1.")) || bytes.HasPrefix(head[:], []byte("%PDF-2."))) &&
			head[7] >= '0' && head[7] <= '9' {
			var tail [1024]byte
			n := min(size, int64(len(tail)))
			if _, err := f.ReadAt(tail[:n], size-n); err == nil && bytes.HasSuffix(bytes.TrimSpace(tail[:n]), []byte("%%EOF")) {
				return nil
			}
		}
	case "text/csv":
		return inspectCSV(f)
	}
	return ErrType
}

// inspectCSV checks UTF-8 and CSV quoting without accumulating rows or fields:
// a 20 MB row of delimiters must not allocate millions of strings. Accept a
// one-column CSV and CRLF, LF, or CR record boundaries.
func inspectCSV(src io.Reader) error {
	const (
		start = iota
		unquoted
		quoted
		endQuote
	)
	r := bufio.NewReader(src)
	if b, err := r.Peek(3); err == nil && bytes.Equal(b, []byte("\ufeff")) {
		_, _ = r.Discard(3)
	}
	state := start
	sawData := false
	for {
		ch, n, err := r.ReadRune()
		if errors.Is(err, io.EOF) {
			if state != quoted && sawData {
				return nil
			}
			return ErrType
		}
		if err != nil {
			return err
		}
		if ch == utf8.RuneError && n == 1 || unicode.IsControl(ch) && ch != '\t' && ch != '\r' && ch != '\n' {
			return ErrType
		}
		if !sawData && !unicode.IsSpace(ch) {
			if ch == '<' {
				return ErrType
			}
			sawData = true
		}
		switch {
		case ch == '"':
			switch state {
			case start, endQuote:
				state = quoted
			case quoted:
				state = endQuote
			default:
				return ErrType
			}
		case state == quoted:
			// Embedded delimiters and newlines are data.
		case ch == ',' || ch == '\r' || ch == '\n':
			state = start
		case state == endQuote:
			return ErrType
		default:
			state = unquoted
		}
	}
}
