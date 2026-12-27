package views

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var styleBlock = regexp.MustCompile(`(?s)<style[^>]*>(.*?)</style>`)

// Every committed app is one page that needs nothing else, and doesn't take
// its height from the frame.
func TestBuiltApps(t *testing.T) {
	t.Setenv(DirEnv, "")
	files, err := fs.Glob(embedded, "*.html")
	if err != nil || len(files) == 0 {
		t.Fatalf("no built apps: %v, %v", files, err)
	}
	for _, name := range files {
		t.Run(name, func(t *testing.T) {
			html := HTML(strings.TrimSuffix(name, ".html"))
			if got := regexp.MustCompile(`<(?:script|link|img)[^>]+(?:src|href)=[^>]*>`).FindAllString(html, -1); len(got) > 0 {
				t.Errorf("the page loads %q; a host shows it without anything beside it", got)
			}
			var css strings.Builder
			for _, block := range styleBlock.FindAllStringSubmatch(html, -1) {
				css.WriteString(block[1])
			}
			if css.Len() == 0 {
				t.Fatal("no styles in the page")
			}
			// Rewritten for older browsers, the fallback colors would follow
			// the system's theme instead of the host's.
			if !strings.Contains(css.String(), "light-dark(") || strings.Contains(css.String(), "lightningcss") {
				t.Error("light-dark() did not survive the build (cssTarget in views/build.mjs)")
			}
			// Hosts size the frame to the content, so a height in viewport
			// units stays at whatever the frame started with.
			if got := regexp.MustCompile(`[\d.]+[sld]?v(?:h|b|min|max)\b`).FindAllString(css.String(), -1); len(got) > 0 {
				t.Errorf("styles use viewport heights %q", got)
			}
		})
	}
}

func TestDirOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(DirEnv, "")
	built := HTML("comments")
	t.Setenv(DirEnv, dir)
	if HTML("comments") != built {
		t.Error("a folder without the file must fall back to the built app")
	}
	if err := os.WriteFile(filepath.Join(dir, "comments.html"), []byte("<p>draft</p>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := HTML("comments"); got != "<p>draft</p>" {
		t.Errorf("HTML = %.40q, want the file from %s", got, DirEnv)
	}
}
