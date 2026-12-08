package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
)

// regression: INV-3.4 — concurrent cross-origin and https->http redirects across OPDS, FetchBookStream,
// and SearchSource must strip Authorization, X-Upstream-Authorization, Cookie, and Referer without data races.
func TestProxyRedirectStripsAuthAndBlocksDowngradeConcurrent(t *testing.T) {
	var seenHeaders sync.Map
	var destMu sync.Mutex
	var recorded []http.Header
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destMu.Lock()
		recorded = append(recorded, r.Header.Clone())
		destMu.Unlock()
		seenHeaders.Store(r.URL.Path, r.Header.Clone())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer dest.Close()

	var downgradeHits atomic.Int32
	plainHTTPDest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downgradeHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer plainHTTPDest.Close()

	opdsBounce := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/opds-target", http.StatusFound)
	}))
	defer opdsBounce.Close()

	bookBounce := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/book-target", http.StatusFound)
	}))
	defer bookBounce.Close()

	srcBounce := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/api/v1/books/id%3A1/file", http.StatusFound)
	}))
	defer srcBounce.Close()

	tlsDowngrade := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainHTTPDest.URL+"/api/v1/books/id%3A1/file", http.StatusFound)
	}))
	defer tlsDowngrade.Close()

	p := NewForTest(false, []string{"127.0.0.1"})
	tlsP := NewForTest(false, []string{"127.0.0.1"})
	tlsClient := tlsDowngrade.Client()
	tlsP.trusted = tlsClient
	tlsP.trusted.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	defer tlsClient.CloseIdleConnections()

	ctx := context.Background()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			// 1. OPDS cross-origin redirect strips Authorization, Referer, and custom auth headers.
			res, err := p.OPDS(ctx, OPDSRequest{
				URL:     opdsBounce.URL + "/feed",
				Auth:    "Basic c2VjcmV0",
				Headers: `{"Referer":"https://private.internal/secret","X-Upstream-Authorization":"Bearer up"}`,
			})
			assert.NoError(t, err)
			if res != nil {
				assert.Equal(t, http.StatusOK, res.Status)
				_ = res.Body.Close()
			}

			// 2. FetchBookStream cross-origin redirect strips Authorization, X-Upstream-Authorization, Cookie, Referer.
			fres, err := p.FetchBookStream(ctx, FetchRequest{
				URL: bookBounce.URL + "/dl.epub",
				Headers: map[string]string{
					"Authorization":            "Bearer ext",
					"X-Upstream-Authorization": "Bearer up",
					"Cookie":                   "c=secret",
					"Referer":                  "https://private.internal/book",
				},
			})
			assert.NoError(t, err)
			if fres != nil {
				assert.Equal(t, http.StatusOK, fres.Status)
				_ = fres.Body.Close()
			}

			// 3. SearchSource download cross-origin redirect strips credentials & Referer.
			hdrs := map[string]string{
				"Authorization":            "Bearer src",
				"X-Upstream-Authorization": "Bearer upsrc",
				"Cookie":                   "k=v",
				"Referer":                  "https://private.internal/src",
			}
			sres, err := p.SearchSource(ctx, SearchSourceRequest{
				ServerURL: srcBounce.URL,
				Path:      "/api/v1/books/id%3A1/file",
				Method:    http.MethodGet,
				Headers:   &hdrs,
			})
			assert.NoError(t, err)
			if sres != nil {
				assert.Equal(t, http.StatusOK, sres.Status)
				_ = sres.Body.Close()
			}

			// 4. Credentialed https -> http downgrade must be refused before contacting plainHTTPDest.
			_, err = tlsP.FetchBookStream(ctx, FetchRequest{
				URL:     tlsDowngrade.URL + "/dl",
				Headers: map[string]string{"Authorization": "Bearer secret"},
			})
			if assert.Error(t, err) {
				if ae, ok := apperr.As(err); assert.True(t, ok) {
					assert.Equal(t, http.StatusBadGateway, ae.Status)
					assert.Contains(t, ae.Detail, "https to http")
				}
			}

			downHdrs := map[string]string{"Authorization": "Bearer secret"}
			_, err = tlsP.SearchSource(ctx, SearchSourceRequest{
				ServerURL: tlsDowngrade.URL,
				Path:      "/api/v1/books/id%3A1/file",
				Method:    http.MethodGet,
				Headers:   &downHdrs,
			})
			if assert.Error(t, err) {
				if ae, ok := apperr.As(err); assert.True(t, ok) {
					assert.Equal(t, http.StatusBadGateway, ae.Status)
					assert.Contains(t, ae.Detail, "https to http")
				}
			}
		}(g)
	}
	wg.Wait()

	assert.Zero(t, downgradeHits.Load(), "credentialed https->http redirect must not contact plain HTTP destination")
	destMu.Lock()
	defer destMu.Unlock()
	require.Len(t, recorded, 24)
	for _, h := range recorded {
		assert.Empty(t, h.Get("Authorization"))
		assert.Empty(t, h.Get("X-Upstream-Authorization"))
		assert.Empty(t, h.Get("Cookie"))
		assert.Empty(t, h.Get("Referer"))
	}
}
