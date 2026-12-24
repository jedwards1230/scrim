package mcpserver

import (
	"context"
	"net/http"

	"github.com/jedwards1230/scrim/internal/pushclient"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Keep HTTP metadata scoped to one synchronous tool call. The shared backend
// must never hold an actor's precondition or another reader's response ETag.
type expectedVersionKey struct{}
type responseVersionKey struct{}

func captureVersion(ctx context.Context, resp *http.Response) {
	if dst, ok := ctx.Value(responseVersionKey{}).(*string); ok {
		*dst = pushclient.Version(resp)
	}
}

// Keep the file in its original text block, without a second structured copy.
func withReadVersion(result *mcp.CallToolResult, version string) *mcp.CallToolResult {
	if version != "" {
		result.Meta = mcp.Meta{"version": version}
		result.Content = append(result.Content, &mcp.TextContent{Text: "version: " + version})
	}
	return result
}

func grantRole(role string) string {
	if role == "" {
		return "viewer"
	}
	return role
}
