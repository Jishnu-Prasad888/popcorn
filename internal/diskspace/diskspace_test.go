package diskspace

import (
	"bytes"
	"errors"
	"testing"
)

func fake(t *testing.T, avail, total uint64) {
	t.Helper()
	old := Usage
	Usage = func(string) (uint64, uint64, bool) { return avail, total, true }
	t.Cleanup(func() { Usage = old })
}

func TestCheckKeepsReserve(t *testing.T) {
	fake(t, 1<<30, 100<<30) // 1 GiB free, so 512 MiB may be written
	if err := Check("/", 500<<20); err != nil {
		t.Fatalf("write within the reserve refused: %v", err)
	}
	if err := Check("/", 600<<20); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("err = %v, want ErrNoSpace", err)
	}
}

func TestWriterStopsWhenFull(t *testing.T) {
	fake(t, 1<<20, 100<<30)
	var buf bytes.Buffer
	if _, err := NewWriter(&buf, "/").Write([]byte("x")); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("err = %v, want ErrNoSpace", err)
	}
	if buf.Len() != 0 {
		t.Fatal("bytes written to a full disk")
	}
}
