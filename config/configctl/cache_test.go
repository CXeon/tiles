package configctl

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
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
	if runtime.GOOS != "windows" {
		fileInfo, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
		dirInfo, err := os.Stat(filepath.Dir(path))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
	}
}

func TestDiskCacheRejectsChecksumMismatch(t *testing.T) {
	path := writeCacheFixture(t, `{"schemaVersion":1,"releaseId":"1111111111111111111111111111111111111111","sha256":"bad","data":{"enabled":true}}`)
	_, err := newDiskCache(path).load()
	require.ErrorIs(t, err, ErrInvalidCache)
}

// TestDiskCacheLoadRejectsInvalidEnvelopesAndPermissions covers every load()
// rejection branch: schema version, release id format, checksum, non-object
// payload, symlinked cache file and (on Unix) file/directory permissions wider
// than 0600/0700.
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
	symlinkFile := func() string {
		target := writeCacheFixture(t, string(valid))
		linkDir := filepath.Join(t.TempDir(), "private")
		require.NoError(t, os.MkdirAll(linkDir, 0o700))
		require.NoError(t, os.Chmod(linkDir, 0o700))
		link := filepath.Join(linkDir, "application.json")
		require.NoError(t, os.Symlink(target, link))
		return link
	}

	cases := []struct {
		name     string
		unixOnly bool
		fixture  func() string
	}{
		{"unsupported schema version", false, func() string {
			return mutate(func(e *cacheEnvelope) { e.SchemaVersion = cacheSchemaVersion + 1 })
		}},
		{"malformed release id", false, func() string {
			return mutate(func(e *cacheEnvelope) { e.ReleaseID = "not-a-git-object-id" })
		}},
		{"checksum mismatch", false, func() string {
			return mutate(func(e *cacheEnvelope) { e.SHA256 = "bad" })
		}},
		{"non-object payload", false, func() string {
			return mutate(func(e *cacheEnvelope) {
				e.Data = json.RawMessage(`[1,2,3]`)
				e.SHA256 = checksum(e.Data)
			})
		}},
		{"file permissions wider than 0600", true, relaxFile},
		{"directory permissions wider than 0700", true, relaxDir},
		{"symlinked cache file", true, symlinkFile},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unixOnly && runtime.GOOS == "windows" {
				t.Skip("Unix-only permission/symlink test")
			}
			_, err := newDiskCache(tc.fixture()).load()
			require.ErrorIs(t, err, ErrInvalidCache)
		})
	}
}
