package jobs_test

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/jobs"
	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
)

func testQueue(t *testing.T) *jobs.Queue {
	t.Helper()
	db, err := librarydb.Open(filepath.Join(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return jobs.NewQueue(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestPruneDropsOldFinishedJobs(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	ago := func(d time.Duration) string { return time.Now().UTC().Add(-d).Format(time.RFC3339) }
	for id, j := range map[string]struct {
		status   string
		finished any
	}{
		"old-done":   {"completed", ago(48 * time.Hour)},
		"new-done":   {"completed", ago(time.Hour)},
		"new-failed": {"failed", ago(48 * time.Hour)},
		"old-failed": {"failed", ago(30 * 24 * time.Hour)},
		"queued":     {"queued", nil},
	} {
		if _, err := q.RawDB().Exec(`INSERT INTO index_jobs (id, kind, status, payload, created_at, next_run_at, finished_at)
			VALUES (?, 'index', ?, '{}', ?, ?, ?)`, id, j.status, ago(0), ago(0), j.finished); err != nil {
			t.Fatal(err)
		}
	}
	n, err := q.Prune(ctx)
	if err != nil || n != 2 {
		t.Fatalf("Prune = %d, %v; want 2", n, err)
	}
	for _, id := range []string{"new-done", "new-failed", "queued"} {
		if j, err := q.Get(ctx, id); err != nil || j == nil {
			t.Errorf("%s was pruned (%v)", id, err)
		}
	}
}

// A job cut off by shutdown goes back in the queue without losing an attempt.
func TestInterruptedJobIsRequeued(t *testing.T) {
	q := testQueue(t)
	ctx, cancel := context.WithCancel(context.Background())
	id, err := q.Enqueue(ctx, "work", nil)
	if err != nil {
		t.Fatal(err)
	}
	w := jobs.NewWorker(q, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.Register("work", func(context.Context, *jobs.Job) error {
		cancel()
		return context.Canceled
	})
	if err := w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	j, err := q.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != jobs.StatusQueued || j.Attempt != 0 {
		t.Errorf("status = %s, attempt = %d; want queued, 0", j.Status, j.Attempt)
	}
}
