package readest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/auth"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func seedMultiFormatWork(t *testing.T, st *store.Store, dir string) (*library.Service, string, string, string, string) {
	t.Helper()
	ctx := context.Background()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)

	epubPath := testutil.WriteEPUB(t, dir, "dune.epub", testutil.EPUB{
		Title: "Dune", Author: "Frank Herbert", Cover: true,
	})
	eb, _, err := lib.IngestFile(ctx, epubPath, library.IngestOptions{})
	require.NoError(t, err)
	require.NotNil(t, eb.WorkId)
	workID := *eb.WorkId

	pdfHash := strings.Repeat("b", 32)
	txtHash := strings.Repeat("c", 32)
	now := time.Now().UnixMilli()
	pdfPages := int64(412)
	txtPages := int64(88)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: pdfHash, WorkID: workID, Format: "PDF", Size: 2048, FileName: pdfHash + ".pdf",
			OriginalFilename: "dune.pdf", FilenameMd5: pdfHash, PageCount: &pdfPages,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: txtHash, WorkID: workID, Format: "TXT", Size: 1024, FileName: txtHash + ".txt",
			OriginalFilename: "dune.txt", FilenameMd5: txtHash, PageCount: &txtPages,
			CreatedAt: now, UpdatedAt: now,
		})
	}))
	return lib, workID, eb.Hash, pdfHash, txtHash
}

func TestSyncPushThreePhaseBatchShelfConvergence(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	_, workID, epubHash, pdfHash, _ := seedMultiFormatWork(t, st, dir)
	svc := NewSync(st)

	tOld := 1000.0
	tNew := 2000.0
	oldShelf := "OldShelf"
	newShelf := "NewShelf"
	oldID := library.GroupID(oldShelf)
	newID := library.GroupID(newShelf)
	statusReading := "reading"

	// Push [EPUB(old shelf), PDF(new shelf + status)] in one batch: Phase 3 re-read must return
	// converged NewShelf + reading on BOTH EPUB and PDF in input order.
	res, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{
				Hash:           epubHash,
				Format:         new("EPUB"),
				Title:          new("Dune"),
				GroupId:        &oldID,
				GroupName:      &oldShelf,
				GroupUpdatedAt: &tOld,
			},
			{
				Hash:                   pdfHash,
				Format:                 new("PDF"),
				Title:                  new("Dune"),
				GroupId:                &newID,
				GroupName:              &newShelf,
				GroupUpdatedAt:         &tNew,
				ReadingStatus:          &statusReading,
				ReadingStatusUpdatedAt: &tNew,
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, res.Books, 2)
	assert.Equal(t, epubHash, res.Books[0].BookHash)
	assert.Equal(t, pdfHash, res.Books[1].BookHash)
	for _, b := range res.Books {
		require.NotNil(t, b.GroupName)
		assert.Equal(t, newShelf, *b.GroupName, "both formats in push response must reflect converged shelf")
		require.NotNil(t, b.ReadingStatus)
		assert.Equal(t, statusReading, *b.ReadingStatus)
	}

	uws, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: user.ID, WorkID: workID})
	require.NoError(t, err)
	assert.Equal(t, newShelf, uws.GroupName)
	assert.Equal(t, statusReading, uws.ReadingStatus)
}

func TestSyncPushTombstoneResurrectionCleanBaseWipesDeadShelf(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	_, workID, epubHash, pdfHash, _ := seedMultiFormatWork(t, st, dir)
	svc := NewSync(st)

	// Step 1: Materialize EPUB and PDF, then tombstone EPUB while holding shelf "DeadTrash" at tDeadGroup,
	// whereas PDF is live on shelf "ActiveSciFi" at an EARLIER clock tLiveGroup (< tDeadGroup!).
	baseMs := float64(time.Now().UnixMilli())
	tLiveGroup := baseMs + 3000
	tDeadGroup := baseMs + 5000
	tDeleted := baseMs + 5500
	deadShelf := "DeadTrash"
	deadID := library.GroupID(deadShelf)
	deadStatus := "dropped"
	liveShelf := "ActiveSciFi"
	liveID := library.GroupID(liveShelf)

	_, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{Hash: epubHash, Format: new("EPUB"), Title: new("Dune")},
			{
				Hash:           pdfHash,
				Format:         new("PDF"),
				Title:          new("Dune"),
				GroupId:        &liveID,
				GroupName:      &liveShelf,
				GroupUpdatedAt: &tLiveGroup,
			},
		},
	})
	require.NoError(t, err)

	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{
				Hash:                   epubHash,
				Format:                 new("EPUB"),
				Title:                  new("Dune"),
				GroupId:                &deadID,
				GroupName:              &deadShelf,
				GroupUpdatedAt:         &tDeadGroup,
				ReadingStatus:          &deadStatus,
				ReadingStatusUpdatedAt: &tDeadGroup,
				UpdatedAt:              &tDeleted,
				DeletedAt:              &tDeleted,
			},
		},
	})
	require.NoError(t, err)

	uws, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: user.ID, WorkID: workID})
	require.NoError(t, err)
	assert.Equal(t, liveShelf, uws.GroupName)
	assert.Empty(t, uws.ReadingStatus)

	// Step 2: Client resurrects EPUB at tRevive > tDeleted without sending a shelf/status.
	// CleanSyncBaseRow must wipe EPUB's pre-delete "DeadTrash" (tDeadGroup) & "dropped" clocks and seed
	// current uws ("ActiveSciFi", tLiveGroup) instead of letting tDeadGroup overwrite PDF!
	tRevive := baseMs + 6000
	res, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{
				Hash:      epubHash,
				UpdatedAt: &tRevive,
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, res.Books, 1)
	assert.Nil(t, res.Books[0].DeletedAt)
	require.NotNil(t, res.Books[0].GroupName)
	assert.Equal(t, liveShelf, *res.Books[0].GroupName, "revived EPUB must inherit live work shelf, never dead tombstone shelf")
	assert.Nil(t, res.Books[0].ReadingStatus, "revived EPUB must not resurrect pre-delete reading status")
	assert.Equal(t, "EPUB", res.Books[0].Format)

	uws, err = st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: user.ID, WorkID: workID})
	require.NoError(t, err)
	assert.Equal(t, liveShelf, uws.GroupName)
	assert.Empty(t, uws.ReadingStatus)

	pdfRow, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: pdfHash})
	require.NoError(t, err)
	require.NotNil(t, pdfRow.GroupName)
	assert.Equal(t, liveShelf, *pdfRow.GroupName)
}

func TestSyncPushConfigsRefreshesWorkStateAndUsesPureReadingClock(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	_, workID, epubHash, pdfHash, _ := seedMultiFormatWork(t, st, dir)
	svc := NewSync(st)

	now := time.Now().UnixMilli()
	shelf := "SciFi"
	gid := library.GroupID(shelf)
	tShelf := float64(now)
	tEPUBConfig := float64(now + 2_000)
	tPDFConfig := float64(now + 5_000)
	tEPUBTagEdit := float64(now + 9_000) // newer books.updated_at on EPUB from metadata/tag edit, NOT page turn!

	// Materialize both EPUB and PDF onto shelf and seed initial configs.
	_, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{Hash: epubHash, Format: new("EPUB"), GroupId: &gid, GroupName: &shelf, GroupUpdatedAt: &tShelf, Progress: &[]float64{2, 100}},
			{Hash: pdfHash, Format: new("PDF"), GroupId: &gid, GroupName: &shelf, GroupUpdatedAt: &tShelf, Progress: &[]float64{1, 412}},
		},
		Configs: &[]model.ReadestConfigIn{
			{BookHash: epubHash, Progress: json.RawMessage(`[2,100]`)},
			{BookHash: pdfHash, Progress: json.RawMessage(`[1,412]`)},
		},
	})
	require.NoError(t, err)

	// Push EPUB config at tEPUBConfig, then simulate a later non-reading books.updated_at edit on EPUB at tEPUBTagEdit.
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Configs: &[]model.ReadestConfigIn{
			{BookHash: epubHash, Progress: json.RawMessage(`[10,100]`), UpdatedAt: &tEPUBConfig},
		},
	})
	require.NoError(t, err)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		b, err := q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: epubHash})
		if err != nil {
			return err
		}
		b.UpdatedAt = new(int64(tEPUBTagEdit))
		return q.UpsertBook(ctx, library.ToUpsertBookParams(&b))
	}))

	// Now push PDF config (and a private non-library config) via Configs-only Sync.Push!
	// PDF's config clock (tPDFConfig) > EPUB's config clock (tEPUBConfig), even though EPUB's books.updated_at
	// (tEPUBTagEdit) is larger. Pure reading clock must pick PDF!
	privTurnAt := float64(now)
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Configs: &[]model.ReadestConfigIn{
			{BookHash: pdfHash, Progress: json.RawMessage(`[120,412]`), UpdatedAt: &tPDFConfig},
			{BookHash: strings.Repeat("f", 32), Progress: json.RawMessage(`[3,10]`), UpdatedAt: &privTurnAt},
		},
	})
	require.NoError(t, err)

	uws, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: user.ID, WorkID: workID})
	require.NoError(t, err)
	require.NotNil(t, uws.ProgressBookHash)
	assert.Equal(t, pdfHash, *uws.ProgressBookHash, "pure config reading clock must beat non-reading books.updated_at")
	require.NotNil(t, uws.Progress)
	assert.JSONEq(t, `[120,412]`, *uws.Progress)
	require.NotNil(t, uws.LastReadAt)
	assert.Equal(t, int64(tPDFConfig), *uws.LastReadAt)
}

func TestAdminReadestEditPropagatesToOwnSiblingsWithoutPollutingPageCount(t *testing.T) {
	st, _, dir := openReadestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "admin1", Username: "admin", PasswordHash: "x", IsAdmin: 1, CreatedAt: now, UpdatedAt: now,
	}))
	admin := auth.User{ID: "admin1", Username: "admin", IsAdmin: true}

	_, workID, epubHash, pdfHash, txtHash := seedMultiFormatWork(t, st, dir)
	svc := NewSync(st)

	// Admin materializes EPUB, PDF (412 pages), and TXT (88 pages).
	epubPages := 300
	_, err := svc.Push(ctx, admin, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{Hash: epubHash, Format: new("EPUB"), PageCount: &epubPages},
			{Hash: pdfHash, Format: new("PDF")},
			{Hash: txtHash, Format: new("TXT")},
		},
	})
	require.NoError(t, err)

	// Admin edits Title, Author, Tags, and Description on EPUB in Readest with MetadataUpdatedAt > w.UpdatedAt.
	wBefore, err := st.Q.GetWork(ctx, workID)
	require.NoError(t, err)
	editAt := float64(wBefore.UpdatedAt + 5000)
	editedTags := []string{"sci-fi", "classic"}
	editedMeta := json.RawMessage(`{"title":"Dune Messiah","author":"F. Herbert","description":"Arrakis sequel","language":"en"}`)

	_, err = svc.Push(ctx, admin, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{
				Hash:              epubHash,
				Format:            new("EPUB"),
				Title:             new("Dune Messiah"),
				Author:            new("F. Herbert"),
				Tags:              &editedTags,
				PageCount:         &epubPages,
				Metadata:          editedMeta,
				MetadataUpdatedAt: &editAt,
				UpdatedAt:         &editAt,
			},
		},
	})
	require.NoError(t, err)

	wAfter, err := st.Q.GetWork(ctx, workID)
	require.NoError(t, err)
	assert.Equal(t, "Dune Messiah", wAfter.Title)
	assert.Equal(t, "Arrakis sequel", wAfter.Description)

	// Admin's own PDF and TXT rows must receive the new metadata while preserving their own file-level page_count!
	pdfRow, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: admin.ID, BookHash: pdfHash})
	require.NoError(t, err)
	assert.Equal(t, "Dune Messiah", pdfRow.Title)
	assert.Equal(t, "F. Herbert", pdfRow.Author)
	require.NotNil(t, pdfRow.PageCount)
	assert.Equal(t, int64(412), *pdfRow.PageCount, "PDF page_count must not be overwritten by EPUB")

	txtRow, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: admin.ID, BookHash: txtHash})
	require.NoError(t, err)
	assert.Equal(t, "Dune Messiah", txtRow.Title)
	assert.Equal(t, "F. Herbert", txtRow.Author)
	require.NotNil(t, txtRow.PageCount)
	assert.Equal(t, int64(88), *txtRow.PageCount, "TXT page_count must not be polluted by EPUB")
}

func TestSyncPushCBRIsolationAndStorageWorkCover(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	lib, workID, _, pdfHash, _ := seedMultiFormatWork(t, st, dir)
	svc := NewSync(st)
	sg, err := NewStorage(st, lib, dir, "secret")
	require.NoError(t, err)

	cbrHash := strings.Repeat("d", 32)
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
		Hash: cbrHash, WorkID: workID, Format: "CBR", Size: 512, FileName: cbrHash + ".cbr",
		OriginalFilename: "dune.cbr", FilenameMd5: cbrHash, CreatedAt: now, UpdatedAt: now,
	}))

	shelf := "Comics"
	gid := library.GroupID(shelf)
	ts := float64(now + 1000)
	res, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{Hash: cbrHash, Format: new("CBR"), GroupId: &gid, GroupName: &shelf, GroupUpdatedAt: &ts},
		},
	})
	require.NoError(t, err)
	assert.Empty(t, res.Books)

	_, err = st.Q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: cbrHash})
	assert.True(t, store.IsNotFound(err), "CBR must never enter Readest books table via /api/sync")
	_, err = st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: user.ID, WorkID: workID})
	assert.True(t, store.IsNotFound(err), "CBR sync push must not pollute user_work_states")

	// Storage.DownloadURLs must resolve work-owned cover for sibling PDF hash even though cover came from EPUB.
	coverKey := user.ID + "/Readest/Books/" + pdfHash + "/cover.png"
	bookKey := user.ID + "/Readest/Books/" + pdfHash + "/dune.pdf"
	urls, err := sg.DownloadURLs(ctx, user, []string{coverKey, bookKey}, "https://br.example")
	require.NoError(t, err)
	assert.NotNil(t, urls[coverKey], "work cover must be downloadable under sibling file's cover key")
	assert.NotNil(t, urls[bookKey])
}

func TestSyncPushDeleteConfigFallsBackToNextFormatAndProtectsViewSettings(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	lib, workID, epubHash, pdfHash, _ := seedMultiFormatWork(t, st, dir)
	svc := NewSync(st)

	base := float64(time.Now().UnixMilli())
	tEPUB := base + 1000
	tPDF := base + 3000
	shelf := "SciFi"
	gid := library.GroupID(shelf)

	// Materialize EPUB ([40,100]@tEPUB) and PDF ([200,412]@tPDF). PDF wins initially.
	_, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{Hash: epubHash, Format: new("EPUB"), GroupId: &gid, GroupName: &shelf, GroupUpdatedAt: &base},
			{Hash: pdfHash, Format: new("PDF"), GroupId: &gid, GroupName: &shelf, GroupUpdatedAt: &base},
		},
		Configs: &[]model.ReadestConfigIn{
			{BookHash: epubHash, Progress: json.RawMessage(`[40,100]`), UpdatedAt: &tEPUB},
			{BookHash: pdfHash, Progress: json.RawMessage(`[200,412]`), UpdatedAt: &tPDF},
		},
	})
	require.NoError(t, err)
	// Seed second push so UpdatedAt timestamps tEPUB / tPDF are stored verbatim on book_configs.
	tEPUB2 := base + 1500
	tPDF2 := base + 3500
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Configs: &[]model.ReadestConfigIn{
			{BookHash: epubHash, Progress: json.RawMessage(`[45,100]`), UpdatedAt: &tEPUB2},
			{BookHash: pdfHash, Progress: json.RawMessage(`[210,412]`), UpdatedAt: &tPDF2},
		},
	})
	require.NoError(t, err)

	uws, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: user.ID, WorkID: workID})
	require.NoError(t, err)
	require.NotNil(t, uws.ProgressBookHash)
	assert.Equal(t, pdfHash, *uws.ProgressBookHash)
	assert.JSONEq(t, `[210,412]`, *uws.Progress)

	// 1. Deleting PDF's book_configs (unmarshaled from wire JSON `{"bookHash":..., "deletedAt":..., "updatedAt":...}`)
	//    at tDel >= pdfBook.UpdatedAt must clear PDF's effective progress and automatically fall back to EPUB's `[45,100]@tEPUB2`!
	tDel := base + 5000
	var delCfg model.ReadestConfigIn
	require.NoError(t, json.Unmarshal(
		[]byte(`{"bookHash":"`+pdfHash+`","deletedAt":`+jsonNumber(int64(tDel))+`,"updatedAt":`+jsonNumber(int64(tDel))+`}`),
		&delCfg,
	))
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Configs: &[]model.ReadestConfigIn{delCfg},
	})
	require.NoError(t, err)

	uwsAfterDel, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: user.ID, WorkID: workID})
	require.NoError(t, err)
	require.NotNil(t, uwsAfterDel.ProgressBookHash, "work progress must fall back to surviving EPUB format")
	assert.Equal(t, epubHash, *uwsAfterDel.ProgressBookHash)
	assert.JSONEq(t, `[45,100]`, *uwsAfterDel.Progress)
	assert.Equal(t, int64(tEPUB2), *uwsAfterDel.LastReadAt)

	gotWork, err := lib.GetWork(ctx, user.ID, workID)
	require.NoError(t, err)
	require.NotNil(t, gotWork.Files)
	for _, f := range *gotWork.Files {
		if f.Hash == pdfHash {
			assert.Nil(t, f.Progress, "deleted config format must not report stale piggybacked books.progress")
		}
		if f.Hash == epubHash {
			require.NotNil(t, f.Progress)
			assert.Equal(t, []float64{45, 100}, *f.Progress)
		}
	}

	// 2. Pushing a viewSettings-only config update (`Progress: nil`) on EPUB must NOT wipe EPUB's progress!
	tView := base + 6000
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Configs: &[]model.ReadestConfigIn{
			{BookHash: epubHash, ViewSettings: json.RawMessage(`{"defaultFontSize":18}`), UpdatedAt: &tView},
		},
	})
	require.NoError(t, err)
	epubBook, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: epubHash})
	require.NoError(t, err)
	require.NotNil(t, epubBook.Progress, "viewSettings config push must never wipe books.progress")
	assert.JSONEq(t, `[45,100]`, *epubBook.Progress)

	// 3. Even if EPUB's books.updated_at was bumped to base+9000 by a tag edit, a page-turn config push at base+7000
	//    must still update both books.progress and user_work_states.progress to `[88,100]@base+7000`!
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		b, err := q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: epubHash})
		if err != nil {
			return err
		}
		b.UpdatedAt = new(int64(base + 9000))
		return q.UpsertBook(ctx, library.ToUpsertBookParams(&b))
	}))
	tTurn := base + 7000
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Configs: &[]model.ReadestConfigIn{
			{BookHash: epubHash, Progress: json.RawMessage(`[88,100]`), UpdatedAt: &tTurn},
		},
	})
	require.NoError(t, err)
	epubBookAfter, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: epubHash})
	require.NoError(t, err)
	assert.JSONEq(t, `[88,100]`, *epubBookAfter.Progress)
	uwsAfterTurn, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: user.ID, WorkID: workID})
	require.NoError(t, err)
	assert.JSONEq(t, `[88,100]`, *uwsAfterTurn.Progress)
	assert.Equal(t, int64(tTurn), *uwsAfterTurn.LastReadAt)
}

func TestSyncedAtStrictMonotonicSameMillisecondAndTombstoneRevival(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	lib, _, epubHash, pdfHash, _ := seedMultiFormatWork(t, st, dir)
	svc := NewSync(st)

	// Initial materialization of EPUB & PDF.
	shelfA := "ShelfA"
	_, err := lib.SetState(ctx, user.ID, epubHash, &shelfA, true, nil, false)
	require.NoError(t, err)
	_, err = lib.EnsureUserBook(ctx, user.ID, pdfHash, "", "", true)
	require.NoError(t, err)

	b0, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: epubHash})
	require.NoError(t, err)
	lastSync := b0.SyncedAt

	// artificially advance synced_at into the future (simulating same-millisecond burst +50ms) and verify
	// RenameShelf, SetState, Sync.Push, and Delete NEVER regress synced_at and ALWAYS advance strictly > prev!
	futureSync := lastSync + 50_000
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		b0.SyncedAt = futureSync
		return q.UpsertBook(ctx, library.ToUpsertBookParams(&b0))
	}))
	b1, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: epubHash})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, b1.SyncedAt, futureSync)
	cursor := b1.SyncedAt

	_, err = lib.RenameShelf(ctx, user.ID, "ShelfA", "ShelfB")
	require.NoError(t, err)
	pulled, err := svc.Pull(ctx, user.ID, PullParams{Since: jsonNumber(cursor), Type: "books"})
	require.NoError(t, err)
	require.NotEmpty(t, pulled.Books, "Pull(since=cursor) must see RenameShelf even when prior synced_at > time.Now()")

	b2, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: epubHash})
	require.NoError(t, err)
	assert.Greater(t, b2.SyncedAt, cursor)
	cursor = b2.SyncedAt

	// Delete file -> tombstone must also advance synced_at > cursor!
	require.NoError(t, lib.Delete(ctx, epubHash))
	pulledDel, err := svc.Pull(ctx, user.ID, PullParams{Since: jsonNumber(cursor), Type: "books"})
	require.NoError(t, err)
	var sawTomb bool
	for _, r := range pulledDel.Books {
		if r.BookHash == epubHash && r.DeletedAt != nil {
			sawTomb = true
		}
	}
	assert.True(t, sawTomb, "Pull(since=cursor) must see library deletion tombstone without synced_at regression")
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestAdminReadestEditClearsAuthorLanguageISBNAndSeriesWithoutSiblingSplit(t *testing.T) {
	st, _, dir := openReadestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "admin1", Username: "admin", PasswordHash: "x", IsAdmin: 1, CreatedAt: now, UpdatedAt: now,
	}))
	admin := auth.User{ID: "admin1", Username: "admin", IsAdmin: true}

	lib, workID, epubHash, pdfHash, _ := seedMultiFormatWork(t, st, dir)
	svc := NewSync(st)

	// Populate rich initial metadata on the work (Authors, Language, ISBN, Series + SeriesIndex).
	idx := 1.0
	_, err := lib.UpdateMetadata(ctx, admin.ID, epubHash, model.BookMetadataPatch{
		Title:       new("Dune"),
		Authors:     &[]string{"Frank Herbert"},
		Language:    new("en"),
		Isbn:        new("9780441172719"),
		Series:      new("Dune Chronicles"),
		SeriesIndex: &idx,
	})
	require.NoError(t, err)

	// Admin materializes both EPUB and PDF.
	_, err = svc.Push(ctx, admin, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{Hash: epubHash, Format: new("EPUB")},
			{Hash: pdfHash, Format: new("PDF")},
		},
	})
	require.NoError(t, err)

	// 1. Admin clears Author="", Language="", ISBN="", and Series="" (without sending seriesIndex) on EPUB.
	wBefore, err := st.Q.GetWork(ctx, workID)
	require.NoError(t, err)
	editAt := float64(wBefore.UpdatedAt + 5000)
	clearMeta := json.RawMessage(`{"title":"Dune","author":"","language":"","isbn":"","series":""}`)
	res, err := svc.Push(ctx, admin, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{
				Hash:              epubHash,
				Format:            new("EPUB"),
				Title:             new("Dune"),
				Author:            new(""),
				Metadata:          clearMeta,
				MetadataUpdatedAt: &editAt,
				UpdatedAt:         &editAt,
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, res.Books, 1)
	assert.Equal(t, "", res.Books[0].Author)

	wAfter, err := st.Q.GetWork(ctx, workID)
	require.NoError(t, err)
	assert.Equal(t, "[]", wAfter.Authors, "admin clearing Author in Readest must clear works.authors")
	assert.Equal(t, "", wAfter.NormAuthor)
	assert.Equal(t, "", wAfter.Language, "admin clearing language in Readest must clear works.language")
	assert.Equal(t, "", wAfter.Isbn, "admin clearing isbn in Readest must clear works.isbn")
	assert.Equal(t, "", wAfter.Series, "admin clearing series in Readest must clear works.series")
	assert.Nil(t, wAfter.SeriesIndex, "clearing series must cascade-clear orphaned series_index")

	epubRow, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: admin.ID, BookHash: epubHash})
	require.NoError(t, err)
	pdfRow, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: admin.ID, BookHash: pdfHash})
	require.NoError(t, err)
	assert.Equal(t, "", epubRow.Author)
	assert.Equal(t, "", pdfRow.Author, "admin's sibling PDF must match cleared author without split")
	assert.Equal(t, *epubRow.Metadata, *pdfRow.Metadata, "admin's EPUB and PDF metadata JSON must stay identical")

	// 2. If admin pushes an invalid non-empty ISBN ("not-an-isbn") and empty Title (""), server rejects them on
	//    works AND heals `(admin, epubHash)` back to canonical work metadata so EPUB and PDF never diverge!
	badAt := editAt + 5000
	badMeta := json.RawMessage(`{"title":"","isbn":"not-an-isbn"}`)
	resBad, err := svc.Push(ctx, admin, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{
			{
				Hash:              epubHash,
				Format:            new("EPUB"),
				Title:             new(""),
				Author:            new(""),
				Metadata:          badMeta,
				MetadataUpdatedAt: &badAt,
				UpdatedAt:         &badAt,
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, resBad.Books, 1)
	assert.Equal(t, "Dune", resBad.Books[0].Title, "rejected empty title must heal back to canonical work title")
	epubHealed, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: admin.ID, BookHash: epubHash})
	require.NoError(t, err)
	pdfHealed, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: admin.ID, BookHash: pdfHash})
	require.NoError(t, err)
	assert.Equal(t, *pdfHealed.Metadata, *epubHealed.Metadata, "rejected invalid ISBN must not leave dirty JSON on EPUB")
}
