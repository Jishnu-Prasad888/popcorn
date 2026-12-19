// Package diskspace keeps writes from filling a filesystem completely. SQLite,
// logs and the operating system all need room to keep working, so large writes
// (uploads, copies, backups) stop while a small reserve is still free.
package diskspace

import (
	"errors"
	"fmt"
	"io"
)

// ErrNoSpace reports a write refused because it would eat into the reserve.
var ErrNoSpace = errors.New("not enough free disk space")

const (
	// maxReserve is the most that is kept free; small filesystems keep 5%.
	maxReserve = 512 << 20
	// checkEvery is how much a Writer passes through between checks.
	checkEvery = 16 << 20
)

// Usage reports the bytes available to this process and the total size of the
// filesystem holding dir. ok is false when that cannot be determined, in which
// case nothing is refused. It is a variable so tests can simulate a full disk.
var Usage = usage

// Check returns an error wrapping ErrNoSpace when writing need more bytes to
// the filesystem holding dir would leave less than the reserve free.
func Check(dir string, need int64) error {
	avail, total, ok := Usage(dir)
	if !ok {
		return nil
	}
	reserve := min(total/20, maxReserve)
	want := reserve + uint64(max(need, 0))
	if avail < want {
		return fmt.Errorf("%w: %d MiB available, %d MiB needed", ErrNoSpace, avail>>20, want>>20)
	}
	return nil
}

type writer struct {
	w      io.Writer
	dir    string
	budget int
}

// NewWriter wraps w, a file in dir, for a stream of unknown length: free space
// is checked before the first byte and again every few megabytes.
func NewWriter(w io.Writer, dir string) io.Writer { return &writer{w: w, dir: dir} }

func (w *writer) Write(p []byte) (int, error) {
	if len(p) > w.budget {
		next := max(len(p), checkEvery)
		if err := Check(w.dir, int64(next)); err != nil {
			return 0, err
		}
		w.budget = next
	}
	n, err := w.w.Write(p)
	w.budget -= n
	return n, err
}
