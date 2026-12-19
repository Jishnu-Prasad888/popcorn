package backups

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckRestoreDest(t *testing.T) {
	pool, serverDB := tempServerDB(t)
	data := filepath.Dir(serverDB)
	m := newManager(t, pool, serverDB, t.TempDir(), "", 1)
	ctx := context.Background()

	full := t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}

	for name, dest := range map[string]string{
		"data dir":          data,
		"inside data dir":   filepath.Join(data, "new"),
		"parent of data":    filepath.Dir(data),
		"symlink into data": filepath.Join(link, "new"),
		"not empty":         full,
	} {
		if err := m.checkRestoreDest(ctx, dest); err == nil {
			t.Errorf("%s: %q was accepted", name, dest)
		}
	}
	for _, dest := range []string{t.TempDir(), filepath.Join(t.TempDir(), "a", "b")} {
		if err := m.checkRestoreDest(ctx, dest); err != nil {
			t.Errorf("%q refused: %v", dest, err)
		}
	}
}
