package telemetry

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Config says what to send and where to.
type Config struct {
	// MetricsURL and TracesURL are where each goes; "" sends none.
	MetricsURL, TracesURL string
	// Browser has the hub's pages measure too (see the server package).
	Browser bool
	// Headers go with every request, for a collector that wants a credential.
	Headers http.Header
	Service string
	// Attributes are added to what describes this hub.
	Attributes []Attr
	// SampleRatio is the share of traces kept, from 0 to 1.
	SampleRatio float64
}

const defaultService = "scrim-hub"

// FromEnv returns the configuration for what an operator asked to send: a
// comma-separated list of metrics, traces and browser. It is nil for an empty
// list. The rest comes from OpenTelemetry's own environment variables, but
// those alone turn nothing on: a machine may well have them set for something
// else.
//
// No error it returns quotes a header's value, which may be a credential.
func FromEnv(signals string, getenv func(string) string) (*Config, error) {
	var metrics, traces bool
	cfg := &Config{Service: defaultService, SampleRatio: 1}
	for name := range strings.SplitSeq(signals, ",") {
		switch strings.TrimSpace(name) {
		case "":
		case "metrics":
			metrics = true
		case "traces":
			traces = true
		case "browser":
			cfg.Browser = true
		default:
			return nil, fmt.Errorf("telemetry: %q is not one of metrics, traces, browser", strings.TrimSpace(name))
		}
	}
	switch {
	case !metrics && !traces && !cfg.Browser:
		return nil, nil
	case !metrics && !traces:
		return nil, errors.New("telemetry: browser adds to metrics, traces or both; name at least one of them too")
	}

	if p := getenv("OTEL_EXPORTER_OTLP_PROTOCOL"); p != "" && p != "http/json" {
		return nil, fmt.Errorf("OTEL_EXPORTER_OTLP_PROTOCOL is %q, but scrim sends only http/json; set that, with the collector's OTLP/HTTP address (usually port 4318)", p)
	}
	var err error
	if metrics {
		if cfg.MetricsURL, err = endpoint(getenv, "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "v1/metrics"); err != nil {
			return nil, err
		}
	}
	if traces {
		if cfg.TracesURL, err = endpoint(getenv, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "v1/traces"); err != nil {
			return nil, err
		}
		if cfg.SampleRatio, err = sampleRatio(getenv); err != nil {
			return nil, err
		}
	}

	headers, err := pairs(getenv, "OTEL_EXPORTER_OTLP_HEADERS")
	if err != nil {
		return nil, err
	}
	cfg.Headers = make(http.Header)
	for _, h := range headers {
		cfg.Headers.Set(h[0], h[1])
	}
	attrs, err := pairs(getenv, "OTEL_RESOURCE_ATTRIBUTES")
	if err != nil {
		return nil, err
	}
	for _, a := range attrs {
		if a[0] == "service.name" {
			cfg.Service = a[1]
		} else if a[0] != "service.version" {
			cfg.Attributes = append(cfg.Attributes, String(a[0], a[1]))
		}
	}
	if name := getenv("OTEL_SERVICE_NAME"); name != "" {
		cfg.Service = name
	}
	return cfg, nil
}

// Summary says in one line what is sent where, for the startup output.
func (c *Config) Summary() string {
	var what, hosts []string
	for _, s := range []struct{ name, url string }{{"metrics", c.MetricsURL}, {"traces", c.TracesURL}} {
		if s.url == "" {
			continue
		}
		what = append(what, s.name)
		if u, err := url.Parse(s.url); err == nil && !slices.Contains(hosts, u.Host) {
			hosts = append(hosts, u.Host)
		}
	}
	if c.Browser {
		what = append(what, "browser timings")
	}
	return "telemetry: sending " + strings.Join(what, ", ") + " to " + strings.Join(hosts, " and ")
}

func endpoint(getenv func(string) string, own, path string) (string, error) {
	name, raw := own, getenv(own)
	if raw == "" {
		name, raw = "OTEL_EXPORTER_OTLP_ENDPOINT", getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
		if raw == "" {
			return "", fmt.Errorf("telemetry is on, but nothing says where to send it: set OTEL_EXPORTER_OTLP_ENDPOINT or %s to the collector's address", own)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		// Not quoted: an address can hold a password.
		return "", fmt.Errorf("%s is not an http or https address", name)
	}
	if name != own {
		u.Path = strings.TrimSuffix(u.Path, "/") + "/" + path
	}
	return u.String(), nil
}

// sampleRatio reads the standard sampler variables. The parentbased samplers
// count as the ones they wrap: whoever calls a hub doesn't get to decide what
// it records.
func sampleRatio(getenv func(string) string) (float64, error) {
	switch sampler := strings.TrimPrefix(getenv("OTEL_TRACES_SAMPLER"), "parentbased_"); sampler {
	case "", "always_on":
		return 1, nil
	case "always_off":
		return 0, nil
	case "traceidratio":
		arg := getenv("OTEL_TRACES_SAMPLER_ARG")
		if arg == "" {
			return 1, nil
		}
		ratio, err := strconv.ParseFloat(arg, 64)
		if err != nil || math.IsNaN(ratio) || ratio < 0 || ratio > 1 {
			return 0, fmt.Errorf("OTEL_TRACES_SAMPLER_ARG is %q, not a number from 0 to 1", arg)
		}
		return ratio, nil
	default:
		return 0, fmt.Errorf("OTEL_TRACES_SAMPLER is %q; scrim knows always_on, always_off and traceidratio", sampler)
	}
}

// pairs reads a list such as "key=value,other=value%20two".
func pairs(getenv func(string) string, name string) ([][2]string, error) {
	var out [][2]string
	for item := range strings.SplitSeq(getenv(name), ",") {
		if strings.TrimSpace(item) == "" {
			continue
		}
		key, value, ok := strings.Cut(item, "=")
		value, err := url.PathUnescape(strings.TrimSpace(value))
		if key = strings.TrimSpace(key); !ok || key == "" || err != nil {
			return nil, fmt.Errorf("%s is not a list of key=value pairs", name)
		}
		out = append(out, [2]string{key, value})
	}
	return out, nil
}
