package fetcher

import (
	"bytes"
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/platform/ssrfnet"
)

func TestFetcherBrotliAndRouteBucketingAndHTTP2AndStreamingResize(t *testing.T) {
	// 1. Brotli response decoding over HTTP/2 without implicit ProxyFromEnvironment.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	var protoUsed atomic.Value
	payload := strings.Repeat("hello-brotli-bookroom-", 200)
	var compressed bytes.Buffer
	bw := brotli.NewWriter(&compressed)
	_, err := bw.Write([]byte(payload))
	require.NoError(t, err)
	require.NoError(t, bw.Close())

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protoUsed.Store(r.Proto)
		switch r.URL.Path {
		case "/br":
			w.Header().Set("Content-Encoding", "br")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(compressed.Bytes())
		case "/chunked":
			w.Header().Set("Content-Type", "text/plain")
			fl, _ := w.(http.Flusher)
			chunk := strings.Repeat("A", 70<<10)
			for i := 0; i < 4; i++ {
				_, _ = w.Write([]byte(chunk))
				if fl != nil {
					fl.Flush()
				}
			}
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	// Point fetcher at TLS server using loopback allowlist + test TLS pool.
	rootCAs := srv.Client().Transport.(*http.Transport).TLSClientConfig
	f := NewHTTPFetcher(
		WithTimeout(10*time.Second),
		WithAllowLoopbackForTest(true),
	)
	// Swap guard transport builder for TLS test server root CAs via ssrfnet directly too.
	g := ssrfnet.NewGuard(ssrfnet.Options{
		AllowLoopback:   true,
		TLSClientConfig: &tls.Config{RootCAs: rootCAs.RootCAs, NextProtos: []string{"h2", "http/1.1"}},
	})
	tr, err := g.NewTransport()
	require.NoError(t, err)
	defer tr.CloseIdleConnections()
	assert.Nil(t, tr.Proxy, "ssrfnet must not set ProxyFromEnvironment")

	c := &http.Client{Transport: tr}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/br", nil)
	h2Resp, err := c.Do(req)
	require.NoError(t, err)
	_ = h2Resp.Body.Close()
	assert.Equal(t, "HTTP/2.0", protoUsed.Load(), "ssrfnet transport should negotiate HTTP/2")

	// Decode Brotli + chunked body through HTTPFetcher directly on plain HTTP test server.
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/br":
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write(compressed.Bytes())
		case "/chunked":
			w.Header().Set("Content-Type", "text/plain")
			fl, _ := w.(http.Flusher)
			chunk := strings.Repeat("B", 70<<10)
			for i := 0; i < 4; i++ {
				_, _ = w.Write([]byte(chunk))
				if fl != nil {
					fl.Flush()
				}
			}
		}
	}))
	defer plain.Close()

	respBr, err := f.Fetch(context.Background(), domain.FetchRequest{URL: plain.URL + "/br"})
	require.NoError(t, err)
	assert.Equal(t, payload, string(respBr.Body))

	// Chunked body streams and resizes reservation cleanly back to 0 on release.
	beforeUsed := sharedBodyBudget.Used()
	respChunk, err := f.Fetch(context.Background(), domain.FetchRequest{
		URL:     plain.URL + "/chunked",
		Timeout: 12 * time.Second,
	})
	require.NoError(t, err)
	assert.Len(t, respChunk.Body, 4*(70<<10))
	assert.Equal(t, beforeUsed, sharedBodyBudget.Used())

	// Route cache timeout bucketing reuses the same route entry for 12s & 14s.
	r1, err := f.routeFor(domain.FetchRequest{URL: plain.URL, Timeout: 12 * time.Second})
	require.NoError(t, err)
	r2, err := f.routeFor(domain.FetchRequest{URL: plain.URL, Timeout: 14 * time.Second})
	require.NoError(t, err)
	assert.Equal(t, r1, r2, "close request timeouts must share a bucketed route")
}
