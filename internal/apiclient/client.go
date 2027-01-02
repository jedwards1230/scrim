// Package apiclient is a thin HTTP client for scrim's daemon control API
// (/api/*), used by the CLI to talk to a running daemon.
package apiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Client talks to one daemon's control API.
type Client struct {
	baseURL string
	token   string
	// bearer sends token in an Authorization header, as a hub wants it, instead
	// of in the URL.
	bearer bool
	http   *http.Client
}

// defaultTimeout bounds every request this client makes. These are
// loopback/LAN control-plane calls (status/create/list/delete/stop), not
// long-running operations — live reload is a separate SSE connection the
// browser's EventSource manages directly, so it's unaffected by this
// timeout. A stuck or unresponsive daemon must not hang the CLI forever.
const defaultTimeout = 10 * time.Second

// maxResponseBytes bounds what is read of an answer. A list of thousands of
// canvases fits many times over.
const maxResponseBytes = 64 << 20

// New returns a Client for the daemon at baseURL (e.g. "http://127.0.0.1:7777"),
// with no capability token attached. Use NewWithToken for a daemon that has
// auth enabled — an unauthenticated Client talking to such a daemon gets
// 401 on every call.
func New(baseURL string) *Client {
	return &Client{
		baseURL: baseURL,
		http:    &http.Client{Timeout: defaultTimeout},
	}
}

// NewWithToken returns a Client for the daemon at baseURL that attaches
// token as a "?t=" query parameter on every request — the same mechanism a
// browser uses on its first hit. token may be empty (e.g. the daemon was
// started with --no-auth), in which case this behaves exactly like New.
func NewWithToken(baseURL, token string) *Client {
	c := New(baseURL)
	c.token = token
	return c
}

// NewHub returns a Client for a hub, which takes token as a bearer header. It
// never follows a redirect: net/http replays a redirected POST as a GET, which
// could make a create that never happened look like it worked.
func NewHub(baseURL, token string) *Client {
	c := NewWithToken(baseURL, token)
	c.bearer = true
	c.http.Timeout = 30 * time.Second
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// ConnectedServer is a caller's connector and the tools enabled for discovery.
// It contains no login credentials.
type ConnectedServer struct {
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Transport string   `json:"transport"`
	Auth      string   `json:"auth"`
	Issuer    string   `json:"issuer,omitempty"`
	Tools     []string `json:"tools"`
}

// ConnectedServersResponse mirrors GET /api/connected-servers.
type ConnectedServersResponse struct {
	Servers []ConnectedServer `json:"servers"`
}

// StatusResponse mirrors GET /api/status.
type StatusResponse struct {
	PID                int       `json:"pid"`
	Host               string    `json:"host"`
	Port               int       `json:"port"`
	Version            string    `json:"version"`
	StartedAt          time.Time `json:"started_at"`
	UptimeSeconds      float64   `json:"uptime_seconds"`
	CanvasCount        int       `json:"canvas_count"`
	IdleTimeoutSeconds float64   `json:"idle_timeout_seconds"`
	IdleSeconds        float64   `json:"idle_seconds"`
	SSEClients         int       `json:"sse_clients"`
	Active             bool      `json:"active"`
	// HubMode is "open" or "accounts" on a hub (see docs/hub.md, "Hub
	// modes") and absent on the local daemon.
	HubMode string `json:"hub_mode,omitempty"`
}

// CanvasResponse mirrors one canvas entry from /api/canvases.
type CanvasResponse struct {
	ID          string   `json:"id"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Labels      []string `json:"labels,omitempty"` // applied labels, hub only
	// Icon and Color are always populated: Icon is either the custom value
	// given at creation time or a deterministic default derived from ID,
	// and Color is always derived from ID (see internal/canvas.DefaultIcon
	// / DefaultColor).
	Icon       string    `json:"icon"`
	Color      string    `json:"color"`
	Dir        string    `json:"dir"`
	URL        string    `json:"url"`
	ModifiedAt time.Time `json:"modified_at"`
	SSEClients int       `json:"sse_clients"`
	// Owner and Grants describe the canvas's ownership + sharing (hub mode).
	// Additive and omitempty: the default daemon leaves them empty and older
	// clients that don't know the fields ignore them. Owner is a principal id
	// (email; "admin" for legacy). Grants mirrors internal/canvas.Grant, but the
	// server never populates a link grant's secret hash into this response.
	Owner  string        `json:"owner,omitempty"`
	Grants []CanvasGrant `json:"grants,omitempty"`
	// Visibility summarizes who can see the canvas (hub mode only; nil and
	// omitted on the default daemon). Additive, descriptive only.
	Visibility *Visibility `json:"visibility,omitempty"`
	// CanEdit is set by a hub's list only: whether the caller's role lets it
	// change files and restore snapshots. Descriptive only.
	CanEdit bool `json:"can_edit,omitempty"`
}

// CanvasGrant is one sharing entry in a CanvasResponse, so a hub UI can render
// who a canvas is shared with. It carries no secret -- a link grant's stored
// hash is never serialized here, only its public id + kind.
type CanvasGrant struct {
	Role   string `json:"role,omitempty"`   // viewer (default), commenter, contributor (user/group only), or editor
	Kind   string `json:"kind"`             // "user" | "group" | "everyone" | "link"
	Target string `json:"target,omitempty"` // email (user) or group name (group)
	LinkID string `json:"link_id,omitempty"`
	// Pending marks, on an Accounts hub, a user grant to an address no account
	// is bound to yet: it matches nobody until a verified sign-in binds the
	// address, and then only that account.
	Pending bool `json:"pending,omitempty"`
}

// DeletedCanvas is a canvas in a hub's Recently deleted.
type DeletedCanvas struct {
	// DeletedID names it there. ID is the canvas ID it had, which may be in use
	// again.
	DeletedID string `json:"deleted_id"`
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	Icon      string `json:"icon"`
	Color     string `json:"color"`
	// Owner is told only to the admin. Everybody else sees their own.
	Owner           string    `json:"owner,omitempty"`
	DeletedAt       time.Time `json:"deleted_at"`
	RestorableUntil time.Time `json:"restorable_until"`
	SizeBytes       int64     `json:"size_bytes"`
}

// DeleteResponse is a hub's answer to a delete that can be undone. Without the
// time, the canvas is gone for good.
type DeleteResponse struct {
	DeletedID       string    `json:"deleted_id,omitzero"`
	RestorableUntil time.Time `json:"restorable_until,omitzero"`
}

// ErrStatus is returned when the daemon responds with a non-2xx status.
type ErrStatus struct {
	Code int
	Body string
	// Hub is set when a hub answered rather than the local daemon.
	Hub bool
}

// Error reports the daemon's status code and the (trimmed) response body, so a
// CLI error line names both what failed and what the daemon said about it.
func (e *ErrStatus) Error() string {
	if e.Hub {
		return fmt.Sprintf("the hub responded %d: %s", e.Code, e.Body)
	}
	return fmt.Sprintf("daemon responded %d: %s", e.Code, e.Body)
}

// Status calls GET /api/status.
func (c *Client) Status(ctx context.Context) (*StatusResponse, error) {
	var resp StatusResponse
	if err := c.do(ctx, http.MethodGet, "/api/status", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CreateCanvas calls POST /api/canvases. description and icon may be empty
// -- an empty icon lets the daemon derive a deterministic default from id
// (see internal/canvas.DefaultIcon).
func (c *Client) CreateCanvas(ctx context.Context, id, title, description, icon string) (*CanvasResponse, error) {
	body := struct {
		ID          string `json:"id"`
		Title       string `json:"title,omitempty"`
		Description string `json:"description,omitempty"`
		Icon        string `json:"icon,omitempty"`
	}{ID: id, Title: title, Description: description, Icon: icon}
	var resp CanvasResponse
	if err := c.do(ctx, http.MethodPost, "/api/canvases", body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListCanvases calls GET /api/canvases.
func (c *Client) ListCanvases(ctx context.Context) ([]CanvasResponse, error) {
	var resp []CanvasResponse
	if err := c.do(ctx, http.MethodGet, "/api/canvases", nil, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// DeleteCanvas calls DELETE /api/canvases/<id>.
func (c *Client) DeleteCanvas(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/api/canvases/"+url.PathEscape(id), nil, nil)
}

// ListDeleted calls a hub's GET /api/deleted-canvases.
func (c *Client) ListDeleted(ctx context.Context) ([]DeletedCanvas, error) {
	var resp []DeletedCanvas
	if err := c.do(ctx, http.MethodGet, "/api/deleted-canvases", nil, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// RestoreDeleted has a hub bring back what ListDeleted calls deletedID, as canvas
// id, or with "" as the one it was.
func (c *Client) RestoreDeleted(ctx context.Context, deletedID, id string) (*CanvasResponse, error) {
	body := struct {
		ID string `json:"id,omitempty"`
	}{id}
	var resp CanvasResponse
	if err := c.do(ctx, http.MethodPost, "/api/deleted-canvases/"+url.PathEscape(deletedID)+"/restore", body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Stop calls POST /api/stop.
func (c *Client) Stop(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/api/stop", nil, nil)
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding request body: %w", err)
		}
		reader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.bearer {
		req.Header.Set("Authorization", "Bearer "+c.token)
	} else if c.token != "" {
		q := req.URL.Query()
		q.Set("t", c.token)
		req.URL.RawQuery = q.Encode()
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// A *url.Error quotes the whole URL, which carries the daemon's token.
		if ue := new(url.Error); errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("calling %s %s: %w", method, path, err)
	}
	defer resp.Body.Close() //nolint:errcheck // response body close error is not actionable

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("reading response from %s %s: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &ErrStatus{Code: resp.StatusCode, Body: string(bytes.TrimSpace(data)), Hub: c.bearer}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decoding response from %s %s: %w", method, path, err)
	}
	return nil
}

// IsNotFound reports whether err is an ErrStatus with a 404 status.
func IsNotFound(err error) bool {
	var se *ErrStatus
	if errors.As(err, &se) {
		return se.Code == http.StatusNotFound
	}
	return false
}
