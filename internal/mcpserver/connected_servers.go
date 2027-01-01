package mcpserver

import (
	"context"
	"fmt"
	"net/http"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s *server) handleListConnectedServers(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, apiclient.ConnectedServersResponse, error) {
	var out apiclient.ConnectedServersResponse
	hub, ok := s.backend.(*hubBackend)
	if !ok {
		return errorResult("listing connected servers requires a Scrim hub"), out, nil
	}
	if err := hub.doJSON(ctx, http.MethodGet, "/api/connected-servers", nil, &out); err != nil {
		return errorResult(err.Error()), apiclient.ConnectedServersResponse{}, nil
	}
	return textResult(fmt.Sprintf("%d connected server(s)", len(out.Servers))), out, nil
}
