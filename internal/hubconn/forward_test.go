package hubconn

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// upstream starts a service and returns a connection to it.
func upstream(t *testing.T, h http.HandlerFunc, overrides map[string]any) *Connection {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	if overrides == nil {
		overrides = map[string]any{}
	}
	if overrides["base_url"] == nil {
		overrides["base_url"] = srv.URL
	}
	return mustConnect(t, overrides)
}

// exchange runs one request to its end: Do's error, or the body and Read's.
func exchange(c *Connection, req Request) (*Response, []byte, error) {
	resp, err := c.Do(context.Background(), req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Close()
	body, err := io.ReadAll(resp)
	return resp, body, err
}

var get = Request{Method: http.MethodGet, Path: "/v1/items/1"}

func jsonAnswer(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

// TestDoSendsOnlyTheContract pins the whole forwarded request, header set
// included, so nothing can be added to it unnoticed.
func TestDoSendsOnlyTheContract(t *testing.T) {
	var got *http.Request
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		jsonAnswer(w, r)
	}))
	defer srv.Close()
	c := mustConnect(t, map[string]any{"base_url": srv.URL + "/api/"})

	resp, answer, err := exchange(c, Request{
		Method: http.MethodPost, Path: "/v1/items/1",
		Query: url.Values{"q": {"a b&c=d"}}, Body: []byte(`{"n":1}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodPost || got.RequestURI != "/api/v1/items/1?q=a+b%26c%3Dd" || string(body) != `{"n":1}` {
		t.Errorf("forwarded %s %s %s", got.Method, got.RequestURI, body)
	}
	if resp.Status != 200 || resp.ContentType != "application/json" || string(answer) != `{"ok":true}` || resp.Length != 11 || resp.RetryAfter != -1 {
		t.Errorf("answer = %+v %s", resp, answer)
	}
	wantHeaders := func(want map[string]string) {
		t.Helper()
		for k, v := range want {
			if g := got.Header.Values(k); len(g) != 1 || g[0] != v {
				t.Errorf("header %s = %q, want %q", k, g, v)
			}
		}
		if len(got.Header) != len(want) {
			t.Errorf("forwarded headers = %v, want only %v", got.Header, want)
		}
	}
	base := map[string]string{
		"Authorization":   "Bearer " + testToken,
		"User-Agent":      "scrim-hub",
		"Accept":          "application/json, model/gltf-binary, application/octet-stream",
		"Accept-Encoding": "identity",
	}
	base["Content-Type"], base["Content-Length"] = "application/json", "7"
	wantHeaders(base)

	if _, _, err := exchange(c, Request{Method: http.MethodGet, Path: "/v1/items/1", ETag: `"v1"`}); err != nil {
		t.Fatal(err)
	}
	delete(base, "Content-Type")
	delete(base, "Content-Length")
	base["If-None-Match"] = `"v1"`
	wantHeaders(base)
}

// TestDoRefusesUnusableAnswers is one row per kind of answer that is never
// passed back.
func TestDoRefusesUnusableAnswers(t *testing.T) {
	answer := func(status int, header map[string]string, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			for k, v := range header {
				w.Header().Set(k, v)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	isJSON := map[string]string{"Content-Type": "application/json"}
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	_, _ = zw.Write(bytes.Repeat([]byte("0"), 1<<20))
	_ = zw.Close()
	for name, c := range map[string]struct {
		handler http.HandlerFunc
		want    error
	}{
		"401":                  {answer(401, isJSON, `{"error":"bad token xyz"}`), ErrCredential},
		"403":                  {answer(403, isJSON, `{}`), ErrCredential},
		"407":                  {answer(407, isJSON, `{}`), ErrCredential},
		"301":                  {answer(301, map[string]string{"Location": "/elsewhere"}, ""), ErrRedirect},
		"307":                  {answer(307, map[string]string{"Location": "/elsewhere"}, ""), ErrRedirect},
		"300 without location": {answer(300, isJSON, `{}`), ErrRedirect},
		"600":                  {answer(600, isJSON, `{}`), ErrStatus},
		"html":                 {answer(200, map[string]string{"Content-Type": "text/html"}, "<script>"), ErrContentType},
		"html error page":      {answer(404, map[string]string{"Content-Type": "text/html"}, "<h1>"), ErrContentType},
		"javascript":           {answer(200, map[string]string{"Content-Type": "text/javascript"}, "1"), ErrContentType},
		"svg":                  {answer(200, map[string]string{"Content-Type": "image/svg+xml"}, "<svg/>"), ErrContentType},
		"malformed type":       {answer(200, map[string]string{"Content-Type": "application/json;;"}, "{}"), ErrContentType},
		"no type": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			_, _ = io.WriteString(w, "{}")
		}, ErrContentType},
		"two types": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = []string{"application/json", "text/html"}
			_, _ = io.WriteString(w, "{}")
		}, ErrContentType},
		"gzip bomb":     {answer(200, map[string]string{"Content-Type": "application/json", "Content-Encoding": "gzip"}, zipped.String()), ErrEncoding},
		"declared size": {answer(200, isJSON, strings.Repeat("1", 1001)), ErrResponseSize},
		"undeclared size": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, strings.Repeat("1", 1001))
		}, ErrResponseSize},
		"cut short": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "500")
			_, _ = io.WriteString(w, "{")
		}, ErrUnreachable},
		"huge headers": {answer(200, map[string]string{"X-Big": strings.Repeat("a", 1<<20)}, ""), ErrUnreachable},
	} {
		t.Run(name, func(t *testing.T) {
			conn := upstream(t, c.handler, map[string]any{"max_response_bytes": 1000})
			// From Do itself: an answer this small is judged before any of it is
			// passed on.
			if _, err := conn.Do(context.Background(), get); !errors.Is(err, c.want) {
				t.Errorf("error = %v, want %v", err, c.want)
			}
			if len(conn.slots) != 0 {
				t.Error("the request kept its place")
			}
		})
	}
}

// TestDoNeverFollowsRedirects: the token goes to the configured service only.
func TestDoNeverFollowsRedirects(t *testing.T) {
	reached := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer elsewhere.Close()
	c := upstream(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, elsewhere.URL, http.StatusFound) }, nil)
	if _, _, err := exchange(c, get); !errors.Is(err, ErrRedirect) || reached {
		t.Errorf("error = %v, followed = %v; want ErrRedirect, not followed", err, reached)
	}
}

// TestTransportIgnoresProxyEnvironment asks the transport itself: Go never
// proxies a loopback address, so a request to a test server can't show it.
func TestTransportIgnoresProxyEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.example.com:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:3128")
	if tr := mustConnect(t, nil).client.Transport.(*http.Transport); tr.Proxy != nil {
		t.Error("the transport has a proxy function; the bearer could go through a proxy")
	}
}

func TestDoPassesThrough(t *testing.T) {
	c := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/items/unchanged":
			w.Header().Set("ETag", r.Header.Get("If-None-Match"))
			w.WriteHeader(http.StatusNotModified)
		case "/v1/items/empty":
			w.WriteHeader(http.StatusNoContent)
		case "/v1/items/busy":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"busy"}`)
		case "/v1/items/odd":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "Wed, 21 Oct 2026 07:28:00 GMT")
			w.Header().Set("ETag", "not an etag")
			_, _ = io.WriteString(w, `{}`)
		}
	}, nil)
	for _, want := range []struct {
		item, etag string
		status     int
		retry      int
		body       string
	}{
		{"unchanged", `"v1"`, 304, -1, ""},
		{"empty", "", 204, -1, ""},
		{"busy", "", 503, 7, `{"error":"busy"}`},
		{"odd", "", 200, -1, "{}"},
	} {
		resp, body, err := exchange(c, Request{Method: "GET", Path: "/v1/items/" + want.item, ETag: want.etag})
		if err != nil {
			t.Errorf("%s: %v", want.item, err)
			continue
		}
		if resp.Status != want.status || resp.ETag != want.etag || resp.RetryAfter != want.retry || string(body) != want.body {
			t.Errorf("%s = %d etag %q retry %d body %q", want.item, resp.Status, resp.ETag, resp.RetryAfter, body)
		}
	}
}

// TestDoLimits covers a full-size body, one byte more past the first part, and
// a service that stalls before and after answering.
func TestDoLimits(t *testing.T) {
	size := MaxMaxResponseBytes
	c := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "model/gltf-binary")
		w.(http.Flusher).Flush() // so the size is not declared
		_, _ = w.Write(make([]byte, size))
	}, nil)
	if resp, body, err := exchange(c, get); err != nil || len(body) != size || resp.ContentType != "model/gltf-binary" {
		t.Errorf("8 MiB body = %d bytes, %v", len(body), err)
	}
	size++
	if _, _, err := exchange(c, get); !errors.Is(err, ErrResponseSize) {
		t.Errorf("8 MiB + 1 = %v, want ErrResponseSize", err)
	}

	for name, sent := range map[string]int{"no answer": 0, "a small part": 100, "a large part": 100_000} {
		t.Run("stalls after "+name, func(t *testing.T) {
			c := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				if sent > 0 {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(make([]byte, sent))
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}, map[string]any{"timeout": "1s"})
			start := time.Now()
			if _, _, err := exchange(c, get); !errors.Is(err, ErrTimeout) || time.Since(start) > 5*time.Second {
				t.Errorf("error = %v after %v, want ErrTimeout in about 1s", err, time.Since(start))
			}
		})
	}
}

// TestDoConcurrency: the place a request takes is held until its body is done
// with, and one more than the limit is refused at once.
func TestDoConcurrency(t *testing.T) {
	c := upstream(t, jsonAnswer, nil)
	open := make([]*Response, 0, maxInFlight)
	for range maxInFlight {
		resp, err := c.Do(context.Background(), get)
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, resp)
	}
	if _, err := c.Do(context.Background(), get); !errors.Is(err, ErrBusy) {
		t.Errorf("one over the limit = %v, want ErrBusy", err)
	}
	for _, resp := range open {
		resp.Close()
	}
	if _, _, err := exchange(c, get); err != nil {
		t.Errorf("after closing them = %v", err)
	}
}

// TestCloseTwice: closing one answer again leaves another request's place alone.
func TestCloseTwice(t *testing.T) {
	c := upstream(t, jsonAnswer, nil)
	first, err := c.Do(context.Background(), get)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.Do(context.Background(), get)
	if err != nil {
		t.Fatal(err)
	}
	first.Close()
	first.Close()
	if n := len(c.slots); n != 1 {
		t.Fatalf("places held = %d with one answer open, want 1", n)
	}
	second.Close()
	second.Close() // must not block with no place left to free
	if n := len(c.slots); n != 0 {
		t.Errorf("places held = %d with none open, want 0", n)
	}
}

// TestDoErrorsCarryNothing: a failure's text names neither the service, the
// path nor the token.
func TestDoErrorsCarryNothing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	c := mustConnect(t, map[string]any{"base_url": "http://" + addr})
	_, _, err = exchange(c, get)
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("error = %v, want ErrUnreachable", err)
	}
	for _, private := range []string{addr, "/v1", testToken} {
		if strings.Contains(fmt.Sprintf("%v %+v", err, err), private) {
			t.Errorf("error %q names %q", err, private)
		}
	}
}

func TestValidETag(t *testing.T) {
	for tag, want := range map[string]bool{
		`"abc"`: true, `W/"abc"`: true, `""`: true,
		`abc`: false, `*`: false, `"a", "b"`: false, `"a"b"`: false, "\"a\r\nX: y\"": false, `"a"` + "\n": false,
		`"` + strings.Repeat("a", 257) + `"`: false, ``: false,
	} {
		if ValidETag(tag) != want {
			t.Errorf("ValidETag(%q) = %v, want %v", tag, !want, want)
		}
	}
}
