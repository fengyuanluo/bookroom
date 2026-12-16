package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// F-03: user-supplied import URL never gets the trusted-host exception;
// an IsTrusted source download on its bound origin does; cross-origin
// trusted host B does not.
func TestImportFetcherTrustBoundary(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("book-bytes"))
	}))
	defer upstream.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("other"))
	}))
	defer other.Close()

	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	o, err := url.Parse(other.URL)
	require.NoError(t, err)
	f := NewImportFetcher(ImportFetchOptions{TrustedHosts: []string{u.Host, o.Host}})
	ctx := context.Background()

	// User direct URL to trusted internal host: blocked.
	_, err = f.FetchBookStream(ctx, importFetchRequest{URL: upstream.URL + "/file.epub"})
	require.Error(t, err)

	// Trusted source download on bound origin: allowed.
	resp, err := f.FetchBookStream(ctx, importFetchRequest{
		URL:                 upstream.URL + "/file.epub",
		Headers:             map[string]string{"Authorization": "Bearer source-secret"},
		TrustedSourceOrigin: upstream.URL + "/c/zlib",
	})
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, "book-bytes", string(body))
	require.Equal(t, "Bearer source-secret", gotAuth)

	// Same trusted source, download on other trusted host: blocked, and
	// source headers are not sent there.
	gotAuth = ""
	_, err = f.FetchBookStream(ctx, importFetchRequest{
		URL:                 other.URL + "/file.epub",
		Headers:             map[string]string{"Authorization": "Bearer source-secret"},
		TrustedSourceOrigin: upstream.URL + "/c/zlib",
	})
	require.Error(t, err)
	require.Empty(t, gotAuth)
}

// F-21/F-45 helpers.
func TestStripClientURLOptionsAndCoverBitmap(t *testing.T) {
	require.Equal(t, "https://example.com/c.jpg",
		stripClientURLOptions(`https://example.com/c.jpg,{"js":"evil()","method":"POST"}`))

	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 16)...)
	ct, ok := coverContentType(png)
	require.True(t, ok)
	require.Equal(t, "image/png", ct)
	for _, bad := range [][]byte{
		[]byte("<html><script>alert(1)</script></html>"),
		[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		[]byte("plain text"),
		nil,
	} {
		_, ok := coverContentType(bad)
		require.False(t, ok, string(bad))
	}
}

// F-25 limiter: cooldown + inflight for ordinary users, admin exempt.
func TestAcquireUserOpCooldown(t *testing.T) {
	user := "user-" + strings.ReplaceAll(t.Name(), "/", "-")
	release, err := acquireUserOp(user, false, "test-op", "work1", time.Minute, 1)
	require.NoError(t, err)
	// Inflight cap.
	_, err = acquireUserOp(user, false, "test-op", "work2", time.Minute, 1)
	require.Error(t, err)
	release()
	// Cooldown on same key.
	_, err = acquireUserOp(user, false, "test-op", "work1", time.Minute, 1)
	require.Error(t, err)
	// Different key after release: allowed.
	release2, err := acquireUserOp(user, false, "test-op", "work2", time.Minute, 1)
	require.NoError(t, err)
	release2()
	// Admin exempt.
	release3, err := acquireUserOp(user, true, "test-op", "work1", time.Minute, 1)
	require.NoError(t, err)
	release3()
}
