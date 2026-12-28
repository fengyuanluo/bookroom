package config

import (
	"testing"
	"time"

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

	t.Run("parses and clamps REFRESH_GRACE_WINDOW", func(t *testing.T) {
		t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, 60*time.Second, cfg.RefreshGrace)

		t.Setenv("BOOKROOM_REFRESH_GRACE_WINDOW", "0s")
		cfg, err = Load()
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), cfg.RefreshGrace)

		t.Setenv("BOOKROOM_REFRESH_GRACE_WINDOW", "-5s")
		cfg, err = Load()
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), cfg.RefreshGrace)

		t.Setenv("BOOKROOM_REFRESH_GRACE_WINDOW", "30m")
		cfg, err = Load()
		require.NoError(t, err)
		assert.Equal(t, 15*time.Minute, cfg.RefreshGrace)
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

func TestCheckAndDiscoverSearchConfigBounds(t *testing.T) {
	t.Run("legado memory and rss clamps", func(t *testing.T) {
		load := func(t *testing.T, mem, hard string) *Config {
			t.Helper()
			t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
			t.Setenv("BOOKROOM_LEGADO_MEM_LIMIT_MIB", mem)
			t.Setenv("BOOKROOM_LEGADO_HARD_RSS_MIB", hard)
			cfg, err := Load()
			require.NoError(t, err)
			return cfg
		}
		assert.Equal(t, 64, load(t, "8", "").LegadoMemLimitMiB)
		assert.Equal(t, 4096, load(t, "99999", "").LegadoMemLimitMiB)
		// Hard RSS below 128 clamps up, then must exceed mem (default 384 -> 512).
		assert.Equal(t, 512, load(t, "", "10").LegadoHardRSSMiB)
		cfg := load(t, "4096", "1024")
		assert.Equal(t, 4096, cfg.LegadoMemLimitMiB)
		assert.Equal(t, 4224, cfg.LegadoHardRSSMiB)
		assert.Equal(t, 8192, load(t, "4096", "99999").LegadoHardRSSMiB)
	})

	t.Run("check concurrency defaults and clamps", func(t *testing.T) {
		load := func(t *testing.T, conc, host string) *Config {
			t.Helper()
			t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
			t.Setenv("BOOKROOM_LEGADO_CHECK_CONCURRENCY", conc)
			t.Setenv("BOOKROOM_LEGADO_CHECK_HOST_CONCURRENCY", host)
			cfg, err := Load()
			require.NoError(t, err)
			return cfg
		}
		cfg := load(t, "", "")
		assert.Equal(t, 16, cfg.LegadoCheckConcurrency)
		assert.Equal(t, 3, cfg.LegadoCheckHostConcurrency)
		assert.Equal(t, 16, load(t, "0", "0").LegadoCheckConcurrency)
		assert.Equal(t, 32, load(t, "999", "999").LegadoCheckConcurrency)
		assert.Equal(t, 1, load(t, "1", "1").LegadoCheckConcurrency)
		assert.Equal(t, 3, load(t, "-5", "-5").LegadoCheckHostConcurrency)
		assert.Equal(t, 1, load(t, "", "1").LegadoCheckHostConcurrency)
		assert.Equal(t, 16, load(t, "", "99").LegadoCheckHostConcurrency)
	})

	t.Run("discover search env wiring", func(t *testing.T) {
		t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
		t.Setenv("BOOKROOM_DISCOVER_SEARCH_MAX_SOURCES", "-5")
		t.Setenv("BOOKROOM_DISCOVER_SEARCH_TIMEOUT", "45s")
		t.Setenv("BOOKROOM_DISCOVER_SEARCH_PER_SOURCE_TIMEOUT", "7s")
		t.Setenv("BOOKROOM_DISCOVER_SEARCH_CONCURRENCY", "99")
		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, 0, cfg.DiscoverSearchMaxSources)
		assert.Equal(t, 45*time.Second, cfg.DiscoverSearchTimeout)
		assert.Equal(t, 7*time.Second, cfg.DiscoverSearchPerSourceTimeout)
		assert.Equal(t, 16, cfg.DiscoverSearchConcurrency)

		t.Setenv("BOOKROOM_DISCOVER_SEARCH_TIMEOUT", "0s")
		t.Setenv("BOOKROOM_DISCOVER_SEARCH_PER_SOURCE_TIMEOUT", "0s")
		t.Setenv("BOOKROOM_DISCOVER_SEARCH_CONCURRENCY", "0")
		cfg, err = Load()
		require.NoError(t, err)
		assert.Equal(t, 10*time.Minute, cfg.DiscoverSearchTimeout)
		assert.Equal(t, 30*time.Second, cfg.DiscoverSearchPerSourceTimeout)
		assert.Equal(t, 16, cfg.DiscoverSearchConcurrency)
	})
}
