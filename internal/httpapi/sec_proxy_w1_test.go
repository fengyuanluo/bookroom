package httpapi_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
)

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

	// SRV-HTTP-004 / SRV-HTTP-017: >32MiB JSON body returns 413 Problem on /api/v1/* and 413 on /api/sync/replicas.
	huge := `{"url":"https://example.com/a.epub","pad":"` + strings.Repeat("a", 33<<20) + `"}`
	var prob api.Problem
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, huge), http.StatusRequestEntityTooLarge, &prob)
	assert.Equal(t, "/problems/too-large", prob.Type)

	e.expect(e.call("POST", "/api/sync/replicas", e.admin, huge), http.StatusRequestEntityTooLarge, nil)
}

func TestImmediateAccessTokenRevocationAndLogRedaction(t *testing.T) {
	e := newEnv(t)

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	e.deps.Log = slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	base := newServer(t, e)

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
	e.expect(e.call("GET", base+"/api/v1/me", at2, nil), 200, nil)

	// Password change bumps token_version, revoking at2 immediately.
	e.expect(e.call("PUT", base+"/api/v1/me/password", at2, map[string]string{
		"currentPassword": "adminpass",
		"newPassword":     "newadminpass123",
	}), 204, nil)
	e.expect(e.call("GET", base+"/api/v1/users", at2, nil), 401, nil)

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

	e := newEnv(t, envOptions{importFetcher: allowLoopbackImportFetcher()})

	// Caller's own BookRoom bearer token in X-Upstream-Authorization is rejected with 400.
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":     upstream.URL + "/book.epub",
		"headers": map[string]string{"X-Upstream-Authorization": "Bearer " + e.admin},
	}), 400, nil)

	// GetExploreKinds honors refresh, RunExploreAction clears unsupported values.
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
