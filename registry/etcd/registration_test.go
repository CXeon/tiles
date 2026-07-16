package etcd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/CXeon/tiles/registry"
	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestRegisterGeneratesUUIDV4AndStoresOneEndpoint(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	client := newTestRegistry(t, endpoints)

	registered, err := client.Register(context.Background(), testEndpoint("user"))
	require.NoError(t, err)
	parsed, err := uuid.Parse(registered.InstanceID)
	require.NoError(t, err)
	require.Equal(t, uuid.Version(4), parsed.Version())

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
	client := newTestRegistry(t, endpoints)
	endpoint := testEndpoint("user")
	endpoint.InstanceID = "caller-owned"

	_, err := client.Register(context.Background(), endpoint)
	require.ErrorIs(t, err, registry.ErrInvalidEndpoint)
	response, getErr := client.handler.cli.Get(context.Background(), "prod/", clientv3.WithPrefix())
	require.NoError(t, getErr)
	require.Empty(t, response.Kvs)
	leases, leaseErr := client.handler.cli.Leases(context.Background())
	require.NoError(t, leaseErr)
	require.Empty(t, leases.Leases)
}

func TestRegisterRejectsRepeatedClientAndGeneratedIDConflict(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	first := newTestRegistry(t, endpoints)
	second := newTestRegistry(t, endpoints)
	fixed := "550e8400-e29b-41d4-a716-446655440000"
	first.handler.newInstanceID = func() (string, error) { return fixed, nil }
	second.handler.newInstanceID = func() (string, error) { return fixed, nil }

	_, err := first.Register(context.Background(), testEndpoint("user"))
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
	fixed := "550e8400-e29b-41d4-a716-446655440000"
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

	response, err := first.handler.cli.Get(context.Background(), "prod/", clientv3.WithPrefix())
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
	fixed := "550e8400-e29b-41d4-a716-446655440000"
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
	response, getErr := client.handler.cli.Get(context.Background(), "prod/", clientv3.WithPrefix())
	require.NoError(t, getErr)
	require.Empty(t, response.Kvs)
	leases, leaseErr := client.handler.cli.Leases(context.Background())
	require.NoError(t, leaseErr)
	require.Empty(t, leases.Leases)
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
	response, getErr := client.handler.cli.Get(context.Background(), "prod/", clientv3.WithPrefix())
	require.NoError(t, getErr)
	require.Empty(t, response.Kvs)
	require.Eventually(t, func() bool {
		leases, leaseErr := client.handler.cli.Leases(context.Background())
		return leaseErr == nil && len(leases.Leases) == 0
	}, 5*time.Second, 25*time.Millisecond)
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
