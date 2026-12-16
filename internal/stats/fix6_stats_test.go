package stats

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store/db"
)

// F-35: Summary is cached per data_version and invalidated by a commit.
func TestFix6SummaryCacheInvalidatedByWrite(t *testing.T) {
	st, uid := openStatsStore(t)
	ctx := context.Background()
	svc := New(st)
	rng, err := NewRange(nil, nil, new("UTC"))
	require.NoError(t, err)

	before, err := svc.Summary(ctx, uid, rng)
	require.NoError(t, err)
	assert.Equal(t, int64(0), before.TotalSeconds)

	now := time.Now()
	require.NoError(t, st.WQ.UpsertStatPage(ctx, db.UpsertStatPageParams{
		UserID: uid, BookHash: "b1", Page: 1, StartTime: now.Unix() - 60,
		Duration: 120, TotalPages: 100, UpdatedAt: now.UnixMilli(),
	}))
	after, err := svc.Summary(ctx, uid, rng)
	require.NoError(t, err)
	assert.Equal(t, int64(120), after.TotalSeconds, "commit invalidates cached summary")

	again, err := svc.Summary(ctx, uid, rng)
	require.NoError(t, err)
	assert.Equal(t, after, again)
}
