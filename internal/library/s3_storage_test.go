package library

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/blobstore"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/testutil"
)

func openS3Library(t *testing.T, prefix string) (*Service, *store.Store, *testutil.FakeS3, string) {
	t.Helper()
	fake := testutil.NewFakeS3(t, "lib-bucket", "", "", "us-east-1")
	blobs, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:       fake.APIServer.URL,
		PublicEndpoint: fake.PublicServer.URL,
		Region:         "us-east-1",
		Bucket:         "lib-bucket",
		PathStyle:      true,
		Prefix:         prefix,
	}.WithCredentials(fake.AccessKey, fake.SecretKey))
	require.NoError(t, err)
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	svc, err := NewWithBlobStore(st, dir, 64<<20, false, blobs)
	require.NoError(t, err)
	return svc, st, fake, dir
}

func makeLargePNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func TestLibraryS3LifecycleThumbsHotCacheAndCleanup(t *testing.T) {
	svc, st, fake, dir := openS3Library(t, "")
	ctx := context.Background()

	// In S3 mode, local library/ and covers/ directories are NOT created; tmp/ and thumbs/ ARE.
	_, err := os.Stat(filepath.Join(dir, "library"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(dir, "covers"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(dir, "thumbs"))
	assert.NoError(t, err)

	// 1. Ingest EPUB with cover -> stored 1:1 under library/<h[:2]>/<h>/<h>.epub and covers/<cf[:2]>/<cf>.
	ep := testutil.WriteEPUB(t, t.TempDir(), "三体.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", Language: "zh-CN", Cover: true,
	})
	book, created, err := svc.IngestFile(ctx, ep, IngestOptions{AddedBy: "admin"})
	require.NoError(t, err)
	require.True(t, created)

	bf, err := svc.BookFile(ctx, book.Hash)
	require.NoError(t, err)
	assert.Empty(t, bf.Path, "S3 BookFile must not expose local disk path")
	assert.Nil(t, bf.HotCache, "S3 BookFile must not attach HotCache for HTTP downloads")
	assert.Equal(t, blobstore.BookKey(book.Hash, book.Hash+".epub"), bf.BlobKey)

	s3BookBytes, exists := fake.GetBytes(bf.BlobKey)
	require.True(t, exists)
	origBytes, err := os.ReadFile(ep)
	require.NoError(t, err)
	assert.Equal(t, origBytes, s3BookBytes)

	cf, covHash, err := svc.CoverFile(ctx, book.Hash)
	require.NoError(t, err)
	assert.Empty(t, cf.Path)
	assert.NotEmpty(t, covHash)
	_, exists = fake.GetBytes(cf.BlobKey)
	require.True(t, exists)

	// 2. Replace cover with a 800x1200 image -> old cover deleted from S3, new cover persisted.
	bigCover := makeLargePNG(t, 800, 1200, color.RGBA{20, 120, 220, 255})
	oldCoverKey := cf.BlobKey
	_, err = svc.SetCover(ctx, "admin", book.Hash, bigCover)
	require.NoError(t, err)
	_, exists = fake.GetBytes(oldCoverKey)
	assert.False(t, exists, "superseded S3 cover must be deleted")

	cf2, covHash2, err := svc.CoverFile(ctx, book.Hash)
	require.NoError(t, err)
	require.NotEqual(t, oldCoverKey, cf2.BlobKey)
	_, exists = fake.GetBytes(cf2.BlobKey)
	require.True(t, exists)

	// 3. Thumbnail (?w=320): first call fetches from S3 ONCE and persists to local SSD thumbs/.
	fake.ResetCounters()
	w320 := 320
	res1, err := svc.CoverRepresentation(ctx, book.Hash, &w320)
	require.NoError(t, err)
	assert.Equal(t, covHash2+"-w320", res1.ETag)
	assert.NotEmpty(t, res1.Data)
	assert.Equal(t, 1, fake.CountRequests("api", "GetObject"))

	// Verify local SSD thumb file exists under <dataDir>/thumbs/<covHash2[:2]>/<covHash2>-w320.*
	matches, err := filepath.Glob(filepath.Join(svc.ThumbDir(), covHash2[:2], covHash2+"-w320.*"))
	require.NoError(t, err)
	require.Len(t, matches, 1)

	// Clear in-memory LRU (simulating server restart) -> next ?w=320 MUST hit local SSD thumbs/ with 0 S3 GETs!
	svc.thumbs.mu.Lock()
	svc.thumbs.entries = nil
	svc.thumbs.order = nil
	svc.thumbs.totalBytes = 0
	svc.thumbs.mu.Unlock()

	res2, err := svc.CoverRepresentation(ctx, book.Hash, &w320)
	require.NoError(t, err)
	assert.Equal(t, res1.Data, res2.Data)
	assert.Equal(t, covHash2+"-w320", res2.ETag)
	assert.Equal(t, 1, fake.CountRequests("api", "GetObject"), "restart/eviction must serve thumbnail from local SSD thumbs/ with 0 S3 calls")

	// 4. Small cover (<= 320px) on ?w=320 in S3 mode also caches locally in thumbs/ so scrolling hits 0 repeat S3 GETs!
	smallCover := makeLargePNG(t, 100, 150, color.RGBA{220, 40, 40, 255})
	_, err = svc.SetCover(ctx, "admin", book.Hash, smallCover)
	require.NoError(t, err)
	// Old thumbnail must be evicted on cover replace.
	matches, _ = filepath.Glob(filepath.Join(svc.ThumbDir(), covHash2[:2], covHash2+"-*"))
	assert.Empty(t, matches)

	fake.ResetCounters()
	resSmall1, err := svc.CoverRepresentation(ctx, book.Hash, &w320)
	require.NoError(t, err)
	assert.Equal(t, smallCover, resSmall1.Data)
	assert.Equal(t, 1, fake.CountRequests("api", "GetObject"))
	// Simulate restart:
	svc.thumbs.mu.Lock()
	svc.thumbs.entries = nil
	svc.thumbs.order = nil
	svc.thumbs.totalBytes = 0
	svc.thumbs.mu.Unlock()
	resSmall2, err := svc.CoverRepresentation(ctx, book.Hash, &w320)
	require.NoError(t, err)
	assert.Equal(t, smallCover, resSmall2.Data)
	assert.Equal(t, resSmall1.ETag, resSmall2.ETag)
	assert.Equal(t, 1, fake.CountRequests("api", "GetObject"), "small cover ?w=320 must also be served from local SSD thumbs/ on repeat requests")

	// 5. Legacy full_sha256 backfill streams from S3 and rejects partialMD5 collision with 409!
	_, err = st.W.ExecContext(ctx, `UPDATE library_books SET full_sha256 = '' WHERE hash = ?`, book.Hash)
	require.NoError(t, err)
	// Re-ingest same file -> backfills full_sha256 from S3 cleanly.
	_, created2, err := svc.IngestFile(ctx, ep, IngestOptions{AddedBy: "admin"})
	require.NoError(t, err)
	assert.False(t, created2)
	// Mutate bytes on S3 and clear full_sha256 again -> 409 Conflict!
	tampered := append([]byte(nil), origBytes...)
	tampered[len(tampered)-1] ^= 0xff
	fake.PutRaw(bf.BlobKey, tampered, "application/epub+zip")
	_, err = st.W.ExecContext(ctx, `UPDATE library_books SET full_sha256 = '' WHERE hash = ?`, book.Hash)
	require.NoError(t, err)
	_, _, err = svc.IngestFile(ctx, ep, IngestOptions{AddedBy: "admin"})
	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, 409, ae.Status)
	// Restore original bytes on S3.
	fake.PutRaw(bf.BlobKey, origBytes, "application/epub+zip")

	// 6. MoveFile split into new work: materializes book from S3 via HotCache.ResolveLocalPath, re-parses metadata & cover!
	require.NotNil(t, book.WorkId)
	bookWorkID := *book.WorkId
	ep2 := testutil.WriteEPUB(t, t.TempDir(), "second.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", Language: "zh-CN", Cover: true, Salt: "alt-edition",
	})
	book2, _, err := svc.IngestFile(ctx, ep2, IngestOptions{AddedBy: "admin", WorkID: bookWorkID})
	require.NoError(t, err)
	require.NotNil(t, book2.WorkId)
	require.Equal(t, bookWorkID, *book2.WorkId)

	splitBook, err := svc.MoveFile(ctx, "admin", book2.Hash, nil)
	require.NoError(t, err)
	require.NotNil(t, splitBook.WorkId)
	splitWorkID := *splitBook.WorkId
	assert.NotEqual(t, bookWorkID, splitWorkID)
	assert.Equal(t, "三体", splitBook.Title)
	assert.True(t, splitBook.HasCover)

	// 7. MergeWorks deletes superseded source work cover from S3.
	splitCF, _, err := svc.CoverFile(ctx, splitBook.Hash)
	require.NoError(t, err)
	_, err = svc.MergeWorks(ctx, "admin", []model.MergeWorksItem{{
		TargetWorkId:  bookWorkID,
		SourceWorkIds: []string{splitWorkID},
	}})
	require.NoError(t, err)
	_, exists = fake.GetBytes(splitCF.BlobKey)
	assert.False(t, exists, "merged source cover must be deleted from S3")

	// 8. DeleteWork deletes all books & cover from S3 and cleans local tmpDir.
	require.NoError(t, svc.DeleteWork(ctx, bookWorkID))
	assert.Empty(t, fake.Keys(), "DeleteWork must remove every book and cover from S3")
	tmpEntries, err := os.ReadDir(svc.TmpDir())
	require.NoError(t, err)
	assert.Empty(t, tmpEntries, "no leaked temp files in tmpDir")
}
