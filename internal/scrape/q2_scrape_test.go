package scrape_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/scrape"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

type stubWebnovelProvider struct {
	id    string
	cands []scrape.Candidate
	full  scrape.Candidate
}

func (p *stubWebnovelProvider) ID() string               { return p.id }
func (p *stubWebnovelProvider) Name() string             { return p.id }
func (p *stubWebnovelProvider) WorkType() model.WorkType { return model.WorkTypeWebnovel }
func (p *stubWebnovelProvider) Enabled() (bool, string)  { return true, "" }
func (p *stubWebnovelProvider) Search(context.Context, scrape.Query) ([]scrape.Candidate, error) {
	return p.cands, nil
}
func (p *stubWebnovelProvider) Get(context.Context, string) (scrape.Candidate, error) {
	return p.full, nil
}

func TestScrapeTitleOnlyUniqueMatchSkippedNoQueryAndOptimisticGuard(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	lib, err := library.New(st, dataDir, 64<<20, false)
	require.NoError(t, err)

	// 1. Work with placeholder title + no authors + no ISBN yields skipped_no_query.
	const (
		wkNoQuery   = "wk_00000000000000000000000000000001"
		wkTitleOnly = "wk_00000000000000000000000000000002"
	)
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.InsertWork(ctx, db.InsertWorkParams{
		ID: wkNoQuery, PrimaryHash: "00000000000000000000000000000001",
		Title: "unknown.txt", Authors: "[]", NormTitle: "unknowntxt", NormAuthor: "",
		Tags: "[]", WorkType: "webnovel", LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, st.WQ.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
		WorkID: wkNoQuery, NextRunAt: now, UpdatedAt: now,
	}))

	// 2. Work with unique real title and empty authors matches via title-only lookup.
	require.NoError(t, st.WQ.InsertWork(ctx, db.InsertWorkParams{
		ID: wkTitleOnly, PrimaryHash: "00000000000000000000000000000002",
		Title: "独特标题小说", Authors: "[]", NormTitle: "独特标题小说", NormAuthor: "",
		Tags: "[]", WorkType: "webnovel", LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, st.WQ.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
		WorkID: wkTitleOnly, NextRunAt: now, UpdatedAt: now,
	}))

	svc := scrape.New(st, lib, 20*time.Millisecond, nil, &stubWebnovelProvider{
		id: "wnstub",
		cands: []scrape.Candidate{{
			ProviderID: "p1",
			Metadata: model.Metadata{
				Title:       "独特标题小说",
				Authors:     []string{"唯一匹配作者"},
				Description: "完整简介",
				Publisher:   "网文站",
				Language:    "zh-CN",
				WorkType:    model.WorkTypeWebnovel,
			},
		}},
		full: scrape.Candidate{
			ProviderID: "p1",
			Metadata: model.Metadata{
				Title:       "独特标题小说",
				Authors:     []string{"唯一匹配作者"},
				Description: "完整简介",
				Publisher:   "网文站",
				Language:    "zh-CN",
				WorkType:    model.WorkTypeWebnovel,
			},
		},
	})

	runCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go svc.Run(runCtx)
	svc.Wake()

	require.Eventually(t, func() bool {
		j1, err1 := st.Q.GetScrapeJob(ctx, wkNoQuery)
		j2, err2 := st.Q.GetScrapeJob(ctx, wkTitleOnly)
		return err1 == nil && err2 == nil &&
			j1.Status == string(model.ScrapeJobSkippedNoQuery) &&
			j2.Status == string(model.ScrapeJobDone)
	}, 2*time.Second, 20*time.Millisecond)

	meta, _, err := lib.WorkMetadata(ctx, wkTitleOnly)
	require.NoError(t, err)
	assert.Equal(t, []string{"唯一匹配作者"}, meta.Authors)

	// 3. Optimistic guard: UpdateScrapeJobIfRunning refuses stale expected_updated_at.
	rows, err := st.WQ.UpdateScrapeJobIfRunning(ctx, db.UpdateScrapeJobIfRunningParams{
		WorkID: wkTitleOnly, Status: "failed", Attempts: 1, NextRunAt: now, UpdatedAt: now + 100,
		ExpectedUpdatedAt: now - 9999,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), rows)
}
