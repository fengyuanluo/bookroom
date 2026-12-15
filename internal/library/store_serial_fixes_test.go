package library

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestGetByHashRejectsSupersededActiveLookup(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	activeHash := "11111111111111111111111111111111"
	oldHash := "22222222222222222222222222222222"
	wid, err := insertTestWorkAndBook(ctx, st.WQ, activeHash, "Superseded Book", `["Author"]`, `[]`, now)
	require.NoError(t, err)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: oldHash, WorkID: wid, Format: "EPUB", Size: 90, FileName: oldHash + ".epub",
			OriginalFilename: "old.epub", FilenameMd5: oldHash, CreatedAt: now - 1000, UpdatedAt: now - 1000,
		})
	}))
	_, err = st.W.ExecContext(ctx, `UPDATE library_books SET superseded_at = ? WHERE hash = ?`, now, oldHash)
	require.NoError(t, err)

	got, err := svc.GetByHash(ctx, uid, activeHash)
	require.NoError(t, err)
	require.Equal(t, activeHash, got.Hash)

	_, err = svc.GetByHash(ctx, uid, oldHash)
	ae, ok := apperr.As(err)
	require.True(t, ok, "superseded hash must fail cleanly, got %v", err)
	assert.Equal(t, http.StatusNotFound, ae.Status)

	// hydrateWorks must never produce a zero-value file projection even if asked for an inactive hash.
	w, err := st.Q.GetWork(ctx, wid)
	require.NoError(t, err)
	books, err := svc.hydrateWorks(ctx, uid, []db.Work{w}, []workUserRow{{}}, "", oldHash, true)
	require.NoError(t, err)
	require.Len(t, books, 1)
	assert.NotEmpty(t, books[0].Hash, "fixedFileHash fallback must populate a representative active file")
	assert.Equal(t, activeHash, books[0].Hash)
}

func TestSaveKosyncLinkOverwritesExistingDocumentLink(t *testing.T) {
	_, st, uid := openTestLib(t)
	ctx := context.Background()
	require.NoError(t, st.WQ.SaveKosyncLink(ctx, db.SaveKosyncLinkParams{
		UserID: uid, Document: "doc-1", BookHash: "11111111111111111111111111111111",
	}))
	require.NoError(t, st.WQ.SaveKosyncLink(ctx, db.SaveKosyncLinkParams{
		UserID: uid, Document: "doc-1", BookHash: "22222222222222222222222222222222",
	}))
	link, err := st.Q.GetKosyncLink(ctx, db.GetKosyncLinkParams{UserID: uid, Document: "doc-1"})
	require.NoError(t, err)
	require.Equal(t, "22222222222222222222222222222222", link)
}

func TestListLastReadKeysetPaginationConsistent(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	type seed struct {
		hash       string
		lastReadAt *int64
	}
	seeds := make([]seed, 5)
	for i := range seeds {
		h := fmt.Sprintf("%032x", 9000+i)
		ts := now + int64(i)*1000
		if i < 2 {
			ts = now + 1000 // tie that must break deterministically by work id
		}
		var lastRead *int64
		if i != 2 { // one work has NULL last_read_at (COALESCE 0)
			lastRead = &ts
		}
		seeds[i] = seed{hash: h, lastReadAt: lastRead}
		require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
			wid, err := insertTestWorkAndBook(ctx, q, h, fmt.Sprintf("Last Read %d", i), `["A"]`, `[]`, now+int64(i))
			if err != nil {
				return err
			}
			return q.UpsertUserWorkState(ctx, db.UpsertUserWorkStateParams{
				UserID: uid, WorkID: wid, GroupName: "Shelf", GroupUpdatedAt: now,
				LastReadAt: lastRead, UpdatedAt: now,
			})
		}))
	}

	var seen []string
	cursor := ""
	for page := 0; page < 10; page++ {
		res, err := svc.List(ctx, uid, ListQuery{Sort: "lastRead", Desc: true, Limit: 2, Cursor: cursor})
		require.NoError(t, err)
		require.Equal(t, 5, res.Total)
		for _, item := range res.Items {
			seen = append(seen, item.Hash)
		}
		if res.NextCursor == nil {
			break
		}
		cursor = *res.NextCursor
	}
	require.Len(t, seen, 5)
	assert.ElementsMatch(t, []string{seeds[0].hash, seeds[1].hash, seeds[2].hash, seeds[3].hash, seeds[4].hash}, seen)
}

func TestExploreFacetsCacheInvalidatedByCommit(t *testing.T) {
	svc, _, uid := openTestLib(t)
	ctx := context.Background()

	before, err := svc.ExploreFacets(ctx, uid)
	require.NoError(t, err)
	assert.Zero(t, before.Formats["EPUB"])

	ep := testutil.WriteEPUB(t, t.TempDir(), "cache-invalidate.epub", testutil.EPUB{Title: "Cache Book", Author: "A"})
	_, _, err = svc.IngestFile(ctx, ep, IngestOptions{AddedBy: uid})
	require.NoError(t, err)

	after, err := svc.ExploreFacets(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, 1, after.Formats["EPUB"], "commit must invalidate the ExploreFacets cache immediately")
}
