package librarydb_test

import (
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
)

// A library written by an older build loses the unused search table and gains
// fixed-width times and parent_dir.
func TestOpenUpgradesExistingLibrary(t *testing.T) {
	dir := t.TempDir()
	db, err := librarydb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Put back what version 20 had.
	if _, err := db.Exec(`
		CREATE VIRTUAL TABLE fts_files USING fts5(file_id UNINDEXED, rel_path);
		CREATE TRIGGER fts_files_insert AFTER INSERT ON indexed_files BEGIN
			INSERT INTO fts_files(file_id, rel_path) VALUES (new.id, new.rel_path);
		END;
		CREATE INDEX indexed_files_status_idx ON indexed_files (status);
		INSERT INTO indexed_files (id, rel_path, size_bytes, mod_time, status, first_seen_at, last_seen_at, indexed_at)
		VALUES ('a', 'x/y/a.mkv', 1, '2024-01-02T03:04:05Z', 'present',
		        '2024-01-02T03:04:05.5Z', '2024-01-02T03:04:05.123456789Z', '2024-01-02T03:04:05.00012Z');
		INSERT INTO video_files (file_id, probe_size, probe_mtime) VALUES ('a', 1, '2024-01-02T03:04:05Z');
		PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = librarydb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	var leftovers int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master
		WHERE name LIKE 'fts_files%' OR name = 'indexed_files_status_idx'`).Scan(&leftovers); err != nil {
		t.Fatal(err)
	}
	if leftovers != 0 {
		t.Errorf("%d unused objects left", leftovers)
	}
	var parent, mod, first, last, indexed, probe string
	if err := db.QueryRow(`SELECT f.parent_dir, f.mod_time, f.first_seen_at, f.last_seen_at, f.indexed_at, v.probe_mtime
		FROM indexed_files f JOIN video_files v ON v.file_id = f.id`).
		Scan(&parent, &mod, &first, &last, &indexed, &probe); err != nil {
		t.Fatal(err)
	}
	for got, want := range map[string]string{
		parent:  "x/y/",
		mod:     "2024-01-02T03:04:05.000000000Z",
		first:   "2024-01-02T03:04:05.500000000Z",
		last:    "2024-01-02T03:04:05.123456789Z",
		indexed: "2024-01-02T03:04:05.000120000Z",
		probe:   "2024-01-02T03:04:05.000000000Z",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
