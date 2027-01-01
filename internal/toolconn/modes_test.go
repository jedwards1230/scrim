package toolconn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

// everyTool is oneSite with a server that offers every tool it has, connected and
// with its tools listed.
func everyTool(t *testing.T) (*hub, *toolconntest.Site, Caller) {
	t.Helper()
	h, site, alice := oneSite(t)
	h.cfg.Servers = []Server{h.cfg.Servers[0]}
	h.cfg.Servers[0].Tools, h.cfg.Servers[0].DiscoverTools = nil, true
	h.start()
	h.connect(alice, "notes")
	h.list(alice)
	return h, site, alice
}

func (h *hub) list(c Caller) {
	h.t.Helper()
	if _, err := h.m.CheckTools(context.Background(), c, "notes"); err != nil {
		h.t.Fatal(err)
	}
}

// offer is what c's pages get of notes, and the modes of its tools.
func (h *hub) offer(c Caller) (Offer, map[string]Mode) {
	h.t.Helper()
	offers := h.m.Available(c.Subject)
	if len(offers) != 1 {
		h.t.Fatalf("offers = %+v", offers)
	}
	modes := map[string]Mode{}
	for _, tool := range offers[0].Tools {
		modes[tool.Name] = tool.Mode
	}
	return offers[0], modes
}

// act calls a tool the way a page does.
func (h *hub) act(c Caller, tool string, confirmed bool) error {
	offer, _ := h.offer(c)
	_, err := h.m.CallWithConfirmation(context.Background(), c, "notes", tool, json.RawMessage(`{}`), confirmed,
		CallPermit{Stamp: offer.Stamp, ConnectionID: h.m.ConnectionID(c, "notes")})
	return err
}

// body is r's, which r keeps.
func body(r *http.Request) string {
	data, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(data))
	return string(data)
}

func TestModes(t *testing.T) {
	h, _, alice := everyTool(t)
	bob := h.signIn("session-b", "bob")
	h.connect(bob, "notes")
	h.list(bob)
	first, _ := h.offer(alice)
	group := func(reads bool, mode Mode) func() error {
		return func() error { return h.m.SetGroupMode(alice, "notes", reads, mode) }
	}
	tool := func(name string, mode Mode) func() error {
		return func() error { return h.m.SetToolMode(alice, "notes", name, mode) }
	}
	for _, step := range []struct {
		name          string
		set           func() error
		search, write Mode
	}{
		{"at first", func() error { return nil }, ModeAllow, ModeAsk},
		{"reading asks", group(true, ModeAsk), ModeAsk, ModeAsk},
		{"one tool of it doesn't", tool("search", ModeAllow), ModeAllow, ModeAsk},
		{"reading is blocked but for that one", group(true, ModeBlock), ModeAllow, ModeAsk},
		{"it follows the group again", tool("search", ""), ModeBlock, ModeAsk},
		{"reading runs", group(true, ModeAllow), ModeAllow, ModeAsk},
		{"writing runs", group(false, ModeAllow), ModeAllow, ModeAllow},
		{"one tool is blocked", tool("write", ModeBlock), ModeAllow, ModeBlock},
		{"the group doesn't lift that", group(false, ModeAsk), ModeAllow, ModeBlock},
	} {
		before, _ := h.offer(alice)
		if err := step.set(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		now, modes := h.offer(alice)
		if modes["search"] != step.search || modes["write"] != step.write {
			t.Errorf("%s: %v", step.name, modes)
		}
		if now.Consent != first.Consent {
			t.Errorf("%s: pages have to ask again", step.name)
		}
		if changed := now.Stamp != before.Stamp; changed != (step.name != "at first") {
			t.Errorf("%s: another stamp is %t", step.name, changed)
		}
		h.start()
		if again, kept := h.offer(alice); again.Stamp != now.Stamp || kept["search"] != step.search || kept["write"] != step.write {
			t.Errorf("%s: after a restart %v", step.name, kept)
		}
	}
	if _, modes := h.offer(bob); modes["search"] != ModeAllow || modes["write"] != ModeAsk {
		t.Errorf("one person's settings reached another: %v", modes)
	}
	wantErr(t, h.m.SetToolMode(alice, "notes", "search", "maybe"), ErrInvalid)
	wantErr(t, h.m.SetGroupMode(alice, "notes", true, ""), ErrInvalid)
	wantErr(t, h.m.SetToolMode(alice, "notes", "no-such-tool", ModeAllow), ErrUnknown)
	wantErr(t, h.m.SetGroupMode(alice, "other", true, ModeAllow), ErrUnknown)
}

// TestModesDecideCalls: what reaches the server for each setting, confirmed and not.
func TestModesDecideCalls(t *testing.T) {
	h, site, alice := everyTool(t)
	var ran []string
	site.Set(func(k *toolconntest.Knobs) {
		k.Answer = func(_ context.Context, _, tool string, _ json.RawMessage) (*mcp.CallToolResult, error) {
			ran = append(ran, tool)
			return &mcp.CallToolResult{}, nil
		}
	})
	for _, tool := range []string{"search", "write"} {
		for mode, want := range map[Mode][2]error{
			ModeAllow: {nil, nil}, ModeAsk: {ErrConfirmation, nil}, ModeBlock: {ErrUnknown, ErrUnknown},
		} {
			if err := h.m.SetToolMode(alice, "notes", tool, mode); err != nil {
				t.Fatal(err)
			}
			for i, confirmed := range []bool{false, true} {
				ran = nil
				if err := h.act(alice, tool, confirmed); !errors.Is(err, want[i]) {
					t.Errorf("%s set to %s, confirmed %t: %v", tool, mode, confirmed, err)
				}
				if (len(ran) == 1) != (want[i] == nil) {
					t.Errorf("%s set to %s, confirmed %t: ran %v", tool, mode, confirmed, ran)
				}
			}
		}
	}

	// Without the login it was checked with, an action doesn't go out, allowed or not.
	if err := h.m.SetToolMode(alice, "notes", "write", ModeAllow); err != nil {
		t.Fatal(err)
	}
	ran = nil
	_, err := h.run(alice, "write", `{}`)
	wantErr(t, err, ErrConfirmation)
	offer, _ := h.offer(alice)
	old := CallPermit{Stamp: offer.Stamp, ConnectionID: h.m.ConnectionID(alice, "notes")}
	h.connect(alice, "notes")
	_, err = h.m.CallWithConfirmation(context.Background(), alice, "notes", "write", nil, false, old)
	wantErr(t, err, ErrEnded)
	if len(ran) != 0 {
		t.Errorf("ran %v", ran)
	}
}

// TestAllowedActionIsSentOnce: a login that is refused on the way is renewed and
// tried again for what only reads, and never for what may have run.
func TestAllowedActionIsSentOnce(t *testing.T) {
	h, site, alice := everyTool(t)
	if err := h.m.SetGroupMode(alice, "notes", false, ModeAllow); err != nil {
		t.Fatal(err)
	}
	for tool, want := range map[string]int{"search": 2, "write": 1} {
		sent := 0
		site.Set(func(k *toolconntest.Knobs) {
			k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.Contains(body(r), `"tools/call"`) {
					return false
				}
				sent++
				w.WriteHeader(http.StatusUnauthorized)
				return true
			}
		})
		if err := h.act(alice, tool, false); err == nil {
			t.Errorf("%s: no error", tool)
		}
		if sent != want {
			t.Errorf("%s was sent %d times, want %d", tool, sent, want)
		}
	}
}

// TestToolThatStopsOnlyReading: what a person said about a tool is about what it
// was. Until the tools are listed again, the call itself is refused.
func TestToolThatStopsOnlyReading(t *testing.T) {
	h, site, alice := everyTool(t)
	before, _ := h.offer(alice)
	if err := h.m.SetToolMode(alice, "notes", "search", ModeAllow); err != nil {
		t.Fatal(err)
	}
	site.Set(func(k *toolconntest.Knobs) { k.Tools = map[string]bool{"search": false, "write": true} })
	for _, confirmed := range []bool{false, true} {
		wantErr(t, h.act(alice, "search", confirmed), ErrNotReadOnly)
	}
	h.list(alice)
	now, modes := h.offer(alice)
	if modes["search"] != ModeAsk || modes["write"] != ModeAllow || now.Consent != before.Consent {
		t.Errorf("after it was listed as a tool that writes: %v", modes)
	}
	wantErr(t, h.act(alice, "search", false), ErrConfirmation)
}

// TestGoneToolKeepsOnlyItsLimits: another tool can come back under the name.
func TestGoneToolKeepsOnlyItsLimits(t *testing.T) {
	h, site, alice := everyTool(t)
	if err := errors.Join(
		h.m.SetToolMode(alice, "notes", "write", ModeAllow),
		h.m.SetToolMode(alice, "notes", "search", ModeBlock),
	); err != nil {
		t.Fatal(err)
	}
	site.Set(func(k *toolconntest.Knobs) { k.Tools = map[string]bool{"other": true} })
	h.list(alice)
	if _, modes := h.offer(alice); len(modes) != 1 || modes["other"] != ModeAllow {
		t.Errorf("the list = %v", modes)
	}
	site.Set(func(k *toolconntest.Knobs) { k.Tools = map[string]bool{"search": true, "write": false} })
	h.list(alice)
	if _, modes := h.offer(alice); modes["search"] != ModeBlock || modes["write"] != ModeAsk {
		t.Errorf("back again: %v", modes)
	}
}

// TestSettingsFromBeforeModes: a tool that was turned off stays off, and nothing
// runs unasked until it is known which tools only read.
func TestSettingsFromBeforeModes(t *testing.T) {
	h, _, alice := everyTool(t)
	path := filepath.Join(h.dir, RegistryFileName)
	rewrite := func(entry map[string]any) {
		t.Helper()
		data, err := os.ReadFile(path)
		var file struct {
			Version  int                       `json:"version"`
			Epoch    string                    `json:"epoch"`
			Accounts map[string]map[string]any `json:"accounts"`
		}
		if err == nil {
			err = json.Unmarshal(data, &file)
		}
		if err == nil {
			file.Accounts["alice"]["notes"] = entry
			data, err = json.Marshal(file)
		}
		if err == nil {
			err = os.WriteFile(path, data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		h.start()
	}
	rewrite(map[string]any{"revision": "r", "tools": []string{"search", "write"}, "disabled": []string{"write"}})
	if _, modes := h.offer(alice); modes["search"] != ModeAsk || modes["write"] != ModeBlock {
		t.Errorf("before the tools are listed: %v", modes)
	}
	h.list(alice)
	if _, modes := h.offer(alice); modes["search"] != ModeAllow || modes["write"] != ModeBlock {
		t.Errorf("after: %v", modes)
	}
	for _, bad := range []map[string]any{
		{"tools": []string{}, "read_mode": "maybe"}, {"tools": []string{}, "modes": map[string]string{"a": ""}},
		{"tools": []string{}, "modes": map[string]string{"a\n": "ask"}}, {"tools": []string{}, "reads": []string{"b", "a"}},
	} {
		rewrite(bad)
		if _, err := h.m.List(alice); !errors.Is(err, ErrStore) {
			t.Errorf("%v was read: %v", bad, err)
		}
	}
}

// TestBlockingAlwaysSaves: an account at its limit can still turn tools off.
func TestBlockingAlwaysSaves(t *testing.T) {
	h, _, alice := everyTool(t)
	entry := h.m.registry.accounts["alice"]["notes"]
	entry.Modes = map[string]Mode{strings.Repeat("x", maxAccountRegistryBytes): ModeBlock}
	h.m.registry.accounts["alice"]["notes"] = entry
	wantErr(t, h.m.SetToolMode(alice, "notes", "write", ModeAllow), ErrBusy)
	if _, modes := h.offer(alice); modes["write"] != ModeAsk {
		t.Errorf("a refused change counts: %v", modes)
	}
	for _, mode := range []Mode{ModeBlock, ModeAsk, ""} {
		if err := h.m.SetToolMode(alice, "notes", "write", mode); err != nil {
			t.Errorf("%q: %v", mode, err)
		}
	}
}

// What runs under the old settings doesn't go on under them.
func TestNewSettingEndsCallsUnderWay(t *testing.T) {
	h, site, alice := everyTool(t)
	for name, set := range map[string]func() error{
		"a tool":  func() error { return h.m.SetToolMode(alice, "notes", "search", ModeBlock) },
		"a group": func() error { return h.m.SetGroupMode(alice, "notes", false, ModeBlock) },
	} {
		t.Run(name, func(t *testing.T) {
			began := make(chan struct{}, 1)
			answer := make(chan struct{})
			site.Set(func(k *toolconntest.Knobs) {
				k.Answer = func(context.Context, string, string, json.RawMessage) (*mcp.CallToolResult, error) {
					began <- struct{}{}
					<-answer
					return &mcp.CallToolResult{}, nil
				}
			})
			defer func() {
				close(answer)
				if err := h.m.SetToolMode(alice, "notes", "search", ""); err != nil {
					t.Error(err)
				}
			}()
			result := make(chan error, 1)
			go func() { result <- h.act(alice, "search", false) }()
			<-began
			if err := set(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				wantErr(t, err, ErrEnded)
			case <-time.After(5 * time.Second):
				t.Error("the call goes on")
			}
		})
	}
}

// TestLeaveFromAnOperatorsList: "always allow" for a tool of a list that only
// reads doesn't count for one that writes, once the server offers all it has.
func TestLeaveFromAnOperatorsList(t *testing.T) {
	for name, readOnly := range map[string]bool{"still only reads": true, "writes by then": false} {
		t.Run(name, func(t *testing.T) {
			h, site, alice := oneSite(t)
			h.cfg.Servers = []Server{h.cfg.Servers[0]}
			h.start()
			h.connect(alice, "notes")
			if err := errors.Join(h.m.SetGroupMode(alice, "notes", true, ModeAsk), h.m.SetToolMode(alice, "notes", "search", ModeAllow)); err != nil {
				t.Fatal(err)
			}
			h.list(alice)
			h.cfg.Servers[0].Tools, h.cfg.Servers[0].DiscoverTools = nil, true
			h.start()
			site.Set(func(k *toolconntest.Knobs) { k.Tools = map[string]bool{"search": readOnly, "write": false} })
			if _, modes := h.offer(alice); modes["search"] != ModeAsk {
				t.Errorf("before the tools are listed again: %v", modes)
			}
			h.list(alice)
			want := ModeAsk
			if readOnly {
				want = ModeAllow
			}
			if _, modes := h.offer(alice); modes["search"] != want {
				t.Errorf("afterwards: %v, want search %s", modes, want)
			}
		})
	}
}
