package toolconn

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/version"
)

const (
	callTimeout = 30 * time.Second
	// maxListedTools caps what a server can make the hub read through, page
	// after page.
	maxListedTools = 5000
)

// ToolCheck compares the tools the operator listed with what the server has.
type ToolCheck struct {
	Listed int
	// Usable are the listed tools that exist and that the server marks as only
	// reading. The mark is the server's word: it is not what keeps a login from
	// changing things.
	Usable []string
}

// CheckTools asks a server for its tools, as the caller.
func (m *Manager) CheckTools(ctx context.Context, c Caller, name string) (_ ToolCheck, err error) {
	srv, err := m.server(name)
	if err != nil {
		return ToolCheck{}, err
	}
	defer m.timed(ctx, name, "listing its tools", &err)()
	found := ToolCheck{Listed: len(srv.Tools)}
	err = m.use(ctx, c, srv, func(o *op, session *mcp.ClientSession) error {
		seen := 0
		for tool, err := range session.Tools(o.ctx, nil) {
			if err != nil {
				return err
			}
			if seen++; seen > maxListedTools {
				return errTooLarge
			}
			readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
			if readOnly && slices.Contains(srv.Tools, tool.Name) && !slices.Contains(found.Usable, tool.Name) {
				found.Usable = append(found.Usable, tool.Name)
			}
		}
		return nil
	})
	return found, err
}

// use runs fn in an MCP session with srv, with the caller's login. It is the one
// way to a tool server: every use brings the browser's key, and stops with the
// access.
func (m *Manager) use(ctx context.Context, c Caller, srv *Server, fn func(*op, *mcp.ClientSession) error) error {
	o, err := m.begin(ctx, c.Session, c.Subject, srv.Name, callTimeout)
	if err != nil {
		return err
	}
	defer m.finish(o)
	for stale := ""; ; {
		b := &bearer{m: m, op: o, srv: srv}
		if srv.SignIn() {
			if b.access, err = m.access(o, c, srv, stale); err != nil {
				return err
			}
		}
		err := m.session(o, b, fn)
		status := int(b.status.Load())
		switch {
		case m.isOver(o):
			return ErrEnded
		case err == nil:
			return nil
		case status == http.StatusForbidden:
			return fault("it does not allow this login to do that")
		case status != http.StatusUnauthorized:
			return reach(err)
		case !srv.SignIn():
			return fault("it needs a sign-in, but is listed without one")
		case stale != "":
			return fault("it does not accept the login")
		}
		// The server ended the login early. Renew it once and try again.
		stale = b.access
	}
}

func (m *Manager) session(o *op, b *bearer, fn func(*op, *mcp.ClientSession) error) error {
	client := mcp.NewClient(&mcp.Implementation{Name: "scrim", Version: version.Short()}, nil)
	session, err := client.Connect(o.ctx, &mcp.StreamableClientTransport{
		Endpoint: b.srv.URL, HTTPClient: b.client(), MaxRetries: -1,
		DisableStandaloneSSE: true, MaxEventSize: maxToolBytes,
	}, nil)
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	return fn(o, session)
}
