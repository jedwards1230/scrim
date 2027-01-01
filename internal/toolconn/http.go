package toolconn

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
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
	return boundTransport(http.DefaultTransport.(*http.Transport).Clone())
}

func boundTransport(t *http.Transport) *http.Transport {
	// Each request has a connection of its own. What a server sends on an idle one
	// goes to the process's standard logger, and that can be the login it just got.
	// logging.CaptureStd is there for what this alone doesn't stop.
	t.DisableKeepAlives = true
	t.TLSHandshakeTimeout = 5 * time.Second
	t.ResponseHeaderTimeout = callTimeout
	t.MaxResponseHeaderBytes = 64 << 10
	return t
}

var errPublicEndpoint = fault("personal connectors need a public HTTPS address on port 443")

// checkPersonalURL checks the URL itself, without resolving a name. A name is
// resolved and checked at each dial, not when a connector is saved.
func checkPersonalURL(u *url.URL) error {
	if u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" {
		return errPublicEndpoint
	}
	host, port := u.Hostname(), u.Port()
	if port != "" && port != "443" {
		return errPublicEndpoint
	}
	authority := host
	if port != "" {
		authority = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	if authority != u.Host || !publicHost(host) {
		return errPublicEndpoint
	}
	return nil
}

func publicHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		// An IPv4 address should be written as an IPv4 address.
		return publicIP(ip)
	}
	// Require a qualified ASCII DNS name (use punycode for IDNs). A final label
	// starting with a digit is also ambiguous with browser IPv4 parsing.
	dot := strings.LastIndexByte(host, '.')
	if dot < 0 || len(host) > 253 {
		return false
	}
	last := host[dot+1:]
	if last == "" || !asciiLetter(last[0]) {
		return false
	}
	switch strings.ToLower(last) {
	case "localhost", "local", "internal", "onion", "invalid", "test", "example", "alt", "arpa":
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if !asciiLetter(c) && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func asciiLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

// In addition to netip's private/non-unicast ranges, reject special-purpose
// networks such as shared carrier space, benchmarking, and documentation.
var specialIPv4 = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"),
	netip.MustParsePrefix("192.52.193.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.175.48.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

var (
	globalIPv6  = netip.MustParsePrefix("2000::/3")
	specialIPv6 = [...]netip.Prefix{
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("2620:4f:8000::/48"),
		netip.MustParsePrefix("3ffe::/16"),
		netip.MustParsePrefix("3fff::/20"),
	}
)

func publicIP(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	if ip.Is4() {
		for _, p := range specialIPv4 {
			if p.Contains(ip) {
				return false
			}
		}
		return true
	}
	// The allocated global-unicast block excludes mapped, compatible, NAT64,
	// site-local, and other non-public IPv6 forms.
	if !globalIPv6.Contains(ip) {
		return false
	}
	for _, p := range specialIPv6 {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

type publicDialer struct {
	lookup func(context.Context, string, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
}

func (d publicDialer) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "443" || !publicHost(host) {
		return nil, errPublicEndpoint
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if ip, err := netip.ParseAddr(host); err == nil {
		return d.dial(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	// The trailing dot keeps the system's DNS search domains out of this lookup.
	ips, err := d.lookup(ctx, "ip", host+".")
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errPublicEndpoint
	}
	for _, ip := range ips {
		// The resolver can return an A record in IPv4-mapped form. Validate
		// the actual IPv4 and dial it in that form; never dial a mapped IPv6.
		if ip.Zone() != "" || !publicIP(ip.Unmap()) {
			return nil, errPublicEndpoint
		}
	}
	deadline, _ := ctx.Deadline()
	for i, ip := range ips {
		// A stalled address gets only its share of the remaining dial budget.
		attempt := ctx
		done := func() {}
		if remaining := len(ips) - i; remaining > 1 {
			attempt, done = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(remaining))
		}
		// No second DNS lookup: TLS still uses the request's original hostname.
		conn, dialErr := d.dial(attempt, network, net.JoinHostPort(ip.Unmap().String(), port))
		done()
		if dialErr == nil {
			return conn, nil
		}
		err = dialErr
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, err
}

type personalHTTP struct{ transport *http.Transport }

func newPersonalTransport() http.RoundTripper {
	resolver := &net.Resolver{PreferGo: true, StrictErrors: true}
	dialer := publicDialer{resolver.LookupNetIP, (&net.Dialer{}).DialContext}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	// Build a separate transport: no environment proxy or alternate TLS dialer
	// may bypass the public-address check.
	return personalHTTP{boundTransport(&http.Transport{DialContext: dialer.dialContext, Protocols: protocols})}
}

func (p personalHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := checkPersonalURL(r.URL); err != nil {
		return nil, err
	}
	return p.transport.RoundTrip(r)
}

func (m *Manager) transportFor(srv *Server) http.RoundTripper {
	if srv.Personal {
		return m.personalTransport
	}
	return m.transport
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
func (m *Manager) metadataClient(srv *Server, origin string) *http.Client {
	return &http.Client{
		Transport: pinned{m.transportFor(srv), []string{origin}, maxAnswerBytes},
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
func (m *Manager) credentialClient(srv *Server, origin string) *http.Client {
	return &http.Client{
		Transport:     pinned{m.transportFor(srv), []string{origin}, maxAnswerBytes},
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
	resp, err := pinned{b.m.transportFor(b.srv), []string{b.srv.origin}, b.limit}.RoundTrip(r)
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
