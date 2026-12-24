package filepost

import (
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

func TestCheckName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"notes.md", true},
		{"Makefile", true},
		{"with space & <b>.log", true},
		{"日本語.md", true},
		{"index.go", true},
		{"", false},
		{".", false},
		{"..", false},
		{".env", false},
		{"a/b.md", false},
		{`a\b.md`, false},
		{"/etc/passwd", false},
		{"a\nb.md", false},
		{"a\x00b", false},
		{"bad\xff.md", false},
		{"index.html", false},
		{"index.md", false},
		{"INDEX.MD", false},
		{strings.Repeat("a", maxNameBytes+1), false},
	}
	for _, tc := range tests {
		if err := CheckName(tc.name); (err == nil) != tc.ok {
			t.Errorf("CheckName(%q) = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func TestIDs(t *testing.T) {
	a := StableID("Build Log.txt", "host\x00/a/Build Log.txt")
	if !strings.HasPrefix(a, "build-log-txt-") {
		t.Errorf("StableID = %q, want a readable prefix", a)
	}
	if again := StableID("Build Log.txt", "host\x00/a/Build Log.txt"); again != a {
		t.Errorf("same source gave %q then %q", a, again)
	}
	if other := StableID("Build Log.txt", "host\x00/b/Build Log.txt"); other == a {
		t.Errorf("a same-named file elsewhere got the same id %q", a)
	}
	n1, err1 := NewID("x.log")
	n2, err2 := NewID("x.log")
	if err1 != nil || err2 != nil || n1 == n2 {
		t.Errorf("NewID gave %q, %q (%v, %v), want two different ids", n1, n2, err1, err2)
	}
	for _, name := range []string{"a.go", "---", "日本語.md", "_x", strings.Repeat("long name ", 40), "<script>.js"} {
		if id := StableID(name, name); canvas.ValidateID(id) != nil {
			t.Errorf("StableID(%q) = %q, not a valid canvas id", name, id)
		}
	}
}

func TestCheckUpdate(t *testing.T) {
	tests := []struct {
		files []string
		ok    bool
	}{
		{nil, true},
		{[]string{"a.md"}, true},
		{[]string{"b.md"}, false},
		{[]string{"sub/a.md"}, false},
		{[]string{"index.html"}, false},
		{[]string{"a.md", "index.html"}, false},
		{[]string{".hidden", "a.md"}, false},
	}
	for _, tc := range tests {
		if err := CheckUpdate("id", "a.md", tc.files); (err == nil) != tc.ok {
			t.Errorf("CheckUpdate(%q) = %v, want ok=%v", tc.files, err, tc.ok)
		}
	}
}
