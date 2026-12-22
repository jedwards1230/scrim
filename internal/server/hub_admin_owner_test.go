package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// corruptMeta overwrites canvas id's metadata with an unparseable document and
// returns its bytes.
func corruptMeta(t *testing.T, s *Server, id string) []byte {
	t.Helper()
	data := []byte("{corrupt")
	if err := os.WriteFile(filepath.Join(s.metaDir, id+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return data
}

// metaUntouched fails t unless canvas id's metadata is still want, byte for
// byte.
func metaUntouched(t *testing.T, s *Server, id string, want []byte, after string) {
	t.Helper()
	if got, err := os.ReadFile(filepath.Join(s.metaDir, id+".json")); err != nil || string(got) != string(want) {
		t.Errorf("metadata after %s = %q (err %v), want it untouched", after, got, err)
	}
}

// TestCorruptMetaGivesAdminCredentialsNothing: a canvas whose metadata cannot
// be parsed has no owner anyone can act as. Read leniently, it would come back
// ownerless, which reads as admin-owned, so a device owned by "admin" would
// read, rewrite, share and delete it -- and a grant written over the corrupt
// file would erase the owner it records. Every one of those fails instead, on
// both hub modes, and the metadata is left byte for byte as it was.
func TestCorruptMetaGivesAdminCredentialsNothing(t *testing.T) {
	hubs := map[string]func(t *testing.T) *Server{
		"open hub": func(t *testing.T) *Server {
			s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
			return s
		},
		"accounts hub": func(t *testing.T) *Server {
			s, _, _ := newOIDCHub(t)
			return s
		},
	}
	for hubName, newHub := range hubs {
		for _, c := range []struct{ what, method, path, body string }{
			{"read a file", http.MethodGet, "/api/canvases/c/files/index.html", ""},
			{"list files", http.MethodGet, "/api/canvases/c/files", ""},
			{"read the canvas page", http.MethodGet, "/c/c/index.html", ""},
			{"write a file", http.MethodPut, "/api/canvases/c/files/index.html", "rewritten"},
			{"share it", http.MethodPost, "/api/canvases/c/grants", `{"kind":"everyone"}`},
			{"unshare it", http.MethodDelete, "/api/canvases/c/grants/everyone", ""},
			{"delete it", http.MethodDelete, "/api/canvases/c", ""},
		} {
			t.Run(hubName+"/"+c.what, func(t *testing.T) {
				s := newHub(t)
				ownedCanvas(t, s, "c", "alice@example.com")
				corrupt := corruptMeta(t, s, "c")
				dev := mintDevice(t, s, "old-ci", "admin")
				rec := apiRequest(t, s, c.method, c.path, apiCreds{bearer: dev}, c.body)
				if rec.Code < 400 {
					t.Errorf("admin-owned device: %s over corrupt metadata = %d, want refused or 500", c.what, rec.Code)
				}
				metaUntouched(t, s, "c", corrupt, c.what)
				if !canvas.Exists(s.canvasesDir, "c") {
					t.Errorf("%s deleted the canvas", c.what)
				}
				if got, _ := os.ReadFile(filepath.Join(canvas.Dir(s.canvasesDir, "c"), "index.html")); string(got) == "rewritten" {
					t.Errorf("%s rewrote the canvas", c.what)
				}
			})
		}
	}
}

// TestTransferOverCorruptMetadata: a transfer decides on the canvas's current
// owner, so metadata it cannot read fails it (500) and leaves the file as it
// was, rather than reading as ownerless and being overwritten.
func TestTransferOverCorruptMetadata(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	ownedCanvas(t, s, "c", "alice@example.com")
	corrupt := corruptMeta(t, s, "c")
	if rec := transferReq(t, s, "c", adminCreds, `{"to":"bob@example.com"}`); rec.Code != http.StatusInternalServerError {
		t.Errorf("transfer over corrupt metadata = %d (%q), want 500", rec.Code, rec.Body.String())
	}
	metaUntouched(t, s, "c", corrupt, "a refused transfer")
}

// TestAdminEmailIsNoOwner: "admin" is the owner label recorded for what the
// admin token made. On an Accounts hub only the bare admin token matches it
// (#208): an IdP account whose email claim is literally "admin", and a device
// minted from its session, own none of it, as a forwarded actor naming
// "admin" is refused. It is still signed in, as nobody who owns anything. A
// device the admin token minted for "admin" acts as no person, so it is
// refused with the `scrim login` hint.
func TestAdminEmailIsNoOwner(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	ownedCanvas(t, s, "legacy", "admin")
	// Unverified: account.Upsert would refuse to bind "admin" anyway.
	session := hubLogin(t, s, idp, "sub-x", "admin", false, nil)
	pinned, _, err := s.devices.Mint("laptop", "admin", "sub-x")
	if err != nil {
		t.Fatal(err)
	}
	via := map[string]apiCreds{
		"session with email admin":       {cookie: session},
		"device pinned to such an email": {bearer: pinned},
	}
	for name, creds := range via {
		if rec := apiRequest(t, s, http.MethodGet, "/api/canvases/legacy/files/index.html", creds, ""); rec.Code == http.StatusOK {
			t.Errorf("%s reading an admin-owned canvas = 200, want refused", name)
		}
		if rec := apiRequest(t, s, http.MethodDelete, "/api/canvases/legacy", creds, ""); rec.Code < 400 {
			t.Errorf("%s deleting an admin-owned canvas = %d, want refused", name, rec.Code)
		}
		// Still signed in: its own session-plane or bearer-plane read works.
		path := "/api/sessions"
		if creds.bearer != "" {
			path = whoamiPath
		}
		if rec := apiRequest(t, s, http.MethodGet, path, creds, ""); rec.Code != http.StatusOK {
			t.Errorf("%s GET %s = %d, want 200 (still signed in)", name, path, rec.Code)
		}
	}
	if !canvas.Exists(s.canvasesDir, "legacy") {
		t.Fatal("an admin-email credential deleted the admin-owned canvas")
	}
	adminDevice := mintDevice(t, s, "old-ci", "admin")
	rec := apiRequest(t, s, http.MethodGet, "/api/canvases/legacy/files/index.html", apiCreds{bearer: adminDevice}, "")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), adminDeviceRefusal) || !strings.Contains(rec.Body.String(), "scrim login") {
		t.Errorf("admin-minted admin device reading an admin-owned canvas = %d (%q), want 403 %q with the login hint", rec.Code, rec.Body.String(), adminDeviceRefusal)
	}
}

// TestMintOwnerEmailIsTrimmed: the admin token's mint (an Open hub's) trims
// owner_email, refuses one that is blank rather than letting it become the
// admin, and records any spelling of "admin" as "admin" itself.
func TestMintOwnerEmailIsTrimmed(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	for _, c := range []struct {
		body      string
		wantCode  int
		wantOwner string
	}{
		{`{"name":"a"}`, http.StatusCreated, "admin"},
		{`{"name":"b","owner_email":"  "}`, http.StatusBadRequest, ""},
		{`{"name":"c","owner_email":""}`, http.StatusBadRequest, ""},
		{`{"name":"d","owner_email":" bob@example.com "}`, http.StatusCreated, "bob@example.com"},
		{`{"name":"e","owner_email":" ADMIN"}`, http.StatusCreated, "admin"},
	} {
		rec := apiRequest(t, s, http.MethodPost, "/api/tokens", adminCreds, c.body)
		if rec.Code != c.wantCode {
			t.Errorf("mint %s = %d (%q), want %d", c.body, rec.Code, rec.Body.String(), c.wantCode)
			continue
		}
		if c.wantCode != http.StatusCreated {
			continue
		}
		var resp mintResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		d, ok, err := s.devices.Get(resp.Meta.ID)
		if err != nil || !ok || d.OwnerEmail != c.wantOwner {
			t.Errorf("mint %s recorded owner %q (ok %v, err %v), want %q", c.body, d.OwnerEmail, ok, err, c.wantOwner)
		}
	}
}

// TestOverwriteCopyAcrossOwnersKeepsTargetGrants: an admin copying one
// person's canvas over another's replaces the content, never the target's
// sharing. The source owner's share links and grants are theirs to give for
// their canvas; none of them start reading someone else's, and the target
// keeps the grants its owner made. A copy between two canvases of the same
// owner carries the source's grants as before.
func TestOverwriteCopyAcrossOwnersKeepsTargetGrants(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	ownedCanvas(t, s, "alices-2", "alice@example.com")
	ownedCanvas(t, s, "bobs", "bob@example.com")
	for _, g := range []canvas.Grant{
		{Kind: canvas.GrantLink, LinkID: "alice-link", LinkSecretHash: canvas.HashLinkSecret("s")},
		{Kind: canvas.GrantUser, Target: "carol@example.com"},
	} {
		if err := canvas.AddGrant(s.metaDir, "alices", g); err != nil {
			t.Fatal(err)
		}
	}
	if err := canvas.AddGrant(s.metaDir, "bobs", canvas.Grant{Kind: canvas.GrantUser, Target: "dan@example.com"}); err != nil {
		t.Fatal(err)
	}

	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases/alices/copy", adminCreds, `{"to":"bobs","overwrite":true}`); rec.Code != http.StatusOK {
		t.Fatalf("admin overwrite copy across owners = %d (%q), want 200", rec.Code, rec.Body.String())
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, "bobs")
	if err != nil || owner.Address != "bob@example.com" || len(grants) != 1 || grants[0].Target != "dan@example.com" {
		t.Errorf("target after a copy across owners = %q %+v (err %v), want bob's with only bob's dan grant", owner, grants, err)
	}

	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases/alices/copy", adminCreds, `{"to":"alices-2","overwrite":true}`); rec.Code != http.StatusOK {
		t.Fatalf("admin overwrite copy within one owner = %d (%q), want 200", rec.Code, rec.Body.String())
	}
	if _, grants, err := canvas.LoadOwnerGrants(s.metaDir, "alices-2"); err != nil || len(grants) != 2 {
		t.Errorf("target after a same-owner copy has grants %+v (err %v), want the source's two", grants, err)
	}
}

// TestForwardedActorIDIsTrimmed: the forwarded actor's id is taken for an
// account as the gate resolved it, trimmed. A padded id names the same
// account: " sub-mallory " is mallory, who owns nothing of alice's whatever
// address she asserts, and " sub-alice " is alice. The admin-bearer plane is
// refused on an Accounts hub (#208).
func TestForwardedActorIDIsTrimmed(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	bindAccount(t, s, "sub-mallory", "mallory@example.com", true)
	ownedCanvas(t, s, "alices", "alice@example.com")
	rec := attestorRequest(t, s, http.MethodGet, "/api/canvases/alices/files/index.html", attestedActor(s, " sub-mallory ", "alice@example.com"), "")
	if rec.Code == http.StatusOK {
		t.Errorf("attestor: an actor whose padded id is another account, asserting alice's address, read her canvas (200); want refused")
	}
	legacy := apiCreds{bearer: "test-push-token", actorSub: " sub-mallory ", actorEmail: "alice@example.com"}
	if rec := apiRequest(t, s, http.MethodGet, "/api/canvases/alices/files/index.html", legacy, ""); rec.Code == http.StatusOK {
		t.Errorf("admin bearer: an actor whose padded id is another account, asserting alice's address, read her canvas (200); want refused")
	}
	if rec := attestorRequest(t, s, http.MethodGet, "/api/canvases/alices/files/index.html", attestedActor(s, " sub-alice ", "alice@example.com"), ""); rec.Code != http.StatusOK {
		t.Errorf("alice's own padded actor id reading her canvas = %d, want 200", rec.Code)
	}
}
