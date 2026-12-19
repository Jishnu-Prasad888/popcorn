package httpapi

import (
	"testing"
	"time"
)

func TestThumbnailFailureCache(t *testing.T) {
	c := &failureCache{}
	k := failureKey{"/lib/a.mkv", 10, 20}
	if c.recent(k) {
		t.Fatal("empty cache reports a failure")
	}
	c.add(k)
	if !c.recent(k) {
		t.Fatal("failure forgotten")
	}
	if c.recent(failureKey{"/lib/a.mkv", 11, 20}) {
		t.Fatal("a changed file must be tried again")
	}
	c.at[k] = time.Now().Add(-failureTTL)
	if c.recent(k) {
		t.Fatal("failure did not expire")
	}
}
