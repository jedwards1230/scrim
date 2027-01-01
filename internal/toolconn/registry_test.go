package toolconn

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

func TestPersonalServersAreAccountScopedAndNeverReviveApproval(t *testing.T) {
	h, _, alice := oneSite(t)
	h.cfg.AllowPersonalServers = true
	h.start()
	bob := h.signIn("bob-session", "bob")
	add := func(c Caller, host string) {
		t.Helper()
		if err := h.m.AddServer(c, PersonalServer{Name: "my-server", URL: "https://" + host + "/mcp", Auth: "none"}); err != nil {
			t.Fatal(err)
		}
	}
	find := func(c Caller) Offer {
		t.Helper()
		for _, o := range h.m.Available(c.Subject) {
			if o.Server.Name == "my-server" {
				return o
			}
		}
		return Offer{}
	}
	add(alice, "alice.example.com")
	add(bob, "bob.example.com")
	a1, b1 := find(alice), find(bob)
	if a1.Server.Host() != "alice.example.com" || b1.Server.Host() != "bob.example.com" || a1.Stamp == b1.Stamp {
		t.Fatal("personal endpoints are not isolated")
	}
	if err := h.m.RemoveServer(alice, "my-server"); err != nil {
		t.Fatal(err)
	}
	if find(alice).Server != nil || find(bob).Stamp != b1.Stamp {
		t.Fatal("removal did not affect precisely one account")
	}
	add(alice, "alice.example.com")
	a2 := find(alice)
	if a2.Stamp == a1.Stamp {
		t.Fatal("re-add revived the old approval")
	}
	h.start()
	if find(alice).Stamp != a2.Stamp || find(bob).Stamp != b1.Stamp {
		t.Fatal("account settings were not persisted")
	}
}

func TestRetiredSuggestionReleasesItsAlias(t *testing.T) {
	h, _, alice := oneSite(t)
	h.cfg.AllowPersonalServers = true
	h.start()
	public := h.m.Available(alice.Subject)[0]
	if err := h.m.RemoveServer(alice, "notes"); err != nil {
		t.Fatal(err)
	}
	spec := PersonalServer{Name: "notes", URL: "https://notes.example.com/mcp", Auth: "none"}
	wantErr(t, h.m.AddServer(alice, spec), ErrConflict)
	h.cfg.Servers = nil
	h.start()
	if err := h.m.AddServer(alice, spec); err != nil {
		t.Fatal(err)
	}
	all := h.m.Available(alice.Subject)
	if len(all) != 1 || !all[0].Server.Personal || all[0].Stamp == public.Stamp {
		t.Fatalf("new connector did not get a clean alias and grant identity: %+v", all)
	}
}

func TestPausedPersonalServerKeepsItsAlias(t *testing.T) {
	h, _, alice := oneSite(t)
	operator := h.cfg.Servers
	h.cfg.Servers = nil
	h.cfg.AllowPersonalServers = true
	h.start()
	if err := h.m.AddServer(alice, PersonalServer{Name: "notes", URL: "https://notes.example.com/mcp", Auth: "none"}); err != nil {
		t.Fatal(err)
	}
	h.cfg.Servers = operator
	h.cfg.AllowPersonalServers = false
	h.start()
	bob := h.signIn("bob-session", "bob")
	if len(h.m.Available(alice.Subject)) != 0 || len(h.m.Available(bob.Subject)) != 1 {
		t.Fatal("paused alias must be unavailable only to the account reserving it")
	}
	wantErr(t, h.m.SetToolEnabled(alice, "notes", "search", false), ErrUnknown)
	wantErr(t, h.m.RemoveServer(alice, "notes"), ErrUnknown)
	_, err := h.m.CheckTools(t.Context(), alice, "notes")
	wantErr(t, err, ErrUnknown)
	h.cfg.AllowPersonalServers = true
	h.start()
	all := h.m.Available(alice.Subject)
	if len(all) != 1 || all[0].Server.Host() != "notes.example.com" || !all[0].Server.Personal {
		t.Fatalf("personal connector was not restored: %+v", all)
	}
}

func TestDismissingDefaultCannotReuseBrowserLogin(t *testing.T) {
	h, _, alice := oneSite(t)
	h.connect(alice, "notes")
	// Even if only the preferences survive a power loss, re-enabling an
	// operator suggestion must not reopen the previous browser login.
	path := filepath.Join(h.dir, FileName)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.RemoveServer(alice, "notes"); err != nil {
		t.Fatal(err)
	}
	if err := h.m.RestoreDefault(alice, "notes"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	if state := h.state(alice, "notes"); state != StateDisconnected {
		t.Fatalf("stale browser login: %s", state)
	}
	_, err = h.run(alice, "search", `{}`)
	wantErr(t, err, ErrNotConnected)
	if rows, err := h.m.ConnectedServers(alice.Subject); err != nil || len(rows) != 0 {
		t.Fatalf("stale agent catalog: %+v, %v", rows, err)
	}
}

func TestDiscoveredToolRequiresCurrentConfirmationAndEnabledSetting(t *testing.T) {
	h, site, alice := oneSite(t)
	h.cfg.Servers = slices.Clone(h.cfg.Servers)
	h.cfg.Servers[0].Tools = nil
	h.cfg.Servers[0].DiscoverTools = true
	h.start()
	h.connect(alice, "notes")
	ctx := context.Background()
	if _, err := h.m.CheckTools(ctx, alice, "notes"); err != nil {
		t.Fatal(err)
	}
	permit := func() CallPermit {
		return CallPermit{Stamp: h.m.Available(alice.Subject)[0].Stamp, ConnectionID: h.m.ConnectionID(alice, "notes")}
	}
	p1 := permit()
	calls := make(chan string, 4)
	site.Set(func(k *toolconntest.Knobs) {
		k.Answer = func(_ context.Context, _, tool string, _ json.RawMessage) (*mcp.CallToolResult, error) {
			calls <- tool
			return &mcp.CallToolResult{}, nil
		}
	})
	run := func(confirmed bool, p CallPermit) error {
		_, err := h.m.CallWithConfirmation(ctx, alice, "notes", "write", json.RawMessage(`{}`), confirmed, p)
		return err
	}
	wantErr(t, run(false, p1), ErrConfirmation)
	if err := h.m.SetToolEnabled(alice, "notes", "write", false); err != nil {
		t.Fatal(err)
	}
	wantErr(t, run(true, p1), ErrUnknown)
	rows, err := h.m.ConnectedServers(alice.Subject)
	if err != nil || len(rows) != 1 || slices.Contains(rows[0].Tools, "write") {
		t.Fatalf("disabled tool in agent discovery: %+v, %v", rows, err)
	}
	if len(calls) != 0 {
		t.Fatal("a refused action reached the server")
	}
	if err := h.m.SetToolEnabled(alice, "notes", "write", true); err != nil {
		t.Fatal(err)
	}
	wantErr(t, run(true, p1), ErrEnded)
	p2 := permit()
	h.connect(alice, "notes")
	wantErr(t, run(true, p2), ErrEnded)
	if err := run(true, permit()); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || <-calls != "write" {
		t.Fatal("the confirmed action did not run exactly once")
	}
}

func TestListedToolBesideDiscoveredOnes(t *testing.T) {
	h, site, alice := oneSite(t)
	ctx := t.Context()
	var ran []string
	site.Set(func(k *toolconntest.Knobs) {
		k.Answer = func(_ context.Context, _, tool string, _ json.RawMessage) (*mcp.CallToolResult, error) {
			ran = append(ran, tool)
			return &mcp.CallToolResult{}, nil
		}
	})
	list := func(tools ...string) {
		h.cfg.Servers = slices.Clone(h.cfg.Servers)
		h.cfg.Servers[0].Tools, h.cfg.Servers[0].DiscoverTools = tools, true
		h.start()
	}
	stamp := func() string { return h.m.Available(alice.Subject)[0].Stamp }
	check := func() ToolCheck {
		t.Helper()
		found, err := h.m.CheckTools(ctx, alice, "notes")
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	run := func(tool string, confirmed bool) error {
		permit := CallPermit{Stamp: stamp(), ConnectionID: h.m.ConnectionID(alice, "notes")}
		_, err := h.m.CallWithConfirmation(ctx, alice, "notes", tool, json.RawMessage(`{}`), confirmed, permit)
		return err
	}

	list("search")
	h.connect(alice, "notes")
	found := check()
	for _, tool := range found.Tools {
		if tool.Confirm != (tool.Name != "search") {
			t.Errorf("%s: confirm = %v", tool.Name, tool.Confirm)
		}
	}
	if !slices.Contains(found.Usable, "search") || !slices.Contains(found.Usable, "write") || found.Listed != len(found.Tools) {
		t.Fatalf("catalog = %+v", found)
	}
	if err := run("search", false); err != nil {
		t.Fatalf("the listed tool: %v", err)
	}
	wantErr(t, run("write", false), ErrConfirmation)
	if err := run("write", true); err != nil {
		t.Fatalf("the confirmed tool: %v", err)
	}
	if !slices.Equal(ran, []string{"search", "write"}) {
		t.Fatalf("ran %v", ran)
	}

	// Listing a tool takes its question away, so it needs new consent, and the
	// server's read-only mark at the time of the call.
	before := stamp()
	list("search", "write")
	listed := stamp()
	if listed == before {
		t.Fatal("a tool that no longer asks kept the old approval")
	}
	wantErr(t, run("write", false), ErrNotReadOnly)
	wantErr(t, run("write", true), ErrNotReadOnly)
	list("write", "search")
	if stamp() != listed {
		t.Fatal("the order of the list changed the approval")
	}
	found = check()
	if slices.Contains(found.Usable, "write") || found.Listed != len(found.Tools)+1 {
		t.Fatalf("a listed tool that isn't read-only was offered: %+v", found)
	}
	wantErr(t, run("write", true), ErrUnknown)
	if len(ran) != 2 {
		t.Fatalf("a refused call reached the server: %v", ran)
	}
}

func TestToolApprovalCannotSurviveModeChangeOrRegistryReset(t *testing.T) {
	h, _, alice := oneSite(t)
	stamp := func() string { return h.m.Available(alice.Subject)[0].Stamp }
	initial := stamp()
	h.start()
	if stamp() != initial {
		t.Fatal("restart changed an intact registry's approval stamp")
	}

	h.cfg.Servers = slices.Clone(h.cfg.Servers)
	h.cfg.Servers[0].Tools = nil
	h.cfg.Servers[0].DiscoverTools = true
	h.start()
	discovered := stamp()
	if discovered == initial {
		t.Fatal("a changed confirmation policy preserved the old approval")
	}
	if err := os.Remove(filepath.Join(h.dir, RegistryFileName)); err != nil {
		t.Fatal(err)
	}
	h.start()
	if stamp() == discovered {
		t.Fatal("a missing registry revived the old approval")
	}
}

func TestCheckedEmptyToolCatalogSurvivesRestart(t *testing.T) {
	h, _, alice := oneSite(t)
	h.cfg.Servers = slices.Clone(h.cfg.Servers)
	h.cfg.Servers[0].Tools = []string{"write"}
	h.start()
	h.connect(alice, "notes")
	if _, err := h.m.CheckTools(t.Context(), alice, "notes"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rows, err := h.m.ConnectedServers(alice.Subject)
		if err != nil || len(rows) != 1 || len(rows[0].Tools) != 0 {
			t.Fatalf("discovery advertised a non-readable tool: %+v, %v", rows, err)
		}
		h.start()
	}
}

func TestToolGrantQuotaIsPerAccount(t *testing.T) {
	dir := t.TempDir()
	s := openStore(dir)
	recordFor := func(subject, id string, size int) record {
		return record{Subject: subject, ID: id, Session: id, Server: "notes", Sealed: make([]byte, size)}
	}
	if err := s.put(recordFor("alice", "a1", maxAccountGrantBytes-4)); err != nil {
		t.Fatal(err)
	}
	wantErr(t, s.put(recordFor("alice", "a2", 5)), ErrBusy)
	rotated := recordFor("alice", "a1", maxAccountGrantBytes+1)
	rotated.Sealed[0] = 1
	if err := s.put(rotated); err != nil {
		t.Fatal(err)
	}
	s = openStore(dir)
	if saved := s.records[rotated.place()]; !slices.Equal(saved.Sealed, rotated.Sealed) {
		t.Fatal("renewed grant was not saved before restart")
	}
	replacement := rotated
	replacement.ID = "new-login"
	wantErr(t, s.put(replacement), ErrBusy)
	if err := s.put(recordFor("bob", "b1", 5)); err != nil {
		t.Fatal(err)
	}
	if err := s.put(recordFor("alice", "a1", 5)); err != nil {
		t.Fatal(err)
	}
	if err := s.put(recordFor("alice", "a2", 5)); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidPersonalServerDoesNotEnterCatalog(t *testing.T) {
	h, _, alice := oneSite(t)
	h.cfg.AllowPersonalServers = true
	h.start()
	for _, raw := range []string{"http://example.com/mcp", "https://127.0.0.1/mcp", "https://example.com:8080/mcp"} {
		err := h.m.AddServer(alice, PersonalServer{Name: "my-server", URL: raw, Auth: "none"})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("forbidden URL %s: %v", raw, err)
		}
	}
	if rows, err := h.m.ConnectedServers(alice.Subject); err != nil || len(rows) != 0 {
		t.Fatalf("forbidden server in catalog: %+v %v", rows, err)
	}
}
