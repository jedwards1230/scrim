package mcpserver

import (
	"context"
	"net/http"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvas"
)

func (b *hubBackend) capabilities(ctx context.Context, id string) (canvas.Capabilities, error) {
	var result canvas.Capabilities
	if canvas.ValidateID(id) != nil {
		return result, errInvalidCanvasID
	}
	if err := b.doStorage(ctx, http.MethodGet, "/api/canvases/"+id+"/capabilities", nil, &result, maxFileBytes); err != nil {
		return result, err
	}
	// The hub knows the actor but not this MCP connection's OAuth scopes.
	if scopes, ok := grantedScopesFromContext(ctx); ok && !satisfiesScope(scopes, scopeWrite) {
		for name := range result.Available {
			result.Available[name] = canvas.Access{Write: false}
		}
	}
	return result, nil
}

func (b *hubBackend) handleCanvasCapabilities(ctx context.Context, _ *mcp.CallToolRequest, in listCanvasDataInput) (*mcp.CallToolResult, canvas.Capabilities, error) {
	result, err := b.capabilities(ctx, in.ID)
	if err != nil {
		return errorResult(err.Error()), canvas.Capabilities{}, nil
	}
	return textResult("Current access for this connection; recheck after permissions change."), result, nil
}
