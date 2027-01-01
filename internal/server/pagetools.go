package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/toolconn"
)

// Page tools: a canvas that uses tool servers as whoever is looking at it.
// The page lists the tools in its scrim.json, the person allows it in the shell,
// and the hub makes each call with that person's own
// login (toolconns.go). handlers_pagetools.go has the routes and
// pagetools_block.go what keeps the page from passing on what it read.

const (
	// canvasConfigFile is where a canvas lists its tools:
	// {"tools": {"server": ["tool"]}}.
	canvasConfigFile = "scrim.json"
	// maxCanvasConfig caps what is read of it.
	maxCanvasConfig = 64 << 10
	// pageToolsFile holds everybody's approvals, under the hub's meta directory.
	// A canvas's own record there is <id>.json, and no id has a dot in it.
	pageToolsFile        = "page.tools.json"
	pageToolsFileVersion = 1
	pageToolsFlushEvery  = 30 * time.Second
)

// toolList is tools by server.
type toolList map[string][]string

func (l toolList) has(server, tool string) bool { return slices.Contains(l[server], tool) }

// pageApproval is one person's leave for one canvas to use some tools. It lasts
// until the canvas wants another tool, or one of these becomes something else.
type pageApproval struct {
	Subject string `json:"subject"`
	Canvas  string `json:"canvas"`
	// Content is the canvas's contentMark, Owner its ownerMark. An edit by someone
	// the person trusts carries the content along (keepsApprovals).
	Content string `json:"content"`
	Owner   string `json:"owner"`
	// Writes are those of Tools that don't only read.
	Tools  toolList `json:"tools"`
	Writes toolList `json:"writes,omitempty"`
	// Servers are the addresses, and Stamps name the viewer's connectors
	// (toolconn.Offer's Consent). How a tool is set isn't part of this.
	Servers map[string]string `json:"servers"`
	Stamps  map[string]string `json:"stamps,omitempty"`
	At      time.Time         `json:"approved_at"`

	rev uint64 // pageToolStore's when it was given
}

// sameAs reports whether a and b allow the same.
func (a pageApproval) sameAs(b pageApproval) bool {
	return a.Subject == b.Subject && a.Canvas == b.Canvas && a.Content == b.Content && a.Owner == b.Owner &&
		maps.EqualFunc(a.Tools, b.Tools, slices.Equal[[]string]) && maps.EqualFunc(a.Writes, b.Writes, slices.Equal[[]string]) &&
		maps.Equal(a.Servers, b.Servers) && maps.Equal(a.Stamps, b.Stamps)
}

// pageToolStore keeps the approvals, and the canvases that anybody ever approved.
// Those stay blocked for good: a page can leave what it read where a later
// version of it finds it, so taking the tools out of scrim.json must not take
// the block away. The mark belongs to the ID, so deleting the canvas doesn't end
// it either.
type pageToolStore struct {
	path string
	// writing is held through a save. mu never is, since every request for a
	// frame's files takes it.
	writing sync.Mutex

	mu        sync.Mutex
	blocked   map[string]bool
	approvals map[[2]string]pageApproval // by subject and canvas
	// rev counts the changes to those two, and saved is the last one on disk.
	rev, saved uint64
	// err is set when the file exists but can't be used. Every canvas is blocked
	// then, nobody has approved anything, and nothing is written over it.
	err error
	// calls are the calls under way, for whoever ends an approval. One counts
	// until its answer has gone out, because the hub holds the answer until then.
	calls         map[*pageCall]struct{}
	confirmations pageToolConfirmations
}

// pageCall is one call under way.
type pageCall struct {
	subject, canvas string
	cancel          context.CancelCauseFunc
}

type pageToolFile struct {
	Version   int            `json:"version"`
	Blocked   []string       `json:"blocked"`
	Approvals []pageApproval `json:"approvals"`
}

func openPageTools(metaDir string) *pageToolStore {
	p := &pageToolStore{
		path:    filepath.Join(metaDir, pageToolsFile),
		blocked: map[string]bool{}, approvals: map[[2]string]pageApproval{}, calls: map[*pageCall]struct{}{},
	}
	data, err := os.ReadFile(p.path)
	if errors.Is(err, fs.ErrNotExist) {
		return p
	}
	if err != nil {
		p.err = errors.New("page tools: the file cannot be read")
		return p
	}
	var file pageToolFile
	// Without its lists, the file has lost which canvases were blocked.
	bad := json.Unmarshal(data, &file) != nil || file.Version != pageToolsFileVersion || file.Blocked == nil || file.Approvals == nil ||
		slices.Contains(file.Blocked, "") || slices.ContainsFunc(file.Approvals, func(a pageApproval) bool { return a.Subject == "" || a.Canvas == "" })
	if bad {
		p.err = errors.New("page tools: the file is corrupt or from another version of scrim")
		return p
	}
	for _, id := range file.Blocked {
		p.blocked[id] = true
	}
	for _, a := range file.Approvals {
		p.approvals[[2]string{a.Subject, a.Canvas}], p.blocked[a.Canvas] = a, true
	}
	return p
}

// Err is why the file can't be used, or nil.
func (p *pageToolStore) Err() error { return p.err } // set once, at the start

func (p *pageToolStore) isBlocked(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err != nil || p.blocked[id]
}

// approval is subject's approval of canvas id. One that isn't on disk yet, and
// the canvas's block with it, is none.
func (p *pageToolStore) approval(subject, id string) (pageApproval, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.approvals[[2]string{subject, id}]
	return a, ok && a.rev <= p.saved
}

// approvedCanvases are the canvases subject has an approval of.
func (p *pageToolStore) approvedCanvases(subject string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	for key := range p.approvals {
		if key[0] == subject {
			ids = append(ids, key[1])
		}
	}
	return ids
}

// canvases are those that anybody has an approval of.
func (p *pageToolStore) canvases() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	for key := range p.approvals {
		ids = append(ids, key[1])
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// holding are those whose approval of canvas id is for this content.
func (p *pageToolStore) holding(id, content string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var subjects []string
	for key, a := range p.approvals {
		if key[1] == id && a.Content == content && a.rev <= p.saved {
			subjects = append(subjects, key[0])
		}
	}
	return subjects
}

// subjects are those with an approval of canvas id or a call from it.
func (p *pageToolStore) subjects(id string) map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	all := map[string]bool{}
	for key := range p.approvals {
		if key[1] == id {
			all[key[0]] = true
		}
	}
	for c := range p.calls {
		if c.canvas == id {
			all[c.subject] = true
		}
	}
	return all
}

// approve saves a, and with it that the canvas stays blocked. Approving the same
// again writes nothing.
func (p *pageToolStore) approve(a pageApproval) error {
	if p.err != nil {
		return p.err
	}
	key := [2]string{a.Subject, a.Canvas}
	p.mu.Lock()
	if had, ok := p.approvals[key]; ok && had.sameAs(a) {
		a = had
	} else {
		p.rev++
		a.rev = p.rev
		p.approvals[key], p.blocked[a.Canvas] = a, true
	}
	p.mu.Unlock()
	err := p.save(a.rev)
	if err != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.approvals[key].rev == a.rev {
			delete(p.approvals, key)
			p.rev++
		}
		// The mark stays: the file may have changed all the same.
	}
	return err
}

// block marks canvas id for good, and has that on disk when it returns nil. It
// isn't needed while the store can't be read, when every canvas is blocked.
func (p *pageToolStore) block(id string) error {
	if p.err != nil {
		return nil
	}
	p.mu.Lock()
	if !p.blocked[id] {
		p.blocked[id] = true
		p.rev++
	}
	rev := p.rev
	p.mu.Unlock()
	return p.save(rev)
}

// carry has an approval name other content, if there still is one. That isn't
// worth a save of its own: without it, the person is asked again after a
// restart.
func (p *pageToolStore) carry(subject, id, content string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := [2]string{subject, id}
	if a, ok := p.approvals[key]; ok {
		a.Content = content
		p.approvals[key] = a
		p.rev++
	}
}

// stopCalls cancels matching calls without changing their approvals. Caller holds mu.
func (p *pageToolStore) stopCalls(match func(subject, canvas string) bool, cause error) {
	for c := range p.calls {
		if match(c.subject, c.canvas) {
			c.cancel(cause)
		}
	}
}

// end removes the approvals that match picks and stops the calls under them. It
// counts at once. With an error it isn't on disk, where flush tries again.
func (p *pageToolStore) end(match func(subject, canvas string) bool) error {
	p.mu.Lock()
	p.stopCalls(match, toolconn.ErrEnded)
	for key := range p.approvals {
		if match(key[0], key[1]) {
			delete(p.approvals, key)
			p.rev++
		}
	}
	rev := p.rev
	p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	return p.save(rev)
}

// flush saves what isn't yet.
func (p *pageToolStore) flush() error {
	p.mu.Lock()
	rev := p.rev
	p.mu.Unlock()
	return p.save(rev)
}

// save returns once change rev is on disk. Whoever waited for another's save
// often finds its own change in it.
func (p *pageToolStore) save(rev uint64) error {
	p.writing.Lock()
	defer p.writing.Unlock()
	p.mu.Lock()
	if p.saved >= rev {
		p.mu.Unlock()
		return nil
	}
	rev = p.rev
	file := pageToolFile{Version: pageToolsFileVersion, Blocked: []string{}, Approvals: []pageApproval{}}
	for id := range p.blocked {
		file.Blocked = append(file.Blocked, id)
	}
	for _, a := range p.approvals {
		file.Approvals = append(file.Approvals, a)
	}
	p.mu.Unlock()

	slices.Sort(file.Blocked)
	slices.SortFunc(file.Approvals, func(a, b pageApproval) int {
		return cmp.Or(strings.Compare(a.Canvas, b.Canvas), strings.Compare(a.Subject, b.Subject))
	})
	data, err := json.Marshal(file)
	if err == nil {
		err = writePrivateMetadata(p.path, data)
	}
	if err != nil {
		return fmt.Errorf("saving page tool approvals: %w", fsCause(err))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.saved = rev
	return nil
}

// run saves what an earlier save couldn't, or left for later, until ctx ends and
// once more then.
func (p *pageToolStore) run(ctx context.Context) {
	tick := time.NewTicker(pageToolsFlushEvery)
	defer tick.Stop()
	for done := false; !done; {
		select {
		case <-tick.C:
		case <-ctx.Done():
			done = true
		}
		if err := p.flush(); err != nil {
			logging.Error(logging.CategoryConfig, err)
		}
	}
}

// begin lists a call under way, for end to stop, unless there are too many: from
// this canvas for this person, for this person, or for everybody. The caller
// checks that the call is allowed after this and not before, so end misses none.
func (p *pageToolStore) begin(c *pageCall) (finish func(), ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	page, person := 0, 0
	for other := range p.calls {
		if other.subject == c.subject {
			person++
			if other.canvas == c.canvas {
				page++
			}
		}
	}
	if page >= maxPageToolCalls || person >= maxPersonToolCalls || len(p.calls) >= maxHubToolCalls {
		return nil, false
	}
	p.calls[c] = struct{}{}
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.calls, c)
	}, true
}

// pageToolsChanged stops requests from the old revision. The caller holds the
// canvas lock and can still carry a compatible approval to the new revision.
func (s *Server) pageToolsChanged(id string) {
	if p := s.pageTools; p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.stopCalls(ofCanvas(id), errPageChanged)
	}
}

// endPageTools ends the approvals that match picks.
func (s *Server) endPageTools(match func(subject, canvas string) bool) {
	if s.pageTools == nil || s.pageTools.Err() != nil { // nobody has any then
		return
	}
	if err := s.pageTools.end(match); err != nil {
		logging.Error(logging.CategoryConfig, err)
	}
}

// ofCanvas picks everybody's approval of canvas id.
func ofCanvas(id string) func(subject, canvas string) bool {
	return func(_, canvas string) bool { return canvas == id }
}

// declaredTools is what canvas id's scrim.json lists. A file that isn't what it
// should be lists nothing.
func (s *Server) declaredTools(id string) toolList {
	path := filepath.Join(canvas.Dir(s.canvasesDir, id), canvasConfigFile)
	// Not through a link, which can lead out of the canvas, and not from a pipe.
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // a fixed name in a validated canvas's directory
	if err != nil {
		return nil
	}
	defer f.Close() //nolint:errcheck // read-only handle, close error not actionable
	data, err := io.ReadAll(io.LimitReader(f, maxCanvasConfig+1))
	if err != nil || len(data) > maxCanvasConfig {
		return nil
	}
	var config struct {
		Tools toolList `json:"tools"`
	}
	if json.Unmarshal(data, &config) != nil {
		return nil
	}
	for server, tools := range config.Tools {
		if len(tools) == 0 {
			delete(config.Tools, server)
		}
	}
	return config.Tools
}

// offered intersects the declaration with the tools this viewer has and doesn't
// block.
// Never look up a name in another account's catalog, even to explain an absence.
func (s *Server) offered(subject string, declared toolList, st *pageToolState) {
	st.tools, st.confirm, st.writes, st.servers = toolList{}, toolList{}, toolList{}, map[string]string{}
	st.stamps, st.policies = map[string]string{}, map[string]string{}
	if len(declared) == 0 {
		return
	}
	for _, offer := range s.tools.Available(subject) {
		name := offer.Server.Name
		if len(declared[name]) == 0 {
			continue
		}
		for _, tool := range offer.Tools {
			if tool.Mode == toolconn.ModeBlock || !declared.has(name, tool.Name) {
				continue
			}
			st.tools[name] = append(st.tools[name], tool.Name)
			if tool.Mode == toolconn.ModeAsk {
				st.confirm[name] = append(st.confirm[name], tool.Name)
			}
			if tool.Writes() {
				st.writes[name] = append(st.writes[name], tool.Name)
			}
		}
		if tools := st.tools[name]; len(tools) > 0 {
			slices.Sort(tools)
			st.tools[name], st.servers[name] = slices.Compact(tools), offer.Server.URL
			st.stamps[name], st.policies[name] = offer.Consent, offer.Stamp
		}
	}
	for name, tools := range declared {
		if slices.ContainsFunc(tools, func(tool string) bool { return !st.tools.has(name, tool) }) {
			st.catalogSetup = true
			break
		}
	}
}

// blocks reports whether canvas id gets the block (pagetools_block.go): its page
// lists tools on a hub that has some, somebody once approved it, or that can't
// be told.
func (s *Server) blocks(id string) bool {
	if s.pageTools == nil {
		return false
	}
	return s.pageTools.isBlocked(id) || (s.tools != nil && len(s.declaredTools(id)) > 0)
}

// contentMark names canvas id's files as they are now: the version every change
// through the hub gives them, and what the disk says about each, since a file
// edited there changes no version. The caller holds the canvas's lock.
func (s *Server) contentMark(id string) (string, error) {
	version, err := s.canvasVersion(id)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%q\n", version)
	// A canvas may be a link to a directory elsewhere, and WalkDir follows none.
	root, err := filepath.EvalSymlinks(canvas.Dir(s.canvasesDir, id))
	if err != nil {
		return "", err
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		_, _ = fmt.Fprintf(h, "%q %d %d\n", rel, fi.Size(), fi.ModTime().UnixNano())
		return err
	})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)), nil
}

func ownerMark(owner canvas.Ref) string {
	if owner.Subject != "" {
		return "sub:" + owner.Subject
	}
	return "address:" + strings.ToLower(owner.Address)
}

// pageToolState is how a canvas and one person's tools are at one moment.
type pageToolState struct {
	owner        canvas.Ref
	tools        toolList
	confirm      toolList          // those of tools that ask before each call
	writes       toolList          // those of tools that don't only read
	servers      map[string]string // by name, the address of each in tools
	stamps       map[string]string // by name, which of the viewer's connectors it is
	policies     map[string]string // by name, the same with their settings now
	content      string
	catalogSetup bool // the declaration also names tools that are not currently offered
	// distrust is why the page may not read these tools as this person, or nil.
	distrust *pageDistrust
	// ownOnly is set when it may as its owner, but as nobody else it is shared
	// with: they are its author, and not a trusted one.
	ownOnly bool
}

// approval is what subject allows by saying yes to canvas id in this state.
func (st pageToolState) approval(subject, id string) pageApproval {
	return pageApproval{Subject: subject, Canvas: id, Content: st.content, Owner: ownerMark(st.owner), Tools: st.tools, Writes: st.writes, Servers: st.servers, Stamps: st.stamps}
}

// approvedBy reports whether a covers this state: the same content and owner, and
// no tool that the person didn't allow as what it is now. A page that wants fewer
// tools than it did, or whose tools are partly gone or blocked, needs no new leave.
func (st pageToolState) approvedBy(a pageApproval) bool {
	if len(st.tools) == 0 || a.Content != st.content || a.Owner != ownerMark(st.owner) {
		return false
	}
	for server, tools := range st.tools {
		if a.Servers[server] != st.servers[server] || a.Stamps[server] != st.stamps[server] {
			return false
		}
		for _, tool := range tools {
			if !a.Tools.has(server, tool) || a.Writes.has(server, tool) != st.writes.has(server, tool) {
				return false
			}
		}
	}
	return true
}

// question names the state in one string, so that a person's answer counts for
// what they were shown and nothing newer. It names the person too: a tab may be
// left open when somebody else signs in.
func (st pageToolState) question(subject string) string {
	data, _ := json.Marshal([]any{subject, st.content, ownerMark(st.owner), st.tools, st.writes, st.confirm, st.servers, st.stamps}) // strings only: can't fail
	sum := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// keepsApprovals are the people whose approval lasts through the change r is
// about to make to canvas id: everyone's that holds now. Whoever makes it, their
// device or agent is known then as the one who wrote it, so reconcilePageTools
// ends the approval of everyone who has no reason to trust them. The admin token
// is nobody, and a copy or a revert brings in files that may be anybody's.
func (s *Server) keepsApprovals(r *http.Request, id, operation string) []string {
	if s.pageTools == nil || s.tools == nil || operation == "copy" || operation == "revert" {
		return nil
	}
	if who, ok := s.reviewer(r); !ok || who.claims.Admin || who.claims.Account == "" {
		return nil
	}
	content, err := s.contentMark(id)
	if err != nil {
		return nil
	}
	return s.pageTools.holding(id, content)
}

// carryApprovals has subjects' approvals name the content that a change just
// made. A new tool or another owner still shows against them.
func (s *Server) carryApprovals(id string, subjects []string) {
	if len(subjects) == 0 {
		return
	}
	content, err := s.contentMark(id)
	if err != nil { // no content fits none, so they are asked again
		logging.Error(logging.CategoryConfig, fmt.Errorf("keeping a page tool approval: %w", fsCause(err)))
	}
	for _, subject := range subjects {
		s.pageTools.carry(subject, id, content)
	}
}

// reconcilePageTools ends the approvals and calls of everyone as whom canvas id's
// page may no longer read tools (mayReadTools). Unlike stored data, an approval
// ends too when that can't be told. The caller holds the canvas's lock.
func (s *Server) reconcilePageTools(id string) {
	if s.pageTools == nil || len(s.pageTools.subjects(id)) == 0 {
		return
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	s.endLostAccess(id, func(subject string) bool {
		rec, ok, lookupErr := s.accounts.Lookup(subject)
		if err != nil || lookupErr != nil || !ok {
			return true
		}
		c := s.withAccount(identity.Claims{Subject: rec.Subject, Email: rec.Email, Groups: rec.Groups}, rec.Subject)
		return !s.mayReadTools(id, c, ownerOrAdmin(owner), grants)
	})
}

// endLostAccess ends canvas id's approvals and calls of those who lost their
// access. It asks that without the lock on the approvals, since the account store
// may be writing to disk and every request for a frame's files takes that lock.
// Whoever comes in between is checked by itself: a call after begin, and an
// approval under the canvas's lock.
func (s *Server) endLostAccess(id string, lost func(subject string) bool) {
	subjects := s.pageTools.subjects(id)
	maps.DeleteFunc(subjects, func(subject string, _ bool) bool { return !lost(subject) })
	if len(subjects) > 0 {
		s.endPageTools(func(subject, canvas string) bool { return canvas == id && subjects[subject] })
	}
}

// reconcileSignIn is for the groups and addresses that subject's sign-in just
// brought: what they can no longer view with them loses their approval.
func (s *Server) reconcileSignIn(subject string) {
	for _, id := range s.pageTools.approvedCanvases(subject) {
		func() {
			defer s.lockCanvas(id)()
			s.reconcilePageTools(id)
		}()
	}
}
