package httpapi_test

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/testutil"
)

func TestExploreProtocolEndpointsAndSDKParity(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	// Seed 4 books across formats, shelves, tags, and reading statuses.
	p1 := testutil.WriteEPUB(t, dir, "santi.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", ISBN: "9787536692930", Subjects: []string{"科幻", "硬科幻"},
	})
	p2 := testutil.WriteEPUB(t, dir, "santi2.epub", testutil.EPUB{
		Title: "三体前传：球状闪电", Author: "刘慈欣", ISBN: "9787536693999", Subjects: []string{"科幻"},
	})
	p3 := testutil.WriteFile(t, dir, "《诡秘之主》爱潜水的乌贼.txt", []byte("第一章 绯红\n\n克莱恩醒来。\n"))
	p4 := testutil.WriteFile(t, dir, "handbook.pdf", []byte("%PDF-1.7\n1 0 obj<<>>endobj\n"))

	var b1, b2, b3, b4 api.Book
	e.expect(e.upload(e.admin, p1, "shelf", "小说/科幻"), 201, &b1)
	e.expect(e.upload(e.admin, p2, "shelf", "小说/科幻"), 201, &b2)
	e.expect(e.upload(e.admin, p3, "shelf", "网文/克苏鲁"), 201, &b3)
	e.expect(e.upload(e.admin, p4), 201, &b4)

	// Set tags on TXT & statuses for admin.
	e.expect(e.call("PATCH", "/api/v1/books/"+b3.Hash, e.admin, map[string]any{
		"tags":     []string{"克苏鲁", "诡秘"},
		"workType": "webnovel",
	}), 200, nil)
	e.expect(e.call("PUT", "/api/v1/books/"+b1.Hash+"/state", e.admin, map[string]any{"readingStatus": "reading"}), 200, nil)
	e.expect(e.call("PUT", "/api/v1/books/"+b2.Hash+"/state", e.admin, map[string]any{"readingStatus": "finished"}), 200, nil)
	e.expect(e.call("PUT", "/api/v1/books/"+b3.Hash+"/state", e.admin, map[string]any{"readingStatus": "unread"}), 200, nil)

	_, alice := e.user("alice")

	// 1. Auth enforcement on all 5 endpoints.
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/v1/sources"},
		{"GET", "/api/v1/explore/catalog"},
		{"GET", "/api/v1/explore/sources/library/kinds"},
		{"POST", "/api/v1/explore/sources/library/action"},
		{"GET", "/api/v1/explore/books"},
	} {
		e.expect(e.call(tc.method, tc.path, "", nil), 401, nil)
	}

	// 2. GET /api/v1/sources via e.call + SDK client parity.
	var sources api.SubSourceListResponse
	e.expect(e.call("GET", "/api/v1/sources", e.admin, nil), 200, &sources)
	assert.Equal(t, 1, sources.Total)
	require.Len(t, sources.Items, 1)
	src := sources.Items[0]
	assert.Equal(t, "library", src.Id)
	assert.Equal(t, "BookRoom Library", src.Name)
	require.NotNil(t, src.Group)
	assert.Equal(t, "Library", *src.Group)
	assert.Equal(t, api.SubSourceKindLibrary, src.Kind)
	assert.True(t, src.Enabled)
	assert.True(t, src.SupportsSearch)
	assert.True(t, src.SupportsExplore)
	require.NotNil(t, src.Formats)
	assert.Contains(t, *src.Formats, "EPUB")
	assert.Contains(t, *src.Formats, "TXT")
	require.NotNil(t, sources.Groups)
	assert.Equal(t, []string{"Library"}, *sources.Groups)

	// 3. GET /api/v1/explore/catalog for admin (has shelves & tags) and alice (no shelves, shared tags).
	var cat api.ExploreCatalogResponse
	e.expect(e.call("GET", "/api/v1/explore/catalog", e.admin, nil), 200, &cat)
	assert.Equal(t, 1, cat.ProtocolVersion)
	assert.Equal(t, api.ExploreModeLibrary, cat.Mode)
	require.Len(t, cat.Sources, 1)
	assert.Equal(t, "library", cat.Sources[0].Id)
	assert.True(t, cat.Sources[0].HasKinds)
	require.NotNil(t, cat.Sources[0].Kinds)

	kindsByID := map[string]api.ExploreKind{}
	for _, k := range *cat.Sources[0].Kinds {
		kindsByID[k.Id] = k
		require.NotNil(t, k.Style)
		require.NotNil(t, k.Style.Span)
		assert.GreaterOrEqual(t, *k.Style.Span, 1)
		assert.LessOrEqual(t, *k.Style.Span, 6)
	}
	assert.Equal(t, api.ExploreKindTypeText, kindsByID["section:browse"].Type)
	assert.Equal(t, 6, *kindsByID["section:browse"].Style.Span)
	assert.Contains(t, kindsByID, "all")
	assert.Contains(t, kindsByID, "sort:added")
	assert.Contains(t, kindsByID, "sort:updated")
	assert.Contains(t, kindsByID, "status:reading")
	assert.Contains(t, kindsByID, "status:unread")
	assert.Contains(t, kindsByID, "status:finished")
	assert.Contains(t, kindsByID, "section:shelves")
	assert.Contains(t, kindsByID, "shelf:小说/科幻")
	assert.Contains(t, kindsByID, "shelf:小说")
	assert.Contains(t, kindsByID, "section:tags")
	assert.Contains(t, kindsByID, "tag:科幻")
	assert.Equal(t, "shelf", *kindsByID["shelf:小说/科幻"].FilterKey)
	assert.Equal(t, "小说/科幻", *kindsByID["shelf:小说/科幻"].FilterValue)
	assert.Equal(t, "tag", *kindsByID["tag:科幻"].FilterKey)
	assert.Equal(t, "科幻", *kindsByID["tag:科幻"].FilterValue)

	require.NotNil(t, cat.Filters)
	filtersByKey := map[string]api.ExploreFilterGroup{}
	for _, fg := range *cat.Filters {
		filtersByKey[fg.Key] = fg
	}
	for _, key := range []string{"shelf", "tag", "format", "status", "workType", "sort"} {
		assert.Contains(t, filtersByKey, key)
	}
	assert.NotEmpty(t, filtersByKey["shelf"].Options)
	assert.NotEmpty(t, filtersByKey["tag"].Options)
	assert.Len(t, filtersByKey["format"].Options, 3) // EPUB, PDF, TXT

	// Alice has no shelves yet, so Shelves section is omitted while shared Tags remain visible.
	var aliceCat api.ExploreCatalogResponse
	e.expect(e.call("GET", "/api/v1/explore/catalog", alice, nil), 200, &aliceCat)
	require.NotNil(t, aliceCat.Sources[0].Kinds)
	for _, k := range *aliceCat.Sources[0].Kinds {
		assert.NotEqual(t, "section:shelves", k.Id)
	}

	// 4. GET /api/v1/explore/sources/{sourceId}/kinds & POST .../action + 404 unknown sourceId.
	var kindsResp api.ExploreKindsResponse
	e.expect(e.call("GET", "/api/v1/explore/sources/library/kinds?refresh=true", e.admin, nil), 200, &kindsResp)
	assert.Equal(t, "library", kindsResp.SourceId)
	assert.Equal(t, "BookRoom Library", kindsResp.SourceName)
	assert.NotEmpty(t, kindsResp.Kinds)

	e.expect(e.call("GET", "/api/v1/explore/sources/unknown/kinds", e.admin, nil), 404, nil)
	e.expect(e.call("POST", "/api/v1/explore/sources/unknown/action", e.admin, map[string]any{}), 404, nil)

	var actResp api.ExploreActionResponse
	e.expect(e.call("POST", "/api/v1/explore/sources/library/action", e.admin, map[string]any{
		"kindId": "all",
		"values": map[string]string{"view": "grid"},
	}), 200, &actResp)
	assert.Equal(t, "library", actResp.SourceId)
	assert.True(t, actResp.Refreshed)
	require.NotNil(t, actResp.Kinds)
	assert.NotEmpty(t, *actResp.Kinds)
	assert.Nil(t, actResp.Values, "unsupported action values must be cleared rather than echoed")

	// 5. GET /api/v1/explore/books: kindId decoding, explicit filters, pagination, relevance, unknown sourceId/kindId.
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=unknown", e.admin, nil), 404, nil)
	e.expect(e.call("GET", "/api/v1/explore/books?kindId=bogus:123", e.admin, nil), 400, nil)

	// Parent shelf kindId ("shelf:小说") includes sub-shelf books recursively.
	var page api.BookPage
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&kindId="+url.QueryEscape("shelf:小说"), e.admin, nil), 200, &page)
	assert.Equal(t, 2, page.Total)

	// sort:updated kindId sorts by updatedAt descending (b3 was PATCHed last, so b3 comes first even though b4 was uploaded last).
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&kindId=sort:updated", e.admin, nil), 200, &page)
	assert.Equal(t, 4, page.Total)
	require.NotEmpty(t, page.Items)
	assert.Equal(t, b3.Hash, page.Items[0].Hash)

	// Combine kindId (shelf:小说) with explicit status=reading filter -> narrows to b1 only.
	e.expect(e.call("GET", "/api/v1/explore/books?kindId="+url.QueryEscape("shelf:小说")+"&status=reading", e.admin, nil), 200, &page)
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, b1.Hash, page.Items[0].Hash)

	// Tag + format filtering.
	e.expect(e.call("GET", "/api/v1/explore/books?kindId="+url.QueryEscape("tag:克苏鲁")+"&format=TXT", e.admin, nil), 200, &page)
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, b3.Hash, page.Items[0].Hash)

	// Explicit shelf, status, format, workType, sort, order, and page parameters combine cleanly.
	e.expect(e.call("GET", "/api/v1/explore/books?shelf="+url.QueryEscape("小说/科幻")+"&status=finished&format=EPUB&workType=published", e.admin, nil), 200, &page)
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, b2.Hash, page.Items[0].Hash)

	var sortedPage1, sortedPage2 api.BookPage
	e.expect(e.call("GET", "/api/v1/explore/books?sort=title&order=asc&limit=2&page=1", e.admin, nil), 200, &sortedPage1)
	e.expect(e.call("GET", "/api/v1/explore/books?sort=title&order=asc&limit=2&page=2", e.admin, nil), 200, &sortedPage2)
	assert.Equal(t, 4, sortedPage1.Total)
	require.Len(t, sortedPage1.Items, 2)
	require.Len(t, sortedPage2.Items, 2)
	assert.NotEqual(t, sortedPage1.Items[0].Hash, sortedPage2.Items[0].Hash)

	// Cursor pagination over all 4 books (limit=2 -> 2 pages).
	var p1Page, p2Page api.BookPage
	e.expect(e.call("GET", "/api/v1/explore/books?kindId=all&limit=2", e.admin, nil), 200, &p1Page)
	assert.Equal(t, 4, p1Page.Total)
	require.Len(t, p1Page.Items, 2)
	require.NotNil(t, p1Page.NextCursor)
	e.expect(e.call("GET", "/api/v1/explore/books?kindId=all&limit=2&cursor="+url.QueryEscape(*p1Page.NextCursor), e.admin, nil), 200, &p2Page)
	assert.Equal(t, 4, p2Page.Total)
	require.Len(t, p2Page.Items, 2)
	assert.Nil(t, p2Page.NextCursor)
	assert.NotEqual(t, p1Page.Items[0].Hash, p2Page.Items[0].Hash)

	// Relevance sorting with q="三体" puts exact title "三体" ahead of "三体前传：球状闪电" and supports cursor pagination.
	var rel1, rel2 api.BookPage
	e.expect(e.call("GET", "/api/v1/explore/books?q="+url.QueryEscape("三体")+"&sort=relevance&limit=1", e.admin, nil), 200, &rel1)
	assert.Equal(t, 2, rel1.Total)
	require.Len(t, rel1.Items, 1)
	assert.Equal(t, b1.Hash, rel1.Items[0].Hash)
	require.NotNil(t, rel1.NextCursor)
	e.expect(e.call("GET", "/api/v1/explore/books?q="+url.QueryEscape("三体")+"&sort=relevance&limit=1&cursor="+url.QueryEscape(*rel1.NextCursor), e.admin, nil), 200, &rel2)
	require.Len(t, rel2.Items, 1)
	assert.Equal(t, b2.Hash, rel2.Items[0].Hash)
	assert.Nil(t, rel2.NextCursor)
}
