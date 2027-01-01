package server

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/logging"
)

// storeContents is a readable, empty example of every file the hub keeps
// directly under its meta directory whose name a canvas id could spell.
var storeContents = map[string]string{
	"accounts.json":                "[]",
	"agent-connections.json":       "[]",
	"principals.json":              "[]",
	"sessions.json":                "[]",
	"tokens.json":                  "[]",
	"tool-connections.json":        `{"version":1,"grants":[]}`,
	"tool-servers-by-account.json": `{"version":1,"epoch":"fixture","accounts":{}}`,
}

func storeIDs() []string {
	ids := make([]string, 0, len(storeContents))
	for _, name := range slices.Sorted(maps.Keys(storeContents)) {
		ids = append(ids, strings.TrimSuffix(name, ".json"))
	}
	return ids
}

// writeStores puts every example store that is not there yet in the hub's meta
// directory.
func writeStores(t *testing.T, metaDir string) {
	t.Helper()
	if err := os.MkdirAll(metaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range storeContents {
		p := filepath.Join(metaDir, name)
		if _, err := os.Stat(p); err == nil {
			continue
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// dropLastUse removes from a metaFiles snapshot when each device was last used,
// the one thing in a store that a refused request may change.
func dropLastUse(t *testing.T, files map[string]string) {
	t.Helper()
	raw, ok := files[device.FileName]
	if !ok {
		return
	}
	var devices []map[string]any
	if err := json.Unmarshal([]byte(raw), &devices); err != nil {
		t.Errorf("%s is no longer a list of devices: %v\n%s", device.FileName, err, raw)
		return
	}
	for _, d := range devices {
		delete(d, "last_used")
	}
	files[device.FileName] = mustJSON(t, devices)
}

// TestHubRefusesReservedNames: no way of making a canvas on a hub accepts the
// name of a file the hub keeps for itself, in any case, whoever asks and
// whether or not the file exists yet. The refusal says why and writes nothing.
func TestHubRefusesReservedNames(t *testing.T) {
	tarball := string(buildTar(t, []tarEntry{regFile("page.md", "# hi")}))
	entries := []struct {
		name string
		do   func(id string) (method, path, body string)
	}{
		{"create", func(id string) (string, string, string) {
			return http.MethodPost, "/api/canvases", `{"id":"` + id + `"}`
		}},
		{"push", func(id string) (string, string, string) { return http.MethodPost, "/api/push/" + id, tarball }},
		{"post", func(id string) (string, string, string) { return http.MethodPut, "/api/push/" + id, tarball }},
		{"copy", func(id string) (string, string, string) {
			return http.MethodPost, "/api/canvases/src/copy", `{"to":"` + id + `","overwrite":true}`
		}},
	}
	ids := storeIDs()
	for _, id := range storeIDs() {
		ids = append(ids, strings.ToUpper(id[:1])+id[1:], strings.ToUpper(id))
	}

	for _, stores := range []bool{false, true} {
		for _, hub := range []string{"open", "accounts"} {
			var s *Server
			var creds apiCreds
			if hub == "open" {
				s, creds = newHubWithMetaFiles(t, nil, nil), adminCreds
				ownedCanvas(t, s, "src", adminLabel)
			} else {
				s, _, _ = newOIDCHub(t)
				bindAccount(t, s, "sub-alice", "alice@example.com", true)
				raw, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
				if err != nil {
					t.Fatal(err)
				}
				creds = apiCreds{bearer: raw}
				ownedCanvas(t, s, "src", "alice@example.com")
			}
			name := hub + " hub, no stores yet"
			if stores {
				writeStores(t, s.metaDir)
				name = hub + " hub with stores"
			}
			before := metaFiles(t, s)
			for _, e := range entries {
				for _, id := range ids {
					t.Run(name+"/"+e.name+"/"+id, func(t *testing.T) {
						method, path, body := e.do(id)
						rec := apiRequest(t, s, method, path, creds, body)
						if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "that name is reserved") {
							t.Errorf("%s %s = %d (%s), want 400 saying the name is reserved", method, path, rec.Code, rec.Body)
						}
						if canvas.Exists(s.canvasesDir, id) {
							t.Error("a canvas directory was made")
						}
					})
				}
			}
			after := metaFiles(t, s)
			dropLastUse(t, before)
			dropLastUse(t, after)
			assertSameFiles(t, name, after, before)
		}
	}
}

// TestHubKeepsStoresFromCanvasDirectories: a directory that already has the
// name of one of the hub's files, however it got there, never costs the hub
// that file. Starting, both migrations and every write leave all of them as
// they were, and write no record for the directory.
func TestHubKeepsStoresFromCanvasDirectories(t *testing.T) {
	s, _, _ := operatorHub(t)
	raw, _, err := s.devices.Mint("laptop", "op@example.com", "sub-op")
	if err != nil {
		t.Fatal(err)
	}
	writeStores(t, s.metaDir)
	ids := storeIDs()
	for _, id := range storeIDs() {
		ids = append(ids, strings.ToUpper(id))
	}
	for _, id := range ids {
		dir := canvas.Dir(s.canvasesDir, id)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("hi"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := metaFiles(t, s)
	dropLastUse(t, before)
	check := func(what string) {
		t.Helper()
		after := metaFiles(t, s)
		dropLastUse(t, after)
		if what == "writes" {
			for name := range after {
				if strings.Contains(name, string(filepath.Separator)) {
					delete(after, name) // per-canvas state in its own directory
				}
			}
		}
		assertSameFiles(t, what, after, before)
	}

	var out bytes.Buffer
	logging.SetOutput(&out)
	t.Cleanup(func() { logging.SetOutput(nil) })
	s.migrateLegacyOwners()
	check("startup")
	restarted, err := NewHub(s.cfg, HubOptions{PushToken: "test-push-token", AllowCIDRs: []string{"127.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	if broken := restarted.brokenStores(); len(broken) != 0 {
		t.Errorf("stores unreadable after a restart: %+v", broken)
	}
	check("restart")
	if !strings.Contains(out.String(), "a name the hub uses for its own files") {
		t.Errorf("the startup log does not say why a canvas was skipped: %q", out.String())
	}
	for _, id := range ids {
		if strings.Contains(out.String(), id) {
			t.Errorf("the startup log names canvas %q", id)
		}
	}

	for _, q := range []string{"?dry_run=true", ""} {
		_, resp := runMigration(t, s, q)
		if len(resp.Canvases) != 0 {
			t.Errorf("operator migration%s moved %v", q, migratedIDs(resp))
		}
		if len(resp.Failed) != len(ids) || !strings.Contains(resp.Failed[0].Error, "reserved") {
			t.Errorf("operator migration%s failed = %+v, want all %d named as reserved", q, resp.Failed, len(ids))
		}
	}
	check("operator migration")

	rec := apiRequest(t, s, http.MethodPost, identityMigrationPath+"?mode=apply", adminCreds, "")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "reserved") {
		t.Errorf("identity migration = %d (%s), want 500 naming the reserved canvases", rec.Code, rec.Body)
	}
	check("identity migration")

	tarball := string(buildTar(t, []tarEntry{regFile("index.html", "new")}))
	for _, creds := range []apiCreds{adminCreds, {bearer: raw}} {
		for _, id := range ids {
			base := "/api/canvases/" + id
			for _, c := range []struct{ method, path, body string }{
				{http.MethodDelete, base, ""},
				{http.MethodPost, "/api/canvases", `{"id":"` + id + `","title":"x"}`},
				{http.MethodPost, "/api/push/" + id, tarball},
				{http.MethodPut, base + "/files/a.txt", "x"},
				{http.MethodPost, base + "/grants", `{"kind":"everyone"}`},
				{http.MethodPost, base + "/transfer", `{"to":"op@example.com"}`},
				{http.MethodPost, base + "/copy", `{"to":"elsewhere"}`},
			} {
				if rec := apiRequest(t, s, c.method, c.path, creds, c.body); rec.Code < 400 || rec.Code >= 500 {
					t.Errorf("%s %s = %d (%s), want a 4xx", c.method, c.path, rec.Code, rec.Body)
				}
			}
			if b, err := os.ReadFile(filepath.Join(canvas.Dir(s.canvasesDir, id), "index.html")); err != nil || string(b) != "hi" {
				t.Errorf("canvas %s's own file = %q, %v; want it untouched", id, b, err)
			}
		}
	}
	check("writes")
}

// TestLocalDaemonReservesNoNames: the local daemon keeps none of the hub's
// files, so every one of those names is an ordinary canvas there.
func TestLocalDaemonReservesNoNames(t *testing.T) {
	s := New(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true, AllowHost: "example.com"})
	for _, id := range storeIDs() {
		if rec := apiRequest(t, s, http.MethodPost, "/api/canvases", apiCreds{}, `{"id":"`+id+`","title":"Mine"}`); rec.Code != http.StatusCreated {
			t.Errorf("create %s = %d (%s), want 201", id, rec.Code, rec.Body)
		}
		if info, err := canvas.GetStrict(s.canvasesDir, s.metaDir, id); err != nil || info.Title != "Mine" {
			t.Errorf("canvas %s = %+v, %v; want its title", id, info, err)
		}
		if rec := apiRequest(t, s, http.MethodDelete, "/api/canvases/"+id, apiCreds{}, ""); rec.Code != http.StatusNoContent {
			t.Errorf("delete %s = %d (%s), want 204", id, rec.Code, rec.Body)
		}
	}
	if left := metaFiles(t, s); len(left) != 0 {
		t.Errorf("left under meta: %v", left)
	}
}

// metaFileNames finds every file or directory name that code outside
// internal/canvas joins directly onto the meta directory, as
// filepath.Join(metaDir, name), and returns each with where it is. A name that
// is not a string constant of its own package is returned as "".
func metaFileNames(t *testing.T) map[token.Position]string {
	t.Helper()
	found := map[token.Position]string{}
	fset := token.NewFileSet()
	packages := map[string][]*ast.File{}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err == nil && f.Name.Name != "canvas" {
			packages[filepath.Dir(path)] = append(packages[filepath.Dir(path)], f)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, files := range packages {
		consts := map[string]string{}
		value := func(e ast.Expr) string {
			switch e := e.(type) {
			case *ast.BasicLit:
				v, _ := strconv.Unquote(e.Value)
				return v
			case *ast.Ident:
				return consts[e.Name]
			}
			return ""
		}
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				if spec, ok := n.(*ast.ValueSpec); ok {
					for i, v := range spec.Values {
						if s := value(v); s != "" {
							consts[spec.Names[i].Name] = s
						}
					}
				}
				return true
			})
		}
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 2 {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Join" && isMetaDir(call.Args[0]) {
					found[fset.Position(call.Pos())] = value(call.Args[1])
				}
				return true
			})
		}
	}
	return found
}

// isMetaDir reports whether e names the meta directory: metaDir, x.metaDir,
// x.MetaDir or x.MetaDir().
func isMetaDir(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return strings.EqualFold(e.Name, "metaDir")
	case *ast.SelectorExpr:
		return isMetaDir(e.Sel)
	case *ast.CallExpr:
		return isMetaDir(e.Fun)
	}
	return false
}

// needsReserving reports whether a canvas id could spell the name of a file in
// the meta directory that metaDir does not reserve.
func needsReserving(metaDir, name string) bool {
	id, ok := strings.CutSuffix(strings.ToLower(name), ".json")
	return ok && canvas.ValidateID(id) == nil && canvas.CheckReserved(metaDir, id) == nil
}

// TestHubFilesAreReserved fails when somebody adds a file to the hub's meta
// directory whose name a canvas could take: add it to hubFiles, or give it a
// name no canvas id can spell, such as one with another dot in it.
func TestHubFilesAreReserved(t *testing.T) {
	s := newHubWithMetaFiles(t, nil, nil)
	names := map[string]bool{}
	for pos, name := range metaFileNames(t) {
		names[name] = true
		if name == "" {
			t.Errorf("%s: name the file by a string constant of its package, so this test can check it", pos)
		} else if needsReserving(s.metaDir, name) {
			t.Errorf("%s: a canvas can be named after %s; add it to hubFiles, or give it a name with another dot in it", pos, name)
		}
	}
	// What the scan is known to find, so that it cannot quietly stop finding.
	for _, name := range append(slices.Clone(hubFiles), pinLedgerFile, "comments") {
		if !names[name] {
			t.Errorf("the scan did not find %s", name)
		}
	}
	for name := range storeContents {
		if !slices.Contains(hubFiles, name) {
			t.Errorf("%s is not in hubFiles", name)
		}
	}
	for name, want := range map[string]bool{
		"new-store.json": true, "New-Store.JSON": true,
		"new.store.json": false, "_new.json": false, "new-store": false, "tokens.json": false,
	} {
		if got := needsReserving(s.metaDir, name); got != want {
			t.Errorf("needsReserving(%q) = %v, want %v", name, got, want)
		}
	}
}
