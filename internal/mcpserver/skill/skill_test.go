package skill

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// TestFrontmatter pins what clients check: the frontmatter they parse from
// SKILL.md must equal the name and description the server lists.
func TestFrontmatter(t *testing.T) {
	desc, err := json.Marshal(Description)
	if err != nil {
		t.Fatal(err)
	}
	if want := "---\nname: canvas\ndescription: " + string(desc) + "\n---\n"; !strings.HasPrefix(Files[0].Text, want) {
		t.Errorf("SKILL.md doesn't start with\n%s", want)
	}
	// The Agent Skills format caps a description at 1,024 characters.
	if n := len([]rune(Description)); n > 1024 {
		t.Errorf("description is %d characters, want at most 1024", n)
	}
}

// TestReferencesResolve checks that SKILL.md names every reference file, and
// only files that exist.
func TestReferencesResolve(t *testing.T) {
	named := map[string]bool{}
	for _, p := range regexp.MustCompile(`references/[\w-]+\.md`).FindAllString(Files[0].Text, -1) {
		if _, ok := Get(p); !ok {
			t.Errorf("SKILL.md names %s, which isn't embedded", p)
		}
		named[p] = true
	}
	for _, f := range Files[1:] {
		if !named[f.Path] {
			t.Errorf("SKILL.md never names %s", f.Path)
		}
	}
}

func TestMustDescriptionRejectsOtherFrontmatter(t *testing.T) {
	for name, main := range map[string]string{
		"no frontmatter":       "# Title\n",
		"wrong name":           "---\nname: other\ndescription: \"d\"\n---\n",
		"unquoted description": "---\nname: canvas\ndescription: d\n---\n",
		"extra field":          "---\nname: canvas\ndescription: \"d\"\nmodel: x\n---\n",
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("want a panic")
				}
			}()
			mustDescription(main)
		})
	}
}
