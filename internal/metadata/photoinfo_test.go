package metadata_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
	"github.com/Jishnu-Prasad888/popcorn/internal/metadata"
)

func TestExtractPhotoInfo(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := librarydb.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	makeJPEG(t, filepath.Join(root, "a.jpg"), 320, 200)
	// One readable photo, and one that is not there at all.
	for _, p := range []string{"a.jpg", "gone.jpg"} {
		if _, err := db.Exec(`INSERT INTO indexed_files (id, rel_path, size_bytes, mod_time, media_type, status, first_seen_at, last_seen_at, indexed_at)
			VALUES (?, ?, 1, 't', 'photo', 'present', 't', 't', '2024-01-01T00:00:00.000000000Z')`, p, p); err != nil {
			t.Fatal(err)
		}
	}
	more, err := metadata.ExtractPhotoInfo(ctx, db, root)
	if err != nil || more {
		t.Fatalf("ExtractPhotoInfo = %v, %v", more, err)
	}
	var w, h int
	if err := db.QueryRow(`SELECT width, height FROM media_metadata WHERE file_id = 'a.jpg'`).Scan(&w, &h); err != nil {
		t.Fatal(err)
	}
	if w != 320 || h != 200 {
		t.Errorf("dimensions = %dx%d", w, h)
	}
	if pending, err := metadata.PendingPhotoInfo(ctx, db); err != nil || pending {
		t.Errorf("still pending = %v, %v", pending, err)
	}
}
