package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// show_canvas shows each caller what list and list_grants would, says whether
// they may share, and never carries a share-link secret.
func TestShowCanvas(t *testing.T) {
	as := newFakeAS(t)
	h := startAccountsHub(t, as.server.URL, map[string]string{"alice": "alice@example.com", "bob": "bob@example.com"})
	h.seed(t, "report", "alice@example.com")
	b := newHubBackend(h.url, "https://scrim.example", h.attestor)
	b.attestor = true
	person := func(who string) actor {
		return actor{ID: who, Email: who + "@example.com", ClientID: "chat", Issuer: h.issuer}
	}
	alice, bob := ctxWithActor(t.Context(), person("alice")), ctxWithActor(t.Context(), person("bob"))
	in := showCanvasInput{ID: "report"}

	res, got, _ := b.handleShowCanvas(alice, nil, in)
	if res.IsError || !got.IsOwner || !got.CanShare || !got.Enforced || got.Grants == nil || len(*got.Grants) != 0 {
		t.Fatalf("owner of an unshared canvas sees %+v", got)
	}
	if time.Since(got.AsOf).Abs() > time.Minute {
		t.Errorf("as_of = %v, want the time of the call", got.AsOf)
	}
	if got.URL != "https://scrim.example/c/report/" || !strings.Contains(mustText(t, res), "visible to: only alice@example.com") {
		t.Errorf("url %q, text %q", got.URL, mustText(t, res))
	}

	// A canvas somebody can't view looks like one that doesn't exist.
	hidden, _, _ := b.handleShowCanvas(bob, nil, in)
	missing, _, _ := b.handleShowCanvas(alice, nil, showCanvasInput{ID: "nothing"})
	if wantToolError(t, hidden, "canvas not found: report"); !missing.IsError {
		t.Error("a missing canvas is not an error")
	}

	link, err := b.ShareCanvas(alice, "report", "link", "", "")
	if err != nil || link.LinkSecret == "" {
		t.Fatalf("no link: %v", err)
	}
	if _, err := b.ShareCanvas(alice, "report", "everyone", "", "commenter"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ShareCanvas(alice, "report", "user", "cara@example.com", "editor"); err != nil {
		t.Fatal(err)
	}

	// Bob gets in with everybody else, so who is named stays hidden from him.
	res, got, _ = b.handleShowCanvas(bob, nil, in)
	if res.IsError || got.Grants != nil || got.CanShare || got.IsOwner || strings.Contains(mustText(t, res), "cara") {
		t.Errorf("a caller without the sharing list sees %+v, %q", got, mustText(t, res))
	}

	res, got, _ = b.handleShowCanvas(alice, nil, in)
	if res.IsError || got.Grants == nil || len(*got.Grants) != 3 {
		t.Fatalf("owner sees %+v", got)
	}
	for _, g := range *got.Grants {
		if g.Pending != (g.Target == "cara@example.com") {
			t.Errorf("pending = %v for %+v", g.Pending, g)
		}
	}
	whole, _ := json.Marshal(got)
	if all := string(whole) + mustText(t, res); strings.Contains(all, link.LinkSecret) || !strings.Contains(all, link.LinkID) {
		t.Error("the card must name a share link by its id and never carry its secret")
	}

	// Named as a Viewer, Bob sees the list but may not change it.
	if _, err := b.ShareCanvas(alice, "report", "user", "bob@example.com", "viewer"); err != nil {
		t.Fatal(err)
	}
	if _, got, _ = b.handleShowCanvas(bob, nil, in); got.Grants == nil || len(*got.Grants) != 4 || got.CanShare || got.IsOwner {
		t.Errorf("a named viewer sees %+v", got)
	}

	// A connection that may only read is offered no sharing, owner or not.
	if _, got, _ = b.handleShowCanvas(ctxWithGrantedScopes(alice, []string{scopeRead}), nil, in); got.CanShare || !got.IsOwner {
		t.Errorf("owner with read scope sees %+v", got)
	}
}

// Without sign-in the hub enforces no grants, and the card has to say so.
func TestShowCanvasOpenHub(t *testing.T) {
	h := startStorageHub(t, false)
	h.seed(t, "report", "admin")
	b := newHubBackend(h.url, "", h.push)
	res, got, _ := b.handleShowCanvas(t.Context(), nil, showCanvasInput{ID: "report"})
	if res.IsError || got.Enforced || !strings.Contains(mustText(t, res), "canvases are not private") {
		t.Errorf("open hub shows %+v, %q", got, mustText(t, res))
	}
}
