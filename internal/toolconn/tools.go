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
	// Listed counts the tools the operator listed and the ones discovered.
	Listed int
	// Usable are the listed tools that exist and that the server marks as only
	// reading. The mark is the server's word: it is not what keeps a login from
	// changing things.
	Usable []string
	Tools  []AvailableTool
}

// CheckTools asks a server for its tools, as the caller.
func (m *Manager) CheckTools(ctx context.Context, c Caller, name string) (_ ToolCheck, err error) {
	srv, stamp, err := m.server(c.Subject, name)
	if err != nil {
		return ToolCheck{}, err
	}
	defer m.timed(ctx, name, "listing its tools", &err)()
	found := ToolCheck{Listed: len(srv.Tools)}
	o := &op{place: place{c.Session, name}, subject: c.Subject, stamp: stamp, login: m.ConnectionID(c, name), check: true}
	err = m.use(ctx, c, srv, o, limits{checkTimeout, maxListBytes}, func(o *op, session *mcp.ClientSession) error {
		names := []string{}
		seen := 0
		for tool, err := range session.Tools(o.ctx, nil) {
			if err != nil {
				return err
			}
			if seen++; seen > maxListedTools {
				return errTooLarge
			}
			readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
			// A listed tool without the mark isn't offered as one to confirm: the
			// operator listed it as something it is not.
			if validToolName(tool.Name) && (srv.confirms(tool.Name) || readOnly && slices.Contains(srv.Tools, tool.Name)) {
				names = append(names, tool.Name)
			}
		}
		slices.Sort(names)
		names = slices.Compact(names)
		if len(names) > maxCatalogTools {
			return errTooLarge
		}
		for _, name := range names {
			if srv.confirms(name) {
				found.Listed++
			}
		}
		if err := m.publishCatalog(o, srv, names); err != nil {
			return err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		e := m.entry(c.Subject, srv)
		found.Tools = slices.DeleteFunc(e.options(srv), func(t AvailableTool) bool {
			_, ok := slices.BinarySearch(names, t.Name)
			return !ok
		})
		slices.SortFunc(found.Tools, func(a, b AvailableTool) int { return strings.Compare(a.Name, b.Name) })
		found.Usable = nil
		for _, tool := range found.Tools {
			if tool.Enabled {
				found.Usable = append(found.Usable, tool.Name)
			}
		}
		return nil
	}, nil)
	return found, err
}

// Call runs one tool as the caller and returns what it answered, as JSON: its
// structured content, or {"content": [...]} for a tool that has none. The tool
// has to be one the operator listed and one the server marks as only reading,
// which is asked again for every call. Any other tool needs a confirmation. The
// caller caps how many run at once.
func (m *Manager) Call(ctx context.Context, c Caller, name, tool string, arguments json.RawMessage) (json.RawMessage, error) {
	return m.CallWithConfirmation(ctx, c, name, tool, arguments, false)
}

// CallWithConfirmation enforces the latest account policy as well as the
// authorization of the browser's own upstream login. For a tool the operator
// didn't list, the shell must have confirmed this exact action and bound it to a
// single grant.
func (m *Manager) CallWithConfirmation(ctx context.Context, c Caller, name, tool string, args json.RawMessage, confirmed bool, permits ...CallPermit) (_ json.RawMessage, err error) {
	m.mu.Lock()
	srv, err := m.serverLocked(c.Subject, name)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	e := m.entry(c.Subject, srv)
	stamp, login := m.stamp(e, srv), m.connectionIDLocked(c, srv)
	_, disabled := slices.BinarySearch(e.Disabled, tool)
	allowed := slices.Contains(e.names(srv), tool) && !disabled
	m.mu.Unlock()
	if !allowed {
		return nil, ErrUnknown
	}
	if len(permits) > 1 || len(permits) == 1 && (permits[0].Stamp != stamp ||
		permits[0].ConnectionID != "" && permits[0].ConnectionID != login) {
		return nil, ErrEnded
	}
	action := srv.confirms(tool)
	if action {
		if login == "" {
			return nil, ErrNotConnected
		}
		if !confirmed || len(permits) != 1 || permits[0].ConnectionID != login {
			return nil, ErrConfirmation
		}
	}
	doing := "calling a tool"
	// A discovered tool's name is remote data, unlike one the operator listed.
	if !action {
		doing = "calling " + tool
	}
	defer m.timed(ctx, name, doing, &err)()
	var answer json.RawMessage
	o := &op{place: place{c.Session, name}, subject: c.Subject, stamp: stamp, login: login, call: true}
	dispatched := false
	var dispatchErr error
	err = m.use(ctx, c, srv, o, m.callLimits, func(o *op, session *mcp.ClientSession) error {
		if err := listedTool(o.ctx, session, tool, !action); err != nil {
			return err
		}
		if len(permits) == 1 && permits[0].BeforeDispatch != nil {
			if dispatchErr = permits[0].BeforeDispatch(); dispatchErr != nil {
				return dispatchErr
			}
		}
		dispatched = true
		result, err := session.CallTool(o.ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if refused := (*jsonrpc.Error)(nil); errors.As(err, &refused) && refused.Code != codeRejected {
			return &ToolError{}
		}
		if err != nil {
			return err
		}
		answer, err = answerOf(result)
		return err
	}, func() bool { return dispatchErr != nil || action && dispatched })
	if dispatchErr != nil {
		return nil, dispatchErr
	}
	if err != nil {
		return nil, err
	}
	return answer, nil
}

// listedTool checks that this upstream login can still see the selected tool.
// One that runs without a confirmation must still be marked as only reading.
func listedTool(ctx context.Context, session *mcp.ClientSession, tool string, requireRead bool) error {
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
		if requireRead && (t.Annotations == nil || !t.Annotations.ReadOnlyHint) {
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
// access. retryBlocked is checked after a call with possible side effects.
func (m *Manager) use(ctx context.Context, c Caller, srv *Server, o *op, l limits, fn func(*op, *mcp.ClientSession) error, retryBlocked func() bool) error {
	o, err := m.start(ctx, o, srv, l.timeout)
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
		case stale != "" || retryBlocked != nil && retryBlocked():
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
