package etcd

import (
	"testing"

	"github.com/CXeon/tiles/registry"
	"github.com/stretchr/testify/require"
)

func TestEndpointCacheUpdatesAndDeletesOneInstance(t *testing.T) {
	cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
	service := serviceKey{Company: "acme", Project: "account", Service: "user"}
	first := testEndpoint("user")
	first.InstanceID = "first"
	second := first
	second.InstanceID = "second"

	cache.upsert(service, "key/first", first)
	cache.upsert(service, "key/second", second)
	cache.delete(service, "key/first")

	endpoints, _ := cache.endpointsFor(service)
	require.Equal(t, []registry.Endpoint{second}, endpoints)
}

func TestEndpointCacheReplacesOnlyQueriedScopeAndRemovesStaleServices(t *testing.T) {
	cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
	current := registry.DiscoveryScope{Company: "acme", Project: "account"}
	other := serviceKey{Company: "other", Project: "ledger", Service: "invoice"}
	stale := serviceKey{Company: "acme", Project: "account", Service: "stale"}
	fresh := serviceKey{Company: "acme", Project: "account", Service: "fresh"}
	cache.upsert(other, "other-key", testEndpoint("invoice"))
	cache.upsert(stale, "stale-key", testEndpoint("stale"))

	snapshot := cache.replaceAndSnapshot(
		[]registry.DiscoveryScope{current},
		map[serviceKey]map[string]registry.Endpoint{
			fresh: {"fresh-key": testEndpoint("fresh")},
		},
	)

	require.NotContains(t, snapshot["acme"]["account"], "stale")
	require.Contains(t, snapshot["acme"]["account"], "fresh")
	otherEndpoints, _ := cache.endpointsFor(other)
	require.Len(t, otherEndpoints, 1)
}

func TestEndpointCacheSnapshotsDoNotShareMutableCollections(t *testing.T) {
	cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
	scope := registry.DiscoveryScope{Company: "acme", Project: "account"}
	service := serviceKey{Company: "acme", Project: "account", Service: "user"}
	endpoint := testEndpoint("user")
	endpoint.InstanceID = "one"
	cache.upsert(service, "one-key", endpoint)

	snapshot := cache.snapshot([]registry.DiscoveryScope{scope})
	snapshot["acme"]["account"]["user"].Endpoints[0].Extra["zone"] = "mutated"
	delete(snapshot["acme"]["account"], "user")

	endpoints, _ := cache.endpointsFor(service)
	require.Equal(t, "a", endpoints[0].Extra["zone"])
	require.Len(t, endpoints, 1)
}

func TestEndpointCachePreservesLoadBalancerAcrossScopeReplacement(t *testing.T) {
	cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
	scope := registry.DiscoveryScope{Company: "acme", Project: "account"}
	service := serviceKey{Company: "acme", Project: "account", Service: "user"}
	cache.upsert(service, "old-key", testEndpoint("user"))
	_, before := cache.endpointsFor(service)

	cache.replaceAndSnapshot(
		[]registry.DiscoveryScope{scope},
		map[serviceKey]map[string]registry.Endpoint{
			service: {"new-key": testEndpoint("user")},
		},
	)
	_, after := cache.endpointsFor(service)
	require.Same(t, before, after)
}
