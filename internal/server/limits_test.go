package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// TestCommentShare: neither a Commenter nor an Editor can fill a canvas's
// feedback space, whichever of their devices they use, and the owner still can post.
func TestCommentShare(t *testing.T) {
	for _, role := range []string{"commenter", "editor"} {
		t.Run(role, func(t *testing.T) {
			f := newStorageFixture(t)
			mustStatus(t, "grant", f.owner.do(t, f.s, "POST", "/api/canvases/notes/grants", `{"kind":"user","target":"bob@example.com","role":"`+role+`"}`), 200)
			post := func(c storageCaller) int {
				page := reviewGet[commentPage](t, f.s, c, notesComments)
				b, _ := json.Marshal(commentInput{Body: strings.Repeat("x", maxCommentBytes), Version: page.Version})
				return c.do(t, f.s, "POST", notesComments, string(b)).Code
			}
			posted := 0
			for ; posted < 64; posted++ {
				if code := post(f.grantee); code == http.StatusRequestEntityTooLarge {
					break
				} else if code != http.StatusCreated {
					t.Fatalf("post %d = %d", posted, code)
				}
			}
			if used := posted * maxCommentBytes; used > maxDiscussionBytes/2 || used < maxDiscussionBytes/2-3*maxCommentBytes {
				t.Errorf("a grantee could post %d bytes, want about half of %d", used, maxDiscussionBytes)
			}
			if code := post(f.granteeToken); code != http.StatusRequestEntityTooLarge {
				t.Errorf("the same person's device = %d, want 413", code)
			}
			if code := post(f.owner); code != http.StatusCreated {
				t.Errorf("the owner = %d, want 201", code)
			}
		})
	}
}

// TestGrantLimits: a target has a sensible length, and a full list is a 409.
func TestGrantLimits(t *testing.T) {
	f := newStorageFixture(t)
	add := func(target string) int {
		return f.owner.do(t, f.s, "POST", "/api/canvases/notes/grants", fmt.Sprintf(`{"kind":"group","target":%q}`, target)).Code
	}
	if got := add(strings.Repeat("g", maxGrantTargetBytes+1)); got != http.StatusBadRequest {
		t.Errorf("an overlong target = %d, want 400", got)
	}
	if got := add(strings.Repeat("g", maxGrantTargetBytes)); got != http.StatusCreated {
		t.Errorf("the longest target = %d, want 201", got)
	}
	_, grants, err := canvas.LoadOwnerGrants(f.s.metaDir, "notes")
	if err != nil {
		t.Fatal(err)
	}
	for i := len(grants); i < canvas.MaxGrants; i++ {
		if err := canvas.AddGrant(f.s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantGroup, Target: fmt.Sprint("g", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if got := add("one-more"); got != http.StatusConflict {
		t.Errorf("a grant past the cap = %d, want 409", got)
	}
}

// openStream opens the event stream of "notes" as c and returns who it counts against.
func openStream(t *testing.T, f storageFixture, c storageCaller) string {
	t.Helper()
	path := "/c/notes/__events"
	if c.linkKey != "" {
		path += "?k=" + c.linkKey
	}
	ctx, cancel := context.WithCancel(t.Context())
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	if c.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	for k, v := range c.headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); f.s.routes().ServeHTTP(rec, r) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		f.s.hub.mu.Lock()
		for viewer := range f.s.hub.viewers {
			f.s.hub.mu.Unlock()
			return viewer
		}
		f.s.hub.mu.Unlock()
	}
	t.Fatalf("%s: no stream was registered", c.name)
	return ""
}

// TestStreamViewer: a person's session, devices and agents count together, and
// everyone who isn't signed in counts as one.
func TestStreamViewer(t *testing.T) {
	f := newStorageFixture(t)
	bob := openStream(t, f, f.grantee)
	for _, c := range []storageCaller{f.granteeToken, f.granteeActor} {
		if got := openStream(t, f, c); got != bob {
			t.Errorf("%s counts as %q, want %q like the browser", c.name, got, bob)
		}
	}
	if got := openStream(t, f, f.owner); got == bob || got == anonymousViewers {
		t.Errorf("the owner counts as %q", got)
	}
	if got := openStream(t, f, f.link); got != anonymousViewers {
		t.Errorf("a share link counts as %q, want %q", got, anonymousViewers)
	}
}

// TestCanvasRedirectKeepsTheKey: without it a share link has no access.
func TestCanvasRedirectKeepsTheKey(t *testing.T) {
	f := newStorageFixture(t)
	rec := f.link.do(t, f.s, http.MethodGet, "/c/notes", "")
	if got, want := rec.Header().Get("Location"), "/c/notes/?k="+f.linkSecret; rec.Code != http.StatusMovedPermanently || got != want {
		t.Errorf("redirect = %d %q, want 301 to the canvas with its key", rec.Code, got)
	}
}

// TestJSONAnswersAreNotStored: they name people and canvases.
func TestJSONAnswersAreNotStored(t *testing.T) {
	f := newStorageFixture(t)
	for _, path := range []string{"/api/canvases", "/api/canvases/notes/grants"} {
		h := f.owner.do(t, f.s, "GET", path, "").Header()
		if h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v, want no-store and nosniff", path, h)
		}
	}
}
