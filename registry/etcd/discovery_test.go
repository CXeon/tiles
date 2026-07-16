package etcd

import (
	"context"
	"testing"

	"github.com/CXeon/tiles/registry"
	"github.com/bytedance/sonic"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestNormalizeScopesAlwaysIncludesCurrentAndDeduplicates(t *testing.T) {
	current := testEndpoint("caller")
	scopes, err := normalizeScopes(current, []registry.DiscoveryScope{
		{Company: "acme", Project: "account"},
		{Company: "other", Project: "ledger"},
		{Company: "other", Project: "ledger"},
	})
	require.NoError(t, err)
	require.Equal(t, []registry.DiscoveryScope{
		{Company: "acme", Project: "account"},
		{Company: "other", Project: "ledger"},
	}, scopes)
}

func TestNormalizeScopesRejectsIncompleteScope(t *testing.T) {
	_, err := normalizeScopes(testEndpoint("caller"), []registry.DiscoveryScope{{Company: "other"}})
	require.ErrorIs(t, err, registry.ErrInvalidDiscoveryScope)
}

func putTestInstance(
	t *testing.T,
	client *clientv3.Client,
	endpoint registry.Endpoint,
	instanceID string,
) string {
	t.Helper()
	endpoint.InstanceID = instanceID
	key, err := buildInstanceKey(endpoint)
	require.NoError(t, err)
	value, err := sonic.Marshal(endpoint)
	require.NoError(t, err)
	_, err = client.Put(context.Background(), key, string(value))
	require.NoError(t, err)
	return key
}

func TestDiscoverReadsAllServicesInCurrentAndAdditionalScopes(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)

	putTestInstance(t, client.handler.cli, testEndpoint("user"), "user-id")
	invoice := testEndpoint("invoice")
	invoice.Company = "other"
	invoice.Project = "ledger"
	putTestInstance(t, client.handler.cli, invoice, "invoice-id")
	wrongColor := testEndpoint("hidden")
	wrongColor.Color = "blue"
	putTestInstance(t, client.handler.cli, wrongColor, "hidden-id")

	result, err := client.Discover(context.Background(), registry.DiscoveryScope{
		Company: "other",
		Project: "ledger",
	})
	require.NoError(t, err)
	require.Len(t, result["acme"]["account"]["user"].Endpoints, 1)
	require.Len(t, result["other"]["ledger"]["invoice"].Endpoints, 1)
	require.NotContains(t, result["acme"]["account"], "hidden")
}

func TestDiscoverRemovesStaleEntriesForQueriedScope(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	staleKey := putTestInstance(t, client.handler.cli, testEndpoint("stale"), "stale-id")
	initial, err := client.Discover(context.Background())
	require.NoError(t, err)
	require.Contains(t, initial["acme"]["account"], "stale")

	_, err = client.handler.cli.Delete(context.Background(), staleKey)
	require.NoError(t, err)
	putTestInstance(t, client.handler.cli, testEndpoint("fresh"), "fresh-id")
	refreshed, err := client.Discover(context.Background())
	require.NoError(t, err)
	require.NotContains(t, refreshed["acme"]["account"], "stale")
	require.Contains(t, refreshed["acme"]["account"], "fresh")
}

func TestDiscoverFailureLeavesAllCachedScopesUnchanged(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	oldKey := putTestInstance(t, client.handler.cli, testEndpoint("user"), "old-id")
	_, err = client.Discover(context.Background())
	require.NoError(t, err)

	_, err = client.handler.cli.Delete(context.Background(), oldKey)
	require.NoError(t, err)
	putTestInstance(t, client.handler.cli, testEndpoint("user"), "new-id")
	invalid := testEndpoint("broken")
	invalid.Company = "other"
	invalid.Project = "ledger"
	invalid.InstanceID = "broken-id"
	invalidKey, err := buildInstanceKey(invalid)
	require.NoError(t, err)
	_, err = client.handler.cli.Put(context.Background(), invalidKey, "{")
	require.NoError(t, err)

	_, err = client.Discover(context.Background(), registry.DiscoveryScope{
		Company: "other",
		Project: "ledger",
	})
	require.Error(t, err)
	cached, _ := client.handler.cache.endpointsFor(serviceKey{
		Company: "acme",
		Project: "account",
		Service: "user",
	})
	require.Len(t, cached, 1)
	require.Equal(t, "old-id", cached[0].InstanceID)
}

func TestDiscoverReturnsDetachedMapSliceAndExtra(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	putTestInstance(t, client.handler.cli, testEndpoint("user"), "user-id")
	result, err := client.Discover(context.Background())
	require.NoError(t, err)

	result["acme"]["account"]["user"].Endpoints[0].Extra["zone"] = "mutated"
	delete(result["acme"]["account"], "user")
	cached, _ := client.handler.cache.endpointsFor(serviceKey{
		Company: "acme",
		Project: "account",
		Service: "user",
	})
	require.Len(t, cached, 1)
	require.Equal(t, "a", cached[0].Extra["zone"])
}
