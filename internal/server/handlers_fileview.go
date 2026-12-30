package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jedwards1230/scrim/internal/fileview"
	"github.com/jedwards1230/scrim/internal/gzipx"
)

// viewParam asks for a file's rendered page instead of its bytes:
// /c/<id>/notes.md?view. Only the bare form counts (`?view`, or `?view=` as a
// re-encoded query spells it), so a page's or script's own `?view=grid` keeps
// meaning whatever it meant.
const viewParam = "view"

func wantsView(r *http.Request) bool { return isViewQuery(r.URL.Query()) }

func isViewQuery(q url.Values) bool {
	v, ok := q[viewParam]
	return ok && len(v) == 1 && v[0] == ""
}

// servable is what a canvas path resolves to.
type servable struct {
	// target is the file on disk.
	target string
	// viaIndex reports that target is a directory's index file.
	viaIndex bool
	// view reports that the response is target's rendered page.
	view bool
	// raw is the raw file's URL relative to the requested one.
	raw string
	// waiting reports that the canvas root has no page to show yet: there is no
	// target, and the response is a waitingPage.
	waiting bool
	// files are the canvas-relative slash paths a waiting page lists, and more
	// reports that the canvas holds others.
	files []string
	more  bool
}

// isPage reports whether the response is an HTML page rather than the file's
// own bytes.
func (sv servable) isPage() bool {
	return sv.waiting || sv.view || isHTMLFile(sv.target) || (sv.viaIndex && fileview.IsMarkdown(sv.target))
}

func isHTMLFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html", ".htm":
		return true
	}
	return false
}

// resolveServable is resolveServablePath plus rendered file views:
//
//   - with view set, a file resolves to its rendered page. An HTML file is
//     already a page and an index is already rendered, so neither changes;
//   - the root of a canvas that has no index and holds exactly one file
//     resolves to that file's page -- what a posted file looks like;
//   - the root of a canvas with no index and no files, or several, resolves to
//     a waiting page, which lists the files. It is a page and not a 404 because
//     an agent often writes the index last, and a tab reloaded into a 404 has
//     no live reload to leave it by.
//
// Subdirectories get none of this: without an index they are a 404.
func resolveServable(canvasRoot, subpath string, view bool) (servable, error) {
	target, viaIndex, err := resolveServablePath(canvasRoot, subpath)
	if err == nil {
		sv := servable{target: target, viaIndex: viaIndex, raw: fileview.RelativeURL(filepath.Base(target))}
		if view && !viaIndex && !isHTMLFile(target) {
			sv.view = true
		}
		return sv, nil
	}
	if !errors.Is(err, os.ErrNotExist) || strings.Trim(subpath, "/") != "" {
		return servable{}, err
	}
	files, more, walkErr := canvasFiles(canvasRoot, maxListedFiles)
	if walkErr != nil {
		return servable{}, err
	}
	switch len(files) {
	case 0:
		return servable{waiting: true}, nil
	case 1:
		// Back through the same guards as any requested path.
		rel := files[0]
		target, _, err = resolveServablePath(canvasRoot, rel)
		if err != nil {
			return servable{}, err
		}
		return servable{target: target, view: !isHTMLFile(target), raw: fileview.RelativeURL(rel)}, nil
	}
	// List only what a link would open: a symlink may lead out of the canvas,
	// or nowhere, or to a directory.
	files = slices.DeleteFunc(files, func(rel string) bool {
		_, viaIndex, err := resolveServablePath(canvasRoot, rel)
		return err != nil || viaIndex
	})
	if len(files) == 0 {
		return servable{}, err
	}
	return servable{waiting: true, files: files, more: more}, nil
}

// maxListedFiles bounds the files a waiting page lists, and so the walk that
// finds them.
const maxListedFiles = 100

// canvasFiles returns the canvas-relative slash paths of up to limit files
// under root, and whether there are more. Dotfiles are never served, so they
// don't count.
func canvasFiles(root string, limit int) (files []string, more bool, err error) {
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Directories, and pipes and the like, aren't files to show. A symlink
		// counts: resolving it is up to resolveServablePath.
		if t := d.Type(); !t.IsRegular() && t != fs.ModeSymlink {
			return nil
		}
		if len(files) == limit {
			more = true
			return filepath.SkipAll
		}
		rel, err := filepath.Rel(root, p)
		files = append(files, filepath.ToSlash(rel))
		return err
	})
	return files, more, err
}

func viewsBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	http.Error(w, "too many pages are being rendered; try again shortly", http.StatusServiceUnavailable)
}

// serveFileView writes the rendered page for sv.target: a file view, or an
// index.md, which is a canvas's own page and so gets the scripts one gets.
func (s *Server) serveFileView(w http.ResponseWriter, r *http.Request, id string, sv servable, mode canvasServeMode) {
	page, err := s.buildFileView(r, id, sv, mode)
	switch {
	case err == nil:
		if csp, ok := blockedPolicy(r); ok {
			setPagePolicy(w, csp) // buildFileView put the guard in
		}
		s.writeRendered(w, page)
	case errors.Is(err, errRenderBusy):
		viewsBusy(w)
	case errors.Is(err, fs.ErrNotExist):
		http.NotFound(w, r)
	default:
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// buildFileView builds the page serveFileView writes. It holds the slots, and
// so must never write to the client: one that doesn't read its response blocks
// the write for as long as it likes, and would keep them from everyone else.
func (s *Server) buildFileView(r *http.Request, id string, sv servable, mode canvasServeMode) (renderedPage, error) {
	select {
	case s.render.requests <- struct{}{}:
		defer func() { <-s.render.requests }()
	default:
		return renderedPage{}, errRenderBusy
	}

	// Open the file before waiting for a turn. The request was authorized just
	// now, and access may be gone by the time the wait is over. A hub never
	// writes into a canvas file, it always puts a new one in place, so the open
	// file keeps the content this reader was allowed to see.
	//
	// O_NONBLOCK, because opening a named pipe would otherwise wait for a writer
	// for as long as it likes. It does nothing to a regular file.
	f, err := os.OpenFile(sv.target, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // target is resolved+validated by resolveServable
	if err != nil {
		return renderedPage{}, fs.ErrNotExist // whatever the reason, as for a raw file
	}
	defer f.Close() //nolint:errcheck // read-only handle, close error not actionable
	fi, err := f.Stat()
	if err != nil {
		return renderedPage{}, err
	}
	if !fi.Mode().IsRegular() {
		return renderedPage{}, fs.ErrNotExist
	}

	if err := s.render.acquire(r.Context(), s.render.views); err != nil {
		return renderedPage{}, errRenderBusy
	}
	defer func() { <-s.render.views }()

	content, err := io.ReadAll(io.LimitReader(f, fileview.MaxRenderBytes))
	if err != nil {
		return renderedPage{}, err
	}
	file := fileview.File{Name: filepath.Base(sv.target), Size: fi.Size(), RawURL: sv.raw, Preview: mode == servePreview}
	kind := fileview.Markdown // an index is a page whatever bytes are in it
	if sv.view {
		kind = fileview.Classify(file.Name, content)
	}
	page := s.fileViewPage(r.Context(), file, kind, content)
	if mode != servePreview && mode != serveHistory {
		if sv.view {
			page = s.injectActiveScript(r, viewScripts(page), mode)
		} else {
			page = s.injectScripts(r, id, page, mode)
		}
	}
	if _, ok := blockedPolicy(r); ok {
		page = guarded(page)
	}
	if acceptsGzip(r) {
		return renderedPage{body: gzipx.Deflate(page), gzipped: true}, nil
	}
	return renderedPage{body: page}, nil
}

// fileViewPage builds the page for a file of this kind whose first bytes, up to the render
// cap, are content. It always produces one: whatever goes wrong with the rich
// form, the same text is shown plain.
func (s *Server) fileViewPage(ctx context.Context, file fileview.File, kind fileview.Kind, content []byte) []byte {
	switch kind {
	case fileview.Image:
		return fileview.ImagePage(file)
	case fileview.Binary:
		return fileview.DownloadPage(file)
	}

	cut := file.Size > int64(len(content))
	if cut {
		// Drop the partial last line, unless that would drop everything.
		if i := strings.LastIndexByte(string(content), '\n'); i > 0 {
			content = content[:i+1]
		}
		file.Notice = fmt.Sprintf("This file is too large to show in full. These are its first %s; open Raw for the rest.",
			fileview.FormatSize(int64(len(content))))
	}
	text := fileview.Text(content)

	switch {
	case kind == fileview.Log:
		// One linear pass, so it needs neither a heavy slot nor the lower cap.
		return fileview.LinesPage(file, fileview.ANSI(text), true)
	case kind == fileview.Markdown && !cut:
		page, err := s.markdownPage(ctx, text, file.Preview)
		if err == nil {
			return page
		}
		file.Notice = "This document took too long to render, so its source is shown instead."
		return fileview.LinesPage(file, fileview.Plain(text), true)
	case cut:
		return fileview.LinesPage(file, fileview.Plain(text), false)
	case len(text) > fileview.MaxHighlightBytes:
		file.Notice = fmt.Sprintf("Shown without highlighting, because it is over %s.", fileview.FormatSize(fileview.MaxHighlightBytes))
		return fileview.LinesPage(file, fileview.Plain(text), false)
	}
	body, err := runHeavy(ctx, s.render, newRenderKey("code", file.Name, text), func(ctx context.Context) (fileview.Body, error) {
		return fileview.HighlightFile(ctx, file.Name, text)
	})
	if err != nil {
		if !errors.Is(err, fileview.ErrNoLexer) {
			file.Notice = "Shown without highlighting, because it took too long."
		}
		body = fileview.Plain(text)
	}
	return fileview.LinesPage(file, body, false)
}

// markdownPage renders a markdown document inside the page skeleton.
func (s *Server) markdownPage(ctx context.Context, source string, preview bool) ([]byte, error) {
	html, err := runHeavy(ctx, s.render, newRenderKey("markdown", "", source), func(ctx context.Context) ([]byte, error) {
		return renderMarkdown(ctx, []byte(source))
	})
	if err != nil {
		return nil, err
	}
	if preview {
		// Share the cached render with the full canvas, but skip its copy helper.
		html = bytes.TrimSuffix(html, markdownCopyScript)
	}
	return wrapInSkeleton(html), nil
}

// frameScriptLean is the injected script without its comments, for file views. HTML canvases keep the scripts exactly as they
// were. frameActiveScriptLean is for both.
var (
	frameScriptLean       = withoutComments(frameScript)
	frameActiveScriptLean = withoutComments(frameActiveScript)
)

// withoutComments drops a script's whole-line // comments and indentation. It
// is only for scrim's own assets, which have no multi-line strings.
func withoutComments(js string) string {
	var b strings.Builder
	for _, line := range strings.Split(js, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "//") {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// viewScripts appends live reload to a file view. A file view gets no
// scrim.storage client: it is a file, not an app.
func viewScripts(page []byte) []byte {
	return injectBeforeBodyEnd(page, []byte("<script>\n"+frameScriptLean+"</script>\n"))
}

// renderedPage is a page scrim rendered itself (a file view, or markdown),
// gzipped when the client takes it: highlighted code shrinks about tenfold.
// HTML canvases don't come through here, and raw files keep their identity
// encoding, so range requests on them work as before.
type renderedPage struct {
	body    []byte
	gzipped bool
}

// writeRendered writes a finished page. No slot bounds these (writeInSlices).
func (s *Server) writeRendered(w http.ResponseWriter, page renderedPage) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// See writeHTML: never kept by any cache.
	h.Set("Cache-Control", "no-store")
	h.Add("Vary", "Accept-Encoding")
	if page.gzipped {
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("Content-Length", strconv.Itoa(len(page.body)))
	s.writeInSlices(context.Background(), w, page.body)
}

// writeInSlices writes a body that is in memory. A client that stops reading is
// cut off, or its connection and the body would stay for good: each slice must
// be on its way within s.render.stall of the one before it. A client that is
// only slow gets it all, unless ctx ends first.
func (s *Server) writeInSlices(ctx context.Context, w http.ResponseWriter, body []byte) {
	rc := http.NewResponseController(w)
	// The deadline is the connection's, which may go on to carry a live-reload
	// stream or a long download. net/http clears it after each response too.
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	end, ends := ctx.Deadline()
	w.WriteHeader(http.StatusOK)
	for slice := range slices.Chunk(body, renderedSlice) {
		by := time.Now().Add(s.render.stall)
		if ends && end.Before(by) {
			by = end
		}
		if ctx.Err() != nil {
			// Nothing more, not even what net/http still buffers.
			_ = rc.SetWriteDeadline(time.Now())
			break
		}
		_ = rc.SetWriteDeadline(by)
		if _, err := w.Write(slice); err != nil {
			return
		}
	}
	_ = rc.Flush() // what net/http still buffers, while the deadline holds
}

// acceptsGzip reports whether the client takes a gzipped response, honoring an
// explicit refusal ("gzip;q=0").
func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		q, hasQ := strings.CutPrefix(strings.ReplaceAll(params, " ", ""), "q=")
		v, err := strconv.ParseFloat(q, 64)
		return !hasQ || (err == nil && v > 0)
	}
	return false
}
