package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Admission control for POST /mcp. A request costs memory in two places: its
// body, which is held several times over (the read here, the go-sdk's own
// read, the JSON-RPC decode, the tool's typed arguments), and the work a tool
// does, which for the file tools means a whole file (up to maxFileBytes) plus
// its encoded response. Without a bound, one caller with a valid token could
// run many such calls at once and push the process past its memory limit.
// Admission bounds both:
//
//   - A body declared over maxRPCBodyBytes is refused (413) before any of it
//     is read. Every other body is read here, with a slot held, up to the same
//     cap, and under a read deadline, so a client that stops sending frees its
//     slot in bodyReadTimeout (largeBodyReadTimeout for a large body) rather
//     than the server's 60 s ReadTimeout.
//   - At most maxInFlight requests are served at once. Of those, at most
//     maxLargeInFlight may carry a body over largeBodyBytes. A body of unknown
//     length is classed by what actually arrives: it is read up to
//     largeBodyBytes under a general slot, and takes a large slot only if more
//     follows.
//   - At most maxHeavyInFlight calls to a tool that holds a whole file run at
//     once (heavyTools). Once the body is read, a call to one takes its heavy
//     slot before its general slot (the order a large body uses), so a call
//     waiting for one holds no general slot. The go-sdk middleware claims
//     that slot at dispatch, or takes one itself for a call admission did not
//     see (a second heavy call in a batch). Either way it is held until the
//     HTTP response has been written and flushed, because the response is
//     the copy that lives longest; the general slot is released after it.
//   - With OAuth on, one subject may have at most maxPerSubject requests in
//     flight (subjectLimiter), and at most maxHeavyPerSubject file-tool calls,
//     so one account cannot take every slot.
//   - A subscriptions/listen stream takes none of those slots. An MCP
//     2026-07-28 client holds one open per connection for as long as it
//     runs, so counted as a request, four idle clients would use up a
//     person's maxPerSubject and sixteen the server's maxInFlight. Listens
//     have their own slots instead (wrapListen): at most maxListens at once
//     and, with OAuth on, maxListensPerSubject per subject.
//   - A request holding a slot must keep its response moving: each slice of
//     it must be written within writeIdle, and the whole request served
//     within writeCeiling of its body being read, so a client that stops
//     reading cannot pin a slot while a slow one still finishes.
//
// A request that cannot get a slot within admissionWait is refused 503 with a
// Retry-After, rather than queued without limit. Refusals are logged, at most
// once per refusalLogInterval, with a count per reason.
const (
	// maxRPCBodyBytes is the largest /mcp request body accepted. It matches the
	// go-sdk's own default (mcp.DefaultMaxRequestBodyBytes), so no body the SDK
	// would refuse is ever buffered first. The largest file write_file takes
	// is 2 MiB (maxFileBytes), but JSON escaping can more than double plain
	// text: encoding/json writes each <, > and & as a 6-byte \u escape, so
	// 2 MiB of HTML can encode past 4 MiB and be refused here. A large file
	// should be sent as gzip+base64, which is at most ~2.7 MiB of base64 for
	// 2 MiB of even incompressible content.
	maxRPCBodyBytes = 4 << 20

	// largeBodyBytes is the body size above which a request also needs a
	// large-body slot. Ordinary tool calls are far below it.
	largeBodyBytes = 256 << 10

	// maxInFlight bounds concurrent /mcp requests of any size.
	maxInFlight = 16

	// maxLargeInFlight bounds concurrent large-body requests.
	maxLargeInFlight = 2

	// maxHeavyInFlight bounds concurrent calls to the tools in heavyTools.
	maxHeavyInFlight = 2

	// maxPerSubject bounds one OAuth subject's concurrent /mcp requests.
	maxPerSubject = 4

	// maxListensPerSubject bounds one OAuth subject's open listen streams. A
	// client holds one per connection, so this covers claude.ai, a phone and
	// about a dozen Claude Code sessions, with room for a reconnect that
	// overlaps the stream it replaces.
	maxListensPerSubject = 16

	// maxListens bounds open listen streams across all subjects: two people
	// at their own limit, or many more with a few clients each. A parked
	// stream does no work but was measured at about 100 KiB of memory, which
	// adds to what the requests above may use at once.
	maxListens = 32

	// maxListenBodyBytes is the largest subscriptions/listen body accepted.
	// An honest one is a few hundred bytes, and it is held for as long as the
	// stream is open.
	maxListenBodyBytes = 8 << 10

	// maxHeavyPerSubject bounds one OAuth subject's concurrent file-tool
	// calls, so one account cannot hold every heavy slot.
	maxHeavyPerSubject = 1

	// defaultWriteIdle and defaultWriteCeiling bound the response of every
	// request that holds a slot, light or file-tool. The server has no
	// WriteTimeout (streams are unbounded), so without them a client that
	// never reads its response would pin its slot. The response is written
	// in slices (idleWriter), and each slice must reach the connection
	// within the idle bound of starting, so a reader that stalls frees the
	// slot within that and one that is slow but still reading finishes. The
	// ceiling, counted from the body being read, caps the whole call. JSON
	// escaping can grow a 2 MiB file to about 12 MB on the wire, which needs
	// about 70 KB/s to finish within the ceiling. The rate the idle cut
	// needs depends on socket buffering, not only on idleSlice: a slice
	// waits behind whatever the kernel already holds for the connection, so
	// it is far above one slice per idle period (measured at about 65 KB/s
	// for responses over about 2.6 MB).
	defaultWriteIdle    = 15 * time.Second
	defaultWriteCeiling = 3 * time.Minute

	// admissionWait is how long a request waits for a slot before it is
	// refused, so a short burst (an agent issuing parallel tool calls) queues
	// rather than fails.
	admissionWait = 5 * time.Second

	// bodyReadTimeout bounds reading a body of up to largeBodyBytes, and
	// largeBodyReadTimeout a larger one (4 MiB in 30 s needs ~140 KB/s).
	bodyReadTimeout      = 10 * time.Second
	largeBodyReadTimeout = 30 * time.Second

	// retryAfterSeconds is the Retry-After sent with a busy refusal.
	retryAfterSeconds = 2

	// refusalLogInterval is the most often a refusal summary is logged.
	refusalLogInterval = time.Minute
)

// heavyTools are the tools that hold a whole file, discussion or packed canvas in
// memory while they run: the file itself, plus its encoded result or its
// decoded arguments.
var heavyTools = map[string]bool{
	"list_comments": true,
	"show_comments": true,
	"read_file":     true,
	"write_file":    true,
	"edit_file":     true,
	"post_file":     true,
	"push":          true,
}

// Reasons a request is refused, as logged.
const (
	refusedAll       = "all request slots busy"
	refusedLarge     = "all large-body slots busy"
	refusedHeavy     = "all file-tool slots busy"
	refusedHeavyWait = "too many waiting for a file-tool slot"
	refusedSubject   = "per-subject limit reached"
	refusedListen    = "all listen streams in use"
	refusedListenPer = "per-subject listen limit reached"
	refusedListenBad = "not a listen, but labelled as one"
	refusedHeavyPer  = "per-subject file-tool limit reached"
	refusedOversize  = "body over the size cap"
	refusedSlowBody  = "body not received in time"
)

// admission is the /mcp admission controller. The zero value is unusable;
// build one with newAdmission.
type admission struct {
	all   chan struct{}
	large chan struct{}
	heavy chan struct{}
	// listens bounds open subscriptions/listen streams, which hold none of
	// the slots above.
	listens chan struct{}
	// promoting bounds requests of unknown length that turned out large and
	// are waiting for a large slot, each holding up to largeBodyBytes.
	promoting chan struct{}
	// heavyWaiting bounds file-tool calls waiting for their heavy slot. They
	// hold no general slot while they wait but keep their body (up to
	// maxRPCBodyBytes), so without it nothing would bound those bodies.
	heavyWaiting chan struct{}

	// heavySubjects caps each OAuth subject's file-tool calls.
	heavySubjects *subjectLimiter

	wait         time.Duration
	smallRead    time.Duration
	largeRead    time.Duration
	writeIdle    time.Duration
	writeCeiling time.Duration
	log          *refusalLog
}

// admissionLimits sizes an admission controller.
type admissionLimits struct {
	inFlight, largeInFlight, heavyInFlight int
	// listens is maxListens; zero means that default.
	listens              int
	wait                 time.Duration
	smallRead, largeRead time.Duration
	// writeIdle and writeCeiling are defaultWriteIdle and defaultWriteCeiling;
	// zero means the default.
	writeIdle, writeCeiling time.Duration
}

// defaultAdmissionLimits are the limits /mcp is served with.
var defaultAdmissionLimits = admissionLimits{
	inFlight:      maxInFlight,
	largeInFlight: maxLargeInFlight,
	heavyInFlight: maxHeavyInFlight,
	listens:       maxListens,
	wait:          admissionWait,
	smallRead:     bodyReadTimeout,
	largeRead:     largeBodyReadTimeout,
	writeIdle:     defaultWriteIdle,
	writeCeiling:  defaultWriteCeiling,
}

func newAdmission(l admissionLimits, logTo io.Writer) *admission {
	if l.writeIdle == 0 {
		l.writeIdle = defaultWriteIdle
	}
	if l.writeCeiling == 0 {
		l.writeCeiling = defaultWriteCeiling
	}
	if l.listens == 0 {
		l.listens = maxListens
	}
	log := newRefusalLog(logTo, refusalLogInterval)
	return &admission{
		all:           make(chan struct{}, l.inFlight),
		large:         make(chan struct{}, l.largeInFlight),
		heavy:         make(chan struct{}, l.heavyInFlight),
		listens:       make(chan struct{}, l.listens),
		promoting:     make(chan struct{}, l.inFlight),
		heavyWaiting:  make(chan struct{}, l.inFlight),
		heavySubjects: newSubjectLimiter(maxHeavyPerSubject, l.wait, log),
		wait:          l.wait,
		smallRead:     l.smallRead,
		largeRead:     l.largeRead,
		writeIdle:     l.writeIdle,
		writeCeiling:  l.writeCeiling,
		log:           log,
	}
}

// wrap returns next behind admission control.
func (a *admission) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxRPCBodyBytes {
			// Refused on the declared length alone: nothing is read.
			a.refuse(w, http.StatusRequestEntityTooLarge, refusedOversize)
			return
		}
		var held slots
		defer held.releaseAll()

		// A large request takes its large slot first, so one waiting for a
		// large slot holds no general slot and cannot crowd out small ones.
		// Each take gets its own wait.
		large := r.ContentLength > largeBodyBytes
		if large && !a.take(r.Context(), &held, a.large) {
			a.refuse(w, http.StatusServiceUnavailable, refusedLarge)
			return
		}
		if !a.take(r.Context(), &held, a.all) {
			a.refuse(w, http.StatusServiceUnavailable, refusedAll)
			return
		}

		rc := http.NewResponseController(w)
		// ErrNotSupported (a writer with no connection under it, as in tests)
		// leaves only the server's ReadTimeout in force.
		_ = rc.SetReadDeadline(time.Now().Add(a.readTimeout(large)))
		var body []byte
		var err error
		if r.ContentLength < 0 {
			// Unknown length: read up to the large threshold under the general
			// slot, and only if more follows, trade it for a large slot.
			body, err = readUpTo(r.Body, largeBodyBytes+1)
			if err == nil && len(body) > largeBodyBytes {
				reason, ok := a.promote(r.Context(), &held)
				if !ok {
					a.refuse(w, http.StatusServiceUnavailable, reason)
					return
				}
				_ = rc.SetReadDeadline(time.Now().Add(a.largeRead))
				var rest []byte
				rest, err = readUpTo(r.Body, maxRPCBodyBytes+1-len(body))
				body = append(body, rest...)
			}
		} else {
			body, err = readUpTo(r.Body, maxRPCBodyBytes+1)
		}
		// The body is in memory. Clear the deadline, since net/http's
		// background read of the idle connection would otherwise hit it and
		// cancel the request's context mid-call.
		_ = rc.SetReadDeadline(time.Time{})
		if a.refuseBody(w, body, err, maxRPCBodyBytes) {
			return
		}
		r.Body = &bufferedBody{Reader: bytes.NewReader(body), buf: body}

		// Every admitted request holds a slot from here on, so its response
		// gets the idle write deadline (idleWriter).
		iw := &idleWriter{ResponseWriter: w, rc: rc, idle: a.writeIdle}
		iw.arm(a.writeCeiling)
		w = iw
		// The heavy-tool middleware (heavyToolMiddleware) adds its slots to
		// this hold, and they are released only once the response is written.
		hold := &heavyHold{sem: a.heavy}
		defer hold.release()
		// When the handler returns, flush what is buffered under the
		// deadline, then clear it so it cannot outlive this response on a
		// kept-alive connection. net/http clears it after every response
		// too (conn.serve, after finishRequest); this does not rely on that.
		// Deferred after the hold's release, it runs before it: the last
		// bytes are written while the heavy slots and the general slot (whose
		// release was deferred first, so it runs last) are still held.
		defer func() {
			iw.Flush()
			_ = rc.SetWriteDeadline(time.Time{})
		}()
		if callsHeavyTool(body) {
			// Take the heavy slot here, before the general one, as a large
			// request does, so a call waiting for a heavy slot holds no
			// general slot and cannot crowd out light calls. The
			// middleware claims it when the SDK dispatches the call. A
			// waiter still holds its body, so the waiters are bounded too
			// (heavyWaiting): one that finds no room is refused at once.
			select {
			case a.heavyWaiting <- struct{}{}:
			default:
				a.refuse(w, http.StatusServiceUnavailable, refusedHeavyWait)
				return
			}
			doneWaiting := sync.OnceFunc(func() { <-a.heavyWaiting })
			defer doneWaiting()
			held.drop(a.all)
			if sub, ok := oauthSubject(r.Context()); ok {
				release, ok := a.heavySubjects.acquire(r.Context(), sub)
				if !ok {
					a.refuse(w, http.StatusTooManyRequests, refusedHeavyPer)
					return
				}
				if !hold.setSubject(release) {
					// The hold would not take it (it cannot refuse a fresh
					// hold today), so release it here rather than leak it.
					defer release()
				}
			}
			hctx, hcancel := context.WithTimeout(r.Context(), a.wait)
			okHeavy := acquire(hctx, a.heavy)
			hcancel()
			doneWaiting()
			okAll := false
			if okHeavy {
				hold.prepaid()
				// The general slot gets its own wait (a.take): time spent
				// waiting for the heavy slot is not taken from it.
				okAll = a.take(r.Context(), &held, a.all)
			}
			switch {
			case !okHeavy:
				a.refuse(w, http.StatusServiceUnavailable, refusedHeavy)
				return
			case !okAll:
				a.refuse(w, http.StatusServiceUnavailable, refusedAll)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), heavyHoldKey{}, hold)))
	})
}

// methodListen is the MCP 2026-07-28 method whose response is a stream held
// open until the client leaves.
const methodListen = "subscriptions/listen"

// labelledListen reports whether a request says it is a listen, in the
// Mcp-Method header MCP 2026-07-28 requires on every request. The header is
// the client's word, read because the lane is chosen before the body is:
// wrapListen checks it against the body, and refuses a false one.
func labelledListen(r *http.Request) bool {
	m := r.Header.Values("Mcp-Method")
	return r.Method == http.MethodPost && len(m) == 1 && m[0] == methodListen
}

// splitListens sends requests labelled as listens to listen and the rest to
// ordinary.
func splitListens(listen, ordinary http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if labelledListen(r) {
			listen.ServeHTTP(w, r)
			return
		}
		ordinary.ServeHTTP(w, r)
	})
}

// wrapListen returns next behind the listen lane of admission control. A
// request here holds a listen slot and no other, so its body is capped at
// maxListenBodyBytes and must be exactly one subscriptions/listen message:
// anything else is refused, never served, so a false Mcp-Method header buys
// no way round the ordinary limits. A listen without the header is served as
// an ordinary request, under those limits.
//
// The stream is ended at writeCeiling, so a slot always comes back; a client
// that still wants it opens another.
func (a *admission) wrapListen(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxListenBodyBytes {
			a.refuse(w, http.StatusRequestEntityTooLarge, refusedOversize)
			return
		}
		var held slots
		defer held.releaseAll()
		if !a.take(r.Context(), &held, a.listens) {
			a.refuse(w, http.StatusServiceUnavailable, refusedListen)
			return
		}

		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(a.smallRead))
		body, err := readUpTo(r.Body, maxListenBodyBytes+1)
		_ = rc.SetReadDeadline(time.Time{})
		if a.refuseBody(w, body, err, maxListenBodyBytes) {
			return
		}
		if method, _, _, err := readRPCMessage(body); err != nil || method != methodListen {
			a.refuse(w, http.StatusBadRequest, refusedListenBad)
			return
		}
		r.Body = &bufferedBody{Reader: bytes.NewReader(body), buf: body}

		ctx, cancel := context.WithTimeout(r.Context(), a.writeCeiling)
		defer cancel()
		// The write deadline falls after the stream's own end, so the last
		// bytes can still be written.
		iw := &idleWriter{ResponseWriter: w, rc: rc, idle: a.writeIdle}
		iw.arm(a.writeCeiling + a.writeIdle)
		defer func() {
			iw.Flush()
			_ = rc.SetWriteDeadline(time.Time{})
		}()
		next.ServeHTTP(iw, r.WithContext(ctx))
	})
}

// refuseBody refuses a request whose body could not be read (err) or is over
// limit bytes, and reports whether it did.
func (a *admission) refuseBody(w http.ResponseWriter, body []byte, err error, limit int) bool {
	switch {
	case isTimeout(err):
		a.refuse(w, http.StatusRequestTimeout, refusedSlowBody)
	case err != nil:
		w.Header().Set("Connection", "close")
		http.Error(w, "could not read request body", http.StatusBadRequest)
	case len(body) > limit:
		a.refuse(w, http.StatusRequestEntityTooLarge, refusedOversize)
	default:
		return false
	}
	return true
}

// promote trades the general slot held by a request of unknown length that
// turned out large for a large slot and a general one, taken in that order,
// each with its own wait.
func (a *admission) promote(ctx context.Context, held *slots) (string, bool) {
	select {
	case a.promoting <- struct{}{}:
	default:
		return refusedLarge, false
	}
	defer func() { <-a.promoting }()
	held.drop(a.all)
	if !a.take(ctx, held, a.large) {
		return refusedLarge, false
	}
	if !a.take(ctx, held, a.all) {
		return refusedAll, false
	}
	return "", true
}

// take takes a slot from sem into held, waiting up to a.wait for it. Each
// take gets its own wait, so time spent waiting for one slot is not taken
// from the next.
func (a *admission) take(ctx context.Context, held *slots, sem chan struct{}) bool {
	wctx, cancel := context.WithTimeout(ctx, a.wait)
	defer cancel()
	return held.take(wctx, sem)
}

func (a *admission) readTimeout(large bool) time.Duration {
	if large {
		return a.largeRead
	}
	return a.smallRead
}

// refuse writes a refusal and records it for the log. A 503 carries a
// Retry-After. The connection is closed after the reply: otherwise net/http
// would try to read the rest of an unread body before replying, which a
// stalled or oversize body would turn into exactly the wait refused here.
func (a *admission) refuse(w http.ResponseWriter, status int, reason string) {
	a.log.note(reason)
	w.Header().Set("Connection", "close")
	msg := "request body too large"
	switch status {
	case http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
		msg = "server busy, retry later"
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
		msg = "this account already has a file operation in progress, retry later"
	case http.StatusRequestTimeout:
		msg = "request body not received in time"
	case http.StatusBadRequest:
		msg = "Mcp-Method says subscriptions/listen, but the body is not one such message"
	}
	http.Error(w, msg, status)
}

// heavyToolMiddleware is go-sdk receiving middleware that makes a call to a
// tool in heavyTools hold a heavy slot. Over HTTP admission has usually taken
// it already, and the call claims it; otherwise (a second heavy call in a
// batch, or stdio) the call takes one here. A slot joins the request's
// heavyHold, so it is released after the response is written; with no hold
// (stdio) it is released when the call returns. A call that cannot have a
// slot is answered with a tool error saying why, so the agent can retry.
//
// Over HTTP the request holds a general slot while it is dispatched, so a
// call with a hold only tries for its slots and never waits: waiting would
// hold that general slot and could crowd out light calls. Only a call with
// no hold (stdio) waits, up to a.wait.
func (a *admission) heavyToolMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "tools/call" {
			return next(ctx, method, req)
		}
		p, ok := req.GetParams().(*mcp.CallToolParamsRaw)
		if !ok || p == nil || !heavyTools[p.Name] {
			return next(ctx, method, req)
		}
		h, hasHold := ctx.Value(heavyHoldKey{}).(*heavyHold)
		if hasHold && h.claim() {
			// Admission took this call's slot before dispatch.
			return next(ctx, method, req)
		}
		wait := a.wait
		if hasHold {
			wait = 0
		}
		wctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		if sub, ok := oauthSubject(ctx); ok {
			if hasHold && h.hasSubject() {
				// This request already holds the account's one file-tool
				// slot: a batch can carry only one such call.
				a.log.note(refusedHeavyPer)
				return toolBusy("this account may run one file operation (read_file, write_file, edit_file, post_file, push, list_comments, show_comments) at a time, so a batch can carry only one; send the others separately"), nil
			}
			release, ok := a.heavySubjects.acquire(wctx, sub)
			if !ok {
				a.log.note(refusedHeavyPer)
				return toolBusy("this account already has a file operation in progress; retry when it finishes"), nil
			}
			if !hasHold || !h.setSubject(release) {
				defer release()
			}
		}
		if !acquire(wctx, a.heavy) {
			a.log.note(refusedHeavy)
			return toolBusy(fmt.Sprintf(
				"server busy: %d file operations (read_file, write_file, edit_file, post_file, push, list_comments, show_comments) are already running, the most at once; retry in %d seconds",
				cap(a.heavy), retryAfterSeconds)), nil
		}
		if !hasHold || !h.add() {
			// No hold (stdio), or one already released: this call releases
			// its own slot.
			defer func() { <-a.heavy }()
		}
		return next(ctx, method, req)
	}
}

// toolBusy is the tool error a file-tool call gets when it cannot run now.
func toolBusy(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

// oauthSubject is the OAuth subject of a request, if it has one.
func oauthSubject(ctx context.Context) (string, bool) {
	a, ok := actorFromContext(ctx)
	if !ok || a.ID == "" {
		return "", false
	}
	return a.ID, true
}

// idleWriter is the ResponseWriter of an admitted request. Once armed it
// bounds the response with a write deadline that tracks progress: before
// every slice of at most idleSlice bytes it sets the deadline idle from now,
// never past the ceiling set when it was armed. The go-sdk writes a whole
// response in one Write, so the slicing is what lets a slow reader that
// keeps reading finish; pushing before each slice, the first included, means
// time spent before the first write (waiting for slots, the hub call) is not
// counted against it. Before it is armed it passes writes through untouched.
type idleWriter struct {
	http.ResponseWriter
	rc   *http.ResponseController
	idle time.Duration

	mu    sync.Mutex
	until time.Time // the ceiling; zero until armed
}

// idleSlice is the most an armed idleWriter writes under one deadline.
const idleSlice = 128 << 10

// arm starts bounding the response, with a ceiling of ceiling from now. Only
// the first call counts. It also sets the deadline idle from now, which the
// first write moves.
func (w *idleWriter) arm(ceiling time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.until.IsZero() {
		return
	}
	w.until = time.Now().Add(ceiling)
	w.pushLocked()
}

// push sets the deadline idle from now, capped at the ceiling, and reports
// whether the writer is armed.
func (w *idleWriter) push() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pushLocked()
}

// pushLocked is push with w.mu held.
func (w *idleWriter) pushLocked() bool {
	if w.until.IsZero() {
		return false
	}
	d := time.Now().Add(w.idle)
	if d.After(w.until) {
		d = w.until
	}
	_ = w.rc.SetWriteDeadline(d)
	return true
}

func (w *idleWriter) Write(p []byte) (int, error) {
	if !w.push() {
		return w.ResponseWriter.Write(p)
	}
	written := 0
	for {
		n := min(len(p)-written, idleSlice)
		k, err := w.ResponseWriter.Write(p[written : written+n])
		written += k
		if err != nil || written == len(p) {
			return written, err
		}
		w.push()
	}
}

// Flush keeps the streaming the SDK relies on working through the wrapper.
func (w *idleWriter) Flush() {
	w.push()
	_ = w.rc.Flush()
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *idleWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// heavyHoldKey carries a request's *heavyHold in its context.
type heavyHoldKey struct{}

// heavyHold counts the heavy slots one HTTP request holds (a JSON-RPC batch
// can take more than one) so they are released together once the response
// is written. One may be prepaid: taken by admission before dispatch, and
// claimed by the first heavy call.
type heavyHold struct {
	mu       sync.Mutex
	sem      chan struct{}
	n        int
	spare    int
	released bool
	// subject releases the account's file-tool slot (subjectLimiter), if
	// this request holds it.
	subject func()
}

// prepaid records a slot admission took for this request.
func (h *heavyHold) prepaid() {
	h.mu.Lock()
	h.n++
	h.spare++
	h.mu.Unlock()
}

// setSubject records the account's file-tool slot for release with the hold.
// It refuses once the hold has been released.
func (h *heavyHold) setSubject(release func()) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released || h.subject != nil {
		return false
	}
	h.subject = release
	return true
}

func (h *heavyHold) hasSubject() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.subject != nil
}

// claim hands a prepaid slot to a call, if one is left.
func (h *heavyHold) claim() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released || h.spare == 0 {
		return false
	}
	h.spare--
	return true
}

// add records a slot a call took itself. It refuses once the hold has been
// released, so a slot taken after that is the caller's to release.
func (h *heavyHold) add() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return false
	}
	h.n++
	return true
}

func (h *heavyHold) release() {
	h.mu.Lock()
	n := h.n
	h.n = 0
	h.spare = 0
	h.released = true
	subject := h.subject
	h.subject = nil
	h.mu.Unlock()
	for range n {
		<-h.sem
	}
	if subject != nil {
		subject()
	}
}

// slots records the semaphore slots one request holds.
type slots []chan struct{}

func (s *slots) take(ctx context.Context, sem chan struct{}) bool {
	if !acquire(ctx, sem) {
		return false
	}
	*s = append(*s, sem)
	return true
}

func (s *slots) drop(sem chan struct{}) {
	for i := len(*s) - 1; i >= 0; i-- {
		if (*s)[i] == sem {
			*s = append((*s)[:i], (*s)[i+1:]...)
			<-sem
			return
		}
	}
}

func (s *slots) releaseAll() {
	for _, sem := range *s {
		<-sem
	}
	*s = nil
}

// acquire takes a slot from sem, waiting until ctx ends.
func acquire(ctx context.Context, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	default:
	}
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// readUpTo reads r until EOF or until n bytes have been read.
func readUpTo(r io.Reader, n int) ([]byte, error) {
	if r == nil || n <= 0 {
		return nil, nil
	}
	return io.ReadAll(io.LimitReader(r, int64(n)))
}

func isTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// bufferedBody is a request body already read into memory by admission. The
// OAuth scope pre-check reads buf directly rather than copying it again.
type bufferedBody struct {
	*bytes.Reader
	buf []byte
}

func (*bufferedBody) Close() error { return nil }

// subjectLimiter bounds the concurrent /mcp requests of one OAuth subject:
// one limiter for ordinary requests, another for listen streams.
// It runs after the bearer is validated and before admission, so a request it
// refuses has taken no slot and read no body.
type subjectLimiter struct {
	per  int
	wait time.Duration
	log  *refusalLog
	// reason and msg are what wrap logs and answers when it refuses.
	reason, msg string

	mu   sync.Mutex
	sems map[string]*subjectSem
}

type subjectSem struct {
	ch    chan struct{}
	users int
}

func newSubjectLimiter(per int, wait time.Duration, log *refusalLog) *subjectLimiter {
	return &subjectLimiter{
		per: per, wait: wait, log: log, sems: map[string]*subjectSem{},
		reason: refusedSubject, msg: "too many concurrent requests for this account, retry later",
	}
}

// newListenLimiter is the subjectLimiter for listen streams.
func newListenLimiter(wait time.Duration, log *refusalLog) *subjectLimiter {
	l := newSubjectLimiter(maxListensPerSubject, wait, log)
	l.reason, l.msg = refusedListenPer, "too many open listen streams for this account, retry later"
	return l
}

// wrap returns next behind the per-subject limit. A request with no OAuth
// actor in its context (OAuth off) passes through.
func (l *subjectLimiter) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := actorFromContext(r.Context())
		if !ok || a.ID == "" {
			next.ServeHTTP(w, r)
			return
		}
		release, ok := l.acquire(r.Context(), a.ID)
		if !ok {
			l.log.note(l.reason)
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
			http.Error(w, l.msg, http.StatusTooManyRequests)
			return
		}
		defer release()
		next.ServeHTTP(w, r)
	})
}

func (l *subjectLimiter) acquire(ctx context.Context, subject string) (func(), bool) {
	l.mu.Lock()
	s := l.sems[subject]
	if s == nil {
		s = &subjectSem{ch: make(chan struct{}, l.per)}
		l.sems[subject] = s
	}
	s.users++
	l.mu.Unlock()
	done := func() {
		l.mu.Lock()
		s.users--
		if s.users == 0 {
			delete(l.sems, subject)
		}
		l.mu.Unlock()
	}
	wctx, cancel := context.WithTimeout(ctx, l.wait)
	defer cancel()
	if !acquire(wctx, s.ch) {
		done()
		return nil, false
	}
	return func() { <-s.ch; done() }, true
}

// refusalLog counts refusals by reason and writes a summary line at most once
// per interval. It never logs a request's content, headers or token.
type refusalLog struct {
	out      io.Writer
	interval time.Duration
	now      func() time.Time

	mu     sync.Mutex
	last   time.Time
	counts map[string]int
}

func newRefusalLog(out io.Writer, interval time.Duration) *refusalLog {
	return &refusalLog{out: out, interval: interval, now: time.Now, counts: map[string]int{}}
}

func (l *refusalLog) note(reason string) {
	if l == nil || l.out == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.counts[reason]++
	now := l.now()
	if !l.last.IsZero() && now.Sub(l.last) < l.interval {
		return
	}
	reasons := make([]string, 0, len(l.counts))
	total := 0
	for r, n := range l.counts {
		reasons = append(reasons, fmt.Sprintf("%s: %d", r, n))
		total += n
	}
	sort.Strings(reasons)
	_, _ = fmt.Fprintf(l.out, "scrim mcp: refused %d /mcp request(s) since the last report (%s)\n", total, strings.Join(reasons, ", "))
	l.last = now
	l.counts = map[string]int{}
}

// callsHeavyTool reports whether a JSON-RPC body (one message or a batch)
// calls a tool in heavyTools, read the way the scope gate reads it. A body it
// cannot read is reported false: the go-sdk middleware still takes the slot
// for whatever it dispatches.
func callsHeavyTool(body []byte) bool {
	trimmed := bytes.Trim(body, " \t\r\n")
	if len(trimmed) == 0 {
		return false
	}
	one := func(raw []byte) bool {
		method, _, tool, err := readRPCMessage(raw)
		return err == nil && method == "tools/call" && heavyTools[tool]
	}
	if trimmed[0] != '[' {
		return one(trimmed)
	}
	var msgs []json.RawMessage
	if json.Unmarshal(trimmed, &msgs) != nil {
		return false
	}
	for _, m := range msgs {
		if one(m) {
			return true
		}
	}
	return false
}
