package kosync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
)

// F-36: identical repeat Put does not rewrite or bump the clock.
func TestFix6KosyncRepeatPutShortCircuits(t *testing.T) {
	st, _, svc, uid := openKosyncEnv(t)
	ctx := context.Background()
	in := model.KosyncProgressIn{
		Document: "doc123", Progress: "42", Percentage: 0.42, Device: "KOReader",
	}
	first, err := svc.Put(ctx, uid, in)
	require.NoError(t, err)
	v1, err := st.DataVersion(ctx)
	require.NoError(t, err)

	second, err := svc.Put(ctx, uid, in)
	require.NoError(t, err)
	assert.Equal(t, first.Timestamp, second.Timestamp, "repeat push keeps original timestamp")
	v2, err := st.DataVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, v1, v2, "repeat push performs no write")

	// A changed position still writes and advances.
	in.Progress, in.Percentage = "43", 0.43
	third, err := svc.Put(ctx, uid, in)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, third.Timestamp, first.Timestamp)
	v3, err := st.DataVersion(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, v2, v3)
}
