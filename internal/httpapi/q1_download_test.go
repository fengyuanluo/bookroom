package httpapi_test

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
)

func TestQ1DownloadHeadersSidecar304AndStorageCache(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	txtBody := strings.Repeat("BookRoom Q1 speed test line for gzip sidecar.\n", 150)
	book, created, err := e.deps.Lib.IngestReader(ctx, strings.NewReader(txtBody), "q1test.txt", library.IngestOptions{})
	require.NoError(t, err)
	require.True(t, created)

	// 1. Download TXT with Accept-Encoding: gzip -> serves .gz sidecar with BOTH Content-Length and X-Content-Length + weak ETag.
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+book.Hash+"/file", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	req.Header.Set("Accept-Encoding", "gzip")
	client := &http.Client{
		Transport: &http.Transport{DisableCompression: true},
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	rawBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
	require.Contains(t, resp.Header.Get("Vary"), "Accept-Encoding")
	require.Equal(t, strconv.Itoa(len(txtBody)), resp.Header.Get("X-Content-Length"))
	cl, err := strconv.Atoi(resp.Header.Get("Content-Length"))
	require.NoError(t, err)
	require.Equal(t, len(rawBody), cl)
	require.Less(t, cl, len(txtBody))
	etag := resp.Header.Get("ETag")
	require.True(t, strings.HasPrefix(etag, `W/"`))

	zr, err := gzip.NewReader(strings.NewReader(string(rawBody)))
	require.NoError(t, err)
	plain, err := io.ReadAll(zr)
	zr.Close()
	require.NoError(t, err)
	require.Equal(t, txtBody, string(plain))

	// 2. Remove underlying library file on disk and delete from hotcache? Wait: test 304 BEFORE opening file!
	// Even if source file is gone, 304 with If-None-Match succeeds without touching disk!
	bf, err := e.deps.Lib.BookFile(ctx, book.Hash)
	require.NoError(t, err)
	e.deps.Lib.HotCache().Delete(book.Hash)
	require.NoError(t, os.Remove(bf.Path))

	req304, err := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+book.Hash+"/file", nil)
	require.NoError(t, err)
	req304.Header.Set("Authorization", "Bearer "+e.admin)
	req304.Header.Set("If-None-Match", `"`+book.Hash+`"`)
	resp304, err := client.Do(req304)
	require.NoError(t, err)
	resp304.Body.Close()
	require.Equal(t, http.StatusNotModified, resp304.StatusCode)

	// Without If-None-Match, missing disk file returns 404.
	req404, err := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/books/"+book.Hash+"/file", nil)
	require.NoError(t, err)
	req404.Header.Set("Authorization", "Bearer "+e.admin)
	resp404, err := client.Do(req404)
	require.NoError(t, err)
	resp404.Body.Close()
	require.Equal(t, http.StatusNotFound, resp404.StatusCode)

	// 3. Readest Storage object for shared library book returns immutable cache + ETag + stable signed URL within window.
	txtBody2 := strings.Repeat("Second immutable storage book.\n", 100)
	book2, _, err := e.deps.Lib.IngestReader(ctx, strings.NewReader(txtBody2), "q1storage.txt", library.IngestOptions{})
	require.NoError(t, err)

	u, err := e.deps.Auth.VerifyAccess(ctx, e.admin)
	require.NoError(t, err)
	fileKey := u.ID + "/Readest/Books/" + book2.Hash + "/q1storage.txt"
	urls1, err := e.deps.Storage.DownloadURLs(ctx, u, []string{fileKey}, e.srv.URL)
	require.NoError(t, err)
	require.NotNil(t, urls1[fileKey])
	urls2, err := e.deps.Storage.DownloadURLs(ctx, u, []string{fileKey}, e.srv.URL)
	require.NoError(t, err)
	require.Equal(t, *urls1[fileKey], *urls2[fileKey], "signed URL must be stable within 15m window")

	reqObj, err := http.NewRequest(http.MethodGet, *urls1[fileKey], nil)
	require.NoError(t, err)
	respObj, err := client.Do(reqObj)
	require.NoError(t, err)
	respObj.Body.Close()
	require.Equal(t, http.StatusOK, respObj.StatusCode)
	require.Equal(t, "private, max-age=31536000, immutable", respObj.Header.Get("Cache-Control"))
	require.Equal(t, `"`+book2.Hash+`"`, respObj.Header.Get("ETag"))
	require.Equal(t, strconv.Itoa(len(txtBody2)), respObj.Header.Get("X-Content-Length"))
}
