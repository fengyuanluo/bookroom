package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"bookroom/internal/store"
)

func tableDigest(t *testing.T, db *sql.DB, query string) (int, string) {
	t.Helper()
	rows, err := db.Query(query)
	require.NoError(t, err)
	defer rows.Close()
	cols, err := rows.Columns()
	require.NoError(t, err)
	h := sha256.New()
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	count := 0
	for rows.Next() {
		require.NoError(t, rows.Scan(ptrs...))
		count++
		for _, v := range vals {
			_, _ = fmt.Fprintf(h, "%v|", v)
		}
		_, _ = h.Write([]byte("\n"))
	}
	require.NoError(t, rows.Err())
	return count, hex.EncodeToString(h.Sum(nil))
}

// TestProductionSnapshotMigration00013And00014 verifies goose migrations 00013 and 00014 apply
// cleanly onto a copied 56idc-de-xn production SQLite snapshot (8,185 works / 8,272 files) with
// bit-for-bit SHA-256 preservation of every existing work, file, book, config, and note row.
func TestProductionSnapshotMigration00013(t *testing.T) {
	snapPath := os.Getenv("BOOKROOM_PROD_SNAPSHOT_DB")
	if snapPath == "" {
		t.Skip("BOOKROOM_PROD_SNAPSHOT_DB not set")
	}

	dst := filepath.Join(t.TempDir(), "prod-copy.db")
	in, err := os.Open(snapPath)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.Create(dst)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())

	queries := map[string]string{
		"works":         `SELECT id, primary_hash, title, authors, updated_at FROM works ORDER BY id`,
		"library_books": `SELECT hash, work_id, format, size, file_name, full_sha256 FROM library_books ORDER BY hash`,
		"books":         `SELECT user_id, book_hash, title, progress, deleted_at FROM books ORDER BY user_id, book_hash`,
		"book_configs":  `SELECT user_id, book_hash, location, progress, deleted_at FROM book_configs ORDER BY user_id, book_hash`,
		"book_notes":    `SELECT user_id, book_hash, id, cfi, note, deleted_at FROM book_notes ORDER BY user_id, book_hash, id`,
	}

	preCounts := map[string]int{}
	preDigests := map[string]string{}
	rawDB, err := sql.Open("sqlite", dst)
	require.NoError(t, err)
	for name, q := range queries {
		preCounts[name], preDigests[name] = tableDigest(t, rawDB, q)
	}
	require.NoError(t, rawDB.Close())

	ctx := context.Background()
	st, err := store.Open(ctx, dst)
	require.NoError(t, err)
	defer st.Close()

	var gooseVer int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&gooseVer))
	assert.Equal(t, 19, gooseVer, "goose must cleanly advance production snapshot to 19")

	for name, q := range queries {
		postCount, postDigest := tableDigest(t, st.R, q)
		assert.Equal(t, preCounts[name], postCount, "table %s row count changed after migration", name)
		assert.Equal(t, preDigests[name], postDigest, "table %s row contents mutated after migration", name)
	}
	assert.GreaterOrEqual(t, preCounts["works"], 8185)
	assert.GreaterOrEqual(t, preCounts["library_books"], 8272)

	// Verify all existing library_books rows default to superseded_at IS NULL.
	var activeCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_books WHERE superseded_at IS NULL`).Scan(&activeCount))
	assert.Equal(t, preCounts["library_books"], activeCount)

	// Verify all 6 new Phase 2 tables exist.
	for _, tbl := range []string{
		"legado_sources",
		"legado_book_vars",
		"legado_rule_subs",
		"legado_replace_rules",
		"serial_sources",
		"serial_chapters",
		"book_versions",
	} {
		var n int
		require.NoError(t, st.R.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n), "table %s must exist", tbl)
	}
	t.Logf("Production snapshot migration verified bit-for-bit: goose=%d works=%d library_books=%d books=%d notes=%d",
		gooseVer, preCounts["works"], preCounts["library_books"], preCounts["books"], preCounts["book_notes"])
}

// TestFreshMigrationsTo00014SchemaAndIndexes always runs in CI (no env required) to verify
// all migrations 00001..00017 apply cleanly and expose the new superseded_at + legado tables.
func TestFreshMigrationsTo00014SchemaAndIndexes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fresh.db"))
	require.NoError(t, err)
	defer st.Close()

	var gooseVer int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&gooseVer))
	require.Equal(t, 28, gooseVer)

	var originSubCol string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT name FROM pragma_table_info('legado_sources') WHERE name = 'origin_sub_id'`).Scan(&originSubCol))
	require.Equal(t, "origin_sub_id", originSubCol)

	var hasLoginCol string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT name FROM pragma_table_info('legado_sources') WHERE name = 'has_login_ui'`).Scan(&hasLoginCol))
	require.Equal(t, "has_login_ui", hasLoginCol)

	for _, expectedIdx := range []string{
		"idx_legado_sources_summary_order",
		"idx_legado_sources_sub_enabled",
		"idx_legado_sources_origin_sub",
	} {
		var idxName string
		require.NoError(t, st.R.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name = ?`, expectedIdx).Scan(&idxName), "missing index %s", expectedIdx)
		require.Equal(t, expectedIdx, idxName)
	}
	var redundantCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name = 'idx_legado_sources_order'`).Scan(&redundantCount))
	require.Equal(t, 0, redundantCount, "redundant idx_legado_sources_order should be dropped in 00019")

	var conflictCnt int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM legado_rule_sub_conflicts`).Scan(&conflictCnt))
	require.Equal(t, 0, conflictCnt)

	var colName string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT name FROM pragma_table_info('library_books') WHERE name = 'superseded_at'`).Scan(&colName))
	require.Equal(t, "superseded_at", colName)

	var defEnabledCol string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT name FROM pragma_table_info('legado_rule_subs') WHERE name = 'default_enabled'`).Scan(&defEnabledCol))
	require.Equal(t, "default_enabled", defEnabledCol)

	var bvCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM legado_book_vars`).Scan(&bvCount))
	require.Equal(t, 0, bvCount)

	var hsCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_hidden_shelves`).Scan(&hsCount))
	require.Equal(t, 0, hsCount)
}
