package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigValidationHardeningAndPlanAPlus(t *testing.T) {
	t.Run("rejects non-positive MAX_UPLOAD_BYTES", func(t *testing.T) {
		for _, v := range []string{"0", "-100"} {
			t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
			t.Setenv("BOOKROOM_MAX_UPLOAD_BYTES", v)
			_, err := Load()
			require.Error(t, err, "MAX_UPLOAD_BYTES=%s must fail", v)
		}
	})

	t.Run("separates STORAGE_SECRET and DELEGATED_SEARCH_SECRET from JWT_SECRET", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("BOOKROOM_DATA_DIR", dir)
		t.Setenv("BOOKROOM_JWT_SECRET", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		cfg, err := Load()
		require.NoError(t, err)
		assert.NotEqual(t, cfg.JWTSecret, cfg.StorageSecret)
		assert.GreaterOrEqual(t, len(cfg.StorageSecret), 32)
		assert.False(t, cfg.ProxyAllowInternalNames)

		t.Setenv("BOOKROOM_STORAGE_SECRET", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		_, err = Load()
		require.Error(t, err)

		t.Setenv("BOOKROOM_STORAGE_SECRET", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
		t.Setenv("BOOKROOM_DELEGATED_SEARCH_SECRET", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		_, err = Load()
		require.Error(t, err)

		t.Setenv("BOOKROOM_DELEGATED_SEARCH_SECRET", "short")
		_, err = Load()
		require.Error(t, err)
	})

	t.Run("rejects unsafe PROXY_TRUSTED_HOSTS", func(t *testing.T) {
		for _, host := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.5:8080", "192.168.1.2", "localhost"} {
			t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
			t.Setenv("BOOKROOM_PROXY_TRUSTED_HOSTS", host)
			_, err := Load()
			require.Error(t, err, "PROXY_TRUSTED_HOSTS=%s must fail", host)
		}
		t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
		t.Setenv("BOOKROOM_PROXY_TRUSTED_HOSTS", "api.example.com,cdn.example.com:8443")
		t.Setenv("BOOKROOM_PROXY_ALLOW_INTERNAL_NAMES", "true")
		cfg, err := Load()
		require.NoError(t, err)
		assert.True(t, cfg.ProxyAllowInternalNames)
	})

	t.Run("parses PAIR_SEARCH_URL and RECOMMENDED_SEARCH_SOURCES", func(t *testing.T) {
		t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
		t.Setenv("BOOKROOM_DELEGATED_SEARCH_SECRET", "delegated-secret-key-123456")
		t.Setenv("BOOKROOM_PAIR_SEARCH_URL", "https://bs.example.com/")
		t.Setenv("BOOKROOM_PAIR_SEARCH_NAME", "My BRS")
		t.Setenv("BOOKROOM_RECOMMENDED_SEARCH_SOURCES", `[{"id":"comm-1","name":"Community","url":"https://comm.example.com/","authMode":"public"}]`)

		cfg, err := Load()
		require.NoError(t, err)
		require.Len(t, cfg.RecommendedSearchSources, 2)
		assert.Equal(t, "comm-1", cfg.RecommendedSearchSources[0].ID)
		assert.Equal(t, "public", cfg.RecommendedSearchSources[0].AuthMode)
		assert.False(t, cfg.RecommendedSearchSources[0].DelegatedTokenAvailable)

		assert.Equal(t, "bookroom-search", cfg.RecommendedSearchSources[1].ID)
		assert.Equal(t, "My BRS", cfg.RecommendedSearchSources[1].Name)
		assert.Equal(t, "https://bs.example.com", cfg.RecommendedSearchSources[1].URL)
		assert.Equal(t, "delegated", cfg.RecommendedSearchSources[1].AuthMode)
		assert.True(t, cfg.RecommendedSearchSources[1].DelegatedTokenAvailable)
	})
}
