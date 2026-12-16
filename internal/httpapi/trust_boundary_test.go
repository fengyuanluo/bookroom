package httpapi_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

// F-22/F-25/F-24 handler-level trust boundary regressions.
func TestTrustBoundaryHandlers(t *testing.T) {
	e := newEnv(t, envOptions{trustedHosts: []string{"bookroom-search:8080"}})
	_, aliceTok := e.user("alice")

	// Disabled source seeded directly in repo.
	src, err := e.deps.Legado.UpsertSource(context.Background(), legado.BookSource{
		BookSourceURL:  "https://disabled.example.com",
		BookSourceName: "Disabled",
		BookSourceType: legado.SourceTypeText,
		Enabled:        false,
		EnabledExplore: true,
		ExploreURL:     "https://disabled.example.com/explore",
	}, false)
	require.NoError(t, err)
	id := url.QueryEscape(src.SourceID)

	// Explore / cover / book-info / kinds / import all hide disabled source.
	e.expect(e.call(http.MethodGet, "/api/v1/discover/books?source="+id+"&url="+url.QueryEscape("https://disabled.example.com/explore"), aliceTok, nil), http.StatusNotFound, nil)
	e.expect(e.call(http.MethodGet, "/api/v1/discover/cover?source="+id+"&url="+url.QueryEscape("https://disabled.example.com/c.jpg"), aliceTok, nil), http.StatusNotFound, nil)
	e.expect(e.call(http.MethodGet, "/api/v1/discover/book?source="+id+"&url="+url.QueryEscape("https://disabled.example.com/book/1"), aliceTok, nil), http.StatusNotFound, nil)
	e.expect(e.call(http.MethodGet, "/api/v1/discover/sources/"+id+"/kinds", aliceTok, nil), http.StatusNotFound, nil)
	e.expect(e.call(http.MethodPost, "/api/v1/discover/import", aliceTok, map[string]any{
		"sourceId": src.SourceID, "bookUrl": "https://disabled.example.com/book/1",
	}), http.StatusNotFound, nil)

	// F-25: rescrape is admin-only (403 before work lookup); admin gets 404.
	e.expect(e.call(http.MethodPost, "/api/v1/works/work_missing/rescrape", aliceTok, nil), http.StatusForbidden, nil)
	e.expect(e.call(http.MethodPost, "/api/v1/works/work_missing/rescrape", e.admin, nil), http.StatusNotFound, nil)

	// F-25: metadata search per-user cooldown — second rapid call is 429.
	hash := "0123456789abcdef0123456789abcdef"
	resp1 := e.call(http.MethodPost, "/api/v1/books/"+hash+"/metadata/search", aliceTok, map[string]any{})
	_ = resp1.Body.Close()
	resp2 := e.call(http.MethodPost, "/api/v1/books/"+hash+"/metadata/search", aliceTok, map[string]any{})
	defer resp2.Body.Close()
	require.Equal(t, http.StatusTooManyRequests, resp2.StatusCode)
	require.NotEmpty(t, resp2.Header.Get("Retry-After"))

	// F-24: omitted isTrusted on a trusted-host feed defaults to false.
	var sub struct {
		IsTrusted bool `json:"isTrusted"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/rule-subs", e.admin, map[string]any{
		"name": "Omitted Trust",
		"url":  "http://bookroom-search:8080/sources.json",
	}), http.StatusCreated, &sub)
	require.False(t, sub.IsTrusted)
}
