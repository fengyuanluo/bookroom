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
