package configdist

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const releaseOne = "1111111111111111111111111111111111111111"

func requireValue[T any](t *testing.T, value T, err error) T {
	t.Helper()
	require.NoError(t, err)
	return value
}

func TestRuntimeScopeBuildsReleaseKeys(t *testing.T) {
	scope := RuntimeScope{
		ProjectScope: ProjectScope{Env: "prod", Cluster: "china", Company: "acme", Project: "account"},
		Service:      "user", Color: "blue", Namespace: "application",
	}
	active, err := ActiveKey(scope.ProjectScope)
	require.Equal(t, "/tiles/config/v1/prod/china/acme/account/active", requireValue(t, active, err))
	manifest, err := ManifestKey(scope.ProjectScope, releaseOne)
	require.Equal(t, "/tiles/config/v1/prod/china/acme/account/releases/"+releaseOne+"/manifest", requireValue(t, manifest, err))
	config, err := ConfigKey(scope, releaseOne)
	require.Equal(t, "/tiles/config/v1/prod/china/acme/account/releases/"+releaseOne+"/user/blue/application", requireValue(t, config, err))
}

func TestRuntimeScopeDefaultsAndRejectsEmptySegments(t *testing.T) {
	scope := RuntimeScope{ProjectScope: ProjectScope{Env: "prod", Cluster: "china", Company: "acme", Project: "account"}, Service: "user"}
	normalized, err := scope.Normalize()
	require.NoError(t, err)
	require.Equal(t, "clear", normalized.Color)
	require.Equal(t, "application", normalized.Namespace)
	_, err = (RuntimeScope{}).Normalize()
	require.ErrorIs(t, err, ErrInvalidScope)
}

func TestReleaseKeysRejectShortOrUppercaseIDs(t *testing.T) {
	scope := ProjectScope{Env: "prod", Cluster: "china", Company: "acme", Project: "account"}
	for _, releaseID := range []string{"abc123", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		_, err := ManifestKey(scope, releaseID)
		require.ErrorIs(t, err, ErrInvalidRelease)
	}
}
