package server

import (
	"maps"
	"net/http"
	"os"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

func TestEditorIsNotOwner(t *testing.T) {
	f := newStorageFixture(t)
	const base = "/api/canvases/notes"
	grant := func(role string) {
		t.Helper()
		if rec := f.owner.do(t, f.s, "POST", base+"/grants", `{"kind":"user","target":"bob@example.com","role":"`+role+`"}`); rec.Code != 200 {
			t.Fatalf("set %s: %d %s", role, rec.Code, rec.Body)
		}
	}
	grant("editor")
	for _, caller := range []storageCaller{f.granteeActor, f.granteeToken} {
		for _, test := range []struct {
			method, path, body string
			want               int
		}{
			{"PUT", base + "/files/index.html", "updated", 204},
			{"POST", base + "/snapshots", `{}`, 201},
			{"POST", "/api/push/notes", string(buildTar(t, []tarEntry{regFile("index.html", "pushed")})), 200},
			{"POST", base + "/grants", `{"kind":"everyone","role":"editor"}`, 403},
			{"DELETE", base + "/grants/team", "", 403},
			{"DELETE", base, "", 403},
			{"POST", base + "/transfer", `{"to":"bob@example.com"}`, 403},
			{"POST", base + "/copy", `{"to":"replica"}`, 403},
			{"POST", "/api/canvases", `{"id":"notes"}`, 403},
		} {
			req := caller
			if test.want < 300 {
				mustStatus(t, "unguarded "+test.path, caller.do(t, f.s, test.method, test.path, test.body), 428)
				tag := contentETag(t, caller.do(t, f.s, "GET", base+"/files", ""))
				req.headers = map[string]string{"If-Match": tag}
				maps.Copy(req.headers, caller.headers)
			}
			if r := req.do(t, f.s, test.method, test.path, test.body); r.Code != test.want {
				t.Fatalf("%s %s %s: %d %s", caller.name, test.method, test.path, r.Code, r.Body)
			}
		}
	}
	if owner, _, err := canvas.LoadOwnerGrants(f.s.metaDir, "notes"); err != nil || owner.Address != "alice@example.com" {
		t.Fatalf("push changed owner: %v %v", owner, err)
	}
	for _, method := range []string{"DELETE", "POST"} {
		path := base
		if method == "POST" {
			path += "/grants"
		}
		if r := f.grantee.do(t, f.s, method, path, `{"kind":"everyone"}`); r.Code != 403 {
			t.Fatalf("editor session %s = %d", method, r.Code)
		}
	}
	// The grant changes after gate admission but before the editor gets the lock.
	f.s.hubCfg.beforeWriteLock = func([]string) { f.s.hubCfg.beforeWriteLock = nil; grant("commenter") }
	if r := f.granteeToken.do(t, f.s, "PUT", base+"/files/index.html", "raced"); r.Code != 403 || readIndex(t, f.s, "notes") != "pushed" {
		t.Fatalf("racing downgrade: %d %s", r.Code, r.Body)
	}
	if r := f.granteeActor.do(t, f.s, "POST", base+"/snapshots", "{}"); r.Code != http.StatusForbidden {
		t.Fatalf("commenter made snapshot: %d", r.Code)
	}
}

func TestDeviceGroupRolesFollowLastLogin(t *testing.T) {
	f := newStorageFixture(t)
	if r := f.owner.do(t, f.s, "POST", "/api/canvases/notes/grants", `{"kind":"group","target":"team","role":"editor"}`); r.Code != 200 {
		t.Fatal(r.Code, r.Body)
	}
	d := storageCaller{bearer: mintDevice(t, f.s, "dave-cli", "dave@example.com")}
	const path = "/api/canvases/notes/files/index.html"
	mustStatus(t, "unguarded group edit", d.do(t, f.s, "PUT", path, "through group"), 428)
	d.headers = map[string]string{"If-Match": contentETag(t, d.do(t, f.s, "GET", path, ""))}
	if r := d.do(t, f.s, "PUT", path, "through group"); r.Code != 204 {
		t.Fatal(r.Code, r.Body)
	}
	hubLogin(t, f.s, f.idp, "sub-dave", "dave@example.com", true, nil)
	if r := d.do(t, f.s, "GET", path, ""); r.Code != 404 {
		t.Fatalf("device after group removal: %d", r.Code)
	}
	if r := d.do(t, f.s, "PUT", path, "no longer allowed"); r.Code != 403 {
		t.Fatalf("device after group removal: %d", r.Code)
	}
}

func TestEditorGuardFollowsGrantsAtCommit(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	const base = "/api/canvases/notes"
	const file = base + "/files/index.html"
	const grants = base + "/grants"
	// Legacy Viewer, group and link grants, then a Commenter, all remain solo.
	mustStatus(t, "legacy", f.ownerToken.do(t, s, "PUT", file, "solo"), 204)
	grant := func(role string) {
		t.Helper()
		mustStatus(t, "grant", f.owner.do(t, s, "POST", grants, `{"kind":"user","target":"bob@example.com","role":"`+role+`"}`), 200)
	}
	grant("commenter")
	mustStatus(t, "commenter", f.ownerToken.do(t, s, "PUT", file, "before"), 204)
	old := contentETag(t, f.ownerActor.do(t, s, "GET", file, ""))
	s.hubCfg.beforeWriteLock = func([]string) { s.hubCfg.beforeWriteLock = nil; grant("editor") }
	archive := string(buildTar(t, []tarEntry{regFile("index.html", "late")}))
	mustStatus(t, "editor granted while staging", f.ownerToken.do(t, s, "POST", "/api/push/notes", archive), 428)
	peer := f.granteeToken
	peer.headers = map[string]string{"If-Match": old}
	mustStatus(t, "peer saves", peer.do(t, s, "PUT", file, "peer"), 204)
	for _, writer := range []storageCaller{f.ownerActor, f.ownerToken, f.granteeActor, f.granteeToken, f.admin} {
		mustStatus(t, "unversioned "+writer.name, writer.do(t, s, "PUT", file, "oops"), 428)
		headers := map[string]string{"If-Match": old}
		maps.Copy(headers, writer.headers)
		writer.headers = headers
		mustStatus(t, "stale "+writer.name, writer.do(t, s, "PUT", file, "oops"), 409)
	}
	for _, invalid := range []string{"*", "W/" + old, old + ", " + old, ""} {
		bad := f.ownerToken
		bad.headers = map[string]string{"If-Match": invalid}
		mustStatus(t, "not a single read revision", bad.do(t, s, "PUT", file, "oops"), 409)
	}
	if readIndex(t, s, "notes") != "peer" {
		t.Fatal("peer work lost")
	}
	grant("viewer")
	mustStatus(t, "solo again", f.ownerToken.do(t, s, "PUT", file, "solo again"), 204)
	mustStatus(t, "revoked editor", peer.do(t, s, "PUT", file, "late"), 403)
}

func TestEditorGuardProtectsRecoveredPush(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: canvas.GrantGroup, Target: "team", Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	tag := contentETag(t, versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, 200))
	if _, err := canvas.MoveAside(s.canvasesDir, "c"); err != nil {
		t.Fatal(err)
	}
	archive := buildTar(t, []tarEntry{regFile("index.html", "late")})
	versionRequest(t, s, "POST", "/api/push/c", "", archive, 428)
	versionRequest(t, s, "POST", "/api/push/c", tag, archive, 409)
	if has, err := canvas.HasTombstone(s.canvasesDir, "c"); err != nil || !has || canvas.Exists(s.canvasesDir, "c") {
		t.Fatal("a refused push changed the interrupted canvas")
	}
	versionRequest(t, s, "POST", "/api/canvases", "", []byte(`{"id":"c"}`), 409)
	if readIndex(t, s, "c") != aliceIndex {
		t.Fatal("explicit recovery did not restore the original content")
	}
}

func TestEditorGuardProtectsStrandedCopy(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "src", "admin")
	ownedCanvas(t, s, "dst", "admin")
	if err := canvas.AddGrant(s.metaDir, "dst", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com", Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	const files = "/api/canvases/dst/files"
	const copyPath = "/api/canvases/src/copy"
	tag := contentETag(t, versionRequest(t, s, "GET", files, "", nil, 200))
	if err := os.RemoveAll(canvas.Dir(s.canvasesDir, "dst")); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"to":"dst","overwrite":true}`)
	versionRequest(t, s, "POST", copyPath, "", []byte(`{"to":"dst"}`), 428)
	versionRequest(t, s, "POST", copyPath, "", body, 428)
	versionRequest(t, s, "POST", copyPath, tag, body, 409)
	if canvas.Exists(s.canvasesDir, "dst") {
		t.Fatal("refused copy created a live canvas")
	}
	versionRequest(t, s, "POST", "/api/canvases", "", []byte(`{"id":"dst"}`), 201)
	live := contentETag(t, versionRequest(t, s, "GET", files, "", nil, 200))
	versionRequest(t, s, "POST", copyPath, live, body, 200)
	_, grants, err := canvas.LoadOwnerGrants(s.metaDir, "dst")
	if err != nil || len(grants) != 1 || grants[0].Target != "bob@example.com" || grants[0].Role != canvas.RoleEditor {
		t.Fatalf("lost target editor: %+v (%v)", grants, err)
	}
}
