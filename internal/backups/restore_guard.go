package backups

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// checkRestoreDest refuses destinations where a restore could damage live
// data: anything overlapping the server's data directory or a registered
// library, and any directory that already holds files.
func (m *Manager) checkRestoreDest(ctx context.Context, dest string) error {
	target, err := resolvePath(dest)
	if err != nil {
		return fmt.Errorf("resolve restore destination: %w", err)
	}

	protected := []string{m.cfg.DataDir, filepath.Dir(m.server)}
	libs, err := m.libs.List(ctx)
	if err != nil {
		return fmt.Errorf("list libraries: %w", err)
	}
	for _, l := range libs {
		protected = append(protected, l.Root)
	}
	for _, p := range protected {
		if p == "" {
			continue
		}
		live, err := resolvePath(p)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", p, err)
		}
		if within(live, target) || within(target, live) {
			return fmt.Errorf("restore destination overlaps %s, which is in use; choose a separate empty directory", p)
		}
	}

	entries, err := os.ReadDir(target)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("read restore destination: %w", err)
	}
	for _, e := range entries {
		// ext filesystems put lost+found in the root of an empty drive.
		if e.Name() != "lost+found" {
			return errors.New("restore destination is not empty; choose a new or empty directory")
		}
	}
	return nil
}

// resolvePath makes p absolute and follows symlinks in the part that exists.
func resolvePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	rest := ""
	for cur := abs; ; cur = filepath.Dir(cur) {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(cur) == cur {
			return "", err
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}

// within reports whether path is dir or lies under it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
