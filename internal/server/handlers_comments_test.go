package server

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/agentconn"
)

const notesComments = "/api/canvases/notes/comments"

func reviewGet[T any](t *testing.T, s *Server, c storageCaller, path string) T {
	t.Helper()
	r := c.do(t, s, "GET", path, "")
	mustStatus(t, path, r, 200)
	var out T
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func startReview(t *testing.T, s *Server, c storageCaller, path, body string) string {
	t.Helper()
	page := reviewGet[commentPage](t, s, c, path)
	b, _ := json.Marshal(commentInput{Body: body, Version: page.Version})
	r := c.do(t, s, "POST", path, string(b))
	mustStatus(t, "post", r, 201)
	var created struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(r.Body.Bytes(), &created) != nil || created.ID == "" {
		t.Fatal("missing message id")
	}
	return created.ID
}

func TestCommentAnchorLifecycle(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	version := reviewGet[commentPage](t, s, f.owner, notesComments).Version
	anchor := commentAnchor{Page: "pages/report?v.html", Selector: "body > main:nth-of-type(1) > h2:nth-of-type(2)"}
	write := func(in commentInput, want int) {
		t.Helper()
		b, _ := json.Marshal(in)
		mustStatus(t, "post anchor", f.owner.do(t, s, "POST", notesComments, string(b)), want)
	}
	for _, invalid := range []commentAnchor{
		{Page: "../report.html", Selector: anchor.Selector},
		{Page: "//example.test", Selector: anchor.Selector},
		{Page: `pages\report.html`, Selector: anchor.Selector},
		{Page: "pages/report\n.html", Selector: anchor.Selector},
		{Page: strings.Repeat("a", 1025), Selector: anchor.Selector},
		{Page: anchor.Page, Selector: "a[href]"},
		{Page: anchor.Page, Selector: "body > h2:nth-of-type(0)"},
		{Page: anchor.Page, Selector: "body" + strings.Repeat(" > div:nth-of-type(1)", 25)},
	} {
		write(commentInput{Version: version, Body: "Invalid", Anchor: &invalid}, 400)
	}
	write(commentInput{Version: version, Body: "Check this heading", Anchor: &anchor}, 201)
	page := reviewGet[commentPage](t, s, f.grantee, notesComments)
	if len(page.Threads) != 1 || page.Threads[0].Anchor == nil || *page.Threads[0].Anchor != anchor {
		t.Fatalf("viewer did not receive the saved anchor: %+v", page.Threads)
	}
	thread := page.Threads[0].ID
	write(commentInput{Version: version, ThreadID: thread, Body: "Cannot replace the anchor", Anchor: &anchor}, 400)
	write(commentInput{Version: version, ThreadID: thread, Body: "Reply to the original location"}, 201)
	mustStatus(t, "delete root", f.owner.do(t, s, "DELETE", notesComments+"/"+thread, ""), 204)
	mustStatus(t, "edit canvas", f.ownerToken.do(t, s, "PUT", "/api/canvases/notes/files/index.html", "new content"), 204)
	write(commentInput{Version: version, Body: "Cannot anchor to stale content", Anchor: &anchor}, 409)
	updated := reviewGet[commentPage](t, s, f.grantee, notesComments)
	got := updated.Threads[0]
	if updated.Version == version || got.Messages[0].Version != version || got.Anchor == nil || *got.Anchor != anchor {
		t.Fatal("editing or removing the root retargeted the thread")
	}
}

func TestCommentAudienceAndModeration(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	const private = "<img src=x> private feedback"
	root := startReview(t, s, f.owner, notesComments, private)
	for _, c := range []storageCaller{f.link, f.strangerWithLink, f.anon, f.stranger} {
		for _, method := range []string{"GET", "POST"} {
			rec := c.do(t, s, method, notesComments, `{"body":"hidden","version":"old"}`)
			if rec.Code < 400 || strings.Contains(rec.Body.String(), "private feedback") {
				t.Fatalf("%s %s got %d %s", c.name, method, rec.Code, rec.Body)
			}
		}
	}
	if rec := f.strangerWithLink.do(t, s, "GET", "/c/notes/", ""); rec.Code != 200 || strings.Contains(rec.Body.String(), `id="comments-toggle"`) {
		t.Fatal("link-only viewer should see just the canvas")
	}
	view := reviewGet[commentPage](t, s, f.grantee, notesComments)
	if view.CanComment || view.CanManage || len(view.Agents) != 0 || len(view.Threads) != 1 || view.Threads[0].Messages[0].Body != private || view.Threads[0].CanResolve {
		t.Fatal("wrong viewer access")
	}
	post := `{"version":"` + view.Version + `","body":"A reply","thread_id":"` + root + `"}`
	for _, c := range []storageCaller{f.grantee, f.granteeToken, f.granteeActor, f.groupMember} {
		mustStatus(t, c.name, c.do(t, s, "POST", notesComments, post), 403)
	}
	cross := f.owner
	cross.site = "cross-site"
	mustStatus(t, "cross origin", cross.do(t, s, "POST", notesComments, post), 403)
	const grants = "/api/canvases/notes/grants"
	mustStatus(t, "promote", f.owner.do(t, s, "POST", grants, `{"kind":"user","target":"bob@example.com","role":"commenter"}`), 200)
	bob := startReview(t, s, f.grantee, notesComments, "Bob's topic")
	bp := notesComments + "/" + bob
	mustStatus(t, "another author's topic", f.grantee.do(t, s, "POST", notesComments+"/"+root+"/resolve", ""), 403)
	mustStatus(t, "agent is not human author", f.granteeToken.do(t, s, "DELETE", bp, ""), 403)
	mustStatus(t, "own topic", f.grantee.do(t, s, "POST", bp+"/resolve", ""), 204)
	mustStatus(t, "own topic", f.grantee.do(t, s, "POST", bp+"/reopen", ""), 204)
	mustStatus(t, "reply", f.owner.do(t, s, "POST", notesComments, strings.Replace(post, root, bob, 1)), 201)
	mustStatus(t, "own root", f.grantee.do(t, s, "DELETE", bp, ""), 204)
	page := reviewGet[commentPage](t, s, f.grantee, notesComments)
	messages := page.Threads[1].Messages
	if len(messages) != 2 || messages[0].CanDelete || messages[0].Body == "Bob's topic" || messages[1].Body != "A reply" || messages[1].CanDelete {
		t.Fatal("deleting root removed another author's reply or left original content")
	}
	mustStatus(t, "moderation", f.owner.do(t, s, "DELETE", notesComments+"/"+messages[1].ID, ""), 204)
	s.hubCfg.beforeWriteLock = func([]string) {
		s.hubCfg.beforeWriteLock = nil
		mustStatus(t, "revoke", f.owner.do(t, s, "DELETE", grants+"/bob@example.com", ""), 204)
	}
	mustStatus(t, "revoked while waiting", f.grantee.do(t, s, "POST", notesComments, post), 404)
	if p := reviewGet[commentPage](t, s, f.owner, notesComments); len(p.Threads) != 1 || len(p.Threads[0].Messages) != 1 {
		t.Fatal("deleted topic or revoked reply survived")
	}
}

func TestCommentAgentPickerLabels(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	const duplicate = "proofreader"
	for range 2 {
		mintDevice(t, s, duplicate, "alice@example.com")
	}
	mustStatus(t, "grant Editor", f.owner.do(t, s, "POST", "/api/canvases/notes/grants",
		`{"kind":"user","target":"bob@example.com","role":"editor"}`), 200)
	collaborator := storageCaller{bearer: mintDevice(t, s, duplicate, "bob@example.com")}
	page := reviewGet[commentPage](t, s, collaborator, notesComments)
	body, err := json.Marshal(commentInput{Version: page.Version, Body: "I can review this.", OfferAssignment: true})
	if err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "offer collaborator's device", collaborator.do(t, s, "POST", notesComments, string(body)), 201)

	agents := reviewGet[commentPage](t, s, f.owner, notesComments).Agents
	if !slices.IsSortedFunc(agents, func(a, b commentAgent) int { return strings.Compare(a.Label, b.Label) }) {
		t.Fatalf("picker not sorted by label: %+v", agents)
	}
	tests := []struct {
		owner, device string
		count         int
		label         func(commentAgent) string
	}{
		{"alice@example.com", duplicate, 2, func(a commentAgent) string { return duplicate + " · " + a.ID[:8] }},
		{"alice@example.com", "alice-cli", 1, func(commentAgent) string { return "alice-cli" }},
		{"bob@example.com", duplicate, 1, func(commentAgent) string { return duplicate + " · bob@example.com" }},
	}
	for _, tt := range tests {
		t.Run(tt.owner+"/"+tt.device, func(t *testing.T) {
			prefix := tt.owner + " · Device: " + tt.device + " · "
			seen := map[string]bool{}
			for _, a := range agents {
				if !strings.HasPrefix(a.Name, prefix) {
					continue
				}
				if a.Name != prefix+a.ID[:8] || a.Label != tt.label(a) || seen[a.Label] {
					t.Fatalf("ambiguous picker label or changed full assignment name: %+v", a)
				}
				seen[a.Label] = true
			}
			if len(seen) != tt.count {
				t.Fatalf("found %d options for %s, want %d", len(seen), prefix, tt.count)
			}
		})
	}
}

func TestCommentInboxDeviceAndGrantRevocation(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	for _, c := range []storageCaller{f.owner, f.admin} {
		mustStatus(t, "not an agent", c.do(t, s, "GET", inboxPath, ""), 403)
	}
	var notesID string
	for _, id := range []string{"notes", "other"} {
		base := "/api/canvases/" + id
		mustStatus(t, "editor", f.owner.do(t, s, "POST", base+"/grants", `{"kind":"user","target":"bob@example.com","role":"editor"}`), map[string]int{"notes": 200, "other": 201}[id])
		path := base + "/comments"
		thread := startReview(t, s, f.owner, path, "Review "+id)
		if id == "notes" {
			notesID = thread
		}
		page := reviewGet[commentPage](t, s, f.grantee, path)
		if len(page.Agents) != 1 || !strings.Contains(page.Agents[0].Name, "bob-cli") {
			t.Fatal("expected just the editor's own device")
		}
		payload := `{"agent_id":"` + page.Agents[0].ID + `"}`
		assign := path + "/" + thread + "/assign"
		mustStatus(t, "no device inventory sharing", f.owner.do(t, s, "POST", assign, payload), 404)
		mustStatus(t, "browser only", f.granteeToken.do(t, s, "POST", assign, payload), 403)
		mustStatus(t, "assign", f.grantee.do(t, s, "POST", assign, payload), 204)
	}
	other := storageCaller{bearer: mintDevice(t, s, "bob-cli", "bob@example.com")}
	for _, c := range []storageCaller{other, f.ownerToken, f.granteeActor} {
		if p := reviewGet[inboxPage](t, s, c, inboxPath); len(p.Items) != 0 {
			t.Fatal("wrong connection got a delivery")
		}
	}
	inbox := func() []inboxItem { return reviewGet[inboxPage](t, s, f.granteeToken, inboxPath).Items }
	s.hubCfg.disabled = capabilityPolicy{{"comments", "notes"}: true}
	if filtered := inbox(); len(filtered) != 1 || filtered[0].CanvasID != "other" {
		t.Fatalf("disabled discussion leaked into inbox: %v", filtered)
	}
	s.hubCfg.disabled = nil
	items := inbox()
	if len(items) != 2 || items[0].ThreadID != notesID || items[1].CanvasID != "other" || items[0].Acknowledged {
		t.Fatalf("wrong inbox %+v", items)
	}
	path := notesComments + "/" + notesID
	ack := `{"delivery_id":"` + items[0].DeliveryID + `"}`
	mustStatus(t, "wrong device", other.do(t, s, "POST", path+"/ack", ack), 404)
	mustStatus(t, "acknowledge", f.granteeToken.do(t, s, "POST", path+"/ack", ack), 204)
	mustStatus(t, "resolve", f.granteeToken.do(t, s, "POST", path+"/resolve", ""), 204)
	if item := inbox()[0]; !item.Resolved || !item.Acknowledged {
		t.Fatal("ack and resolution lost")
	}
	mustStatus(t, "reopen", f.owner.do(t, s, "POST", path+"/reopen", ""), 204)
	mustStatus(t, "stale receipt", f.granteeToken.do(t, s, "POST", path+"/ack", ack), 409)
	mustStatus(t, "downgrade", f.owner.do(t, s, "POST", "/api/canvases/notes/grants", `{"kind":"user","target":"bob@example.com","role":"commenter"}`), 200)
	if p := inbox(); len(p) != 1 || p[0].CanvasID != "other" {
		t.Fatal("downgraded device retained inbox access")
	}
	mustStatus(t, "cannot acknowledge", f.granteeToken.do(t, s, "POST", path+"/ack", ack), 403)
	mustStatus(t, "logout", f.granteeToken.do(t, s, "POST", "/api/logout", ""), 204)
	if r := f.granteeToken.do(t, s, "GET", inboxPath, ""); r.Code < 400 || strings.Contains(r.Body.String(), "Review other") {
		t.Fatal("revoked device retained inbox access")
	}
}

func TestCommentInboxPagingAndConnectionRevocation(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	actor := f.ownerActor
	if p := reviewGet[inboxPage](t, s, actor, inboxPath); len(p.Items) != 0 {
		t.Fatal("nonempty inbox before assignment")
	}
	p := reviewGet[commentPage](t, s, f.owner, notesComments)
	var target string
	for _, a := range p.Agents {
		if strings.Contains(a.Name, "OAuth:") {
			target = a.ID
		}
	}
	if target == "" {
		t.Fatal("registered client missing")
	}
	for i := 0; i <= inboxPageSize; i++ {
		thread := startReview(t, s, f.owner, notesComments, fmt.Sprintf("Review %d", i))
		mustStatus(t, "assign", f.owner.do(t, s, "POST", notesComments+"/"+thread+"/assign", `{"agent_id":"`+target+`"}`), 204)
	}
	first := reviewGet[inboxPage](t, s, actor, inboxPath)
	if first.Next == "" || len(first.Items) != inboxPageSize {
		t.Fatal("missing continuation")
	}
	second := reviewGet[inboxPage](t, s, actor, inboxPath+"?after="+first.Next)
	if second.Next != "" || len(second.Items) != 1 || second.Items[0].ThreadID <= first.Items[len(first.Items)-1].ThreadID {
		t.Fatal("lost or duplicate delivery")
	}
	clientID := actor.headers[actorHeaderClientID]
	if ok, err := s.agents.Revoke(agentconn.RecordID("sub-alice", clientID), "sub-alice"); err != nil || !ok {
		t.Fatal("revoke", err)
	}
	mustStatus(t, "revoked OAuth", actor.do(t, s, "GET", inboxPath, ""), 403)
	for _, a := range reviewGet[commentPage](t, s, f.owner, notesComments).Agents {
		if a.ID == target {
			t.Fatal("revoked OAuth still offered")
		}
	}
}

func TestCommentVersionLifecycleAndFailures(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	const target = "/api/canvases/other/comments"
	startReview(t, s, f.owner, notesComments, "source")
	startReview(t, s, f.owner, target, "target")
	before := reviewGet[commentPage](t, s, f.owner, target)
	mustStatus(t, "overwrite", f.owner.do(t, s, "POST", "/api/canvases/notes/copy", `{"to":"other","overwrite":true}`), 200)
	p := reviewGet[commentPage](t, s, f.owner, target)
	if p.Version == before.Version || len(p.Threads) != 1 || p.Threads[0].Messages[0].Body != "target" || p.Threads[0].Messages[0].Version != before.Version {
		t.Fatal("overwrite copied source feedback or lost stale version")
	}
	mustStatus(t, "new copy", f.owner.do(t, s, "POST", "/api/canvases/notes/copy", `{"to":"fresh"}`), 200)
	if len(reviewGet[commentPage](t, s, f.owner, "/api/canvases/fresh/comments").Threads) != 0 {
		t.Fatal("copy leaked discussion")
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{invalid`, 400},
		{`{"body":" "}`, 400},
		{`{"body":"` + strings.Repeat("é", 4097) + `","version":"v"}`, 413},
		{strings.Repeat("x", 65537), 413},
		{`{"body":"outdated","version":"` + before.Version + `"}`, 409},
		{`{"body":"suggestion","version":"` + p.Version + `","suggested_label":"Draft\u200b"}`, 400},
	} {
		mustStatus(t, "bad post", f.owner.do(t, s, "POST", target, tc.body), tc.want)
	}
	mustStatus(t, "transfer", f.admin.do(t, s, "POST", "/api/canvases/other/transfer", `{"to":"carol@example.com"}`), 200)
	mustStatus(t, "old owner", f.owner.do(t, s, "GET", target, ""), 404)
	if p := reviewGet[commentPage](t, s, f.stranger, target); p.Threads[0].Messages[0].Body != "target" {
		t.Fatal("transfer lost feedback")
	}
	file := s.commentPath("other")
	if err := os.WriteFile(file, []byte("private malformed data"), 0600); err != nil {
		t.Fatal(err)
	}
	rec := f.stranger.do(t, s, "GET", target, "")
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "private") {
		t.Fatal("corrupt feedback not rejected privately")
	}
	mustStatus(t, "delete", f.stranger.do(t, s, "DELETE", "/api/canvases/other", ""), 204)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("discussion file survived deletion")
	}
	mustStatus(t, "recreate", f.ownerToken.do(t, s, "POST", "/api/canvases", `{"id":"other"}`), 201)
	if len(reviewGet[commentPage](t, s, f.owner, target).Threads) != 0 {
		t.Fatal("id reuse inherited discussion")
	}
}

func TestCommentReassignmentAndDisabledAccount(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	if len(reviewGet[inboxPage](t, s, f.ownerActor, inboxPath).Items) != 0 {
		t.Fatal("new connection inherited a delivery")
	}
	root := startReview(t, s, f.owner, notesComments, "Check me")
	path := notesComments + "/" + root
	agents := reviewGet[commentPage](t, s, f.owner, notesComments).Agents
	if len(agents) != 2 {
		t.Fatalf("expected a device and an OAuth client, got %d", len(agents))
	}
	for _, agent := range agents {
		mustStatus(t, "assign", f.owner.do(t, s, "POST", path+"/assign", `{"agent_id":"`+agent.ID+`"}`), 204)
		recipient, excluded := f.ownerActor, f.ownerToken
		if strings.Contains(agent.Name, "Device:") {
			recipient, excluded = excluded, recipient
		}
		if len(reviewGet[inboxPage](t, s, recipient, inboxPath).Items) != 1 || len(reviewGet[inboxPage](t, s, excluded, inboxPath).Items) != 0 {
			t.Fatal("delivery not exclusive after assignment")
		}
	}
	if _, ok, err := s.accounts.SetDisabled("sub-alice", true); err != nil || !ok {
		t.Fatal("disable", err)
	}
	for _, c := range []storageCaller{f.ownerActor, f.ownerToken, f.owner} {
		mustStatus(t, "disabled", c.do(t, s, "GET", notesComments, ""), 403)
		mustStatus(t, "disabled", c.do(t, s, "GET", inboxPath, ""), 403)
	}
}

func TestCommentRecoveryCanModerateButNotPost(t *testing.T) {
	f := newStorageFixture(t)
	root := startReview(t, f.s, f.owner, notesComments, "From a person")
	page := reviewGet[commentPage](t, f.s, f.admin, notesComments)
	if page.CanComment || !page.CanManage {
		t.Fatal("admin must be able to moderate but not author feedback")
	}
	for _, thread := range []string{"", root} {
		b, _ := json.Marshal(commentInput{Version: page.Version, ThreadID: thread, Body: "not a person"})
		rec := f.admin.do(t, f.s, "POST", notesComments, string(b))
		mustStatus(t, "recovery credential", rec, 403)
		if !strings.Contains(rec.Body.String(), "scrim login") {
			t.Fatal("missing sign-in hint")
		}
	}
	if p := reviewGet[commentPage](t, f.s, f.owner, notesComments); len(p.Threads) != 1 || len(p.Threads[0].Messages) != 1 {
		t.Fatal("admin feedback was published")
	}
	path := notesComments + "/" + root
	mustStatus(t, "moderate", f.admin.do(t, f.s, "POST", path+"/resolve", ""), 204)
	mustStatus(t, "reopen", f.admin.do(t, f.s, "POST", path+"/reopen", ""), 204)
	mustStatus(t, "remove", f.admin.do(t, f.s, "DELETE", path, ""), 204)
	open, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, open, "notes", "admin")
	startReview(t, open, f.admin, notesComments, "Open hub post")
}

func TestCommentInboxIsolatesBrokenDiscussion(t *testing.T) {
	f := newStorageFixture(t)
	startReview(t, f.s, f.owner, notesComments, "unavailable")
	const other = "/api/canvases/other/comments"
	root := startReview(t, f.s, f.owner, other, "deliver this")
	page := reviewGet[commentPage](t, f.s, f.owner, other)
	if len(page.Agents) != 1 {
		t.Fatal("expected the owner's device")
	}
	mustStatus(t, "assign", f.owner.do(t, f.s, "POST", other+"/"+root+"/assign", `{"agent_id":"`+page.Agents[0].ID+`"}`), 204)
	for _, data := range [][]byte{[]byte("malformed"), make([]byte, maxDiscussionBytes+1)} {
		if err := os.WriteFile(f.s.commentPath("notes"), data, 0600); err != nil {
			t.Fatal(err)
		}
		got := reviewGet[inboxPage](t, f.s, f.ownerToken, inboxPath)
		if !got.Partial || len(got.Items) != 1 || got.Items[0].ThreadID != root || got.Items[0].Preview != "deliver this" {
			t.Fatal("damaged discussion hid unrelated delivery or reported a complete inbox")
		}
		if p := reviewGet[inboxPage](t, f.s, f.granteeToken, inboxPath); p.Partial || len(p.Items) != 0 {
			t.Fatal("disclosed another editor's inbox failure")
		}
		mustStatus(t, "broken discussion", f.owner.do(t, f.s, "GET", notesComments, ""), 500)
	}
}

// TestCommentsOutliveARepost: replacing a posted file, by a post or by a push,
// keeps its discussion, and each comment keeps the version it was written on.
func TestCommentsOutliveARepost(t *testing.T) {
	for _, method := range []string{"PUT", "POST"} {
		t.Run(method, func(t *testing.T) {
			f := newStorageFixture(t)
			s, c := f.s, f.ownerToken
			const push, comments = "/api/push/posted", "/api/canvases/posted/comments"
			archive := func(name, content string) string { return string(postArchive(t, name, content)) }
			mustStatus(t, "first post", c.do(t, s, "PUT", push, archive("main.go", "package one\n")), 201)
			open := startReview(t, s, c, comments, "Rename the package")
			done := startReview(t, s, c, comments, "Settled")
			mustStatus(t, "resolve", c.do(t, s, "POST", comments+"/"+done+"/resolve", ""), 204)
			before := reviewGet[commentPage](t, s, c, comments)

			// A refused post changes neither the discussion nor the version.
			mustStatus(t, "another file", c.do(t, s, "PUT", push, archive("other.go", "package other\n")), 409)
			if after := reviewGet[commentPage](t, s, c, comments); !reflect.DeepEqual(after, before) {
				t.Fatalf("a refused post changed the discussion: %+v, was %+v", after, before)
			}

			mustStatus(t, "repost", c.do(t, s, method, push, archive("main.go", "package two\n")), 200)
			after := reviewGet[commentPage](t, s, c, comments)
			if !reflect.DeepEqual(after.Threads, before.Threads) {
				t.Fatalf("threads after a repost: %+v, were %+v", after.Threads, before.Threads)
			}
			if after.Version == before.Version || after.Threads[0].Messages[0].Version != before.Version {
				t.Fatalf("version %q after %q, comment on %q", after.Version, before.Version, after.Threads[0].Messages[0].Version)
			}
			reply := func(version string) string {
				b, _ := json.Marshal(commentInput{Body: "Done", Version: version, ThreadID: open})
				return string(b)
			}
			mustStatus(t, "reply on the old version", c.do(t, s, "POST", comments, reply(before.Version)), 409)
			mustStatus(t, "reply on the new version", c.do(t, s, "POST", comments, reply(after.Version)), 201)
		})
	}
}
