// Package telemetry sends a hub's metrics and traces to an OpenTelemetry
// collector. A hub has none of it unless its operator asks (see FromEnv), and
// the local daemon never does.
//
// It speaks OTLP over HTTP as JSON, which every OpenTelemetry collector
// accepts, with the standard library alone: the official SDK and its exporters
// would add 10 MB and some twenty modules to a binary that is meant to stay
// small.
//
// What is sent holds to the logging rule (internal/logging): never a path, a
// canvas ID, a token, or who somebody is. A caller names a metric or a span
// with a constant and describes it with values from closed sets, such as the
// route pattern in place of the path. That also keeps the number of series
// bounded, so nothing here has to cap it.
package telemetry

import (
	"context"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/version"
)

const (
	metricsEvery = time.Minute
	spansEvery   = 5 * time.Second
	// lastSend bounds what a stopping hub spends on what is still unsent.
	lastSend = 3 * time.Second
)

// Telemetry collects and sends. A nil one is valid and does nothing, so a
// caller need not ask whether telemetry is on.
type Telemetry struct {
	cfg     Config
	started time.Time
	// collected is when metrics were last collected, or started. Only Run's
	// goroutine uses it.
	collected time.Time
	send      sender

	mu     sync.Mutex
	series map[*Metric]map[string]*series
	gauges []gauge
	spans  []span
	full   chan struct{} // a batch of spans is waiting
}

// New returns a Telemetry that sends what cfg asks for once Run is called.
func New(cfg Config) *Telemetry {
	now := time.Now()
	return &Telemetry{
		cfg:       cfg,
		started:   now,
		collected: now,
		send:      newSender(cfg.Headers),
		series:    make(map[*Metric]map[string]*series),
		full:      make(chan struct{}, 1),
	}
}

// Browser reports whether browsers are to send what they measure.
func (t *Telemetry) Browser() bool { return t != nil && t.cfg.Browser }

// Run sends until ctx is done, and then once more. A batch that cannot be
// delivered is dropped: metrics are running totals, so the next one makes up
// for it, and a trace is not worth holding memory for.
func (t *Telemetry) Run(ctx context.Context) {
	metrics, spans := time.NewTicker(metricsEvery), time.NewTicker(spansEvery)
	defer metrics.Stop()
	defer spans.Stop()
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), lastSend)
			defer cancel()
			t.sendSpans(last)
			t.sendMetrics(last)
			return
		case <-metrics.C:
			t.sendMetrics(ctx)
		case <-spans.C:
			t.sendSpans(ctx)
		case <-t.full:
			t.sendSpans(ctx)
		}
	}
}

// resource says which program the data is from.
func (t *Telemetry) resource(service string) resource {
	attrs := []Attr{String("service.name", service), String("service.version", version.Short())}
	return resource{Attributes: encodeAttrs(append(attrs, t.cfg.Attributes...))}
}

var scrimScope = scope{Name: "github.com/jedwards1230/scrim"}
