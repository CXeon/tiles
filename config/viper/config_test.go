package viper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CXeon/tiles/config"
)

func writeFileAtomic(t *testing.T, path, content string) {
	t.Helper()
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-cfg-*")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		t.Fatalf("write temp file: %v", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		t.Fatalf("close temp file: %v", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		t.Fatalf("rename temp file: %v", err)
	}
}

func waitForEvent(t *testing.T, ch <-chan *config.ChangeEvent, timeout time.Duration) *config.ChangeEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for change event", timeout)
		return nil
	}
}

func assertNoEvent(t *testing.T, ch <-chan *config.ChangeEvent, wait time.Duration) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("unexpected change event: %+v", ev)
	case <-time.After(wait):
	}
}

func assertClosed(t *testing.T, ch <-chan struct{}, name string, timeout time.Duration) {
	t.Helper()
	if ch == nil {
		t.Fatalf("%s channel is nil", name)
	}
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("expected %s channel to be closed within %v", name, timeout)
	}
}

func assertAllReadsErr(t *testing.T, c config.Config, wantErr error) {
	t.Helper()
	var dst map[string]any
	checks := []struct {
		name string
		err  error
	}{
		{"Has", func() error { _, err := c.Has("app.name"); return err }()},
		{"Get", func() error { _, err := c.Get("app.name"); return err }()},
		{"GetString", func() error { _, err := c.GetString("app.name"); return err }()},
		{"GetInt", func() error { _, err := c.GetInt("app.port"); return err }()},
		{"GetBool", func() error { _, err := c.GetBool("app.debug"); return err }()},
		{"GetFloat64", func() error { _, err := c.GetFloat64("app.ratio"); return err }()},
		{"Unmarshal", c.Unmarshal(&dst)},
		{"UnmarshalKey", c.UnmarshalKey("app", &dst)},
	}
	for _, tc := range checks {
		if !errors.Is(tc.err, wantErr) {
			t.Errorf("%s error = %v, want %v", tc.name, tc.err, wantErr)
		}
	}
}

func TestConfigLifecycleAndErrors(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeFileAtomic(t, cfgPath, `
app:
  name: initial
  port: 8080
  debug: true
  ratio: 1.5
`)

	t.Run("unloaded returns ErrNotLoaded", func(t *testing.T) {
		c := New(Config{
			ConfigPaths: []string{dir},
			ConfigName:  "config",
		})
		assertAllReadsErr(t, c, config.ErrNotLoaded)
		if err := c.Watch(func(*config.ChangeEvent) {}); !errors.Is(err, config.ErrNotLoaded) {
			t.Fatalf("Watch before Load error = %v, want %v", err, config.ErrNotLoaded)
		}
	})

	t.Run("Close before Load is idempotent and prevents subsequent Load", func(t *testing.T) {
		c := New(Config{
			ConfigPaths: []string{dir},
			ConfigName:  "config",
		})
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("first Close before Load error = %v", err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("second Close before Load error = %v", err)
		}
		if err := c.Load(context.Background()); !errors.Is(err, config.ErrClientClosed) {
			t.Fatalf("Load after Close error = %v, want %v", err, config.ErrClientClosed)
		}
		if err := c.Watch(func(*config.ChangeEvent) {}); !errors.Is(err, config.ErrClientClosed) {
			t.Fatalf("Watch after Close error = %v, want %v", err, config.ErrClientClosed)
		}
		assertAllReadsErr(t, c, config.ErrNotLoaded)
	})

	t.Run("empty ConfigName and missing file fail Load", func(t *testing.T) {
		emptyName := New(Config{ConfigPaths: []string{dir}})
		if err := emptyName.Load(context.Background()); err == nil {
			t.Fatal("expected error for empty ConfigName, got nil")
		}

		missingFile := New(Config{
			ConfigPaths: []string{dir},
			ConfigName:  "does-not-exist",
		})
		if err := missingFile.Load(context.Background()); err == nil {
			t.Fatal("expected error for missing config file, got nil")
		}
	})

	t.Run("canceled context fails Load with context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		c := New(Config{
			ConfigPaths: []string{dir},
			ConfigName:  "config",
		})
		if err := c.Load(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Load(canceled) error = %v, want %v", err, context.Canceled)
		}
	})

	t.Run("Load(nil) works, second Load is idempotent, Close is idempotent and preserves last snapshot", func(t *testing.T) {
		subDir := t.TempDir()
		subCfgPath := filepath.Join(subDir, "config.yaml")
		writeFileAtomic(t, subCfgPath, `
app:
  name: first
  port: 8080
  debug: true
  ratio: 2.5
`)

		c := New(Config{
			ConfigPaths: []string{subDir},
			ConfigName:  "config",
		})
		// Intentionally pass nil context to verify defensive handling.
		var nilCtx context.Context
		if err := c.Load(nilCtx); err != nil {
			t.Fatalf("Load(nil) error = %v", err)
		}

		// Modify file on disk; repeated Load must be a no-op and keep old snapshot.
		writeFileAtomic(t, subCfgPath, `
app:
  name: second
  port: 9090
  debug: false
  ratio: 9.5
`)
		if err := c.Load(context.Background()); err != nil {
			t.Fatalf("second Load error = %v", err)
		}
		if got, err := c.GetString("app.name"); err != nil || got != "first" {
			t.Fatalf("app.name = %q, err = %v; want %q, nil", got, err, "first")
		}

		// Close is idempotent (including nil context).
		if err := c.Close(nilCtx); err != nil {
			t.Fatalf("first Close(nil) error = %v", err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("second Close error = %v", err)
		}

		// After Close, Load and Watch return ErrClientClosed.
		if err := c.Load(context.Background()); !errors.Is(err, config.ErrClientClosed) {
			t.Fatalf("Load after Close error = %v, want %v", err, config.ErrClientClosed)
		}
		if err := c.Watch(func(*config.ChangeEvent) {}); !errors.Is(err, config.ErrClientClosed) {
			t.Fatalf("Watch after Close error = %v, want %v", err, config.ErrClientClosed)
		}

		// After Close, read methods still return the last snapshot.
		if ok, err := c.Has("app.name"); err != nil || !ok {
			t.Fatalf("Has after Close = %v, %v; want true, nil", ok, err)
		}
		if val, err := c.Get("app.name"); err != nil || val != "first" {
			t.Fatalf("Get after Close = %v, %v; want first, nil", val, err)
		}
		if val, err := c.GetString("app.name"); err != nil || val != "first" {
			t.Fatalf("GetString after Close = %q, %v; want first, nil", val, err)
		}
		if val, err := c.GetInt("app.port"); err != nil || val != 8080 {
			t.Fatalf("GetInt after Close = %d, %v; want 8080, nil", val, err)
		}
		if val, err := c.GetBool("app.debug"); err != nil || !val {
			t.Fatalf("GetBool after Close = %v, %v; want true, nil", val, err)
		}
		if val, err := c.GetFloat64("app.ratio"); err != nil || val != 2.5 {
			t.Fatalf("GetFloat64 after Close = %v, %v; want 2.5, nil", val, err)
		}
		var full struct {
			App struct {
				Name  string  `mapstructure:"name"`
				Port  int     `mapstructure:"port"`
				Debug bool    `mapstructure:"debug"`
				Ratio float64 `mapstructure:"ratio"`
			} `mapstructure:"app"`
		}
		if err := c.Unmarshal(&full); err != nil {
			t.Fatalf("Unmarshal after Close error = %v", err)
		}
		if full.App.Name != "first" || full.App.Port != 8080 || !full.App.Debug || full.App.Ratio != 2.5 {
			t.Fatalf("Unmarshal after Close = %+v", full)
		}
		var app struct {
			Name string `mapstructure:"name"`
		}
		if err := c.UnmarshalKey("app", &app); err != nil {
			t.Fatalf("UnmarshalKey after Close error = %v", err)
		}
		if app.Name != "first" {
			t.Fatalf("UnmarshalKey after Close = %+v, want name=first", app)
		}
	})
}

func TestConfigEndToEndEnvPrecedenceAndKeySchema(t *testing.T) {
	dir := t.TempDir()
	otherDir := t.TempDir()

	writeFileAtomic(t, filepath.Join(dir, "config.yaml"), `
app:
  name: yaml-name
  env_empty: yaml-nonempty
  dotenv_empty: yaml-nonempty
  dotenv_only: yaml-default
  yaml_only: from-yaml
  port: 8080
`)
	envFile := filepath.Join(dir, "app.env")
	writeFileAtomic(t, envFile, `
APP_APP_NAME=dotenv-name
APP_APP_ENV_EMPTY=dotenv-nonempty
APP_APP_DOTENV_EMPTY=
APP_APP_DOTENV_ONLY=from-dotenv
APP_APP_PORT=9090
APP_UNDECLARED_FROM_DOTENV=secret
`)

	t.Setenv("APP_APP_NAME", "proc-name")
	t.Setenv("APP_APP_ENV_EMPTY", "")
	t.Setenv("APP_UNDECLARED_FROM_ENV", "hidden")

	t.Run("precedence os.Environ > .env > YAML, empty overrides, schema filtering, ConfigPaths deep copy", func(t *testing.T) {
		paths := []string{dir}
		c := New(Config{
			ConfigPaths: paths,
			ConfigName:  "config",
			EnvPrefix:   "APP",
			EnvFile:     envFile,
		})
		// Mutate caller slice after New; Load must still read from dir.
		paths[0] = otherDir

		if err := c.Load(context.Background()); err != nil {
			t.Fatalf("Load error = %v", err)
		}
		defer func() { _ = c.Close(context.Background()) }()

		if got, err := c.GetString("app.name"); err != nil || got != "proc-name" {
			t.Fatalf("app.name = %q, %v; want proc-name, nil", got, err)
		}
		if got, err := c.GetString("app.env_empty"); err != nil || got != "" {
			t.Fatalf("app.env_empty = %q, %v; want empty string, nil", got, err)
		}
		if got, err := c.GetString("app.dotenv_empty"); err != nil || got != "" {
			t.Fatalf("app.dotenv_empty = %q, %v; want empty string, nil", got, err)
		}
		if got, err := c.GetString("app.dotenv_only"); err != nil || got != "from-dotenv" {
			t.Fatalf("app.dotenv_only = %q, %v; want from-dotenv, nil", got, err)
		}
		if got, err := c.GetString("app.yaml_only"); err != nil || got != "from-yaml" {
			t.Fatalf("app.yaml_only = %q, %v; want from-yaml, nil", got, err)
		}
		if got, err := c.GetInt("app.port"); err != nil || got != 9090 {
			t.Fatalf("app.port = %d, %v; want 9090, nil", got, err)
		}

		// Undeclared keys from .env and process env must be invisible everywhere.
		for _, undeclared := range []string{"undeclared_from_dotenv", "undeclared_from_env"} {
			if ok, err := c.Has(undeclared); err != nil || ok {
				t.Fatalf("Has(%q) = %v, %v; want false, nil", undeclared, ok, err)
			}
			if _, err := c.Get(undeclared); !errors.Is(err, config.ErrKeyNotFound) {
				t.Fatalf("Get(%q) error = %v, want ErrKeyNotFound", undeclared, err)
			}
			if _, err := c.GetString(undeclared); !errors.Is(err, config.ErrKeyNotFound) {
				t.Fatalf("GetString(%q) error = %v, want ErrKeyNotFound", undeclared, err)
			}
			var sub map[string]any
			if err := c.UnmarshalKey(undeclared, &sub); !errors.Is(err, config.ErrKeyNotFound) {
				t.Fatalf("UnmarshalKey(%q) error = %v, want ErrKeyNotFound", undeclared, err)
			}
		}

		var all map[string]any
		if err := c.Unmarshal(&all); err != nil {
			t.Fatalf("Unmarshal error = %v", err)
		}
		if _, exists := all["undeclared_from_dotenv"]; exists {
			t.Fatalf("Unmarshal leaked undeclared_from_dotenv: %+v", all)
		}
		if _, exists := all["undeclared_from_env"]; exists {
			t.Fatalf("Unmarshal leaked undeclared_from_env: %+v", all)
		}
	})

	t.Run("DisableAutoEnv ignores process env but keeps explicit .env", func(t *testing.T) {
		c := New(Config{
			ConfigPaths:    []string{dir},
			ConfigName:     "config",
			EnvPrefix:      "APP",
			EnvFile:        envFile,
			DisableAutoEnv: true,
		})
		if err := c.Load(context.Background()); err != nil {
			t.Fatalf("Load error = %v", err)
		}
		defer func() { _ = c.Close(context.Background()) }()

		if got, err := c.GetString("app.name"); err != nil || got != "dotenv-name" {
			t.Fatalf("app.name = %q, %v; want dotenv-name, nil", got, err)
		}
		if got, err := c.GetString("app.env_empty"); err != nil || got != "dotenv-nonempty" {
			t.Fatalf("app.env_empty = %q, %v; want dotenv-nonempty, nil", got, err)
		}
		if got, err := c.GetString("app.dotenv_empty"); err != nil || got != "" {
			t.Fatalf("app.dotenv_empty = %q, %v; want empty string, nil", got, err)
		}
	})
}

func TestConfigWatchRollbackOnStartFailure(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeFileAtomic(t, cfgPath, "app:\n  name: v1\n")

	c := New(Config{
		ConfigPaths: []string{dir},
		ConfigName:  "config",
	})
	if err := c.Load(context.Background()); err != nil {
		t.Fatalf("Load error = %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	impl := c.(*configImpl)
	origFile := impl.resolvedFile
	impl.resolvedFile = ""
	if err := c.Watch(func(*config.ChangeEvent) {}); err == nil {
		t.Fatal("expected Watch error when resolvedFile is empty")
	}
	if impl.watchStarted || impl.watcher != nil || impl.events != nil || impl.eventsCancel != nil || impl.eventsDone != nil || len(impl.handlers) != 0 {
		t.Fatalf("Watch failure left partial state: watchStarted=%v watcher=%v events=%v eventsCancel=%v eventsDone=%v handlers=%d",
			impl.watchStarted, impl.watcher, impl.events, impl.eventsCancel, impl.eventsDone, len(impl.handlers))
	}

	impl.resolvedFile = origFile
	evCh := make(chan *config.ChangeEvent, 1)
	if err := c.Watch(func(ev *config.ChangeEvent) { evCh <- ev }); err != nil {
		t.Fatalf("Watch after rollback failed: %v", err)
	}
	writeFileAtomic(t, cfgPath, "app:\n  name: v2\n")
	ev := waitForEvent(t, evCh, 3*time.Second)
	want := []config.Change{{Key: "app.name", ChangeType: config.ChangeTypeModified}}
	if !reflect.DeepEqual(ev.Changes, want) {
		t.Fatalf("changes = %+v, want %+v", ev.Changes, want)
	}
}

func TestConfigWatchReloadHandlersAndErrorResilience(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	initialYAML := `
app:
  name: v1
  overridden: yaml-v1
  removed: bye
  tags:
    - a
    - b
  meta:
    owner: team-a
`
	writeFileAtomic(t, cfgPath, initialYAML)
	t.Setenv("TESTWATCH_APP_OVERRIDDEN", "env-locked")

	c := New(Config{
		ConfigPaths: []string{dir},
		ConfigName:  "config",
		EnvPrefix:   "TESTWATCH",
	})
	if err := c.Load(context.Background()); err != nil {
		t.Fatalf("Load error = %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// 1. Watch(nil) returns error and does not start watcher.
	if err := c.Watch(nil); err == nil {
		t.Fatal("expected error for Watch(nil), got nil")
	}

	impl := c.(*configImpl)
	if impl.watchStarted {
		t.Fatal("Watch(nil) must not start watcher")
	}

	var mu sync.Mutex
	var order []string
	var slowGate chan struct{}
	var slowEntered chan struct{}
	var seenNameInCallback string
	var seenMetaInCallback map[string]string
	var panicOnce atomic.Bool
	evCh := make(chan *config.ChangeEvent, 8)

	slowGate = make(chan struct{})
	close(slowGate) // open by default
	slowEntered = make(chan struct{}, 4)

	// Handler 1: records order, reads new snapshot inside callback (no deadlock), optionally blocks/panics.
	if err := c.Watch(func(ev *config.ChangeEvent) {
		mu.Lock()
		order = append(order, "h1")
		gate := slowGate
		mu.Unlock()

		select {
		case <-gate:
		default:
			select {
			case slowEntered <- struct{}{}:
			default:
			}
			<-gate
		}

		name, err := c.GetString("app.name")
		if err == nil {
			var meta map[string]string
			if uErr := c.UnmarshalKey("app.meta", &meta); uErr == nil {
				mu.Lock()
				seenNameInCallback = name
				seenMetaInCallback = meta
				mu.Unlock()
			}
		}

		if panicOnce.CompareAndSwap(true, false) {
			panic("boom in watch handler")
		}
	}); err != nil {
		t.Fatalf("Watch h1 error = %v", err)
	}
	firstWatcher := impl.watcher

	// Handler 2: verifies single watcher, registration order, and isolation from h1 panic/slowness.
	if err := c.Watch(func(ev *config.ChangeEvent) {
		mu.Lock()
		order = append(order, "h2")
		mu.Unlock()
		evCh <- ev
	}); err != nil {
		t.Fatalf("Watch h2 error = %v", err)
	}
	if impl.watcher != firstWatcher {
		t.Fatal("expected second Watch to reuse the single watcher")
	}

	// 2. Modify scalar, slice, map, add key, delete key -> sorted ChangeEvent with only Key and ChangeType.
	updatedYAML := `
app:
  name: v2
  overridden: yaml-v1
  added: hello
  tags:
    - a
    - c
  meta:
    owner: team-b
`
	writeFileAtomic(t, cfgPath, updatedYAML)
	ev := waitForEvent(t, evCh, 3*time.Second)

	wantChanges := []config.Change{
		{Key: "app.added", ChangeType: config.ChangeTypeAdded},
		{Key: "app.meta.owner", ChangeType: config.ChangeTypeModified},
		{Key: "app.name", ChangeType: config.ChangeTypeModified},
		{Key: "app.removed", ChangeType: config.ChangeTypeDeleted},
		{Key: "app.tags", ChangeType: config.ChangeTypeModified},
	}
	if !reflect.DeepEqual(ev.Changes, wantChanges) {
		t.Fatalf("changes = %+v, want %+v", ev.Changes, wantChanges)
	}

	// Ensure Change struct carries only Key and ChangeType.
	if typ := reflect.TypeOf(config.Change{}); typ.NumField() != 2 {
		t.Fatalf("config.Change field count = %d, want 2", typ.NumField())
	}

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	gotName := seenNameInCallback
	gotMeta := seenMetaInCallback
	order = nil
	mu.Unlock()

	if !reflect.DeepEqual(gotOrder, []string{"h1", "h2"}) {
		t.Fatalf("handler execution order = %v, want [h1 h2]", gotOrder)
	}
	if gotName != "v2" {
		t.Fatalf("GetString inside callback = %q, want v2", gotName)
	}
	if !reflect.DeepEqual(gotMeta, map[string]string{"owner": "team-b"}) {
		t.Fatalf("UnmarshalKey inside callback = %+v, want owner=team-b", gotMeta)
	}

	// 3. Broken YAML retains old snapshot and emits no event; restoring valid YAML resumes reload.
	writeFileAtomic(t, cfgPath, "app: [invalid: yaml")
	assertNoEvent(t, evCh, 250*time.Millisecond)
	if got, err := c.GetString("app.name"); err != nil || got != "v2" {
		t.Fatalf("after broken YAML app.name = %q, %v; want v2, nil", got, err)
	}

	// 4. Saving identical content or modifying only an env-overridden key produces no false event.
	writeFileAtomic(t, cfgPath, updatedYAML)
	assertNoEvent(t, evCh, 250*time.Millisecond)

	onlyOverriddenYAML := `
app:
  name: v2
  overridden: yaml-v999
  added: hello
  tags:
    - a
    - c
  meta:
    owner: team-b
`
	writeFileAtomic(t, cfgPath, onlyOverriddenYAML)
	assertNoEvent(t, evCh, 250*time.Millisecond)
	if got, err := c.GetString("app.overridden"); err != nil || got != "env-locked" {
		t.Fatalf("app.overridden = %q, %v; want env-locked, nil", got, err)
	}

	// 5. Panic isolation + slow handler does not block snapshot updates or reads.
	panicOnce.Store(true)
	gate := make(chan struct{})
	mu.Lock()
	slowGate = gate
	mu.Unlock()

	writeFileAtomic(t, cfgPath, `
app:
  name: v3
  overridden: yaml-v999
  added: hello
  tags:
    - a
    - c
  meta:
    owner: team-b
`)

	select {
	case <-slowEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow handler to start")
	}

	// Even while h1 is blocked, a subsequent reload updates snapshot and reads succeed immediately.
	writeFileAtomic(t, cfgPath, `
app:
  name: v4
  overridden: yaml-v999
  added: hello
  tags:
    - a
    - c
  meta:
    owner: team-b
`)
	deadline := time.Now().Add(3 * time.Second)
	for {
		got, err := c.GetString("app.name")
		if err != nil {
			t.Fatalf("GetString during slow handler error = %v", err)
		}
		if got == "v4" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("snapshot did not advance to v4 while h1 was blocked; last=%q", got)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Release slow handler; h1 will panic on v3, h2 must still receive v3 and v4 in order.
	close(gate)

	ev3 := waitForEvent(t, evCh, 3*time.Second)
	if want := []config.Change{{Key: "app.name", ChangeType: config.ChangeTypeModified}}; !reflect.DeepEqual(ev3.Changes, want) {
		t.Fatalf("event v3 changes = %+v, want %+v", ev3.Changes, want)
	}
	ev4 := waitForEvent(t, evCh, 3*time.Second)
	if want := []config.Change{{Key: "app.name", ChangeType: config.ChangeTypeModified}}; !reflect.DeepEqual(ev4.Changes, want) {
		t.Fatalf("event v4 changes = %+v, want %+v", ev4.Changes, want)
	}
	if impl.events.panics.Load() != 1 {
		t.Fatalf("recorded handler panics = %d, want 1", impl.events.panics.Load())
	}
}

func TestConfigCloseTimeoutWithBlockedHandlerDoesNotBlockReads(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeFileAtomic(t, cfgPath, `
app:
  name: stable
  port: 8080
`)

	c := New(Config{
		ConfigPaths: []string{dir},
		ConfigName:  "config",
	})
	if err := c.Load(context.Background()); err != nil {
		t.Fatalf("Load error = %v", err)
	}

	impl := c.(*configImpl)
	entered := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()

	if err := c.Watch(func(*config.ChangeEvent) {
		close(entered)
		<-release
	}); err != nil {
		t.Fatalf("Watch error = %v", err)
	}
	watcherDone := impl.watcher.done
	eventsDone := impl.eventsDone

	writeFileAtomic(t, cfgPath, `
app:
  name: updated
  port: 9090
`)

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for handler to enter blocked state")
	}

	// Start Close with 50ms timeout while handler is blocked.
	closeDone := make(chan error, 1)
	closeCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	go func() {
		closeDone <- c.Close(closeCtx)
	}()

	// Keep concurrent reads looping until closeDone fires so reads actively run while Close is blocked.
	stopReads := make(chan struct{})
	var stopOnce sync.Once
	stopReaders := func() {
		stopOnce.Do(func() {
			close(stopReads)
		})
	}
	defer stopReaders()

	var wg sync.WaitGroup
	readErrCh := make(chan error, 4)
	var readCount atomic.Int64
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReads:
					return
				default:
				}
				name, err := c.GetString("app.name")
				if err != nil {
					readErrCh <- fmt.Errorf("GetString: %w", err)
					return
				}
				if name != "updated" {
					readErrCh <- fmt.Errorf("GetString = %q, want updated", name)
					return
				}
				var payload struct {
					App struct {
						Name string `mapstructure:"name"`
						Port int    `mapstructure:"port"`
					} `mapstructure:"app"`
				}
				if err := c.Unmarshal(&payload); err != nil {
					readErrCh <- fmt.Errorf("Unmarshal: %w", err)
					return
				}
				if payload.App.Name != "updated" || payload.App.Port != 9090 {
					readErrCh <- fmt.Errorf("Unmarshal = %+v, want updated/9090", payload.App)
					return
				}
				readCount.Add(1)
			}
		}()
	}

	readsDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(readsDone)
	}()

	select {
	case err := <-closeDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			stopReaders()
			t.Fatalf("first Close error = %v, want %v", err, context.DeadlineExceeded)
		}
	case <-time.After(2 * time.Second):
		stopReaders()
		t.Fatal("first Close did not honor timeout")
	}
	stopReaders()

	select {
	case <-readsDone:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent reads blocked during Close timeout")
	}
	close(readErrCh)
	for err := range readErrCh {
		t.Fatalf("concurrent read failed: %v", err)
	}
	if readCount.Load() == 0 {
		t.Fatal("expected concurrent reads to complete while Close was blocked")
	}

	// Watcher must already have exited cleanly even though the slow handler is still blocked.
	assertClosed(t, watcherDone, "watcher.done", 2*time.Second)

	// Retrying Close while the handler is still blocked must keep waiting and return DeadlineExceeded.
	retryCtx, retryCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer retryCancel()
	if err := c.Close(retryCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Close while handler blocked error = %v, want %v", err, context.DeadlineExceeded)
	}

	// Releasing the blocked handler allows a subsequent Close to complete cleanly.
	released = true
	close(release)
	finalCtx, finalCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer finalCancel()
	if err := c.Close(finalCtx); err != nil {
		t.Fatalf("final Close after handler release error = %v, want nil", err)
	}
	assertClosed(t, watcherDone, "watcher.done", 2*time.Second)
	assertClosed(t, eventsDone, "eventsDone", 2*time.Second)
}

func TestConfigConcurrentReadsAndHotReloadRaceFree(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	formatConfig := func(v int) string {
		return fmt.Sprintf("app:\n  name: v%d\n  version: %d\n  enabled: %t\n  ratio: %d.5\n", v, v, v%2 == 0, v)
	}

	writeFileAtomic(t, cfgPath, formatConfig(0))

	c := New(Config{
		ConfigPaths: []string{dir},
		ConfigName:  "config",
	})
	if err := c.Load(context.Background()); err != nil {
		t.Fatalf("Load error = %v", err)
	}

	impl := c.(*configImpl)
	var eventCount atomic.Int64
	if err := c.Watch(func(ev *config.ChangeEvent) {
		eventCount.Add(1)
		_, _ = c.GetInt("app.version")
		var out map[string]any
		_ = c.Unmarshal(&out)
	}); err != nil {
		t.Fatalf("Watch error = %v", err)
	}

	watcherDone := impl.watcher.done
	eventsDone := impl.eventsDone

	stopReaders := make(chan struct{})
	errCh := make(chan error, 8)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				if ok, err := c.Has("app.name"); err != nil || !ok {
					errCh <- fmt.Errorf("Has = %v, %v", ok, err)
					return
				}
				if _, err := c.Get("app.name"); err != nil {
					errCh <- fmt.Errorf("Get: %w", err)
					return
				}
				if _, err := c.GetString("app.name"); err != nil {
					errCh <- fmt.Errorf("GetString: %w", err)
					return
				}
				if _, err := c.GetInt("app.version"); err != nil {
					errCh <- fmt.Errorf("GetInt: %w", err)
					return
				}
				if _, err := c.GetBool("app.enabled"); err != nil {
					errCh <- fmt.Errorf("GetBool: %w", err)
					return
				}
				if _, err := c.GetFloat64("app.ratio"); err != nil {
					errCh <- fmt.Errorf("GetFloat64: %w", err)
					return
				}
				var full map[string]any
				if err := c.Unmarshal(&full); err != nil {
					errCh <- fmt.Errorf("Unmarshal: %w", err)
					return
				}
				var app map[string]any
				if err := c.UnmarshalKey("app", &app); err != nil {
					errCh <- fmt.Errorf("UnmarshalKey: %w", err)
					return
				}
			}
		}()
	}

	const updates = 12
	for i := 1; i <= updates; i++ {
		writeFileAtomic(t, cfgPath, formatConfig(i))
		time.Sleep(20 * time.Millisecond)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		v, err := c.GetInt("app.version")
		if err != nil {
			close(stopReaders)
			wg.Wait()
			t.Fatalf("GetInt(app.version) error = %v", err)
		}
		if v == updates && eventCount.Load() > 0 {
			break
		}
		if time.Now().After(deadline) {
			close(stopReaders)
			wg.Wait()
			t.Fatalf("timed out waiting for version=%d (got %d, events=%d)", updates, v, eventCount.Load())
		}
		time.Sleep(15 * time.Millisecond)
	}

	close(stopReaders)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent reader error: %v", err)
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.Close(closeCtx); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	assertClosed(t, watcherDone, "watcher.done", 2*time.Second)
	assertClosed(t, eventsDone, "eventsDone", 2*time.Second)
}
