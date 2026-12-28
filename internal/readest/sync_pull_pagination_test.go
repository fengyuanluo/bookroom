package readest

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

// regression: INV-1.3(a) — Pull(type=books|stats, limit=50) must complete trailing millisecond ties
// without skipping or duplicating rows across sequential pagination or concurrent Push writes.
func TestPullPaginationMillisecondTiesBooksAndStatPages(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)

	const totalRows = 120
	const pageLimit = 50
	const tBase int64 = 1_750_000_000_000
	const bookTieAt int64 = tBase + 100
	const statTieAt int64 = tBase + 200

	// Seed 120 books where indices [40, 55) (15 rows) share identical SyncedAt across limit=50 cut,
	// and 120 stat_pages where indices [40, 55) share identical UpdatedAt across limit=50 cut.
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := range totalRows {
			bh := fmt.Sprintf("b%031x", i+1)
			syncedAt := tBase + int64(i)
			switch {
			case i >= 40 && i < 55:
				syncedAt = bookTieAt
			case i >= 55:
				syncedAt = tBase + 200 + int64(i)
			}
			if err := q.UpsertBook(ctx, db.UpsertBookParams{
				UserID: user.ID, BookHash: bh, Format: "EPUB",
				Title: fmt.Sprintf("Book-%03d", i), Author: "Author",
				UpdatedAt: new(syncedAt), SyncedAt: syncedAt,
			}); err != nil {
				return err
			}

			statUpdated := tBase + int64(i)
			switch {
			case i >= 40 && i < 55:
				statUpdated = statTieAt
			case i >= 55:
				statUpdated = tBase + 300 + int64(i)
			}
			if err := q.UpsertStatPage(ctx, db.UpsertStatPageParams{
				UserID: user.ID, BookHash: bh, Page: int64(i + 1), StartTime: 1000 + int64(i),
				Duration: 30, TotalPages: 100, UpdatedAt: statUpdated,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	// 1. Paginate books with limit=50; first page must return >= 55 rows (completing the 15-row tie at bookTieAt).
	seenBooks := map[string]int{}
	cursor := "0"
	page1 := true
	for {
		res, err := svc.Pull(ctx, user.ID, PullParams{Since: cursor, Type: "books", Limit: pageLimit})
		require.NoError(t, err)
		if len(res.Books) == 0 {
			break
		}
		if page1 {
			assert.Equal(t, 55, len(res.Books), "page 1 must expand past limit=50 to include all 15 trailing ties")
			require.NotNil(t, res.BooksTotal, "page 1 must report books_total for determinate sync progress")
			assert.Equal(t, totalRows, *res.BooksTotal)
			page1 = false
		}
		var maxSynced int64
		for _, row := range res.Books {
			if row.BookHash == strings.Repeat("0", 32) {
				continue
			}
			seenBooks[row.BookHash]++
			if row.SyncedAt != nil {
				ts, perr := time.Parse(time.RFC3339Nano, *row.SyncedAt)
				require.NoError(t, perr)
				if ms := ts.UnixMilli(); ms > maxSynced {
					maxSynced = ms
				}
			}
		}
		if len(res.Books) < pageLimit {
			break
		}
		require.Greater(t, maxSynced, int64(0))
		cursor = strconv.FormatInt(maxSynced, 10)
	}
	assert.Len(t, seenBooks, totalRows)
	for bh, cnt := range seenBooks {
		assert.Equal(t, 1, cnt, "book %s returned multiple times across cursor pagination", bh)
	}

	// 2. Paginate stat_pages with limit=50; first page must return >= 55 rows (completing the 15-row tie at statTieAt).
	seenPages := map[string]int{}
	cursor = "0"
	page1 = true
	for {
		res, err := svc.Pull(ctx, user.ID, PullParams{Since: cursor, Type: "stats", Limit: pageLimit})
		require.NoError(t, err)
		if len(res.StatPages) == 0 {
			break
		}
		if page1 {
			assert.Equal(t, 55, len(res.StatPages), "stat_pages page 1 must complete trailing UpdatedAt ties")
			page1 = false
		}
		var maxUpdated int64
		for _, p := range res.StatPages {
			key := fmt.Sprintf("%s#%v#%v", p.BookHash, p.Page, p.StartTime)
			seenPages[key]++
			if p.UpdatedAtMs != nil && *p.UpdatedAtMs > maxUpdated {
				maxUpdated = *p.UpdatedAtMs
			}
		}
		if len(res.StatPages) < pageLimit {
			break
		}
		require.Greater(t, maxUpdated, int64(0))
		cursor = strconv.FormatInt(maxUpdated, 10)
	}
	assert.Len(t, seenPages, totalRows)
	for k, cnt := range seenPages {
		assert.Equal(t, 1, cnt, "stat_page %s returned multiple times across cursor pagination", k)
	}

	// 3. Concurrent Pull readers + Push writers under -race must stay consistent without errors.
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := range 5 {
				_, err := svc.Pull(ctx, user.ID, PullParams{Since: "0", Type: "books", Limit: 50})
				assert.NoError(t, err)
				_, err = svc.Pull(ctx, user.ID, PullParams{Since: "0", Type: "stats", Limit: 50})
				assert.NoError(t, err)
				if step%2 == 0 {
					bh := fmt.Sprintf("c%031x", id*10+step+1)
					_, err := svc.Push(ctx, user, model.ReadestPushRequest{
						StatPages: &[]model.ReadestStatPage{{
							BookHash: bh, Page: 1, StartTime: float64(2000 + id*10 + step), Duration: 15, TotalPages: new(50.0),
						}},
					})
					assert.NoError(t, err)
				}
			}
		}(g)
	}
	wg.Wait()
}
