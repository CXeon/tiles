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

func (h *handler) registeredEndpoint() (registry.Endpoint, error) {
	h.registrationMu.Lock()
	defer h.registrationMu.Unlock()
	if h.closed {
		return registry.Endpoint{}, registry.ErrClientClosed
	}
	if h.registration == nil {
		return registry.Endpoint{}, registry.ErrNotRegistered
	}
	return cloneEndpoint(h.registration.endpoint), nil
}

func (h *handler) discover(ctx context.Context, additional []registry.DiscoveryScope) (registry.CompanyRegistry, error) {
	current, err := h.registeredEndpoint()
	if err != nil {
		return nil, err
	}
	scopes, err := normalizeScopes(current, additional)
	if err != nil {
		return nil, err
	}

	fresh := make(map[serviceKey]map[string]registry.Endpoint)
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
	}
	return h.cache.replaceAndSnapshot(scopes, fresh), nil
}
