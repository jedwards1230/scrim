package server

import (
	"net/http"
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
			if r := caller.do(t, f.s, test.method, test.path, test.body); r.Code != test.want {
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
