package library

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// regression: INV-PERF-LIST
func TestListRelevanceSlimProjectionParity(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Seed >2000 matching works plus targeted exact norm_author, authorless norm_title,
	// ISBN, series+description, shelf/unshelved/status, and format variations.
	authorHash := fmt.Sprintf("a%031x", 1)
	authorlessTitleHash := fmt.Sprintf("t%031x", 1)
	isbnHash := fmt.Sprintf("i%031x", 1)
	seriesDescHash := fmt.Sprintf("d%031x", 1)
	shelfPDFHash := fmt.Sprintf("s%031x", 1)

	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		// 1. Oldest exact norm_author ("刘慈欣") stored in Simplified while queried in Traditional ("劉慈欣")
		//    among >2050 works matching "刘慈欣" via title/author/tags.
		wAuth := db.Work{
			ID: "wk_" + authorHash, PrimaryHash: authorHash,
			Title: "球状闪电", Authors: `["刘慈欣"]`,
			NormTitle: store.NormWorkTitle("球状闪电"), NormAuthor: store.NormWorkAuthorsJSON(`["刘慈欣"]`),
			Tags: `["科幻"]`, WorkType: string(model.WorkTypePublished), LockedFields: "[]",
			CreatedAt: now - 5000, UpdatedAt: now - 5000,
		}
		if err := q.InsertWork(ctx, insertWorkParams(&wAuth)); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, insertBookParams(&db.LibraryBook{
			Hash: authorHash, WorkID: wAuth.ID, Format: "EPUB", Size: 100,
			FileName: "a.epub", OriginalFilename: "a.epub", FilenameMd5: authorHash,
			CreatedAt: now - 5000, UpdatedAt: now - 5000,
		})); err != nil {
			return err
		}

		// 2. Oldest authorless exact norm_title ("《三体》") -> exercises works_norm_title when norm_author == "".
		wAuthless := db.Work{
			ID: "wk_" + authorlessTitleHash, PrimaryHash: authorlessTitleHash,
			Title: "《三体》", Authors: `[]`,
			NormTitle: store.NormWorkTitle("《三体》"), NormAuthor: "",
			Tags: `["科幻"]`, WorkType: string(model.WorkTypeUnknown), LockedFields: "[]",
			CreatedAt: now - 4000, UpdatedAt: now - 4000,
		}
		if err := q.InsertWork(ctx, insertWorkParams(&wAuthless)); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, insertBookParams(&db.LibraryBook{
			Hash: authorlessTitleHash, WorkID: wAuthless.ID, Format: "TXT", Size: 100,
			FileName: "t.txt", OriginalFilename: "t.txt", FilenameMd5: authorlessTitleHash,
			CreatedAt: now - 4000, UpdatedAt: now - 4000,
		})); err != nil {
			return err
		}

		// 3. Oldest exact ISBN work whose title does not contain the ISBN string.
		wISBN := db.Work{
			ID: "wk_" + isbnHash, PrimaryHash: isbnHash,
			Title: "Hidden ISBN Work", Authors: `["Author"]`,
			NormTitle: store.NormWorkTitle("Hidden ISBN Work"), NormAuthor: store.NormWorkAuthorsJSON(`["Author"]`),
			Isbn: "9787536692930", Tags: `[]`, WorkType: string(model.WorkTypePublished), LockedFields: "[]",
			CreatedAt: now - 3000, UpdatedAt: now - 3000,
		}
		if err := q.InsertWork(ctx, insertWorkParams(&wISBN)); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, insertBookParams(&db.LibraryBook{
			Hash: isbnHash, WorkID: wISBN.ID, Format: "EPUB", Size: 100,
			FileName: "i.epub", OriginalFilename: "i.epub", FilenameMd5: isbnHash,
			CreatedAt: now - 3000, UpdatedAt: now - 3000,
		})); err != nil {
			return err
		}

		// 4. Series + Description metadata-only match ("火星系列" in series + "三体" in description).
		wDesc := db.Work{
			ID: "wk_" + seriesDescHash, PrimaryHash: seriesDescHash,
			Title: "评论集", Authors: `["评论家"]`, Series: "火星系列", Description: "详述三体故事结构",
			NormTitle: store.NormWorkTitle("评论集"), NormAuthor: store.NormWorkAuthorsJSON(`["评论家"]`),
			Tags: `[]`, WorkType: string(model.WorkTypeUnknown), LockedFields: "[]",
			CreatedAt: now - 2000, UpdatedAt: now - 2000,
		}
		if err := q.InsertWork(ctx, insertWorkParams(&wDesc)); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, insertBookParams(&db.LibraryBook{
			Hash: seriesDescHash, WorkID: wDesc.ID, Format: "EPUB", Size: 100,
			FileName: "d.epub", OriginalFilename: "d.epub", FilenameMd5: seriesDescHash,
			CreatedAt: now - 2000, UpdatedAt: now - 2000,
		})); err != nil {
			return err
		}

		// 5. Shelved PDF work with reading status + cover file (distinct author so #1 exact author belongs unambiguously to wAuth).
		wShelf := db.Work{
			ID: "wk_" + shelfPDFHash, PrimaryHash: shelfPDFHash,
			Title: "三体全集", Authors: `["编者"]`,
			NormTitle: store.NormWorkTitle("三体全集"), NormAuthor: store.NormWorkAuthorsJSON(`["编者"]`),
			Tags: `["科幻"]`, WorkType: string(model.WorkTypePublished), CoverFile: "s.jpg", LockedFields: "[]",
			CreatedAt: now - 1000, UpdatedAt: now - 1000,
		}
		if err := q.InsertWork(ctx, insertWorkParams(&wShelf)); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, insertBookParams(&db.LibraryBook{
			Hash: shelfPDFHash, WorkID: wShelf.ID, Format: "PDF", Size: 200,
			FileName: "s.pdf", OriginalFilename: "s.pdf", FilenameMd5: shelfPDFHash,
			CreatedAt: now - 1000, UpdatedAt: now - 1000,
		})); err != nil {
			return err
		}
		if err := q.UpsertUserWorkState(ctx, db.UpsertUserWorkStateParams{
			UserID: uid, WorkID: wShelf.ID, GroupName: "科幻/经典", ReadingStatus: "reading",
			GroupUpdatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}

		// 6. 2050 filler works matching "刘慈欣" and "三体" via partial title/tags to cross maxRelevanceCandidate (2000).
		for i := range 2050 {
			h := fmt.Sprintf("f%031x", i+1)
			title := fmt.Sprintf("读三体有感 %04d 刘慈欣评析", i)
			w := db.Work{
				ID: "wk_" + h, PrimaryHash: h,
				Title: title, Authors: fmt.Sprintf(`["读者%d"]`, i%50),
				NormTitle: store.NormWorkTitle(title), NormAuthor: store.NormWorkAuthorsJSON(fmt.Sprintf(`["读者%d"]`, i%50)),
				Tags: fmt.Sprintf(`["tag%d"]`, i%20), WorkType: string(model.WorkTypeUnknown), LockedFields: "[]",
				CreatedAt: now + int64(i), UpdatedAt: now + int64(i),
			}
			if err := q.InsertWork(ctx, insertWorkParams(&w)); err != nil {
				return err
			}
			if err := q.InsertLibraryBook(ctx, insertBookParams(&db.LibraryBook{
				Hash: h, WorkID: w.ID, Format: "TXT", Size: 50,
				FileName: "f.txt", OriginalFilename: "f.txt", FilenameMd5: h,
				CreatedAt: now + int64(i), UpdatedAt: now + int64(i),
			})); err != nil {
				return err
			}
		}
		return nil
	}))

	// A. Oldest exact norm_author ("刘慈欣") queried in Traditional ("劉慈欣") elevates to page 1 ahead of 2050 fillers.
	byAuthor, err := svc.List(ctx, uid, ListQuery{Q: "劉慈欣", Sort: "relevance", Limit: 5})
	require.NoError(t, err)
	require.NotEmpty(t, byAuthor.Items)
	assert.Equal(t, authorHash, byAuthor.Items[0].Hash, "exact norm_author match must rank #1 despite >2000 newer fillers")
	require.NotNil(t, byAuthor.Items[0].MatchTier)
	assert.Equal(t, 4, *byAuthor.Items[0].MatchTier)

	// B. Oldest authorless exact norm_title ("《三体》") queried as "三體" elevates via works_norm_title index.
	byTitle, err := svc.List(ctx, uid, ListQuery{Q: "三體", Sort: "relevance", Limit: 10})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(byTitle.Items), 2)
	assert.Equal(t, authorlessTitleHash, byTitle.Items[0].Hash, "authorless exact norm_title must rank #1 despite >2000 newer fillers")
	require.NotNil(t, byTitle.Items[0].Score)
	require.NotNil(t, byTitle.Items[0].MatchTier)

	// C. Exact ISBN lookup succeeds directly in 1 scan.
	byISBN, err := svc.List(ctx, uid, ListQuery{Q: "978-7-5366-9293-0", Sort: "relevance", Limit: 5})
	require.NoError(t, err)
	require.Equal(t, 1, byISBN.Total)
	assert.Equal(t, isbnHash, byISBN.Items[0].Hash)

	// D. Series+Description metadata match (BucketMetadata = tier 1) surfaces consistently across precision=true/false
	//    while unrelated queries return BucketNone / empty items.
	precTrue := true
	precFalse := false
	descPrec, err := svc.List(ctx, uid, ListQuery{Q: "火星系列", Sort: "relevance", Precision: &precTrue, Limit: 5})
	require.NoError(t, err)
	require.Equal(t, 1, descPrec.Total)
	require.NotNil(t, descPrec.Items[0].MatchTier)
	assert.Equal(t, 1, *descPrec.Items[0].MatchTier)
	descAll, err := svc.List(ctx, uid, ListQuery{Q: "火星系列", Sort: "relevance", Precision: &precFalse, Limit: 5})
	require.NoError(t, err)
	require.Equal(t, 1, descAll.Total)
	assert.Equal(t, seriesDescHash, descAll.Items[0].Hash)
	require.NotNil(t, descAll.Items[0].MatchTier)
	assert.Equal(t, 1, *descAll.Items[0].MatchTier)
	noMatch, err := svc.List(ctx, uid, ListQuery{Q: "completely_missing_keyword", Sort: "relevance", Limit: 5})
	require.NoError(t, err)
	assert.Empty(t, noMatch.Items)
	assert.Equal(t, 0, noMatch.Total)

	// E. Shelf + Recursive + Status + Format filter works cleanly via user_work_states join path and hydrates State/HasCover/Files.
	shelf := "科幻"
	filtered, err := svc.List(ctx, uid, ListQuery{Q: "三体", Sort: "relevance", Shelf: &shelf, Recursive: true, Status: "reading", Format: "PDF", Limit: 10})
	require.NoError(t, err)
	require.Equal(t, 1, filtered.Total)
	require.Len(t, filtered.Items, 1)
	assert.Equal(t, shelfPDFHash, filtered.Items[0].Hash)
	assert.True(t, filtered.Items[0].HasCover)
	require.NotNil(t, filtered.Items[0].State.Shelf)
	assert.Equal(t, "科幻/经典", *filtered.Items[0].State.Shelf)

	// F. Unshelved filter preserves LEFT JOIN behavior on shelf="" and excludes the shelved work.
	unshelved := ""
	unPage, err := svc.List(ctx, uid, ListQuery{Q: "三体全集", Sort: "relevance", Shelf: &unshelved, Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, unPage.Items)

	// G. Cursor pagination across page 1 -> page 2 preserves total & order and out-of-range offset returns empty items cleanly.
	p1, err := svc.List(ctx, uid, ListQuery{Q: "三体", Sort: "relevance", Limit: 2})
	require.NoError(t, err)
	require.NotNil(t, p1.NextCursor)
	p2, err := svc.List(ctx, uid, ListQuery{Q: "三体", Sort: "relevance", Limit: 2, Cursor: *p1.NextCursor})
	require.NoError(t, err)
	assert.Equal(t, p1.Total, p2.Total)
	require.Len(t, p2.Items, 2)
	assert.NotEqual(t, p1.Items[0].Hash, p2.Items[0].Hash)
	assert.NotEqual(t, p1.Items[1].Hash, p2.Items[0].Hash)
}
