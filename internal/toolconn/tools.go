package toolconn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/version"
)

const (
	checkTimeout = 30 * time.Second
	// callTimeout bounds one tool call, with everything that has to come before
	// it.
	callTimeout = 60 * time.Second
	// maxListedTools caps what a server can make the hub read through, page
	// after page.
	maxListedTools = 5000
	// maxErrorDetail caps the text of a tool's error, which is for a person to
	// read and is written in one go.
	maxErrorDetail = 4 << 10
	// codeRejected is on the errors that the MCP client makes itself when a
	// request didn't get through, an HTTP 503 among them. Any other code is the
	// server's own answer.
	codeRejected = -32005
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
	err = m.use(ctx, c, srv, limits{checkTimeout, maxListBytes}, func(o *op, session *mcp.ClientSession) error {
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

// Call runs one tool as the caller and returns what it answered, as JSON: its
// structured content, or {"content": [...]} for a tool that has none. The tool
// has to be one the operator listed and one the server marks as only reading,
// which is asked again for every call. The caller caps how many run at once.
func (m *Manager) Call(ctx context.Context, c Caller, name, tool string, arguments json.RawMessage) (_ json.RawMessage, err error) {
	srv, err := m.server(name)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(srv.Tools, tool) {
		return nil, ErrUnknown
	}
	// The name is the operator's own, so it can be logged.
	defer m.timed(ctx, name, "calling "+tool, &err)()
	var answer json.RawMessage
	err = m.use(ctx, c, srv, m.callLimits, func(o *op, session *mcp.ClientSession) error {
		if err := onlyReads(o.ctx, session, tool); err != nil {
			return err
		}
		result, err := session.CallTool(o.ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments})
		if refused := (*jsonrpc.Error)(nil); errors.As(err, &refused) && refused.Code != codeRejected {
			return &ToolError{}
		}
		if err != nil {
			return err
		}
		answer, err = answerOf(result)
		return err
	})
	if err != nil {
		return nil, err
	}
	return answer, nil
}

// onlyReads fails unless the server lists tool for this login and marks it as
// only reading.
func onlyReads(ctx context.Context, session *mcp.ClientSession, tool string) error {
	seen := 0
	for t, err := range session.Tools(ctx, nil) {
		if err != nil {
			return err
		}
		if seen++; seen > maxListedTools {
			return errTooLarge
		}
		if t.Name != tool {
			continue
		}
		if t.Annotations == nil || !t.Annotations.ReadOnlyHint {
			return ErrNotReadOnly
		}
		return nil
	}
	return ErrNoAccess
}

func answerOf(result *mcp.CallToolResult) (json.RawMessage, error) {
	if result.IsError {
		failed := &ToolError{}
		for _, c := range result.Content {
			if text, ok := c.(*mcp.TextContent); ok {
				failed.Detail = strings.ToValidUTF8(text.Text[:min(len(text.Text), maxErrorDetail)], "")
				break
			}
		}
		return nil, failed
	}
	from := result.StructuredContent
	if from == nil {
		content := result.Content
		if content == nil {
			content = []mcp.Content{}
		}
		from = map[string]any{"content": content}
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(from); err != nil {
		return nil, err
	}
	if out.Len() > maxResultBytes {
		return nil, errTooLarge
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

// limits bound one use of a server: all of it, and any one answer.
type limits struct {
	timeout time.Duration
	bytes   int64
}

// use runs fn in an MCP session with srv, with the caller's login. It is the one
// way to a tool server: every use brings the browser's key, and stops with the
// access.
func (m *Manager) use(ctx context.Context, c Caller, srv *Server, l limits, fn func(*op, *mcp.ClientSession) error) error {
	o, err := m.begin(ctx, c.Session, c.Subject, srv.Name, l.timeout)
	if err != nil {
		return err
	}
	defer m.finish(o)
	for stale := ""; ; {
		b := &bearer{m: m, op: o, srv: srv, limit: l.bytes}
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
		// The MCP client passes on neither of these two as what they were.
		case b.tooLarge.Load():
			return errTooLarge
		case errors.Is(o.ctx.Err(), context.DeadlineExceeded):
			return errTimeout
		case status == http.StatusForbidden:
			return ErrNoAccess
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
		DisableStandaloneSSE: true, MaxEventSize: int(b.limit),
	}, nil)
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	return fn(o, session)
}
