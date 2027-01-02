// Package grantclient is the client side of a hub's per-canvas sharing grants
// (/api/canvases/{id}/grants), used by `scrim share`, `scrim grants` and
// `scrim unshare`. It talks only to a hub, never to the local daemon, and sends
// the caller's token as a bearer header.
package grantclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
)

const (
	requestTimeout = 30 * time.Second
	// maxResponse bounds how much of a hub response is read.
	maxResponse = 2 << 20
	// maxExcerpt bounds how much of an unrecognized error body is quoted.
	maxExcerpt = 512
)

// ErrUnauthorized means the hub does not accept the token at all.
var ErrUnauthorized = errors.New("the hub rejected the token")

// httpClient never follows a redirect: net/http replays a redirected POST or
// DELETE as a GET, which could make a share or a revocation that never happened
// look like it worked.
var httpClient = &http.Client{
	Timeout:       requestTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Created is a grant the hub just recorded. LinkSecret is set for a link grant
// only, and the hub returns it this once.
type Created struct {
	Kind       string `json:"kind"`
	Target     string `json:"target"`
	LinkID     string `json:"link_id"`
	LinkSecret string `json:"link_secret"`
}

// List is a canvas's owner and current grants. It never carries a link secret.
type List struct {
	Owner  string                  `json:"owner"`
	Grants []apiclient.CanvasGrant `json:"grants"`
}

// Create adds a grant or updates its role when explicitly supplied.
func Create(ctx context.Context, hubURL, token, id, kind, target, role string) (Created, error) {
	if !canvas.ValidGrantRole(kind, role) {
		return Created{}, canvas.ErrInvalidGrantRole
	}
	grant := map[string]string{"kind": kind, "target": target}
	if role != "" {
		grant["role"] = role
	}
	body, err := json.Marshal(grant)
	if err != nil {
		return Created{}, fmt.Errorf("encoding the grant: %w", err)
	}
	var out Created
	if err := do(ctx, http.MethodPost, grantsURL(hubURL, id), token, body, &out); err != nil {
		return Created{}, err
	}
	return out, nil
}

// Get returns canvas id's owner and grants.
func Get(ctx context.Context, hubURL, token, id string) (List, error) {
	var out List
	if err := do(ctx, http.MethodGet, grantsURL(hubURL, id), token, nil, &out); err != nil {
		return List{}, err
	}
	return out, nil
}

// Delete removes the grant of one kind on canvas id that ref addresses: a link
// id, a user's email, a group's name, or "everyone". A hub older than the kind
// parameter ignores it and removes every grant ref names.
func Delete(ctx context.Context, hubURL, token, id, kind, ref string) error {
	target := grantsURL(hubURL, id) + "/" + url.PathEscape(ref) + "?kind=" + url.QueryEscape(kind)
	return do(ctx, http.MethodDelete, target, token, nil, nil)
}

func grantsURL(hubURL, id string) string {
	return strings.TrimRight(hubURL, "/") + "/api/canvases/" + url.PathEscape(id) + "/grants"
}

// do sends one request and decodes a 2xx JSON answer into out.
func do(ctx context.Context, method, target, token string, body []byte, out any) error {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, r)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := httpClient.Do(req) //nolint:gosec // G704: the target is the hub URL the person passed or logged in to
	if err != nil {
		return fmt.Errorf("reaching the hub: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return fmt.Errorf("reading the hub's response: %w", err)
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return ErrUnauthorized
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return fmt.Errorf("the hub redirected the request (%d) instead of answering it; check the hub URL, https included", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return statusError(resp.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decoding the hub's response: %w", err)
	}
	return nil
}

// statusError reports the hub's own {"error": ...} message when there is one.
func statusError(status int, body []byte) error {
	var je struct {
		Error string `json:"error"`
	}
	msg := string(bytes.TrimSpace(body))
	if json.Unmarshal(body, &je) == nil && je.Error != "" {
		msg = je.Error
	}
	if len(msg) > maxExcerpt {
		msg = msg[:maxExcerpt] + "... (truncated)"
	}
	return fmt.Errorf("hub responded %d: %s", status, msg)
}
