package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvas"
)

func registerLabelTool(srv *mcp.Server, b *hubBackend) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "update_canvas_labels",
		Description: "Add or remove labels on a hub canvas and return its current labels. Requires edit access. Use list to discover labels on canvases visible to you, or add a new one by name. Labels are case-sensitive plain text, 1 to 48 characters after trimming, with visible text and no controls or directional formatting. A canvas can have up to 20 labels.",
		Annotations: toolAnnotations("update_canvas_labels", "Update canvas labels", true, true),
	}, b.handleUpdateCanvasLabels)
}

type labelChanges struct {
	Add    []string `json:"add,omitempty" jsonschema:"labels to apply; omit to leave existing labels unchanged except for removals"`
	Remove []string `json:"remove,omitempty" jsonschema:"labels to remove; omit to keep existing labels"`
}

type updateCanvasLabelsInput struct {
	ID string `json:"id" jsonschema:"canvas id"`
	labelChanges
}

type updateCanvasLabelsOutput struct {
	Labels []string `json:"labels"`
}

func (b *hubBackend) handleUpdateCanvasLabels(ctx context.Context, _ *mcp.CallToolRequest, in updateCanvasLabelsInput) (*mcp.CallToolResult, updateCanvasLabelsOutput, error) {
	var out updateCanvasLabelsOutput
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), out, nil
	}
	if err := b.doJSON(ctx, http.MethodPatch, "/api/canvases/"+url.PathEscape(in.ID)+"/labels", in.labelChanges, &out); err != nil {
		return errorResult(err.Error()), updateCanvasLabelsOutput{}, nil
	}
	if out.Labels == nil {
		return errorResult("invalid hub labels response; check list before retrying"), updateCanvasLabelsOutput{}, nil
	}
	return textResult(fmt.Sprintf("%s labels: %q", in.ID, out.Labels)), out, nil
}
