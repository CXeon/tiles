package configctl

import (
	"strings"
	"testing"

	"github.com/CXeon/tiles/config"
	"github.com/stretchr/testify/require"
)

func TestProtocolBuildsV1KeysAndDefaultsScope(t *testing.T) {
	scope := config.Scope{
		Env: "prod", Cluster: "china", Company: "acme", Project: "account",
		Service: "user",
	}
	normalized, err := normalizeScope(scope)
	require.NoError(t, err)
	require.Equal(t, "clear", normalized.Color)
	require.Equal(t, "application", normalized.Namespace)

	active, err := activeKey(normalized)
	require.NoError(t, err)
	require.Equal(t, "/configctl/v1/prod/china/acme/account/active", active)

	cfgKey, err := configKey(normalized, releaseOne)
	require.NoError(t, err)
	require.Equal(t, "/configctl/v1/prod/china/acme/account/releases/"+releaseOne+"/user/clear/application", cfgKey)
}

func TestProtocolRejectsMalformedScopesAndReleaseIDs(t *testing.T) {
	base := testScope()
	for _, tc := range []struct {
		name  string
		scope config.Scope
	}{
		{"empty env", config.Scope{Cluster: "china", Company: "acme", Project: "account", Service: "user"}},
		{"dotdot project", config.Scope{Env: "prod", Cluster: "china", Company: "acme", Project: "..", Service: "user"}},
		{"slash in service", config.Scope{Env: "prod", Cluster: "china", Company: "acme", Project: "account", Service: "a/b"}},
		{"leading dash color", config.Scope{Env: "prod", Cluster: "china", Company: "acme", Project: "account", Service: "user", Color: "-blue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := normalizeScope(tc.scope)
			require.ErrorIs(t, err, errInvalidScope)
		})
	}

	for _, id := range []string{"", "abc123", strings.Repeat("A", 40), strings.Repeat("1", 41), strings.Repeat("g", 64)} {
		require.ErrorIs(t, validateReleaseID(id), errInvalidRelease)
		_, err := configKey(base, id)
		require.ErrorIs(t, err, errInvalidRelease)
	}
}

func TestProtocolDecodeObjectRejectsNonObjectAndTrailingTokens(t *testing.T) {
	for _, payload := range []string{`[1,2,3]`, `null`, `{"a":1} {"b":2}`, `{"a":1} ]`} {
		_, err := decodeObject([]byte(payload))
		require.ErrorIs(t, err, errInvalidPayload)
	}
	obj, err := decodeObject([]byte("{\"a\":1}\n"))
	require.NoError(t, err)
	require.Equal(t, map[string]any{"a": int64(1)}, obj)
}
