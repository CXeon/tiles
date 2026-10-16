package configdist

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEncodeIsDeterministicAndChecksumMatches(t *testing.T) {
	left := map[string]any{"server": map[string]any{"port": float64(8081)}, "enabled": true}
	right := map[string]any{"enabled": true, "server": map[string]any{"port": float64(8081)}}
	leftJSON, err := Encode(left)
	require.NoError(t, err)
	rightJSON, err := Encode(right)
	require.NoError(t, err)
	require.Equal(t, leftJSON, rightJSON)
	require.Len(t, Checksum(leftJSON), 64)
}

func TestDecodeObjectRejectsArrayRoot(t *testing.T) {
	_, err := DecodeObject([]byte(`["not", "an", "object"]`))
	require.ErrorIs(t, err, ErrInvalidPayload)
}

func TestManifestValidateRejectsMismatchedOrUnsortedEntries(t *testing.T) {
	manifest := Manifest{
		SchemaVersion: 1,
		ReleaseID:     releaseOne,
		SourceCommit:  releaseOne,
		Scope:         ProjectScope{Env: "prod", Cluster: "china", Company: "acme", Project: "account"},
		CreatedAt:     time.Unix(100, 0).UTC(),
		Entries: []ManifestEntry{
			{Service: "user", Color: "clear", Namespace: "logging", SHA256: strings.Repeat("a", 64), Size: 2},
			{Service: "user", Color: "clear", Namespace: "application", SHA256: strings.Repeat("b", 64), Size: 2},
		},
	}
	require.ErrorIs(t, manifest.Validate(), ErrInvalidPayload)
	manifest.Entries[0], manifest.Entries[1] = manifest.Entries[1], manifest.Entries[0]
	manifest.SourceCommit = strings.Repeat("2", 40)
	require.ErrorIs(t, manifest.Validate(), ErrInvalidPayload)
}
