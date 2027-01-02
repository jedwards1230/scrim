package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
)

const notesRecords = "/api/canvases/notes/collections/notes"

func TestCollectionContributionAndVersions(t *testing.T) {
	f := newStorageFixture(t)
	for _, grant := range []canvas.Grant{
		{Kind: canvas.GrantUser, Target: "bob@example.com", Role: canvas.RoleContributor},
		{Kind: canvas.GrantGroup, Target: "team", Role: canvas.RoleContributor},
	} {
		if err := canvas.AddGrant(f.s.metaDir, "notes", grant); err != nil {
			t.Fatal(err)
		}
	}
	put := func(c storageCaller, key, value, version string, status int) string {
		t.Helper()
		withHeaders := c
		if version == "" {
			withHeaders.headers = map[string]string{"If-None-Match": "*"}
		} else {
			withHeaders.headers = map[string]string{"If-Match": version}
		}
		res := withHeaders.do(t, f.s, "PUT", notesRecords+"/"+key, value)
		mustStatus(t, c.name+" writes "+key, res, status)
		return res.Header().Get("ETag")
	}
	mustStatus(t, "owner creates a closed collection", f.owner.do(t, f.s, "PUT", notesRecords, `{"contributors":false}`), 204)
	put(f.grantee, "a", `"closed"`, "", 403)
	mustStatus(t, "contributor cannot enable policy", f.grantee.do(t, f.s, "PUT", notesRecords, `{"contributors":true}`), 403)
	mustStatus(t, "owner enables contributors", f.owner.do(t, f.s, "PUT", notesRecords, `{"contributors":true}`), 204)
	mustStatus(t, "precondition required", f.grantee.do(t, f.s, "PUT", notesRecords+"/a", `"unconditional"`), 428)
	tag := put(f.grantee, "a", `"first"`, "", 200)
	put(f.grantee, "a", `"duplicate"`, "", 412)
	put(f.groupMember, "a", `"somebody else's record"`, tag, 403)
	put(f.groupMember, "b", `"for the next page"`, "", 200)
	put(f.grantee, "a", `"second"`, tag, 200)
	put(f.grantee, "a", `"stale"`, tag, 412)
	for _, tc := range []struct {
		url, key, value, next string
	}{
		{notesRecords + "?limit=1", "a", `"second"`, "a"},
		{notesRecords + "?after=a&limit=1", "b", `"for the next page"`, ""},
		{notesRecords + "?prefix=b", "b", `"for the next page"`, ""},
	} {
		res := f.owner.do(t, f.s, "GET", tc.url, "")
		mustStatus(t, "page", res, 200)
		var page canvasdata.RecordPage
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Records) != 1 || page.Records[0].Key != tc.key || string(page.Records[0].Value) != tc.value || page.Next != tc.next {
			t.Fatalf("page = %s", res.Body)
		}
	}
	for _, caller := range []storageCaller{f.link, f.strangerWithLink, f.stranger} {
		mustStatus(t, caller.name+" cannot read records", caller.do(t, f.s, "GET", notesRecords, ""), 404)
	}
	crossOrigin := f.grantee
	crossOrigin.site = "same-site"
	put(crossOrigin, "x", `true`, "", 403)
	mustStatus(t, "no existing shared write access", f.grantee.do(t, f.s, "PUT", "/api/canvases/notes/data/shared/x", "true"), 403)
	if _, err := canvas.RemoveGrant(f.s.metaDir, "notes", func(g canvas.Grant) bool { return g.Target == "bob@example.com" }); err != nil {
		t.Fatal(err)
	}
	put(f.grantee, "c", `"revoked"`, "", 404)
	mustStatus(t, "contributions remain after revocation", f.owner.do(t, f.s, "GET", notesRecords+"/a", ""), 200)
}

type pausedRecordResponse struct {
	*httptest.ResponseRecorder
	writing chan<- struct{}
	resume  <-chan struct{}
}

func (w pausedRecordResponse) Write(p []byte) (int, error) {
	close(w.writing)
	<-w.resume
	return w.ResponseRecorder.Write(p)
}

func TestCollectionResponsesDoNotHoldTheCanvasLock(t *testing.T) {
	f := newStorageFixture(t)
	mustStatus(t, "configure collection", f.owner.do(t, f.s, "PUT", notesRecords, `{"contributors":false}`), 204)
	creator := f.owner
	creator.headers = map[string]string{"If-None-Match": "*"}
	mustStatus(t, "seed record", creator.do(t, f.s, "PUT", notesRecords+"/sample", `true`), 200)

	for _, p := range []string{notesRecords, notesRecords + "/sample"} {
		t.Run(p, func(t *testing.T) {
			writing, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			req := httptest.NewRequest(http.MethodGet, p, nil)
			req.AddCookie(f.grantee.cookie)
			paused := pausedRecordResponse{httptest.NewRecorder(), writing, resume}
			go func() {
				defer close(done)
				f.s.routes().ServeHTTP(paused, req)
			}()
			defer func() { close(resume); <-done }()
			timeout, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			select {
			case <-writing:
			case <-timeout.Done():
				t.Fatal("collection did not start responding")
			}
			update := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				update <- f.owner.do(t, f.s, "PUT", notesRecords, `{"contributors":true}`)
			}()
			select {
			case rec := <-update:
				mustStatus(t, "update while the reader is paused", rec, 204)
			case <-timeout.Done():
				t.Fatal("a paused record response blocked a collection write")
			}
		})
	}
}

func TestSSECanvasDataRequiresCurrentMembership(t *testing.T) {
	f := newStorageFixture(t)
	srv := httptest.NewServer(f.s.routes())
	t.Cleanup(srv.Close)
	open := func(c storageCaller) *bufio.Reader {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		path := srv.URL + "/c/notes/__events"
		if c.linkKey != "" {
			path += "?" + url.Values{"k": {c.linkKey}}.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(c.cookie)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != 200 {
			t.Fatalf("stream status = %d", resp.StatusCode)
		}
		b := bufio.NewReader(resp.Body)
		openingState(t, b)
		return b
	}
	owner := open(f.owner)
	viewer := open(f.grantee)
	link := open(f.strangerWithLink)
	state := f.s.hub.state("notes")
	mustStatus(t, "machine shared write", f.ownerToken.do(t, f.s, "PUT", "/api/canvases/notes/data/shared/note", "true"), 204)
	for _, b := range []*bufio.Reader{owner, viewer} {
		if got := readSSEEvent(t, b); got != (sseEvent{name: "canvas-data", data: "records:*"}) {
			t.Fatalf("shared update = %+v", got)
		}
	}
	if f.s.hub.state("notes") != state {
		t.Fatal("record write changed file reload state")
	}
	if _, err := canvas.RemoveGrant(f.s.metaDir, "notes", func(g canvas.Grant) bool { return g.Target == "bob@example.com" }); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "named collection change", f.owner.do(t, f.s, "PUT", notesRecords, `{"contributors":true}`), 204)
	if got := readSSEEvent(t, owner); got != (sseEvent{name: "canvas-data", data: "records:notes"}) {
		t.Fatalf("named collection update = %+v", got)
	}
	waitFor(t, func() bool {
		f.s.hub.mu.Lock()
		defer f.s.hub.mu.Unlock()
		for events := range f.s.hub.clients["notes"] {
			if len(events.records) != 0 {
				return false
			}
		}
		return true
	})
	f.s.hub.broadcast("notes")
	for name, b := range map[string]*bufio.Reader{"link": link, "revoked": viewer} {
		if got := readSSEEvent(t, b); got != (sseEvent{name: "reload", data: "reload"}) {
			t.Fatalf("%s observed unexpected data activity: %+v", name, got)
		}
	}
}
