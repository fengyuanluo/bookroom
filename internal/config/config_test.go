package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigValidation(t *testing.T) {
	t.Run("rejects non-positive MAX_UPLOAD_BYTES", func(t *testing.T) {
		for _, v := range []string{"0", "-100"} {
			t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
			t.Setenv("BOOKROOM_MAX_UPLOAD_BYTES", v)
			_, err := Load()
			require.Error(t, err, "MAX_UPLOAD_BYTES=%s must fail", v)
		}
	})

	t.Run("separates STORAGE_SECRET from JWT_SECRET", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("BOOKROOM_DATA_DIR", dir)
		t.Setenv("BOOKROOM_JWT_SECRET", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		cfg, err := Load()
		require.NoError(t, err)
		assert.NotEqual(t, cfg.JWTSecret, cfg.StorageSecret)
		assert.GreaterOrEqual(t, len(cfg.StorageSecret), 32)
		assert.Equal(t, 384, cfg.LegadoMemLimitMiB)
		assert.Equal(t, 512, cfg.LegadoHardRSSMiB)

		t.Setenv("BOOKROOM_STORAGE_SECRET", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		_, err = Load()
		require.Error(t, err)
	})

	t.Run("parses TRUSTED_SOURCE_HOSTS", func(t *testing.T) {
		t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
		t.Setenv("BOOKROOM_TRUSTED_SOURCE_HOSTS", "bookroom-search:8080,127.0.0.1:8091")
		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, []string{"bookroom-search:8080", "127.0.0.1:8091"}, cfg.TrustedSourceHosts)
	})
}

func TestConcurrencyConfigDefaultsAndClamps(t *testing.T) {
	load := func(t *testing.T, importConc, workerConc string) *Config {
		t.Helper()
		t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
		t.Setenv("BOOKROOM_DISCOVER_IMPORT_CONCURRENCY", importConc)
		t.Setenv("BOOKROOM_LEGADO_MAX_CONCURRENCY", workerConc)
		cfg, err := Load()
		require.NoError(t, err)
		return cfg
	}

	t.Run("defaults", func(t *testing.T) {
		cfg := load(t, "", "")
		assert.Equal(t, 16, cfg.DiscoverImportConcurrency)
		assert.Equal(t, 32, cfg.LegadoMaxConcurrency)
	})

	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"0", 16}, {"-3", 16}, {"1", 1}, {"4", 4}, {"24", 24}, {"64", 64}, {"65", 64}, {"1000", 64},
	} {
		t.Run("import_"+tc.raw, func(t *testing.T) {
			assert.Equal(t, tc.want, load(t, tc.raw, "").DiscoverImportConcurrency)
		})
	}

	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"0", 32}, {"-1", 32}, {"1", 16}, {"16", 16}, {"31", 31}, {"32", 32}, {"48", 48}, {"64", 64}, {"100", 64},
	} {
		t.Run("worker_"+tc.raw, func(t *testing.T) {
			assert.Equal(t, tc.want, load(t, "", tc.raw).LegadoMaxConcurrency)
		})
	}
}
