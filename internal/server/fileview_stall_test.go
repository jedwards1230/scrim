package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// smallBuffers keeps socket buffers small, so a page of a couple of hundred
// KB is far more than the kernel takes off the server's hands.
const smallBuffers = 16 << 10

// newStallServer serves a hub holding a canvas "big", whose one log file makes
// a large page, and a canvas "doc", whose page is a small index.md. active
// counts the requests being served.
func newStallServer(t *testing.T) (s *Server, addr string, active *atomic.Int64) {
	t.Helper()
	s, _ = newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	writeCanvasFile(t, s, "big", "big.log", strings.Repeat("a line of a log that goes on\n", 6_000))
	writeCanvasFile(t, s, "doc", "index.md", "# hello\n")
	active = new(atomic.Int64)
	h := s.routes()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Add(-1)
		h.ServeHTTP(w, r)
	}))
	srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		_ = c.(*net.TCPConn).SetWriteBuffer(smallBuffers)
		return ctx
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return s, srv.Listener.Addr().String(), active
}

// rawConn opens a connection that reads only what the test reads from it. Close
// it before the server closes, or the server waits for it.
func rawConn(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.(*net.TCPConn).SetReadBuffer(smallBuffers)
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	return c, bufio.NewReader(c)
}

func rawGet(t *testing.T, c net.Conn, path string) {
	t.Helper()
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path); err != nil {
		t.Fatal(err)
	}
}

// TestStalledReadersHoldNoSlot: clients that ask for a large page and never
// read it take nothing from anyone else, however many there are.
func TestStalledReadersHoldNoSlot(t *testing.T) {
	for name, tc := range map[string]struct {
		views, stalled int
	}{
		"view slots":         {maxFileViews, maxFileViews + 2},
		"running or waiting": {maxViewRequests + 2, maxViewRequests + 2}, // so that only that cap can be hit
	} {
		t.Run(name, func(t *testing.T) {
			s, addr, active := newStallServer(t)
			s.render.views = make(chan struct{}, tc.views)
			s.render.wait = 200 * time.Millisecond
			for i := range tc.stalled {
				c, br := rawConn(t, addr)
				rawGet(t, c, "/c/big/big.log?view")
				// The status line shows that the page is being written.
				if line, err := br.ReadString('\n'); err != nil || !strings.Contains(line, " 200 ") {
					t.Fatalf("view %d, with the ones before it stalled = %q, %v", i+1, line, err)
				}
			}
			if n := active.Load(); n != int64(tc.stalled) {
				t.Fatalf("%d responses still being written, want all %d", n, tc.stalled)
			}
			resp, err := http.Get("http://" + addr + "/c/doc/index.md?view")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("another canvas's page = %d, want 200", resp.StatusCode)
			}
			if v, q := len(s.render.views), len(s.render.requests); v != 0 || q != 0 {
				t.Errorf("%d view and %d request slots held by stalled readers", v, q)
			}
		})
	}
}

// TestStalledReaderIsCutOff: a client that stops reading loses its connection,
// so its page isn't kept for good.
func TestStalledReaderIsCutOff(t *testing.T) {
	s, addr, active := newStallServer(t)
	s.render.stall = 200 * time.Millisecond
	c, br := rawConn(t, addr)
	rawGet(t, c, "/c/big/big.log?view")
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return active.Load() == 0 })
}

// TestSlowReaderGetsTheWholePage: the limit is on standing still, not on the
// time a page takes. It runs over an in-memory connection, which buffers
// nothing, so only the reader sets the pace.
func TestSlowReaderGetsTheWholePage(t *testing.T) {
	s, _, _ := newStallServer(t)
	s.render.stall = 500 * time.Millisecond
	h := s.routes()
	ln := &pipeListener{conns: make(chan net.Conn, 1), closed: make(chan struct{})}
	srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "127.0.0.1:1" // a pipe has no address to allow
		h.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	c, server := net.Pipe()
	defer c.Close() //nolint:errcheck // test
	ln.conns <- server

	rawGet(t, c, "/c/big/big.log?view")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("view: %v, %v", resp, err)
	}
	defer resp.Body.Close() //nolint:errcheck // test
	// 100 steps of 15 ms: three times the limit in all, a tiny part of it each.
	start, got := time.Now(), int64(0)
	for ; ; time.Sleep(15 * time.Millisecond) {
		n, err := io.CopyN(io.Discard, resp.Body, resp.ContentLength/100+1)
		if got += n; err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("cut off after %d of %d bytes and %s: %v", got, resp.ContentLength, time.Since(start), err)
		}
	}
	if took := time.Since(start); got != resp.ContentLength || took < 2*s.render.stall {
		t.Errorf("read %d of %d bytes in %s, want all of them in well over %s", got, resp.ContentLength, took, s.render.stall)
	}
}

// pipeListener hands an http.Server connections made with net.Pipe.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// TestViewDeadlineEndsWithItsResponse: whatever the connection carries after a
// view, a live-reload stream or a slow download, has no deadline.
func TestViewDeadlineEndsWithItsResponse(t *testing.T) {
	const stall = 200 * time.Millisecond
	view := func(t *testing.T, c net.Conn, br *bufio.Reader) {
		t.Helper()
		rawGet(t, c, "/c/doc/index.md?view")
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("view: %v, %v", resp, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	t.Run("live reload", func(t *testing.T) {
		s, addr, _ := newStallServer(t)
		s.render.stall = stall
		c, br := rawConn(t, addr)
		view(t, c, br)
		rawGet(t, c, "/c/doc/__events")
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("events: %v, %v", resp, err)
		}
		events := bufio.NewReader(resp.Body)
		if ev := readSSEEvent(t, events); ev.name != "state" {
			t.Fatalf("first event = %+v, want the state", ev)
		}
		time.Sleep(3 * stall)
		s.hub.broadcast("doc")
		if ev := readSSEEvent(t, events); ev.name != "reload" {
			t.Errorf("event after the view's deadline = %+v, want a reload", ev)
		}
		_ = c.Close()
	})
	t.Run("raw file", func(t *testing.T) {
		s, addr, _ := newStallServer(t)
		s.render.stall = stall
		c, br := rawConn(t, addr)
		view(t, c, br)
		rawGet(t, c, "/c/big/big.log")
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("raw file: %v, %v", resp, err)
		}
		time.Sleep(3 * stall)
		if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != resp.ContentLength {
			t.Errorf("raw file after the view's deadline: %d of %d bytes, %v", n, resp.ContentLength, err)
		}
	})
}

// TestViewsReleaseTheirSlots: every way out of a view gives back what it took,
// once. Giving back too much would block on the empty channel.
func TestViewsReleaseTheirSlots(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
	writeCanvasFile(t, s, "c", "a.go", goSource)
	path := filepath.Join(s.canvasesDir, "c", "a.go")
	get := httptest.NewRequest(http.MethodGet, "/c/c/a.go?view", nil)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	s.render.wait = 10 * time.Millisecond
	for _, tc := range []struct {
		name   string
		req    *http.Request
		target string
		busy   bool
		want   int
	}{
		{"page", get, path, false, http.StatusOK},
		{"HEAD", httptest.NewRequest(http.MethodHead, "/c/c/a.go?view", nil), path, false, http.StatusOK},
		{"conditional", withHeader(get, "If-None-Match", "*"), path, false, http.StatusOK},
		{"file gone", get, path + ".gone", false, http.StatusNotFound},
		{"not a regular file", get, filepath.Dir(path), false, http.StatusNotFound},
		{"no turn in time", get, path, true, http.StatusServiceUnavailable},
		{"client gone while waiting", get.WithContext(gone), path, true, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := 0
			s.render.views = make(chan struct{}, 1)
			s.render.requests = make(chan struct{}, 1)
			if tc.busy {
				held = 1
				s.render.views <- struct{}{}
			}
			rec, done := httptest.NewRecorder(), make(chan struct{})
			go func() {
				defer close(done)
				s.serveFileView(rec, tc.req, "c", servable{target: tc.target, view: true, raw: "a.go"}, serveHubDeep)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("blocked")
			}
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
			if v, q := len(s.render.views), len(s.render.requests); v != held || q != 0 {
				t.Errorf("%d view and %d request slots taken, want %d and 0", v, q, held)
			}
		})
	}
}

func withHeader(r *http.Request, name, value string) *http.Request {
	r = r.Clone(r.Context())
	r.Header.Set(name, value)
	return r
}
