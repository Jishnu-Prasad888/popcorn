package media_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
	"github.com/Jishnu-Prasad888/popcorn/internal/media"
)

func listingStore(t *testing.T) *media.FileStore {
	t.Helper()
	db, err := librarydb.Open(filepath.Join(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return media.NewFileStore(db, "l")
}

// Times within one second sort in time order, not as variable-width text.
func TestListByModTimeWithinOneSecond(t *testing.T) {
	s := listingStore(t)
	ctx := context.Background()
	base := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	for name, at := range map[string]time.Time{"a": base, "b": base.Add(500 * time.Millisecond), "c": base.Add(550 * time.Millisecond)} {
		if err := s.UpsertFromPath(ctx, name, 1, at); err != nil {
			t.Fatal(err)
		}
	}
	var got string
	opts := media.ListOptions{Sort: media.SortByModTime, Limit: 1}
	for {
		page, err := s.List(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range page.Files {
			got += f.RelPath
		}
		if opts.Cursor = page.NextCursor; opts.Cursor == "" {
			break
		}
	}
	if got != "abc" {
		t.Errorf("order = %q, want abc", got)
	}
}

func TestDirectListingTotalsAndChildStats(t *testing.T) {
	s := listingStore(t)
	ctx := context.Background()
	add := func(p string) {
		t.Helper()
		if err := s.UpsertFromPath(ctx, p, 10, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"top", "é/one", "é/two", "é/deep/three", "f/four"} {
		add(p)
	}
	total := func(folder string) int {
		t.Helper()
		page, err := s.List(ctx, media.ListOptions{FolderPath: folder})
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != len(page.Files) {
			t.Errorf("%q: total %d but %d files", folder, page.Total, len(page.Files))
		}
		return page.Total
	}
	if total("") != 1 || total("é") != 2 {
		t.Error("direct listing counts wrong")
	}
	add("é/new") // the remembered total must not outlive the change
	if total("é") != 3 {
		t.Error("stale total")
	}
	root, err := s.ChildStats(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if root["é"].Count != 4 || root["é"].SizeBytes != 40 || root["f"].Count != 1 || len(root) != 2 {
		t.Errorf("root children = %+v", root)
	}
	sub, err := s.ChildStats(ctx, "é")
	if err != nil {
		t.Fatal(err)
	}
	if sub["deep"].Count != 1 || len(sub) != 1 {
		t.Errorf("é children = %+v", sub)
	}
}
