package server

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

// metaState is one state a canvas's metadata record can be in, for the tests
// of the owner reads behind the gate (#216).
type metaState struct {
	name string
	set  func(t *testing.T, s *Server, id string)
	// denied reports that the record cannot be read, so nobody but the bare
	// admin token may be answered from it. A canvas with NO record is not one
	// of these: it is legitimately the admin's.
	denied bool
}

var metaStates = []metaState{
	{name: "no record", set: func(t *testing.T, s *Server, id string) { removeMeta(t, s, id) }},
	{name: "corrupt record", denied: true, set: func(t *testing.T, s *Server, id string) { corruptMeta(t, s, id) }},
	{name: "null record", denied: true, set: func(t *testing.T, s *Server, id string) {
		// Valid JSON, but not a record: scrim never writes it.
		if err := os.WriteFile(filepath.Join(s.metaDir, id+".json"), []byte("null"), 0o644); err != nil {
			t.Fatal(err)
		}
	}},
	{name: "wrong-shape record", denied: true, set: func(t *testing.T, s *Server, id string) {
		// Valid JSON whose fields have the wrong type: a parse error that is
		// not a syntax error.
		if err := os.WriteFile(filepath.Join(s.metaDir, id+".json"), []byte(`{"owner":{"email":"alice@example.com"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}},
	{name: "unreadable record", denied: true, set: func(t *testing.T, s *Server, id string) {
		// A directory in the file's place fails the read whoever runs the test.
		removeMeta(t, s, id)
		if err := os.Mkdir(filepath.Join(s.metaDir, id+".json"), 0o755); err != nil {
			t.Fatal(err)
		}
	}},
}

func removeMeta(t *testing.T, s *Server, id string) {
	t.Helper()
	if err := os.Remove(filepath.Join(s.metaDir, id+".json")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// actsAsAdmin is a credential that is not the bare admin token but matches the
// admin's canvases by address. The gate on an Accounts hub never produces it
// (TestAdminEmailIsNoOwner), which is why these tests hand it to the handlers
// directly: it is whom an "unreadable means the admin's" read would let in,
// and it proves each read denies by itself, without leaning on the gate.
var actsAsAdmin = identity.Claims{Email: adminLabel, EmailMatch: true}

var bareAdmin = identity.Claims{Admin: true}

// callAs runs h, past the gate, as a request with claims c.
func callAs(h http.HandlerFunc, method, target, id string, c identity.Claims) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	h(rec, req.WithContext(withClaims(req.Context(), c)))
	return rec
}

// TestFrameRecheckReadsOwnerStrictly: a frame token outlives the shell request
// that minted it, so its view re-check must not take unreadable metadata for
// an admin-owned canvas. Only the bare admin token's frame survives.
func TestFrameRecheckReadsOwnerStrictly(t *testing.T) {
	for _, st := range metaStates {
		t.Run(st.name, func(t *testing.T) {
			s, _, _ := newOIDCHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			for _, tc := range []struct {
				name   string
				claims identity.Claims
				want   bool
			}{
				{"bare admin token", bareAdmin, true},
				{"a credential acting as admin", actsAsAdmin, !st.denied},
				{"the recorded owner", accountClaims("sub-alice", "alice@example.com"), false},
				{"anonymous", identity.Claims{}, false},
			} {
				tok, err := s.mintFrameToken("c", canvas.Ref{}, tc.claims, "", "", "", nil, false)
				if err != nil {
					t.Fatal(err)
				}
				st.set(t, s, "c")
				if _, got, _ := s.frameAccess("c", tok); got != tc.want {
					t.Errorf("%s: frameAccess = %v, want %v", tc.name, got, tc.want)
				}
			}
		})
	}
}

// TestFrameDiesWithItsMetadata is the same re-check end to end: every
// credential's live frame stops loading once the canvas's metadata is corrupt,
// except the bare admin token's.
func TestFrameDiesWithItsMetadata(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	alice := hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	bob := hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
	ownedCanvas(t, s, "c", "alice@example.com")
	linkID, secret, err := canvas.NewLink()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []canvas.Grant{
		{Kind: canvas.GrantUser, Target: "bob@example.com"},
		{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)},
	} {
		if err := canvas.AddGrant(s.metaDir, "c", g); err != nil {
			t.Fatal(err)
		}
	}
	frames := map[string]string{}
	for name, load := range map[string]struct {
		creds apiCreds
		path  string
	}{
		"owner":       {apiCreds{cookie: alice}, "/c/c/"},
		"grantee":     {apiCreds{cookie: bob}, "/c/c/"},
		"share link":  {apiCreds{}, "/c/c/?k=" + secret},
		"admin token": {adminCreds, "/c/c/"},
	} {
		shell := apiRequest(t, s, http.MethodGet, load.path, load.creds, "")
		if shell.Code != http.StatusOK {
			t.Fatalf("%s: shell = %d, want 200", name, shell.Code)
		}
		frames[name] = iframeSrc(t, shell.Body.String())
		if rec := apiRequest(t, s, http.MethodGet, frames[name], apiCreds{}, ""); rec.Code != http.StatusOK {
			t.Fatalf("%s: frame = %d before the metadata broke, want 200", name, rec.Code)
		}
	}
	corruptMeta(t, s, "c")
	for name, src := range frames {
		want := http.StatusNotFound
		if name == "admin token" {
			want = http.StatusOK
		}
		if rec := apiRequest(t, s, http.MethodGet, src, apiCreds{}, ""); rec.Code != want {
			t.Errorf("%s: frame over corrupt metadata = %d, want %d", name, rec.Code, want)
		}
	}
}

// TestListGrantsReadsOwnerStrictly: a sharing list that cannot be read is a
// 500 for everyone, the bare admin token included -- never "the admin's, shared
// with nobody", which is what a canvas with no record truthfully answers.
func TestListGrantsReadsOwnerStrictly(t *testing.T) {
	for _, st := range metaStates {
		t.Run(st.name, func(t *testing.T) {
			s, _, _ := newOIDCHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			st.set(t, s, "c")
			for name, c := range map[string]identity.Claims{"bare admin token": bareAdmin, "a credential acting as admin": actsAsAdmin} {
				rec := callAs(s.handleListGrants, http.MethodGet, "/api/canvases/c/grants", "c", c)
				want := http.StatusOK
				if st.denied {
					want = http.StatusInternalServerError
				}
				if rec.Code != want {
					t.Errorf("%s: status = %d (%s), want %d", name, rec.Code, rec.Body, want)
				}
				if got := strings.Contains(rec.Body.String(), `"owner"`); got == st.denied {
					t.Errorf("%s: body %s names an owner = %v, want %v", name, rec.Body, got, !st.denied)
				}
			}
		})
	}
}

// TestCreateGrantDedupReadsStrictly: the de-duplication read refuses metadata
// it cannot read itself, rather than seeing no grants and relying on the write
// after it to fail.
func TestCreateGrantDedupReadsStrictly(t *testing.T) {
	for _, st := range metaStates {
		t.Run(st.name, func(t *testing.T) {
			s, _, _ := newOIDCHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			st.set(t, s, "c")
			rec := apiRequest(t, s, http.MethodPost, "/api/canvases/c/grants", adminCreds, `{"kind":"everyone"}`)
			if !st.denied {
				if rec.Code != http.StatusCreated {
					t.Errorf("status = %d (%s), want 201", rec.Code, rec.Body)
				}
				return
			}
			if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "failed to read canvas grants") {
				t.Errorf("status = %d (%s), want a 500 from the read", rec.Code, rec.Body)
			}
		})
	}
}

// TestUnreadableMetadataLogNamesNoCanvas: the line a failed owner read logs
// gives the cause and neither the canvas id nor its path, which the canvas
// package's errors carry.
func TestUnreadableMetadataLogNamesNoCanvas(t *testing.T) {
	const id = "quarterly-plan"
	for _, st := range metaStates {
		if !st.denied {
			continue
		}
		t.Run(st.name, func(t *testing.T) {
			s, _, _ := newOIDCHub(t)
			ownedCanvas(t, s, id, "alice@example.com")
			st.set(t, s, id)
			var out bytes.Buffer
			logging.SetOutput(&out)
			t.Cleanup(func() { logging.SetOutput(nil) })
			apiRequest(t, s, http.MethodGet, "/api/canvases/"+id+"/grants", adminCreds, "")
			apiRequest(t, s, http.MethodPost, "/api/canvases/"+id+"/grants", adminCreds, `{"kind":"everyone"}`)
			got := out.String()
			for _, want := range []string{"list grants: ", "create grant: "} {
				if !strings.Contains(got, want) {
					t.Errorf("log %q has no %q line", got, want)
				}
			}
			if strings.Contains(got, id) || strings.Contains(got, s.metaDir) {
				t.Errorf("log names the canvas: %q", got)
			}
			if strings.Contains(got, "invalid character") {
				t.Errorf("log quotes the file's contents: %q", got)
			}
		})
	}
}

// TestOwnershipOfReadsOwnerStrictly: a push or copy reports an owner only when
// it can read one.
func TestOwnershipOfReadsOwnerStrictly(t *testing.T) {
	for _, st := range metaStates {
		t.Run(st.name, func(t *testing.T) {
			s, _, _ := newOIDCHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			st.set(t, s, "c")
			for name, c := range map[string]identity.Claims{"bare admin token": bareAdmin, "a credential acting as admin": actsAsAdmin} {
				o, ok := s.ownershipOf("c", c)
				if ok == st.denied {
					t.Errorf("%s: ownershipOf ok = %v, want %v", name, ok, !st.denied)
				}
				if st.denied && (o.Owner != "" || o.Visibility.Summary != "") {
					t.Errorf("%s: withheld result still carries data: %+v", name, o)
				}
			}
		})
	}
}

// TestListingsReadOwnerStrictly covers the three routes that filter
// canvas.List by visibility -- the API list, the status count and the gallery.
// Unreadable metadata hides a canvas from everyone but the bare admin token,
// which still sees it (that is how the operator finds it) with no owner or
// visibility claimed for it.
func TestListingsReadOwnerStrictly(t *testing.T) {
	for _, st := range metaStates {
		t.Run(st.name, func(t *testing.T) {
			s, _, _ := newOIDCHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			st.set(t, s, "c")
			for _, tc := range []struct {
				name   string
				claims identity.Claims
				want   bool
			}{
				{"bare admin token", bareAdmin, true},
				{"a credential acting as admin", actsAsAdmin, !st.denied},
				{"the recorded owner", accountClaims("sub-alice", "alice@example.com"), false},
			} {
				wantCount := 0
				if tc.want {
					wantCount = 1
				}
				var list []apiclient.CanvasResponse
				rec := callAs(s.handleListCanvases, http.MethodGet, "/api/canvases", "", tc.claims)
				if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
					t.Fatal(err)
				}
				if len(list) != wantCount {
					t.Errorf("%s: list holds %d canvases, want %d", tc.name, len(list), wantCount)
				}
				for _, c := range list {
					if (c.Visibility == nil) != st.denied {
						t.Errorf("%s: visibility = %+v, want omitted = %v", tc.name, c.Visibility, st.denied)
					}
				}
				var status apiclient.StatusResponse
				rec = callAs(s.handleAPIStatus, http.MethodGet, "/api/status", "", tc.claims)
				if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
					t.Fatal(err)
				}
				if status.CanvasCount != wantCount {
					t.Errorf("%s: canvas_count = %d, want %d", tc.name, status.CanvasCount, wantCount)
				}
				page := callAs(s.handleIndex, http.MethodGet, "/", "", tc.claims).Body.String()
				if got := strings.Contains(page, `href="/c/c/"`); got != tc.want {
					t.Errorf("%s: gallery shows the canvas = %v, want %v", tc.name, got, tc.want)
				}
				if tc.claims.Admin {
					checkOwnerLabel(t, "gallery", page, `title="owner">`, st.denied)
				}
			}
		})
	}
}

// checkOwnerLabel fails t unless page labels the canvas's owner, after prefix,
// as unknown when its metadata cannot be read and as the admin otherwise.
func checkOwnerLabel(t *testing.T, where, page, prefix string, unreadable bool) {
	t.Helper()
	want := adminLabel
	if unreadable {
		want = unknownOwnerLabel
	}
	if !strings.Contains(page, prefix+want+"<") {
		t.Errorf("%s does not label the owner %q", where, want)
	}
}

// TestShellReadsOwnerStrictly: the shell decides nothing about access itself,
// but it reads the metadata again after the gate did, mints a frame token on
// it and names the owner. Unreadable by then, it answers what the gate would
// have -- except to the bare admin token, which gets the page with the owner
// unknown and no write controls.
func TestShellReadsOwnerStrictly(t *testing.T) {
	const share = `id="bar-share"`
	for _, st := range metaStates {
		t.Run(st.name, func(t *testing.T) {
			s, _, _ := newOIDCHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			st.set(t, s, "c")

			rec := callAs(s.handleCanvasShell, http.MethodGet, "/c/c/", "c", bareAdmin)
			if rec.Code != http.StatusOK {
				t.Fatalf("bare admin token: shell = %d, want 200", rec.Code)
			}
			checkOwnerLabel(t, "shell", rec.Body.String(), "Canvas by <bdi>", st.denied)
			if got := strings.Contains(rec.Body.String(), share); got == st.denied {
				t.Errorf("bare admin token: Share offered = %v, want %v", got, !st.denied)
			}

			want := http.StatusOK
			if st.denied {
				want = http.StatusNotFound
			}
			if rec := callAs(s.handleCanvasShell, http.MethodGet, "/c/c/", "c", actsAsAdmin); rec.Code != want {
				t.Errorf("a credential acting as admin: shell = %d, want %d", rec.Code, want)
			}
		})
	}
}

// TestAdminTokenReachesCorruptCanvas: the bare admin token still lists, opens,
// snapshots and rewrites the files of a canvas whose metadata cannot be read,
// on both hub modes; the metadata itself is only ever repaired by hand. An Open hub enforces no per-canvas visibility, so there the canvas
// also stays readable to whoever passes the network gate.
func TestAdminTokenReachesCorruptCanvas(t *testing.T) {
	for name, newHub := range map[string]func(t *testing.T) *Server{
		"open hub": func(t *testing.T) *Server {
			s, _ := newHubTestServer(t, []string{"127.0.0.0/8", "192.0.2.0/24"}, "")
			return s
		},
		"accounts hub": func(t *testing.T) *Server {
			s, _, _ := newOIDCHub(t)
			return s
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			corrupt := corruptMeta(t, s, "c")
			for _, c := range []struct {
				method, path, body string
				want               int
			}{
				{http.MethodGet, "/", "", http.StatusOK},
				{http.MethodGet, "/api/canvases", "", http.StatusOK},
				{http.MethodGet, "/api/canvases/c/files", "", http.StatusOK},
				{http.MethodGet, "/c/c/", "", http.StatusOK},
				{http.MethodGet, "/c/c/favicon.ico", "", http.StatusOK},
			} {
				rec := apiRequest(t, s, c.method, c.path, adminCreds, c.body)
				if rec.Code != c.want {
					t.Errorf("%s %s = %d (%s), want %d", c.method, c.path, rec.Code, rec.Body, c.want)
				}
				if c.path == "/api/canvases" && !strings.Contains(rec.Body.String(), `"id":"c"`) {
					t.Errorf("the admin's list hides the canvas: %s", rec.Body)
				}
			}
			// Corrupt grants might hide an Editor. Recovery must still work,
			// but only against the files the administrator actually reviewed.
			const file = "/api/canvases/c/files/index.html"
			const snaps = "/api/canvases/c/snapshots"
			read := versionRequest(t, s, http.MethodGet, file, "", nil, http.StatusOK)
			tag := contentETag(t, read)
			versionRequest(t, s, http.MethodPost, snaps, "", nil, http.StatusInternalServerError)
			versionRequest(t, s, http.MethodPut, file, "", []byte("unreviewed"), http.StatusInternalServerError)
			if readIndex(t, s, "c") != read.Body.String() || len(snapshotsOf(t, s.cfg.VersionsDir(), "c")) != 0 {
				t.Fatal("unversioned recovery changed content or history")
			}
			versionRequest(t, s, http.MethodPost, snaps, tag, nil, http.StatusCreated)
			versionRequest(t, s, http.MethodPut, file, tag, []byte("repaired"), http.StatusNoContent)
			if readIndex(t, s, "c") != "repaired" {
				t.Fatal("guarded admin repair did not land")
			}
			metaUntouched(t, s, "c", corrupt, "the admin's requests")
			if s.HubMode() == HubModeOpen {
				if rec := apiRequest(t, s, http.MethodGet, "/c/c/", apiCreds{}, ""); rec.Code != http.StatusOK {
					t.Errorf("anonymous shell on an Open hub = %d, want 200", rec.Code)
				}
			}
			// Restoring the record by hand brings the canvas back as it was.
			if err := canvas.SetOwner(s.metaDir, "c", canvas.Ref{Address: "alice@example.com"}); err == nil {
				t.Fatal("SetOwner wrote over a corrupt record")
			}
			removeMeta(t, s, "c")
			if err := canvas.SetOwner(s.metaDir, "c", canvas.Ref{Address: "alice@example.com"}); err != nil {
				t.Fatal(err)
			}
			if got := ownerOf(t, s, "c"); got != "alice@example.com" {
				t.Errorf("owner after the repair = %q, want alice@example.com", got)
			}
		})
	}
}

// TestTransferReadsOwnerStrictly: a transfer decides on the owner it reads, so
// metadata it cannot read is a 500 that changes nothing -- also when the
// request names the owner it expects, which must not be compared with a made-up
// "admin". Every other credential is refused before the read.
func TestTransferReadsOwnerStrictly(t *testing.T) {
	for _, st := range metaStates {
		for _, tc := range []struct {
			name, body string
			readable   int // the answer when the canvas is the admin's
		}{
			{"no expected owner", `{"to":"bob@example.com"}`, http.StatusOK},
			{"another expected owner", `{"to":"bob@example.com","from":"carol@example.com"}`, http.StatusConflict},
		} {
			t.Run(st.name+"/"+tc.name, func(t *testing.T) {
				s, _, _ := newOIDCHub(t)
				bindAccount(t, s, "sub-alice", "alice@example.com", true)
				bindAccount(t, s, "sub-bob", "bob@example.com", true)
				alice, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
				if err != nil {
					t.Fatal(err)
				}
				ownedCanvas(t, s, "c", "alice@example.com")
				st.set(t, s, "c")
				record := filepath.Join(s.metaDir, "c.json")
				before, beforeErr := os.ReadFile(record)

				if rec := transferReq(t, s, "c", apiCreds{bearer: alice}, tc.body); rec.Code != http.StatusForbidden {
					t.Errorf("a device: transfer = %d (%s), want 403", rec.Code, rec.Body)
				}
				want := tc.readable
				if st.denied {
					want = http.StatusInternalServerError
				}
				if rec := transferReq(t, s, "c", adminCreds, tc.body); rec.Code != want {
					t.Errorf("bare admin token: transfer = %d (%s), want %d", rec.Code, rec.Body, want)
				}
				if !st.denied {
					return
				}
				after, afterErr := os.ReadFile(record)
				if !bytes.Equal(before, after) || (beforeErr == nil) != (afterErr == nil) {
					t.Errorf("record = %q (err %v), want it untouched: %q (err %v)", after, afterErr, before, beforeErr)
				}
			})
		}
	}
}

// TestLegacyOwnerSweepSkipsUnreadable: the startup sweep stamps a canvas with
// no owner recorded as the admin's, and leaves one whose record cannot be read
// alone, saying so.
func TestLegacyOwnerSweepSkipsUnreadable(t *testing.T) {
	for _, st := range metaStates {
		t.Run(st.name, func(t *testing.T) {
			s, _, _ := newOIDCHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			st.set(t, s, "c")
			var out bytes.Buffer
			logging.SetOutput(&out)
			t.Cleanup(func() { logging.SetOutput(nil) })
			s.migrateLegacyOwners()
			owner, _, err := canvas.LoadOwnerGrants(s.metaDir, "c")
			if st.denied {
				if err == nil {
					t.Errorf("the sweep rewrote an unreadable record: owner %+v", owner)
				}
				if !strings.Contains(out.String(), "metadata cannot be read") {
					t.Errorf("the sweep's log does not name the cause: %q", out.String())
				}
				return
			}
			if err != nil || owner.Address != adminLabel || out.Len() != 0 {
				t.Errorf("owner = %+v (err %v), log %q; want admin and no log", owner, err, out.String())
			}
		})
	}
}

// TestLocalDaemonKeepsLenientMetadata: the local daemon has one user and no
// owners, so a corrupt metadata file only costs a canvas its title and icon
// there, and re-creating the canvas replaces it.
func TestLocalDaemonKeepsLenientMetadata(t *testing.T) {
	s := New(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true, AllowHost: "example.com"})
	ownedCanvas(t, s, "c", "someone") // any record, so there is one to corrupt
	corruptMeta(t, s, "c")
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/", "", http.StatusOK},
		{http.MethodGet, "/api/canvases", "", http.StatusOK},
		{http.MethodGet, "/c/c/", "", http.StatusOK},
		{http.MethodPost, "/api/canvases", `{"id":"c","title":"Fixed"}`, http.StatusCreated},
	} {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s = %d (%s), want %d", c.method, c.path, rec.Code, rec.Body, c.want)
		}
	}
	if info, err := canvas.GetStrict(s.canvasesDir, s.metaDir, "c"); err != nil || info.Title != "Fixed" {
		t.Errorf("re-created canvas = %+v, %v; want the new title", info, err)
	}
}

// lenientMetaReads are the canvas functions that read unreadable metadata as
// defaults ("" owner, no grants), and the functions of this package that may
// use each. Everything else must use the strict one (LoadOwnerGrants,
// GetStrict, CreateStrict): on a hub an empty owner means the admin's. Get and
// List report what they could not read in Info.MetaErr, so each of their users
// here either checks it, passes the Info to something that does (visibleTo,
// canvasResponse, decorateCanvasIdentity), or takes nothing from the metadata
// but a title or icon.
var lenientMetaReads = map[string]map[string]bool{
	"GetOwnerGrants": {},
	"Create":         {"handleCreateCanvas": true}, // the local daemon's branch
	"Get": {
		"handleCanvasShell":   true, // checks MetaErr
		"handleCanvasFavicon": true, // icon and color only
		"handleCreateCanvas":  true, // answers through canvasResponse
	},
	"List": {
		"handleIndex":             true, // visibleTo, decorateCanvasIdentity
		"handleAPIStatus":         true, // visibleTo
		"handleListCanvases":      true, // visibleTo, canvasResponse
		"migrateLegacyOwners":     true, // checks MetaErr
		"handleOperatorMigration": true, // ids only; reads each strictly
		"handleIdentityMigration": true, // ids only; reads each strictly
	},
}

// TestLenientMetadataReadsAreListed is the lint-style guard on the owner reads
// (#216), in the style of TestPushLocksOnlyThroughLockForWrite: a new use of a
// lenient metadata read in this package fails until it is listed, with its
// reason, in lenientMetaReads.
func TestLenientMetadataReadsAreListed(t *testing.T) {
	const canvasPkg = "github.com/jedwards1230/scrim/internal/canvas"
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		pkg := "" // the name this file imports the canvas package under
		for _, imp := range file.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == canvasPkg {
				pkg = "canvas"
				if imp.Name != nil {
					pkg = imp.Name.Name
				}
			}
		}
		if pkg == "" {
			continue
		}
		if pkg == "." {
			t.Errorf("%s: dot-imports the canvas package, which hides its lenient reads from this test", f)
		}
		for _, decl := range file.Decls {
			where := "a package-level declaration"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				where = fn.Name.Name
			}
			// Any mention counts, not only a call: a function value is a use.
			ast.Inspect(decl, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				x, ok := sel.X.(*ast.Ident)
				if !ok || x.Name != pkg {
					return true
				}
				allowed, lenient := lenientMetaReads[sel.Sel.Name]
				if !lenient {
					return true
				}
				if !allowed[where] {
					t.Errorf("%s: %s uses canvas.%s, which reads unreadable metadata as the admin's; use the strict read, or list it in lenientMetaReads with the reason it is safe",
						fset.Position(sel.Pos()), where, sel.Sel.Name)
				}
				used[sel.Sel.Name+" in "+where] = true
				return true
			})
		}
	}
	for name, fns := range lenientMetaReads {
		for fn := range fns {
			if !used[name+" in "+fn] {
				t.Errorf("lenientMetaReads lists canvas.%s in %s, which no longer uses it; remove the entry", name, fn)
			}
		}
	}
}
