package telemetry

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Config says what to send and where to.
type Config struct {
	// MetricsURL and TracesURL are where each goes; "" sends none.
	MetricsURL, TracesURL string
	// Browser has the hub's pages measure too (see the server package).
	Browser bool
	// EveryBrowser has them measure in a browser that asks not to be tracked too.
	EveryBrowser bool
	// The headers go with every request, for a collector that wants a credential.
	MetricsHeaders, TracesHeaders http.Header
	Service                       string
	// Attributes are added to what describes this hub.
	Attributes []Attr
	// SampleRatio is the share of traces kept, from 0 to 1.
	SampleRatio float64
}

const defaultService = "scrim-hub"

// FromEnv returns the configuration for what an operator asked to send: a
// comma-separated list of metrics, traces, and browser or every-browser. It is
// nil for an empty list. The rest comes from OpenTelemetry's own environment variables, but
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
		case "every-browser":
			cfg.Browser, cfg.EveryBrowser = true, true
		default:
			return nil, fmt.Errorf("telemetry: %q is not one of metrics, traces, browser, every-browser", strings.TrimSpace(name))
		}
	}
	switch {
	case !metrics && !traces && !cfg.Browser:
		return nil, nil
	case !metrics && !traces:
		return nil, errors.New("telemetry: browser adds to metrics, traces or both; name at least one of them too")
	}

	var err error
	if metrics {
		if cfg.MetricsURL, cfg.MetricsHeaders, err = destination(getenv, "METRICS", "v1/metrics"); err != nil {
			return nil, err
		}
	}
	if traces {
		if cfg.TracesURL, cfg.TracesHeaders, err = destination(getenv, "TRACES", "v1/traces"); err != nil {
			return nil, err
		}
		if cfg.SampleRatio, err = sampleRatio(getenv); err != nil {
			return nil, err
		}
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
		timings := "browser timings"
		if c.EveryBrowser {
			timings += " (also from browsers that ask not to be tracked)"
		}
		what = append(what, timings)
	}
	return "telemetry: sending " + strings.Join(what, ", ") + " to " + strings.Join(hosts, " and ")
}

// destination reads where one signal goes and the headers it goes with. Each
// variable has a form for that signal alone, which replaces the general one.
func destination(getenv func(string) string, signal, path string) (string, http.Header, error) {
	read := func(what string) (name, value string) {
		name = "OTEL_EXPORTER_OTLP_" + signal + "_" + what
		if value = getenv(name); value == "" {
			name = "OTEL_EXPORTER_OTLP_" + what
			value = getenv(name)
		}
		return name, value
	}

	if name, protocol := read("PROTOCOL"); protocol != "" && protocol != "http/json" {
		return "", nil, fmt.Errorf("%s is %q, but scrim sends only http/json; set that, with the collector's OTLP/HTTP address (usually port 4318)", name, protocol)
	}

	name, raw := read("ENDPOINT")
	if raw == "" {
		return "", nil, fmt.Errorf("telemetry is on, but nothing says where to send it: set OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_%s_ENDPOINT to the collector's address", signal)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		// Not quoted: an address can hold a password.
		return "", nil, fmt.Errorf("%s is not an http or https address", name)
	}
	if name == "OTEL_EXPORTER_OTLP_ENDPOINT" {
		u.Path = strings.TrimSuffix(u.Path, "/") + "/" + path
	}

	name, _ = read("HEADERS")
	list, err := pairs(getenv, name)
	if err != nil {
		return "", nil, err
	}
	headers := make(http.Header)
	for _, h := range list {
		// Checked here, because net/http would only refuse it on every send, and
		// quote the name. "Authorization: Basic abc=" has the credential in it.
		if !headerName.MatchString(h[0]) || strings.ContainsFunc(h[1], unicode.IsControl) {
			return "", nil, fmt.Errorf("%s has something that is not a header; write each as name=value", name)
		}
		headers.Set(h[0], h[1])
	}
	return u.String(), headers, nil
}

// headerName is a token (RFC 9110, section 5.6.2).
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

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
