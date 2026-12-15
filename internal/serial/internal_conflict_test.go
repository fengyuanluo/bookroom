package serial

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/store"
)

func TestUpsertAndVerifyLibraryHashConflictAndRestore(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	now := int64(1_700_000_000_000)
	_, err = st.W.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, is_admin, created_at, updated_at) VALUES ('u1', 'alice', 'hash', 1, ?, ?)`, now, now)
	require.NoError(t, err)

	workA := "wk_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	workB := "wk_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	hashX := "0123456789abcdef0123456789abcdef"
	insertWork := func(id string) {
		_, err := st.W.ExecContext(ctx, `
INSERT INTO works (id, primary_hash, title, authors, norm_title, norm_author, description, language, tags,
  work_type, metadata_source, created_at, updated_at)
VALUES (?, ?, 'T', '[]', '', '', '', 'zh-CN', '[]', 'webnovel', '', ?, ?)`, id, hashX, now, now)
		require.NoError(t, err)
	}
	insertWork(workA)
	insertWork(workB)
	_, err = st.W.ExecContext(ctx, `
INSERT INTO library_books (hash, work_id, format, size, file_name, original_filename, filename_md5, full_sha256, created_at, updated_at)
VALUES (?, ?, 'EPUB', 10, ?, ?, ?, ?, ?, ?)`, hashX, workA, hashX+".epub", "a.epub", hashX, "sha-a", now, now)
	require.NoError(t, err)

	tx, err := st.W.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()

	// Cross-work hash reuse must be rejected as 409 Conflict.
	err = upsertSerialLibraryBookTx(ctx, tx, workB, hashX, "b.epub", hashX, 10, "sha-a", "", now)
	ae, ok := apperr.As(err)
	require.True(t, ok, "expected apperr, got %v", err)
	require.Equal(t, http.StatusConflict, ae.Status)

	// Same work but mismatched size / full_sha256 must be rejected too.
	err = upsertSerialLibraryBookTx(ctx, tx, workA, hashX, "a.epub", hashX, 11, "sha-a", "", now)
	ae, ok = apperr.As(err)
	require.True(t, ok)
	require.Equal(t, http.StatusConflict, ae.Status)

	err = upsertSerialLibraryBookTx(ctx, tx, workA, hashX, "a.epub", hashX, 10, "sha-different", "", now)
	ae, ok = apperr.As(err)
	require.True(t, ok)
	require.Equal(t, http.StatusConflict, ae.Status)

	// Marking the old revision superseded and upserting the same hash resets superseded_at to NULL.
	require.NoError(t, tx.Commit())
	_, err = st.W.ExecContext(ctx, `UPDATE library_books SET superseded_at = ? WHERE hash = ?`, now, hashX)
	require.NoError(t, err)
	tx2, err := st.W.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, upsertSerialLibraryBookTx(ctx, tx2, workA, hashX, "a.epub", hashX, 10, "sha-a", "", now+1))
	require.NoError(t, tx2.Commit())
	var superseded *int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT superseded_at FROM library_books WHERE hash = ?`, hashX).Scan(&superseded))
	require.Nil(t, superseded)
}
