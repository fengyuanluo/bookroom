package serial_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/serial"
	"bookroom/internal/store"
)

func TestSerialCompressedChaptersBatchedIngestAndDrafts(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	hc, err := library.NewHotCache(dataDir, 16<<20)
	require.NoError(t, err)
	svc := serial.New(st, dataDir)
	svc.ConfigureHotCache(hc)

	// 1. Compression helper shrinks typical XHTML and decodes legacy plaintext verbatim.
	plain := []byte(`<?xml version="1.0"?><html><body><p>` + strings.Repeat("这是正文测试内容。", 30) + `</p></body></html>`)
	comp := serial.CompressChapterPayload(plain)
	assert.True(t, serial.IsCompressedChapterPayload(comp))
	assert.Less(t, len(comp), len(plain))

	gotPlain, err := serial.DecompressChapterPayload(comp)
	require.NoError(t, err)
	assert.Equal(t, plain, gotPlain)

	legacy := []byte(`<html><body>legacy plaintext chapter</body></html>`)
	gotLegacy, err := serial.DecompressChapterPayload(legacy)
	require.NoError(t, err)
	assert.Equal(t, legacy, gotLegacy)

	// 2. >200 chapters triggers batched serial_chapters inserts, compresses stored blobs,
	// builds in dataDir/tmp (no stray files in library/), and warms HotCache.
	const nChapters = 215
	chapters := make([]serial.ChapterInput, nChapters)
	bodyText := strings.Repeat("长章节测试正文句子。", 25)
	for i := range nChapters {
		chapters[i] = serial.ChapterInput{
			Index:   i,
			Title:   fmt.Sprintf("第%d章", i+1),
			URL:     fmt.Sprintf("https://src.example/ch/%d", i),
			Content: fmt.Sprintf("内容-%d-%s", i, bodyText),
		}
	}
	res, err := svc.IngestBook(ctx, serial.IngestInput{
		SourceID: "src1", BookURL: "https://src.example/b/1", TocURL: "https://src.example/b/1",
		Title: "批量章节", Author: "作者", Format: "EPUB", Chapters: chapters,
	})
	require.NoError(t, err)
	require.Equal(t, nChapters, res.ChapterCount)

	// HotCache should already be warm on local SSD.
	stInfo, err := os.Stat(res.FilePath)
	require.NoError(t, err)
	resolvedPath, _, _, fromCache, err := hc.Resolve(ctx, res.Hash, res.FilePath, stInfo.Size(), false)
	require.NoError(t, err)
	assert.True(t, fromCache)
	assert.NotEqual(t, res.FilePath, resolvedPath)

	// Verify serial_chapters contains BRGZ: compressed payloads and chapter_count=215.
	var storedCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM serial_chapters WHERE work_id = ?`, res.WorkID).Scan(&storedCount))
	require.Equal(t, nChapters, storedCount)
	var sampleBlob []byte
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT clean_xhtml FROM serial_chapters WHERE work_id = ? AND chapter_idx = 0`, res.WorkID).Scan(&sampleBlob))
	assert.True(t, serial.IsCompressedChapterPayload(sampleBlob))

	// AppendChapters reads and decompresses the compressed chapters seamlessly
	// (include >350 KiB varied content so the rebuilt EPUB crosses the 262144-byte PartialMD5 offset).
	var uncompressible strings.Builder
	for j := range 25000 {
		h := uint64(j)*6364136223846793005 + 1442695040888963407
		fmt.Fprintf(&uncompressible, "%x%x\n", h, h^(h>>17))
	}
	appRes, err := svc.AppendChapters(ctx, res.WorkID, []serial.ChapterInput{
		{Index: nChapters, Title: "第216章", URL: "https://src.example/ch/215", Content: uncompressible.String()},
	}, nil, "")
	require.NoError(t, err)
	assert.Equal(t, nChapters+1, appRes.ChapterCount)

	// Verify no .tmp files left in library/.
	entries, err := os.ReadDir(filepath.Join(dataDir, "library"))
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".tmp-"), "no staging tmp file in library root")
	}

	// 3. Draft save, 24h expiry cleanup, load, and delete.
	require.NoError(t, svc.SaveDraftChapterBatch(ctx, "s1", "b1", []serial.ChapterInput{
		{Index: 0, Title: "Ch1", URL: "u1", Content: "Draft body 1 " + bodyText},
		{Index: 1, Title: "Ch2", URL: "u2", Content: "Draft body 2 " + bodyText},
	}))
	oldTS := time.Now().Add(-25 * time.Hour).UnixMilli()
	_, err = st.W.ExecContext(ctx, `UPDATE serial_import_drafts SET updated_at = ? WHERE chapter_idx = 1`, oldTS)
	require.NoError(t, err)

	loaded, err := svc.LoadDraftChapters(ctx, "s1", "b1")
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	assert.Equal(t, "Draft body 1 "+bodyText, loaded[0].Content)

	require.NoError(t, svc.DeleteDraftChapters(ctx, "s1", "b1"))
	loaded, err = svc.LoadDraftChapters(ctx, "s1", "b1")
	require.NoError(t, err)
	assert.Empty(t, loaded)
}
