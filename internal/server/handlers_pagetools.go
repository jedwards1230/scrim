package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/toolconn"
)

// The hub API behind the shell's scrim.use("tools") bridge (pagetools.go).
//
//	GET    /api/canvases/{id}/tools                   what the page asks for, and how far it got
//	POST   /api/canvases/{id}/tools/approval          allow it
//	DELETE /api/canvases/{id}/tools/approval          stop allowing it
//	POST   /api/canvases/{id}/tools/{server}/{tool}   one call
//
// Like tool connections, all of it is for a person's own browser session and
// nothing else (admitToolConn). The shell calls it, never the page.

const (
	pageToolsSegment = "tools"

	// maxPageToolArgs caps a call's arguments. The rest of its body is small.
	maxPageToolArgs = 64 << 10

	// How many calls may be under way: a person's from one canvas, a person's
	// from all of them, and everybody's. Each can hold an answer in memory.
	maxPageToolCalls   = 6
	maxPersonToolCalls = 12
	maxHubToolCalls    = 64

	// How many calls a person may start from one canvas and from all of them,
	// and how often they may allow or withdraw.
	pageToolBurst    = 120
	pageToolPerSec   = 2
	personToolBurst  = 240
	personToolPerSec = 4
	toolAnswerBurst  = 30
	toolAnswerPerSec = 0.5
	// How often a person's tabs may look up where they stand.
	toolStateBurst  = 120
	toolStatePerSec = 2

	// maxAnswerTime is how long one answer may take to go out, however steadily.
	maxAnswerTime = 5 * time.Minute
)

// pageToolLimits are the rates above, and maxAnswerTime.
type pageToolLimits struct {
	page, person, answers, states *rateLimiter
	answerTime                    time.Duration
}

func newPageToolLimits() pageToolLimits {
	return pageToolLimits{
		page:    newRateLimiter(pageToolBurst, pageToolPerSec, storageLimiterKeys),
		person:  newRateLimiter(personToolBurst, personToolPerSec, storageLimiterKeys),
		answers: newRateLimiter(toolAnswerBurst, toolAnswerPerSec, storageLimiterKeys),
		states:  newRateLimiter(toolStateBurst, toolStatePerSec, storageLimiterKeys),

		answerTime: maxAnswerTime,
	}
}

// overRate answers 429 with msg if key has used up its share of l.
func overRate(w http.ResponseWriter, l *rateLimiter, key, msg string) bool {
	wait, ok := l.allow(key)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		storageError(w, http.StatusTooManyRequests, "rate_limited", msg)
	}
	return !ok
}

func (s *Server) registerPageTools(mux *http.ServeMux) {
	base := "/api/canvases/{id}/" + pageToolsSegment
	for route, handle := range map[string]func(http.ResponseWriter, *http.Request, string, identity.Claims){
		"GET " + base:                       s.handlePageTools,
		"POST " + base + "/approval":        s.handleApprovePageTools,
		"DELETE " + base + "/approval":      s.handleWithdrawPageTools,
		"POST " + base + "/{server}/{tool}": s.handlePageToolCall,
	} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			storageHeaders(w)
			id := r.PathValue("id")
			// First of all: locks and limiters remember the ids they are given.
			if canvas.ValidateID(id) != nil {
				writePageToolError(w, errPageGone)
				return
			}
			handle(w, r, id, claimsFrom(r.Context()))
		})
	}
}

// isPageToolPath reports whether path is one of the routes above.
func isPageToolPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/canvases/")
	if !ok {
		return false
	}
	_, rest, ok = strings.Cut(rest, "/")
	return ok && (rest == pageToolsSegment || strings.HasPrefix(rest, pageToolsSegment+"/"))
}

// pageToolRefusal is why a page doesn't get what it asked for. code is part of
// the page API.
type pageToolRefusal struct {
	status    int
	code, msg string
}

func (e *pageToolRefusal) Error() string { return e.msg }

var (
	errPageGone      = &pageToolRefusal{http.StatusNotFound, "not_found", "canvas not found"}
	errPageChanged   = &pageToolRefusal{http.StatusConflict, "changed", "the page changed: load it again"}
	errPageApprove   = &pageToolRefusal{http.StatusForbidden, "approve", "you haven't allowed this page to read this"}
	errPageTool      = &pageToolRefusal{http.StatusForbidden, "not_listed", "the page's scrim.json, or the hub, doesn't list this tool"}
	errPageConfirm   = &pageToolRefusal{http.StatusForbidden, "declined", "this action was not confirmed or its confirmation expired"}
	errActionUnknown = &pageToolRefusal{http.StatusFailedDependency, "action_outcome_unknown", "the action may have run; check the service before trying again"}
	errPageDistrust  = &pageToolRefusal{http.StatusForbidden, "not_trusted", "this page may hold code from someone the hub's operator hasn't listed as a trusted author"}
	errPageStore     = &pageToolRefusal{http.StatusServiceUnavailable, "unavailable", "tools can't be used right now"}
)

// pageToolFailure turns what stopped a call into its refusal. A tool server's
// failure is a 424 and not a 502 or 504, whose body a proxy may replace.
func pageToolFailure(err error) *pageToolRefusal {
	var known *pageToolRefusal
	var failed *toolconn.ToolError
	var fault *toolconn.Fault
	refuse := func(status int, code string) *pageToolRefusal { return &pageToolRefusal{status, code, err.Error()} }
	switch {
	case errors.As(err, &known):
		return known
	case errors.As(err, &failed):
		return &pageToolRefusal{http.StatusFailedDependency, "tool_error", cmp.Or(failed.Detail, failed.Error())}
	case errors.Is(err, toolconn.ErrUnknown):
		return errPageTool
	case errors.Is(err, toolconn.ErrNoKey), errors.Is(err, toolconn.ErrNotConnected), errors.Is(err, toolconn.ErrReconnect):
		return refuse(http.StatusConflict, "connect")
	case errors.Is(err, toolconn.ErrEnded):
		return refuse(http.StatusConflict, "ended")
	case errors.Is(err, toolconn.ErrBusy):
		return refuse(http.StatusTooManyRequests, "busy")
	case errors.Is(err, toolconn.ErrNoAccess):
		return refuse(http.StatusForbidden, "no_access")
	case errors.Is(err, toolconn.ErrNotReadOnly):
		return refuse(http.StatusForbidden, "not_read_only")
	case toolconn.IsTooLarge(err):
		return refuse(http.StatusFailedDependency, "result_too_large")
	case toolconn.IsTimeout(err):
		return refuse(http.StatusFailedDependency, "timeout")
	case errors.As(err, &fault):
		return refuse(http.StatusFailedDependency, "down")
	default:
		return errPageStore
	}
}

func writePageToolError(w http.ResponseWriter, err error) {
	e := pageToolFailure(err)
	storageError(w, e.status, e.code, e.msg)
}

// pageToolsFor reads canvas id's state for the person behind c, who must be able
// to view it themselves: opening a share link isn't enough. Someone who can't any
// more loses their approval with it. The caller holds the canvas's lock.
//
// Access is decided before anything of the canvas is read. Without it the answer
// is the same as for a canvas that isn't there, also when its record can't be
// read, since nobody's access can be told then. A page that this person has to
// trust somebody else's code in is errPageDistrust, with the state.
func (s *Server) pageToolsFor(id string, c identity.Claims) (pageToolState, error) {
	failed := func() { logging.Error(logging.CategoryConfig, errors.New("page tools: reading a canvas failed")) }
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		failed()
		return pageToolState{}, errPageGone
	}
	st := pageToolState{owner: ownerOrAdmin(owner)}
	if !c.Can(identity.View, st.owner, grants) {
		s.endPageTools(func(subject, canvas string) bool { return subject == c.Subject && canvas == id })
		return pageToolState{}, errPageGone
	}
	if !canvas.Exists(s.canvasesDir, id) {
		return pageToolState{}, errPageGone
	}
	if st.content, err = s.contentMark(id); err != nil {
		failed()
		return pageToolState{}, errPageStore
	}
	s.offered(c.Subject, s.declaredTools(id), &st)
	if st.distrust = s.distrustOf(id, c.Account, st.owner, grants); st.distrust != nil && len(st.tools) > 0 {
		s.endPageTools(func(subject, canvas string) bool { return subject == c.Subject && canvas == id })
		return st, errPageDistrust
	}
	shared := slices.ContainsFunc(grants, func(g canvas.Grant) bool { return g.Kind != canvas.GrantLink })
	st.ownOnly = shared && s.distrustOf(id, "", st.owner, grants) != nil
	return st, nil
}

type pageToolServer struct {
	Name  string         `json:"name"`
	Host  string         `json:"host"`
	State toolconn.State `json:"state"`
	Tools []string       `json:"tools"`
	// Writes are those of Tools that don't only read, and Confirm those that ask
	// before each call. The rest run as soon as the page is allowed.
	Writes  []string `json:"writes,omitempty"`
	Confirm []string `json:"confirm,omitempty"`
}

type pageToolsResponse struct {
	Servers  []pageToolServer `json:"servers"`
	Approved bool             `json:"approved"`
	// Asked is set when this person allowed the page before it changed.
	Asked bool `json:"asked_before"`
	// Question names what the person is shown. Their answer brings it back, so it
	// can't count for something newer.
	Question string `json:"question"`
	Owner    string `json:"owner"`
	Owned    bool   `json:"owned"`
	// NeedsSignIn is as for tool connections.
	NeedsSignIn bool `json:"needs_sign_in"`
	// NotTrusted is set when the page may not read tools as this person, whatever
	// they allow. Only the owner is told why.
	NotTrusted *pageDistrust `json:"not_trusted,omitempty"`
	// OwnOnly tells the owner that it would be, for everyone they share it with.
	OwnOnly bool `json:"own_only,omitempty"`
	// CatalogSetup points to account settings without revealing unavailable connectors.
	CatalogSetup bool `json:"catalog_setup,omitempty"`
}

// handlePageTools serves GET /api/canvases/{id}/tools. It contacts no server.
func (s *Server) handlePageTools(w http.ResponseWriter, r *http.Request, id string, c identity.Claims) {
	if overRate(w, s.pageToolLimits.states, c.Subject, "you opened pages with tools too often") {
		return
	}
	caller := s.toolCaller(r)
	unlock := s.lockCanvas(id)
	st, err := s.pageToolsFor(id, c)
	unlock()
	if err == nil && s.pageTools.Err() != nil {
		err = errPageStore
	}
	owned := ownerMark(st.owner) == "sub:"+c.Subject
	if errors.Is(err, errPageDistrust) {
		out := pageToolsResponse{Servers: []pageToolServer{}, Owner: s.personLabel(st.owner), Owned: owned, NotTrusted: &pageDistrust{}}
		if owned {
			out.NotTrusted = st.distrust
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	if err != nil {
		writePageToolError(w, err)
		return
	}
	statuses, err := s.tools.List(caller)
	if err != nil {
		writePageToolError(w, err)
		return
	}
	a, asked := s.pageTools.approval(c.Subject, id)
	out := pageToolsResponse{
		Servers: []pageToolServer{}, Approved: asked && st.approvedBy(a), Asked: asked, Question: st.question(c.Subject),
		Owner: s.personLabel(st.owner), Owned: owned, NeedsSignIn: !caller.Key.Valid(),
		OwnOnly: owned && st.ownOnly, CatalogSetup: st.catalogSetup,
	}
	for _, srv := range statuses {
		if tools := st.tools[srv.Server.Name]; len(tools) > 0 {
			out.Servers = append(out.Servers, pageToolServer{
				Name: srv.Server.Name, Host: srv.Server.Host(), State: srv.State, Tools: tools,
				Writes: st.writes[srv.Server.Name], Confirm: st.confirm[srv.Server.Name],
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// personLabel names an owner by address, with the name on their account if it
// has one. The address comes along because a person picks their own name, and a
// name that could change how the address reads is left out.
func (s *Server) personLabel(owner canvas.Ref) string {
	if owner.Subject != "" {
		if rec, ok, err := s.accounts.Lookup(owner.Subject); err == nil && ok {
			if name, err := device.CleanName(rec.Name); err == nil && name != "" && name != owner.Address {
				return name + " (" + owner.Address + ")"
			}
		}
	}
	return owner.Address
}

// handleApprovePageTools serves POST /api/canvases/{id}/tools/approval.
func (s *Server) handleApprovePageTools(w http.ResponseWriter, r *http.Request, id string, c identity.Claims) {
	if overRate(w, s.pageToolLimits.answers, c.Subject, "you allowed or stopped pages too often") {
		return
	}
	var body struct {
		Question string `json:"question"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&body); err != nil {
		storageError(w, http.StatusBadRequest, "invalid_request", "the body must be JSON")
		return
	}
	defer s.lockCanvas(id)()
	st, err := s.pageToolsFor(id, c)
	switch {
	case err != nil:
	case len(st.tools) == 0:
		err = errPageTool
	case body.Question != st.question(c.Subject):
		err = errPageChanged
	default:
		a := st.approval(c.Subject, id)
		a.At = time.Now().UTC()
		if err = s.pageTools.approve(a); err != nil {
			logging.Error(logging.CategoryConfig, err)
			break
		}
		// The account may have been disabled since the gate let this in. That
		// ends the approvals there were by then, and this one was not.
		if _, live, liveErr := s.toolSessionLive(sessionIDFrom(r.Context()), c.Subject); liveErr != nil || !live {
			s.endPageTools(func(subject, canvas string) bool { return subject == c.Subject && canvas == id })
			err = toolconn.ErrEnded
		}
	}
	if err != nil {
		writePageToolError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleWithdrawPageTools serves DELETE /api/canvases/{id}/tools/approval. It
// asks for no view access, and having allowed nothing is not an error.
func (s *Server) handleWithdrawPageTools(w http.ResponseWriter, _ *http.Request, id string, c identity.Claims) {
	if overRate(w, s.pageToolLimits.answers, c.Subject, "you allowed or stopped pages too often") {
		return
	}
	err := s.pageTools.end(func(subject, canvas string) bool { return subject == c.Subject && canvas == id })
	if err != nil {
		logging.Error(logging.CategoryConfig, err)
		writePageToolError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type pageToolRequest struct {
	// Frame is the frame token of the shell that asks.
	Frame        string          `json:"frame"`
	Arguments    json.RawMessage `json:"arguments"`
	Confirmation string          `json:"confirmation,omitempty"`
}

// handlePageToolCall serves POST /api/canvases/{id}/tools/{server}/{tool}. The
// answer is the tool's result itself.
func (s *Server) handlePageToolCall(w http.ResponseWriter, r *http.Request, id string, c identity.Claims) {
	if overRate(w, s.pageToolLimits.page, c.Subject+"|"+id, "this page calls tools too often") ||
		overRate(w, s.pageToolLimits.person, c.Subject, "your pages call tools too often") {
		return
	}
	var body pageToolRequest
	data, err := io.ReadAll(io.LimitReader(r.Body, maxPageToolArgs+(1<<10)+1))
	switch {
	case err != nil:
		return // the shell left
	case len(data) > maxPageToolArgs+(1<<10):
		err = errArgsTooLarge
	case json.Unmarshal(data, &body) != nil:
		err = &pageToolRefusal{http.StatusBadRequest, "invalid_request", "the body must be JSON"}
	case len(body.Arguments) > maxPageToolArgs:
		err = errArgsTooLarge
	default:
		body.Arguments, err = normalizePageToolArgs(body.Arguments)
	}
	if err != nil {
		writePageToolError(w, err)
		return
	}

	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	finish, ok := s.pageTools.begin(&pageCall{subject: c.Subject, canvas: id, cancel: cancel})
	if !ok {
		writePageToolError(w, toolconn.ErrBusy)
		return
	}
	defer finish()
	result, err := s.callPageTool(ctx, r, id, c, body)
	var challenge *pageToolChallenge
	if errors.As(err, &challenge) {
		writeJSON(w, http.StatusConflict, challenge)
		return
	}
	if err != nil {
		writePageToolError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(result)))
	// An answer stops with its call, and doesn't go out forever.
	out, stop := context.WithTimeout(ctx, s.pageToolLimits.answerTime)
	defer stop()
	s.writeInSlices(out, w, result)
}

var errArgsTooLarge = &pageToolRefusal{http.StatusRequestEntityTooLarge, "arguments_too_large", "a call's arguments may be at most 64 KiB"}

type pageToolGrant struct {
	content        string
	endpoint       string
	stamp          string
	connection     string
	approval       uint64
	requireConfirm bool
	// action is a call that may change something or that the person is asked about.
	// It goes out at most once, under the login it was checked with.
	action bool
}

// callPageTool rechecks the page's approval and connector policy before
// starting a call and again before releasing the result. An action also needs the
// same grant just before sending tools/call.
func (s *Server) callPageTool(ctx context.Context, r *http.Request, id string, c identity.Claims, req pageToolRequest) (_ json.RawMessage, err error) {
	caller, server, tool := s.toolCaller(r), r.PathValue("server"), r.PathValue("tool")
	grant, err := s.mayCallPageTool(id, c, caller, server, tool, req.Frame)
	if err != nil {
		return nil, err
	}
	if why := context.Cause(ctx); why != nil {
		return nil, why
	}
	if grant.requireConfirm {
		binding := pageToolBinding{
			subject: c.Subject, session: caller.Session, canvas: id, frame: req.Frame, server: server, tool: tool,
			grant: grant, arguments: sha256.Sum256(req.Arguments),
		}
		now := time.Now()
		if req.Confirmation == "" {
			if _, live, err := s.toolSessionLive(caller.Session, caller.Subject); err != nil || !live {
				return nil, toolconn.ErrEnded
			}
			challenge, ok := s.pageTools.confirmations.issue(binding, now)
			if !ok {
				return nil, toolconn.ErrBusy
			}
			return nil, &pageToolChallenge{
				Code: "confirmation_required", Token: challenge.token, Endpoint: grant.endpoint,
				Arguments: string(req.Arguments), ExpiresMS: pageToolConfirmationTTL.Milliseconds(),
			}
		}
		if !s.pageTools.confirmations.use(req.Confirmation, binding, now) {
			return nil, errPageConfirm
		}
	} else if req.Confirmation != "" {
		return nil, errPageConfirm
	}
	recheck := func() error {
		if why := context.Cause(ctx); why != nil {
			return why
		}
		latest, err := s.mayCallPageTool(id, c, caller, server, tool, req.Frame)
		if err != nil {
			return err
		}
		if latest != grant {
			return toolconn.ErrEnded
		}
		return context.Cause(ctx)
	}
	permit := toolconn.CallPermit{Stamp: grant.stamp, ConnectionID: grant.connection}
	if grant.action {
		dispatched := false
		permit.BeforeDispatch = func() error {
			if err := recheck(); err != nil {
				return err
			}
			dispatched = true
			return nil
		}
		defer func() {
			if dispatched && err != nil {
				var toolErr *toolconn.ToolError
				if !errors.As(err, &toolErr) {
					err = errActionUnknown
				}
			}
		}()
	}
	result, err := s.tools.CallWithConfirmation(ctx, caller, server, tool, req.Arguments, grant.requireConfirm, permit)
	if why := context.Cause(ctx); why != nil {
		return nil, why
	}
	if err != nil {
		return nil, err
	}
	if _, live, err := s.toolSessionLive(caller.Session, caller.Subject); err != nil || !live {
		return nil, toolconn.ErrEnded
	}
	return result, recheck()
}

// mayCallPageTool binds the exact frame, approval and current offered tool.
func (s *Server) mayCallPageTool(id string, c identity.Claims, caller toolconn.Caller, server, tool, frame string) (pageToolGrant, error) {
	defer s.lockCanvas(id)()
	st, err := s.pageToolsFor(id, c)
	if err != nil {
		return pageToolGrant{}, err
	}
	// A document from before a change can't use an approval of what came after.
	g, ok := s.frames.lookup(frame, id)
	if !ok || g.sessionID != caller.Session || g.content != st.content {
		return pageToolGrant{}, errPageChanged
	}
	if !st.tools.has(server, tool) {
		return pageToolGrant{}, errPageTool
	}
	a, ok := s.pageTools.approval(c.Subject, id)
	if !ok || !st.approvedBy(a) {
		return pageToolGrant{}, errPageApprove
	}
	grant := pageToolGrant{
		content: st.content, endpoint: st.servers[server], approval: a.rev, stamp: st.policies[server],
		requireConfirm: st.confirm.has(server, tool),
	}
	grant.action = grant.requireConfirm || st.writes.has(server, tool)
	if grant.action {
		grant.connection = s.tools.ConnectionID(caller, server)
		if grant.connection == "" {
			return pageToolGrant{}, toolconn.ErrNotConnected
		}
	}
	return grant, nil
}
