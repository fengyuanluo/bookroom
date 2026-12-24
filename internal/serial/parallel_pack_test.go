package serial

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/store"
)

func TestParallelChapterPackagingDeterminismAndProgress(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UnixMilli()
	_, err = st.W.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, is_admin, created_at, updated_at) VALUES ('u1', 'alice', 'hash', 1, ?, ?)`, now, now)
	require.NoError(t, err)
	svc := New(st, dataDir)

	rules := []legado.ReplaceRule{
		{
			ID: "r1", Name: "strip-ad", Pattern: `(?<=。)\s*【广告\d+】`, Replacement: "",
			ScopeContent: true, IsEnabled: true, IsRegex: true, TimeoutMs: 50,
		},
		{
			ID: "r2", Name: "quote-norm", Pattern: `“([^”\n]+)”`, Replacement: "「$1」",
			ScopeContent: true, IsEnabled: true, IsRegex: true, TimeoutMs: 50,
		},
		{
			ID: "r3", Name: "title-norm", Pattern: `(?<=第)(\d+)(?=章)`, Replacement: "0$1",
			ScopeTitle: true, IsEnabled: true, IsRegex: true, TimeoutMs: 50,
		},
	}

	const totalCh = 80
	chapters := make([]ChapterInput, totalCh)
	for i := range totalCh {
		chapters[i] = ChapterInput{
			Index:   i,
			Title:   fmt.Sprintf("第%d章 测试", i+1),
			URL:     fmt.Sprintf("https://example.invalid/book/ch/%d", i+1),
			Content: fmt.Sprintf("这是第%d章正文。“你好”。【广告%d】\n第二段内容。", i+1, i+1),
		}
	}

	var progressCalls []int
	res, err := svc.IngestBook(ctx, IngestInput{
		UserID:       "u1",
		SourceID:     "src_par",
		SourceScope:  "https://example.invalid",
		BookURL:      "https://example.invalid/book/par1",
		Title:        "并行打包测试",
		Author:       "测试作者",
		Format:       "EPUB",
		Chapters:     chapters,
		ReplaceRules: rules,
		OnProgress: func(done, total int) {
			assert.Equal(t, totalCh, total)
			progressCalls = append(progressCalls, done)
		},
	})
	require.NoError(t, err)
	require.Equal(t, totalCh, res.ChapterCount)
	require.NotEmpty(t, progressCalls)
	assert.Equal(t, totalCh, progressCalls[len(progressCalls)-1])
	for i := 1; i < len(progressCalls); i++ {
		assert.GreaterOrEqual(t, progressCalls[i], progressCalls[i-1], "progress must be monotonic")
	}

	// Verify EPUB archive contains every chapter in deterministic purified form.
	zr, err := zip.OpenReader(res.FilePath)
	require.NoError(t, err)
	defer zr.Close()
	byName := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		byName[f.Name] = f
	}
	for _, idx := range []int{0, 17, 63, 79} {
		name := fmt.Sprintf("OEBPS/chapters/chapter-%06d.xhtml", idx+1)
		zf, ok := byName[name]
		require.True(t, ok, "missing %s", name)
		rc, err := zf.Open()
		require.NoError(t, err)
		bodyBytes, err := io.ReadAll(rc)
		_ = rc.Close()
		require.NoError(t, err)
		body := string(bodyBytes)
		assert.Contains(t, body, fmt.Sprintf("第0%d章 测试", idx+1))
		assert.Contains(t, body, "「你好」。")
		assert.NotContains(t, body, "【广告")
	}

	// Verify stored serial_chapters are compressed with BRGZ: and match exact count/order.
	var storedCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM serial_chapters WHERE work_id = ?`, res.WorkID).Scan(&storedCount))
	assert.Equal(t, totalCh, storedCount)

	var blob []byte
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT clean_xhtml FROM serial_chapters WHERE work_id = ? AND chapter_idx = 63`, res.WorkID).Scan(&blob))
	plain, err := DecompressChapterPayload(blob)
	require.NoError(t, err)
	assert.Contains(t, string(plain), "这是第64章正文。「你好」。")

	// Verify AppendChapters & RebuildAllChaptersWithProgress work cleanly with parallel batches.
	extra := make([]ChapterInput, 20)
	for i := range extra {
		extra[i] = ChapterInput{
			Index:   totalCh + i,
			Title:   fmt.Sprintf("第%d章 追加", totalCh+i+1),
			URL:     fmt.Sprintf("https://example.invalid/book/ch/%d", totalCh+i+1),
			Content: fmt.Sprintf("追加正文第%d章。“世界”。【广告99】", totalCh+i+1),
		}
	}
	appRes, err := svc.AppendChapters(ctx, res.WorkID, extra, rules, "https://example.invalid")
	require.NoError(t, err)
	assert.Equal(t, totalCh+20, appRes.ChapterCount)
	assert.Equal(t, 20, appRes.AddedCount)

	var rebuildDone int
	all100 := append(chapters, extra...)
	rebRes, err := svc.RebuildAllChaptersWithProgress(ctx, res.WorkID, all100, rules, "https://example.invalid", func(done, total int) {
		assert.Equal(t, 100, total)
		rebuildDone = done
	})
	require.NoError(t, err)
	assert.Equal(t, 100, rebRes.ChapterCount)
	assert.Equal(t, 100, rebuildDone)

	// Verify TXT snapshot parallel path too.
	var txtDone int
	txtRes, err := svc.IngestBook(ctx, IngestInput{
		UserID:       "u1",
		SourceID:     "src_par",
		SourceScope:  "https://example.invalid",
		BookURL:      "https://example.invalid/book/par-txt",
		Title:        "并行TXT测试",
		Author:       "测试作者",
		Format:       "TXT",
		Chapters:     chapters[:24],
		ReplaceRules: rules,
		OnProgress: func(done, total int) {
			txtDone = done
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 24, txtRes.ChapterCount)
	assert.Equal(t, 24, txtDone)
}

func TestParallelPackagingSpeedupWithHeavyRegexp2(t *testing.T) {
	// Smoke benchmark comparing 1-worker vs multi-worker chapterBatchPreparer with
	// lookbehind+lookahead regexp2 rules (like production clean-text bundles).
	rules := []legado.ReplaceRule{
		{
			ID: "h1", Name: "heavy1",
			Pattern:      `(?<=[\p{Han}])(?:[，、。：；！？…]+)(?=[”」]|$)|(?<![\d])(?:\.{3,}|…+)(?!\d)`,
			Replacement:  "……",
			ScopeContent: true, IsEnabled: true, IsRegex: true, TimeoutMs: 50,
		},
		{
			ID: "h2", Name: "heavy2",
			Pattern:      `(?i)(?<=\n)(?:[（【]?PS\d?\b|作者有话要?说)[^\n]*$`,
			Replacement:  "",
			ScopeContent: true, IsEnabled: true, IsRegex: true, TimeoutMs: 50,
		},
		{
			ID: "h3", Name: "heavy3",
			Pattern:      `“([^”\n]{1,40})”`,
			Replacement:  "「$1」",
			ScopeContent: true, IsEnabled: true, IsRegex: true, TimeoutMs: 50,
		},
	}

	const n = 64
	para := strings.Repeat("这是一段正常的中文小说正文内容，“他说完这句话之后便转身离去”。\n", 40) + "PS：求月票推荐票\n"
	chs := make([]ChapterInput, n)
	for i := range n {
		chs[i] = ChapterInput{Index: i, Title: fmt.Sprintf("第%d章", i+1), Content: para}
	}

	ctx := context.Background()
	tp := legado.CompileReplacePlan(rules, true, "")
	cp := legado.CompileReplacePlan(rules, false, "")

	t0 := time.Now()
	p1 := newChapterBatchPreparer(ctx, chs, 0, tp, cp, true, nil)
	p1.workers = 1
	for {
		_, ok, err := p1.next()
		require.NoError(t, err)
		if !ok {
			break
		}
	}
	d1 := time.Since(t0)

	t1 := time.Now()
	pN := newChapterBatchPreparer(ctx, chs, 0, tp, cp, true, nil)
	for {
		_, ok, err := pN.next()
		require.NoError(t, err)
		if !ok {
			break
		}
	}
	dN := time.Since(t1)
	t.Logf("64 chapters heavy regexp2: 1-worker=%v, %d-workers=%v", d1, pN.workers, dN)
}
