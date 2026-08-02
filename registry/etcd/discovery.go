package etcd

import (
	"context"

	"github.com/CXeon/tiles/registry"
	"github.com/bytedance/sonic"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func normalizeScopes(current registry.Endpoint, additional []registry.DiscoveryScope) ([]registry.DiscoveryScope, error) {
	scopes := make([]registry.DiscoveryScope, 0, len(additional)+1)
	seen := make(map[[2]string]struct{}, len(additional)+1)
	appendScope := func(scope registry.DiscoveryScope) {
		key := [2]string{scope.Company, scope.Project}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		scopes = append(scopes, scope)
	}
	appendScope(registry.DiscoveryScope{Company: current.Company, Project: current.Project})
	for _, scope := range additional {
		if scope.Company == "" || scope.Project == "" {
			return nil, registry.ErrInvalidDiscoveryScope
		}
		appendScope(scope)
	}
	return scopes, nil
}

func (h *handler) registeredEndpoint() (registry.Endpoint, uint64, error) {
	h.registrationMu.Lock()
	defer h.registrationMu.Unlock()
	return h.registeredEndpointLocked()
}

func (h *handler) registeredEndpointLocked() (registry.Endpoint, uint64, error) {
	if h.closed {
		return registry.Endpoint{}, 0, registry.ErrClientClosed
	}
	if h.registration == nil {
		return registry.Endpoint{}, 0, registry.ErrNotRegistered
	}
	return cloneEndpoint(h.registration.endpoint), h.registration.generation, nil
}

func (h *handler) discover(ctx context.Context, additional []registry.DiscoveryScope) (registry.CompanyRegistry, error) {
	current, generation, err := h.registeredEndpoint()
	if err != nil {
		return nil, err
	}
	scopes, err := normalizeScopes(current, additional)
	if err != nil {
		return nil, err
	}

	fresh := make(map[serviceKey]map[string]registry.Endpoint)
	freshCheckpoints := make(map[scopeKey]discoveryCheckpoint, len(scopes))
	for _, scope := range scopes {
		prefix, err := buildProjectPrefix(current, scope)
		if err != nil {
			return nil, err
		}
		response, err := h.cli.Get(ctx, prefix, clientv3.WithPrefix())
		if err != nil {
			return nil, err
		}
		for _, kv := range response.Kvs {
			service, _, err := parseInstanceKey(string(kv.Key))
			if err != nil {
				return nil, err
			}
			var endpoint registry.Endpoint
			if err := sonic.Unmarshal(kv.Value, &endpoint); err != nil {
				return nil, err
			}
			if fresh[service] == nil {
				fresh[service] = make(map[string]registry.Endpoint)
			}
			fresh[service][string(kv.Key)] = endpoint
		}
		freshCheckpoints[scopeKeyFor(scope)] = discoveryCheckpoint{
			watchStartRevision: response.Header.Revision + 1,
		}
	}
	snapshot, currentGeneration := h.cache.replaceAndSnapshot(
		generation,
		scopes,
		fresh,
		freshCheckpoints,
	)
	if !currentGeneration {
		return nil, registry.ErrNotRegistered
	}
	return snapshot, nil
}

func (h *handler) applyWatchEvent(generation uint64, event *clientv3.Event) error {
	service, _, err := parseInstanceKey(string(event.Kv.Key))
	if err != nil {
		return err
	}
	switch event.Type {
	case clientv3.EventTypePut:
		var endpoint registry.Endpoint
		if err := sonic.Unmarshal(event.Kv.Value, &endpoint); err != nil {
			return err
		}
		h.cache.upsert(generation, service, string(event.Kv.Key), endpoint)
	case clientv3.EventTypeDelete:
		h.cache.delete(generation, service, string(event.Kv.Key))
	}
	return nil
}

type watchTarget struct {
	prefix             string
	watchStartRevision int64
}

func (h *handler) watch(ctx context.Context, additional []registry.DiscoveryScope) error {
	h.registrationMu.Lock()
	defer h.registrationMu.Unlock()

	current, generation, err := h.registeredEndpointLocked()
	if err != nil {
		return err
	}
	scopes, err := normalizeScopes(current, additional)
	if err != nil {
		return err
	}
	revisions, err := h.cache.watchStartRevisions(generation, scopes)
	if err != nil {
		return err
	}

	targets := make([]watchTarget, 0, len(scopes))
	for _, scope := range scopes {
		prefix, err := buildProjectPrefix(current, scope)
		if err != nil {
			return err
		}
		targets = append(targets, watchTarget{
			prefix:             prefix,
			watchStartRevision: revisions[scopeKeyFor(scope)],
		})
	}

	watchContext, cancel := context.WithCancel(context.Background())
	h.cancelFuncWatch = cancel
	for _, target := range targets {
		go h.watchPrefix(
			watchContext,
			generation,
			target.prefix,
			target.watchStartRevision,
		)
	}
	return nil
}

func (h *handler) watchPrefix(
	ctx context.Context,
	generation uint64,
	prefix string,
	watchStartRevision int64,
) {
	responses := h.cli.Watch(
		ctx,
		prefix,
		clientv3.WithPrefix(),
		clientv3.WithRev(watchStartRevision),
	)
	for response := range responses {
		if response.Err() != nil {
			return
		}
		for _, event := range response.Events {
			if err := h.applyWatchEvent(generation, event); err != nil {
				return
			}
		}
	}
}

func normalizeServiceTarget(current registry.Endpoint, target registry.ServiceTarget) (serviceKey, error) {
	if target.Service == "" {
		return serviceKey{}, registry.ErrInvalidServiceTarget
	}
	if target.Company == "" && target.Project == "" {
		return serviceKey{Company: current.Company, Project: current.Project, Service: target.Service}, nil
	}
	if target.Company == "" || target.Project == "" {
		return serviceKey{}, registry.ErrInvalidServiceTarget
	}
	return serviceKey{Company: target.Company, Project: target.Project, Service: target.Service}, nil
}

func (h *handler) getService(ctx context.Context, target registry.ServiceTarget) (registry.Endpoint, error) {
	current, generation, err := h.registeredEndpoint()
	if err != nil {
		return registry.Endpoint{}, err
	}
	service, err := normalizeServiceTarget(current, target)
	if err != nil {
		return registry.Endpoint{}, err
	}
	endpoints, loadBalancer := h.cache.endpointsFor(generation, service)
	if len(endpoints) == 0 || loadBalancer == nil {
		return registry.Endpoint{}, registry.ErrServiceNotFound
	}
	selected := loadBalancer.Select(endpoints)
	if selected == nil {
		return registry.Endpoint{}, registry.ErrServiceNotFound
	}
	return cloneEndpoint(*selected), nil
}
