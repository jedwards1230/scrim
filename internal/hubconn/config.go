// Package hubconn is a hub's connections: named HTTP services an operator lets
// one canvas's owner reach from that canvas. It loads the operator's file, says
// which requests a connection allows, and forwards one to the service with the
// connection's own bearer token.
//
// Who may use a connection is internal/server's decision. This package never
// sees a viewer: nothing about one reaches the service. No error it returns
// carries a token, a URL, a path or anything the service answered.
package hubconn

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
)

// Limits on what the operator may configure, and the defaults for what the
// file leaves out.
const (
	maxFileBytes   = 1 << 20
	maxConnections = 64
	maxAllow       = 64

	DefaultTimeout = 30 * time.Second
	MinTimeout     = time.Second
	// MaxTimeout is below the page client's own wait (frame-connections.js), so
	// the page hears the hub's answer, not its own giving up.
	MaxTimeout = 2 * time.Minute

	DefaultMaxRequestBytes  = 64 << 10
	MaxMaxRequestBytes      = 1 << 20
	DefaultMaxResponseBytes = 8 << 20
	MaxMaxResponseBytes     = 8 << 20
)

// maxInFlight is how many requests one connection forwards at a time.
const maxInFlight = 16

// Set is every connection a hub was started with. A nil Set has none.
type Set struct {
	conns []*Connection
}

// Connection is one configured service.
type Connection struct {
	index   int
	canvas  string
	owner   string
	name    string
	token   string
	base    *url.URL
	allow   []rule
	timeout time.Duration
	maxReq  int64
	maxResp int64
	slots   chan struct{}
	client  *http.Client
}

type rule struct {
	method   string
	segments []string // "" matches any one segment
}

type fileConfig struct {
	Connections []fileConnection `json:"connections"`
}

type fileConnection struct {
	Canvas           string     `json:"canvas"`
	Owner            string     `json:"owner"`
	Name             string     `json:"name"`
	BaseURL          string     `json:"base_url"`
	TokenEnv         string     `json:"token_env"`
	TokenFile        string     `json:"token_file"`
	Allow            []fileRule `json:"allow"`
	Timeout          string     `json:"timeout"`
	MaxRequestBytes  *int64     `json:"max_request_bytes"`
	MaxResponseBytes *int64     `json:"max_response_bytes"`
}

type fileRule struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// Load reads the operator's connections file. Anything it does not fully
// understand is an error: a hub must not start with a connection narrower or
// wider than the operator wrote. Errors name the entry by position, never its
// contents.
func Load(path string) (*Set, error) {
	f, err := os.Open(path) //nolint:gosec // G304: an operator-supplied config path, not untrusted input
	if err != nil {
		return nil, fmt.Errorf("connections file: can't be opened: %w", withoutPath(err))
	}
	defer f.Close() //nolint:errcheck // read-only
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("connections file: can't be read: %w", withoutPath(err))
	}
	if len(data) > maxFileBytes {
		return nil, errors.New("connections file: larger than 1 MiB")
	}
	set, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("connections file: %w", err)
	}
	return set, nil
}

// withoutPath reduces a file error to its reason, such as "permission denied".
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return errors.New("unexpected error")
}

func parse(data []byte) (*Set, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var file fileConfig
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("not the expected JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("not the expected JSON: data after the document")
	}
	if file.Connections == nil {
		return nil, errors.New(`"connections" is missing`)
	}
	if len(file.Connections) > maxConnections {
		return nil, fmt.Errorf("more than %d connections", maxConnections)
	}
	set := &Set{}
	for i, fc := range file.Connections {
		c, err := newConnection(i, fc)
		if err != nil {
			return nil, fmt.Errorf("connections[%d]: %w", i, err)
		}
		if set.find(c.canvas, c.name) != nil {
			return nil, fmt.Errorf("connections[%d]: another connection has this canvas and name", i)
		}
		set.conns = append(set.conns, c)
	}
	return set, nil
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

func newConnection(index int, fc fileConnection) (*Connection, error) {
	c := &Connection{
		index:  index,
		canvas: fc.Canvas,
		name:   fc.Name,
		slots:  make(chan struct{}, maxInFlight),
	}
	if canvas.ValidateID(fc.Canvas) != nil {
		return nil, errors.New("canvas: not a canvas id")
	}
	if !nameRE.MatchString(fc.Name) {
		return nil, errors.New("name: must be 1-32 of a-z, 0-9 and -, starting with a letter or digit")
	}
	// An address, like the operator's: "admin" is what the push token owns, and
	// no person signs in as it.
	c.owner = account.NormalizeEmail(fc.Owner)
	if local, domain, ok := strings.Cut(c.owner, "@"); !ok || local == "" || domain == "" || strings.ContainsAny(c.owner, " \t\r\n") {
		return nil, errors.New("owner: must be the email address of the canvas's owner")
	}

	var err error
	if c.base, err = parseBaseURL(fc.BaseURL); err != nil {
		return nil, fmt.Errorf("base_url: %w", err)
	}
	if c.token, err = readToken(fc.TokenEnv, fc.TokenFile); err != nil {
		return nil, err
	}

	if len(fc.Allow) == 0 || len(fc.Allow) > maxAllow {
		return nil, fmt.Errorf("allow: needs 1 to %d entries", maxAllow)
	}
	for i, fr := range fc.Allow {
		r, err := parseRule(fr)
		if err != nil {
			return nil, fmt.Errorf("allow[%d]: %w", i, err)
		}
		c.allow = append(c.allow, r)
	}

	c.timeout = DefaultTimeout
	if fc.Timeout != "" {
		// The parse error would quote the value; the range says enough.
		c.timeout, err = time.ParseDuration(fc.Timeout)
		if err != nil || c.timeout < MinTimeout || c.timeout > MaxTimeout {
			return nil, fmt.Errorf(`timeout: must be a duration from %s to %s, such as "30s"`, MinTimeout, MaxTimeout)
		}
	}
	if c.maxReq, err = sizeLimit(fc.MaxRequestBytes, DefaultMaxRequestBytes, MaxMaxRequestBytes); err != nil {
		return nil, fmt.Errorf("max_request_bytes: %w", err)
	}
	if c.maxResp, err = sizeLimit(fc.MaxResponseBytes, DefaultMaxResponseBytes, MaxMaxResponseBytes); err != nil {
		return nil, fmt.Errorf("max_response_bytes: %w", err)
	}
	c.client = newClient()
	return c, nil
}

func sizeLimit(v *int64, def, ceiling int64) (int64, error) {
	if v == nil {
		return def, nil
	}
	if *v < 1 || *v > ceiling {
		return 0, fmt.Errorf("must be from 1 to %d", ceiling)
	}
	return *v, nil
}

func parseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "":
		return nil, errors.New("must be an absolute http or https URL")
	case u.User != nil:
		return nil, errors.New("must not carry credentials; use token_env or token_file")
	case u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#"):
		return nil, errors.New("must not have a query or fragment")
	}
	prefix := strings.TrimSuffix(u.Path, "/")
	if u.RawPath != "" || (prefix != "" && !CleanPath(prefix)) {
		return nil, errors.New("its path must be plain segments, with no encoding, dot segments or empty segments")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host, Path: prefix}, nil
}

// readToken returns the bearer from whichever one source is named. It is read
// once, at start.
func readToken(env, file string) (string, error) {
	var field, raw string
	switch {
	case (env == "") == (file == ""):
		return "", errors.New("needs exactly one of token_env and token_file")
	case env != "":
		field, raw = "token_env", os.Getenv(env)
	default:
		field = "token_file"
		data, err := os.ReadFile(file) //nolint:gosec // G304: an operator-supplied credential path, not untrusted input
		if err != nil {
			return "", errors.New("token_file: the file can't be read")
		}
		raw = string(data)
	}
	token := strings.TrimSpace(raw)
	if token == "" {
		return "", fmt.Errorf("%s: the token is unset or empty", field)
	}
	if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", fmt.Errorf("%s: the token holds a character an HTTP header can't carry", field)
	}
	return token, nil
}

// pathParam is a whole-segment parameter in an allowed path, such as {id}.
var pathParam = regexp.MustCompile(`^\{[A-Za-z][A-Za-z0-9_]*\}$`)

func parseRule(fr fileRule) (rule, error) {
	if fr.Method != http.MethodGet && fr.Method != http.MethodPost {
		return rule{}, errors.New("method: must be GET or POST")
	}
	segs, ok := strings.CutPrefix(fr.Path, "/")
	r := rule{method: fr.Method, segments: strings.Split(segs, "/")}
	for i, seg := range r.segments {
		switch {
		case pathParam.MatchString(seg):
			r.segments[i] = ""
		case !cleanSegment(seg):
			ok = false
		}
	}
	if !ok {
		return rule{}, errors.New("path: must start with / and hold plain segments or {name} parameters, with no encoding, dot segments or empty segments")
	}
	return r, nil
}

// MaxPathBytes bounds the path part of a request.
const MaxPathBytes = 1024

// CleanPath reports whether p is an absolute path every parser reads the same
// way: each segment is letters, digits and - . _ ~ only, and none is empty,
// "." or "..". Percent signs are not among them, so an encoded slash, dot or
// control character can't be spelled at all, and a trailing slash is an empty
// segment.
func CleanPath(p string) bool {
	rest, ok := strings.CutPrefix(p, "/")
	if !ok || len(p) > MaxPathBytes {
		return false
	}
	for _, seg := range strings.Split(rest, "/") {
		if !cleanSegment(seg) {
			return false
		}
	}
	return true
}

func cleanSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	for i := range len(seg) {
		switch b := seg[i]; {
		case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z', '0' <= b && b <= '9':
		case b == '-', b == '.', b == '_', b == '~':
		default:
			return false
		}
	}
	return true
}

// Any reports whether there is any connection at all.
func (s *Set) Any() bool { return s != nil && len(s.conns) > 0 }

// UsesToken reports whether a connection's bearer is one of tokens. The hub
// refuses to start then: it would be sending its own credential to the service.
func (s *Set) UsesToken(tokens ...string) bool {
	if s == nil {
		return false
	}
	return slices.ContainsFunc(s.conns, func(c *Connection) bool { return slices.Contains(tokens, c.token) })
}

// Names lists canvasID's connections whose configured owner address satisfies
// isOwner, in file order.
func (s *Set) Names(canvasID string, isOwner func(address string) bool) []string {
	names := []string{}
	if s == nil {
		return names
	}
	for _, c := range s.conns {
		if c.canvas == canvasID && isOwner(c.owner) {
			names = append(names, c.name)
		}
	}
	return names
}

// Find returns canvasID's connection called name when its configured owner
// address satisfies isOwner, or nil.
func (s *Set) Find(canvasID, name string, isOwner func(address string) bool) *Connection {
	if c := s.find(canvasID, name); c != nil && isOwner(c.owner) {
		return c
	}
	return nil
}

func (s *Set) find(canvasID, name string) *Connection {
	if s == nil {
		return nil
	}
	for _, c := range s.conns {
		if c.canvas == canvasID && c.name == name {
			return c
		}
	}
	return nil
}

// Allows reports whether the operator lets this method and path through.
func (c *Connection) Allows(method, path string) bool {
	if !CleanPath(path) {
		return false
	}
	segs := strings.Split(path[1:], "/")
	return slices.ContainsFunc(c.allow, func(r rule) bool {
		return r.method == method && slices.EqualFunc(r.segments, segs, func(want, got string) bool {
			return want == "" || want == got
		})
	})
}

// Index is the connection's position in the file: what a log line names it by.
func (c *Connection) Index() int { return c.index }

// MaxRequestBytes is the largest request body the connection forwards.
func (c *Connection) MaxRequestBytes() int64 { return c.maxReq }
