package kv_store

import "testing"

func TestKVKeyFromZKPathMatchesOtherStoreKeyFormat(t *testing.T) {
	zkPath := "/traefik/http/services/prod.china.acme.api.http.blue/loadbalancer/servers/0/url"
	want := "traefik/http/services/prod.china.acme.api.http.blue/loadbalancer/servers/0/url"

	if got := kvKeyFromZKPath(zkPath); got != want {
		t.Fatalf("kvKeyFromZKPath(%q) = %q, want %q", zkPath, got, want)
	}
}
