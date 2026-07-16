package etcd

import (
	"testing"

	"github.com/CXeon/tiles/registry"
	"github.com/stretchr/testify/require"
)

func TestEndpointCacheUpdatesAndDeletesOneInstance(t *testing.T) {
	cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
	const generation = 1
	cache.reset(generation)
	service := serviceKey{Company: "acme", Project: "account", Service: "user"}
	first := testEndpoint("user")
	first.InstanceID = "first"
	second := first
	second.InstanceID = "second"

	cache.upsert(generation, service, "key/first", first)
	cache.upsert(generation, service, "key/second", second)
	cache.delete(generation, service, "key/first")

	endpoints, _ := cache.endpointsFor(generation, service)
	require.Equal(t, []registry.Endpoint{second}, endpoints)
}

func TestEndpointCacheReplacesOnlyQueriedScopeAndRemovesStaleServices(t *testing.T) {
	cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
	const generation = 1
	cache.reset(generation)
	current := registry.DiscoveryScope{Company: "acme", Project: "account"}
	other := serviceKey{Company: "other", Project: "ledger", Service: "invoice"}
	stale := serviceKey{Company: "acme", Project: "account", Service: "stale"}
	fresh := serviceKey{Company: "acme", Project: "account", Service: "fresh"}
	cache.upsert(generation, other, "other-key", testEndpoint("invoice"))
	cache.upsert(generation, stale, "stale-key", testEndpoint("stale"))

	snapshot, currentGeneration := cache.replaceAndSnapshot(
		generation,
		[]registry.DiscoveryScope{current},
		map[serviceKey]map[string]registry.Endpoint{
			fresh: {"fresh-key": testEndpoint("fresh")},
		},
	)
	require.True(t, currentGeneration)

	require.NotContains(t, snapshot["acme"]["account"], "stale")
	require.Contains(t, snapshot["acme"]["account"], "fresh")
	otherEndpoints, _ := cache.endpointsFor(generation, other)
	require.Len(t, otherEndpoints, 1)
}

func TestEndpointCacheSnapshotsDoNotShareMutableCollections(t *testing.T) {
	cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
	const generation = 1
	cache.reset(generation)
	scope := registry.DiscoveryScope{Company: "acme", Project: "account"}
	service := serviceKey{Company: "acme", Project: "account", Service: "user"}
	endpoint := testEndpoint("user")
	endpoint.InstanceID = "one"
	cache.upsert(generation, service, "one-key", endpoint)

	snapshot, currentGeneration := cache.snapshot(generation, []registry.DiscoveryScope{scope})
	require.True(t, currentGeneration)
	snapshot["acme"]["account"]["user"].Endpoints[0].Extra["zone"] = "mutated"
	delete(snapshot["acme"]["account"], "user")

	endpoints, _ := cache.endpointsFor(generation, service)
	require.Equal(t, "a", endpoints[0].Extra["zone"])
	require.Len(t, endpoints, 1)
}

func TestEndpointCachePreservesLoadBalancerAcrossScopeReplacement(t *testing.T) {
	cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
	const generation = 1
	cache.reset(generation)
	scope := registry.DiscoveryScope{Company: "acme", Project: "account"}
	service := serviceKey{Company: "acme", Project: "account", Service: "user"}
	cache.upsert(generation, service, "old-key", testEndpoint("user"))
	_, before := cache.endpointsFor(generation, service)

	_, currentGeneration := cache.replaceAndSnapshot(
		generation,
		[]registry.DiscoveryScope{scope},
		map[serviceKey]map[string]registry.Endpoint{
			service: {"new-key": testEndpoint("user")},
		},
	)
	require.True(t, currentGeneration)
	_, after := cache.endpointsFor(generation, service)
	require.Same(t, before, after)
}

func TestEndpointCacheRejectsPreviousRegistrationGeneration(t *testing.T) {
	cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
	service := serviceKey{Company: "acme", Project: "account", Service: "user"}
	cache.reset(1)
	cache.upsert(1, service, "old-key", testEndpoint("user"))

	cache.reset(2)
	cache.upsert(1, service, "late-old-key", testEndpoint("user"))
	endpoints, loadBalancer := cache.endpointsFor(2, service)

	require.Empty(t, endpoints)
	require.Nil(t, loadBalancer)
}
