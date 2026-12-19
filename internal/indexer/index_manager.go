// Package indexer - index_manager.go wires the library DB, scanner, and job
// queue together into a single IndexManager that callers (HTTP handlers,
// library manager) use.
package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/jobs"
	"github.com/Jishnu-Prasad888/popcorn/internal/library"
	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
	"github.com/Jishnu-Prasad888/popcorn/internal/metadata"
)

// IndexStatus is the current state of a library's index.
type IndexStatus struct {
	LibraryID string    `json:"library_id"`
	Present   int       `json:"present"`
	Missing   int       `json:"missing"`
	Deleted   int       `json:"deleted"`
	ActiveJob *jobs.Job `json:"active_job,omitempty"`
	LastJobID string    `json:"last_job_id,omitempty"`
}

// IndexManager coordinates opening the per-library database, enqueueing scan
// jobs, and reporting index status. Each library gets its own job queue backed
// by its library.db and one background worker that drains it.
type IndexManager struct {
	logger *slog.Logger

	// AfterScan, when non-nil, is invoked with the library root after a scan
	// job completes. main wires this to the ML manager so similarity passes
	// run in the background once indexing settles.
	AfterScan func(libraryID, root string)

	// pipeline, when set, registers the media-server jobs (catalog sync,
	// probes, metadata, thumbnails) on every library worker and is told when
	// a scan finishes.
	pipeline Pipeline

	// mediaWorkers is how many jobs each library worker runs at once.
	mediaWorkers int

	// baseCtx is the server-lifetime context (signal context from main) that
	// library workers live under. Request-scoped contexts must never parent a
	// worker, or it would stop the moment the triggering request returns.
	baseCtx context.Context

	// workerMu guards workers, one running worker per library. token gives
	// cleanup a unique identity so a stale worker cannot cancel its successor.
	workerMu sync.Mutex
	workers  map[string]*workerHandle

	// watchMu guards the filesystem watchers, one per library; watching is
	// set once automatic scanning is on.
	watchMu  sync.Mutex
	watching bool
	watchers map[string]*watcher

	// syncMu guards synced: the index revision the follow-up work last saw.
	syncMu sync.Mutex
	synced map[string]syncState

	// running counts worker goroutines, for Close.
	running sync.WaitGroup

	// progressMu guards progress, the running scan of each library.
	progressMu sync.Mutex
	progress   map[string]*ScanProgress
}

// SetBaseContext anchors library workers to a server-lifetime context. Call
// once at startup with the process signal context; workers started for new
// libraries and reconnected volumes then survive the requests that triggered
// them.
func (m *IndexManager) SetBaseContext(ctx context.Context) {
	m.baseCtx = ctx
}

// syncState is what was true when a library's follow-up work last ran.
type syncState struct {
	revision int64
	at       time.Time
}

// followUpEvery is how long follow-up work waits for the index to change
// before running anyway, which is what retries work that failed.
const followUpEvery = 6 * time.Hour

// workerHandle tracks one running per-library job worker.
type workerHandle struct {
	cancel context.CancelFunc
	token  *struct{}
}

// NewIndexManager returns a new IndexManager.
func NewIndexManager(logger *slog.Logger) *IndexManager {
	return &IndexManager{
		logger:   logger,
		workers:  make(map[string]*workerHandle),
		watchers: make(map[string]*watcher),
		synced:   make(map[string]syncState),
		progress: make(map[string]*ScanProgress),
	}
}

// Pipeline is the media-server work that follows a scan.
type Pipeline interface {
	Register(w *jobs.Worker, q *jobs.Queue, db *sql.DB, libraryID, root string)
	AfterScan(ctx context.Context, q *jobs.Queue)
}

// SetPipeline configures the media pipeline run on every library worker.
func (m *IndexManager) SetPipeline(p Pipeline) {
	m.pipeline = p
}

// Enqueue queues a job of kind on a library's worker, starting the worker
// if needed.
func (m *IndexManager) Enqueue(ctx context.Context, libraryID, root, kind string, payload map[string]any) (string, error) {
	if err := m.StartLibraryWorker(ctx, libraryID, root); err != nil {
		m.logger.Warn("cannot ensure library worker", "library_id", libraryID, "error", err)
	}
	db, release, err := acquireLibraryDB(root)
	if err != nil {
		return "", err
	}
	defer release()
	return jobs.NewQueue(db, m.logger).Enqueue(ctx, kind, payload)
}

// WithQueue runs fn with a library's job queue, starting its worker if
// needed.
func (m *IndexManager) WithQueue(ctx context.Context, libraryID, root string, fn func(q *jobs.Queue) error) error {
	if err := m.StartLibraryWorker(ctx, libraryID, root); err != nil {
		m.logger.Warn("cannot ensure library worker", "library_id", libraryID, "error", err)
	}
	db, release, err := acquireLibraryDB(root)
	if err != nil {
		return err
	}
	defer release()
	return fn(jobs.NewQueue(db, m.logger))
}

// JobCounts reports how many jobs of each kind are queued or running in a
// library.
func (m *IndexManager) JobCounts(ctx context.Context, root string) (map[string]int, error) {
	db, release, err := acquireLibraryDB(root)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := db.QueryContext(ctx, `SELECT kind, COUNT(*) FROM index_jobs WHERE status IN ('queued', 'running') GROUP BY kind`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// SetMediaWorkers sets how many jobs each library worker started afterwards
// runs at once. Values below 1 mean 1.
func (m *IndexManager) SetMediaWorkers(n int) {
	m.mediaWorkers = n
}

// StartLibraryWorker opens the library database for root and starts a
// background jobs.Worker for its queue, so queued scan and media-processing
// jobs are executed on their own. It is idempotent per library: a library that
// already has a worker is left untouched. The worker stops when ctx is
// cancelled or StopLibraryWorker is called.
func (m *IndexManager) StartLibraryWorker(ctx context.Context, libraryID, root string) error {
	m.ensureWatcher(libraryID, root)
	m.workerMu.Lock()
	defer m.workerMu.Unlock()
	if _, ok := m.workers[libraryID]; ok {
		return nil
	}
	ldb, err := m.openLibraryDB(root)
	if err != nil {
		return fmt.Errorf("open library db for worker %s: %w", libraryID, err)
	}
	// Anchor the worker to the server lifetime; the triggering request context
	// ends almost immediately.
	parent := ctx
	if m.baseCtx != nil {
		parent = m.baseCtx
	}
	wctx, cancel := context.WithCancel(parent)
	q := jobs.NewQueue(ldb.DB(), m.logger)
	// A job still marked running here was cut off by a crash or power cut.
	// This is the only safe moment to requeue it: nothing is running yet.
	if _, err := q.ResetStuck(ctx); err != nil {
		m.logger.Warn("reset stuck jobs", "library_id", libraryID, "error", err)
	}
	w := jobs.NewWorker(q, m.logger)
	w.SetConcurrency(m.mediaWorkers)
	w.Register(jobs.KindIndex, m.RunScanJob)
	// Photo details (EXIF, dimensions) are read one job at a time.
	w.SetExclusive(jobs.KindProcessMedia)
	w.Register(jobs.KindProcessMedia, func(ctx context.Context, _ *jobs.Job) error {
		return m.runPhotoInfo(ctx, q, ldb.DB(), root)
	})
	// Jobs of a kind from older builds finish as no-ops.
	w.Register(jobs.KindRenditions, func(context.Context, *jobs.Job) error { return nil })
	if p := m.pipeline; p != nil {
		p.Register(w, q, ldb.DB(), libraryID, root)
	}
	handle := &workerHandle{cancel: cancel, token: &struct{}{}}
	m.workers[libraryID] = handle
	m.running.Add(1)
	go func() {
		defer func() {
			defer m.running.Done()
			_ = ldb.Close()
			m.workerMu.Lock()
			if m.workers[libraryID] == handle {
				delete(m.workers, libraryID)
			}
			m.workerMu.Unlock()
		}()
		w.Run(wctx)
	}()
	m.logger.Info("library job worker started", "library_id", libraryID, "root", root)
	return nil
}

// StopLibraryWorker cancels the background worker for a library, if one is
// running. Queued jobs remain persisted in the library database.
func (m *IndexManager) StopLibraryWorker(libraryID string) {
	m.stopWatcher(libraryID)
	m.workerMu.Lock()
	if handle, ok := m.workers[libraryID]; ok {
		delete(m.workers, libraryID)
		handle.cancel()
	}
	m.workerMu.Unlock()
}

// Close stops every watcher and worker and waits for them, up to ctx's
// deadline. Call it at shutdown.
func (m *IndexManager) Close(ctx context.Context) {
	m.watchMu.Lock()
	m.watching = false
	for id, w := range m.watchers {
		w.close()
		delete(m.watchers, id)
	}
	m.watchMu.Unlock()
	m.workerMu.Lock()
	for id, handle := range m.workers {
		handle.cancel()
		delete(m.workers, id)
	}
	m.workerMu.Unlock()
	done := make(chan struct{})
	go func() {
		m.running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		m.logger.Warn("background work still running at shutdown")
	}
}

// StartWorkers starts a background job worker for every registered library so
// that persisted scan jobs are recovered after a restart. Libraries that are
// offline (for example an unplugged drive) are skipped with a warning and are
// picked up on the next TriggerScan once the volume is back.
func (m *IndexManager) StartWorkers(ctx context.Context, libs []library.Library) {
	for _, lib := range libs {
		if err := m.StartLibraryWorker(ctx, lib.ID, lib.Root); err != nil {
			m.logger.Warn("skip library worker at startup",
				"library_id", lib.ID, "root", lib.Root, "error", err)
		}
	}
}

// openLibraryDB opens (and migrates) the library-level SQLite database for the
// library rooted at root. The .popcorn directory must already exist.
func (m *IndexManager) openLibraryDB(root string) (*librarydb.DB, error) {
	popcornDir := filepath.Join(root, ".popcorn")
	return librarydb.OpenDB(popcornDir)
}

// acquireLibraryDB borrows the shared pool for the library rooted at root;
// call release when done. For short operations such as status polls.
func acquireLibraryDB(root string) (*sql.DB, func(), error) {
	return librarydb.Acquire(filepath.Join(root, ".popcorn"))
}

// TriggerScan opens the library DB and enqueues a new index scan job. Returns the job ID. The library's background worker is
// (re)started first so the job is actually executed: this covers libraries
// registered after startup and volumes that were offline when the server
// booted. It is safe to call even if a scan is already queued (a second scan
// will simply queue behind the first).
func (m *IndexManager) TriggerScan(ctx context.Context, libraryID, root string) (string, error) {
	if err := m.StartLibraryWorker(ctx, libraryID, root); err != nil {
		m.logger.Warn("cannot ensure scan worker", "library_id", libraryID, "error", err)
		// Fall through: if the library database is genuinely missing the
		// enqueue below returns the authoritative error.
	}
	db, release, err := acquireLibraryDB(root)
	if err != nil {
		return "", fmt.Errorf("open library db for %s: %w", libraryID, err)
	}
	defer release()

	q := jobs.NewQueue(db, m.logger)
	jobID, err := q.Enqueue(ctx, jobs.KindIndex, map[string]any{
		"library_id": libraryID,
		"root":       root,
		// Asked for by a person: count first, and run the follow-up work
		// whether or not anything changed.
		"full": true,
	})
	if err != nil {
		return "", fmt.Errorf("enqueue scan job for %s: %w", libraryID, err)
	}
	m.logger.Info("scan job enqueued", "library_id", libraryID, "job_id", jobID)
	return jobID, nil
}

// Status returns the current index status for the library at root.
func (m *IndexManager) Status(ctx context.Context, libraryID, root string) (*IndexStatus, error) {
	db, release, err := acquireLibraryDB(root)
	if err != nil {
		return nil, fmt.Errorf("open library db for %s: %w", libraryID, err)
	}
	defer release()

	store := NewStateStore(db)
	present, missing, deleted, err := store.Counts(ctx)
	if err != nil {
		return nil, fmt.Errorf("count indexed files for %s: %w", libraryID, err)
	}

	status := &IndexStatus{
		LibraryID: libraryID,
		Present:   present,
		Missing:   missing,
		Deleted:   deleted,
	}

	// Find the most recent active job.
	q := jobs.NewQueue(db, m.logger)
	running, err := q.FirstByStatus(ctx, jobs.StatusRunning)
	if err == nil && running != nil {
		status.ActiveJob = running
		status.LastJobID = running.ID
	} else {
		queued, err := q.FirstByStatus(ctx, jobs.StatusQueued)
		if err == nil && queued != nil {
			status.LastJobID = queued.ID
		}
	}
	return status, nil
}

// RunScanJob is the jobs.Handler for KindIndex. It reads the root from the job
// payload, opens the library DB and runs a scanner pass. When the index moved
// since the last time (or a person asked for the scan) it then starts the
// follow-up work.
func (m *IndexManager) RunScanJob(ctx context.Context, job *jobs.Job) error {
	libraryID, _ := job.Payload["library_id"].(string)
	root, _ := job.Payload["root"].(string)
	if root == "" {
		return fmt.Errorf("index job %s missing root", job.ID)
	}

	popcornDir := root + "/.popcorn"
	ldb, err := m.openLibraryDB(root)
	if err != nil {
		return fmt.Errorf("open library db: %w", err)
	}
	defer func() { _ = ldb.Close() }()

	store := NewStateStore(ldb.DB())
	scanner := NewScanner(store, m.logger)
	scanner.progress = newScanProgress()
	full, _ := job.Payload["full"].(bool)
	scanner.rescan = !full
	if w := m.watcherFor(libraryID); w != nil {
		scanner.watch = w
	}
	m.setScanProgress(libraryID, scanner.progress)
	result, err := scanner.Scan(ctx, libraryID, root)
	m.setScanProgress(libraryID, nil)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err // stopped part way: the job runs again
	}
	m.logger.Info("scan job finished",
		"library_id", libraryID,
		"total", result.TotalFiles,
		"new", result.NewFiles,
		"modified", result.Modified,
		"moved", result.Moved,
		"missing", result.Missing,
	)

	q := jobs.NewQueue(ldb.DB(), m.logger)
	for _, change := range result.Changes {
		if change.Kind == ChangeModified {
			// Derived file renditions show the old content.
			_ = os.Remove(metadata.ThumbPath(popcornDir, change.File.ID))
			_ = metadata.RemoveSmallThumb(popcornDir, change.File.ID)
			if err := os.Remove(metadata.PreviewPath(popcornDir, change.File.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
				m.logger.Warn("remove outdated preview", "file_id", change.File.ID, "error", err)
			}
		}
	}
	var revision int64
	if err := ldb.DB().QueryRowContext(ctx, `SELECT rev FROM index_revision`).Scan(&revision); err != nil {
		return fmt.Errorf("read index revision: %w", err)
	}
	m.syncMu.Lock()
	last, seen := m.synced[libraryID]
	due := full || !seen || last.revision != revision || time.Since(last.at) >= followUpEvery
	if due {
		m.synced[libraryID] = syncState{revision: revision, at: time.Now()}
	}
	m.syncMu.Unlock()
	if !due {
		return nil
	}
	m.queuePhotoInfo(ctx, q, ldb.DB())
	if m.pipeline != nil {
		m.pipeline.AfterScan(ctx, q)
	}
	if m.AfterScan != nil {
		m.AfterScan(libraryID, root)
	}
	return nil
}

// queuePhotoInfo queues reading the details of new and changed photos, behind
// all other work.
func (m *IndexManager) queuePhotoInfo(ctx context.Context, q *jobs.Queue, db *sql.DB) {
	pending, err := metadata.PendingPhotoInfo(ctx, db)
	if err == nil && pending {
		pending, err = q.HasQueued(ctx, jobs.KindProcessMedia)
		pending = !pending
	}
	if err == nil && pending {
		_, err = q.EnqueuePriority(ctx, jobs.KindProcessMedia, nil, jobs.PriorityLow)
	}
	if err != nil {
		m.logger.Warn("queue photo details", "error", err)
	}
}

// runPhotoInfo reads one batch of photo details and queues the next.
func (m *IndexManager) runPhotoInfo(ctx context.Context, q *jobs.Queue, db *sql.DB, root string) error {
	more, err := metadata.ExtractPhotoInfo(ctx, db, root)
	if err != nil {
		return err
	}
	if more {
		m.queuePhotoInfo(ctx, q, db)
	}
	return nil
}
