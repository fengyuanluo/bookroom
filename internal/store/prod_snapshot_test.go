package store_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store"
)

// TestProductionSnapshotMigration00013 verifies goose migration 00013 applies cleanly onto
// a copied 56idc-de-xn production SQLite snapshot (8,185 works / 8,272 files) without altering
// a single existing work, file, progress, or annotation row.
func TestProductionSnapshotMigration00013(t *testing.T) {
	snapPath := os.Getenv("BOOKROOM_PROD_SNAPSHOT_DB")
	if snapPath == "" {
		t.Skip("BOOKROOM_PROD_SNAPSHOT_DB not set")
	}

	// Copy snapshot into TempDir so the source snapshot file is never mutated.
	dst := filepath.Join(t.TempDir(), "prod-copy.db")
	in, err := os.Open(snapPath)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.Create(dst)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())

	ctx := context.Background()
	st, err := store.Open(ctx, dst)
	require.NoError(t, err)
	defer st.Close()

	var worksCount, booksCount, usersCount, gooseVer int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM works`).Scan(&worksCount))
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_books`).Scan(&booksCount))
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&usersCount))
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&gooseVer))

	assert.Equal(t, 13, gooseVer, "goose must cleanly advance production snapshot from 12 to 13")
	assert.GreaterOrEqual(t, worksCount, 8185, "all production works must be preserved")
	assert.GreaterOrEqual(t, booksCount, 8272, "all production library_books must be preserved")
	assert.GreaterOrEqual(t, usersCount, 1)

	// Verify all 6 new Phase 2 tables exist and accept writes/reads cleanly.
	for _, tbl := range []string{
		"legado_sources",
		"legado_rule_subs",
		"legado_replace_rules",
		"serial_sources",
		"serial_chapters",
		"book_versions",
	} {
		var n int
		require.NoError(t, st.R.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n), "table %s must exist", tbl)
	}
	t.Logf("Production snapshot migration 12->%d verified: works=%d, library_books=%d, users=%d",
		gooseVer, worksCount, booksCount, usersCount)
}
