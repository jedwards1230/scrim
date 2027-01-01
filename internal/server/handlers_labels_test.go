package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
)

func TestCanvasLabelsFollowAccess(t *testing.T) {
	h := newAccountsAccess(t, namedGrants)
	h.reset(t)
	const path = docAPI + "/labels"
	for _, tc := range []struct {
		row    string
		status int
	}{
		{"anonymous", 401}, {"link", 401}, {"viewer/session", 403}, {"commenter/session", 403},
		{"commenter/agents", 403}, {"stranger+link/session", 403}, {"editor/session", 200},
		{"editor/agents", 200}, {"editor-group/session", 200}, {"owner/session", 200}, {"admin", 200},
	} {
		for _, caller := range h.callers[tc.row].creds {
			mustStatus(t, tc.row+"/"+caller.name, caller.do(t, h.s, http.MethodPatch, path, `{"add":["Needs review"]}`), tc.status)
		}
	}
	for row, want := range map[string]bool{"viewer/session": true, "stranger+link/session": true, "stranger/session": false} {
		items := reviewGet[[]apiclient.CanvasResponse](t, h.s, h.callers[row].creds[0], "/api/canvases")
		if got := slices.ContainsFunc(items, func(c apiclient.CanvasResponse) bool {
			return c.ID == "doc" && slices.Equal(c.Labels, []string{"Needs review"})
		}); got != want {
			t.Errorf("%s sees the canvas label = %t, want %t", row, got, want)
		}
	}
	link := h.callers["link"].creds[0]
	shell := link.do(t, h.s, http.MethodGet, "/c/doc/", "")
	mustStatus(t, "link viewer opens canvas", shell, 200)
	if !strings.Contains(shell.Body.String(), `<li dir="auto">Needs review</li>`) {
		t.Error("share-link viewer cannot see applied labels in the title menu")
	}

	editor := h.callers["editor/session"].creds[0]
	crossOrigin := editor
	crossOrigin.site = "same-site"
	mustStatus(t, "cross-origin Editor", crossOrigin.do(t, h.s, http.MethodPatch, path, `{"add":["Denied"]}`), 403)
	h.s.hubCfg.beforeWriteLock = func([]string) {
		h.s.hubCfg.beforeWriteLock = nil
		if _, err := canvas.RemoveGrant(h.s.metaDir, "doc", func(g canvas.Grant) bool { return g.Target == "ed@example.com" }); err != nil {
			t.Fatal(err)
		}
	}
	mustStatus(t, "Editor grant revoked before lock", editor.do(t, h.s, http.MethodPatch, path, `{"remove":["Needs review"]}`), 403)
	rec := h.owner.do(t, h.s, http.MethodPatch, path, `{"remove":["Needs review"]}`)
	mustStatus(t, "owner clears last label", rec, 200)
	if !strings.Contains(rec.Body.String(), `"labels":[]`) {
		t.Errorf("clearing labels returned %s", rec.Body)
	}
}

func TestCanvasLabelUpdatesAreAtomicAndSeparateFromFiles(t *testing.T) {
	h := newAccountsAccess(t, namedGrants)
	h.reset(t)
	const path = docAPI + "/labels"
	version := reviewGet[commentPage](t, h.s, h.owner, docAPI+"/comments").Version
	add := func(body string, want int) []string {
		t.Helper()
		rec := h.owner.do(t, h.s, http.MethodPatch, path, body)
		mustStatus(t, "update labels", rec, want)
		if want != 200 {
			return nil
		}
		var result struct{ Labels []string }
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Labels
	}
	if got := add(`{"add":[" 🚀 ","🚀","Draft","draft"]}`, 200); !slices.Equal(got, []string{"Draft", "draft", "🚀"}) {
		t.Fatalf("normalized labels: %q", got)
	}
	for _, label := range []string{`\u0000`, `  `, `\u200b`, `Draft\u200b`, `Draft\ufeff`, `\u202eDraft`, `Draft\u2028`, `\u200c\u200d`, `\u0301`} {
		add(`{"remove":["Draft"],"add":["`+label+`"]}`, 400)
	}
	if got := add(`{"add":["👩\u200d💻","می\u200cروم"]}`, 200); !slices.Contains(got, "👩\u200d💻") || !slices.Contains(got, "می\u200cروم") {
		t.Fatalf("labels lost joiners used in writing and emoji: %q", got)
	}
	add(`{"remove":["👩\u200d💻","می\u200cروم"]}`, 200)
	add(fmt.Sprintf(`{"add":[%q]}`, strings.Repeat("界", 49)), 400)
	add(fmt.Sprintf(`{"add":[%q]}`, strings.Repeat("x", 33<<10)), 413)
	if got := add(fmt.Sprintf(`{"remove":["draft"],"add":[%q]}`, strings.Repeat("界", 48)), 200); !slices.Equal(got, []string{"Draft", strings.Repeat("界", 48), "🚀"}) {
		t.Fatalf("remove + add after validation failures: %q", got)
	}
	var extras []string
	for i := range 18 {
		extras = append(extras, fmt.Sprintf("stage-%02d", i))
	}
	raw, err := json.Marshal(extras)
	if err != nil {
		t.Fatal(err)
	}
	add(`{"add":`+string(raw)+`}`, 400)
	wantLabels := append(extras, strings.Repeat("界", 48), "🚀")
	if got := add(`{"remove":["Draft"],"add":`+string(raw)+`}`, 200); !slices.Equal(got, wantLabels) {
		t.Fatalf("replacement at the label limit: %q", got)
	}
	if after := reviewGet[commentPage](t, h.s, h.owner, docAPI+"/comments").Version; after != version {
		t.Fatal("editing labels changed the content version")
	}
	push := h.owner
	push.headers = map[string]string{"If-Match": `"` + version + `"`}
	archive := buildTar(t, []tarEntry{regFile("index.html", "replacement")})
	mustStatus(t, "replace canvas files", push.do(t, h.s, http.MethodPost, "/api/push/doc", string(archive)), 200)
	info, err := canvas.Get(h.s.canvasesDir, h.s.metaDir, "doc")
	if err != nil || !slices.Equal(info.Labels, wantLabels) {
		t.Fatalf("labels after a push = %q, %v", info.Labels, err)
	}
	mustStatus(t, "never create a canvas by labeling it", h.owner.do(t, h.s, http.MethodPatch, "/api/canvases/absent/labels", `{"add":["new"]}`), 404)
}
