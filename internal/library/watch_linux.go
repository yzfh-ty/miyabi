//go:build linux

package library

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/tasks"
	"golang.org/x/sys/unix"
)

const (
	localWatchDelay    = 3 * time.Second
	maxWatchDirtyPaths = 256
)

type localWatch struct {
	dirty      bool
	open       map[string]int
	snapshots  map[string]string
	dirtyPaths map[string]map[string]struct{}
	fullCheck  map[string]bool
	fd         int
	dirs       map[int]string
	roots      map[string]domain.LocalScanTarget
	pending    map[string]time.Time
}

func newLocalWatch() (*localWatch, error) {
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return &localWatch{
		fd:         fd,
		dirs:       make(map[int]string),
		roots:      make(map[string]domain.LocalScanTarget),
		pending:    make(map[string]time.Time),
		open:       make(map[string]int),
		snapshots:  make(map[string]string),
		dirtyPaths: make(map[string]map[string]struct{}),
		fullCheck:  make(map[string]bool),
	}, nil
}
func (w *localWatch) close() { unix.Close(w.fd) }
func (w *localWatch) addTree(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			return nil
		}
		// Parent directories are watched before walking their children.
		wd, err := unix.InotifyAddWatch(w.fd, path, unix.IN_CREATE|unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO|unix.IN_MOVED_FROM|unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_ONLYDIR|unix.IN_DONT_FOLLOW)
		if err != nil {
			return err
		}
		w.dirs[wd] = path
		return nil
	})
}
func (w *localWatch) mark(path string, full bool) {
	for root := range w.roots {
		if withinWatchRoot(root, path) {
			w.pending[root] = time.Now().Add(localWatchDelay)
			if full || path == root || w.fullCheck[root] {
				w.fullCheck[root] = true
				delete(w.dirtyPaths, root)
				continue
			}
			paths := w.dirtyPaths[root]
			if paths == nil {
				paths = make(map[string]struct{})
				w.dirtyPaths[root] = paths
			}
			paths[path] = struct{}{}
			if len(paths) > maxWatchDirtyPaths {
				w.fullCheck[root] = true
				delete(w.dirtyPaths, root)
			}
		}
	}
}
func withinWatchRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
func (w *localWatch) reconcile(targets []domain.LocalScanTarget) error {
	next := make(map[string]domain.LocalScanTarget)
	for _, target := range targets {
		root, err := canonicalDirectory(target.Path)
		if err != nil {
			continue
		}
		target.Path = root
		next[root] = target
	}
	for wd, path := range w.dirs {
		keep := false
		for root := range next {
			if withinWatchRoot(root, path) {
				keep = true
				break
			}
		}
		if !keep {
			unix.InotifyRmWatch(w.fd, uint32(wd))
			delete(w.dirs, wd)
		}
	}
	var failures []error
	for root := range next {
		watched := false
		for _, path := range w.dirs {
			if path == root {
				watched = true
				break
			}
		}
		if !watched || w.dirty {
			if err := w.addTree(root); err != nil {
				failures = append(failures, err)
			}
			// Catch files written before watches were installed (including source edits).
			w.pending[root] = time.Now().Add(localWatchDelay)
			w.fullCheck[root] = true
			delete(w.dirtyPaths, root)
		}
	}
	for root := range w.pending {
		if _, ok := next[root]; !ok {
			delete(w.pending, root)
		}
	}
	w.dirty = len(failures) > 0
	for path := range w.open {
		keep := false
		for root := range next {
			if withinWatchRoot(root, path) {
				keep = true
				break
			}
		}
		if !keep {
			delete(w.open, path)
		}
	}
	for root := range w.snapshots {
		if _, ok := next[root]; !ok {
			delete(w.snapshots, root)
		}
	}
	for root := range w.dirtyPaths {
		if _, ok := next[root]; !ok {
			delete(w.dirtyPaths, root)
		}
	}
	for root := range w.fullCheck {
		if _, ok := next[root]; !ok {
			delete(w.fullCheck, root)
		}
	}
	w.roots = next
	return errors.Join(failures...)
}
func (w *localWatch) readEvents() error {
	var buf [65536]byte
	for {
		n, err := unix.Read(w.fd, buf[:])
		if err == unix.EAGAIN {
			return nil
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		for offset := 0; offset+16 <= n; {
			wd := int(int32(binary.NativeEndian.Uint32(buf[offset:])))
			mask := binary.NativeEndian.Uint32(buf[offset+4:])
			size := int(binary.NativeEndian.Uint32(buf[offset+12:]))
			if offset+16+size > n {
				break
			}
			name := strings.TrimRight(string(buf[offset+16:offset+16+size]), "\x00")
			offset += 16 + size
			if mask&unix.IN_Q_OVERFLOW != 0 {
				clear(w.open)
				w.dirty = true
				for root := range w.roots {
					w.mark(root, true)
				}
				continue
			}
			dir, ok := w.dirs[wd]
			if !ok {
				continue
			}
			if mask&unix.IN_IGNORED != 0 {
				delete(w.dirs, wd)
				continue
			}
			path := filepath.Join(dir, name)
			if mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF) != 0 {
				w.dirty = true
				for path := range w.open {
					if withinWatchRoot(dir, path) {
						delete(w.open, path)
					}
				}
				// A moved directory's old path must never label future events.
				for id, child := range w.dirs {
					if withinWatchRoot(dir, child) {
						unix.InotifyRmWatch(w.fd, uint32(id))
						delete(w.dirs, id)
					}
				}
				w.mark(dir, true)
				continue
			}
			if mask&unix.IN_ISDIR != 0 {
				if mask&unix.IN_MOVED_FROM != 0 {
					w.mark(path, true)
					for opened := range w.open {
						if withinWatchRoot(path, opened) {
							delete(w.open, opened)
						}
					}
					w.dirty = true
				}
				if mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 {
					if err := w.addTree(path); err != nil && !os.IsNotExist(err) {
						w.dirty = true
						clear(w.open)
						return err
					}
					w.mark(path, false) // A fast-created or moved-in tree may already contain STRMs.
				}
				continue
			}
			if domain.IsMedia(name) {
				if mask&unix.IN_CREATE != 0 {
					w.open[path] = 1
				}
				if mask&(unix.IN_CLOSE_WRITE|unix.IN_MOVED_FROM) != 0 {
					delete(w.open, path)
				}
			}

			if domain.IsMedia(name) && mask&(unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO) != 0 {
				w.mark(path, false)
			}
		}
	}
}

// Watch monitors enabled local sources. Timed scans remain an independent fallback.
func (s *LocalScanScheduler) Watch(ctx context.Context, logger *slog.Logger) {
	watcher, err := newLocalWatch()
	if err != nil {
		logger.ErrorContext(ctx, "start local directory watcher", "error", err)
		return
	}
	defer watcher.close()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var refresh time.Time
	for {
		cfg, err := s.Config(ctx)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-s.watchWake:
			case <-ticker.C:
			}
			continue
		}
		if !cfg.WatchEnabled {
			if len(watcher.roots) > 0 {
				_ = watcher.reconcile(nil)
			}
			refresh = time.Time{}
			select {
			case <-ctx.Done():
				return
			case <-s.watchWake:
			}
			continue
		}
		now := time.Now()
		if now.After(refresh) {
			if s.library.localSources != nil {
				targets, err := s.library.localSources(ctx)
				if err == nil {
					err = watcher.reconcile(targets)
				}
				if err != nil {
					logger.WarnContext(ctx, "refresh local directory watches", "error", err)
				}
			}
			refresh = now.Add(5 * time.Second)
		}
		if err := watcher.readEvents(); err != nil {
			logger.WarnContext(ctx, "read local directory events", "error", err)
		}
		var dueRoots []string
		for root, due := range watcher.pending {
			if !now.Before(due) {
				dueRoots = append(dueRoots, root)
			}
		}
		if len(dueRoots) > 0 {
			paused, err := tasks.LibraryPaused(ctx, s.library.database)
			if err == nil && !paused {
				for _, root := range dueRoots {
					target, ok := watcher.roots[root]
					if !ok {
						delete(watcher.pending, root)
						delete(watcher.dirtyPaths, root)
						delete(watcher.fullCheck, root)
						delete(watcher.snapshots, root)
						continue
					}
					if !watcher.stable(root) {
						watcher.pending[root] = time.Now().Add(localWatchDelay)
						continue
					}
					// Reuse queued work only: a running scan may have passed the new file.
					source := domain.LibrarySource{AccountID: domain.LocalAccountID, Directory: domain.LibraryDirectory{ID: root, Name: "本地目录", Path: root}}
					if _, err := s.library.enqueueScanWith(ctx, source, false, target.MetadataOnly, true, task.StatusQueued); err != nil {
						logger.WarnContext(ctx, "queue watched local scan", "path", root, "error", err)
						watcher.pending[root] = time.Now().Add(5 * time.Second)
					} else {
						delete(watcher.pending, root)
						delete(watcher.dirtyPaths, root)
						delete(watcher.fullCheck, root)
						delete(watcher.snapshots, root)
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.watchWake:
		case <-ticker.C:
		}
	}
}

// stable protects directory-level move and startup events too. A source is only
// queued after media facts are unchanged over the debounce window and all
// observed new media writers have closed their descriptors. Existing readers
// never block discovery. Single-file and subtree arrivals only stat changed
// paths; full-root walks are reserved for initial mount, overflow, or repair.
func (w *localWatch) stable(root string) bool {
	for path, count := range w.open {
		if count > 0 && withinWatchRoot(root, path) {
			return false
		}
	}
	var (
		facts []string
		err   error
	)
	dirty := w.dirtyPaths[root]
	if w.fullCheck[root] || len(dirty) == 0 {
		facts, err = collectMediaFacts(root)
	} else {
		facts, err = collectDirtyMediaFacts(dirty)
	}
	if err != nil {
		return false
	}
	sort.Strings(facts)
	snapshot := strings.Join(facts, "\n")
	before, exists := w.snapshots[root]
	w.snapshots[root] = snapshot
	return exists && before == snapshot
}

func collectMediaFacts(root string) ([]string, error) {
	var facts []string
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() || !domain.IsMedia(e.Name()) {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		facts = append(facts, fmt.Sprintf("%s:%d:%d", path, info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	return facts, err
}

func collectDirtyMediaFacts(paths map[string]struct{}) ([]string, error) {
	var facts []string
	for p := range paths {
		info, err := os.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if domain.IsMedia(info.Name()) {
				facts = append(facts, fmt.Sprintf("%s:%d:%d", p, info.Size(), info.ModTime().UnixNano()))
			}
			continue
		}
		if info.IsDir() {
			sub, err := collectMediaFacts(p)
			if err != nil {
				return nil, err
			}
			facts = append(facts, sub...)
			continue
		}
		if domain.IsMedia(info.Name()) {
			facts = append(facts, fmt.Sprintf("%s:%d:%d", p, info.Size(), info.ModTime().UnixNano()))
		}
	}
	return facts, nil
}
