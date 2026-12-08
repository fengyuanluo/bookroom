//go:build !race

package library

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// regression: INV-PERF-LIST
func TestListRelevanceAllocationBudget(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Seed 2200 works so Q="修仙" exceeds maxRelevanceCandidate (2000), exercising
	// the full slim probe + UNION ALL exact/prefix + fallback + PrepareQuery + hydrateWorks path.
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := range 2200 {
			h := fmt.Sprintf("b%031x", i+1)
			title := fmt.Sprintf("第%d卷 修仙传说 Book %d", i, i)
			authors := fmt.Sprintf(`["作者%d"]`, i%50)
			w := db.Work{
				ID: "wk_" + h, PrimaryHash: h,
				Title: title, Authors: authors,
				NormTitle: store.NormWorkTitle(title), NormAuthor: store.NormWorkAuthorsJSON(authors),
				Tags: fmt.Sprintf(`["tag%d"]`, i%20), WorkType: string(model.WorkTypeUnknown), LockedFields: "[]",
				CreatedAt: now + int64(i), UpdatedAt: now + int64(i),
			}
			if err := q.InsertWork(ctx, insertWorkParams(&w)); err != nil {
				return err
			}
			if err := q.InsertLibraryBook(ctx, insertBookParams(&db.LibraryBook{
				Hash: h, WorkID: w.ID, Format: "EPUB", Size: 100,
				FileName: "b.epub", OriginalFilename: "b.epub", FilenameMd5: h,
				CreatedAt: now + int64(i), UpdatedAt: now + int64(i),
			})); err != nil {
				return err
			}
		}
		return nil
	}))

	// Warm Service.scorer caches before measuring steady-state allocation budget.
	page, err := svc.List(ctx, uid, ListQuery{Q: "修仙", Sort: "relevance", Limit: 50})
	require.NoError(t, err)
	require.Len(t, page.Items, 50)
	require.Equal(t, 2000, page.Total)

	// Measure steady-state allocations cleanly without brittle wall-clock assertions.
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			got, err := svc.List(ctx, uid, ListQuery{Q: "修仙", Sort: "relevance", Limit: 50})
			if err != nil || len(got.Items) != 50 {
				b.Fatalf("unexpected List result: err=%v len=%d", err, len(got.Items))
			}
		}
	})
	if res.AllocsPerOp() > 33000 {
		t.Fatalf("listRelevance allocs/op = %d, want <= 33000 (regression guard vs pre-opt ~80k; nominal ~26.8k)", res.AllocsPerOp())
	}
	if res.AllocedBytesPerOp() > 3100000 {
		t.Fatalf("listRelevance B/op = %d, want <= 3100000 (regression guard vs pre-opt ~8MB; nominal ~2.45MB)", res.AllocedBytesPerOp())
	}
}
