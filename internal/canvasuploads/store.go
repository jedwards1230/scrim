package canvasuploads

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/canvasdata"
)

const (
	defaultHubBytes = 2_000_000_000
	defaultMinFree  = 500_000_000
	maxActive       = 4
	perCanvasActive = 2
	fileOverhead    = 16 << 10
	recountAfter    = 5 * time.Second
	scanTimeout     = 30 * time.Second
)

// Store shares admission limits over all uploads for one hub. Permanent files
// belong to the canvas data provider and move with the canvas, not with Store.
type Store struct {
	dataRoot, trashRoot, staging string
	lockMoves                    func() func()
	scanner                      func(context.Context, string) error
	maxBytes, minFree            int64

	mu        sync.Mutex
	stages    map[string]*Stage
	reserved  int64
	used      int64
	lastCount time.Time
}

// New configures an upload store. lockMoves holds off stash/restore while
// recounting; it is taken only at admission, with no canvas or App lock held.
func New(dataRoot, trashRoot string, lockMoves func() func()) *Store {
	s := &Store{
		dataRoot: dataRoot, trashRoot: trashRoot,
		staging: filepath.Join(dataRoot, ".scrim-uploads-staging"), lockMoves: lockMoves,
		stages: make(map[string]*Stage),
	}
	s.maxBytes = configuredBytes("SCRIM_HUB_UPLOAD_MAX_BYTES", defaultHubBytes)
	s.minFree = configuredBytes("SCRIM_HUB_UPLOAD_MIN_FREE_BYTES", defaultMinFree)
	path := os.Getenv("SCRIM_HUB_UPLOAD_SCANNER")
	if filepath.IsAbs(path) {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			s.scanner = scannerCommand(path)
		}
	}
	// No requests exist yet. Remove quarantine left by an interrupted hub
	// even when its operator has since disabled new uploads.
	_ = s.cleanStaging() // a subsequent reservation retries and fails closed on error
	return s
}

func configuredBytes(env string, fallback int64) int64 {
	raw := os.Getenv(env)
	if raw == "" {
		return fallback
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0 // refuse uploads on invalid operator configuration
	}
	return n
}

func scannerCommand(scanner string) func(context.Context, string) error {
	return func(ctx context.Context, body string) error {
		absolute, err := filepath.Abs(body)
		if err != nil {
			return ErrUnavailable
		}
		ctx, cancel := context.WithTimeout(ctx, scanTimeout)
		defer cancel()
		// Neither the filename nor any other user-controlled data is an argument.
		// A scanner gets one server-generated absolute file path, no shell, and
		// no captured output or service credentials in its environment.
		cmd := exec.CommandContext(ctx, scanner, absolute) //nolint:gosec // absolute executable selected by the hub operator, one generated local file argument
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
		err = cmd.Run()
		if err == nil && ctx.Err() == nil {
			return nil
		}
		var exit *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1 {
			return ErrMalware
		}
		return ErrUnavailable
	}
}

// ScannerReady reports whether uploads have a configured executable scanner.
func (s *Store) ScannerReady() bool { return s.scanner != nil }

// Enabled reports whether the operator configured scanning and a valid budget.
func (s *Store) Enabled() bool { return s.ScannerReady() && s.maxBytes > 0 && s.minFree > 0 }

// Stage is one reserved upload, invisible until Publish atomically moves it
// into the canvas's App directory. Defer Close immediately after Reserve.
type Stage struct {
	store       *Store
	dir, canvas string
	actor       string
	limit       int64
	file        File
}

// Reserve takes a bounded amount of quarantine space. The caller must bound
// their request reader by limit before passing it to Stage.Scan.
func (s *Store) Reserve(canvas, actor string, limit int64) (*Stage, error) {
	if !s.Enabled() {
		return nil, ErrUnavailable
	}
	if limit <= 0 || limit > MaxFileBytes {
		return nil, ErrSize
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.needsRecount(limit) {
		// Unlike the fast path, take the lifecycle locks before admission.
		s.mu.Unlock()
		unlock := s.lockMoves()
		s.mu.Lock()
		defer unlock()
		if s.needsRecount(limit) {
			if err := s.recount(); err != nil {
				return nil, err
			}
		}
	}
	if len(s.stages) >= maxActive {
		return nil, ErrBusy
	}
	canvasActive := 0
	for _, stage := range s.stages {
		if stage.actor == actor {
			return nil, ErrBusy
		}
		if stage.canvas == canvas {
			canvasActive++
		}
	}
	if canvasActive >= perCanvasActive {
		return nil, ErrBusy
	}
	if limit > s.maxBytes-s.used-s.reserved {
		return nil, ErrHubQuota
	}
	free, ok := freeBytes(s.staging)
	pending := s.reserved + limit + int64(len(s.stages)+1)*fileOverhead
	if !ok || free < s.minFree || free-s.minFree < pending {
		return nil, ErrDisk
	}
	dir, err := os.MkdirTemp(s.staging, "pending-")
	if err != nil {
		return nil, err
	}
	stage := &Stage{store: s, dir: dir, canvas: canvas, actor: actor, limit: limit}
	s.stages[dir] = stage
	s.reserved += limit
	return stage, nil
}

// Scan stages bytes, validates their format and requires a clean scanner result.
// A failure never gives the Stage a publishable file.
func (u *Stage) Scan(ctx context.Context, r io.Reader, name, typ, owner string) error {
	path := filepath.Join(u.dir, bodyFile)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // generated file under the private quarantine directory
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	n, err := io.Copy(f, io.LimitReader(r, u.limit+1))
	if err != nil {
		return err
	}
	if n == 0 || n > u.limit {
		return ErrSize
	}
	if err := inspect(f, typ, n); err != nil {
		return err
	}
	if err := u.store.scanner(ctx, path); err != nil {
		return err
	}
	staged, err := f.Stat()
	if err != nil {
		return err
	}
	scanned, err := os.Stat(path)
	if err != nil || !os.SameFile(staged, scanned) || staged.Size() != n {
		return ErrUnavailable
	}
	if err := f.Sync(); err != nil {
		return err
	}
	u.file = File{ID: newID(), Name: name, Type: typ, Owner: owner, Size: n}
	return nil
}

// Publish links a clean, complete upload into dir. The caller holds App's lock
// and has just checked current authorization to write this canvas.
func (u *Stage) Publish(ctx context.Context, dir string) (File, error) {
	if u.file.ID == "" {
		return File{}, ErrUnavailable
	}
	count, bytes, err := usage(dir)
	if err != nil {
		return File{}, err
	}
	if count >= MaxCanvasFiles || u.file.Size > MaxCanvasBytes-bytes {
		return File{}, ErrCanvasQuota
	}
	f, err := os.OpenFile(filepath.Join(u.dir, metaFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return File{}, err
	}
	if err := writeJSON(f, u.file); err != nil {
		return File{}, err
	}
	syncDir(u.dir)
	// Transfer the reservation atomically with publication so a recount cannot
	// count the attachment twice (or miss it). The per-canvas lock spans usage.
	s := u.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return File{}, err
	}
	if err := os.Rename(u.dir, filepath.Join(dir, u.file.ID)); err != nil {
		return File{}, err
	}
	s.used += u.file.Size
	s.reserved -= u.limit
	u.limit = 0
	syncDir(dir)
	syncDir(s.staging)
	return u.file, nil
}

// Close cleans quarantine files and releases the in-flight slot and any bytes
// still reserved for it, whether or not an upload was successfully published.
func (u *Stage) Close() {
	s := u.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.RemoveAll(u.dir); err != nil {
		s.lastCount = time.Time{} // retry orphan cleanup before another admission
	}
	delete(s.stages, u.dir)
	s.reserved -= u.limit
}

// Delete removes a committed file under App's lock. It first moves the whole
// directory out of view; an interruption cannot leave half a visible upload.
func (s *Store) Delete(dir string, f File) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.staging, 0o700); err != nil {
		return err
	}
	removed, err := os.MkdirTemp(s.staging, "deleted-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(removed); err != nil {
			s.lastCount = time.Time{}
		}
	}()
	if err := os.Rename(filepath.Join(dir, f.ID), filepath.Join(removed, f.ID)); err != nil {
		return err
	}
	if !s.lastCount.IsZero() {
		s.used -= f.Size
	}
	syncDir(dir)
	syncDir(s.staging)
	return nil
}

func (s *Store) needsRecount(limit int64) bool {
	return s.lastCount.IsZero() || limit > s.maxBytes-s.used-s.reserved && time.Since(s.lastCount) >= recountAfter
}

func (s *Store) cleanStaging() error {
	entries, err := readDir(s.staging)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "pending-") && !strings.HasPrefix(entry.Name(), "deleted-") {
			continue
		}
		p := filepath.Join(s.staging, entry.Name())
		if _, active := s.stages[p]; !active {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
	}
	return nil
}

// recount is needed on first admission, after failed quarantine cleanup, or
// under quota pressure to reclaim bytes from already-purged canvases. The caller
// holds admission and lifecycle locks so moves cannot hide bytes from the count.
func (s *Store) recount() error {
	if err := os.MkdirAll(s.staging, 0o700); err != nil {
		return err
	}
	if err := s.cleanStaging(); err != nil {
		return err
	}
	used, err := dataUsage(s.dataRoot)
	if err != nil {
		return err
	}
	if s.trashRoot != "" {
		trash, err := readDir(s.trashRoot)
		if err != nil {
			return err
		}
		for _, item := range trash {
			if !item.IsDir() {
				continue
			}
			bytes, err := dataUsage(filepath.Join(s.trashRoot, item.Name(), "meta", canvasdata.DirName))
			if err != nil {
				return err
			}
			used += bytes
		}
	}
	s.used = used
	s.lastCount = time.Now()
	return nil
}

func dataUsage(root string) (int64, error) {
	bytes, err := rootUsage(root)
	if err != nil {
		return 0, err
	}
	orphaned, err := rootUsage(filepath.Join(root, canvasdata.OrphanedDirName))
	return bytes + orphaned, err
}

func rootUsage(root string) (int64, error) {
	entries, err := readDir(root)
	if err != nil {
		return 0, err
	}
	var sum int64
	for _, e := range entries {
		name := e.Name()
		appDir := strings.HasSuffix(name, ".app") || strings.HasPrefix(name, ".app-") && strings.HasSuffix(name, ".tmp")
		if !e.IsDir() || !appDir {
			continue
		}
		_, bytes, err := usage(filepath.Join(root, name, "uploads"))
		if err != nil {
			return 0, err
		}
		sum += bytes
	}
	return sum, nil
}
