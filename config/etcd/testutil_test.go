package etcd

import (
	"os"
	"path/filepath"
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

// writeCacheFixture writes an envelope document into a private fixture
// directory (0700) as a 0600 cache file and returns the file path.
func writeCacheFixture(t *testing.T, envelope string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create fixture directory: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restrict fixture directory: %v", err)
	}
	path := filepath.Join(dir, "application.json")
	if err := os.WriteFile(path, []byte(envelope), 0o600); err != nil {
		t.Fatalf("write fixture cache file: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("restrict fixture cache file: %v", err)
	}
	return path
}
