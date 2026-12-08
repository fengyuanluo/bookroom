package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// regression: adversarial path allowlist validation for search-source proxy.
func TestSearchSourcePathAllowlistAdversarial(t *testing.T) {
	allowed := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/books"},
		{http.MethodGet, "/api/v1/books/abc:def"},
		{http.MethodGet, "/api/v1/books/id%3A123/cover"},
		{http.MethodGet, "/api/v1/books/book%20name/file"},
		{http.MethodGet, "/api/v1/books/id%3A1/sources"},
		{http.MethodGet, "/api/v1/explore/sources/leg_src%3Av1/kinds?refresh=true"},
		{http.MethodPost, "/api/v1/explore/sources/id%3A1/action"},
		{http.MethodPost, "/api/v1/auth/login"},
		{http.MethodPost, "/api/v1/auth/refresh"},
	}
	for _, tc := range allowed {
		_, _, _, ok := validSearchSourcePath(tc.method, tc.path)
		assert.True(t, ok, "expected allowed: %s %s", tc.method, tc.path)
	}

	rejected := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/books/."},
		{http.MethodGet, "/api/v1/books/.."},
		{http.MethodGet, "/api/v1/books/%2e"},
		{http.MethodGet, "/api/v1/books/%2E%2E"},
		{http.MethodGet, "/api/v1/books/a%2fb"},
		{http.MethodGet, "/api/v1/books/a%5cb"},
		{http.MethodGet, "/api/v1/books/a%252e"},
		{http.MethodGet, "/api/v1/books/a%zz"},
		{http.MethodGet, "/api/v1/books/a%3Fb/file"},
		{http.MethodGet, "/api/v1/books/a%23b/file"},
		{http.MethodGet, "/api/v1/books/a%00b/cover"},
		{http.MethodGet, "/api/v1/books/a%0ab/cover"},
		{http.MethodGet, "/api/v1/books/bad space"},
		{http.MethodGet, `/api/v1/books/bad"quote`},
		{http.MethodGet, "/api/v1/books/bad<angle"},
		{http.MethodGet, "/api/v1/books/bad>angle"},
		{http.MethodGet, "/api/v1/books/bad`tick"},
		{http.MethodGet, "/api/v1/books/bad{brace"},
		{http.MethodGet, "/api/v1/books/bad}brace"},
		{http.MethodGet, "/api/v1/books/bad|pipe"},
		{http.MethodGet, "/api/v1/books/bad^caret"},
		{http.MethodGet, "/api/v1/books/id#frag"},
		{http.MethodGet, `/api/v1/books/id\slash`},
		{http.MethodDelete, "/api/v1/books/123"},
		{http.MethodPut, "/api/v1/books/123"},
	}
	p := NewForTest(false, []string{"127.0.0.1"})
	for _, tc := range rejected {
		_, _, _, ok := validSearchSourcePath(tc.method, tc.path)
		assert.False(t, ok, "expected rejected: %s %s", tc.method, tc.path)

		_, err := p.SearchSource(context.Background(), SearchSourceRequest{
			ServerURL: "https://source.example.com",
			Path:      tc.path,
			Method:    tc.method,
		})
		assert.Equal(t, http.StatusBadRequest, status(t, err), "SearchSource must 400 on %s %s", tc.method, tc.path)
	}
}

// regression: SRV-PROXY-003, BR-20 — redirect validation and sanitized proxy error payloads.
func TestSearchSourceRedirectsAndFailForTimeoutSanitization(t *testing.T) {
	var cdnGotAuth string
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnGotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/epub+zip")
		_, _ = io.WriteString(w, "EPUBDATA")
	}))
	defer cdn.Close()

	var redirectFollowed atomic.Bool
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/explore/sources/s1/action":
			http.Redirect(w, r, "/api/v1/books", http.StatusFound)
		case "/api/v1/books":
			switch r.URL.Query().Get("redir") {
			case "bad":
				http.Redirect(w, r, "/api/v1/admin/secret", http.StatusFound)
			case "ok":
				http.Redirect(w, r, "/api/v1/sources", http.StatusFound)
			default:
				redirectFollowed.Store(true)
			}
		case "/api/v1/sources":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/api/v1/books/id:1/file":
			assert.Equal(t, "/api/v1/books/id%3A1/file", r.URL.EscapedPath())
			http.Redirect(w, r, cdn.URL+"/api/v1/books/id%3A1/file", http.StatusFound)
		case "/api/v1/books/evil:1/cover":
			http.Redirect(w, r, "/api/v1/admin/secret", http.StatusFound)
		case "/api/v1/books/evil:2/cover":
			http.Redirect(w, r, cdn.URL+"/config", http.StatusFound)
		case "/api/v1/admin/secret":
			redirectFollowed.Store(true)
			_, _ = io.WriteString(w, `{"secret":"leak"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer src.Close()

	uSrc, _ := url.Parse(src.URL)
	uCDN, _ := url.Parse(cdn.URL)
	p := NewForTest(false, []string{uSrc.Host, uCDN.Host})

	// POST redirect refused with 502.
	body := json.RawMessage(`{"x":1}`)
	_, err := p.SearchSource(context.Background(), SearchSourceRequest{
		ServerURL: src.URL,
		Path:      "/api/v1/explore/sources/s1/action",
		Method:    http.MethodPost,
		Body:      body,
	})
	assert.Equal(t, http.StatusBadGateway, status(t, err))

	// Non-download GET redirect to disallowed path refused with 502 before hitting destination.
	_, err = p.SearchSource(context.Background(), SearchSourceRequest{
		ServerURL: src.URL,
		Path:      "/api/v1/books?redir=bad",
		Method:    http.MethodGet,
	})
	assert.Equal(t, http.StatusBadGateway, status(t, err))
	assert.False(t, redirectFollowed.Load(), "disallowed redirect target must not be fetched")

	// Non-download GET redirect to allowlisted path succeeds.
	resp, err := p.SearchSource(context.Background(), SearchSourceRequest{
		ServerURL: src.URL,
		Path:      "/api/v1/books?redir=ok",
		Method:    http.MethodGet,
	})
	require.NoError(t, err)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.JSONEq(t, `{"ok":true}`, string(raw))

	// Download GET (/api/v1/books/{id}/file) follows cross-origin CDN redirect and strips creds.
	hdrs := map[string]string{"Authorization": "Bearer secret"}
	resp, err = p.SearchSource(context.Background(), SearchSourceRequest{
		ServerURL: src.URL,
		Path:      "/api/v1/books/id%3A1/file",
		Method:    http.MethodGet,
		Headers:   &hdrs,
	})
	require.NoError(t, err)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, "EPUBDATA", string(raw))
	assert.Empty(t, cdnGotAuth, "Authorization must be stripped on cross-origin CDN redirect")

	// regression: SRV-PROXY-003 — cover/file redirects to non-download paths are refused with 502.
	for _, badCover := range []string{"/api/v1/books/evil:1/cover", "/api/v1/books/evil:2/cover"} {
		_, err = p.SearchSource(context.Background(), SearchSourceRequest{
			ServerURL: src.URL,
			Path:      badCover,
			Method:    http.MethodGet,
		})
		assert.Equal(t, http.StatusBadGateway, status(t, err), badCover)
	}
	assert.False(t, redirectFollowed.Load(), "disallowed cover redirect target must not be fetched")

	// Percent-encoded book ID with colon forwards verbatim as %3A on single hop.
	idSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/books/calibre%3A42/cover", r.URL.EscapedPath())
		w.Header().Set("Content-Type", "image/png")
		_, _ = io.WriteString(w, "PNG")
	}))
	defer idSrv.Close()
	uID, _ := url.Parse(idSrv.URL)
	pID := NewForTest(false, []string{uID.Host})
	resp, err = pID.SearchSource(context.Background(), SearchSourceRequest{
		ServerURL: idSrv.URL,
		Path:      "/api/v1/books/calibre%3A42/cover",
		Method:    http.MethodGet,
	})
	require.NoError(t, err)
	resp.Body.Close()

	// regression: BR-20 — net.Error.Timeout maps to 504; dial error omits raw details from JSON body.
	tErr := &url.Error{Op: "Get", URL: "https://internal.host:9999/cb?token=secret", Err: &net.OpError{Op: "dial", Err: timeoutNetErr{}}}
	ae := failFor(tErr)
	assert.Equal(t, http.StatusGatewayTimeout, ae.Status)

	dialErr := &url.Error{Op: "Get", URL: "https://user:pw@10.0.0.5:8080/api?secret=123", Err: errors.New("connection refused")}
	ae = failFor(dialErr)
	assert.Equal(t, http.StatusInternalServerError, ae.Status)
	bodyMap, ok := ae.Body.(map[string]string)
	require.True(t, ok)
	assert.Equal(t, "Proxy request failed", bodyMap["error"])
	assert.Empty(t, bodyMap["details"], "client error must not expose raw net.OpError/host details")
	require.NotNil(t, ae.Err)
	assert.NotContains(t, ae.Err.Error(), "secret=123")
	assert.NotContains(t, ae.Err.Error(), "user:pw")
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

// regression: OPDS streaming idle timeout reset, XML size limits, and stream flag.
func TestOPDSStreamingHeaderTimeoutXMLSizeAndStreamFlag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stream":
			w.Header().Set("Content-Type", "application/epub+zip")
			fl, _ := w.(http.Flusher)
			for i := 0; i < 4; i++ {
				_, _ = fmt.Fprintf(w, "chunk-%d|", i)
				if fl != nil {
					fl.Flush()
				}
				time.Sleep(25 * time.Millisecond)
			}
		case "/big-xml-cl":
			w.Header().Set("Content-Type", "application/atom+xml")
			w.Header().Set("Content-Length", fmt.Sprint(maxOPDSXMLBytes+1))
			w.WriteHeader(http.StatusOK)
		case "/big-xml-chunked":
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = io.WriteString(w, "<feed>"+strings.Repeat("a", 200)+"</feed>")
		case "/big-file":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, strings.Repeat("b", 120))
		case "/big-file-chunked":
			w.Header().Set("Content-Type", "application/octet-stream")
			if fl, ok := w.(http.Flusher); ok {
				_, _ = io.WriteString(w, strings.Repeat("b", 40))
				fl.Flush()
				_, _ = io.WriteString(w, strings.Repeat("b", 80))
				return
			}
			_, _ = io.WriteString(w, strings.Repeat("b", 120))
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	p := NewForTest(false, []string{u.Host})
	p.IdleTimeout = 60 * time.Millisecond

	// Total body duration (~100ms) exceeds IdleTimeout (60ms), succeeds because timer resets per chunk; Stream is true.
	resp, err := p.OPDS(context.Background(), OPDSRequest{URL: srv.URL + "/stream", Stream: "true"})
	require.NoError(t, err)
	assert.True(t, resp.Stream)
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, "chunk-0|chunk-1|chunk-2|chunk-3|", string(b))

	// Declared Content-Length > 32 MiB XML limit fails with 413 immediately.
	_, err = p.OPDS(context.Background(), OPDSRequest{URL: srv.URL + "/big-xml-cl"})
	assert.Equal(t, http.StatusRequestEntityTooLarge, status(t, err))

	// Chunked XML exceeding MaxBytes returns 413 rather than silently truncating.
	_, err = p.OPDS(context.Background(), OPDSRequest{URL: srv.URL + "/big-xml-chunked", MaxBytes: 100})
	assert.Equal(t, http.StatusRequestEntityTooLarge, status(t, err))

	// Binary stream enforces MaxBytes on Content-Length (413) and during chunked reads (ErrTooLarge).
	_, err = p.OPDS(context.Background(), OPDSRequest{URL: srv.URL + "/big-file", Stream: "true", MaxBytes: 64})
	assert.Equal(t, http.StatusRequestEntityTooLarge, status(t, err))

	resp, err = p.OPDS(context.Background(), OPDSRequest{URL: srv.URL + "/big-file-chunked", Stream: "true", MaxBytes: 64})
	require.NoError(t, err)
	_, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.ErrorIs(t, err, ErrTooLarge)
}

type eofReaderWithDelay struct {
	data []byte
}

func (r *eofReaderWithDelay) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, io.EOF
}

func (r *eofReaderWithDelay) Close() error { return nil }

// regression: idleReadCloser preserves io.EOF and doWithHeaderTimeout race safety.
func TestIdleReadCloserPreservesEOFAndHeaderTimeoutRace(t *testing.T) {
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	rc := &idleReadCloser{
		rc:      &eofReaderWithDelay{data: []byte("ok")},
		cancel:  cancel,
		timeout: time.Nanosecond,
	}
	time.Sleep(5 * time.Millisecond)
	buf := make([]byte, 8)
	n, err := rc.Read(buf)
	assert.Equal(t, 2, n)
	assert.ErrorIs(t, err, io.EOF)

	// Race stress on doWithHeaderTimeout near timeout boundary.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Millisecond)
		_, _ = io.WriteString(w, "hi")
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := NewForTest(false, []string{u.Host})
	for i := 0; i < 20; i++ {
		hctx, hcancel := context.WithCancel(context.Background())
		resp, timedOut, err := p.doWithHeaderTimeout(hctx, hcancel, http.MethodGet, srv.URL, http.Header{}, nil, 2*time.Millisecond)
		if resp != nil {
			resp.Body.Close()
		}
		hcancel()
		if timedOut {
			assert.ErrorIs(t, err, ErrUpstreamTimeout)
		}
	}
}
