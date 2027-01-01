package server

import (
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
)

func TestCapabilitiesFollowCallerAndPolicy(t *testing.T) {
	f := newStorageFixture(t)
	const path = "/api/canvases/notes/capabilities"
	for _, tc := range []struct {
		caller                              storageCaller
		viewer, writeShared, comments, post bool
	}{
		{f.owner, true, true, true, true},
		{f.grantee, true, false, true, false},
		{f.ownerToken, false, true, true, true},
		{f.admin, false, true, true, false},
		{f.link, false, false, false, false},
		{f.strangerWithLink, true, false, false, false},
	} {
		access := reviewGet[canvas.Capabilities](t, f.s, tc.caller, path).Available
		shared, ok := access[canvas.SharedStorage]
		_, discussion := access[canvas.Comments]
		collections, hasCollections := access[collectionsCapability]
		if !ok || shared.Write != tc.writeShared || access[canvas.ViewerStorage].Write != tc.viewer ||
			discussion != tc.comments || access[canvas.Comments].Write != tc.post ||
			hasCollections != tc.comments || collections.Write != tc.writeShared {
			t.Errorf("%s: wrong capabilities: %v", tc.caller.name, access)
		}
	}
	mustStatus(t, "unshared", f.stranger.do(t, f.s, "GET", path, ""), 404)
	const key = "/api/canvases/notes/data/shared/k"
	mustStatus(t, "seed", f.owner.do(t, f.s, "PUT", key, "42"), 204)
	policy, err := disabledCapabilities([]string{"storage.shared@notes", "storage.viewer", "comments@notes"})
	if err != nil {
		t.Fatal(err)
	}
	f.s.hubCfg.disabled = policy
	if got := reviewGet[canvas.Capabilities](t, f.s, f.owner, path).Available; got == nil || len(got) != 0 {
		t.Fatalf("disabled capabilities: %v", got)
	}
	other := reviewGet[canvas.Capabilities](t, f.s, f.owner, "/api/canvases/other/capabilities").Available
	if !other[canvas.SharedStorage].Write || !other[canvas.Comments].Write || !other[collectionsCapability].Write || len(other) != 3 {
		t.Fatalf("restrictions leaked: %v", other)
	}
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		rec := f.ownerToken.do(t, f.s, method, key, "43")
		if rec.Code != 403 || storageCode(rec) != "capability_disabled" {
			t.Errorf("%s disabled key: %d %s", method, rec.Code, rec.Body)
		}
	}
	mustStatus(t, "comments disabled", f.owner.do(t, f.s, "GET", notesComments, ""), 403)
	mustStatus(t, "comments disabled", f.owner.do(t, f.s, "POST", notesComments, `{"body":"no"}`), 403)
	f.s.hubCfg.disabled = nil
	if got := reviewGet[storageValueResponse](t, f.s, f.owner, key).Value; string(got) != "42" {
		t.Fatalf("disabled scope lost or changed data: %s", got)
	}
}

func TestCapabilitiesRejectInvalidRestrictions(t *testing.T) {
	for _, name := range []string{"storage.shard", "comments@", "comments@../other", "storage.viewer@a@b"} {
		if _, err := NewHub(config.Config{Dir: t.TempDir()}, HubOptions{PushToken: "test", DisableCapabilities: []string{name}}); err == nil {
			t.Errorf("hub ignored invalid restriction %q", name)
		}
	}
}
