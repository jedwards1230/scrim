package hubconn

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Why a request got no usable answer. Each is fixed text: what the service
// said, and where it is, stay out of it.
var (
	ErrBusy         = errors.New("too many requests in flight")
	ErrTimeout      = errors.New("no complete answer in time")
	ErrUnreachable  = errors.New("the exchange with the service failed")
	ErrCredential   = errors.New("the service refused the connection's token")
	ErrRedirect     = errors.New("the service answered with a redirect")
	ErrStatus       = errors.New("the service answered with an unusable status")
	ErrEncoding     = errors.New("the service answered with an encoded body")
	ErrContentType  = errors.New("the service answered with a content type that is not allowed")
	ErrResponseSize = errors.New("the service's answer is over max_response_bytes")
)

// relayedTypes are the only content types passed back, exactly as spelled here:
// parameters are dropped.
var relayedTypes = []string{"application/json", "model/gltf-binary", "application/octet-stream"}

var etagRE = regexp.MustCompile(`^(?:W/)?"[!#-~]{0,256}"$`)

// ValidETag reports whether tag is a single entity tag, safe as a header value.
func ValidETag(tag string) bool { return etagRE.MatchString(tag) }

// peekBytes is how much of an answer is read before its status is passed on, so
// a small one is checked whole and a broken one is still an error, not a cut-off
// body.
const peekBytes = 32 << 10

// maxRetryAfter is the longest Retry-After passed on.
const maxRetryAfter = 24 * time.Hour

// Request is what a connection forwards, and all of it.
type Request struct {
	Method string
	Path   string // must satisfy Allows
	Query  url.Values
	Body   []byte // JSON; empty means none
	ETag   string // sent as If-None-Match when set
}

// Response is the service's answer, reduced to what may be passed back. The
// caller must Close it.
type Response struct {
	Status      int
	ContentType string // one of relayedTypes, or "" with no body
	ETag        string // "" when absent or malformed
	RetryAfter  int    // seconds, or -1
	Length      int64  // body length, or -1 when it is not known yet

	body    io.Reader
	limit   int64
	read    int64
	fail    func() error // what a failed read means
	release func()
}

func newClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			// No proxy: HTTP_PROXY would send the bearer somewhere the operator's
			// file does not name.
			Proxy:                  nil,
			DialContext:            (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:    10 * time.Second,
			DisableCompression:     true,
			MaxIdleConnsPerHost:    4,
			IdleConnTimeout:        90 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Do forwards one request. The caller has checked Allows. Every error is one of
// this package's, and the connection's timeout covers the whole exchange, body
// included.
func (c *Connection) Do(ctx context.Context, req Request) (*Response, error) {
	select {
	case c.slots <- struct{}{}:
	default:
		return nil, ErrBusy
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	in, err := c.send(ctx, req)
	if err != nil {
		cancel()
		<-c.slots
		return nil, err
	}
	// Once: a second release would free another request's place, or block when
	// there is none.
	release := sync.OnceFunc(func() {
		_ = in.Body.Close()
		cancel()
		<-c.slots
	})
	resp, err := c.reduce(ctx, in)
	if err != nil {
		release()
		return nil, err
	}
	resp.release = release
	return resp, nil
}

func (c *Connection) send(ctx context.Context, req Request) (*http.Response, error) {
	target := *c.base
	target.Path += req.Path
	target.RawQuery = req.Query.Encode()
	var body io.Reader
	if len(req.Body) > 0 {
		body = bytes.NewReader(req.Body)
	}
	// Built from nothing: no header of the viewer's request can get here.
	out, err := http.NewRequestWithContext(ctx, req.Method, target.String(), body)
	if err != nil {
		return nil, ErrUnreachable
	}
	out.Header.Set("Authorization", "Bearer "+c.token)
	out.Header.Set("User-Agent", "scrim-hub")
	out.Header.Set("Accept", strings.Join(relayedTypes, ", "))
	out.Header.Set("Accept-Encoding", "identity")
	if body != nil {
		out.Header.Set("Content-Type", "application/json")
	}
	if req.ETag != "" {
		out.Header.Set("If-None-Match", req.ETag)
	}
	in, err := c.client.Do(out)
	if err != nil {
		return nil, failure(ctx)
	}
	return in, nil
}

// failure drops an exchange's own error, which names the URL.
func failure(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrTimeout
	}
	return ErrUnreachable
}

func (c *Connection) reduce(ctx context.Context, in *http.Response) (*Response, error) {
	switch code := in.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusProxyAuthRequired:
		return nil, ErrCredential
	case code >= 300 && code < 400 && code != http.StatusNotModified:
		return nil, ErrRedirect
	case code < 200 || code > 599:
		return nil, ErrStatus
	}
	resp := &Response{Status: in.StatusCode, RetryAfter: -1, limit: c.maxResp, fail: func() error { return failure(ctx) }}
	if tag := in.Header.Get("ETag"); ValidETag(tag) {
		resp.ETag = tag
	}
	if secs, err := strconv.Atoi(in.Header.Get("Retry-After")); err == nil && secs >= 0 && secs <= int(maxRetryAfter/time.Second) {
		resp.RetryAfter = secs
	}
	if in.StatusCode == http.StatusNoContent || in.StatusCode == http.StatusResetContent || in.StatusCode == http.StatusNotModified {
		resp.body = http.NoBody
		return resp, nil
	}

	if enc := in.Header.Values("Content-Encoding"); len(enc) > 1 || (len(enc) == 1 && enc[0] != "" && enc[0] != "identity") {
		return nil, ErrEncoding
	}
	if in.ContentLength > c.maxResp {
		return nil, ErrResponseSize
	}
	buf := bufio.NewReaderSize(in.Body, peekBytes)
	head, err := buf.Peek(peekBytes)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, failure(ctx)
	}
	if int64(len(head)) > c.maxResp {
		return nil, ErrResponseSize
	}
	resp.body, resp.Length = buf, in.ContentLength
	if err != nil {
		resp.Length = int64(len(head)) // all of it
	}
	if len(head) == 0 {
		return resp, nil
	}
	types := in.Header.Values("Content-Type")
	if len(types) != 1 {
		return nil, ErrContentType
	}
	mt, _, err := mime.ParseMediaType(types[0])
	if err != nil {
		return nil, ErrContentType
	}
	if !slices.Contains(relayedTypes, mt) {
		return nil, ErrContentType
	}
	resp.ContentType = mt
	return resp, nil
}

// Read reads the body. It ends with io.EOF only once the whole body arrived
// within the limits.
func (r *Response) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.read += int64(n)
	if r.read > r.limit {
		return 0, ErrResponseSize
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, r.fail()
	}
	return n, err
}

// Close ends the exchange and frees its place. Closing again does nothing.
func (r *Response) Close() { r.release() }
