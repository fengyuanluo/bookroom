package httpapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/proxy"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestWorksAutoGroupingAndProjectionInvariants(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	// 1. Upload EPUB -> creates Work W1.
	epub1Path := testutil.WriteEPUB(t, dir, "santi_orig.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", ISBN: "9787536692930", Cover: true, Salt: "orig",
	})
	var bEpub1 api.Book
	e.expect(e.upload(e.admin, epub1Path), 201, &bEpub1)
	require.NotNil(t, bEpub1.WorkId)
	workID := *bEpub1.WorkId
	assert.Regexp(t, `^wk_[0-9a-f]{32}$`, workID)
	assert.Nil(t, bEpub1.AvailableFormats, "main library Book must never populate availableFormats")
	require.NotNil(t, bEpub1.Files)
	require.Len(t, *bEpub1.Files, 1)

	// 2. Upload PDF of same title + author -> auto-groups into W1.
	pdfPath := testutil.WriteFile(t, dir, "《三体》作者：刘慈欣.pdf", []byte("%PDF-1.7\n1 0 obj<<>>endobj\n"))
	var bPdf api.Book
	e.expect(e.upload(e.admin, pdfPath), 201, &bPdf)
	require.NotNil(t, bPdf.WorkId)
	assert.Equal(t, workID, *bPdf.WorkId)
	assert.Equal(t, api.BookFormat("PDF"), bPdf.Format, "upload response projects the uploaded file itself")

	// 3. Upload a second EPUB with nationality prefix "[中] 刘慈欣" and extra description -> auto-groups & fills empty unlocked description.
	time.Sleep(5 * time.Millisecond)
	epub2Path := testutil.WriteEPUB(t, dir, "santi_proofread.epub", testutil.EPUB{
		Title: "三体", Author: "[中] 刘慈欣", Description: "地球往事精校版", Salt: "proofread",
	})
	var bEpub2 api.Book
	e.expect(e.upload(e.admin, epub2Path), 201, &bEpub2)
	require.NotNil(t, bEpub2.WorkId)
	assert.Equal(t, workID, *bEpub2.WorkId)
	assert.Equal(t, bEpub2.Hash, bEpub2.Hash)
	require.NotNil(t, bEpub2.Description)
	assert.Equal(t, "地球往事精校版", *bEpub2.Description)

	// 4. Anti-collision guards:
	//    a) Box-set volume 2 sharing the same ISBN must NOT merge into W1.
	vol2Path := testutil.WriteEPUB(t, dir, "santi_vol2.epub", testutil.EPUB{
		Title: "三体 2：黑暗森林", Author: "刘慈欣", ISBN: "9787536692930", Series: "三体", SeriesIndex: "2", Salt: "vol2",
	})
	var bVol2 api.Book
	e.expect(e.upload(e.admin, vol2Path), 201, &bVol2)
	require.NotNil(t, bVol2.WorkId)
	assert.NotEqual(t, workID, *bVol2.WorkId, "distinct volume sharing box-set ISBN must not merge")

	//    b) Anonymous / empty author must NOT merge into W1.
	anonPath := testutil.WriteEPUB(t, dir, "santi_anon.epub", testutil.EPUB{
		Title: "三体", Author: "佚名", Salt: "anon",
	})
	var bAnon api.Book
	e.expect(e.upload(e.admin, anonPath), 201, &bAnon)
	require.NotNil(t, bAnon.WorkId)
	assert.NotEqual(t, workID, *bAnon.WorkId, "blacklisted/anonymous author must not auto-group")

	// 5. Top-level projection invariants:
	//    - Single-file routes (`/api/v1/books/{hash}`) ALWAYS project `{hash}` itself.
	var gotPdf api.Book
	e.expect(e.call("GET", "/api/v1/books/"+bPdf.Hash, e.admin, nil), 200, &gotPdf)
	assert.Equal(t, bPdf.Hash, gotPdf.Hash)
	assert.Equal(t, api.BookFormat("PDF"), gotPdf.Format)
	assert.Nil(t, gotPdf.AvailableFormats)
	require.NotNil(t, gotPdf.Files)
	require.Len(t, *gotPdf.Files, 3)
	assert.True(t, (*gotPdf.Files)[0].IsPrimary)
	assert.Equal(t, api.BookFormat("EPUB"), (*gotPdf.Files)[0].Format, "primary EPUB comes first in files[]")

	var patchedPdf api.Book
	e.expect(e.call("PATCH", "/api/v1/books/"+bPdf.Hash, e.admin, map[string]any{"publisher": "重庆出版社"}), 200, &patchedPdf)
	assert.Equal(t, bPdf.Hash, patchedPdf.Hash, "PATCH /api/v1/books/{hash} must project {hash}")
	assert.Equal(t, api.BookFormat("PDF"), patchedPdf.Format)

	//    - Work route (`GET /api/v1/works/{workId}`) projects primary file (newest EPUB `bEpub2`).
	var gotWork api.Book
	e.expect(e.call("GET", "/api/v1/works/"+workID, e.admin, nil), 200, &gotWork)
	assert.Equal(t, bEpub2.Hash, gotWork.Hash)
	assert.Equal(t, api.BookFormat("EPUB"), gotWork.Format)
	assert.Nil(t, gotWork.AvailableFormats)

	//    - Collection route with `format=PDF` projects the PDF representative!
	var pdfPage api.BookPage
	e.expect(e.call("GET", "/api/v1/books?format=PDF", e.admin, nil), 200, &pdfPage)
	require.Equal(t, 1, pdfPage.Total)
	require.Len(t, pdfPage.Items, 1)
	assert.Equal(t, bPdf.Hash, pdfPage.Items[0].Hash)
	assert.Equal(t, api.BookFormat("PDF"), pdfPage.Items[0].Format)
	assert.Nil(t, pdfPage.Items[0].AvailableFormats)

	//    - Legacy `h`-keyed cursor is rejected with 400 Bad Request ([R1-10]).
	legacyCursor := base64.RawURLEncoding.EncodeToString([]byte(`{"s":"added","d":true,"n":1700000000000,"h":"` + bPdf.Hash + `"}`))
	e.expect(e.call("GET", "/api/v1/books?cursor="+url.QueryEscape(legacyCursor), e.admin, nil), 400, nil)
}

func TestWorksCoverPutDeleteAndSyncPropagation(t *testing.T) {
	e := newEnv(t)
	_, alice := e.user("alice")
	dir := t.TempDir()

	epubPath := testutil.WriteEPUB(t, dir, "cover_test.epub", testutil.EPUB{
		Title: "封面测试", Author: "测试作者", Cover: true,
	})
	pdfPath := testutil.WriteFile(t, dir, "《封面测试》作者：测试作者.pdf", []byte("%PDF-1.7\n1 0 obj<<>>endobj\n"))

	var bEpub, bPdf api.Book
	e.expect(e.upload(e.admin, epubPath), 201, &bEpub)
	e.expect(e.upload(e.admin, pdfPath), 201, &bPdf)
	require.Equal(t, *bEpub.WorkId, *bPdf.WorkId)

	// Materialize both formats into Alice's Readest sync table.
	now := time.Now().UnixMilli()
	e.expect(e.call("POST", "/api/sync", alice, map[string]any{
		"books": []map[string]any{
			{"hash": bEpub.Hash, "title": "封面测试", "format": "EPUB", "groupName": "在读", "groupUpdatedAt": now, "updatedAt": now, "createdAt": now},
			{"hash": bPdf.Hash, "title": "封面测试", "format": "PDF", "groupName": "在读", "groupUpdatedAt": now, "updatedAt": now, "createdAt": now},
		},
	}), 200, nil)

	// Guard checks on PUT / DELETE cover:
	pngBytes := append(testutil.PNG(t), []byte("CUSTOM-COVER-MARKER")...)
	e.expect(e.call("PUT", "/api/v1/books/"+bPdf.Hash+"/cover", alice, pngBytes, "Content-Type", "image/png"), 403, nil)
	e.expect(e.call("DELETE", "/api/v1/books/"+bPdf.Hash+"/cover", alice, nil), 403, nil)
	e.expect(e.call("PUT", "/api/v1/books/not-a-valid-hash/cover", e.admin, pngBytes, "Content-Type", "image/png"), 400, nil)
	e.expect(e.call("PUT", "/api/v1/books/"+bPdf.Hash+"/cover", e.admin, []byte{}, "Content-Type", "image/png"), 400, nil)

	// >10 MiB cover returns 413 without buffering unlimited payload.
	oversized := make([]byte, (10<<20)+1)
	copy(oversized, pngBytes)
	e.expect(e.call("PUT", "/api/v1/books/"+bPdf.Hash+"/cover", e.admin, oversized, "Content-Type", "image/png"), 413, nil)

	// Unsupported Content-Type header (with parameters) -> 415; spoofed image/png or octet-stream with HTML/text -> 415.
	e.expect(e.call("PUT", "/api/v1/books/"+bPdf.Hash+"/cover", e.admin, []byte("<html>fake</html>"), "Content-Type", "text/html; charset=utf-8"), 415, nil)
	e.expect(e.call("PUT", "/api/v1/books/"+bPdf.Hash+"/cover", e.admin, []byte("plain text not an image"), "Content-Type", "image/png"), 415, nil)
	e.expect(e.call("PUT", "/api/v1/books/"+bPdf.Hash+"/cover", e.admin, []byte("<!DOCTYPE html><html></html>"), "Content-Type", "application/octet-stream"), 415, nil)

	// Valid PUT cover on secondary PDF hash updates work cover, locks "cover", projects PDF hash, and propagates to sibling EPUB.
	var afterPut api.Book
	e.expect(e.call("PUT", "/api/v1/books/"+bPdf.Hash+"/cover", e.admin, pngBytes, "Content-Type", "image/png; charset=binary"), 200, &afterPut)
	assert.Equal(t, bPdf.Hash, afterPut.Hash)
	assert.True(t, afterPut.HasCover)
	assert.Contains(t, afterPut.LockedFields, string(api.MetadataFieldCover))

	gotCov := e.expect(e.call("GET", "/api/v1/books/"+bEpub.Hash+"/cover", alice, nil), 200, nil)
	assert.Equal(t, pngBytes, gotCov)

	var pull struct {
		Books []struct {
			BookHash  string  `json:"book_hash"`
			CoverHash *string `json:"cover_hash"`
		} `json:"books"`
	}
	e.expect(e.call("GET", "/api/sync?since=0&type=books", alice, nil), 200, &pull)
	require.Len(t, pull.Books, 2)
	for _, row := range pull.Books {
		require.NotNil(t, row.CoverHash, "cover_hash propagated to %s", row.BookHash)
	}

	// DELETE cover clears cover on work, keeps "cover" locked, 404s cover endpoint, and propagates cover_hash == null to Readest sync!
	var afterDel api.Book
	e.expect(e.call("DELETE", "/api/v1/books/"+bPdf.Hash+"/cover", e.admin, nil), 200, &afterDel)
	assert.Equal(t, bPdf.Hash, afterDel.Hash)
	assert.False(t, afterDel.HasCover)
	assert.Contains(t, afterDel.LockedFields, string(api.MetadataFieldCover))
	e.expect(e.call("GET", "/api/v1/books/"+bEpub.Hash+"/cover", alice, nil), 404, nil)

	e.expect(e.call("GET", "/api/sync?since=0&type=books", alice, nil), 200, &pull)
	require.Len(t, pull.Books, 2)
	for _, row := range pull.Books {
		assert.Nil(t, row.CoverHash, "DELETE cover must clear cover_hash to null on %s", row.BookHash)
	}
}

func TestWorksPrimaryPinning(t *testing.T) {
	e := newEnv(t)
	_, alice := e.user("alice")
	dir := t.TempDir()

	// Upload TXT first, then EPUB -> automatic priority promotes EPUB to primary.
	txtPath := testutil.WriteFile(t, dir, "《沙丘》作者：弗兰克·赫伯特.txt", []byte("第一章 卡拉丹\n\n保罗醒来。\n"))
	epubPath := testutil.WriteEPUB(t, dir, "dune_zh.epub", testutil.EPUB{Title: "沙丘", Author: "弗兰克·赫伯特"})
	otherPath := testutil.WriteEPUB(t, dir, "other.epub", testutil.EPUB{Title: "基地", Author: "阿西莫夫"})

	var bTxt, bEpub, bOther api.Book
	e.expect(e.upload(e.admin, txtPath), 201, &bTxt)
	e.expect(e.upload(e.admin, epubPath), 201, &bEpub)
	e.expect(e.upload(e.admin, otherPath), 201, &bOther)
	workID := *bTxt.WorkId
	require.Equal(t, workID, *bEpub.WorkId)

	var w api.Book
	e.expect(e.call("GET", "/api/v1/works/"+workID, e.admin, nil), 200, &w)
	assert.Equal(t, bEpub.Hash, w.Hash, "EPUB auto-selected over TXT")

	// Non-admin 403; hash belonging to another work 404.
	e.expect(e.call("PUT", "/api/v1/works/"+workID+"/primary", alice, map[string]any{"hash": bTxt.Hash}), 403, nil)
	e.expect(e.call("PUT", "/api/v1/works/"+workID+"/primary", e.admin, map[string]any{"hash": bOther.Hash}), 404, nil)

	// Pin TXT as primary.
	var pinned api.Book
	e.expect(e.call("PUT", "/api/v1/works/"+workID+"/primary", e.admin, map[string]any{"hash": bTxt.Hash}), 200, &pinned)
	assert.Equal(t, bTxt.Hash, pinned.Hash)
	require.NotNil(t, pinned.Files)
	assert.Equal(t, bTxt.Hash, (*pinned.Files)[0].Hash)
	assert.True(t, (*pinned.Files)[0].IsPrimary)
	assert.True(t, (*pinned.Files)[0].IsPinned)

	// Unpin (`{"hash": null}`) restores automatic EPUB priority.
	var unpinned api.Book
	e.expect(e.call("PUT", "/api/v1/works/"+workID+"/primary", e.admin, map[string]any{"hash": nil}), 200, &unpinned)
	assert.Equal(t, bEpub.Hash, unpinned.Hash)
	require.NotNil(t, unpinned.Files)
	assert.Equal(t, bEpub.Hash, (*unpinned.Files)[0].Hash)
	assert.True(t, (*unpinned.Files)[0].IsPrimary)
	assert.False(t, (*unpinned.Files)[0].IsPinned)
}

func TestWorksMoveSplitAndShelfPreservation(t *testing.T) {
	e := newEnv(t)
	_, alice := e.user("alice")
	dir := t.TempDir()

	// Single-file work self-split returns 409 Conflict.
	soloPath := testutil.WriteEPUB(t, dir, "solo.epub", testutil.EPUB{Title: "孤独之书", Author: "独行者"})
	var solo api.Book
	e.expect(e.upload(e.admin, soloPath), 201, &solo)
	e.expect(e.call("POST", "/api/v1/books/"+solo.Hash+"/move", alice, map[string]any{}), 403, nil)
	e.expect(e.call("POST", "/api/v1/books/"+solo.Hash+"/move", e.admin, map[string]any{"targetWorkId": nil}), 409, nil)

	// Multi-file work: EPUB + TXT.
	epubPath := testutil.WriteEPUB(t, dir, "main.epub", testutil.EPUB{Title: "合集作品", Author: "名家"})
	txtPath := testutil.WriteFile(t, dir, "《合集作品》作者：名家.txt", []byte("楔子 独立文本\n\n正文内容。\n"))
	var bEpub, bTxt api.Book
	e.expect(e.upload(e.admin, epubPath), 201, &bEpub)
	e.expect(e.upload(e.admin, txtPath), 201, &bTxt)
	origWorkID := *bEpub.WorkId
	require.Equal(t, origWorkID, *bTxt.WorkId)

	// Admin edits the shared work title so we can verify splitting TXT re-parses TXT's own filename metadata!
	e.expect(e.call("PATCH", "/api/v1/books/"+bEpub.Hash, e.admin, map[string]any{"title": "管理员改名后的作品"}), 200, nil)

	// Alice ONLY holds TXT in her Readest books table on shelf "私藏" with readingStatus "reading".
	now := time.Now().UnixMilli()
	e.expect(e.call("POST", "/api/sync", alice, map[string]any{
		"books": []map[string]any{{
			"hash": bTxt.Hash, "title": "合集作品", "format": "TXT",
			"groupName": "私藏", "groupUpdatedAt": now,
			"readingStatus": "reading", "readingStatusUpdatedAt": now,
			"updatedAt": now, "createdAt": now,
		}},
	}), 200, nil)

	// Split TXT into a new independent work (with empty/null targetWorkId).
	var splitTxt api.Book
	e.expect(e.call("POST", "/api/v1/books/"+bTxt.Hash+"/move", e.admin, nil), 200, &splitTxt)
	assert.Equal(t, bTxt.Hash, splitTxt.Hash)
	require.NotNil(t, splitTxt.WorkId)
	splitWorkID := *splitTxt.WorkId
	assert.NotEqual(t, origWorkID, splitWorkID)
	assert.Equal(t, "合集作品", splitTxt.Title, "split file re-parses its own embedded/filename metadata")

	// Alice's shelf & reading status were preserved on `origWorkID` by auto-materializing onto surviving EPUB!
	var aliceOrigWork, aliceSplitWork api.Book
	e.expect(e.call("GET", "/api/v1/works/"+origWorkID, alice, nil), 200, &aliceOrigWork)
	require.NotNil(t, aliceOrigWork.State.Shelf)
	assert.Equal(t, "私藏", *aliceOrigWork.State.Shelf)
	require.NotNil(t, aliceOrigWork.State.ReadingStatus)
	assert.Equal(t, api.ReadingStatus("reading"), *aliceOrigWork.State.ReadingStatus)

	e.expect(e.call("GET", "/api/v1/works/"+splitWorkID, alice, nil), 200, &aliceSplitWork)
	require.NotNil(t, aliceSplitWork.State.Shelf)
	assert.Equal(t, "私藏", *aliceSplitWork.State.Shelf)

	// Move TXT into `solo.WorkId` -> non-existent target 404, valid target 200 and cleans up emptied `splitWorkID`.
	e.expect(e.call("POST", "/api/v1/books/"+bTxt.Hash+"/move", e.admin, map[string]any{
		"targetWorkId": "wk_00000000000000000000000000000000",
	}), 404, nil)

	var movedTxt api.Book
	e.expect(e.call("POST", "/api/v1/books/"+bTxt.Hash+"/move", e.admin, map[string]any{
		"targetWorkId": *solo.WorkId,
	}), 200, &movedTxt)
	assert.Equal(t, bTxt.Hash, movedTxt.Hash)
	assert.Equal(t, *solo.WorkId, *movedTxt.WorkId)
	e.expect(e.call("GET", "/api/v1/works/"+splitWorkID, e.admin, nil), 404, nil)
}

func TestDeleteBookVsDeleteWork(t *testing.T) {
	e := newEnv(t)
	aliceID, alice := e.user("alice")
	dir := t.TempDir()

	// Create multi-file work (EPUB + PDF), pin EPUB, link KOSync to EPUB, and put only EPUB on Alice's shelf.
	epubPath := testutil.WriteEPUB(t, dir, "del_epub.epub", testutil.EPUB{Title: "双版本删书", Author: "作者甲"})
	pdfPath := testutil.WriteFile(t, dir, "《双版本删书》作者：作者甲.pdf", []byte("%PDF-1.7\n1 0 obj<<>>endobj\n"))
	var bEpub, bPdf api.Book
	e.expect(e.upload(e.admin, epubPath), 201, &bEpub)
	e.expect(e.upload(e.admin, pdfPath), 201, &bPdf)
	workID := *bEpub.WorkId
	require.Equal(t, workID, *bPdf.WorkId)

	e.expect(e.call("PUT", "/api/v1/works/"+workID+"/primary", e.admin, map[string]any{"hash": bEpub.Hash}), 200, nil)

	// Link KOSync document to bEpub.Hash for Alice.
	var dev struct{ Key, KosyncUsername string }
	e.expect(e.call("POST", "/api/v1/devices", alice, map[string]string{"name": "Kobo"}), 201, &dev)
	kh := []string{"x-auth-user", dev.KosyncUsername, "x-auth-key", md5hex(dev.Key)}
	const koDoc = "cccccccccccccccccccccccccccccccc"
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{
		"document": koDoc, "progress": "/body/DocFragment[1]/body/p[1]/text().0", "percentage": 0.3, "device": "Kobo",
		"metadata": map[string]any{"title": "双版本删书", "authors": "作者甲"},
	}, kh...), 200, nil)
	linked, err := e.deps.Store.Q.GetKosyncLink(context.Background(), db.GetKosyncLinkParams{UserID: aliceID, Document: koDoc})
	require.NoError(t, err)
	assert.Equal(t, bEpub.Hash, linked)

	// Alice shelves only EPUB via Readest sync.
	now := time.Now().UnixMilli()
	e.expect(e.call("POST", "/api/sync", alice, map[string]any{
		"books": []map[string]any{{
			"hash": bEpub.Hash, "title": "双版本删书", "format": "EPUB",
			"groupName": "必读", "groupUpdatedAt": now, "updatedAt": now, "createdAt": now,
		}},
	}), 200, nil)

	// 1. DELETE /api/v1/books/{epubHash} deletes ONLY the EPUB file:
	//    - primary_hash advances to PDF & pinned_hash cleared;
	//    - kosync_links for epubHash deleted;
	//    - Alice's "必读" shelf is automatically preserved onto surviving PDF!
	e.expect(e.call("DELETE", "/api/v1/books/"+bEpub.Hash, e.admin, nil), 204, nil)
	e.expect(e.call("GET", "/api/v1/books/"+bEpub.Hash, e.admin, nil), 404, nil)
	_, err = e.deps.Store.Q.GetKosyncLink(context.Background(), db.GetKosyncLinkParams{UserID: aliceID, Document: koDoc})
	assert.Error(t, err, "kosync_links for deleted file must be cleaned up")

	var surviving api.Book
	e.expect(e.call("GET", "/api/v1/works/"+workID, alice, nil), 200, &surviving)
	assert.Equal(t, bPdf.Hash, surviving.Hash)
	require.NotNil(t, surviving.Files)
	require.Len(t, *surviving.Files, 1)
	assert.False(t, (*surviving.Files)[0].IsPinned)
	require.NotNil(t, surviving.State.Shelf)
	assert.Equal(t, "必读", *surviving.State.Shelf, "user shelf must survive single-file deletion via sibling materialization")

	// Deleting the last remaining file deletes the work too.
	e.expect(e.call("DELETE", "/api/v1/books/"+bPdf.Hash, e.admin, nil), 204, nil)
	e.expect(e.call("GET", "/api/v1/works/"+workID, e.admin, nil), 404, nil)

	// 2. DELETE /api/v1/works/{workId} removes an entire multi-file work in one shot.
	ep2 := testutil.WriteEPUB(t, dir, "w2.epub", testutil.EPUB{Title: "整部删除", Author: "作者乙", Cover: true})
	tx2 := testutil.WriteFile(t, dir, "《整部删除》作者：作者乙.txt", []byte("正文内容"))
	var w2Epub, w2Txt api.Book
	e.expect(e.upload(e.admin, ep2, "shelf", "待删"), 201, &w2Epub)
	e.expect(e.upload(e.admin, tx2), 201, &w2Txt)
	workID2 := *w2Epub.WorkId
	require.Equal(t, workID2, *w2Txt.WorkId)

	e.expect(e.call("DELETE", "/api/v1/works/"+workID2, alice, nil), 403, nil)
	e.expect(e.call("DELETE", "/api/v1/works/wk_00000000000000000000000000000000", e.admin, nil), 404, nil)
	e.expect(e.call("DELETE", "/api/v1/works/"+workID2, e.admin, nil), 204, nil)
	e.expect(e.call("GET", "/api/v1/works/"+workID2, e.admin, nil), 404, nil)
	e.expect(e.call("GET", "/api/v1/books/"+w2Epub.Hash, e.admin, nil), 404, nil)
	e.expect(e.call("GET", "/api/v1/books/"+w2Txt.Hash, e.admin, nil), 404, nil)
}

func TestDuplicateWorksScanAndMerge(t *testing.T) {
	e := newEnv(t)
	_, alice := e.user("alice")
	dir := t.TempDir()

	// Cluster 1 (high confidence title_author created via post-ingest metadata edit):
	// wTarget has pinned TXT & locked title; wSource has EPUB, cover, description, tags, and locked publisher.
	pT := testutil.WriteFile(t, dir, "《初名甲》作者：猫腻.txt", []byte("第一章 澹州\n\n范闲醒来。\n"))
	pS := testutil.WriteEPUB(t, dir, "qyn_src.epub", testutil.EPUB{
		Title: "庆余年", Author: "猫腻", Description: "少年范闲的成长史", Subjects: []string{"权谋", "架空"}, Cover: true,
	})
	var bTarget, bSource api.Book
	e.expect(e.upload(e.admin, pT, "shelf", "网文"), 201, &bTarget)
	e.expect(e.upload(e.admin, pS), 201, &bSource)
	wTarget := *bTarget.WorkId
	wSource := *bSource.WorkId
	require.NotEqual(t, wTarget, wSource)

	// Pin bTarget's TXT on wTarget, pin bSource's EPUB on wSource, lock publisher on wSource, and rename wTarget to "庆余年" so they form a duplicate cluster!
	e.expect(e.call("PUT", "/api/v1/works/"+wTarget+"/primary", e.admin, map[string]any{"hash": bTarget.Hash}), 200, nil)
	e.expect(e.call("PUT", "/api/v1/works/"+wSource+"/primary", e.admin, map[string]any{"hash": bSource.Hash}), 200, nil)
	e.expect(e.call("PATCH", "/api/v1/books/"+bSource.Hash, e.admin, map[string]any{"publisher": "人民文学出版社"}), 200, nil)
	e.expect(e.call("PATCH", "/api/v1/books/"+bTarget.Hash, e.admin, map[string]any{"title": "庆余年", "tags": []string{"经典"}}), 200, nil)

	// Cluster 2 (medium confidence edition_title: "雪中悍刀行" vs "雪中悍刀行（精校版）" by "烽火戏诸侯"):
	pEd1 := testutil.WriteEPUB(t, dir, "xz_raw.epub", testutil.EPUB{Title: "雪中悍刀行", Author: "烽火戏诸侯", Subjects: []string{"武侠"}, Salt: "1"})
	pEd2 := testutil.WriteEPUB(t, dir, "xz_proofread.epub", testutil.EPUB{Title: "雪中悍刀行（精校版）", Author: "烽火戏诸侯", Subjects: []string{"江湖"}, Salt: "2"})
	var bEd1, bEd2 api.Book
	e.expect(e.upload(e.admin, pEd1), 201, &bEd1)
	e.expect(e.upload(e.admin, pEd2), 201, &bEd2)
	require.NotEqual(t, *bEd1.WorkId, *bEd2.WorkId)

	// Auth checks on duplicates & merge.
	e.expect(e.call("GET", "/api/v1/works/duplicates", alice, nil), 403, nil)
	e.expect(e.call("POST", "/api/v1/works/merge", alice, map[string]any{
		"merges": []map[string]any{{"targetWorkId": wTarget, "sourceWorkIds": []string{wSource}}},
	}), 403, nil)

	// Cursor pagination over duplicate groups (`limit=1` -> page 1 high confidence, page 2 medium confidence).
	var dupP1, dupP2 api.DuplicateWorkGroupPage
	e.expect(e.call("GET", "/api/v1/works/duplicates?limit=1", e.admin, nil), 200, &dupP1)
	assert.Equal(t, 2, dupP1.Total)
	require.Len(t, dupP1.Items, 1)
	assert.Equal(t, api.High, dupP1.Items[0].Confidence)
	assert.Equal(t, api.DuplicateWorkGroupReasonTitleAuthor, dupP1.Items[0].Reason)
	require.NotNil(t, dupP1.NextCursor)

	e.expect(e.call("GET", "/api/v1/works/duplicates?limit=1&cursor="+url.QueryEscape(*dupP1.NextCursor), e.admin, nil), 200, &dupP2)
	assert.Equal(t, 2, dupP2.Total)
	require.Len(t, dupP2.Items, 1)
	assert.Equal(t, api.Medium, dupP2.Items[0].Confidence)
	assert.Equal(t, api.DuplicateWorkGroupReasonEditionTitle, dupP2.Items[0].Reason)
	assert.Nil(t, dupP2.NextCursor)

	e.expect(e.call("GET", "/api/v1/works/duplicates?cursor=invalid-cursor", e.admin, nil), 400, nil)

	// Merge validation: self-merge -> 400, overlapping workId -> 400, non-existent workId -> 404.
	e.expect(e.call("POST", "/api/v1/works/merge", e.admin, map[string]any{
		"merges": []map[string]any{{"targetWorkId": wTarget, "sourceWorkIds": []string{wTarget}}},
	}), 400, nil)
	e.expect(e.call("POST", "/api/v1/works/merge", e.admin, map[string]any{
		"merges": []map[string]any{
			{"targetWorkId": wTarget, "sourceWorkIds": []string{wSource}},
			{"targetWorkId": *bEd1.WorkId, "sourceWorkIds": []string{wSource}},
		},
	}), 400, nil)
	e.expect(e.call("POST", "/api/v1/works/merge", e.admin, map[string]any{
		"merges": []map[string]any{{"targetWorkId": wTarget, "sourceWorkIds": []string{"wk_00000000000000000000000000000000"}}},
	}), 404, nil)

	// Execute valid merge of wSource into wTarget.
	var mergeResp api.MergeWorksResponse
	e.expect(e.call("POST", "/api/v1/works/merge", e.admin, map[string]any{
		"merges": []map[string]any{{"targetWorkId": wTarget, "sourceWorkIds": []string{wSource}}},
	}), 200, &mergeResp)
	assert.Equal(t, 1, mergeResp.MergedWorks)
	require.Len(t, mergeResp.Items, 1)
	merged := mergeResp.Items[0]
	assert.Equal(t, wTarget, *merged.WorkId)
	assert.Equal(t, bTarget.Hash, merged.Hash, "target's original pinned_hash must be preserved over source's pin")
	assert.True(t, merged.HasCover, "empty cover adopted from source")
	require.NotNil(t, merged.Description)
	assert.Equal(t, "少年范闲的成长史", *merged.Description)
	require.NotNil(t, merged.Publisher)
	assert.Equal(t, "人民文学出版社", *merged.Publisher)
	assert.Equal(t, []string{"经典"}, merged.Tags, "locked tags on target work must not be overwritten by source ([P1-7])")
	assert.Contains(t, merged.LockedFields, string(api.MetadataFieldPublisher), "lock on adopted field carried over from source")
	require.NotNil(t, merged.State.Shelf)
	assert.Equal(t, "网文", *merged.State.Shelf)

	e.expect(e.call("GET", "/api/v1/works/"+wSource, e.admin, nil), 404, nil)

	// Merge Cluster 2 (unlocked tags on both works union cleanly).
	var mergeResp2 api.MergeWorksResponse
	e.expect(e.call("POST", "/api/v1/works/merge", e.admin, map[string]any{
		"merges": []map[string]any{{"targetWorkId": *bEd1.WorkId, "sourceWorkIds": []string{*bEd2.WorkId}}},
	}), 200, &mergeResp2)
	require.Len(t, mergeResp2.Items, 1)
	assert.ElementsMatch(t, []string{"武侠", "江湖"}, mergeResp2.Items[0].Tags, "unlocked tags union across merged works")
}

func TestUploadAndImportExplicitWorkIdGuards(t *testing.T) {
	dir := t.TempDir()
	epA := testutil.WriteEPUB(t, dir, "wa.epub", testutil.EPUB{Title: "作品甲", Author: "作者一", Salt: "a"})
	epB := testutil.WriteEPUB(t, dir, "wb.epub", testutil.EPUB{Title: "作品乙", Author: "作者二", Salt: "b"})
	epAttach := testutil.WriteFile(t, dir, "completely_different_name.txt", []byte("可被管理员强制挂入作品甲的异名文本。"))
	epImportAttach := testutil.WriteFile(t, dir, "import_attach.txt", []byte("通过远程导入强制挂入作品甲的文本。"))
	importBytes, err := os.ReadFile(epImportAttach)
	require.NoError(t, err)

	var upstreamHits int
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(importBytes)
	}))
	defer ext.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})
	_, alice := e.user("alice")

	var bA, bB api.Book
	e.expect(e.upload(e.admin, epA), 201, &bA)
	e.expect(e.upload(e.admin, epB), 201, &bB)
	wA := *bA.WorkId
	wB := *bB.WorkId
	require.NotEqual(t, wA, wB)

	// 1. UploadBook guards ([R1-8]):
	//    a) Non-admin sending `workId` BEFORE `file` -> 403.
	e.expect(e.upload(alice, epAttach, "workId", wA), 403, nil)

	//    b) Non-admin sending `file` FIRST and `workId` AFTER -> still 403 BEFORE ingest, and zero leaked temp files!
	uploadFileFirst := func(token, filePath, workID string) *http.Response {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("file", filepath.Base(filePath))
		require.NoError(t, err)
		raw, err := os.ReadFile(filePath)
		require.NoError(t, err)
		_, _ = fw.Write(raw)
		require.NoError(t, mw.WriteField("workId", workID))
		require.NoError(t, mw.Close())
		req, err := http.NewRequest("POST", e.srv.URL+"/api/v1/books", &buf)
		require.NoError(t, err)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		return resp
	}
	e.expect(uploadFileFirst(alice, epAttach, wA), 403, nil)
	e.expect(uploadFileFirst(e.admin, epAttach, "not-a-work-id"), 400, nil)
	e.expect(uploadFileFirst(e.admin, epAttach, "wk_00000000000000000000000000000000"), 404, nil)

	tmpEntries, err := os.ReadDir(e.deps.Lib.TmpDir())
	require.NoError(t, err)
	assert.Empty(t, tmpEntries, "failed UploadBook with file-before-workId must clean up spooled temp file")

	//    c) Uploading existing file `epB` (belongs to wB) with `workId=wA` -> 409 Conflict.
	e.expect(e.upload(e.admin, epB, "workId", wA), 409, nil)

	//    d) Admin UploadBook with `workId=wA` attaches `epAttach` directly into wA.
	var attached api.Book
	e.expect(e.upload(e.admin, epAttach, "workId", wA), 201, &attached)
	assert.Equal(t, wA, *attached.WorkId)

	// 2. ImportBook guards ([R1-8]):
	//    a) Non-admin with `workId` -> 403 BEFORE expectedHash fast-path or upstream fetch!
	e.expect(e.call("POST", "/api/v1/books/import", alice, map[string]any{
		"url":          ext.URL + "/attach.txt",
		"expectedHash": bB.Hash,
		"workId":       wA,
	}), 403, nil)
	assert.Zero(t, upstreamHits, "non-admin workId must be rejected before any upstream fetch")

	//    b) Admin with non-existent `workId` -> 404 BEFORE upstream fetch!
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":    ext.URL + "/attach.txt",
		"workId": "wk_00000000000000000000000000000000",
	}), 404, nil)
	assert.Zero(t, upstreamHits, "missing workId must be rejected before any upstream fetch")

	//    c) Admin expectedHash fast-path hitting `bB` (owned by wB) with `workId=wA` -> 409 Conflict!
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":          ext.URL + "/attach.txt",
		"expectedHash": bB.Hash,
		"workId":       wA,
	}), 409, nil)
	assert.Zero(t, upstreamHits)

	//    d) Admin ImportBook from upstream with `workId=wA` -> 201 attached to wA; re-importing same URL with `workId=wB` -> 409.
	var impAttached api.Book
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":    ext.URL + "/attach.txt",
		"workId": wA,
	}), 201, &impAttached)
	assert.Equal(t, wA, *impAttached.WorkId)
	assert.Equal(t, 1, upstreamHits)

	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":    ext.URL + "/attach.txt",
		"workId": wB,
	}), 409, nil)
}

func TestMultiFormatProtocolsSyncKosyncOPDSAndProxy(t *testing.T) {
	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})
	_, alice := e.user("alice")
	dir := t.TempDir()

	// Create 1 work with TWO EPUB editions (`ed_alpha.epub`, `ed_beta.epub`) and ONE PDF (`doc.pdf`).
	ep1Path := testutil.WriteEPUB(t, dir, "ed_alpha.epub", testutil.EPUB{Title: "多协议联动", Author: "测试家", Salt: "alpha"})
	time.Sleep(5 * time.Millisecond)
	ep2Path := testutil.WriteEPUB(t, dir, "ed_beta.epub", testutil.EPUB{Title: "多协议联动", Author: "测试家", Salt: "beta"})
	pdfPath := testutil.WriteFile(t, dir, "《多协议联动》作者：测试家.pdf", []byte("%PDF-1.7\n1 0 obj<<>>endobj\n"))

	var bEp1, bEp2, bPdf api.Book
	e.expect(e.upload(e.admin, ep1Path), 201, &bEp1)
	e.expect(e.upload(e.admin, ep2Path), 201, &bEp2)
	e.expect(e.upload(e.admin, pdfPath), 201, &bPdf)
	workID := *bEp1.WorkId
	require.Equal(t, workID, *bEp2.WorkId)
	require.Equal(t, workID, *bPdf.WorkId)
	// bEp2 was added after bEp1, so bEp2 is the primary EPUB.

	// 1. Readest POST /api/sync Phase-3 authoritative readback:
	//    Push [EPUB1(old shelf "旧书架", t=1000), PDF(new shelf "新书架", status "reading", t=2000)] in one batch.
	var pushRes struct {
		Books []struct {
			BookHash      string  `json:"book_hash"`
			GroupName     *string `json:"group_name"`
			ReadingStatus *string `json:"reading_status"`
		} `json:"books"`
	}
	e.expect(e.call("POST", "/api/sync", alice, map[string]any{
		"books": []map[string]any{
			{
				"hash": bEp1.Hash, "title": "多协议联动", "format": "EPUB",
				"groupName": "旧书架", "groupId": "old1234", "groupUpdatedAt": 1000,
				"updatedAt": 1000, "createdAt": 1000,
			},
			{
				"hash": bPdf.Hash, "title": "多协议联动", "format": "PDF",
				"groupName": "新书架", "groupId": "new1234", "groupUpdatedAt": 2000,
				"readingStatus": "reading", "readingStatusUpdatedAt": 2000,
				"updatedAt": 2000, "createdAt": 1000,
			},
		},
	}), 200, &pushRes)
	require.Len(t, pushRes.Books, 2)
	for _, rb := range pushRes.Books {
		require.NotNil(t, rb.GroupName, "book %s", rb.BookHash)
		assert.Equal(t, "新书架", *rb.GroupName, "phase-3 readback must return converged shelf for %s", rb.BookHash)
		require.NotNil(t, rb.ReadingStatus)
		assert.Equal(t, "reading", *rb.ReadingStatus)
	}

	// 2. Tombstone clean-base resurrection ([R1-2]):
	//    Tombstone PDF (which carried groupUpdatedAt=2000), then clear the work's shelf via native API,
	//    then resurrect PDF without group fields -> dead shelf "新书架" must NOT leak back!
	e.expect(e.call("POST", "/api/sync", alice, map[string]any{
		"books": []map[string]any{{
			"hash": bPdf.Hash, "title": "多协议联动", "format": "PDF",
			"deletedAt": 3000, "updatedAt": 3000,
		}},
	}), 200, nil)
	e.expect(e.call("PUT", "/api/v1/books/"+bEp1.Hash+"/state", alice, map[string]any{"shelf": nil}), 200, nil)

	resurrectAt := time.Now().UnixMilli()
	e.expect(e.call("POST", "/api/sync", alice, map[string]any{
		"books": []map[string]any{{
			"hash": bPdf.Hash, "title": "多协议联动", "format": "PDF",
			"updatedAt": resurrectAt, "createdAt": 1000,
		}},
	}), 200, &pushRes)
	var afterResurrect api.Book
	e.expect(e.call("GET", "/api/v1/works/"+workID, alice, nil), 200, &afterResurrect)
	assert.Nil(t, afterResurrect.State.Shelf, "resurrected tombstone must not leak pre-delete shelf back into work state")

	// 3. `pushConfigs` advances PDF reading progress -> reflected in work `state.progress`, `state.lastReadHash`, and `files[]`.
	cfgAt := time.Now().UnixMilli() + 10
	e.expect(e.call("POST", "/api/sync", alice, map[string]any{
		"configs": []map[string]any{{
			"bookHash": bPdf.Hash, "progress": []int{45, 200}, "updatedAt": cfgAt,
		}},
	}), 200, nil)
	var afterCfg api.Book
	e.expect(e.call("GET", "/api/v1/works/"+workID, alice, nil), 200, &afterCfg)
	require.NotNil(t, afterCfg.State.Progress)
	assert.Equal(t, []float64{45, 200}, *afterCfg.State.Progress)
	require.NotNil(t, afterCfg.State.LastReadHash)
	assert.Equal(t, bPdf.Hash, *afterCfg.State.LastReadHash)

	// 4. KOSync PUT progress with title-only metadata resolves multi-EPUB work to primary EPUB (`bEp2`, [R1-9])
	//    both when unshelved (`LibraryBooksByTitle`) and when multiple EPUBs are live (`UserBooksByTitle`),
	//    advancing work `state.progress` + `state.lastReadHash`!
	bobID, bob := e.user("bob")
	var bobDev struct{ Key, KosyncUsername string }
	e.expect(e.call("POST", "/api/v1/devices", bob, map[string]string{"name": "PocketBook"}), 201, &bobDev)
	bkh := []string{"x-auth-user", bobDev.KosyncUsername, "x-auth-key", md5hex(bobDev.Key)}
	const bobDoc = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{
		"document":   bobDoc,
		"progress":   "/body/DocFragment[1]/body/p[1]/text().0",
		"percentage": 0.40,
		"device":     "PocketBook",
		"metadata":   map[string]any{"title": "多协议联动", "authors": ""},
	}, bkh...), 200, nil)
	bobLinked, err := e.deps.Store.Q.GetKosyncLink(context.Background(), db.GetKosyncLinkParams{UserID: bobID, Document: bobDoc})
	require.NoError(t, err)
	assert.Equal(t, bEp2.Hash, bobLinked, "unshelved title-only KOSync on multi-EPUB work must link primary EPUB")

	nowAdmin := time.Now().UnixMilli() - 1000
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"books": []map[string]any{
			{"hash": bEp1.Hash, "title": "多协议联动", "format": "EPUB", "readingStatus": "reading", "readingStatusUpdatedAt": nowAdmin, "updatedAt": nowAdmin, "createdAt": nowAdmin},
			{"hash": bEp2.Hash, "title": "多协议联动", "format": "EPUB", "readingStatus": "reading", "readingStatusUpdatedAt": nowAdmin, "updatedAt": nowAdmin, "createdAt": nowAdmin},
		},
	}), 200, nil)
	var adminDev struct{ Key, KosyncUsername string }
	e.expect(e.call("POST", "/api/v1/devices", e.admin, map[string]string{"name": "KoboAdmin"}), 201, &adminDev)
	akh := []string{"x-auth-user", adminDev.KosyncUsername, "x-auth-key", md5hex(adminDev.Key)}
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{
		"document":   "dddddddddddddddddddddddddddddddd",
		"progress":   "/body/DocFragment[1]/body/p[2]/text().0",
		"percentage": 0.65,
		"device":     "KoboAdmin",
		"metadata":   map[string]any{"title": "多协议联动", "authors": ""},
	}, akh...), 200, nil)

	var adminWork api.Book
	e.expect(e.call("GET", "/api/v1/works/"+workID, e.admin, nil), 200, &adminWork)
	require.NotNil(t, adminWork.State.Progress)
	assert.Equal(t, []float64{65, 100}, *adminWork.State.Progress)
	require.NotNil(t, adminWork.State.LastReadHash)
	assert.Equal(t, bEp2.Hash, *adminWork.State.LastReadHash, "title-only KOSync on multi-EPUB work must pick primary EPUB")

	// 5. OPDS 1.2 `/opds/books` (`Recently added`) paginates by work, uses `urn:bookroom:work:{workId}`,
	//    emits `length` on acquisition links, and disambiguates duplicate-format titles (`EPUB — ed_beta.epub`, `EPUB — ed_alpha.epub`, `PDF`).
	req, err := http.NewRequest("GET", e.srv.URL+"/opds/books", nil)
	require.NoError(t, err)
	req.SetBasicAuth("admin", "adminpass")
	opdsResp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	rawXML := e.expect(opdsResp, 200, nil)

	var feed struct {
		Total   int `xml:"totalResults"`
		Entries []struct {
			ID    string `xml:"id"`
			Title string `xml:"title"`
			Links []struct {
				Rel    string `xml:"rel,attr"`
				Href   string `xml:"href,attr"`
				Type   string `xml:"type,attr"`
				Title  string `xml:"title,attr"`
				Length int64  `xml:"length,attr"`
			} `xml:"link"`
		} `xml:"entry"`
	}
	require.NoError(t, xml.Unmarshal(rawXML, &feed))
	assert.Equal(t, 1, feed.Total, "OPDS feed counts 1 work, not 3 files")
	require.Len(t, feed.Entries, 1)
	assert.Equal(t, "urn:bookroom:work:"+workID, feed.Entries[0].ID)

	var acqTitles []string
	for _, l := range feed.Entries[0].Links {
		if l.Rel == "http://opds-spec.org/acquisition" {
			acqTitles = append(acqTitles, l.Title)
			assert.Greater(t, l.Length, int64(0), "acquisition link %s must carry non-zero length", l.Href)
		}
	}
	assert.Equal(t, []string{"EPUB — ed_beta.epub", "EPUB — ed_alpha.epub", "PDF"}, acqTitles)

	// 6. Search-source proxy allows `GET /api/v1/works/{workId}` and blocks `/api/v1/works/duplicates` & write methods.
	var proxiedWork api.Book
	e.expect(e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": e.srv.URL,
		"path":      "/api/v1/works/" + workID,
		"method":    "GET",
		"headers":   map[string]string{"Authorization": "Bearer " + alice},
	}), 200, &proxiedWork)
	assert.Equal(t, workID, *proxiedWork.WorkId)

	e.expect(e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": e.srv.URL,
		"path":      "/api/v1/works/duplicates",
		"method":    "GET",
		"headers":   map[string]string{"Authorization": "Bearer " + e.admin},
	}), 400, nil)
	e.expect(e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": e.srv.URL,
		"path":      "/api/v1/works/" + workID,
		"method":    "DELETE",
		"headers":   map[string]string{"Authorization": "Bearer " + e.admin},
	}), 400, nil)
}

type failOnReadBody struct {
	reads atomic.Int32
}

func (f *failOnReadBody) Read([]byte) (int, error) {
	f.reads.Add(1)
	return 0, fmt.Errorf("unexpected body read")
}

func TestRedTeamValidatorAndMixedCBRContracts(t *testing.T) {
	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})
	_, alice := e.user("alice")
	dir := t.TempDir()

	epPath := testutil.WriteEPUB(t, dir, "guard_target.epub", testutil.EPUB{Title: "边界防线", Author: "红队"})
	txtPath := testutil.WriteFile(t, dir, "《边界防线》作者：红队.txt", []byte("第一章 校验测试\n\n正文内容。\n"))
	var bEp, bTxt api.Book
	e.expect(e.upload(e.admin, epPath), 201, &bEp)
	e.expect(e.upload(e.admin, txtPath), 201, &bTxt)
	workID := *bEp.WorkId
	require.Equal(t, workID, *bTxt.WorkId)

	// Pin TXT first so we can verify spoofed multipart PUT .../primary `{}` does NOT clear the pin!
	e.expect(e.call("PUT", "/api/v1/works/"+workID+"/primary", e.admin, map[string]any{"hash": bTxt.Hash}), 200, nil)

	// 1. [P1-4] Spoofing `Content-Type: multipart/form-data` on JSON endpoints is blocked by openapi3filter (400).
	e.expect(e.call("PATCH", "/api/v1/books/"+bEp.Hash, e.admin, `{"workType":"dirty"}`,
		"Content-Type", "multipart/form-data; boundary=fake"), 400, nil)
	e.expect(e.call("PUT", "/api/v1/works/"+workID+"/primary", e.admin, `{}`,
		"Content-Type", "multipart/form-data; boundary=fake"), 400, nil)

	var stillPinned api.Book
	e.expect(e.call("GET", "/api/v1/works/"+workID, e.admin, nil), 200, &stillPinned)
	assert.Equal(t, bTxt.Hash, stillPinned.Hash, "spoofed multipart PUT .../primary must not bypass required hash check")

	// 2. [P1-4] & [P2-16] UploadBook validates metadata enums/counts and sanitizes/truncates filenames.
	for _, badMeta := range []string{
		`{"workType":"dirty"}`,
		`{"webnovel":{"status":"bogus"}}`,
		`{"webnovel":{"wordCount":-1}}`,
		`{"webnovel":{"chapterCount":-2}}`,
	} {
		e.expect(e.upload(alice, epPath, "metadata", badMeta), 400, nil)
	}

	rawEpBytes, err := os.ReadFile(testutil.WriteEPUB(t, dir, "raw_fn.epub", testutil.EPUB{
		Title: "清洗测试", Author: "作者丁", Salt: "fn-sanitize",
	}))
	require.NoError(t, err)
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	partHdr := make(textproto.MIMEHeader)
	dirtyFilename := `C:\fakepath\nested\` + strings.Repeat("超长文件名", 30) + "\x07\x1f.epub"
	partHdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, dirtyFilename))
	partHdr.Set("Content-Type", "application/epub+zip")
	pw, err := mw.CreatePart(partHdr)
	require.NoError(t, err)
	_, _ = pw.Write(rawEpBytes)
	require.NoError(t, mw.Close())

	upReq, err := http.NewRequest("POST", e.srv.URL+"/api/v1/books", &mpBuf)
	require.NoError(t, err)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("Authorization", "Bearer "+alice)
	upResp, err := http.DefaultClient.Do(upReq)
	require.NoError(t, err)
	var sanitizedBook api.Book
	e.expect(upResp, 201, &sanitizedBook)
	require.NotNil(t, sanitizedBook.OriginalFilename)
	assert.NotContains(t, *sanitizedBook.OriginalFilename, `\`)
	assert.NotContains(t, *sanitizedBook.OriginalFilename, "\x07")
	assert.NotContains(t, *sanitizedBook.OriginalFilename, "fakepath")
	assert.True(t, strings.HasSuffix(*sanitizedBook.OriginalFilename, ".epub"))
	assert.LessOrEqual(t, len(*sanitizedBook.OriginalFilename), 240)
	assert.True(t, utf8.ValidString(*sanitizedBook.OriginalFilename))

	// 3. [P1-4] POST /api/v1/books/{hash}/move with `Content-Type: application/json` and literal `null` body succeeds (200).
	var splitOut api.Book
	e.expect(e.call("POST", "/api/v1/books/"+bTxt.Hash+"/move", e.admin, "null",
		"Content-Type", "application/json"), 200, &splitOut)
	require.NotNil(t, splitOut.WorkId)
	assert.NotEqual(t, workID, *splitOut.WorkId, "JSON literal null body must split file into a new work")

	// 4. [P0-1] & [P1-12] Mixed `CBR + PDF` work defaults to `PDF` as primary (never `CBR`),
	//    and uploading `CBR` with `shelf` into a work containing `PDF` shelves the work in a single transaction!
	cbrFirstPath := testutil.WriteFile(t, dir, "《混排漫画甲》作者：画师甲.cbr", []byte("Rar!\x1a\x07\x01\x00cbr-alpha"))
	pdfSecondPath := testutil.WriteFile(t, dir, "《混排漫画甲》作者：画师甲.pdf", []byte("%PDF-1.7\n1 0 obj<<>>endobj\n%alpha"))
	var bCbr1, bPdf1 api.Book
	e.expect(e.upload(e.admin, cbrFirstPath), 201, &bCbr1)
	e.expect(e.upload(e.admin, pdfSecondPath), 201, &bPdf1)
	require.Equal(t, *bCbr1.WorkId, *bPdf1.WorkId)

	var mixedWork1 api.Book
	e.expect(e.call("GET", "/api/v1/works/"+*bCbr1.WorkId, e.admin, nil), 200, &mixedWork1)
	assert.Equal(t, bPdf1.Hash, mixedWork1.Hash, "PDF must outrank CBR as default primary file")
	assert.Equal(t, api.BookFormat("PDF"), mixedWork1.Format)
	require.NotNil(t, mixedWork1.Files)
	require.Len(t, *mixedWork1.Files, 2)
	assert.Equal(t, api.BookFormat("PDF"), (*mixedWork1.Files)[0].Format)
	assert.Equal(t, api.BookFormat("CBR"), (*mixedWork1.Files)[1].Format)

	// Upload PDF first (unshelved), then upload CBR with `shelf="漫画精选"` -> attaches to PDF's work and shelves the work!
	pdfBasePath := testutil.WriteFile(t, dir, "《混排漫画乙》作者：画师乙.pdf", []byte("%PDF-1.7\n1 0 obj<<>>endobj\n%beta"))
	cbrShelfPath := testutil.WriteFile(t, dir, "《混排漫画乙》作者：画师乙.cbr", []byte("Rar!\x1a\x07\x01\x00cbr-beta"))
	var bPdf2, bCbr2 api.Book
	e.expect(e.upload(alice, pdfBasePath), 201, &bPdf2)
	assert.Nil(t, bPdf2.State.Shelf)
	e.expect(e.upload(alice, cbrShelfPath, "shelf", "漫画精选"), 201, &bCbr2)
	require.Equal(t, *bPdf2.WorkId, *bCbr2.WorkId)
	assert.Equal(t, api.BookFormat("CBR"), bCbr2.Format, "single-file upload response still projects uploaded CBR hash")
	require.NotNil(t, bCbr2.State.Shelf, "uploading CBR with shelf into mixed PDF+CBR work must materialize shelf onto readable sibling")
	assert.Equal(t, "漫画精选", *bCbr2.State.Shelf)

	var mixedWork2 api.Book
	e.expect(e.call("GET", "/api/v1/works/"+*bPdf2.WorkId, alice, nil), 200, &mixedWork2)
	assert.Equal(t, bPdf2.Hash, mixedWork2.Hash, "mixed work still exposes PDF as primary")
	require.NotNil(t, mixedWork2.State.Shelf)
	assert.Equal(t, "漫画精选", *mixedWork2.State.Shelf)

	// 5. [P1-4] & [P1-6] PutBookCover fast-404s before reading body; ImportBook validates expectedHash; MergeWorks caps sourceWorkIds <= 200.
	probeBody := &failOnReadBody{}
	covReq := httptest.NewRequest("PUT", "/api/v1/books/00000000000000000000000000000000/cover", probeBody)
	covReq.Header.Set("Content-Type", "image/png")
	covReq.Header.Set("Authorization", "Bearer "+e.admin)
	covRec := httptest.NewRecorder()
	e.srv.Config.Handler.ServeHTTP(covRec, covReq)
	assert.Equal(t, 404, covRec.Code)
	assert.Zero(t, probeBody.reads.Load(), "PutBookCover must reject missing book hash before reading request body")

	e.expect(e.call("POST", "/api/v1/books/import", alice, map[string]any{
		"url":          "https://127.0.0.1:9/never-fetched.epub",
		"expectedHash": "NOT-A-VALID-MD5",
	}, "Content-Type", "application/json"), 400, nil)

	tooManySources := make([]string, 201)
	for i := range tooManySources {
		tooManySources[i] = fmt.Sprintf("wk_%032x", i+1)
	}
	e.expect(e.call("POST", "/api/v1/works/merge", e.admin, map[string]any{
		"merges": []map[string]any{{"targetWorkId": workID, "sourceWorkIds": tooManySources}},
	}), 400, nil)

	// 6. [P2-16] ImportBook sfKey includes seedMeta digest: identical seedMeta coalesces (1 upstream hit),
	//    while distinct seedMeta does not coalesce onto the same singleflight key.
	var sameHits, diffHits atomic.Int32
	enteredDiff := make(chan struct{}, 2)
	releaseDiff := make(chan struct{})
	impSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		switch r.URL.Path {
		case "/same.txt":
			sameHits.Add(1)
			time.Sleep(40 * time.Millisecond)
			_, _ = w.Write([]byte("同源合并导入正文内容"))
		case "/diff.txt":
			if diffHits.Add(1) == 2 {
				close(releaseDiff)
			}
			enteredDiff <- struct{}{}
			select {
			case <-releaseDiff:
			case <-time.After(2 * time.Second):
			}
			_, _ = w.Write([]byte("异元数据不合并单飞正文内容"))
		}
	}))
	defer impSrv.Close()

	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i, tok := range []string{e.admin, alice} {
		wg.Add(1)
		go func(idx int, token string) {
			defer wg.Done()
			resp := e.call("POST", "/api/v1/books/import", token, map[string]any{
				"url":      impSrv.URL + "/same.txt",
				"filename": "same.txt",
				"metadata": map[string]any{"title": "一致元数据", "authors": []string{"同作者"}},
			})
			defer resp.Body.Close()
			statuses[idx] = resp.StatusCode
		}(i, tok)
	}
	wg.Wait()
	assert.Equal(t, int32(1), sameHits.Load(), "identical seedMeta concurrent imports must coalesce")
	assert.ElementsMatch(t, []int{200, 201}, statuses)

	for i, title := range []string{"元数据甲", "元数据乙"} {
		wg.Add(1)
		go func(idx int, tName string) {
			defer wg.Done()
			resp := e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
				"url":      impSrv.URL + "/diff.txt",
				"filename": "diff.txt",
				"metadata": map[string]any{"title": tName},
			})
			defer resp.Body.Close()
			statuses[idx] = resp.StatusCode
		}(i, title)
	}
	wg.Wait()
	assert.Equal(t, int32(2), diffHits.Load(), "distinct seedMeta concurrent imports must not coalesce")
	assert.ElementsMatch(t, []int{200, 201}, statuses)
}
