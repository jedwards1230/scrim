package server

import (
	"archive/tar"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/filepost"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

const (
	// maxPushBytes bounds the total uncompressed size of a pushed archive,
	// so a malicious or buggy client can't exhaust the hub's disk with one
	// request.
	maxPushBytes = 50 * 1024 * 1024 // 50 MiB
	// maxPushEntries bounds the total number of entries -- regular files AND
	// directories -- in a pushed archive, independent of their size. A
	// tar-bomb of many tiny files, or of many empty directories, is a
	// separate attack from one huge file: every entry costs an inode and a
	// syscall (MkdirAll/OpenFile) regardless of its content length, so a
	// directory entry has to count against this cap exactly like a file does.
	maxPushEntries = 1000
	// maxPushBodyBytes is a coarse ceiling on the ENTIRE request body (tar
	// structure + file contents), enforced via http.MaxBytesReader as
	// defense-in-depth on top of the per-content maxPushBytes and per-entry
	// maxPushEntries caps that extractTar applies. It's maxPushBytes plus
	// generous headroom for tar's 512-byte entry headers and padding.
	maxPushBodyBytes = maxPushBytes + 8*1024*1024 // 50 MiB content + 8 MiB tar overhead
)

// renameStagedSwap performs the one failure-prone step of handlePush's swap
// sequence: renaming the freshly staged canvas directory into place over the
// (already moved-aside) previous one. It's a package-level seam -- os.Rename
// in production -- solely so a test can force that rename to fail and exercise
// the rollback path that restores the moved-aside canvas. That failure can't
// be provoked portably through the filesystem alone: the aside-move and the
// staged-swap renames operate within the same parent directory, so no
// permission or path-collision setup fails the swap without also failing the
// aside move that must succeed first. The rollback restore itself deliberately
// stays on os.Rename (not this seam), so the rollback exercises the real
// filesystem. A copy to a new id renames its staged copy into place through
// it too (copyToNew), so a test can fail that rename the same way.
var renameStagedSwap = os.Rename

// errPushTooLarge is returned by extractTar when an archive exceeds
// maxPushBytes or maxPushEntries.
var errPushTooLarge = errors.New("push: archive exceeds the hub's size or file-count limit")

// errPushBadEntry is returned by extractTar for a tar entry that would
// escape the staging root, or that isn't a plain file/directory (a
// symlink, hardlink, device, or fifo entry).
var errPushBadEntry = errors.New("push: unsafe or unsupported tar entry")

// handlePush serves POST /api/push/{id} (hub mode only, see routes.go): the
// request body is an uncompressed tar archive of a canvas's files, which is
// extracted into a staging directory, then atomically swapped into place as
// the canvas -- id/title/description/icon arrive as URL query params.
//
// Extraction always lands in a staging directory under the hub's data dir
// but OUTSIDE canvasesDir (so the filesystem watcher never fires on
// individual staged writes), and the swap into place (move any existing
// canvas aside, rename the staged copy in, then delete the aside copy --
// see the swap-then-delete sequence below) is what the watcher observes:
// a single clean SSE reload, never a partial-serve of a canvas
// mid-extraction, and never a stranded/empty canvas if the critical rename
// fails. Concurrent pushes to the SAME id are serialized by a per-id lock.
func (s *Server) handlePush(w http.ResponseWriter, r *http.Request) {
	s.servePush(w, r, false)
}

// handlePost serves PUT /api/push/{id}: a push of one file that may only make
// a new canvas, or replace one that is empty or holds nothing but a file of
// that name (filepost.CheckUpdate). That is decided under the canvas lock, so
// no file added meanwhile can be lost. A title, description or icon left out
// keeps the one the canvas has.
//
// It is a method of its own, not an option on POST, because a hub that predates
// it answers 405. An option would be ignored there, and the push would replace
// whatever the canvas held.
func (s *Server) handlePost(w http.ResponseWriter, r *http.Request) {
	s.servePush(w, r, true)
}

// servePush is the shared body of handlePush and handlePost.
func (s *Server) servePush(w http.ResponseWriter, r *http.Request, post bool) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Coarse outer ceiling on the whole request body, independent of the
	// finer per-content/per-entry caps extractTar enforces: a client can't
	// stream an unbounded body at the hub even before extractTar gets to
	// reason about individual entries.
	r.Body = http.MaxBytesReader(w, r.Body, maxPushBodyBytes)

	stagingRoot := filepath.Join(s.cfg.Dir, "push-staging")
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil { //nolint:gosec // staging dir lives under the hub's owner-only data dir
		pushFailed(w, "preparing staging area", err)
		return
	}
	staging, err := os.MkdirTemp(stagingRoot, id+"-*")
	if err != nil {
		pushFailed(w, "creating staging directory", err)
		return
	}
	// Cleared once the staging dir has been successfully renamed into place
	// below -- until then, every return path (including a panic-free error
	// return) must clean it up rather than leaking it under stagingRoot.
	stagingOwned := true
	defer func() {
		if stagingOwned {
			_ = os.RemoveAll(staging)
		}
	}()

	if err := extractTar(r.Body, staging, maxPushBytes, maxPushEntries); err != nil {
		status := http.StatusBadRequest
		var maxErr *http.MaxBytesError
		if errors.Is(err, errPushTooLarge) || errors.As(err, &maxErr) {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSONError(w, status, err.Error())
		return
	}

	postName := ""
	if post {
		if postName, err = postedFile(staging); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	if err := os.MkdirAll(s.canvasesDir, 0o755); err != nil { //nolint:gosec // canvases dir is a user-owned working directory
		pushFailed(w, "preparing canvases directory", err)
		return
	}
	canvasDir := canvas.Dir(s.canvasesDir, id)

	// Serialize concurrent pushes to the same canvas id so their swap
	// sequences can't interleave (two clients racing on the aside/rename/
	// delete steps would otherwise silently discard one's content). Pushes
	// to DIFFERENT ids proceed in parallel. The gate authorized this push
	// before the body was extracted; lockForWrite re-decides it under the lock,
	// so a canvas another principal created, or one that changed hands, in the
	// meantime is refused rather than swapped out.
	unlock, ok := s.lockForWrite(w, r, identity.Edit, id)
	if !ok {
		return
	}
	defer unlock()

	// The recorded owner, read strictly and before anything is swapped: a
	// metadata file that cannot be read must fail the push with the canvas
	// untouched, not read as "no owner" and be re-recorded under the pusher.
	existingOwner, _, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas owner")
		return
	}

	// Swap-then-delete: move any existing canvas aside, rename the freshly
	// staged copy into place, then delete the aside copy. This ordering
	// means the one failure-prone step (rename staging -> canvasDir) can be
	// rolled back by restoring the aside copy, so a failed push can never
	// leave the canvas stranded as a 404 the way delete-then-rename would if
	// its second step failed. The aside copy is a tombstone beside the live
	// canvases (canvas.MoveAside), never listed or served, which keeps the id
	// its owner's for as long as no directory is in place (canIfExists):
	// if the rollback fails too, or the hub stops between the renames, the
	// owner's next push or create puts it back (putBackSetAside), and nobody
	// else may create over it meanwhile.
	var tomb string
	_, statErr := os.Stat(canvasDir)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		pushFailed(w, "checking existing canvas", statErr)
		return
	}
	current, ok := s.checkCanvasVersion(w, r, id, exists)
	if !ok {
		return
	}
	if !exists {
		restored, ok := s.putBackSetAside(w, id)
		if !ok {
			return
		}
		// A canvas put back is pushed over like any other; otherwise this is
		// a new canvas: the admin token may not create one on an Accounts
		// hub, and it must not inherit stored data or snapshots left under
		// its id.
		exists = restored
		if exists {
			// Only an unconditional solo push reaches recovery. Keep the
			// restored version for a possible rollback of this swap.
			current, err = s.canvasVersion(id)
			if err != nil {
				versionFailed(w, err)
				return
			}
		} else if s.refuseRecoveryCreate(w, r) || !s.clearForCreate(w, id) {
			return
		}
	}
	q := r.URL.Query()
	title, description, icon := q.Get("title"), q.Get("description"), q.Get("icon")
	operation := "push"
	if post {
		operation = "post"
		if exists {
			info, ok := s.checkPost(w, id, postName, current)
			if !ok {
				return
			}
			title, description, icon = cmp.Or(title, info.Title), cmp.Or(description, info.Description), cmp.Or(icon, info.Icon)
		}
		title = cmp.Or(title, postName)
	}
	// Whatever this replaces is saved first. A first publish and an identical
	// one lose nothing, so they leave no entry in the history.
	replaces := false
	if exists {
		if replaces, err = replacesFiles(canvasDir, staging); err != nil {
			pushFailed(w, "comparing with the previous canvas", err)
			return
		}
	}
	change, ok := s.startChangeWithUndo(w, r, id, current, operation, replaces)
	if !ok {
		return
	}
	if exists {
		if tomb, err = canvas.MoveAside(s.canvasesDir, id); err != nil {
			s.rollbackChange(change)
			pushFailed(w, "moving previous canvas aside", err)
			return
		}
	}

	if err := renameStagedSwap(staging, canvasDir); err != nil {
		// Roll back: put the previous canvas back where it was so this failed
		// push leaves the canvas exactly as it found it rather than missing.
		if tomb != "" {
			if rbErr := putCanvasBack(tomb, canvasDir); rbErr != nil {
				s.restoreCanvasVersion(id, current)
				logging.Error(logging.CategoryHTTP, fmt.Errorf("push canvas: swapping staged canvas into place: %w", fsCause(err)))
				logging.Error(logging.CategoryHTTP, fmt.Errorf("push canvas: moving the previous canvas back: %w", fsCause(rbErr)))
				writeJSONError(w, http.StatusInternalServerError, "swapping staged canvas into place failed, and the previous canvas could not be put back; it is kept aside, and its owner can put it back with create")
				return
			}
		}
		s.rollbackChange(change)
		pushFailed(w, "swapping staged canvas into place", err)
		return
	}
	// The staging directory no longer exists at its original path -- its
	// contents now live at canvasDir, so there is nothing left for the
	// deferred cleanup above to remove.
	stagingOwned = false
	// The new canvas is in place; drop the previous copy, and any a stopped
	// swap left (they are older than the canvas now in place). A failure
	// here leaves a tombstone, but the served canvas is unaffected and the
	// next swap or delete of this id removes it.
	if tomb != "" {
		if err := canvas.RemoveTombstones(s.canvasesDir, id); err != nil {
			logging.Error(logging.CategoryHTTP, fmt.Errorf("push canvas: removing the previous canvas: %w", fsCause(err)))
		}
	}

	// Attribute ownership to the pushing principal (admin for the bare push
	// token, or the forwarded actor) only for a new canvas. A legacy canvas
	// with no recorded owner is the admin's, not the editor pushing it.
	owner := ownerOrAdmin(existingOwner)
	if !exists && existingOwner.Address == "" {
		owner = s.ownerRef(claimsFrom(r.Context()))
	}
	_, metaErr := canvas.CreateStrict(s.canvasesDir, s.metaDir, id, title, description, icon, owner)
	if !s.commitChange(w, change) {
		return
	}
	if metaErr != nil {
		pushFailed(w, "writing canvas metadata", metaErr)
		return
	}

	// Report who now owns the canvas and who can see it, so the pusher learns
	// at once when (say) an admin-token push landed somewhere no signed-in
	// person can read. Additive: id/url are unchanged.
	resp := pushResponse{ID: id, URL: "/c/" + id + "/", Version: change.result}
	if o, ok := s.ownershipOf(id, claimsFrom(r.Context())); ok {
		resp.Owner = o.Owner
		resp.Visibility = &o.Visibility
	}
	status := http.StatusOK
	if post && !exists {
		status = http.StatusCreated
	}
	writeJSON(w, status, resp)
}

// postedFile returns the name of the one file a post's archive holds.
func postedFile(staging string) (string, error) {
	entries, err := os.ReadDir(staging)
	if err != nil || len(entries) != 1 || !entries[0].Type().IsRegular() {
		return "", errors.New("a post's archive must hold exactly one file, and no directory")
	}
	name := entries[0].Name()
	return name, filepost.CheckName(name)
}

// checkPost decides whether a post of name may replace canvas id, which exists
// at version current, and returns the canvas's metadata. Otherwise it answers
// the request. The caller holds the canvas lock.
func (s *Server) checkPost(w http.ResponseWriter, id, name, current string) (canvas.Info, bool) {
	root := canvas.Dir(s.canvasesDir, id)
	var held []string
	// Everything the swap would remove counts, not only what a listing shows.
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		held = append(held, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		pushFailed(w, "checking existing canvas", err)
		return canvas.Info{}, false
	}
	if err := filepost.CheckUpdate(id, name, held); err != nil {
		// The version tells a client that sent one that it was not the problem.
		setVersionHeader(w, current)
		writeJSONError(w, http.StatusConflict, err.Error())
		return canvas.Info{}, false
	}
	info, err := canvas.GetStrict(s.canvasesDir, s.metaDir, id)
	if err != nil {
		pushFailed(w, "reading canvas metadata", err)
		return canvas.Info{}, false
	}
	return info, true
}

// pushFailed answers a push whose file operation failed with a generic 500
// naming the step, logging only the error's cause: neither the response nor
// the log carries a server path.
func pushFailed(w http.ResponseWriter, step string, err error) {
	logging.Error(logging.CategoryHTTP, fmt.Errorf("push canvas: %s: %w", step, fsCause(err)))
	writeJSONError(w, http.StatusInternalServerError, step+" failed")
}

// pushResponse is POST /api/push/{id}'s body. Owner and Visibility are
// additive, and omitted when ownershipOf withholds them (see there).
type pushResponse struct {
	ID         string                `json:"id"`
	URL        string                `json:"url"`
	Version    string                `json:"version"`
	Owner      string                `json:"owner,omitempty"`
	Visibility *apiclient.Visibility `json:"visibility,omitempty"`
}

// extractTar reads an uncompressed tar archive from r and extracts it into
// root, enforcing maxBytes (total uncompressed size across every regular
// file) and maxEntries (total entry count -- files and directories alike).
// Every entry's target path is validated to stay within root (see
// safeJoin); only regular files and directories are extracted -- symlinks,
// hardlinks, and device/fifo entries are rejected outright (errPushBadEntry)
// rather than silently skipped, since a hub is a shared, network-reachable
// service and any of those entry types could otherwise be used to escape
// root or clobber an arbitrary path.
func extractTar(r io.Reader, root string, maxBytes int64, maxEntries int) error {
	tr := tar.NewReader(r)
	var totalBytes int64
	var numEntries int
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading tar entry: %w", err)
		}

		// Count every entry, not just regular files: an archive of a million
		// empty directories drives a million MkdirAll calls and inodes just
		// as surely as a million tiny files would, so both count against the
		// same cap.
		numEntries++
		if numEntries > maxEntries {
			return fmt.Errorf("%w: more than %d entries", errPushTooLarge, maxEntries)
		}

		target, err := safeJoin(root, hdr.Name)
		if err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil { //nolint:gosec // target is validated by safeJoin to stay within root
				return fmt.Errorf("creating directory %q: %w", hdr.Name, err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil { //nolint:gosec // target is validated by safeJoin to stay within root
				return fmt.Errorf("creating parent directory for %q: %w", hdr.Name, err)
			}
			n, err := writeTarFile(target, tr, maxBytes-totalBytes)
			if err != nil {
				return fmt.Errorf("writing %q: %w", hdr.Name, err)
			}
			totalBytes += n
		default:
			return fmt.Errorf("%w: entry %q has unsupported type %q", errPushBadEntry, hdr.Name, string(hdr.Typeflag))
		}
	}
}

// writeTarFile copies src (one tar entry's content) into a new regular file
// at target, permitting at most budget bytes -- one byte over that trips
// errPushTooLarge without ever buffering the (potentially huge) entry in
// memory first. target's final permission is explicitly set to 0o644
// regardless of the process umask.
func writeTarFile(target string, src io.Reader, budget int64) (int64, error) {
	if budget < 0 {
		budget = 0
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644) //nolint:gosec // target is validated by safeJoin to stay within root
	if err != nil {
		return 0, fmt.Errorf("creating file: %w", err)
	}

	n, copyErr := io.Copy(f, io.LimitReader(src, budget+1))
	closeErr := f.Close()
	if copyErr != nil {
		return n, fmt.Errorf("copying content: %w", copyErr)
	}
	if n > budget {
		return n, errPushTooLarge
	}
	if closeErr != nil {
		return n, fmt.Errorf("closing file: %w", closeErr)
	}
	if err := os.Chmod(target, 0o644); err != nil { //nolint:gosec // canvas content is not sensitive
		return n, fmt.Errorf("setting file permissions: %w", err)
	}
	return n, nil
}

// safeJoin resolves name (a tar entry's path) against root, rejecting
// anything that would place the result outside root -- an absolute path,
// a ".." that walks above root, or any mixture of the two. filepath.Join
// already applies filepath.Clean internally, so "a/../../escape.txt"
// collapses to a path one level above root exactly like "../escape.txt"
// does; either way, the prefix check below catches it. This deliberately
// REJECTS an escaping entry rather than silently rewriting it into
// somewhere else under root -- a pushed archive containing one is refused
// in its entirety (extractTar returns the error to its caller), not
// partially applied.
func safeJoin(root, name string) (string, error) {
	if filepath.IsAbs(name) {
		return "", fmt.Errorf("%w: absolute path %q", errPushBadEntry, name)
	}
	target := filepath.Join(root, name)
	if target != root && !strings.HasPrefix(target, root+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q escapes the staging root", errPushBadEntry, name)
	}
	return target, nil
}
