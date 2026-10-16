package etcd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDiskCacheRoundTripAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "application.json")
	cache := newDiskCache(path)
	want := mustSnapshotWithRelease(t, "1111111111111111111111111111111111111111", `{"server":{"port":8081}}`)
	require.NoError(t, cache.save(want))
	got, err := cache.load()
	require.NoError(t, err)
	require.Equal(t, want.releaseID, got.releaseID)
	require.True(t, got.stale)
	fileInfo, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
	dirInfo, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
}

func TestDiskCacheRejectsChecksumMismatch(t *testing.T) {
	path := writeCacheFixture(t, `{"schemaVersion":1,"releaseId":"1111111111111111111111111111111111111111","sha256":"bad","data":{"enabled":true}}`)
	_, err := newDiskCache(path).load()
	require.ErrorIs(t, err, ErrInvalidCache)
}
