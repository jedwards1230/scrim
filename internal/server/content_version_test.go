package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

func versionRequest(t *testing.T, s *Server, method, path, match string, body []byte, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := adminReq(method, path, body)
	if match != "" {
		r.Header.Set("If-Match", match)
	}
	rec := do(t, s, r)
	if rec.Code != want {
		t.Fatalf("%s %s: got %d %s, want %d", method, path, rec.Code, rec.Body.String(), want)
	}
	return rec
}

func contentETag(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	tag := rec.Result().Header.Get("ETag")
	if len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		t.Fatalf("expected a strong, quoted ETag, got %q (%d %s)", tag, rec.Code, rec.Body.String())
	}
	return tag
}

func TestCanvasVersionSurvivesRestartNotRecreation(t *testing.T) {
	const file = "/api/canvases/c/files/index.html"
	s, ts := newHubTestServer(t, nil, "")
	// A canvas created before the upgrade has no version yet.
	ownedCanvas(t, s, "c", "admin")
	initial := contentETag(t, versionRequest(t, s, "GET", file, "", nil, 200))
	listing := versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, 200)
	if contentETag(t, listing) != initial {
		t.Fatal("the file and its listing disagree")
	}
	written := contentETag(t, versionRequest(t, s, "PUT", file, initial, []byte("saved"), 204))
	if written == initial {
		t.Fatal("a successful conditional PUT did not advance the version")
	}
	ts.Close()
	s, err := NewHub(s.cfg, HubOptions{PushToken: hubToken})
	if err != nil {
		t.Fatal(err)
	}
	read := versionRequest(t, s, "GET", file, "", nil, 200)
	if contentETag(t, read) != written || read.Body.String() != "saved" {
		t.Fatal("a restarted hub lost the content/version pair")
	}
	versionRequest(t, s, "DELETE", "/api/canvases/c", "", nil, 204)
	archive := buildTar(t, []tarEntry{regFile("index.html", "saved")})
	versionRequest(t, s, "POST", "/api/push/c", written, archive, 409)
	ownedCanvas(t, s, "src", "admin")
	versionRequest(t, s, "POST", "/api/canvases/src/copy", written, []byte(`{"to":"c","overwrite":true}`), 409)
	if canvas.Exists(s.canvasesDir, "c") {
		t.Fatal("a conditional write resurrected a deleted canvas")
	}
	created := contentETag(t, versionRequest(t, s, "POST", "/api/canvases", "", []byte(`{"id":"c"}`), 201))
	if created == initial || created == written {
		t.Fatal("recreating the id reused a version")
	}
	versionRequest(t, s, "PUT", file, written, []byte("stale"), 409)
	versionRequest(t, s, "GET", file, "", nil, 404)
}

func TestConditionalCanvasWrites(t *testing.T) {
	const file = "/api/canvases/c/files/index.html"
	const snaps = "/api/canvases/c/snapshots"
	const copyPath = "/api/canvases/src/copy"
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "src", "admin")
	source := contentETag(t, versionRequest(t, s, "GET", "/api/canvases/src/files", "", nil, 200))
	copied := contentETag(t, versionRequest(t, s, "POST", copyPath, "", []byte(`{"to":"c"}`), 200))
	if copied == source {
		t.Fatal("copy inherited the source version")
	}
	original := contentETag(t, versionRequest(t, s, "PUT", file, "", []byte("original"), 204))
	snap := versionRequest(t, s, "POST", snaps, original, nil, 201)
	if contentETag(t, snap) != original {
		t.Fatal("taking a snapshot changed the content version")
	}
	revert := snaps + "/" + extractJSONField(t, snap.Body.Bytes(), "name") + "/revert"
	// Even an unrelated file makes a PATCH stale, despite its anchor still matching.
	current := contentETag(t, versionRequest(t, s, "PUT", "/api/canvases/c/files/style.css", "", []byte("body{}"), 204))
	if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: canvas.GrantEveryone, Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	patch := []byte(`{"old_string":"original","new_string":"edited"}`)
	archive := buildTar(t, []tarEntry{regFile("index.html", "pushed")})
	overwrite := []byte(`{"to":"c","overwrite":true}`)
	for _, tc := range []struct {
		method, path, conflict string
		body                   []byte
	}{
		{"PUT", file, "index.html", []byte("stale")},
		{"PATCH", file, "index.html", patch},
		{"POST", snaps, "c", nil},
		{"POST", revert, "c", nil},
		{"POST", "/api/push/c", "c", archive},
		{"POST", copyPath, "c", overwrite},
	} {
		missing := versionRequest(t, s, tc.method, tc.path, "", tc.body, 428)
		if missing.Header().Get("ETag") != "" || !strings.Contains(missing.Body.String(), "If-Match") {
			t.Fatal("missing version must direct writer to review the target, not hand back a token to replay")
		}
		rec := versionRequest(t, s, tc.method, tc.path, original, tc.body, 409)
		if contentETag(t, rec) != current || extractJSONField(t, rec.Body.Bytes(), "version") != strings.Trim(current, `"`) ||
			extractJSONField(t, rec.Body.Bytes(), "path") != tc.conflict {
			t.Fatalf("%s %s conflict did not identify the current version and target: %s", tc.method, tc.path, rec.Body.String())
		}
	}
	if entries := snapshotsOf(t, s.cfg.VersionsDir(), "c"); len(entries) != 1 {
		t.Fatalf("stale requests left snapshots: %+v", entries)
	}
	read := versionRequest(t, s, "GET", file, "", nil, 200)
	if contentETag(t, read) != current || read.Body.String() != "original" {
		t.Fatal("stale request changed the file or its version")
	}
	// Each mutation's returned version must immediately work on the next,
	// regardless of which route made it. Revert must not revive an old token.
	seen := map[string]bool{original: true, current: true, source: true, copied: true}
	for i, tc := range []struct {
		method, path, want, operation, label string
		body                                 []byte
	}{
		{"PATCH", file, "edited", "file.edit", "preedit", patch},
		{"POST", "/api/push/c", "pushed", "push", "prepush", archive},
		{"POST", revert, "original", "revert", "prerevert", nil},
		{"POST", copyPath, readIndex(t, s, "src"), "copy", "precopy", overwrite},
	} {
		base := current
		before := readIndex(t, s, "c")
		rec := versionRequest(t, s, tc.method, tc.path, current, tc.body, 200)
		current = contentETag(t, rec)
		entries := revisionHistory(t, s, storageCaller{bearer: hubToken}, "c")
		if len(entries) != i+2 || entries[0].Label != tc.label || entries[0].Revision == nil {
			t.Fatalf("want the original snapshot and one undo per write: %+v", entries)
		}
		rev := entries[0].Revision
		if rev.Operation != tc.operation || rev.Actor.Principal != "admin" || rev.Base != strings.Trim(base, `"`) || rev.Result != strings.Trim(current, `"`) {
			t.Fatalf("%s revision = %+v, want admin %s -> %s", tc.operation, rev, base, current)
		}
		if got := undoIndex(t, s, "c", entries[0].Name); got != before {
			t.Fatalf("%s undo stored %q instead of destination %q", tc.operation, got, before)
		}
		read := versionRequest(t, s, "GET", file, "", nil, 200)
		if seen[current] || contentETag(t, read) != current || read.Body.String() != tc.want {
			t.Fatalf("%s %s: version %q, read %q at %q, want %q under a fresh version", tc.method, tc.path, current, read.Body.String(), contentETag(t, read), tc.want)
		}
		seen[current] = true
	}
	// A successful same-owner overwrite may not silently end collaboration.
	versionRequest(t, s, "PUT", file, "", []byte("late"), 428)
	if got := contentETag(t, versionRequest(t, s, "GET", "/api/canvases/src/files", "", nil, 200)); got != source {
		t.Fatal("copy changed the source version")
	}
}

func TestCanvasVersionConcurrentEditors(t *testing.T) {
	const file = "/api/canvases/c/files/index.html"
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "owner@example.com")
	tag := contentETag(t, versionRequest(t, s, "GET", file, "", nil, 200))
	h := s.routes()
	type result struct {
		writer string
		rec    *httptest.ResponseRecorder
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, name := range []string{"alice", "bob"} {
		email := name + "@example.com"
		if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: canvas.GrantUser, Target: email, Role: canvas.RoleEditor}); err != nil {
			t.Fatal(err)
		}
		r := bearerReq("PUT", file, mintDevice(t, s, name, email), []byte(name))
		r.Header.Set("If-Match", tag)
		go func() {
			<-start
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			results <- result{name, rec}
		}()
	}
	close(start)
	winner, loser := <-results, <-results
	if loser.rec.Code == 204 {
		winner, loser = loser, winner
	}
	if winner.rec.Code != 204 || loser.rec.Code != 409 {
		t.Fatalf("editors: %d %s and %d %s, want one success and one conflict", winner.rec.Code, winner.rec.Body, loser.rec.Code, loser.rec.Body)
	}
	read := versionRequest(t, s, "GET", file, "", nil, 200)
	current := contentETag(t, read)
	if read.Body.String() != winner.writer || current == tag || contentETag(t, winner.rec) != current || contentETag(t, loser.rec) != current {
		t.Fatal("the winner's bytes, success ETag, conflict ETag and read ETag disagree")
	}
	entries := revisionHistory(t, s, storageCaller{bearer: hubToken}, "c")
	if len(entries) != 1 || entries[0].Revision == nil {
		t.Fatalf("expected only the winning write in history: %+v", entries)
	}
	rev := entries[0].Revision
	if rev.Actor.Author != winner.writer+"@example.com" || rev.Base != strings.Trim(tag, `"`) || rev.Result != strings.Trim(current, `"`) {
		t.Fatalf("history does not describe the winning write: %+v", rev)
	}
}

func TestCanvasVersionRechecksAfterUpload(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	tag := contentETag(t, versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, 200))
	var winner string
	s.hubCfg.beforeWriteLock = func([]string) {
		s.hubCfg.beforeWriteLock = nil
		winner = contentETag(t, versionRequest(t, s, "PUT", "/api/canvases/c/files/index.html", tag, []byte("winner"), 204))
	}
	rec := versionRequest(t, s, "POST", "/api/push/c", tag, buildTar(t, []tarEntry{regFile("index.html", "late")}), 409)
	if contentETag(t, rec) != winner || readIndex(t, s, "c") != "winner" {
		t.Fatal("a staged push ignored a concurrent write")
	}
}

func TestCanvasVersionReadRechecksGrant(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	cookie := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	ownedCanvas(t, s, "c", "alice@example.com")
	for _, path := range []string{"files", "files/index.html", "snapshots"} {
		if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
			t.Fatal(err)
		}
		// The gate sees the grant; it is revoked while the read waits.
		s.hubCfg.beforeWriteLock = func([]string) {
			s.hubCfg.beforeWriteLock = nil
			if _, err := canvas.RemoveGrant(s.metaDir, "c", func(canvas.Grant) bool { return true }); err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequest("GET", "/api/canvases/c/"+path, nil)
		r.AddCookie(cookie)
		rec := do(t, s, r)
		if s.hubCfg.beforeWriteLock != nil || rec.Code != 404 || rec.Header().Get("ETag") != "" {
			t.Fatalf("%s after revocation: %d %s, want a private 404", path, rec.Code, rec.Body)
		}
	}
}

func TestCanvasVersionFailedWritesKeepValidator(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	const path = "/api/canvases/c/files/index.html"
	tag := contentETag(t, versionRequest(t, s, "GET", path, "", nil, 200))
	versionRequest(t, s, "PATCH", path, tag, []byte(`{"old_string":"absent","new_string":"x"}`), 409)
	versionRequest(t, s, "POST", "/api/canvases/c/snapshots/20200101-000000.000000000-nope/revert", tag, nil, 404)
	read := versionRequest(t, s, "GET", path, "", nil, 200)
	if contentETag(t, read) != tag || read.Body.String() != aliceIndex {
		t.Fatal("a failed write changed the content or invalidated the previous version")
	}
}

func TestEditorPushPreservesImplicitAdmin(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "")
	const email = "bob@example.com"
	if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: canvas.GrantUser, Target: email, Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	archive := buildTar(t, []tarEntry{regFile("index.html", "new")})
	req := bearerReq("POST", "/api/push/c", mintDevice(t, s, "bob", email), archive)
	req.Header.Set("If-Match", contentETag(t, versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, 200)))
	rec := do(t, s, req)
	owner, _, err := canvas.LoadOwnerGrants(s.metaDir, "c")
	if rec.Code != 200 || err != nil || ownerOrAdmin(owner).Address != "admin" {
		t.Fatalf("editor push = %d %s, owner = %+v, err = %v", rec.Code, rec.Body, owner, err)
	}
}
