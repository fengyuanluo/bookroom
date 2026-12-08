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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/proxy"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestUpstreamStatsSyncContracts(t *testing.T) {
	e := newEnv(t)
	const bh = "11112222333344445555666677778888"
	start := time.Now().Add(-3 * time.Hour).Unix()

	// UPSTREAM-02 & UPSTREAM-04: ext preserved when longer duplicate omits ext; NUL stripped from stat_books.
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

	// UPSTREAM-03: Delete stat_book stamps server time; live push from stale device must NOT clear deleted_at.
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

func TestStorageListPaginationSearchAndPutSizeCheck(t *testing.T) {
	e := newEnv(t)
	_, alice := e.user("alice")
	var me struct{ ID string }
	e.expect(e.call("GET", "/api/v1/me", alice, nil), 200, &me)

	// Upload a book with a cover into the library.
	p := testutil.WriteEPUB(t, t.TempDir(), "s.epub", testutil.EPUB{Title: "S", Author: "A", Cover: true})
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
		"fileName": "Readest/Books/" + b.Hash + "/dup.epub", "fileSize": 100, "bookHash": b.Hash,
	}), 200, &up)
	e.expect(e.call("PUT", up.UploadURL, "", []byte("short")), 400, nil)
	e.expect(e.call("PUT", up.UploadURL, "", make([]byte, 100)), 200, nil)

	e.expect(e.call("POST", "/api/storage/upload", alice, map[string]any{
		"fileName": "Readest/Fonts/a&b c.ttf", "fileSize": 4,
	}), 200, &up)
	e.expect(e.call("PUT", up.UploadURL, "", []byte("TOO_LONG")), 400, nil)
	e.expect(e.call("PUT", up.UploadURL, "", []byte("FONT")), 200, nil)

	// BE-P3-1: StorageDelete handles unencoded '&' and '+' (space) consistently with StorageDownloadUrl.
	rawKey := me.ID + "/Readest/Fonts/a&b+c.ttf"
	e.expect(e.call("GET", "/api/storage/download?fileKey="+rawKey, alice, nil), 200, nil)
	e.expect(e.call("DELETE", "/api/storage/delete?fileKey="+rawKey, alice, nil), 200, nil)
}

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

	// BE-P2-4: Title match with non-empty mismatched author must NOT link to the book.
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

func TestTrustedProxiesBaseURLAndMiscEndpoints(t *testing.T) {
	e := newEnv(t)

	// SEC-P1-4: Without TrustedProxies, X-Forwarded-Proto/Host headers are ignored.
	var up struct {
		UploadURL string `json:"uploadUrl"`
	}
	e.expect(e.call("POST", "/api/storage/upload", e.admin, map[string]any{"fileName": "a.txt", "fileSize": 1},
		"X-Forwarded-Proto", "https", "X-Forwarded-Host", "evil.example.com"), 200, &up)
	assert.NotContains(t, up.UploadURL, "evil.example.com")
	assert.True(t, strings.HasPrefix(up.UploadURL, e.srv.URL+"/"))

	// With TrustedProxies=127.0.0.1, valid X-Forwarded-Proto/Host are honored; invalid ones rejected.
	e.deps.Cfg.TrustedProxies = []string{"127.0.0.1"}
	trustedSrv := newServer(t, e)
	e.expect(e.call("POST", trustedSrv+"/api/storage/upload", e.admin, map[string]any{"fileName": "b.txt", "fileSize": 1},
		"X-Forwarded-Proto", "https", "X-Forwarded-Host", "books.example.com:8443"), 200, &up)
	assert.True(t, strings.HasPrefix(up.UploadURL, "https://books.example.com:8443/"))

	for _, badHost := range []string{"evil.com@good.com", "evil.com/path", "evil.com?x=1", "evil.com#x", "a.com,b.com"} {
		e.expect(e.call("POST", trustedSrv+"/api/storage/upload", e.admin, map[string]any{"fileName": "c.txt", "fileSize": 1},
			"X-Forwarded-Host", badHost), 200, &up)
		assert.NotContains(t, up.UploadURL, "evil.com", badHost)
		assert.NotContains(t, up.UploadURL, "a.com", badHost)
	}

	// BE-P2-1: GotrueLogout accepts global/local/others, revokes refresh tokens, rejects bogus scope.
	var sess struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	e.expect(e.call("POST", "/auth/v1/token?grant_type=password", "", map[string]string{"email": "admin", "password": "adminpass"}), 200, &sess)
	e.expect(e.call("POST", "/auth/v1/logout?scope=bogus", sess.AccessToken, nil), 400, nil)
	e.expect(e.call("POST", "/auth/v1/logout?scope=local", sess.AccessToken, nil), 204, nil)
	e.expect(e.call("POST", "/auth/v1/token?grant_type=refresh_token", "", map[string]string{"refresh_token": sess.RefreshToken}), 401, nil)

	// BE-P2-5: GetStatsBooks accepts tz query parameter and validates it.
	e.expect(e.call("GET", "/api/v1/stats/books?tz=Asia/Shanghai", e.admin, nil), 200, nil)
	e.expect(e.call("GET", "/api/v1/stats/books?tz=Mars/Base", e.admin, nil), 400, nil)

	// BE-P3-1: opdsProxyRequest ignores foo_url= before url=.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = io.WriteString(w, `<feed><title>OK</title></feed>`)
	}))
	defer upstream.Close()
	pxEnv := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})
	body := pxEnv.expect(pxEnv.call("GET", "/api/opds/proxy?foo_url=http://ignored.invalid&url="+url.QueryEscape(upstream.URL+"/feed"), pxEnv.admin, nil), 200, nil)
	assert.Equal(t, `<feed><title>OK</title></feed>`, string(body))

	// BE-P3-1: serveWeb allows /opds-guide SPA route while blocking /opds/missing.
	web := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(web, "index.html"), []byte("<html>spa</html>"), 0o644))
	e.deps.Cfg.WebDir = web
	webSrv := newServer(t, e)
	resp, err := http.Get(webSrv + "/opds-guide")
	require.NoError(t, err)
	assert.Equal(t, "<html>spa</html>", string(e.expect(resp, 200, nil)))
	resp, err = http.Get(webSrv + "/opds/does-not-exist")
	require.NoError(t, err)
	e.expect(resp, 404, nil)
}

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

func TestListBooksSearchMatchesTags(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	// Upload a book whose title, author, and series do not contain "修真" or "SciFi",
	// only its tags do.
	p1 := testutil.WriteEPUB(t, dir, "xianxia.epub", testutil.EPUB{
		Title:    "青莲剑歌",
		Author:   "墨白",
		Subjects: []string{"古典修真", "SpaceOpera"},
	})
	p2 := testutil.WriteEPUB(t, dir, "other.epub", testutil.EPUB{
		Title:    "百年孤独",
		Author:   "加西亚·马尔克斯",
		Subjects: []string{"魔幻现实主义"},
	})
	var b1, b2 book
	e.expect(e.upload(e.admin, p1), 201, &b1)
	e.expect(e.upload(e.admin, p2), 201, &b2)

	var page struct {
		Items []book
		Total int
	}
	// Substring Chinese tag match.
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("修真"), e.admin, nil), 200, &page)
	require.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, b1.Hash, page.Items[0].Hash)

	// Case-insensitive ASCII tag substring match.
	e.expect(e.call("GET", "/api/v1/books?q=spaceopera", e.admin, nil), 200, &page)
	require.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, b1.Hash, page.Items[0].Hash)

	// Non-matching query returns 0.
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("克苏鲁"), e.admin, nil), 200, &page)
	assert.Equal(t, 0, page.Total)
	assert.Empty(t, page.Items)
}
