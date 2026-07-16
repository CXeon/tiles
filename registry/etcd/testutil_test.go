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

func currentGeneration(t *testing.T, client *Registry) uint64 {
	t.Helper()
	client.handler.registrationMu.Lock()
	defer client.handler.registrationMu.Unlock()
	require.NotNil(t, client.handler.registration)
	return client.handler.registration.generation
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
