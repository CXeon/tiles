package etcd

import (
	"testing"
	"time"
)

const (
	releaseOne    = "1111111111111111111111111111111111111111"
	releaseTwo    = "2222222222222222222222222222222222222222"
	releaseThree  = "3333333333333333333333333333333333333333"
	releaseCached = "cccccccccccccccccccccccccccccccccccccccc"
)

// mustSnapshotWithRelease builds a non-stale snapshot of releaseID's payload
// or fails the test.
func mustSnapshotWithRelease(t *testing.T, releaseID, payload string) *snapshot {
	t.Helper()
	snap, err := newSnapshot(releaseID, []byte(payload), false, time.Unix(100, 0))
	if err != nil {
		t.Fatalf("newSnapshot(release %q) failed: %v", releaseID, err)
	}
	return snap
}
