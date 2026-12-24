package viper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/fsnotify/fsnotify"
)

const defaultWatchDebounce = 50 * time.Millisecond

type fileWatcher struct {
	cancel context.CancelFunc
	done   <-chan struct{}
}

func startFileWatcher(targetFile string, debounce time.Duration, onChange func()) (*fileWatcher, error) {
	if targetFile == "" {
		return nil, errors.New("viper config: watch target file must not be empty")
	}
	absTarget, err := filepath.Abs(targetFile)
	if err != nil {
		return nil, fmt.Errorf("viper config: resolve watch target path: %w", err)
	}
	cleanTarget := filepath.Clean(absTarget)
	if debounce <= 0 {
		debounce = defaultWatchDebounce
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("viper config: create file watcher: %w", err)
	}
	if err := watcher.Add(filepath.Dir(cleanTarget)); err != nil {
		_ = watcher.Close()
		return nil, fmt.Errorf("viper config: watch config directory: %w", err)
	}

	realTarget, err := filepath.EvalSymlinks(cleanTarget)
	if err != nil {
		realTarget = ""
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w := &fileWatcher{
		cancel: cancel,
		done:   done,
	}
	go w.run(ctx, watcher, cleanTarget, realTarget, debounce, onChange, done)
	return w, nil
}

func (w *fileWatcher) run(
	ctx context.Context,
	watcher *fsnotify.Watcher,
	cleanTarget string,
	realTarget string,
	debounce time.Duration,
	onChange func(),
	done chan<- struct{},
) {
	var timer *time.Timer
	var timerC <-chan time.Time
	var symlinkTicker *time.Ticker
	var symlinkC <-chan time.Time

	stopSymlinkTicker := func() {
		if symlinkTicker != nil {
			symlinkTicker.Stop()
			symlinkTicker = nil
			symlinkC = nil
		}
	}
	updateSymlinkTicker := func() {
		if !isKqueuePlatform() {
			return
		}
		if isSymlinkPath(cleanTarget) {
			if symlinkTicker == nil {
				symlinkTicker = time.NewTicker(symlinkPollInterval(debounce))
				symlinkC = symlinkTicker.C
			}
		} else {
			stopSymlinkTicker()
		}
	}
	armDebounce := func() {
		if timer == nil {
			timer = time.NewTimer(debounce)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(debounce)
		}
		timerC = timer.C
	}
	checkRealTarget := func() bool {
		if currentReal, err := filepath.EvalSymlinks(cleanTarget); err == nil && currentReal != "" && currentReal != realTarget {
			realTarget = currentReal
			return true
		}
		return false
	}

	// fsnotify's kqueue backend (e.g. macOS) opens directory entries without O_SYMLINK
	// and suppresses Create events for already-seen symlink names, so atomic symlink
	// replacement (like K8s ConfigMap ..data rotation) can emit no event on kqueue.
	updateSymlinkTicker()

	defer func() {
		stopSymlinkTicker()
		if timer != nil {
			timer.Stop()
		}
		_ = watcher.Close()
		close(done)
	}()

	const triggerOps = fsnotify.Write | fsnotify.Create | fsnotify.Rename

	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if ctx.Err() != nil {
				return
			}
			targetEvent := filepath.Clean(event.Name) == cleanTarget
			changed := targetEvent && event.Has(triggerOps)
			if targetEvent {
				updateSymlinkTicker()
			}
			if checkRealTarget() {
				changed = true
			}
			if changed {
				armDebounce()
			}
		case <-symlinkC:
			if ctx.Err() != nil {
				return
			}
			if checkRealTarget() {
				armDebounce()
			}
		case _, ok := <-watcher.Errors:
			if !ok {
				return
			}
		case <-timerC:
			timerC = nil
			if ctx.Err() != nil {
				return
			}
			if onChange != nil {
				onChange()
			}
		}
	}
}

func isKqueuePlatform() bool {
	switch runtime.GOOS {
	case "darwin", "freebsd", "openbsd", "netbsd", "dragonfly":
		return true
	default:
		return false
	}
}

func isSymlinkPath(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func symlinkPollInterval(debounce time.Duration) time.Duration {
	if debounce < 25*time.Millisecond {
		return 25 * time.Millisecond
	}
	if debounce > 100*time.Millisecond {
		return 100 * time.Millisecond
	}
	return debounce
}

func (w *fileWatcher) stop(ctx context.Context) error {
	if w == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.cancel()
	select {
	case <-w.done:
		return nil
	default:
	}
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
