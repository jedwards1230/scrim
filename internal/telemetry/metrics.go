package telemetry

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Metric names one thing that is measured. Make each with Counter or
// Histogram, once, as a package variable.
type Metric struct {
	name, unit, about string
	bounds            []float64 // of a histogram's buckets; nil for a counter
}

// Counter is a total that only grows.
func Counter(name, unit, about string) *Metric {
	return &Metric{name: name, unit: unit, about: about}
}

// Histogram counts how many values fall below each bound.
func Histogram(name, unit, about string, bounds ...float64) *Metric {
	return &Metric{name: name, unit: unit, about: about, bounds: bounds}
}

type gauge struct {
	*Metric
	read func() float64
}

// series is one metric with one set of attributes.
type series struct {
	attrs  []Attr
	sum    float64
	counts []uint64 // one for each bound and one above them all
	sent   bool     // a collector has it
}

// Record adds value to a counter, or counts it in a histogram. Give a metric's
// attributes in the same order every time.
func (t *Telemetry) Record(m *Metric, value float64, attrs ...Attr) {
	if t == nil || t.cfg.MetricsURL == "" {
		return
	}
	var key strings.Builder
	for _, a := range attrs {
		key.WriteString(a.key + "\x00" + a.text() + "\x00")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	all := t.series[m]
	if all == nil {
		all = make(map[string]*series)
		t.series[m] = all
	}
	s := all[key.String()]
	if s == nil {
		s = &series{attrs: slices.Clone(attrs)}
		if m.bounds != nil {
			s.counts = make([]uint64, len(m.bounds)+1)
		}
		all[key.String()] = s
	}
	s.sum += value
	if m.bounds != nil {
		at, _ := slices.BinarySearch(m.bounds, value) // a value on a bound is below it
		s.counts[at]++
	}
}

// Gauge has read called for the current value each time metrics are sent. Call
// it before Run.
func (t *Telemetry) Gauge(name, unit, about string, read func() float64) {
	if t == nil {
		return
	}
	t.gauges = append(t.gauges, gauge{&Metric{name: name, unit: unit, about: about}, read})
}

func (t *Telemetry) sendMetrics(ctx context.Context) {
	if t.cfg.MetricsURL == "" {
		return
	}
	now := time.Now()
	metrics, added := t.collect(now)
	t.collected = now
	if !t.send.post(ctx, t.cfg.MetricsURL, t.cfg.MetricsHeaders, metricsRequest{ResourceMetrics: []resourceMetrics{{
		Resource:     t.resource(t.cfg.Service),
		ScopeMetrics: []scopeMetrics{{Scope: scrimScope, Metrics: metrics}},
	}}}) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range added {
		s.sent = true
	}
}

// collect returns every metric as of now, and the series in it that no
// collector has yet. Each of those is preceded by a zero from when metrics were
// last collected. Without it a store that works out growth from one point to
// the next, as Prometheus does, never counts what a series starts with, and on
// a quiet hub that is much of what there is.
func (t *Telemetry) collect(now time.Time) (out []metric, added []*series) {
	for _, g := range t.gauges {
		value := g.read()
		out = append(out, metric{Name: g.name, Unit: g.unit, Description: g.about,
			Gauge: &points{DataPoints: []point{{Time: nanos(now), Value: &value}}}})
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for m, all := range t.series {
		data := &points{Temporality: cumulative}
		for _, s := range all {
			if !s.sent {
				zero := &series{attrs: s.attrs, counts: make([]uint64, len(s.counts))}
				data.DataPoints = append(data.DataPoints, t.point(m, zero, t.collected))
				added = append(added, s)
			}
			data.DataPoints = append(data.DataPoints, t.point(m, s, now))
		}
		one := metric{Name: m.name, Unit: m.unit, Description: m.about}
		if m.bounds == nil {
			data.Monotonic = true
			one.Sum = data
		} else {
			one.Histogram = data
		}
		out = append(out, one)
	}
	return out, added
}

func (t *Telemetry) point(m *Metric, s *series, at time.Time) point {
	p := point{Attributes: encodeAttrs(s.attrs), Start: nanos(t.started), Time: nanos(at)}
	sum := s.sum
	if m.bounds == nil {
		p.Value = &sum
		return p
	}
	p.Sum, p.Bounds = &sum, m.bounds
	var count uint64
	for _, n := range s.counts {
		count += n
		p.Buckets = append(p.Buckets, number(n))
	}
	p.Count = number(count)
	return p
}
