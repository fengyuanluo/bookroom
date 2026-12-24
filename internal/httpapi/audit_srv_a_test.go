package httpapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexedwards/argon2id"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/auth"
	"bookroom/internal/config"
	"bookroom/internal/kosync"
	"bookroom/internal/legado"
	"bookroom/internal/library"
	"bookroom/internal/opds"
	"bookroom/internal/readest"
	"bookroom/internal/scrape"
	"bookroom/internal/stats"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func auditNewServer(t *testing.T, mutateCfg func(*config.Config)) (*Server, http.Handler, *store.Store, *auth.Service) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		DataDir:       dir,
		JWTSecret:     strings.Repeat("j", 40),
		StorageSecret: strings.Repeat("s", 40),
		AccessTTL:     time.Hour,
		RefreshTTL:    time.Hour,
		MaxUpload:     64 << 20,
	}
	if mutateCfg != nil {
		mutateCfg(cfg)
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "s.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	lib, err := library.New(st, dir, cfg.MaxUpload, false)
	require.NoError(t, err)
	storage, err := readest.NewStorage(st, lib, dir, cfg.StorageSecret)
	require.NoError(t, err)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	authSvc := auth.New(st, cfg.JWTSecret, cfg.AccessTTL, cfg.RefreshTTL, nil)
	t.Cleanup(func() { authSvc.Close() })
	sc := scrape.New(st, lib, time.Second, log)
	srv, err := New(Deps{
		Cfg: cfg, Store: st, Auth: authSvc, Lib: lib,
		Sync: readest.NewSync(st), Storage: storage, Replicas: readest.NewReplicas(st),
		Vocabulary: readest.NewVocabulary(st), Kosync: kosync.New(st),
		OPDS: &opds.Catalog{Lib: lib}, Stats: stats.New(st), Scrape: sc,
		Legado: legado.NewRepo(st, nil), Log: log, Version: "test",
	})
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
	return srv, srv.Handler(), st, authSvc
}

func auditFastArgon(t *testing.T) {
	t.Helper()
	prev := auth.HashParams
	auth.HashParams = &argon2id.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	t.Cleanup(func() { auth.HashParams = prev })
}

func TestAuditSrvA_S1_01_TrustedProxiesTrimmedForGin(t *testing.T) {
	auditFastArgon(t)
	_, h, _, _ := auditNewServer(t, func(cfg *config.Config) {
		cfg.TrustedProxies = []string{"127.0.0.1", " 10.0.0.1"}
	})
	got429Proxy := 0
	for i := 1; i <= 12; i++ {
		body := fmt.Sprintf(`{"username":"p-%d","password":"wrongpassword"}`, i)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "10.0.0.1:1234"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.18.1.%d", i))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			got429Proxy++
		}
	}
	assert.Zero(t, got429Proxy, "distinct clients behind trimmed trusted proxy 10.0.0.1 must not collapse into one bucket")
}

func TestAuditSrvA_S1_02_ReserveTwoAndPolicyValidation(t *testing.T) {
	prev := auth.HashParams
	auth.HashParams = &argon2id.Params{Memory: 32 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	t.Cleanup(func() { auth.HashParams = prev })

	_, h, _, authSvc := auditNewServer(t, nil)
	ctx := context.Background()
	u, err := authSvc.CreateUser(ctx, "alice", "correctpass123", "", false)
	require.NoError(t, err)
	tok, err := authSvc.Login(ctx, u.Username, "correctpass123")
	require.NoError(t, err)

	// 1. Concurrent wrong currentPassword on ChangePassword capped at 6.
	const n = 16
	codes := make([]int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			body := fmt.Sprintf(`{"currentPassword":"wrong-%d","newPassword":"newpassword123"}`, idx)
			req := httptest.NewRequest(http.MethodPut, "/api/v1/me/password", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tok.Access)
			req.RemoteAddr = "198.51.100.5:4321"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			codes[idx] = rec.Code
		}(i)
	}
	close(start)
	wg.Wait()
	non429 := 0
	for _, c := range codes {
		if c != http.StatusTooManyRequests {
			non429++
		}
	}
	assert.LessOrEqual(t, non429, 6, "codes=%v", codes)

	// 2. Policy error (short newPassword) does not consume quota.
	u2, err := authSvc.CreateUser(ctx, "carol", "correctpass123", "", false)
	require.NoError(t, err)
	tok2, err := authSvc.Login(ctx, u2.Username, "correctpass123")
	require.NoError(t, err)
	for i := range 8 {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/me/password",
			strings.NewReader(`{"currentPassword":"correctpass123","newPassword":"short"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok2.Access)
		req.RemoteAddr = "198.51.100.7:4321"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "attempt %d", i+1)
	}
}

func TestAuditSrvA_S1_04_E1_06_SameOriginAndPreflight(t *testing.T) {
	srv, h, _, _ := auditNewServer(t, func(cfg *config.Config) {
		cfg.PublicURL = "https://books.example.com"
		cfg.TrustedProxies = []string{"127.0.0.1"}
	})
	gin.SetMode(gin.ReleaseMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	req := httptest.NewRequest(http.MethodPost, "http://books.example.com/api/v1/auth/login", nil)
	req.Host = "books.example.com"
	req.RemoteAddr = "127.0.0.1:443"
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Origin", "http://books.example.com")
	req.TLS = nil
	c.Request = req

	assert.False(t, srv.isSameOriginRequest(c, "http://books.example.com"))
	assert.True(t, srv.isSameOriginRequest(c, "https://books.example.com"))

	// Host spoofing cannot override configured PublicURL.
	req.Host = "evil.example"
	assert.False(t, srv.isSameOriginRequest(c, "http://evil.example"))

	// Same-origin OPTIONS preflight returns 204 instead of 403.
	preReq := httptest.NewRequest(http.MethodOptions, "https://books.example.com/api/v1/books", nil)
	preReq.Host = "books.example.com"
	preReq.Header.Set("Origin", "https://books.example.com")
	preReq.Header.Set("Access-Control-Request-Method", "POST")
	preRec := httptest.NewRecorder()
	h.ServeHTTP(preRec, preReq)
	assert.Equal(t, http.StatusNoContent, preRec.Code)

	// Without PublicURL, trusted proxy X-Forwarded-Proto: https still rejects http:// downgrade.
	srv2, _, _, _ := auditNewServer(t, func(cfg *config.Config) {
		cfg.TrustedProxies = []string{"127.0.0.1"}
	})
	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	req2 := httptest.NewRequest(http.MethodPost, "http://books.example.com/api/v1/auth/login", nil)
	req2.Host = "books.example.com"
	req2.RemoteAddr = "127.0.0.1:443"
	req2.Header.Set("X-Forwarded-Proto", "https, http")
	req2.TLS = nil
	c2.Request = req2
	assert.False(t, srv2.isSameOriginRequest(c2, "http://books.example.com"))
	assert.True(t, srv2.isSameOriginRequest(c2, "https://books.example.com"))
	req2.TLS = &tls.ConnectionState{}
	assert.False(t, srv2.isSameOriginRequest(c2, "http://books.example.com"))
}

type auditQueryCountDriver struct{}
type auditQueryCountConn struct{ hits *atomic.Int64 }

func (auditQueryCountDriver) Open(string) (driver.Conn, error)     { return &auditQueryCountConn{}, nil }
func (c *auditQueryCountConn) Prepare(string) (driver.Stmt, error) { return nil, io.EOF }
func (c *auditQueryCountConn) Close() error                        { return nil }
func (c *auditQueryCountConn) Begin() (driver.Tx, error)           { return nil, io.EOF }
func (c *auditQueryCountConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.hits.Add(1)
	return nil, sql.ErrNoRows
}

type auditQueryCountConnector struct{ hits atomic.Int64 }

func (c *auditQueryCountConnector) Connect(context.Context) (driver.Conn, error) {
	return &auditQueryCountConn{hits: &c.hits}, nil
}
func (c *auditQueryCountConnector) Driver() driver.Driver { return auditQueryCountDriver{} }

func TestAuditSrvA_S1_05_StorageGrantVerifiesHMACBeforeDB(t *testing.T) {
	srv, h, _, _ := auditNewServer(t, nil)
	conn := &auditQueryCountConnector{}
	rdb := sql.OpenDB(conn)
	defer rdb.Close()
	fakeAuth := auth.New(&store.Store{R: rdb, Q: db.New(rdb)}, strings.Repeat("j", 40), time.Hour, time.Hour, nil)
	defer fakeAuth.Close()
	srv.Auth = fakeAuth

	before := conn.hits.Load()
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"probe-nonexistent-user"}`))
	forged := "eyJhbGciOiJIUzI1NiJ9." + payload + ".invalidsig"
	req := httptest.NewRequest(http.MethodGet, "/api/storage/objects/"+forged, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, before, conn.hits.Load(), "forged storage grant must trigger 0 SQLite lookups before HMAC verification")
}

func TestAuditSrvA_S1_06_S1_07_S1_10_S1_12_S1_13_E1_04_S7_06_E1_07(t *testing.T) {
	auditFastArgon(t)
	srv, h, _, authSvc := auditNewServer(t, nil)
	ctx := context.Background()

	// S1-06: Logout rate-limited.
	got429 := 0
	for i := range 25 {
		body := fmt.Sprintf(`{"refreshToken":"tok-%d"}`, i)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.7:1111"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			got429++
		}
	}
	assert.Greater(t, got429, 0)

	// S1-07: kosyncKey mismatched user does not refund.
	u, err := authSvc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)
	_, key, err := authSvc.CreateDevice(ctx, u.ID, "Kobo")
	require.NoError(t, err)
	keyMD5 := auth.MD5Hex(key)
	ko429 := 0
	var lastKoRec *httptest.ResponseRecorder
	for i := range 35 {
		req := httptest.NewRequest(http.MethodGet, "/kosync/syncs/progress/doc1", nil)
		req.Header.Set("x-auth-key", keyMD5)
		req.Header.Set("x-auth-user", fmt.Sprintf("guess_%d", i))
		req.RemoteAddr = "198.51.100.8:2222"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		lastKoRec = rec
		if rec.Code == http.StatusTooManyRequests {
			ko429++
		}
	}
	assert.Greater(t, ko429, 0)
	// S1-13: /kosync/ receives Cache-Control: private, no-store.
	assert.Equal(t, "private, no-store", lastKoRec.Header().Get("Cache-Control"))

	// S1-13: first hop of multi-hop X-Forwarded-Proto.
	gin.SetMode(gin.TestMode)
	gcProto, _ := gin.CreateTestContext(httptest.NewRecorder())
	gcProto.Request = httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/auth/login", nil)
	gcProto.Request.Header.Set("X-Forwarded-Proto", "https, http")
	assert.True(t, srv.isSecureCookieRequest(gcProto))
	gcProto.Request.Header.Set("X-Forwarded-Proto", "http, https")
	assert.False(t, srv.isSecureCookieRequest(gcProto))

	// S1-10: sanitizeErrorDetail redacts bare IPv6 and folds netutil on 403.
	got403 := sanitizeErrorDetail("netutil: target address not allowed: prohibited ip: private fd00:abcd::1234", http.StatusForbidden)
	assert.NotContains(t, got403, "fd00:abcd::1234")
	assert.Equal(t, "target address not allowed", got403)
	gotBare := sanitizeErrorDetail("connect failed to fd00:abcd::1234 and ::ffff:100.100.100.200 at 12:34:56", http.StatusBadGateway)
	assert.NotContains(t, gotBare, "fd00:abcd::1234")
	assert.NotContains(t, gotBare, "100.100.100.200")
	assert.Contains(t, gotBare, "12:34:56")

	// S1-12: audio stream, Basic, x-auth-key, encoded/double-slash path, and recovery panic redaction.
	assert.Equal(t, "/api/v1/audio/stream/[REDACTED]", redactPath("/api/v1/audio/stream/tok123"))
	assert.Equal(t, "/api/storage//%6fbjects/[REDACTED]", redactPath("/api/storage//%6fbjects/shorttok"))
	redactedTxt := redactSensitiveText("GET /api/v1/audio/stream/secretTok Basic dXNlcjpwYXNz x-auth-key: deadbeef123")
	assert.NotContains(t, redactedTxt, "secretTok")
	assert.NotContains(t, redactedTxt, "dXNlcjpwYXNz")
	assert.NotContains(t, redactedTxt, "deadbeef123")

	var panicLogs bytes.Buffer
	panicSrv := &Server{Deps: Deps{Log: slog.New(slog.NewTextHandler(&panicLogs, nil))}}
	r := gin.New()
	r.Use(panicSrv.recovery)
	r.GET("/boom", func(c *gin.Context) { panic("Basic c2VjcmV0OnBhc3M= /api/v1/audio/stream/mySecretAudioTok") })
	wBoom := httptest.NewRecorder()
	r.ServeHTTP(wBoom, httptest.NewRequest(http.MethodGet, "/boom", nil))
	assert.Equal(t, http.StatusInternalServerError, wBoom.Code)
	assert.NotContains(t, panicLogs.String(), "c2VjcmV0OnBhc3M=")
	assert.NotContains(t, panicLogs.String(), "mySecretAudioTok")

	// E1-04: context.Canceled does not map to 500 or log ERROR.
	var cancelLogs bytes.Buffer
	cancelSrv := &Server{Deps: Deps{Log: slog.New(slog.NewTextHandler(&cancelLogs, nil))}}
	wCancel := httptest.NewRecorder()
	gcCancel, _ := gin.CreateTestContext(wCancel)
	gcCancel.Request = httptest.NewRequest(http.MethodPost, "/api/v1/discover/import", nil)
	cancelSrv.renderError(gcCancel, context.Canceled)
	assert.Equal(t, 499, wCancel.Code)
	assert.NotContains(t, cancelLogs.String(), "level=ERROR")

	// R2-S1-01: /api/v1/audio/stream/:token uses its own audioStreamSem, NOT preAuthSem.
	assert.False(t, isPreAuthRoute(http.MethodGet, "/api/v1/audio/stream/:token"))
	assert.False(t, isPreAuthRoute(http.MethodHead, "/api/v1/audio/stream/:token"))
	assert.True(t, isAudioStreamRoute(http.MethodGet, "/api/v1/audio/stream/:token"))
	assert.True(t, isAudioStreamRoute(http.MethodHead, "/api/v1/audio/stream/:token"))

	// E1-07: GET /api/v1/metadata/providers strips authEnvVars and configured for non-admin.
	adminU, err := authSvc.CreateUser(ctx, "adminuser", "password123", "", true)
	require.NoError(t, err)
	adminTok, err := authSvc.Login(ctx, adminU.Username, "password123")
	require.NoError(t, err)
	userTok, err := authSvc.Login(ctx, u.Username, "password123")
	require.NoError(t, err)

	reqAdmin := httptest.NewRequest(http.MethodGet, "/api/v1/metadata/providers", nil)
	reqAdmin.Header.Set("Authorization", "Bearer "+adminTok.Access)
	recAdmin := httptest.NewRecorder()
	h.ServeHTTP(recAdmin, reqAdmin)
	require.Equal(t, http.StatusOK, recAdmin.Code)
	var adminResp struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(recAdmin.Body.Bytes(), &adminResp))
	if len(adminResp.Items) > 0 {
		_, hasConfigured := adminResp.Items[0]["configured"]
		assert.True(t, hasConfigured, "admin should see configured field")
	}

	reqUser := httptest.NewRequest(http.MethodGet, "/api/v1/metadata/providers", nil)
	reqUser.Header.Set("Authorization", "Bearer "+userTok.Access)
	recUser := httptest.NewRecorder()
	h.ServeHTTP(recUser, reqUser)
	require.Equal(t, http.StatusOK, recUser.Code)
	var userResp struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(recUser.Body.Bytes(), &userResp))
	for _, it := range userResp.Items {
		_, hasEnv := it["authEnvVars"]
		_, hasConf := it["configured"]
		assert.False(t, hasEnv, "non-admin must not see authEnvVars")
		assert.False(t, hasConf, "non-admin must not see configured")
	}

	// S2-06: ListExploreBooks rejects pages beyond MaxListOffset.
	reqDeep := httptest.NewRequest(http.MethodGet, "/api/v1/explore/books?sourceId=library&limit=50&page=2002", nil)
	reqDeep.Header.Set("Authorization", "Bearer "+userTok.Access)
	recDeep := httptest.NewRecorder()
	h.ServeHTTP(recDeep, reqDeep)
	assert.Equal(t, http.StatusBadRequest, recDeep.Code)
}
