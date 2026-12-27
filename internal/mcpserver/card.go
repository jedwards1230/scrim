package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
)

// cardApp is the app show_canvas opens (views/card.html).
const cardApp = "card"

// Hub only: the local daemon doesn't enforce sharing, and its URLs carry its
// capability token.
func registerCardTool(srv *mcp.Server, b *hubBackend) {
	registerApp(srv, cardApp, "Canvas card", "A canvas, who can open it, and sharing it.")
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "show_canvas",
		Description: "Show the user a hub canvas as an interactive card: its title, who can open it, a button to open it and, for its owner, sharing. Use it once when a canvas is ready for the user, or when they ask who can see one. To look up access for your own work use list_grants, which opens nothing. Returns no share-link secret.",
		Annotations: toolAnnotations("show_canvas", "Show canvas card", false, true),
		Meta:        appMeta(cardApp),
	}, b.handleShowCanvas)
}

type showCanvasInput struct {
	ID string `json:"id" jsonschema:"canvas id"`
}

type showCanvasOutput struct {
	ID          string    `json:"id"`
	Title       string    `json:"title,omitempty"`
	Description string    `json:"description,omitempty"`
	URL         string    `json:"url"`
	Icon        string    `json:"icon,omitempty"`
	ModifiedAt  time.Time `json:"modified_at"`
	// AsOf dates the answer: a chat reopened later shows it again.
	AsOf  time.Time `json:"as_of"`
	Owner string    `json:"owner,omitempty"`
	// Enforced is false on a hub without sign-in, where grants change nothing.
	Enforced bool `json:"enforced"`
	IsOwner  bool `json:"is_owner"`
	CanShare bool `json:"can_share"`
	// Grants is absent when the caller may view the canvas but not its sharing
	// list, which is not the same as a canvas shared with nobody.
	Grants *[]grantSummary `json:"grants,omitempty" jsonschema:"who the canvas is shared with; absent when this caller may not see that"`
}

// handleShowCanvas puts together what list and list_grants return for one
// canvas. The hub decides both reads as it does for those tools.
func (b *hubBackend) handleShowCanvas(ctx context.Context, _ *mcp.CallToolRequest, in showCanvasInput) (*mcp.CallToolResult, showCanvasOutput, error) {
	fail := func(err error) (*mcp.CallToolResult, showCanvasOutput, error) {
		return errorResult(err.Error()), showCanvasOutput{}, nil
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
	out := showCanvasOutput{
		AsOf: time.Now().UTC(),
		ID:   c.ID, Title: c.Title, Description: c.Description, URL: c.URL, Icon: c.Icon, ModifiedAt: c.ModifiedAt,
		Owner: c.Owner, Enforced: c.Visibility != nil && c.Visibility.Enforced,
	}

	who := "you; this account may not see who else"
	res, err := b.ListGrants(ctx, in.ID)
	var refused *hubError
	switch {
	case errors.As(err, &refused) && refused.status == http.StatusForbidden:
	case err != nil:
		return fail(err)
	default:
		grants := make([]grantSummary, 0, len(res.Grants))
		public := make([]apiclient.CanvasGrant, 0, len(res.Grants))
		for _, g := range res.Grants {
			grants = append(grants, grantSummary(g))
			public = append(public, apiclient.CanvasGrant{Kind: g.Kind, Target: g.Target})
		}
		out.Owner, out.Grants, out.IsOwner = res.Owner, &grants, res.IsOwner
		// The hub knows the person but not this connection's OAuth scopes.
		scopes, scoped := grantedScopesFromContext(ctx)
		out.CanShare = res.CanShare && (!scoped || satisfiesScope(scopes, scopeWrite))
		who = apiclient.NewVisibility(out.Enforced, res.Owner, public).Summary
	}
	return textResult(fmt.Sprintf("%s %q\nurl: %s\nvisible to: %s", c.ID, c.Title, c.URL, who)), out, nil
}
