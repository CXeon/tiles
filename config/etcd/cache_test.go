package etcd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/CXeon/tiles/internal/configdist"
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

// TestDiskCacheLoadRejectsInvalidEnvelopesAndPermissions covers every load()
// rejection branch: schema version, release id format, checksum, non-object
// payload, file permissions wider than 0600 and directory permissions wider
// than 0700. The permission checks are the only enforcement point of the
// plaintext-cache security model, so each case starts from a byte-perfect
// valid envelope (produced by save itself) and invalidates exactly one
// aspect.
func TestDiskCacheLoadRejectsInvalidEnvelopesAndPermissions(t *testing.T) {
	validPath := filepath.Join(t.TempDir(), "application.json")
	require.NoError(t, newDiskCache(validPath).save(mustSnapshotWithRelease(t, releaseOne, `{"server":{"port":8081}}`)))
	valid, err := os.ReadFile(validPath)
	require.NoError(t, err)
	_, err = newDiskCache(validPath).load()
	require.NoError(t, err, "sanity: the produced envelope must load cleanly")

	mutate := func(fn func(*cacheEnvelope)) string {
		var envelope cacheEnvelope
		require.NoError(t, json.Unmarshal(valid, &envelope))
		fn(&envelope)
		encoded, err := json.Marshal(envelope)
		require.NoError(t, err)
		return writeCacheFixture(t, string(encoded))
	}
	relaxFile := func() string {
		path := writeCacheFixture(t, string(valid))
		require.NoError(t, os.Chmod(path, 0o644))
		return path
	}
	relaxDir := func() string {
		path := writeCacheFixture(t, string(valid))
		require.NoError(t, os.Chmod(filepath.Dir(path), 0o755))
		return path
	}

	cases := []struct {
		name    string
		fixture string
	}{
		{"unsupported schema version", mutate(func(e *cacheEnvelope) { e.SchemaVersion = cacheSchemaVersion + 1 })},
		{"malformed release id", mutate(func(e *cacheEnvelope) { e.ReleaseID = "not-a-git-object-id" })},
		{"checksum mismatch", mutate(func(e *cacheEnvelope) { e.SHA256 = "bad" })},
		{"non-object payload", mutate(func(e *cacheEnvelope) {
			e.Data = json.RawMessage(`[1,2,3]`)
			e.SHA256 = configdist.Checksum(e.Data)
		})},
		{"file permissions wider than 0600", relaxFile()},
		{"directory permissions wider than 0700", relaxDir()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newDiskCache(tc.fixture).load()
			require.ErrorIs(t, err, ErrInvalidCache)
		})
	}
}
