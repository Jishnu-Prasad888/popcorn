package indexer_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/indexer"
)

// scanFixture indexes two files under root and returns what is needed to scan
// again.
func scanFixture(t *testing.T) (root string, scan func() (*indexer.Result, error), store *indexer.StateStore, rev func() int) {
	t.Helper()
	root = t.TempDir()
	writeFile(t, filepath.Join(root, "a", "one.mkv"), "one")
	writeFile(t, filepath.Join(root, "b", "two.mkv"), "two")
	db := newTestDB(t)
	store = indexer.NewStateStore(db.DB())
	scanner := indexer.NewScanner(store, discardLogger())
	scan = func() (*indexer.Result, error) { return scanner.Scan(context.Background(), "lib1", root) }
	rev = func() (n int) {
		if err := db.DB().QueryRow(`SELECT rev FROM index_revision`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := scan(); err != nil {
		t.Fatal(err)
	}
	return root, scan, store, rev
}

func wantPresent(t *testing.T, store *indexer.StateStore, n int) {
	t.Helper()
	present, _, _, err := store.Counts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if present != n {
		t.Errorf("present = %d, want %d", present, n)
	}
}

func TestUnchangedRescanWritesNothing(t *testing.T) {
	_, scan, _, rev := scanFixture(t)
	before := rev()
	res, err := scan()
	if err != nil {
		t.Fatal(err)
	}
	if res.Unchanged != 2 || rev() != before {
		t.Errorf("unchanged = %d, rows written = %d; want 2 and 0", res.Unchanged, rev()-before)
	}
}

func TestScanOfVanishedRootMarksNothing(t *testing.T) {
	root, scan, store, _ := scanFixture(t)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, err := scan(); err == nil {
		t.Error("scanning a missing root should fail")
	}
	wantPresent(t, store, 2)
}

// An empty mount point looks like every file was deleted.
func TestScanFindingNothingMarksNothing(t *testing.T) {
	root, scan, store, _ := scanFixture(t)
	for _, d := range []string{"a", "b"} {
		if err := os.RemoveAll(filepath.Join(root, d)); err != nil {
			t.Fatal(err)
		}
	}
	res, err := scan()
	if err != nil {
		t.Fatal(err)
	}
	if res.Missing != 0 {
		t.Errorf("missing = %d, want 0", res.Missing)
	}
	wantPresent(t, store, 2)
}

func TestUnreadableFolderKeepsItsFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	root, scan, store, _ := scanFixture(t)
	dir := filepath.Join(root, "a")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := os.Remove(filepath.Join(root, "b", "two.mkv")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "c.mkv"), "three")
	res, err := scan()
	if err != nil {
		t.Fatal(err)
	}
	if res.Missing != 1 {
		t.Errorf("missing = %d, want only the deleted file", res.Missing)
	}
	wantPresent(t, store, 2)
}
