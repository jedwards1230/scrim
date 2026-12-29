package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"hash/maphash"
	"regexp"
	"time"
)

const (
	// spanBatch is how many spans are sent early rather than at the next tick.
	spanBatch = 512
	// maxSpans is how many may wait. More are dropped: a collector that is slow
	// or away must not cost the hub its memory.
	maxSpans = 4096
)

// SpanKind is which side of a call a span is.
type SpanKind int

// The kinds scrim uses, with OpenTelemetry's numbers.
const (
	Internal SpanKind = 1
	Server   SpanKind = 2
	Client   SpanKind = 3
)

// SpanID names a span in a trace.
type SpanID struct {
	Trace [16]byte
	Span  [8]byte
}

var traceparent = regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}$`)

// ParseTraceparent reads the W3C traceparent header.
func ParseTraceparent(header string) (SpanID, bool) {
	m := traceparent.FindStringSubmatch(header)
	if m == nil {
		return SpanID{}, false
	}
	var id SpanID
	_, _ = hex.Decode(id.Trace[:], []byte(m[1])) // the pattern leaves nothing to fail
	_, _ = hex.Decode(id.Span[:], []byte(m[2]))
	return id, id.Trace != [16]byte{} && id.Span != [8]byte{}
}

// Traceparent writes id as that header.
func (id SpanID) Traceparent() string {
	return "00-" + hex.EncodeToString(id.Trace[:]) + "-" + hex.EncodeToString(id.Span[:]) + "-01"
}

type span struct {
	id         SpanID
	parent     [8]byte // zero for the first span of a trace
	name       string
	kind       SpanKind
	start, end time.Time
	attrs      []Attr
	failed     bool
	browser    bool
}

// Span is a piece of work under way. A nil one is valid and does nothing.
type Span struct {
	t *Telemetry
	span
}

type spanKey struct{}

// Start begins a span and returns ctx with it in it. parent is the span of
// whoever asked for the work; the zero SpanID begins a new trace. The span is
// nil when its trace is not kept.
func (t *Telemetry) Start(ctx context.Context, name string, kind SpanKind, parent SpanID) (context.Context, *Span) {
	if t == nil || t.cfg.TracesURL == "" {
		return ctx, nil
	}
	id := SpanID{Trace: parent.Trace}
	if parent == (SpanID{}) {
		_, _ = rand.Read(id.Trace[:])
	}
	if !t.keeps(id.Trace) {
		return ctx, nil
	}
	_, _ = rand.Read(id.Span[:])
	s := &Span{t: t, span: span{id: id, parent: parent.Span, name: name, kind: kind, start: time.Now()}}
	return context.WithValue(ctx, spanKey{}, s), s
}

// Step times a part of the work whose span is in ctx. Call what it returns when
// that part is done. Without a span in ctx it does nothing.
func Step(ctx context.Context, name string) func() {
	parent, ok := ctx.Value(spanKey{}).(*Span)
	if !ok {
		return func() {}
	}
	_, s := parent.t.Start(ctx, name, Internal, parent.id)
	return func() { s.End(false) }
}

// keeps decides by the trace's own number, so that every span of a trace, the
// browser's too, gets the same answer. The seed is this hub's secret: a caller
// can send any number, but can't tell which ones are kept.
func (t *Telemetry) keeps(trace [16]byte) bool {
	if t.cfg.SampleRatio >= 1 {
		return true
	}
	return float64(maphash.Bytes(t.seed, trace[:])>>1) < t.cfg.SampleRatio*(1<<63)
}

// Current is the span in ctx, for a page or a request that carries on from it.
func Current(ctx context.Context) (SpanID, bool) {
	s, ok := ctx.Value(spanKey{}).(*Span)
	if !ok {
		return SpanID{}, false
	}
	return s.id, true
}

// End finishes the span.
func (s *Span) End(failed bool, attrs ...Attr) {
	if s == nil {
		return
	}
	s.end, s.failed, s.attrs = time.Now(), failed, attrs
	s.t.keep(s.span)
}

// BrowserSpan is one that a page timed.
type BrowserSpan struct {
	ID         SpanID
	Parent     [8]byte
	Name       string
	Kind       SpanKind
	Start, End time.Time
	Failed     bool
	Attrs      []Attr
}

// AddBrowserSpan takes in a span that a page timed.
func (t *Telemetry) AddBrowserSpan(b BrowserSpan) {
	if t == nil || t.cfg.TracesURL == "" || !t.keeps(b.ID.Trace) {
		return
	}
	t.keep(span{id: b.ID, parent: b.Parent, name: b.Name, kind: b.Kind, start: b.Start, end: b.End, attrs: b.Attrs, failed: b.Failed, browser: true})
}

func (t *Telemetry) keep(s span) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.spans) >= maxSpans {
		return
	}
	t.spans = append(t.spans, s)
	if len(t.spans) >= spanBatch {
		select {
		case t.full <- struct{}{}:
		default:
		}
	}
}

func (t *Telemetry) sendSpans(ctx context.Context) {
	t.mu.Lock()
	spans := t.spans
	t.spans = nil
	t.mu.Unlock()
	if len(spans) == 0 {
		return
	}
	var hub, browser []spanData
	for _, s := range spans {
		d := spanData{TraceID: hex.EncodeToString(s.id.Trace[:]), SpanID: hex.EncodeToString(s.id.Span[:]),
			Name: s.name, Kind: s.kind, Start: nanos(s.start), End: nanos(s.end), Attributes: encodeAttrs(s.attrs)}
		if s.parent != [8]byte{} {
			d.ParentSpanID = hex.EncodeToString(s.parent[:])
		}
		if s.failed {
			d.Status = &status{Code: statusError}
		}
		if s.browser {
			browser = append(browser, d)
		} else {
			hub = append(hub, d)
		}
	}
	var req tracesRequest
	for _, from := range []struct {
		service string
		spans   []spanData
	}{{t.cfg.Service, hub}, {t.cfg.Service + "-browser", browser}} {
		if len(from.spans) > 0 {
			req.ResourceSpans = append(req.ResourceSpans, resourceSpans{Resource: t.resource(from.service),
				ScopeSpans: []scopeSpans{{Scope: scrimScope, Spans: from.spans}}})
		}
	}
	t.send.post(ctx, t.cfg.TracesURL, t.cfg.TracesHeaders, req)
}
