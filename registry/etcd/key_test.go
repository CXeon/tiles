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
	endpoint.InstanceID = "550e8400-e29b-41d4-a716-446655440000"
	endpoint.Cluster = ""

	_, err := buildInstanceKey(endpoint)
	require.ErrorIs(t, err, registry.ErrInvalidEndpoint)
}

func TestParseInstanceKeyRejectsWrongShape(t *testing.T) {
	_, _, err := parseInstanceKey("prod/china/acme/account/http/clear/user/not-instances/id")
	require.Error(t, err)
}
