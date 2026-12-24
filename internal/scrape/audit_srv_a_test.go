package scrape

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestAuditSrvA_S8_01_ValidateBaseURLBlocksCloudMetadata(t *testing.T) {
	for _, rawURL := range []string{
		"http://100.100.100.200/latest/meta-data/",
		"http://[::ffff:100.100.100.200]/latest/meta-data/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://[::127.0.0.1]/admin",
		"http://192.88.99.1/test",
	} {
		assert.Error(t, validateBaseURL(rawURL), "validateBaseURL must reject %s", rawURL)
	}
	assert.NoError(t, validateBaseURL("https://api.example.com"))
}

func TestAuditSrvA_S8_07_EnqueueNeverOverwritesRunningJob(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, true)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, dir, "jobrace.epub", testutil.EPUB{Title: "并发任务", Author: "作者"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)
	workID := *bk.WorkId

	now := time.Now().UnixMilli()
	staleBefore := now - scrapeJobLease.Milliseconds()

	// 1. Seed fresh 'running' lease: EnqueueScrapeJob & UpdateScrapeJob must leave it 'running'.
	require.NoError(t, st.WQ.UpdateScrapeJob(ctx, db.UpdateScrapeJobParams{
		WorkID: workID, Status: scrapeJobRunning, Attempts: 0, NextRunAt: now, UpdatedAt: now, StaleBefore: staleBefore,
	}))
	require.NoError(t, st.WQ.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
		WorkID: workID, NextRunAt: now, UpdatedAt: now + 10, StaleBefore: staleBefore,
	}))
	got, err := st.Q.GetScrapeJob(ctx, workID)
	require.NoError(t, err)
	assert.Equal(t, scrapeJobRunning, got.Status)

	require.NoError(t, st.WQ.UpdateScrapeJob(ctx, db.UpdateScrapeJobParams{
		WorkID: workID, Status: string(model.ScrapeJobPending), Attempts: 1, NextRunAt: now, UpdatedAt: now + 20, StaleBefore: staleBefore,
	}))
	got2, err := st.Q.GetScrapeJob(ctx, workID)
	require.NoError(t, err)
	assert.Equal(t, scrapeJobRunning, got2.Status)

	// 2. Stale 'running' lease (> scrapeJobLease old) CAN be reclaimed by EnqueueScrapeJob.
	staleUpdated := now - scrapeJobLease.Milliseconds() - 5000
	_, err = st.W.ExecContext(ctx, `UPDATE scrape_jobs SET status = 'running', updated_at = ? WHERE work_id = ?`, staleUpdated, workID)
	require.NoError(t, err)
	require.NoError(t, st.WQ.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
		WorkID: workID, NextRunAt: now, UpdatedAt: now, StaleBefore: staleBefore,
	}))
	got3, err := st.Q.GetScrapeJob(ctx, workID)
	require.NoError(t, err)
	assert.Equal(t, string(model.ScrapeJobPending), got3.Status)

	// 3. Concurrent race: Service.Enqueue vs claimDueJob (explicitly resetting row to due 'pending' each round).
	svc := New(st, lib, 0, nil)
	claimedCount := 0
	reverted := 0
	for range 100 {
		ts := time.Now().UnixMilli()
		_, err = st.W.ExecContext(ctx,
			`UPDATE scrape_jobs SET status = 'pending', attempts = 0, next_run_at = ?, updated_at = ? WHERE work_id = ?`,
			ts-1000, ts-1000, workID)
		require.NoError(t, err)

		var wg sync.WaitGroup
		var claimed bool
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, claimed = svc.claimDueJob(ctx)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _ = svc.Enqueue(ctx, bk.Hash)
		}()
		close(start)
		wg.Wait()

		if claimed {
			claimedCount++
			row, qerr := st.Q.GetScrapeJob(ctx, workID)
			require.NoError(t, qerr)
			if row.Status != scrapeJobRunning {
				reverted++
			}
		}
	}
	assert.Greater(t, claimedCount, 0, "race test must exercise claimDueJob")
	assert.Zero(t, reverted, "Service.Enqueue must never overwrite a freshly claimed running job")
}

func TestAuditSrvA_S8_09_CacheSanitizesAccountsAndDeepClonesWebnovel(t *testing.T) {
	huge := strings.Repeat("章", 1<<20) // 3 MiB UTF-8
	su := "https://example.com/" + strings.Repeat("u", 5000)
	lu := strings.Repeat("t", 1000)
	ch := 123
	wc := int64(456789)
	st := model.WebnovelStatusOngoing
	c := Candidate{
		Provider:   "p",
		ProviderID: "1",
		Metadata: model.Metadata{
			Title: "测试",
			Webnovel: &model.WebnovelInfo{
				ChapterCount:  &ch,
				LatestChapter: &huge,
				LatestUpdate:  &lu,
				SourceUrl:     &su,
				Status:        &st,
				WordCount:     &wc,
			},
		},
	}

	san := sanitizeCandidate(c)
	require.NotNil(t, san.Webnovel)
	assert.LessOrEqual(t, len(*san.Webnovel.LatestChapter), maxCandidateField*4)
	assert.LessOrEqual(t, len(*san.Webnovel.LatestUpdate), 64*4)
	assert.LessOrEqual(t, len(*san.Webnovel.SourceUrl), maxCandidateURL*4)
	assert.NotSame(t, c.Webnovel, san.Webnovel)

	sz := candidatesSize([]Candidate{c})
	assert.GreaterOrEqual(t, sz, len(huge)+len(su)+len(lu))

	cloned := cloneCandidates([]Candidate{c})
	require.NotNil(t, cloned[0].Webnovel)
	assert.NotSame(t, c.Webnovel, cloned[0].Webnovel)
	assert.NotSame(t, c.Webnovel.LatestChapter, cloned[0].Webnovel.LatestChapter)
	mutated := "mutated"
	*cloned[0].Webnovel.LatestChapter = mutated
	assert.NotEqual(t, mutated, *c.Webnovel.LatestChapter)
}
