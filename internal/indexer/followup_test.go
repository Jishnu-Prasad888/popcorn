package indexer

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/jobs"
	"github.com/Jishnu-Prasad888/popcorn/internal/library"
	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
)

type countingPipeline struct{ runs int }

func (p *countingPipeline) Register(*jobs.Worker, *jobs.Queue, *sql.DB, string, string) {}
func (p *countingPipeline) AfterScan(context.Context, *jobs.Queue)                      { p.runs++ }

func testLibrary(t *testing.T) (root string, db *sql.DB, logger *slog.Logger) {
	t.Helper()
	root = t.TempDir()
	popcornDir := filepath.Join(root, ".popcorn")
	if err := os.MkdirAll(popcornDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ldb, err := librarydb.OpenDB(popcornDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ldb.Close() })
	return root, ldb.DB(), slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestFollowUpRunsOnlyWhenIndexChanged(t *testing.T) {
	root, _, logger := testLibrary(t)
	ctx := context.Background()
	p := &countingPipeline{}
	m := NewIndexManager(logger)
	m.SetPipeline(p)
	scan := func(full bool) {
		t.Helper()
		job := &jobs.Job{ID: "j", Payload: map[string]any{"library_id": "l", "root": root, "full": full}}
		if err := m.RunScanJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	scan(false) // first since start
	scan(false)
	if p.runs != 1 {
		t.Fatalf("runs = %d after an idle rescan, want 1", p.runs)
	}
	if err := os.WriteFile(filepath.Join(root, "new.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	scan(false)
	scan(true) // asked for by a person
	if p.runs != 3 {
		t.Fatalf("runs = %d, want 3", p.runs)
	}
}

func TestOnlyWorkerStartRequeuesRunningJobs(t *testing.T) {
	root, db, logger := testLibrary(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stuck := func() string {
		t.Helper()
		var s string
		if err := db.QueryRow(`SELECT status FROM index_jobs WHERE id = 'x'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	insert := `INSERT INTO index_jobs (id, kind, status, payload, created_at, next_run_at)
		VALUES ('x', 'renditions', 'running', '{}', ?, ?)`
	if _, err := db.Exec(insert, now, now); err != nil {
		t.Fatal(err)
	}
	m := NewIndexManager(logger)
	m.SetBaseContext(ctx)
	defer m.Close(context.Background())
	if err := m.StartLibraryWorker(ctx, "l", root); err != nil {
		t.Fatal(err)
	}
	if got := stuck(); got != jobs.StatusQueued {
		t.Fatalf("after worker start: %s, want queued", got)
	}
	// Now the job is "live": a manual scan must leave it alone.
	if _, err := db.Exec(`UPDATE index_jobs SET status = 'running' WHERE id = 'x'`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.TriggerScan(ctx, "l", root); err != nil {
		t.Fatal(err)
	}
	if got := stuck(); got != jobs.StatusRunning {
		t.Fatalf("after manual scan: %s, want running", got)
	}
}

func TestWatcherReportsChanges(t *testing.T) {
	quiet := watchQuiet
	watchQuiet = 50 * time.Millisecond
	t.Cleanup(func() { watchQuiet = quiet })
	root, _, logger := testLibrary(t)
	info, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	changed := make(chan struct{}, 10)
	w := newWatcher(root, info, logger, func() { changed <- struct{}{} })
	defer w.close()
	if !w.empty() {
		t.Skip("no filesystem watching here")
	}
	w.add(root)
	w.setIgnore(newIgnorer([]IgnoreRule{{Kind: IgnoreExtension, Pattern: "log"}}))
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("noise.log")
	write(".popcorn-upload-1")
	select {
	case <-changed:
		t.Fatal("ignored files must not start a scan")
	case <-time.After(300 * time.Millisecond):
	}
	write("film.mkv")
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("no scan after a new file")
	}
}

// With a timer far too long to matter, a file dropped into a folder is indexed
// because the scan set up a watch on it.
func TestAutoScanPicksUpNewFiles(t *testing.T) {
	quiet := watchQuiet
	watchQuiet = 50 * time.Millisecond
	t.Cleanup(func() { watchQuiet = quiet })
	root, db, logger := testLibrary(t)
	sub := filepath.Join(root, "shows")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := NewIndexManager(logger)
	m.SetBaseContext(ctx)
	defer func() {
		cancel()
		m.Close(context.Background())
	}()
	m.StartAutoScan(ctx, time.Hour, func(context.Context) ([]library.Library, error) {
		return []library.Library{{ID: "l", Root: root}}, nil
	})
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for " + what)
			}
		}
	}
	count := func(q string) (n int) {
		_ = db.QueryRow(q).Scan(&n)
		return n
	}
	waitFor("the first scan", func() bool {
		return count(`SELECT COUNT(*) FROM index_jobs WHERE kind = 'index' AND status = 'completed'`) > 0
	})
	if w := m.watcherFor("l"); w == nil || w.empty() {
		t.Skip("no filesystem watching here")
	}
	if err := os.WriteFile(filepath.Join(sub, "new.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor("the new file", func() bool {
		return count(`SELECT COUNT(*) FROM indexed_files WHERE rel_path = 'shows/new.mkv'`) == 1
	})
}
