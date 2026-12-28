package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jedwards1230/scrim/internal/logging"
)

// The parts of OTLP's JSON encoding that are used here
// (https://opentelemetry.io/docs/specs/otlp/#json-protobuf-encoding): 64-bit
// integers are strings, IDs are hex, and enumerations are numbers.

type (
	metricsRequest struct {
		ResourceMetrics []resourceMetrics `json:"resourceMetrics"`
	}
	resourceMetrics struct {
		Resource     resource       `json:"resource"`
		ScopeMetrics []scopeMetrics `json:"scopeMetrics"`
	}
	scopeMetrics struct {
		Scope   scope    `json:"scope"`
		Metrics []metric `json:"metrics"`
	}
	metric struct {
		Name        string  `json:"name"`
		Unit        string  `json:"unit,omitempty"`
		Description string  `json:"description,omitempty"`
		Gauge       *points `json:"gauge,omitempty"`
		Sum         *points `json:"sum,omitempty"`
		Histogram   *points `json:"histogram,omitempty"`
	}
	points struct {
		DataPoints  []point `json:"dataPoints"`
		Temporality int     `json:"aggregationTemporality,omitempty"`
		Monotonic   bool    `json:"isMonotonic,omitempty"`
	}
	point struct {
		Attributes []keyValue `json:"attributes,omitempty"`
		Start      string     `json:"startTimeUnixNano,omitempty"`
		Time       string     `json:"timeUnixNano"`
		Value      *float64   `json:"asDouble,omitempty"`
		Count      string     `json:"count,omitempty"`
		Sum        *float64   `json:"sum,omitempty"`
		Buckets    []string   `json:"bucketCounts,omitempty"`
		Bounds     []float64  `json:"explicitBounds,omitempty"`
	}

	tracesRequest struct {
		ResourceSpans []resourceSpans `json:"resourceSpans"`
	}
	resourceSpans struct {
		Resource   resource     `json:"resource"`
		ScopeSpans []scopeSpans `json:"scopeSpans"`
	}
	scopeSpans struct {
		Scope scope      `json:"scope"`
		Spans []spanData `json:"spans"`
	}
	spanData struct {
		TraceID      string     `json:"traceId"`
		SpanID       string     `json:"spanId"`
		ParentSpanID string     `json:"parentSpanId,omitempty"`
		Name         string     `json:"name"`
		Kind         SpanKind   `json:"kind"`
		Start        string     `json:"startTimeUnixNano"`
		End          string     `json:"endTimeUnixNano"`
		Attributes   []keyValue `json:"attributes,omitempty"`
		Status       *status    `json:"status,omitempty"`
	}
	status struct {
		Code int `json:"code"`
	}

	resource struct {
		Attributes []keyValue `json:"attributes"`
	}
	scope struct {
		Name string `json:"name"`
	}
	keyValue struct {
		Key   string   `json:"key"`
		Value anyValue `json:"value"`
	}
	anyValue struct {
		String *string `json:"stringValue,omitempty"`
		Int    *string `json:"intValue,omitempty"`
	}
)

const (
	cumulative  = 2 // AGGREGATION_TEMPORALITY_CUMULATIVE
	statusError = 2 // STATUS_CODE_ERROR
)

// Attr describes a metric or a span. Its value comes from a closed set.
type Attr struct {
	key, str string
	num      int
	isNum    bool
}

// String is a text attribute.
func String(key, value string) Attr { return Attr{key: key, str: value} }

// Int is a number attribute.
func Int(key string, value int) Attr { return Attr{key: key, num: value, isNum: true} }

func (a Attr) text() string {
	if a.isNum {
		return strconv.Itoa(a.num)
	}
	return a.str
}

func encodeAttrs(attrs []Attr) []keyValue {
	out := make([]keyValue, 0, len(attrs))
	for _, a := range attrs {
		text := a.text()
		kv := keyValue{Key: a.key}
		if a.isNum {
			kv.Value.Int = &text
		} else {
			kv.Value.String = &text
		}
		out = append(out, kv)
	}
	return out
}

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

func number(n uint64) string { return strconv.FormatUint(n, 10) }

const (
	sendTimeout = 10 * time.Second
	// complainEvery keeps a collector that is away from filling the log.
	complainEvery = 10 * time.Minute
)

type sender struct {
	client  *http.Client
	headers http.Header
	// complained is when a failure was last logged. Only Run's goroutine sends.
	complained *time.Time
}

func newSender(headers http.Header) sender {
	return sender{
		client: &http.Client{
			Timeout: sendTimeout,
			// The headers may hold a credential, which is for the address the
			// operator gave and no other.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		headers:    headers,
		complained: new(time.Time),
	}
}

// post reports whether the collector took it.
func (s sender) post(ctx context.Context, to string, body any) bool {
	err := s.try(ctx, to, body)
	if err != nil && time.Since(*s.complained) >= complainEvery {
		*s.complained = time.Now()
		logging.Error(logging.CategoryTelemetry, fmt.Errorf("sending to the collector: %w", err))
	}
	return err == nil
}

func (s sender) try(ctx context.Context, to string, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(data))
	if err != nil {
		return errors.New("the address is not valid")
	}
	for name, values := range s.headers {
		req.Header[name] = values
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		// Without the address, which can hold a password.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer resp.Body.Close() //nolint:errcheck // nothing to do about it
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("it answered HTTP %d", resp.StatusCode)
	}
	return nil
}
