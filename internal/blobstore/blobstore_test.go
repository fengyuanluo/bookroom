package blobstore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/blobstore"
	"bookroom/internal/testutil"
)

func TestKeyHelpersAndCleanKey(t *testing.T) {
	hash := strings.Repeat("ab", 16)
	assert.Equal(t, "library/ab/"+hash+"/"+hash+".epub", blobstore.BookKey(hash, hash+".epub"))
	assert.Equal(t, "covers/cd/cd1234-deadbeef.jpg", blobstore.CoverKey("cd1234-deadbeef.jpg"))
	assert.Equal(t, "covers/a", blobstore.CoverKey("a"))

	ok := blobstore.ObjectKey("u1", "u1/Readest/Fonts/font.ttf")
	sum := sha256.Sum256([]byte("u1/Readest/Fonts/font.ttf"))
	h := hex.EncodeToString(sum[:])
	assert.Equal(t, "objects/u1/"+h[:2]+"/"+h, ok)
	assert.Equal(t, "objects/u1/", blobstore.UserObjectsPrefix("u1"))

	for _, bad := range []string{"", "/a", "a/", "a//b", "a/./b", "a/../b", `a\b`, "a\x00b", "a\nb"} {
		_, err := blobstore.CleanKey(bad)
		assert.Error(t, err, "key %q must be rejected", bad)
	}
	got, err := blobstore.CleanKey("library/ab/c/d.epub")
	require.NoError(t, err)
	assert.Equal(t, "library/ab/c/d.epub", got)
}

func TestFormatAttachmentDisposition(t *testing.T) {
	assert.Equal(t, `attachment; filename="book.epub"`, blobstore.FormatAttachmentDisposition("book.epub"))
	assert.Equal(t, `attachment; filename="my book (1).pdf"`, blobstore.FormatAttachmentDisposition("my book (1).pdf"))

	cjk := blobstore.FormatAttachmentDisposition("三体.epub")
	assert.Equal(t, `attachment; filename="download.epub"; filename*=UTF-8''%E4%B8%89%E4%BD%93.epub`, cjk)

	mixed := blobstore.FormatAttachmentDisposition("Vol 1 三体.epub")
	assert.Contains(t, mixed, `filename="Vol 1.epub"`)
	assert.Contains(t, mixed, `filename*=UTF-8''Vol%201%20%E4%B8%89%E4%BD%93.epub`)

	// Control characters and slashes are scrubbed; long filenames stay bounded.
	dirty := blobstore.FormatAttachmentDisposition("../bad\r\nname/foo.txt")
	assert.NotContains(t, dirty, "\r")
	assert.NotContains(t, dirty, "\n")
	assert.NotContains(t, dirty, "/")

	longName := strings.Repeat("书", 200) + ".epub"
	longDisp := blobstore.FormatAttachmentDisposition(longName)
	assert.Less(t, len(longDisp), 1024)
	assert.True(t, strings.HasSuffix(longDisp, ".epub"))
}

func TestLocalStoreCRUDAndNoClobber(t *testing.T) {
	dir := t.TempDir()
	st, err := blobstore.NewLocal(dir)
	require.NoError(t, err)
	ctx := context.Background()

	assert.Equal(t, blobstore.BackendLocal, st.Backend())
	u, ok, err := st.PresignGet(ctx, "library/aa/aabb/aabb.epub", blobstore.PresignGetOptions{})
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, u)

	hash := "ab" + strings.Repeat("0", 30)
	key := blobstore.BookKey(hash, hash+".epub")
	p, hasLocal := st.LocalPath(key)
	require.True(t, hasLocal)
	assert.Equal(t, filepath.Join(dir, "library", "ab", hash, hash+".epub"), p)

	_, err = st.Stat(ctx, key)
	require.Error(t, err)
	assert.ErrorIs(t, err, blobstore.ErrNotExist)
	assert.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, st.Put(ctx, key, strings.NewReader("hello-book"), 10, blobstore.PutOptions{}))
	info, err := st.Stat(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(10), info.Size)

	// NoClobber keeps existing data untouched and reports ErrAlreadyExists.
	require.ErrorIs(t, st.Put(ctx, key, strings.NewReader("overwrite"), 9, blobstore.PutOptions{NoClobber: true}), blobstore.ErrAlreadyExists)
	rc, _, err := st.Open(ctx, key)
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	assert.Equal(t, "hello-book", string(got))

	// PutFromFile with NoClobber reports created=false for existing key.
	src := filepath.Join(t.TempDir(), "src.epub")
	require.NoError(t, os.WriteFile(src, []byte("other"), 0o644))
	created, err := st.PutFromFile(ctx, key, src, blobstore.PutOptions{NoClobber: true})
	require.NoError(t, err)
	assert.False(t, created)

	// Delete removes the file and its empty per-hash directory, and is idempotent.
	require.NoError(t, st.Delete(ctx, key))
	require.NoError(t, st.Delete(ctx, key))
	_, err = os.Stat(filepath.Dir(p))
	assert.True(t, os.IsNotExist(err))

	// DeletePrefix cleans a user's object subtree.
	k1 := blobstore.ObjectKey("u1", "u1/a")
	k2 := blobstore.ObjectKey("u1", "u1/b")
	require.NoError(t, st.Put(ctx, k1, strings.NewReader("1"), 1, blobstore.PutOptions{}))
	require.NoError(t, st.Put(ctx, k2, strings.NewReader("2"), 1, blobstore.PutOptions{}))
	require.NoError(t, st.DeletePrefix(ctx, blobstore.UserObjectsPrefix("u1")))
	_, err = st.Stat(ctx, k1)
	assert.ErrorIs(t, err, blobstore.ErrNotExist)
	_, err = st.Stat(ctx, k2)
	assert.ErrorIs(t, err, blobstore.ErrNotExist)
}

func TestS3StoreDualEndpointPrefixAndPresign(t *testing.T) {
	fake := testutil.NewFakeS3(t, "books", "", "", "us-east-1")
	store, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:       fake.APIServer.URL,
		PublicEndpoint: fake.PublicServer.URL,
		Region:         "us-east-1",
		Bucket:         "books",
		PathStyle:      true,
		PresignTTL:     15 * time.Minute,
		Prefix:         "/tenant/br/",
	}.WithCredentials(fake.AccessKey, fake.SecretKey))
	require.NoError(t, err)
	ctx := context.Background()

	assert.Equal(t, blobstore.BackendS3, store.Backend())
	_, hasLocal := store.LocalPath("library/a/b/c.epub")
	assert.False(t, hasLocal)

	// Missing object normalizes to both blobstore.ErrNotExist and os.ErrNotExist.
	_, err = store.Stat(ctx, "library/aa/missing/missing.epub")
	require.Error(t, err)
	assert.ErrorIs(t, err, blobstore.ErrNotExist)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, _, err = store.Open(ctx, "library/aa/missing/missing.epub")
	require.Error(t, err)
	assert.ErrorIs(t, err, blobstore.ErrNotExist)
	assert.ErrorIs(t, err, os.ErrNotExist)

	// Put hits internal APIServer, NOT PublicServer, and prepends trimmed Prefix.
	hash := "ab" + strings.Repeat("c", 30)
	key := blobstore.BookKey(hash, hash+".epub")
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	require.NoError(t, store.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), blobstore.PutOptions{
		ContentType: "application/epub+zip",
	}))
	assert.Equal(t, 1, fake.CountRequests("api", "PutObject"))
	assert.Equal(t, 0, fake.CountRequests("public", "PutObject"))

	raw, exists := fake.GetBytes("tenant/br/" + key)
	require.True(t, exists)
	assert.Equal(t, payload, raw)

	// PresignGet uses PublicEndpoint and carries ResponseContentType + RFC 5987 ResponseContentDisposition.
	disp := blobstore.FormatAttachmentDisposition("三体.epub")
	signedURL, ok, err := store.PresignGet(ctx, key, blobstore.PresignGetOptions{
		ContentType:        "application/epub+zip",
		ContentDisposition: disp,
	})
	require.NoError(t, err)
	require.True(t, ok)

	parsed, err := url.Parse(signedURL)
	require.NoError(t, err)
	pubParsed, err := url.Parse(fake.PublicServer.URL)
	require.NoError(t, err)
	apiParsed, err := url.Parse(fake.APIServer.URL)
	require.NoError(t, err)
	assert.Equal(t, pubParsed.Host, parsed.Host, "presigned URL must point at S3PublicEndpoint")
	assert.NotEqual(t, apiParsed.Host, parsed.Host)
	assert.Equal(t, "application/epub+zip", parsed.Query().Get("response-content-type"))
	assert.Equal(t, disp, parsed.Query().Get("response-content-disposition"))

	// Executing GET (and Range GET) against the presigned URL passes SigV4 verification on PublicServer!
	resp, err := http.Get(signedURL)
	require.NoError(t, err)
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, payload, got)
	assert.Equal(t, "application/epub+zip", resp.Header.Get("Content-Type"))
	assert.Equal(t, disp, resp.Header.Get("Content-Disposition"))
	assert.Equal(t, 1, fake.CountRequests("public", "GetObject"))

	rangeReq, err := http.NewRequest(http.MethodGet, signedURL, nil)
	require.NoError(t, err)
	rangeReq.Header.Set("Range", "bytes=10-19")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	require.NoError(t, err)
	rangeBody, err := io.ReadAll(rangeResp.Body)
	rangeResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusPartialContent, rangeResp.StatusCode)
	assert.Equal(t, payload[10:20], rangeBody)

	// Paginated DeletePrefix respects prefix and clears all matching objects.
	fake.MaxListKeys = 2
	for i := range 5 {
		k := blobstore.ObjectKey("u9", "u9/item-"+string(rune('a'+i)))
		require.NoError(t, store.Put(ctx, k, strings.NewReader("v"), 1, blobstore.PutOptions{}))
	}
	require.NoError(t, store.DeletePrefix(ctx, blobstore.UserObjectsPrefix("u9")))
	assert.Equal(t, []string{"tenant/br/" + key}, fake.Keys())

	// Delete is idempotent.
	require.NoError(t, store.Delete(ctx, key))
	require.NoError(t, store.Delete(ctx, key))
	assert.Empty(t, fake.Keys())
}

// deterministicReader generates a deterministic pseudo-random stream of exact length
// without allocating the full payload in RAM (wrapped to hide io.ReadSeeker/io.ReaderAt).
type deterministicReader struct {
	rem int64
	off int64
}

func (d *deterministicReader) Read(p []byte) (int, error) {
	if d.rem <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > d.rem {
		p = p[:d.rem]
	}
	for i := range p {
		p[i] = byte((d.off + int64(i)*31) & 0xff)
	}
	d.off += int64(len(p))
	d.rem -= int64(len(p))
	return len(p), nil
}

func sha256Deterministic(total int64) string {
	h := sha256.New()
	_, _ = io.Copy(h, &deterministicReader{rem: total})
	return hex.EncodeToString(h.Sum(nil))
}

func TestS3StoreMultipartAbove32MiBStreamingAndFile(t *testing.T) {
	fake := testutil.NewFakeS3(t, "books", "", "", "us-east-1")
	store, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:  fake.APIServer.URL,
		Bucket:    "books",
		PathStyle: true,
	}.WithCredentials(fake.AccessKey, fake.SecretKey))
	require.NoError(t, err)
	ctx := context.Background()

	const totalSize int64 = 34 << 20 // 34 MiB -> 3 parts (16 MiB + 16 MiB + 2 MiB)
	wantSHA := sha256Deterministic(totalSize)

	// 1. Streaming Put with unknown size (-1) > 32 MiB must use Multipart Upload (0 single PutObject calls).
	streamKey := "library/11/11111111111111111111111111111111/stream.epub"
	require.NoError(t, store.Put(ctx, streamKey, &deterministicReader{rem: totalSize}, -1, blobstore.PutOptions{
		ContentType: "application/epub+zip",
	}))
	assert.Equal(t, 0, fake.CountRequests("api", "PutObject"))
	assert.Equal(t, 1, fake.CountRequests("api", "CreateMultipartUpload"))
	assert.Equal(t, 3, fake.CountRequests("api", "UploadPart"))
	assert.Equal(t, 1, fake.CountRequests("api", "CompleteMultipartUpload"))
	assert.Equal(t, 0, fake.ActiveMultipartCount())

	gotBytes, ok := fake.GetBytes(streamKey)
	require.True(t, ok)
	require.Equal(t, int(totalSize), len(gotBytes))
	gotSum := sha256.Sum256(gotBytes)
	assert.Equal(t, wantSHA, hex.EncodeToString(gotSum[:]))

	// 2. PutFromFile with > 32 MiB file uses zero-copy SectionReader Multipart Upload.
	fake.ResetCounters()
	bigFile := filepath.Join(t.TempDir(), "big.epub")
	f, err := os.Create(bigFile)
	require.NoError(t, err)
	_, err = io.Copy(f, &deterministicReader{rem: totalSize})
	require.NoError(t, err)
	require.NoError(t, f.Close())

	fileKey := "library/22/22222222222222222222222222222222/big.epub"
	created, err := store.PutFromFile(ctx, fileKey, bigFile, blobstore.PutOptions{
		ContentType: "application/epub+zip",
	})
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, 0, fake.CountRequests("api", "PutObject"))
	assert.Equal(t, 1, fake.CountRequests("api", "CreateMultipartUpload"))
	assert.Equal(t, 3, fake.CountRequests("api", "UploadPart"))
	assert.Equal(t, 1, fake.CountRequests("api", "CompleteMultipartUpload"))
	assert.Equal(t, 0, fake.ActiveMultipartCount())

	gotFileBytes, ok := fake.GetBytes(fileKey)
	require.True(t, ok)
	gotFileSum := sha256.Sum256(gotFileBytes)
	assert.Equal(t, wantSHA, hex.EncodeToString(gotFileSum[:]))
}

type failingAfterReader struct {
	rem int64
	err error
}

func (f *failingAfterReader) Read(p []byte) (int, error) {
	if f.rem <= 0 {
		return 0, f.err
	}
	if int64(len(p)) > f.rem {
		p = p[:f.rem]
	}
	for i := range p {
		p[i] = 'x'
	}
	f.rem -= int64(len(p))
	return len(p), nil
}

func TestS3StoreMultipartAbortOnPartErrorAndCancel(t *testing.T) {
	t.Run("aborts on UploadPart server error", func(t *testing.T) {
		fake := testutil.NewFakeS3(t, "books", "", "", "us-east-1")
		fake.FailUploadPart = func(_ string, part int) error {
			if part == 2 {
				return errors.New("injected part 2 error")
			}
			return nil
		}
		store, err := blobstore.NewS3(blobstore.S3Config{
			Endpoint:           fake.APIServer.URL,
			Bucket:             "books",
			PathStyle:          true,
			SinglePutThreshold: 5 << 20,
			MultipartPartSize:  5 << 20,
		}.WithCredentials(fake.AccessKey, fake.SecretKey))
		require.NoError(t, err)

		err = store.Put(context.Background(), "library/33/fail/fail.epub", &deterministicReader{rem: 11 << 20}, -1, blobstore.PutOptions{})
		require.Error(t, err)
		assert.Equal(t, 0, fake.ActiveMultipartCount(), "failed multipart must be aborted")
		assert.Equal(t, 1, fake.AbortedMultipartCount())
		_, exists := fake.GetBytes("library/33/fail/fail.epub")
		assert.False(t, exists)
	})

	t.Run("aborts with detached context when caller cancels mid-stream", func(t *testing.T) {
		fake := testutil.NewFakeS3(t, "books", "", "", "us-east-1")
		store, err := blobstore.NewS3(blobstore.S3Config{
			Endpoint:           fake.APIServer.URL,
			Bucket:             "books",
			PathStyle:          true,
			SinglePutThreshold: 5 << 20,
			MultipartPartSize:  5 << 20,
		}.WithCredentials(fake.AccessKey, fake.SecretKey))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// Reader delivers 6 MiB (past first 5 MiB part -> initiates multipart + uploads part 1),
		// then cancels ctx and returns context.Canceled on part 2.
		r := &cancelOnSecondPartReader{rem: 6 << 20, cancel: cancel}
		err = store.Put(ctx, "library/44/cancel/cancel.epub", r, -1, blobstore.PutOptions{})
		require.Error(t, err)
		assert.Equal(t, 0, fake.ActiveMultipartCount(), "canceled multipart must still send AbortMultipartUpload via detached ctx")
		assert.Equal(t, 1, fake.AbortedMultipartCount())
	})

	t.Run("aborts on mid-stream reader IO error", func(t *testing.T) {
		fake := testutil.NewFakeS3(t, "books", "", "", "us-east-1")
		store, err := blobstore.NewS3(blobstore.S3Config{
			Endpoint:           fake.APIServer.URL,
			Bucket:             "books",
			PathStyle:          true,
			SinglePutThreshold: 5 << 20,
			MultipartPartSize:  5 << 20,
		}.WithCredentials(fake.AccessKey, fake.SecretKey))
		require.NoError(t, err)

		err = store.Put(context.Background(), "library/55/ioerr/ioerr.epub", &failingAfterReader{rem: 6 << 20, err: errors.New("broken pipe")}, -1, blobstore.PutOptions{})
		require.Error(t, err)
		assert.Equal(t, 0, fake.ActiveMultipartCount())
		assert.Equal(t, 1, fake.AbortedMultipartCount())
	})
}

type cancelOnSecondPartReader struct {
	rem    int64
	cancel context.CancelFunc
}

func (r *cancelOnSecondPartReader) Read(p []byte) (int, error) {
	if r.rem <= 0 {
		r.cancel()
		return 0, context.Canceled
	}
	if int64(len(p)) > r.rem {
		p = p[:r.rem]
	}
	for i := range p {
		p[i] = 'z'
	}
	r.rem -= int64(len(p))
	return len(p), nil
}
