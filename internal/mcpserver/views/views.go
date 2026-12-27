// Package views holds the MCP Apps scrim mcp serves: one built, self-contained
// HTML file per app, shown by an MCP Apps host under the tool call it belongs
// to. The files are built from the views/ project at the repo root (see
// views/README.md) and committed, so `go build` never needs npm.
package views

import (
	"embed"
	"os"
	"path/filepath"
)

// MIMEType is what an MCP Apps host requires a resource to be before it shows
// it as an app (RESOURCE_MIME_TYPE in @modelcontextprotocol/ext-apps).
const MIMEType = "text/html;profile=mcp-app"

// DirEnv names the environment variable that points at a folder of built app
// files to serve instead of the embedded ones, for working on views/ without
// rebuilding the binary.
const DirEnv = "SCRIM_VIEWS_DIR"

//go:embed *.html
var embedded embed.FS

// HTML returns the page of the named app: <app>.html in the DirEnv folder when
// that is set and has the file, otherwise the embedded copy. It panics for an
// app that was never built, since names are constants in this module.
func HTML(app string) string {
	name := app + ".html"
	if dir := os.Getenv(DirEnv); dir != "" {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil { //nolint:gosec // an operator-set dev folder and a constant file name
			return string(b)
		}
	}
	b, err := embedded.ReadFile(name)
	if err != nil {
		panic("scrim: no built MCP app " + name)
	}
	return string(b)
}
