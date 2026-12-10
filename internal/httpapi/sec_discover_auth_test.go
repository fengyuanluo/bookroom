package httpapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

// Regression tests for B7 (admin-only Legado management + manual import trust boundary)
// and CSRF invariant (Go API strictly rejects Cookie-only auth).
func TestLegadoAdminAuthAndTrustBoundaryAndCookieRejected(t *testing.T) {
	e := newEnv(t, envOptions{trustedHosts: []string{"bookroom-search:8080"}})

	// Create a non-admin regular user and log in as both admin and regular user.
	_, aliceTok := e.user("alice")

	// 1. Cookie-only request (no Authorization Bearer) MUST be rejected with 401 (zero CSRF).
	reqCookie, err := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/discover/catalog", nil)
	require.NoError(t, err)
	reqCookie.AddCookie(&http.Cookie{Name: "bookroom_access", Value: e.admin})
	respCookie, err := http.DefaultClient.Do(reqCookie)
	require.NoError(t, err)
	_ = respCookie.Body.Close()
	require.Equal(t, http.StatusUnauthorized, respCookie.StatusCode, "Go API must never accept Cookie auth")

	// 2. Regular user CAN access /api/v1/discover/catalog with Bearer token.
	e.expect(e.call(http.MethodGet, "/api/v1/discover/catalog", aliceTok, nil), http.StatusOK, nil)

	// 3. Regular user MUST receive 403 Forbidden on ALL /api/v1/legado/* management routes.
	adminRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/legado/sources", ""},
		{http.MethodGet, "/api/v1/legado/sources/export", ""},
		{http.MethodPost, "/api/v1/legado/sources", `{"bookSourceName":"Evil","bookSourceUrl":"http://bookroom-search:8080/c/uaa"}`},
		{http.MethodPost, "/api/v1/legado/sources/src_1/login-action", `{"infoMap":{},"action":"1+1"}`},
		{http.MethodGet, "/api/v1/legado/rule-subs", ""},
		{http.MethodPost, "/api/v1/legado/rule-subs", `{"name":"s","url":"https://example.com/sub.json"}`},
		{http.MethodGet, "/api/v1/legado/replace-rules", ""},
		{http.MethodPost, "/api/v1/legado/replace-rules", `{"name":"r","pattern":"a","replacement":"b","isEnabled":true}`},
	}
	for _, rt := range adminRoutes {
		var body any
		if rt.body != "" {
			body = rt.body
		}
		resp := e.call(rt.method, rt.path, aliceTok, body)
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusForbidden, resp.StatusCode, "non-admin must be forbidden on %s %s: %s", rt.method, rt.path, string(raw))
	}

	// 4. Even an admin manually importing a source targeting a trusted host MUST have isTrusted=false.
	// Only trusted RuleSub subscriptions can grant isTrusted=true.
	manualBody := `{"bookSourceName":"ManualTrustedSpoof","bookSourceUrl":"http://bookroom-search:8080/c/uaa","bookSourceType":0,"enabled":true,"isTrusted":true}`
	respImp := e.call(http.MethodPost, "/api/v1/legado/sources", e.admin, strings.TrimSpace(manualBody))
	var impResp struct {
		Items []legado.BookSource `json:"items"`
	}
	e.expect(respImp, http.StatusCreated, &impResp)
	require.Len(t, impResp.Items, 1)
	require.False(t, impResp.Items[0].IsTrusted, "manual source import must NEVER be granted isTrusted=true")

	// Also verify JSON roundtrip of list endpoint for admin.
	respList := e.call(http.MethodGet, "/api/v1/legado/sources", e.admin, nil)
	var listResp struct {
		Items []legado.BookSource `json:"items"`
	}
	e.expect(respList, http.StatusOK, &listResp)
	require.Len(t, listResp.Items, 1)
	b, _ := json.Marshal(listResp.Items[0])
	require.NotContains(t, string(b), `"isTrusted":true`)
}
