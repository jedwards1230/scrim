package server

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/session"
)

// The access matrix (#79): every kind of caller against the real route of
// every canvas permission, with each expected status written out. The
// decision itself is tested in internal/identity; this proves each route asks
// for the right one.
//
// Each row of a table is one caller: a person and the plane they arrive on.
//
//   - session: their browser. Saving a markdown file and restoring a saved
//     version are all it may do to the files, so the other cells are 401.
//   - agents: the machine plane, run twice, as their device and as an OAuth
//     agent forwarded by the attestor. Both must answer alike.
//
// TestStorageAuthzMatrix covers the storage scopes and
// TestWritesRecheckAuthorizationUnderLock the second decision each write makes
// under the canvas lock.

// accessOp is one column: a request that needs one permission on canvas doc.
type accessOp struct {
	name   string
	method string
	path   func(h *accessHub, c accessCaller) string
	body   func(t *testing.T, h *accessHub) string
	// guarded ops change doc's files. Doc has Editors, so they must name the
	// version they replace; without it they would stop at 428, not at a role.
	guarded bool
}

const docAPI = "/api/canvases/doc"

func accessOps() []accessOp {
	at := func(p string) func(*accessHub, accessCaller) string {
		return func(*accessHub, accessCaller) string { return p }
	}
	raw := func(b string) func(*testing.T, *accessHub) string {
		return func(*testing.T, *accessHub) string { return b }
	}
	return []accessOp{
		{"page", http.MethodGet, at("/c/doc/"), raw(""), false},
		{"file", http.MethodGet, at(docAPI + "/files/index.html"), raw(""), false},
		{"old", http.MethodGet, func(h *accessHub, _ accessCaller) string {
			return "/c/doc/__history/" + h.snapshot
		}, raw(""), false},
		{"feed", http.MethodGet, at(docAPI + "/comments"), raw(""), false},

		{"post", http.MethodPost, at(docAPI + "/comments"), func(t *testing.T, h *accessHub) string {
			b, err := json.Marshal(commentInput{Body: "hello", Version: h.version})
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}, false},
		// The thread is the owner's, so only a moderator may resolve it.
		{"resolve", http.MethodPost, func(h *accessHub, _ accessCaller) string {
			return docAPI + "/comments/" + h.thread + "/resolve"
		}, raw(""), false},

		{"put", http.MethodPut, at(docAPI + "/files/index.html"), raw("changed"), true},
		{"save", http.MethodPut, at(docAPI + "/files/notes.md"), raw("changed"), true},
		{"patch", http.MethodPatch, at(docAPI + "/files/index.html"), raw(`{"old_string":"hi","new_string":"changed"}`), true},
		{"push", http.MethodPost, at("/api/push/doc"), func(t *testing.T, _ *accessHub) string {
			return string(buildTar(t, []tarEntry{regFile("index.html", "pushed")}))
		}, true},
		{"snap", http.MethodPost, at(docAPI + "/snapshots"), raw("{}"), true},
		{"revert", http.MethodPost, func(h *accessHub, _ accessCaller) string {
			return docAPI + "/snapshots/" + h.snapshot + "/revert"
		}, raw(""), true},

		{"acl", http.MethodGet, at(docAPI + "/grants"), raw(""), false},
		{"share", http.MethodPost, at(docAPI + "/grants"), raw(`{"kind":"user","target":"new@example.com"}`), false},
		{"unshare", http.MethodDelete, at(docAPI + "/grants/spare"), raw(""), false},

		// Copying FROM doc, then copying the caller's own canvas OVER doc:
		// the second one's target is named only in the body.
		{"copy", http.MethodPost, at(docAPI + "/copy"), raw(`{"to":"doc-copy"}`), false},
		{"over", http.MethodPost, func(_ *accessHub, c accessCaller) string {
			return "/api/canvases/" + c.own + "/copy"
		}, raw(`{"to":"doc","overwrite":true}`), true},
		{"create", http.MethodPost, at("/api/canvases"), raw(`{"id":"doc","title":"retitled"}`), false},
		{"delete", http.MethodDelete, at(docAPI), raw(""), false},

		{"shared", http.MethodPut, at(docAPI + "/data/shared/k"), raw("1"), false},
		{"clear", http.MethodDelete, at(docAPI + "/data/viewers"), raw(""), false},
	}
}

// refusedAtTheGate are the writes the hub gate decides before their handler
// runs. The handler's own check under the lock gives the same status, so only
// whether the lock was reached tells the two apart.
var refusedAtTheGate = []string{"put", "save", "patch", "push", "snap", "revert", "share", "unshare", "copy", "create", "delete"}

// accessCaller is a row's credentials, and a canvas of the caller's own to
// copy from (somebody else's, for a caller who can own none).
type accessCaller struct {
	creds []storageCaller
	own   string
}

type accessHub struct {
	s       *Server
	admin   storageCaller
	owner   storageCaller // the owner's device
	callers map[string]accessCaller
	// reset puts canvas doc in place, owned by alice, with its grants.
	reset func(t *testing.T)

	// Set by restore: what the requests above have to name.
	tag, version, thread, snapshot string
}

// restore rebuilds canvas doc, so that every cell starts from the same state.
func (h *accessHub) restore(t *testing.T) {
	t.Helper()
	for _, id := range []string{"doc", "doc-copy"} {
		if canvas.Exists(h.s.canvasesDir, id) {
			mustStatus(t, "clear "+id, h.admin.do(t, h.s, http.MethodDelete, "/api/canvases/"+id, ""), 204)
		}
	}
	h.reset(t)
	// A grant for the unshare column to remove.
	if err := canvas.AddGrant(h.s.metaDir, "doc", canvas.Grant{Kind: canvas.GrantGroup, Target: "spare"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canvas.Dir(h.s.canvasesDir, "doc"), "notes.md"), []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.tag = contentETag(t, h.admin.do(t, h.s, http.MethodGet, docAPI+"/files", ""))
	h.version = reviewGet[commentPage](t, h.s, h.owner, docAPI+"/comments").Version
	h.thread = startReview(t, h.s, h.owner, docAPI+"/comments", "first")
	guarded := h.admin
	guarded.headers = map[string]string{"If-Match": h.tag}
	rec := guarded.do(t, h.s, http.MethodPost, docAPI+"/snapshots", "{}")
	mustStatus(t, "snapshot", rec, 201)
	var snap struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil || snap.Name == "" {
		t.Fatalf("snapshot name: %v %s", err, rec.Body)
	}
	h.snapshot = snap.Name
}

// check runs a table: a header naming every op in order, then one row per
// caller. A caller or an op the table leaves out fails the test.
func (h *accessHub) check(t *testing.T, table string) {
	t.Helper()
	ops := accessOps()
	lines := strings.Split(strings.TrimSpace(table), "\n")
	var names []string
	for _, op := range ops {
		names = append(names, op.name)
	}
	if header := strings.Fields(lines[0]); !slices.Equal(header[1:], names) {
		t.Fatalf("table columns = %v, want %v", header[1:], names)
	}
	h.restore(t)
	seen := map[string]bool{}
	for _, line := range lines[1:] {
		cells := strings.Fields(line)
		if len(cells) == 0 {
			continue
		}
		row := cells[0]
		caller, ok := h.callers[row]
		if !ok || seen[row] || len(cells) != len(ops)+1 {
			t.Fatalf("bad row %q: unknown, repeated, or not %d cells", row, len(ops))
		}
		seen[row] = true
		for _, cred := range caller.creds {
			t.Run(row+"/"+cred.name, func(t *testing.T) {
				for i, op := range ops {
					want, err := strconv.Atoi(cells[i+1])
					if err != nil {
						t.Fatal(err)
					}
					req := cred
					if op.guarded {
						req.headers = map[string]string{"If-Match": h.tag}
						maps.Copy(req.headers, cred.headers)
					}
					locked := false
					h.s.hubCfg.beforeWriteLock = func([]string) { locked = true }
					rec := req.do(t, h.s, op.method, op.path(h, caller), op.body(t, h))
					h.s.hubCfg.beforeWriteLock = nil
					if rec.Code != want {
						t.Errorf("%s = %d, want %d (%s)", op.name, rec.Code, want, strings.TrimSpace(rec.Body.String()))
					}
					if op.name == "old" { // the machine API reads the same version, under the same rule
						if rec := req.do(t, h.s, http.MethodGet, docAPI+"/snapshots/"+h.snapshot+"/files/index.html", ""); rec.Code != want {
							t.Errorf("old, as a file = %d, want %d (%s)", rec.Code, want, strings.TrimSpace(rec.Body.String()))
						}
					}
					if rec.Code == http.StatusForbidden && locked && slices.Contains(refusedAtTheGate, op.name) {
						t.Errorf("%s was refused only under the lock: the gate let it through", op.name)
					}
					if op.method != http.MethodGet && rec.Code < 300 {
						h.restore(t)
					}
				}
			})
		}
	}
	for row := range h.callers {
		if !seen[row] {
			t.Errorf("caller %q has no row", row)
		}
	}
}

// accessPeople are the signed-in callers of the Accounts tables. sub-<name> is
// the account, <name>@example.com the address, own-<name> a canvas they own.
var accessPeople = []struct{ row, name, group string }{
	{"owner", "alice", ""},
	{"former-owner", "frank", ""},
	{"viewer", "vera", ""},
	{"viewer-group", "victor", "readers"},
	{"commenter", "cora", ""},
	{"commenter-group", "cody", "reviewers"},
	{"editor", "ed", ""},
	{"editor-group", "ellen", "writers"},
	{"stranger", "sam", ""},
}

// namedGrants shares doc by user and by group in every role, and by link. The
// viewer grants record no role, as every grant did before roles existed.
func namedGrants(link canvas.Grant) []canvas.Grant {
	return []canvas.Grant{
		{Kind: canvas.GrantUser, Target: "vera@example.com"},
		{Kind: canvas.GrantGroup, Target: "readers"},
		{Kind: canvas.GrantUser, Target: "cora@example.com", Role: canvas.RoleCommenter},
		{Kind: canvas.GrantGroup, Target: "reviewers", Role: canvas.RoleCommenter},
		{Kind: canvas.GrantUser, Target: "ed@example.com", Role: canvas.RoleEditor},
		{Kind: canvas.GrantGroup, Target: "writers", Role: canvas.RoleEditor},
		// Bound to nobody: pat signed in without a verified address.
		{Kind: canvas.GrantUser, Target: "pat@example.com", Role: canvas.RoleEditor},
		link,
	}
}

// newAccountsAccess is an Accounts hub whose canvas doc frank created and the
// admin transferred to alice, shared by grants.
func newAccountsAccess(t *testing.T, grants func(link canvas.Grant) []canvas.Grant) *accessHub {
	t.Helper()
	s, _, idp := newOIDCHub(t)
	withAttestor(t, s)
	linkID, secret, err := canvas.NewLink()
	if err != nil {
		t.Fatal(err)
	}
	link := canvas.Grant{Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret)}

	h := &accessHub{s: s, admin: storageCaller{name: "token", bearer: "test-push-token"}, callers: map[string]accessCaller{}}
	device := func(email string) storageCaller {
		return storageCaller{name: "device", bearer: mintDevice(t, s, email, email)}
	}
	person := func(name, group string, verified bool) (session, dev, agent storageCaller) {
		sub, email := "sub-"+name, name+"@example.com"
		var groups []string
		headers := attestedActor(s, sub, email)
		if group != "" {
			groups = []string{group}
			headers[actorHeaderGroups] = group
		}
		session = storageCaller{name: "browser", cookie: hubLogin(t, s, idp, sub, email, verified, groups)}
		ownedCanvasRef(t, s, "own-"+name, canvas.Ref{Subject: sub, Address: email})
		return session, device(email), storageCaller{name: "agent", bearer: testAttestorToken, headers: headers}
	}
	for _, p := range accessPeople {
		session, dev, agent := person(p.name, p.group, true)
		h.callers[p.row+"/session"] = accessCaller{[]storageCaller{session}, "own-" + p.name}
		h.callers[p.row+"/agents"] = accessCaller{[]storageCaller{dev, agent}, "own-" + p.name}
		if p.row == "owner" {
			h.owner = dev
		}
		if p.row == "stranger" {
			session.linkKey, dev.linkKey, agent.linkKey = secret, secret, secret
			h.callers["stranger+link/session"] = accessCaller{[]storageCaller{session}, "own-" + p.name}
			h.callers["stranger+link/agents"] = accessCaller{[]storageCaller{dev, agent}, "own-" + p.name}
		}
	}
	session, dev, agent := person("pat", "", false)
	h.callers["unverified/session"] = accessCaller{[]storageCaller{session}, "own-pat"}
	h.callers["unverified/agent"] = accessCaller{[]storageCaller{agent}, "own-pat"}
	h.callers["unbound/device"] = accessCaller{[]storageCaller{dev}, "own-pat"}

	h.callers["anonymous"] = accessCaller{[]storageCaller{{name: "none"}}, "own-sam"}
	h.callers["link"] = accessCaller{[]storageCaller{{name: "right", linkKey: secret}}, "own-sam"}
	h.callers["wrong-link"] = accessCaller{[]storageCaller{{name: "wrong", linkKey: "not-the-secret"}}, "own-sam"}
	h.callers["admin"] = accessCaller{[]storageCaller{h.admin}, "own-sam"}

	h.reset = func(t *testing.T) {
		t.Helper()
		ownedCanvasRef(t, s, "doc", canvas.Ref{Subject: "sub-frank", Address: "frank@example.com"})
		mustStatus(t, "transfer", h.admin.do(t, s, http.MethodPost, docAPI+"/transfer", transferTo("alice@example.com")), 200)
		for _, g := range grants(link) {
			if err := canvas.AddGrant(s.metaDir, "doc", g); err != nil {
				t.Fatal(err)
			}
		}
	}
	return h
}

func TestAccessMatrixAccountsHub(t *testing.T) {
	newAccountsAccess(t, namedGrants).check(t, `
caller                  page file  old feed  post resolve  put save patch push snap revert  acl share unshare  copy over create delete  shared clear
anonymous               401  401  401  401   401  401      401  401 401   401  401  401     401 401   401      401  401  401    401     401    401
wrong-link              401  401  401  401   401  401      401  401 401   401  401  401     401 401   401      401  401  401    401     401    401
link                    200  200  404  403   401  401      401  401 401   401  401  401     403 401   401      401  401  401    401     401    401
stranger/session        404  404  404  404   404  404      401  403 401   401  401  403     404 403   403      403  403  401    403     404    404
stranger/agents         404  404  404  404   404  404      403  403 403   403  403  403     404 403   403      403  403  403    403     403    403
stranger+link/session   200  200  404  404   404  404      401  403 401   401  401  403     403 403   403      403  403  401    403     403    403
stranger+link/agents    200  200  404  404   404  404      403  403 403   403  403  403     403 403   403      403  403  403    403     403    403
former-owner/session    404  404  404  404   404  404      401  403 401   401  401  403     404 403   403      403  403  401    403     404    404
former-owner/agents     404  404  404  404   404  404      403  403 403   403  403  403     404 403   403      403  403  403    403     403    403
unverified/session      404  404  404  404   404  404      401  403 401   401  401  403     404 403   403      403  403  401    403     404    404
unverified/agent        404  404  404  404   404  404      403  403 403   403  403  403     404 403   403      403  403  403    403     403    403
unbound/device          403  403  403  403   403  403      403  403 403   403  403  403     403 403   403      403  403  403    403     403    403
viewer/session          200  200  404  200   403  403      401  403 401   401  401  403     200 403   403      403  403  401    403     403    403
viewer/agents           200  200  404  200   403  403      403  403 403   403  403  403     200 403   403      403  403  403    403     403    403
viewer-group/session    200  200  404  200   403  403      401  403 401   401  401  403     200 403   403      403  403  401    403     403    403
viewer-group/agents     200  200  404  200   403  403      403  403 403   403  403  403     200 403   403      403  403  403    403     403    403
commenter/session       200  200  404  200   201  403      401  403 401   401  401  403     200 403   403      403  403  401    403     403    403
commenter/agents        200  200  404  200   201  403      403  403 403   403  403  403     200 403   403      403  403  403    403     403    403
commenter-group/session 200  200  404  200   201  403      401  403 401   401  401  403     200 403   403      403  403  401    403     403    403
commenter-group/agents  200  200  404  200   201  403      403  403 403   403  403  403     200 403   403      403  403  403    403     403    403
editor/session          200  200  200  200   201  204      401  204 401   401  401  200     200 403   403      403  403  401    403     403    403
editor/agents           200  200  200  200   201  204      204  204 200   200  201  200     200 403   403      403  403  403    403     403    403
editor-group/session    200  200  200  200   201  204      401  204 401   401  401  200     200 403   403      403  403  401    403     403    403
editor-group/agents     200  200  200  200   201  204      204  204 200   200  201  200     200 403   403      403  403  403    403     403    403
owner/session           200  200  200  200   201  204      401  204 401   401  401  200     200 201   204      200  200  401    204     204    204
owner/agents            200  200  200  200   201  204      204  204 200   200  201  200     200 201   204      200  200  201    204     204    403
admin                   200  200  200  200   403  204      204  204 200   200  201  200     200 201   204      403  200  201    204     204    204
`)
}

// TestAccessMatrixEveryone: an everyone grant gives its role to whoever is
// signed in, and to nobody else -- a share link beside it stays view-only --
// and never shows them who else the canvas is shared with.
func TestAccessMatrixEveryone(t *testing.T) {
	for _, tc := range []struct{ role, table string }{
		{canvas.RoleViewer, `
caller                  page file  old feed  post resolve  put save patch push snap revert  acl share unshare  copy over create delete  shared clear
anonymous               401  401  401  401   401  401      401  401 401   401  401  401     401 401   401      401  401  401    401     401    401
link                    200  200  404  403   401  401      401  401 401   401  401  401     403 401   401      401  401  401    401     401    401
stranger/session        200  200  404  200   403  403      401  403 401   401  401  403     403 403   403      403  403  401    403     403    403
stranger/agents         200  200  404  200   403  403      403  403 403   403  403  403     403 403   403      403  403  403    403     403    403
unverified/session      200  200  404  200   403  403      401  403 401   401  401  403     403 403   403      403  403  401    403     403    403
unbound/device          403  403  403  403   403  403      403  403 403   403  403  403     403 403   403      403  403  403    403     403    403
`},
		{canvas.RoleCommenter, `
caller                  page file  old feed  post resolve  put save patch push snap revert  acl share unshare  copy over create delete  shared clear
anonymous               401  401  401  401   401  401      401  401 401   401  401  401     401 401   401      401  401  401    401     401    401
link                    200  200  404  403   401  401      401  401 401   401  401  401     403 401   401      401  401  401    401     401    401
stranger/session        200  200  404  200   201  403      401  403 401   401  401  403     403 403   403      403  403  401    403     403    403
stranger/agents         200  200  404  200   201  403      403  403 403   403  403  403     403 403   403      403  403  403    403     403    403
unverified/session      200  200  404  200   201  403      401  403 401   401  401  403     403 403   403      403  403  401    403     403    403
unbound/device          403  403  403  403   403  403      403  403 403   403  403  403     403 403   403      403  403  403    403     403    403
`},
		{canvas.RoleEditor, `
caller                  page file  old feed  post resolve  put save patch push snap revert  acl share unshare  copy over create delete  shared clear
anonymous               401  401  401  401   401  401      401  401 401   401  401  401     401 401   401      401  401  401    401     401    401
link                    200  200  404  403   401  401      401  401 401   401  401  401     403 401   401      401  401  401    401     401    401
stranger/session        200  200  200  200   201  204      401  204 401   401  401  200     403 403   403      403  403  401    403     403    403
stranger/agents         200  200  200  200   201  204      204  204 200   200  201  200     403 403   403      403  403  403    403     403    403
unverified/session      200  200  200  200   201  204      401  204 401   401  401  200     403 403   403      403  403  401    403     403    403
unbound/device          403  403  403  403   403  403      403  403 403   403  403  403     403 403   403      403  403  403    403     403    403
`},
	} {
		t.Run(tc.role, func(t *testing.T) {
			h := newAccountsAccess(t, func(link canvas.Grant) []canvas.Grant {
				return []canvas.Grant{{Kind: canvas.GrantEveryone, Role: tc.role}, link}
			})
			rows := []string{"anonymous", "link", "stranger/session", "stranger/agents", "unverified/session", "unbound/device"}
			maps.DeleteFunc(h.callers, func(row string, _ accessCaller) bool { return !slices.Contains(rows, row) })
			h.check(t, tc.table)
		})
	}
}

// TestAccessMatrixOpenHub: on an Open hub everyone past the network gate reads
// every canvas, and an address is a person. Roles still decide everything else.
func TestAccessMatrixOpenHub(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "") // httptest's RemoteAddr is 192.0.2.1
	withAttestor(t, s)
	h := &accessHub{s: s, admin: storageCaller{name: "token", bearer: "test-push-token"}, callers: map[string]accessCaller{}}
	for _, p := range accessPeople {
		if p.row == "former-owner" {
			continue // ownership never moves on an Open hub
		}
		email := p.name + "@example.com"
		own := "own-" + p.name
		ownedCanvas(t, s, own, email)
		headers := actorOf("sub-"+p.name, email)
		creds := []storageCaller{{name: "agent", bearer: testAttestorToken, headers: headers}}
		if p.group != "" {
			headers[actorHeaderGroups] = p.group // a device has no groups here
		} else {
			creds = append(creds, storageCaller{name: "device", bearer: mintDevice(t, s, p.name, email)})
			if p.row == "owner" {
				h.owner = creds[1]
			}
		}
		h.callers[p.row+"/agents"] = accessCaller{creds, own}
	}
	h.callers["anonymous"] = accessCaller{[]storageCaller{{name: "none"}}, "own-sam"}
	h.callers["admin"] = accessCaller{[]storageCaller{h.admin}, "own-sam"}
	h.reset = func(t *testing.T) {
		t.Helper()
		ownedCanvas(t, s, "doc", "alice@example.com")
		for _, g := range namedGrants(canvas.Grant{Kind: canvas.GrantEveryone}) {
			if g.Kind == canvas.GrantEveryone {
				continue // no link: there is nothing for one to open
			}
			if err := canvas.AddGrant(s.metaDir, "doc", g); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.check(t, `
caller                  page file  old feed  post resolve  put save patch push snap revert  acl share unshare  copy over create delete  shared clear
anonymous               200  200  404  403   401  401      401  401 401   401  401  401     403 401   401      401  401  401    401     401    401
stranger/agents         200  200  404  404   404  404      403  403 403   403  403  403     403 403   403      403  403  403    403     403    403
viewer/agents           200  200  404  200   403  403      403  403 403   403  403  403     200 403   403      403  403  403    403     403    403
viewer-group/agents     200  200  404  200   403  403      403  403 403   403  403  403     200 403   403      403  403  403    403     403    403
commenter/agents        200  200  404  200   201  403      403  403 403   403  403  403     200 403   403      403  403  403    403     403    403
commenter-group/agents  200  200  404  200   201  403      403  403 403   403  403  403     200 403   403      403  403  403    403     403    403
editor/agents           200  200  200  200   201  204      204  204 200   200  201  200     200 403   403      403  403  403    403     403    403
editor-group/agents     200  200  200  200   201  204      204  204 200   200  201  200     200 403   403      403  403  403    403     403    403
owner/agents            200  200  200  200   201  204      204  204 200   200  201  200     200 201   204      200  200  201    204     204    403
admin                   200  200  200  200   201  204      204  204 200   200  201  200     200 201   204      200  200  201    204     204    204
`)
}

// TestEditorIsNotAnOwnerAtEachCheck asks the owner-only checks that repeat a
// decision already made in front of them, one at a time: over HTTP the first
// refusal hides the second.
func TestEditorIsNotAnOwnerAtEachCheck(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "doc", "alice@example.com")
	for target, role := range map[string]string{"ed@example.com": canvas.RoleEditor, "cora@example.com": canvas.RoleCommenter} {
		if err := canvas.AddGrant(s.metaDir, "doc", canvas.Grant{Kind: canvas.GrantUser, Target: target, Role: role}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		want bool
	}{{"alice", true}, {"ed", false}, {"cora", false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := accountClaims("sub-"+tc.name, tc.name+"@example.com")
			now := time.Now()
			if err := s.sessions.Create(session.Record{ID: "session-" + tc.name, Subject: c.Subject, CreatedAt: now, LastSeen: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			request := func(path string) *http.Request {
				r := httptest.NewRequest(http.MethodDelete, path, nil)
				r.SetPathValue("id", "doc")
				return r.WithContext(withSessionID(withClaims(r.Context(), c), "session-"+tc.name))
			}
			passes := func(scope, key string) bool {
				reached := false
				next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })
				s.serveStorageSessionWrite(httptest.NewRecorder(), request(docAPI+"/data/"+scope+"/"+key), next, c, "doc", scope, key)
				return reached
			}
			_, sharedErr := s.storageWriteCheck(request("/"), "doc", canvasdata.Shared, c)()
			clearing := httptest.NewRecorder()
			s.handlePurgeViewerStorage(clearing, request(docAPI+"/data/viewers"))
			_, told := s.ownershipOf("doc", c)
			for check, got := range map[string]bool{
				"shared storage, at the gate":        passes("shared", "k"),
				"shared storage, a device's gate":    s.userTokenMayWrite(request(docAPI+"/data/shared/k"), c),
				"shared storage, in the store":       sharedErr == nil,
				"shared storage, writer's own limit": s.storageWriter(request("/"), "doc"),
				"clear viewers, at the gate":         passes("viewers", ""),
				"clear viewers, in the store":        clearing.Code == http.StatusNoContent,
				"told who owns it":                   told,
			} {
				if got != tc.want {
					t.Errorf("%s = %v, want %v", check, got, tc.want)
				}
			}
			if !passes("viewer", "k") {
				t.Error("refused their own viewer storage")
			}
		})
	}
}

// TestCanvasListFollowsAccess: the list names a canvas exactly to those who may
// open it.
func TestCanvasListFollowsAccess(t *testing.T) {
	h := newAccountsAccess(t, namedGrants)
	h.reset(t)
	for row, want := range map[string]bool{
		"owner/session": true, "former-owner/session": false,
		"viewer/session": true, "viewer-group/session": true, "editor/agents": true,
		"stranger/session": false, "stranger+link/session": true, "unverified/session": false,
	} {
		rec := h.callers[row].creds[0].do(t, h.s, http.MethodGet, "/api/canvases", "")
		mustStatus(t, row, rec, 200)
		if got := strings.Contains(rec.Body.String(), `"id":"doc"`); got != want {
			t.Errorf("%s: listed = %v, want %v", row, got, want)
		}
	}
}

// TestCapabilitiesFollowRole: what a page is told it may write.
func TestCapabilitiesFollowRole(t *testing.T) {
	h := newAccountsAccess(t, namedGrants)
	h.reset(t)
	const path = docAPI + "/capabilities"
	for row, want := range map[string]struct{ shared, comments bool }{
		"viewer/session":          {false, false},
		"commenter/session":       {false, true},
		"commenter-group/session": {false, true},
		"editor/session":          {false, true},
		"editor-group/session":    {false, true},
		"owner/session":           {true, true},
	} {
		got := reviewGet[canvas.Capabilities](t, h.s, h.callers[row].creds[0], path).Available
		if got[canvas.SharedStorage].Write != want.shared || got[canvas.Comments].Write != want.comments {
			t.Errorf("%s: %+v, want shared %v, comments %v", row, got, want.shared, want.comments)
		}
	}
	// Access that ends between the gate and the lock.
	h.s.hubCfg.beforeWriteLock = func([]string) {
		h.s.hubCfg.beforeWriteLock = nil
		if _, err := canvas.RemoveGrant(h.s.metaDir, "doc", func(g canvas.Grant) bool { return g.Target == "ed@example.com" }); err != nil {
			t.Fatal(err)
		}
	}
	mustStatus(t, "revoked while waiting", h.callers["editor/session"].creds[0].do(t, h.s, http.MethodGet, path, ""), 404)
}

// TestOfferedAgentNeedsAnEditor: an agent that offered to take comments can be
// assigned them only while its person is an Editor.
func TestOfferedAgentNeedsAnEditor(t *testing.T) {
	h := newAccountsAccess(t, namedGrants)
	h.reset(t)
	owner := h.callers["owner/session"].creds[0]
	editor := h.callers["editor/agents"].creds[0]
	page := reviewGet[commentPage](t, h.s, editor, docAPI+"/comments")
	b, err := json.Marshal(commentInput{Body: "I can take these", Version: page.Version, OfferAssignment: true})
	if err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "offer", editor.do(t, h.s, http.MethodPost, docAPI+"/comments", string(b)), 201)
	offered := func() bool {
		return slices.ContainsFunc(reviewGet[commentPage](t, h.s, owner, docAPI+"/comments").Agents, func(a commentAgent) bool {
			return strings.HasSuffix(a.Label, " · ed@example.com")
		})
	}
	if !offered() {
		t.Fatal("the owner cannot assign to an Editor's agent that offered")
	}
	mustStatus(t, "demote", owner.do(t, h.s, http.MethodPost, docAPI+"/grants", `{"kind":"user","target":"ed@example.com","role":"commenter"}`), 200)
	if offered() {
		t.Error("a Commenter's agent is still offered for assignment")
	}
}

// TestOnlyTheOwnerRecoversAStrandedCanvas: a canvas whose files are gone but
// whose record is left is its owner's to create again. An Editor's write is
// refused outright, not asked for a version as the owner's is.
func TestOnlyTheOwnerRecoversAStrandedCanvas(t *testing.T) {
	h := newAccountsAccess(t, namedGrants)
	h.restore(t)
	if err := os.RemoveAll(canvas.Dir(h.s.canvasesDir, "doc")); err != nil {
		t.Fatal(err)
	}
	archive := string(buildTar(t, []tarEntry{regFile("index.html", "again")}))
	for _, step := range []struct {
		row, path, body string
		want            int
	}{
		{"stranger/agents", "/api/push/doc", archive, 403},
		{"editor/agents", "/api/push/doc", archive, 403},
		{"editor/agents", "/api/canvases", `{"id":"doc"}`, 403},
		{"owner/agents", "/api/push/doc", archive, 428},
		{"owner/agents", "/api/canvases", `{"id":"doc"}`, 201},
	} {
		device := h.callers[step.row].creds[0]
		mustStatus(t, step.row+" "+step.path, device.do(t, h.s, http.MethodPost, step.path, step.body), step.want)
	}
}
