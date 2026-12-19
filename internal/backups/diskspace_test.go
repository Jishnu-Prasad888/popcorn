package backups

import (
	"os"
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/diskspace"
)

// TestMain keeps these tests independent of how full the host disk is; the
// tests of the free-space reserve substitute their own reading.
func TestMain(m *testing.M) {
	diskspace.Usage = func(string) (avail, total uint64, ok bool) { return 0, 0, false }
	os.Exit(m.Run())
}
