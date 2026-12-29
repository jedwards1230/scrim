package device

import (
	"strings"
	"testing"
)

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"  laptop scrim cli ": "laptop scrim cli",
		"Zoë\u2019s MacBook \u2014 \U0001F468\u200D\U0001F4BB": "Zoë\u2019s MacBook \u2014 \U0001F468\u200D\U0001F4BB",
		"":                       "",
		strings.Repeat("a", 100): strings.Repeat("a", 100),
	} {
		if got, err := CleanName(in); got != want || err != nil {
			t.Errorf("CleanName(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"a\x1b[2Jb", "a\nb", "a\x00", "a\u202eb", "a\u2066b", "a\u2028b", "a\xffb", strings.Repeat("a", 101)} {
		if got, err := CleanName(in); err == nil {
			t.Errorf("CleanName(%q) = %q, want an error", in, got)
		}
	}
}
