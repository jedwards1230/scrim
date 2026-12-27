package mcpserver

import (
	"net/http"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/mcpserver/views"
)

// appTools maps each app to the one tool that opens it. A host opens an app on
// every call of a linked tool, so linking one that agents use for their own
// work (list_comments, say) would be a regression.
var appTools = map[string]string{
	cardApp:     "show_canvas",
	commentsApp: "show_comments",
	versionsApp: "show_versions",
}

func TestAppsHangOnTheirOwnTool(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir()}
	for _, tc := range []struct {
		name string
		hub  *HubTarget
		want map[string]string
	}{
		{"local", nil, map[string]string{}},
		{"hub", &HubTarget{BaseURL: "http://127.0.0.1:7788", Token: "tok"}, appTools},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := connectInMemory(t, NewServer(cfg, "test", tc.hub))
			linked := map[string]string{}
			for tool, err := range session.Tools(t.Context(), nil) {
				if err != nil {
					t.Fatal(err)
				}
				ui, ok := tool.Meta["ui"].(map[string]any)
				if !ok {
					continue
				}
				uri, _ := ui["resourceUri"].(string)
				if other, dup := linked[uri]; dup {
					t.Errorf("%s opens from both %s and %s", uri, other, tool.Name)
				}
				linked[uri] = tool.Name
				if !tool.Annotations.ReadOnlyHint {
					t.Errorf("%s opens an app but is not read-only", tool.Name)
				}
			}
			if len(linked) != len(tc.want) {
				t.Errorf("linked apps = %v, want %v", linked, tc.want)
			}
			for app, tool := range tc.want {
				uri := appURI(app)
				if linked[uri] != tool {
					t.Errorf("%s opens from %q, want %q", uri, linked[uri], tool)
				}
				res, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: uri})
				if err != nil || len(res.Contents) != 1 {
					t.Fatalf("reading %s: %v, %v", uri, res, err)
				}
				page := res.Contents[0]
				if page.MIMEType != views.MIMEType || page.URI != uri || page.Text != views.HTML(app) {
					t.Errorf("%s is not the built page: type %q, %d bytes", uri, page.MIMEType, len(page.Text))
				}
			}
		})
	}
}

// show_comments is another way to read, not another permission: the hub gives
// each caller what list_comments would, minus resolved threads.
func TestShowComments(t *testing.T) {
	as := newFakeAS(t)
	h := startAccountsHub(t, as.server.URL, map[string]string{"alice": "alice@example.com", "bob": "bob@example.com"})
	h.seed(t, "report", "alice@example.com")
	b := newHubBackend(h.url, "", h.attestor)
	b.attestor = true
	person := func(who string) actor {
		return actor{ID: who, Email: who + "@example.com", ClientID: "chat", Issuer: h.issuer}
	}
	alice, bob := ctxWithActor(t.Context(), person("alice")), ctxWithActor(t.Context(), person("bob"))

	_, page, _ := b.handleListComments(alice, nil, listCommentsInput{ID: "report"})
	var ids []string
	for _, body := range []string{"Settled", "Still open"} {
		_, posted, err := b.handlePostComment(alice, nil, postCommentInput{ID: "report", Version: page.Version, Body: body})
		if err != nil || posted.ThreadID == "" {
			t.Fatal("could not post")
		}
		ids = append(ids, posted.ThreadID)
	}
	if res, _, _ := b.handleResolveComment(alice, nil, commentThreadInput{ID: "report", ThreadID: ids[0]}); res.IsError {
		t.Fatal("could not resolve")
	}

	show := showCommentsInput{ID: "report"}
	res, got, _ := b.handleShowComments(alice, nil, show)
	if res.IsError || len(got.Threads) != 1 || got.Threads[0].ID != ids[1] || !got.CanComment || !got.Threads[0].CanResolve {
		t.Fatalf("owner sees %+v", got)
	}
	wantText, _, _ := b.handleListComments(alice, nil, listCommentsInput{ID: "report", OpenOnly: true})
	if mustText(t, res) != mustText(t, wantText) {
		t.Error("the text for clients without apps differs from list_comments")
	}

	res, _, _ = b.handleShowComments(bob, nil, show)
	wantToolError(t, res, "404")
	if _, err := b.ShareCanvas(alice, "report", "user", "bob@example.com", "viewer"); err != nil {
		t.Fatal(err)
	}
	res, got, _ = b.handleShowComments(bob, nil, show)
	if res.IsError || len(got.Threads) != 1 || got.CanComment || got.CanManage || got.Threads[0].CanResolve {
		t.Fatalf("viewer sees %+v", got)
	}
}

// Over HTTP the page needs the read scope like the tool that opens it, and is
// not left for the tools' heavy slots to admit.
func TestAppPageOverHTTP(t *testing.T) {
	as := newFakeAS(t)
	rig := newScopeGateRig(t, newTestValidator(t, as, "https://scrim-mcp.example"))
	body := `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"` + appURI(commentsApp) + `"}}`
	token := func(scope string) string {
		return as.mint(t, mintOpts{aud: testAudience, sub: "alice", scope: scope, extra: map[string]any{"email": "alice@example.com"}})
	}
	if resp, _ := rig.post(t, token(scopeRead), body); resp.StatusCode != http.StatusOK {
		t.Errorf("read scope: status %d", resp.StatusCode)
	}
	if resp, _ := rig.post(t, token("openid"), body); resp.StatusCode != http.StatusForbidden {
		t.Errorf("no scrim scope: status %d, want 403", resp.StatusCode)
	}
}
