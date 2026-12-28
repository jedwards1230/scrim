// Package skill holds the agent skill scrim's MCP server serves: how to build a
// page with scrim and show it to someone. It is embedded, so the guidance always
// matches the tools of the same binary.
//
// SKILL.md's frontmatter has exactly two fields, each on one line: name, and
// description as a double-quoted string that is valid JSON. That is also valid
// YAML, so clients parse it as usual and this package needs no YAML parser.
package skill

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"strings"
)

const (
	// Name is the skill's name, and its directory here and in its URIs.
	Name = "canvas"
	// Main is the file a client loads first.
	Main = "SKILL.md"
	// MIMEType is the type of every file in the skill.
	MIMEType = "text/markdown"
)

//go:embed canvas
var embedded embed.FS

// File is one file of the skill.
type File struct {
	// Path is relative to the skill's directory, as SKILL.md names it.
	Path string
	Text string
}

// URI is the file's MCP resource URI.
func (f File) URI() string { return URI(f.Path) }

// Digest is the file's SHA-256 in the form the MCP Skills extension uses.
func (f File) Digest() string {
	sum := sha256.Sum256([]byte(f.Text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// URI is the MCP resource URI of the skill file at p.
func URI(p string) string { return "skill://" + Name + "/" + p }

// Files is every file of the skill, SKILL.md first.
var Files = mustLoad()

// Description is SKILL.md's description.
var Description = mustDescription(Files[0].Text)

// Get returns the file at p, a path relative to the skill's directory.
func Get(p string) (File, bool) {
	for _, f := range Files {
		if f.Path == p {
			return f, true
		}
	}
	return File{}, false
}

func mustLoad() []File {
	files := make([]File, 1)
	err := fs.WalkDir(embedded, Name, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := embedded.ReadFile(p)
		if err != nil {
			return err
		}
		f := File{Path: strings.TrimPrefix(p, Name+"/"), Text: string(data)}
		if f.Path == Main {
			files[0] = f
		} else {
			files = append(files, f)
		}
		return nil
	})
	if err != nil || files[0].Text == "" {
		panic(fmt.Sprintf("embedded skill: no %s: %v", path.Join(Name, Main), err))
	}
	return files
}

func mustDescription(main string) string {
	head, _, ok := strings.Cut(strings.TrimPrefix(main, "---\n"), "\n---\n")
	name, desc, ok2 := strings.Cut(head, "\n")
	var out string
	if !ok || !ok2 || name != "name: "+Name ||
		json.Unmarshal([]byte(strings.TrimPrefix(desc, "description: ")), &out) != nil || out == "" {
		panic("embedded skill: SKILL.md's frontmatter must be a name line and a double-quoted description line")
	}
	return out
}
