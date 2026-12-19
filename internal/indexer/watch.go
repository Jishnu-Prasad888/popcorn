package indexer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/Jishnu-Prasad888/popcorn/internal/jobs"
)

// A scan starts once the library has been quiet for watchQuiet, or watchMaxWait
// after the first change when something keeps writing (a long download).
var (
	watchQuiet   = 10 * time.Second
	watchMaxWait = 5 * time.Minute
)

// watcher turns filesystem events under one library root into a scan. The scan
// itself hands it the directories to watch, so there is no extra walk.
type watcher struct {
	root   string
	info   os.FileInfo // the root when watching began, to notice a remount
	logger *slog.Logger
	ignore atomic.Pointer[ignorer]
	stop   chan struct{}

	mu sync.Mutex
	fs *fsnotify.Watcher // nil once closed or given up
}

// newWatcher watches root and calls changed after changes under it. When the
// system will not give it a watcher it returns one that does nothing, and the
// library relies on periodic scans.
func newWatcher(root string, info os.FileInfo, logger *slog.Logger, changed func()) *watcher {
	w := &watcher{root: root, info: info, logger: logger, stop: make(chan struct{})}
	// Only inotify and Windows watch a directory cheaply; kqueue would hold a
	// file open for every file.
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		return w
	}
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		logger.Warn("cannot watch library; relying on periodic scans", "root", root, "error", err)
		return w
	}
	w.fs = fw
	go w.run(fw, changed)
	return w
}

func (w *watcher) setIgnore(ig *ignorer) { w.ignore.Store(ig) }

// add watches one directory. Running into the system's watch limit drops all
// of this library's watches, leaving them for others, and periodic scans.
func (w *watcher) add(dir string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fs == nil {
		return
	}
	err := w.fs.Add(dir)
	switch {
	case err == nil:
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EMFILE):
		w.logger.Warn("filesystem watch limit reached; relying on periodic scans "+
			"(raise fs.inotify.max_user_watches to watch this library)", "root", w.root, "error", err)
		_ = w.fs.Close()
		w.fs = nil
	default:
		w.logger.Debug("cannot watch directory", "path", dir, "error", err)
	}
}

// empty reports whether the watcher can watch but has no directory yet.
func (w *watcher) empty() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fs != nil && len(w.fs.WatchList()) == 0
}

func (w *watcher) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.stop:
		return
	default:
		close(w.stop)
	}
	if w.fs != nil {
		_ = w.fs.Close()
		w.fs = nil
	}
}

// relevant reports whether an event means the index may be out of date.
func (w *watcher) relevant(ev fsnotify.Event) bool {
	if !ev.Has(fsnotify.Create) && !ev.Has(fsnotify.Write) && !ev.Has(fsnotify.Remove) && !ev.Has(fsnotify.Rename) {
		return false
	}
	// Popcorn's own directory and half-written uploads.
	if strings.HasPrefix(filepath.Base(ev.Name), popcornDirName) {
		return false
	}
	rel, err := filepath.Rel(w.root, ev.Name)
	return err != nil || !w.ignore.Load().skip(filepath.ToSlash(rel), false)
}

func (w *watcher) run(fw *fsnotify.Watcher, changed func()) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var first time.Time // the oldest change not yet scanned
	note := func() {
		if first.IsZero() {
			first = time.Now()
		}
		timer.Reset(max(0, min(watchQuiet, time.Until(first.Add(watchMaxWait)))))
	}
	for {
		select {
		case <-w.stop:
			return
		case ev, ok := <-fw.Events:
			if !ok {
				return
			}
			if w.relevant(ev) {
				note()
			}
		case err, ok := <-fw.Errors:
			if !ok {
				return
			}
			w.logger.Warn("filesystem watch", "root", w.root, "error", err)
			note() // events may have been dropped
		case <-timer.C:
			first = time.Time{}
			changed()
		}
	}
}

// ensureWatcher gives a library a watcher when automatic scanning is on,
// replacing one whose root has since been remounted or replaced.
func (m *IndexManager) ensureWatcher(libraryID, root string) {
	m.watchMu.Lock()
	defer m.watchMu.Unlock()
	if !m.watching {
		return
	}
	info, err := os.Stat(root)
	if err != nil {
		return
	}
	if w, ok := m.watchers[libraryID]; ok {
		if w.root == root && os.SameFile(w.info, info) {
			return
		}
		w.close()
	}
	m.watchers[libraryID] = newWatcher(root, info, m.logger, func() { m.scanChanged(libraryID, root) })
}

func (m *IndexManager) watcherFor(libraryID string) *watcher {
	m.watchMu.Lock()
	defer m.watchMu.Unlock()
	return m.watchers[libraryID]
}

func (m *IndexManager) stopWatcher(libraryID string) {
	m.watchMu.Lock()
	defer m.watchMu.Unlock()
	if w, ok := m.watchers[libraryID]; ok {
		w.close()
		delete(m.watchers, libraryID)
	}
}

// scanChanged queues a scan for a library whose files changed. A scan already
// running may have passed the change by, so only a waiting one is enough.
func (m *IndexManager) scanChanged(libraryID, root string) {
	// An unmounted library has no .popcorn; leave it to the periodic pass.
	if _, err := os.Stat(filepath.Join(root, popcornDirName)); err != nil {
		m.stopWatcher(libraryID)
		return
	}
	ctx := context.Background()
	if m.baseCtx != nil {
		ctx = m.baseCtx
	}
	db, release, err := acquireLibraryDB(root)
	if err != nil {
		m.logger.Warn("scan after change", "library_id", libraryID, "error", err)
		return
	}
	defer release()
	q := jobs.NewQueue(db, m.logger)
	queued, err := q.HasQueued(ctx, jobs.KindIndex)
	if err == nil && !queued {
		_, err = q.Enqueue(ctx, jobs.KindIndex, map[string]any{"library_id": libraryID, "root": root})
	}
	if err != nil {
		m.logger.Warn("scan after change", "library_id", libraryID, "error", err)
	}
}
