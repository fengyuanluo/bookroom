package store_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func TestTxRollbackOnPanicDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	defer st.Close()

	now := time.Now().UnixMilli()
	assert.Panics(t, func() {
		_ = st.Tx(ctx, func(q *db.Queries) error {
			err := q.CreateUser(ctx, db.CreateUserParams{
				ID: "u-panic", Username: "panicker", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
			})
			require.NoError(t, err)
			panic("boom inside tx")
		})
	})

	// Single-connection write pool s.W must still be usable immediately and panicked write rolled back.
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err = st.Tx(tctx, func(q *db.Queries) error {
		return q.CreateUser(tctx, db.CreateUserParams{
			ID: "u-ok", Username: "survivor", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
		})
	})
	require.NoError(t, err)

	_, err = st.Q.GetUser(ctx, "u-panic")
	assert.True(t, store.IsNotFound(err), "panicked tx must have rolled back")
	u, err := st.Q.GetUser(ctx, "u-ok")
	require.NoError(t, err)
	assert.Equal(t, "survivor", u.Username)
}

func TestIndexesAndIncrementalSyncQueryPlans(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "plan.db"))
	require.NoError(t, err)
	defer st.Close()

	explain := func(q string, args ...any) string {
		rows, err := st.R.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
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

	// PullConfigs UNION uses both updated_at and deleted_at indexes instead of scanning book_configs.
	plan := explain(`
		SELECT c1.* FROM book_configs c1 WHERE c1.user_id = ?1 AND c1.updated_at > ?2
		UNION
		SELECT c2.* FROM book_configs c2 WHERE c2.user_id = ?1 AND c2.deleted_at > ?2
		ORDER BY updated_at DESC`, "u1", int64(100))
	assert.Contains(t, plan, "book_configs_updated", plan)
	assert.Contains(t, plan, "book_configs_deleted", plan)
	assert.NotContains(t, plan, "SCAN book_configs", plan)

	// PullNotes UNION uses both updated_at and deleted_at indexes instead of scanning book_notes.
	plan = explain(`
		SELECT n1.* FROM book_notes n1 WHERE n1.user_id = ?1 AND n1.updated_at > ?2
		UNION
		SELECT n2.* FROM book_notes n2 WHERE n2.user_id = ?1 AND n2.deleted_at > ?2
		ORDER BY updated_at DESC`, "u1", int64(100))
	assert.Contains(t, plan, "book_notes_updated", plan)
	assert.Contains(t, plan, "book_notes_deleted", plan)
	assert.NotContains(t, plan, "SCAN book_notes", plan)

	// Expired refresh token cleanup uses refresh_tokens_expires index.
	plan = explain(`DELETE FROM refresh_tokens WHERE expires_at < ?`, int64(100))
	assert.Contains(t, plan, "refresh_tokens_expires", plan)

	// KOSync title lookup UNION uses both expression indexes on books(user_id, lower(title)) and source_title.
	plan = explain(`
		SELECT b1.book_hash, b1.title, b1.source_title, b1.author, b1.updated_at FROM books b1
		WHERE b1.user_id = ?1 AND b1.deleted_at IS NULL AND b1.format = 'EPUB' AND lower(b1.title) = lower(?2)
		UNION
		SELECT b2.book_hash, b2.title, b2.source_title, b2.author, b2.updated_at FROM books b2
		WHERE b2.user_id = ?1 AND b2.deleted_at IS NULL AND b2.format = 'EPUB' AND b2.source_title IS NOT NULL AND lower(b2.source_title) = lower(?2)
		ORDER BY updated_at DESC`, "u1", "Dune")
	assert.Contains(t, plan, "books_title_lower (user_id=? AND <expr>=?)", plan)
	assert.Contains(t, plan, "books_source_title_lower (user_id=? AND <expr>=?)", plan)

	// KOSync library_books fallback uses existing library_books_filename_md5 and library_books_title indexes.
	plan = explain(`SELECT hash FROM library_books WHERE filename_md5 = ? ORDER BY created_at DESC`, "abcd")
	assert.Contains(t, plan, "library_books_filename_md5", plan)
	plan = explain(`SELECT hash, title, authors, updated_at FROM library_books WHERE format = 'EPUB' AND title = ? COLLATE NOCASE ORDER BY updated_at DESC`, "Dune")
	assert.Contains(t, plan, "library_books_title", plan)

	// 00005 covering partial indexes for Explore facets, status counts, and stats active buckets.
	plan = explain(`SELECT work_type, format, COUNT(*) FROM library_books GROUP BY work_type, format`)
	assert.Contains(t, plan, "library_books_worktype_format", plan)
	plan = explain(`SELECT b.reading_status, COUNT(*) FROM books b JOIN library_books l ON l.hash = b.book_hash WHERE b.user_id = ? AND b.deleted_at IS NULL AND b.reading_status IS NOT NULL AND b.reading_status != '' GROUP BY b.reading_status`, "u1")
	assert.Contains(t, plan, "books_status_live", plan)
	plan = explain(`SELECT DISTINCT CAST((p.start_time / 900) * 900 AS INTEGER) AS bucket FROM stat_pages p LEFT JOIN stat_books b ON b.user_id = p.user_id AND b.book_hash = p.book_hash WHERE p.user_id = ?1 AND p.start_time >= 0 AND p.duration >= 0 AND p.deleted_at IS NULL AND (b.deleted_at IS NULL OR p.start_time * 1000 >= b.deleted_at) ORDER BY bucket ASC`, "u1")
	assert.Contains(t, plan, "stat_pages_active", plan)
}

func TestMigration00004PrunesOnlyUntouchedProjections(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "migrate.db")
	st, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	defer st.Close()

	now := time.Now().UnixMilli()
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.CreateUser(ctx, db.CreateUserParams{
			ID: "u1", Username: "u1", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		addLib := func(hash string) error {
			return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: hash, Format: "EPUB", Size: 1, FileName: hash + ".epub", OriginalFilename: hash + ".epub",
				FilenameMd5: hash, Title: hash, Authors: "[]", Tags: "[]", WorkType: "unknown", LockedFields: "[]",
				CreatedAt: now, UpdatedAt: now,
			})
		}
		addBook := func(b db.UpsertBookParams) error {
			b.UserID = "u1"
			b.Format = "EPUB"
			b.Title = b.BookHash
			b.SyncedAt = now
			return q.UpsertBook(ctx, b)
		}
		for _, h := range []string{"untouched", "shelved", "statused", "progressed", "configured", "noted", "statted", "tombstoned"} {
			if err := addLib(h); err != nil {
				return err
			}
		}
		// 1. Untouched ADR 0013 auto-projection -> MUST BE DELETED.
		if err := addBook(db.UpsertBookParams{BookHash: "untouched"}); err != nil {
			return err
		}
		// 2. Shelved -> MUST SURVIVE.
		if err := addBook(db.UpsertBookParams{BookHash: "shelved", GroupName: new("科幻"), GroupID: new("1234567")}); err != nil {
			return err
		}
		// 3. Reading status set -> MUST SURVIVE.
		if err := addBook(db.UpsertBookParams{BookHash: "statused", ReadingStatus: new("reading")}); err != nil {
			return err
		}
		// 4. Progress set -> MUST SURVIVE.
		if err := addBook(db.UpsertBookParams{BookHash: "progressed", Progress: new("[10,100]")}); err != nil {
			return err
		}
		// 5. Has book_configs -> MUST SURVIVE.
		if err := addBook(db.UpsertBookParams{BookHash: "configured"}); err != nil {
			return err
		}
		if err := q.UpsertConfig(ctx, db.UpsertConfigParams{UserID: "u1", BookHash: "configured", UpdatedAt: &now}); err != nil {
			return err
		}
		// 6. Has book_notes -> MUST SURVIVE.
		if err := addBook(db.UpsertBookParams{BookHash: "noted"}); err != nil {
			return err
		}
		if err := q.UpsertNote(ctx, db.UpsertNoteParams{UserID: "u1", BookHash: "noted", ID: "n1", UpdatedAt: &now}); err != nil {
			return err
		}
		// 7. Has stat_books -> MUST SURVIVE.
		if err := addBook(db.UpsertBookParams{BookHash: "statted"}); err != nil {
			return err
		}
		if err := q.UpsertStatBook(ctx, db.UpsertStatBookParams{UserID: "u1", BookHash: "statted", Title: "T", Authors: "A", UpdatedAt: now}); err != nil {
			return err
		}
		// 8. Tombstoned -> MUST SURVIVE.
		if err := addBook(db.UpsertBookParams{BookHash: "tombstoned", DeletedAt: &now}); err != nil {
			return err
		}
		// 9. Private user-only book not in library_books -> MUST SURVIVE.
		return addBook(db.UpsertBookParams{BookHash: "private-only"})
	}))

	// Re-run migration 00004 SQL (and idempotent later migrations) to simulate upgrading an ADR 0013 database.
	_, err = st.W.ExecContext(ctx, `DELETE FROM goose_db_version WHERE version_id >= 4`)
	require.NoError(t, err)
	require.NoError(t, st.Close())

	st2, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	defer st2.Close()

	rows, err := st2.Q.PullBooks(ctx, db.PullBooksParams{UserID: "u1", Since: 0})
	require.NoError(t, err)
	hashes := make([]string, 0, len(rows))
	for _, r := range rows {
		hashes = append(hashes, r.BookHash)
	}
	assert.NotContains(t, hashes, "untouched")
	assert.ElementsMatch(t, []string{"shelved", "statused", "progressed", "configured", "noted", "statted", "tombstoned", "private-only"}, hashes)
}
