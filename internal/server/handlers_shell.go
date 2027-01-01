package server

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/fileview"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/telemetry"
	"github.com/jedwards1230/scrim/internal/version"
)

//go:embed templates/shell.html.tmpl
var shellTemplateSrc string

//go:embed templates/comments.html.tmpl
var commentsTemplateSrc string

//go:embed templates/edit.html.tmpl
var editTemplateSrc string

//go:embed templates/telemetry.html.tmpl
var telemetryTemplateSrc string

//go:embed templates/pagetools.html.tmpl
var pageToolsTemplateSrc string

//go:embed templates/canvas-data.html.tmpl
var canvasDataTemplateSrc string

var shellTemplate = mustPageTemplate("shell", shellTemplateSrc+commentsTemplateSrc+editTemplateSrc+telemetryTemplateSrc+pageToolsTemplateSrc+canvasDataTemplateSrc)

// shellData is the canvas shell's render context. Everything identity-flavored
// (the ownership line, the account menu, Share, Duplicate, Delete) is populated only
// under OIDC; with no OIDC those fields are zero and the template's {{if}}
// guards render none of that chrome -- the same rule the gallery follows (see
// handleIndex and handlers_index_identity_test.go).
type shellData struct {
	ID    string
	Title string
	Icon  string
	Color string
	Hub   bool
	// RawURL is the iframe source: the canvas's own content under
	// /c/{id}/__raw/{frame token}/. The token, not a cookie, authorizes the
	// sandboxed frame's requests (see frames.go); for a link-grant viewer it
	// carries the share-link secret's authority with it, so the secret itself
	// no longer rides in the frame URL.
	RawURL    string
	FrameRoot string // the server-issued prefix for opening another page in this frame
	// EventsURL is the canvas's SSE stream, which the SHELL holds and relays to
	// the frame as a postMessage. It carries a share-link secret forward when
	// the viewer arrived with one: the stream is gated per-canvas exactly like
	// the shell request was.
	EventsURL string
	// EventsState is the canvas's state (see hub.stateLocked) from before the
	// frame loads, for the shell to compare with the one that opens the stream:
	// an edit landing between the two would otherwise reach neither.
	EventsState string
	// StorageURL is the base of the canvas's storage API,
	// /api/canvases/{id}/data/, which the shell's scrim.storage bridge calls
	// for the frame (#200). Empty on the default daemon, which has no storage:
	// the bridge is then not rendered at all. StorageQuery carries a
	// share-link secret forward exactly as EventsURL does ("" or "?k=...").
	StorageURL   string
	StorageQuery string
	AccountsData bool
	// StorageBridge is the nonce the frame's storage client must present
	// (storageBridgeNonce); the bridge ignores any message without it.
	StorageBridge string
	// Sandbox is the iframe's sandbox attribute value (frameSandboxPolicy).
	Sandbox    string
	FaviconURL string
	// LineView is whether the frame opens on a code or log view, whose line
	// links (#L42) the shell then carries between its address bar and the
	// frame. No other canvas gets that script.
	LineView bool
	Version  string

	OIDC bool
	// Account is the account menu's context: the viewer's identity plus the
	// Devices & access / Log out actions. Empty (and so unrendered) outside OIDC.
	Account    accountData
	Owned      bool
	OwnerLabel string
	// Role is the viewer's one role, as on the gallery's card. Empty outside
	// OIDC, and to the admin token when the metadata cannot be read.
	Role     string
	Comments bool
	Labels   []string
	// CanHistory offers the saved versions, which only an editor may open.
	// VersionLabels words the automatic ones, by operation.
	CanHistory    bool
	VersionLabels map[string]string
	// EditPath is the markdown file the viewer may edit here (editor.go). It is
	// empty when there is nothing to edit, and the shell then carries none of
	// the editing script. EditBase is what the file's relative links resolve
	// against.
	EditPath      string
	EditBase      string
	EditorURL     string
	EditorSandbox string
	// TelemetryURL is where the page sends what it measures (telemetry.go).
	// Empty unless the operator asked for that, and the shell then carries none
	// of the script. Traceparent is this request's span, for the page to carry
	// on from; "" when its trace is not kept. EveryBrowser is set when the
	// operator also wants it from a browser that asks not to be tracked.
	TelemetryURL string
	Traceparent  string
	EveryBrowser bool
	// Blocked is whether the page is served with the block (pagetools_block.go).
	// The shell then offers it nothing that reaches another person, and shows
	// the storage API with BlockedMark that its own frame is one with the block.
	// PageTools adds the tools bridge, which names its page by FrameToken, and
	// ToolsURL is its API: empty for a viewer who isn't signed in, who only ever
	// gets placeholders.
	Blocked     bool
	BlockedMark string
	FrameToken  string
	PageTools   bool
	ToolsURL    string
	// CanShare and CanDelete are the owner-or-admin decision reused verbatim
	// from the gallery's decorateCanvasIdentity.
	CanShare  bool
	CanDelete bool
	// DeletedKept is as in indexData.
	DeletedKept string
	// Duplicate also requires owner/admin authority, not just Editor.
	CanDuplicate bool
	// UpdatedAt (RFC 3339) and UpdatedAgo say when the canvas's files last
	// changed. The page script keeps both current from the event stream.
	UpdatedAt  string
	UpdatedAgo string
}

// handleCanvasShell serves GET /c/{id}/ -- the canvas shell: a slim top bar
// carrying the canvas's title and menu, wrapped around an iframe that loads
// the canvas itself from /c/{id}/__raw/{frame token}/.
//
// The iframe is SANDBOXED WITHOUT allow-same-origin (#138), so the canvas runs
// on an opaque origin: its script cannot read the shell's DOM, and a request it
// makes to the hub API is cross-origin, carries no cookie, and cannot be read
// back -- canvas JS can no longer act as the viewer. Everything else the frame
// legitimately needs is rebuilt around that:
//
//   - Live reload. An opaque-origin EventSource back to /c/{id}/__events would
//     carry no cookie and fail CORS, so the SHELL holds the one EventSource and
//     relays each reload to the frame by postMessage; the framed document's
//     injected listener reloads itself (assets/frame.js), keeping whatever page
//     of the canvas the viewer had navigated to. One connection per viewer, as
//     before, so the gallery's viewer count and the hub's per-canvas SSE caps
//     are unchanged. The shell page itself is never reloaded by an edit, so an
//     open menu survives one. A browser drops the stream of a page left in
//     the background, so a reconnect alone reloads nothing: the shell reloads
//     the frame only if the canvas's state changed or the frame's token died.
//   - Subresources and fetch(). Requests from an opaque origin carry no
//     SameSite=Lax cookie, so the frame URL carries a frame token in its path
//     instead: every relative URL the canvas resolves (images, scripts, CSS, a
//     relative fetch of its own JSON) inherits it. The frame path answers with
//     Access-Control-Allow-Origin: * so such a fetch can read its response.
//   - Recovery. A frame whose token died (a daemon restart forgets them) loads
//     a 404 and never sends "ready"; the shell notices and reloads itself,
//     which mints a fresh token.
//
// The sandbox tokens granted (frameSandboxPolicy) are the ones a canvas
// legitimately uses: allow-scripts (canvases are interactive pages),
// allow-forms (form submission, including to a canvas's own GET targets),
// allow-popups (target=_blank links and window.open; the new window inherits
// the sandbox), allow-modals (alert/confirm/prompt/print), and allow-downloads
// (a canvas offering an export). NOT granted, on purpose: allow-same-origin
// (the whole point), allow-top-navigation (canvas script could otherwise send
// the tab to a page of its choosing), and allow-popups-to-escape-sandbox (the same escape through a
// new window).
//
// The shell itself carries no live-reload SCRIPT injection: it is rendered with
// html/template exactly like the gallery index is, and never touches writeHTML.
//
// Deep pages. A browser navigating straight to a deeper HTML path
// (/c/{id}/page2.html, a link someone was sent) is redirected here with
// ?page=page2.html (see handleCanvas), and the shell frames that page instead
// of the canvas root. Inside the frame, a multi-page canvas needs nothing:
// its relative links resolve under the same /c/{id}/__raw/{token}/ prefix.
//
// On a hub the shell also sends Content-Security-Policy: frame-src 'self', so
// the frame -- whatever the canvas navigates it to -- can only ever hold a
// page from this origin, never a third-party page sitting under the shell's
// postMessage relay. object-src and base-uri are closed because the shell
// uses neither.
func (s *Server) handleCanvasShell(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		http.NotFound(w, r)
		return
	}
	info, err := canvas.Get(s.canvasesDir, s.metaDir, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// The gate read this canvas's metadata strictly before letting the request
	// in, and this is a second read of it. If it has become unreadable since,
	// answer as the gate would have. Where the hub enforces no visibility, and
	// on the local daemon, metadata decides nothing and the page is served.
	if c := claimsFrom(r.Context()); info.MetaErr != nil && s.visibilityEnforced() && !c.Admin {
		s.denyRead(w, r, c)
		return
	}
	if s.wantsCanvasPreview(r) {
		s.redirectCanvasPreview(w, r, info)
		return
	}
	// Resolve here, rather than letting the iframe discover it, so a page that
	// can't be shown is a 404 and not a 404 framed in chrome. A requested page
	// that does not exist is one, exactly as the deep path it came from would
	// have been.
	//
	// The canvas root nearly always has a page (see resolveServable). With no
	// index that is its only file's rendered view, or a waiting page: the shell
	// holds the live-reload stream, so an index written later replaces it. The
	// gate and canvas.Get above have already answered 404 for a canvas that
	// doesn't exist or that this viewer may not see.
	q := r.URL.Query()
	page, pageQuery := shellPage(q.Get(shellPageParam), q.Get(shellPageQueryParam))
	pageParams, _ := url.ParseQuery(pageQuery) // shellPage already dropped a malformed one
	sv, err := resolveServable(canvas.Dir(s.canvasesDir, id), page, isViewQuery(pageParams))
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, errOutsideRoot) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	title := info.Title
	if title == "" {
		title = info.ID
	}

	base := fmt.Sprintf("/c/%s/", id)
	// The frame token is bound to whatever authenticated THIS request -- the
	// browser session, a user token, a forwarded agent connection, a
	// share-link secret -- so the frame keeps exactly the shell's access and
	// loses it the moment the shell would. A secret is bound only when it
	// opens one of this canvas's link grants, and then by the grant's id: an
	// unmatched `?k=` authorized nothing, so it is neither stored nor passed on.
	linkKey := linkSecretFrom(r)
	linkID := matchingLink(info.Grants, linkKey)
	if linkID == "" {
		linkKey = ""
	}
	claims := claimsFrom(r.Context())
	frameTok, err := s.mintViewerFrameToken(r, info, linkID, false)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// The frame's own answer, since the canvas's may have changed meanwhile.
	grant, live := s.frames.lookup(frameTok, id)
	blocked := grant.blocked || !live
	frameRoot := canvasFrameRoot(id, frameTok)
	rawURL := frameRoot + escapePagePath(page)
	if pageQuery != "" {
		rawURL += "?" + pageQuery
	}
	eventsURL := base + "__events"
	// A link-grant viewer authenticated the shell request with ?k=<secret>;
	// the SSE request is gated the same way, so the secret has to ride along
	// or live reload would 404 for them.
	if linkKey != "" {
		eventsURL += "?" + url.Values{"k": {linkKey}}.Encode()
	}

	var storageURL, storageQuery, storageBridge string
	if s.isHub() {
		storageURL = "/api/canvases/" + id + "/data/"
		storageBridge = s.storageBridgeNonce(frameTok)
		if linkKey != "" {
			storageQuery = "?" + url.Values{"k": {linkKey}}.Encode()
		}
	}

	data := shellData{
		ID:            info.ID,
		Title:         title,
		Icon:          info.Icon,
		Color:         info.Color,
		Hub:           s.isHub(),
		RawURL:        rawURL,
		FrameRoot:     frameRoot,
		EventsURL:     eventsURL,
		EventsState:   s.hub.state(id),
		StorageURL:    storageURL,
		StorageQuery:  storageQuery,
		StorageBridge: storageBridge,
		AccountsData:  s.HubMode() == HubModeAccounts,
		Sandbox:       frameSandboxPolicy,
		FaviconURL:    base + "favicon.ico",
		LineView:      sv.view && !fileview.IsMarkdown(sv.target),
		Version:       version.Short(),
		OIDC:          s.oidcAuth != nil,
		UpdatedAt:     info.ModTime.UTC().Format(time.RFC3339),
		UpdatedAgo:    relativeAge(time.Since(info.ModTime)),
	}
	if data.Hub {
		data.Labels = info.Labels
	}
	if blocked {
		data.Blocked, data.BlockedMark, data.FrameToken = true, blockedShellMark(r, id), frameTok
		data.Sandbox, data.LineView = blockedSandbox, false
		if data.PageTools = s.tools != nil; data.PageTools && sessionIDFrom(r.Context()) != "" && !claims.Admin {
			data.ToolsURL = "/api/canvases/" + id + "/" + pageToolsSegment
		}
	}
	// Without a session of its own, as with a share link, a page has nobody's
	// leave to send anything.
	if s.telemetry.Browser() && (!data.OIDC || sessionIDFrom(r.Context()) != "") {
		data.TelemetryURL, data.EveryBrowser = telemetryPath, s.telemetry.EveryBrowser()
		if span, ok := telemetry.Current(r.Context()); ok {
			data.Traceparent = span.Traceparent()
		}
	}
	if data.OIDC {
		data.Account = accountFrom(claims)
		// Reuse the gallery's owner/share decision rather than restating it, so
		// the two surfaces can't drift on who owns what.
		var ic indexCanvas
		decorateCanvasIdentity(&ic, info, claims)
		can := func(a identity.Action) bool {
			return info.MetaErr == nil && claims.Can(a, ownerOrAdmin(info.Owner), info.Grants)
		}
		data.Role = ic.Role
		data.Comments = can(identity.ReadComments) && sessionIDFrom(r.Context()) != "" && s.enabled(id, canvas.Comments)
		data.CanHistory = can(identity.Edit)
		data.VersionLabels = versionLabels
		if page == "" && data.CanHistory && sessionIDFrom(r.Context()) != "" && !blocked {
			if ed, err := editor(); err == nil {
				data.EditPath = s.editablePath(id, sv)
				data.EditBase = frameRoot + escapePagePath(data.EditPath)
				data.EditorURL, data.EditorSandbox = ed.path, editorSandbox
			}
		}
		data.Owned = ic.Owned
		data.CanShare = ic.CanManage
		data.CanDelete = ic.CanManage
		data.DeletedKept = s.deletedKept()
		data.CanDuplicate = can(identity.Manage)
		data.OwnerLabel = ic.OwnerLabel
	}

	// Render into a buffer, not straight into the ResponseWriter: Execute
	// starts writing as soon as it renders, so a mid-render failure would have
	// already committed 200 + a partial page and the http.Error below could
	// change neither. Buffering keeps the error path able to send a real 500.
	// The shell is a small page and the template is parsed at init, so the
	// buffer costs nothing and the error path is unreachable in practice --
	// which is exactly why it should not be able to emit a truncated page.
	var buf bytes.Buffer
	if err := shellTemplate.Execute(&buf, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if s.isHub() {
		w.Header().Set("Content-Security-Policy", shellCSP)
	}
	if blocked {
		s.setBlockedShellPolicy(w, r, id, frameTok)
	}
	// Same reasoning as the canvas itself: the shell names a canvas and its
	// owner, so it must not be retained by any cache.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) mintViewerFrameToken(r *http.Request, info canvas.Info, linkID string, preview bool) (string, error) {
	claims, userTok := claimsFrom(r.Context()), deviceFrom(r.Context())
	var userTokenID string
	if userTok != nil {
		userTokenID = userTok.ID
	}
	return s.mintFrameToken(info.ID, info.Owner, claims, sessionIDFrom(r.Context()), userTokenID, linkID, s.agentActorOf(r, claims, userTok), preview)
}

func canvasFrameRoot(id, token string) string {
	return "/c/" + id + "/" + framePathSegment + "/" + token + "/"
}

// shellPageParam is the shell's query parameter naming the canvas page to
// frame in place of the canvas root (see handleCanvasShell), and
// shellPageQueryParam carries that page's own query string. They are kept
// apart so a file name containing "?" is never misread as a query.
const (
	shellPageParam      = "page"
	shellPageQueryParam = "pq"
)

// shellCSP is the hub shell's Content-Security-Policy (see handleCanvasShell).
// It restricts only what the shell does not use: its own inline script and
// styles are untouched.
//
// Every page of the hub's own carries it, and none may be framed: they act with
// the viewer's session, so a page around one could place its buttons under the
// viewer's clicks.
const shellCSP = "frame-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"

// allowFraming lifts the hub's default X-Frame-Options (see withHubGate) from a
// response that is made to be framed: canvas content, which is sandboxed.
func allowFraming(w http.ResponseWriter) { w.Header().Del("X-Frame-Options") }

// shellPage normalizes the ?page= and ?pq= values into the canvas sub-path
// and the page's own query string. The query is re-encoded rather than
// copied, so nothing but well-formed parameters reaches the frame URL; a
// malformed one is dropped.
func shellPage(rawPage, rawQuery string) (page, query string) {
	// The page is relative to the canvas root, which the frame URL already
	// ends in; a leading slash would only double it.
	page = strings.TrimLeft(rawPage, "/")
	if rawQuery == "" {
		return page, ""
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return page, ""
	}
	return page, q.Encode()
}

// escapePagePath percent-encodes a canvas sub-path segment by segment, for
// appending to the frame URL. Callers pass only a path resolveServablePath
// has accepted, so it holds no dot segment and cannot climb out of the frame
// prefix; escaping each segment keeps a "?" or "#" in a file name from being
// read as a query or fragment.
func escapePagePath(page string) string {
	segs := strings.Split(page, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

// relativeAge renders the coarse "how long ago" label the shell and the gallery
// are served with. The page scripts keep it current with relative() in
// partials.html.tmpl, which must round the same way.
func relativeAge(d time.Duration) string {
	// A canvas mtime in the future (clock skew, a restored archive, a file
	// written with an explicit timestamp) would otherwise render "-1d ago".
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
