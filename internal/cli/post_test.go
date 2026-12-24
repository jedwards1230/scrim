package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/server"
	"github.com/jedwards1230/scrim/internal/state"
)

// postRig is somewhere to post to: extra args that select it, and where its
// canvases end up.
type postRig struct {
	args []string
	cfg  config.Config
}

func (r postRig) post(t *testing.T, stdin string, args ...string) (id, stderr string, code int) {
	t.Helper()
	var out, errb bytes.Buffer
	code = cmdPost(append(append([]string{}, args...), r.args...), strings.NewReader(stdin), &out, &errb)
	if code != 0 {
		if out.Len() != 0 {
			t.Errorf("failed post wrote %q to stdout", out.String())
		}
		return "", errb.String(), code
	}
	line := strings.TrimSuffix(out.String(), "\n")
	u, err := url.Parse(line)
	if err != nil || strings.Contains(line, "\n") || !strings.HasPrefix(u.Path, "/c/") {
		t.Fatalf("stdout = %q, want exactly one canvas URL", out.String())
	}
	return strings.Trim(strings.TrimPrefix(u.Path, "/c/"), "/"), errb.String(), 0
}

func (r postRig) file(t *testing.T, id, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(canvas.Dir(r.cfg.CanvasesDir(), id), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (r postRig) info(t *testing.T, id string) canvas.Info {
	t.Helper()
	info, err := canvas.Get(r.cfg.CanvasesDir(), r.cfg.MetaDir(), id)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// postRigs runs fn against a real in-process daemon and a real in-process hub.
func postRigs(t *testing.T, fn func(t *testing.T, r postRig)) {
	t.Run("local", func(t *testing.T) {
		cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
		ts := httptest.NewServer(server.New(cfg).Handler())
		t.Cleanup(ts.Close)
		u, _ := url.Parse(ts.URL)
		port, _ := strconv.Atoi(u.Port())
		if err := state.Save(cfg.StateFilePath(), &state.State{PID: os.Getpid(), Host: "127.0.0.1", Port: port, NoAuth: true, Version: "dev"}); err != nil {
			t.Fatal(err)
		}
		fn(t, postRig{args: []string{"--dir", cfg.Dir}, cfg: cfg})
	})
	t.Run("hub", func(t *testing.T) {
		const token = "post-test-token"
		cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
		hub, err := server.NewHub(cfg, server.HubOptions{PushToken: token})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(hub.Handler())
		t.Cleanup(ts.Close)
		// A --dir that must stay untouched: --to keeps nothing locally.
		local := filepath.Join(t.TempDir(), "local")
		fn(t, postRig{args: []string{"--to", ts.URL + "/", "--token", token, "--dir", local}, cfg: cfg})
		if _, err := os.Stat(local); err == nil {
			t.Error("posting to a hub created local state")
		}
	})
}

func TestCmdPost(t *testing.T) {
	calls := stubLaunchBrowser(t)
	t.Setenv(openBrowserEnvVar, "1")
	postRigs(t, func(t *testing.T, r postRig) {
		dir := t.TempDir()
		write := func(rel, body string) string {
			t.Helper()
			p := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}
		notes := write("a/notes.md", "# one\n")

		id, _, code := r.post(t, "", notes)
		if code != 0 {
			t.Fatal("post failed")
		}
		if !strings.HasPrefix(id, "notes-md-") || r.file(t, id, "notes.md") != "# one\n" || r.info(t, id).Title != "notes.md" {
			t.Errorf("first post: id %q, title %q", id, r.info(t, id).Title)
		}

		// The same file again: same canvas, new content.
		write("a/notes.md", "# two\n")
		if again, _, _ := r.post(t, "", notes, "--title", "My notes"); again != id || r.file(t, id, "notes.md") != "# two\n" {
			t.Errorf("reposting gave %q, want %q with the new content", again, id)
		}
		// A repost without a title keeps the one it has.
		if _, _, code := r.post(t, "", notes); code != 0 || r.info(t, id).Title != "My notes" {
			t.Errorf("repost left title %q", r.info(t, id).Title)
		}
		// A same-named file elsewhere is a different post.
		if other, _, _ := r.post(t, "", write("b/notes.md", "# other\n")); other == id {
			t.Error("two different files share a canvas")
		}
		if r.file(t, id, "notes.md") != "# two\n" {
			t.Error("posting another file changed the first")
		}

		// stdin.
		s1, _, _ := r.post(t, "hello", "-")
		s2, _, _ := r.post(t, "world", "-")
		if s1 == s2 || r.file(t, s1, "stdin.txt") != "hello" {
			t.Errorf("unnamed stdin: ids %q and %q, want a new canvas each time", s1, s2)
		}
		n1, _, _ := r.post(t, "one", "-", "--name", "make.log")
		n2, _, _ := r.post(t, "two", "--name", "make.log", "-")
		if n1 != n2 || r.file(t, n1, "make.log") != "two" {
			t.Errorf("named stdin: ids %q and %q, want one canvas", n1, n2)
		}

		// An explicit id.
		if got, _, _ := r.post(t, "package a\n", "-", "--name", "a.go", "--id", "mine"); got != "mine" {
			t.Errorf("--id mine gave %q", got)
		}
	})
	if len(*calls) != 0 {
		t.Errorf("post launched a browser: %v", *calls)
	}
}

// TestCmdPostNeverOverwritesAnotherCanvas is the collision rule: an existing
// canvas is updated only when it is empty or holds just this file.
func TestCmdPostNeverOverwritesAnotherCanvas(t *testing.T) {
	postRigs(t, func(t *testing.T, r postRig) {
		tests := []struct {
			id    string
			files []string
			ok    bool
		}{
			{"empty", nil, true},
			{"same", []string{"a.md"}, true},
			{"page", []string{"index.html"}, false},
			{"other", []string{"b.md"}, false},
			{"both", []string{"a.md", "b.md"}, false},
		}
		for _, tc := range tests {
			dir, err := canvas.Create(r.cfg.CanvasesDir(), r.cfg.MetaDir(), tc.id, "Theirs", "desc", "*", canvas.Ref{})
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte("theirs"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, errText, code := r.post(t, "mine", "-", "--name", "a.md", "--id", tc.id, "--title", "Mine")
			info := r.info(t, tc.id)
			if tc.ok {
				if code != 0 || r.file(t, tc.id, "a.md") != "mine" || info.Title != "Mine" || info.Description != "desc" {
					t.Errorf("%s: code %d (%s), info %+v; want it updated, keeping the description", tc.id, code, errText, info)
				}
				continue
			}
			if code != 1 || !strings.Contains(errText, "already exists") {
				t.Errorf("%s: code %d, stderr %q; want a refusal", tc.id, code, errText)
			}
			if info.Title != "Theirs" {
				t.Errorf("%s: a refused post renamed the canvas to %q", tc.id, info.Title)
			}
			got, err := canvas.Files(r.cfg.CanvasesDir(), tc.id)
			if err != nil || len(got) != len(tc.files) {
				t.Errorf("%s: a refused post left files %v, %v", tc.id, got, err)
			}
			for _, f := range tc.files {
				if r.file(t, tc.id, f) != "theirs" {
					t.Errorf("%s: a refused post changed %s", tc.id, f)
				}
			}
		}
	})
}

func TestCmdPostErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.md")
	big := filepath.Join(dir, "big.log")
	index := filepath.Join(dir, "index.md")
	for _, p := range []string{file, index} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(big, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(big, maxPostBytes+1); err != nil {
		t.Fatal(err)
	}
	isolateStore(t)
	const dead = "http://127.0.0.1:1"
	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"nothing", nil, 2, "usage"},
		{"two files", []string{file, file}, 2, "usage"},
		{"token without --to", []string{file, "--token", "x"}, 2, "--token needs --to"},
		{"missing file", []string{filepath.Join(dir, "nope.md"), "--to", dead}, 2, "no such file"},
		{"directory", []string{dir, "--to", dead}, 2, "is a directory"},
		{"index name", []string{index, "--to", dead}, 2, "--name"},
		{"path in --name", []string{file, "--name", "../x.md", "--to", dead}, 2, "without a directory"},
		{"bad id", []string{file, "--id", "../x", "--to", dead}, 2, "invalid id"},
		{"too big", []string{big, "--to", dead}, 1, "limit"},
		{"no hub token", []string{file, "--to", dead}, 1, "scrim login"},
		{"unreachable hub", []string{file, "--to", dead, "--token", "x"}, 1, "pushing to " + dead},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			code := cmdPost(append(tc.args, "--dir", filepath.Join(dir, "scrim")), strings.NewReader(""), &out, &errb)
			if code != tc.code || !strings.Contains(errb.String(), tc.want) || out.Len() != 0 {
				t.Errorf("code %d, stdout %q, stderr %q; want %d and %q", code, out.String(), errb.String(), tc.code, tc.want)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(dir, "scrim")); err == nil {
		t.Error("a failed or hub post created local state")
	}
}

// Posts of different files racing for one new canvas: one wins, the rest are
// refused, and the canvas holds only the winner's file.
func TestConcurrentPostsToOneCanvas(t *testing.T) {
	postRigs(t, func(t *testing.T, r postRig) {
		const posts = 8
		for round := range 10 {
			id := "race-" + strconv.Itoa(round)
			var codes [posts]int
			var stderrs [posts]bytes.Buffer
			var wg sync.WaitGroup
			for i := range posts {
				wg.Go(func() {
					args := append([]string{"-", "--name", fmt.Sprintf("f%d.md", i), "--id", id}, r.args...)
					codes[i] = cmdPost(args, strings.NewReader("x"), io.Discard, &stderrs[i])
				})
			}
			wg.Wait()

			var won []string
			for i, code := range codes {
				if code == 0 {
					won = append(won, fmt.Sprintf("f%d.md", i))
				} else if !strings.Contains(stderrs[i].String(), id) {
					t.Errorf("%s: f%d.md refused with %q, want the canvas named", id, i, stderrs[i].String())
				}
			}
			files, err := canvas.Files(r.cfg.CanvasesDir(), id)
			if err != nil {
				t.Fatal(err)
			}
			if len(won) != 1 || len(files) != 1 || files[0].Path != won[0] {
				t.Fatalf("%s: posts that succeeded = %v, files = %v; want the same single file", id, won, files)
			}
		}
	})
}
