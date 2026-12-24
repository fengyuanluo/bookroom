package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/testutil"
)

func encodeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 140, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}))
	return buf.Bytes()
}

func encodeTransparentPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			alpha := uint8(255)
			if x < w/4 {
				alpha = 0
			}
			img.SetNRGBA(x, y, color.NRGBA{R: 20, G: 120, B: 220, A: alpha})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

// buildIHDRBombPNG crafts a valid-CRC PNG whose IHDR declares huge dimensions in ~67 bytes,
// testing pre-decode dimension bomb rejection without allocating gigabytes of memory.
func buildIHDRBombPNG(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	writeChunk := func(typ string, payload []byte) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
		buf.Write(lenBuf[:])
		buf.WriteString(typ)
		buf.Write(payload)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(payload)
		var crcBuf [4]byte
		binary.BigEndian.PutUint32(crcBuf[:], crc.Sum32())
		buf.Write(crcBuf[:])
	}
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB color type
	writeChunk("IHDR", ihdr[:])
	writeChunk("IEND", nil)
	return buf.Bytes()
}

// regression: FE-A4 — versioned cover thumbnails, width bucketing, conditional ETag/304, bomb guard, and -race concurrency.
func TestCoverThumbnailVersioningAndSafety(t *testing.T) {
	e := newEnv(t)
	_, alice := e.user("alice")
	dir := t.TempDir()

	ep := testutil.WriteEPUB(t, dir, "cover-thumb.epub", testutil.EPUB{
		Title:  "Cover Thumb Test",
		Author: "Tester",
	})
	var b book
	e.expect(e.upload(e.admin, ep), http.StatusCreated, &b)

	// Upload an 800x1200 JPEG cover (16-hex sha256 prefix coverHash).
	bigJPEG := encodeTestJPEG(t, 800, 1200)
	sum := sha256.Sum256(bigJPEG)
	coverHash := hex.EncodeToString(sum[:8])
	e.expect(e.call("PUT", "/api/v1/books/"+b.Hash+"/cover", e.admin, bigJPEG, "Content-Type", "image/jpeg"), http.StatusOK, nil)

	doReq := func(method, path, token string, hdrs ...string) (*http.Response, []byte) {
		req, err := http.NewRequest(method, e.srv.URL+path, nil)
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for i := 0; i+1 < len(hdrs); i += 2 {
			req.Header.Set(hdrs[i], hdrs[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		return resp, body
	}

	// 1. Original cover (no v, no w) -> non-immutable cache, exact ETag, full 800x1200 bytes.
	origResp, origBody := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover", alice)
	require.Equal(t, http.StatusOK, origResp.StatusCode)
	assert.Equal(t, `"`+coverHash+`"`, origResp.Header.Get("ETag"))
	assert.Equal(t, "private, max-age=300", origResp.Header.Get("Cache-Control"))
	assert.Equal(t, bigJPEG, origBody)

	// 2. Versioned original (?v=<coverHash>) -> immutable private cache.
	verOrigResp, verOrigBody := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v="+coverHash, alice)
	require.Equal(t, http.StatusOK, verOrigResp.StatusCode)
	assert.Equal(t, "private, max-age=31536000, immutable", verOrigResp.Header.Get("Cache-Control"))
	assert.Equal(t, bigJPEG, verOrigBody)

	// 3. Versioned thumbnail (?v=<coverHash>&w=320) -> 320x480 resized JPEG + immutable + distinct ETag.
	thumbResp, thumbBody := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v="+coverHash+"&w=320", alice)
	require.Equal(t, http.StatusOK, thumbResp.StatusCode)
	assert.Equal(t, "private, max-age=31536000, immutable", thumbResp.Header.Get("Cache-Control"))
	assert.Equal(t, `"`+coverHash+`-w320"`, thumbResp.Header.Get("ETag"))
	assert.Equal(t, "image/jpeg", thumbResp.Header.Get("Content-Type"))
	thumbImg, fmtName, err := image.Decode(bytes.NewReader(thumbBody))
	require.NoError(t, err)
	assert.Equal(t, "jpeg", fmtName)
	assert.Equal(t, 320, thumbImg.Bounds().Dx())
	assert.Equal(t, 480, thumbImg.Bounds().Dy())

	// 4. Width bucketing (?w=200 snaps to bucket 320 -> 320px wide, ?w=1000 snaps to bucket 640 -> 640px wide).
	w200Resp, w200Body := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?w=200", alice)
	require.Equal(t, http.StatusOK, w200Resp.StatusCode)
	assert.Equal(t, `"`+coverHash+`-w320"`, w200Resp.Header.Get("ETag"))
	assert.Equal(t, thumbBody, w200Body)

	w1000Resp, w1000Body := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?w=1000", alice)
	require.Equal(t, http.StatusOK, w1000Resp.StatusCode)
	assert.Equal(t, `"`+coverHash+`-w640"`, w1000Resp.Header.Get("ETag"))
	w1000Img, _, err := image.Decode(bytes.NewReader(w1000Body))
	require.NoError(t, err)
	assert.Equal(t, 640, w1000Img.Bounds().Dx())
	assert.Equal(t, 960, w1000Img.Bounds().Dy())

	// 5. Mismatched ?v= -> serves current image with short private max-age=300 (never immutable).
	staleResp, staleBody := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v=0000000000000000&w=320", alice)
	require.Equal(t, http.StatusOK, staleResp.StatusCode)
	assert.Equal(t, "private, max-age=300", staleResp.Header.Get("Cache-Control"))
	assert.Equal(t, `"`+coverHash+`-w320"`, staleResp.Header.Get("ETag"))
	assert.Equal(t, thumbBody, staleBody)

	// 6. Conditional If-None-Match 304 + representation ETag isolation.
	notModResp, notModBody := doReq(
		http.MethodGet,
		"/api/v1/books/"+b.Hash+"/cover?v="+coverHash+"&w=320",
		alice,
		"If-None-Match", `"`+coverHash+`-w320"`,
	)
	require.Equal(t, http.StatusNotModified, notModResp.StatusCode)
	assert.Empty(t, notModBody)
	assert.Equal(t, "private, max-age=31536000, immutable", notModResp.Header.Get("Cache-Control"))

	// Full-cover ETag MUST NOT 304 a ?w=320 thumbnail request.
	mismatchETagResp, _ := doReq(
		http.MethodGet,
		"/api/v1/books/"+b.Hash+"/cover?w=320",
		alice,
		"If-None-Match", `"`+coverHash+`"`,
	)
	assert.Equal(t, http.StatusOK, mismatchETagResp.StatusCode)

	// 7. Invalid / oversized ?w= returns 400 Bad Request on both /api/v1 and /opds routes.
	for _, badW := range []string{"0", "-10", "abc", "2049", "99999"} {
		rAPI, _ := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?w="+badW, alice)
		assert.Equal(t, http.StatusBadRequest, rAPI.StatusCode, "api bad w=%s", badW)

		opdsReq, err := http.NewRequest(http.MethodGet, e.srv.URL+"/opds/books/"+b.Hash+"/cover?w="+badW, nil)
		require.NoError(t, err)
		opdsReq.SetBasicAuth("admin", "adminpass")
		opdsResp, err := http.DefaultClient.Do(opdsReq)
		require.NoError(t, err)
		opdsResp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, opdsResp.StatusCode, "opds bad w=%s", badW)
	}

	// OPDS valid ?v=&w=320 works identically with immutable Cache-Control.
	opdsOKReq, err := http.NewRequest(http.MethodGet, e.srv.URL+"/opds/books/"+b.Hash+"/cover?v="+coverHash+"&w=320", nil)
	require.NoError(t, err)
	opdsOKReq.SetBasicAuth("admin", "adminpass")
	opdsOKResp, err := http.DefaultClient.Do(opdsOKReq)
	require.NoError(t, err)
	opdsOKBody, err := io.ReadAll(opdsOKResp.Body)
	opdsOKResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, opdsOKResp.StatusCode)
	assert.Equal(t, "private, max-age=31536000, immutable", opdsOKResp.Header.Get("Cache-Control"))
	assert.Equal(t, thumbBody, opdsOKBody)

	// 8. Concurrent -race burst across buckets, conditional GETs, and HEAD.
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			switch idx % 4 {
			case 0:
				r, body := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v="+coverHash+"&w=160", alice)
				assert.Equal(t, http.StatusOK, r.StatusCode)
				assert.Equal(t, "private, max-age=31536000, immutable", r.Header.Get("Cache-Control"))
				img, _, decErr := image.Decode(bytes.NewReader(body))
				if assert.NoError(t, decErr) {
					assert.Equal(t, 160, img.Bounds().Dx())
				}
			case 1:
				r, body := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v="+coverHash+"&w=320", alice)
				assert.Equal(t, http.StatusOK, r.StatusCode)
				assert.Equal(t, thumbBody, body)
			case 2:
				r, body := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v="+coverHash+"&w=640", alice)
				assert.Equal(t, http.StatusOK, r.StatusCode)
				assert.Equal(t, `"`+coverHash+`-w640"`, r.Header.Get("ETag"))
				img, _, decErr := image.Decode(bytes.NewReader(body))
				if assert.NoError(t, decErr) {
					assert.Equal(t, 640, img.Bounds().Dx())
				}
			case 3:
				r, _ := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v="+coverHash+"&w=320", alice, "If-None-Match", `"`+coverHash+`-w320"`)
				assert.Equal(t, http.StatusNotModified, r.StatusCode)
			}
		}(i)
	}
	wg.Wait()

	// 9. Transparent PNG preserves alpha and encodes PNG thumbnail.
	alphaPNG := encodeTransparentPNG(t, 500, 500)
	alphaSum := sha256.Sum256(alphaPNG)
	alphaHash := hex.EncodeToString(alphaSum[:8])
	e.expect(e.call("PUT", "/api/v1/books/"+b.Hash+"/cover", e.admin, alphaPNG, "Content-Type", "image/png"), http.StatusOK, nil)
	alphaResp, alphaBody := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v="+alphaHash+"&w=160", alice)
	require.Equal(t, http.StatusOK, alphaResp.StatusCode)
	assert.Equal(t, "image/png", alphaResp.Header.Get("Content-Type"))
	alphaImg, alphaFmt, err := image.Decode(bytes.NewReader(alphaBody))
	require.NoError(t, err)
	assert.Equal(t, "png", alphaFmt)
	assert.Equal(t, 160, alphaImg.Bounds().Dx())
	assert.Equal(t, 160, alphaImg.Bounds().Dy())

	// Old cover version (?v=<old>) now sees new coverHash mismatch -> non-immutable!
	oldVerResp, _ := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v="+coverHash+"&w=160", alice)
	require.Equal(t, http.StatusOK, oldVerResp.StatusCode)
	assert.Equal(t, "private, max-age=300", oldVerResp.Header.Get("Cache-Control"))

	// 10. Small cover (no upscaling): 120x180 requested at ?w=320 returns original 120x180 image.
	smallJPEG := encodeTestJPEG(t, 120, 180)
	smallSum := sha256.Sum256(smallJPEG)
	smallHash := hex.EncodeToString(smallSum[:8])
	e.expect(e.call("PUT", "/api/v1/books/"+b.Hash+"/cover", e.admin, smallJPEG, "Content-Type", "image/jpeg"), http.StatusOK, nil)
	smallResp, smallBody := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?v="+smallHash+"&w=320", alice)
	require.Equal(t, http.StatusOK, smallResp.StatusCode)
	assert.Equal(t, "private, max-age=31536000, immutable", smallResp.Header.Get("Cache-Control"))
	assert.Equal(t, `"`+smallHash+`"`, smallResp.Header.Get("ETag"))
	assert.Equal(t, smallJPEG, smallBody)

	// 11. Unsupported / corrupted image header fallback on ?w=320 serves stored original cleanly.
	corruptWebP := []byte("RIFF\x20\x00\x00\x00WEBPVP8 corrupted-bytes")
	e.expect(e.call("PUT", "/api/v1/books/"+b.Hash+"/cover", e.admin, corruptWebP, "Content-Type", "image/webp"), http.StatusOK, nil)
	fallbackResp, fallbackBody := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?w=320", alice)
	require.Equal(t, http.StatusOK, fallbackResp.StatusCode)
	assert.Equal(t, "image/webp", fallbackResp.Header.Get("Content-Type"))
	assert.Equal(t, corruptWebP, fallbackBody)

	// 12. Decompression-bomb guard: >maxThumbSrcDim (20000x20000) and >maxThumbSrcPixels (6000x6000=36MP)
	// are rejected at upload time by SetCover (S2-09), and legacy/embedded bombs on disk also reject with 422 on ?w=320 before Decode.
	for _, dims := range [][2]uint32{{20000, 20000}, {6000, 6000}} {
		bombPNG := buildIHDRBombPNG(dims[0], dims[1])
		putBombBody := e.expect(e.call("PUT", "/api/v1/books/"+b.Hash+"/cover", e.admin, bombPNG, "Content-Type", "image/png"), http.StatusUnprocessableEntity, nil)
		assert.True(t, strings.Contains(string(putBombBody), "image-too-large"), string(putBombBody))

		// Plant via SetCoverIfMissing to exercise thumbnail rendering defense-in-depth for pre-existing/embedded covers.
		e.expect(e.call("DELETE", "/api/v1/books/"+b.Hash+"/cover", e.admin, nil), http.StatusOK, nil)
		taken, err := e.deps.Lib.SetCoverIfMissing(context.Background(), b.Hash, bombPNG)
		require.NoError(t, err)
		require.True(t, taken)

		// Unresized GET still streams original stored bytes without decoding pixels.
		origBombResp, origBombBody := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover", alice)
		require.Equal(t, http.StatusOK, origBombResp.StatusCode)
		assert.Equal(t, bombPNG, origBombBody)

		// Thumbnail ?w=320 rejects safely with 422 Problem JSON before allocating pixel buffers.
		bombResp, bombBody := doReq(http.MethodGet, "/api/v1/books/"+b.Hash+"/cover?w=320", alice)
		require.Equal(t, http.StatusUnprocessableEntity, bombResp.StatusCode, "dims=%dx%d", dims[0], dims[1])
		assert.True(t, strings.Contains(string(bombBody), "image-too-large"), string(bombBody))
	}
}

// regression: FE-A4-BOOK-COVERHASH — Book.coverHash returned by GET /api/v1/books & /books/{hash} matches ?v=<coverHash>&w=320 ETag & immutable cache.
func TestBookCoverHashListGetAndImmutableThumbnail(t *testing.T) {
	e := newEnv(t)
	_, alice := e.user("alice")
	dir := t.TempDir()

	ep := testutil.WriteEPUB(t, dir, "coverhash-e2e.epub", testutil.EPUB{
		Title:  "CoverHash Wiring E2E",
		Author: "Tester",
	})
	var created book
	e.expect(e.upload(e.admin, ep), http.StatusCreated, &created)
	assert.False(t, created.HasCover)
	assert.Nil(t, created.CoverHash)

	var listBefore struct {
		Items []book `json:"items"`
		Total int    `json:"total"`
	}
	e.expect(e.call("GET", "/api/v1/books", alice, nil), http.StatusOK, &listBefore)
	require.Len(t, listBefore.Items, 1)
	assert.Nil(t, listBefore.Items[0].CoverHash)

	cov1 := encodeTestJPEG(t, 800, 1200)
	sum1 := sha256.Sum256(cov1)
	wantHash1 := hex.EncodeToString(sum1[:8])

	var updated book
	e.expect(e.call("PUT", "/api/v1/books/"+created.Hash+"/cover", e.admin, cov1, "Content-Type", "image/jpeg"), http.StatusOK, &updated)
	require.True(t, updated.HasCover)
	require.NotNil(t, updated.CoverHash)
	assert.Equal(t, wantHash1, *updated.CoverHash)

	var listAfter struct {
		Items []book `json:"items"`
		Total int    `json:"total"`
	}
	e.expect(e.call("GET", "/api/v1/books", alice, nil), http.StatusOK, &listAfter)
	require.Len(t, listAfter.Items, 1)
	require.NotNil(t, listAfter.Items[0].CoverHash)
	assert.Equal(t, wantHash1, *listAfter.Items[0].CoverHash)

	var gotBook book
	e.expect(e.call("GET", "/api/v1/books/"+created.Hash, alice, nil), http.StatusOK, &gotBook)
	require.NotNil(t, gotBook.CoverHash)
	assert.Equal(t, wantHash1, *gotBook.CoverHash)

	var searchRes struct {
		Items []book `json:"items"`
		Total int    `json:"total"`
	}
	e.expect(e.call("GET", "/api/v1/books?q=CoverHash", alice, nil), http.StatusOK, &searchRes)
	require.Len(t, searchRes.Items, 1)
	require.NotNil(t, searchRes.Items[0].CoverHash)
	assert.Equal(t, wantHash1, *searchRes.Items[0].CoverHash)

	// Fetch /cover?v=<coverHash>&w=320 directly from Book.coverHash value.
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+created.Hash+"/cover?v="+*listAfter.Items[0].CoverHash+"&w=320", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+alice)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	thumbBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "private, max-age=31536000, immutable", resp.Header.Get("Cache-Control"))
	assert.Equal(t, `"`+wantHash1+`-w320"`, resp.Header.Get("ETag"))
	img, _, err := image.Decode(bytes.NewReader(thumbBody))
	require.NoError(t, err)
	assert.Equal(t, 320, img.Bounds().Dx())

	// Delete cover clears coverHash back to nil/omitted cleanly.
	var cleared book
	e.expect(e.call("DELETE", "/api/v1/books/"+created.Hash+"/cover", e.admin, nil), http.StatusOK, &cleared)
	assert.False(t, cleared.HasCover)
	assert.Nil(t, cleared.CoverHash)
}
