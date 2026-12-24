package kosync

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
)

func TestAudit_S4_09_RejectsOversizedDeviceAndDeviceID(t *testing.T) {
	_, _, svc, uid := openKosyncEnv(t)
	ctx := context.Background()

	doc := strings.Repeat("a", 32)
	overDevice := strings.Repeat("d", maxDeviceLength+1)
	_, err := svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   doc,
		Progress:   "1",
		Percentage: 0.25,
		Device:     overDevice,
	})
	assert.Error(t, err)

	overID := strings.Repeat("i", maxDeviceLength+1)
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   doc,
		Progress:   "1",
		Percentage: 0.25,
		Device:     "KOReader",
		DeviceId:   &overID,
	})
	assert.Error(t, err)

	exactDevice := strings.Repeat("d", maxDeviceLength)
	exactID := strings.Repeat("i", maxDeviceLength)
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   doc,
		Progress:   "1",
		Percentage: 0.25,
		Device:     exactDevice,
		DeviceId:   &exactID,
	})
	assert.NoError(t, err)
}

func TestAudit_S4_16_RejectedRegressionTimestampAndDocumentValidation(t *testing.T) {
	st, _, svc, uid := openKosyncEnv(t)
	ctx := context.Background()

	// Invalid document strings must be rejected by Get (matching Put).
	for _, badDoc := range []string{"", "bad:doc", "bad/doc", "bad doc", "bad\tdoc"} {
		_, err := svc.Get(ctx, uid, badDoc)
		assert.Error(t, err, "Get(%q) must fail validation", badDoc)
	}

	// Cross-device regression must return the persisted server timestamp rather than a freshly bumped now.
	doc := strings.Repeat("b", 32)
	devA := "dev-a"
	devB := "dev-b"
	_, err := svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   doc,
		Progress:   "/body/p[50]",
		Percentage: 0.75,
		Device:     "DeviceA",
		DeviceId:   &devA,
	})
	require.NoError(t, err)

	// Backdate persisted server timestamp by 60 seconds so any fallback to time.Now() is unmistakable.
	persistedSec := time.Now().Unix() - 60
	_, err = st.W.ExecContext(ctx, `UPDATE kosync_progress SET timestamp = ? WHERE user_id = ? AND document = ?`, persistedSec*1000, uid, doc)
	require.NoError(t, err)

	r2, err := svc.Put(ctx, uid, model.KosyncProgressIn{
		Document:   doc,
		Progress:   "/body/p[5]",
		Percentage: 0.10,
		Device:     "DeviceB",
		DeviceId:   &devB,
	})
	require.NoError(t, err)
	assert.Equal(t, persistedSec, r2.Timestamp, "rejected cross-device regression must return persisted timestamp, not now")

	got, err := svc.Get(ctx, uid, doc)
	require.NoError(t, err)
	require.NotNil(t, got.Percentage)
	assert.InDelta(t, 0.75, *got.Percentage, 1e-9)
}
