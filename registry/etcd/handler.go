package etcd

import (
	"context"
	"sync"

	"github.com/CXeon/tiles/registry"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type handler struct {
	conf  Config
	cli   *clientv3.Client
	cache *endpointCache

	registrationMu sync.Mutex
	registration   *registrationState
	nextGeneration uint64
	closed         bool
	newInstanceID  instanceIDGenerator
	newLease       leaseFactory

	// 内部管理的 context，用于控制 生命周期
	cancelFuncWatch context.CancelFunc
}

func (h *handler) createLoadBalancer() registry.LoadBalancer {
	switch h.conf.LoadBalancerStrategy {
	case 1:
		return registry.NewRandomBalancer()
	case 2:
		return registry.NewWeightedRandomBalancer()
	default:
		return registry.NewRoundRobinBalancer()
	}
}
