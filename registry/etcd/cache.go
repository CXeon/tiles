package etcd

import (
	"sync"

	"github.com/CXeon/tiles/registry"
)

type scopeKey struct {
	Company string
	Project string
}

func scopeKeyFor(scope registry.DiscoveryScope) scopeKey {
	return scopeKey{Company: scope.Company, Project: scope.Project}
}

type discoveryCheckpoint struct {
	watchStartRevision int64
}

type endpointCache struct {
	mu              sync.RWMutex
	generation      uint64
	instances       map[serviceKey]map[string]registry.Endpoint
	loadBalancers   map[serviceKey]registry.LoadBalancer
	checkpoints     map[scopeKey]discoveryCheckpoint
	newLoadBalancer func() registry.LoadBalancer
}

func newEndpointCache(factory func() registry.LoadBalancer) *endpointCache {
	return &endpointCache{
		instances:       make(map[serviceKey]map[string]registry.Endpoint),
		loadBalancers:   make(map[serviceKey]registry.LoadBalancer),
		checkpoints:     make(map[scopeKey]discoveryCheckpoint),
		newLoadBalancer: factory,
	}
}

func (c *endpointCache) reset(generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation = generation
	c.instances = make(map[serviceKey]map[string]registry.Endpoint)
	c.loadBalancers = make(map[serviceKey]registry.LoadBalancer)
	c.checkpoints = make(map[scopeKey]discoveryCheckpoint)
}

func cloneEndpoint(endpoint registry.Endpoint) registry.Endpoint {
	cloned := endpoint
	if endpoint.Extra != nil {
		cloned.Extra = make(map[string]string, len(endpoint.Extra))
		for key, value := range endpoint.Extra {
			cloned.Extra[key] = value
		}
	}
	return cloned
}

func (c *endpointCache) ensureLoadBalancerLocked(service serviceKey) registry.LoadBalancer {
	loadBalancer := c.loadBalancers[service]
	if loadBalancer == nil {
		loadBalancer = c.newLoadBalancer()
		c.loadBalancers[service] = loadBalancer
	}
	return loadBalancer
}

func (c *endpointCache) upsert(
	generation uint64,
	service serviceKey,
	instanceKey string,
	endpoint registry.Endpoint,
) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	if c.instances[service] == nil {
		c.instances[service] = make(map[string]registry.Endpoint)
	}
	c.instances[service][instanceKey] = cloneEndpoint(endpoint)
	c.ensureLoadBalancerLocked(service)
}

func (c *endpointCache) delete(generation uint64, service serviceKey, instanceKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	delete(c.instances[service], instanceKey)
	if len(c.instances[service]) == 0 {
		delete(c.instances, service)
		delete(c.loadBalancers, service)
	}
}

func scopeMembership(scopes []registry.DiscoveryScope) map[scopeKey]struct{} {
	membership := make(map[scopeKey]struct{}, len(scopes))
	for _, scope := range scopes {
		membership[scopeKeyFor(scope)] = struct{}{}
	}
	return membership
}

func (c *endpointCache) replaceAndSnapshot(
	generation uint64,
	scopes []registry.DiscoveryScope,
	fresh map[serviceKey]map[string]registry.Endpoint,
	freshCheckpoints map[scopeKey]discoveryCheckpoint,
) (registry.CompanyRegistry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return nil, false
	}

	queried := scopeMembership(scopes)
	for service := range c.instances {
		key := scopeKey{Company: service.Company, Project: service.Project}
		if _, ok := queried[key]; ok {
			delete(c.instances, service)
			if _, remains := fresh[service]; !remains {
				delete(c.loadBalancers, service)
			}
		}
	}
	for service, instances := range fresh {
		copied := make(map[string]registry.Endpoint, len(instances))
		for instanceKey, endpoint := range instances {
			copied[instanceKey] = cloneEndpoint(endpoint)
		}
		c.instances[service] = copied
		c.ensureLoadBalancerLocked(service)
	}
	for key := range queried {
		c.checkpoints[key] = freshCheckpoints[key]
	}
	return c.snapshotLocked(queried), true
}

func (c *endpointCache) watchStartRevisions(
	generation uint64,
	scopes []registry.DiscoveryScope,
) (map[scopeKey]int64, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if generation != c.generation {
		return nil, registry.ErrNotRegistered
	}

	revisions := make(map[scopeKey]int64, len(scopes))
	for _, scope := range scopes {
		key := scopeKeyFor(scope)
		checkpoint, ok := c.checkpoints[key]
		if !ok {
			return nil, registry.ErrDiscoveryRequired
		}
		revisions[key] = checkpoint.watchStartRevision
	}
	return revisions, nil
}

func (c *endpointCache) snapshot(
	generation uint64,
	scopes []registry.DiscoveryScope,
) (registry.CompanyRegistry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if generation != c.generation {
		return nil, false
	}
	return c.snapshotLocked(scopeMembership(scopes)), true
}

func (c *endpointCache) snapshotLocked(queried map[scopeKey]struct{}) registry.CompanyRegistry {
	result := make(registry.CompanyRegistry)
	for service, instances := range c.instances {
		key := scopeKey{Company: service.Company, Project: service.Project}
		if _, ok := queried[key]; !ok {
			continue
		}
		if result[service.Company] == nil {
			result[service.Company] = make(registry.ProjectRegistry)
		}
		if result[service.Company][service.Project] == nil {
			result[service.Company][service.Project] = make(registry.ServiceRegistry)
		}
		endpoints := make([]registry.Endpoint, 0, len(instances))
		for _, endpoint := range instances {
			endpoints = append(endpoints, cloneEndpoint(endpoint))
		}
		result[service.Company][service.Project][service.Service] = registry.EndpointsWithLoadBalancer{
			Endpoints:    endpoints,
			LoadBalancer: c.loadBalancers[service],
		}
	}
	return result
}

func (c *endpointCache) endpointsFor(
	generation uint64,
	service serviceKey,
) ([]registry.Endpoint, registry.LoadBalancer) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if generation != c.generation {
		return nil, nil
	}
	instances := c.instances[service]
	endpoints := make([]registry.Endpoint, 0, len(instances))
	for _, endpoint := range instances {
		endpoints = append(endpoints, cloneEndpoint(endpoint))
	}
	return endpoints, c.loadBalancers[service]
}
