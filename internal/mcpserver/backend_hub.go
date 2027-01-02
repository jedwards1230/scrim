package mcpserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/fileedit"
	"github.com/jedwards1230/scrim/internal/gzipx"
	"github.com/jedwards1230/scrim/internal/pushclient"
)

// gzipWireMinBytes is the file-size floor below which the hub backend sends a
// PUT body (and expects a GET response) uncompressed: below ~1 KiB, gzip's
// framing overhead outweighs the saving. It matches the hub read handler's own
// gzipReadMinBytes so both hops make the same call.
const gzipWireMinBytes = 1024

// maxCompressedReadBytes bounds the COMPRESSED bytes read from a hub GET
// response. The hub gzips any file over gzipReadMinBytes even when it doesn't
// shrink, so an at-cap incompressible file (a ~2 MiB image) comes back gzip-
// EXPANDED slightly past maxFileBytes; this cap allows deflate's worst-case
// expansion (well under 0.1% + a few framing bytes) so the stream isn't
// truncated. The DECODED size is still held to maxFileBytes by gzipx.Inflate.
const maxCompressedReadBytes = maxFileBytes + maxFileBytes/1000 + 64

// hubTimeout bounds a single hub machine-API call. These are control-plane and
// per-file operations against a hub the operator controls (commonly in-cluster
// alongside this MCP server), not long-running streams.
const hubTimeout = 30 * time.Second

// hubBackend drives a remote scrim hub's bearer-authenticated machine API over
// HTTP -- the counterpart to the routes in internal/server's hub mode. It has
// no shared disk with the hub: every file read/write carries its bytes inline
// over the wire. baseURL is the base every API call is made against (e.g.
// https://scrim-hub.example, or an in-cluster address); token is the hub's push
// token, sent as "Authorization: Bearer <token>" on every request.
//
// publicBaseURL is the OPTIONAL browser-reachable base used only to build the
// view URLs handed back to callers (see linkBase). It exists because the API
// base and the human-facing base need not be the same host: a server pointed at
// an in-cluster address would otherwise return links no browser outside the
// cluster can open. Empty -- the default -- means links are built from baseURL,
// exactly as before.
type hubBackend struct {
	baseURL       string
	publicBaseURL string
	token         string
	// attestor marks token as the hub's attestor credential (see
	// HubTarget.Attestor): every request must then carry a verified actor.
	attestor bool
	http     *http.Client
}

func newHubBackend(baseURL, publicBaseURL, token string) *hubBackend {
	return &hubBackend{
		baseURL:       strings.TrimRight(baseURL, "/"),
		publicBaseURL: strings.TrimRight(publicBaseURL, "/"),
		token:         token,
		http: &http.Client{
			Timeout: hubTimeout,
			// Refuse redirects outright. cleanRelPath keeps request paths
			// canonical so none should ever occur -- but if one did (e.g. a
			// ServeMux 301 to a cleaned path), Go's client would follow it as
			// a body-less GET, silently degrading a PUT/PATCH into a read
			// that "succeeds". Failing loudly beats that.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errRedirectRefused
			},
		},
	}
}

// canvasWire mirrors the hub's apiclient.CanvasResponse fields the backend uses.
type canvasWire struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	Icon        string    `json:"icon"`
	Color       string    `json:"color"`
	Dir         string    `json:"dir"`
	URL         string    `json:"url"`
	ModifiedAt  time.Time `json:"modified_at"`
	SSEClients  int       `json:"sse_clients"`
	// Owner and Visibility are additive hub fields; a hub that predates them
	// leaves both empty.
	Owner      string                `json:"owner"`
	Visibility *apiclient.Visibility `json:"visibility"`
	CanEdit    bool                  `json:"can_edit"`
	Labels     []string              `json:"labels"`
}

func (c canvasWire) toInfo(linkBase string) CanvasInfo {
	return CanvasInfo{
		ID:          c.ID,
		Title:       c.Title,
		Description: c.Description,
		// Always rebuild the URL from the configured link base, never the
		// hub's self-reported host:port (which is its bind address --
		// 0.0.0.0 or a container address -- and reaches nobody).
		URL:        linkURL(linkBase, c.ID),
		Dir:        c.Dir,
		Icon:       c.Icon,
		Color:      c.Color,
		ModifiedAt: c.ModifiedAt,
		SSEClients: c.SSEClients,
		Owner:      c.Owner,
		Visibility: c.Visibility,
		CanEdit:    c.CanEdit,
		Labels:     c.Labels,
	}
}

// statusWire mirrors the hub's apiclient.StatusResponse.
type statusWire struct {
	PID                int     `json:"pid"`
	Host               string  `json:"host"`
	Port               int     `json:"port"`
	Version            string  `json:"version"`
	UptimeSeconds      float64 `json:"uptime_seconds"`
	CanvasCount        int     `json:"canvas_count"`
	IdleTimeoutSeconds float64 `json:"idle_timeout_seconds"`
	IdleSeconds        float64 `json:"idle_seconds"`
	SSEClients         int     `json:"sse_clients"`
}

// linkURL builds the view URL for a canvas from the base it is given, without
// any token in the URL. id=="" yields the hub root. Callers pass linkBase(),
// not b.baseURL directly -- see linkBase for which base that resolves to.
func linkURL(baseURL, id string) string {
	base := strings.TrimRight(baseURL, "/")
	if id == "" {
		return base + "/"
	}
	return base + "/c/" + id + "/"
}

// linkBase returns the base every client-facing view URL is built from: the
// operator-supplied public base when set (--hub-public-url), else the API base.
// Only link building consults it -- every API call keeps using b.baseURL, so
// pointing the two at different hosts changes what callers are told, never
// where the requests go.
func (b *hubBackend) linkBase() string {
	if b.publicBaseURL != "" {
		return b.publicBaseURL
	}
	return b.baseURL
}

func (b *hubBackend) List(ctx context.Context) ([]CanvasInfo, error) {
	var wire []canvasWire
	if err := b.doJSON(ctx, http.MethodGet, "/api/canvases", nil, &wire); err != nil {
		return nil, err
	}
	out := make([]CanvasInfo, 0, len(wire))
	for _, c := range wire {
		out = append(out, c.toInfo(b.linkBase()))
	}
	return out, nil
}

func (b *hubBackend) Add(ctx context.Context, id, title, description, icon string) (CanvasInfo, error) {
	body := map[string]string{"id": id, "title": title, "description": description, "icon": icon}
	var wire canvasWire
	if err := b.doJSON(ctx, http.MethodPost, "/api/canvases", body, &wire); err != nil {
		return CanvasInfo{}, err
	}
	return wire.toInfo(b.linkBase()), nil
}

func (b *hubBackend) Remove(ctx context.Context, id string) (apiclient.DeleteResponse, error) {
	var out apiclient.DeleteResponse
	err := b.doJSON(ctx, http.MethodDelete, "/api/canvases/"+url.PathEscape(id), nil, &out)
	return out, err
}

func (b *hubBackend) Status(ctx context.Context) (StatusInfo, error) {
	var wire statusWire
	if err := b.doJSON(ctx, http.MethodGet, "/api/status", nil, &wire); err != nil {
		return StatusInfo{}, err
	}
	return StatusInfo{
		Running:            true,
		PID:                wire.PID,
		Host:               wire.Host,
		Port:               wire.Port,
		Version:            wire.Version,
		UptimeSeconds:      wire.UptimeSeconds,
		CanvasCount:        wire.CanvasCount,
		SSEClients:         wire.SSEClients,
		IdleSeconds:        wire.IdleSeconds,
		IdleTimeoutSeconds: wire.IdleTimeoutSeconds,
	}, nil
}

func (b *hubBackend) Link(_ context.Context, id string) ([]string, error) {
	// No round-trip needed: the view URL is a pure function of the hub base
	// and the canvas id, and carries no token.
	return []string{linkURL(b.linkBase(), id)}, nil
}

func (b *hubBackend) Snap(ctx context.Context, id, label string) (SnapInfo, error) {
	var resp struct {
		Name string `json:"name"`
		Dir  string `json:"dir"`
	}
	if err := b.doJSON(ctx, http.MethodPost, "/api/canvases/"+url.PathEscape(id)+"/snapshots", map[string]string{"label": label}, &resp); err != nil {
		return SnapInfo{}, err
	}
	return SnapInfo{Name: resp.Name, Dir: resp.Dir, Label: label}, nil
}

func (b *hubBackend) Snaps(ctx context.Context, id string) ([]SnapInfo, error) {
	var wire []snapshotSummary
	if err := b.doJSON(ctx, http.MethodGet, "/api/canvases/"+url.PathEscape(id)+"/snapshots", nil, &wire); err != nil {
		return nil, err
	}
	// The hub already returns newest-first.
	out := make([]SnapInfo, 0, len(wire))
	for _, s := range wire {
		out = append(out, SnapInfo{Name: s.Name, Timestamp: s.Timestamp, Label: s.Label, Revision: s.Revision})
	}
	return out, nil
}

func (b *hubBackend) Revert(ctx context.Context, id, name string) (RevertInfo, error) {
	// The hub's revert route requires an explicit snapshot name; resolve the
	// latest here (newest-first list) when the caller didn't name one, so hub
	// mode supports the same "revert to latest" default as local mode.
	if name == "" {
		snaps, err := b.Snaps(ctx, id)
		if err != nil {
			return RevertInfo{}, err
		}
		if len(snaps) == 0 {
			return RevertInfo{}, fmt.Errorf("no snapshots for canvas %s", id)
		}
		name = snaps[0].Name
	}
	var resp struct {
		Reverted string `json:"reverted"`
		Snapshot string `json:"snapshot"`
	}
	path := "/api/canvases/" + url.PathEscape(id) + "/snapshots/" + url.PathEscape(name) + "/revert"
	if err := b.doJSON(ctx, http.MethodPost, path, nil, &resp); err != nil {
		return RevertInfo{}, err
	}
	return RevertInfo{Reverted: resp.Reverted, Snapshot: resp.Snapshot}, nil
}

func (b *hubBackend) ListFiles(ctx context.Context, id string) ([]FileEntry, error) {
	// The list route is /api/canvases/{id}/files with no trailing file path;
	// build it directly rather than via filesPath (which appends a segment).
	var wire []FileEntry
	if err := b.doJSON(ctx, http.MethodGet, "/api/canvases/"+url.PathEscape(id)+"/files", nil, &wire); err != nil {
		return nil, err
	}
	return wire, nil
}

func (b *hubBackend) CopyCanvas(ctx context.Context, from, to string, overwrite bool) (CopyInfo, error) {
	// The hub does the recursive copy + atomic swap server-side; only the
	// {to, overwrite} envelope crosses the wire. A 409 (target exists without
	// overwrite) surfaces via doJSON's hubStatusError.
	body := map[string]any{"to": to, "overwrite": overwrite}
	var resp struct {
		From       string                `json:"from"`
		To         string                `json:"to"`
		Owner      string                `json:"owner"`
		Visibility *apiclient.Visibility `json:"visibility"`
	}
	if err := b.doJSON(ctx, http.MethodPost, "/api/canvases/"+url.PathEscape(from)+"/copy", body, &resp); err != nil {
		return CopyInfo{}, err
	}
	// Present the view URL built from the configured link base (see linkURL).
	return CopyInfo{
		From: resp.From, To: resp.To, URL: linkURL(b.linkBase(), resp.To),
		Owner: resp.Owner, Visibility: resp.Visibility,
	}, nil
}

func (b *hubBackend) ShareCanvas(ctx context.Context, id, kind, target, role string) (GrantResult, error) {
	// The hub is the enforcement point: it checks the caller owns the canvas
	// (a device token shares exactly as its owner could), minting a link secret
	// server-side for a link grant. A rejection (403/404/409)
	// surfaces via doJSON's hubStatusError with the hub's actionable message.
	body := map[string]string{"kind": kind, "target": target}
	if role != "" {
		body["role"] = role
	}
	var resp struct {
		Kind       string `json:"kind"`
		Role       string `json:"role"`
		Target     string `json:"target"`
		LinkID     string `json:"link_id"`
		LinkSecret string `json:"link_secret"`
	}
	if err := b.doJSON(ctx, http.MethodPost, "/api/canvases/"+url.PathEscape(id)+"/grants", body, &resp); err != nil {
		return GrantResult{}, err
	}
	return GrantResult{Role: grantRole(resp.Role), Kind: resp.Kind, Target: resp.Target, LinkID: resp.LinkID, LinkSecret: resp.LinkSecret}, nil
}

func (b *hubBackend) ListGrants(ctx context.Context, id string) (GrantsResult, error) {
	var resp struct {
		Owner  string `json:"owner"`
		Grants []struct {
			Kind    string `json:"kind"`
			Role    string `json:"role"`
			Target  string `json:"target"`
			LinkID  string `json:"link_id"`
			Pending bool   `json:"pending"`
		} `json:"grants"`
		IsOwner  bool `json:"is_owner"`
		CanShare bool `json:"can_share"`
	}
	if err := b.doJSON(ctx, http.MethodGet, "/api/canvases/"+url.PathEscape(id)+"/grants", nil, &resp); err != nil {
		return GrantsResult{}, err
	}
	out := GrantsResult{Owner: resp.Owner, IsOwner: resp.IsOwner, CanShare: resp.CanShare, Grants: make([]GrantEntry, 0, len(resp.Grants))}
	for _, g := range resp.Grants {
		out.Grants = append(out.Grants, GrantEntry{Role: grantRole(g.Role), Kind: g.Kind, Target: g.Target, LinkID: g.LinkID, Pending: g.Pending})
	}
	return out, nil
}

func (b *hubBackend) UnshareCanvas(ctx context.Context, id, kind, ref string) error {
	path := "/api/canvases/" + url.PathEscape(id) + "/grants/" + url.PathEscape(ref)
	if kind != "" {
		path += "?kind=" + url.QueryEscape(kind)
	}
	return b.doJSON(ctx, http.MethodDelete, path, nil, nil)
}

func (b *hubBackend) ReadFile(ctx context.Context, id, path string) ([]byte, error) {
	rel, err := cleanRelPath(path)
	if err != nil {
		return nil, err
	}
	return b.getFile(ctx, b.filesURL(id, rel))
}

// ReadSnapshotFile reads one file as it was in a snapshot.
func (b *hubBackend) ReadSnapshotFile(ctx context.Context, id, name, path string) ([]byte, error) {
	rel, err := cleanRelPath(path)
	if err != nil {
		return nil, err
	}
	return b.getFile(ctx, b.snapshotFilesURL(id, name, rel))
}

func (b *hubBackend) getFile(ctx context.Context, fileURL string) ([]byte, error) {
	req, err := b.newRequest(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, err
	}
	// Offer to receive a compressed response. Setting Accept-Encoding
	// ourselves opts OUT of net/http's transparent gzip decoding, so we must
	// (and do) inflate manually below when the hub honors it.
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reading file from hub: %w", transportError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	captureVersion(ctx, resp)
	// Cap the response so a misbehaving hub can't stream unbounded bytes. For a
	// gzip response this bounds the COMPRESSED bytes (Inflate then bounds the
	// decoded size), so the cap must allow gzip's worst-case EXPANSION of an
	// at-cap incompressible file -- otherwise a ~2 MiB PNG stored in a canvas
	// would be truncated mid-stream and fail to inflate. maxCompressedReadBytes
	// covers that; the decoded size is still held to maxFileBytes below.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCompressedReadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading file response: %w", transportError(err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// An error body is small JSON, never gzip-encoded, so surface it as-is.
		return nil, hubStatusError(resp.StatusCode, data)
	}
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		raw, err := gzipx.Inflate(data, maxFileBytes)
		if err != nil {
			if errors.Is(err, gzipx.ErrTooLarge) {
				return nil, fmt.Errorf("hub file exceeds the %d-byte (2 MiB) limit", maxFileBytes)
			}
			return nil, fmt.Errorf("decoding gzip response from hub: %w", err)
		}
		return raw, nil
	}
	if int64(len(data)) > maxFileBytes {
		return nil, fmt.Errorf("hub file exceeds the %d-byte (2 MiB) limit", maxFileBytes)
	}
	return data, nil
}

func (b *hubBackend) WriteFile(ctx context.Context, id, path string, content []byte) error {
	rel, err := cleanRelPath(path)
	if err != nil {
		return err
	}
	if len(content) > maxFileBytes {
		return fmt.Errorf("file exceeds the %d-byte (2 MiB) per-file limit", maxFileBytes)
	}
	// Compress a large body on the wire (Content-Encoding: gzip); the hub
	// inflates it back under the same per-file cap. Small bodies go verbatim --
	// gzip framing would only add bytes. The cap check above is against the
	// DECODED size, matching what the hub enforces on the inflated result.
	body := content
	contentEncoding := ""
	if len(content) >= gzipWireMinBytes {
		if gz := gzipx.Deflate(content); len(gz) < len(content) {
			body = gz
			contentEncoding = "gzip"
		}
	}
	req, err := b.newRequest(ctx, http.MethodPut, b.filesURL(id, rel), body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return fmt.Errorf("writing file to hub: %w", transportError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if err := pushclient.VersionConflict(resp, respBody); err != nil {
			return err
		}
		return hubStatusError(resp.StatusCode, respBody)
	}
	return nil
}

func (b *hubBackend) PostFile(ctx context.Context, id, name string, content []byte, title string) (CanvasInfo, bool, error) {
	data, err := pushclient.PackFile(name, content)
	if err != nil {
		return CanvasInfo{}, false, err
	}
	// The hub checks the canvas and replaces it under one lock (its handlePost).
	q := url.Values{}
	if title != "" {
		q.Set("title", title)
	}
	req, err := b.newRequest(ctx, http.MethodPut, b.baseURL+"/api/push/"+url.PathEscape(id)+"?"+q.Encode(), data)
	if err != nil {
		return CanvasInfo{}, false, err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	resp, err := b.http.Do(req)
	if err != nil {
		return CanvasInfo{}, false, fmt.Errorf("writing file to hub: %w", transportError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := readHubBody(resp)
	if err != nil {
		return CanvasInfo{}, false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if err := pushclient.PostUnsupported(resp); err != nil {
			return CanvasInfo{}, false, err
		}
		if err := pushclient.VersionConflict(resp, body); err != nil {
			return CanvasInfo{}, false, err
		}
		return CanvasInfo{}, false, hubStatusError(resp.StatusCode, body)
	}
	var wire canvasWire
	if err := json.Unmarshal(body, &wire); err != nil {
		return CanvasInfo{}, false, fmt.Errorf("decoding hub response: %w", err)
	}
	return wire.toInfo(b.linkBase()), resp.StatusCode != http.StatusCreated, nil
}

func (b *hubBackend) EditFile(ctx context.Context, id, path, oldStr, newStr string, replaceAll bool) (EditInfo, error) {
	// The edit itself is applied hub-side (fileedit.Apply behind PATCH), so
	// only the strings cross the wire -- never the file. Conflict errors (409:
	// old_string not found / ambiguous) surface via doJSON's hubStatusError
	// with the hub's path-free message.
	body := map[string]any{"old_string": oldStr, "new_string": newStr, "replace_all": replaceAll}
	return b.patchEdit(ctx, id, path, body)
}

func (b *hubBackend) EditFileBatch(ctx context.Context, id, path string, edits []fileedit.Edit) (EditInfo, error) {
	// Send the whole batch in one PATCH; the hub applies it transactionally
	// (fileedit.ApplyBatch) and a failing edit surfaces as a 409 naming its
	// index, via hubStatusError's path-free message.
	wire := make([]map[string]any, len(edits))
	for i, e := range edits {
		wire[i] = map[string]any{"old_string": e.OldString, "new_string": e.NewString, "replace_all": e.ReplaceAll}
	}
	return b.patchEdit(ctx, id, path, map[string]any{"edits": wire})
}

// patchEdit is the shared PATCH round-trip behind EditFile (single) and
// EditFileBatch: it canonicalizes the path, PATCHes body to the file route,
// and maps the {path, replacements} response into an EditInfo. body is either
// the single-edit fields or an {"edits": [...]} envelope -- the hub decides
// which by their presence.
func (b *hubBackend) patchEdit(ctx context.Context, id, path string, body map[string]any) (EditInfo, error) {
	rel, err := cleanRelPath(path)
	if err != nil {
		return EditInfo{}, err
	}
	var resp struct {
		Path         string `json:"path"`
		Replacements int    `json:"replacements"`
	}
	if err := b.doJSON(ctx, http.MethodPatch, b.filesPath(id, rel), body, &resp); err != nil {
		return EditInfo{}, err
	}
	return EditInfo{Path: resp.Path, Replacements: resp.Replacements}, nil
}

// filesPath builds the machine-API files path for id+path, escaping the id as
// a single segment and each path segment individually so subdirectories
// survive while any odd characters are encoded. cleanRelPath has already
// rejected absolute paths and ".." segments and canonicalized the rest
// before this is reached, so the URL never draws a ServeMux redirect.
func (b *hubBackend) filesPath(id, path string) string {
	segs := strings.Split(strings.TrimLeft(path, "/"), "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/api/canvases/" + url.PathEscape(id) + "/files/" + strings.Join(segs, "/")
}

// filesURL is filesPath with the hub base prepended, for the raw-body
// requests (ReadFile/WriteFile) that don't go through doJSON.
func (b *hubBackend) filesURL(id, path string) string {
	return b.baseURL + b.filesPath(id, path)
}

func (b *hubBackend) snapshotFilesURL(id, name, path string) string {
	// The canvas's own files URL, with the snapshot named before /files/.
	prefix := "/api/canvases/" + url.PathEscape(id)
	return b.baseURL + prefix + "/snapshots/" + url.PathEscape(name) + strings.TrimPrefix(b.filesPath(id, path), prefix)
}

// errAttestorNeedsActor refuses a hub call that carries no verified actor
// when this server's hub credential is the attestor (HubTarget.Attestor).
var errAttestorNeedsActor = errors.New("this scrim mcp holds the hub's attestor credential, which acts only for an authenticated user; " +
	"this call carries none (configure OAuth, or use a device token)")

// errActorNeedsAttestor refuses a hub call for a verified actor when this
// server's hub credential is not the attestor. A push or device token speaks
// for its own owner, so the hub refuses or ignores an actor beside it, and
// sending the call without the actor would run it as the wrong person.
// `scrim mcp` refuses to start in this shape (internal/cli); this holds for
// any other caller of the package.
var errActorNeedsAttestor = errors.New("this scrim mcp authenticates its users but holds a hub token that speaks for one owner; " +
	"give it the hub's attestor credential instead (--hub-attestor-file)")

// newRequest builds an authenticated request with the bearer token attached.
// A nil body sends no body; a non-nil one is wrapped in a bytes.Reader.
func (b *hubBackend) newRequest(ctx context.Context, method, rawURL string, body []byte) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, r)
	if err != nil {
		// A *url.Error here carries the whole request URL (hub base, canvas
		// id, path or key); keep only its cause, which describes the
		// malformed base.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("building hub request: %w", err)
	}
	if expected, ok := ctx.Value(expectedVersionKey{}).(string); ok {
		if err := pushclient.SetExpectedVersion(req, expected); err != nil {
			return nil, err
		}
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	// An actor and the attestor credential come together or not at all. A call
	// with an actor (from a validated OAuth token) names it to the hub in
	// X-Scrim-Actor-* on top of the attestor, the one credential the hub takes
	// an actor from. A call with none sends a push or device token alone and
	// acts as whoever that token belongs to ("admin" for the push token). The
	// other two pairings are refused here, before anything is sent.
	// localBackend, having no remote hub, ignores the actor entirely.
	a, ok := actorFromContext(ctx)
	if ok != b.attestor {
		if ok {
			return nil, errActorNeedsAttestor
		}
		return nil, errAttestorNeedsActor
	}
	if ok {
		// An actor with no email can own nothing and match no grant, and the
		// hub refuses an actor-headered request without one. An actor with no
		// subject is an agent connection the hub cannot revoke (agentconn keys
		// on it). Refuse either here, before anything is sent, rather than
		// forward a partial actor. The OAuth middleware already rejects such a
		// token; this is the one choke point every hub call passes through.
		if strings.TrimSpace(a.Email) == "" {
			return nil, errors.New("this user has no email; refusing to act on the hub without one")
		}
		if strings.TrimSpace(a.ID) == "" {
			return nil, errors.New("this user has no subject; refusing to act on the hub without one")
		}
		req.Header.Set(hdrActorID, a.ID)
		req.Header.Set(hdrActorEmail, a.Email)
		req.Header.Set(hdrActorGroups, strings.Join(a.Groups, ","))
		// The client the token was minted for lets the hub list this agent
		// connection and enforce a revocation of it. Set only when populated: a
		// token may name no client, and an empty header must stay absent rather
		// than assert an empty client id.
		if a.ClientID != "" {
			req.Header.Set(hdrActorClientID, a.ClientID)
		}
		if a.Issuer != "" {
			req.Header.Set(hdrActorIssuer, a.Issuer)
		}
	}
	return req, nil
}

// doJSON performs a JSON request/response round-trip against the hub: it
// marshals body (when non-nil) as JSON, attaches the bearer token, and
// unmarshals a 2xx response into out (when non-nil). A non-2xx status becomes
// an error including the response body.
func (b *hubBackend) doJSON(ctx context.Context, method, path string, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding request body: %w", err)
		}
	}
	req, err := b.newRequest(ctx, method, b.baseURL+path, payload)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return fmt.Errorf("calling hub (%s): %w", method, transportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	captureVersion(ctx, resp)
	data, err := readHubBody(resp)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if err := pushclient.VersionConflict(resp, data); err != nil {
			return err
		}
		return hubStatusError(resp.StatusCode, data)
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decoding hub response: %w", err)
	}
	return nil
}

// hubError is a non-2xx answer of the hub.
type hubError struct {
	status int
	detail string
}

func (e *hubError) Error() string { return fmt.Sprintf("hub responded %d: %s", e.status, e.detail) }

// hubStatusError turns a non-2xx hub response into an error. It surfaces the
// hub's JSON {"error": "..."} message when present, otherwise the raw body,
// never a URL or token.
func hubStatusError(status int, body []byte) error {
	trimmed := bytes.TrimSpace(body)
	var je struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(trimmed, &je) == nil && je.Error != "" {
		return &hubError{status, capExcerpt(je.Error)}
	}
	return &hubError{status, capExcerpt(string(trimmed))}
}

// capExcerpt bounds an error-body excerpt so a large (up to ~2 MiB) hub
// response can never balloon an error string handed back to an MCP client.
func capExcerpt(s string) string {
	const max = 1024
	if len(s) > max {
		return strings.ToValidUTF8(s[:max], "") + "... (truncated)"
	}
	return s
}

// ── canvas storage (#201): the shared scope only ────────────────────────────

// dataPath builds the machine-API path for canvas id's SHARED data, plus one
// key when key is non-empty. It is the one place a storage path is built, and
// the reason no tool argument can reach the viewer scope or the viewer purge
// route (DELETE .../data/viewers): the scope segment is the constant
// canvasdata.Shared, never caller input, and the id and key are held to their
// grammars here -- neither can hold a "/" or start with "." -- so the result
// always has exactly the shape /api/canvases/<id>/data/shared[/<key>].
func dataPath(id, key string) (string, error) {
	if canvas.ValidateID(id) != nil {
		return "", errInvalidCanvasID
	}
	p := "/api/canvases/" + url.PathEscape(id) + "/data/" + string(canvasdata.Shared)
	if key == "" {
		return p, nil
	}
	if err := canvasdata.ValidateKey(key); err != nil {
		return "", err
	}
	return p + "/" + url.PathEscape(key), nil
}

// dataKeyPath is dataPath for a call that must name a key: an empty key is an
// invalid key, never the list path.
func dataKeyPath(id, key string) (string, error) {
	if key == "" {
		return "", canvasdata.ValidateKey(key)
	}
	return dataPath(id, key)
}

// Shared keys need no JSON escaping. Allow 32 bytes per key for its size
// field and JSON punctuation, plus room for the response envelope.
const maxSharedListBytes = canvasdata.MaxSharedRecords*(canvasdata.MaxKeyLen+32) + 1024

func (b *hubBackend) ListData(ctx context.Context, id string) ([]canvasdata.KeyInfo, error) {
	p, err := dataPath(id, "")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Keys []canvasdata.KeyInfo `json:"keys"`
	}
	if err := b.doStorage(ctx, http.MethodGet, p, nil, &resp, maxSharedListBytes); err != nil {
		return nil, err
	}
	return resp.Keys, nil
}

func (b *hubBackend) GetData(ctx context.Context, id, key string) (json.RawMessage, error) {
	p, err := dataKeyPath(id, key)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Value json.RawMessage `json:"value"`
	}
	if err := b.doStorage(ctx, http.MethodGet, p, nil, &resp, maxFileBytes); err != nil {
		return nil, err
	}
	if len(resp.Value) == 0 {
		return nil, errors.New("hub returned no value")
	}
	return resp.Value, nil
}

func (b *hubBackend) SetData(ctx context.Context, id, key string, value []byte) error {
	p, err := dataKeyPath(id, key)
	if err != nil {
		return err
	}
	// The PUT route's own cap, checked the way it checks it: handlePutStorage
	// refuses a RAW body over MaxValueBytes (value_too_large) before the store
	// sees it. The store's Set alone would take a raw value up to twice that
	// and hold only its canonical form to MaxValueBytes, but no HTTP caller
	// reaches Set with one, so a padded value whose canonical form would fit
	// is refused here exactly as the hub would refuse it -- this is parity
	// with the API, not a stricter rule (TestCanvasDataHubRawValueCap pins the hub
	// side). Everything else about the value -- strict JSON, depth, duplicate
	// keys -- is the hub's call: the body is sent verbatim.
	if len(value) > canvasdata.MaxValueBytes {
		return fmt.Errorf("value_too_large: a value may be at most %d bytes", canvasdata.MaxValueBytes)
	}
	return b.doStorage(ctx, http.MethodPut, p, value, nil, maxFileBytes)
}

func (b *hubBackend) DeleteData(ctx context.Context, id, key string) error {
	p, err := dataKeyPath(id, key)
	if err != nil {
		return err
	}
	return b.doStorage(ctx, http.MethodDelete, p, nil, nil, maxFileBytes)
}

// doStorage is doJSON for the storage routes: body is sent verbatim (a PUT's
// value is already JSON text, and re-marshalling it would hide what the hub
// would refuse), and a refusal keeps the hub's stable error code. No error it
// returns carries the value, the request URL or path (so no canvas id or key),
// or any response body other than the hub's own {error, code} JSON: a
// transport error is reduced to its cause (transportError), and a refusal in
// any other shape is reported by status alone (newHubStorageError).
func (b *hubBackend) doStorage(ctx context.Context, method, path string, body []byte, out any, maxBytes int) error {
	req, err := b.newRequest(ctx, method, b.baseURL+path, body)
	if err != nil {
		return err
	}
	if ctx.Value(createOnlyKey{}) == true {
		req.Header.Set("If-None-Match", "*")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return fmt.Errorf("calling hub canvas storage (%s): %w", method, transportError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	captureVersion(ctx, resp)
	failed := resp.StatusCode < 200 || resp.StatusCode >= 300
	if failed {
		maxBytes = maxFileBytes
	}
	data, err := readHubBodyLimit(resp, maxBytes)
	if err != nil {
		return err
	}
	if failed {
		return newHubStorageError(resp, data)
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decoding hub response: %w", err)
	}
	return nil
}

// hubStorageError is a hub refusal of a storage request: its status, the
// stable code the storage routes send ({"error", "code"}; a gate refusal may
// carry none), the hub's message, and for a 429 its Retry-After.
type hubStorageError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter string
}

// newHubStorageError builds the error for a refused storage request.
//
// Only a body in the storage routes' own shape -- a JSON object carrying both a
// non-empty "error" and "code" -- is quoted. Any other body is reported by its
// status alone, with a fixed description written here, because it is not known
// to come from the hub: a proxy that echoes the request would hand back the
// value just written. That includes the hub's own gate refusals, which are
// plain text (403 "forbidden: your identity does not own this canvas", a 404
// for a canvas the caller may not see).
func newHubStorageError(resp *http.Response, body []byte) *hubStorageError {
	e := &hubStorageError{Status: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After")}
	var je struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if json.Unmarshal(bytes.TrimSpace(body), &je) == nil && je.Error != "" && je.Code != "" {
		e.Code, e.Message = je.Code, capExcerpt(je.Error)
		return e
	}
	method := ""
	if resp.Request != nil {
		method = resp.Request.Method
	}
	e.Message = statusDescription(resp.StatusCode, method)
	return e
}

// statusDescription is the fixed text a storage refusal with no hub error
// body is reported with. It never comes from the response.
func statusDescription(status int, method string) string {
	switch status {
	case http.StatusUnauthorized:
		return "the hub did not accept this server's credential"
	case http.StatusForbidden:
		if method == http.MethodPut || method == http.MethodDelete {
			return "forbidden: the identity this call acts for may not write this canvas's shared data (that needs write access to the canvas)"
		}
		return "forbidden: the identity this call acts for may not read this canvas's shared data"
	case http.StatusNotFound:
		return "not found: no such canvas, or it is not visible to the identity this call acts for"
	case http.StatusTooManyRequests:
		return "rate limited"
	default:
		return http.StatusText(status)
	}
}

func (e *hubStorageError) Error() string {
	msg := "hub responded " + strconv.Itoa(e.Status)
	if e.Code != "" {
		msg += " " + e.Code
	}
	msg += ": " + e.Message
	if e.RetryAfter != "" {
		msg += " (retry after " + e.RetryAfter + "s)"
	}
	return msg
}

// readHubBody reads a hub response body up to maxFileBytes, refusing a larger
// one outright rather than truncating it into a misleading decode error.
func readHubBody(resp *http.Response) ([]byte, error) {
	return readHubBodyLimit(resp, maxFileBytes)
}

func readHubBodyLimit(resp *http.Response, maxBytes int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("reading hub response: %w", transportError(err))
	}
	if len(data) > maxBytes {
		// Name the status: the caller hasn't checked it yet, and an oversize
		// body is as likely a proxy's error page as a bad 200.
		return nil, fmt.Errorf("hub responded %d with a body over the %d-byte limit", resp.StatusCode, maxBytes)
	}
	return data, nil
}

// errRedirectRefused is what the hub client's CheckRedirect returns.
var errRedirectRefused = errors.New("hub sent a redirect; refusing to follow it")

// transportError reduces an error from the hub HTTP client to text that names
// no address. The client wraps every failure in a *url.Error whose message
// holds the request URL -- the hub base, the canvas id, a file path or storage
// key -- and, for a refused redirect, its Location; beneath it a dial, DNS or
// TLS failure names the hub's host again. So the *url.Error is dropped, and
// what is left is allowed through only when its text is known to be safe
// (redactTransport); anything else is reported by its type alone. The original
// error stays in the chain (redactedError.Unwrap), so errors.Is and errors.As
// still see the cause -- a deadline, a *net.DNSError with its IsNotFound, a
// TLS verification error -- for code, never for display.
func transportError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return redactTransport(err)
}

// redactTransport is transportError past the *url.Error. Ordered so the
// address-bearing types are caught before the generic causes they may wrap.
func redactTransport(err error) error {
	if err == nil {
		return nil
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		// By flag, never by dns.Err: that is resolver-internal text and can
		// name the DNS server ("dial udp <resolver>:53: ...").
		switch {
		case dns.IsNotFound:
			return redactedError{msg: "lookup failed: no such host", cause: err}
		case dns.IsTimeout:
			return redactedError{msg: "lookup timed out", cause: err}
		default:
			return redactedError{msg: "lookup failed", cause: err}
		}
	}
	var hostErr x509.HostnameError
	var tlsErr *tls.CertificateVerificationError
	if errors.As(err, &hostErr) || errors.As(err, &tlsErr) {
		return redactedError{msg: "TLS verification failed", cause: err}
	}
	var op *net.OpError
	if errors.As(err, &op) {
		if op.Err == nil {
			return redactedError{msg: op.Op, cause: err}
		}
		return redactedError{msg: op.Op + ": " + redactTransport(op.Err).Error(), cause: err}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return redactedError{msg: "timed out", cause: err}
	case errors.Is(err, context.Canceled):
		return redactedError{msg: "canceled", cause: err}
	}
	var sys *os.SyscallError
	switch {
	case errors.Is(err, errRedirectRefused), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.As(err, &sys): // "connect: connection refused" -- a syscall and an errno, no address
		return err
	}
	return redactedError{msg: fmt.Sprintf("hub request failed (%T)", err), cause: err}
}

// redactedError shows msg and unwraps to the error it stands for.
type redactedError struct {
	msg   string
	cause error
}

func (e redactedError) Error() string { return e.msg }
func (e redactedError) Unwrap() error { return e.cause }
