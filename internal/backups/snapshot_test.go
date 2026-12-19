package backups

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/audit"
	"github.com/Jishnu-Prasad888/popcorn/internal/crypto"
	"github.com/Jishnu-Prasad888/popcorn/internal/diskspace"
	"github.com/Jishnu-Prasad888/popcorn/internal/library"
)

// A reader holding the write-ahead log open makes a checkpoint incomplete; the
// backup must still contain everything committed.
func TestBackupSnapshotIncludesUncheckpointedWrites(t *testing.T) {
	ctx := context.Background()
	pool, serverPath := tempServerDB(t)
	m := newManager(t, pool, serverPath, filepath.Join(t.TempDir(), "backups"), "", 4)
	lm := library.NewManager(pool, testLogger(), audit.New(pool, testLogger()), crypto.NewKeys(""))
	lib := registerLibrary(t, lm, filepath.Join(t.TempDir(), "alpha"))

	ldbPath := filepath.Join(lib.Root, ".popcorn", "library.db")
	writer := openSQLite(t, ldbPath)
	reader := openSQLite(t, ldbPath)
	mustExec(t, writer, `CREATE TABLE marker (v TEXT)`)
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM marker`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	mustExec(t, writer, `INSERT INTO marker VALUES ('late')`)

	rec, err := m.Run(ctx)
	if err != nil || rec.Status != StatusCompleted {
		t.Fatalf("backup: %v %+v", err, rec)
	}
	out := t.TempDir()
	if _, err := m.Restore(ctx, rec.ID, out); err != nil {
		t.Fatalf("restore: %v", err)
	}
	restored := openSQLite(t, filepath.Join(out, "libraries", lib.ID, "library.db"))
	if err := restored.QueryRow(`SELECT COUNT(*) FROM marker`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("restored rows = %d (%v), want 1", n, err)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(serverPath), ".snapshot-*"))
	if len(left) != 0 {
		t.Fatalf("snapshot directories left behind: %v", left)
	}
}

func TestFailedBackupFolderIsRemoved(t *testing.T) {
	pool, serverPath := tempServerDB(t)
	backupDir := filepath.Join(t.TempDir(), "backups")
	m := newManager(t, pool, serverPath, backupDir, "", 4)
	lm := library.NewManager(pool, testLogger(), audit.New(pool, testLogger()), crypto.NewKeys(""))
	registerLibrary(t, lm, filepath.Join(t.TempDir(), "alpha"))

	old := diskspace.Usage
	diskspace.Usage = func(string) (uint64, uint64, bool) { return 1 << 20, 100 << 30, true }
	t.Cleanup(func() { diskspace.Usage = old })

	rec, err := m.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != StatusFailed {
		t.Fatalf("status = %s, want failed on a full disk", rec.Status)
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed backup left %d entries behind", len(entries))
	}
}

func openSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatal(err)
	}
}
