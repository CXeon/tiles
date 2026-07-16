package etcd

import (
	"context"
	"fmt"
	"time"

	"github.com/CXeon/tiles/registry"
	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const (
	registrationTTL = 10
	cleanupTimeout  = 5 * time.Second
)

type registrationState struct {
	endpoint   registry.Endpoint
	key        string
	leaseID    clientv3.LeaseID
	lease      clientv3.Lease
	cancel     context.CancelFunc
	generation uint64
}

type instanceIDGenerator func() (string, error)
type leaseFactory func(*clientv3.Client) clientv3.Lease

func generateUUID() (string, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

func releaseLease(lease clientv3.Lease, leaseID clientv3.LeaseID) {
	cleanupContext, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_, _ = lease.Revoke(cleanupContext, leaseID)
	_ = lease.Close()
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
	grant, err := lease.Grant(ctx, registrationTTL)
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
	h.nextGeneration++
	generation := h.nextGeneration
	h.cache.reset(generation)
	h.registration = &registrationState{
		endpoint:   cloneEndpoint(endpoint),
		key:        key,
		leaseID:    grant.ID,
		lease:      lease,
		cancel:     cancel,
		generation: generation,
	}
	go consumeKeepAlive(keepAliveContext, responses)
	return cloneEndpoint(endpoint), nil
}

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
	h.cache.reset(0)
	if !transaction.Succeeded {
		return registry.ErrRegistrationOwnershipLost
	}
	return nil
}

func (h *handler) releaseRegistrationLocked(state *registrationState) {
	state.cancel()
	releaseLease(state.lease, state.leaseID)
}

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
	}
	h.cache.reset(0)
	if h.cli == nil {
		return nil
	}
	return h.cli.Close()
}
