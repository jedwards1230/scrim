package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// versionsApp is the app show_versions opens (views/versions.html).
const versionsApp = "versions"

// maxShownVersions bounds show_versions: a hub never prunes the snapshots
// people take themselves (#45).
const maxShownVersions = 50

// Hub only: it needs a file from a snapshot and a version to restore against,
// and the local daemon serves neither.
func registerVersionsTool(srv *mcp.Server, b *hubBackend) {
	registerApp(srv, versionsApp, "Canvas versions", "A canvas's earlier versions, compared with now, and restoring one.")
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "show_versions",
		Description: "Show the user a hub canvas's earlier versions (its snapshots) in an interactive view, where they can compare one with the page as it is now and restore it. Only people who can edit the canvas see them. Use it when the user wants to look back or undo. For your own work use snaps, read_file with snapshot, and revert, which open nothing.",
		Annotations: toolAnnotations("show_versions", "Show canvas versions", false, true),
		Meta:        appMeta(versionsApp),
	}, b.handleShowVersions)
}

type showVersionsInput struct {
	ID string `json:"id" jsonschema:"canvas id"`
}

type showVersionsOutput struct {
	ID         string    `json:"id"`
	Title      string    `json:"title,omitempty"`
	ModifiedAt time.Time `json:"modified_at"`
	// AsOf dates the answer: a chat reopened later shows it again.
	AsOf    time.Time `json:"as_of"`
	Version string    `json:"version,omitempty" jsonschema:"the live files' version, for revert's expected_version"`
	// File is empty when the canvas has no files now.
	File       string            `json:"file,omitempty" jsonschema:"the canvas's main file, index.html if it has one"`
	FileCount  int               `json:"file_count"`
	Snapshots  []snapshotSummary `json:"snapshots" jsonschema:"newest first, at most 50"`
	Total      int               `json:"total" jsonschema:"how many snapshots there are"`
	CanEdit    bool              `json:"can_edit" jsonschema:"false: this person may not see the snapshots, so none are listed"`
	CanRestore bool              `json:"can_restore"`
}

// handleShowVersions puts together what list, list_files and snaps return for
// one canvas. The hub decides each read as it does for those tools.
func (b *hubBackend) handleShowVersions(ctx context.Context, _ *mcp.CallToolRequest, in showVersionsInput) (*mcp.CallToolResult, showVersionsOutput, error) {
	fail := func(err error) (*mcp.CallToolResult, showVersionsOutput, error) {
		return errorResult(err.Error()), showVersionsOutput{}, nil
	}
	if err := canvas.ValidateID(in.ID); err != nil {
		return fail(err)
	}
	canvases, err := b.List(ctx)
	if err != nil {
		return fail(err)
	}
	i := slices.IndexFunc(canvases, func(c CanvasInfo) bool { return c.ID == in.ID })
	if i < 0 {
		return fail(errors.New("canvas not found: " + in.ID))
	}
	c := canvases[i]
	out := showVersionsOutput{ID: c.ID, Title: c.Title, ModifiedAt: c.ModifiedAt, AsOf: time.Now().UTC(), CanEdit: c.CanEdit, Snapshots: []snapshotSummary{}}
	if !c.CanEdit {
		return textResult("Only people who can edit " + in.ID + " can see its older versions."), out, nil
	}
	// Before the snapshots: a change in between then fails the restore as
	// stale instead of being replaced unseen.
	var version string
	files, err := b.ListFiles(context.WithValue(ctx, responseVersionKey{}, &version), in.ID)
	if err != nil {
		return fail(err)
	}
	snaps, err := b.Snaps(ctx, in.ID)
	if err != nil {
		return fail(err)
	}

	out.Version, out.File, out.FileCount, out.Total = version, mainFile(files), len(files), len(snaps)
	for _, s := range snaps[:min(len(snaps), maxShownVersions)] {
		out.Snapshots = append(out.Snapshots, snapshotSummary{Name: s.Name, Timestamp: s.Timestamp, Label: s.Label, Revision: s.Revision})
	}
	// The hub knows the person but not this connection's OAuth scopes.
	scopes, scoped := grantedScopesFromContext(ctx)
	out.CanRestore = !scoped || satisfiesScope(scopes, scopeWrite)
	return textResult(fmt.Sprintf("%d snapshot(s) for %s", len(snaps), in.ID)), out, nil
}

func mainFile(files []FileEntry) string {
	for _, f := range files {
		if f.Path == "index.html" {
			return f.Path
		}
	}
	if len(files) == 0 {
		return ""
	}
	return files[0].Path
}
