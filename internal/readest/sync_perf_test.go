package readest

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/auth"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func TestSyncPerfDefaultLimitCompoundCursorAndBatchProgress(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "syncperf.db"))
	require.NoError(t, err)
	defer st.Close()

	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u1", Username: "u1", PasswordHash: "x", CreatedAt: 1, UpdatedAt: 1,
	}))
	s := NewSync(st)

	// 1. Default pull limit is 1000 (not 5000) and compound cursor <ts>|<book_hash> resumes cleanly.
	const total = 1005
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := range total {
			if err := q.UpsertBook(ctx, db.UpsertBookParams{
				UserID:   "u1",
				BookHash: fmt.Sprintf("hash-%04d", i),
				Format:   "EPUB",
				Title:    fmt.Sprintf("Book %d", i),
				Author:   "Author",
				SyncedAt: int64(1000 + i),
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	page1, err := s.Pull(ctx, "u1", PullParams{Since: "0", Type: "books"})
	require.NoError(t, err)
	require.Len(t, page1.Books, 1000)
	last := page1.Books[len(page1.Books)-1]
	require.NotNil(t, last.SyncedAt)
	ts, err := time.Parse(time.RFC3339Nano, *last.SyncedAt)
	require.NoError(t, err)
	compound := fmt.Sprintf("%d|%s", ts.UnixMilli(), last.BookHash)

	page2, err := s.Pull(ctx, "u1", PullParams{Type: "books", Since: compound})
	require.NoError(t, err)
	require.Len(t, page2.Books, 5)
	assert.Equal(t, "hash-1000", page2.Books[0].BookHash)

	// 2. Push config updates linked library_books.reading_progress via BatchSetBookProgressIfOlder when newer.
	require.NoError(t, st.WQ.InsertWork(ctx, db.InsertWorkParams{
		ID: "w1", Title: "T", Authors: "[]", NormTitle: "t", NormAuthor: "",
		Tags: "[]", WorkType: "unknown", LockedFields: "[]",
		MetadataSource: "embedded", CreatedAt: 1, UpdatedAt: 1,
	}))
	_, err = st.W.ExecContext(ctx, `INSERT INTO library_books(hash, work_id, format, size, file_name, original_filename, filename_md5, full_sha256, created_at, updated_at) VALUES('libhash1', 'w1', 'EPUB', 10, 'a.epub', 'a.epub', 'm', 'sha', 1, 1)`)
	require.NoError(t, err)
	require.NoError(t, st.WQ.UpsertBook(ctx, db.UpsertBookParams{
		UserID:   "u1",
		BookHash: "libhash1",
		Format:   "EPUB",
		Title:    "T",
		Author:   "A",
		SyncedAt: 1000,
	}))

	_, err = s.Push(ctx, auth.User{ID: "u1", Username: "u1"}, model.ReadestPushRequest{
		Configs: &[]model.ReadestConfigIn{{
			BookHash:  "libhash1",
			MetaHash:  new("libhash1"),
			Location:  new("[1,2]"),
			Progress:  json.RawMessage(`[1,10]`),
			UpdatedAt: new(float64(5000)),
		}},
	})
	require.NoError(t, err)
	var prog string
	var pAt *int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COALESCE(progress, ''), updated_at FROM books WHERE user_id='u1' AND book_hash='libhash1'`).Scan(&prog, &pAt))
	assert.Equal(t, `[1,10]`, prog)
	require.NotNil(t, pAt)
	assert.Equal(t, int64(5000), *pAt)
}
