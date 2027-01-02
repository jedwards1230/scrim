// Package mcpserver exposes scrim's CLI surface as MCP tools over stdio
// (default) or streamable-HTTP, in either of two modes:
//
//   - LOCAL mode (default): tools drive the local scrim daemon and on-disk
//     canvas directory via the SAME primitives the matching CLI verb calls
//     (config/daemon/apiclient/canvas/snapshot/pushclient).
//   - HUB mode (`scrim mcp --hub URL`): tools drive a remote hub's
//     bearer-authenticated machine API over HTTP (internal/server's hub mode),
//     so a remotely-hosted scrim mcp can author canvas content over the wire
//     with no shared disk.
//
// The two modes are unified behind the unexported backend interface; the tool
// handlers are transport-agnostic. The tool surface is self-describing per
// mode: read_file/write_file/post_file (inline content) and edit_file (server-side
// exact-string replacement) exist in both, `path` (a server-local directory
// lookup) is local-only, and the canvas-storage tools (storage.go:
// list/get/set/delete_canvas_data, a canvas's shared data) are hub-only.
//
// Invariants this package upholds:
//   - On the stdio transport stdout is the MCP protocol channel: nothing here
//     ever writes to stdout except through the MCP SDK. Diagnostics go to
//     stderr only.
//   - No tool ever launches a browser or execs open/xdg-open. The `link` tool
//     returns URLs as DATA; it is the print-only sibling of `scrim link`, and
//     this package deliberately does not import internal/openurl.
//   - Canvas URLs, canvas content, and capability/push tokens are never logged.
package mcpserver

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/daemon"
	"github.com/jedwards1230/scrim/internal/fileedit"
	"github.com/jedwards1230/scrim/internal/filepost"
	"github.com/jedwards1230/scrim/internal/gzipx"
	"github.com/jedwards1230/scrim/internal/pushclient"
	"github.com/jedwards1230/scrim/internal/snapshot"
	"github.com/jedwards1230/scrim/internal/state"
)

// HubTarget selects hub mode for a scrim MCP server: the remote hub's base URL
// and its push token (the machine-API bearer credential). A nil *HubTarget
// selects local mode.
//
// BaseURL is the API endpoint every machine-API call is made against.
// PublicBaseURL is optional and consumed ONLY when building the view URLs
// returned to callers: set it when the API endpoint isn't browser-reachable
// (e.g. an in-cluster address behind a public ingress). Empty means links are
// built from BaseURL.
//
// Attestor marks Token as the hub's attestor credential (#190) rather than a
// push or device token: a bearer whose only power is to speak for the person
// in the X-Scrim-Actor-* headers. It pairs with OAuth: the backend refuses,
// locally, an attestor call that carries no verified actor (there is nobody
// for it to speak for) and an actor on any other token (which speaks for its
// own owner).
type HubTarget struct {
	BaseURL       string
	PublicBaseURL string
	Token         string
	Attestor      bool
}

// server holds the backend every tool handler delegates to, the resolved
// config that path (local-only) and push (both modes, reads local disk) need, the scrim version
// reported in the MCP handshake, and whether this is a local-mode server (which
// tools are registered depends on it).
type server struct {
	backend backend
	cfg     config.Config
	ver     string
	local   bool
	// hubLinkBase is the browser-facing hub base (hub mode only; empty in
	// local mode), used to point an ownership warning at the hub's /tokens
	// page. hubAPIBase is the --hub API base it corresponds to, so the push
	// tool can tell whether its `to` names this same hub.
	hubLinkBase string
	hubAPIBase  string
	// data is the canvas-storage backend (storage.go): the backend itself when
	// it implements canvasDataBackend (hub mode), else nil -- and then the
	// storage tools are not registered at all.
	data canvasDataBackend
	// login is StdioOptions.Login, nil on HTTP.
	login func(to string) (hub, token string, err error)
}

// resolveDaemon returns an apiclient plus the daemon state for cfg. When
// selfStart is true it self-starts a daemon if none is healthy (daemon.Ensure,
// the same seam the daemon-backed CLI verbs use) and running is always true on
// a nil error; when false it only probes for an already-healthy daemon
// (daemon.TryLoadHealthy) and reports running=false without starting anything.
//
// It is a package-level variable purely so tests can override it with an
// httptest-backed client + synthetic state, exercising the daemon-backed
// localBackend methods without spawning a real detached daemon process.
var resolveDaemon = func(cfg config.Config, selfStart bool) (client *apiclient.Client, st *state.State, running bool, err error) {
	if selfStart {
		st, err = daemon.Ensure(cfg)
		if err != nil {
			return nil, nil, false, err
		}
	} else {
		var ok bool
		st, ok = daemon.TryLoadHealthy(cfg)
		if !ok {
			return nil, nil, false, nil
		}
	}
	client = apiclient.NewWithToken(fmt.Sprintf("http://%s:%d", st.Host, st.Port), st.Token)
	return client, st, true, nil
}

// NewServer builds the scrim MCP server for cfg. hub selects the backend: nil
// = local mode (localBackend), non-nil = hub mode (hubBackend). A blank ver is
// reported as "dev" in the implementation handshake.
func NewServer(cfg config.Config, ver string, hub *HubTarget) *mcp.Server {
	srv, _ := newServerWithBackend(cfg, ver, hub, nil)
	return srv
}

// newServerWithBackend is NewServer plus the backend the server drives. The
// streamable-HTTP transport needs that handle: in hub mode it registers a
// newly-authenticated agent connection through the SAME hubBackend the tools
// use (agentreg.go), so the registration carries identical bearer + actor
// headers and no second HTTP client is constructed.
func newServerWithBackend(cfg config.Config, ver string, hub *HubTarget, login func(string) (string, string, error)) (*mcp.Server, backend) {
	if ver == "" {
		ver = "dev"
	}
	if hub != nil {
		b := newHubBackend(hub.BaseURL, hub.PublicBaseURL, hub.Token)
		b.attestor = hub.Attestor
		return newServer(b, cfg, ver, false, login), b
	}
	b := newLocalBackend(cfg)
	return newServer(b, cfg, ver, true, login), b
}

// boolPtr returns a pointer to v. ToolAnnotations.DestructiveHint and
// OpenWorldHint are *bool that the MCP spec defaults to true when nil, so
// communicating false requires an explicit pointer rather than a bare false
// value.
func boolPtr(v bool) *bool { return &v }

// toolAnnotations builds the ToolAnnotations for tool name: ReadOnlyHint is
// derived directly from toolScopes (oauth.go) — the SAME map that gates
// scrim:read/scrim:write auth scopes — so the advertised annotation and the
// enforced scope can never drift (see TestToolAnnotationsMatchScopes).
// OpenWorldHint is always an explicit &false: scrim operates on a closed
// canvas store, never an open external world. destructive/idempotent are
// meaningful only for write tools (ReadOnlyHint==false) per the MCP spec, but
// are set uniformly here for a single code path.
func toolAnnotations(name, title string, destructive, idempotent bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    toolScopes[name] == scopeRead,
		DestructiveHint: boolPtr(destructive),
		IdempotentHint:  idempotent,
		OpenWorldHint:   boolPtr(false),
	}
}

// newServer registers the tool set against b. local decides whether the
// local-only `path` tool is registered: in hub mode a server-local path is
// meaningless to a remote client, so the tool is simply absent and the surface
// is self-describing.
func newServer(b backend, cfg config.Config, ver string, local bool, login func(string) (string, string, error)) *mcp.Server {
	s := &server{backend: b, cfg: cfg, ver: ver, local: local, login: login}
	if hb, ok := b.(*hubBackend); ok {
		s.hubLinkBase = hb.linkBase()
		s.hubAPIBase = hb.baseURL
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "scrim", Version: ver}, serverOptions(local))
	if err := registerSkill(srv); err != nil {
		// Only a method name the SDK already defines gets here.
		panic(err)
	}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "add",
		Description: "Register a canvas. If you haven't read scrim's guide this session, call guide first. Returns its view URL. In local mode self-starts the scrim daemon; in hub mode creates it on the remote hub and reports its owner and who can see it -- the hub token this server holds decides the owner, and a canvas owned by the hub admin token is invisible to every signed-in person (the result then carries a warning to relay to the human).",
		Annotations: toolAnnotations("add", "Add canvas", false, true),
	}, s.handleAdd)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list",
		Description: "List registered canvases. On a hub this lists only canvases visible to this connection, with their applied labels. Reuse labels from this list; there is no separate label catalog.",
		Annotations: toolAnnotations("list", "List canvases", false, true),
	}, s.handleList)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_connected_servers",
		Description: "List MCP servers available to your Scrim account and the names of their tools, except blocked ones. Use the returned server and tool names when authoring canvas tool requests. Does not call the servers or expose credentials. Requires a Scrim hub and your own device token or agent sign-in.",
		Annotations: toolAnnotations("list_connected_servers", "List connected servers", false, true),
	}, s.handleListConnectedServers)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "link",
		Description: "Return the view URL for a canvas, or the dashboard URL when no id is given. URLs are returned as data — this never launches a browser.",
		Annotations: toolAnnotations("link", "Get canvas URL", false, true),
	}, s.handleLink)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "rm",
		Description: "Remove a canvas. On a hub that keeps deleted canvases the result says until when it can be restored, and restore_deleted brings it back; anywhere else it is gone for good.",
		Annotations: toolAnnotations("rm", "Remove canvas", true, false),
	}, s.handleRm)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "snap",
		Description: "Snapshot a canvas's current contents.",
		Annotations: toolAnnotations("snap", "Snapshot canvas", false, false),
	}, s.handleSnap)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "snaps",
		Description: "List a canvas's snapshots, newest first. Authorized hub editors also see revision metadata on automatic undo points. Revert by name to restore the files BEFORE that change.",
		Annotations: toolAnnotations("snaps", "List snapshots", false, true),
	}, s.handleSnaps)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "revert",
		Description: "Restore a canvas from a snapshot (latest by default), taking a safety snapshot of the current contents first.",
		Annotations: toolAnnotations("revert", "Revert canvas", true, false),
	}, s.handleRevert)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "copy_canvas",
		Description: "Duplicate a canvas into a new one server-side (no file bytes round-trip through the client). Fails if the destination exists unless overwrite is set, which snapshots the destination first.",
		Annotations: toolAnnotations("copy_canvas", "Copy canvas", false, false),
	}, s.handleCopyCanvas)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "status",
		Description: "Report scrim daemon/hub status.",
		Annotations: toolAnnotations("status", "Scrim status", false, true),
	}, s.handleStatus)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_files",
		Description: "List every file in a canvas as canvas-relative paths with size and modification time — the way to discover what a canvas contains before reading or editing it. Returns no file content.",
		Annotations: toolAnnotations("list_files", "List canvas files", false, true),
	}, s.handleListFiles)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "read_file",
		Description: "Read one file from a canvas and return its content inline as text. The file must be UTF-8 text and at most ~2 MiB. Pass encoding=\"gzip+base64\" to receive larger or binary files gzip-compressed then base64-encoded instead: the result is then a size summary followed by a second text block holding the encoded content. On a hub, snapshot reads the file as it was in one of the canvas's snapshots, for people who can edit the canvas.",
		Annotations: toolAnnotations("read_file", "Read canvas file", false, true),
	}, s.handleReadFile)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "write_file",
		Description: "Write one file into an existing canvas from inline text content (create the canvas first with add). Content is capped at ~2 MiB. Pass encoding=\"gzip+base64\" to send content gzip-compressed then base64-encoded (the cap applies to the decoded bytes) — worthwhile for large HTML/JS.",
		Annotations: toolAnnotations("write_file", "Write canvas file", false, true),
	}, s.handleWriteFile)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "edit_file",
		Description: "Replace an exact string in one canvas file server-side — the token-efficient alternative to write_file for changing an existing file (tokens scale with the diff, not the file). old_string must occur exactly once unless replace_all is set. Pass an edits array to apply many replacements in one transactional call (all-or-nothing: any failing edit leaves the file untouched); edits is mutually exclusive with the single old_string/new_string fields.",
		Annotations: toolAnnotations("edit_file", "Edit canvas file", false, false),
	}, s.handleEditFile)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "post_file",
		Description: "Post one markdown, source code or log file from inline text content. If you haven't read scrim's guide this session, call guide first. Returns its URL, which opens as a rendered page: markdown as a document, code highlighted with line numbers, a log with its ANSI colors. Use it to show someone a file; to build a page of your own, use add and write_file. The file gets a canvas to itself, so sharing, live reload and snapshots work as for any canvas. Without an id every call makes a new canvas; pass the returned id, with the same name, to update that page in place. An id whose canvas holds anything else is refused, and on a hub so is one you can only view, or one shared for editing without expected_version. Content is capped at ~2 MiB.",
		Annotations: toolAnnotations("post_file", "Post file", false, false),
	}, s.handlePostFile)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "share_canvas",
		Description: "Share a canvas with another principal. target_kind is user (share to one email in target), group (share to a group name in target), everyone (any authenticated viewer), or link (mint an unguessable share URL — the secret is returned ONCE, append it as ?k=<secret>). Viewer reads, commenter can also give feedback, and editor can also edit content, take snapshots and manage feedback. On a hub, contributor and editor grants to named users or groups let signed-in recipients write shared records and uploads. Contributor does not let them edit the canvas or manage feedback. Only owners and admins manage grants. Links are viewer only. In hub mode the hub enforces ownership: you may share a canvas the token's owner owns, to any target they could, and it surfaces an actionable rejection otherwise. In local mode viewer/commenter/editor grants to users, groups or everyone are recorded but NOT enforced (the local daemon never reads them); link and contributor grants are not available.",
		Annotations: toolAnnotations("share_canvas", "Share canvas", false, true),
	}, s.handleShareCanvas)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_grants",
		Description: "List a canvas's owner and current sharing grants (who it is shared with). Never returns share-link secrets or their hashes — only each grant's role, kind, target, and public link id.",
		Annotations: toolAnnotations("list_grants", "List canvas grants", false, true),
	}, s.handleListGrants)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "unshare_canvas",
		Description: "Remove a sharing grant from a canvas, named by `grant` as list_grants reports it: a link_id (revokes that share link), a user's email, a group name, or the literal everyone. Pass target_kind too, so a group that shares its name with another grant is never removed by mistake. A revoked link stops working and cannot be restored. To rotate a share link, mint a new one with share_canvas, hand it over, then remove the old link_id here. In hub mode only the owner or an admin may do this.",
		Annotations: toolAnnotations("unshare_canvas", "Unshare canvas", true, true),
	}, s.handleUnshareCanvas)

	// The canvas-storage tools exist only where there is a store: a backend
	// implementing canvasDataBackend (hubBackend). The local daemon has none,
	// so in local mode they are simply absent, like `path` in hub mode.
	if remote, ok := b.(*hubBackend); ok {
		registerCommentTools(srv, remote)
		registerLabelTool(srv, remote)
		registerCardTool(srv, remote)
		registerVersionsTool(srv, remote)
		registerDeletedTools(srv, remote)
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "canvas_capabilities",
			Description: "Discover which optional features this connection can read on a hub canvas. write indicates shared storage changes or posting comments, not permission to edit files or manage access.",
			Annotations: toolAnnotations("canvas_capabilities", "Check canvas capabilities", false, true),
		}, remote.handleCanvasCapabilities)
	}
	if db, ok := b.(canvasDataBackend); ok {
		s.data = db
		registerDataTools(srv, s)
	}

	// push moves a whole canvas from LOCAL DISK to an external hub, reading the
	// canvas straight off that disk — unchanged from single-mode. "Local" here
	// describes the source, not the registration: push always operates on the
	// mcp process's own --dir, independent of the backend, and is registered in
	// both modes, except on a shared server for a hub (newHTTPHandlerWith takes it
	// out). `path` just below is registered in local mode only.
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "push",
		Description: "Pack a canvas from the MACHINE RUNNING THIS MCP SERVER's own disk (its --dir) and push it once to a hub. It sources from the MCP server's filesystem — NOT the calling agent's machine and NOT the hub — so it's only useful when scrim mcp runs where the canvas files live. With a shared server, author canvas content with write_file/edit_file instead. Never launches a browser.",
		Annotations: toolAnnotations("push", "Push canvas", false, false),
	}, s.handlePush)

	// path is a server-local directory lookup — meaningless to a remote hub
	// client, so it's registered in local mode only.
	if local {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "path",
			Description: "Return the on-disk directory for a canvas. Pure local filesystem lookup — does not talk to or start the daemon. Local mode only.",
			Annotations: toolAnnotations("path", "Canvas directory path", false, true),
		}, s.handlePath)
	}

	return srv
}

// Serve builds the scrim MCP server and runs it on the stdio transport,
// blocking until ctx is cancelled or stdin closes. It prints nothing: stdout
// carries the MCP protocol.
func Serve(ctx context.Context, cfg config.Config, ver string, hub *HubTarget, opts StdioOptions) error {
	return newStdioServer(cfg, ver, hub, opts).Run(ctx, &mcp.StdioTransport{})
}

// StdioOptions is what a stdio server takes from the person running it.
type StdioOptions struct {
	// Login finds the person's stored login for a hub URL, or for the only hub
	// they are logged in to when it is empty. The push tool uses it when a call
	// has no token.
	Login func(to string) (hub, token string, err error)
	// Unavailable, when set, is the error every tool except guide returns.
	Unavailable string
}

func newStdioServer(cfg config.Config, ver string, hub *HubTarget, opts StdioOptions) *mcp.Server {
	srv, _ := newServerWithBackend(cfg, ver, hub, opts.Login)
	if opts.Unavailable != "" {
		srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok && p.Name != "guide" {
					return errorResult(opts.Unavailable), nil
				}
				return next(ctx, method, req)
			}
		})
	}
	return srv
}

// ── tool: add ───────────────────────────────────────────────────────────────

type addInput struct {
	ID          string `json:"id" jsonschema:"canvas id to create (required)"`
	Title       string `json:"title,omitempty" jsonschema:"optional canvas title"`
	Description string `json:"description,omitempty" jsonschema:"optional canvas description"`
	Icon        string `json:"icon,omitempty" jsonschema:"optional emoji icon; a default is derived from the id when omitted"`
}

type addOutput struct {
	ID  string `json:"id"`
	Dir string `json:"dir"`
	URL string `json:"url"`
	ownershipOutput
}

// ownershipOutput is the owner + visibility a hub reports for a canvas a tool
// just created (add, copy_canvas, post_file, push). Every field is omitted in local mode
// and against a hub that predates ownership reporting.
type ownershipOutput struct {
	Owner      string                `json:"owner,omitempty"`
	Visibility *apiclient.Visibility `json:"visibility,omitempty"`
	// Warning is set when no signed-in person can see the canvas: it is owned
	// by the hub admin token on a hub that enforces visibility, and shared with
	// nobody. An agent should relay it to the human.
	Warning string `json:"warning,omitempty"`
}

// ownership builds the ownershipOutput for a hub-reported owner + visibility,
// and the text to append to the tool's human-readable result. base is the
// browser-facing hub base the warning's /tokens link is built from.
func ownership(owner string, v *apiclient.Visibility, base string) (ownershipOutput, string) {
	if owner == "" || v == nil {
		return ownershipOutput{}, ""
	}
	out := ownershipOutput{Owner: owner, Visibility: v}
	text := "\nowner: " + owner + "\nvisible to: " + v.Summary
	if v.Unreachable() {
		out.Warning = apiclient.AdminOwnedWarning(base)
		text += "\nwarning: " + out.Warning
	}
	return out, text
}

func (s *server) handleAdd(ctx context.Context, _ *mcp.CallToolRequest, in addInput) (*mcp.CallToolResult, addOutput, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), addOutput{}, nil
	}
	info, err := s.backend.Add(ctx, in.ID, in.Title, in.Description, in.Icon)
	if err != nil {
		return errorResult(err.Error()), addOutput{}, nil
	}
	own, note := ownership(info.Owner, info.Visibility, s.hubLinkBase)
	out := addOutput{ID: info.ID, Dir: info.Dir, URL: info.URL, ownershipOutput: own}
	return textResult(fmt.Sprintf("created canvas %s", info.ID) + note), out, nil
}

// ── tool: list ────────────────────────────────────────────────────────────--

type listInput struct{}

type canvasSummary struct {
	ID          string    `json:"id"`
	Title       string    `json:"title,omitempty"`
	Description string    `json:"-"` // for post_file; not part of list's output
	URL         string    `json:"url"`
	Dir         string    `json:"dir"`
	Icon        string    `json:"icon"`
	Color       string    `json:"color"`
	ModifiedAt  time.Time `json:"modified_at"`
	SSEClients  int       `json:"sse_clients"`
	// Owner and Visibility are reported by a hub (omitted in local mode).
	Owner      string                `json:"owner,omitempty"`
	Visibility *apiclient.Visibility `json:"visibility,omitempty"`
	CanEdit    bool                  `json:"-"` // for show_versions; not part of list's output
	Labels     []string              `json:"labels,omitempty"`
}

type listOutput struct {
	Canvases []canvasSummary `json:"canvases"`
}

func (s *server) handleList(ctx context.Context, _ *mcp.CallToolRequest, _ listInput) (*mcp.CallToolResult, listOutput, error) {
	canvases, err := s.backend.List(ctx)
	if err != nil {
		return errorResult(err.Error()), listOutput{}, nil
	}
	out := listOutput{Canvases: make([]canvasSummary, 0, len(canvases))}
	var text strings.Builder
	fmt.Fprintf(&text, "%d canvas(es)", len(canvases))
	for _, c := range canvases {
		// canvasSummary is CanvasInfo's wire shape -- identical fields, JSON
		// tags added -- so a direct conversion is exact.
		out.Canvases = append(out.Canvases, canvasSummary(c))
		if len(c.Labels) > 0 {
			fmt.Fprintf(&text, "\n%s labels: %q", c.ID, c.Labels)
		}
	}
	return textResult(text.String()), out, nil
}

// ── tool: link ───────────────────────────────────────────────────────────--

type linkInput struct {
	ID string `json:"id,omitempty" jsonschema:"canvas id; omit to get the dashboard URL"`
}

type linkOutput struct {
	URLs []string `json:"urls"`
}

func (s *server) handleLink(ctx context.Context, _ *mcp.CallToolRequest, in linkInput) (*mcp.CallToolResult, linkOutput, error) {
	// Validate before anything else so a bad id never reaches the backend.
	if in.ID != "" {
		if err := canvas.ValidateID(in.ID); err != nil {
			return errorResult(err.Error()), linkOutput{}, nil
		}
	}
	urls, err := s.backend.Link(ctx, in.ID)
	if err != nil {
		return errorResult(err.Error()), linkOutput{}, nil
	}
	summary := ""
	if len(urls) > 0 {
		summary = urls[0]
	}
	return textResult(summary), linkOutput{URLs: urls}, nil
}

// dashboardURL builds the token-qualified dashboard URL for the daemon
// described by st: http://host:port/ plus a ?t=<token> query when the daemon
// has auth enabled. It mirrors cli.baseURLFor for the "/" (no-id) case. Used by
// localBackend.Link.
func dashboardURL(st *state.State) string {
	url := st.BaseURL() + "/"
	if st.AuthEnabled() {
		url += "?t=" + st.Token
	}
	return url
}

// ── tool: path (local mode only) ────────────────────────────────────────────

type pathInput struct {
	ID string `json:"id" jsonschema:"canvas id (required)"`
}

type pathOutput struct {
	Path string `json:"path"`
}

func (s *server) handlePath(_ context.Context, _ *mcp.CallToolRequest, in pathInput) (*mcp.CallToolResult, pathOutput, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), pathOutput{}, nil
	}
	dir := canvas.Dir(s.cfg.CanvasesDir(), in.ID)
	return textResult(dir), pathOutput{Path: dir}, nil
}

// ── tool: rm ─────────────────────────────────────────────────────────────--

type rmInput struct {
	ID string `json:"id" jsonschema:"canvas id to remove (required)"`
}

type rmOutput struct {
	Removed string `json:"removed"`
	// The rest is set only when the canvas can be restored.
	DeletedID       string    `json:"deleted_id,omitempty" jsonschema:"what restore_deleted takes to bring the canvas back"`
	RestorableUntil time.Time `json:"restorable_until,omitzero" jsonschema:"when it is removed for good"`
}

func (s *server) handleRm(ctx context.Context, _ *mcp.CallToolRequest, in rmInput) (*mcp.CallToolResult, rmOutput, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), rmOutput{}, nil
	}
	kept, err := s.backend.Remove(ctx, in.ID)
	if err != nil {
		return errorResult(err.Error()), rmOutput{}, nil
	}
	text := "removed " + in.ID
	if kept.DeletedID != "" {
		text += fmt.Sprintf("; it can be restored until %s with restore_deleted, deleted_id %s", kept.RestorableUntil.UTC().Format(time.DateTime+" UTC"), kept.DeletedID)
	}
	return textResult(text), rmOutput{Removed: in.ID, DeletedID: kept.DeletedID, RestorableUntil: kept.RestorableUntil}, nil
}

// ── tool: snap ───────────────────────────────────────────────────────────--

type snapInput struct {
	ExpectedVersion string `json:"expected_version,omitempty" jsonschema:"unquoted version you reviewed from list_files or read_file; required for all writers on a hub canvas with Editor grants; reconcile changes on conflict, never automatically retry"`
	ID              string `json:"id" jsonschema:"canvas id to snapshot (required)"`
	Label           string `json:"label,omitempty" jsonschema:"optional label appended to the snapshot's timestamp"`
}

type snapOutput struct {
	Name string `json:"name"`
	Dir  string `json:"dir"`
}

func (s *server) handleSnap(ctx context.Context, _ *mcp.CallToolRequest, in snapInput) (*mcp.CallToolResult, snapOutput, error) {
	if in.ExpectedVersion != "" {
		if s.local {
			return errorResult("expected_version requires a hub"), snapOutput{}, nil
		}
		ctx = context.WithValue(ctx, expectedVersionKey{}, in.ExpectedVersion)
	}
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), snapOutput{}, nil
	}
	entry, err := s.backend.Snap(ctx, in.ID, in.Label)
	if err != nil {
		return errorResult(err.Error()), snapOutput{}, nil
	}
	return textResult(fmt.Sprintf("snapshot %s created for %s", entry.Name, in.ID)),
		snapOutput{Name: entry.Name, Dir: entry.Dir}, nil
}

// ── tool: snaps ──────────────────────────────────────────────────────────--

type snapsInput struct {
	ID string `json:"id" jsonschema:"canvas id whose snapshots to list (required)"`
}

type snapshotSummary struct {
	Revision  *snapshot.Revision `json:"revision,omitempty"`
	Name      string             `json:"name"`
	Timestamp time.Time          `json:"timestamp"`
	Label     string             `json:"label,omitempty"`
}

type snapsOutput struct {
	Snapshots []snapshotSummary `json:"snapshots"`
}

func (s *server) handleSnaps(ctx context.Context, _ *mcp.CallToolRequest, in snapsInput) (*mcp.CallToolResult, snapsOutput, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), snapsOutput{}, nil
	}
	entries, err := s.backend.Snaps(ctx, in.ID)
	if err != nil {
		return errorResult(err.Error()), snapsOutput{}, nil
	}
	out := snapsOutput{Snapshots: make([]snapshotSummary, 0, len(entries))}
	for _, e := range entries {
		out.Snapshots = append(out.Snapshots, snapshotSummary{Name: e.Name, Timestamp: e.Timestamp, Label: e.Label, Revision: e.Revision})
	}
	return textResult(fmt.Sprintf("%d snapshot(s) for %s", len(out.Snapshots), in.ID)), out, nil
}

// ── tool: revert ─────────────────────────────────────────────────────────--

type revertInput struct {
	ExpectedVersion string `json:"expected_version,omitempty" jsonschema:"unquoted version you reviewed from list_files or read_file; required for all writers on a hub canvas with Editor grants; reconcile changes on conflict, never automatically retry"`
	ID              string `json:"id" jsonschema:"canvas id to revert (required)"`
	Snapshot        string `json:"snapshot,omitempty" jsonschema:"snapshot name to restore; defaults to the latest snapshot"`
}

type revertOutput struct {
	Reverted string `json:"reverted"`
	Snapshot string `json:"snapshot"`
}

func (s *server) handleRevert(ctx context.Context, _ *mcp.CallToolRequest, in revertInput) (*mcp.CallToolResult, revertOutput, error) {
	if in.ExpectedVersion != "" {
		if s.local {
			return errorResult("expected_version requires a hub"), revertOutput{}, nil
		}
		ctx = context.WithValue(ctx, expectedVersionKey{}, in.ExpectedVersion)
	}
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), revertOutput{}, nil
	}
	info, err := s.backend.Revert(ctx, in.ID, in.Snapshot)
	if err != nil {
		return errorResult(err.Error()), revertOutput{}, nil
	}
	return textResult(fmt.Sprintf("reverted %s to snapshot %s (pre-revert state saved as a new snapshot)", info.Reverted, info.Snapshot)),
		revertOutput(info), nil
}

// ── tool: copy_canvas ──────────────────────────────────────────────────────

type copyCanvasInput struct {
	ExpectedVersion string `json:"expected_version,omitempty" jsonschema:"unquoted destination version you reviewed from list_files or read_file; required to overwrite a destination with Editor grants; never automatically retry"`
	From            string `json:"from" jsonschema:"source canvas id to copy (required)"`
	To              string `json:"to" jsonschema:"destination canvas id (required); must not already exist unless overwrite is set"`
	Overwrite       bool   `json:"overwrite,omitempty" jsonschema:"replace an existing destination, snapshotting it first"`
}

type copyCanvasOutput struct {
	From string `json:"from"`
	To   string `json:"to"`
	URL  string `json:"url,omitempty"`
	ownershipOutput
}

func (s *server) handleCopyCanvas(ctx context.Context, _ *mcp.CallToolRequest, in copyCanvasInput) (*mcp.CallToolResult, copyCanvasOutput, error) {
	if in.ExpectedVersion != "" {
		if s.local {
			return errorResult("expected_version requires a hub"), copyCanvasOutput{}, nil
		}
		ctx = context.WithValue(ctx, expectedVersionKey{}, in.ExpectedVersion)
	}
	if err := canvas.ValidateID(in.From); err != nil {
		return errorResult(err.Error()), copyCanvasOutput{}, nil
	}
	if err := canvas.ValidateID(in.To); err != nil {
		return errorResult(err.Error()), copyCanvasOutput{}, nil
	}
	info, err := s.backend.CopyCanvas(ctx, in.From, in.To, in.Overwrite)
	if err != nil {
		return errorResult(err.Error()), copyCanvasOutput{}, nil
	}
	// The copy inherits the source's owner and grants, so an admin-owned
	// source yields an equally invisible copy -- report it the same way add does.
	own, note := ownership(info.Owner, info.Visibility, s.hubLinkBase)
	out := copyCanvasOutput{From: info.From, To: info.To, URL: info.URL, ownershipOutput: own}
	return textResult(fmt.Sprintf("copied %s to %s", info.From, info.To) + note), out, nil
}

// ── tool: status ─────────────────────────────────────────────────────────--

type statusInput struct{}

type statusOutput struct {
	Running            bool    `json:"running"`
	PID                int     `json:"pid,omitempty"`
	Host               string  `json:"host,omitempty"`
	Port               int     `json:"port,omitempty"`
	Version            string  `json:"version,omitempty"`
	UptimeSeconds      float64 `json:"uptime_seconds,omitempty"`
	CanvasCount        int     `json:"canvas_count,omitempty"`
	SSEClients         int     `json:"sse_clients,omitempty"`
	IdleSeconds        float64 `json:"idle_seconds,omitempty"`
	IdleTimeoutSeconds float64 `json:"idle_timeout_seconds,omitempty"`
}

func (s *server) handleStatus(ctx context.Context, _ *mcp.CallToolRequest, _ statusInput) (*mcp.CallToolResult, statusOutput, error) {
	info, err := s.backend.Status(ctx)
	if err != nil {
		return errorResult(err.Error()), statusOutput{}, nil
	}
	if !info.Running {
		return textResult("no daemon running"), statusOutput{Running: false}, nil
	}
	out := statusOutput{
		Running:            true,
		PID:                info.PID,
		Host:               info.Host,
		Port:               info.Port,
		Version:            info.Version,
		UptimeSeconds:      info.UptimeSeconds,
		CanvasCount:        info.CanvasCount,
		SSEClients:         info.SSEClients,
		IdleSeconds:        info.IdleSeconds,
		IdleTimeoutSeconds: info.IdleTimeoutSeconds,
	}
	return textResult(fmt.Sprintf("daemon running (pid %d, %d canvas(es))", info.PID, info.CanvasCount)), out, nil
}

// ── tool: list_files ───────────────────────────────────────────────────────

type listFilesInput struct {
	ID string `json:"id" jsonschema:"canvas id whose files to list (required)"`
}

type listFilesOutput struct {
	Version string      `json:"version,omitempty"`
	Files   []FileEntry `json:"files"`
}

func (s *server) handleListFiles(ctx context.Context, _ *mcp.CallToolRequest, in listFilesInput) (*mcp.CallToolResult, listFilesOutput, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), listFilesOutput{}, nil
	}
	var version string
	if !s.local {
		ctx = context.WithValue(ctx, responseVersionKey{}, &version)
	}
	files, err := s.backend.ListFiles(ctx, in.ID)
	if err != nil {
		return errorResult(err.Error()), listFilesOutput{}, nil
	}
	if files == nil {
		files = []FileEntry{}
	}
	return textResult(fmt.Sprintf("%d file(s) in %s", len(files), in.ID)), listFilesOutput{Files: files, Version: version}, nil
}

// ── tool: read_file ────────────────────────────────────────────────────────

type readFileInput struct {
	ID       string `json:"id" jsonschema:"canvas id (required)"`
	Path     string `json:"path" jsonschema:"file path within the canvas, e.g. index.html or assets/app.js (required)"`
	Encoding string `json:"encoding,omitempty" jsonschema:"omit for inline UTF-8 text, or set to gzip+base64 to receive content gzip-compressed then base64-encoded (for large or binary files)"`
	Snapshot string `json:"snapshot,omitempty" jsonschema:"hub only: a snapshot name from snaps, to read the file as it was in that snapshot instead of now (needs edit access to the canvas)"`
}

// read_file declares no output schema and returns no structured content: the
// file travels exactly once, as text content, which every MCP client shows
// the model. A typed output would make the go-sdk send structuredContent,
// which the spec then requires to carry the result and which some clients
// (Claude Code) show the model instead of the text; carrying the file there
// as well doubled every response. Its handler's Out is therefore `any`, and
// it always returns nil for it.

func (s *server) handleReadFile(ctx context.Context, _ *mcp.CallToolRequest, in readFileInput) (*mcp.CallToolResult, any, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), nil, nil
	}
	if in.Path == "" {
		return errorResult("path is required"), nil, nil
	}
	if in.Encoding != "" && in.Encoding != encodingGzipBase64 {
		return errorResult(unsupportedEncodingMsg(in.Encoding)), nil, nil
	}
	var version string
	if !s.local {
		ctx = context.WithValue(ctx, responseVersionKey{}, &version)
	}
	read := s.backend.ReadFile
	if in.Snapshot != "" {
		hub, ok := s.backend.(*hubBackend)
		if !ok {
			return errorResult("snapshot requires a hub"), nil, nil
		}
		read = func(ctx context.Context, id, path string) ([]byte, error) {
			return hub.ReadSnapshotFile(ctx, id, in.Snapshot, path)
		}
	}
	data, err := read(ctx, in.ID, in.Path)
	if err != nil {
		return errorResult(err.Error()), nil, nil
	}
	// gzip+base64: return the compressed representation, which is binary-safe
	// (no UTF-8 requirement) and small for large files: a size summary, then
	// the encoded bytes as a second text block.
	if in.Encoding == encodingGzipBase64 {
		encoded := base64.StdEncoding.EncodeToString(gzipx.Deflate(data))
		return withReadVersion(&mcp.CallToolResult{Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("%d bytes (gzip+base64 encoded); the next block is the encoded content", len(data))},
			&mcp.TextContent{Text: encoded},
		}}, version), nil, nil
	}
	// Plain-text path: content rides inline as text; a non-UTF-8 file can't be
	// represented without corruption, so refuse it (the caller can re-request
	// with encoding=gzip+base64) rather than mangle binary bytes.
	if !utf8.Valid(data) {
		return errorResult(fmt.Sprintf("file %q in canvas %q is not UTF-8 text (read_file returns text only; request encoding=gzip+base64 for binary)", in.Path, in.ID)),
			nil, nil
	}
	return withReadVersion(textResult(string(data)), version), nil, nil
}

// ── content encoding (write_file / read_file) ───────────────────────────────

// encodingGzipBase64 is the one non-default content encoding read_file and
// write_file accept: the content field is the file's bytes gzip-compressed
// then base64-encoded. It shrinks a large HTML/JS payload ~4x on the wire and
// in an agent's context window (see #42); it is orthogonal to the hub machine
// API's own Content-Encoding: gzip transport (that's the mcp-server↔hub hop).
const encodingGzipBase64 = "gzip+base64"

// decodeContent turns a write_file content field + encoding into the raw bytes
// to write. An empty encoding is plain text (the bytes are the string itself);
// gzip+base64 is base64-decoded then gunzipped with the per-file cap applied to
// the DECODED size (the gzip-bomb guard). Any other encoding is rejected.
func decodeContent(content, encoding string) ([]byte, error) {
	switch encoding {
	case "":
		return []byte(content), nil
	case encodingGzipBase64:
		compressed, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil, fmt.Errorf("content is not valid base64: %w", err)
		}
		raw, err := gzipx.Inflate(compressed, maxFileBytes)
		if err != nil {
			if errors.Is(err, gzipx.ErrTooLarge) {
				return nil, fmt.Errorf("decoded content exceeds the %d-byte (2 MiB) per-file limit", maxFileBytes)
			}
			return nil, fmt.Errorf("content is not valid gzip: %w", err)
		}
		return raw, nil
	default:
		return nil, errors.New(unsupportedEncodingMsg(encoding))
	}
}

// unsupportedEncodingMsg is the shared rejection message for an encoding value
// read_file/write_file don't recognize.
func unsupportedEncodingMsg(encoding string) string {
	return fmt.Sprintf("unsupported encoding %q (want %q or omit for plain text)", encoding, encodingGzipBase64)
}

// ── tool: write_file ───────────────────────────────────────────────────────

type writeFileInput struct {
	ExpectedVersion string `json:"expected_version,omitempty" jsonschema:"unquoted version you reviewed from list_files or read_file; required for all writers on a hub canvas with Editor grants; reconcile changes on conflict, never automatically retry"`
	ID              string `json:"id" jsonschema:"canvas id (required); the canvas must already exist"`
	Path            string `json:"path" jsonschema:"file path within the canvas, e.g. index.html or assets/app.js (required)"`
	Content         string `json:"content" jsonschema:"file content to write; plain text by default, or base64(gzip(bytes)) when encoding is gzip+base64 (capped at ~2 MiB decoded)"`
	Encoding        string `json:"encoding,omitempty" jsonschema:"content encoding; omit for plain text, or set to gzip+base64 to send content gzip-compressed then base64-encoded"`
}

type writeFileOutput struct {
	ID           string `json:"id"`
	Path         string `json:"path"`
	BytesWritten int    `json:"bytes_written"`
}

func (s *server) handleWriteFile(ctx context.Context, _ *mcp.CallToolRequest, in writeFileInput) (*mcp.CallToolResult, writeFileOutput, error) {
	if in.ExpectedVersion != "" {
		if s.local {
			return errorResult("expected_version requires a hub"), writeFileOutput{}, nil
		}
		ctx = context.WithValue(ctx, expectedVersionKey{}, in.ExpectedVersion)
	}
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), writeFileOutput{}, nil
	}
	if in.Path == "" {
		return errorResult("path is required"), writeFileOutput{}, nil
	}
	content, err := decodeContent(in.Content, in.Encoding)
	if err != nil {
		return errorResult(err.Error()), writeFileOutput{}, nil
	}
	// The cap applies to the DECODED bytes: a gzip+base64 payload is small on
	// the wire but its inflated size is what lands on disk.
	if len(content) > maxFileBytes {
		return errorResult(fmt.Sprintf("content is %d bytes, over the %d-byte (2 MiB) per-file limit", len(content), maxFileBytes)),
			writeFileOutput{}, nil
	}
	if err := s.backend.WriteFile(ctx, in.ID, in.Path, content); err != nil {
		return errorResult(err.Error()), writeFileOutput{}, nil
	}
	out := writeFileOutput{ID: in.ID, Path: in.Path, BytesWritten: len(content)}
	return textResult(fmt.Sprintf("wrote %d bytes to %s/%s", len(content), in.ID, in.Path)), out, nil
}

// ── tool: post_file ────────────────────────────────────────────────────────

type postFileInput struct {
	ExpectedVersion string `json:"expected_version,omitempty" jsonschema:"with id: unquoted version you reviewed from list_files or read_file; required for all writers on a hub canvas with Editor grants; reconcile changes on conflict, never automatically retry"`
	Name            string `json:"name" jsonschema:"file name, e.g. notes.md, main.go or build.log (required); its extension decides how the file is rendered"`
	Content         string `json:"content" jsonschema:"the file's text (capped at ~2 MiB)"`
	Title           string `json:"title,omitempty" jsonschema:"canvas title; defaults to the file name, or to the title the canvas already has"`
	ID              string `json:"id,omitempty" jsonschema:"canvas id; omit to make a new canvas, or pass an earlier post's id to update it"`
}

type postFileOutput struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	Updated bool   `json:"updated" jsonschema:"true when an existing canvas was updated, false when a new one was made"`
	ownershipOutput
}

func (s *server) handlePostFile(ctx context.Context, _ *mcp.CallToolRequest, in postFileInput) (*mcp.CallToolResult, postFileOutput, error) {
	fail := func(err error) (*mcp.CallToolResult, postFileOutput, error) {
		return errorResult(err.Error()), postFileOutput{}, nil
	}
	if in.ExpectedVersion != "" {
		if s.local {
			return errorResult("expected_version requires a hub"), postFileOutput{}, nil
		}
		if in.ID == "" {
			return errorResult("expected_version goes with the id of the canvas you reviewed"), postFileOutput{}, nil
		}
		ctx = context.WithValue(ctx, expectedVersionKey{}, in.ExpectedVersion)
	}
	if err := filepost.CheckName(in.Name); err != nil {
		return fail(err)
	}
	if len(in.Content) > maxFileBytes {
		return fail(fmt.Errorf("content is %d bytes, over the %d-byte (2 MiB) per-file limit", len(in.Content), maxFileBytes))
	}
	id := in.ID
	if id == "" {
		var err error
		if id, err = filepost.NewID(in.Name); err != nil {
			return fail(err)
		}
	} else if err := canvas.ValidateID(id); err != nil {
		return fail(err)
	}
	info, updated, err := s.backend.PostFile(ctx, id, in.Name, []byte(in.Content), in.Title)
	if err != nil {
		// Name the canvas: the id may be one the caller has never seen.
		return fail(fmt.Errorf("posting %s to canvas %s: %w", in.Name, id, err))
	}

	own, note := ownership(info.Owner, info.Visibility, s.hubLinkBase)
	out := postFileOutput{ID: id, URL: info.URL, Updated: updated, ownershipOutput: own}
	return textResult(info.URL + "\nid: " + id + note), out, nil
}

// ── tool: edit_file ────────────────────────────────────────────────────────

type editFileInput struct {
	ExpectedVersion string     `json:"expected_version,omitempty" jsonschema:"unquoted version you reviewed from list_files or read_file; required for all writers on a hub canvas with Editor grants; reconcile changes on conflict, never automatically retry"`
	ID              string     `json:"id" jsonschema:"canvas id (required)"`
	Path            string     `json:"path" jsonschema:"file path within the canvas, e.g. index.html (required); the file must already exist"`
	OldString       string     `json:"old_string,omitempty" jsonschema:"exact text to replace; must occur exactly once unless replace_all is set. Required for a single edit; omit when using edits"`
	NewString       string     `json:"new_string,omitempty" jsonschema:"replacement text; must differ from old_string. Pairs with old_string for a single edit"`
	ReplaceAll      bool       `json:"replace_all,omitempty" jsonschema:"replace every occurrence of old_string instead of requiring exactly one"`
	Edits           []editSpec `json:"edits,omitempty" jsonschema:"a transactional batch of at most 256 edits applied in order (all-or-nothing); mutually exclusive with old_string/new_string/replace_all"`
}

// editSpec is one entry in edit_file's batch array -- the same three fields a
// single edit takes.
type editSpec struct {
	OldString  string `json:"old_string" jsonschema:"exact text to replace; must occur exactly once unless replace_all is set"`
	NewString  string `json:"new_string" jsonschema:"replacement text; must differ from old_string"`
	ReplaceAll bool   `json:"replace_all,omitempty" jsonschema:"replace every occurrence of old_string instead of requiring exactly one"`
}

type editFileOutput struct {
	Path         string `json:"path"`
	Replacements int    `json:"replacements"`
}

func (s *server) handleEditFile(ctx context.Context, _ *mcp.CallToolRequest, in editFileInput) (*mcp.CallToolResult, editFileOutput, error) {
	if in.ExpectedVersion != "" {
		if s.local {
			return errorResult("expected_version requires a hub"), editFileOutput{}, nil
		}
		ctx = context.WithValue(ctx, expectedVersionKey{}, in.ExpectedVersion)
	}
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), editFileOutput{}, nil
	}
	if in.Path == "" {
		return errorResult("path is required"), editFileOutput{}, nil
	}

	// Batch path: the edits array is mutually exclusive with the single-edit
	// fields (matching the hub PATCH handler), and applied transactionally.
	if len(in.Edits) > 0 {
		if in.OldString != "" || in.NewString != "" || in.ReplaceAll {
			return errorResult("edits is mutually exclusive with old_string/new_string/replace_all"), editFileOutput{}, nil
		}
		if len(in.Edits) > fileedit.MaxEdits {
			return errorResult(fileedit.ErrTooManyEdits.Error()), editFileOutput{}, nil
		}
		edits := make([]fileedit.Edit, len(in.Edits))
		for i, e := range in.Edits {
			// Fail the two pure input errors fast, per index, before any bytes
			// cross the wire -- the wording mirrors fileedit's own messages.
			if e.OldString == "" {
				return errorResult(fmt.Sprintf("edit %d: %s", i, fileedit.ErrOldStringEmpty.Error())), editFileOutput{}, nil
			}
			if e.OldString == e.NewString {
				return errorResult(fmt.Sprintf("edit %d: %s", i, fileedit.ErrNoChange.Error())), editFileOutput{}, nil
			}
			edits[i] = fileedit.Edit{OldString: e.OldString, NewString: e.NewString, ReplaceAll: e.ReplaceAll}
		}
		info, err := s.backend.EditFileBatch(ctx, in.ID, in.Path, edits)
		if err != nil {
			return errorResult(err.Error()), editFileOutput{}, nil
		}
		return textResult(fmt.Sprintf("applied %d edit(s), %d replacement(s) in %s/%s", len(edits), info.Replacements, in.ID, info.Path)),
			editFileOutput(info), nil
	}

	// Fail the two pure input errors fast (before any file read locally, or
	// any bytes cross the wire in hub mode) with fileedit's own messages, so
	// the wording is identical to what the backend would return.
	if in.OldString == "" {
		return errorResult(fileedit.ErrOldStringEmpty.Error()), editFileOutput{}, nil
	}
	if in.OldString == in.NewString {
		return errorResult(fileedit.ErrNoChange.Error()), editFileOutput{}, nil
	}
	info, err := s.backend.EditFile(ctx, in.ID, in.Path, in.OldString, in.NewString, in.ReplaceAll)
	if err != nil {
		return errorResult(err.Error()), editFileOutput{}, nil
	}
	// editFileOutput is EditInfo's wire shape -- identical fields, JSON tags
	// added -- so a direct conversion is exact.
	return textResult(fmt.Sprintf("made %d replacement(s) in %s/%s", info.Replacements, in.ID, info.Path)),
		editFileOutput(info), nil
}

// ── tool: share_canvas ──────────────────────────────────────────────────────

type shareCanvasInput struct {
	Role       string `json:"role,omitempty" jsonschema:"viewer (default and only link role), commenter, contributor (hub user/group only), or editor; specify to update an existing grant"`
	ID         string `json:"id" jsonschema:"canvas id to share (required)"`
	TargetKind string `json:"target_kind" jsonschema:"who to share with: user, group, everyone, or link (required)"`
	Target     string `json:"target,omitempty" jsonschema:"the target email (user kind) or group name (group kind); omit for everyone/link"`
}

type shareCanvasOutput struct {
	Role   string `json:"role"`
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Target string `json:"target,omitempty"`
	LinkID string `json:"link_id,omitempty"`
	// LinkSecret is the raw share-link secret, returned ONCE for a link grant
	// (append it to the canvas URL as ?k=<secret>). Empty for every other kind,
	// and never set in local mode, which refuses link grants.
	LinkSecret string `json:"link_secret,omitempty"`
	// NotEnforced is true in local mode: the grant is recorded but the local
	// daemon never consults grants, so it shares the canvas with nobody.
	NotEnforced bool `json:"not_enforced,omitempty"`
	// Note explains, in plain words, why a local-mode grant does nothing.
	Note string `json:"note,omitempty"`
}

// localShareNote is share_canvas's local-mode explanation. The local daemon
// admits a viewer by its own capability token and never reads grants, so a
// recorded grant changes who can see the canvas not at all -- and a share link
// would answer 401 to anyone who opened it.
const localShareNote = "local mode does not enforce sharing: the grant is recorded, but the local scrim daemon admits viewers by its own capability token and never reads grants, so this shares the canvas with nobody. " +
	"To share it with someone, push it to a hub that has sign-in and share it there."

func (s *server) handleShareCanvas(ctx context.Context, _ *mcp.CallToolRequest, in shareCanvasInput) (*mcp.CallToolResult, shareCanvasOutput, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), shareCanvasOutput{}, nil
	}
	switch in.TargetKind {
	case canvas.GrantUser, canvas.GrantGroup:
		if in.Target == "" {
			return errorResult(fmt.Sprintf("target is required for a %q grant", in.TargetKind)), shareCanvasOutput{}, nil
		}
	case canvas.GrantEveryone, canvas.GrantLink:
		// No target: everyone and link carry none.
	default:
		return errorResult(fmt.Sprintf("invalid target_kind %q (want user, group, everyone, or link)", in.TargetKind)), shareCanvasOutput{}, nil
	}
	if !canvas.ValidGrantRole(in.TargetKind, in.Role) {
		return errorResult(canvas.ErrInvalidGrantRole.Error()), shareCanvasOutput{}, nil
	}
	grant, err := s.backend.ShareCanvas(ctx, in.ID, in.TargetKind, in.Target, in.Role)
	if err != nil {
		return errorResult(err.Error()), shareCanvasOutput{}, nil
	}
	if s.local {
		// Say plainly that nothing was shared. (A link grant never gets here:
		// localBackend refuses it before writing anything, since a ?k= URL
		// against the local daemon is a 401 for everyone else.)
		out := shareCanvasOutput{ID: in.ID, Role: grant.Role, Kind: grant.Kind, Target: grant.Target, LinkID: grant.LinkID, NotEnforced: true, Note: localShareNote}
		what := grant.Kind
		if grant.Target != "" {
			what += " " + grant.Target
		}
		summary := fmt.Sprintf("recorded a %s grant on %s, but it is NOT enforced: %s", what, in.ID, localShareNote)
		return textResult(summary), out, nil
	}
	out := shareCanvasOutput{ID: in.ID, Role: grant.Role, Kind: grant.Kind, Target: grant.Target, LinkID: grant.LinkID, LinkSecret: grant.LinkSecret}
	summary := fmt.Sprintf("shared %s as %s with %s", in.ID, grant.Role, grant.Kind)
	if grant.Target != "" {
		summary += " " + grant.Target
	}
	if grant.LinkSecret != "" {
		summary += " (share-link secret returned once; append as ?k=<secret>)"
	}
	return textResult(summary), out, nil
}

// ── tool: list_grants ───────────────────────────────────────────────────────

type listGrantsInput struct {
	ID string `json:"id" jsonschema:"canvas id whose grants to list (required)"`
}

type grantSummary struct {
	Role    string `json:"role"`
	Kind    string `json:"kind"`
	Target  string `json:"target,omitempty"`
	LinkID  string `json:"link_id,omitempty"`
	Pending bool   `json:"pending,omitempty" jsonschema:"a user grant to an address nobody has signed in with yet"`
}

type listGrantsOutput struct {
	ID     string         `json:"id"`
	Owner  string         `json:"owner,omitempty"`
	Grants []grantSummary `json:"grants"`
}

func (s *server) handleListGrants(ctx context.Context, _ *mcp.CallToolRequest, in listGrantsInput) (*mcp.CallToolResult, listGrantsOutput, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), listGrantsOutput{}, nil
	}
	res, err := s.backend.ListGrants(ctx, in.ID)
	if err != nil {
		return errorResult(err.Error()), listGrantsOutput{}, nil
	}
	out := listGrantsOutput{ID: in.ID, Owner: res.Owner, Grants: make([]grantSummary, 0, len(res.Grants))}
	for _, g := range res.Grants {
		// grantSummary is GrantEntry's wire shape -- identical fields, JSON tags
		// added -- so a direct conversion is exact.
		out.Grants = append(out.Grants, grantSummary(g))
	}
	return textResult(fmt.Sprintf("%d grant(s) on %s (owner %s)", len(out.Grants), in.ID, res.Owner)), out, nil
}

// ── tool: unshare_canvas ────────────────────────────────────────────────────

type unshareCanvasInput struct {
	ID    string `json:"id" jsonschema:"canvas id to remove the grant from (required)"`
	Grant string `json:"grant" jsonschema:"the grant to remove, from list_grants: a link_id, a user's email, a group name, or everyone (required)"`
	Kind  string `json:"target_kind,omitempty" jsonschema:"the grant's kind, from list_grants: user, group, everyone, or link. Limits the removal to that kind; without it every grant the name matches is removed"`
}

type unshareCanvasOutput struct {
	ID    string `json:"id"`
	Grant string `json:"grant"`
}

func (s *server) handleUnshareCanvas(ctx context.Context, _ *mcp.CallToolRequest, in unshareCanvasInput) (*mcp.CallToolResult, unshareCanvasOutput, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), unshareCanvasOutput{}, nil
	}
	if in.Grant == "" {
		return errorResult("grant is required: a link_id, email, group name, or everyone, as list_grants reports it"), unshareCanvasOutput{}, nil
	}
	if in.Kind != "" && !canvas.ValidGrantKind(in.Kind) {
		return errorResult(fmt.Sprintf("invalid target_kind %q (want user, group, everyone, or link)", in.Kind)), unshareCanvasOutput{}, nil
	}
	if err := s.backend.UnshareCanvas(ctx, in.ID, in.Kind, in.Grant); err != nil {
		return errorResult(err.Error()), unshareCanvasOutput{}, nil
	}
	return textResult(fmt.Sprintf("removed grant %s from %s", in.Grant, in.ID)), unshareCanvasOutput{ID: in.ID, Grant: in.Grant}, nil
}

// ── tool: push (local disk → external hub, both modes) ───────────────────────

type pushInput struct {
	ExpectedVersion string `json:"expected_version,omitempty" jsonschema:"unquoted version you reviewed from list_files or read_file; required for all writers on a hub canvas with Editor grants; reconcile changes on conflict, never automatically retry"`
	ID              string `json:"id" jsonschema:"local canvas id to push (required)"`
	To              string `json:"to,omitempty" jsonschema:"hub base URL, e.g. http://127.0.0.1:7788; omit it on the person's own machine to use the hub this server works on, or else the only hub they are logged in to"`
	Token           string `json:"token,omitempty" jsonschema:"hub bearer token. Omit it on the person's own machine: this server's own credential or their stored scrim login is used. A server over HTTP has no login, so it needs one. It decides who owns the canvas: use a device token the human minted on the hub's Devices & access page (<hub>/tokens), not the hub's admin push token, which makes the canvas invisible to every signed-in person"`
}

type pushOutput struct {
	URL string `json:"url"`
	ownershipOutput
}

func (s *server) handlePush(ctx context.Context, _ *mcp.CallToolRequest, in pushInput) (*mcp.CallToolResult, pushOutput, error) {
	if err := canvas.ValidateID(in.ID); err != nil {
		return errorResult(err.Error()), pushOutput{}, nil
	}
	if s.login != nil && s.hubAPIBase != "" {
		// This server's own hub is the default, with the credential it holds.
		if in.To == "" {
			in.To = s.hubAPIBase
		}
		if hb, ok := s.backend.(*hubBackend); ok && in.Token == "" && strings.TrimRight(in.To, "/") == s.hubAPIBase {
			in.Token = hb.token
		}
	}
	if in.Token == "" && s.login != nil {
		hub, token, err := s.login(in.To)
		if err != nil {
			return errorResult(err.Error()), pushOutput{}, nil
		}
		in.To, in.Token = hub, token
	}
	if in.To == "" {
		return errorResult("to is required (the hub base URL)"), pushOutput{}, nil
	}
	if in.Token == "" {
		return errorResult("token is required (the hub push token)"), pushOutput{}, nil
	}

	// Read the canvas straight off disk from cfg, exactly like cli.cmdPush —
	// push uses only --dir, never a daemon host/port.
	canvasDir := canvas.Dir(s.cfg.CanvasesDir(), in.ID)
	info, err := canvas.Get(s.cfg.CanvasesDir(), s.cfg.MetaDir(), in.ID)
	if err != nil {
		return errorResult(fmt.Sprintf("canvas %q not found at %s", in.ID, canvasDir)), pushOutput{}, nil
	}

	data, err := pushclient.Pack(canvasDir)
	if err != nil {
		return errorResult(err.Error()), pushOutput{}, nil
	}
	res, err := pushclient.Push(ctx, in.To, in.ID, in.Token, info.Title, info.Description, info.Icon, data, in.ExpectedVersion)
	if err != nil {
		return errorResult(err.Error()), pushOutput{}, nil
	}
	own, note := ownership(res.Owner, res.Visibility, s.pushLinkBase(in.To))
	return textResult(res.URL + note), pushOutput{URL: res.URL, ownershipOutput: own}, nil
}

// pushLinkBase picks the browser-facing base for a push warning's /tokens
// link. When `to` is this server's own --hub (commonly an in-cluster address a
// browser can't reach), the configured public base wins, exactly as it does
// for add and copy_canvas. Any other `to` -- a different hub, or local mode --
// is the only base known for it, so it is used as given.
func (s *server) pushLinkBase(to string) string {
	if s.hubAPIBase != "" && strings.TrimRight(to, "/") == s.hubAPIBase {
		return s.hubLinkBase
	}
	return to
}

// ── result helpers ──────────────────────────────────────────────────────────

// textResult wraps a human-readable summary in a successful CallToolResult.
// The typed Out value the handler returns alongside it is marshalled into
// StructuredContent by the SDK.
func textResult(summary string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: summary}},
	}
}

// errorResult wraps an expected, user-facing failure (canvas not found,
// invalid id, a validation or daemon error) as a tool-level error: IsError
// with a text message the agent can read. Handlers return it with the zero Out
// value and a NIL Go error — a non-nil Go error is reserved for genuine
// internal faults the SDK should surface as a protocol error.
func errorResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
	}
}
