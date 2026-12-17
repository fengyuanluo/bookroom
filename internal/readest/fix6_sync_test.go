package readest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

// F-17: negative/huge limits clamp to the server page; configs/notes/statBooks
// are capped too; tie completion stays within its bound.
func TestFix6PullLimitsClampedAndCollectionsCapped(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)
	now := time.Now().UnixMilli()
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := range 30 {
			h := fmt.Sprintf("b%031x", i+1)
			at := now + int64(i)
			if err := q.UpsertBook(ctx, db.UpsertBookParams{
				UserID: user.ID, BookHash: h, Format: "EPUB", Title: "T", Author: "A",
				UpdatedAt: &at, SyncedAt: at,
			}); err != nil {
				return err
			}
			if err := q.UpsertConfig(ctx, db.UpsertConfigParams{
				UserID: user.ID, BookHash: h, CreatedAt: &at, UpdatedAt: &at,
			}); err != nil {
				return err
			}
			if err := q.UpsertNote(ctx, db.UpsertNoteParams{
				UserID: user.ID, BookHash: h, ID: fmt.Sprintf("n%d", i), CreatedAt: &at, UpdatedAt: &at,
			}); err != nil {
				return err
			}
			if err := q.UpsertStatBook(ctx, db.UpsertStatBookParams{
				UserID: user.ID, BookHash: h, Title: "T", Authors: "A", UpdatedAt: at,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	assert.Equal(t, defaultPullLimit, clampPullLimit(-5))
	assert.Equal(t, defaultPullLimit, clampPullLimit(0))
	assert.Equal(t, maxPullLimit, clampPullLimit(1_000_000_000))
	assert.Equal(t, 50, clampPullLimit(50))

	res, err := svc.Pull(ctx, user.ID, PullParams{Since: "0", Limit: 10})
	require.NoError(t, err)
	assert.Len(t, res.Books, 10)
	assert.Len(t, res.Configs, 10, "configs capped by limit")
	assert.Len(t, res.Notes, 10, "notes capped by limit")
	assert.Len(t, res.StatBooks, 10, "statBooks capped by limit")

	// Oldest-first: advancing the cursor past the page yields the next rows.
	res2, err := svc.Pull(ctx, user.ID, PullParams{
		Since: fmt.Sprint(now + 9), Type: "configs", Limit: 10,
	})
	require.NoError(t, err)
	assert.Len(t, res2.Configs, 10)
}

// F-36: a full-size push (books/configs/notes/statBooks/statPages, incl.
// duplicate statPage PKs) lands correctly through the batch upserts.
func TestFix6PushBatchUpserts(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)

	books := make([]model.ReadestBookIn, 0, 600)
	configs := make([]model.ReadestConfigIn, 0, 600)
	notes := make([]model.ReadestNoteIn, 0, 600)
	statBooks := make([]model.ReadestStatBook, 0, 600)
	statPages := make([]model.ReadestStatPage, 0, 1200)
	for i := range 600 {
		h := fmt.Sprintf("c%031x", i+1)
		books = append(books, model.ReadestBookIn{Hash: h, Format: new("EPUB"), Title: new(fmt.Sprintf("Book %d", i)), Author: new("A")})
		configs = append(configs, model.ReadestConfigIn{BookHash: h})
		notes = append(notes, model.ReadestNoteIn{BookHash: h, Id: fmt.Sprintf("n%d", i)})
		statBooks = append(statBooks, model.ReadestStatBook{BookHash: h, Title: new("T"), Authors: new("A")})
		statPages = append(statPages, model.ReadestStatPage{
			BookHash: h, Page: 1, StartTime: 1000, Duration: 30, TotalPages: new(100.0),
		})
		// Duplicate PK with longer duration: sequential semantics keep the max.
		statPages = append(statPages, model.ReadestStatPage{
			BookHash: h, Page: 1, StartTime: 1000, Duration: 90, TotalPages: new(100.0),
		})
	}
	res, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &books, Configs: &configs, Notes: &notes, StatBooks: &statBooks, StatPages: &statPages,
	})
	require.NoError(t, err)
	assert.Len(t, res.Books, 600)
	assert.Len(t, res.Configs, 600)
	assert.Len(t, res.Notes, 600)

	pulled, err := svc.Pull(ctx, user.ID, PullParams{Since: "0", Type: "stats", Limit: 5000})
	require.NoError(t, err)
	assert.Len(t, pulled.StatBooks, 600)
	require.Len(t, pulled.StatPages, 600)
	for _, pg := range pulled.StatPages {
		assert.Equal(t, 90.0, pg.Duration, "duplicate statPage keeps longer duration")
	}
}

// PR #18 review fix: completePullTie must track whether every extra row was
// merged (capHit), not compare len(extra) against limit+maxPullTieExtra: a
// tie group whose total exceeds the completion cap while len(extra) still fits
// under that sum must not return a silently truncated trailing group.
func TestFix6CompletePullTieCapHitDetected(t *testing.T) {
	type row struct {
		ts  int64
		key string
	}
	tsOf := func(r row) int64 { return r.ts }
	keyOf := func(r row) string { return r.key }
	limit := 2
	rows := []row{{1, "a"}, {2, "b"}}
	// len(extra) = limit+maxPullTieExtra-1 (<= old sum check), but all keys new:
	// merged rows + extra exceeds limit+maxPullTieExtra, so one row hits the cap.
	extra := make([]row, 0, limit+maxPullTieExtra-1)
	for i := 0; i < limit+maxPullTieExtra-1; i++ {
		extra = append(extra, row{2, fmt.Sprintf("x%d", i)})
	}
	all := append(append([]row{}, rows...), extra...)
	all = append(all, row{2, "overflow"})
	out, err := completePullTie(rows, extra, limit, tsOf, keyOf, func() ([]row, error) {
		return all, nil
	})
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(out) != len(all) {
		t.Fatalf("capHit tie overflow must fetch all rows, got %d want %d", len(out), len(all))
	}
}

// PR #18 review fix: a DeletedStatBooksSince tombstone whose updated_at is
// newer than the page's live stat_books cursor must not advance the client's
// stat_books cursor past unpulled live rows; its deleted_at still propagates.
func TestFix6PullStatsTombstoneDoesNotAdvanceCursor(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)
	const base int64 = 1_750_000_000_000
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := range 3 {
			if err := q.UpsertStatBook(ctx, db.UpsertStatBookParams{
				UserID: user.ID, BookHash: fmt.Sprintf("live%028d", i+1), Title: "T", Authors: "A",
				UpdatedAt: base + int64((i+1)*100),
			}); err != nil {
				return err
			}
		}
		// Deleted stat_book: updated_at far ahead of any live row on the page.
		deleHash := fmt.Sprintf("dele%028d", 1)
		if err := q.UpsertStatBook(ctx, db.UpsertStatBookParams{
			UserID: user.ID, BookHash: deleHash, Title: "D", Authors: "A",
			UpdatedAt: base + 5000,
		}); err != nil {
			return err
		}
		return q.BatchDeleteStatBooks(ctx, db.BatchDeleteStatBooksParams{
			UserID: user.ID, Now: base + 5000,
			Items: fmt.Sprintf(`[{"book_hash":%q,"title":"D","authors":"A"}]`, deleHash),
		})
	}))

	// limit=1 returns only the oldest live row (updated_at = base+100); with zero
	// extra rows the tombstone must be reported but capped at that live cursor.
	res, err := svc.Pull(ctx, user.ID, PullParams{Since: fmt.Sprint(base), Type: "stats", Limit: 1})
	require.NoError(t, err)
	require.Len(t, res.StatBooks, 2)
	var sawLive, sawTomb bool
	for _, b := range res.StatBooks {
		require.NotNil(t, b.UpdatedAtMs)
		assert.LessOrEqual(t, *b.UpdatedAtMs, base+100, "stat_books cursor must not exceed page live max: %s", b.BookHash)
		if b.DeletedAt != nil {
			sawTomb = true
			assert.Equal(t, base+100, *b.UpdatedAtMs, "tombstone updated_at must be capped to live cursor")
		} else {
			sawLive = true
		}
	}
	assert.True(t, sawLive && sawTomb, "both live row and tombstone deletion should be reported")

	// Mock a tombstone updated at base+5000 without page live rows via a larger
	// limit check: advancing since=base+100 must still pull the next live row.
	res2, err := svc.Pull(ctx, user.ID, PullParams{Since: fmt.Sprint(base + 100), Type: "stats", Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, res2.StatBooks)
	foundNext := false
	for _, b := range res2.StatBooks {
		if b.BookHash == fmt.Sprintf("live%028d", 2) {
			foundNext = true
		}
	}
	assert.True(t, foundNext, "next live stat_book must be reachable after advancing cursor")
}

// F-40: DownloadURLs caps the keys list.
func TestFix6DownloadURLsCap(t *testing.T) {
	st, user, dir := openReadestStore(t)
	storage, err := NewStorage(st, nil, dir, "secret")
	require.NoError(t, err)
	keys := make([]string, 5001)
	_, err = storage.DownloadURLs(context.Background(), user, keys, "http://example.invalid")
	require.Error(t, err)
}
