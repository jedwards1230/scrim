package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/config"
)

// memFakeHub serves one 2 MiB file for every GET of a canvas file and accepts
// every PUT, so the MCP server's own memory is what a test measures.
func memFakeHub(t *testing.T, file []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/files/") {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(file)
		case http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// toolCallBody is a stateless JSON-RPC tools/call body.
func toolCallBody(t *testing.T, tool string, args map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// peakHeap runs fn while sampling the live heap, and returns the most it grew
// over a baseline taken, after a full GC, just before fn starts. GC runs at a
// low target so the samples follow live memory rather than uncollected
// garbage. Whatever already exists at the baseline (servers, pooled
// connections, earlier tests' leftovers) is not counted.
func peakHeap(fn func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapInuse

	var peak atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(2 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				if m.HeapInuse > base && m.HeapInuse-base > peak.Load() {
					peak.Store(m.HeapInuse - base)
				}
			}
		}
	}()
	fn()
	close(stop)
	wg.Wait()
	return peak.Load()
}

// TestAdmissionBoundsResponseMemory runs 16 concurrent file-tool calls -- all
// of them small requests, which a body-size bound alone admits at once --
// through the real handlers against a hub serving 2 MiB files, and checks the
// heap stays within what maxHeavyInFlight calls cost.
func TestAdmissionBoundsResponseMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("memory measurement")
	}
	file := bytes.Repeat([]byte("abcdefghijklmnopqrstuvwxyz012345"), maxFileBytes/32)
	hub := memFakeHub(t, file)
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	srv := httptest.NewServer(newHTTPHandlerWith(cfg, "test", &HubTarget{BaseURL: hub.URL, Token: "admin-token"}, nil, nil,
		admissionLimits{
			inFlight: maxInFlight, largeInFlight: maxLargeInFlight, heavyInFlight: maxHeavyInFlight,
			// Long enough that no call is refused: every one is served, and
			// the bound comes from how many run at once.
			wait: time.Minute, smallRead: bodyReadTimeout, largeRead: largeBodyReadTimeout,
		}, nil))
	t.Cleanup(srv.Close)

	read := toolCallBody(t, "read_file", map[string]any{"id": "mem-canvas", "path": "index.html"})
	write := toolCallBody(t, "write_file", map[string]any{"id": "mem-canvas", "path": "index.html", "content": string(file)})

	call := func(body []byte) error {
		req, err := http.NewRequest(http.MethodPost, srv.URL+mcpPath, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := srv.Client().Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		// Read the response a little at a time, as a client on a real link
		// would, so each response stays in flight a while.
		var n int64
		buf := make([]byte, 64<<10)
		for {
			k, err := resp.Body.Read(buf)
			n += int64(k)
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		if n < int64(len(file)) && bytes.Equal(body, read) {
			return fmt.Errorf("read_file response is %d bytes, smaller than the file", n)
		}
		return nil
	}

	run := func(bodies [][]byte) uint64 {
		var mu sync.Mutex
		var errs []error
		return peakHeap(func() {
			var wg sync.WaitGroup
			for _, b := range bodies {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := call(b); err != nil {
						mu.Lock()
						errs = append(errs, err)
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Errorf("calls failed: %v", err)
			}
		})
	}

	// Warm up: one call of each kind first, so one-time allocations (the
	// SDK's tool schemas, connection setup) are in every baseline rather
	// than counted as growth.
	for _, b := range [][]byte{read, write} {
		if err := call(b); err != nil {
			t.Fatalf("warm-up call: %v", err)
		}
	}

	reads := make([][]byte, maxInFlight)
	for i := range reads {
		reads[i] = read
	}
	mixed := make([][]byte, maxInFlight)
	for i := range mixed {
		if i%2 == 0 {
			mixed[i] = read
		} else {
			mixed[i] = write
		}
	}
	// Each bound is growth over the baseline peakHeap takes. They sit
	// between what the admitted calls cost and what the same load costs with
	// part of the fix removed:
	//   - reads: measured 15-22 MiB (race detector included); 30 MiB leaves
	//     8+ MiB of headroom, under the 37-39 MiB of slots released when the
	//     call returns or the file returned twice, and 126 MiB with no heavy
	//     slots at all.
	//   - mixed: measured 31-47 MiB; 64 MiB leaves 17+ MiB of headroom, under
	//     the 85 MiB with no heavy slots.
	for _, tc := range []struct {
		name   string
		bodies [][]byte
		bound  uint64
	}{
		{"16 read_file", reads, 30 << 20},
		{"16 mixed read_file and write_file", mixed, 64 << 20},
	} {
		// Start each load from the same state: no pooled connections left
		// from the one before (peakHeap collects garbage before its baseline).
		srv.Client().CloseIdleConnections()
		peak := run(tc.bodies)
		t.Logf("%s: peak heap growth %.1f MiB", tc.name, float64(peak)/(1<<20))
		if peak > tc.bound {
			t.Errorf("%s: peak heap growth %.1f MiB, want under %d MiB", tc.name, float64(peak)/(1<<20), tc.bound>>20)
		}
	}
}

// TestHeavyIdleSlowHub: a read_file through the real handlers, against a hub
// slower than the idle write timeout, still delivers its whole response. The
// idle timeout bounds writing the response, not the call before it.
func TestHeavyIdleSlowHub(t *testing.T) {
	file := bytes.Repeat([]byte("0123456789abcdef"), (200<<10)/16)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/files/") {
			http.NotFound(w, r)
			return
		}
		time.Sleep(800 * time.Millisecond)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(file)
	}))
	t.Cleanup(hub.Close)
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	l := limits(4, 1, 3*time.Second)
	l.writeIdle = 300 * time.Millisecond
	srv := httptest.NewServer(newHTTPHandlerWith(cfg, "test", &HubTarget{BaseURL: hub.URL, Token: "admin-token"}, nil, nil, l, nil))
	t.Cleanup(srv.Close)

	req, err := http.NewRequest(http.MethodPost, srv.URL+mcpPath,
		bytes.NewReader(toolCallBody(t, "read_file", map[string]any{"id": "slow-canvas", "path": "index.html"})))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("response cut off after %d bytes: %v", len(body), err)
	}
	if resp.StatusCode != http.StatusOK || len(body) < len(file) || !bytes.Contains(body, file[:4096]) {
		t.Fatalf("status %d, %d bytes; want the %d-byte file in a 200", resp.StatusCode, len(body), len(file))
	}
}
