package mcpserver

import (
	"context"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/mcpserver/views"
)

// MCP Apps: a tool can name a ui:// resource, an HTML page that a host with
// MCP Apps support shows under each call to that tool, filled with the call's
// result. A host opens it on EVERY call, so a page belongs on a tool the agent
// calls to show something to a person, not on one it calls to read. Hosts
// without that support ignore the link and use the text result as before.

func appURI(app string) string { return "ui://scrim/" + app }

// appMeta is the _meta of the one tool that opens the app.
func appMeta(app string) mcp.Meta {
	return mcp.Meta{"ui": map[string]any{"resourceUri": appURI(app)}}
}

// registerApp serves the built page of an app (views.HTML), which is the same
// for every caller and holds no canvas data. It gets that only from the tool
// result the host hands it and from the tools it calls as the caller.
func registerApp(srv *mcp.Server, app, title, description string) {
	srv.AddResource(&mcp.Resource{
		Name:        app,
		Title:       title,
		Description: description,
		URI:         appURI(app),
		MIMEType:    views.MIMEType,
	}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI:      appURI(app),
			MIMEType: views.MIMEType,
			Text:     views.HTML(app),
			// No csp: the page loads nothing from any other address.
			Meta: mcp.Meta{"ui": map[string]any{"prefersBorder": true}},
		}}}, nil
	})
}
