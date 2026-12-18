package httpapi

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/config"
)

// F-02: body tiers map credential endpoints to 16 KiB and keep sync/import ceilings.
func TestFix3BodyTiers(t *testing.T) {
	assert.True(t, isAuthTierRoute("POST", "/api/v1/auth/login"))
	assert.True(t, isAuthTierRoute("POST", "/auth/v1/token"))
	assert.True(t, isAuthTierRoute("PUT", "/api/v1/me/password"))
	assert.False(t, isAuthTierRoute("GET", "/api/v1/auth/login"))
	assert.True(t, isPreAuthRoute("POST", "/api/v1/auth/refresh"))
	assert.True(t, isSyncTierRoute("/api/sync"))
	assert.True(t, isImportTierRoute("POST", "/api/v1/legado/sources/import/preview"))
	assert.False(t, isImportTierRoute("GET", "/api/v1/legado/sources/import/preview"))
	s := &Server{Deps: Deps{Cfg: &config.Config{}}}
	assert.EqualValues(t, 16384, s.authBodyLimit())
	assert.EqualValues(t, 1048576, s.jsonBodyLimit())
	assert.EqualValues(t, 16777216, s.syncBodyLimit())
	assert.EqualValues(t, 33554432, s.importBodyLimit())
}

// F-02: the global body budget admits up to its limit and then refuses without queueing.
func TestFix3BodyBudget(t *testing.T) {
	b := newBodyBudget(100)
	got, ok := b.reserve(60)
	require.True(t, ok)
	assert.EqualValues(t, 60, got)
	_, ok = b.reserve(41)
	assert.False(t, ok, "over-budget reservation must be refused")
	b.release(60)
	got, ok = b.reserve(1000) // capped at the whole budget so one large request can proceed idle
	require.True(t, ok)
	assert.EqualValues(t, 100, got)
	b.release(got)
	assert.EqualValues(t, 0, b.used.Load())
}

// F-31: reserveTwo pre-consumes, so concurrent failures cannot bypass; success refunds.
func TestFix3LimiterReserveRefund(t *testing.T) {
	l := newAuthRateLimiter()
	defer l.Close()
	var refunds []func()
	for range 3 {
		_, refund, ok := l.reserveTwo("ip:1", 3, time.Hour, "acct:1", 3, time.Hour)
		require.True(t, ok)
		refunds = append(refunds, refund)
	}
	_, _, ok := l.reserveTwo("ip:1", 3, time.Hour, "acct:1", 3, time.Hour)
	assert.False(t, ok, "fourth concurrent attempt must be limited")
	refunds[0]()
	_, _, ok = l.reserveTwo("ip:1", 3, time.Hour, "acct:1", 3, time.Hour)
	assert.True(t, ok, "a refunded success frees a slot")
}

// F-02/F-31: keys are length-capped and churn cannot evict a penalized victim bucket.
func TestFix3LimiterKeyCapAndHotBucketSurvives(t *testing.T) {
	assert.LessOrEqual(t, len(normalizeLimiterKey("login:acct:"+strings.Repeat("x", 1<<20))), authLimiterMaxKeyLen)

	l := newAuthRateLimiter()
	defer l.Close()
	// Penalize the victim until its bucket is empty (hot).
	for range 6 {
		_, ok := l.allowTwo("victim-ip", 100, time.Hour, "victim-acct", 6, time.Hour)
		require.True(t, ok)
	}
	_, ok := l.allowTwo("victim-ip", 100, time.Hour, "victim-acct", 6, time.Hour)
	require.False(t, ok)
	// Churn far more fresh keys than the table holds.
	for i := range authLimiterMaxEntries * 2 {
		l.allowTwo(fmt.Sprintf("churn-ip-%d", i), 2, time.Hour, fmt.Sprintf("churn-acct-%d", i), 2, time.Hour)
	}
	assert.LessOrEqual(t, l.size(), authLimiterMaxEntries)
	_, ok = l.allowTwo("victim-ip", 100, time.Hour, "victim-acct", 6, time.Hour)
	assert.False(t, ok, "victim bucket must not be evicted/reset by churn")
}

// F-31: limiter stays correct under concurrency (run with -race).
func TestFix3LimiterConcurrent(t *testing.T) {
	l := newAuthRateLimiter()
	defer l.Close()
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range 200 {
				k := fmt.Sprintf("k-%d-%d", g, i%32)
				if _, refund, ok := l.reserveTwo("ip:"+k, 8, time.Second, "acct:"+k, 8, time.Second); ok {
					refund()
				}
				l.penalize("pen:"+k, 8, time.Second)
				l.checkTwo("ip:"+k, 8, time.Second, "acct:"+k, 8, time.Second)
			}
		}(g)
	}
	wg.Wait()
	assert.LessOrEqual(t, l.size(), authLimiterMaxEntries)
}

// F-28: signed tokens never reach the log via path, params, query, referer or error text.
func TestFix3LogRedaction(t *testing.T) {
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1MSIsImV4cCI6OTk5OTk5OTk5OX0.signaturepart123456"
	assert.Equal(t, "/api/storage/objects/[REDACTED]", redactPath("/api/storage/objects/"+jwt))
	assert.Equal(t, "/api/v1/books/0123456789abcdef0123456789abcdef/cover",
		redactPath("/api/v1/books/0123456789abcdef0123456789abcdef/cover"), "book hashes stay readable")
	assert.Equal(t, "access_token=[REDACTED]&limit=50&q=[REDACTED]",
		redactRawQuery("access_token="+jwt+"&limit=50&q=secret+search"))
	assert.NotContains(t, redactURL("https://x.example/api/storage/objects/"+jwt+"?token=abc"), jwt)
	assert.NotContains(t, redactSensitiveText("get /api/storage/objects/"+jwt+" failed: Bearer "+jwt), jwt)

	var buf bytes.Buffer
	log := slog.New(redactQueryHandler{next: slog.NewTextHandler(&buf, nil)})
	log.Info("request", slog.Group("request",
		slog.String("path", "/api/storage/objects/"+jwt),
		slog.String("query", "access_token="+jwt),
		slog.Any("params", map[string]string{"token": jwt, "hash": "abc"}),
		slog.String("referer", "https://x.example/api/storage/objects/"+jwt),
	))
	out := buf.String()
	assert.NotContains(t, out, jwt)
	assert.Contains(t, out, "[REDACTED]")
}

// F-51: error details are scrubbed at the single exit and capped.
func TestFix3SanitizeErrorDetail(t *testing.T) {
	leaky := "netutil: dial tcp 198.18.0.7:443: prohibited ip for https://source.example/book?token=sekret at /home/user/data/bookroom.db"
	got := sanitizeErrorDetail(leaky, http.StatusBadGateway)
	assert.NotContains(t, got, "198.18.0.7")
	assert.NotContains(t, got, "sekret")
	assert.NotContains(t, got, "/home/user")

	got = sanitizeErrorDetail("UNIQUE constraint failed: users.username (sqlite)", http.StatusConflict)
	assert.NotContains(t, got, "constraint")

	got = sanitizeErrorDetail("upstream returned HTTP 502 from https://cdn.example.com/a/b?sig=xyz", http.StatusBadGateway)
	assert.Contains(t, got, "https://cdn.example.com/[redacted]")
	assert.NotContains(t, got, "sig=xyz")

	got = sanitizeErrorDetail(strings.Repeat("x", 5000), http.StatusBadRequest)
	assert.LessOrEqual(t, len(got), maxErrorDetailBytes+len("… (truncated)"))

	assert.Equal(t, "rate_limited", string(problemCode(rateLimitedError(3))))
	assert.Equal(t, "validation_failed", string(problemCode(apperr.New(422, "invalid-request", "x"))))
	assert.True(t, problemRetryable(rateLimitedError(3)))
	assert.False(t, problemRetryable(apperr.NotFound("x")))
}

// F-49: CORS defaults to same-origin; explicit origins and "*" behave as configured.
func TestFix3CORS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(origins []string, origin, method string, called *bool) *httptest.ResponseRecorder {
		s := &Server{Deps: Deps{Cfg: &config.Config{CORSOrigins: origins}}}
		r := gin.New()
		r.Use(s.corsMiddleware)
		hit := func(c *gin.Context) {
			if called != nil {
				*called = true
			}
			c.String(200, "ok")
		}
		r.GET("/x", hit)
		r.POST("/x", hit)
		r.PUT("/x", hit)
		r.PATCH("/x", hit)
		r.DELETE("/x", hit)
		r.OPTIONS("/x", hit)
		req := httptest.NewRequest(method, "http://books.example/x", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if method == http.MethodOptions {
			req.Header.Set("Access-Control-Request-Method", "POST")
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	w := run(nil, "https://evil.example", "GET", nil)
	assert.Empty(t, w.Header().Get("Access-Control-Allow-Origin"), "no configured origins = no CORS")
	w = run(nil, "https://evil.example", "OPTIONS", nil)
	assert.Empty(t, w.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, http.StatusForbidden, w.Code)
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		called := false
		w = run(nil, "https://evil.example", method, &called)
		assert.Equal(t, http.StatusForbidden, w.Code, method)
		assert.False(t, called, "cross-origin unsafe %s must not execute handler", method)
	}
	// Same-origin POST works even when CORSOrigins is empty.
	called := false
	w = run(nil, "http://books.example", "POST", &called)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.True(t, called)

	w = run([]string{"https://app.example", "tauri://localhost"}, "https://app.example", "GET", nil)
	assert.Equal(t, "https://app.example", w.Header().Get("Access-Control-Allow-Origin"))
	w = run([]string{"tauri://localhost"}, "tauri://localhost", "OPTIONS", nil)
	assert.Equal(t, http.StatusNoContent, w.Code)
	assert.Equal(t, "tauri://localhost", w.Header().Get("Access-Control-Allow-Origin"))
	w = run([]string{"https://app.example"}, "https://evil.example", "GET", nil)
	assert.Empty(t, w.Header().Get("Access-Control-Allow-Origin"))
	w = run([]string{"*"}, "https://anything.example", "GET", nil)
	assert.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
}

// F-50: a registered route without a security entry fails startup; retired routes are allowlisted.
func TestFix3ValidateRouteSecurity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{security: map[string]openapi3.SecurityRequirements{
		"GET /known": {},
	}}
	r := gin.New()
	r.GET("/known", func(c *gin.Context) {})
	r.GET("/api/opds/proxy", func(c *gin.Context) {}) // retired allowlist
	require.NotPanics(t, func() { s.validateRouteSecurity(r) })

	r.GET("/drifted", func(c *gin.Context) {})
	require.Panics(t, func() { s.validateRouteSecurity(r) })
}

// F-53: gzip compresses textual bodies, ETag answers If-None-Match with 304, SSE passes through.
func TestFix3GzipAndETag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{Deps: Deps{Cfg: &config.Config{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	r := gin.New()
	r.Use(s.gzipMiddleware, s.etagMiddleware)
	r.GET("/openapi.json", func(c *gin.Context) {
		c.Data(200, "application/json", []byte(strings.Repeat(`{"a":1}`, 200)))
	})
	r.GET("/text", func(c *gin.Context) {
		c.Header("Content-Type", "application/json")
		c.String(200, strings.Repeat(`{"b":2}`, 100))
	})
	r.GET("/events", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		c.String(200, "data: hi\n\n")
	})

	req := httptest.NewRequest("GET", "/openapi.json", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, 200, w.Code)
	assert.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
	etag := w.Header().Get("ETag")
	require.NotEmpty(t, etag)
	zr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	require.NoError(t, err)
	plain, err := io.ReadAll(zr)
	require.NoError(t, err)
	assert.Len(t, plain, 1400)

	req = httptest.NewRequest("GET", "/openapi.json", nil)
	req.Header.Set("If-None-Match", etag)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotModified, w.Code)
	assert.Empty(t, w.Body.String())

	// WriteString must go through the gzip writer, not bypass it with a gzip header on raw bytes.
	req = httptest.NewRequest("GET", "/text", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
	zr, err = gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	require.NoError(t, err)
	plain, err = io.ReadAll(zr)
	require.NoError(t, err)
	assert.Len(t, plain, 700)

	req = httptest.NewRequest("GET", "/events", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Empty(t, w.Header().Get("Content-Encoding"), "SSE must not be gzipped")
	assert.Contains(t, w.Body.String(), "data: hi")
}

// F-02/F-52: a chunked upload larger than the global body budget must not fail mid-stream with
// 429; its reservation is capped at the import tier while the rest streams uncounted.
func TestFix3BudgetReaderCapsUploadReservation(t *testing.T) {
	b := newBodyBudget(64)
	payload := bytes.Repeat([]byte("x"), 200)
	r := &budgetReader{
		rc:       io.NopCloser(bytes.NewReader(payload)),
		budget:   b,
		charged:  &atomic.Int64{},
		exceeded: &atomic.Bool{},
		capTotal: 16,
	}
	body, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Len(t, body, 200)
	assert.EqualValues(t, 16, r.charged.Load(), "reservation capped at the upload tier")
	assert.False(t, r.exceeded.Load())
	b.release(r.charged.Load())
	assert.EqualValues(t, 0, b.used.Load())
}

// F-02: lazy body-budget initialization on a struct-literal Server must be race-free.
func TestFix3GetBodyBudgetConcurrentInit(t *testing.T) {
	s := &Server{}
	var wg sync.WaitGroup
	got := make([]*bodyBudget, 32)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i] = s.getBodyBudget()
		}(i)
	}
	wg.Wait()
	require.NotNil(t, got[0])
	for _, b := range got {
		assert.Same(t, got[0], b)
	}
}

// F-02/F-52: a chunked (unknown Content-Length) upload larger than the global body budget must
// stream through limitBody without a mid-stream 429; only the import tier is reserved.
func TestFix3ChunkedUploadBeyondGlobalBudgetStreams(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{Deps: Deps{Cfg: &config.Config{
		GlobalBodyBudgetBytes: 1024,
		BodyLimitImportBytes:  512,
		MaxUpload:             64 << 20,
	}}}
	r := gin.New()
	r.Use(s.limitBody)
	var got int
	r.POST("/api/v1/books", func(c *gin.Context) {
		b, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.String(http.StatusInternalServerError, err.Error())
			return
		}
		got = len(b)
		c.Status(http.StatusOK)
	})

	// Force ContentLength < 0 by wrapping the body reader (no known length).
	body := &unknownLengthReader{r: strings.NewReader(strings.Repeat("x", 4096))}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/books", body)
	req.ContentLength = -1
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 4096, got)
	assert.EqualValues(t, 0, s.getBodyBudget().used.Load(), "reservation released after the request")
}

type unknownLengthReader struct{ r io.Reader }

func (u *unknownLengthReader) Read(p []byte) (int, error) { return u.r.Read(p) }
