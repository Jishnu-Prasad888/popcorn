package catalog_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/catalog"
	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
	"github.com/Jishnu-Prasad888/popcorn/internal/stream"
)

func catalogDB(t *testing.T, popcornDir string, files ...string) *sql.DB {
	t.Helper()
	db, err := librarydb.Open(popcornDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, f := range files {
		if _, err := db.Exec(`INSERT INTO indexed_files (id, rel_path, size_bytes, mod_time, status, first_seen_at, last_seen_at, indexed_at)
			VALUES (?, ?, 7, 'm', 'present', 't', 't', 't')`, f, f); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func exec(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, db *sql.DB, q string) (n int) {
	t.Helper()
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An unplugged drive must not cost the language and title someone gave a
// subtitle.
func TestSyncKeepsSubtitlesOfMissingVideos(t *testing.T) {
	ctx := context.Background()
	db := catalogDB(t, t.TempDir(), "Film (2000).mkv", "Film (2000).en.srt")
	sync := func() {
		t.Helper()
		if _, err := catalog.Sync(ctx, db, catalog.KindMovies); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	exec(t, db, `UPDATE external_subtitles SET title = 'mine'`)
	exec(t, db, `UPDATE indexed_files SET status = 'missing'`)
	sync()
	if count(t, db, `SELECT COUNT(*) FROM external_subtitles WHERE title = 'mine'`) != 1 {
		t.Fatal("edited subtitle row was deleted while the drive was away")
	}
	// With the video there, a subtitle that is gone is still dropped.
	exec(t, db, `UPDATE indexed_files SET status = 'present' WHERE rel_path LIKE '%.mkv'`)
	sync()
	if count(t, db, `SELECT COUNT(*) FROM external_subtitles`) != 0 {
		t.Error("row of a deleted subtitle file was kept")
	}
}

func TestSyncPrunesEpisodeCredits(t *testing.T) {
	db := catalogDB(t, t.TempDir())
	exec(t, db, `INSERT INTO people (id, name, updated_at) VALUES ('p', 'P', 't')`)
	exec(t, db, `INSERT INTO credits (item_type, item_id, person_id, role) VALUES ('episode', 'gone', 'p', 'cast')`)
	if _, err := catalog.Sync(context.Background(), db, catalog.KindShows); err != nil {
		t.Fatal(err)
	}
	if count(t, db, `SELECT COUNT(*) FROM credits`) != 0 {
		t.Error("credits of a removed episode remain")
	}
}

// A video ffmpeg cannot read is tried once, until it changes.
func TestFailedFrameGrabIsNotRetried(t *testing.T) {
	if !stream.Available() {
		t.Skip("ffmpeg not installed")
	}
	ctx := context.Background()
	root := t.TempDir()
	popcornDir := filepath.Join(root, ".popcorn")
	if err := os.MkdirAll(popcornDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Show S01E01.mkv"), []byte("not video"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := catalogDB(t, popcornDir, "Show S01E01.mkv")
	if _, err := catalog.Sync(ctx, db, catalog.KindShows); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO video_files (file_id, duration_secs) SELECT id, 60 FROM indexed_files`)
	store := catalog.NewStore(db, "l")
	items, err := store.MissingThumbnails(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("MissingThumbnails = %v, %v; want one", items, err)
	}
	err = store.GenerateArtwork(ctx, root, popcornDir, "episode", items[0].ID, "thumb", 0, false)
	if !errors.Is(err, catalog.ErrFrameFailed) {
		t.Fatalf("GenerateArtwork = %v, want ErrFrameFailed", err)
	}
	if items, err = store.MissingThumbnails(ctx, 10); err != nil || len(items) != 0 {
		t.Fatalf("after failure: %v, %v; want none", items, err)
	}
	exec(t, db, `UPDATE indexed_files SET size_bytes = 8`)
	if items, err = store.MissingThumbnails(ctx, 10); err != nil || len(items) != 1 {
		t.Fatalf("after the file changed: %v, %v; want one", items, err)
	}
}
