package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

const galleryPreviewQuery = "?__scrim_preview"

func galleryPreviewLocation(t *testing.T, s *Server, id string, cookie *http.Cookie) string {
	t.Helper()
	root := "/c/" + id + "/"
	rec := getAs(t, s, root+galleryPreviewQuery, cookie, "text/html")
	location := rec.Header().Get("Location")
	u, err := url.Parse(location)
	if rec.Code < 300 || rec.Code >= 400 || err != nil || u.IsAbs() || u.Host != "" || u.Fragment != "" || "?"+u.RawQuery != galleryPreviewQuery {
		t.Fatalf("GET %s = %d Location %q; want redirect to the same canvas's frame preview", root+galleryPreviewQuery, rec.Code, location)
	}
	prefix := root + "__raw/"
	token, ok := strings.CutPrefix(u.Path, prefix)
	token, hasSlash := strings.CutSuffix(token, "/")
	if !ok || !hasSlash || token == "" || strings.Contains(token, "/") {
		t.Fatalf("preview location %q lacks a frame token under %s", location, prefix)
	}
	return location
}

func TestGalleryPreviewRespectsCanvasVisibility(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvasRef(t, s, "report", canvas.Ref{Subject: "preview-owner", Address: "owner@example.com"})
	owner := sessionFor(t, auth, idp, "preview-owner", "owner@example.com", nil)
	viewer := sessionFor(t, auth, idp, "preview-viewer", "viewer@example.com", nil)
	ownerFrame := galleryPreviewLocation(t, s, "report", owner)
	checkDenied := func() {
		t.Helper()
		rec := getAs(t, s, "/c/report/"+galleryPreviewQuery, viewer, "text/html")
		if rec.Code != http.StatusNotFound || rec.Header().Get("Location") != "" {
			t.Fatalf("unshared preview = %d Location %q; want 404 without a frame URL", rec.Code, rec.Header().Get("Location"))
		}
	}
	checkDenied()
	if err := canvas.AddGrant(s.metaDir, "report", canvas.Grant{Kind: canvas.GrantUser, Target: "viewer@example.com", Role: canvas.RoleViewer}); err != nil {
		t.Fatal(err)
	}
	viewerFrame := galleryPreviewLocation(t, s, "report", viewer)
	if rec := getAs(t, s, viewerFrame, nil, "text/html"); rec.Code != http.StatusOK {
		t.Fatalf("Viewer's frame without a session cookie = %d; want 200", rec.Code)
	}
	if _, err := canvas.RemoveGrant(s.metaDir, "report", func(g canvas.Grant) bool { return g.Target == "viewer@example.com" }); err != nil {
		t.Fatal(err)
	}
	checkDenied()
	if rec := getAs(t, s, viewerFrame, nil, "text/html"); rec.Code != http.StatusNotFound {
		t.Errorf("revoked Viewer's existing frame URL = %d; want 404", rec.Code)
	}
	if rec := getAs(t, s, ownerFrame, nil, "text/html"); rec.Code != http.StatusOK {
		t.Errorf("owner's frame after Viewer revocation = %d; want 200", rec.Code)
	}
}

func TestGalleryPreviewUsesCanvasRootWithoutInteractiveHelpers(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "")
	const doc = "<!doctype html><html><head><title>Daily totals</title></head><body><h1>Daily totals</h1></body></html>"
	writeCanvas(t, s, "report", doc)
	writeCanvasFile(t, s, "notes", "index.md", "# Workshop notes\n\n```go\nvar total = 17\n```\n")
	writeCanvasFile(t, s, "output", "build.log", "Samples processed: 17\n")
	writeCanvasFile(t, s, "binary", "sample.bin", "\x00\x01\x02")
	createEmpty(t, s, "new", canvas.Ref{})

	for _, tc := range []struct{ id, marker string }{
		{"report", "<h1>Daily totals</h1>"},
		{"notes", ">Workshop notes</h1>"},
		{"output", "Samples processed: 17"},
		{"binary", "Open the canvas to download this file."},
		{"new", waitingHeading},
	} {
		t.Run(tc.id, func(t *testing.T) {
			location := galleryPreviewLocation(t, s, tc.id, nil)
			rec := getAs(t, s, location, nil, "text/html")
			body := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(body, tc.marker) {
				t.Fatalf("preview = %d; want 200 containing %q:\n%s", rec.Code, tc.marker, body)
			}
			if strings.Contains(body, "<script") || (tc.id == "report" && body != doc) {
				t.Errorf("preview contains helpers or changed the complete HTML document:\n%s", body)
			}
			for header, want := range map[string]string{
				"Cache-Control":   "no-store",
				"Referrer-Policy": "no-referrer",
			} {
				if got := rec.Header().Get(header); got != want {
					t.Errorf("%s = %q; want %q", header, got, want)
				}
			}
			policy := map[string]string{}
			for _, directive := range strings.Split(rec.Header().Get("Content-Security-Policy"), ";") {
				name, value, _ := strings.Cut(strings.TrimSpace(directive), " ")
				policy[name] = value
			}
			if value, ok := policy["sandbox"]; !ok || value != "" {
				t.Errorf("expected sandbox without allowances, got CSP %q", rec.Header().Get("Content-Security-Policy"))
			}
			for _, kind := range []string{"script-src", "frame-src", "connect-src"} {
				value, ok := policy[kind]
				if !ok {
					value = policy["default-src"]
				}
				if value != "'none'" {
					t.Errorf("effective %s = %q; want 'none'", kind, value)
				}
			}
		})
	}
}

func TestGalleryPreviewOnlyMatchesExactHubQuery(t *testing.T) {
	for mode, s := range waitingServers(t) {
		t.Run(mode, func(t *testing.T) {
			writeCanvas(t, s, "report", "<!doctype html><h1>Daily totals</h1>")
			queries := []string{"?__scrim_preview=", "?__scrim_preview&other=1", "?%5f_scrim_preview"}
			if mode == "daemon" {
				queries = append(queries, galleryPreviewQuery)
			}
			for _, query := range queries {
				rec := getAs(t, s, "/c/report/"+query, nil, "text/html")
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="canvas-frame"`) {
					t.Errorf("GET /c/report/%s = %d; want the normal canvas shell", query, rec.Code)
					continue
				}
				frame := getAs(t, s, iframeSrc(t, rec.Body.String())+query, nil, "text/html")
				if frame.Code != http.StatusOK || !strings.Contains(frame.Body.String(), frameScript) {
					t.Errorf("frame with query %s = %d; want a canvas with its normal reload listener", query, frame.Code)
				}
			}
			if mode == "daemon" {
				gallery := getAs(t, s, "/", nil, "text/html")
				if gallery.Code != http.StatusOK || strings.Contains(gallery.Body.String(), galleryPreviewQuery) {
					t.Error("local gallery must load without any canvas preview URLs")
				}
			}
		})
	}
}
