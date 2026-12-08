package readest

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

// regression: INV-1.2 — noteFromWire must clamp future clock skew on CreatedAt, UpdatedAt, and DeletedAt
// just like books and book_configs, so skewed note pushes cannot permanently lock LWW resolution.
func TestNoteFromWireClampsFutureClocks(t *testing.T) {
	const now int64 = 1_700_000_000_000
	limit := now + maxConfigFutureSkewMs

	skewed := 1e16
	nearFuture := float64(now + 2000)
	zero := 0.0
	neg := -500.0
	inf := math.Inf(1)

	n, _ := noteFromWire(&model.ReadestNoteIn{
		BookHash:  "b1",
		Id:        "n1",
		CreatedAt: &skewed,
		UpdatedAt: &skewed,
		DeletedAt: &skewed,
	}, "u1", now)
	require.NotNil(t, n.CreatedAt)
	require.NotNil(t, n.UpdatedAt)
	require.NotNil(t, n.DeletedAt)
	assert.Equal(t, limit, *n.CreatedAt)
	assert.Equal(t, limit, *n.UpdatedAt)
	assert.Equal(t, limit, *n.DeletedAt)

	nNear, _ := noteFromWire(&model.ReadestNoteIn{
		BookHash:  "b1",
		Id:        "n2",
		CreatedAt: &nearFuture,
		UpdatedAt: &nearFuture,
		DeletedAt: &nearFuture,
	}, "u1", now)
	assert.Equal(t, int64(nearFuture), *nNear.CreatedAt)
	assert.Equal(t, int64(nearFuture), *nNear.UpdatedAt)
	assert.Equal(t, int64(nearFuture), *nNear.DeletedAt)

	nEdge, _ := noteFromWire(&model.ReadestNoteIn{
		BookHash:  "b1",
		Id:        "n3",
		CreatedAt: &inf,
		UpdatedAt: &neg,
		DeletedAt: &zero,
	}, "u1", now)
	assert.Equal(t, now, *nEdge.CreatedAt)
	assert.Equal(t, int64(0), *nEdge.UpdatedAt)
	assert.Nil(t, nEdge.DeletedAt)
}

// regression: INV-1.2 — pushing a 1e16 skewed note update or tombstone via Sync.Push must clamp at +60s
// so later edits past now+60s can still update the note.
func TestSyncPushNoteFutureSkewIsBoundedAndRecoverable(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)

	now := time.Now().UnixMilli()
	initialAt := float64(now)
	initialText := "initial highlight"
	noteType := "annotation"
	cfi := "epubcfi(/6/2!/4/2)"
	_, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Notes: &[]model.ReadestNoteIn{{
			BookHash:  "bookhash1",
			Id:        "note-1",
			Type:      &noteType,
			Cfi:       &cfi,
			Text:      &initialText,
			CreatedAt: &initialAt,
			UpdatedAt: &initialAt,
		}},
	})
	require.NoError(t, err)

	hugeSkew := 1e16
	poisonText := "poisoned"
	res, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Notes: &[]model.ReadestNoteIn{{
			BookHash:  "bookhash1",
			Id:        "note-1",
			Type:      &noteType,
			Cfi:       &cfi,
			Text:      &poisonText,
			CreatedAt: &hugeSkew,
			UpdatedAt: &hugeSkew,
			DeletedAt: &hugeSkew,
		}},
	})
	require.NoError(t, err)
	require.Len(t, res.Notes, 1)
	maxAllowed := time.Now().UnixMilli() + maxConfigFutureSkewMs + 2000
	require.NotNil(t, res.Notes[0].UpdatedAt)
	updatedMs, ok := parseISO(*res.Notes[0].UpdatedAt)
	require.True(t, ok)
	assert.LessOrEqual(t, updatedMs, maxAllowed)
	require.NotNil(t, res.Notes[0].DeletedAt)
	deletedMs, ok := parseISO(*res.Notes[0].DeletedAt)
	require.True(t, ok)
	assert.LessOrEqual(t, deletedMs, maxAllowed)

	stored, err := st.Q.GetNotesByIDs(ctx, db.GetNotesByIDsParams{UserID: user.ID, Ids: []string{"note-1"}})
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.NotNil(t, stored[0].UpdatedAt)
	require.NotNil(t, stored[0].DeletedAt)
	assert.LessOrEqual(t, *stored[0].UpdatedAt, maxAllowed)
	assert.LessOrEqual(t, *stored[0].DeletedAt, maxAllowed)

	// Simulate an edit once the +60s skew window elapses: it must cleanly outrank the clamped timestamps.
	afterSkew := float64(time.Now().UnixMilli() + maxConfigFutureSkewMs + 5000)
	recoveredText := "recovered highlight"
	clientNote, om := noteFromWire(&model.ReadestNoteIn{
		BookHash:  "bookhash1",
		Id:        "note-1",
		Type:      &noteType,
		Cfi:       &cfi,
		Text:      &recoveredText,
		CreatedAt: &initialAt,
		UpdatedAt: &afterSkew,
	}, user.ID, int64(afterSkew))
	merged := mergeNote(&clientNote, &stored[0], om)
	require.NotNil(t, merged)
	require.NotNil(t, merged.Text)
	assert.Equal(t, recoveredText, *merged.Text)
	assert.Nil(t, merged.DeletedAt)
}
