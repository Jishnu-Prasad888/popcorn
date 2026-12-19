package authz

import (
	"context"
	"strconv"
	"testing"
)

func TestDecisionCacheIsBounded(t *testing.T) {
	svc, _, userID := newTestService(t)
	for i := range maxCachedDecisions + 100 {
		if _, err := svc.Effective(context.Background(), userID, FileKey("lib-1", strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(svc.decides); n > maxCachedDecisions {
		t.Fatalf("cached = %d, want at most %d", n, maxCachedDecisions)
	}
}

func TestKeysIgnoreEmptyComponents(t *testing.T) {
	if got, want := FolderKey("l", "a//b/"), "l/f:a/f:b"; got != want {
		t.Errorf("FolderKey = %q, want %q", got, want)
	}
	if got, want := FileKey("l", "a//b/./c"), "l/f:a/f:b/x:c"; got != want {
		t.Errorf("FileKey = %q, want %q", got, want)
	}
}
