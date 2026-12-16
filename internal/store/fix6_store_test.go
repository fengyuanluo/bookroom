package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func explainPlan(t *testing.T, st *store.Store, query string, args ...any) string {
	t.Helper()
	rows, err := st.R.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		lines = append(lines, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(lines, "\n")
}

// F-14: the three Batch* state updates must be driven by the json_each key set
// (PK SEARCH), not scan every book the user owns per chunk.
func TestFix6BatchStateQueriesUseHashIndex(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("queries", "books.sql"))
	require.NoError(t, err)
	assert.Equal(t, 3, strings.Count(string(raw), "book_hash IN (SELECT key FROM json_each"),
		"all three Batch* queries carry the IN json_each driver")

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fix6.db"))
	require.NoError(t, err)
	defer st.Close()
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u1", Username: "reader", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := range 2000 {
			if err := q.UpsertBook(ctx, db.UpsertBookParams{
				UserID: "u1", BookHash: fmt.Sprintf("b%031x", i), Format: "EPUB",
				Title: "T", Author: "A", SyncedAt: now,
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	plan := explainPlan(t, st, `UPDATE books SET group_name = 'x'
		WHERE books.user_id = 'u1'
		  AND books.book_hash IN (SELECT key FROM json_each('{"b00000000000000000000000000000001":{}}'))`)
	assert.Contains(t, plan, "SEARCH books", "plan:\n%s", plan)
	assert.NotContains(t, plan, "SCAN books", "plan:\n%s", plan)
}

// F-15: serial hash-migration statements must SEARCH by book_hash/work_id indexes.
func TestFix6SerialHashMigrationUsesIndexes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fix6.db"))
	require.NoError(t, err)
	defer st.Close()
	cases := []struct{ table, query string }{
		{"stat_pages", `DELETE FROM stat_pages WHERE book_hash = 'x'`},
		{"stat_books", `DELETE FROM stat_books WHERE book_hash = 'x'`},
		{"book_configs", `SELECT * FROM book_configs WHERE book_hash = 'x'`},
		{"book_notes", `SELECT * FROM book_notes WHERE book_hash = 'x'`},
		{"kosync_links", `UPDATE kosync_links SET book_hash = 'y' WHERE book_hash = 'x'`},
		{"user_work_states", `UPDATE user_work_states SET progress_book_hash = 'y' WHERE progress_book_hash = 'x'`},
		{"user_work_states", `SELECT user_id FROM user_work_states WHERE work_id = 'w'`},
	}
	for _, tc := range cases {
		plan := explainPlan(t, st, tc.query)
		assert.Contains(t, plan, "SEARCH "+tc.table, "%s plan:\n%s", tc.query, plan)
		assert.NotContains(t, plan, "SCAN "+tc.table, "%s plan:\n%s", tc.query, plan)
	}
}

// F-43: statement cache evicts LRU instead of refusing new queries once full, and
// stays correct under concurrent use; Backup/Checkpoint run off the write pool.
func TestFix6QueryReadStmtCacheEvictsAndBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "fix6.db"))
	require.NoError(t, err)
	defer st.Close()

	for i := range 300 {
		rows, err := st.QueryRead(ctx, fmt.Sprintf("SELECT /*%d*/ 1", i))
		require.NoError(t, err)
		require.True(t, rows.Next())
		require.NoError(t, rows.Close())
	}
	// A brand-new hot query still gets cached/executed after the cache filled.
	rows, err := st.QueryRead(ctx, "SELECT /*hot*/ 42")
	require.NoError(t, err)
	require.True(t, rows.Next())
	var v int
	require.NoError(t, rows.Scan(&v))
	assert.Equal(t, 42, v)
	require.NoError(t, rows.Close())

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range 50 {
				rows, err := st.QueryRead(ctx, fmt.Sprintf("SELECT /*%d*/ %d", (g*50+i)%320, i))
				if err != nil {
					t.Error(err)
					return
				}
				rows.Next()
				rows.Close()
			}
		}(g)
	}
	wg.Wait()

	backup := filepath.Join(dir, "backup.db")
	require.NoError(t, st.Backup(ctx, backup))
	if _, err := os.Stat(backup); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, st.CheckpointWALTruncate(ctx))
}
