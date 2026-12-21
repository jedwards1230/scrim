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
//     HTTP response has been written, because the response is the copy that
//     lives longest.
//   - With OAuth on, one subject may have at most maxPerSubject requests in
//     flight (subjectLimiter), so one account cannot take every slot.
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

// heavyTools are the tools that hold a whole file (or a packed canvas) in
// memory while they run: the file itself, plus its encoded result or its
// decoded arguments.
var heavyTools = map[string]bool{
	"read_file":  true,
	"write_file": true,
	"edit_file":  true,
	"push":       true,
}

// Reasons a request is refused, as logged.
const (
	refusedAll      = "all request slots busy"
	refusedLarge    = "all large-body slots busy"
	refusedHeavy    = "all file-tool slots busy"
	refusedSubject  = "per-subject limit reached"
	refusedOversize = "body over the size cap"
	refusedSlowBody = "body not received in time"
)

// admission is the /mcp admission controller. The zero value is unusable;
// build one with newAdmission.
type admission struct {
	all   chan struct{}
	large chan struct{}
	heavy chan struct{}
	// promoting bounds requests of unknown length that turned out large and
	// are waiting for a large slot, each holding up to largeBodyBytes.
	promoting chan struct{}

	wait      time.Duration
	smallRead time.Duration
	largeRead time.Duration
	log       *refusalLog
}

// admissionLimits sizes an admission controller.
type admissionLimits struct {
	inFlight, largeInFlight, heavyInFlight int
	wait                                   time.Duration
	smallRead, largeRead                   time.Duration
}

// defaultAdmissionLimits are the limits /mcp is served with.
var defaultAdmissionLimits = admissionLimits{
	inFlight:      maxInFlight,
	largeInFlight: maxLargeInFlight,
	heavyInFlight: maxHeavyInFlight,
	wait:          admissionWait,
	smallRead:     bodyReadTimeout,
	largeRead:     largeBodyReadTimeout,
}

func newAdmission(l admissionLimits, logTo io.Writer) *admission {
	return &admission{
		all:       make(chan struct{}, l.inFlight),
		large:     make(chan struct{}, l.largeInFlight),
		heavy:     make(chan struct{}, l.heavyInFlight),
		promoting: make(chan struct{}, l.inFlight),
		wait:      l.wait,
		smallRead: l.smallRead,
		largeRead: l.largeRead,
		log:       newRefusalLog(logTo, refusalLogInterval),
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
		ctx, cancel := context.WithTimeout(r.Context(), a.wait)
		defer cancel()
		var held slots
		defer held.releaseAll()

		// A large request takes its large slot first, so one waiting for a
		// large slot holds no general slot and cannot crowd out small ones.
		large := r.ContentLength > largeBodyBytes
		if large && !held.take(ctx, a.large) {
			a.refuse(w, http.StatusServiceUnavailable, refusedLarge)
			return
		}
		if !held.take(ctx, a.all) {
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
				// A fresh wait: reading the prefix may have used up ctx.
				pctx, pcancel := context.WithTimeout(r.Context(), a.wait)
				reason, ok := a.promote(pctx, &held)
				pcancel()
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
		switch {
		case isTimeout(err):
			a.refuse(w, http.StatusRequestTimeout, refusedSlowBody)
			return
		case err != nil:
			w.Header().Set("Connection", "close")
			http.Error(w, "could not read request body", http.StatusBadRequest)
			return
		case len(body) > maxRPCBodyBytes:
			a.refuse(w, http.StatusRequestEntityTooLarge, refusedOversize)
			return
		}
		r.Body = &bufferedBody{Reader: bytes.NewReader(body), buf: body}

		// The heavy-tool middleware (heavyToolMiddleware) adds its slots to
		// this hold, and they are released only once the response is written.
		hold := &heavyHold{sem: a.heavy}
		defer hold.release()
		if callsHeavyTool(body) {
			// Take the heavy slot here, before the general one, as a large
			// request does, so a call waiting for a heavy slot holds no
			// general slot and cannot crowd out light calls. The
			// middleware claims it when the SDK dispatches the call.
			hctx, hcancel := context.WithTimeout(r.Context(), a.wait)
			held.drop(a.all)
			okHeavy := acquire(hctx, a.heavy)
			if okHeavy {
				hold.prepaid()
			}
			okAll := okHeavy && held.take(hctx, a.all)
			hcancel()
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

// promote trades the general slot held by a request of unknown length that
// turned out large for a large slot and a general one, taken in that order.
func (a *admission) promote(ctx context.Context, held *slots) (string, bool) {
	select {
	case a.promoting <- struct{}{}:
	default:
		return refusedLarge, false
	}
	defer func() { <-a.promoting }()
	held.drop(a.all)
	if !held.take(ctx, a.large) {
		return refusedLarge, false
	}
	if !held.take(ctx, a.all) {
		return refusedAll, false
	}
	return "", true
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
	case http.StatusRequestTimeout:
		msg = "request body not received in time"
	}
	http.Error(w, msg, status)
}

// heavyToolMiddleware is go-sdk receiving middleware that makes a call to a
// tool in heavyTools take a heavy slot first. Over HTTP the slot joins the
// request's heavyHold, so it is released after the response is written. With
// no hold in the context (stdio), it is released when the call returns. A
// call that finds no slot within the wait is answered with a tool error the
// agent can read and retry.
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
		wctx, cancel := context.WithTimeout(ctx, a.wait)
		got := acquire(wctx, a.heavy)
		cancel()
		if !got {
			a.log.note(refusedHeavy)
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
					"server busy: too many file operations in progress; retry in %d seconds", retryAfterSeconds)}},
			}, nil
		}
		if !hasHold || !h.add() {
			// No hold (stdio), or one already released: this call releases
			// its own slot.
			defer func() { <-a.heavy }()
		}
		return next(ctx, method, req)
	}
}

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
}

// prepaid records a slot admission took for this request.
func (h *heavyHold) prepaid() {
	h.mu.Lock()
	h.n++
	h.spare++
	h.mu.Unlock()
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
	h.mu.Unlock()
	for range n {
		<-h.sem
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

// subjectLimiter bounds the concurrent /mcp requests of one OAuth subject.
// It runs after the bearer is validated and before admission, so a request it
// refuses has taken no slot and read no body.
type subjectLimiter struct {
	per  int
	wait time.Duration
	log  *refusalLog

	mu   sync.Mutex
	sems map[string]*subjectSem
}

type subjectSem struct {
	ch    chan struct{}
	users int
}

func newSubjectLimiter(per int, wait time.Duration, log *refusalLog) *subjectLimiter {
	return &subjectLimiter{per: per, wait: wait, log: log, sems: map[string]*subjectSem{}}
}

// wrap returns next behind the per-subject limit. A request with no OAuth
// actor in its context (OAuth off) passes through.
func (l *subjectLimiter) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := oauthActorFromContext(r.Context())
		if !ok || a.ID == "" {
			next.ServeHTTP(w, r)
			return
		}
		release, ok := l.acquire(r.Context(), a.ID)
		if !ok {
			l.log.note(refusedSubject)
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
			http.Error(w, "too many concurrent requests for this account, retry later", http.StatusTooManyRequests)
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
