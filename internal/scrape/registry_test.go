package scrape_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/config"
	"bookroom/internal/library"
	"bookroom/internal/model"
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
	expectedIDs := []string{
		"googlebooks",
		"openlibrary",
		"applebooks",
		"ibdb",
		"hardcover",
		"isbndb",
		"xiaoshuohub",
		"weread",
		"bangumi",
		"ranobedb",
		"mangabaka",
		"anilist",
		"openbd",
		"ndl",
		"mangadex",
		"mangaupdates",
		"jnovelclub",
		"comicvine",
		"crossref",
		"openalex",
		"dnb",
		"libris",
		"wikidata",
		"wikisource",
		"fantlab",
		"litres",
		"douban",
		"lubimyczytac",
	}
	assert.Equal(t, expectedIDs, ids)
	for _, rp := range reg {
		d := rp.Descriptor
		assert.NotEmpty(t, d.ID)
		assert.NotEmpty(t, d.Name)
		assert.NotEmpty(t, d.WorkTypes, "provider %s must declare WorkTypes", d.ID)
		assert.Greater(t, d.DefaultPriority, 0, "provider %s must declare DefaultPriority", d.ID)
		assert.Greater(t, d.DefaultRateLimit, 0.0, "provider %s must declare DefaultRateLimit", d.ID)
		assert.NotEmpty(t, d.RiskLevel, "provider %s must declare RiskLevel", d.ID)
		assert.NotEmpty(t, d.SourceProject, "provider %s must declare SourceProject", d.ID)
		for _, f := range d.SettingsSchema {
			assert.False(t, strings.EqualFold(f.Key, "baseUrl"), "provider %s must not expose runtime baseUrl setting", d.ID)
		}
		switch d.ID {
		case "ranobedb", "bangumi", "wikidata", "litres":
			assert.False(t, d.Capabilities.ISBN, "provider %s must not claim ISBN search capability", d.ID)
		}
	}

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
	require.Len(t, provs, 28)
	byID := map[string]model.MetadataProviderInfo{}
	for _, p := range provs {
		byID[p.Id] = p
	}
	assert.False(t, byID["googlebooks"].Enabled)
	assert.False(t, *byID["googlebooks"].Configured)
	assert.True(t, byID["openlibrary"].Enabled)
	assert.True(t, byID["applebooks"].Enabled)
	assert.True(t, byID["ibdb"].Enabled)
	assert.True(t, byID["xiaoshuohub"].Enabled)
	assert.True(t, byID["bangumi"].Enabled)
	assert.True(t, byID["ranobedb"].Enabled)
	assert.True(t, byID["mangabaka"].Enabled)
	assert.True(t, byID["anilist"].Enabled)
	assert.True(t, byID["openbd"].Enabled)
	assert.False(t, byID["douban"].Enabled, "douban is opt-in by default")
	assert.False(t, byID["lubimyczytac"].Enabled, "lubimyczytac is opt-in by default")
	assert.False(t, byID["comicvine"].Enabled, "comicvine requires API key")
	assert.False(t, byID["isbndb"].Enabled, "isbndb requires API key")
	assert.False(t, byID["weread"].Enabled, "weread requires token")

	// Admin enables douban and updates openlibrary contact -> hot rebuilds provider instances.
	updDouban, err := svc.UpdateProvider(ctx, "douban", model.UpdateMetadataProviderRequest{
		Enabled: json.RawMessage(`true`),
	})
	require.NoError(t, err)
	assert.True(t, updDouban.Enabled)

	updOL, err := svc.UpdateProvider(ctx, "openlibrary", model.UpdateMetadataProviderRequest{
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
