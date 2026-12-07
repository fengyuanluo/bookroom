package scrape_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/config"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
	_ "bookroom/internal/scrape/all"
	"bookroom/internal/store"
)

func TestBuildFromRegistryAndHotRebuild(t *testing.T) {
	reg := scrape.Registered()
	var ids []string
	for _, rp := range reg {
		ids = append(ids, rp.Descriptor.ID)
	}
	assert.Equal(t, []string{"googlebooks", "openlibrary", "hardcover", "xiaoshuohub", "douban"}, ids)

	assert.Panics(t, func() {
		scrape.Register(scrape.Descriptor{ID: "googlebooks"}, func(scrape.RuntimeConfig) (scrape.Provider, error) {
			return nil, nil
		})
	}, "duplicate provider registration must panic")

	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "reg.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)

	cfg := &config.Config{
		OpenLibraryEnable: true,
		XSHEnable:         true,
		XSHBaseURL:        "https://api.xiaoshuohub.com",
	}
	svc, err := scrape.BuildFromRegistry(st, lib, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)
	require.NoError(t, err)

	provs := svc.Providers(ctx)
	require.Len(t, provs, 5)
	byID := map[string]api.MetadataProvider{}
	for _, p := range provs {
		byID[p.Id] = p
	}
	assert.False(t, byID["googlebooks"].Enabled)
	assert.False(t, *byID["googlebooks"].Configured)
	assert.True(t, byID["openlibrary"].Enabled)
	assert.True(t, byID["xiaoshuohub"].Enabled)
	assert.False(t, byID["douban"].Enabled, "douban is opt-in by default")

	// Admin enables douban and updates openlibrary contact -> hot rebuilds provider instances.
	updDouban, err := svc.UpdateProvider(ctx, "douban", api.UpdateMetadataProviderRequest{
		Enabled: json.RawMessage(`true`),
	})
	require.NoError(t, err)
	assert.True(t, updDouban.Enabled)

	updOL, err := svc.UpdateProvider(ctx, "openlibrary", api.UpdateMetadataProviderRequest{
		Settings:  json.RawMessage(`{"contact":"admin@example.com"}`),
		RateLimit: json.RawMessage(`3`),
	})
	require.NoError(t, err)
	assert.Equal(t, "admin@example.com", (*updOL.Settings)["contact"])
	assert.InDelta(t, 3.0, *updOL.RateLimit, 1e-9)

	// Rebuilding from registry on restart restores persisted SQLite overrides.
	svc2, err := scrape.BuildFromRegistry(st, lib, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)
	require.NoError(t, err)
	for _, p := range svc2.Providers(ctx) {
		if p.Id == "douban" {
			assert.True(t, p.Enabled)
		}
		if p.Id == "openlibrary" {
			assert.Equal(t, "admin@example.com", (*p.Settings)["contact"])
		}
	}
}
