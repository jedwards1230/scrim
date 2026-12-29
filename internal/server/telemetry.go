package server

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/telemetry"
)

// Telemetry (PRD §9): a hub whose operator asked for it measures its requests,
// and how long people's browsers take and are used, and sends that to an
// OpenTelemetry collector. Nothing here names a canvas, a file or a person: a
// request is known by its route's pattern, and what a page sends is held to the
// closed sets below. With it off, no page and no answer differs by a byte.

// HTTP metrics and spans follow OpenTelemetry's names, so a dashboard made for
// any other service works for this one.
var (
	requestSeconds = telemetry.Histogram("http.server.request.duration", "s", "How long requests take.",
		.005, .01, .025, .05, .075, .1, .25, .5, .75, 1, 2.5, 5, 7.5, 10)

	activeSeconds = telemetry.Counter("scrim.browser.active.time", "s", "How long people are active on a canvas's page.")
	browserErrors = telemetry.Counter("scrim.browser.errors", "{error}", "Uncaught script errors on a canvas's page.")
)

// timing is something a page times. It is also a span when it names a trace.
type timing struct {
	metric *telemetry.Metric
	span   string
	kind   telemetry.SpanKind
	max    time.Duration
}

var timings = map[string]timing{
	"page.open": {
		metric: telemetry.Histogram("scrim.browser.page.open.duration", "s", "From following a link to a canvas until its page shows.", .1, .25, .5, 1, 2, 3, 5, 10, 30),
		span:   "open canvas", kind: telemetry.Internal, max: 5 * time.Minute,
	},
	"editor.open": {
		metric: telemetry.Histogram("scrim.browser.editor.open.duration", "s", "From pressing Edit until the editor can be typed in.", .25, .5, 1, 2, 3, 5, 10, 20, 30, 60),
		span:   "open editor", kind: telemetry.Internal, max: 5 * time.Minute,
	},
	"editor.save": {
		metric: telemetry.Histogram("scrim.browser.editor.save.duration", "s", "From sending a save until its answer.", .05, .1, .25, .5, 1, 2, 5, 10, 30),
		span:   "save", kind: telemetry.Client, max: 5 * time.Minute,
	},
	"editor.key": {
		metric: telemetry.Histogram("scrim.browser.editor.key.delay", "s", "From pressing a key until the screen has it.", .016, .033, .05, .1, .2, .5, 1, 2),
		max:    time.Minute,
	},
	"editor.session": {
		metric: telemetry.Histogram("scrim.browser.editor.session.active.time", "s", "How long a person was active in the editor before leaving it.", 10, 30, 60, 120, 300, 600, 1200, 1800, 3600),
		max:    24 * time.Hour,
	},
}

var (
	telemetryDevices    = map[string]bool{"phone": true, "tablet": true, "desktop": true}
	telemetryActivities = map[string]bool{"read": true, "edit": true, "comment": true}
	// telemetryOutcomes says which outcomes are failures.
	telemetryOutcomes = map[string]bool{"ok": false, "clash": false, "refused": true, "offline": true, "failed": true}
	telemetryMethods  = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "OPTIONS": true}
	// unmeasuredRoutes are the live-reload stream, which lasts as long as its
	// page is open, and requests nobody waits for.
	unmeasuredRoutes = map[string]bool{"/c/{id}/__events": true, healthzPath: true, readyzPath: true, telemetryPath: true}
)

func (s *Server) startTelemetry(cfg telemetry.Config) {
	s.telemetry = telemetry.New(cfg)
	s.telemetryLimiter = newRateLimiter(30, 1, storageLimiterKeys)
	s.telemetry.Gauge("scrim.viewers", "{page}", "Open canvas pages.", func() float64 { return float64(s.hub.clientCount()) })
	s.telemetry.Gauge("scrim.canvases", "{canvas}", "Canvases on the hub.", func() float64 {
		entries, _ := os.ReadDir(s.canvasesDir)
		n := 0
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				n++
			}
		}
		return float64(n)
	})
}

// withTelemetry measures every request, the gate's refusals included, so it
// wraps the gate. mux only says which route a request is for.
func (s *Server) withTelemetry(mux *http.ServeMux, next http.Handler) http.Handler {
	if s.telemetry == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		_, route, _ := strings.Cut(pattern, " ")
		route = strings.TrimSuffix(route, "{$}")
		if unmeasuredRoutes[route] {
			next.ServeHTTP(w, r)
			return
		}
		method := r.Method
		if !telemetryMethods[method] {
			method = "_OTHER"
		}
		attrs := []telemetry.Attr{telemetry.String("http.request.method", method)}
		if route != "" {
			attrs = append(attrs, telemetry.String("http.route", route))
		}
		parent, _ := telemetry.ParseTraceparent(r.Header.Get("traceparent"))
		ctx, span := s.telemetry.Start(r.Context(), strings.TrimSpace(method+" "+route), telemetry.Server, parent)
		answer := &answerWriter{ResponseWriter: w}
		start, returned := time.Now(), false
		defer func() {
			status := answer.status
			if status == 0 {
				status = http.StatusOK
				if !returned { // the handler panicked
					status = http.StatusInternalServerError
				}
			}
			attrs = append(attrs, telemetry.Int("http.response.status_code", status))
			s.telemetry.Record(requestSeconds, time.Since(start).Seconds(), attrs...)
			span.End(status >= 500 || !returned, attrs...)
		}()
		next.ServeHTTP(answer, r.WithContext(ctx))
		returned = true
	})
}

// answerWriter remembers the status an answer was given.
type answerWriter struct {
	http.ResponseWriter
	status int
}

func (w *answerWriter) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the connection.
func (w *answerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// telemetryPath takes what a page measured. The scripts that send it are in
// telemetry.html.tmpl and edit.html.tmpl.
const telemetryPath = "/__telemetry"

const (
	maxTelemetryBytes   = 32 << 10
	maxTelemetryTimings = 100
	// maxActiveSeconds is more than a page counts between two batches.
	maxActiveSeconds = 600
)

type browserTelemetry struct {
	Device string             `json:"device"`
	Active map[string]float64 `json:"active"` // seconds, by activity
	Errors int                `json:"errors"`
	Timed  []struct {
		Name    string  `json:"name"`
		MS      float64 `json:"ms"`
		Outcome string  `json:"outcome"`
		Bytes   int     `json:"bytes"` // the file's size
		// Ago is how long before the batch was sent it ended, in ms. A time of
		// day would be the browser's, which may be wrong.
		Ago   float64 `json:"ago"`
		Trace string  `json:"trace"` // the span itself, as a traceparent
		// Parent is the span it is part of, in the same trace.
		Parent string `json:"parent"`
	} `json:"timed"`
}

// handleBrowserTelemetry takes in what a page measured. It is the browser's
// word, so it is held to known names and possible values, and what isn't is
// left out: the page may also be from before an upgrade. It says nothing about
// who sent it, and nothing here looks.
func (s *Server) handleBrowserTelemetry(w http.ResponseWriter, r *http.Request) {
	caller := sessionIDFrom(r.Context())
	if s.oidcAuth != nil && caller == "" {
		http.Error(w, "forbidden: only a browser session sends this", http.StatusForbidden)
		return
	}
	if caller == "" {
		if ip, err := clientIP(r); err == nil {
			caller = ip.String()
		}
	}
	if _, ok := s.telemetryLimiter.allow(caller); !ok {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	var got browserTelemetry
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTelemetryBytes)).Decode(&got); err != nil || !telemetryDevices[got.Device] {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	device := telemetry.String("scrim.device", got.Device)
	for activity, seconds := range got.Active {
		if telemetryActivities[activity] && seconds > 0 && seconds <= maxActiveSeconds {
			s.telemetry.Record(activeSeconds, seconds, telemetry.String("scrim.activity", activity), device)
		}
	}
	if got.Errors > 0 {
		s.telemetry.Record(browserErrors, float64(min(got.Errors, 100)), device)
	}
	now := time.Now()
	for _, t := range got.Timed[:min(len(got.Timed), maxTelemetryTimings)] {
		known, ok := timings[t.Name]
		took := time.Duration(t.MS * float64(time.Millisecond))
		if !ok || t.MS < 0 || t.MS > float64(known.max.Milliseconds()) {
			continue
		}
		attrs := []telemetry.Attr{device}
		failed, ok := telemetryOutcomes[t.Outcome]
		if ok {
			attrs = append(attrs, telemetry.String("scrim.outcome", t.Outcome))
		}
		if t.Bytes > 0 {
			attrs = append(attrs, telemetry.String("scrim.file.size", fileSize(t.Bytes)))
		}
		s.telemetry.Record(known.metric, took.Seconds(), attrs...)

		id, ok := telemetry.ParseTraceparent(t.Trace)
		if known.span == "" || !ok || t.Ago < 0 || t.Ago > float64(time.Hour.Milliseconds()) {
			continue
		}
		end := now.Add(-time.Duration(t.Ago * float64(time.Millisecond)))
		span := telemetry.BrowserSpan{ID: id, Name: known.span, Kind: known.kind, Start: end.Add(-took), End: end, Failed: failed, Attrs: attrs}
		if parent, ok := telemetry.ParseTraceparent(t.Parent); ok && parent.Trace == id.Trace {
			span.Parent = parent.Span
		}
		s.telemetry.AddBrowserSpan(span)
	}
	w.WriteHeader(http.StatusNoContent)
}

// fileSize puts a size in one of a few groups, named by their upper end.
func fileSize(bytes int) string {
	for _, kb := range []int{10, 50, 200, 500, 1024} {
		if bytes <= kb<<10 {
			return strconv.Itoa(kb) + "KB"
		}
	}
	return "larger"
}
