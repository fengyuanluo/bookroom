package library_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
)

func TestMetaCleanAndProvenanceUpgrade(t *testing.T) {
	// 1. NormalizeKind separates status, date, language, published year, format noise, and tags.
	kr := library.NormalizeKind("玄幻, 仙侠\n连载中|2026-12-01 / 简体中文 / EPUB / 12.5MB / null / 2024", []string{"TXT", "热血 爽文"})
	assert.Equal(t, []string{"玄幻", "仙侠", "热血", "爽文"}, kr.Tags)
	assert.Equal(t, "ongoing", kr.WebnovelStatus)
	assert.Equal(t, "2026-12-01", kr.LatestUpdate)
	assert.Equal(t, "zh-CN", kr.Language)
	assert.Equal(t, "2024", kr.Published)

	// 2. NormalizeAuthors strips placeholders and file names cleanly.
	authors := library.NormalizeAuthors([]string{"Unknown", "作者：忘语", "凡人修仙传.txt", "佚名"}, "", "凡人修仙传", "凡人修仙传.txt")
	assert.Equal(t, []string{"忘语"}, authors)

	// 3. Semantic emptiness allows scrape:* to fill placeholder/empty fields AND upgrade discover:* unlocked fields,
	// while never overwriting user-locked fields.
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	svc, err := library.New(st, dataDir, 64<<20, false)
	require.NoError(t, err)

	b, created, err := svc.IngestReader(ctx, strings.NewReader("Some text body"), "raw.txt", library.IngestOptions{
		SeedSource: "discover:src1",
		SeedMetadata: &library.Metadata{
			Title:       "测试作品",
			Authors:     []string{"占位初作者"},
			Description: "来源简介",
			Tags:        []string{"玄幻"},
		},
	})
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, b.WorkId)
	wid := *b.WorkId

	// Scrape source upgrades unlocked discover:* fields cleanly.
	written, err := svc.ApplyWorkMetadata(ctx, wid, &library.Metadata{
		Title:       "测试作品",
		Authors:     []string{"高置信作者"},
		Description: "更完整简介",
		Publisher:   "起点中文网",
	}, nil, false, "scrape:qidian:123")
	require.NoError(t, err)
	assert.Contains(t, written, model.MetadataFieldAuthors)
	assert.Contains(t, written, model.MetadataFieldDescription)
	assert.Contains(t, written, model.MetadataFieldPublisher)

	// Locking authors prevents a later scrape source from overwriting it.
	_, err = svc.ApplyWorkMetadata(ctx, wid, &library.Metadata{
		Authors: []string{"用户手改作者"},
	}, []model.MetadataField{model.MetadataFieldAuthors}, true, "")
	require.NoError(t, err)

	written2, err := svc.ApplyWorkMetadata(ctx, wid, &library.Metadata{
		Authors: []string{"另一刮削作者"},
	}, nil, false, "scrape:douban:999")
	require.NoError(t, err)
	assert.NotContains(t, written2, model.MetadataFieldAuthors)

	cur, _, err := svc.WorkMetadata(ctx, wid)
	require.NoError(t, err)
	assert.Equal(t, []string{"用户手改作者"}, cur.Authors)
}
