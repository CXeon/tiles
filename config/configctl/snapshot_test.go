package configctl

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
	payload := []byte(`{"database":{"host":"mysql.internal","port":3306,"timeout":"5s","tags":"a,b"},"enabled":"true","ratio":1.5,"nullable":null}`)
	snap, err := newSnapshot("1111111111111111111111111111111111111111", payload, false, time.Unix(100, 0))
	require.NoError(t, err)

	require.True(t, snap.has("database.host"))
	require.True(t, snap.has("nullable"))
	require.False(t, snap.has(""))
	require.False(t, snap.has("database..host"))
	require.False(t, snap.has(".database"))
	require.False(t, snap.has("missing"))

	host, err := snap.getString("database.host")
	require.NoError(t, err)
	require.Equal(t, "mysql.internal", host)

	port, err := snap.getInt("database.port")
	require.NoError(t, err)
	require.Equal(t, 3306, port)

	enabled, err := snap.getBool("enabled")
	require.NoError(t, err)
	require.True(t, enabled)

	ratio, err := snap.getFloat64("ratio")
	require.NoError(t, err)
	require.Equal(t, 1.5, ratio)

	// Container values returned by get are deep-copied.
	dbVal, err := snap.get("database")
	require.NoError(t, err)
	dbVal.(map[string]any)["host"] = "mutated"
	hostAgain, err := snap.getString("database.host")
	require.NoError(t, err)
	require.Equal(t, "mysql.internal", hostAgain)

	var database struct {
		Host    string        `mapstructure:"host"`
		Port    int           `mapstructure:"port"`
		Timeout time.Duration `mapstructure:"timeout"`
		Tags    []string      `mapstructure:"tags"`
	}
	require.NoError(t, snap.unmarshalKey("database", &database))
	require.Equal(t, "mysql.internal", database.Host)
	require.Equal(t, 3306, database.Port)
	require.Equal(t, 5*time.Second, database.Timeout)
	require.Equal(t, []string{"a", "b"}, database.Tags)

	// Missing or null key returns ErrKeyNotFound.
	require.ErrorIs(t, snap.unmarshalKey("missing", &database), config.ErrKeyNotFound)
	require.ErrorIs(t, snap.unmarshalKey("nullable", &database), config.ErrKeyNotFound)
}

func TestSnapshotTypeMismatchAndMissingKeysDoNotLeakValues(t *testing.T) {
	snap := mustSnapshot(t, `{"secret":"super-secret-value","floatVal":3.14,"obj":{"k":"v"},"arr":[1,2],"nullable":null}`)

	_, err := snap.get("absent")
	require.ErrorIs(t, err, config.ErrKeyNotFound)

	_, err = snap.getInt("secret")
	require.ErrorIs(t, err, config.ErrTypeMismatch)
	require.NotContains(t, err.Error(), "super-secret-value")

	_, err = snap.getInt("floatVal")
	require.ErrorIs(t, err, config.ErrTypeMismatch)

	_, err = snap.getBool("secret")
	require.ErrorIs(t, err, config.ErrTypeMismatch)
	require.NotContains(t, err.Error(), "super-secret-value")

	_, err = snap.getFloat64("secret")
	require.ErrorIs(t, err, config.ErrTypeMismatch)
	require.NotContains(t, err.Error(), "super-secret-value")

	_, err = snap.getString("obj")
	require.ErrorIs(t, err, config.ErrTypeMismatch)
	_, err = snap.getString("arr")
	require.ErrorIs(t, err, config.ErrTypeMismatch)
	_, err = snap.getString("nullable")
	require.ErrorIs(t, err, config.ErrTypeMismatch)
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

func TestSnapshotPreservesExactInt64AndLargeIntegerFormatting(t *testing.T) {
	snap := mustSnapshot(t, `{"app_id":1000001,"snowflake":1845678901234567890,"ratio":1.5}`)

	appIDStr, err := snap.getString("app_id")
	require.NoError(t, err)
	require.Equal(t, "1000001", appIDStr)

	snowStr, err := snap.getString("snowflake")
	require.NoError(t, err)
	require.Equal(t, "1845678901234567890", snowStr)

	snowInt, err := snap.getInt("snowflake")
	require.NoError(t, err)
	require.Equal(t, 1845678901234567890, snowInt)

	var target struct {
		AppID     int64   `mapstructure:"app_id"`
		Snowflake int64   `mapstructure:"snowflake"`
		Ratio     float64 `mapstructure:"ratio"`
	}
	require.NoError(t, snap.unmarshal(&target))
	require.Equal(t, int64(1000001), target.AppID)
	require.Equal(t, int64(1845678901234567890), target.Snowflake)
	require.Equal(t, 1.5, target.Ratio)
}
