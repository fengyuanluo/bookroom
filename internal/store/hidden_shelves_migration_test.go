package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"bookroom/internal/store"
)

func TestMigration00028HiddenShelvesUpDown(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "m28.db")

	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	defer rawDB.Close()

	prov, err := store.NewMigrationProvider(rawDB)
	require.NoError(t, err)

	_, err = prov.UpTo(ctx, 27)
	require.NoError(t, err)

	var exists int
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='user_hidden_shelves'`).Scan(&exists))
	require.Equal(t, 0, exists)

	_, err = prov.UpByOne(ctx)
	require.NoError(t, err)
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='user_hidden_shelves'`).Scan(&exists))
	require.Equal(t, 1, exists)

	_, err = prov.Down(ctx)
	require.NoError(t, err)
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='user_hidden_shelves'`).Scan(&exists))
	require.Equal(t, 0, exists)
}
