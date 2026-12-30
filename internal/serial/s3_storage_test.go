package serial

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/blobstore"
	"bookroom/internal/store"
	"bookroom/internal/testutil"
)

func TestSerialS3IngestAppendRebuildAndRollback(t *testing.T) {
	fake := testutil.NewFakeS3(t, "serial-bkt", "", "", "us-east-1")
	blobs, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:  fake.APIServer.URL,
		Region:    "us-east-1",
		Bucket:    "serial-bkt",
		PathStyle: true,
	}.WithCredentials(fake.AccessKey, fake.SecretKey))
	require.NoError(t, err)

	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	_, err = st.W.ExecContext(ctx, `INSERT INTO users (id, username, email, password_hash, is_admin, created_at, updated_at) VALUES ('u1', 'u1', 'u1@example.com', 'hash', 1, 1, 1)`)
	require.NoError(t, err)

	svc := New(st, dir)
	svc.ConfigureBlobStore(blobs)

	coverPNG := testutil.PNG(t)

	// 1. Ingest EPUB3 serial with cover -> book & cover uploaded to S3, tmpDir clean.
	res1, err := svc.IngestBook(ctx, IngestInput{
		UserID:     "u1",
		SourceID:   "src-1",
		BookURL:    "https://example.com/book/1",
		Title:      "凡人修仙传",
		AuthorList: []string{"忘语"},
		Format:     "EPUB",
		CoverBytes: coverPNG,
		CoverMIME:  "image/png",
		Chapters: []ChapterInput{
			{Title: "第一章 山边小村", URL: "https://example.com/c1", Content: "韩立出生在山边小村。"},
			{Title: "第二章 青牛镇", URL: "https://example.com/c2", Content: "三叔带他去七玄门。"},
		},
	})
	require.NoError(t, err)
	require.True(t, res1.IsSerial)
	assert.Equal(t, 2, res1.ChapterCount)

	v1Key := blobstore.BookKey(res1.Hash, res1.Hash+".epub")
	v1Bytes, ok := fake.GetBytes(v1Key)
	require.True(t, ok, "v1 EPUB must exist in S3")
	assert.NotEmpty(t, v1Bytes)

	var coverFile string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT cover_file FROM works WHERE id = ?`, res1.WorkID).Scan(&coverFile))
	require.NotEmpty(t, coverFile)
	_, ok = fake.GetBytes(blobstore.CoverKey(coverFile))
	require.True(t, ok, "serial cover must exist in S3")

	// 2. AppendChapters in S3 mode loads existing cover from S3 and embeds it in v2 EPUB3!
	res2, err := svc.AppendChapters(ctx, res1.WorkID, []ChapterInput{
		{Title: "第三章 七玄门", URL: "https://example.com/c3", Content: "墨大夫收他为徒。"},
	}, nil, "")
	require.NoError(t, err)
	assert.NotEqual(t, res1.Hash, res2.Hash)
	assert.Equal(t, 3, res2.ChapterCount)

	v2Key := blobstore.BookKey(res2.Hash, res2.Hash+".epub")
	v2Bytes, ok := fake.GetBytes(v2Key)
	require.True(t, ok, "v2 EPUB must exist in S3")
	zr, err := zip.NewReader(bytes.NewReader(v2Bytes), int64(len(v2Bytes)))
	require.NoError(t, err)
	hasEmbeddedCover := false
	for _, f := range zr.File {
		if f.Name == "OEBPS/cover.xhtml" {
			hasEmbeddedCover = true
		}
	}
	assert.True(t, hasEmbeddedCover, "AppendChapters must read cover from S3 and embed it in rebuilt EPUB3")

	// 3. Rollback on DB failure after S3 upload deletes the orphan EPUB3 from S3!
	keysBefore := fake.Keys()
	svc.TestHookFailBeforeCommit = func() error { return errors.New("simulated sqlite commit failure") }
	_, err = svc.AppendChapters(ctx, res1.WorkID, []ChapterInput{
		{Title: "第四章 失败回滚", URL: "https://example.com/c4", Content: "这一章不该残留。"},
	}, nil, "")
	require.Error(t, err)
	svc.TestHookFailBeforeCommit = nil
	assert.Equal(t, keysBefore, fake.Keys(), "failed AppendChapters commit must delete newly uploaded S3 EPUB")

	// 4. RebuildAllChapters works end-to-end against S3.
	res3, err := svc.RebuildAllChapters(ctx, res1.WorkID, []ChapterInput{
		{Title: "第一章 重排", URL: "https://example.com/c1", Content: "重排后正文。"},
		{Title: "第二章 重排", URL: "https://example.com/c2", Content: "第二章正文。"},
		{Title: "第三章 重排", URL: "https://example.com/c3", Content: "第三章正文。"},
	}, nil, "")
	require.NoError(t, err)
	v3Key := blobstore.BookKey(res3.Hash, res3.Hash+".epub")
	_, ok = fake.GetBytes(v3Key)
	require.True(t, ok, "v3 rebuilt EPUB must exist in S3")

	// Verify no leaked temp files in tmpDir.
	tmpEntries, err := os.ReadDir(filepath.Join(dir, "tmp"))
	require.NoError(t, err)
	assert.Empty(t, tmpEntries)
}
