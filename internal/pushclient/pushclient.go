// Package pushclient implements the client side of `scrim push`: packing a
// local canvas directory into an uncompressed tar archive, POSTing it to a
// hub's /api/push/<id> endpoint (see internal/server's hub mode), and
// (optionally, via Watch) re-pushing on every local change. It is imported
// only by the push and post verbs and the MCP push tool -- the default `scrim add`/`serve` path
// never touches this package.
package pushclient

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/hubhttp"
)

// pushTimeout bounds a single push request -- these are local-network calls
// to a hub the caller controls, not long-running operations.
const pushTimeout = 30 * time.Second

// Pack tars dir's contents into an uncompressed archive of relative paths.
// Only regular files and directories are included; a symlink, device, or
// fifo encountered while walking dir is silently skipped rather than
// erroring, mirroring the hub's own extraction policy of never trusting
// anything but plain files/directories. dir itself may be a symlink.
func Pack(dir string) ([]byte, error) {
	// Walk doesn't enter a symlinked root, and pushing the empty archive that
	// leaves would empty the canvas on the hub.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("packing: %w", err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	walkErr := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)

		switch {
		case info.Mode().IsDir():
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return fmt.Errorf("building tar header for %s: %w", rel, err)
			}
			hdr.Name = rel + "/"
			return tw.WriteHeader(hdr)
		case info.Mode().IsRegular():
			return packFile(tw, path, rel, info)
		default:
			// Symlinks, devices, fifos: skip rather than error -- a push is
			// best-effort over whatever a canvas directory happens to
			// contain, and the hub would reject these entry types anyway.
			return nil
		}
	})
	if walkErr != nil {
		return nil, fmt.Errorf("packing %s: %w", dir, walkErr)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("closing tar writer: %w", err)
	}
	return buf.Bytes(), nil
}

// PackFile returns the archive of a canvas that holds only this file.
func PackFile(name string, content []byte) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))})
	if err == nil {
		_, err = tw.Write(content)
	}
	if err = errors.Join(err, tw.Close()); err != nil {
		return nil, fmt.Errorf("packing %s: %w", name, err)
	}
	return buf.Bytes(), nil
}

func packFile(tw *tar.Writer, path, rel string, info os.FileInfo) error {
	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return fmt.Errorf("building tar header for %s: %w", rel, err)
	}
	hdr.Name = rel
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("writing tar header for %s: %w", rel, err)
	}
	f, err := os.Open(path) //nolint:gosec // path comes from filepath.Walk under a caller-provided local canvas directory
	if err != nil {
		return fmt.Errorf("opening %s: %w", rel, err)
	}
	defer func() { _ = f.Close() }()
	if _, err := io.Copy(tw, f); err != nil {
		return fmt.Errorf("copying %s into archive: %w", rel, err)
	}
	return nil
}

// pushResponse mirrors the hub's POST /api/push/<id> JSON body.
type pushResponse struct {
	ID         string                `json:"id"`
	URL        string                `json:"url"`
	Owner      string                `json:"owner"`
	Visibility *apiclient.Visibility `json:"visibility"`
}

// Result is the outcome of a successful Push.
type Result struct {
	// URL is the canvas's full URL on the hub.
	URL string
	// Owner is the principal the hub recorded as the canvas's owner -- decided
	// by the token the push carried. Empty when the hub predates ownership
	// reporting.
	Owner string
	// Visibility summarizes who can see the canvas; nil when the hub predates
	// ownership reporting.
	Visibility *apiclient.Visibility
}

// Push POSTs the tar archive in data to hubURL's push endpoint for id,
// authenticated with token as a bearer credential ("Authorization: Bearer
// <token>"); title/description/icon ride along as URL query parameters (an
// empty one is simply omitted). It returns the canvas's full URL on the hub
// plus the owner and visibility the hub reported, or an error including the
// response body for a non-2xx status.
func Push(ctx context.Context, hubURL, id, token, title, description, icon string, data []byte, expectedVersion string) (Result, error) {
	return send(ctx, http.MethodPost, hubURL, id, token, title, description, icon, data, expectedVersion)
}

// Post puts one file in a canvas of its own on hubURL. The hub refuses it when
// canvas id holds anything but an earlier file of that name. An empty title
// keeps the canvas's title, or is the file name for a new canvas. See Push for
// the rest.
func Post(ctx context.Context, hubURL, id, token, name string, content []byte, title, expectedVersion string) (Result, error) {
	data, err := PackFile(name, content)
	if err != nil {
		return Result{}, err
	}
	return send(ctx, http.MethodPut, hubURL, id, token, title, "", "", data, expectedVersion)
}

// maxResponseBytes bounds what is read of a hub's answer to a push.
const maxResponseBytes = 1 << 20

// ErrPostUnsupported is a post refused because the hub has no such request.
// The post must not fall back to a push, which would replace the whole canvas
// whatever it held.
var ErrPostUnsupported = errors.New("this hub is too old to take posted files, and nothing was changed; upgrade scrim on the hub, or use push to replace a whole canvas")

// PostUnsupported returns ErrPostUnsupported when resp, the answer to a post,
// means the hub predates posting.
func PostUnsupported(resp *http.Response) error {
	if resp.StatusCode == http.StatusMethodNotAllowed && resp.Request.Method == http.MethodPut {
		return ErrPostUnsupported
	}
	return nil
}

func send(ctx context.Context, method, hubURL, id, token, title, description, icon string, data []byte, expectedVersion string) (Result, error) {
	base := strings.TrimRight(hubURL, "/")
	u, err := url.Parse(base + "/api/push/" + url.PathEscape(id))
	if err != nil {
		return Result{}, fmt.Errorf("building push URL: %w", err)
	}
	q := u.Query()
	if title != "" {
		q.Set("title", title)
	}
	if description != "" {
		q.Set("description", description)
	}
	if icon != "" {
		q.Set("icon", icon)
	}
	u.RawQuery = q.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, pushTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, u.String(), bytes.NewReader(data))
	if err != nil {
		return Result{}, fmt.Errorf("building push request: %w", err)
	}
	if err := SetExpectedVersion(req, expectedVersion); err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := hubhttp.Client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("pushing to %s: %w", hubURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if err := hubhttp.Redirected(resp); err != nil {
		return Result{}, fmt.Errorf("nothing was published: %w", err)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return Result{}, fmt.Errorf("reading push response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if err := PostUnsupported(resp); err != nil {
			return Result{}, err
		}
		if err := VersionConflict(resp, body); err != nil {
			return Result{}, fmt.Errorf("push %s: %w", id, err)
		}
		if method == http.MethodPut {
			var refusal struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(body, &refusal) == nil && refusal.Error != "" {
				body = []byte(refusal.Error)
			}
			return Result{}, fmt.Errorf("%s answered %d: %s", hubURL, resp.StatusCode, bytes.TrimSpace(body))
		}
		return Result{}, fmt.Errorf("push to %s failed (%d): %s", hubURL, resp.StatusCode, bytes.TrimSpace(body))
	}

	var parsed pushResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Result{}, fmt.Errorf("decoding push response: %w", err)
	}
	return Result{URL: base + parsed.URL, Owner: parsed.Owner, Visibility: parsed.Visibility}, nil
}
