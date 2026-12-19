package mediajobs

import (
	"context"
	"testing"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
)

// A job that used up its retries blocks its work for a while, not for good.
func TestFailedJobsExpire(t *testing.T) {
	db, err := librarydb.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for id, age := range map[string]time.Duration{"recent": time.Hour, "old": 2 * failedRetryAfter} {
		at := time.Now().UTC().Add(-age).Format("2006-01-02T15:04:05.000000000Z07:00")
		if _, err := db.Exec(`INSERT INTO index_jobs (id, kind, status, payload, created_at, next_run_at, finished_at)
			VALUES (?, 'metadata', 'failed', json_object('item_id', ?), ?, ?, ?)`, id, id, at, at, at); err != nil {
			t.Fatal(err)
		}
	}
	got, err := pendingPayloadKeys(context.Background(), db, "metadata", "item_id", time.Now().Add(-failedRetryAfter))
	if err != nil {
		t.Fatal(err)
	}
	if !got["recent"] || got["old"] {
		t.Errorf("blocked = %v, want only recent", got)
	}
	if got, err = pendingPayloadKeys(context.Background(), db, "metadata", "item_id", time.Time{}); err != nil || len(got) != 0 {
		t.Errorf("a forced refresh is blocked by %v (%v)", got, err)
	}
}
