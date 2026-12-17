package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/legado"
	"bookroom/internal/store"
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

// Fail closed: a persisted is_trusted=1 whose sub_id points at a missing subscription
// row must be downgraded to untrusted.
func TestRevalidateSourceTrustFailsClosedOnDanglingSubID(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "trust.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	repo := legado.NewRepo(st, []string{"bookroom-search:8080"})
	s := &Server{Deps: Deps{Legado: repo}}

	src := &legado.BookSource{BookSourceURL: "http://bookroom-search:8080/sources.json", IsTrusted: true, SubID: "sub_missing"}
	s.revalidateSourceTrust(context.Background(), src)
	require.False(t, src.IsTrusted, "dangling sub_id must not inherit trusted")

	src2 := &legado.BookSource{BookSourceURL: "http://bookroom-search:8080/sources.json", IsTrusted: true}
	s.revalidateSourceTrust(context.Background(), src2)
	require.True(t, src2.IsTrusted, "no sub_id + trusted URL keeps flag")
}

// F-21: a client-supplied explore URL carrying <js>, @js: or a non-whitelisted {{expr}}
// is rejected; benign static placeholders stay allowed.
func TestClientExploreURLDynamicCodeGuard(t *testing.T) {
	for _, raw := range []string{
		`<js>java.ajax("x")</js>`,
		`http://example.com/?x=</js>`,
		`@js: result + "x"`,
		`http://example.com/{{java.ajax("http://127.0.0.1")}}`,
		`http://example.com/{{source.key + "x"}}`,
		`http://example.com/{{`,
	} {
		require.True(t, clientExploreURLHasDynamicCode(raw), raw)
	}
	for _, raw := range []string{
		`http://example.com/list?page={{page}}&key={{key}}`,
		`http://example.com/list?u={{source.key}}&b={{source.bookSourceUrl}}`,
		`http://example.com/plain/path`,
	} {
		require.False(t, clientExploreURLHasDynamicCode(raw), raw)
	}

	s := &Server{}
	err := s.validateClientExploreURL(context.Background(), `http://example.com/{{java.ajax("http://127.0.0.1")}}`, &legado.BookSource{})
	require.Error(t, err)
	ae, ok := apperr.As(err)
	require.True(t, ok)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.NoError(t, s.validateClientExploreURL(context.Background(), `http://example.com/list?page={{page}}`, &legado.BookSource{}))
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
