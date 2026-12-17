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

// PR #18 review fix: PullConfigsPage / PullNotesPage pre-limit each UNION arm
// independently, so a tombstone with small updated_at and larger deleted_at
// must not crowd live rows out of arm 1 / advance the cursor past them.
// Partitioning each arm by effective-timestamp ownership prevents skipping.
func TestPullConfigsNotesPagePartitionedByEffectiveTimestamp(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fix6.db"))
	require.NoError(t, err)
	defer st.Close()
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u1", Username: "reader", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		seedCfg := func(hash string, upd int64, del *int64) error {
			return q.UpsertConfig(ctx, db.UpsertConfigParams{
				UserID: "u1", BookHash: hash, UpdatedAt: &upd, DeletedAt: del,
			})
		}
		seedNote := func(hash, id string, upd int64, del *int64) error {
			return q.UpsertNote(ctx, db.UpsertNoteParams{
				UserID: "u1", BookHash: hash, ID: id, UpdatedAt: &upd, DeletedAt: del,
			})
		}
		// Configs: live 1000/2000/3000; tombstones with small updated_at but
		// larger deleted_at (effective 4000/5000).
		for _, c := range []struct {
			h   string
			upd int64
			del *int64
		}{
			{"c1", 1000, nil}, {"c2", 2000, nil}, {"c3", 3000, nil},
			{"tombB", 1600, new(int64(4000))}, {"tombA", 1500, new(int64(5000))},
		} {
			if err := seedCfg(c.h, c.upd, c.del); err != nil {
				return err
			}
		}
		// Notes mirror the same shape.
		for _, n := range []struct {
			h, id string
			upd   int64
			del   *int64
		}{
			{"c1", "n1", 1000, nil}, {"c2", "n2", 2000, nil}, {"c3", "n3", 3000, nil},
			{"tombB", "nB", 1600, new(int64(4000))}, {"tombA", "nA", 1500, new(int64(5000))},
		} {
			if err := seedNote(n.h, n.id, n.upd, n.del); err != nil {
				return err
			}
		}
		return nil
	}))

	// Each arm remains index-driven by book_configs_updated / book_configs_deleted.
	plan1 := explainPlan(t, st, `SELECT c.* FROM book_configs c
		WHERE c.user_id = 'u1' AND c.updated_at > 0
		  AND (c.deleted_at IS NULL OR c.updated_at >= c.deleted_at)
		ORDER BY c.updated_at ASC, c.book_hash ASC LIMIT 2`)
	assert.Contains(t, plan1, "book_configs_updated", "arm1 plan:\n%s", plan1)
	plan2 := explainPlan(t, st, `SELECT c.* FROM book_configs c
		WHERE c.user_id = 'u1' AND c.deleted_at > 0
		  AND c.deleted_at > COALESCE(c.updated_at, 0)
		ORDER BY c.deleted_at ASC, c.book_hash ASC LIMIT 2`)
	assert.Contains(t, plan2, "book_configs_deleted", "arm2 plan:\n%s", plan2)

	// limit=2 must return the two oldest EFFECTIVE rows: live1 (1000), live2 (2000).
	cfgs, err := st.Q.PullConfigsPage(ctx, db.PullConfigsPageParams{UserID: "u1", Since: 0, Lim: 2})
	require.NoError(t, err)
	require.Len(t, cfgs, 2)
	assert.Equal(t, []string{"c1", "c2"}, []string{cfgs[0].BookHash, cfgs[1].BookHash},
		"tombstones must not crowd live rows out of oldest-first page")

	// Continue from cursor 2000 (effective timestamp of last row).
	cfgs, err = st.Q.PullConfigsPage(ctx, db.PullConfigsPageParams{UserID: "u1", Since: 2000, Lim: 2})
	require.NoError(t, err)
	require.Len(t, cfgs, 2)
	assert.Equal(t, []string{"c3", "tombB"}, []string{cfgs[0].BookHash, cfgs[1].BookHash})

	cfgs, err = st.Q.PullConfigsPage(ctx, db.PullConfigsPageParams{UserID: "u1", Since: 4000, Lim: 2})
	require.NoError(t, err)
	require.Len(t, cfgs, 1)
	assert.Equal(t, "tombA", cfgs[0].BookHash)

	// ConfigsAtEffective returns tombA at effective 5000 (joined from deleted_at arm).
	ties, err := st.Q.ConfigsAtEffective(ctx, db.ConfigsAtEffectiveParams{UserID: "u1", EffectiveAt: 5000, Lim: 10})
	require.NoError(t, err)
	require.Len(t, ties, 1)
	assert.Equal(t, "tombA", ties[0].BookHash)

	// Notes share the same partitioning and tie completion.
	notes, err := st.Q.PullNotesPage(ctx, db.PullNotesPageParams{UserID: "u1", Since: 0, Lim: 2})
	require.NoError(t, err)
	require.Len(t, notes, 2)
	assert.Equal(t, []string{"c1", "c2"}, []string{notes[0].BookHash, notes[1].BookHash})

	notes, err = st.Q.PullNotesPage(ctx, db.PullNotesPageParams{UserID: "u1", Since: 2000, Lim: 2})
	require.NoError(t, err)
	require.Len(t, notes, 2)
	assert.Equal(t, []string{"c3", "tombB"}, []string{notes[0].BookHash, notes[1].BookHash})

	noteTies, err := st.Q.NotesAtEffective(ctx, db.NotesAtEffectiveParams{UserID: "u1", EffectiveAt: 5000, Lim: 10})
	require.NoError(t, err)
	require.Len(t, noteTies, 1)
	assert.Equal(t, "tombA", noteTies[0].BookHash)
}
