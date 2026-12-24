package viper

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/CXeon/tiles/config"
)

// ErrDecodeConfig 在 Unmarshal 或 UnmarshalKey 将配置解码到目标结构体失败时返回，
// 不透传底层解码器的配置明文值。
var ErrDecodeConfig = errors.New("viper config: decode configuration into target failed")

// Config 是 Viper 实现的配置参数。
type Config struct {
	// ConfigPaths 是配置文件搜索路径，默认为 ["."]。
	ConfigPaths []string
	// ConfigName 是配置文件名（不含扩展名，必填），如 "config"。
	ConfigName string
	// ConfigType 是文件类型："yaml"、"json"、"toml"、"env" 等，默认 "yaml"。
	ConfigType string
	// EnvPrefix 是环境变量前缀，如 "APP" -> APP_DATABASE_HOST。
	EnvPrefix string
	// DisableAutoEnv 为 true 时禁用进程环境变量自动覆盖。
	// 默认 false，即默认用进程环境变量覆盖主配置文件中已声明的对应 key。
	DisableAutoEnv bool
	// EnvFile 是显式指定的 .env 文件路径，仅用于覆盖主配置文件中已声明的对应 key。
	// 空字符串表示不加载任何 .env 文件；非空路径不存在或解析失败时 Load 返回错误。
	// .env 内容仅作用于当前实例，不会写入全局进程环境变量。
	EnvFile string
}

var _ config.Config = (*configImpl)(nil)

type configImpl struct {
	cfg Config

	mu           sync.RWMutex
	loaded       bool
	closed       bool
	snapshot     *snapshot
	env          *envResolver
	resolvedFile string
	handlers     []config.ChangeHandler
	watchStarted bool
	watcher      *fileWatcher
	events       *eventQueue
	eventsCancel context.CancelFunc
	eventsDone   chan struct{}
	debounce     time.Duration
}

// New 创建一个基于 Viper 的配置实例。
// 构造时深拷贝 ConfigPaths，并为未指定的 ConfigPaths/ConfigType 填入默认值。
func New(cfg Config) config.Config {
	cfgCopy := cfg
	if len(cfg.ConfigPaths) == 0 {
		cfgCopy.ConfigPaths = []string{"."}
	} else {
		cfgCopy.ConfigPaths = slices.Clone(cfg.ConfigPaths)
	}
	if cfgCopy.ConfigType == "" {
		cfgCopy.ConfigType = "yaml"
	}
	return &configImpl{
		cfg:      cfgCopy,
		debounce: defaultWatchDebounce,
	}
}

func (c *configImpl) Load(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	c.mu.RLock()
	closed := c.closed
	loaded := c.loaded
	c.mu.RUnlock()
	if closed {
		return config.ErrClientClosed
	}
	if loaded {
		return nil
	}

	if c.cfg.ConfigName == "" {
		return errors.New("viper config: ConfigName is required")
	}

	envFileData, err := loadEnvFile(c.cfg.EnvFile)
	if err != nil {
		return err
	}

	snap, resolvedFile, err := loadFileSnapshot(c.cfg)
	if err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	env := newEnvResolver(c.cfg.EnvPrefix, c.cfg.DisableAutoEnv, envFileData)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return config.ErrClientClosed
	}
	if c.loaded {
		return nil
	}

	c.snapshot = snap
	c.env = env
	c.resolvedFile = resolvedFile
	c.loaded = true
	return nil
}

func (c *configImpl) currentState() (*snapshot, *envResolver, error) {
	c.mu.RLock()
	snap := c.snapshot
	env := c.env
	c.mu.RUnlock()
	if snap == nil {
		return nil, nil, config.ErrNotLoaded
	}
	return snap, env, nil
}

func (c *configImpl) Has(key string) (bool, error) {
	snap, _, err := c.currentState()
	if err != nil {
		return false, err
	}
	return snap.has(key), nil
}

func (c *configImpl) Get(key string) (any, error) {
	snap, env, err := c.currentState()
	if err != nil {
		return nil, err
	}
	return snap.get(key, env)
}

func (c *configImpl) GetString(key string) (string, error) {
	snap, env, err := c.currentState()
	if err != nil {
		return "", err
	}
	return snap.getString(key, env)
}

func (c *configImpl) GetInt(key string) (int, error) {
	snap, env, err := c.currentState()
	if err != nil {
		return 0, err
	}
	return snap.getInt(key, env)
}

func (c *configImpl) GetBool(key string) (bool, error) {
	snap, env, err := c.currentState()
	if err != nil {
		return false, err
	}
	return snap.getBool(key, env)
}

func (c *configImpl) GetFloat64(key string) (float64, error) {
	snap, env, err := c.currentState()
	if err != nil {
		return 0, err
	}
	return snap.getFloat64(key, env)
}

func (c *configImpl) Unmarshal(v any) error {
	snap, env, err := c.currentState()
	if err != nil {
		return err
	}
	return snap.unmarshal(v, env)
}

func (c *configImpl) UnmarshalKey(key string, v any) error {
	snap, env, err := c.currentState()
	if err != nil {
		return err
	}
	return snap.unmarshalKey(key, v, env)
}

func (c *configImpl) Watch(handler config.ChangeHandler) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return config.ErrClientClosed
	}
	if handler == nil {
		return errors.New("viper config: watch handler must not be nil")
	}
	if !c.loaded {
		return config.ErrNotLoaded
	}

	if !c.watchStarted {
		watcher, err := startFileWatcher(c.resolvedFile, c.debounce, c.reload)
		if err != nil {
			return err
		}
		evQueue := newEventQueue()
		evCtx, evCancel := context.WithCancel(context.Background())
		evDone := make(chan struct{})

		c.watcher = watcher
		c.events = evQueue
		c.eventsCancel = evCancel
		c.eventsDone = evDone
		c.watchStarted = true
		go evQueue.run(evCtx, evDone)
	}

	c.handlers = append(c.handlers, handler)
	return nil
}

func (c *configImpl) reload() {
	c.mu.RLock()
	if c.closed || !c.loaded {
		c.mu.RUnlock()
		return
	}
	resolvedFile := c.resolvedFile
	configType := c.cfg.ConfigType
	env := c.env
	c.mu.RUnlock()

	nextSnap, err := loadFileSnapshotAt(resolvedFile, configType)
	if err != nil {
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	event := diffSnapshots(c.snapshot, nextSnap, env)
	c.snapshot = nextSnap
	var events *eventQueue
	var handlers []config.ChangeHandler
	if event != nil && len(event.Changes) > 0 && len(c.handlers) > 0 && c.events != nil {
		events = c.events
		handlers = slices.Clone(c.handlers)
	}
	c.mu.Unlock()

	if events != nil {
		events.enqueue(queuedEvent{
			event:    event,
			handlers: handlers,
		})
	}
}

func (c *configImpl) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.handlers = nil
		if c.events != nil {
			c.events.close()
			c.events = nil
		}
		if c.eventsCancel != nil {
			c.eventsCancel()
			c.eventsCancel = nil
		}
	}
	watcher := c.watcher
	eventsDone := c.eventsDone
	c.mu.Unlock()

	var stopErr error
	if watcher != nil {
		if err := watcher.stop(ctx); err != nil {
			stopErr = err
		} else {
			c.mu.Lock()
			if c.watcher == watcher {
				c.watcher = nil
			}
			c.mu.Unlock()
		}
	}

	if eventsDone != nil {
		select {
		case <-eventsDone:
			c.mu.Lock()
			if c.eventsDone == eventsDone {
				c.eventsDone = nil
			}
			c.mu.Unlock()
		default:
			select {
			case <-eventsDone:
				c.mu.Lock()
				if c.eventsDone == eventsDone {
					c.eventsDone = nil
				}
				c.mu.Unlock()
			case <-ctx.Done():
				if stopErr == nil {
					stopErr = ctx.Err()
				}
			}
		}
	}

	return stopErr
}
