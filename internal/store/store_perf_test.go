package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStorePerfPragmasAndCompoundIndexes(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "perf.db"))
	require.NoError(t, err)
	defer st.Close()

	var tempStore int
	require.NoError(t, st.W.QueryRowContext(ctx, "PRAGMA temp_store").Scan(&tempStore))
	assert.Equal(t, 2, tempStore, "temp_store=MEMORY")

	var cacheSize int
	require.NoError(t, st.W.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&cacheSize))
	assert.Equal(t, -32768, cacheSize)

	var readCacheSize int
	require.NoError(t, st.R.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&readCacheSize))
	assert.Equal(t, -16384, readCacheSize)

	var walCheckpoint int
	require.NoError(t, st.W.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint").Scan(&walCheckpoint))
	assert.Equal(t, 4000, walCheckpoint)

	for _, idx := range []string{"book_configs_meta_hash", "book_notes_meta_hash", "stat_pages_user_book_updated"} {
		var name string
		err := st.R.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='index' AND name=?", idx).Scan(&name)
		require.NoError(t, err, "missing index %s", idx)
		assert.Equal(t, idx, name)
	}
}
