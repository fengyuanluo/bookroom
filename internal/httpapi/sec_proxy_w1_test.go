package httpapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fengyuanluo/bookroom-sdk/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/config"
	"bookroom/internal/proxy"
)

func TestServeWebRejectsDotfilesAndSymlinkEscapes(t *testing.T) {
	webDir := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	require.NoError(t, os.WriteFile(outsideFile, []byte("OUTSIDE-SECRET"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(webDir, ".env"), []byte("JWT_SECRET=leak"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(webDir, ".git"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(webDir, ".git", "config"), []byte("[core]"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<html>app</html>"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(webDir, "ok.txt"), []byte("OK"), 0o600))
	require.NoError(t, os.Symlink(outsideFile, filepath.Join(webDir, "escape.txt")))
	require.NoError(t, os.Symlink(filepath.Join(webDir, ".env"), filepath.Join(webDir, "dotlink.txt")))

	e := newEnv(t)
	e.deps.Cfg.WebDir = webDir
	base := newServer(t, e)

	for _, bad := range []string{"/.env", "/.git/config", "/%2eenv", "/escape.txt", "/dotlink.txt"} {
		resp, err := http.Get(base + bad)
		require.NoError(t, err)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, "path %s leaked: %s", bad, string(body))
	}

	resp, err := http.Get(base + "/ok.txt")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "OK", string(body))
}

func TestAuthBeforeBodyValidation413And405(t *testing.T) {
	e := newEnv(t)

	// SRV-HTTP-002: unauthenticated invalid/large body fails with 401 before validator parses body.
	resp := e.call("POST", "/api/v1/books/import", "", "{not-valid-json")
	e.expect(resp, http.StatusUnauthorized, nil)

	// SRV-HTTP-011: HandleMethodNotAllowed returns 405 instead of 400 or 404.
	for _, tc := range []struct{ method, path string }{
		{http.MethodDelete, "/api/v1/books"},
		{http.MethodPut, "/healthz"},
	} {
		r := e.call(tc.method, tc.path, e.admin, nil)
		e.expect(r, http.StatusMethodNotAllowed, nil)
	}

	// SRV-HTTP-004 / SRV-HTTP-017: >32MiB JSON body returns 413 Problem on /api/v1/* and 413 on /api/sync/replicas & /api/search-source/proxy.
	huge := `{"url":"https://example.com/a.epub","pad":"` + strings.Repeat("a", 33<<20) + `"}`
	var prob api.Problem
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, huge), http.StatusRequestEntityTooLarge, &prob)
	assert.Equal(t, "/problems/too-large", prob.Type)

	e.expect(e.call("POST", "/api/search-source/proxy", e.admin, huge), http.StatusRequestEntityTooLarge, nil)
	e.expect(e.call("POST", "/api/sync/replicas", e.admin, huge), http.StatusRequestEntityTooLarge, nil)
}

func TestImmediateAccessTokenRevocationAndLogRedaction(t *testing.T) {
	e := newEnv(t)

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	e.deps.Log = slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	base := newServer(t, e)

	// Login two sessions as admin.
	login := func() (string, string) {
		var tp struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
		}
		e.expect(e.call("POST", base+"/api/v1/auth/login", "", map[string]string{"username": "admin", "password": "adminpass"}), 200, &tp)
		return tp.AccessToken, tp.RefreshToken
	}

	at1, rt1 := login()
	at2, _ := login()

	// SEC-002: query secrets must be redacted in sloggin output.
	e.expect(e.call("GET", base+"/api/v1/me?access_token="+at1+"&auth=Basic+c2VjcmV0&headers=%7B%22Cookie%22%3A%22x%22%7D&refresh_token="+rt1, at1, nil), 200, nil)
	logMu.Lock()
	logged := logBuf.String()
	logMu.Unlock()
	assert.NotContains(t, logged, at1)
	assert.NotContains(t, logged, rt1)
	assert.NotContains(t, logged, "c2VjcmV0")
	assert.Contains(t, logged, "[REDACTED]")

	// SRV-HTTP-003: single Logout without Authorization header still revokes paired access token immediately.
	e.expect(e.call("POST", base+"/api/v1/auth/logout", "", map[string]string{"refreshToken": rt1}), 204, nil)
	e.expect(e.call("GET", base+"/api/v1/me", at1, nil), 401, nil)
	// Second session still valid.
	e.expect(e.call("GET", base+"/api/v1/me", at2, nil), 200, nil)

	// Password change bumps token_version, revoking at2 immediately.
	e.expect(e.call("PUT", base+"/api/v1/me/password", at2, map[string]string{
		"currentPassword": "adminpass",
		"newPassword":     "newadminpass123",
	}), 204, nil)
	e.expect(e.call("GET", base+"/api/v1/users", at2, nil), 401, nil)

	// Re-login with new password succeeds, and GoTrue /auth/v1/logout bumps token_version too.
	var tp3 struct {
		AccessToken string `json:"accessToken"`
	}
	e.expect(e.call("POST", base+"/api/v1/auth/login", "", map[string]string{"username": "admin", "password": "newadminpass123"}), 200, &tp3)
	e.expect(e.call("POST", base+"/auth/v1/logout?scope=global", tp3.AccessToken, nil), 204, nil)
	e.expect(e.call("GET", base+"/api/v1/me", tp3.AccessToken, nil), 401, nil)
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestRateLimitingAndOPDSBasicDeviceUsernameCheck(t *testing.T) {
	e := newEnv(t)

	// SRV-HTTP-009: OPDS Basic device key requires matching username.
	var dev struct{ Key string }
	e.expect(e.call("POST", "/api/v1/devices", e.admin, map[string]string{"name": "Reader"}), 201, &dev)
	assert.GreaterOrEqual(t, len(dev.Key), 34)

	reqMismatch, _ := http.NewRequest("GET", e.srv.URL+"/opds", nil)
	reqMismatch.SetBasicAuth("someone-else", dev.Key)
	respMismatch, err := http.DefaultClient.Do(reqMismatch)
	require.NoError(t, err)
	e.expect(respMismatch, 401, nil)

	reqMatch, _ := http.NewRequest("GET", e.srv.URL+"/opds", nil)
	reqMatch.SetBasicAuth("admin", dev.Key)
	respMatch, err := http.DefaultClient.Do(reqMatch)
	require.NoError(t, err)
	e.expect(respMatch, 200, nil)

	// SEC-004: login brute-force triggers 429 with Retry-After.
	var got429 bool
	for i := 0; i < 15; i++ {
		r := e.call("POST", "/api/v1/auth/login", "", map[string]string{"username": "admin", "password": "wrong"})
		if r.StatusCode == http.StatusTooManyRequests {
			assert.NotEmpty(t, r.Header.Get("Retry-After"))
			r.Body.Close()
			got429 = true
			break
		}
		r.Body.Close()
	}
	assert.True(t, got429, "login endpoint must rate-limit repeated attempts")

	// SRV-SYNC-009: /kosync/users/auth brute-force triggers 429.
	var gotKosync429 bool
	for i := 0; i < 20; i++ {
		r := e.call("GET", "/kosync/users/auth", "", nil, "x-auth-user", "admin", "x-auth-key", "00000000000000000000000000000000")
		if r.StatusCode == http.StatusTooManyRequests {
			assert.NotEmpty(t, r.Header.Get("Retry-After"))
			r.Body.Close()
			gotKosync429 = true
			break
		}
		r.Body.Close()
	}
	assert.True(t, gotKosync429, "kosync auth endpoint must rate-limit repeated attempts")
}

func TestUpstreamAuthTokenLeakGuardAndExploreHardening(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})

	// SRV-PROXY-007: caller's own SRV bearer token in X-Upstream-Authorization is rejected with 400.
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":     upstream.URL + "/book.epub",
		"headers": map[string]string{"X-Upstream-Authorization": "Bearer " + e.admin},
	}), 400, nil)

	e.expect(e.call("GET", "/api/opds/proxy?url="+url.QueryEscape(upstream.URL+"/feed"), e.admin, nil,
		"X-Upstream-Authorization", "Bearer "+e.admin), 400, nil)

	e.expect(e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": upstream.URL,
		"path":      "/api/v1/sources",
		"method":    "GET",
		"headers":   map[string]string{"X-Upstream-Authorization": "Bearer " + e.admin},
	}), 400, nil)

	e.expect(e.call("POST", "/api/hardcover/graphql", e.admin, map[string]any{"query": "{}"},
		"X-Upstream-Authorization", "Bearer "+e.admin), 400, nil)

	// SRV-HTTP-008 / 012: GetExploreKinds honors refresh, RunExploreAction rejects oversized maps and clears unsupported values.
	rNoRef := e.call("GET", "/api/v1/explore/sources/library/kinds", e.admin, nil)
	assert.Equal(t, "no-cache", rNoRef.Header.Get("Cache-Control"))
	e.expect(rNoRef, 200, nil)

	rRef := e.call("GET", "/api/v1/explore/sources/library/kinds?refresh=true", e.admin, nil)
	assert.Equal(t, "no-store", rRef.Header.Get("Cache-Control"))
	e.expect(rRef, 200, nil)

	var act api.ExploreActionResponse
	e.expect(e.call("POST", "/api/v1/explore/sources/library/action", e.admin, map[string]any{
		"kindId": "all",
		"values": map[string]string{"unsupported": "val"},
	}), 200, &act)
	assert.Nil(t, act.Values)
}

func TestPlanAPlusRecommendedSourcesAndDelegatedToken(t *testing.T) {
	e := newEnv(t)

	// Empty by default.
	var emptyList api.RecommendedSearchSourceList
	e.expect(e.call("GET", "/api/v1/search-sources/recommendations", e.admin, nil), 200, &emptyList)
	assert.Empty(t, emptyList.Items)
	e.expect(e.call("POST", "/api/v1/search-sources/bookroom-search/token", e.admin, nil), 404, nil)

	// Configure Plan A+ recommended sources + dedicated delegated secret.
	const delegatedSecret = "brs-delegated-secret-999999"
	enabledTrue := true
	e.deps.Cfg.DelegatedSearchSecret = delegatedSecret
	e.deps.Cfg.DelegatedSearchTTL = 10 * time.Minute
	e.deps.Cfg.RecommendedSearchSources = []config.RecommendedSearchSource{
		{
			ID:                      "bookroom-search",
			Name:                    "BookRoom Search",
			URL:                     "https://bs.example.com",
			AuthMode:                "delegated",
			DelegatedTokenAvailable: true,
			EnabledByDefault:        &enabledTrue,
		},
		{
			ID:                      "public-community",
			Name:                    "Public Community",
			URL:                     "https://comm.example.com",
			AuthMode:                "public",
			DelegatedTokenAvailable: false,
			EnabledByDefault:        &enabledTrue,
		},
	}
	base := newServer(t, e)

	// Recommendations endpoint requires auth.
	e.expect(e.call("GET", base+"/api/v1/search-sources/recommendations", "", nil), 401, nil)

	var recList api.RecommendedSearchSourceList
	e.expect(e.call("GET", base+"/api/v1/search-sources/recommendations", e.admin, nil), 200, &recList)
	require.Len(t, recList.Items, 2)
	assert.Equal(t, "bookroom-search", recList.Items[0].Id)
	assert.Equal(t, api.Delegated, recList.Items[0].AuthMode)
	assert.True(t, recList.Items[0].DelegatedTokenAvailable)
	assert.False(t, recList.Items[1].DelegatedTokenAvailable)

	// Public source cannot mint a delegated token -> 409 Conflict.
	e.expect(e.call("POST", base+"/api/v1/search-sources/public-community/token", e.admin, nil), 409, nil)

	// Delegated source mints a short-lived JWT verifiable by bookroom-sdk/provider.
	raw := e.expect(e.call("POST", base+"/api/v1/search-sources/bookroom-search/token", e.admin, nil), 200, nil)
	var tokResp api.DelegatedSearchTokenResponse
	require.NoError(t, json.Unmarshal(raw, &tokResp))
	assert.Equal(t, "Bearer", tokResp.TokenType)
	assert.True(t, tokResp.ExpiresAt.After(time.Now()))

	claims, err := provider.VerifyDelegatedSearchToken([]byte(delegatedSecret), tokResp.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, provider.DelegatedIssuer, claims.Issuer)
	assert.Equal(t, provider.DelegatedAudience, claims.Audience)
	assert.Equal(t, provider.DelegatedScope, claims.Scope)
	assert.NotEmpty(t, claims.Subject)

	// Delegated search token MUST NOT be accepted as a BookRoom SRV login token!
	e.expect(e.call("GET", base+"/api/v1/me", tokResp.AccessToken, nil), 401, nil)
}
