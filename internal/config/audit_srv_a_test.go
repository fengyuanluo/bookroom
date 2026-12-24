package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditSrvA_S1_01_TrustedProxiesNormalizedAndValidated(t *testing.T) {
	t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
	t.Setenv("BOOKROOM_TRUSTED_PROXIES", " 127.0.0.1 , , 10.0.0.0/24 , ::1 ")
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, []string{"127.0.0.1", "10.0.0.0/24", "::1"}, cfg.TrustedProxies)

	t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
	t.Setenv("BOOKROOM_TRUSTED_PROXIES", "127.0.0.1,not-an-ip")
	_, err = Load()
	require.Error(t, err)
}

func TestAuditSrvA_S3_09_LoadOrCreateSecretRejectsTruncatedAndSymlink(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "jwt.key")

	// R2-S1-03: existing valid 32-char secret files (>= minSecretLen) must be preserved.
	minValid := strings.Repeat("a", 32)
	require.NoError(t, os.WriteFile(p, []byte(minValid+"\n"), 0o600))
	preserved, err := loadOrCreateSecret(p)
	require.NoError(t, err)
	assert.Equal(t, minValid, preserved)

	// Empty or truncated files (< 32 chars) must be removed and regenerated to 64 hex chars.
	truncated := strings.Repeat("c", 16)
	require.NoError(t, os.WriteFile(p, []byte(truncated+"\n"), 0o600))
	got, err := loadOrCreateSecret(p)
	require.NoError(t, err)
	assert.NotEqual(t, truncated, got)
	assert.Len(t, got, 64)

	// Re-reading the valid 64-hex key returns the same value.
	again, err := loadOrCreateSecret(p)
	require.NoError(t, err)
	assert.Equal(t, got, again)

	// Symlink secret files are refused (S1-13 O_NOFOLLOW + Lstat).
	target := filepath.Join(dir, "real.txt")
	require.NoError(t, os.WriteFile(target, []byte(strings.Repeat("b", 64)+"\n"), 0o600))
	link := filepath.Join(dir, "sym.key")
	require.NoError(t, os.Symlink(target, link))
	_, err = readSecretFile(link)
	require.Error(t, err)
}
