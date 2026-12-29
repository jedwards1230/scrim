package server

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/fileview"
	"github.com/jedwards1230/scrim/internal/gzipx"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

// The markdown editor (PRD §7.11). A canvas that is one markdown file gets an
// Edit button in the shell, which opens this page in a frame of its own:
//
//   - The page is the same bytes for everyone, holds nothing of the canvas, and
//     is loaded only when somebody edits, so no canvas gets any larger.
//   - Its frame is sandboxed onto an opaque origin like the canvas frame, and
//     is a different one: no script of the canvas ever runs in it. The shell
//     hands the text over, and does the reading and saving of that one file
//     with the person's own session (see "edit-js" in edit.html.tmpl).
//
// It is built from views/editor.html (see views/README.md) and committed
// compressed, which is also how it is sent.
//
//go:embed assets/editor.html.gz
var editorPageGz []byte

// maxEditorPageBytes bounds inflating scrim's own asset.
const maxEditorPageBytes = 8 << 20

// maxEditableBytes is the largest markdown file the shell offers to edit. The
// editor shows the whole document at once, so a much larger one takes many
// seconds to open, on a phone above all. Saving doesn't get slower with the
// size: see views/src/editor/write.ts.
const maxEditableBytes = 1 << 20

// editorPathPrefix is followed by a hash of the page, so a browser can keep it
// and still gets the new one after an upgrade.
const editorPathPrefix = "/__editor/"

type editorPage struct {
	path  string
	plain []byte
	csp   string
}

// editor is prepared on first use: every scrim command would pay for it
// otherwise.
var editor = sync.OnceValues(func() (editorPage, error) {
	plain, err := gzipx.Inflate(editorPageGz, maxEditorPageBytes)
	if err != nil {
		return editorPage{}, fmt.Errorf("reading the editor page: %w", err)
	}
	sum := sha256.Sum256(plain)
	// The document's own text is never markup here, but if some ever got
	// through, only the page's one script may run, and it can call nobody.
	_, script, _ := bytes.Cut(plain, []byte("<script"))
	_, script, _ = bytes.Cut(script, []byte(">"))
	script, _, found := bytes.Cut(script, []byte("</script>"))
	if !found {
		return editorPage{}, fmt.Errorf("the editor page has no script")
	}
	scriptSum := sha256.Sum256(script)
	return editorPage{
		path:  editorPathPrefix + hex.EncodeToString(sum[:8]),
		plain: plain,
		csp: "sandbox " + editorSandbox + "; default-src 'none'; script-src 'sha256-" +
			base64.StdEncoding.EncodeToString(scriptSum[:]) + "'; style-src 'unsafe-inline'; img-src * data: blob:; " +
			"base-uri 'none'; form-action 'none'; frame-ancestors 'self'",
	}, nil
})

// editorSandbox lets the editor run and open a link in a new window. Like the
// canvas frame it never gets allow-same-origin.
const editorSandbox = "allow-scripts allow-popups"

func isEditorPath(path string) bool {
	page, err := editor()
	return err == nil && path == page.path
}

// handleEditorPage serves the editor. It is public like the API spec: it is
// part of the released binary and says nothing about a canvas or a person, and
// a frame on an opaque origin has no cookie to ask with.
func (s *Server) handleEditorPage(w http.ResponseWriter, r *http.Request) {
	page, err := editor()
	if err != nil || r.URL.Path != page.path {
		http.NotFound(w, r)
		return
	}
	allowFraming(w)
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", page.csp)
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	h.Set("Vary", "Accept-Encoding")
	body := page.plain
	if acceptsGzip(r) {
		h.Set("Content-Encoding", "gzip")
		body = editorPageGz
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// editablePath returns the canvas-relative path of the markdown file the shell
// may offer to edit, or "". The canvas must hold that file and nothing else,
// which is what a posted file looks like: then the page on screen is the file,
// whatever the viewer does in the frame.
func (s *Server) editablePath(id string, sv servable) string {
	if sv.target == "" || !fileview.IsMarkdown(sv.target) {
		return ""
	}
	files, more, err := canvasFiles(canvas.Dir(s.canvasesDir, id), 1)
	if err != nil || more || len(files) != 1 {
		return ""
	}
	// Not through a symlink: a save would replace the link with a file.
	fi, err := os.Lstat(filepath.Join(canvas.Dir(s.canvasesDir, id), filepath.FromSlash(files[0])))
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxEditableBytes {
		return ""
	}
	return files[0]
}

// isEditorSavePath reports whether a request is the shell saving a markdown
// file, the one kind of canvas file a browser session may write.
func isEditorSavePath(method, path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/canvases/")
	if !ok || method != http.MethodPut {
		return false
	}
	_, file, ok := strings.Cut(rest, "/files/")
	return ok && file != "" && fileview.IsMarkdown(file)
}

// editorSave is the operation of an automatic snapshot taken before edits in
// the browser.
const editorSave = "file.save"

// editSession is how long a person's saves share one automatic snapshot. The
// editor saves as they type, and a snapshot for each of those would push every
// older one out of the history within a minute.
const editSession = 10 * time.Minute

// continueEdit returns the change for a save that carries on from the last one:
// the canvas's newest snapshot was taken for a save of the same file by the same
// person not long ago, and nothing has changed the canvas since. That snapshot
// already holds what this editing started from, so it needs no other.
func (s *Server) continueEdit(now time.Time, id, base, result string, actor snapshot.RevisionActor, path string) (canvasChange, bool) {
	entry, ok, err := snapshot.Latest(s.cfg.VersionsDir(), id)
	if err != nil || !ok || !entry.Automatic() {
		return canvasChange{}, false
	}
	if age := now.Sub(entry.Timestamp); age < 0 || age > editSession {
		return canvasChange{}, false
	}
	record, err := readRevision(entry)
	if err != nil || record == nil || record.Operation != editorSave || record.Path != path ||
		record.Actor.Principal != actor.Principal || record.Result != base {
		return canvasChange{}, false
	}
	record.Result = result
	return canvasChange{id: id, base: base, result: result, undo: entry, continues: record}, true
}

// editedInBrowser reports whether the canvas may still hold what somebody saved
// in the browser: no write since then has taken a snapshot. One that changed
// nothing takes none and still moves the version on, so that isn't compared.
func (s *Server) editedInBrowser(id string) bool {
	entry, ok, err := snapshot.Latest(s.cfg.VersionsDir(), id)
	if err != nil || !ok || !entry.Automatic() {
		return false
	}
	record, err := readRevision(entry)
	return err == nil && record != nil && record.Operation == editorSave
}

// recordContinued notes the version a continued edit has reached. If that fails
// the files are saved all the same, and the next save takes its own snapshot.
func recordContinued(change canvasChange) error {
	data, err := json.Marshal(change.continues)
	if err != nil {
		return err
	}
	return writePrivateMetadata(change.undo.Dir+".json", data)
}
