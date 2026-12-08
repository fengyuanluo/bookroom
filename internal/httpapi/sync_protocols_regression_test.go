package httpapi_test

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/proxy"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

// regression: UPSTREAM-02, UPSTREAM-03, UPSTREAM-04 — stat_books NUL stripping, ext retention, deletion tombstone.
func TestUpstreamStatsSyncContracts(t *testing.T) {
	e := newEnv(t)
	const bh = "11112222333344445555666677778888"
	start := time.Now().Add(-3 * time.Hour).Unix()

	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"statBooks": []map[string]any{{"book_hash": bh, "title": "My\x00Book", "authors": "Au\x00thor"}},
		"statPages": []map[string]any{
			{"book_hash": bh, "page": 1, "start_time": start, "duration": 30, "total_pages": 100, "ext": map[string]any{"readingSpeed": 1.5}},
		},
	}), 200, nil)

	// Push longer duration WITHOUT ext: existing ext must be retained (Readest #8023 / migration 036).
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"statPages": []map[string]any{
			{"book_hash": bh, "page": 1, "start_time": start, "duration": 60, "total_pages": 100},
		},
	}), 200, nil)

	var pull pullResponse
	e.expect(e.call("GET", "/api/sync?since=0&type=stats", e.admin, nil), 200, &pull)
	require.Len(t, pull.StatBooks, 1)
	assert.Equal(t, "MyBook", pull.StatBooks[0]["title"], "NUL byte stripped (Readest #8095)")
	assert.Equal(t, "Author", pull.StatBooks[0]["authors"], "NUL byte stripped (Readest #8095)")
	require.Len(t, pull.StatPages, 1)
	assert.Equal(t, float64(60), pull.StatPages[0]["duration"])
	extMap, ok := pull.StatPages[0]["ext"].(map[string]any)
	require.True(t, ok, "ext must be preserved on longer duration overwrite")
	assert.Equal(t, float64(1.5), extMap["readingSpeed"])

	// Push longer duration WITH new ext: ext updates.
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"statPages": []map[string]any{
			{"book_hash": bh, "page": 1, "start_time": start, "duration": 90, "total_pages": 100, "ext": map[string]any{"readingSpeed": 2.0}},
		},
	}), 200, nil)
	e.expect(e.call("GET", "/api/sync?since=0&type=stats", e.admin, nil), 200, &pull)
	extMap = pull.StatPages[0]["ext"].(map[string]any)
	assert.Equal(t, float64(2.0), extMap["readingSpeed"])

	// Delete stat_book stamps server time; live push from stale device must NOT clear deleted_at.
	beforeDel := time.Now().UnixMilli()
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"statBooks": []map[string]any{{"book_hash": bh, "title": "My\x00Book", "authors": "Au\x00thor", "deleted_at": "2020-01-01T00:00:00.000Z"}},
	}), 200, nil)
	afterDel := time.Now().UnixMilli()

	// Stale device pushes live statBook without deleted_at.
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"statBooks": []map[string]any{{"book_hash": bh, "title": "Stale Title", "authors": "Stale Author"}},
	}), 200, nil)

	// New reading event AFTER deletion must NOT be flagged deleted.
	afterStart := time.Now().Add(2 * time.Second).Unix()
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"statPages": []map[string]any{
			{"book_hash": bh, "page": 2, "start_time": afterStart, "duration": 25, "total_pages": 100},
		},
	}), 200, nil)

	e.expect(e.call("GET", "/api/sync?since=0&type=stats", e.admin, nil), 200, &pull)
	require.Len(t, pull.StatBooks, 1)
	delMs, ok := pull.StatBooks[0]["deleted_at_ms"].(float64)
	require.True(t, ok, "deleted_at_ms must stay set after stale live upsert")
	assert.GreaterOrEqual(t, int64(delMs), beforeDel, "deletion stamped with server time, not stale client time")
	assert.LessOrEqual(t, int64(delMs), afterDel)
	assert.NotNil(t, pull.StatBooks[0]["deleted_at"])

	require.Len(t, pull.StatPages, 2)
	byPage := map[float64]map[string]any{}
	for _, p := range pull.StatPages {
		byPage[p["page"].(float64)] = p
	}
	assert.Equal(t, delMs, byPage[1]["deleted_at_ms"], "page before deletion must carry deleted_at_ms")
	assert.NotNil(t, byPage[1]["deleted_at"])
	assert.Nil(t, byPage[2]["deleted_at_ms"], "page after deletion must stay live")
}

// regression: BE-P3-1 — storage pagination, search filtering, size checks, and raw '&'/'+' fileKey handling.
func TestStorageListPaginationSearchAndPutSizeCheck(t *testing.T) {
	e := newEnv(t)
	_, alice := e.user("alice")
	var me struct{ ID string }
	e.expect(e.call("GET", "/api/v1/me", alice, nil), 200, &me)

	p := testutil.WriteEPUB(t, t.TempDir(), "s.epub", testutil.EPUB{Title: "S", Author: "A", Cover: true})
	pBytes, err := os.ReadFile(p)
	require.NoError(t, err)
	var b book
	e.expect(e.upload(e.admin, p), 201, &b)

	var list struct {
		Files []struct {
			FileKey string `json:"file_key"`
		} `json:"files"`
		Total int `json:"total"`
	}
	// Page 1 with bookHash includes library book and cover.
	e.expect(e.call("GET", "/api/storage/list?bookHash="+b.Hash+"&page=1", alice, nil), 200, &list)
	assert.Equal(t, 2, list.Total)
	assert.Len(t, list.Files, 2)

	// Page 2 with bookHash must NOT duplicate library book/cover.
	e.expect(e.call("GET", "/api/storage/list?bookHash="+b.Hash+"&page=2", alice, nil), 200, &list)
	assert.Equal(t, 2, list.Total)
	assert.Empty(t, list.Files)

	// Search filter applies to library book/cover and updates total accurately.
	e.expect(e.call("GET", "/api/storage/list?bookHash="+b.Hash+"&search=cover.png", alice, nil), 200, &list)
	assert.Equal(t, 1, list.Total)
	require.Len(t, list.Files, 1)
	assert.True(t, strings.HasSuffix(list.Files[0].FileKey, "/cover.png"))

	e.expect(e.call("GET", "/api/storage/list?bookHash="+b.Hash+"&search=no-match-xyz", alice, nil), 200, &list)
	assert.Equal(t, 0, list.Total)
	assert.Empty(t, list.Files)

	// Storage.DownloadURLs batch-signs library book + cover without N+1.
	bookKey := fmt.Sprintf("%s/Readest/Books/%s/book.epub", me.ID, b.Hash)
	covKey := fmt.Sprintf("%s/Readest/Books/%s/cover.png", me.ID, b.Hash)
	var dls struct {
		DownloadUrls map[string]*string `json:"downloadUrls"`
	}
	e.expect(e.call("POST", "/api/storage/download", alice, map[string]any{"fileKeys": []string{bookKey, covKey}}), 200, &dls)
	assert.NotNil(t, dls.DownloadUrls[bookKey])
	assert.NotNil(t, dls.DownloadUrls[covKey])

	// Storage.Put rejects size mismatch with grant.Size (both for existing library book and new object).
	var up struct {
		UploadURL string `json:"uploadUrl"`
	}
	e.expect(e.call("POST", "/api/storage/upload", alice, map[string]any{
		"fileName": "Readest/Books/" + b.Hash + "/dup.epub", "fileSize": len(pBytes), "bookHash": b.Hash,
	}), 200, &up)
	e.expect(e.call("PUT", up.UploadURL, "", []byte("short")), 400, nil)
	e.expect(e.call("PUT", up.UploadURL, "", make([]byte, len(pBytes))), 400, nil)
	e.expect(e.call("PUT", up.UploadURL, "", pBytes), 200, nil)

	e.expect(e.call("POST", "/api/storage/upload", alice, map[string]any{
		"fileName": "Readest/Fonts/a&b c.ttf", "fileSize": 4,
	}), 200, &up)
	e.expect(e.call("PUT", up.UploadURL, "", []byte("TOO_LONG")), 400, nil)
	e.expect(e.call("PUT", up.UploadURL, "", []byte("FONT")), 200, nil)

	// StorageDelete handles unencoded '&' and '+' (space) consistently with StorageDownloadUrl.
	rawKey := me.ID + "/Readest/Fonts/a&b+c.ttf"
	e.expect(e.call("GET", "/api/storage/download?fileKey="+rawKey, alice, nil), 200, nil)
	e.expect(e.call("DELETE", "/api/storage/delete?fileKey="+rawKey, alice, nil), 200, nil)
}

// regression: BE-P2-4 — kosync percentage bounds, tombstone resurrection, and author match.
func TestKosyncValidationResurrectionAndAuthorMatch(t *testing.T) {
	e := newEnv(t)
	p := testutil.WriteEPUB(t, t.TempDir(), "dune.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	var b book
	e.expect(e.upload(e.admin, p), 201, &b)
	var dev struct{ Key, KosyncUsername string }
	e.expect(e.call("POST", "/api/v1/devices", e.admin, map[string]string{"name": "KO"}), 201, &dev)
	h := []string{"x-auth-user", dev.KosyncUsername, "x-auth-key", md5hex(dev.Key)}

	// Percentage out of [0, 1] rejected.
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{
		"document": b.Hash, "progress": "/body/p[1]", "percentage": -0.1, "device": "KO",
	}, h...), 403, nil)
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{
		"document": b.Hash, "progress": "/body/p[1]", "percentage": 1.5, "device": "KO",
	}, h...), 403, nil)

	// Deleted book_configs row is resurrected (DeletedAt cleared) when KOSync mirrors new XPointer.
	var me struct{ ID string }
	e.expect(e.call("GET", "/api/v1/me", e.admin, nil), 200, &me)
	old := time.Now().Add(-time.Minute).UnixMilli()
	require.NoError(t, e.deps.Store.WQ.UpsertConfig(context.Background(), db.UpsertConfigParams{
		UserID: me.ID, BookHash: b.Hash, Progress: new("[90,100]"), CreatedAt: &old, UpdatedAt: &old, DeletedAt: &old,
	}))
	xp := "/body/DocFragment[2]/body/p[1]/text().0"
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{
		"document": b.Hash, "progress": xp, "percentage": 0.25, "device": "KO",
	}, h...), 200, nil)
	cfg, err := e.deps.Store.Q.GetConfig(context.Background(), db.GetConfigParams{UserID: me.ID, BookHash: b.Hash})
	require.NoError(t, err)
	assert.Nil(t, cfg.DeletedAt, "mirror must clear DeletedAt tombstone")
	require.NotNil(t, cfg.Xpointer)
	assert.Equal(t, xp, *cfg.Xpointer)

	// Title match with non-empty mismatched author must NOT link to the book.
	wrongDoc := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{
		"document": wrongDoc, "progress": "/body/p[9]", "percentage": 0.5, "device": "KO",
		"metadata": map[string]any{"title": "Dune", "authors": "Someone Else"},
	}, h...), 200, nil)
	_, err = e.deps.Store.Q.GetKosyncLink(context.Background(), db.GetKosyncLinkParams{UserID: me.ID, Document: wrongDoc})
	assert.Error(t, err, "mismatched author must not create a link")

	// Matching author DOES create the link.
	goodDoc := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{
		"document": goodDoc, "progress": "/body/p[9]", "percentage": 0.5, "device": "KO",
		"metadata": map[string]any{"title": "Dune", "authors": "Frank Herbert"},
	}, h...), 200, nil)
	linkedHash, err := e.deps.Store.Q.GetKosyncLink(context.Background(), db.GetKosyncLinkParams{UserID: me.ID, Document: goodDoc})
	require.NoError(t, err)
	assert.Equal(t, b.Hash, linkedHash)
}

// regression: OPDS cover MIME types, zero totalResults, and nested shelf rel="up".
func TestOPDSComplianceCoverTypeZeroTotalAndNestedUp(t *testing.T) {
	e := newEnv(t)
	p := testutil.WriteEPUB(t, t.TempDir(), "c.epub", testutil.EPUB{Title: "OPDS Book", Author: "A", Cover: true})
	var b book
	e.expect(e.upload(e.admin, p, "shelf", "Fiction/SciFi"), 201, &b)

	get := func(path string) []byte {
		req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
		req.SetBasicAuth("admin", "adminpass")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		return e.expect(resp, 200, nil)
	}

	// Cover links carry explicit MIME type.
	body := get("/opds/books")
	var feed struct {
		Links []struct {
			Rel  string `xml:"rel,attr"`
			Href string `xml:"href,attr"`
		} `xml:"link"`
		Entries []struct {
			Links []struct {
				Rel  string `xml:"rel,attr"`
				Type string `xml:"type,attr"`
			} `xml:"link"`
		} `xml:"entry"`
	}
	require.NoError(t, xml.Unmarshal(body, &feed))
	require.Len(t, feed.Entries, 1)
	foundImg, foundThumb := false, false
	for _, l := range feed.Entries[0].Links {
		if l.Rel == "http://opds-spec.org/image" {
			foundImg = true
			assert.Equal(t, "image/png", l.Type)
		}
		if l.Rel == "http://opds-spec.org/image/thumbnail" {
			foundThumb = true
			assert.Equal(t, "image/png", l.Type)
		}
	}
	assert.True(t, foundImg && foundThumb)

	// 0-result acquisition feed emits <opensearch:totalResults>0</opensearch:totalResults>.
	emptySearch := string(get("/opds/search?q=no-such-title-zzz"))
	assert.Contains(t, emptySearch, "<opensearch:totalResults>0</opensearch:totalResults>")

	// Nested shelf Fiction/SciFi has rel="up" pointing to Fiction; Fiction's up points to /opds/shelves.
	upOf := func(raw []byte) string {
		var f struct {
			Links []struct {
				Rel  string `xml:"rel,attr"`
				Href string `xml:"href,attr"`
			} `xml:"link"`
		}
		require.NoError(t, xml.Unmarshal(raw, &f))
		for _, l := range f.Links {
			if l.Rel == "up" {
				return l.Href
			}
		}
		return ""
	}
	assert.True(t, strings.HasSuffix(upOf(get("/opds/shelves?path="+url.QueryEscape("Fiction/SciFi"))), "/opds/shelves?path=Fiction"))
	assert.True(t, strings.HasSuffix(upOf(get("/opds/shelves?path="+url.QueryEscape("Fiction"))), "/opds/shelves"))
}

// regression: Readest replica cipher envelope validation and ForgetKeys.
func TestReplicaCipherEnvelopeAndForgetKeys(t *testing.T) {
	e := newEnv(t)
	var me struct{ ID string }
	e.expect(e.call("GET", "/api/v1/me", e.admin, nil), 200, &me)
	now := time.Now().UnixMilli()
	hlc := fmt.Sprintf("%013x-%08x-dev1", now, 0)

	// Top-level cipher without v/t is rejected with 422 VALIDATION.
	badRow := map[string]any{
		"user_id": me.ID, "kind": "settings", "replica_id": "s1", "schema_version": 1,
		"fields_jsonb":  map[string]any{"secret": map[string]any{"c": "aa", "i": "bb", "s": "cc", "alg": "AES-GCM", "h": "dd"}},
		"updated_at_ts": hlc,
	}
	var rerr struct{ Code string }
	e.expect(e.call("POST", "/api/sync/replicas", e.admin, map[string]any{"rows": []any{badRow}}), 422, &rerr)
	assert.Equal(t, "VALIDATION", rerr.Code)

	// Cipher nested inside v with top-level t/s succeeds and is removed by DELETE /api/sync/replica-keys.
	goodRow := map[string]any{
		"user_id": me.ID, "kind": "settings", "replica_id": "s1", "schema_version": 1,
		"fields_jsonb": map[string]any{
			"plain":  map[string]any{"v": "hello", "t": hlc, "s": "dev1"},
			"secret": map[string]any{"v": map[string]any{"c": "aa", "i": "bb", "s": "cc", "alg": "AES-GCM", "h": "dd"}, "t": hlc, "s": "dev1"},
		},
		"updated_at_ts": hlc,
	}
	e.expect(e.call("POST", "/api/sync/replicas", e.admin, map[string]any{"rows": []any{goodRow}}), 200, nil)
	e.expect(e.call("DELETE", "/api/sync/replica-keys", e.admin, nil), 200, nil)

	var pulled struct {
		Rows []struct {
			Fields map[string]any `json:"fields_jsonb"`
		} `json:"rows"`
	}
	e.expect(e.call("GET", "/api/sync/replicas?kind=settings", e.admin, nil), 200, &pulled)
	require.Len(t, pulled.Rows, 1)
	assert.Contains(t, pulled.Rows[0].Fields, "plain")
	assert.NotContains(t, pulled.Rows[0].Fields, "secret", "ForgetKeys must drop encrypted fields")
}

// regression: BR-10, BR-11 — stats sanitization and kosync same-ms / clock-skew E2E.
func TestStatsSanitizationAndKosyncSameMsAndSkewE2E(t *testing.T) {
	e := newEnv(t)

	nowSec := float64(time.Now().Unix())
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"statBooks": []map[string]any{{"book_hash": "bstat", "title": "StatsBook", "authors": "A"}},
		"statPages": []map[string]any{
			{"book_hash": "bstat", "page": -1, "start_time": nowSec, "duration": 100},
			{"book_hash": "bstat", "page": 1, "start_time": nowSec, "duration": -50},
			{"book_hash": "bstat", "page": 2, "start_time": nowSec, "duration": 86400*365 + 5},
			{"book_hash": "bstat", "page": 3, "start_time": nowSec, "duration": 42, "total_pages": 100},
		},
	}), 200, nil)
	var sum struct {
		TotalSeconds int64 `json:"totalSeconds"`
		TotalPages   int64 `json:"totalPages"`
	}
	e.expect(e.call("GET", "/api/v1/stats/summary", e.admin, nil), 200, &sum)
	assert.Equal(t, int64(42), sum.TotalSeconds)
	assert.Equal(t, int64(1), sum.TotalPages)
	e.expect(e.call("GET", "/api/v1/stats/daily?from=2000-01-01&to=2025-01-01", e.admin, nil), 400, nil)

	// Setup KOSync device and upload a book.
	ep := testutil.WriteEPUB(t, t.TempDir(), "ks.epub", testutil.EPUB{Title: "KS", Author: "A"})
	var b book
	e.expect(e.upload(e.admin, ep), 201, &b)
	var dev struct {
		Key            string
		KosyncUsername string
	}
	e.expect(e.call("POST", "/api/v1/devices", e.admin, map[string]string{"name": "KR"}), 201, &dev)
	kh := []string{"x-auth-user", dev.KosyncUsername, "x-auth-key", md5hex(dev.Key)}

	// Two consecutive immediate PUTs (may hit same ms) must both mirror to Readest.
	const xp1 = "/body/DocFragment[1]/body/p[1]/text().1"
	const xp2 = "/body/DocFragment[1]/body/p[2]/text().2"
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{"document": b.Hash, "progress": xp1, "percentage": 0.1, "device": "KR"}, kh...), 200, nil)
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{"document": b.Hash, "progress": xp2, "percentage": 0.2, "device": "KR"}, kh...), 200, nil)
	var pull pullResponse
	e.expect(e.call("GET", "/api/sync?since=0&type=configs", e.admin, nil), 200, &pull)
	require.Len(t, pull.Configs, 1)
	assert.Equal(t, xp2, *pull.Configs[0].Xpointer)

	// Extreme skewed Readest updatedAt (+10y) is clamped to ~+60s on push.
	tenYearsLater := float64(time.Now().Add(10 * 365 * 24 * time.Hour).UnixMilli())
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"configs": []map[string]any{{"bookHash": b.Hash, "xpointer": "/body/DocFragment[2]/body/p[1]/text().0", "updatedAt": tenYearsLater}},
	}), 200, nil)
	var fullPull api.ReadestPullResponse
	e.expect(e.call("GET", "/api/sync?since=0&type=configs", e.admin, nil), 200, &fullPull)
	require.Len(t, fullPull.Configs, 1)
	require.NotNil(t, fullPull.Configs[0].UpdatedAt)
	parsedAt, err := time.Parse(time.RFC3339Nano, *fullPull.Configs[0].UpdatedAt)
	require.NoError(t, err)
	assert.Less(t, time.Until(parsedAt), 90*time.Second, "10y skewed Readest timestamp must be clamped near now+60s")
}

// regression: BR-16, BR-17, BR-24 — OPDS nested shelf navigation, URN escaping, page bounds, proxy MaxUpload.
func TestOPDSNestedShelvesURNEscapingAndProxyLimits(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = fmt.Fprintf(w, `<feed><title>%s</title></feed>`, r.URL.RawQuery)
		case "/big":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, strings.Repeat("x", 300))
		}
	}))
	defer upstream.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})

	ep := testutil.WriteEPUB(t, t.TempDir(), "sub.epub", testutil.EPUB{Title: "CatBook", Author: "A", Subjects: []string{"Sci Fi"}})
	var b book
	e.expect(e.upload(e.admin, ep, "shelf", "Cat/Sub"), 201, &b)
	e.expect(e.call("PUT", "/api/v1/books/"+b.Hash+"/state", e.admin, map[string]any{"readingStatus": "reading"}), 200, nil)

	opdsGet := func(path string) (int, string, []byte) {
		req, err := http.NewRequest("GET", e.srv.URL+path, nil)
		require.NoError(t, err)
		req.SetBasicAuth("admin", "adminpass")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), raw
	}

	// Non-root parent shelf with 0 direct books and sub-shelves serves Navigation feed without opensearch:totalResults.
	code, ct, catBody := opdsGet("/opds/shelves?path=Cat")
	assert.Equal(t, 200, code)
	assert.Contains(t, ct, "kind=navigation")
	assert.NotContains(t, string(catBody), "opensearch:totalResults")

	// Leaf shelf Cat/Sub has rel="up" pointing to Cat with Navigation type matching Cat's actual feed type.
	code, _, subBody := opdsGet("/opds/shelves?path=" + url.QueryEscape("Cat/Sub"))
	assert.Equal(t, 200, code)
	var subFeed struct {
		Links []struct {
			Rel  string `xml:"rel,attr"`
			Href string `xml:"href,attr"`
			Type string `xml:"type,attr"`
		} `xml:"link"`
	}
	require.NoError(t, xml.Unmarshal(subBody, &subFeed))
	for _, l := range subFeed.Links {
		if l.Rel == "up" {
			assert.Contains(t, l.Href, "/opds/shelves?path=Cat")
			assert.Contains(t, l.Type, "kind=navigation")
		}
	}

	// URN escaping for tags/search and composite ID/Title for filtered /opds/books.
	_, _, tagsBody := opdsGet("/opds/tags")
	assert.Contains(t, string(tagsBody), "urn:bookroom:tag:Sci%20Fi")
	_, _, searchBody := opdsGet("/opds/search?q=hello%20world")
	assert.Contains(t, string(searchBody), "urn:bookroom:search:hello%20world")
	_, _, booksBody := opdsGet("/opds/books?sort=title&status=reading&tag=" + url.QueryEscape("Sci Fi"))
	assert.Contains(t, string(booksBody), "<id>urn:bookroom:books:sort:title:status:reading:tag:Sci%20Fi</id>")

	// OPDS page > 1_000_000 returns 400.
	code, _, _ = opdsGet("/opds/books?page=1000001")
	assert.Equal(t, 400, code)

	// /api/opds/proxy preserves unencoded c++ in query while decoding percent-encoded https%3A URL.
	raw := e.expect(e.call("GET", "/api/opds/proxy?url="+upstream.URL+"/feed?q=c++&headers=%7B%7D", e.admin, nil), 200, nil)
	assert.Contains(t, string(raw), "q=c++")
	encRaw := e.expect(e.call("GET", "/api/opds/proxy?url="+url.QueryEscape(upstream.URL+"/feed?q=ok"), e.admin, nil), 200, nil)
	assert.Contains(t, string(encRaw), "q=ok")

	// /api/opds/proxy enforces MaxUpload limit (413 on oversized stream).
	e.deps.Cfg.MaxUpload = 100
	e.expect(e.call("GET", "/api/opds/proxy?stream=true&url="+url.QueryEscape(upstream.URL+"/big"), e.admin, nil), 413, nil)
}
