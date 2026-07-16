package etcd

import (
	"context"
	"errors"
	"sync"

	"github.com/CXeon/tiles/registry"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type handler struct {
	conf            Config
	cli             *clientv3.Client
	currentEndpoint *registry.Endpoint // 当前服务身份信息，用于默认隔离上下文
	endpoints       registry.CompanyRegistry
	lock            sync.RWMutex // 保护endpoints
	cache           *endpointCache

	registrationMu sync.Mutex
	registration   *registrationState
	closed         bool
	newInstanceID  instanceIDGenerator
	newLease       leaseFactory

	loadBalancer registry.LoadBalancer

	// 内部管理的 context，用于控制 生命周期
	cancelFuncWatch context.CancelFunc
}

func (h *handler) getService(ctx context.Context, service string, option ...registry.GetServiceOption) (registry.Endpoint, error) {
	// 1. 检查 currentEndpoint 是否存在
	if h.currentEndpoint == nil {
		return registry.Endpoint{}, registry.ErrCurrentEndpointNil
	}

	// 2. 构建默认 opt（Company + Project 默认为当前实例的）
	opt := registry.GetServiceOpt{
		Company: h.currentEndpoint.Company,
		Project: h.currentEndpoint.Project,
	}

	// 3. 应用用户传入的 option
	for _, o := range option {
		o(&opt)
	}

	// 4. 校验：Company 和 Project 不能为空
	if opt.Company == "" || opt.Project == "" {
		return registry.Endpoint{}, registry.ErrEmptyCompanyOrProject
	}

	// 5. 从缓存的 endpoints 中查询
	h.lock.RLock()
	defer h.lock.RUnlock()

	if h.endpoints[opt.Company] == nil {
		return registry.Endpoint{}, registry.ErrServiceNotFound
	}

	if h.endpoints[opt.Company][opt.Project] == nil {
		return registry.Endpoint{}, registry.ErrServiceNotFound
	}

	instances := h.endpoints[opt.Company][opt.Project][service]
	if len(instances.Endpoints) == 0 {
		return registry.Endpoint{}, registry.ErrServiceNotFound
	}

	// 6. 负载均衡
	result := instances.LoadBalancer.Select(instances.Endpoints)
	if result == nil {
		return registry.Endpoint{}, errors.New("no available endpoint")
	}
	return *result, nil
}
