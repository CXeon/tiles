# Registry/etcd Instance-Level Registration Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the service-level etcd list with one leased KV per Registry-generated UUID v7 instance, and update registration, discovery, watch, cache, and selection APIs around that model.

**Architecture:** Keep etcd as the source of truth, with keys shaped as `{env}/{cluster}/{company}/{project}/{protocol}/{color}/{service}/instances/{instanceID}` and a single `Endpoint` JSON value. Split key parsing, canonical process-local caching, registration lifecycle, and discovery/watch into focused files; expose `CompanyRegistry` only as a snapshot view derived from the canonical instance map.

**Tech Stack:** Go 1.25.5, etcd client/server v3.6.7, `github.com/google/uuid` v1.6.0, `github.com/bytedance/sonic`, `github.com/stretchr/testify`.

---

## File map

- Modify `go.mod`, `go.sum`: make `github.com/google/uuid` direct and add embedded etcd for repeatable integration tests.
- Modify `registry/registry.go`: final `Client` contract and registry errors.
- Modify `registry/types.go`: add `DiscoveryScope` and `ServiceTarget`; remove legacy option types after the cutover.
- Modify `registry/etcd/registry.go`: public adapter, normalization, final interface assertion.
- Modify `registry/etcd/handler.go`: retain only shared handler state and load-balancer construction.
- Delete `registry/etcd/helper.go`: replace list-oriented key/value helpers with focused files below.
- Create `registry/etcd/key.go`: canonical key/prefix construction and instance-key parsing.
- Create `registry/etcd/cache.go`: canonical `map[serviceKey]map[instanceKey]Endpoint` and snapshot construction.
- Create `registry/etcd/registration.go`: register, keepalive, deregister, ownership checks, and close.
- Create `registry/etcd/discovery.go`: scope normalization, Discover, Watch event application, and GetService.
- Create `registry/etcd/testutil_test.go`: embedded etcd and shared endpoint fixtures.
- Create `registry/etcd/key_test.go`, `cache_test.go`, `registration_test.go`, `discovery_test.go`: focused unit/integration coverage.
- Modify `registry/README.md`, `registry/etcd/README.md`: document the breaking API and instance-level model.

The current repository baseline is green with `go test ./...`; there are no existing Registry tests and no Go callers of the Registry API outside `registry/`.

### Task 1: Establish the embedded-etcd test harness

**Files:**
- Modify: `go.mod`
- Modify: `go.sum`
- Create: `registry/etcd/testutil_test.go`

- [ ] **Step 1: Write the test harness and smoke test before adding the server dependency**

Create `registry/etcd/testutil_test.go`:

```go
package etcd

import (
    "context"
    "net"
    "net/url"
    "testing"
    "time"

    "github.com/CXeon/tiles/registry"
    "github.com/stretchr/testify/require"
    clientv3 "go.etcd.io/etcd/client/v3"
    "go.etcd.io/etcd/server/v3/embed"
)

func freeURL(t *testing.T) url.URL {
    t.Helper()
    listener, err := net.Listen("tcp", "127.0.0.1:0")
    require.NoError(t, err)
    address := listener.Addr().String()
    require.NoError(t, listener.Close())
    return url.URL{Scheme: "http", Host: address}
}

func startEmbeddedEtcd(t *testing.T) []string {
    t.Helper()

    clientURL := freeURL(t)
    peerURL := freeURL(t)
    cfg := embed.NewConfig()
    cfg.Dir = t.TempDir()
    cfg.Logger = "zap"
    cfg.LogLevel = "error"
    cfg.ListenClientUrls = []url.URL{clientURL}
    cfg.AdvertiseClientUrls = []url.URL{clientURL}
    cfg.ListenPeerUrls = []url.URL{peerURL}
    cfg.AdvertisePeerUrls = []url.URL{peerURL}
    cfg.InitialCluster = cfg.InitialClusterFromName(cfg.Name)

    server, err := embed.StartEtcd(cfg)
    require.NoError(t, err)
    select {
    case <-server.Server.ReadyNotify():
    case <-time.After(10 * time.Second):
        server.Close()
        t.Fatal("embedded etcd did not become ready")
    }
    t.Cleanup(server.Close)
    return []string{clientURL.String()}
}

func newTestClient(t *testing.T, endpoints []string) *clientv3.Client {
    t.Helper()
    client, err := clientv3.New(clientv3.Config{
        Endpoints:   endpoints,
        DialTimeout: 5 * time.Second,
    })
    require.NoError(t, err)
    t.Cleanup(func() { require.NoError(t, client.Close()) })
    return client
}

func newTestRegistry(t *testing.T, endpoints []string) *Registry {
    t.Helper()
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
    return client
}

func testEndpoint(service string) registry.Endpoint {
    return registry.Endpoint{
        Env:      "prod",
        Cluster:  "china",
        Company:  "acme",
        Project:  "account",
        Service:  service,
        Protocol: registry.ProtocolTypeHttp,
        Color:    "clear",
        Ip:       "127.0.0.1",
        Port:     8080,
        Extra:    map[string]string{"zone": "a"},
        Weight:   100,
    }
}

func TestEmbeddedEtcd(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestClient(t, endpoints)
    _, err := client.Status(context.Background(), endpoints[0])
    require.NoError(t, err)
}
```

- [ ] **Step 2: Run the smoke test and verify the missing module failure**

Run:

```bash
go test ./registry/etcd -run TestEmbeddedEtcd -count=1
```

Expected: FAIL with `no required module provides package go.etcd.io/etcd/server/v3/embed`.

- [ ] **Step 3: Add the exact test dependency and promote UUID to a direct dependency**

Run:

```bash
go get go.etcd.io/etcd/server/v3@v3.6.7
go get github.com/google/uuid@v1.6.0
go mod tidy
```

Expected: `go.mod` lists both modules as direct requirements; `go.sum` contains the embedded server dependency graph.

- [ ] **Step 4: Run the smoke test**

Run:

```bash
go test ./registry/etcd -run TestEmbeddedEtcd -count=1
```

Expected: PASS.

- [ ] **Step 5: Commit the test foundation**

```bash
git add go.mod go.sum registry/etcd/testutil_test.go
git commit -m "test(registry): add embedded etcd harness"
```

### Task 2: Define the new contract and canonical key codec

**Files:**
- Modify: `registry/registry.go`
- Modify: `registry/types.go`
- Create: `registry/etcd/key.go`
- Create: `registry/etcd/key_test.go`

- [ ] **Step 1: Write failing key and scope tests**

Create `registry/etcd/key_test.go`:

```go
package etcd

import (
    "testing"

    "github.com/CXeon/tiles/registry"
    "github.com/stretchr/testify/require"
)

func TestBuildInstanceKeyEscapesEachSegment(t *testing.T) {
    endpoint := testEndpoint("user/read")
    endpoint.Company = "acme/platform"
    endpoint.InstanceID = "instance/one"

    key, err := buildInstanceKey(endpoint)
    require.NoError(t, err)
    require.Equal(t,
        "prod/china/acme%2Fplatform/account/http/clear/user%2Fread/instances/instance%2Fone",
        key,
    )

    service, instanceID, err := parseInstanceKey(key)
    require.NoError(t, err)
    require.Equal(t, serviceKey{Company: "acme/platform", Project: "account", Service: "user/read"}, service)
    require.Equal(t, "instance/one", instanceID)
}

func TestBuildPrefixesEndWithSlash(t *testing.T) {
    endpoint := testEndpoint("caller")
    scope := registry.DiscoveryScope{Company: "payments", Project: "ledger"}

    projectPrefix, err := buildProjectPrefix(endpoint, scope)
    require.NoError(t, err)
    require.Equal(t, "prod/china/payments/ledger/http/clear/", projectPrefix)

    servicePrefix, err := buildServicePrefix(endpoint, scope, "invoice")
    require.NoError(t, err)
    require.Equal(t, "prod/china/payments/ledger/http/clear/invoice/instances/", servicePrefix)
}

func TestBuildInstanceKeyRejectsMissingRequiredField(t *testing.T) {
    endpoint := testEndpoint("user")
    endpoint.InstanceID = "019f5a56-7b1c-7c6e-8d3f-2a4b5c6d7e8f"
    endpoint.Cluster = ""

    _, err := buildInstanceKey(endpoint)
    require.ErrorIs(t, err, registry.ErrInvalidEndpoint)
}

func TestParseInstanceKeyRejectsWrongShape(t *testing.T) {
    _, _, err := parseInstanceKey("prod/china/acme/account/http/clear/user/not-instances/id")
    require.Error(t, err)
}
```

- [ ] **Step 2: Run the tests and verify missing symbols**

Run:

```bash
go test ./registry/etcd -run 'Test(Build|Parse)' -count=1
```

Expected: FAIL because `DiscoveryScope`, `serviceKey`, and key helpers are undefined.

- [ ] **Step 3: Add the final public types and errors while retaining legacy option types temporarily**

Add to `registry/types.go`:

```go
type DiscoveryScope struct {
    Company string
    Project string
}

type ServiceTarget struct {
    Company string
    Project string
    Service string
}
```

Add to the error block in `registry/registry.go`:

```go
ErrAlreadyRegistered          = errors.New("registry client is already registered")
ErrInstanceIDConflict         = errors.New("registry instance ID already exists")
ErrRegistrationOwnershipLost = errors.New("registry registration ownership lost")
ErrInvalidDiscoveryScope      = errors.New("invalid discovery scope")
ErrInvalidServiceTarget       = errors.New("invalid service target")
ErrClientClosed               = errors.New("registry client is closed")
```

Change `registry.Client` to the final signatures, but leave the legacy option declarations in `registry/types.go` until Task 7 so the old etcd methods continue compiling during component construction:

```go
type Client interface {
    Register(ctx context.Context, endpoint Endpoint) (Endpoint, error)
    Deregister(ctx context.Context) error
    Discover(ctx context.Context, additionalScopes ...DiscoveryScope) (CompanyRegistry, error)
    Watch(ctx context.Context, additionalScopes ...DiscoveryScope) error
    GetService(ctx context.Context, target ServiceTarget) (Endpoint, error)
    Close(ctx context.Context) error
}
```

- [ ] **Step 4: Implement the key codec**

Create `registry/etcd/key.go` with these exact responsibilities:

```go
package etcd

import (
    "fmt"
    "net/url"
    "strings"

    "github.com/CXeon/tiles/registry"
)

const instancesSegment = "instances"

type serviceKey struct {
    Company string
    Project string
    Service string
}

func encodeRequired(kind, value string) (string, error) {
    if value == "" {
        return "", fmt.Errorf("%w: %s is empty", registry.ErrInvalidEndpoint, kind)
    }
    return url.PathEscape(value), nil
}

func encodeSegments(values ...string) (string, error) {
    encoded := make([]string, len(values))
    for i, value := range values {
        segment, err := encodeRequired(fmt.Sprintf("key segment %d", i), value)
        if err != nil {
            return "", err
        }
        encoded[i] = segment
    }
    return strings.Join(encoded, "/"), nil
}

func buildInstanceKey(endpoint registry.Endpoint) (string, error) {
    return encodeSegments(
        endpoint.Env,
        endpoint.Cluster,
        endpoint.Company,
        endpoint.Project,
        string(endpoint.Protocol),
        endpoint.Color,
        endpoint.Service,
        instancesSegment,
        endpoint.InstanceID,
    )
}

func buildProjectPrefix(endpoint registry.Endpoint, scope registry.DiscoveryScope) (string, error) {
    prefix, err := encodeSegments(
        endpoint.Env,
        endpoint.Cluster,
        scope.Company,
        scope.Project,
        string(endpoint.Protocol),
        endpoint.Color,
    )
    if err != nil {
        return "", err
    }
    return prefix + "/", nil
}

func buildServicePrefix(endpoint registry.Endpoint, scope registry.DiscoveryScope, service string) (string, error) {
    prefix, err := encodeSegments(
        endpoint.Env,
        endpoint.Cluster,
        scope.Company,
        scope.Project,
        string(endpoint.Protocol),
        endpoint.Color,
        service,
        instancesSegment,
    )
    if err != nil {
        return "", err
    }
    return prefix + "/", nil
}

func parseInstanceKey(key string) (serviceKey, string, error) {
    parts := strings.Split(key, "/")
    if len(parts) != 9 || parts[7] != instancesSegment {
        return serviceKey{}, "", fmt.Errorf("invalid instance key %q", key)
    }
    decoded := make([]string, len(parts))
    for i, part := range parts {
        value, err := url.PathUnescape(part)
        if err != nil {
            return serviceKey{}, "", fmt.Errorf("invalid instance key segment %q: %w", part, err)
        }
        if value == "" {
            return serviceKey{}, "", fmt.Errorf("invalid empty instance key segment %q", part)
        }
        decoded[i] = value
    }
    return serviceKey{
        Company: decoded[2],
        Project: decoded[3],
        Service: decoded[6],
    }, decoded[8], nil
}
```

- [ ] **Step 5: Run focused and package tests**

Run:

```bash
gofmt -w registry/registry.go registry/types.go registry/etcd/key.go registry/etcd/key_test.go
go test ./registry/... -run 'Test(Build|Parse)' -count=1
```

Expected: PASS.

- [ ] **Step 6: Commit the contract and key model**

```bash
git add registry/registry.go registry/types.go registry/etcd/key.go registry/etcd/key_test.go
git commit -m "feat(registry): define instance-level key model"
```

### Task 3: Add the canonical process-local cache

**Files:**
- Create: `registry/etcd/cache.go`
- Create: `registry/etcd/cache_test.go`

- [ ] **Step 1: Write failing cache behavior tests**

Create `registry/etcd/cache_test.go`:

```go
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
```

- [ ] **Step 2: Run the tests and verify the missing cache failure**

Run:

```bash
go test ./registry/etcd -run TestEndpointCache -count=1
```

Expected: FAIL because `endpointCache` is undefined.

- [ ] **Step 3: Implement the cache without storing endpoint slices as authority**

Create `registry/etcd/cache.go` with:

```go
package etcd

import (
    "sync"

    "github.com/CXeon/tiles/registry"
)

type endpointCache struct {
    mu              sync.RWMutex
    instances       map[serviceKey]map[string]registry.Endpoint
    loadBalancers   map[serviceKey]registry.LoadBalancer
    newLoadBalancer func() registry.LoadBalancer
}

func newEndpointCache(factory func() registry.LoadBalancer) *endpointCache {
    return &endpointCache{
        instances:       make(map[serviceKey]map[string]registry.Endpoint),
        loadBalancers:   make(map[serviceKey]registry.LoadBalancer),
        newLoadBalancer: factory,
    }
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

func (c *endpointCache) upsert(service serviceKey, instanceKey string, endpoint registry.Endpoint) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if c.instances[service] == nil {
        c.instances[service] = make(map[string]registry.Endpoint)
    }
    c.instances[service][instanceKey] = cloneEndpoint(endpoint)
    c.ensureLoadBalancerLocked(service)
}

func (c *endpointCache) delete(service serviceKey, instanceKey string) {
    c.mu.Lock()
    defer c.mu.Unlock()
    delete(c.instances[service], instanceKey)
    if len(c.instances[service]) == 0 {
        delete(c.instances, service)
        delete(c.loadBalancers, service)
    }
}

func scopeMembership(scopes []registry.DiscoveryScope) map[[2]string]struct{} {
    membership := make(map[[2]string]struct{}, len(scopes))
    for _, scope := range scopes {
        membership[[2]string{scope.Company, scope.Project}] = struct{}{}
    }
    return membership
}

func (c *endpointCache) replaceAndSnapshot(
    scopes []registry.DiscoveryScope,
    fresh map[serviceKey]map[string]registry.Endpoint,
) registry.CompanyRegistry {
    c.mu.Lock()
    defer c.mu.Unlock()

    queried := scopeMembership(scopes)
    for service := range c.instances {
        if _, ok := queried[[2]string{service.Company, service.Project}]; ok {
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
    return c.snapshotLocked(queried)
}

func (c *endpointCache) snapshot(scopes []registry.DiscoveryScope) registry.CompanyRegistry {
    c.mu.RLock()
    defer c.mu.RUnlock()
    return c.snapshotLocked(scopeMembership(scopes))
}

func (c *endpointCache) snapshotLocked(queried map[[2]string]struct{}) registry.CompanyRegistry {
    result := make(registry.CompanyRegistry)
    for service, instances := range c.instances {
        if _, ok := queried[[2]string{service.Company, service.Project}]; !ok {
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

func (c *endpointCache) endpointsFor(service serviceKey) ([]registry.Endpoint, registry.LoadBalancer) {
    c.mu.RLock()
    defer c.mu.RUnlock()
    instances := c.instances[service]
    endpoints := make([]registry.Endpoint, 0, len(instances))
    for _, endpoint := range instances {
        endpoints = append(endpoints, cloneEndpoint(endpoint))
    }
    return endpoints, c.loadBalancers[service]
}
```

- [ ] **Step 4: Run the cache tests under the race detector**

Run:

```bash
gofmt -w registry/etcd/cache.go registry/etcd/cache_test.go
go test -race ./registry/etcd -run TestEndpointCache -count=1
```

Expected: PASS with no race report.

- [ ] **Step 5: Commit the canonical cache**

```bash
git add registry/etcd/cache.go registry/etcd/cache_test.go
git commit -m "feat(registry): add instance-keyed discovery cache"
```

### Task 4: Implement registration, ownership, and lifecycle state

**Files:**
- Modify: `registry/etcd/handler.go`
- Modify: `registry/etcd/registry.go`
- Create: `registry/etcd/registration.go`
- Create: `registry/etcd/registration_test.go`

- [ ] **Step 1: Write failing public registration tests**

Create table-driven tests in `registry/etcd/registration_test.go` covering these exact cases:

```go
func TestRegisterGeneratesUUIDV7AndStoresOneEndpoint(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })

    registered, err := client.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    parsed, err := uuid.Parse(registered.InstanceID)
    require.NoError(t, err)
    require.Equal(t, uuid.Version(7), parsed.Version())

    key, err := buildInstanceKey(registered)
    require.NoError(t, err)
    response, err := client.handler.cli.Get(context.Background(), key)
    require.NoError(t, err)
    require.Len(t, response.Kvs, 1)
    var stored registry.Endpoint
    require.NoError(t, sonic.Unmarshal(response.Kvs[0].Value, &stored))
    require.Equal(t, registered, stored)
    require.NotZero(t, response.Kvs[0].Lease)
}

func TestRegisterRejectsCallerInstanceIDWithoutCreatingLeaseOrKV(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    endpoint := testEndpoint("user")
    endpoint.InstanceID = "caller-owned"

    _, err = client.Register(context.Background(), endpoint)
    require.ErrorIs(t, err, registry.ErrInvalidEndpoint)
    response, getErr := client.handler.cli.Get(context.Background(), "", clientv3.WithPrefix())
    require.NoError(t, getErr)
    require.Empty(t, response.Kvs)
}

func TestRegisterRejectsRepeatedClientAndGeneratedIDConflict(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    second, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    fixed := "019f5a56-7b1c-7c6e-8d3f-2a4b5c6d7e8f"
    first.handler.newInstanceID = func() (string, error) { return fixed, nil }
    second.handler.newInstanceID = func() (string, error) { return fixed, nil }

    _, err = first.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    _, err = first.Register(context.Background(), testEndpoint("user"))
    require.ErrorIs(t, err, registry.ErrAlreadyRegistered)
    _, err = second.Register(context.Background(), testEndpoint("user"))
    require.ErrorIs(t, err, registry.ErrInstanceIDConflict)
    require.Nil(t, second.handler.registration)
}

func TestConcurrentRegistrationsWithDifferentIDsDoNotLoseUpdates(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    start := make(chan struct{})
    type result struct {
        endpoint registry.Endpoint
        err      error
    }
    results := make(chan result, 2)
    inputs := []struct {
        client   *Registry
        endpoint registry.Endpoint
    }{
        {client: first, endpoint: testEndpoint("user")},
        {client: second, endpoint: testEndpoint("user")},
    }
    inputs[1].endpoint.Port = 8081
    for _, input := range inputs {
        input := input
        go func() {
            <-start
            registered, err := input.client.Register(context.Background(), input.endpoint)
            results <- result{endpoint: registered, err: err}
        }()
    }
    close(start)
    firstResult := <-results
    secondResult := <-results
    require.NoError(t, firstResult.err)
    require.NoError(t, secondResult.err)
    require.NotEqual(t, firstResult.endpoint.InstanceID, secondResult.endpoint.InstanceID)

    prefix, err := buildServicePrefix(firstResult.endpoint, registry.DiscoveryScope{
        Company: "acme", Project: "account",
    }, "user")
    require.NoError(t, err)
    response, err := first.handler.cli.Get(context.Background(), prefix, clientv3.WithPrefix())
    require.NoError(t, err)
    require.Len(t, response.Kvs, 2)
}

func TestConcurrentRegistrationsWithSameGeneratedIDHaveOneWinner(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    fixed := "019f5a56-7b1c-7c6e-8d3f-2a4b5c6d7e8f"
    first.handler.newInstanceID = func() (string, error) { return fixed, nil }
    second.handler.newInstanceID = func() (string, error) { return fixed, nil }
    start := make(chan struct{})
    results := make(chan error, 2)
    for _, client := range []*Registry{first, second} {
        client := client
        go func() {
            <-start
            _, err := client.Register(context.Background(), testEndpoint("user"))
            results <- err
        }()
    }
    close(start)
    registrationErrors := []error{<-results, <-results}
    successes := 0
    conflicts := 0
    for _, err := range registrationErrors {
        if err == nil {
            successes++
        } else if errors.Is(err, registry.ErrInstanceIDConflict) {
            conflicts++
        }
    }
    require.Equal(t, 1, successes)
    require.Equal(t, 1, conflicts)

    response, err := first.handler.cli.Get(context.Background(), "", clientv3.WithPrefix())
    require.NoError(t, err)
    require.Len(t, response.Kvs, 1)
}

func TestTwoClientsUseIndependentKeysAndLeases(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    firstInput := testEndpoint("user")
    secondInput := testEndpoint("user")
    secondInput.Port = 8081

    firstRegistered, err := first.Register(context.Background(), firstInput)
    require.NoError(t, err)
    secondRegistered, err := second.Register(context.Background(), secondInput)
    require.NoError(t, err)
    require.NotEqual(t, firstRegistered.InstanceID, secondRegistered.InstanceID)

    prefix, err := buildServicePrefix(firstRegistered, registry.DiscoveryScope{
        Company: firstRegistered.Company,
        Project: firstRegistered.Project,
    }, firstRegistered.Service)
    require.NoError(t, err)
    response, err := first.handler.cli.Get(context.Background(), prefix, clientv3.WithPrefix())
    require.NoError(t, err)
    require.Len(t, response.Kvs, 2)
    require.NotEqual(t, response.Kvs[0].Lease, response.Kvs[1].Lease)
}

func TestRevokingOneLeaseOnlyDeletesItsKey(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    firstRegistered, err := first.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    secondInput := testEndpoint("user")
    secondInput.Port = 8081
    secondRegistered, err := second.Register(context.Background(), secondInput)
    require.NoError(t, err)
    firstKey, err := buildInstanceKey(firstRegistered)
    require.NoError(t, err)
    secondKey, err := buildInstanceKey(secondRegistered)
    require.NoError(t, err)

    first.handler.registrationMu.Lock()
    firstLeaseID := first.handler.registration.leaseID
    first.handler.registrationMu.Unlock()
    _, err = first.handler.cli.Revoke(context.Background(), firstLeaseID)
    require.NoError(t, err)

    require.Eventually(t, func() bool {
        firstResponse, firstErr := first.handler.cli.Get(context.Background(), firstKey)
        secondResponse, secondErr := first.handler.cli.Get(context.Background(), secondKey)
        return firstErr == nil && secondErr == nil && len(firstResponse.Kvs) == 0 && len(secondResponse.Kvs) == 1
    }, 5*time.Second, 25*time.Millisecond)
}

func TestDeregisterDeletesOwnedKeyAndClearsState(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    registered, err := client.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    key, err := buildInstanceKey(registered)
    require.NoError(t, err)

    require.NoError(t, client.Deregister(context.Background()))
    response, err := client.handler.cli.Get(context.Background(), key)
    require.NoError(t, err)
    require.Empty(t, response.Kvs)
    require.Nil(t, client.handler.registration)
    require.ErrorIs(t, client.Deregister(context.Background()), registry.ErrNotRegistered)
}

func TestDeregisterPreservesReplacementOwnedByAnotherLease(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    fixed := "019f5a56-7b1c-7c6e-8d3f-2a4b5c6d7e8f"
    first.handler.newInstanceID = func() (string, error) { return fixed, nil }
    second.handler.newInstanceID = func() (string, error) { return fixed, nil }
    registered, err := first.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    key, err := buildInstanceKey(registered)
    require.NoError(t, err)
    first.handler.registrationMu.Lock()
    firstLeaseID := first.handler.registration.leaseID
    first.handler.registrationMu.Unlock()
    _, err = first.handler.cli.Revoke(context.Background(), firstLeaseID)
    require.NoError(t, err)
    require.Eventually(t, func() bool {
        response, getErr := first.handler.cli.Get(context.Background(), key)
        return getErr == nil && len(response.Kvs) == 0
    }, 5*time.Second, 25*time.Millisecond)

    _, err = second.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    second.handler.registrationMu.Lock()
    secondLeaseID := second.handler.registration.leaseID
    second.handler.registrationMu.Unlock()

    require.ErrorIs(t, first.Deregister(context.Background()), registry.ErrRegistrationOwnershipLost)
    response, err := first.handler.cli.Get(context.Background(), key)
    require.NoError(t, err)
    require.Len(t, response.Kvs, 1)
    require.Equal(t, int64(secondLeaseID), response.Kvs[0].Lease)
    require.Nil(t, first.handler.registration)
}

func TestDeregisterContextFailureKeepsRegistration(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    registered, err := client.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    key, err := buildInstanceKey(registered)
    require.NoError(t, err)
    canceled, cancel := context.WithCancel(context.Background())
    cancel()

    err = client.Deregister(canceled)
    require.ErrorIs(t, err, context.Canceled)
    require.NotNil(t, client.handler.registration)
    response, err := client.handler.cli.Get(context.Background(), key)
    require.NoError(t, err)
    require.Len(t, response.Kvs, 1)
}

type keepAliveFailLease struct {
    clientv3.Lease
}

func (l keepAliveFailLease) KeepAlive(context.Context, clientv3.LeaseID) (<-chan *clientv3.LeaseKeepAliveResponse, error) {
    return nil, errors.New("keepalive start failed")
}

func TestRegisterUUIDFailureCreatesNoLeaseOrKV(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    client.handler.newInstanceID = func() (string, error) {
        return "", errors.New("random source failed")
    }

    _, err := client.Register(context.Background(), testEndpoint("user"))
    require.ErrorContains(t, err, "random source failed")
    require.Nil(t, client.handler.registration)
    response, getErr := client.handler.cli.Get(context.Background(), "", clientv3.WithPrefix())
    require.NoError(t, getErr)
    require.Empty(t, response.Kvs)
}

func TestRegisterKeepAliveFailureRevokesLeaseAndLeavesNoState(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    client.handler.newLease = func(etcdClient *clientv3.Client) clientv3.Lease {
        return keepAliveFailLease{Lease: clientv3.NewLease(etcdClient)}
    }

    _, err := client.Register(context.Background(), testEndpoint("user"))
    require.ErrorContains(t, err, "keepalive start failed")
    require.Nil(t, client.handler.registration)
    response, getErr := client.handler.cli.Get(context.Background(), "", clientv3.WithPrefix())
    require.NoError(t, getErr)
    require.Empty(t, response.Kvs)
}

func TestClosedClientRejectsRegistrationLifecycleOperations(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    require.NoError(t, client.Close(context.Background()))
    _, err := client.Register(context.Background(), testEndpoint("user"))
    require.ErrorIs(t, err, registry.ErrClientClosed)
    require.ErrorIs(t, client.Deregister(context.Background()), registry.ErrClientClosed)
    require.NoError(t, client.Close(context.Background()))
}
```

- [ ] **Step 2: Run the registration tests and verify signature/state failures**

Run:

```bash
go test ./registry/etcd -run 'Test(Register|Concurrent|TwoClients|Revoking|Deregister|ClosedClient)' -count=1
```

Expected: FAIL because the public signature, registration state, UUID generator, and ownership transaction are not implemented.

- [ ] **Step 3: Add final registration state to the handler**

Add these definitions in `registration.go` and fields in `handler.go`:

```go
type registrationState struct {
    endpoint registry.Endpoint
    key      string
    leaseID  clientv3.LeaseID
    lease    clientv3.Lease
    cancel   context.CancelFunc
}

type instanceIDGenerator func() (string, error)
type leaseFactory func(*clientv3.Client) clientv3.Lease

func generateUUIDv7() (string, error) {
    id, err := uuid.NewV7()
    if err != nil {
        return "", err
    }
    return id.String(), nil
}
```

Add to `handler`:

```go
registrationMu sync.Mutex
registration   *registrationState
closed         bool
newInstanceID  instanceIDGenerator
newLease       leaseFactory
cache          *endpointCache
```

Initialize the fields in `NewRegistry` without referencing `h` inside its own composite literal:

```go
h := &handler{
    conf:          conf,
    newInstanceID: generateUUIDv7,
    newLease:      clientv3.NewLease,
}
h.cache = newEndpointCache(h.createLoadBalancer)
```

Keep legacy cache fields only until Task 7 removes old methods, and mirror the successful registration endpoint into `currentEndpoint` until the new Discover/Watch/GetService cutover is complete.

- [ ] **Step 4: Implement atomic Register**

Replace the old list-oriented registration with:

```go
func (h *handler) register(ctx context.Context, input registry.Endpoint) (registry.Endpoint, error) {
    h.registrationMu.Lock()
    defer h.registrationMu.Unlock()
    if h.closed {
        return registry.Endpoint{}, registry.ErrClientClosed
    }
    if h.registration != nil {
        return registry.Endpoint{}, registry.ErrAlreadyRegistered
    }
    if input.InstanceID != "" {
        return registry.Endpoint{}, registry.ErrInvalidEndpoint
    }

    endpoint, err := normalizeEndpoint(input)
    if err != nil {
        return registry.Endpoint{}, err
    }
    endpoint.InstanceID, err = h.newInstanceID()
    if err != nil {
        return registry.Endpoint{}, fmt.Errorf("generate instance ID: %w", err)
    }
    key, err := buildInstanceKey(endpoint)
    if err != nil {
        return registry.Endpoint{}, err
    }
    value, err := sonic.Marshal(endpoint)
    if err != nil {
        return registry.Endpoint{}, fmt.Errorf("marshal endpoint: %w", err)
    }

    lease := h.newLease(h.cli)
    grant, err := lease.Grant(ctx, 10)
    if err != nil {
        _ = lease.Close()
        return registry.Endpoint{}, err
    }
    transaction, err := h.cli.Txn(ctx).
        If(clientv3.Compare(clientv3.Version(key), "=", 0)).
        Then(clientv3.OpPut(key, string(value), clientv3.WithLease(grant.ID))).
        Commit()
    if err != nil || !transaction.Succeeded {
        releaseLease(lease, grant.ID)
        if err != nil {
            return registry.Endpoint{}, err
        }
        return registry.Endpoint{}, registry.ErrInstanceIDConflict
    }

    keepAliveContext, cancel := context.WithCancel(context.Background())
    responses, err := lease.KeepAlive(keepAliveContext, grant.ID)
    if err != nil {
        cancel()
        releaseLease(lease, grant.ID)
        return registry.Endpoint{}, err
    }
    h.registration = &registrationState{
        endpoint: cloneEndpoint(endpoint),
        key:      key,
        leaseID:  grant.ID,
        lease:    lease,
        cancel:   cancel,
    }
    currentEndpoint := cloneEndpoint(endpoint)
    h.currentEndpoint = &currentEndpoint
    go consumeKeepAlive(keepAliveContext, responses)
    return cloneEndpoint(endpoint), nil
}

func consumeKeepAlive(ctx context.Context, responses <-chan *clientv3.LeaseKeepAliveResponse) {
    for {
        select {
        case _, ok := <-responses:
            if !ok {
                return
            }
        case <-ctx.Done():
            return
        }
    }
}
```

Define and use this bounded cleanup helper in every post-Grant failure path:

```go
const cleanupTimeout = 5 * time.Second

func releaseLease(lease clientv3.Lease, leaseID clientv3.LeaseID) {
    cleanupContext, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
    defer cancel()
    _, _ = lease.Revoke(cleanupContext, leaseID)
    _ = lease.Close()
}
```

- [ ] **Step 5: Implement ownership-safe Deregister and Close**

Use the lease comparison transaction exactly as follows:

```go
func (h *handler) deregister(ctx context.Context) error {
    h.registrationMu.Lock()
    defer h.registrationMu.Unlock()
    if h.closed {
        return registry.ErrClientClosed
    }
    if h.registration == nil {
        return registry.ErrNotRegistered
    }
    state := h.registration
    transaction, err := h.cli.Txn(ctx).
        If(clientv3.Compare(clientv3.LeaseValue(state.key), "=", state.leaseID)).
        Then(clientv3.OpDelete(state.key)).
        Commit()
    if err != nil {
        return err
    }
    h.releaseRegistrationLocked(state)
    h.registration = nil
    h.currentEndpoint = nil
    if !transaction.Succeeded {
        return registry.ErrRegistrationOwnershipLost
    }
    return nil
}

func (h *handler) releaseRegistrationLocked(state *registrationState) {
    state.cancel()
    releaseLease(state.lease, state.leaseID)
}
```

Implement Close as an idempotent terminal transition; do not clear registration after an uncertain Deregister network error:

```go
func (h *handler) close(ctx context.Context) error {
    h.registrationMu.Lock()
    defer h.registrationMu.Unlock()
    if h.closed {
        return nil
    }
    h.closed = true
    if h.cancelFuncWatch != nil {
        h.cancelFuncWatch()
        h.cancelFuncWatch = nil
    }
    if h.registration != nil {
        h.releaseRegistrationLocked(h.registration)
        h.registration = nil
        h.currentEndpoint = nil
    }
    if h.cli == nil {
        return nil
    }
    return h.cli.Close()
}
```

- [ ] **Step 6: Change the public Register/Deregister adapter**

In `registry/etcd/registry.go`:

```go
func (r *Registry) Register(ctx context.Context, endpoint registry.Endpoint) (registry.Endpoint, error) {
    return r.handler.register(ctx, endpoint)
}

func (r *Registry) Deregister(ctx context.Context) error {
    return r.handler.deregister(ctx)
}

func (r *Registry) Close(ctx context.Context) error {
    return r.handler.close(ctx)
}

func normalizeEndpoint(endpoint registry.Endpoint) (registry.Endpoint, error) {
    normalized := cloneEndpoint(endpoint)
    if err := normalized.Protocol.Validate(); err != nil {
        return registry.Endpoint{}, fmt.Errorf("%w: %v", registry.ErrInvalidEndpoint, err)
    }
    if normalized.Color == "" {
        normalized.Color = "clear"
    }
    return normalized, nil
}
```

- [ ] **Step 7: Run integration and race tests**

Run:

```bash
gofmt -w registry/etcd/handler.go registry/etcd/registry.go registry/etcd/registration.go registry/etcd/registration_test.go
go test -race ./registry/etcd -run 'Test(Register|Concurrent|TwoClients|Revoking|Deregister|ClosedClient)' -count=1
```

Expected: PASS, including two independent leased KVs and ownership-loss protection.

- [ ] **Step 8: Commit registration lifecycle**

```bash
git add registry/etcd/handler.go registry/etcd/registry.go registry/etcd/registration.go registry/etcd/registration_test.go
git commit -m "feat(registry): register independently leased instances"
```

### Task 5: Implement project-scoped Discover and atomic cache replacement

**Files:**
- Create: `registry/etcd/discovery.go`
- Create: `registry/etcd/discovery_test.go`
- Modify: `registry/etcd/registry.go`

- [ ] **Step 1: Write failing scope normalization tests**

Add to `discovery_test.go`:

```go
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
```

- [ ] **Step 2: Write failing Discover integration tests**

Add this helper and the integration tests to `discovery_test.go`; raw etcd writes use one `Endpoint` JSON per key:

```go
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
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    _, err = client.Register(context.Background(), testEndpoint("caller"))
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
```

- [ ] **Step 3: Verify the new tests fail**

Run:

```bash
go test ./registry/etcd -run 'Test(NormalizeScopes|Discover)' -count=1
```

Expected: FAIL because scope normalization and prefix Range discovery are not implemented.

- [ ] **Step 4: Implement scope normalization and Discover**

In `discovery.go`:

```go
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
```

Wire `Registry.Discover(ctx, additionalScopes...)` directly to this method.

- [ ] **Step 5: Run discovery tests under the race detector**

Run:

```bash
gofmt -w registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/registry.go
go test -race ./registry/etcd -run 'Test(NormalizeScopes|Discover)' -count=1
```

Expected: PASS.

- [ ] **Step 6: Commit discovery**

```bash
git add registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/registry.go
git commit -m "feat(registry): discover project-scoped instances"
```

### Task 6: Adapt Watch to single-instance PUT and key-only DELETE events

**Files:**
- Modify: `registry/etcd/discovery.go`
- Modify: `registry/etcd/discovery_test.go`
- Modify: `registry/etcd/registry.go`

- [ ] **Step 1: Write failing event application tests**

Add:

```go
func TestApplyWatchEventUpsertsOneInstanceAndDeletesByKey(t *testing.T) {
    handler := &handler{cache: newEndpointCache(func() registry.LoadBalancer {
        return registry.NewRoundRobinBalancer()
    })}
    endpoint := testEndpoint("user")
    endpoint.InstanceID = "one"
    key, err := buildInstanceKey(endpoint)
    require.NoError(t, err)
    value, err := sonic.Marshal(endpoint)
    require.NoError(t, err)

    err = handler.applyWatchEvent(&clientv3.Event{
        Type: clientv3.EventTypePut,
        Kv:   &mvccpb.KeyValue{Key: []byte(key), Value: value},
    })
    require.NoError(t, err)
    endpoints, _ := handler.cache.endpointsFor(serviceKey{Company: "acme", Project: "account", Service: "user"})
    require.Len(t, endpoints, 1)

    err = handler.applyWatchEvent(&clientv3.Event{
        Type: clientv3.EventTypeDelete,
        Kv:   &mvccpb.KeyValue{Key: []byte(key)},
    })
    require.NoError(t, err)
    endpoints, _ = handler.cache.endpointsFor(serviceKey{Company: "acme", Project: "account", Service: "user"})
    require.Empty(t, endpoints)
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
        userEndpoints, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "user",
        })
        orderEndpoints, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "order",
        })
        return len(userEndpoints) == 1 && len(orderEndpoints) == 1
    }, 5*time.Second, 50*time.Millisecond)

    wrongColor := testEndpoint("hidden")
    wrongColor.Color = "blue"
    putTestInstance(t, client.handler.cli, wrongColor, "hidden-id")
    require.Never(t, func() bool {
        hidden, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "hidden",
        })
        return len(hidden) != 0
    }, 500*time.Millisecond, 25*time.Millisecond)

    _, err = client.handler.cli.Delete(context.Background(), userKey)
    require.NoError(t, err)
    require.Eventually(t, func() bool {
        userEndpoints, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "user",
        })
        orderEndpoints, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "order",
        })
        return len(userEndpoints) == 0 && len(orderEndpoints) == 1
    }, 5*time.Second, 25*time.Millisecond)
}
```

- [ ] **Step 2: Run tests and verify old list decoding fails**

Run:

```bash
go test ./registry/etcd -run 'Test(ApplyWatchEvent|WatchUsesProjectPrefix)' -count=1
```

Expected: FAIL because the old Watch expects a service-level endpoint list and reads DELETE values.

- [ ] **Step 3: Implement Watch event application**

Add to `discovery.go`:

```go
func (h *handler) applyWatchEvent(event *clientv3.Event) error {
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
        h.cache.upsert(service, string(event.Kv.Key), endpoint)
    case clientv3.EventTypeDelete:
        h.cache.delete(service, string(event.Kv.Key))
    }
    return nil
}

func (h *handler) watch(ctx context.Context, additional []registry.DiscoveryScope) error {
    current, err := h.registeredEndpoint()
    if err != nil {
        return err
    }
    scopes, err := normalizeScopes(current, additional)
    if err != nil {
        return err
    }
    watchContext, cancel := context.WithCancel(context.Background())
    h.cancelFuncWatch = cancel
    for _, scope := range scopes {
        prefix, err := buildProjectPrefix(current, scope)
        if err != nil {
            cancel()
            return err
        }
        go h.watchPrefix(watchContext, prefix)
    }
    return nil
}

func (h *handler) watchPrefix(ctx context.Context, prefix string) {
    responses := h.cli.Watch(ctx, prefix, clientv3.WithPrefix())
    for response := range responses {
        if response.Err() != nil {
            return
        }
        for _, event := range response.Events {
            if err := h.applyWatchEvent(event); err != nil {
                return
            }
        }
    }
}
```

The caller-context, initial-revision handoff, repeat-Watch, and asynchronous error semantics remain deliberately unchanged for risks 2 and 3.

- [ ] **Step 4: Wire and verify Watch**

Wire `Registry.Watch(ctx, additionalScopes...)` to `handler.watch`. Then run:

```bash
gofmt -w registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/registry.go
go test -race ./registry/etcd -run 'Test(ApplyWatchEvent|WatchUsesProjectPrefix)' -count=1
```

Expected: PASS; DELETE succeeds with an empty event value.

- [ ] **Step 5: Commit Watch adaptation**

```bash
git add registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/registry.go
git commit -m "feat(registry): watch instance-level keys"
```

### Task 7: Finalize ServiceTarget selection and remove legacy implementation

**Files:**
- Modify: `registry/types.go`
- Modify: `registry/registry.go`
- Modify: `registry/etcd/handler.go`
- Modify: `registry/etcd/registry.go`
- Modify: `registry/etcd/discovery.go`
- Modify: `registry/etcd/discovery_test.go`
- Delete: `registry/etcd/helper.go`

- [ ] **Step 1: Write failing ServiceTarget and interface tests**

Add:

```go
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
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    _, err = client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    putTestInstance(t, client.handler.cli, testEndpoint("user"), "user-id")
    _, err = client.Discover(context.Background())
    require.NoError(t, err)

    selected, err := client.GetService(context.Background(), registry.ServiceTarget{Service: "user"})
    require.NoError(t, err)
    require.Equal(t, "user-id", selected.InstanceID)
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
```

- [ ] **Step 2: Run tests and verify target/cutover failures**

Run:

```bash
go test ./registry/... -run 'Test(NormalizeServiceTarget|GetService|ClosedClient)' -count=1
```

Expected: FAIL because GetService still uses legacy options or `normalizeServiceTarget` is missing; the interface assertion also fails until all signatures match.

- [ ] **Step 3: Implement target normalization and selection**

Add:

```go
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
    current, err := h.registeredEndpoint()
    if err != nil {
        return registry.Endpoint{}, err
    }
    service, err := normalizeServiceTarget(current, target)
    if err != nil {
        return registry.Endpoint{}, err
    }
    endpoints, loadBalancer := h.cache.endpointsFor(service)
    if len(endpoints) == 0 || loadBalancer == nil {
        return registry.Endpoint{}, registry.ErrServiceNotFound
    }
    selected := loadBalancer.Select(endpoints)
    if selected == nil {
        return registry.Endpoint{}, registry.ErrServiceNotFound
    }
    return cloneEndpoint(*selected), nil
}
```

The local slice returned by `endpointsFor` is intentionally detached because the current round-robin balancer sorts its input.

- [ ] **Step 4: Complete the public cutover and delete legacy state**

Perform all of the following in one compile-preserving edit:

- Change `Registry.GetService` to accept `registry.ServiceTarget`.
- Remove `ServiceOpt`, `ServiceOption`, `WithGetOptComProj`, `GetServiceOpt`, `GetServiceOption`, `WithGetCompany`, and `WithGetProject` from `registry/types.go`.
- Remove obsolete errors `ErrEmptyService`, `ErrEmptyServices`, `ErrEmptyCompanyOrProject`, `ErrCurrentEndpointNil`, and `ErrComProjEmpty` from `registry/registry.go` after `rg` confirms no references.
- Remove `currentEndpoint`, `endpoints`, `lock`, global `lease`, and global `leaseID` from `handler`.
- Move `createLoadBalancer` from `helper.go` to `handler.go`.
- Delete the old list marshal/unmarshal, GET-list, PUT-list, service Watch, and option-based GetService code by deleting `helper.go` and the replaced sections of `handler.go`.
- Keep `Endpoint.ID()` because it remains a public helper, but do not call it when constructing etcd keys.
- Add `var _ registry.Client = (*Registry)(nil)` to `registry/etcd/registry.go`.

- [ ] **Step 5: Run focused tests and compile all packages**

Run:

```bash
gofmt -w registry/registry.go registry/types.go registry/etcd/handler.go registry/etcd/registry.go registry/etcd/discovery.go registry/etcd/discovery_test.go
go test -race ./registry/... -count=1
go test ./... -run '^$'
```

Expected: Registry tests PASS with no race; every repository package compiles against the breaking interface.

- [ ] **Step 6: Commit the final API cutover**

```bash
git add registry/registry.go registry/types.go registry/etcd/handler.go registry/etcd/registry.go registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/helper.go
git commit -m "refactor(registry): finalize instance-level client API"
```

### Task 8: Update documentation and run the full verification matrix

**Files:**
- Modify: `registry/README.md`
- Modify: `registry/etcd/README.md`

- [ ] **Step 1: Rewrite the public examples to use returned registration state**

Both READMEs must show this exact lifecycle:

```go
registered, err := client.Register(ctx, registry.Endpoint{
    Env:      "prod",
    Cluster:  "china",
    Company:  "mycompany",
    Project:  "myproject",
    Service:  "user-service",
    Protocol: registry.ProtocolTypeHttp,
    Ip:       "192.168.1.100",
    Port:     8080,
})
if err != nil {
    log.Fatal(err)
}
log.Printf("registered instance %s", registered.InstanceID)
defer client.Deregister(ctx)

_, err = client.Discover(ctx, registry.DiscoveryScope{
    Company: "shared-company",
    Project: "shared-project",
})
if err != nil {
    log.Fatal(err)
}
if err := client.Watch(ctx); err != nil {
    log.Fatal(err)
}

endpoint, err := client.GetService(ctx, registry.ServiceTarget{Service: "order-service"})
```

Document that input `InstanceID` must be empty, UUID v7 is generated by Registry, current scope is always discovered, Color cannot be overridden, and keys contain neither a fixed namespace nor schema/API route version.

- [ ] **Step 2: Remove all legacy API examples and terminology**

Run:

```bash
rg -n 'ServiceOption|WithGetOptComProj|GetServiceOption|WithGetCompany|WithGetProject|Deregister\(ctx,|Discover\(ctx, \[\]|Watch\(ctx, \[\]' registry/README.md registry/etcd/README.md
```

Expected: no matches after editing.

- [ ] **Step 3: Run formatting, tests, race tests, and vet**

Run:

```bash
gofmt -w registry/*.go registry/etcd/*.go
go test ./registry/... -count=1
go test -race ./registry/... -count=1
go vet ./registry/...
go test ./... -count=1
```

Expected: every command exits 0; Registry integration tests pass against embedded etcd; the full repository remains green.

- [ ] **Step 4: Inspect the final diff for forbidden legacy behavior**

Run:

```bash
rg -n 'marshalEndpoints|unmarshalEndpoints|putEndpoints|getEndpoints|ServiceOption|GetServiceOption|currentEndpoint|endpoints\s+registry.CompanyRegistry' registry --glob '*.go'
git diff --check
git status --short
```

Expected: the legacy search has no matches, `git diff --check` exits 0, and status lists only intended Registry source/test/doc changes.

- [ ] **Step 5: Commit documentation**

```bash
git add registry/README.md registry/etcd/README.md
git commit -m "docs(registry): document instance-level registration"
```

- [ ] **Step 6: Record final verification evidence**

Run:

```bash
git status --short
git log --oneline -8
```

Expected: clean worktree and the task commits listed in execution order.
