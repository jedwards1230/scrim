package server

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/principal"
)

// TestCanvasListHidesSharingLikeGrants: the list names a canvas's owner and
// sharing exactly to those /grants would tell.
func TestCanvasListHidesSharingLikeGrants(t *testing.T) {
	h := newAccountsAccess(t, namedGrants)
	h.reset(t)
	if err := canvas.AddGrant(h.s.metaDir, "doc", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}
	told := map[bool]int{}
	for row, caller := range h.callers {
		cred := caller.creds[0]
		rec := cred.do(t, h.s, http.MethodGet, "/api/canvases", "")
		if rec.Code != http.StatusOK {
			continue
		}
		var list []apiclient.CanvasResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		for _, c := range list {
			if c.ID != "doc" {
				continue
			}
			may := cred.do(t, h.s, http.MethodGet, "/api/canvases/doc/grants", "").Code == http.StatusOK
			told[may]++
			if got := c.Owner != "" && len(c.Grants) > 0; got != may {
				t.Errorf("%s: list names the sharing = %v, /grants does = %v", row, got, may)
			}
			if c.Visibility == nil || !c.Visibility.Enforced {
				t.Errorf("%s: visibility = %+v, want it to say the hub enforces it", row, c.Visibility)
			} else if !may && (strings.Contains(c.Visibility.Summary, "@") || len(c.Visibility.GrantKinds) > 0) {
				t.Errorf("%s: visibility tells the sharing: %+v", row, c.Visibility)
			}
		}
	}
	if told[true] == 0 || told[false] == 0 {
		t.Errorf("callers told and not told = %v, want some of each", told)
	}
}

func TestPrincipalsTellNoGroupsAndNoTypedAddresses(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	for _, p := range []struct{ email, source string }{
		{"alice@example.com", principal.SourceLogin},
		{"bob@example.com", principal.SourceLogin},
		{"typed@example.com", principal.SourceGrantTarget},
		{"later@example.com", principal.SourceGrantTarget},
		{"later@example.com", principal.SourceLogin},
	} {
		if err := s.principals.Observe(p.email, "", []string{"eng"}, p.source); err != nil {
			t.Fatal(err)
		}
	}
	var got []principalSuggestion
	if err := json.Unmarshal(getAs(t, s, "/api/principals", alice, "").Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, p := range got {
		seen[p.Email] = len(p.GroupsSeen)
	}
	want := map[string]int{"alice@example.com": 1, "bob@example.com": 0, "later@example.com": 0}
	if len(seen) != len(want) {
		t.Errorf("suggested %v, want %v", seen, want)
	}
	for email, groups := range want {
		if n, ok := seen[email]; !ok || n != groups {
			t.Errorf("%s: suggested = %v with %d groups, want %d", email, ok, n, groups)
		}
	}
}

// TestStreamEndsWithAccess: an open event stream is worth no more than a new
// request would be.
func TestStreamEndsWithAccess(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, s *Server){
		"unshared": func(t *testing.T, s *Server) {
			if _, err := canvas.RemoveGrant(s.metaDir, "c", func(canvas.Grant) bool { return true }); err != nil {
				t.Fatal(err)
			}
		},
		"signed out": func(t *testing.T, s *Server) {
			recs, err := s.sessions.List("sub-bob")
			if err != nil || len(recs) == 0 {
				t.Fatalf("bob's sessions: %v (%d)", err, len(recs))
			}
			for _, r := range recs {
				if _, err := s.sessions.Revoke(r.ID, "sub-bob"); err != nil {
					t.Fatal(err)
				}
			}
		},
		"account disabled": func(t *testing.T, s *Server) { setDisabled(t, s, "sub-bob", true) },
	} {
		t.Run(name, func(t *testing.T) {
			s, auth, idp := newOIDCHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
				t.Fatal(err)
			}
			bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
			srv := httptest.NewServer(s.routes())
			defer srv.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/c/c/__events", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.AddCookie(bob)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close() //nolint:errcheck // test
			br := bufio.NewReader(resp.Body)
			readSSEEvent(t, br) // state
			readSSEEvent(t, br) // updated
			s.hub.broadcast("c")
			readSSEEvent(t, br) // reload
			if ev := readSSEEvent(t, br); ev.name != "state" {
				t.Fatalf("with access, a reload is followed by %q, want state", ev.name)
			}
			readSSEEvent(t, br) // updated

			end(t, s)
			s.hub.broadcast("c")
			if ev := readSSEEvent(t, br); ev.name != "reload" {
				t.Errorf("last event = %q, want a reload", ev.name)
			}
			if line, err := br.ReadString('\n'); err == nil {
				t.Errorf("the stream went on: %q", line)
			}
		})
	}
}

// TestWriteStopsWithItsCredential: a request that is under way when its
// credential is revoked changes nothing.
func TestWriteStopsWithItsCredential(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "c", "alice@example.com")
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	raw, dev, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	s.hubCfg.beforeWriteLock = func([]string) {
		if _, err := s.devices.Revoke(dev.ID, "alice@example.com"); err != nil {
			t.Error(err)
		}
	}
	rec := apiRequest(t, s, http.MethodPut, "/api/canvases/c/files/index.html", apiCreds{bearer: raw}, "late")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("write = %d (%s), want 401", rec.Code, rec.Body)
	}
	if got := readIndex(t, s, "c"); got == "late" {
		t.Error("the write landed after its device was revoked")
	}
}

// Comments take the canvas lock without lockForWrite, and check the credential
// again on their own.
func TestCommentStopsWithItsCredential(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	root := startReview(t, s, f.owner, notesComments, "first")
	version := reviewGet[commentPage](t, s, f.owner, notesComments).Version
	for name, tc := range map[string]struct{ method, path, body string }{
		"post":    {"POST", notesComments, `{"body":"late","version":"` + version + `"}`},
		"reply":   {"POST", notesComments, `{"body":"late","version":"` + version + `","thread_id":"` + root + `"}`},
		"resolve": {"POST", notesComments + "/" + root + "/resolve", ""},
		"delete":  {"DELETE", notesComments + "/" + root, ""},
	} {
		t.Run(name, func(t *testing.T) {
			raw, dev, err := s.devices.Mint(name, "alice@example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			s.hubCfg.beforeWriteLock = func([]string) {
				s.hubCfg.beforeWriteLock = nil
				if ok, err := s.devices.Revoke(dev.ID, "alice@example.com"); err != nil || !ok {
					t.Errorf("revoke = %v, %v", ok, err)
				}
			}
			rec := storageCaller{bearer: raw}.do(t, s, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s = %d (%s), want 403", name, rec.Code, rec.Body)
			}
			if s.hubCfg.beforeWriteLock != nil {
				t.Error("the request never reached the lock")
			}
		})
	}
	page := reviewGet[commentPage](t, s, f.owner, notesComments)
	if len(page.Threads) != 1 || page.Threads[0].Resolved || len(page.Threads[0].Messages) != 1 || page.Threads[0].Messages[0].Body != "first" {
		t.Errorf("a revoked device changed the comments: %+v", page.Threads)
	}
}

func TestSameOwnerGoesByAccount(t *testing.T) {
	for _, tc := range []struct {
		a, b canvas.Ref
		want bool
	}{
		{canvas.Ref{Subject: "1", Address: "a@x"}, canvas.Ref{Subject: "1", Address: "new@x"}, true},
		{canvas.Ref{Subject: "1", Address: "a@x"}, canvas.Ref{Subject: "2", Address: "a@x"}, false},
		{canvas.Ref{Subject: "1", Address: "a@x"}, canvas.Ref{Address: "a@x"}, true},
		{canvas.Ref{}, canvas.Ref{Address: adminLabel}, true},
	} {
		if got := sameOwner(tc.a, tc.b); got != tc.want {
			t.Errorf("sameOwner(%+v, %+v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
