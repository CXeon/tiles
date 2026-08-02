package etcd

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/CXeon/tiles/registry"
	"github.com/bytedance/sonic"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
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
	current := registry.DiscoveryScope{Company: "acme", Project: "account"}
	other := registry.DiscoveryScope{Company: "other", Project: "ledger"}
	generation := currentGeneration(t, client)
	beforeRevisions, err := client.handler.cache.watchStartRevisions(
		generation,
		[]registry.DiscoveryScope{current},
	)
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
	afterRevisions, revisionErr := client.handler.cache.watchStartRevisions(
		generation,
		[]registry.DiscoveryScope{current},
	)
	require.NoError(t, revisionErr)
	require.Equal(t, beforeRevisions, afterRevisions)
	_, revisionErr = client.handler.cache.watchStartRevisions(
		generation,
		[]registry.DiscoveryScope{other},
	)
	require.ErrorIs(t, revisionErr, registry.ErrDiscoveryRequired)
	cached, _ := client.handler.cache.endpointsFor(currentGeneration(t, client), serviceKey{
		Company: "acme",
		Project: "account",
		Service: "user",
	})
	require.Len(t, cached, 1)
	require.Equal(t, "old-id", cached[0].InstanceID)
}

func TestDiscoverPublishesResponseRevisionPlusOne(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	registered, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)

	current := registry.DiscoveryScope{Company: registered.Company, Project: registered.Project}
	prefix, err := buildProjectPrefix(registered, current)
	require.NoError(t, err)
	before, err := client.handler.cli.Get(context.Background(), prefix, clientv3.WithPrefix())
	require.NoError(t, err)

	_, err = client.Discover(context.Background())
	require.NoError(t, err)
	revisions, err := client.handler.cache.watchStartRevisions(
		currentGeneration(t, client),
		[]registry.DiscoveryScope{current},
	)
	require.NoError(t, err)
	require.Equal(t, before.Header.Revision+1, revisions[scopeKeyFor(current)])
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
	cached, _ := client.handler.cache.endpointsFor(currentGeneration(t, client), serviceKey{
		Company: "acme",
		Project: "account",
		Service: "user",
	})
	require.Len(t, cached, 1)
	require.Equal(t, "a", cached[0].Extra["zone"])
}

func TestApplyWatchEventUpsertsOneInstanceAndDeletesByKey(t *testing.T) {
	handler := &handler{cache: newEndpointCache(func() registry.LoadBalancer {
		return registry.NewRoundRobinBalancer()
	})}
	const generation = 1
	handler.cache.reset(generation)
	endpoint := testEndpoint("user")
	endpoint.InstanceID = "one"
	key, err := buildInstanceKey(endpoint)
	require.NoError(t, err)
	value, err := sonic.Marshal(endpoint)
	require.NoError(t, err)

	err = handler.applyWatchEvent(generation, &clientv3.Event{
		Type: clientv3.EventTypePut,
		Kv:   &mvccpb.KeyValue{Key: []byte(key), Value: value},
	})
	require.NoError(t, err)
	endpoints, _ := handler.cache.endpointsFor(generation, serviceKey{Company: "acme", Project: "account", Service: "user"})
	require.Len(t, endpoints, 1)

	err = handler.applyWatchEvent(generation, &clientv3.Event{
		Type: clientv3.EventTypeDelete,
		Kv:   &mvccpb.KeyValue{Key: []byte(key)},
	})
	require.NoError(t, err)
	endpoints, _ = handler.cache.endpointsFor(generation, serviceKey{Company: "acme", Project: "account", Service: "user"})
	require.Empty(t, endpoints)
}

func requireNoWatchUpdate(
	t *testing.T,
	client *Registry,
	endpoint registry.Endpoint,
	instanceID string,
) {
	t.Helper()
	endpoint.InstanceID = instanceID
	key, err := buildInstanceKey(endpoint)
	require.NoError(t, err)
	value, err := sonic.Marshal(endpoint)
	require.NoError(t, err)
	service, _, err := parseInstanceKey(key)
	require.NoError(t, err)
	generation := currentGeneration(t, client)

	timer := time.NewTimer(750 * time.Millisecond)
	defer timer.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-timer.C:
			cached, _ := client.handler.cache.endpointsFor(generation, service)
			require.Empty(t, cached)
			return
		case <-ticker.C:
			_, err := client.handler.cli.Put(context.Background(), key, string(value))
			require.NoError(t, err)
			cached, _ := client.handler.cache.endpointsFor(generation, service)
			require.Empty(t, cached)
		}
	}
}

func TestWatchRequiresDiscoverBeforeStartingAnyWatcher(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)

	err = client.Watch(context.Background())
	require.ErrorIs(t, err, registry.ErrDiscoveryRequired)
	require.Nil(t, client.handler.cancelFuncWatch)
	requireNoWatchUpdate(t, client, testEndpoint("unwatched"), "unwatched-id")
}

func TestWatchRejectsUndiscoveredAdditionalScopeWithoutStartingCurrentWatcher(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	_, err = client.Discover(context.Background())
	require.NoError(t, err)

	err = client.Watch(context.Background(), registry.DiscoveryScope{
		Company: "payments",
		Project: "ledger",
	})
	require.ErrorIs(t, err, registry.ErrDiscoveryRequired)
	require.Nil(t, client.handler.cancelFuncWatch)
	requireNoWatchUpdate(t, client, testEndpoint("unwatched"), "unwatched-id")
}

func TestWatchAllowsSubsetOfDiscoveredScopes(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	other := registry.DiscoveryScope{Company: "payments", Project: "ledger"}
	_, err = client.Discover(context.Background(), other)
	require.NoError(t, err)

	require.NoError(t, client.Watch(context.Background()))
}

func TestWatchRejectsMismatchedCacheGeneration(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	_, err = client.Discover(context.Background())
	require.NoError(t, err)

	client.handler.cache.reset(currentGeneration(t, client) + 1)
	err = client.Watch(context.Background())
	require.ErrorIs(t, err, registry.ErrNotRegistered)
}

func TestWatchRequiresRediscoverAfterReregister(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	_, err = client.Discover(context.Background())
	require.NoError(t, err)
	require.NoError(t, client.Deregister(context.Background()))

	_, err = client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	err = client.Watch(context.Background())
	require.ErrorIs(t, err, registry.ErrDiscoveryRequired)
}

func TestWatchSerializesRegistrationLifecycleWhilePreparing(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	_, err = client.Discover(context.Background())
	require.NoError(t, err)

	client.handler.cache.mu.Lock()
	client.handler.registrationMu.Lock()
	watchStarted := make(chan struct{})
	watchDone := make(chan error, 1)
	go func() {
		close(watchStarted)
		watchDone <- client.Watch(context.Background())
	}()
	<-watchStarted
	client.handler.registrationMu.Unlock()

	registrationHeldByWatch := false
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for !registrationHeldByWatch {
		select {
		case <-deadline.C:
			client.handler.cache.mu.Unlock()
			require.NoError(t, <-watchDone)
			t.Fatal("Watch did not hold registration state while waiting for checkpoints")
		default:
		}
		if !client.handler.registrationMu.TryLock() {
			registrationHeldByWatch = true
			break
		}
		client.handler.registrationMu.Unlock()
		runtime.Gosched()
	}

	lifecycleEntered := make(chan struct{})
	go func() {
		client.handler.registrationMu.Lock()
		client.handler.registrationMu.Unlock()
		close(lifecycleEntered)
	}()

	lifecycleEnteredDuringPreparation := false
	select {
	case <-lifecycleEntered:
		lifecycleEnteredDuringPreparation = true
	case <-time.After(100 * time.Millisecond):
	}
	client.handler.cache.mu.Unlock()

	require.NoError(t, <-watchDone)
	if !lifecycleEnteredDuringPreparation {
		select {
		case <-lifecycleEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("registration lifecycle remained blocked after Watch returned")
		}
	}
	require.False(t, lifecycleEnteredDuringPreparation)
}

func TestWatchReplaysPutBetweenDiscoverAndWatch(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	emptyScope := registry.DiscoveryScope{Company: "payments", Project: "ledger"}
	_, err = client.Discover(context.Background(), emptyScope)
	require.NoError(t, err)

	invoice := testEndpoint("invoice")
	invoice.Company = emptyScope.Company
	invoice.Project = emptyScope.Project
	putTestInstance(t, client.handler.cli, invoice, "gap-invoice")
	require.NoError(t, client.Watch(context.Background(), emptyScope))

	require.Eventually(t, func() bool {
		cached, _ := client.handler.cache.endpointsFor(
			currentGeneration(t, client),
			serviceKey{Company: "payments", Project: "ledger", Service: "invoice"},
		)
		return len(cached) == 1 && cached[0].InstanceID == "gap-invoice"
	}, 5*time.Second, 25*time.Millisecond)
}

func TestWatchReplaysDeleteBetweenDiscoverAndWatch(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	key := putTestInstance(t, client.handler.cli, testEndpoint("user"), "stale-user")
	_, err = client.Discover(context.Background())
	require.NoError(t, err)

	_, err = client.handler.cli.Delete(context.Background(), key)
	require.NoError(t, err)
	require.NoError(t, client.Watch(context.Background()))

	require.Eventually(t, func() bool {
		cached, _ := client.handler.cache.endpointsFor(
			currentGeneration(t, client),
			serviceKey{Company: "acme", Project: "account", Service: "user"},
		)
		return len(cached) == 0
	}, 5*time.Second, 25*time.Millisecond)
}

func TestWatchReplaysDeleteAndPutBetweenDiscoverAndWatch(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	oldKey := putTestInstance(t, client.handler.cli, testEndpoint("user"), "old-user")
	_, err = client.Discover(context.Background())
	require.NoError(t, err)

	_, err = client.handler.cli.Delete(context.Background(), oldKey)
	require.NoError(t, err)
	replacement := testEndpoint("user")
	replacement.Port = 8081
	putTestInstance(t, client.handler.cli, replacement, "new-user")
	require.NoError(t, client.Watch(context.Background()))

	require.Eventually(t, func() bool {
		cached, _ := client.handler.cache.endpointsFor(
			currentGeneration(t, client),
			serviceKey{Company: "acme", Project: "account", Service: "user"},
		)
		return len(cached) == 1 && cached[0].InstanceID == "new-user" && cached[0].Port == 8081
	}, 5*time.Second, 25*time.Millisecond)
}

func TestWatchUsesIndependentRevisionForEachScope(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	registered, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	current := registry.DiscoveryScope{Company: registered.Company, Project: registered.Project}
	other := registry.DiscoveryScope{Company: "payments", Project: "ledger"}
	_, err = client.Discover(context.Background(), other)
	require.NoError(t, err)

	invoice := testEndpoint("invoice")
	invoice.Company = other.Company
	invoice.Project = other.Project
	putTestInstance(t, client.handler.cli, invoice, "gap-invoice")

	_, err = client.Discover(context.Background())
	require.NoError(t, err)
	putTestInstance(t, client.handler.cli, testEndpoint("user"), "gap-user")

	revisions, err := client.handler.cache.watchStartRevisions(
		currentGeneration(t, client),
		[]registry.DiscoveryScope{current, other},
	)
	require.NoError(t, err)
	require.Less(t, revisions[scopeKeyFor(other)], revisions[scopeKeyFor(current)])

	require.NoError(t, client.Watch(context.Background(), other))
	require.Eventually(t, func() bool {
		generation := currentGeneration(t, client)
		users, _ := client.handler.cache.endpointsFor(
			generation,
			serviceKey{Company: "acme", Project: "account", Service: "user"},
		)
		invoices, _ := client.handler.cache.endpointsFor(
			generation,
			serviceKey{Company: "payments", Project: "ledger", Service: "invoice"},
		)
		return len(users) == 1 && users[0].InstanceID == "gap-user" &&
			len(invoices) == 1 && invoices[0].InstanceID == "gap-invoice"
	}, 5*time.Second, 25*time.Millisecond)
}

func TestWatchSubsetDoesNotConsumeUnrequestedScope(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	other := registry.DiscoveryScope{Company: "payments", Project: "ledger"}
	_, err = client.Discover(context.Background(), other)
	require.NoError(t, err)

	putTestInstance(t, client.handler.cli, testEndpoint("user"), "gap-user")
	invoice := testEndpoint("invoice")
	invoice.Company = other.Company
	invoice.Project = other.Project
	putTestInstance(t, client.handler.cli, invoice, "gap-invoice")

	require.NoError(t, client.Watch(context.Background()))
	require.Eventually(t, func() bool {
		users, _ := client.handler.cache.endpointsFor(
			currentGeneration(t, client),
			serviceKey{Company: "acme", Project: "account", Service: "user"},
		)
		return len(users) == 1 && users[0].InstanceID == "gap-user"
	}, 5*time.Second, 25*time.Millisecond)
	require.Never(t, func() bool {
		invoices, _ := client.handler.cache.endpointsFor(
			currentGeneration(t, client),
			serviceKey{Company: "payments", Project: "ledger", Service: "invoice"},
		)
		return len(invoices) != 0
	}, 500*time.Millisecond, 25*time.Millisecond)
}

func TestWatchPrefixStopsWhenStartRevisionIsCompacted(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	registered, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	_, err = client.Discover(context.Background())
	require.NoError(t, err)

	current := registry.DiscoveryScope{Company: registered.Company, Project: registered.Project}
	revisions, err := client.handler.cache.watchStartRevisions(
		currentGeneration(t, client),
		[]registry.DiscoveryScope{current},
	)
	require.NoError(t, err)
	startRevision := revisions[scopeKeyFor(current)]

	compacted := testEndpoint("compacted")
	compacted.InstanceID = "compacted-id"
	key, err := buildInstanceKey(compacted)
	require.NoError(t, err)
	value, err := sonic.Marshal(compacted)
	require.NoError(t, err)
	firstPut, err := client.handler.cli.Put(context.Background(), key, string(value))
	require.NoError(t, err)
	require.Equal(t, startRevision, firstPut.Header.Revision)
	secondPut, err := client.handler.cli.Put(context.Background(), key, string(value))
	require.NoError(t, err)
	require.Greater(t, secondPut.Header.Revision, startRevision)
	_, err = client.handler.cli.Compact(
		context.Background(),
		secondPut.Header.Revision,
		clientv3.WithCompactPhysical(),
	)
	require.NoError(t, err)

	prefix, err := buildProjectPrefix(registered, current)
	require.NoError(t, err)
	generation := currentGeneration(t, client)
	watchContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		client.handler.watchPrefix(
			watchContext,
			generation,
			prefix,
			startRevision,
		)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not stop after compacted response")
	}
}

func TestWatchUsesProjectPrefixAndObservesAllServicesOfCurrentColor(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	_, err = client.Discover(context.Background())
	require.NoError(t, err)
	require.NoError(t, client.Watch(context.Background()))

	user := testEndpoint("user")
	user.InstanceID = "user-id"
	order := testEndpoint("order")
	order.InstanceID = "order-id"
	userKey, err := buildInstanceKey(user)
	require.NoError(t, err)
	orderKey, err := buildInstanceKey(order)
	require.NoError(t, err)
	userValue, err := sonic.Marshal(user)
	require.NoError(t, err)
	orderValue, err := sonic.Marshal(order)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		if _, putErr := client.handler.cli.Put(context.Background(), userKey, string(userValue)); putErr != nil {
			return false
		}
		if _, putErr := client.handler.cli.Put(context.Background(), orderKey, string(orderValue)); putErr != nil {
			return false
		}
		generation := currentGeneration(t, client)
		userEndpoints, _ := client.handler.cache.endpointsFor(generation, serviceKey{
			Company: "acme", Project: "account", Service: "user",
		})
		orderEndpoints, _ := client.handler.cache.endpointsFor(generation, serviceKey{
			Company: "acme", Project: "account", Service: "order",
		})
		return len(userEndpoints) == 1 && len(orderEndpoints) == 1
	}, 5*time.Second, 50*time.Millisecond)

	wrongColor := testEndpoint("hidden")
	wrongColor.Color = "blue"
	putTestInstance(t, client.handler.cli, wrongColor, "hidden-id")
	require.Never(t, func() bool {
		hidden, _ := client.handler.cache.endpointsFor(currentGeneration(t, client), serviceKey{
			Company: "acme", Project: "account", Service: "hidden",
		})
		return len(hidden) != 0
	}, 500*time.Millisecond, 25*time.Millisecond)

	_, err = client.handler.cli.Delete(context.Background(), userKey)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		generation := currentGeneration(t, client)
		userEndpoints, _ := client.handler.cache.endpointsFor(generation, serviceKey{
			Company: "acme", Project: "account", Service: "user",
		})
		orderEndpoints, _ := client.handler.cache.endpointsFor(generation, serviceKey{
			Company: "acme", Project: "account", Service: "order",
		})
		return len(userEndpoints) == 0 && len(orderEndpoints) == 1
	}, 5*time.Second, 25*time.Millisecond)
}

func TestNormalizeServiceTargetDefaultsCurrentScope(t *testing.T) {
	current := testEndpoint("caller")
	service, err := normalizeServiceTarget(current, registry.ServiceTarget{Service: "user"})
	require.NoError(t, err)
	require.Equal(t, serviceKey{Company: "acme", Project: "account", Service: "user"}, service)
}

func TestNormalizeServiceTargetRejectsIncompleteOrEmptyTarget(t *testing.T) {
	current := testEndpoint("caller")
	cases := []registry.ServiceTarget{
		{},
		{Company: "other", Service: "user"},
		{Project: "ledger", Service: "user"},
	}
	for _, target := range cases {
		_, err := normalizeServiceTarget(current, target)
		require.ErrorIs(t, err, registry.ErrInvalidServiceTarget)
	}
}

func TestGetServiceSelectsFromDetachedCacheSlice(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	putTestInstance(t, client.handler.cli, testEndpoint("user"), "user-id")
	_, err = client.Discover(context.Background())
	require.NoError(t, err)

	selected, err := client.GetService(context.Background(), registry.ServiceTarget{Service: "user"})
	require.NoError(t, err)
	require.Equal(t, "user-id", selected.InstanceID)
}

func TestReregisterWithDifferentColorClearsPreviousDiscoveryCache(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	putTestInstance(t, client.handler.cli, testEndpoint("user"), "clear-user")
	_, err = client.Discover(context.Background())
	require.NoError(t, err)
	_, err = client.GetService(context.Background(), registry.ServiceTarget{Service: "user"})
	require.NoError(t, err)

	require.NoError(t, client.Deregister(context.Background()))
	blue := testEndpoint("caller")
	blue.Color = "blue"
	_, err = client.Register(context.Background(), blue)
	require.NoError(t, err)

	_, err = client.GetService(context.Background(), registry.ServiceTarget{Service: "user"})
	require.ErrorIs(t, err, registry.ErrServiceNotFound)
}

func TestOldWatchCannotPopulateCacheAfterReregisterWithDifferentColor(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	_, err := client.Register(context.Background(), testEndpoint("caller"))
	require.NoError(t, err)
	_, err = client.Discover(context.Background())
	require.NoError(t, err)
	require.NoError(t, client.Watch(context.Background()))

	ready := testEndpoint("ready")
	ready.InstanceID = "ready-id"
	readyKey, err := buildInstanceKey(ready)
	require.NoError(t, err)
	readyValue, err := sonic.Marshal(ready)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		if _, putErr := client.handler.cli.Put(
			context.Background(),
			readyKey,
			string(readyValue),
		); putErr != nil {
			return false
		}
		cached, _ := client.handler.cache.endpointsFor(currentGeneration(t, client), serviceKey{
			Company: "acme", Project: "account", Service: "ready",
		})
		return len(cached) == 1
	}, 5*time.Second, 25*time.Millisecond)

	require.NoError(t, client.Deregister(context.Background()))
	blue := testEndpoint("caller")
	blue.Color = "blue"
	_, err = client.Register(context.Background(), blue)
	require.NoError(t, err)

	oldColor := testEndpoint("user")
	putTestInstance(t, client.handler.cli, oldColor, "clear-user")
	require.Never(t, func() bool {
		_, getErr := client.GetService(context.Background(), registry.ServiceTarget{Service: "user"})
		return getErr == nil
	}, 500*time.Millisecond, 25*time.Millisecond)

	_, err = client.handler.cli.Delete(context.Background(), readyKey)
	require.NoError(t, err)
}

func TestClosedClientRejectsDiscoveryOperations(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)
	require.NoError(t, client.Close(context.Background()))
	_, err := client.Discover(context.Background())
	require.ErrorIs(t, err, registry.ErrClientClosed)
	require.ErrorIs(t, client.Watch(context.Background()), registry.ErrClientClosed)
	_, err = client.GetService(context.Background(), registry.ServiceTarget{Service: "user"})
	require.ErrorIs(t, err, registry.ErrClientClosed)
}

var _ registry.Client = (*Registry)(nil)
