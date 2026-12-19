package indexer

import (
	"context"
	"fmt"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/jobs"
	"github.com/Jishnu-Prasad888/popcorn/internal/library"
)

// StartAutoScan keeps every online library's index current, so files added,
// moved or removed with a file manager (or any other program) show up without
// anyone pressing a button: it watches the folders for changes and, for what
// watching cannot see (network shares, too many folders for the system's watch
// limit), rescans on a timer. A rescan only stats files, and re-reads one only
// when its size or modification time changed, so an unchanged library costs
// little. It stops when ctx ends. An interval of zero or less disables both.
//
// list returns the libraries to look at; main passes a function that first
// reconciles library status, so a drive that was plugged back in is noticed.
func (m *IndexManager) StartAutoScan(ctx context.Context, interval time.Duration,
	list func(context.Context) ([]library.Library, error)) {
	if interval <= 0 {
		return
	}
	m.watchMu.Lock()
	m.watching = true
	m.watchMu.Unlock()
	pass := func() {
		libs, err := list(ctx)
		if err != nil {
			m.logger.Warn("auto scan: list libraries", "error", err)
			return
		}
		for _, lib := range libs {
			if lib.Status == library.StatusOffline {
				m.stopWatcher(lib.ID)
				continue
			}
			if err := m.scheduleScan(ctx, lib.ID, lib.Root); err != nil {
				m.logger.Warn("auto scan", "library_id", lib.ID, "error", err)
			}
		}
	}
	go func() {
		// Once at startup, to catch up on whatever changed while Popcorn was off.
		pass()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pass()
			}
		}
	}()
}

// scheduleScan queues a scan unless one is already waiting or running, so a
// slow scan of a big library never piles up behind itself. A watcher that has
// no folders yet gets them from the scan, so then only a waiting one counts.
func (m *IndexManager) scheduleScan(ctx context.Context, libraryID, root string) error {
	if err := m.StartLibraryWorker(ctx, libraryID, root); err != nil {
		return err
	}
	db, release, err := acquireLibraryDB(root)
	if err != nil {
		return fmt.Errorf("open library db: %w", err)
	}
	defer release()

	q := jobs.NewQueue(db, m.logger)
	busy, err := hasActiveIndexJob(ctx, q)
	if w := m.watcherFor(libraryID); busy && err == nil && w != nil && w.empty() {
		busy, err = q.HasQueued(ctx, jobs.KindIndex)
	}
	if err != nil || busy {
		return err
	}
	_, err = q.Enqueue(ctx, jobs.KindIndex, map[string]any{"library_id": libraryID, "root": root})
	return err
}

// hasActiveIndexJob reports whether a scan is already queued or running.
func hasActiveIndexJob(ctx context.Context, q *jobs.Queue) (bool, error) {
	return q.HasActive(ctx, jobs.KindIndex)
}
