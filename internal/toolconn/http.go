package toolconn

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"time"
)

const (
	maxRedirects = 3
	// maxAnswerBytes caps one answer of an authorization server, and
	// maxListBytes and maxResultBytes one of a tool server that is asked for its
	// tools or runs one. They count after decompression and before anything is
	// decoded.
	maxAnswerBytes = 1 << 20
	maxListBytes   = 4 << 20
	maxResultBytes = 8 << 20
)

func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// Each request has a connection of its own. What a server sends on an idle one
	// goes to the process's standard logger, and that can be the login it just got.
	// logging.CaptureStd is there for what this alone doesn't stop.
	t.DisableKeepAlives = true
	t.TLSHandshakeTimeout = 5 * time.Second
	t.ResponseHeaderTimeout = callTimeout
	t.MaxResponseHeaderBytes = 64 << 10
	return t
}

// pinned reaches only the given origins, whatever a redirect or a server's
// metadata says, and reads only so much of an answer.
type pinned struct {
	next    http.RoundTripper
	origins []string
	limit   int64
}

func (p pinned) RoundTrip(r *http.Request) (*http.Response, error) {
	if !slices.Contains(p.origins, originOf(r.URL)) {
		return nil, errOffHost
	}
	resp, err := p.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = &limited{ReadCloser: resp.Body, left: p.limit}
	return resp, nil
}

// limited fails once more than left bytes were read, so that a cut-off answer
// is never taken for a whole one.
type limited struct {
	io.ReadCloser
	left int64
}

func (l *limited) Read(b []byte) (int, error) {
	if l.left < 0 {
		return 0, errTooLarge
	}
	if int64(len(b)) > l.left+1 {
		b = b[:l.left+1]
	}
	n, err := l.ReadCloser.Read(b)
	if l.left -= int64(n); l.left < 0 {
		return n - 1, errTooLarge
	}
	return n, err
}

// metadataClient fetches public documents from one origin and follows its
// redirects there.
func (m *Manager) metadataClient(origin string) *http.Client {
	return &http.Client{
		Transport: pinned{m.transport, []string{origin}, maxAnswerBytes},
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errRedirect
			}
			return nil
		},
	}
}

// credentialClient sends credentials to one origin, and never on to where a
// redirect points.
func (m *Manager) credentialClient(origin string) *http.Client {
	return &http.Client{
		Transport:     pinned{m.transport, []string{origin}, maxAnswerBytes},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
	}
}

// bearer sends one operation's login to its server's exact address and nowhere
// else. The MCP client keeps requests of its own going, such as the one that
// ends its session, so this is also where they stop with the operation.
type bearer struct {
	m      *Manager
	op     *op
	srv    *Server
	limit  int64
	access string       // empty for a server with no sign-in
	status atomic.Int32 // the last refusal: 401, 403 or 0
	// tooLarge is set once an answer went over limit.
	tooLarge atomic.Bool
}

func (b *bearer) client() *http.Client {
	return &http.Client{
		Transport:     b,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
	}
}

func (b *bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != b.srv.URL {
		return nil, errOffHost
	}
	if b.op.ctx.Err() != nil {
		return nil, ErrEnded
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(b.op.ctx, cancel)
	r = r.Clone(ctx)
	if b.access != "" {
		r.Header.Set("Authorization", "Bearer "+b.access)
	}
	resp, err := pinned{b.m.transport, []string{b.srv.origin}, b.limit}.RoundTrip(r)
	if err != nil {
		stop()
		cancel()
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		b.status.Store(int32(resp.StatusCode)) //nolint:gosec // one of the two above
	}
	resp.Body = &ending{ReadCloser: resp.Body, tooLarge: &b.tooLarge, end: func() { stop(); cancel() }}
	return resp, nil
}

// ending runs end when the body is closed, and notes that it was too large.
type ending struct {
	io.ReadCloser
	tooLarge *atomic.Bool
	end      func()
}

func (e *ending) Read(b []byte) (int, error) {
	n, err := e.ReadCloser.Read(b)
	if errors.Is(err, errTooLarge) {
		e.tooLarge.Store(true)
	}
	return n, err
}

func (e *ending) Close() error {
	defer e.end()
	return e.ReadCloser.Close()
}

// readAll reads an answer whole, or says why it can't.
func readAll(resp *http.Response) ([]byte, error) {
	data, err := io.ReadAll(resp.Body)
	return data, errors.Join(err, resp.Body.Close())
}
