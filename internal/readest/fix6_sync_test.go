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

// F-40: DownloadURLs caps the keys list.
func TestFix6DownloadURLsCap(t *testing.T) {
	st, user, dir := openReadestStore(t)
	storage, err := NewStorage(st, nil, dir, "secret")
	require.NoError(t, err)
	keys := make([]string, 5001)
	_, err = storage.DownloadURLs(context.Background(), user, keys, "http://example.invalid")
	require.Error(t, err)
}
