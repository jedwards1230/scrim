package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/logging"
)

func env(pairs ...string) func(string) string {
	return func(name string) string {
		for i := 0; i < len(pairs); i += 2 {
			if pairs[i] == name {
				return pairs[i+1]
			}
		}
		return ""
	}
}

const at = "OTEL_EXPORTER_OTLP_ENDPOINT"

func TestFromEnv(t *testing.T) {
	for name, tc := range map[string]struct {
		signals string
		env     func(string) string
		want    *Config
	}{
		"nothing asked for": {"", env(at, "http://c:4318"), nil},
		"metrics": {"metrics", env(at, "http://c:4318"),
			&Config{MetricsURL: "http://c:4318/v1/metrics", Service: "scrim-hub", SampleRatio: 1, MetricsHeaders: http.Header{}}},
		"everything": {" metrics, traces,browser ", env(at, "https://c/otlp/"),
			&Config{MetricsURL: "https://c/otlp/v1/metrics", TracesURL: "https://c/otlp/v1/traces", Browser: true, Service: "scrim-hub", SampleRatio: 1, MetricsHeaders: http.Header{}, TracesHeaders: http.Header{}}},
		"every browser": {"metrics,every-browser", env(at, "http://c:4318"),
			&Config{MetricsURL: "http://c:4318/v1/metrics", Browser: true, EveryBrowser: true, Service: "scrim-hub", SampleRatio: 1, MetricsHeaders: http.Header{}}},
		"an address of its own is used as it is": {"metrics,traces", env(at, "http://c:4318", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://t/in"),
			&Config{MetricsURL: "http://c:4318/v1/metrics", TracesURL: "http://t/in", Service: "scrim-hub", SampleRatio: 1, MetricsHeaders: http.Header{}, TracesHeaders: http.Header{}}},
		"the rest of the standard variables": {"traces", env(at, "http://c:4318",
			"OTEL_EXPORTER_OTLP_PROTOCOL", "http/json",
			"OTEL_EXPORTER_OTLP_HEADERS", "authorization=Bearer%20abc, x-team=a",
			"OTEL_RESOURCE_ATTRIBUTES", "service.name=other,deployment.environment.name=home",
			"OTEL_SERVICE_NAME", "canvases",
			"OTEL_TRACES_SAMPLER", "parentbased_traceidratio", "OTEL_TRACES_SAMPLER_ARG", "0.25"),
			&Config{TracesURL: "http://c:4318/v1/traces", Service: "canvases", SampleRatio: 0.25,
				TracesHeaders: http.Header{"Authorization": {"Bearer abc"}, "X-Team": {"a"}},
				Attributes:    []Attr{String("deployment.environment.name", "home")}}},
		"a signal's own variables replace the general ones": {"metrics,traces", env(at, "http://c:4318",
			"OTEL_EXPORTER_OTLP_PROTOCOL", "grpc",
			"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "http/json", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/json",
			"OTEL_EXPORTER_OTLP_HEADERS", "x-key=all,x-team=a", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "x-key=traces"),
			&Config{MetricsURL: "http://c:4318/v1/metrics", TracesURL: "http://c:4318/v1/traces", Service: "scrim-hub", SampleRatio: 1,
				MetricsHeaders: http.Header{"X-Key": {"all"}, "X-Team": {"a"}}, TracesHeaders: http.Header{"X-Key": {"traces"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := FromEnv(tc.signals, tc.env)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestFromEnvRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		signals string
		env     func(string) string
		says    string
	}{
		"an unknown signal":           {"metrics,logs", env(at, "http://c"), `"logs"`},
		"every-browser alone":         {"every-browser", env(at, "http://c"), "metrics, traces or both"},
		"browser alone":               {"browser", env(at, "http://c"), "metrics, traces or both"},
		"no address":                  {"metrics", env(), at},
		"an address with no scheme":   {"metrics", env(at, "c:4318"), at},
		"gRPC":                        {"metrics", env(at, "http://c", "OTEL_EXPORTER_OTLP_PROTOCOL", "grpc"), "http/json"},
		"a sampler it doesn't know":   {"traces", env(at, "http://c", "OTEL_TRACES_SAMPLER", "jaeger_remote"), "jaeger_remote"},
		"a ratio above one":           {"traces", env(at, "http://c", "OTEL_TRACES_SAMPLER", "traceidratio", "OTEL_TRACES_SAMPLER_ARG", "7"), "0 to 1"},
		"a header that isn't a pair":  {"metrics", env(at, "http://c", "OTEL_EXPORTER_OTLP_HEADERS", "s3cret"), "HEADERS"},
		"gRPC for one signal":         {"metrics,traces", env(at, "http://c", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "grpc"), "TRACES_PROTOCOL"},
		"a header with a colon":       {"metrics", env(at, "http://c", "OTEL_EXPORTER_OTLP_HEADERS", "Authorization: Basic s3cret="), "HEADERS"},
		"a header of two lines":       {"traces", env(at, "http://c", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "x-key=s3cret%0Ax"), "TRACES_HEADERS"},
		"a password in a bad address": {"metrics", env(at, "ftp://me:s3cret@c"), at},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := FromEnv(tc.signals, tc.env)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("error = %v, want one that says %q", err, tc.says)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the error quotes a secret: %v", err)
			}
		})
	}
}

func TestSummaryNamesNoSecret(t *testing.T) {
	cfg, err := FromEnv("metrics,traces,browser", env(at, "http://me:s3cret@c:4318", "OTEL_EXPORTER_OTLP_HEADERS", "authorization=s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Summary(), "telemetry: sending metrics, traces, browser timings to c:4318"; got != want {
		t.Errorf("Summary() = %q, want %q", got, want)
	}
}

// collector is an OTLP endpoint that keeps what it is sent.
type collector struct {
	*httptest.Server
	mu     sync.Mutex
	bodies map[string][]string
	header http.Header
}

func newCollector(t *testing.T) *collector {
	c := &collector{bodies: make(map[string][]string)}
	c.Server = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.bodies[r.URL.Path] = append(c.bodies[r.URL.Path], string(body))
		c.header = r.Header
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *collector) config() Config {
	return Config{MetricsURL: c.URL + "/v1/metrics", TracesURL: c.URL + "/v1/traces", Service: "scrim-hub", SampleRatio: 1,
		MetricsHeaders: http.Header{"Authorization": {"Bearer abc"}}, TracesHeaders: http.Header{"Authorization": {"Bearer abc"}}}
}

// flush has t send what it has, as a stopping hub does.
func flush(t *Telemetry) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	t.Run(ctx)
}

func TestSendsWhatOTLPDescribes(t *testing.T) {
	c := newCollector(t)
	tel := New(c.config())
	took := Histogram("took", "s", "How long.", 1, 5)
	saves := Counter("saves", "{save}", "How many.")
	tel.Gauge("open", "{page}", "Open now.", func() float64 { return 0 })
	for _, v := range []float64{0.5, 1, 3, 9} {
		tel.Record(took, v, String("route", "/c/{id}/"), Int("status", 200))
	}
	tel.Record(saves, 1)
	tel.Record(saves, 2)

	asked, _ := ParseTraceparent("00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	ctx, span := tel.Start(context.Background(), "GET /c/{id}/", Server, asked)
	Step(ctx, "a part")()
	span.End(true, Int("status", 500))
	flush(tel)

	var metrics metricsRequest
	if err := json.Unmarshal([]byte(c.bodies["/v1/metrics"][0]), &metrics); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]metric)
	for _, m := range metrics.ResourceMetrics[0].ScopeMetrics[0].Metrics {
		got[m.Name] = m
	}
	h := got["took"].Histogram.DataPoints[1] // after its zero
	if h.Count != "4" || *h.Sum != 13.5 || !reflect.DeepEqual(h.Buckets, []string{"2", "1", "1"}) || !reflect.DeepEqual(h.Bounds, []float64{1, 5}) {
		t.Errorf("histogram = %+v", h)
	}
	if got["took"].Histogram.Temporality != cumulative || h.Start == "" || h.Time == "" {
		t.Errorf("histogram is not a running total with its times: %+v", got["took"].Histogram)
	}
	if s := got["saves"].Sum; *s.DataPoints[1].Value != 3 || !s.Monotonic || s.Temporality != cumulative {
		t.Errorf("counter = %+v", s)
	}
	if g := got["open"].Gauge; *g.DataPoints[0].Value != 0 {
		t.Errorf("gauge = %+v", g)
	}
	for _, want := range []string{`{"key":"status","value":{"intValue":"200"}}`, `{"key":"service.name","value":{"stringValue":"scrim-hub"}}`, `"asDouble":0`} {
		if !strings.Contains(c.bodies["/v1/metrics"][0], want) {
			t.Errorf("metrics lack %s:\n%s", want, c.bodies["/v1/metrics"][0])
		}
	}

	var traces tracesRequest
	if err := json.Unmarshal([]byte(c.bodies["/v1/traces"][0]), &traces); err != nil {
		t.Fatal(err)
	}
	spans := traces.ResourceSpans[0].ScopeSpans[0].Spans
	part, whole := spans[0], spans[1]
	if whole.TraceID != "0af7651916cd43dd8448eb211c80319c" || whole.ParentSpanID != "b7ad6b7169203331" || whole.Kind != Server || whole.Status.Code != statusError {
		t.Errorf("span = %+v", whole)
	}
	if part.TraceID != whole.TraceID || part.ParentSpanID != whole.SpanID || part.Kind != Internal || part.Status != nil {
		t.Errorf("part = %+v of %+v", part, whole)
	}
	if c.header.Get("Authorization") != "Bearer abc" || c.header.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", c.header)
	}
}

func TestOffDoesNothing(t *testing.T) {
	var off *Telemetry
	off.Record(Counter("a", "", ""), 1)
	off.Gauge("b", "", "", func() float64 { t.Error("read"); return 0 })
	off.AddBrowserSpan(BrowserSpan{})
	ctx, span := off.Start(context.Background(), "c", Server, SpanID{})
	span.End(false)
	Step(ctx, "d")()
	if _, ok := Current(ctx); ok || off.Browser() {
		t.Error("a nil Telemetry is on")
	}

	// Only what was asked for is sent.
	c := newCollector(t)
	cfg := c.config()
	cfg.TracesURL = ""
	tel := New(cfg)
	_, span = tel.Start(context.Background(), "c", Server, SpanID{})
	span.End(false)
	flush(tel)
	if len(c.bodies) != 1 || c.bodies["/v1/metrics"] == nil {
		t.Errorf("sent %v, want metrics alone", c.bodies)
	}
}

func TestSamplingKeepsWholeTraces(t *testing.T) {
	c := newCollector(t)
	cfg := c.config()
	cfg.SampleRatio = 0.25
	tel := New(cfg)
	kept := 0
	for range 4000 {
		ctx, span := tel.Start(context.Background(), "a", Server, SpanID{})
		id, ok := Current(ctx)
		if ok != (span != nil) {
			t.Fatal("ctx and span disagree")
		}
		if ok {
			kept++
			if !tel.keeps(id.Trace) {
				t.Fatal("a browser's span of a kept trace would be dropped")
			}
		}
	}
	if kept < 800 || kept > 1200 {
		t.Errorf("kept %d of 4000, want about 1000", kept)
	}
	// Whoever calls can't pick a number that is always kept, or never.
	for _, tail := range []byte{0x00, 0xff} {
		kept := 0
		for range 400 {
			if New(cfg).keeps([16]byte{0: 1, 8: tail, 9: tail, 10: tail, 11: tail, 12: tail, 13: tail, 14: tail, 15: tail}) {
				kept++
			}
		}
		if kept < 50 || kept > 150 {
			t.Errorf("400 hubs, %d keep a trace that ends in %x, want about 100", kept, tail)
		}
	}
	cfg.SampleRatio = 0
	if _, span := New(cfg).Start(context.Background(), "a", Server, SpanID{}); span != nil {
		t.Error("a ratio of 0 keeps a trace")
	}
}

func TestParseTraceparentRefuses(t *testing.T) {
	for _, header := range []string{"", "x", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331", "00-0AF7651916CD43DD8448EB211C80319C-b7ad6b7169203331-01",
		"00-00000000000000000000000000000000-b7ad6b7169203331-01", "00-0af7651916cd43dd8448eb211c80319c-0000000000000000-01"} {
		if _, ok := ParseTraceparent(header); ok {
			t.Errorf("accepted %q", header)
		}
	}
}

// What a series starts with counts as growth from zero, once a collector has
// been told of the series and not again.
func TestNewSeriesStartsAtZero(t *testing.T) {
	c := newCollector(t)
	tel := New(c.config())
	saves := Counter("saves", "{save}", "How many.")
	sent := func() (values []float64, times []string) {
		t.Helper()
		flush(tel)
		bodies := c.bodies["/v1/metrics"]
		var req metricsRequest
		if err := json.Unmarshal([]byte(bodies[len(bodies)-1]), &req); err != nil {
			t.Fatal(err)
		}
		for _, p := range req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].Sum.DataPoints {
			values, times = append(values, *p.Value), append(times, p.Time)
		}
		return values, times
	}

	tel.Record(saves, 2)
	there := tel.cfg.MetricsURL
	tel.cfg.MetricsURL = "http://127.0.0.1:1/v1/metrics"
	flush(tel)
	missed := nanos(tel.collected)
	tel.cfg.MetricsURL = there
	if values, times := sent(); !slices.Equal(values, []float64{0, 2}) || times[0] != missed || times[1] <= times[0] {
		t.Errorf("a new series is sent as %v at %v, want 0 at %s and then 2", values, times, missed)
	}
	tel.Record(saves, 1)
	if values, _ := sent(); !slices.Equal(values, []float64{3}) {
		t.Errorf("a known series is sent as %v, want 3 alone", values)
	}
}

// A collector that is away costs the hub neither memory nor a full log, and
// what it says never has the address or a credential in it.
func TestCollectorAway(t *testing.T) {
	var log bytes.Buffer
	logging.SetOutput(&log)
	defer logging.SetOutput(os.Stderr)
	tel := New(Config{MetricsURL: "http://me:s3cret@127.0.0.1:1/v1/metrics", TracesURL: "http://me:s3cret@127.0.0.1:1/v1/traces", SampleRatio: 1})
	for range maxSpans + 10 {
		_, span := tel.Start(context.Background(), "a", Server, SpanID{})
		span.End(false)
	}
	if len(tel.spans) != maxSpans {
		t.Errorf("%d spans wait, want at most %d", len(tel.spans), maxSpans)
	}
	flush(tel)
	flush(tel)
	if n := strings.Count(log.String(), "\n"); n != 1 || strings.Contains(log.String(), "s3cret") {
		t.Errorf("logged %d lines:\n%s", n, log.String())
	}
}

func TestCredentialIsNotSentOn(t *testing.T) {
	other := newCollector(t)
	from := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer from.Close()
	logging.SetOutput(io.Discard)
	defer logging.SetOutput(os.Stderr)
	tel := New(Config{MetricsURL: from.URL, MetricsHeaders: http.Header{"X-Key": {"s3cret"}}})
	flush(tel)
	if len(other.bodies) != 0 {
		t.Error("followed a redirect with the credential")
	}
}

// A batch on its way when the hub stops arrives, and a collector that takes no
// traces doesn't cost the last metrics.
func TestStoppingLosesNothing(t *testing.T) {
	arrived, stopped := make(chan struct{}), make(chan struct{})
	var spans, metrics atomic.Int32
	c := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			metrics.Add(1)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "last") {
			<-r.Context().Done() // never answers
			return
		}
		close(arrived)
		<-stopped
		time.Sleep(50 * time.Millisecond)
		if r.Context().Err() == nil {
			spans.Add(1)
		}
	}))
	defer c.Close()
	logging.SetOutput(io.Discard)
	defer logging.SetOutput(os.Stderr)
	tel := New(Config{MetricsURL: c.URL + "/metrics", TracesURL: c.URL + "/traces", SampleRatio: 1})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { tel.Run(ctx); close(done) }()
	for range spanBatch {
		_, span := tel.Start(context.Background(), "a", Server, SpanID{})
		span.End(false)
	}
	<-arrived
	_, span := tel.Start(context.Background(), "last", Server, SpanID{})
	span.End(false)
	cancel()
	close(stopped)
	<-done
	if spans.Load() != 1 || metrics.Load() != 1 {
		t.Errorf("%d batches of spans and %d of metrics arrived, want 1 and 1", spans.Load(), metrics.Load())
	}
}

// A collector that hangs uses up the time there is for what is on its way when
// the hub stops. What waits behind it still gets the last send's own time.
func TestStoppingBehindAHangingCollectorLosesNothingElse(t *testing.T) {
	logging.SetOutput(io.Discard)
	t.Cleanup(func() { logging.SetOutput(os.Stderr) })
	for i := range 8 { // which of two ready channels Run takes is random
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			hanging := make(chan struct{})
			var first sync.Once
			var arrived atomic.Int32
			c := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				hang := false
				first.Do(func() { hang = true })
				if hang {
					close(hanging)
					<-r.Context().Done()
					return
				}
				arrived.Add(int32(strings.Count(string(body), `"spanId"`)))
			}))
			defer c.Close()
			tel := New(Config{TracesURL: c.URL, SampleRatio: 1})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { tel.Run(ctx); close(done) }()
			batch := func() {
				for range spanBatch {
					_, span := tel.Start(context.Background(), "a", Server, SpanID{})
					span.End(false)
				}
			}
			batch()
			<-hanging
			batch()
			cancel()
			<-done
			if got := arrived.Load(); got != spanBatch {
				t.Errorf("%d spans arrived, want the %d that waited", got, spanBatch)
			}
		})
	}
}

func TestRunSendsBatchesEarly(t *testing.T) {
	c := newCollector(t)
	tel := New(c.config())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { tel.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	for range spanBatch {
		_, span := tel.Start(context.Background(), "a", Server, SpanID{})
		span.End(false)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		c.mu.Lock()
		n := len(c.bodies["/v1/traces"])
		c.mu.Unlock()
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a full batch waits for the tick")
		}
	}
}
