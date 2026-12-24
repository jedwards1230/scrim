// Package filepost holds the rules shared by `scrim post` and the MCP post_file
// tool: which file names can be posted, what canvas id a file gets, and which
// existing canvases a post may update. A posted file is an ordinary canvas
// that holds exactly that one file, so everything else (serving, sharing,
// snapshots) is the canvas's.
package filepost

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxNameBytes keeps a name within what filesystems allow for one path
	// component, with room for a temp file's prefix.
	maxNameBytes = 200
	// maxSlugBytes keeps ids readable, and well under canvas.ValidateID's 128.
	maxSlugBytes = 48
	// idHashBytes is the length of an id's suffix before hex encoding.
	idHashBytes = 4
)

// CheckName reports why name cannot be the name of a posted file, or nil. It
// must be a single visible file name, and not an index file: a canvas with an
// index is a page of its own, which a post must never be taken for.
func CheckName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("a file name is required")
	case len(name) > maxNameBytes:
		return fmt.Errorf("file name is %d bytes long; the limit is %d", len(name), maxNameBytes)
	case !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl):
		return fmt.Errorf("file name %q has characters that can't be used", name)
	case strings.ContainsAny(name, `/\`):
		return fmt.Errorf("file name %q must be a plain name, without a directory", name)
	case strings.HasPrefix(name, "."):
		return fmt.Errorf("file name %q starts with a dot, and scrim never serves dotfiles; give it another name", name)
	}
	switch strings.ToLower(name) {
	case "index.html", "index.md":
		return fmt.Errorf("%q is the name of a canvas's own page, not of a posted file; give it another name, or add it to a canvas", name)
	}
	return nil
}

// StableID returns the canvas id for a file that has a place of its own, so
// posting it again updates the same canvas. source identifies that place (the
// host and absolute path); equal names from different places get different ids.
func StableID(name, source string) string {
	sum := sha256.Sum256([]byte(source))
	return slug(name) + "-" + hex.EncodeToString(sum[:idHashBytes])
}

// NewID returns an unused-by-chance canvas id for content with no place of its
// own, such as a pipe: every post is then a new canvas.
func NewID(name string) (string, error) {
	var b [idHashBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating a canvas id: %w", err)
	}
	return slug(name) + "-" + hex.EncodeToString(b[:]), nil
}

// slug turns a file name into the readable part of an id: lowercase ASCII
// letters and digits, with single dashes for everything else.
func slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			dash = b.Len() > 0
			continue
		}
		if b.Len() >= maxSlugBytes {
			break
		}
		if dash {
			b.WriteByte('-')
			dash = false
		}
		b.WriteRune(r)
	}
	if b.Len() == 0 {
		return "file"
	}
	return b.String()
}

// CheckUpdate reports why posting name to the existing canvas id, which holds
// files, would overwrite something else, or nil. The canvas must be empty or
// hold exactly one file, of the same name: only then is it an earlier post of
// this file rather than somebody's canvas.
func CheckUpdate(id, name string, files []string) error {
	if len(files) == 0 || (len(files) == 1 && files[0] == name) {
		return nil
	}
	holds := fmt.Sprintf("%d files", len(files))
	if len(files) == 1 {
		holds = fmt.Sprintf("another file, %q", files[0])
	}
	return fmt.Errorf("canvas %q already exists and holds %s, so posting %q there would overwrite it; pick another id, or remove that canvas first", id, holds, name)
}
