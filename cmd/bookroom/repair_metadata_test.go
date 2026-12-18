package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/serial"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func TestRepairMetadataDryRunCleanCompressVacuumAndRequeue(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	defer st.Close()

	lib, err := library.New(st, dataDir, 64<<20, false)
	require.NoError(t, err)
	ser := serial.New(st, dataDir)

	const (
		wkNullLocked = "wk_00000000000000000000000000000010"
		wkDirtyClean = "wk_00000000000000000000000000000011"
		wkSerialGap  = "wk_00000000000000000000000000000012"
		wkNoMatch    = "wk_00000000000000000000000000000013"
		wkComplete   = "wk_00000000000000000000000000000014"
		hashDirty    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
		hashSerial   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2"
		hashLocked   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa0"
		hashNoMatch  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa3"
		hashComplete = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa4"
	)
	now := time.Now().UnixMilli()

	// Locked work with dirty tags=["null"] and placeholder author MUST remain untouched.
	require.NoError(t, st.WQ.InsertWork(ctx, db.InsertWorkParams{
		ID: wkNullLocked, PrimaryHash: hashLocked,
		Title: "锁定书", Authors: `["Unknown"]`, NormTitle: "锁定书", NormAuthor: "unknown",
		Description: "完整", Publisher: "社", Language: "zh", CoverHash: "covlocked",
		Tags: "null", WorkType: "published", LockedFields: `["tags","authors"]`,
		CreatedAt: now, UpdatedAt: now,
	}))

	// Dirty work with tags="null", author=["Unknown"] -> gets cleaned into core gaps.
	require.NoError(t, st.WQ.InsertWork(ctx, db.InsertWorkParams{
		ID: wkDirtyClean, PrimaryHash: hashDirty,
		Title: "可修复书", Authors: `["Unknown","未知作者"]`, NormTitle: "可修复书", NormAuthor: "unknown",
		Tags: "null", WorkType: "unknown", LockedFields: `[]`,
		CreatedAt: now, UpdatedAt: now,
	}))

	// Serial gap work with multiline/format tags + plaintext chapter.
	require.NoError(t, st.WQ.InsertWork(ctx, db.InsertWorkParams{
		ID: wkSerialGap, PrimaryHash: hashSerial,
		Title: "连载缺口书", Authors: `["真作者"]`, NormTitle: "连载缺口书", NormAuthor: "真作者",
		Tags: `["TXT\n奇幻,连载"]`, WorkType: "webnovel", LockedFields: `[]`,
		CreatedAt: now, UpdatedAt: now,
	}))
	_, err = st.W.ExecContext(ctx, `
INSERT INTO serial_sources (work_id, source_id, book_url, toc_url, chapter_count, last_checked_at, last_updated_at)
VALUES (?, 'src1', 'https://example.com/book/1', 'https://example.com/toc/1', 1, ?, ?)`, wkSerialGap, now, now)
	require.NoError(t, err)
	plainHTML := `<html xmlns="http://www.w3.org/1999/xhtml"><body><h1>第1章</h1><p>` + strings.Repeat("这是很长的正文段落用于触发压缩效果。", 30) + `</p></body></html>`
	_, err = st.W.ExecContext(ctx, `
INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash)
VALUES (?, 0, '第1章', 'https://example.com/c1', ?, 'chash1')`, wkSerialGap, []byte(plainHTML))
	require.NoError(t, err)

	// Zero-query no_match work (real title, missing author/intro/cover/publisher/language).
	require.NoError(t, st.WQ.InsertWork(ctx, db.InsertWorkParams{
		ID: wkNoMatch, PrimaryHash: hashNoMatch,
		Title: "历史无作者匹配失败书", Authors: `[]`, NormTitle: "历史无作者匹配失败书", NormAuthor: "",
		Tags: `["历史"]`, WorkType: "webnovel", LockedFields: `[]`,
		CreatedAt: now, UpdatedAt: now,
	}))
	_, err = st.W.ExecContext(ctx, `
INSERT INTO scrape_jobs (work_id, status, attempts, next_run_at, last_error, updated_at)
VALUES (?, 'no_match', 0, 0, '', ?)`, wkNoMatch, now)
	require.NoError(t, err)

	// Already complete work -> must never be requeued.
	require.NoError(t, st.WQ.InsertWork(ctx, db.InsertWorkParams{
		ID: wkComplete, PrimaryHash: hashComplete,
		Title: "完整作品", Authors: `["作者甲"]`, NormTitle: "完整作品", NormAuthor: "作者甲",
		Description: "简介", Publisher: "出版社", Language: "zh-CN", CoverHash: "covcomp",
		Tags: `["文学"]`, WorkType: "published", LockedFields: `[]`,
		CreatedAt: now, UpdatedAt: now,
	}))

	// 1. Dry-run must leave DB untouched while accurately reporting counts.
	var dryBuf bytes.Buffer
	dryRep, err := runRepairMetadata(ctx, st, lib, ser, repairOptions{
		dryRun:         true,
		cleanMetadata:  true,
		compressSerial: true,
		requeueScrape:  true,
		requeueLimit:   10,
		requeueStagger: 2 * time.Second,
	}, &dryBuf)
	require.NoError(t, err)
	assert.Contains(t, dryBuf.String(), "DRY-RUN")
	assert.Equal(t, 2, dryRep.Clean.NullTagsBefore)
	assert.Equal(t, 1, dryRep.Clean.NullTagsAfter) // locked stays "null"
	assert.Equal(t, 2, dryRep.Clean.LockedFieldsSkipped)
	assert.Equal(t, 1, dryRep.Compress.PlaintextBefore)
	assert.Equal(t, 0, dryRep.Compress.PlaintextAfter)
	assert.Equal(t, 3, dryRep.Requeue.EligibleTotal)

	// Verify dry-run mutated nothing.
	wBefore, err := st.Q.GetWork(ctx, wkDirtyClean)
	require.NoError(t, err)
	assert.Equal(t, "null", wBefore.Tags)

	// 2. Apply clean + compress + vacuum + requeue (limit=2, stagger=2s).
	var applyBuf bytes.Buffer
	applyRep, err := runRepairMetadata(ctx, st, lib, ser, repairOptions{
		dryRun:         false,
		cleanMetadata:  true,
		compressSerial: true,
		vacuum:         true,
		requeueScrape:  true,
		requeueLimit:   2,
		requeueStagger: 2 * time.Second,
	}, &applyBuf)
	require.NoError(t, err)
	assert.Contains(t, applyBuf.String(), "APPLY")
	assert.Equal(t, 2, applyRep.Clean.WorksModified)
	assert.Equal(t, 1, applyRep.Clean.NullTagsAfter)
	assert.True(t, applyRep.Compress.VacuumRan)
	assert.Equal(t, 1, applyRep.Compress.CompressedChapters)
	assert.Equal(t, 0, applyRep.Compress.PlaintextAfter)
	assert.Less(t, applyRep.Compress.StoredBytesAfter, applyRep.Compress.RawBytesBefore)
	assert.Equal(t, 2, applyRep.Requeue.RequeuedCount)

	// Locked fields were NOT modified.
	lockedAfter, err := st.Q.GetWork(ctx, wkNullLocked)
	require.NoError(t, err)
	assert.Equal(t, "null", lockedAfter.Tags)
	assert.Equal(t, `["Unknown"]`, lockedAfter.Authors)

	// Dirty work cleaned properly.
	dirtyAfter, err := st.Q.GetWork(ctx, wkDirtyClean)
	require.NoError(t, err)
	assert.Equal(t, "[]", dirtyAfter.Tags)
	assert.Equal(t, "[]", dirtyAfter.Authors)

	// Serial multiline/format tags normalized cleanly.
	serialAfter, err := st.Q.GetWork(ctx, wkSerialGap)
	require.NoError(t, err)
	assert.Equal(t, `["奇幻"]`, serialAfter.Tags)

	// Compressed chapter inflates back identically.
	var stored []byte
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT clean_xhtml FROM serial_chapters WHERE work_id = ?`, wkSerialGap).Scan(&stored))
	assert.True(t, serial.IsCompressedChapterPayload(stored))
	inflated, err := serial.DecompressChapterPayload(stored)
	require.NoError(t, err)
	assert.Equal(t, plainHTML, string(inflated))

	// Requeued jobs have staggered next_run_at (~2s apart) and wkComplete has no scrape_job.
	j1, err := st.Q.GetScrapeJob(ctx, wkDirtyClean)
	require.NoError(t, err)
	j2, err := st.Q.GetScrapeJob(ctx, wkSerialGap)
	require.NoError(t, err)
	assert.Equal(t, "pending", j1.Status)
	assert.Equal(t, "pending", j2.Status)
	assert.GreaterOrEqual(t, j2.NextRunAt-j1.NextRunAt, int64(2000))

	_, err = st.Q.GetScrapeJob(ctx, wkComplete)
	assert.True(t, store.IsNotFound(err), "complete work must never be queued")
}
