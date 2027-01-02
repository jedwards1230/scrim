package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/canvasuploads"
)

const (
	notesUploads = "/api/canvases/notes/uploads"
	uploadCSV    = "heading,value\nalpha,42\n"
)

func configureTestUploadScanner(t *testing.T, result string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("upload scanner and filesystem headroom require Linux or Darwin")
	}
	path := filepath.Join(t.TempDir(), "scanner")
	script := "#!/bin/sh\n[ \"$#\" = 1 ] && [ -r \"$1\" ] || exit 2\nexit " + result + "\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCRIM_HUB_UPLOAD_SCANNER", path)
	t.Setenv("SCRIM_HUB_UPLOAD_MAX_BYTES", "2000000000")
	t.Setenv("SCRIM_HUB_UPLOAD_MIN_FREE_BYTES", "1")
}

func postTestUpload(t *testing.T, s *Server, caller storageCaller, name, typ, body string, status int) publicCanvasUpload {
	t.Helper()
	caller.headers = map[string]string{"Content-Type": typ}
	r := caller.do(t, s, http.MethodPost, notesUploads+"?"+url.Values{"name": {name}}.Encode(), body)
	mustStatus(t, caller.name+" uploads", r, status)
	var f publicCanvasUpload
	if status == http.StatusCreated {
		if err := json.Unmarshal(r.Body.Bytes(), &f); err != nil || !canvasuploads.ValidID(f.ID) || f.Name != name || f.Size != int64(len(body)) {
			t.Fatalf("upload response = %s (%v)", r.Body, err)
		}
	}
	return f
}

func listTestUploads(t *testing.T, s *Server, caller storageCaller) canvasUploadList {
	t.Helper()
	r := caller.do(t, s, http.MethodGet, notesUploads, "")
	mustStatus(t, caller.name+" lists uploads", r, http.StatusOK)
	var list canvasUploadList
	if err := json.Unmarshal(r.Body.Bytes(), &list); err != nil || list.Files == nil {
		t.Fatalf("upload list = %s (%v)", r.Body, err)
	}
	return list
}

func uploadTestContributor(t *testing.T, f storageFixture) {
	t.Helper()
	if err := canvas.AddGrant(f.s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com", Role: canvas.RoleContributor}); err != nil {
		t.Fatal(err)
	}
}

func TestCanvasUploadsAuthorization(t *testing.T) {
	configureTestUploadScanner(t, "0")
	f := newStorageFixture(t)
	uploadTestContributor(t, f)
	editor := storageCaller{name: "editor", cookie: hubLogin(t, f.s, f.idp, "sub-ed", "ed@example.com", true, nil)}
	if err := canvas.AddGrant(f.s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "ed@example.com", Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	postTestUpload(t, f.s, f.grantee, "notes.csv", "text/csv", uploadCSV, http.StatusForbidden)
	mustStatus(t, "editor cannot configure policy", editor.do(t, f.s, http.MethodPut, notesUploads+"/policy", `{"contributors":true}`), http.StatusForbidden)
	mustStatus(t, "owner opens uploads to contributors", f.owner.do(t, f.s, http.MethodPut, notesUploads+"/policy", `{"contributors":true}`), http.StatusOK)
	first := postTestUpload(t, f.s, f.owner, "owners.csv", "text/csv", uploadCSV, http.StatusCreated)
	own := postTestUpload(t, f.s, f.grantee, "mine.csv", "text/plain", uploadCSV, http.StatusCreated)
	postTestUpload(t, f.s, f.groupMember, "viewer.csv", "text/csv", uploadCSV, http.StatusForbidden)
	for _, tc := range []struct {
		caller                            storageCaller
		canUpload, canManage, deleteFirst bool
		deleteOwn                         bool
	}{
		{f.owner, true, true, true, true},
		{editor, true, false, true, true},
		{f.grantee, true, false, false, true},
		{f.groupMember, false, false, false, false},
	} {
		list := listTestUploads(t, f.s, tc.caller)
		if !list.ScannerReady || !list.Contributors || list.CanUpload != tc.canUpload || list.CanManage != tc.canManage || len(list.Files) != 2 {
			t.Fatalf("%s: unexpected list %+v", tc.caller.name, list)
		}
		for _, file := range list.Files {
			if file.ID == first.ID && file.CanDelete != tc.deleteFirst || file.ID == own.ID && file.CanDelete != tc.deleteOwn {
				t.Errorf("%s: unexpected delete permission for %s", tc.caller.name, file.Name)
			}
		}
	}
	got := f.groupMember.do(t, f.s, http.MethodGet, notesUploads+"/"+own.ID, "")
	mustStatus(t, "viewer downloads an attachment", got, http.StatusOK)
	for key, want := range map[string]string{
		"Content-Disposition": "attachment; filename=mine.csv", "Content-Type": "text/csv",
		"X-Content-Type-Options": "nosniff", "Cache-Control": "no-store",
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'; sandbox",
	} {
		if got.Header().Get(key) != want {
			t.Errorf("%s = %q, want %q", key, got.Header().Get(key), want)
		}
	}
	if got.Body.String() != uploadCSV {
		t.Errorf("download changed file: %q", got.Body)
	}
	detailsURL := notesUploads + "/" + own.ID + "?details=1"
	details := f.groupMember.do(t, f.s, http.MethodGet, detailsURL, "")
	mustStatus(t, "viewer reads attachment details", details, http.StatusOK)
	if details.Body.String() != fmt.Sprintf("{\"name\":\"mine.csv\",\"size\":%d}\n", len(uploadCSV)) {
		t.Errorf("attachment details = %q", details.Body.String())
	}
	for _, caller := range []storageCaller{f.link, f.strangerWithLink, f.stranger} {
		mustStatus(t, "no link-based or nonmember download", caller.do(t, f.s, http.MethodGet, notesUploads+"/"+own.ID, ""), http.StatusNotFound)
		query := url.Values{"details": {"1"}}
		if caller.linkKey != "" {
			query.Set("k", caller.linkKey)
			caller.linkKey = ""
		}
		metadataPath := notesUploads + "/" + own.ID + "?" + query.Encode()
		mustStatus(t, "no link-based or nonmember details", caller.do(t, f.s, http.MethodGet, metadataPath, ""), http.StatusNotFound)
	}
	mustStatus(t, "anonymous cannot download", f.anon.do(t, f.s, http.MethodGet, notesUploads+"/"+own.ID, ""), http.StatusUnauthorized)
	mustStatus(t, "contributor cannot remove owner's file", f.grantee.do(t, f.s, http.MethodDelete, notesUploads+"/"+first.ID, ""), http.StatusForbidden)
	mustStatus(t, "contributor removes their own file", f.grantee.do(t, f.s, http.MethodDelete, notesUploads+"/"+own.ID, ""), http.StatusNoContent)
	mustStatus(t, "editor removes another member's file", editor.do(t, f.s, http.MethodDelete, notesUploads+"/"+first.ID, ""), http.StatusNoContent)
	mustStatus(t, "removed upload is gone", f.owner.do(t, f.s, http.MethodGet, notesUploads+"/"+own.ID, ""), http.StatusNotFound)
	mustStatus(t, "removed upload has no details", f.owner.do(t, f.s, http.MethodGet, detailsURL, ""), http.StatusNotFound)
}

func TestCanvasUploadsValidateAndScan(t *testing.T) {
	for _, tc := range []struct {
		name, scanner, filename, typ, body string
		status                             int
	}{
		{"disabled", "", "notes.csv", "text/csv", uploadCSV, http.StatusServiceUnavailable},
		{"unavailable", "2", "notes.csv", "text/csv", uploadCSV, http.StatusServiceUnavailable},
		{"detected", "1", "notes.csv", "text/csv", uploadCSV, http.StatusUnprocessableEntity},
		{"wrong MIME", "0", "notes.csv", "image/png", uploadCSV, http.StatusUnsupportedMediaType},
		{"unrecognized format", "0", "notes.svg", "image/svg+xml", "<svg/>", http.StatusUnsupportedMediaType},
		{"not valid CSV", "0", "notes.csv", "text/csv", "\"open", http.StatusUnsupportedMediaType},
		{"not valid PNG", "0", "notes.png", "image/png", "text", http.StatusUnsupportedMediaType},
		{"invalid name", "0", "folder/notes.csv", "text/csv", uploadCSV, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.scanner == "" {
				t.Setenv("SCRIM_HUB_UPLOAD_SCANNER", "")
			} else {
				configureTestUploadScanner(t, tc.scanner)
			}
			f := newStorageFixture(t)
			postTestUpload(t, f.s, f.owner, tc.filename, tc.typ, tc.body, tc.status)
			if list := listTestUploads(t, f.s, f.owner); len(list.Files) != 0 || list.ScannerReady != (tc.scanner != "") {
				t.Fatalf("a failed upload became visible, or reported the wrong scanner capability: %+v", list)
			}
			assertEmptyUploadStaging(t, f.s)
		})
	}
}

func assertEmptyUploadStaging(t *testing.T, s *Server) {
	t.Helper()
	stage := filepath.Join(s.metaDir, canvasdata.DirName, ".scrim-uploads-staging")
	entries, err := os.ReadDir(stage)
	if err != nil && !os.IsNotExist(err) || len(entries) != 0 {
		t.Fatalf("quarantine was not cleaned: %v (%v)", entries, err)
	}
}

type uploadZeroes struct{}

func (uploadZeroes) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestCanvasUploadsRejectOverLimit(t *testing.T) {
	configureTestUploadScanner(t, "0")
	f := newStorageFixture(t)
	for _, length := range []int64{canvasuploads.MaxFileBytes + 1, -1} {
		body := io.LimitReader(uploadZeroes{}, canvasuploads.MaxFileBytes+1)
		r := httptest.NewRequest(http.MethodPost, notesUploads+"?name=notes.csv", body)
		r.AddCookie(f.owner.cookie)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.ContentLength = length
		w := httptest.NewRecorder()
		f.s.routes().ServeHTTP(w, r)
		mustStatus(t, "oversize body", w, http.StatusRequestEntityTooLarge)
		assertEmptyUploadStaging(t, f.s)
	}
}

// stalledUpload signals when the handler has admitted the upload and released
// both canvas locks. Its bytes are withheld until authorization changes.
type stalledUpload struct {
	ctx     context.Context
	reader  io.Reader
	started chan struct{}
	resume  <-chan struct{}
}

func (u *stalledUpload) Read(p []byte) (int, error) {
	if u.started != nil {
		close(u.started)
		u.started = nil
		select {
		case <-u.resume:
		case <-u.ctx.Done():
			return 0, u.ctx.Err()
		}
	}
	return u.reader.Read(p)
}

func TestCanvasUploadsInterruptedBodyIsNotPublished(t *testing.T) {
	configureTestUploadScanner(t, "0")
	f := newStorageFixture(t)
	body := io.MultiReader(strings.NewReader("heading,value\n"), iotest.ErrReader(io.ErrUnexpectedEOF))
	req := httptest.NewRequest(http.MethodPost, notesUploads+"?name=notes.csv", body)
	req.AddCookie(f.owner.cookie)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	f.s.routes().ServeHTTP(w, req)
	mustStatus(t, "interrupted upload", w, http.StatusRequestTimeout)
	if got := storageCode(w); got != "upload_interrupted" {
		t.Fatalf("interrupted upload returned code %q", got)
	}
	if got := listTestUploads(t, f.s, f.owner); len(got.Files) != 0 {
		t.Fatal("interrupted upload became visible")
	}
	assertEmptyUploadStaging(t, f.s)
}

func TestCanvasUploadsExtendTheGeneralReadDeadline(t *testing.T) {
	configureTestUploadScanner(t, "0")
	f := newStorageFixture(t)
	const generalDeadline = 300 * time.Millisecond
	ts := httptest.NewUnstartedServer(f.s.routes())
	ts.Config.ReadTimeout = generalDeadline
	ts.Start()
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	client := ts.Client()
	transport := client.Transport.(*http.Transport)
	transport.ExpectContinueTimeout = time.Second
	started, resume := make(chan struct{}), make(chan struct{})
	body := &stalledUpload{ctx: ctx, reader: strings.NewReader(uploadCSV), started: started, resume: resume}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+notesUploads+"?name=notes.csv", body)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(f.owner.cookie)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Expect", "100-continue")
	req.ContentLength = int64(len(uploadCSV))
	// The server sends 100 Continue when it starts reading the body, after
	// admission. Pause for longer than the ordinary connection read timeout.
	go func() {
		select {
		case <-started:
		case <-ctx.Done():
			return
		}
		timer := time.NewTimer(generalDeadline + 50*time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			close(resume)
		case <-ctx.Done():
		}
	}()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("slow admitted upload: %s", resp.Status)
	}
}

func TestCanvasUploadsRecheckOnPublish(t *testing.T) {
	configureTestUploadScanner(t, "0")
	f := newStorageFixture(t)
	uploadTestContributor(t, f)
	mustStatus(t, "enable contributions", f.owner.do(t, f.s, http.MethodPut, notesUploads+"/policy", `{"contributors":true}`), http.StatusOK)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	started, resume := make(chan struct{}), make(chan struct{})
	u := &stalledUpload{ctx: ctx, reader: strings.NewReader(uploadCSV), started: started, resume: resume}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, notesUploads+"?name=notes.csv", u)
	r.AddCookie(f.grantee.cookie)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.ContentLength = int64(len(uploadCSV))
	w, done, h := httptest.NewRecorder(), make(chan struct{}), f.s.routes()
	defer func() {
		cancel()
		<-done
	}()
	go func() {
		defer close(done)
		h.ServeHTTP(w, r)
	}()
	select {
	case <-started:
	case <-done:
		t.Fatalf("upload returned before its body was read: %d %s", w.Code, w.Body)
	case <-ctx.Done():
		t.Fatal("upload did not begin")
	}
	if got := listTestUploads(t, f.s, f.owner); len(got.Files) != 0 {
		t.Fatal("quarantined upload was visible")
	}
	postTestUpload(t, f.s, f.grantee, "another.csv", "text/csv", uploadCSV, http.StatusTooManyRequests)
	if _, err := canvas.RemoveGrant(f.s.metaDir, "notes", func(g canvas.Grant) bool { return g.Target == "bob@example.com" }); err != nil {
		t.Fatal(err)
	}
	close(resume)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("upload did not finish")
	}
	mustStatus(t, "upload from revoked member cannot commit", w, http.StatusNotFound)
	if got := listTestUploads(t, f.s, f.owner); len(got.Files) != 0 {
		t.Fatal("upload from a revoked account was published")
	}
	assertEmptyUploadStaging(t, f.s)
}

func TestCanvasUploadsTrashLifecycle(t *testing.T) {
	configureTestUploadScanner(t, "0")
	t.Setenv("SCRIM_HUB_UPLOAD_MAX_BYTES", "32")
	f := newStorageFixture(t)
	f.s.trash.retention = testRetention
	first := postTestUpload(t, f.s, f.owner, "notes.csv", "text/csv", uploadCSV, http.StatusCreated)
	gone := deleteNotes(t, f.s, f.owner)
	mustStatus(t, "deleted canvas uploads are no longer reachable", f.owner.do(t, f.s, http.MethodGet, notesUploads+"/"+first.ID, ""), http.StatusNotFound)
	caller := f.owner
	caller.headers = map[string]string{"Content-Type": "text/csv"}
	mustStatus(t, "stashed upload still counts against the hub quota", caller.do(t, f.s, http.MethodPost, "/api/canvases/other/uploads?name=other.csv", uploadCSV), http.StatusInsufficientStorage)
	restoreItem(t, f.s, f.owner, gone.DeletedID, `{"id":"again"}`, http.StatusOK)
	got := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/again/uploads/"+first.ID, "")
	mustStatus(t, "restored attachment", got, http.StatusOK)
	if got.Body.String() != uploadCSV {
		t.Fatalf("restored upload changed its contents: %q", got.Body)
	}
}
