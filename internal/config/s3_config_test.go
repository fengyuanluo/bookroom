package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setBaseConfigEnv(t *testing.T) {
	t.Helper()
	t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
	t.Setenv("BOOKROOM_JWT_SECRET", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	t.Setenv("BOOKROOM_STORAGE_SECRET", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
}

func TestStorageConfigDefaultsLocal(t *testing.T) {
	setBaseConfigEnv(t)
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "local", cfg.StorageBackend)
	assert.Equal(t, "us-east-1", cfg.S3Region)
	assert.True(t, cfg.S3PathStyle)
	assert.Equal(t, 30*time.Minute, cfg.S3PresignTTL)
	assert.Equal(t, "", cfg.S3Prefix)
}

func TestStorageConfigInvalidBackend(t *testing.T) {
	setBaseConfigEnv(t)
	t.Setenv("BOOKROOM_STORAGE_BACKEND", "webdav")
	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "BOOKROOM_STORAGE_BACKEND")
}

func TestStorageConfigS3ValidationAndDefaults(t *testing.T) {
	t.Run("missing required fields fail fast", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			env  map[string]string
			want string
		}{
			{
				name: "missing endpoint",
				env:  map[string]string{"BOOKROOM_S3_BUCKET": "b", "BOOKROOM_S3_ACCESS_KEY": "ak", "BOOKROOM_S3_SECRET_KEY": "sk"},
				want: "BOOKROOM_S3_ENDPOINT",
			},
			{
				name: "endpoint with path",
				env:  map[string]string{"BOOKROOM_S3_ENDPOINT": "https://s3.example.com/sub", "BOOKROOM_S3_BUCKET": "b", "BOOKROOM_S3_ACCESS_KEY": "ak", "BOOKROOM_S3_SECRET_KEY": "sk"},
				want: "BOOKROOM_S3_ENDPOINT",
			},
			{
				name: "endpoint with userinfo",
				env:  map[string]string{"BOOKROOM_S3_ENDPOINT": "https://u:p@s3.example.com", "BOOKROOM_S3_BUCKET": "b", "BOOKROOM_S3_ACCESS_KEY": "ak", "BOOKROOM_S3_SECRET_KEY": "sk"},
				want: "BOOKROOM_S3_ENDPOINT",
			},
			{
				name: "public endpoint with query",
				env:  map[string]string{"BOOKROOM_S3_ENDPOINT": "http://10.126.126.1:3011", "BOOKROOM_S3_PUBLIC_ENDPOINT": "https://drive.example.com?x=1", "BOOKROOM_S3_BUCKET": "b", "BOOKROOM_S3_ACCESS_KEY": "ak", "BOOKROOM_S3_SECRET_KEY": "sk"},
				want: "BOOKROOM_S3_PUBLIC_ENDPOINT",
			},
			{
				name: "missing bucket",
				env:  map[string]string{"BOOKROOM_S3_ENDPOINT": "http://10.126.126.1:3011", "BOOKROOM_S3_ACCESS_KEY": "ak", "BOOKROOM_S3_SECRET_KEY": "sk"},
				want: "BOOKROOM_S3_BUCKET",
			},
			{
				name: "missing access key",
				env:  map[string]string{"BOOKROOM_S3_ENDPOINT": "http://10.126.126.1:3011", "BOOKROOM_S3_BUCKET": "b", "BOOKROOM_S3_SECRET_KEY": "sk"},
				want: "BOOKROOM_S3_ACCESS_KEY",
			},
			{
				name: "missing secret key",
				env:  map[string]string{"BOOKROOM_S3_ENDPOINT": "http://10.126.126.1:3011", "BOOKROOM_S3_BUCKET": "b", "BOOKROOM_S3_ACCESS_KEY": "ak"},
				want: "BOOKROOM_S3_SECRET_KEY",
			},
			{
				name: "prefix traversal",
				env:  map[string]string{"BOOKROOM_S3_ENDPOINT": "http://10.126.126.1:3011", "BOOKROOM_S3_BUCKET": "b", "BOOKROOM_S3_ACCESS_KEY": "ak", "BOOKROOM_S3_SECRET_KEY": "sk", "BOOKROOM_S3_PREFIX": "a/../b"},
				want: "BOOKROOM_S3_PREFIX",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setBaseConfigEnv(t)
				t.Setenv("BOOKROOM_STORAGE_BACKEND", "s3")
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				_, err := Load()
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	})

	t.Run("public endpoint defaults to primary endpoint and clamps TTL and prefix", func(t *testing.T) {
		setBaseConfigEnv(t)
		t.Setenv("BOOKROOM_STORAGE_BACKEND", "S3")
		t.Setenv("BOOKROOM_S3_ENDPOINT", "http://10.126.126.1:3011/")
		t.Setenv("BOOKROOM_S3_BUCKET", "bookroom")
		t.Setenv("BOOKROOM_S3_ACCESS_KEY", "ak")
		t.Setenv("BOOKROOM_S3_SECRET_KEY", "sk")
		t.Setenv("BOOKROOM_S3_PREFIX", "/prod/bookroom/")
		t.Setenv("BOOKROOM_S3_PRESIGN_TTL", "10s")

		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, "s3", cfg.StorageBackend)
		assert.Equal(t, "http://10.126.126.1:3011", cfg.S3Endpoint)
		assert.Equal(t, "http://10.126.126.1:3011", cfg.S3PublicEndpoint)
		assert.Equal(t, "us-east-1", cfg.S3Region)
		assert.True(t, cfg.S3PathStyle)
		assert.Equal(t, time.Minute, cfg.S3PresignTTL)
		assert.Equal(t, "prod/bookroom", cfg.S3Prefix)
	})

	t.Run("dual endpoints and max TTL clamping", func(t *testing.T) {
		setBaseConfigEnv(t)
		t.Setenv("BOOKROOM_STORAGE_BACKEND", "s3")
		t.Setenv("BOOKROOM_S3_ENDPOINT", "http://10.126.126.1:3011")
		t.Setenv("BOOKROOM_S3_PUBLIC_ENDPOINT", "https://drive.599520.xyz/")
		t.Setenv("BOOKROOM_S3_REGION", "auto")
		t.Setenv("BOOKROOM_S3_BUCKET", "bookroom")
		t.Setenv("BOOKROOM_S3_ACCESS_KEY", "ak")
		t.Setenv("BOOKROOM_S3_SECRET_KEY", "sk")
		t.Setenv("BOOKROOM_S3_PATH_STYLE", "false")
		t.Setenv("BOOKROOM_S3_PRESIGN_TTL", "72h")

		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, "http://10.126.126.1:3011", cfg.S3Endpoint)
		assert.Equal(t, "https://drive.599520.xyz", cfg.S3PublicEndpoint)
		assert.Equal(t, "auto", cfg.S3Region)
		assert.False(t, cfg.S3PathStyle)
		assert.Equal(t, 24*time.Hour, cfg.S3PresignTTL)
	})
}
