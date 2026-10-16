package etcd

import (
	"testing"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/stretchr/testify/require"
)

// mustSnapshot builds a snapshot of payload under releaseOne.
func mustSnapshot(t *testing.T, payload string) *snapshot {
	t.Helper()
	return mustSnapshotWithRelease(t, releaseOne, payload)
}

// changeKeys extracts the keys of every change, preserving event order.
func changeKeys(event *config.ChangeEvent) []string {
	keys := make([]string, 0, len(event.Changes))
	for _, change := range event.Changes {
		keys = append(keys, change.Key)
	}
	return keys
}

// changeTypes extracts the change types of every change, preserving event order.
func changeTypes(event *config.ChangeEvent) []config.ChangeType {
	types := make([]config.ChangeType, 0, len(event.Changes))
	for _, change := range event.Changes {
		types = append(types, change.ChangeType)
	}
	return types
}

func TestSnapshotReadsNestedValuesAndUnmarshals(t *testing.T) {
	payload := []byte(`{"database":{"host":"mysql.internal","port":3306},"enabled":"true"}`)
	snap, err := newSnapshot("1111111111111111111111111111111111111111", payload, false, time.Unix(100, 0))
	require.NoError(t, err)
	require.Equal(t, "mysql.internal", snap.getString("database.host"))
	require.Equal(t, 3306, snap.getInt("database.port"))
	require.True(t, snap.getBool("enabled"))
	var database struct {
		Host string `mapstructure:"host"`
		Port int    `mapstructure:"port"`
	}
	require.NoError(t, snap.unmarshalKey("database", &database))
	require.Equal(t, "mysql.internal", database.Host)
}

func TestDiffSnapshotsReturnsSortedLeafChanges(t *testing.T) {
	oldSnap := mustSnapshot(t, `{"a":1,"nested":{"remove":true,"same":"x"}}`)
	newSnap := mustSnapshot(t, `{"a":2,"nested":{"add":"y","same":"x"}}`)
	event := diffSnapshots(oldSnap, newSnap)
	require.Equal(t, []string{"a", "nested.add", "nested.remove"}, changeKeys(event))
	require.Equal(t, []config.ChangeType{config.ChangeTypeModified, config.ChangeTypeAdded, config.ChangeTypeDeleted}, changeTypes(event))
}

func TestSnapshotUnmarshalErrorDoesNotLeakValue(t *testing.T) {
	snap := mustSnapshot(t, `{"database":{"password":"actual-secret"}}`)
	var target struct {
		Database struct {
			Password int `mapstructure:"password"`
		} `mapstructure:"database"`
	}
	err := snap.unmarshal(&target)
	require.ErrorIs(t, err, ErrDecodeConfig)
	require.NotContains(t, err.Error(), "actual-secret")
}
