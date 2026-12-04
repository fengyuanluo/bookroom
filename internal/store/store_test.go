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
}
