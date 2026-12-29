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
	"hash/maphash"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/version"
)

const (
	metricsEvery = time.Minute
	spansEvery   = 5 * time.Second
	// lastSend bounds each thing a stopping hub waits for: what is on its way,
	// then the last spans, then the last metrics.
	lastSend = 2 * time.Second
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
	seed      maphash.Seed // see keeps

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
		send:      newSender(),
		seed:      maphash.MakeSeed(),
		series:    make(map[*Metric]map[string]*series),
		full:      make(chan struct{}, 1),
	}
}

// Browser reports whether browsers are to send what they measure.
func (t *Telemetry) Browser() bool { return t != nil && t.cfg.Browser }

// EveryBrowser reports whether that includes one that asks not to be tracked.
func (t *Telemetry) EveryBrowser() bool { return t != nil && t.cfg.EveryBrowser }

// Run sends until ctx is done, and then once more. A batch that cannot be
// delivered is dropped: metrics are running totals, so the next one makes up
// for it, and a trace is not worth holding memory for.
func (t *Telemetry) Run(ctx context.Context) {
	metrics, spans := time.NewTicker(metricsEvery), time.NewTicker(spansEvery)
	defer metrics.Stop()
	defer spans.Stop()
	// What is on its way when the hub stops gets a little longer to arrive.
	sending, giveUp := context.WithCancel(context.WithoutCancel(ctx))
	defer giveUp()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(lastSend, giveUp) })()
	for {
		select {
		case <-ctx.Done():
			for _, send := range []func(context.Context){t.sendSpans, t.sendMetrics} {
				last, cancel := context.WithTimeout(context.WithoutCancel(ctx), lastSend)
				send(last)
				cancel()
			}
			return
		case <-metrics.C:
			if ctx.Err() == nil { // or it is the last send's to do
				t.sendMetrics(sending)
			}
		case <-spans.C:
			if ctx.Err() == nil {
				t.sendSpans(sending)
			}
		case <-t.full:
			if ctx.Err() == nil {
				t.sendSpans(sending)
			}
		}
	}
}

// resource says which program the data is from.
func (t *Telemetry) resource(service string) resource {
	attrs := []Attr{String("service.name", service), String("service.version", version.Short())}
	return resource{Attributes: encodeAttrs(append(attrs, t.cfg.Attributes...))}
}

var scrimScope = scope{Name: "github.com/jedwards1230/scrim"}
