package httpapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/testutil"
)

func TestHiddenShelvesEndToEnd(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	// Auth checks (401 without token).
	e.expect(e.call("GET", "/api/v1/shelves", "", nil), 401, nil)
	e.expect(e.call("PUT", "/api/v1/shelves/visibility", "", map[string]any{"path": "小说", "hidden": true}), 401, nil)

	// Empty state returns non-nil arrays for items and hiddenPaths.
	rawEmpty := e.expect(e.call("GET", "/api/v1/shelves", e.admin, nil), 200, nil)
	var rawMap map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rawEmpty, &rawMap))
	assert.Equal(t, "[]", string(rawMap["items"]))
	assert.Equal(t, "[]", string(rawMap["hiddenPaths"]))

	// Seed works for admin and alice (non-admin).
	p1 := testutil.WriteEPUB(t, dir, "xianxia.epub", testutil.EPUB{Title: "凡人修仙传", Author: "忘语", Salt: "1"})
	p2 := testutil.WriteEPUB(t, dir, "scifi.epub", testutil.EPUB{Title: "三体", Author: "刘慈欣", Salt: "2"})
	var b1, b2 api.Book
	e.expect(e.upload(e.admin, p1, "shelf", "小说/仙侠"), 201, &b1)
	e.expect(e.upload(e.admin, p2, "shelf", "科幻"), 201, &b2)

	_, alice := e.user("alice")
	e.expect(e.call("PUT", "/api/v1/books/"+b1.Hash+"/state", alice, map[string]any{"shelf": "小说/仙侠"}), 200, nil)

	// Initial GET /api/v1/shelves always populates explicit hidden=false & hiddenDirectly=false and hiddenPaths=[].
	var initial api.ShelfList
	e.expect(e.call("GET", "/api/v1/shelves", e.admin, nil), 200, &initial)
	require.Len(t, initial.Items, 3) // 小说, 小说/仙侠, 科幻
	require.NotNil(t, initial.HiddenPaths)
	assert.Empty(t, *initial.HiddenPaths)
	for _, sh := range initial.Items {
		require.NotNil(t, sh.Hidden)
		require.NotNil(t, sh.HiddenDirectly)
		assert.False(t, *sh.Hidden)
		assert.False(t, *sh.HiddenDirectly)
	}

	// Validation 400 checks on PUT /api/v1/shelves/visibility.
	for _, body := range []map[string]any{
		{"path": "", "hidden": true},
		{"path": " / // ", "hidden": true},
		{"path": "小说"},
		{"path": strings.Repeat("a", 513), "hidden": true},
		{"path": strings.Repeat("书", 200), "hidden": true}, // 600 UTF-8 bytes > 512
	} {
		e.expect(e.call("PUT", "/api/v1/shelves/visibility", e.admin, body), 400, nil)
	}

	// 413 on oversized request body (exceeding 1 MiB JSON limit).
	bigBody := `{"path":"` + strings.Repeat("a", (1<<20)+1024) + `","hidden":true}`
	e.expect(e.call("PUT", "/api/v1/shelves/visibility", e.admin, bigBody), 413, nil)

	// Hide parent shelf with unnormalized input -> normalized path + idempotency.
	var vis api.ShelfVisibilityResult
	e.expect(e.call("PUT", "/api/v1/shelves/visibility", e.admin, map[string]any{
		"path":   " / 小说 // ",
		"hidden": true,
	}), 200, &vis)
	assert.Equal(t, "小说", vis.Path)
	assert.True(t, vis.Hidden)
	assert.Equal(t, []string{"小说"}, vis.HiddenPaths)

	// Repeat hide is idempotent.
	e.expect(e.call("PUT", "/api/v1/shelves/visibility", e.admin, map[string]any{
		"path":   "小说",
		"hidden": true,
	}), 200, &vis)
	assert.Equal(t, []string{"小说"}, vis.HiddenPaths)

	// GET /api/v1/shelves (default includeHidden=true) shows prefix inheritance.
	var listAll api.ShelfList
	e.expect(e.call("GET", "/api/v1/shelves", e.admin, nil), 200, &listAll)
	require.NotNil(t, listAll.HiddenPaths)
	assert.Equal(t, []string{"小说"}, *listAll.HiddenPaths)
	byPath := map[string]api.Shelf{}
	for _, sh := range listAll.Items {
		byPath[sh.Path] = sh
	}
	require.Contains(t, byPath, "小说")
	require.Contains(t, byPath, "小说/仙侠")
	require.Contains(t, byPath, "科幻")
	assert.True(t, *byPath["小说"].Hidden)
	assert.True(t, *byPath["小说"].HiddenDirectly)
	assert.True(t, *byPath["小说/仙侠"].Hidden)
	assert.False(t, *byPath["小说/仙侠"].HiddenDirectly)
	assert.False(t, *byPath["科幻"].Hidden)
	assert.False(t, *byPath["科幻"].HiddenDirectly)

	// GET /api/v1/shelves?includeHidden=false filters out hidden items while keeping hiddenPaths.
	var listVisible api.ShelfList
	e.expect(e.call("GET", "/api/v1/shelves?includeHidden=false", e.admin, nil), 200, &listVisible)
	require.Len(t, listVisible.Items, 1)
	assert.Equal(t, "科幻", listVisible.Items[0].Path)
	require.NotNil(t, listVisible.HiddenPaths)
	assert.Equal(t, []string{"小说"}, *listVisible.HiddenPaths)

	// Multi-user isolation: alice's shelves and visibility are completely independent.
	var aliceList api.ShelfList
	e.expect(e.call("GET", "/api/v1/shelves", alice, nil), 200, &aliceList)
	require.NotNil(t, aliceList.HiddenPaths)
	assert.Empty(t, *aliceList.HiddenPaths)
	for _, sh := range aliceList.Items {
		assert.False(t, *sh.Hidden)
	}
	// Regular non-admin user alice can manage her own shelf visibility.
	e.expect(e.call("PUT", "/api/v1/shelves/visibility", alice, map[string]any{
		"path":   "小说/仙侠",
		"hidden": true,
	}), 200, &vis)
	assert.Equal(t, []string{"小说/仙侠"}, vis.HiddenPaths)

	// Explore catalog / kinds omit hidden shelves and update immediately on hide/show.
	exploreKindIDs := func(token string) []string {
		t.Helper()
		var cat api.ExploreCatalogResponse
		e.expect(e.call("GET", "/api/v1/explore/catalog", token, nil), 200, &cat)
		require.Len(t, cat.Sources, 1)
		require.NotNil(t, cat.Sources[0].Kinds)
		ids := make([]string, 0, len(*cat.Sources[0].Kinds))
		for _, k := range *cat.Sources[0].Kinds {
			ids = append(ids, k.Id)
		}
		return ids
	}

	adminKinds := exploreKindIDs(e.admin)
	assert.Contains(t, adminKinds, "section:shelves")
	assert.Contains(t, adminKinds, "shelf:科幻")
	assert.NotContains(t, adminKinds, "shelf:小说")
	assert.NotContains(t, adminKinds, "shelf:小说/仙侠")

	// Hide remaining shelf "科幻" for admin: section:shelves disappears immediately,
	// and ?includeHidden=false returns non-nil empty items [].
	e.expect(e.call("PUT", "/api/v1/shelves/visibility", e.admin, map[string]any{
		"path":   "科幻",
		"hidden": true,
	}), 200, &vis)
	assert.Equal(t, []string{"小说", "科幻"}, vis.HiddenPaths)

	adminKinds = exploreKindIDs(e.admin)
	assert.NotContains(t, adminKinds, "section:shelves")
	assert.NotContains(t, adminKinds, "shelf:科幻")

	// Also verify /api/v1/explore/sources/library/kinds and /api/v1/discover/sources/library/kinds directly.
	var kindsResp api.ExploreKindsResponse
	e.expect(e.call("GET", "/api/v1/explore/sources/library/kinds", e.admin, nil), 200, &kindsResp)
	for _, k := range kindsResp.Kinds {
		assert.NotEqual(t, "section:shelves", k.Id)
	}
	var discoverKinds struct {
		SourceID string `json:"sourceId"`
		Kinds    []struct {
			Title string `json:"title"`
			URL   string `json:"url"`
		} `json:"kinds"`
	}
	e.expect(e.call("GET", "/api/v1/discover/sources/library/kinds", e.admin, nil), 200, &discoverKinds)
	assert.Equal(t, "library", discoverKinds.SourceID)
	for _, k := range discoverKinds.Kinds {
		assert.NotEqual(t, "Shelves", k.Title)
		assert.False(t, strings.HasPrefix(k.URL, "shelf:"))
	}

	rawNoneVisible := e.expect(e.call("GET", "/api/v1/shelves?includeHidden=false", e.admin, nil), 200, nil)
	require.NoError(t, json.Unmarshal(rawNoneVisible, &rawMap))
	assert.Equal(t, "[]", string(rawMap["items"]))

	// Unaffected endpoints: GET /api/v1/books, OPDS /opds/shelves, and Readest /api/sync still see hidden books/shelves.
	var booksPage api.BookPage
	e.expect(e.call("GET", "/api/v1/books?shelf="+url.QueryEscape("小说")+"&recursive=true", e.admin, nil), 200, &booksPage)
	assert.Equal(t, 1, booksPage.Total)
	require.Len(t, booksPage.Items, 1)
	assert.Equal(t, b1.Hash, booksPage.Items[0].Hash)

	opdsReq, err := http.NewRequest("GET", e.srv.URL+"/opds/shelves", nil)
	require.NoError(t, err)
	opdsReq.SetBasicAuth("admin", "adminpass")
	opdsResp, err := http.DefaultClient.Do(opdsReq)
	require.NoError(t, err)
	opdsBody, err := io.ReadAll(opdsResp.Body)
	opdsResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, 200, opdsResp.StatusCode)
	assert.Contains(t, string(opdsBody), "小说")
	assert.Contains(t, string(opdsBody), "科幻")

	var syncPull api.ReadestPullResponse
	e.expect(e.call("GET", "/api/sync?since=0", e.admin, nil), 200, &syncPull)
	require.Len(t, syncPull.Books, 2)
	for _, sb := range syncPull.Books {
		assert.Nil(t, sb.DeletedAt, "hiding a shelf must never tombstone books in /api/sync")
	}

	// RenameShelf migrates hidden paths; empty target clears them.
	var moved api.RenameShelfResult
	e.expect(e.call("POST", "/api/v1/shelves/rename", e.admin, map[string]string{
		"from": "小说",
		"to":   "网文",
	}), 200, &moved)
	assert.Equal(t, 1, moved.Moved)

	e.expect(e.call("GET", "/api/v1/shelves", e.admin, nil), 200, &listAll)
	require.NotNil(t, listAll.HiddenPaths)
	assert.Equal(t, []string{"科幻", "网文"}, *listAll.HiddenPaths)

	e.expect(e.call("POST", "/api/v1/shelves/rename", e.admin, map[string]string{
		"from": "网文",
		"to":   "",
	}), 200, &moved)
	assert.Equal(t, 1, moved.Moved)

	e.expect(e.call("GET", "/api/v1/shelves", e.admin, nil), 200, &listAll)
	require.NotNil(t, listAll.HiddenPaths)
	assert.Equal(t, []string{"科幻"}, *listAll.HiddenPaths)

	// Unhide "科幻" (idempotent): explore section:shelves returns immediately, hiddenPaths is non-nil [].
	rawUnhide := e.expect(e.call("PUT", "/api/v1/shelves/visibility", e.admin, map[string]any{
		"path":   "科幻",
		"hidden": false,
	}), 200, &vis)
	assert.Equal(t, "科幻", vis.Path)
	assert.False(t, vis.Hidden)
	assert.Empty(t, vis.HiddenPaths)
	require.NoError(t, json.Unmarshal(rawUnhide, &rawMap))
	assert.Equal(t, "[]", string(rawMap["hiddenPaths"]))

	// Second unhide is also idempotent 200.
	e.expect(e.call("PUT", "/api/v1/shelves/visibility", e.admin, map[string]any{
		"path":   "科幻",
		"hidden": false,
	}), 200, &vis)
	assert.Empty(t, vis.HiddenPaths)

	adminKinds = exploreKindIDs(e.admin)
	assert.Contains(t, adminKinds, "section:shelves")
	assert.Contains(t, adminKinds, "shelf:科幻")
}
