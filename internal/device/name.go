package device

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxNameLen bounds a device's name, in bytes.
const MaxNameLen = 100

// CleanName trims a device's name and refuses one that is too long or holds
// characters that could change how the text around it reads: control characters
// (a terminal obeys them) and direction overrides. A device's name is shown on
// the sign-in confirmation page and the Devices page, and printed by the CLI.
func CleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if len(name) > MaxNameLen {
		return "", errors.New("name must be at most 100 bytes")
	}
	bad := func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Bidi_Control, unicode.Zl, unicode.Zp)
	}
	if !utf8.ValidString(name) || strings.ContainsFunc(name, bad) {
		return "", errors.New("name must not contain control or text-direction characters")
	}
	return name, nil
}
