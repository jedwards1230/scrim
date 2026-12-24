package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/config"
)

func TestStorageConditionalWrites(t *testing.T) {
	// Keep the provider separate from hub metadata. The API must observe its
	// state and a canvas delete must purge it, including outstanding versions.
	provider := canvasdata.New(t.TempDir())
	admin := storageCaller{bearer: "test-push-token"}
	s, err := NewHub(config.Config{Dir: t.TempDir(), Host: "127.0.0.1"}, HubOptions{PushToken: admin.bearer, CanvasData: provider})
	if err != nil {
		t.Fatal(err)
	}
	ownedCanvas(t, s, "demo", "admin")
	const path = "/api/canvases/demo/data/shared/k"
	space := provider.Bind("demo", canvasdata.Bucket{Scope: canvasdata.Shared})
	if _, err := space.Set("k", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	request := func(method, body, match string, want int) string {
		t.Helper()
		caller := admin
		if match == "*" {
			caller.headers = map[string]string{"If-None-Match": "*"}
		} else if match != "" {
			caller.headers = map[string]string{"If-Match": match}
		}
		rec := caller.do(t, s, method, path, body)
		mustStatus(t, method, rec, want)
		if want == 412 && storageCode(rec) != "precondition_failed" {
			t.Fatalf("wrong conflict response: %s", rec.Body)
		}
		return rec.Header().Get("ETag")
	}
	old := request("GET", "", "", 200)
	if len(old) < 3 || old[0] != '"' || old[len(old)-1] != '"' {
		t.Fatalf("missing strong ETag: %q", old)
	}
	request("PUT", `0`, "*", 412)
	current := request("PUT", `2`, old, 204)
	request("PUT", `3`, old, 412)
	request("DELETE", "", old, 412)
	v, ok, err := space.Get("k")
	if err != nil || !ok || string(v.RawMessage) != "2" || request("GET", "", "", 200) != current {
		t.Fatalf("stale writes changed the winning value or ETag: %v, %v, %v", v, ok, err)
	}
	request("DELETE", "", current, 204)
	request("DELETE", "", current, 412)
	request("PUT", `2`, current, 412)
	request("DELETE", "", "", 204)
	recreated := request("PUT", `2`, "*", 204)
	request("DELETE", "", current, 412)
	mustStatus(t, "delete canvas", admin.do(t, s, "DELETE", "/api/canvases/demo", ""), 204)
	if _, ok, err := space.Get("k"); err != nil || ok {
		t.Fatalf("deleted canvas still has provider data: %v, %v", ok, err)
	}
	ownedCanvas(t, s, "demo", "admin")
	request("PUT", `2`, "", 204)
	request("PUT", `3`, recreated, 412)
}

func TestStorageConditionalIsolation(t *testing.T) {
	f := newStorageFixture(t)
	const path = "/api/canvases/notes/data/viewer/k"
	rec := f.owner.do(t, f.s, "PUT", path, `null`)
	mustStatus(t, "seed", rec, 204)
	match := map[string]string{"If-Match": rec.Header().Get("ETag")}
	for _, tc := range []struct {
		caller storageCaller
		path   string
	}{
		{f.owner, "/api/canvases/notes/data/viewer/other"},
		{f.owner, "/api/canvases/other/data/viewer/k"},
		{f.owner, "/api/canvases/notes/data/shared/k"},
		{f.grantee, path},
	} {
		mustStatus(t, "other key", tc.caller.do(t, f.s, "PUT", tc.path, `null`), 204)
		tc.caller.headers = match
		mustStatus(t, "foreign version", tc.caller.do(t, f.s, "DELETE", tc.path, ""), 412)
	}
	owner := f.owner
	owner.headers = match
	mustStatus(t, "own unchanged key", owner.do(t, f.s, "PUT", path, `1`), 204)
}

func TestStorageMalformedPreconditions(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "demo", "admin")
	const path = "/api/canvases/demo/data/shared/k"
	admin := storageCaller{bearer: "test-push-token"}
	seed := admin.do(t, s, "PUT", path, `1`)
	mustStatus(t, "seed", seed, 204)
	tag := seed.Header().Get("ETag")
	handler := s.routes()
	for _, tc := range []struct {
		method  string
		headers http.Header
	}{
		{"PUT", http.Header{"If-Match": {""}}},
		{"PUT", http.Header{"If-Match": {"*"}}},
		{"PUT", http.Header{"If-Match": {"unquoted"}}},
		{"PUT", http.Header{"If-Match": {`""`}}},
		{"PUT", http.Header{"If-Match": {`"` + strings.Repeat("x", 129) + `"`}}},
		{"PUT", http.Header{"If-Match": {tag, tag}}},
		{"DELETE", http.Header{"If-Match": {"W/" + tag}}},
		{"DELETE", http.Header{"If-Match": {tag + ", " + tag}}},
		{"DELETE", http.Header{"If-None-Match": {"*"}}},
		{"PUT", http.Header{"If-None-Match": {tag}}},
		{"PUT", http.Header{"If-None-Match": {"*", "*"}}},
		{"PUT", http.Header{"If-Match": {tag}, "If-None-Match": {"*"}}},
	} {
		r := httptest.NewRequest(tc.method, path, strings.NewReader(`2`))
		r.Header = tc.headers
		r.Header.Set("Authorization", "Bearer "+admin.bearer)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != 400 || storageCode(rec) != "invalid_precondition" {
			t.Errorf("%s match=%q none=%q: %d %s", tc.method, tc.headers.Values("If-Match"), tc.headers.Values("If-None-Match"), rec.Code, rec.Body)
		}
	}
	if got := admin.do(t, s, "GET", path, ""); got.Code != 200 || got.Header().Get("ETag") != tag {
		t.Fatalf("malformed condition changed the key: %d %s", got.Code, got.Body)
	}
}
