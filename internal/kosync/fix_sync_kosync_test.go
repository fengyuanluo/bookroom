package kosync

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

func TestResolveReplacesStaleLinkAndPutTimestampMatchesPersistedStamp(t *testing.T) {
	st, _, svc, uid := openKosyncEnv(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	doc := strings.Repeat("a", 32)
	workID := "wk_" + strings.Repeat("b", 32)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: workID, PrimaryHash: doc, Title: "Dune", Authors: `["Frank Herbert"]`,
			NormTitle: "dune", NormAuthor: "frankherbert", Tags: "[]", WorkType: "published",
			LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: doc, WorkID: workID, Format: "EPUB", Size: 1000, FileName: doc + ".epub",
			OriginalFilename: "dune.epub", FilenameMd5: doc, CreatedAt: now, UpdatedAt: now,
		})
	}))

	staleHash := strings.Repeat("f", 32)
	require.NoError(t, st.WQ.SaveKosyncLink(ctx, db.SaveKosyncLinkParams{UserID: uid, Document: doc, BookHash: staleHash}))

	first, err := svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: doc, Progress: "/body/p[1]", Percentage: 0.25, Device: "KOReader",
	})
	require.NoError(t, err)
	linked, err := st.Q.GetKosyncLink(ctx, db.GetKosyncLinkParams{UserID: uid, Document: doc})
	require.NoError(t, err)
	assert.Equal(t, doc, linked, "stale link must be replaced by the freshly resolved target")

	kp, err := st.Q.GetKosyncProgress(ctx, db.GetKosyncProgressParams{UserID: uid, Document: doc})
	require.NoError(t, err)
	assert.Equal(t, kp.Timestamp/1000, first.Timestamp, "Put timestamp must match the persisted millisecond stamp")

	second, err := svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: doc, Progress: "/body/p[2]", Percentage: 0.30, Device: "KOReader",
	})
	require.NoError(t, err)
	kp2, err := st.Q.GetKosyncProgress(ctx, db.GetKosyncProgressParams{UserID: uid, Document: doc})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, kp2.Timestamp, kp.Timestamp)
	assert.Equal(t, kp2.Timestamp/1000, second.Timestamp)
	assert.GreaterOrEqual(t, second.Timestamp, first.Timestamp)
}
