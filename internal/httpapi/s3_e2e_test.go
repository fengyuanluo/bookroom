package httpapi_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/blobstore"
	"bookroom/internal/testutil"
)

func newS3Env(t *testing.T, prefix string) (*env, *testutil.FakeS3) {
	t.Helper()
	fake := testutil.NewFakeS3(t, "bookroom-e2e", "", "", "us-east-1")
	blobs, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:       fake.APIServer.URL,
		PublicEndpoint: fake.PublicServer.URL,
		Region:         "us-east-1",
		Bucket:         "bookroom-e2e",
		PathStyle:      true,
		PresignTTL:     30 * time.Minute,
		Prefix:         prefix,
	}.WithCredentials(fake.AccessKey, fake.SecretKey))
	require.NoError(t, err)
	e := newEnv(t, envOptions{blobStore: blobs})
	return e, fake
}

func noRedirectClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func makeCoverPNG(t *testing.T, w, h int, c color.RGBA) []byte {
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

func TestS3E2EBookDownloadOPDSAndCovers(t *testing.T) {
	e, fake := newS3Env(t, "br-prefix")
	client := noRedirectClient()

	pubHost, err := url.Parse(fake.PublicServer.URL)
	require.NoError(t, err)
	apiHost, err := url.Parse(fake.APIServer.URL)
	require.NoError(t, err)

	// Upload a CJK-named EPUB and a TXT book.
	epPath := testutil.WriteEPUB(t, t.TempDir(), "三体.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", Language: "zh-CN", Cover: true,
	})
	epBytes, err := os.ReadFile(epPath)
	require.NoError(t, err)

	var epBook api.Book
	e.expect(e.upload(e.admin, epPath), http.StatusCreated, &epBook)
	require.NotEmpty(t, epBook.Hash)

	// Replace cover with a large 800x1000 PNG so thumbnail resizing is exercised.
	bigCover := makeCoverPNG(t, 800, 1000, color.RGBA{30, 90, 210, 255})
	covSum := sha256.Sum256(bigCover)
	covHash := hex.EncodeToString(covSum[:8])
	e.expect(e.call(http.MethodPut, "/api/v1/books/"+epBook.Hash+"/cover", e.admin, bigCover, "Content-Type", "image/png"), http.StatusOK, nil)

	// Also upload a plain TXT book to verify gzipMiddleware NEVER compresses 307 redirects.
	txtContent := []byte(strings.Repeat("这是一本用来测试307与gzip的纯文本小说章节内容。\n", 40))
	txtPath := testutil.WriteFile(t, t.TempDir(), "网文.txt", txtContent)
	var txtBook api.Book
	e.expect(e.upload(e.admin, txtPath), http.StatusCreated, &txtBook)

	// Verify API writes went strictly to internal APIServer, never PublicServer.
	assert.Greater(t, fake.CountRequests("api", "PutObject"), 0)
	assert.Equal(t, 0, fake.CountRequests("public", "PutObject"))

	// ── 1. Book Download: Auth, HEAD, 304, 307 -> PublicEndpoint + SigV4 + Range + RFC 5987 ──
	fake.ResetCounters()

	// Unauthenticated -> 401, zero S3 calls.
	unauthReq, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+epBook.Hash+"/file", nil)
	unauthResp, err := client.Do(unauthReq)
	require.NoError(t, err)
	unauthResp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)
	assert.Equal(t, 0, fake.CountRequests("", ""))

	// HEAD -> 200 OK directly (NEVER 307, ZERO S3 calls!).
	headReq, _ := http.NewRequest(http.MethodHead, e.srv.URL+"/api/v1/books/"+epBook.Hash+"/file", nil)
	headReq.Header.Set("Authorization", "Bearer "+e.admin)
	headResp, err := client.Do(headReq)
	require.NoError(t, err)
	headResp.Body.Close()
	assert.Equal(t, http.StatusOK, headResp.StatusCode)
	assert.Equal(t, "application/epub+zip", headResp.Header.Get("Content-Type"))
	assert.Equal(t, strconv.Itoa(len(epBytes)), headResp.Header.Get("Content-Length"))
	assert.Equal(t, `"`+epBook.Hash+`"`, headResp.Header.Get("ETag"))
	assert.Equal(t, "bytes", headResp.Header.Get("Accept-Ranges"))
	assert.Contains(t, headResp.Header.Get("Content-Disposition"), "filename*=UTF-8''%E4%B8%89%E4%BD%93.epub")
	assert.Equal(t, 0, fake.CountRequests("", ""), "HEAD /file must hit 0 S3 calls")

	// If-None-Match -> 304 Not Modified, ZERO S3 calls.
	inmReq, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+epBook.Hash+"/file", nil)
	inmReq.Header.Set("Authorization", "Bearer "+e.admin)
	inmReq.Header.Set("If-None-Match", `"`+epBook.Hash+`"`)
	inmResp, err := client.Do(inmReq)
	require.NoError(t, err)
	inmResp.Body.Close()
	assert.Equal(t, http.StatusNotModified, inmResp.StatusCode)
	assert.Equal(t, 0, fake.CountRequests("", ""))

	// GET -> 307 Temporary Redirect (Cache-Control: private, no-store) pointing to PublicServer!
	getReq, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+epBook.Hash+"/file", nil)
	getReq.Header.Set("Authorization", "Bearer "+e.admin)
	getResp, err := client.Do(getReq)
	require.NoError(t, err)
	getResp.Body.Close()
	assert.Equal(t, http.StatusTemporaryRedirect, getResp.StatusCode)
	assert.Equal(t, "private, no-store", getResp.Header.Get("Cache-Control"))
	loc := getResp.Header.Get("Location")
	require.NotEmpty(t, loc)
	locURL, err := url.Parse(loc)
	require.NoError(t, err)
	assert.Equal(t, pubHost.Host, locURL.Host, "307 Location must use BOOKROOM_S3_PUBLIC_ENDPOINT")
	assert.NotEqual(t, apiHost.Host, locURL.Host)
	assert.Equal(t, "application/epub+zip", locURL.Query().Get("response-content-type"))
	assert.Contains(t, locURL.Query().Get("response-content-disposition"), "attachment;")
	assert.Contains(t, locURL.Query().Get("response-content-disposition"), "filename*=UTF-8''%E4%B8%89%E4%BD%93.epub")
	assert.Equal(t, 0, fake.CountRequests("api", "GetObject"), "BookRoom must not proxy book bytes via API endpoint")

	// Follow 307 directly to PublicServer -> SigV4 verifies and returns exact bytes + headers!
	s3Resp, err := http.Get(loc)
	require.NoError(t, err)
	s3Body, err := io.ReadAll(s3Resp.Body)
	s3Resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, s3Resp.StatusCode)
	assert.Equal(t, epBytes, s3Body)
	assert.Equal(t, "application/epub+zip", s3Resp.Header.Get("Content-Type"))
	assert.Contains(t, s3Resp.Header.Get("Content-Disposition"), "filename*=UTF-8''%E4%B8%89%E4%BD%93.epub")
	assert.Equal(t, 1, fake.CountRequests("public", "GetObject"))

	// Range request directly against presigned URL -> 206 Partial Content!
	rangeReq, _ := http.NewRequest(http.MethodGet, loc, nil)
	rangeReq.Header.Set("Range", "bytes=0-31")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	require.NoError(t, err)
	rangeBytes, _ := io.ReadAll(rangeResp.Body)
	rangeResp.Body.Close()
	assert.Equal(t, http.StatusPartialContent, rangeResp.StatusCode)
	assert.Equal(t, epBytes[:32], rangeBytes)

	// TXT book with Accept-Encoding: gzip -> clean 307 with NO Content-Encoding: gzip!
	txtReq, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+txtBook.Hash+"/file", nil)
	txtReq.Header.Set("Authorization", "Bearer "+e.admin)
	txtReq.Header.Set("Accept-Encoding", "gzip")
	txtResp, err := client.Do(txtReq)
	require.NoError(t, err)
	txtBody, _ := io.ReadAll(txtResp.Body)
	txtResp.Body.Close()
	assert.Equal(t, http.StatusTemporaryRedirect, txtResp.StatusCode)
	assert.Empty(t, txtResp.Header.Get("Content-Encoding"), "gzipMiddleware must never compress 307 redirects")
	assert.Empty(t, txtBody)
	assert.Equal(t, "private, no-store", txtResp.Header.Get("Cache-Control"))

	// ── 2. OPDS Download & Cover (/opds/books/{hash}/file & /cover) ──
	fake.ResetCounters()

	// OPDS HEAD /file -> 200 OK, 0 S3 calls.
	opdsHead, _ := http.NewRequest(http.MethodHead, e.srv.URL+"/opds/books/"+epBook.Hash+"/file", nil)
	opdsHead.SetBasicAuth("admin", "adminpass")
	opdsHeadResp, err := client.Do(opdsHead)
	require.NoError(t, err)
	opdsHeadResp.Body.Close()
	assert.Equal(t, http.StatusOK, opdsHeadResp.StatusCode)
	assert.Equal(t, strconv.Itoa(len(epBytes)), opdsHeadResp.Header.Get("Content-Length"))
	assert.Equal(t, 0, fake.CountRequests("", ""))

	// OPDS GET /file -> 307 to PublicServer, following returns exact bytes.
	opdsGet, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/opds/books/"+epBook.Hash+"/file", nil)
	opdsGet.SetBasicAuth("admin", "adminpass")
	opdsGetResp, err := client.Do(opdsGet)
	require.NoError(t, err)
	opdsGetResp.Body.Close()
	assert.Equal(t, http.StatusTemporaryRedirect, opdsGetResp.StatusCode)
	assert.Equal(t, "private, no-store", opdsGetResp.Header.Get("Cache-Control"))
	opdsLoc, err := url.Parse(opdsGetResp.Header.Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, pubHost.Host, opdsLoc.Host)

	opdsFollow, err := http.Get(opdsGetResp.Header.Get("Location"))
	require.NoError(t, err)
	opdsBytes, _ := io.ReadAll(opdsFollow.Body)
	opdsFollow.Body.Close()
	assert.Equal(t, http.StatusOK, opdsFollow.StatusCode)
	assert.Equal(t, epBytes, opdsBytes)

	// ── 3. Book Covers: Thumbnails (?w=320) served locally from SSD thumbs/; Full-size -> 307 ──
	fake.ResetCounters()

	// Thumbnail GET ?w=320&v=<covHash> -> 200 OK directly (NO 307!), immutable Cache-Control, 1 S3 API GET.
	thReq, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+epBook.Hash+"/cover?w=320&v="+covHash, nil)
	thReq.Header.Set("Authorization", "Bearer "+e.admin)
	thResp, err := client.Do(thReq)
	require.NoError(t, err)
	thBody, _ := io.ReadAll(thResp.Body)
	thResp.Body.Close()
	assert.Equal(t, http.StatusOK, thResp.StatusCode)
	assert.Equal(t, "private, max-age=31536000, immutable", thResp.Header.Get("Cache-Control"))
	assert.Equal(t, `"`+covHash+`-w320"`, thResp.Header.Get("ETag"))
	img, _, err := image.Decode(bytes.NewReader(thBody))
	require.NoError(t, err)
	assert.Equal(t, 320, img.Bounds().Dx())
	assert.Equal(t, 1, fake.CountRequests("api", "GetObject"))
	assert.Equal(t, 0, fake.CountRequests("public", "GetObject"))

	// OPDS thumbnail GET ?w=320 -> hits local cache with 0 additional S3 calls!
	opdsThReq, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/opds/books/"+epBook.Hash+"/cover?w=320&v="+covHash, nil)
	opdsThReq.SetBasicAuth("admin", "adminpass")
	opdsThResp, err := client.Do(opdsThReq)
	require.NoError(t, err)
	opdsThBody, _ := io.ReadAll(opdsThResp.Body)
	opdsThResp.Body.Close()
	assert.Equal(t, http.StatusOK, opdsThResp.StatusCode)
	assert.Equal(t, thBody, opdsThBody)
	assert.Equal(t, 1, fake.CountRequests("api", "GetObject"))

	// Full-size cover If-None-Match -> 304 Not Modified, 0 new S3 calls.
	cov304Req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+epBook.Hash+"/cover", nil)
	cov304Req.Header.Set("Authorization", "Bearer "+e.admin)
	cov304Req.Header.Set("If-None-Match", `"`+covHash+`"`)
	cov304Resp, err := client.Do(cov304Req)
	require.NoError(t, err)
	cov304Resp.Body.Close()
	assert.Equal(t, http.StatusNotModified, cov304Resp.StatusCode)

	// Full-size cover HEAD -> 200 OK (NO 307!), exact Content-Length from cached Stat.
	covHeadReq, _ := http.NewRequest(http.MethodHead, e.srv.URL+"/api/v1/books/"+epBook.Hash+"/cover?v="+covHash, nil)
	covHeadReq.Header.Set("Authorization", "Bearer "+e.admin)
	covHeadResp, err := client.Do(covHeadReq)
	require.NoError(t, err)
	covHeadResp.Body.Close()
	assert.Equal(t, http.StatusOK, covHeadResp.StatusCode)
	assert.Equal(t, "image/png", covHeadResp.Header.Get("Content-Type"))
	assert.Equal(t, strconv.Itoa(len(bigCover)), covHeadResp.Header.Get("Content-Length"))
	assert.Equal(t, "private, max-age=31536000, immutable", covHeadResp.Header.Get("Cache-Control"))

	// Full-size cover GET (no ?w=) -> 307 to PublicServer carrying response-content-type!
	covGetReq, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+epBook.Hash+"/cover", nil)
	covGetReq.Header.Set("Authorization", "Bearer "+e.admin)
	covGetResp, err := client.Do(covGetReq)
	require.NoError(t, err)
	covGetResp.Body.Close()
	assert.Equal(t, http.StatusTemporaryRedirect, covGetResp.StatusCode)
	assert.Equal(t, "private, no-store", covGetResp.Header.Get("Cache-Control"))
	covLoc, err := url.Parse(covGetResp.Header.Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, pubHost.Host, covLoc.Host)
	assert.Equal(t, "image/png", covLoc.Query().Get("response-content-type"))

	// Follow 307 -> returns exact full-size cover PNG from PublicServer!
	covS3Resp, err := http.Get(covGetResp.Header.Get("Location"))
	require.NoError(t, err)
	covS3Bytes, _ := io.ReadAll(covS3Resp.Body)
	covS3Resp.Body.Close()
	assert.Equal(t, http.StatusOK, covS3Resp.StatusCode)
	assert.Equal(t, bigCover, covS3Bytes)
	assert.Equal(t, "image/png", covS3Resp.Header.Get("Content-Type"))

	// Missing cover object on S3 (DB points to a key absent from S3) -> HEAD returns 404 (not 503).
	_, err = e.deps.Store.W.ExecContext(t.Context(),
		`UPDATE works SET cover_file = 'aa-missing-cover.png', cover_hash = '0123456789abcdef' WHERE primary_hash = ?`, txtBook.Hash)
	require.NoError(t, err)
	missingHeadReq, _ := http.NewRequest(http.MethodHead, e.srv.URL+"/api/v1/books/"+txtBook.Hash+"/cover", nil)
	missingHeadReq.Header.Set("Authorization", "Bearer "+e.admin)
	missingHeadResp, err := client.Do(missingHeadReq)
	require.NoError(t, err)
	missingHeadResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, missingHeadResp.StatusCode)
}

func TestS3E2EReadestStorageAndPurgeUser(t *testing.T) {
	e, fake := newS3Env(t, "")
	client := noRedirectClient()

	pubHost, err := url.Parse(fake.PublicServer.URL)
	require.NoError(t, err)

	// Create a non-admin user alice to test Readest storage flows & PurgeUser.
	aliceID, aliceTok := e.user("alice")

	// 1. Upload a shared library book (with cover) via Readest PUT /api/storage/objects/{token} (kindBook).
	epPath := testutil.WriteEPUB(t, t.TempDir(), "readest-s3.epub", testutil.EPUB{
		Title: "Readest S3 Book", Author: "Tester", Language: "en", Cover: true,
	})
	epBytes, err := os.ReadFile(epPath)
	require.NoError(t, err)
	var uploadedBook api.Book
	e.expect(e.upload(e.admin, epPath), http.StatusCreated, &uploadedBook)
	bookHash := uploadedBook.Hash

	// Verify Readest kindBook PUT guards:
	// (a) Different partialMD5 -> 400 Bad Request;
	// (b) Same partialMD5 (byte flipped inside partialMD5 gap [1024..4096)) with different full_sha256 -> 409 Conflict!
	txtBytes := bytes.Repeat([]byte("A"), 6000)
	txtPath := testutil.WriteFile(t, t.TempDir(), "collision-test.txt", txtBytes)
	var txtBook api.Book
	e.expect(e.upload(e.admin, txtPath), http.StatusCreated, &txtBook)

	wrongMD5 := append([]byte(nil), txtBytes...)
	wrongMD5[10] = 'B' // inside [0..1024) partialMD5 window -> different partialMD5
	var upWrong api.UploadUrlResponse
	e.expect(e.call(http.MethodPost, "/api/storage/upload", aliceTok, map[string]any{
		"fileName": "Readest/Books/" + txtBook.Hash + "/collision-test.txt",
		"fileSize": len(wrongMD5),
		"bookHash": txtBook.Hash,
	}), http.StatusOK, &upWrong)
	putWrong := e.call(http.MethodPut, upWrong.UploadUrl, "", wrongMD5, "Content-Type", "application/octet-stream")
	assert.Equal(t, http.StatusBadRequest, putWrong.StatusCode)
	putWrong.Body.Close()

	samePartialDiffSHA := append([]byte(nil), txtBytes...)
	samePartialDiffSHA[2500] = 'Z' // strictly inside partialMD5 gap [2048..4096) -> same partialMD5, different full_sha256!
	var upBookResp api.UploadUrlResponse
	e.expect(e.call(http.MethodPost, "/api/storage/upload", aliceTok, map[string]any{
		"fileName": "Readest/Books/" + txtBook.Hash + "/collision-test.txt",
		"fileSize": len(samePartialDiffSHA),
		"bookHash": txtBook.Hash,
	}), http.StatusOK, &upBookResp)
	putBadBook := e.call(http.MethodPut, upBookResp.UploadUrl, "", samePartialDiffSHA, "Content-Type", "application/octet-stream")
	assert.Equal(t, http.StatusConflict, putBadBook.StatusCode)
	putBadBook.Body.Close()
	e.expect(e.call(http.MethodDelete, "/api/v1/books/"+txtBook.Hash, e.admin, nil), http.StatusNoContent, nil)

	// 2. Upload per-user kindObject (font) via POST /api/storage/upload + PUT /api/storage/objects/{token}.
	fontV1 := []byte("font-payload-version-1")
	var upFont api.UploadUrlResponse
	e.expect(e.call(http.MethodPost, "/api/storage/upload", aliceTok, map[string]any{
		"fileName": "Readest/Fonts/myfont.ttf",
		"fileSize": len(fontV1),
	}), http.StatusOK, &upFont)

	// Exact size mismatch fails with 400 and does NOT burn the single-use PUT grant!
	badSizeResp := e.call(http.MethodPut, upFont.UploadUrl, "", []byte("short"), "Content-Type", "application/octet-stream")
	assert.Equal(t, http.StatusBadRequest, badSizeResp.StatusCode)
	badSizeResp.Body.Close()

	// Valid PUT succeeds and stores under objects/<aliceID>/<sha256[:2]>/<sha256> in S3.
	e.expect(e.call(http.MethodPut, upFont.UploadUrl, "", fontV1, "Content-Type", "application/octet-stream"), http.StatusOK, nil)
	require.NotNil(t, upFont.FileKey)
	fontKey := *upFont.FileKey
	fontS3Key := blobstore.ObjectKey(aliceID, fontKey)
	gotS3Font, exists := fake.GetBytes(fontS3Key)
	require.True(t, exists)
	assert.Equal(t, fontV1, gotS3Font)

	// Single-use PUT grant replay MUST fail with 403!
	replayResp := e.call(http.MethodPut, upFont.UploadUrl, "", fontV1, "Content-Type", "application/octet-stream")
	assert.Equal(t, http.StatusForbidden, replayResp.StatusCode)
	replayResp.Body.Close()

	// Atomic overwrite with fontV2 succeeds.
	fontV2 := []byte("font-payload-version-2-longer")
	var upFont2 api.UploadUrlResponse
	e.expect(e.call(http.MethodPost, "/api/storage/upload", aliceTok, map[string]any{
		"fileName": "Readest/Fonts/myfont.ttf",
		"fileSize": len(fontV2),
	}), http.StatusOK, &upFont2)
	e.expect(e.call(http.MethodPut, upFont2.UploadUrl, "", fontV2, "Content-Type", "application/octet-stream"), http.StatusOK, nil)
	gotS3Font2, exists := fake.GetBytes(fontS3Key)
	require.True(t, exists)
	assert.Equal(t, fontV2, gotS3Font2)

	// 3. GET /api/storage/download & POST /api/storage/download MUST return direct presigned S3 PublicEndpoint URLs
	// for ALL THREE kinds (kindBook, kindCover, kindObject)!
	bookKey := aliceID + "/Readest/Books/" + bookHash + "/readest-s3.epub"
	coverKey := aliceID + "/Readest/Books/" + bookHash + "/cover.png"
	missingKey := aliceID + "/Readest/Fonts/missing.ttf"
	var batchDL api.DownloadUrlsResponse
	e.expect(e.call(http.MethodPost, "/api/storage/download", aliceTok, map[string]any{
		"fileKeys": []string{bookKey, coverKey, fontKey, missingKey},
	}), http.StatusOK, &batchDL)
	require.NotNil(t, batchDL.DownloadUrls[bookKey])
	require.NotNil(t, batchDL.DownloadUrls[coverKey])
	require.NotNil(t, batchDL.DownloadUrls[fontKey])
	assert.Nil(t, batchDL.DownloadUrls[missingKey])

	for label, rawURL := range map[string]string{
		"book":   *batchDL.DownloadUrls[bookKey],
		"cover":  *batchDL.DownloadUrls[coverKey],
		"object": *batchDL.DownloadUrls[fontKey],
	} {
		u, err := url.Parse(rawURL)
		require.NoError(t, err, label)
		assert.Equal(t, pubHost.Host, u.Host, "%s downloadUrl must point directly to S3PublicEndpoint", label)
		resp, err := http.Get(rawURL)
		require.NoError(t, err, label)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode, label)
		if label == "book" {
			assert.Equal(t, epBytes, body)
		} else if label == "object" {
			assert.Equal(t, fontV2, body)
		} else {
			assert.NotEmpty(t, body)
		}
	}

	// Single GET /api/storage/download?fileKey=... also returns direct presigned S3 PublicEndpoint URL.
	var singleDL api.DownloadUrlResponse
	e.expect(e.call(http.MethodGet, "/api/storage/download?fileKey="+url.QueryEscape(fontKey), aliceTok, nil), http.StatusOK, &singleDL)
	uSingle, err := url.Parse(singleDL.DownloadUrl)
	require.NoError(t, err)
	assert.Equal(t, pubHost.Host, uSingle.Host)

	// 4. Temp upload returns a /api/storage/objects/{token} downloadUrl ->
	// HEAD returns 200 OK metadata, GET returns 307 to S3PublicEndpoint!
	tempPayload := []byte("shared-temp-media-bytes")
	var upTemp api.UploadUrlResponse
	e.expect(e.call(http.MethodPost, "/api/storage/upload", aliceTok, map[string]any{
		"fileName": "share.bin",
		"fileSize": len(tempPayload),
		"temp":     true,
	}), http.StatusOK, &upTemp)
	require.NotNil(t, upTemp.DownloadUrl)
	e.expect(e.call(http.MethodPut, upTemp.UploadUrl, "", tempPayload, "Content-Type", "application/octet-stream"), http.StatusOK, nil)

	// HEAD /api/storage/objects/{token} -> 200 OK (no 307!)
	objHeadReq, _ := http.NewRequest(http.MethodHead, *upTemp.DownloadUrl, nil)
	objHeadResp, err := client.Do(objHeadReq)
	require.NoError(t, err)
	objHeadResp.Body.Close()
	assert.Equal(t, http.StatusOK, objHeadResp.StatusCode)
	assert.Equal(t, strconv.Itoa(len(tempPayload)), objHeadResp.Header.Get("Content-Length"))

	// GET /api/storage/objects/{token} -> 307 to PublicServer, following returns exact bytes!
	objGetReq, _ := http.NewRequest(http.MethodGet, *upTemp.DownloadUrl, nil)
	objGetResp, err := client.Do(objGetReq)
	require.NoError(t, err)
	objGetResp.Body.Close()
	assert.Equal(t, http.StatusTemporaryRedirect, objGetResp.StatusCode)
	assert.Equal(t, "private, no-store", objGetResp.Header.Get("Cache-Control"))
	objLoc, err := url.Parse(objGetResp.Header.Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, pubHost.Host, objLoc.Host)

	objS3Resp, err := http.Get(objGetResp.Header.Get("Location"))
	require.NoError(t, err)
	objS3Body, _ := io.ReadAll(objS3Resp.Body)
	objS3Resp.Body.Close()
	assert.Equal(t, http.StatusOK, objS3Resp.StatusCode)
	assert.Equal(t, tempPayload, objS3Body)

	// 5. GET /api/storage/list?bookHash=... returns accurate synthetic book name (<hash>.epub) and S3 cover size > 0!
	var listResp api.StorageListResponse
	e.expect(e.call(http.MethodGet, "/api/storage/list?bookHash="+bookHash, aliceTok, nil), http.StatusOK, &listResp)
	var sawBook, sawCover bool
	for _, f := range listResp.Files {
		if strings.HasSuffix(f.FileKey, "/"+bookHash+".epub") {
			sawBook = true
			assert.Equal(t, int64(len(epBytes)), f.FileSize)
		}
		if strings.HasSuffix(f.FileKey, "/cover.png") {
			sawCover = true
			assert.Greater(t, f.FileSize, int64(0))
		}
	}
	assert.True(t, sawBook, "synthetic book entry must use BlobKey basename (<hash>.epub)")
	assert.True(t, sawCover, "synthetic cover entry must resolve S3 cover size")

	// 6. DELETE /api/storage/delete deletes per-user object from S3!
	e.expect(e.call(http.MethodDelete, "/api/storage/delete?fileKey="+url.QueryEscape(fontKey), aliceTok, nil), http.StatusOK, nil)
	_, exists = fake.GetBytes(fontS3Key)
	assert.False(t, exists, "deleted Readest object must be removed from S3")

	// 7. Deleting user purges remaining objects/<aliceID>/... from S3!
	require.NotNil(t, upTemp.FileKey)
	tempS3Key := blobstore.ObjectKey(aliceID, *upTemp.FileKey)
	_, exists = fake.GetBytes(tempS3Key)
	require.True(t, exists)
	e.expect(e.call(http.MethodDelete, "/api/v1/users/"+aliceID, e.admin, nil), http.StatusNoContent, nil)
	_, exists = fake.GetBytes(tempS3Key)
	assert.False(t, exists, "PurgeUser must remove remaining user objects from S3")

	// 8. Deleting book via API removes both book and cover from S3!
	e.expect(e.call(http.MethodDelete, "/api/v1/books/"+bookHash, e.admin, nil), http.StatusNoContent, nil)
	assert.Empty(t, fake.Keys(), "all S3 objects should be cleaned up")

	// Verify local tmpDir has zero leaked files.
	tmpEntries, err := os.ReadDir(filepath.Join(e.dataDir, "tmp"))
	require.NoError(t, err)
	assert.Empty(t, tmpEntries)
}
