package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/config"
	scrimserver "github.com/jedwards1230/scrim/internal/server"
	"github.com/jedwards1230/scrim/internal/state"
)

// postFileBackends runs fn against post_file in both modes, each on a real
// server.
func postFileBackends(t *testing.T, fn func(t *testing.T, s *server)) {
	t.Run("hub", func(t *testing.T) {
		b := newHubBackendWithPublicBase(t, "https://scrim.example")
		fn(t, &server{backend: b, hubLinkBase: b.linkBase()})
	})
	t.Run("local", func(t *testing.T) {
		cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
		ts := httptest.NewServer(scrimserver.New(cfg).Handler())
		t.Cleanup(ts.Close)
		withResolveDaemon(t, func(config.Config, bool) (*apiclient.Client, *state.State, bool, error) {
			return apiclient.New(ts.URL), &state.State{Host: "127.0.0.1"}, true, nil
		})
		fn(t, &server{backend: newLocalBackend(cfg), cfg: cfg, local: true})
	})
}

func TestPostFile(t *testing.T) {
	postFileBackends(t, func(t *testing.T, s *server) {
		ctx := context.Background()
		post := func(in postFileInput) (postFileOutput, string) {
			t.Helper()
			res, out, err := s.handlePostFile(ctx, nil, in)
			if err != nil {
				t.Fatal(err)
			}
			if res.IsError {
				return out, mustText(t, res)
			}
			if out.URL == "" || !strings.Contains(mustText(t, res), out.URL) || !strings.Contains(mustText(t, res), out.ID) {
				t.Errorf("result text %q should give the URL %q and the id %q", mustText(t, res), out.URL, out.ID)
			}
			return out, ""
		}
		info := func(id string) CanvasInfo {
			t.Helper()
			all, err := s.backend.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range all {
				if c.ID == id {
					return c
				}
			}
			t.Fatalf("canvas %q not listed", id)
			return CanvasInfo{}
		}

		first, msg := post(postFileInput{Name: "notes.md", Content: "# one\n"})
		if msg != "" {
			t.Fatal(msg)
		}
		if first.Updated || !strings.HasPrefix(first.ID, "notes-md-") || info(first.ID).Title != "notes.md" {
			t.Errorf("first post = %+v, title %q", first, info(first.ID).Title)
		}
		// No id: never lands on the earlier post, same name or not.
		if second, _ := post(postFileInput{Name: "notes.md", Content: "# two\n"}); second.ID == first.ID {
			t.Errorf("two posts without an id share canvas %q", second.ID)
		}

		// Updating keeps the metadata the call doesn't mention.
		if _, err := s.backend.Add(ctx, first.ID, "Notes", "about things", "*"); err != nil {
			t.Fatal(err)
		}
		upd, msg := post(postFileInput{Name: "notes.md", Content: "# three\n", ID: first.ID})
		if msg != "" || !upd.Updated || upd.URL == "" {
			t.Errorf("update = %+v, %q", upd, msg)
		}
		if data, err := s.backend.ReadFile(ctx, first.ID, "notes.md"); err != nil || string(data) != "# three\n" {
			t.Errorf("content after update = %q, %v", data, err)
		}
		if got := info(first.ID); got.Title != "Notes" || got.Description != "about things" || got.Icon != "*" {
			t.Errorf("an update without a title changed the metadata: %+v", got)
		}
		if _, msg := post(postFileInput{Name: "notes.md", Content: "x", ID: first.ID, Title: "Renamed"}); msg != "" {
			t.Fatal(msg)
		}
		if got := info(first.ID); got.Title != "Renamed" || got.Description != "about things" || got.Icon != "*" {
			t.Errorf("a new title should change only the title: %+v", got)
		}

		// Never over somebody's canvas.
		if _, err := s.backend.Add(ctx, "app", "App", "", ""); err != nil {
			t.Fatal(err)
		}
		if err := s.backend.WriteFile(ctx, "app", "index.html", []byte("app")); err != nil {
			t.Fatal(err)
		}
		if _, msg := post(postFileInput{Name: "notes.md", Content: "x", ID: "app", Title: "Mine"}); !strings.Contains(msg, "already exists") {
			t.Errorf("posting over a canvas: %q, want a refusal", msg)
		}
		if got := info("app").Title; got != "App" {
			t.Errorf("a refused post renamed the canvas to %q", got)
		}
		if files, err := s.backend.ListFiles(ctx, "app"); err != nil || len(files) != 1 {
			t.Errorf("a refused post left files %v, %v", files, err)
		}

		// An explicit id that is free is created.
		if out, msg := post(postFileInput{Name: "a.go", Content: "package a\n", ID: "mine"}); msg != "" || out.ID != "mine" || out.Updated {
			t.Errorf("new explicit id = %+v, %q", out, msg)
		}

		for _, in := range []postFileInput{
			{Name: "", Content: "x"},
			{Name: "../up.md", Content: "x"},
			{Name: "index.html", Content: "x"},
			{Name: ".env", Content: "x"},
			{Name: "a.md", Content: "x", ID: "no/slash"},
			{Name: "a.log", Content: strings.Repeat("x", maxFileBytes+1)},
		} {
			if _, msg := post(in); msg == "" {
				t.Errorf("post(name %q, id %q, %d bytes) succeeded, want an error", in.Name, in.ID, len(in.Content))
			}
		}
	})
}

// TestPostFileThroughTheProtocol checks the registered tool end to end, and
// that list's output did not grow a field for it.
func TestPostFileThroughTheProtocol(t *testing.T) {
	b := newHubBackendWithPublicBase(t, "")
	session := connectInMemory(t, newServer(b, config.Config{Dir: t.TempDir()}, "test", false, nil))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "post_file", Arguments: map[string]any{"name": "build.log", "content": "\x1b[31mfailed\x1b[0m\n"},
	})
	if err != nil || res.IsError {
		t.Fatalf("post_file: %v, %v", err, res)
	}
	out, _ := res.StructuredContent.(map[string]any)
	if out["id"] == "" || out["url"] == "" || out["updated"] != false {
		t.Errorf("structured result = %v", out)
	}
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("list: %v, %v", err, res)
	}
	out, _ = res.StructuredContent.(map[string]any)
	canvases, _ := out["canvases"].([]any)
	if len(canvases) != 1 {
		t.Fatalf("list = %v", out)
	}
	for k := range canvases[0].(map[string]any) {
		if strings.EqualFold(k, "description") {
			t.Errorf("list output has a %q field", k)
		}
	}
}

// TestPostFileFailureNamesTheCanvas: when a first post fails, the caller learns
// the id it was given, and a hub is left with no half-made canvas.
func TestPostFileFailureNamesTheCanvas(t *testing.T) {
	ctx := context.Background()
	id := regexp.MustCompile(`canvas notes-md-[0-9a-f]{8}: `)
	t.Run("hub", func(t *testing.T) {
		cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
		hub, err := scrimserver.NewHub(cfg, scrimserver.HubOptions{PushToken: "tok"})
		if err != nil {
			t.Fatal(err)
		}
		status := http.StatusInternalServerError
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut { // the request that carries the file
				w.WriteHeader(status)
				return
			}
			hub.Handler().ServeHTTP(w, r)
		}))
		t.Cleanup(ts.Close)
		b := newHubBackend(ts.URL, "", "tok")
		s := &server{backend: b}
		res, _, err := s.handlePostFile(ctx, nil, postFileInput{Name: "notes.md", Content: "x"})
		if err != nil || !res.IsError || !id.MatchString(mustText(t, res)) {
			t.Errorf("failed post = %v, %q", err, mustText(t, res))
		}
		status = http.StatusMethodNotAllowed
		if res, _, _ := s.handlePostFile(ctx, nil, postFileInput{Name: "notes.md", Content: "x"}); !res.IsError || !strings.Contains(mustText(t, res), "too old") {
			t.Errorf("post to an older hub = %q", mustText(t, res))
		}
		if all, err := b.List(ctx); err != nil || len(all) != 0 {
			t.Errorf("failed posts left %v, %v", all, err)
		}
	})
	t.Run("local", func(t *testing.T) {
		cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
		daemon := scrimserver.New(cfg).Handler()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			daemon.ServeHTTP(w, r)
			if r.Method == http.MethodPost {
				_ = os.RemoveAll(cfg.CanvasesDir()) // so writing the file fails
			}
		}))
		t.Cleanup(ts.Close)
		withResolveDaemon(t, func(config.Config, bool) (*apiclient.Client, *state.State, bool, error) {
			return apiclient.New(ts.URL), &state.State{Host: "127.0.0.1"}, true, nil
		})
		s := &server{backend: newLocalBackend(cfg), cfg: cfg, local: true}
		res, _, err := s.handlePostFile(ctx, nil, postFileInput{Name: "notes.md", Content: "x"})
		if err != nil || !res.IsError || !id.MatchString(mustText(t, res)) || !strings.Contains(mustText(t, res), "empty") {
			t.Errorf("failed post = %v, %q", err, mustText(t, res))
		}
	})
}

// post_file calls racing for one new canvas: one wins, the rest are refused,
// and the canvas holds only the winner's file.
func TestConcurrentPostFilesToOneCanvas(t *testing.T) {
	postFileBackends(t, func(t *testing.T, s *server) {
		const posts = 8
		for round := range 10 {
			id := fmt.Sprintf("race-%d", round)
			var results [posts]*mcp.CallToolResult
			var wg sync.WaitGroup
			for i := range posts {
				wg.Go(func() {
					in := postFileInput{ID: id, Name: fmt.Sprintf("f%d.md", i), Content: "x"}
					results[i], _, _ = s.handlePostFile(t.Context(), nil, in)
				})
			}
			wg.Wait()

			var won []string
			for i, res := range results {
				if msg := mustText(t, res); !res.IsError {
					won = append(won, fmt.Sprintf("f%d.md", i))
				} else if !strings.Contains(msg, id) {
					t.Errorf("%s: f%d.md refused with %q, want the canvas named", id, i, msg)
				}
			}
			files, err := s.backend.ListFiles(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if len(won) != 1 || len(files) != 1 || files[0].Path != won[0] {
				t.Fatalf("%s: posts that succeeded = %v, files = %v; want the same single file", id, won, files)
			}
		}
	})
}

// TestSymlinkedCanvas: the daemon's list leaves such a canvas out,
// but it exists and its files count.
func TestSymlinkedCanvas(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
	ts := httptest.NewServer(scrimserver.New(cfg).Handler())
	t.Cleanup(ts.Close)
	withResolveDaemon(t, func(config.Config, bool) (*apiclient.Client, *state.State, bool, error) {
		return apiclient.New(ts.URL), &state.State{Host: "127.0.0.1"}, true, nil
	})
	b := newLocalBackend(cfg)
	real := t.TempDir()
	if err := os.WriteFile(filepath.Join(real, "index.html"), []byte("<h1>app</h1>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.CanvasesDir(), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(cfg.CanvasesDir(), "linked")); err != nil {
		t.Fatal(err)
	}
	files, err := b.ListFiles(t.Context(), "linked")
	if err != nil || len(files) != 1 || files[0].Path != "index.html" {
		t.Errorf("ListFiles = %v, %v, want index.html", files, err)
	}
	if _, _, err := b.PostFile(t.Context(), "linked", "notes.md", []byte("x"), ""); err == nil {
		t.Error("post_file added to a canvas that already has its own page, want it refused")
	}
	if _, err := os.Stat(filepath.Join(real, "notes.md")); err == nil {
		t.Error("the refused file was written")
	}
	if err := os.Mkdir(filepath.Join(cfg.CanvasesDir(), "other"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CopyCanvas(t.Context(), "other", "linked", true); err == nil {
		t.Error("copy_canvas replaced the link, want it refused")
	}
	if fi, err := os.Lstat(filepath.Join(cfg.CanvasesDir(), "linked")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link is gone: %v", err)
	}
}
