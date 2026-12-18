package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// F-49/F-52: CORS is same-origin by default and every new limit has a clamped default.
func TestFix3ConfigDefaults(t *testing.T) {
	t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
	cfg, err := Load()
	require.NoError(t, err)
	assert.Empty(t, cfg.CORSOrigins, "CORS must not default to *")
	assert.EqualValues(t, 16384, cfg.BodyLimitAuthBytes)
	assert.EqualValues(t, 1048576, cfg.BodyLimitJSONBytes)
	assert.EqualValues(t, 16777216, cfg.BodyLimitSyncBytes)
	assert.EqualValues(t, 33554432, cfg.BodyLimitImportBytes)
	assert.EqualValues(t, 268435456, cfg.GlobalBodyBudgetBytes)
	assert.Equal(t, 8, cfg.LongTaskGlobalConcurrency)
	assert.Equal(t, 2, cfg.LongTaskPerUserConcurrency)
	assert.Equal(t, 30*time.Minute, cfg.LegadoCheckTotalBudget)
}

// F-52: out-of-range values clamp instead of reaching the HTTP layer raw.
func TestFix3ConfigClamps(t *testing.T) {
	t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
	t.Setenv("BOOKROOM_BODY_LIMIT_AUTH_BYTES", "-5")
	t.Setenv("BOOKROOM_BODY_LIMIT_JSON_BYTES", "999999999")
	t.Setenv("BOOKROOM_GLOBAL_BODY_BUDGET_BYTES", "1")
	t.Setenv("BOOKROOM_LONG_TASK_GLOBAL_CONCURRENCY", "1000")
	t.Setenv("BOOKROOM_LONG_TASK_PER_USER_CONCURRENCY", "1000")
	t.Setenv("BOOKROOM_LEGADO_CHECK_TOTAL_BUDGET", "100h")
	t.Setenv("BOOKROOM_ACCESS_TTL", "-1h")
	t.Setenv("BOOKROOM_REFRESH_TTL", "100000h")
	t.Setenv("BOOKROOM_SCRAPE_INTERVAL", "0s")
	t.Setenv("BOOKROOM_MAX_UPLOAD_BYTES", "9223372036854775807")
	cfg, err := Load()
	require.NoError(t, err)
	assert.EqualValues(t, 16384, cfg.BodyLimitAuthBytes)
	assert.EqualValues(t, 16<<20, cfg.BodyLimitJSONBytes)
	assert.EqualValues(t, 16<<20, cfg.GlobalBodyBudgetBytes)
	assert.Equal(t, 64, cfg.LongTaskGlobalConcurrency)
	assert.Equal(t, 16, cfg.LongTaskPerUserConcurrency)
	assert.Equal(t, 4*time.Hour, cfg.LegadoCheckTotalBudget)
	assert.Equal(t, time.Hour, cfg.AccessTTL)
	assert.Equal(t, 365*24*time.Hour, cfg.RefreshTTL)
	assert.Equal(t, 2*time.Second, cfg.ScrapeInterval)
	assert.EqualValues(t, 16<<30, cfg.MaxUpload)
}

func TestFix3ConfigRejectsBadPublicURLAndCORS(t *testing.T) {
	for _, tc := range []struct{ env, val string }{
		{"BOOKROOM_PUBLIC_URL", "ftp://example.com"},
		{"BOOKROOM_PUBLIC_URL", "https://example.com/some/path"},
		{"BOOKROOM_PUBLIC_URL", "https://user@example.com"},
		{"BOOKROOM_CORS_ORIGINS", "example.com"},
		{"BOOKROOM_CORS_ORIGINS", "https://example.com/path"},
		{"BOOKROOM_CORS_ORIGINS", "tauri://evil.example"},
		{"BOOKROOM_CORS_ORIGINS", "capacitor://evil.example"},
	} {
		t.Run(tc.env+"="+tc.val, func(t *testing.T) {
			t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
			t.Setenv(tc.env, tc.val)
			_, err := Load()
			require.Error(t, err)
		})
	}
	t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
	t.Setenv("BOOKROOM_PUBLIC_URL", "https://books.example.com/")
	t.Setenv("BOOKROOM_CORS_ORIGINS", "https://app.example.com, http://localhost:3000, tauri://localhost, capacitor://localhost")
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "https://books.example.com", cfg.PublicURL)
	assert.Equal(t, []string{"https://app.example.com", "http://localhost:3000", "tauri://localhost", "capacitor://localhost"}, cfg.CORSOrigins)
}

// F-52: secret files refuse symlinks, repair broad permissions and survive a first-boot race.
func TestFix3SecretFileHardening(t *testing.T) {
	dir := t.TempDir()

	target := filepath.Join(dir, "target.key")
	require.NoError(t, os.WriteFile(target, []byte(strings.Repeat("a", 64)+"\n"), 0o600))
	link := filepath.Join(dir, "jwt.key")
	require.NoError(t, os.Symlink(target, link))
	_, err := loadOrCreateSecret(link)
	require.Error(t, err, "symlinked secret file must be refused")

	broad := filepath.Join(dir, "storage.key")
	require.NoError(t, os.WriteFile(broad, []byte(strings.Repeat("b", 64)+"\n"), 0o644))
	secret, err := loadOrCreateSecret(broad)
	require.NoError(t, err)
	assert.Len(t, secret, 64)
	fi, err := os.Stat(broad)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm(), "broad permissions must be repaired")

	race := filepath.Join(dir, "race.key")
	var wg sync.WaitGroup
	results := make([]string, 8)
	errs := make([]error, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = loadOrCreateSecret(race)
		}(i)
	}
	wg.Wait()
	for i := range results {
		require.NoError(t, errs[i])
		assert.Equal(t, results[0], results[i], "concurrent first boot must converge on one secret")
	}
	fi, err = os.Stat(race)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
}
