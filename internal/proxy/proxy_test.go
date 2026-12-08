package proxy

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
)

func status(t *testing.T, err error) int {
	t.Helper()
	ae, ok := apperr.As(err)
	require.True(t, ok, "%v", err)
	return ae.Status
}

func TestSanitizeXML(t *testing.T) {
	in := `<a t="x&y">A & B &amp; &#38; &#x26; <![CDATA[keep & this]]> &bogus</a>`
	want := `<a t="x&amp;y">A &amp; B &amp; &#38; &#x26; <![CDATA[keep & this]]> &amp;bogus</a>`
	assert.Equal(t, want, string(SanitizeXML([]byte(in))))
}

func TestHostPolicy(t *testing.T) {
	p := New(false, nil)
	for _, h := range []string{"localhost", "a.localhost", "nas.local", "x.internal", "box.lan", "intranet", ""} {
		assert.True(t, p.blockedName(h), h)
	}
	assert.False(t, p.blockedName("opds.example.com"))
	assert.False(t, p.blockedName("10.0.0.1"), "IP literals are judged at dial time")

	// SRV-PROXY-002: allowPrivate no longer bypasses internal hostname blocking.
	lan := New(true, nil)
	assert.True(t, lan.blockedName("nas.local"))
	assert.True(t, lan.blockedName("x.internal"))
	assert.True(t, lan.blockedName("box.lan"))
	assert.True(t, lan.blockedName("intranet"))
	assert.True(t, lan.blockedName("localhost"), "loopback names stay blocked")

	// Opt-in allowInternalNames allows .local/.internal/.lan/single-label while keeping localhost blocked.
	internal, err := NewChecked(Options{AllowInternalNames: true})
	require.NoError(t, err)
	assert.False(t, internal.blockedName("nas.local"))
	assert.False(t, internal.blockedName("x.internal"))
	assert.False(t, internal.blockedName("box.lan"))
	assert.False(t, internal.blockedName("intranet"))
	assert.True(t, internal.blockedName("localhost"))
	assert.True(t, internal.blockedName("a.localhost"))
}

func TestGuardBlocksLoopbackAndCGNATEvenWithPrivateAllowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	for _, allowPrivate := range []bool{false, true} {
		_, err := New(allowPrivate, nil).do(context.Background(), http.MethodGet, srv.URL, http.Header{}, nil)
		assert.True(t, errors.Is(err, Blocked), "allowPrivate=%v: %v", allowPrivate, err)
	}

	// SRV-PROXY-001 / SEC-003: production New() rejects loopback/private/link-local entries in PROXY_TRUSTED_HOSTS.
	_, err := New(false, []string{"127.0.0.1"}).do(context.Background(), http.MethodGet, srv.URL, http.Header{}, nil)
	assert.True(t, errors.Is(err, Blocked), "production New must never trust 127.0.0.1: %v", err)

	// NewChecked rejects unsafe trusted host literals explicitly.
	for _, bad := range []string{"127.0.0.1", "127.0.0.1:8080", "::1", "[::1]:8080", "169.254.169.254", "10.0.0.1", "192.168.1.1", "100.100.100.200", "localhost"} {
		_, err := NewChecked(Options{TrustedHosts: []string{bad}})
		assert.Error(t, err, "expected ValidateTrustedHost rejection for %q", bad)
	}

	// Host-only trusted entries default strictly to ports 80/443; non-standard ports require host:port.
	prod, err := NewChecked(Options{TrustedHosts: []string{"api.example.com", "custom.example.com:8443"}})
	require.NoError(t, err)
	u80, _ := url.Parse("http://api.example.com/x")
	u443, _ := url.Parse("https://api.example.com/x")
	u8080, _ := url.Parse("https://api.example.com:8080/x")
	uCustom, _ := url.Parse("https://custom.example.com:8443/x")
	assert.True(t, prod.isTrusted(u80))
	assert.True(t, prod.isTrusted(u443))
	assert.False(t, prod.isTrusted(u8080), "host-only trusted entry must reject non-standard port 8080")
	assert.True(t, prod.isTrusted(uCustom))

	// SRV-PROXY-002: CGNAT 100.64.0.0/10 (including cloud metadata 100.100.100.200) is NOT permitted by allowPrivate.
	guard := buildSSRFGuard(true)
	for _, blockedIP := range []string{"100.64.0.1:80", "100.100.100.200:80", "169.254.169.254:80", "127.0.0.1:80"} {
		err := guard.Safe("tcp4", blockedIP, nil)
		assert.Error(t, err, "must block %s even when allowPrivate=true", blockedIP)
	}
	assert.NoError(t, guard.Safe("tcp4", "192.168.1.10:80", nil))

	// BRS-API-012: production p.trusted Transport has dial/TLS/response header timeouts and Control guard.
	tr, ok := prod.trusted.Transport.(*http.Transport)
	require.True(t, ok)
	assert.NotNil(t, tr.DialContext)
	assert.Equal(t, 10*time.Second, tr.TLSHandshakeTimeout)
	assert.Equal(t, defaultHeaderTimeout, tr.ResponseHeaderTimeout)

	// NewForTest permits loopback httptest servers.
	resp, err := NewForTest(false, []string{"127.0.0.1"}).do(context.Background(), http.MethodGet, srv.URL, http.Header{}, nil)
	require.NoError(t, err)
	resp.Body.Close()
}

func TestOPDSRedirectDropsCredentialsAcrossOrigins(t *testing.T) {
	var gotAuth string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<script>x</script>")
	}))
	defer other.Close()
	start := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusFound)
	}))
	defer start.Close()
	// Both test servers listen on 127.0.0.1 with different ports: different origins, same trusted host.
	p := NewForTest(false, []string{"127.0.0.1"})
	resp, err := p.OPDS(context.Background(), OPDSRequest{URL: start.URL, Auth: "Basic secret"})
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Empty(t, gotAuth, "credentials must not follow a cross-origin redirect")
	assert.Equal(t, "application/octet-stream", resp.Header.Get("Content-Type"), "active content is neutralized")

	_, err = p.OPDS(context.Background(), OPDSRequest{URL: "ftp://x/y"})
	assert.Equal(t, http.StatusBadRequest, status(t, err))
	_, err = p.OPDS(context.Background(), OPDSRequest{})
	assert.Equal(t, http.StatusBadRequest, status(t, err))
}

func TestOPDSUnauthorizedBecomesForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	resp, err := NewForTest(false, []string{"127.0.0.1"}).OPDS(context.Background(), OPDSRequest{URL: srv.URL})
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.Status)
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	assert.Empty(t, resp.Header.Get("Www-Authenticate"), "SRV-PROXY-005: OPDS must strip WWW-Authenticate")
}

func TestKosyncForwarding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base/users/auth":
			http.Redirect(w, r, "/base/v2/users/auth", http.StatusMovedPermanently)
		case "/base/v2/users/auth":
			assert.Equal(t, "application/vnd.koreader.v1+json", r.Header.Get("Accept"))
			assert.Equal(t, "u", r.Header.Get("x-auth-user"))
			fmt.Fprint(w, `{"authorized":"OK"}`)
		case "/base/syncs/progress":
			body, _ := io.ReadAll(r.Body)
			assert.JSONEq(t, `{"document":"d"}`, string(body))
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"document":"d","timestamp":1}`)
		}
	}))
	defer srv.Close()
	p := NewForTest(false, []string{"127.0.0.1"})
	h := map[string]string{"x-auth-user": "u", "x-auth-key": "k"}
	resp, err := p.Kosync(context.Background(), srv.URL+"/base/", "/users/auth", "GET", &h, nil)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.JSONEq(t, `{"authorized":"OK"}`, string(body))

	resp, err = p.Kosync(context.Background(), srv.URL+"/base", "/syncs/progress", "PUT", &h, json.RawMessage(`{"document":"d"}`))
	require.NoError(t, err)
	resp.Body.Close()

	for _, tc := range []struct{ server, endpoint string }{
		{srv.URL, "/admin"},
		{"ftp://x", "/users/auth"},
		{"https://user:pw@x.example.com", "/users/auth"},
		{"https://x.example.com/?q=1", "/users/auth"},
	} {
		_, err := p.Kosync(context.Background(), tc.server, tc.endpoint, "GET", nil, nil)
		assert.Equal(t, http.StatusBadRequest, status(t, err), tc)
	}
}

func TestGrimmoryAndBookOrbit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/g/api/v1/books/12/content":
			assert.Equal(t, "bookType=EPUB", r.URL.RawQuery)
			w.Header().Set("Content-Type", "application/epub+zip")
			w.Header().Set("Set-Cookie", "s=1")
			fmt.Fprint(w, "PK")
		case "/api/v1/koreader/plugin/version":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}
	}))
	defer srv.Close()
	p := NewForTest(false, []string{"127.0.0.1"})
	resp, err := p.Grimmory(context.Background(), srv.URL+"/g", "/api/v1/books/12/content?bookType=EPUB", "GET", nil, nil)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, "application/epub+zip", resp.Header.Get("Content-Type"))
	assert.Empty(t, resp.Header.Get("Set-Cookie"))
	_, err = p.Grimmory(context.Background(), srv.URL, "/api/v1/books/12", "DELETE", nil, nil)
	assert.Equal(t, http.StatusBadRequest, status(t, err), "method must match the allowlist entry")

	_, err = p.BookOrbit(context.Background(), srv.URL, "/plugin/version", "GET", nil, nil)
	assert.Equal(t, http.StatusInternalServerError, status(t, err), "redirects are not followed")
	_, err = p.BookOrbit(context.Background(), srv.URL, "/plugin/../admin", "GET", nil, nil)
	assert.Equal(t, http.StatusBadRequest, status(t, err))
}

func TestNotionAllowlist(t *testing.T) {
	assert.True(t, notionAllowed("GET", []string{"users", "me"}))
	assert.True(t, notionAllowed("POST", []string{"pages"}))
	assert.True(t, notionAllowed("POST", []string{"data_sources", "abc-1", "query"}))
	assert.True(t, notionAllowed("PATCH", []string{"blocks", "abc", "children"}))
	assert.False(t, notionAllowed("DELETE", []string{"pages", "abc"}))
	assert.False(t, notionAllowed("GET", []string{"pages", "../x"}))
	assert.False(t, notionAllowed("POST", []string{"search"}))

	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		fmt.Fprint(w, `{"results":[]}`)
	}))
	defer srv.Close()
	p := NewForTest(false, nil)
	p.NotionBase = srv.URL
	q := url.Values{"page_size": {"50"}, "start_cursor": {"c1"}, "evil": {"1"}}
	resp, err := p.Notion(context.Background(), "GET", []string{"blocks", "b1", "children"}, "Bearer ntn_abc", q, nil)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, NotionVersion, got.Header.Get("Notion-Version"))
	assert.Equal(t, "page_size=50&start_cursor=c1", got.URL.RawQuery)
	_, err = p.Notion(context.Background(), "GET", []string{"users", "me"}, "Bearer nope", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, status(t, err))
}

func TestProxyHardeningValidationAndHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml")
		if r.Header.Get("Accept-Encoding") == "gzip" {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(`<feed><title>A & B</title></feed>`))
			_ = gz.Close()
			return
		}
		fmt.Fprint(w, `<feed><title>A & B</title></feed>`)
	}))
	defer srv.Close()
	p := NewForTest(false, []string{"127.0.0.1"})

	// Invalid headers JSON returns 400.
	_, err := p.OPDS(context.Background(), OPDSRequest{URL: srv.URL, Headers: `{bad json`})
	assert.Equal(t, http.StatusBadRequest, status(t, err))

	// Embedded credentials in OPDS URL rejected.
	_, err = p.OPDS(context.Background(), OPDSRequest{URL: "http://user:pass@127.0.0.1:8080/opds"})
	assert.Equal(t, http.StatusBadRequest, status(t, err))

	// Custom Accept-Encoding header is stripped so net/http transparently decompresses gzip before SanitizeXML.
	resp, err := p.OPDS(context.Background(), OPDSRequest{URL: srv.URL, Headers: `{"Accept-Encoding":"gzip","X-Test":"1"}`})
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, `<feed><title>A &amp; B</title></feed>`, string(body))

	// BookOrbit reuses baseURL() rejecting userinfo, query, and fragment.
	for _, bad := range []string{
		"https://user:pw@bo.example.com",
		"https://bo.example.com/?a=1",
		"https://bo.example.com/#frag",
	} {
		_, err := p.BookOrbit(context.Background(), bad, "/users/auth", "GET", nil, nil)
		assert.Equal(t, http.StatusBadRequest, status(t, err), bad)
	}

	// Hardcover wraps response in cancelBody and maps timeout to 504.
	hc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{}}`)
	}))
	defer hc.Close()
	p.HardcoverEndpoint = hc.URL
	resp, err = p.Hardcover(context.Background(), "Bearer tok", map[string]any{"query": "{}"})
	require.NoError(t, err)
	_, isCancel := resp.Body.(*cancelBody)
	assert.True(t, isCancel, "Hardcover response body must cancel timeout context on Close")
	resp.Body.Close()
}

func TestTrustedHostsPortScoping(t *testing.T) {
	srvAllowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srvAllowed.Close()
	srvOther := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srvOther.Close()

	uAllowed, _ := url.Parse(srvAllowed.URL)
	p := NewForTest(false, []string{uAllowed.Host})

	resp, err := p.do(context.Background(), http.MethodGet, srvAllowed.URL, http.Header{}, nil)
	require.NoError(t, err)
	resp.Body.Close()

	_, err = p.do(context.Background(), http.MethodGet, srvOther.URL, http.Header{}, nil)
	assert.True(t, errors.Is(err, Blocked), "host:port entry must not permit a different port on loopback")
}

func TestSearchSourceAndFetchHardening(t *testing.T) {
	// Cross-origin redirect drops credentials; idle timeout & size limit work; https->http downgrade is refused.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("X-Upstream-Authorization"))
		assert.Empty(t, r.Header.Get("Cookie"))
		assert.Empty(t, r.Header.Get("X-Custom-Secret"))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "sid=evil")
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid"`)
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"expired"}`)
	}))
	defer target.Close()

	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/api/v1/books", http.StatusFound)
	}))
	defer redir.Close()

	p := NewForTest(false, []string{"127.0.0.1"})
	hdrs := map[string]string{
		"Authorization":            "Bearer ext-secret",
		"X-Upstream-Authorization": "Bearer up-secret",
		"Cookie":                   "a=b",
		"X-Custom-Secret":          "123",
	}
	resp, err := p.SearchSource(context.Background(), SearchSourceRequest{
		ServerURL: redir.URL,
		Path:      "/api/v1/books?q=test",
		Method:    "GET",
		Headers:   &hdrs,
	})
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.Status)
	assert.Equal(t, "401", resp.Header.Get("X-Proxy-Upstream-Status"))
	assert.Empty(t, resp.Header.Get("Set-Cookie"))
	assert.Empty(t, resp.Header.Get("Www-Authenticate"))
	assert.JSONEq(t, `{"error":"expired"}`, string(body))

	// Path validation rejects traversal, encoded slashes/dots, fragments, control chars, and unknown paths.
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/v1/books/../users"},
		{"GET", "/api/v1/books/%2e%2e/users"},
		{"GET", "/api/v1/books/abc%2ffile"},
		{"GET", "/api/v1/books/abc\\file"},
		{"GET", "/api/v1/books/."},
		{"GET", "/api/v1/books/abc#frag"},
		{"GET", "/api/v1/books/abc\x00"},
		{"POST", "/api/v1/books"},
		{"GET", "/api/v1/users"},
		{"GET", "/api/v1/books/abc/metadata"},
	} {
		_, err := p.SearchSource(context.Background(), SearchSourceRequest{
			ServerURL: redir.URL, Path: tc.path, Method: tc.method,
		})
		assert.Equal(t, http.StatusBadRequest, status(t, err), "%s %s", tc.method, tc.path)
	}

	// Credentialed https -> http downgrade redirect is forbidden.
	httpDest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "plain")
	}))
	defer httpDest.Close()
	httpsSrc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpDest.URL+"/file", http.StatusFound)
	}))
	defer httpsSrc.Close()
	tlsP := NewForTest(false, []string{"127.0.0.1"})
	tlsP.trusted = httpsSrc.Client()
	tlsP.trusted.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	_, err = tlsP.FetchBookStream(context.Background(), FetchRequest{
		URL:     httpsSrc.URL + "/book.epub",
		Headers: map[string]string{"Authorization": "Bearer secret"},
	})
	require.Error(t, err)
	assert.Equal(t, http.StatusBadGateway, status(t, err))

	// Idle read timeout triggers ErrUpstreamTimeout.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("part1"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(250 * time.Millisecond)
	}))
	defer slow.Close()
	p.IdleTimeout = 50 * time.Millisecond
	sResp, err := p.FetchBookStream(context.Background(), FetchRequest{URL: slow.URL + "/slow.txt?token=secret"})
	require.NoError(t, err)
	_, err = io.ReadAll(sResp.Body)
	sResp.Body.Close()
	assert.True(t, errors.Is(err, ErrUpstreamTimeout), "got %v", err)
	assert.Equal(t, slow.URL+"/slow.txt", sResp.FinalURL, "FinalURL must strip query")

	// Declared Content-Length exceeding MaxBytes fails immediately with 413.
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "0123456789ABCDEF")
	}))
	defer big.Close()
	p.IdleTimeout = time.Second
	_, err = p.FetchBookStream(context.Background(), FetchRequest{URL: big.URL + "/big.txt", MaxBytes: 8})
	assert.Equal(t, http.StatusRequestEntityTooLarge, status(t, err))

	// Chunked stream without Content-Length exceeding MaxBytes fails with ErrTooLarge during Read.
	chunkedBig := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			_, _ = w.Write([]byte("012345"))
			f.Flush()
			_, _ = w.Write([]byte("6789ABCDEF"))
			f.Flush()
		}
	}))
	defer chunkedBig.Close()
	bResp, err := p.FetchBookStream(context.Background(), FetchRequest{URL: chunkedBig.URL + "/big.txt", MaxBytes: 8})
	require.NoError(t, err)
	_, err = io.ReadAll(bResp.Body)
	bResp.Body.Close()
	assert.True(t, errors.Is(err, ErrTooLarge), "got %v", err)
}

func TestSafeMIMEAndStreamingSearchHeaders(t *testing.T) {
	p := NewForTest(false, []string{"127.0.0.1"})
	for _, ct := range []string{
		"application/x-ndjson; charset=utf-8",
		"application/ndjson",
		"text/event-stream",
		"application/vnd.comicbook+zip",
		"application/x-cbz",
		"text/markdown; charset=utf-8",
		"application/x-mobipocket-ebook",
		"application/vnd.amazon.ebook",
		"application/vnd.amazon.mobi8-ebook",
		"application/x-fictionbook+xml",
		"application/x-zip-compressed-fb2",
	} {
		out := isolate(http.Header{"Content-Type": {ct}})
		assert.Equal(t, ct, out.Get("Content-Type"), "safeMIME must preserve %s", ct)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.Header().Set("Content-Length", "999")
		fmt.Fprint(w, "{\"type\":\"start\"}\n")
	}))
	defer srv.Close()

	resp, err := p.SearchSource(context.Background(), SearchSourceRequest{
		ServerURL: srv.URL,
		Path:      "/api/v1/books?q=test&stream=1",
		Method:    "GET",
	})
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.True(t, resp.Stream)
	assert.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))
	assert.Equal(t, "no-store, no-transform", resp.Header.Get("Cache-Control"))
	assert.Empty(t, resp.Header.Get("Content-Length"))
}

func TestFetchBookStreamHeaderTimeoutAndStatusPropagation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow-headers.txt":
			time.Sleep(80 * time.Millisecond)
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "ok")
		case "/conflict":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprintf(w, `{"detail":"job already running at http://127.0.0.1:8080/internal?tok=abc and https://cdn.example.com/x?sig=secret"}`)
		case "/ratelimit":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"message":"daily quota exhausted"}`)
		case "/gone":
			w.WriteHeader(http.StatusGone)
		case "/unavailable":
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/unprocessable":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			fmt.Fprint(w, `{"detail":"archive encrypted"}`)
		case "/gateway-500":
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	p := NewForTest(false, []string{"127.0.0.1"})
	p.ImportHeaderTimeout = 30 * time.Millisecond
	_, err := p.FetchBookStream(context.Background(), FetchRequest{URL: srv.URL + "/slow-headers.txt"})
	assert.Equal(t, http.StatusGatewayTimeout, status(t, err))

	p.ImportHeaderTimeout = 300 * time.Millisecond
	okResp, err := p.FetchBookStream(context.Background(), FetchRequest{URL: srv.URL + "/slow-headers.txt"})
	require.NoError(t, err)
	okResp.Body.Close()

	_, err = p.FetchBookStream(context.Background(), FetchRequest{URL: srv.URL + "/conflict"})
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, ae.Status)
	assert.NotContains(t, ae.Detail, "127.0.0.1")
	assert.NotContains(t, ae.Detail, "tok=abc")
	assert.NotContains(t, ae.Detail, "sig=secret")
	assert.Contains(t, ae.Detail, "https://cdn.example.com/x")

	_, err = p.FetchBookStream(context.Background(), FetchRequest{URL: srv.URL + "/ratelimit"})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, ae.Status)
	assert.Equal(t, "45", ae.Header.Get("Retry-After"))
	assert.Equal(t, "daily quota exhausted", ae.Detail)

	for _, tc := range []struct {
		path   string
		status int
		code   string
	}{
		{"/gone", http.StatusGone, "gone"},
		{"/unavailable", http.StatusServiceUnavailable, "service-unavailable"},
		{"/unprocessable", http.StatusUnprocessableEntity, "upstream-unprocessable"},
		{"/gateway-500", http.StatusBadGateway, "upstream"},
	} {
		_, err := p.FetchBookStream(context.Background(), FetchRequest{URL: srv.URL + tc.path})
		ae, ok := apperr.As(err)
		require.True(t, ok)
		assert.Equal(t, tc.status, ae.Status, tc.path)
		assert.Equal(t, tc.code, ae.Code, tc.path)
	}
}

func TestSearchSourceExplorePathValidation(t *testing.T) {
	allowed := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/sources"},
		{http.MethodGet, "/api/v1/sources/"},
		{http.MethodGet, "/api/v1/me"},
		{http.MethodPost, "/api/v1/auth/logout"},
		{http.MethodGet, "/api/v1/works/wk_0123456789abcdef0123456789abcdef"},
		{http.MethodGet, "/api/v1/explore/catalog"},
		{http.MethodGet, "/api/v1/explore/sources/library/kinds"},
		{http.MethodGet, "/api/v1/explore/sources/leg_src.v1-beta/kinds?refresh=true"},
		{http.MethodPost, "/api/v1/explore/sources/library/action"},
		{http.MethodPost, "/api/v1/explore/sources/leg_src.v1-beta/action"},
		{http.MethodGet, "/api/v1/explore/books"},
		{http.MethodGet, "/api/v1/explore/books?sourceId=library&kindId=all&limit=20"},
	}
	for _, tc := range allowed {
		rawPath, rawQuery, hasQuery, ok := validSearchSourcePath(tc.method, tc.path)
		assert.True(t, ok, "expected allowed: %s %s", tc.method, tc.path)
		assert.NotEmpty(t, rawPath)
		if tc.path == "/api/v1/explore/books?sourceId=library&kindId=all&limit=20" {
			assert.True(t, hasQuery)
			assert.Equal(t, "sourceId=library&kindId=all&limit=20", rawQuery)
		}
	}

	rejected := []struct{ method, path string }{
		{http.MethodPost, "/api/v1/sources"},
		{http.MethodGet, "/api/v1/works/duplicates"},
		{http.MethodGet, "/api/v1/works/duplicates?limit=50"},
		{http.MethodPost, "/api/v1/works/merge"},
		{http.MethodDelete, "/api/v1/works/wk_0123456789abcdef0123456789abcdef"},
		{http.MethodPost, "/api/v1/works/wk_0123456789abcdef0123456789abcdef"},
		{http.MethodPut, "/api/v1/works/wk_0123456789abcdef0123456789abcdef"},
		{http.MethodPut, "/api/v1/works/wk_0123456789abcdef0123456789abcdef/primary"},
		{http.MethodGet, "/api/v1/works/wk_0123456789ABCDEF0123456789ABCDEF"},
		{http.MethodGet, "/api/v1/works/wk_short"},
		{http.MethodPost, "/api/v1/explore/catalog"},
		{http.MethodPost, "/api/v1/explore/books"},
		{http.MethodPost, "/api/v1/explore/sources/library/kinds"},
		{http.MethodGet, "/api/v1/explore/sources/library/action"},
		{http.MethodDelete, "/api/v1/explore/sources/library/action"},
		{http.MethodGet, "/api/v1/explore/sources/./kinds"},
		{http.MethodGet, "/api/v1/explore/sources/../kinds"},
		{http.MethodGet, "/api/v1/explore/sources/%2e/kinds"},
		{http.MethodGet, "/api/v1/explore/sources/%2e%2e/kinds"},
		{http.MethodGet, "/api/v1/explore/sources/a%2fb/kinds"},
		{http.MethodGet, "/api/v1/explore/sources//kinds"},
		{http.MethodGet, "/api/v1/explore/sources/a/b/kinds"},
		{http.MethodPost, "/api/v1/explore/sources/./action"},
		{http.MethodPost, "/api/v1/explore/sources/../action"},
		{http.MethodPost, "/api/v1/explore/sources/%2e%2e/action"},
		{http.MethodPost, "/api/v1/explore/sources/a%2fb/action"},
		{http.MethodGet, "/api/v1/explore/catalog/../users"},
		{http.MethodGet, "/api/v1/explore/books#frag"},
		{http.MethodGet, "/api/v1/explore/books\\bad"},
		{http.MethodGet, "/api/v1/explore/sources/bad\x00/kinds"},
		{http.MethodGet, "/api/v1/explore/unknown"},
	}
	p := New(false, []string{"127.0.0.1"})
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

func TestProxyHardeningWave1Regressions(t *testing.T) {
	// SRV-PROXY-006/007/008/009 checks.
	var seenHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeaders = r.Header.Clone()
		switch r.URL.Path {
		case "/xml-feed":
			w.Header().Set("Content-Type", "application/atom+xml")
			fmt.Fprint(w, `<feed><title>A & B</title></feed>`)
		case "/kosync/users/auth":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<script>alert(1)</script>`)
		case "/grimmory/api/v1/version":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html>evil</html>`)
		case "/book.epub":
			w.Header().Set("Content-Type", "application/epub+zip")
			fmt.Fprint(w, "PK")
		}
	}))
	defer srv.Close()

	p := NewForTest(false, []string{"127.0.0.1"})

	// SRV-PROXY-008: XML feed with stream=true still runs SanitizeXML.
	resp, err := p.OPDS(context.Background(), OPDSRequest{
		URL:     srv.URL + "/xml-feed",
		Stream:  "true",
		Headers: `{"X-Forwarded-For":"1.2.3.4","Forwarded":"for=1.2.3.4","X-Real-IP":"1.2.3.4","Cookie":"c=1","Proxy-Authorization":"Basic x","X-Custom":"ok"}`,
	})
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, `<feed><title>A &amp; B</title></feed>`, string(body))
	assert.Empty(t, seenHeaders.Get("X-Forwarded-For"))
	assert.Empty(t, seenHeaders.Get("Forwarded"))
	assert.Empty(t, seenHeaders.Get("X-Real-Ip"))
	assert.Empty(t, seenHeaders.Get("Cookie"))
	assert.Empty(t, seenHeaders.Get("Proxy-Authorization"))
	assert.Equal(t, "ok", seenHeaders.Get("X-Custom"))

	// SRV-PROXY-009: Kosync & Grimmory neutralize text/html via isolate().
	kResp, err := p.Kosync(context.Background(), srv.URL+"/kosync", "/users/auth", "GET", nil, nil)
	require.NoError(t, err)
	kResp.Body.Close()
	assert.Equal(t, "application/octet-stream", kResp.Header.Get("Content-Type"))
	assert.Equal(t, "nosniff", kResp.Header.Get("X-Content-Type-Options"))
	assert.Contains(t, kResp.Header.Get("Content-Security-Policy"), "sandbox")

	gResp, err := p.Grimmory(context.Background(), srv.URL+"/grimmory", "/api/v1/version", "GET", nil, nil)
	require.NoError(t, err)
	gResp.Body.Close()
	assert.Equal(t, "application/octet-stream", gResp.Header.Get("Content-Type"))
	assert.Equal(t, "nosniff", gResp.Header.Get("X-Content-Type-Options"))
	assert.Contains(t, gResp.Header.Get("Content-Security-Policy"), "sandbox")

	// SRV-PROXY-007: X-Upstream-Authorization converts to Authorization, deletes X-Upstream-Authorization,
	// and rejects matching caller's own SRV bearer token with 400.
	ctxWithToken := WithCallerToken(context.Background(), "srv-secret-jwt")
	_, err = p.FetchBookStream(ctxWithToken, FetchRequest{
		URL:     srv.URL + "/book.epub",
		Headers: map[string]string{"X-Upstream-Authorization": "Bearer srv-secret-jwt"},
	})
	assert.Equal(t, http.StatusBadRequest, status(t, err))

	fResp, err := p.FetchBookStream(ctxWithToken, FetchRequest{
		URL: srv.URL + "/book.epub",
		Headers: map[string]string{
			"X-Upstream-Authorization": "Bearer upstream-only",
			"X-Forwarded-For":          "9.9.9.9",
			"Cookie":                   "leak=1",
		},
	})
	require.NoError(t, err)
	fResp.Body.Close()
	assert.Equal(t, "Bearer upstream-only", seenHeaders.Get("Authorization"))
	assert.Empty(t, seenHeaders.Get("X-Upstream-Authorization"))
	assert.Empty(t, seenHeaders.Get("X-Forwarded-For"))
	assert.Empty(t, seenHeaders.Get("Cookie"))
}
