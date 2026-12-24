package viper

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func waitCount(t *testing.T, count *atomic.Int64, want int64, msg string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for count.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for count >= %d (got %d): %s", want, count.Load(), msg)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFileWatcherFiresOnWriteAndDebouncesBurst(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(target, []byte("v: 0\n"), 0o600))

	var calls atomic.Int64
	w, err := startFileWatcher(target, 100*time.Millisecond, func() {
		calls.Add(1)
	})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, w.stop(context.Background()))
	}()

	for i := 1; i <= 5; i++ {
		require.NoError(t, os.WriteFile(target, []byte("v: "+string(rune('0'+i))+"\n"), 0o600))
		time.Sleep(5 * time.Millisecond)
	}

	waitCount(t, &calls, 1, "debounced write burst")
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int64(1), calls.Load())
}

func TestFileWatcherTracksAtomicRenameAndRemoveRecreate(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(target, []byte("v: 0\n"), 0o600))

	var calls atomic.Int64
	changed := make(chan struct{}, 4)
	w, err := startFileWatcher(target, 30*time.Millisecond, func() {
		calls.Add(1)
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, w.stop(context.Background()))
	}()

	// 1. Atomic rename in the same directory overwrites target.
	tmp := filepath.Join(dir, "config.yaml.tmp")
	require.NoError(t, os.WriteFile(tmp, []byte("v: 1\n"), 0o600))
	require.NoError(t, os.Rename(tmp, target))
	waitCh(t, changed, "atomic rename overwrite")
	assert.Equal(t, int64(1), calls.Load())
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "v: 1\n", string(data))

	// 2. Remove target, wait briefly to confirm watcher survives Remove, then recreate target.
	require.NoError(t, os.Remove(target))
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, os.WriteFile(target, []byte("v: 2\n"), 0o600))
	waitCh(t, changed, "remove and recreate")
	assert.Equal(t, int64(2), calls.Load())
	data, err = os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "v: 2\n", string(data))
}

func TestFileWatcherTracksSymlinkRotation(t *testing.T) {
	dir := t.TempDir()
	v1Dir := filepath.Join(dir, "..v1")
	v2Dir := filepath.Join(dir, "..v2")
	require.NoError(t, os.Mkdir(v1Dir, 0o755))
	require.NoError(t, os.Mkdir(v2Dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(v1Dir, "app.yaml"), []byte("version: 1\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(v2Dir, "app.yaml"), []byte("version: 2\n"), 0o600))

	dataLink := filepath.Join(dir, "..data")
	require.NoError(t, os.Symlink("..v1", dataLink))

	target := filepath.Join(dir, "app.yaml")
	require.NoError(t, os.Symlink(filepath.Join("..data", "app.yaml"), target))

	var calls atomic.Int64
	changed := make(chan struct{}, 2)
	w, err := startFileWatcher(target, 30*time.Millisecond, func() {
		calls.Add(1)
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, w.stop(context.Background()))
	}()

	tmpLink := filepath.Join(dir, "..data_tmp")
	require.NoError(t, os.Symlink("..v2", tmpLink))
	// Let any tmp-link creation event drain before the atomic rename so the test
	// reliably verifies symlink rotation itself (not racing CREATE "..data_tmp").
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, os.Rename(tmpLink, dataLink))

	waitCh(t, changed, "symlink rotation")
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, int64(1), calls.Load())
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "version: 2\n", string(data))
}

func TestFileWatcherIgnoresUnrelatedFilesAndFailsCleanlyOnMissingDir(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	unrelated := filepath.Join(dir, "other.yaml")
	require.NoError(t, os.WriteFile(target, []byte("v: 0\n"), 0o600))

	var calls atomic.Int64
	w, err := startFileWatcher(target, 30*time.Millisecond, func() {
		calls.Add(1)
	})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, w.stop(context.Background()))
	}()

	require.NoError(t, os.WriteFile(unrelated, []byte("x: 1\n"), 0o600))
	tmp := filepath.Join(dir, "other.tmp")
	require.NoError(t, os.WriteFile(tmp, []byte("x: 2\n"), 0o600))
	require.NoError(t, os.Rename(tmp, unrelated))
	require.NoError(t, os.Remove(unrelated))

	time.Sleep(150 * time.Millisecond)
	assert.Equal(t, int64(0), calls.Load())

	missing := filepath.Join(dir, "missing-dir", "config.yaml")
	w2, err := startFileWatcher(missing, 30*time.Millisecond, func() {})
	require.Error(t, err)
	assert.Nil(t, w2)
}

func TestFileWatcherStopExitsCleanlyAndRespectsContext(t *testing.T) {
	t.Run("stop prevents further callbacks and exits goroutine", func(t *testing.T) {
		time.Sleep(time.Millisecond)
		runtime.Gosched()
		subBaseline := runtime.NumGoroutine()

		dir := t.TempDir()
		target := filepath.Join(dir, "config.yaml")
		require.NoError(t, os.WriteFile(target, []byte("v: 0\n"), 0o600))

		var calls atomic.Int64
		w, err := startFileWatcher(target, 100*time.Millisecond, func() {
			calls.Add(1)
		})
		require.NoError(t, err)

		// Arm the debounce timer and stop before it fires.
		require.NoError(t, os.WriteFile(target, []byte("v: 1\n"), 0o600))
		require.NoError(t, w.stop(context.Background()))
		// stop is idempotent and handles nil context safely.
		require.NoError(t, w.stop(nil))

		// Subsequent modifications after stop must not trigger callbacks.
		require.NoError(t, os.WriteFile(target, []byte("v: 2\n"), 0o600))
		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, int64(0), calls.Load())

		waitGoroutines(t, subBaseline, "fileWatcher goroutine leaked after stop")
	})

	t.Run("stop returns context error when onChange blocks", func(t *testing.T) {
		time.Sleep(time.Millisecond)
		runtime.Gosched()
		subBaseline := runtime.NumGoroutine()

		dir := t.TempDir()
		target := filepath.Join(dir, "config.yaml")
		require.NoError(t, os.WriteFile(target, []byte("v: 0\n"), 0o600))

		started := make(chan struct{})
		release := make(chan struct{})
		w, err := startFileWatcher(target, 20*time.Millisecond, func() {
			close(started)
			<-release
		})
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(target, []byte("v: 1\n"), 0o600))
		waitCh(t, started, "blocking onChange started")

		stopCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err = w.stop(stopCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, stopCtx.Err(), err)

		close(release)
		require.NoError(t, w.stop(context.Background()))
		waitGoroutines(t, subBaseline, "fileWatcher goroutine leaked after blocked stop")
	})
}
