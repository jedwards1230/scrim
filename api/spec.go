// Package api embeds the hand-authored OpenAPI 3.1 specification for the scrim
// hub machine API. It lives at the repo root (not under internal/) so the
// embed directive can reach openapi.yaml in this same directory -- a go:embed
// pattern cannot escape its package directory with "..", so the server package
// under internal/ imports these bytes rather than embedding the file itself.
// The spec is the canonical machine-API reference and is served by a hub at
// GET /api/openapi.yaml (see internal/server).
package api

import (
	"bytes"
	_ "embed"
	"regexp"
	"strings"
)

// OpenAPISpecYAML is the raw bytes of openapi.yaml, embedded at build time. Its
// info.version is the placeholder 0.0.0-dev, never a real release: only
// OpenAPISpecForRelease puts one there.
//
//go:embed openapi.yaml
var OpenAPISpecYAML []byte

// Release tags arrive from the same linker flag in binary and image builds.
// Only numeric release tags are substituted; every other build (unstamped, git
// describe, prerelease) keeps the placeholder.
var releaseVersionPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// OpenAPISpecForRelease returns the specification labeled for the stamped
// release, or the embedded source unchanged when buildVersion is not a release.
// A stamped result is a fresh copy of the whole document, so call it once and
// keep it.
func OpenAPISpecForRelease(buildVersion string) []byte {
	if !releaseVersionPattern.MatchString(buildVersion) {
		return OpenAPISpecYAML
	}

	const prefix = "\n  version: "
	start := bytes.Index(OpenAPISpecYAML, []byte(prefix))
	if start < 0 {
		return OpenAPISpecYAML
	}
	start += len(prefix)
	end := bytes.IndexByte(OpenAPISpecYAML[start:], '\n')
	if end < 0 {
		return OpenAPISpecYAML
	}

	var spec bytes.Buffer
	spec.Write(OpenAPISpecYAML[:start])
	spec.WriteString(strings.TrimPrefix(buildVersion, "v"))
	spec.Write(OpenAPISpecYAML[start+end:])
	return spec.Bytes()
}
