package api

import (
	"bytes"
	"regexp"
	"testing"
)

// placeholderVersion is what the checked-in spec must say. A real version there
// goes stale at the next release, and every build that is not a release would
// serve it as its own; the release version is stamped in at run time instead.
const placeholderVersion = "0.0.0-dev"

func TestCheckedInSpecVersionIsThePlaceholder(t *testing.T) {
	m := regexp.MustCompile(`(?m)^  version: (.*)$`).FindSubmatch(OpenAPISpecYAML)
	if m == nil {
		t.Fatal("openapi.yaml has no info.version line")
	}
	if got := string(m[1]); got != placeholderVersion {
		t.Errorf("openapi.yaml info.version = %q, want %q: releases stamp the real version when the hub serves the spec, so don't set one here", got, placeholderVersion)
	}
}

func TestOpenAPISpecForRelease(t *testing.T) {
	for _, tc := range []struct{ build, want string }{
		{"v9.9.9", "9.9.9"},
		{"9.9.9", "9.9.9"},
		// Not releases: each keeps the placeholder.
		{"", placeholderVersion},
		{"dev", placeholderVersion},
		{"docker", placeholderVersion},
		{"a1b2c3d", placeholderVersion},
		{"v9.9.9-dirty", placeholderVersion},
		{"v9.9.9-4-ga1b2c3d", placeholderVersion},
		{"v9.9.9-rc.1", placeholderVersion},
	} {
		t.Run(tc.build, func(t *testing.T) {
			want := bytes.Replace(OpenAPISpecYAML, []byte("\n  version: "+placeholderVersion+"\n"), []byte("\n  version: "+tc.want+"\n"), 1)
			if !bytes.Contains(want, []byte("\n  version: "+tc.want+"\n")) {
				t.Fatalf("test setup: openapi.yaml has no %q version line to replace", placeholderVersion)
			}
			if !bytes.Equal(OpenAPISpecForRelease(tc.build), want) {
				t.Errorf("OpenAPISpecForRelease(%q) is not the embedded spec with info.version %q", tc.build, tc.want)
			}
		})
	}
}
