package pushclient

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// unpack extracts a tar archive (as produced by Pack) into dir, for
// asserting Pack's output round-trips.
func unpack(t *testing.T, data []byte, dir string) {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("reading tar entry: %v", err)
		}
		target := filepath.Join(dir, filepath.FromSlash(hdr.Name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatal(err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			f, err := os.Create(target) //nolint:gosec // test-only, target is under t.TempDir()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(f, tr); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
		default:
			t.Fatalf("unpack: unexpected tar entry type %q for %q", string(hdr.Typeflag), hdr.Name)
		}
	}
}

func TestPackRoundTrips(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "index.html"), "<html><body>hi</body></html>")
	writeFile(t, filepath.Join(src, "assets", "app.js"), "console.log('hi')")
	writeFile(t, filepath.Join(src, "assets", "css", "style.css"), "body{}")

	data, err := Pack(src)
	if err != nil {
		t.Fatalf("Pack() error = %v", err)
	}

	dst := t.TempDir()
	unpack(t, data, dst)

	for _, rel := range []string{"index.html", "assets/app.js", "assets/css/style.css"} {
		want, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("reading source %s: %v", rel, err)
		}
		got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("reading unpacked %s: %v", rel, err)
		}
		if string(got) != string(want) {
			t.Errorf("%s round-trip mismatch: got %q, want %q", rel, got, want)
		}
	}
}

func TestPackSkipsSymlinks(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "real.txt"), "real content")
	if err := os.Symlink(filepath.Join(src, "real.txt"), filepath.Join(src, "link.txt")); err != nil {
		t.Fatalf("creating symlink: %v", err)
	}

	data, err := Pack(src)
	if err != nil {
		t.Fatalf("Pack() error = %v", err)
	}

	tr := tar.NewReader(bytes.NewReader(data))
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reading tar entry: %v", err)
		}
		names = append(names, hdr.Name)
	}
	for _, n := range names {
		if n == "link.txt" {
			t.Errorf("Pack() included a symlink entry %q, want it skipped", n)
		}
	}
	found := false
	for _, n := range names {
		if n == "real.txt" {
			found = true
		}
	}
	if !found {
		t.Error("Pack() did not include the regular file real.txt")
	}
}

func TestPushSuccessReturnsHubURL(t *testing.T) {
	var gotAuth, gotTitle, gotMethod, gotPath string
	var gotBody []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotTitle = r.URL.Query().Get("title")
		gotMethod = r.Method
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		gotBody = body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "report", "url": "/c/report/"})
	}))
	defer ts.Close()

	data := []byte("fake tar bytes")
	res, err := Push(t.Context(), ts.URL, "report", "sekret", "My Title", "", "", data, "")
	if err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if want := ts.URL + "/c/report/"; res.URL != want {
		t.Errorf("Push().URL = %q, want %q", res.URL, want)
	}
	// A hub that predates ownership reporting sends neither field; that must
	// read as "unknown", not as an error.
	if res.Owner != "" || res.Visibility != nil {
		t.Errorf("Push() owner/visibility = %q/%v, want empty for a legacy hub response", res.Owner, res.Visibility)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("request method = %q, want POST", gotMethod)
	}
	if gotPath != "/api/push/report" {
		t.Errorf("request path = %q, want /api/push/report", gotPath)
	}
	if gotAuth != "Bearer sekret" {
		t.Errorf("Authorization header = %q, want %q", gotAuth, "Bearer sekret")
	}
	if gotTitle != "My Title" {
		t.Errorf("title query param = %q, want %q", gotTitle, "My Title")
	}
	if string(gotBody) != "fake tar bytes" {
		t.Errorf("request body = %q, want %q", gotBody, "fake tar bytes")
	}
}

func TestPushVersionConflict(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("If-Match"); got != `"v1"` {
			t.Errorf("If-Match = %q", got)
		}
		w.Header().Set("ETag", `"v2"`)
		w.WriteHeader(http.StatusConflict)
	}))
	defer ts.Close()
	_, err := Push(t.Context(), ts.URL, "report", "tok", "", "", "", nil, "v1")
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("v2")) || !bytes.Contains([]byte(err.Error()), []byte("re-read")) {
		t.Fatalf("missing conflict recovery information: %v", err)
	}
}

func TestPushNon2xxReturnsErrorWithBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized: missing or invalid push token", http.StatusUnauthorized)
	}))
	defer ts.Close()

	_, err := Push(t.Context(), ts.URL, "report", "wrong-token", "", "", "", []byte("x"), "")
	if err == nil {
		t.Fatal("Push() error = nil, want an error for a 401 response")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("missing or invalid push token")) {
		t.Errorf("Push() error = %v, want it to include the response body", err)
	}
}

func TestPushDecodesOwnership(t *testing.T) {
	tests := []struct {
		name            string
		body            string
		wantOwner       string
		wantSummary     string
		wantUnreachable bool
	}{
		{
			name:        "user-owned",
			body:        `{"id":"r","url":"/c/r/","owner":"alice@example.com","visibility":{"enforced":true,"owner_only":true,"admin_owned":false,"summary":"only alice@example.com"}}`,
			wantOwner:   "alice@example.com",
			wantSummary: "only alice@example.com",
		},
		{
			name:            "admin-owned on an enforcing hub",
			body:            `{"id":"r","url":"/c/r/","owner":"admin","visibility":{"enforced":true,"owner_only":true,"admin_owned":true,"summary":"no signed-in person"}}`,
			wantOwner:       "admin",
			wantSummary:     "no signed-in person",
			wantUnreachable: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.body)
			}))
			defer ts.Close()
			res, err := Push(t.Context(), ts.URL, "r", "tok", "", "", "", []byte("x"), "")
			if err != nil {
				t.Fatalf("Push() error = %v", err)
			}
			if res.Owner != tt.wantOwner {
				t.Errorf("Owner = %q, want %q", res.Owner, tt.wantOwner)
			}
			if res.Visibility == nil {
				t.Fatal("Visibility = nil, want decoded")
			}
			if res.Visibility.Summary != tt.wantSummary {
				t.Errorf("Summary = %q, want %q", res.Visibility.Summary, tt.wantSummary)
			}
			if res.Visibility.Unreachable() != tt.wantUnreachable {
				t.Errorf("Unreachable() = %v, want %v", res.Visibility.Unreachable(), tt.wantUnreachable)
			}
		})
	}
}

// TestPackFollowsASymlinkedRoot: an empty archive would empty the hub's canvas.
func TestPackFollowsASymlinkedRoot(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "real.txt"), "real content")
	link := filepath.Join(t.TempDir(), "canvas")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	data, err := Pack(link)
	if err != nil {
		t.Fatal(err)
	}
	if hdr, err := tar.NewReader(bytes.NewReader(data)).Next(); err != nil || hdr.Name != "real.txt" {
		t.Errorf("first entry = %v, %v, want real.txt", hdr, err)
	}
}
