// Package etcd implements the config.Config interface on top of the etcd
// configuration center: immutable release snapshots, a local last-known-good
// cache and live watching.
package etcd

import (
	"crypto/tls"
	"errors"
	"fmt"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/CXeon/tiles/internal/configdist"
)

// ErrDecodeConfig reports a failure to decode configuration into a caller
// supplied target. It deliberately wraps no underlying conversion error,
// because those may embed configuration values in their message.
var ErrDecodeConfig = errors.New("decode configuration into target failed")

// Defaults applied by Config.normalize for zero-valued fields.
const (
	defaultDialTimeout    = 5 * time.Second
	defaultRequestTimeout = 5 * time.Second
	defaultRetryMin       = 1 * time.Second
	defaultRetryMax       = 30 * time.Second
)

// Config 是 etcd 配置中心客户端的参数。
type Config struct {
	Endpoints      []string
	Username       string
	Password       string
	TLS            *tls.Config
	DialTimeout    time.Duration
	RequestTimeout time.Duration
	RetryMin       time.Duration
	RetryMax       time.Duration
	CachePath      string
	Scope          config.Scope
}

// Status 报告客户端当前的配置状态。
type Status struct {
	ReleaseID          string
	Stale              bool
	LastSuccessfulSync time.Time
}

// normalize fills the documented defaults and validates the result: at least
// one endpoint, a fully populated scope (color defaults to "clear" and
// namespace to "application"), a non-empty cache path, positive timeouts and
// RetryMin <= RetryMax. The caller's TLS config is cloned so later mutation
// cannot affect the client.
func (c Config) normalize() (Config, error) {
	if len(c.Endpoints) == 0 {
		return Config{}, errors.New("etcd config: at least one endpoint is required")
	}
	normalizedScope, err := configdist.RuntimeScope{
		ProjectScope: configdist.ProjectScope{
			Env:     c.Scope.Env,
			Cluster: c.Scope.Cluster,
			Company: c.Scope.Company,
			Project: c.Scope.Project,
		},
		Service:   c.Scope.Service,
		Color:     c.Scope.Color,
		Namespace: c.Scope.Namespace,
	}.Normalize()
	if err != nil {
		return Config{}, fmt.Errorf("etcd config: %w", err)
	}
	c.Scope = config.Scope{
		Env:       normalizedScope.Env,
		Cluster:   normalizedScope.Cluster,
		Company:   normalizedScope.Company,
		Project:   normalizedScope.Project,
		Service:   normalizedScope.Service,
		Color:     normalizedScope.Color,
		Namespace: normalizedScope.Namespace,
	}
	if c.CachePath == "" {
		return Config{}, errors.New("etcd config: cache path is required")
	}
	for _, timeout := range []struct {
		name     string
		value    *time.Duration
		fallback time.Duration
	}{
		{"dial timeout", &c.DialTimeout, defaultDialTimeout},
		{"request timeout", &c.RequestTimeout, defaultRequestTimeout},
		{"retry min", &c.RetryMin, defaultRetryMin},
		{"retry max", &c.RetryMax, defaultRetryMax},
	} {
		switch {
		case *timeout.value == 0:
			*timeout.value = timeout.fallback
		case *timeout.value < 0:
			return Config{}, fmt.Errorf("etcd config: %s must be positive", timeout.name)
		}
	}
	if c.RetryMin > c.RetryMax {
		return Config{}, errors.New("etcd config: retry min must not exceed retry max")
	}
	c.TLS = c.TLS.Clone()
	return c, nil
}
