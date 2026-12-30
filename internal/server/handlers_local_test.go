package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/logging"
)

const saveLocalPath = "/api/canvases/notes/data/local"

// frameOf loads a canvas's shell as c and returns the URL it frames.
func frameOf(t *testing.T, s *Server, c storageCaller, id string) string {
	t.Helper()
	rec := c.do(t, s, http.MethodGet, "/c/"+id+"/", "")
	_, rest, _ := strings.Cut(rec.Body.String(), `id="canvas-frame"`)
	_, rest, ok := strings.Cut(rest, `src="`)
	if rec.Code != http.StatusOK || !ok {
		t.Fatalf("%s: shell = %d, no frame", c.name, rec.Code)
	}
	src, _, _ := strings.Cut(rest, `"`)
	return src
}

// localItems requests the localStorage script of a frame, with no credential
// but the URL as the frame does, and returns what the page would start with.
func localItems(t *testing.T, s *Server, frame string) (items map[string]string, persist bool) {
	t.Helper()
	rec := storageCaller{name: "frame"}.do(t, s, http.MethodGet, frame+frameLocalPath, "")
	h := rec.Header()
	if rec.Code != http.StatusOK || !strings.HasPrefix(h.Get("Content-Type"), "text/javascript") ||
		h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("local-storage.js = %d %v", rec.Code, h)
	}
	args, ok := strings.CutPrefix(rec.Body.String(), strings.TrimSpace(frameLocalScript)+"([\n")
	at := strings.LastIndex(args, "],{")
	if !ok || at < 0 || !strings.HasSuffix(args, ");\n") {
		t.Fatalf("local-storage.js does not call the stand-in: ...%s", args)
	}
	var log [][]string
	if err := json.Unmarshal([]byte("["+strings.TrimSuffix(args[:at], ",\n")+"]"), &log); err != nil {
		t.Fatal(err)
	}
	var opts struct {
		Persist bool   `json:"persist"`
		Bridge  string `json:"bridge"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSuffix(args[at+2:], ");\n")), &opts); err != nil {
		t.Fatal(err)
	}
	if opts.Persist != (opts.Bridge != "") {
		t.Errorf("persist = %v with bridge %q", opts.Persist, opts.Bridge)
	}
	items = map[string]string{}
	for _, l := range log {
		switch len(l) {
		case 2:
			items[l[0]] = l[1]
		case 1:
			delete(items, l[0])
		default:
			clear(items)
		}
	}
	return items, opts.Persist
}

// TestLocalStorageAccess: a canvas's localStorage belongs to a signed-in
// browser session that can view the canvas, like the viewer scope, and each
// viewer's page starts with their own items and nobody else's.
func TestLocalStorageAccess(t *testing.T) {
	f := newStorageFixture(t)
	for _, c := range []struct {
		caller storageCaller
		want   int
	}{
		{f.owner, 204},
		{f.grantee, 204},
		{f.groupMember, 204},
		{f.strangerWithLink, 204},
		{f.stranger, 404},
		{f.link, 401},
		{f.anon, 401},
		{f.forged, 401},
		{f.admin, 403},
		{f.ownerToken, 403},
		{f.granteeToken, 403},
		{f.ownerActor, 403},
		{f.granteeActor, 403},
		{f.foreignActor, 403},
		{f.ownerCookieBobToken, 403},
		{f.ownerCookieAdmin, 403},
	} {
		rec := c.caller.do(t, f.s, http.MethodPost, saveLocalPath, `["who","`+c.caller.name+`"]`+"\n")
		mustStatus(t, c.caller.name, rec, c.want)
	}
	for _, c := range []storageCaller{f.owner, f.grantee, f.groupMember} {
		items, persist := localItems(t, f.s, frameOf(t, f.s, c, "notes"))
		if want := map[string]string{"who": c.name}; !persist || !reflect.DeepEqual(items, want) {
			t.Errorf("%s's page starts with %v (persist %v), want %v", c.name, items, persist, want)
		}
	}
	// Another canvas of the same person has its own.
	if items, persist := localItems(t, f.s, frameOf(t, f.s, f.owner, "other")); !persist || len(items) != 0 {
		t.Errorf("other canvas starts with %v (persist %v), want nothing", items, persist)
	}
	// Someone with no session has nowhere to save, and is shown nobody's items.
	tok, err := f.s.mintFrameToken("notes", canvas.Ref{}, claimsFromSession(t, f.s, f.owner.cookie), "", "", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if items, persist := localItems(t, f.s, "/c/notes/"+framePathSegment+"/"+tok+"/"); persist || len(items) != 0 {
		t.Errorf("frame without a session starts with %v (persist %v)", items, persist)
	}
	// The script is a frame's: no other token, and no path outside a frame.
	for _, p := range []string{
		"/c/notes/" + framePathSegment + "/nope/" + frameLocalPath,
		"/c/other/" + framePathSegment + "/" + tok + "/" + frameLocalPath,
		"/c/notes/" + frameLocalPath,
	} {
		if rec := f.owner.do(t, f.s, http.MethodGet, p, ""); rec.Code == http.StatusOK {
			t.Errorf("GET %s = 200", p)
		}
	}
}

// TestLocalStorageSaves covers what a save accepts, and that one bad line
// refuses the whole body.
func TestLocalStorageSaves(t *testing.T) {
	f := newStorageFixture(t)
	save := func(body string) (int, string) {
		t.Helper()
		rec := f.owner.do(t, f.s, http.MethodPost, saveLocalPath, body)
		return rec.Code, storageCode(rec)
	}
	odd := "</script>\u2028\n\"é😀"
	line, err := json.Marshal([]string{"odd", odd})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := save(`["a","1"]` + "\n" + `["b","2"]` + "\n" + string(line) + "\n"); code != 204 {
		t.Fatalf("save = %d", code)
	}
	if code, _ := save(`["a","3"]` + "\n" + `["b"]` + "\n"); code != 204 {
		t.Fatalf("second save = %d", code)
	}
	want := map[string]string{"a": "3", "odd": odd}
	check := func(when string) {
		t.Helper()
		if items, _ := localItems(t, f.s, frameOf(t, f.s, f.owner, "notes")); !reflect.DeepEqual(items, want) {
			t.Errorf("%s: %v, want %v", when, items, want)
		}
	}
	check("after two saves")
	rec := f.owner.do(t, f.s, http.MethodPost, saveLocalPath, `["a","4"]`+"\n"+`{"b":1}`+"\n")
	if rec.Code != 400 || storageCode(rec) != "invalid_value" || !strings.Contains(rec.Body.String(), "line") {
		t.Errorf("bad line = %d %s, want 400 invalid_value about the line", rec.Code, rec.Body)
	}
	rec = f.owner.do(t, f.s, http.MethodPost, saveLocalPath, strings.Repeat("[]\n", 2*canvasdata.MaxLocalKeys+2))
	if rec.Code != 413 || storageCode(rec) != "value_too_large" || !strings.Contains(rec.Body.String(), "one save") {
		t.Errorf("too many changes = %d %s, want 413 value_too_large about the save", rec.Code, rec.Body)
	}
	check("after a refused save")
	want = map[string]string{"c": "5"}
	if code, _ := save("[]\n" + `["c","5"]` + "\n"); code != 204 {
		t.Fatalf("clear = %d", code)
	}
	check("after a clear")

	for _, c := range []struct{ site, origin string }{{"cross-site", ""}, {"same-site", ""}, {"-", ""}, {"-", "null"}} {
		caller := storageCaller{name: "cross-origin", cookie: f.owner.cookie, site: c.site}
		if c.origin != "" {
			caller.headers = map[string]string{"Origin": c.origin}
		}
		if rec := caller.do(t, f.s, http.MethodPost, saveLocalPath, "[]\n"); rec.Code != 403 {
			t.Errorf("save with site %q origin %q = %d, want 403", c.site, c.origin, rec.Code)
		}
	}
	mustStatus(t, "missing canvas", f.owner.do(t, f.s, http.MethodPost, "/api/canvases/none/data/local", "[]\n"), 404)
	// "local" is not a scope: it cannot be listed, read or written by key.
	for _, r := range [][2]string{{http.MethodGet, ""}, {http.MethodGet, "/c"}, {http.MethodPut, "/c"}, {http.MethodDelete, "/c"}} {
		mustStatus(t, r[0]+" local"+r[1], f.owner.do(t, f.s, r[0], saveLocalPath+r[1], ""), 400)
	}
	check("after every refusal")

	f.s.hubCfg.disabled = capabilityPolicy{{canvas.ViewerStorage, "notes"}: true}
	if code, name := save("[]\n"); code != 403 || name != "capability_disabled" {
		t.Errorf("save while disabled = %d %s, want 403 capability_disabled", code, name)
	}
	if items, persist := localItems(t, f.s, frameOf(t, f.s, f.owner, "notes")); persist || len(items) != 0 {
		t.Errorf("page while disabled starts with %v (persist %v)", items, persist)
	}
	f.s.hubCfg.disabled = nil
	check("enabled again")
}

// TestLocalStorageSaveLimits: a save goes to disk before it is accepted, so one
// person can neither send a huge one nor many at once, and is the only one held
// up when they do.
func TestLocalStorageSaveLimits(t *testing.T) {
	f := newStorageFixture(t)
	start := func(c storageCaller, body io.Reader, size int64) (<-chan struct{}, *httptest.ResponseRecorder) {
		r := httptest.NewRequest(http.MethodPost, saveLocalPath, body)
		r.ContentLength = size
		r.AddCookie(c.cookie)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		rec, done := httptest.NewRecorder(), make(chan struct{})
		go func() { defer close(done); f.s.routes().ServeHTTP(rec, r) }()
		return done, rec
	}
	never, unblock := io.Pipe()
	done, rec := start(f.owner, never, canvasdata.MaxLocalBatchBytes+1)
	select {
	case <-done:
		if rec.Code != 413 || storageCode(rec) != "value_too_large" {
			t.Errorf("declared too large = %d %s", rec.Code, rec.Body)
		}
	case <-time.After(5 * time.Second):
		t.Error("a save declared too large was read")
	}
	_ = unblock.Close()

	var finish []func()
	for i := range maxLocalSaves {
		body, w := io.Pipe()
		done, rec := start(f.owner, body, -1)
		// Returns once the save is being read, so it holds its place.
		if _, err := io.WriteString(w, "[]\n"); err != nil {
			t.Fatal(err)
		}
		finish = append(finish, func() {
			_ = w.Close()
			if <-done; rec.Code != 204 {
				t.Errorf("save %d = %d", i, rec.Code)
			}
		})
	}
	rec = f.owner.do(t, f.s, http.MethodPost, saveLocalPath, "[]\n")
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Errorf("one save too many = %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	mustStatus(t, "someone else meanwhile", f.grantee.do(t, f.s, http.MethodPost, saveLocalPath, "[]\n"), 204)
	for _, fn := range finish {
		fn()
	}
	mustStatus(t, "afterwards", f.owner.do(t, f.s, http.MethodPost, saveLocalPath, "[]\n"), 204)
	if len(f.s.localSaves.n) != 0 {
		t.Errorf("still counted: %v", f.s.localSaves.n)
	}
}

// lowDisk is a store whose disk has no room for more localStorage.
type lowDisk struct{ canvasdata.Provider }

func (lowDisk) Local(string, string) canvasdata.LocalStorage { return lowDiskLocal{} }

type lowDiskLocal struct{ canvasdata.LocalStorage }

func (lowDiskLocal) Apply(io.Reader, canvasdata.Authorize) error { return canvasdata.ErrDiskLow }

// TestLocalStorageDiskLow: the shell retries what it is told to (5xx), so a
// page's changes wait for room. The log line is what the operator alerts on.
func TestLocalStorageDiskLow(t *testing.T) {
	f := newStorageFixture(t)
	f.s.canvasData = lowDisk{f.s.canvasData}
	var log bytes.Buffer
	logging.SetOutput(&log)
	t.Cleanup(func() { logging.SetOutput(nil) })
	rec := f.owner.do(t, f.s, http.MethodPost, saveLocalPath, `["a","1"]`+"\n")
	if rec.Code != 507 || storageCode(rec) != "storage_full" || rec.Header().Get("Retry-After") == "" {
		t.Errorf("save = %d %s, Retry-After %q", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
	}
	if !strings.Contains(log.String(), "the disk is almost full, so localStorage is not growing") || strings.Contains(log.String(), "notes") {
		t.Errorf("log = %q", log.String())
	}
}

// TestLocalStorageUploadCutShort: someone closing their tab is not a fault of
// the hub's, so it must not look like one in the log.
func TestLocalStorageUploadCutShort(t *testing.T) {
	f := newStorageFixture(t)
	var log bytes.Buffer
	logging.SetOutput(&log)
	t.Cleanup(func() { logging.SetOutput(nil) })
	r := httptest.NewRequest(http.MethodPost, saveLocalPath,
		io.MultiReader(strings.NewReader(`["a","1"]`+"\n"), iotest.ErrReader(io.ErrUnexpectedEOF)))
	r.AddCookie(f.owner.cookie)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	f.s.routes().ServeHTTP(rec, r)
	if rec.Code != 503 || storageCode(rec) != "incomplete" || log.Len() != 0 {
		t.Errorf("cut short = %d %s, logged %q", rec.Code, rec.Body, log.String())
	}
	if items, _ := localItems(t, f.s, frameOf(t, f.s, f.owner, "notes")); len(items) != 0 {
		t.Errorf("stored %v", items)
	}
}

// TestLocalStorageThroughAShareLink: a signed-in person let in only by a share
// link keeps their items as long as that link lives, and no longer.
func TestLocalStorageThroughAShareLink(t *testing.T) {
	f := newStorageFixture(t)
	mustStatus(t, "save", f.strangerWithLink.do(t, f.s, http.MethodPost, saveLocalPath, `["k","v"]`+"\n"), 204)
	carol := viewerKey(claimsFromSession(t, f.s, f.stranger.cookie))
	saved := func() string {
		t.Helper()
		r, err := f.s.canvasData.Local("notes", carol).Open()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	const grants = "/api/canvases/notes/grants/"
	mustStatus(t, "revoke someone else", f.owner.do(t, f.s, http.MethodDelete, grants+"bob@example.com", ""), 204)
	if got := saved(); got != `["k","v"]`+"\n" {
		t.Errorf("after revoking someone else: %q", got)
	}
	mustStatus(t, "revoke the link", f.owner.do(t, f.s, http.MethodDelete, grants+f.linkID, ""), 204)
	if got := saved(); got != "" {
		t.Errorf("after revoking the link: %q, want nothing", got)
	}
}

// TestLocalStorageNotInSavedVersions: a saved version's page never reaches the
// data people have stored in the live canvas.
func TestLocalStorageNotInSavedVersions(t *testing.T) {
	f := newStorageFixture(t)
	mustStatus(t, "save", f.owner.do(t, f.s, http.MethodPost, saveLocalPath, `["k","private"]`+"\n"), 204)
	mustStatus(t, "push", f.ownerToken.do(t, f.s, http.MethodPost, "/api/push/notes", site(t, "index.html", "<h1>new</h1>")), 200)
	_, frame := openHistory(t, f.s, f.owner, "notes", revisionHistory(t, f.s, f.owner, "notes")[0].Name)
	if body := f.anon.do(t, f.s, http.MethodGet, frame, "").Body.String(); strings.Contains(body, frameLocalPath) {
		t.Error("a saved version's page loads localStorage")
	}
	rec := f.anon.do(t, f.s, http.MethodGet, frame+frameLocalPath, "")
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "private") {
		t.Errorf("localStorage through a saved version's frame = %d, want 404", rec.Code)
	}
}

// TestLocalStorageEndsWithAccess: revoking a viewer's access cuts off a page
// they still have open and deletes their items; the owner's stay.
func TestLocalStorageEndsWithAccess(t *testing.T) {
	f := newStorageFixture(t)
	for _, c := range []storageCaller{f.owner, f.grantee} {
		mustStatus(t, c.name, c.do(t, f.s, http.MethodPost, saveLocalPath, `["k","v"]`+"\n"), 204)
	}
	open := frameOf(t, f.s, f.grantee, "notes")
	const grants = "/api/canvases/notes/grants"
	mustStatus(t, "revoke", f.owner.do(t, f.s, http.MethodDelete, grants+"/bob@example.com", ""), 204)
	if rec := (storageCaller{name: "frame"}).do(t, f.s, http.MethodGet, open+frameLocalPath, ""); rec.Code == 200 {
		t.Error("a revoked viewer's open frame still loads their localStorage")
	}
	mustStatus(t, "save after revoke", f.grantee.do(t, f.s, http.MethodPost, saveLocalPath, `["k","v"]`+"\n"), 404)
	mustStatus(t, "re-grant", f.owner.do(t, f.s, http.MethodPost, grants, `{"kind":"user","target":"bob@example.com"}`), 201)
	if items, persist := localItems(t, f.s, frameOf(t, f.s, f.grantee, "notes")); !persist || len(items) != 0 {
		t.Errorf("re-granted viewer starts with %v (persist %v), want nothing", items, persist)
	}
	if items, _ := localItems(t, f.s, frameOf(t, f.s, f.owner, "notes")); items["k"] != "v" {
		t.Errorf("the owner's items went with the grantee's: %v", items)
	}
}
