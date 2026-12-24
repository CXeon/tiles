package viper

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadFileSnapshotRequiresExistingFileAndSanitizesParseErrors(t *testing.T) {
	t.Run("missing config file returns error", func(t *testing.T) {
		dir := t.TempDir()
		snap, resolved, err := loadFileSnapshot(Config{
			ConfigPaths: []string{dir},
			ConfigName:  "missing",
			ConfigType:  "yaml",
		})
		require.Error(t, err)
		assert.Nil(t, snap)
		assert.Empty(t, resolved)
	})

	t.Run("empty config name returns error", func(t *testing.T) {
		snap, resolved, err := loadFileSnapshot(Config{
			ConfigPaths: []string{t.TempDir()},
			ConfigType:  "yaml",
		})
		require.Error(t, err)
		assert.Nil(t, snap)
		assert.Empty(t, resolved)
	})

	t.Run("corrupt yaml returns sanitized parse error without secret", func(t *testing.T) {
		const secret = "super-secret-value"
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte("secret: [\""+secret+"\"\n"), 0o600))

		snap, resolved, err := loadFileSnapshot(Config{
			ConfigPaths: []string{dir},
			ConfigName:  "config",
			ConfigType:  "yaml",
		})
		require.Error(t, err)
		assert.Nil(t, snap)
		assert.Empty(t, resolved)
		assert.False(t, strings.Contains(err.Error(), secret), "parse error leaked config content: %v", err)

		snapAt, errAt := loadFileSnapshotAt(path, "yaml")
		require.Error(t, errAt)
		assert.Nil(t, snapAt)
		assert.False(t, strings.Contains(errAt.Error(), secret), "parse error leaked config content: %v", errAt)
	})

	t.Run("empty and comment-only yaml produce non-nil empty snapshot", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			content string
		}{
			{name: "empty file", content: ""},
			{name: "comment only", content: "# only comments\n# no keys here\n"},
			{name: "empty map", content: "{}\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "config.yaml")
				require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))

				snap, resolved, err := loadFileSnapshot(Config{
					ConfigPaths: []string{dir},
					ConfigName:  "config",
					ConfigType:  "yaml",
				})
				require.NoError(t, err)
				require.NotNil(t, snap)
				require.NotNil(t, snap.fileData)
				assert.Empty(t, snap.fileData)
				assert.Equal(t, filepath.Clean(path), resolved)
			})
		}
	})

	t.Run("normal yaml returns abs resolved path, lowercased keys, and reloads at exact path", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		path := filepath.Join(dir, "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte("Server:\n  Port: 8080\n"), 0o600))

		// Leave ConfigPaths and ConfigType empty to exercise defaults (["."] and "yaml").
		snap, resolved, err := loadFileSnapshot(Config{
			ConfigName: "config",
		})
		require.NoError(t, err)
		require.NotNil(t, snap)
		assert.True(t, filepath.IsAbs(resolved))
		wantAbs, err := filepath.Abs(path)
		require.NoError(t, err)
		assert.Equal(t, wantAbs, resolved)
		assert.True(t, snap.has("server.port"))
		assert.True(t, snap.has("Server.Port"))

		port, err := snap.getInt("server.port", nil)
		require.NoError(t, err)
		assert.Equal(t, 8080, port)

		// Modify and reload via loadFileSnapshotAt.
		require.NoError(t, os.WriteFile(path, []byte("Server:\n  Port: 9090\n"), 0o600))
		reloaded, err := loadFileSnapshotAt(resolved, "yaml")
		require.NoError(t, err)
		port, err = reloaded.getInt("server.port", nil)
		require.NoError(t, err)
		assert.Equal(t, 9090, port)
		// Original snapshot must remain immutable.
		oldPort, err := snap.getInt("server.port", nil)
		require.NoError(t, err)
		assert.Equal(t, 8080, oldPort)
	})
}

func TestSnapshotLookupRejectsMalformedPathsAndUndeclaredEnvKeys(t *testing.T) {
	dir := t.TempDir()
	yamlContent := `
database:
  host: localhost
  password: ""
  options:
    - mode: read
    - mode: write
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o600))

	snap, _, err := loadFileSnapshot(Config{
		ConfigPaths: []string{dir},
		ConfigName:  "config",
		ConfigType:  "yaml",
	})
	require.NoError(t, err)

	procEnv := map[string]string{
		"APP_DATABASE":          "scalar-should-be-ignored",
		"APP_DATABASE_PASSWORD": "env-password",
		"APP_UNDECLARED_KEY":    "should-not-exist",
	}
	env := newEnvResolver("APP", false, map[string]string{
		"APP_ENVFILE_ONLY": "from-envfile",
	})
	env.lookupEnv = func(k string) (string, bool) {
		v, ok := procEnv[k]
		return v, ok
	}

	t.Run("malformed paths return false and ErrKeyNotFound", func(t *testing.T) {
		for _, badKey := range []string{"", ".a", "a.", "a..b", "database.", ".database", "database..host"} {
			assert.False(t, snap.has(badKey), "expected has(%q) == false", badKey)
			val, err := snap.get(badKey, env)
			assert.ErrorIs(t, err, config.ErrKeyNotFound, "key=%q", badKey)
			assert.Nil(t, val)
		}
	})

	t.Run("undeclared env and envfile keys are ignored", func(t *testing.T) {
		for _, undeclared := range []string{"undeclared.key", "envfile.only"} {
			assert.False(t, snap.has(undeclared))
			val, err := snap.get(undeclared, env)
			assert.ErrorIs(t, err, config.ErrKeyNotFound)
			assert.Nil(t, val)

			s, err := snap.getString(undeclared, env)
			assert.ErrorIs(t, err, config.ErrKeyNotFound)
			assert.Empty(t, s)
		}
	})

	t.Run("object container is not replaced by scalar env and returns deep copy with leaf env overrides", func(t *testing.T) {
		raw, err := snap.get("database", env)
		require.NoError(t, err)
		dbMap, ok := raw.(map[string]any)
		require.True(t, ok, "expected map[string]any, got %T", raw)
		assert.Equal(t, "localhost", dbMap["host"])
		assert.Equal(t, "env-password", dbMap["password"])

		// Mutate returned map and nested slice/map in place.
		dbMap["host"] = "mutated-host"
		dbMap["injected"] = "bad"
		opts, ok := dbMap["options"].([]any)
		require.True(t, ok)
		require.Len(t, opts, 2)
		firstOpt, ok := opts[0].(map[string]any)
		require.True(t, ok)
		firstOpt["mode"] = "mutated-mode"
		opts[1] = "mutated-item"

		// Re-reading from snapshot must return unpolluted original values.
		rawAgain, err := snap.get("database", env)
		require.NoError(t, err)
		dbAgain, ok := rawAgain.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "localhost", dbAgain["host"])
		assert.Equal(t, "env-password", dbAgain["password"])
		_, hasInjected := dbAgain["injected"]
		assert.False(t, hasInjected)
		optsAgain, ok := dbAgain["options"].([]any)
		require.True(t, ok)
		require.Len(t, optsAgain, 2)
		assert.Equal(t, map[string]any{"mode": "read"}, optsAgain[0])
		assert.Equal(t, map[string]any{"mode": "write"}, optsAgain[1])
	})
}

func TestSnapshotTypedGettersAndBoundaryTypeMismatch(t *testing.T) {
	t.Run("valid conversions", func(t *testing.T) {
		snap := &snapshot{
			fileData: map[string]any{
				"str":       "hello",
				"int_num":   42,
				"int_f":     3.0,
				"int_str":   "8080",
				"int_hex":   "0x10",
				"int_oct":   "010",
				"bool_t":    true,
				"bool_st":   "true",
				"bool_s1":   "1",
				"bool_sf":   "false",
				"float_i":   7,
				"float_u":   uint(9),
				"float_f":   3.14,
				"float_f32": float32(2.5),
				"float_s":   "6.28",
				"int64_v":   int64(123),
				"uint64_v":  uint64(456),
			},
		}

		vStr, err := snap.getString("str", nil)
		require.NoError(t, err)
		assert.Equal(t, "hello", vStr)

		vStr, err = snap.getString("int_num", nil)
		require.NoError(t, err)
		assert.Equal(t, "42", vStr)

		vStr, err = snap.getString("bool_t", nil)
		require.NoError(t, err)
		assert.Equal(t, "true", vStr)

		vStr, err = snap.getString("float_f", nil)
		require.NoError(t, err)
		assert.Equal(t, "3.14", vStr)

		for _, tc := range []struct {
			key  string
			want int
		}{
			{"int_num", 42},
			{"int_f", 3},
			{"int_str", 8080},
			{"int_hex", 16},
			{"int_oct", 8},
			{"int64_v", 123},
			{"uint64_v", 456},
		} {
			got, err := snap.getInt(tc.key, nil)
			require.NoError(t, err, "key=%s", tc.key)
			assert.Equal(t, tc.want, got, "key=%s", tc.key)
		}

		for _, tc := range []struct {
			key  string
			want bool
		}{
			{"bool_t", true},
			{"bool_st", true},
			{"bool_s1", true},
			{"bool_sf", false},
		} {
			got, err := snap.getBool(tc.key, nil)
			require.NoError(t, err, "key=%s", tc.key)
			assert.Equal(t, tc.want, got, "key=%s", tc.key)
		}

		for _, tc := range []struct {
			key  string
			want float64
		}{
			{"float_i", 7},
			{"float_u", 9},
			{"float_f", 3.14},
			{"float_f32", 2.5},
			{"float_s", 6.28},
		} {
			got, err := snap.getFloat64(tc.key, nil)
			require.NoError(t, err, "key=%s", tc.key)
			assert.Equal(t, tc.want, got, "key=%s", tc.key)
		}
	})

	t.Run("yaml null behavior without and with env override", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("nullable: null\noverridden: null\n"), 0o600))
		snap, _, err := loadFileSnapshot(Config{
			ConfigPaths: []string{dir},
			ConfigName:  "config",
			ConfigType:  "yaml",
		})
		require.NoError(t, err)

		env := newEnvResolver("APP", false, map[string]string{
			"APP_OVERRIDDEN": "123",
		})
		env.lookupEnv = func(string) (string, bool) { return "", false }

		assert.True(t, snap.has("nullable"))
		val, err := snap.get("nullable", env)
		require.NoError(t, err)
		assert.Nil(t, val)

		_, err = snap.getString("nullable", env)
		assert.ErrorIs(t, err, config.ErrTypeMismatch)
		_, err = snap.getInt("nullable", env)
		assert.ErrorIs(t, err, config.ErrTypeMismatch)
		_, err = snap.getBool("nullable", env)
		assert.ErrorIs(t, err, config.ErrTypeMismatch)
		_, err = snap.getFloat64("nullable", env)
		assert.ErrorIs(t, err, config.ErrTypeMismatch)

		ovStr, err := snap.getString("overridden", env)
		require.NoError(t, err)
		assert.Equal(t, "123", ovStr)
		ovInt, err := snap.getInt("overridden", env)
		require.NoError(t, err)
		assert.Equal(t, 123, ovInt)
	})

	t.Run("boundary and invalid values return ErrTypeMismatch without leaking secrets", func(t *testing.T) {
		intBad := []struct {
			name   string
			val    any
			secret string
		}{
			{"non-integer float", 3.14, ""},
			{"bool", true, ""},
			{"non-numeric string", "secret-not-int", "secret-not-int"},
			{"invalid octal string", "08", "08"},
			{"uint64 max", uint64(math.MaxUint64), ""},
			{"float64 out of int range", float64(1e30), ""},
			{"float64 NaN", math.NaN(), ""},
			{"float64 +Inf", math.Inf(1), ""},
			{"float64 2^63", float64(1 << 63), ""},
			{"nil", nil, ""},
			{"slice", []any{1}, ""},
		}
		for _, tc := range intBad {
			t.Run("getInt/"+tc.name, func(t *testing.T) {
				snap := &snapshot{fileData: map[string]any{"k": tc.val}}
				_, err := snap.getInt("k", nil)
				require.Error(t, err)
				assert.True(t, errors.Is(err, config.ErrTypeMismatch), "got %v", err)
				if tc.secret != "" {
					assert.False(t, strings.Contains(err.Error(), tc.secret), "leaked secret: %v", err)
				}
			})
		}

		floatBad := []struct {
			name   string
			val    any
			secret string
		}{
			{"string NaN", "NaN", "NaN"},
			{"string Inf", "Inf", ""},
			{"string -Inf", "-Inf", ""},
			{"float64 NaN", math.NaN(), ""},
			{"float64 -Inf", math.Inf(-1), ""},
			{"float32 NaN", float32(math.NaN()), ""},
			{"float32 +Inf", float32(math.Inf(1)), ""},
			{"bool", true, ""},
			{"non-numeric string", "secret-float", "secret-float"},
			{"map", map[string]any{}, ""},
		}
		for _, tc := range floatBad {
			t.Run("getFloat64/"+tc.name, func(t *testing.T) {
				snap := &snapshot{fileData: map[string]any{"k": tc.val}}
				_, err := snap.getFloat64("k", nil)
				require.Error(t, err)
				assert.True(t, errors.Is(err, config.ErrTypeMismatch), "got %v", err)
				if tc.secret != "" {
					assert.False(t, strings.Contains(err.Error(), tc.secret), "leaked secret: %v", err)
				}
			})
		}

		boolBad := []struct {
			name   string
			val    any
			secret string
		}{
			{"int 1", 1, ""},
			{"string yes", "yes", ""},
			{"non-bool string", "secret-bool", "secret-bool"},
			{"nil", nil, ""},
		}
		for _, tc := range boolBad {
			t.Run("getBool/"+tc.name, func(t *testing.T) {
				snap := &snapshot{fileData: map[string]any{"k": tc.val}}
				_, err := snap.getBool("k", nil)
				require.Error(t, err)
				assert.True(t, errors.Is(err, config.ErrTypeMismatch), "got %v", err)
				if tc.secret != "" {
					assert.False(t, strings.Contains(err.Error(), tc.secret), "leaked secret: %v", err)
				}
			})
		}

		stringBad := []struct {
			name string
			val  any
		}{
			{"nil", nil},
			{"slice", []any{"a"}},
			{"map", map[string]any{"k": "v"}},
		}
		for _, tc := range stringBad {
			t.Run("getString/"+tc.name, func(t *testing.T) {
				snap := &snapshot{fileData: map[string]any{"k": tc.val}}
				_, err := snap.getString("k", nil)
				require.Error(t, err)
				assert.True(t, errors.Is(err, config.ErrTypeMismatch), "got %v", err)
			})
		}
	})
}

func TestSnapshotUnmarshalAndUnmarshalKey(t *testing.T) {
	dir := t.TempDir()
	yamlContent := `
name: base-name
timeout: 1s
ports: []
tags: []
extra_one: one
extra_two: two
nested:
  value: from-yaml
flat: from-yaml-flat
meta:
  env: dev
  region: us-east
services:
  api:
    host: api.local
    port: 8080
nullable: null
env_nullable: null
secret_port: "actual-secret-str"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o600))

	snap, _, err := loadFileSnapshot(Config{
		ConfigPaths: []string{dir},
		ConfigName:  "config",
		ConfigType:  "yaml",
	})
	require.NoError(t, err)

	envFileData := map[string]string{
		"APP_NAME":         "envfile-name",
		"APP_TIMEOUT":      "5s",
		"APP_ENV_NULLABLE": "42",
		"APP_IGNORED_ONLY": "must-not-appear",
	}
	procEnv := map[string]string{
		"APP_NAME":              "proc-name",
		"APP_PORTS":             "80,443",
		"APP_TAGS":              "a,b",
		"APP_SERVICES_API_PORT": "9443",
		"APP_PROC_IGNORED":      "must-not-appear",
	}
	env := newEnvResolver("APP", false, envFileData)
	env.lookupEnv = func(k string) (string, bool) {
		v, ok := procEnv[k]
		return v, ok
	}

	type Squashed struct {
		Flat string `mapstructure:"flat"`
	}
	type Nested struct {
		Value string `mapstructure:"value"`
	}
	type ServiceCfg struct {
		Host string `mapstructure:"host"`
		Port int    `mapstructure:"port"`
	}
	type RootCfg struct {
		Name        string        `mapstructure:"name"`
		Timeout     time.Duration `mapstructure:"timeout"`
		Ports       []int         `mapstructure:"ports"`
		Tags        []string      `mapstructure:"tags"`
		Squashed    `mapstructure:",squash"`
		Nested      Nested                `mapstructure:"nested"`
		Meta        *map[string]any       `mapstructure:"meta"`
		Services    map[string]ServiceCfg `mapstructure:"services"`
		EnvNullable int                   `mapstructure:"env_nullable"`
		IgnoredOnly string                `mapstructure:"ignored_only"`
		ProcIgnored string                `mapstructure:"proc_ignored"`
		Remain      map[string]any        `mapstructure:",remain"`
	}

	t.Run("unmarshal applies env precedence, ignores undeclared keys, and supports mapstructure/v2 options", func(t *testing.T) {
		var out RootCfg
		require.NoError(t, snap.unmarshal(&out, env))

		assert.Equal(t, "proc-name", out.Name)
		assert.Equal(t, 5*time.Second, out.Timeout)
		assert.Equal(t, []int{80, 443}, out.Ports)
		assert.Equal(t, []string{"a", "b"}, out.Tags)
		assert.Equal(t, "from-yaml-flat", out.Flat)
		assert.Equal(t, "from-yaml", out.Nested.Value)
		require.NotNil(t, out.Meta)
		assert.Equal(t, map[string]any{"env": "dev", "region": "us-east"}, *out.Meta)
		assert.Equal(t, ServiceCfg{Host: "api.local", Port: 9443}, out.Services["api"])
		assert.Equal(t, 42, out.EnvNullable)
		assert.Empty(t, out.IgnoredOnly)
		assert.Empty(t, out.ProcIgnored)
		assert.Equal(t, "one", out.Remain["extra_one"])
		assert.Equal(t, "two", out.Remain["extra_two"])
		assert.NotContains(t, out.Remain, "ignored_only")
		assert.NotContains(t, out.Remain, "proc_ignored")
	})

	t.Run("embedded struct without squash tag stays nested because Squash is false", func(t *testing.T) {
		type Embedded struct {
			Flat string `mapstructure:"flat"`
		}
		type Container struct {
			Embedded
		}
		var c Container
		require.NoError(t, snap.unmarshal(&c, env))
		assert.Empty(t, c.Embedded.Flat)
	})

	t.Run("unmarshalKey handles missing, nil, and env-overridden leaf", func(t *testing.T) {
		var svc ServiceCfg
		require.NoError(t, snap.unmarshalKey("services.api", &svc, env))
		assert.Equal(t, ServiceCfg{Host: "api.local", Port: 9443}, svc)

		var missing string
		err := snap.unmarshalKey("does.not.exist", &missing, env)
		assert.ErrorIs(t, err, config.ErrKeyNotFound)

		var nullVal string
		err = snap.unmarshalKey("nullable", &nullVal, env)
		assert.ErrorIs(t, err, config.ErrKeyNotFound)

		var envInt int
		require.NoError(t, snap.unmarshalKey("env_nullable", &envInt, env))
		assert.Equal(t, 42, envInt)
	})

	t.Run("decode failure returns ErrDecodeConfig without leaking config values", func(t *testing.T) {
		type BadRoot struct {
			SecretPort int `mapstructure:"secret_port"`
		}
		var bad BadRoot
		err := snap.unmarshal(&bad, env)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrDecodeConfig), "got %v", err)
		assert.False(t, strings.Contains(err.Error(), "actual-secret-str"), "leaked secret: %v", err)

		var badKey int
		err = snap.unmarshalKey("secret_port", &badKey, env)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrDecodeConfig), "got %v", err)
		assert.False(t, strings.Contains(err.Error(), "actual-secret-str"), "leaked secret: %v", err)
		assert.Contains(t, err.Error(), "secret_port")
	})
}

func TestDiffSnapshotsEffectiveValuesAndContainerSafety(t *testing.T) {
	t.Run("scalar, slice, and nested map changes are sorted and contain no values", func(t *testing.T) {
		oldSnap := &snapshot{
			fileData: map[string]any{
				"keep":    "same",
				"modify":  "old-secret",
				"delete":  "bye",
				"list":    []any{"a", "b"},
				"nested":  map[string]any{"x": 1, "y": "old-y"},
				"covered": "file-old",
			},
		}
		newSnap := &snapshot{
			fileData: map[string]any{
				"keep":    "same",
				"modify":  "new-secret",
				"add":     "hello",
				"list":    []any{"a", "c"},
				"nested":  map[string]any{"x": 1, "y": "new-y", "z": true},
				"covered": "file-new",
			},
		}
		env := newEnvResolver("APP", false, map[string]string{
			"APP_COVERED": "env-pinned",
		})
		env.lookupEnv = func(string) (string, bool) { return "", false }

		ev := diffSnapshots(oldSnap, newSnap, env)
		require.NotNil(t, ev)
		assert.Equal(t, []config.Change{
			{Key: "add", ChangeType: config.ChangeTypeAdded},
			{Key: "delete", ChangeType: config.ChangeTypeDeleted},
			{Key: "list", ChangeType: config.ChangeTypeModified},
			{Key: "modify", ChangeType: config.ChangeTypeModified},
			{Key: "nested.y", ChangeType: config.ChangeTypeModified},
			{Key: "nested.z", ChangeType: config.ChangeTypeAdded},
		}, ev.Changes)
	})

	t.Run("only changing env-overridden file value produces no change event", func(t *testing.T) {
		oldSnap := &snapshot{fileData: map[string]any{"secret": "v1"}}
		newSnap := &snapshot{fileData: map[string]any{"secret": "v2"}}
		env := newEnvResolver("APP", false, map[string]string{
			"APP_SECRET": "pinned",
		})
		env.lookupEnv = func(string) (string, bool) { return "", false }

		ev := diffSnapshots(oldSnap, newSnap, env)
		assert.Nil(t, ev)
	})

	t.Run("added and deleted keys report change even when matching env exists", func(t *testing.T) {
		oldSnap := &snapshot{fileData: map[string]any{"removed": "old"}}
		newSnap := &snapshot{fileData: map[string]any{"added": "new"}}
		env := newEnvResolver("APP", false, map[string]string{
			"APP_REMOVED": "env-val",
			"APP_ADDED":   "env-val",
		})
		env.lookupEnv = func(string) (string, bool) { return "", false }

		ev := diffSnapshots(oldSnap, newSnap, env)
		require.NotNil(t, ev)
		assert.Equal(t, []config.Change{
			{Key: "added", ChangeType: config.ChangeTypeAdded},
			{Key: "removed", ChangeType: config.ChangeTypeDeleted},
		}, ev.Changes)
	})
}

func TestSnapshotTypedContainerNormalizationAndDeepCopy(t *testing.T) {
	t.Run("slice of map[any]any widens safely without panic and isolates mutations", func(t *testing.T) {
		orig := []map[any]any{
			{
				"Host":   "a",
				"Nested": map[any]any{"Key": "v"},
			},
			nil,
		}

		got := normalizeValue(orig)
		normalized, ok := got.([]any)
		require.True(t, ok, "expected []any, got %T", got)
		require.Len(t, normalized, 2)

		first, ok := normalized[0].(map[string]any)
		require.True(t, ok, "expected map[string]any, got %T", normalized[0])
		assert.Equal(t, "a", first["host"])
		assert.Equal(t, map[string]any{"key": "v"}, first["nested"])

		second, ok := normalized[1].(map[string]any)
		require.True(t, ok, "expected map[string]any, got %T", normalized[1])
		assert.Empty(t, second)

		// Mutate normalized copy and confirm original is untouched.
		first["host"] = "mutated"
		first["nested"].(map[string]any)["key"] = "mutated-key"
		assert.Equal(t, "a", orig[0]["Host"])
		assert.Equal(t, "v", orig[0]["Nested"].(map[any]any)["Key"])
	})

	t.Run("map[string]map[any]any widens safely without panic and isolates mutations", func(t *testing.T) {
		orig := map[string]map[any]any{
			"Primary": {"Host": "db1"},
			"Empty":   nil,
		}

		got := normalizeValue(orig)
		normalized, ok := got.(map[string]any)
		require.True(t, ok, "expected map[string]any, got %T", got)
		assert.Equal(t, map[string]any{"host": "db1"}, normalized["primary"])
		assert.Equal(t, map[string]any{}, normalized["empty"])

		// Mutate normalized copy and confirm original is untouched.
		normalized["primary"].(map[string]any)["host"] = "mutated"
		assert.Equal(t, "db1", orig["Primary"]["Host"])
	})

	t.Run("typed slices and maps preserve types and deep-copy isolation", func(t *testing.T) {
		origInts := []int{1, 2, 3}
		origMap := map[string]int{"a": 1, "b": 2}

		normInts := normalizeValue(origInts).([]int)
		normMap := normalizeValue(origMap).(map[string]int)
		assert.Equal(t, []int{1, 2, 3}, normInts)
		assert.Equal(t, map[string]int{"a": 1, "b": 2}, normMap)

		normInts[0] = 99
		normMap["a"] = 99
		assert.Equal(t, []int{1, 2, 3}, origInts)
		assert.Equal(t, map[string]int{"a": 1, "b": 2}, origMap)

		snap := &snapshot{
			fileData: map[string]any{
				"ints": []int{10, 20},
				"nums": map[string]int{"x": 100},
			},
		}

		rawInts, err := snap.get("ints", nil)
		require.NoError(t, err)
		gotInts, ok := rawInts.([]int)
		require.True(t, ok, "expected []int, got %T", rawInts)
		gotInts[0] = -1

		rawNums, err := snap.get("nums", nil)
		require.NoError(t, err)
		gotNums, ok := rawNums.(map[string]int)
		require.True(t, ok, "expected map[string]int, got %T", rawNums)
		gotNums["x"] = -1

		rawIntsAgain, err := snap.get("ints", nil)
		require.NoError(t, err)
		assert.Equal(t, []int{10, 20}, rawIntsAgain)

		rawNumsAgain, err := snap.get("nums", nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"x": 100}, rawNumsAgain)
	})
}
