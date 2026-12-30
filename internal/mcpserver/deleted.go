package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
)

// The tools for a hub's Recently deleted. Removing something from it for good is
// left to people: the hub refuses it to every token but the admin's, and there is
// no tool for it.

func registerDeletedTools(srv *mcp.Server, b *hubBackend) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_deleted",
		Description: "List the deleted canvases that can still be restored, newest first: each one's deleted_id, the canvas id and title it had, and until when.",
		Annotations: toolAnnotations("list_deleted", "List deleted canvases", false, true),
	}, b.handleListDeleted)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "restore_deleted",
		Description: "Bring a deleted canvas back with its files, versions, comments, stored data and the people it was shared with. Share links stay off, and everybody is asked about its tools again. If another canvas has its id now this fails; pass new_id, and tell the user about the new address. To undo a change to a canvas that still exists, use revert.",
		Annotations: toolAnnotations("restore_deleted", "Restore deleted canvas", false, false),
	}, b.handleRestoreDeleted)
}

const deletedPath = "/api/deleted-canvases"

type listDeletedOutput struct {
	Deleted []apiclient.DeletedCanvas `json:"deleted"`
}

func (b *hubBackend) handleListDeleted(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listDeletedOutput, error) {
	out := listDeletedOutput{Deleted: []apiclient.DeletedCanvas{}}
	if err := b.doJSON(ctx, http.MethodGet, deletedPath, nil, &out.Deleted); err != nil {
		if he := new(hubError); errors.As(err, &he) && he.status == http.StatusNotFound {
			err = errors.New("this hub's version does not keep deleted canvases")
		}
		return errorResult(err.Error()), listDeletedOutput{Deleted: []apiclient.DeletedCanvas{}}, nil
	}
	if len(out.Deleted) == 0 {
		return textResult("no deleted canvases"), out, nil
	}
	text := ""
	for _, d := range out.Deleted {
		text += fmt.Sprintf("%s\t%s\t%s\trestorable until %s\n", d.DeletedID, d.ID, d.Title, d.RestorableUntil.UTC().Format(time.DateTime+" UTC"))
	}
	return textResult(text), out, nil
}

type restoreDeletedInput struct {
	DeletedID string `json:"deleted_id" jsonschema:"which deleted canvas, by the deleted_id that rm and list_deleted give (required)"`
	NewID     string `json:"new_id,omitempty" jsonschema:"canvas id to restore it under when its own is taken (default: the id it had)"`
}

type restoreDeletedOutput struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

func (b *hubBackend) handleRestoreDeleted(ctx context.Context, _ *mcp.CallToolRequest, in restoreDeletedInput) (*mcp.CallToolResult, restoreDeletedOutput, error) {
	if in.DeletedID == "" {
		return errorResult("deleted_id is required; list_deleted has it"), restoreDeletedOutput{}, nil
	}
	if in.NewID != "" {
		if err := canvas.ValidateID(in.NewID); err != nil {
			return errorResult(err.Error()), restoreDeletedOutput{}, nil
		}
	}
	var wire canvasWire
	if err := b.doJSON(ctx, http.MethodPost, deletedPath+"/"+url.PathEscape(in.DeletedID)+"/restore", map[string]string{"id": in.NewID}, &wire); err != nil {
		return errorResult(err.Error()), restoreDeletedOutput{}, nil
	}
	out := restoreDeletedOutput{ID: wire.ID, URL: linkURL(b.linkBase(), wire.ID)}
	return textResult(fmt.Sprintf("restored %s at %s\nIts share links are off; make a new one if the user wants one.", out.ID, out.URL)), out, nil
}
