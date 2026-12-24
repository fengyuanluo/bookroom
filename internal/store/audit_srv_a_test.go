package store_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func TestAuditSrvA_S3_12_OpenMemorySharedAndIsolated(t *testing.T) {
	ctx := context.Background()
	st1, err := store.Open(ctx, ":memory:")
	require.NoError(t, err)
	defer st1.Close()

	st2, err := store.Open(ctx, ":memory:")
	require.NoError(t, err)
	defer st2.Close()

	now := time.Now().UnixMilli()
	require.NoError(t, st1.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u1", Username: "alice", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))

	var cnt1, cnt2 int
	require.NoError(t, st1.R.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&cnt1))
	require.NoError(t, st2.R.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&cnt2))
	assert.Equal(t, 1, cnt1, "R pool must see W pool commits on shared :memory: DB")
	assert.Equal(t, 0, cnt2, "distinct Open(:memory:) calls must remain isolated")

	_, err = st1.DataVersion(ctx)
	require.NoError(t, err)
}

func TestAuditSrvA_S3_13_S3_14_IndexesBackupAndCheckpoint(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "audit.db"))
	require.NoError(t, err)
	defer st.Close()

	// S3-13: works_audiobook_primary_hash index serves audiobook lookup by primary_hash.
	rows, err := st.R.QueryContext(ctx,
		`EXPLAIN QUERY PLAN SELECT id FROM works WHERE primary_hash = '00000000000000000000000000000000' AND work_type = 'audiobook' LIMIT 1`)
	require.NoError(t, err)
	defer rows.Close()
	var plans []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		plans = append(plans, detail)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, strings.Join(plans, " | "), "works_audiobook_primary_hash")

	// S3-14: CheckpointWALTruncate scans all 3 columns cleanly; Backup writes 0600 file.
	require.NoError(t, st.CheckpointWALTruncate(ctx))
	backupPath := filepath.Join(dir, "backup.db")
	require.NoError(t, st.Backup(ctx, backupPath))
	fi, err := os.Stat(backupPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
}
