package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/library"
)

func TestDownloadLimiterGlobalAndPerUserCaps(t *testing.T) {
	lim := newDownloadLimiter(10, 3)

	var releases []func()
	for i := 0; i < 3; i++ {
		rel, err := lim.acquire("u1")
		require.NoError(t, err)
		releases = append(releases, rel)
	}

	// 4th concurrent download for the same user fails with 429 + Retry-After.
	_, err := lim.acquire("u1")
	require.Error(t, err)
	var ae *apperr.Error
	require.True(t, errors.As(err, &ae))
	require.Equal(t, http.StatusTooManyRequests, ae.Status)
	require.Equal(t, "5", ae.Header.Get("Retry-After"))

	// Another user still has budget.
	relU2, err := lim.acquire("u2")
	require.NoError(t, err)

	// Releasing one slot allows u1 again, and release is idempotent.
	releases[0]()
	releases[0]()
	relU1Again, err := lim.acquire("u1")
	require.NoError(t, err)
	relU1Again()
	relU2()
	for _, rel := range releases[1:] {
		rel()
	}

	// Global cap enforcement across distinct users.
	var globalRels []func()
	for i := 0; i < 10; i++ {
		uid := string(rune('a' + i))
		rel, gerr := lim.acquire(uid)
		require.NoError(t, gerr)
		globalRels = append(globalRels, rel)
	}
	_, err = lim.acquire("u_overflow")
	require.Error(t, err)
	require.True(t, errors.As(err, &ae))
	require.Equal(t, http.StatusTooManyRequests, ae.Status)

	for _, rel := range globalRels {
		rel()
	}
}

func TestFileResponseHeadAnd304BeforeOpen(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	nonexistent := filepath.Join(t.TempDir(), "does-not-exist.txt")

	// HEAD pre-check succeeds using file metadata without opening the file on disk.
	req := httptest.NewRequest(http.MethodHead, "/api/v1/books/abc/file", nil)
	rec := httptest.NewRecorder()
	fr := fileResponse{
		req:   req,
		file:  library.File{Path: nonexistent, Name: "test.txt", MIME: "text/plain", Size: 1234, Modified: now},
		etag:  "abc123",
		cache: "private, max-age=31536000, immutable",
	}
	require.NoError(t, fr.write(rec))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "1234", rec.Header().Get("Content-Length"))
	require.Equal(t, "1234", rec.Header().Get("X-Content-Length"))
	require.Equal(t, "Accept-Encoding", rec.Header().Get("Vary"))

	// If-Modified-Since pre-check returns 304 without touching nonexistent disk file.
	reqIMS := httptest.NewRequest(http.MethodGet, "/api/v1/books/abc/file", nil)
	reqIMS.Header.Set("If-Modified-Since", now.Format(http.TimeFormat))
	fr.req = reqIMS
	recIMS := httptest.NewRecorder()
	require.NoError(t, fr.write(recIMS))
	require.Equal(t, http.StatusNotModified, recIMS.Code)
}
