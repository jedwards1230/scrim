package toolconn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

func (h *hub) run(c Caller, tool, arguments string) (string, error) {
	got, err := h.m.Call(context.Background(), c, "notes", tool, json.RawMessage(arguments))
	return string(got), err
}

func TestCall(t *testing.T) {
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	bob := h.signIn("session-b", "bob")
	site.Set(func(k *toolconntest.Knobs) { k.Person = "bob" })
	h.connect(bob, "notes")

	for person, c := range map[string]Caller{"alice": alice, "bob": bob} {
		got, err := h.run(c, "search", `{"q":"<b>"}`)
		if want := `{"arguments":{"q":"<b>"},"person":"` + person + `","tool":"search"}`; err != nil || got != want {
			t.Errorf("%s got %s, %v, want %s", person, got, err, want)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if last := h.reports[len(h.reports)-1]; last != "notes: calling search" {
		t.Errorf("reported %q", last)
	}
}

func TestCallRefusesWhatIsNotAllowed(t *testing.T) {
	h, site, alice := oneSite(t)
	_, err := h.run(alice, "search", `{}`)
	wantErr(t, err, ErrNotConnected)
	h.connect(alice, "notes")
	ran := make(chan string, 10)
	site.Set(func(k *toolconntest.Knobs) {
		k.Answer = func(_ context.Context, _, tool string, _ json.RawMessage) (*mcp.CallToolResult, error) {
			ran <- tool
			return &mcp.CallToolResult{}, nil
		}
	})
	for _, c := range []struct {
		tool string
		want error
	}{
		{"unlisted", ErrUnknown},                      // by the operator
		{"write", ErrNotReadOnly},                     // listed, but not marked as only reading
		{"missing", ErrNoAccess},                      // listed, but not on the server
		{toolconntest.PersonTool("bob"), ErrNoAccess}, // listed, but not for this login
	} {
		if _, err := h.run(alice, c.tool, `{}`); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.tool, err, c.want)
		}
	}
	if len(ran) != 0 {
		t.Errorf("the server ran %s", <-ran)
	}
	_, err = h.m.Call(context.Background(), alice, "other", "search", nil)
	wantErr(t, err, ErrUnknown)
	if got, err := h.run(alice, "search", `{}`); err != nil || got != `{"content":[]}` {
		t.Errorf("an empty answer: %s, %v", got, err)
	}
}

func TestCallErrors(t *testing.T) {
	const private = "what the tool read"
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	answer := func(r *mcp.CallToolResult, err error) {
		site.Set(func(k *toolconntest.Knobs) {
			k.Answer = func(context.Context, string, string, json.RawMessage) (*mcp.CallToolResult, error) {
				if r == nil && err == nil {
					<-release
				}
				return r, err
			}
		})
	}
	text := func(s string) []mcp.Content { return []mcp.Content{&mcp.TextContent{Text: s}} }

	answer(&mcp.CallToolResult{IsError: true, Content: text(private)}, nil)
	_, err := h.run(alice, "search", `{}`)
	var failed *ToolError
	if !errors.As(err, &failed) || failed.Detail != private || strings.Contains(err.Error(), private) {
		t.Errorf("a tool's own error: %#v", err)
	}
	answer(&mcp.CallToolResult{IsError: true, Content: text("x" + strings.Repeat("é", maxErrorDetail))}, nil)
	if _, err = h.run(alice, "search", `{}`); !errors.As(err, &failed) || failed.Detail != "x"+strings.Repeat("é", maxErrorDetail/2-1) {
		t.Errorf("a long error: %d bytes, %v", len(failed.Detail), err)
	}
	answer(nil, errors.New(private))
	if _, err = h.run(alice, "search", `{}`); !errors.As(err, &failed) || strings.Contains(err.Error(), private) {
		t.Errorf("a protocol error: %#v", err)
	}

	answer(&mcp.CallToolResult{Content: text(strings.Repeat("x", maxResultBytes-1000))}, nil)
	if got, err := h.run(alice, "search", `{}`); err != nil || len(got) < maxResultBytes-1000 {
		t.Errorf("a large answer: %d bytes, %v", len(got), err)
	}
	answer(&mcp.CallToolResult{Content: text(strings.Repeat("x", maxResultBytes))}, nil)
	if _, err := h.run(alice, "search", `{}`); !IsTooLarge(err) || IsTimeout(err) {
		t.Errorf("an answer over the limit: %v", err)
	}

	// The server lists its tools, and only the call itself fails.
	site.Set(func(k *toolconntest.Knobs) {
		k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if !bytes.Contains(body, []byte(`"tools/call"`)) {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
	})
	var fault *Fault
	if _, err := h.run(alice, "search", `{}`); !errors.As(err, &fault) {
		t.Errorf("a server that is down for the call: %#v", err)
	}
	site.Set(func(k *toolconntest.Knobs) { k.Serve = nil })

	if h.m.callLimits != (limits{60 * time.Second, 8 << 20}) {
		t.Errorf("limits = %v", h.m.callLimits)
	}
	h.m.callLimits.timeout = 200 * time.Millisecond
	answer(nil, nil)
	if _, err := h.run(alice, "search", `{}`); !IsTimeout(err) || IsTooLarge(err) {
		t.Errorf("no answer: %v", err)
	}
}

func TestCallbackReturnsBack(t *testing.T) {
	h, _, alice := oneSite(t)
	start := func() string {
		to, err := h.m.Connect(context.Background(), alice, "notes", "canvas")
		if err != nil {
			t.Fatal(err)
		}
		return to
	}
	back, err := toolconntest.SignIn(start())
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.m.Callback(context.Background(), alice, "notes", back.Query())
	if got != "canvas" || err != nil {
		t.Errorf("Callback = %q, %v", got, err)
	}
	if got, err := h.m.Callback(context.Background(), alice, "notes", back.Query()); got != "" || !errors.Is(err, ErrFlow) {
		t.Errorf("used twice: %q, %v", got, err)
	}
	denied, err := toolconntest.SignIn(start())
	if err != nil {
		t.Fatal(err)
	}
	q := denied.Query()
	q.Del("code")
	q.Set("error", "access_denied")
	if got, err := h.m.Callback(context.Background(), alice, "notes", q); got != "canvas" || !errors.Is(err, ErrDenied) {
		t.Errorf("denied: %q, %v", got, err)
	}
}
