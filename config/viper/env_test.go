package viper

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadEnvFileEmptyPathReturnsNilWithoutReadingCWD(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("SHOULD_NOT_LOAD=secret\n"), 0o600))
	t.Chdir(dir)

	data, err := loadEnvFile("")
	require.NoError(t, err)
	assert.Nil(t, data)
}

func TestLoadEnvFileMissingExplicitPathReturnsError(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "missing.env")

	data, err := loadEnvFile(missingPath)
	require.Error(t, err)
	assert.Nil(t, data)
	assert.True(t, errors.Is(err, os.ErrNotExist))
	assert.Contains(t, err.Error(), missingPath)
}

func TestLoadEnvFileDoesNotPolluteProcessEnv(t *testing.T) {
	const envName = "TILES_VIPER_ISOLATED_KEY"
	_, existedBefore := os.LookupEnv(envName)
	require.False(t, existedBefore, "test prerequisite: %s must not be set in process env", envName)

	envPath := filepath.Join(t.TempDir(), "app.env")
	require.NoError(t, os.WriteFile(envPath, []byte(envName+"=secret\n"), 0o600))

	data, err := loadEnvFile(envPath)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{envName: "secret"}, data)

	_, existedAfter := os.LookupEnv(envName)
	assert.False(t, existedAfter)
}

func TestLoadEnvFileParseErrorDoesNotLeakContent(t *testing.T) {
	const secret = "super-secret-env-value"
	envPath := filepath.Join(t.TempDir(), "bad.env")
	require.NoError(t, os.WriteFile(envPath, []byte("BAD_KEY=\""+secret+"\n"), 0o600))

	data, err := loadEnvFile(envPath)
	require.Error(t, err)
	assert.Nil(t, data)
	assert.Contains(t, err.Error(), envPath)
	assert.False(t, strings.Contains(err.Error(), secret))
}

func TestEnvKeyMapping(t *testing.T) {
	assert.Equal(t, "APP_DATABASE_MAX_OPEN_CONNS", envKey("app", "database.max_open_conns"))
	assert.Equal(t, "SERVER_PORT", envKey("", "server.port"))
}

func TestEnvResolverPrecedenceAndDisableAutoEnv(t *testing.T) {
	t.Run("process env overrides env file including empty string", func(t *testing.T) {
		envFileData := map[string]string{
			"APP_DB_HOST":  "envfile-host",
			"APP_TOKEN":    "envfile-token",
			"APP_ONLY_ENV": "from-file",
		}
		procEnv := map[string]string{
			"APP_DB_HOST": "proc-host",
			"APP_TOKEN":   "",
		}

		r := newEnvResolver("app", false, envFileData)
		r.lookupEnv = func(k string) (string, bool) {
			v, ok := procEnv[k]
			return v, ok
		}

		// Mutating caller map must not affect resolver.
		envFileData["APP_ONLY_ENV"] = "mutated"

		val, ok := r.lookup("db.host")
		assert.True(t, ok)
		assert.Equal(t, "proc-host", val)

		val, ok = r.lookup("token")
		assert.True(t, ok)
		assert.Equal(t, "", val)

		val, ok = r.lookup("only.env")
		assert.True(t, ok)
		assert.Equal(t, "from-file", val)

		val, ok = r.lookup("missing.key")
		assert.False(t, ok)
		assert.Equal(t, "", val)
	})

	t.Run("disable auto env ignores process env but keeps env file", func(t *testing.T) {
		envFileData := map[string]string{
			"APP_DB_HOST": "envfile-host",
			"APP_EMPTY":   "",
		}
		procEnv := map[string]string{
			"APP_DB_HOST":   "proc-host",
			"APP_PROC_ONLY": "proc-only",
		}

		r := newEnvResolver("app", true, envFileData)
		r.lookupEnv = func(k string) (string, bool) {
			v, ok := procEnv[k]
			return v, ok
		}

		val, ok := r.lookup("db.host")
		assert.True(t, ok)
		assert.Equal(t, "envfile-host", val)

		val, ok = r.lookup("empty")
		assert.True(t, ok)
		assert.Equal(t, "", val)

		val, ok = r.lookup("proc.only")
		assert.False(t, ok)
		assert.Equal(t, "", val)
	})

	t.Run("nil receiver lookup returns false", func(t *testing.T) {
		var r *envResolver
		val, ok := r.lookup("server.port")
		assert.False(t, ok)
		assert.Equal(t, "", val)
	})
}
