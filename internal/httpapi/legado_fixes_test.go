package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

// Login UIs written as JS object literals must parse; bare login URLs must degrade to
// unsupported=true instead of a 502.
func TestLoginUILenientAndUnsupportedOverHTTP(t *testing.T) {
	apiSrv, repo, adminTok, _ := setupPerfAPIServer(t, nil, 0, time.Minute)

	_, err := repo.UpsertSource(context.Background(), legado.BookSource{
		SourceID:       "src_js_literal",
		BookSourceURL:  "https://js-literal.example.com",
		BookSourceName: "JS Literal",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		LoginUI:        `[ { name: "账号", type: "text" }, { name: "密码", type: "password" }, ]`,
	}, false)
	require.NoError(t, err)
	_, err = repo.UpsertSource(context.Background(), legado.BookSource{
		SourceID:       "src_login_url",
		BookSourceURL:  "https://login-url.example.com",
		BookSourceName: "Login URL",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		LoginUI:        "http://m.elkoparts.com/login.php",
	}, false)
	require.NoError(t, err)

	var literal struct {
		Rows        []legado.RowUI `json:"rows"`
		Unsupported bool           `json:"unsupported"`
	}
	resp := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/src_js_literal/login-ui", http.MethodGet, adminTok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&literal))
	_ = resp.Body.Close()
	require.False(t, literal.Unsupported)
	require.Len(t, literal.Rows, 2)
	require.Equal(t, "password", literal.Rows[1].Type)

	var urlOnly struct {
		Rows        []legado.RowUI `json:"rows"`
		Unsupported bool           `json:"unsupported"`
		LoginURL    string         `json:"loginUrl"`
		Message     string         `json:"message"`
	}
	resp = doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/src_login_url/login-ui", http.MethodGet, adminTok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&urlOnly))
	_ = resp.Body.Close()
	require.True(t, urlOnly.Unsupported)
	require.Equal(t, "http://m.elkoparts.com/login.php", urlOnly.LoginURL)
	require.NotEmpty(t, urlOnly.Message)
	require.Empty(t, urlOnly.Rows)
}

// A tagged library facet error must not hide the catalog: the library source reports
// needsKindsLoad=true while every Legado source still loads.
func TestDiscoverCatalogReportsLibraryKindsError(t *testing.T) {
	e := newEnv(t)
	now := time.Now().UnixMilli()
	_, err := e.deps.Store.W.ExecContext(context.Background(), `
INSERT INTO works (id, primary_hash, title, tags, created_at, updated_at)
VALUES ('wk_badtags', 'hash_badtags', 'Bad Tags', 'not-json', ?, ?)`, now, now)
	require.NoError(t, err)

	var cat struct {
		Sources []struct {
			ID             string `json:"id"`
			NeedsKindsLoad bool   `json:"needsKindsLoad"`
			Kinds          []any  `json:"kinds"`
		} `json:"sources"`
	}
	e.expect(e.call(http.MethodGet, "/api/v1/discover/catalog", e.admin, nil), http.StatusOK, &cat)
	require.NotEmpty(t, cat.Sources)
	require.Equal(t, "library", cat.Sources[0].ID)
	require.True(t, cat.Sources[0].NeedsKindsLoad)
	require.Empty(t, cat.Sources[0].Kinds)
}

func TestBatchClearInvalidGroups(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, err := e.deps.Legado.UpsertSource(ctx, legado.BookSource{
		SourceID: "src_invalid", BookSourceURL: "https://invalid.example.com",
		BookSourceName: "Invalid", BookSourceType: legado.SourceTypeText, Enabled: true,
		BookSourceGroup: "常用,搜索失效,校验超时",
	}, false)
	require.NoError(t, err)
	_, err = e.deps.Legado.UpsertSource(ctx, legado.BookSource{
		SourceID: "src_clean", BookSourceURL: "https://clean.example.com",
		BookSourceName: "Clean", BookSourceType: legado.SourceTypeText, Enabled: true,
		BookSourceGroup: "常用",
	}, false)
	require.NoError(t, err)

	var res struct {
		Affected int `json:"affected"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/sources/batch", e.admin, map[string]any{
		"ids": []string{"src_invalid", "src_clean"}, "action": "clearInvalidGroups",
	}), http.StatusOK, &res)
	require.Equal(t, 1, res.Affected, "only the source whose group changed is affected")

	src, err := e.deps.Legado.GetSource(ctx, "src_invalid")
	require.NoError(t, err)
	require.Equal(t, "常用", src.BookSourceGroup)
	src, err = e.deps.Legado.GetSource(ctx, "src_clean")
	require.NoError(t, err)
	require.Equal(t, "常用", src.BookSourceGroup)

	// Unknown actions remain rejected.
	e.expect(e.call(http.MethodPost, "/api/v1/legado/sources/batch", e.admin, map[string]any{
		"ids": []string{"src_clean"}, "action": "nope",
	}), http.StatusBadRequest, nil)
}

func TestListLegadoSourceIDsFiltersAndAuth(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for i := range 5 {
		enabled := i < 3
		group := "G1"
		if i >= 4 {
			group = "G2"
		}
		_, err := e.deps.Legado.UpsertSource(ctx, legado.BookSource{
			SourceID:        fmt.Sprintf("src_ids_%d", i),
			BookSourceURL:   fmt.Sprintf("https://ids-%d.example.com", i),
			BookSourceName:  fmt.Sprintf("IDs %d", i),
			BookSourceType:  legado.SourceTypeText,
			Enabled:         enabled,
			BookSourceGroup: group,
		}, false)
		require.NoError(t, err)
	}

	var res struct {
		IDs   []string `json:"ids"`
		Total int      `json:"total"`
	}
	e.expect(e.call(http.MethodGet, "/api/v1/legado/sources/ids?enabledOnly=true&group=G1&sort=name", e.admin, nil),
		http.StatusOK, &res)
	require.Equal(t, 3, res.Total)
	require.Len(t, res.IDs, 3)
	for i, id := range res.IDs {
		require.Equal(t, fmt.Sprintf("src_ids_%d", i), id)
	}

	_, err := e.deps.Auth.CreateUser(ctx, "plain", "plainpass123", "plain@example.com", false)
	require.NoError(t, err)
	userTok := e.login("plain", "plainpass123")
	e.expect(e.call(http.MethodGet, "/api/v1/legado/sources/ids", userTok, nil), http.StatusForbidden, nil)
}
