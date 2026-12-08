package kosync

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func openKosyncEnv(t *testing.T) (*store.Store, *library.Service, *Service, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "kosync.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u1", Username: "reader", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)
	return st, lib, New(st), "u1"
}

func TestMirrorUpdatesWorkStateProgress(t *testing.T) {
	st, lib, svc, uid := openKosyncEnv(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	workID := "wk_" + strings.Repeat("1", 32)
	epubHash := strings.Repeat("a", 32)
	pdfHash := strings.Repeat("b", 32)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: workID, PrimaryHash: epubHash, Title: "Foundation", Authors: `["Isaac Asimov"]`,
			NormTitle: "foundation", NormAuthor: "isaacasimov", Tags: "[]", WorkType: "published",
			LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: epubHash, WorkID: workID, Format: "EPUB", Size: 1000, FileName: epubHash + ".epub",
			OriginalFilename: "foundation.epub", FilenameMd5: epubHash, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: pdfHash, WorkID: workID, Format: "PDF", Size: 2000, FileName: pdfHash + ".pdf",
			OriginalFilename: "foundation.pdf", FilenameMd5: pdfHash, CreatedAt: now - 100, UpdatedAt: now - 100,
		})
	}))

	// Materialize the work onto a shelf for uid so a live Readest books row exists on primary EPUB.
	shelf := "SciFi"
	_, err := lib.SetState(ctx, uid, epubHash, &shelf, true, nil, false)
	require.NoError(t, err)

	// Push KOReader EPUB XPointer progress by binary hash: mirror must update book_configs, books, AND user_work_states.
	xp := "/body/DocFragment[4]/body/p[12]"
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   epubHash,
		Progress:   xp,
		Percentage: 0.42,
		Device:     "KOReader",
	})
	require.NoError(t, err)

	uws, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: uid, WorkID: workID})
	require.NoError(t, err)
	require.NotNil(t, uws.ProgressBookHash)
	assert.Equal(t, epubHash, *uws.ProgressBookHash)
	require.NotNil(t, uws.Progress)
	assert.JSONEq(t, `[42,100]`, *uws.Progress)
	assert.NotNil(t, uws.LastReadAt)

	got, err := svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	require.NotNil(t, got.Progress)
	assert.Equal(t, xp, *got.Progress)
}

func TestResolveTitleWithoutAuthorMultiEPUBSameWorkVsAmbiguousWorks(t *testing.T) {
	st, lib, svc, uid := openKosyncEnv(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Work 1 ("Hyperion") has TWO EPUB files: epubOld (older) and epubPinned (pinned primary).
	work1 := "wk_" + strings.Repeat("2", 32)
	epubOld := strings.Repeat("c", 32)
	epubPinned := strings.Repeat("d", 32)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: work1, PrimaryHash: epubPinned, PinnedHash: &epubPinned, Title: "Hyperion", Authors: `["Dan Simmons"]`,
			NormTitle: "hyperion", NormAuthor: "dansimmons", Tags: "[]", WorkType: "published",
			LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: epubOld, WorkID: work1, Format: "EPUB", Size: 1000, FileName: epubOld + ".epub",
			OriginalFilename: "hyperion-v1.epub", FilenameMd5: epubOld, CreatedAt: now - 1000, UpdatedAt: now - 1000,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: epubPinned, WorkID: work1, Format: "EPUB", Size: 1200, FileName: epubPinned + ".epub",
			OriginalFilename: "hyperion-illustrated.epub", FilenameMd5: epubPinned, CreatedAt: now - 2000, UpdatedAt: now - 2000,
		})
	}))

	// 1. LibraryBooksByTitle without author: 2 EPUBs in the SAME work (distinctWorkIDs == 1) -> picks primary epubPinned!
	docLib := "doc_hyperion_lib"
	metaNoAuthor := map[string]any{"title": "Hyperion"}
	_, err := svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   docLib,
		Progress:   "/body/DocFragment[2]/body/p[1]",
		Percentage: 0.25,
		Device:     "KOReader",
		Metadata:   &metaNoAuthor,
	})
	require.NoError(t, err)
	linked, err := st.Q.GetKosyncLink(ctx, db.GetKosyncLinkParams{UserID: uid, Document: docLib})
	require.NoError(t, err)
	assert.Equal(t, epubPinned, linked, "multiple EPUBs under a single work_id must resolve to primary EPUB")

	// 2. UserBooksByTitle without author when user materialized BOTH EPUBs: still resolves to primary epubPinned!
	shelf := "SciFi"
	_, err = lib.SetState(ctx, uid, epubOld, &shelf, true, nil, false)
	require.NoError(t, err)
	_, err = lib.SetState(ctx, uid, epubPinned, &shelf, true, nil, false)
	require.NoError(t, err)

	docUser := "doc_hyperion_user"
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   docUser,
		Progress:   "/body/DocFragment[3]/body/p[5]",
		Percentage: 0.50,
		Device:     "KOReader",
		Metadata:   &metaNoAuthor,
	})
	require.NoError(t, err)
	linkedUser, err := st.Q.GetKosyncLink(ctx, db.GetKosyncLinkParams{UserID: uid, Document: docUser})
	require.NoError(t, err)
	assert.Equal(t, epubPinned, linkedUser)

	// 3. Two DIFFERENT works sharing title "Poem" -> without author, distinctWorkIDs == 2 -> ambiguous, must NOT link!
	workA := "wk_" + strings.Repeat("3", 32)
	workB := "wk_" + strings.Repeat("4", 32)
	hashA := strings.Repeat("e", 32)
	hashB := strings.Repeat("f", 32)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: workA, PrimaryHash: hashA, Title: "Poem", Authors: `["Keats"]`,
			NormTitle: "poem", NormAuthor: "keats", Tags: "[]", WorkType: "published",
			LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: hashA, WorkID: workA, Format: "EPUB", Size: 500, FileName: hashA + ".epub",
			OriginalFilename: "poem-keats.epub", FilenameMd5: hashA, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: workB, PrimaryHash: hashB, Title: "Poem", Authors: `["Shelley"]`,
			NormTitle: "poem", NormAuthor: "shelley", Tags: "[]", WorkType: "published",
			LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: hashB, WorkID: workB, Format: "EPUB", Size: 500, FileName: hashB + ".epub",
			OriginalFilename: "poem-shelley.epub", FilenameMd5: hashB, CreatedAt: now, UpdatedAt: now,
		})
	}))

	docAmbig := "doc_poem_ambig"
	metaAmbig := map[string]any{"title": "Poem"}
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   docAmbig,
		Progress:   "/body/DocFragment[1]/body/p[1]",
		Percentage: 0.10,
		Device:     "KOReader",
		Metadata:   &metaAmbig,
	})
	require.NoError(t, err)
	_, err = st.Q.GetKosyncLink(ctx, db.GetKosyncLinkParams{UserID: uid, Document: docAmbig})
	assert.True(t, store.IsNotFound(err), "title matching multiple distinct work_ids without author must be skipped as ambiguous")

	// Supplying the author disambiguates between the two works.
	metaWithAuthor := map[string]any{"title": "Poem", "authors": "Shelley"}
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   docAmbig,
		Progress:   "/body/DocFragment[1]/body/p[2]",
		Percentage: 0.15,
		Device:     "KOReader",
		Metadata:   &metaWithAuthor,
	})
	require.NoError(t, err)
	linkedDisambig, err := st.Q.GetKosyncLink(ctx, db.GetKosyncLinkParams{UserID: uid, Document: docAmbig})
	require.NoError(t, err)
	assert.Equal(t, hashB, linkedDisambig)
}

func TestKosyncCrossDeviceRewindProtectionAndSameDeviceFlip(t *testing.T) {
	st, lib, svc, uid := openKosyncEnv(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	workID := "wk_" + strings.Repeat("5", 32)
	epubHash := strings.Repeat("1", 32)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: workID, PrimaryHash: epubHash, Title: "Dune", Authors: `["Frank Herbert"]`,
			NormTitle: "dune", NormAuthor: "frankherbert", Tags: "[]", WorkType: "published",
			LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: epubHash, WorkID: workID, Format: "EPUB", Size: 1000, FileName: epubHash + ".epub",
			OriginalFilename: "dune.epub", FilenameMd5: epubHash, CreatedAt: now, UpdatedAt: now,
		})
	}))

	// 1. Readest has +55s clock skew at 10%; KOReader pushes 60% -> MUST advance (not dropped by *cfg.UpdatedAt > now).
	skewedAt := now + 55_000
	require.NoError(t, st.WQ.UpsertConfig(ctx, db.UpsertConfigParams{
		UserID: uid, BookHash: epubHash, Xpointer: new("/body/p[1]"), Progress: new(`[10,100]`),
		CreatedAt: &now, UpdatedAt: &skewedAt,
	}))
	_, err := svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/p[60]", Percentage: 0.60,
		Device: "Tablet", DeviceId: new("tab-1"),
	})
	require.NoError(t, err)
	cfg, err := st.Q.GetConfig(ctx, db.GetConfigParams{UserID: uid, BookHash: epubHash})
	require.NoError(t, err)
	assert.Equal(t, "/body/p[60]", *cfg.Xpointer)
	assert.JSONEq(t, `[60,100]`, *cfg.Progress)

	// 2. Same device ("tab-1") flips backward intentionally to 45% -> allowed & mirrored to Readest.
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/p[45]", Percentage: 0.45,
		Device: "Tablet", DeviceId: new("tab-1"),
	})
	require.NoError(t, err)
	got, err := svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	assert.Equal(t, "/body/p[45]", *got.Progress)
	assert.InDelta(t, 0.45, *got.Percentage, 0.001)
	cfg, err = st.Q.GetConfig(ctx, db.GetConfigParams{UserID: uid, BookHash: epubHash})
	require.NoError(t, err)
	assert.Equal(t, "/body/p[45]", *cfg.Xpointer)
	assert.JSONEq(t, `[45,100]`, *cfg.Progress)

	// 3. Different device ("ereader-2") offline push of 10% MUST NOT rewind 45% backward.
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/p[10]", Percentage: 0.10,
		Device: "Boox", DeviceId: new("ereader-2"),
	})
	require.NoError(t, err)
	got, err = svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	assert.Equal(t, "/body/p[45]", *got.Progress)
	assert.InDelta(t, 0.45, *got.Percentage, 0.001)

	// 4. Readest advances to 80% later; offline "tab-1" pushing 35% MUST NOT rewind Readest's 80%.
	readestLater := *cfg.UpdatedAt + 5000
	require.NoError(t, st.WQ.UpsertConfig(ctx, db.UpsertConfigParams{
		UserID: uid, BookHash: epubHash, Xpointer: new("/body/p[80]"), Progress: new(`[80,100]`),
		CreatedAt: &now, UpdatedAt: &readestLater,
	}))
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/p[35]", Percentage: 0.35,
		Device: "Tablet", DeviceId: new("tab-1"),
	})
	require.NoError(t, err)
	got, err = svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	assert.Equal(t, "/body/p[80]", *got.Progress)
	assert.InDelta(t, 0.80, *got.Percentage, 0.001)

	// 5. Same-device fallback by Device name when DeviceId is empty works on standalone non-XPointer docs too.
	pdfDoc := "pdf_doc_hash_1234567890"
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{Document: pdfDoc, Progress: "50", Percentage: 0.50, Device: "Kindle"})
	require.NoError(t, err)
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{Document: pdfDoc, Progress: "20", Percentage: 0.20, Device: "Kobo"})
	require.NoError(t, err)
	pdfGot, err := svc.Get(ctx, uid, pdfDoc)
	require.NoError(t, err)
	assert.Equal(t, "50", *pdfGot.Progress, "different device name must not rewind")
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{Document: pdfDoc, Progress: "40", Percentage: 0.40, Device: "Kindle"})
	require.NoError(t, err)
	pdfGot, err = svc.Get(ctx, uid, pdfDoc)
	require.NoError(t, err)
	assert.Equal(t, "40", *pdfGot.Progress, "same device name may flip backward")

	// 6. SRV-SYNC-008: deleting the library book cleans up orphaned kosync_progress on Get.
	shelf := "Fav"
	_, err = lib.SetState(ctx, uid, epubHash, &shelf, true, nil, false)
	require.NoError(t, err)
	require.NoError(t, lib.Delete(ctx, epubHash))

	afterDel, err := svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	assert.Nil(t, afterDel.Progress, "deleted library book must not serve orphaned kosync progress")
	_, kpErr := st.Q.GetKosyncProgress(ctx, db.GetKosyncProgressParams{UserID: uid, Document: epubHash})
	assert.True(t, store.IsNotFound(kpErr), "orphaned kosync_progress row must be cleaned up")

	// Standalone KOSync-only document remains unaffected.
	pdfStill, err := svc.Get(ctx, uid, pdfDoc)
	require.NoError(t, err)
	require.NotNil(t, pdfStill.Progress)
	assert.Equal(t, "40", *pdfStill.Progress)
}
