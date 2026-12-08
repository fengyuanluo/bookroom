package scrape

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func openScrapeTestEnv(t *testing.T, autoScrape bool) (*store.Store, *library.Service, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "scrape.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	lib, err := library.New(st, dir, 64<<20, autoScrape)
	require.NoError(t, err)
	return st, lib, dir
}

func TestWorkerPanicRecoverySearchAutoFillTestProvider(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, true)
	ctx := context.Background()
	const isbn = "9780765382030"
	ep := testutil.WriteEPUB(t, dir, "panic.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert", ISBN: isbn})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	panicker := &stubProvider{
		id: "panicker", workType: model.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			panic("boom during search")
		},
		get: func(context.Context, string) (Candidate, error) {
			panic("boom during get")
		},
	}
	healthy := &stubProvider{
		id: "healthy", workType: model.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			return []Candidate{{
				Provider:   "healthy",
				ProviderID: "h1",
				Metadata:   model.Metadata{Title: "Dune", Authors: []string{"Frank Herbert"}, ISBN: isbn},
			}}, nil
		},
		get: func(context.Context, string) (Candidate, error) {
			return Candidate{
				Provider:   "healthy",
				ProviderID: "h1",
				Metadata:   model.Metadata{Title: "Dune", Authors: []string{"Frank Herbert"}, ISBN: isbn, Description: "Recovered past panic"},
			}, nil
		},
	}

	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), panicker, healthy)

	// 1. Search recovers panic from panicker and still returns healthy's candidate.
	res, err := svc.Search(ctx, bk.Hash, model.MetadataQuery{})
	require.NoError(t, err)
	require.Len(t, res.Candidates, 1)
	assert.Equal(t, "healthy", res.Candidates[0].Provider)
	require.Len(t, res.Errors, 1)
	assert.Equal(t, "panicker", res.Errors[0].Provider)
	assert.Contains(t, res.Errors[0].Message, "panic")

	// 2. autoFill recovers panic from panicker and continues to healthy.
	require.NotNil(t, bk.WorkId)
	status, err := svc.autoFill(ctx, *bk.WorkId)
	require.NoError(t, err)
	assert.Equal(t, string(model.ScrapeJobDone), status)
	md, _, err := lib.Metadata(ctx, bk.Hash)
	require.NoError(t, err)
	assert.Equal(t, "Recovered past panic", md.Description)

	// 3. TestProvider recovers panics in both Search and Get.
	probeSearchPanic, err := svc.TestProvider(ctx, "panicker", model.TestMetadataProviderRequest{})
	require.NoError(t, err)
	assert.False(t, probeSearchPanic.Ok)
	assert.Contains(t, probeSearchPanic.Diagnosis.Message, "panic")

	panickyGet := &stubProvider{
		id: "panicget", workType: model.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			return []Candidate{{Provider: "panicget", ProviderID: "pg1", Metadata: model.Metadata{Title: "Dune"}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) {
			panic("get exploded")
		},
	}
	svc2 := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), panickyGet)
	probeGetPanic, err := svc2.TestProvider(ctx, "panicget", model.TestMetadataProviderRequest{})
	require.NoError(t, err)
	assert.False(t, probeGetPanic.Ok)
	assert.Contains(t, probeGetPanic.Diagnosis.Message, "panic")
}

func TestSearchPriorityOrderPipelinedAndNotScheduled(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, false)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, dir, "wave.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	// Part 1: Priority rank order and pipelined slot reuse.
	// Provider p00 finishes as soon as p01..p07 have entered Wave 0, immediately freeing its slot for p08
	// while p01..p07 are still blocked.
	var mu sync.Mutex
	var startOrder []string
	var wave0Entered sync.WaitGroup
	wave0Entered.Add(7)
	p08Entered := make(chan struct{})
	var p08Once sync.Once
	p01Release := make(chan struct{})

	provs := make([]Provider, 0, 12)
	for i := range 12 {
		idx := i
		id := fmt.Sprintf("p%02d", idx)
		provs = append(provs, &describableStub{stubProvider: &stubProvider{
			id: id, workType: model.WorkTypePublished,
			desc: &Descriptor{
				ID: id, Name: id, WorkType: model.WorkTypePublished,
				WorkTypes: []model.WorkType{model.WorkTypePublished}, DefaultPriority: (idx + 1) * 10, DefaultEnabled: true, DefaultRateLimit: 50,
			},
			search: func(pCtx context.Context, q Query) ([]Candidate, error) {
				mu.Lock()
				startOrder = append(startOrder, id)
				mu.Unlock()
				switch {
				case idx == 0:
					wave0Entered.Wait()
				case idx >= 1 && idx <= 7:
					wave0Entered.Done()
					select {
					case <-p01Release:
					case <-pCtx.Done():
					}
				case idx == 8:
					p08Once.Do(func() { close(p08Entered) })
					select {
					case <-p01Release:
					case <-pCtx.Done():
					}
				}
				return []Candidate{{Provider: id, ProviderID: "1", Metadata: model.Metadata{Title: "Dune", Authors: []string{"Frank Herbert"}}}}, nil
			},
			get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
		}})
	}

	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), provs...)
	go func() {
		<-p08Entered
		close(p01Release)
	}()

	res, err := svc.Search(ctx, bk.Hash, model.MetadataQuery{})
	require.NoError(t, err)
	assert.Len(t, res.Candidates, 12)
	// First 8 dispatched must all be from p00..p07, never p08..p11.
	require.Len(t, startOrder, 12)
	for _, s := range startOrder[:8] {
		assert.Less(t, s, "p08", "wave 0 must only run top 8 priority providers, got order %v", startOrder)
	}
	assert.Equal(t, "p08", startOrder[8], "p08 must take the slot freed by p00 before p09..p11")

	// Part 2: Providers unscheduled before searchCtx deadline are explicitly recorded in Errors as not_scheduled.
	blockProvs := make([]Provider, 0, 16)
	for i := range 16 {
		idx := i
		id := fmt.Sprintf("b%02d", idx)
		blockProvs = append(blockProvs, &describableStub{stubProvider: &stubProvider{
			id: id, workType: model.WorkTypePublished,
			desc: &Descriptor{
				ID: id, Name: id, WorkType: model.WorkTypePublished,
				WorkTypes: []model.WorkType{model.WorkTypePublished}, DefaultPriority: (idx + 1) * 10, DefaultEnabled: true, DefaultRateLimit: 50,
			},
			search: func(pCtx context.Context, q Query) ([]Candidate, error) {
				<-pCtx.Done()
				return nil, pCtx.Err()
			},
			get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
		}})
	}
	svcTight := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), blockProvs...)
	svcTight.searchTotalBudgetOverride = 80 * time.Millisecond
	svcTight.perProviderSearchOverride = 80 * time.Millisecond

	resTight, err := svcTight.Search(ctx, bk.Hash, model.MetadataQuery{})
	require.NoError(t, err)
	notScheduledCount := 0
	for _, pe := range resTight.Errors {
		if strings.Contains(pe.Message, "not_scheduled") {
			notScheduledCount++
		}
	}
	assert.Equal(t, 8, notScheduledCount, "remaining 8 unscheduled providers must be recorded in Errors")
}

func TestSearchHardTimeoutBoundaryAndDefaultTimeout(t *testing.T) {
	assert.Less(t, DefaultTimeout, perProviderSearch, "DefaultTimeout must be strictly below perProviderSearch")
	assert.Less(t, DefaultTimeout, perProviderAutoFill, "DefaultTimeout must be strictly below perProviderAutoFill")

	st, lib, dir := openScrapeTestEnv(t, false)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, dir, "hang.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	releaseHung := make(chan struct{})
	defer close(releaseHung)

	hung := &stubProvider{
		id: "hung", workType: model.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			// Intentionally ignore ctx!
			select {
			case <-releaseHung:
			case <-time.After(5 * time.Second):
			}
			return nil, nil
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	fast := &stubProvider{
		id: "fast", workType: model.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			return []Candidate{{Provider: "fast", ProviderID: "f1", Metadata: model.Metadata{Title: "Dune"}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}

	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), hung, fast)
	svc.searchTotalBudgetOverride = 60 * time.Millisecond
	svc.perProviderSearchOverride = 60 * time.Millisecond
	svc.searchWaitSlackOverride = 40 * time.Millisecond

	start := time.Now()
	res, err := svc.Search(ctx, bk.Hash, model.MetadataQuery{})
	elapsed := time.Since(start)
	require.NoError(t, err)
	assert.Less(t, elapsed, 500*time.Millisecond, "Search must enforce hard timeout boundary even when a provider ignores ctx")
	require.Len(t, res.Candidates, 1)
	assert.Equal(t, "fast", res.Candidates[0].Provider)
	require.Len(t, res.Errors, 1)
	assert.Equal(t, "hung", res.Errors[0].Provider)
	assert.Contains(t, res.Errors[0].Message, "timeout")
}

func TestRetryAfterAndPauseErrorCap6h(t *testing.T) {
	// Integer overflow / huge Retry-After capped at 6h.
	assert.Equal(t, maxPause, retryAfter("999999999", time.Hour))
	assert.Equal(t, maxPause, retryAfter("99999999999999999", time.Hour))

	// Far-future HTTP date capped at 6h.
	dFuture := retryAfter("Thu, 01 Jan 2099 00:00:00 GMT", time.Hour)
	assert.Equal(t, maxPause, dFuture)

	// Negative/zero/past values ignored -> fallback.
	assert.Equal(t, 5*time.Minute, retryAfter("-30", 5*time.Minute))
	assert.Equal(t, 5*time.Minute, retryAfter("0", 5*time.Minute))
	assert.Equal(t, 5*time.Minute, retryAfter("Wed, 01 Jan 2020 00:00:00 GMT", 5*time.Minute))

	// s.pause clamps future RetryAt to <= 6h and ignores past RetryAt.
	st, lib, _ := openScrapeTestEnv(t, false)
	ctx := context.Background()
	prov := &stubProvider{id: "cap-prov", workType: model.WorkTypePublished}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), prov)

	svc.pause(ctx, &PauseError{Provider: "cap-prov", RetryAt: time.Now().Add(720 * time.Hour), Reason: "429"})
	row, err := st.Q.GetProviderState(ctx, "cap-prov")
	require.NoError(t, err)
	assert.LessOrEqual(t, row.PausedUntil, time.Now().Add(maxPause+2*time.Second).UnixMilli())

	// Past RetryAt must not persist a pause.
	provPast := &stubProvider{id: "past-prov", workType: model.WorkTypePublished}
	svcPast := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), provPast)
	svcPast.pause(ctx, &PauseError{Provider: "past-prov", RetryAt: time.Now().Add(-time.Minute), Reason: "stale"})
	_, err = st.Q.GetProviderState(ctx, "past-prov")
	assert.Error(t, err, "past RetryAt must be ignored and not persisted")
}

func TestHTTPClientTransientRetryAndNoSingleHiccupPause(t *testing.T) {
	// 1. Transient connection reset on first GET succeeds on automatic retry without pausing.
	var hits atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &httptest.Server{
		Listener: ln,
		Config: &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := hits.Add(1)
				if n == 1 {
					if hj, ok := w.(http.Hijacker); ok {
						conn, _, hErr := hj.Hijack()
						if hErr == nil {
							_ = conn.Close()
							return
						}
					}
				}
				_, _ = w.Write([]byte(`{"ok":true}`))
			}),
		},
	}
	srv.Start()
	defer srv.Close()

	c := NewHTTPClient("retry-prov", 50, "")
	c.SetHTTPClient(srv.Client())
	var out map[string]any
	require.NoError(t, c.GetJSON(context.Background(), srv.URL+"/test", nil, &out))
	assert.Equal(t, int32(2), hits.Load(), "GET should retry once on transient EOF/reset and succeed")
	assert.Equal(t, true, out["ok"])

	// 2. Single failing transport error (not SSRF) must NOT freeze provider for 10 minutes;
	// only repeated failures (>=3) trigger a bounded PauseError.
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	c2 := NewHTTPClient("hiccup-prov", 50, "")
	c2.SetHTTPClient(dead.Client())

	// Failure #1 (after internal retries): NOT a PauseError!
	err = c2.GetJSON(context.Background(), deadURL+"/a", nil, &out)
	require.Error(t, err)
	var pe *PauseError
	assert.False(t, errors.As(err, &pe), "single transport hiccup must not trigger global pause")

	// Immediate healthy request still runs without being short-circuited by a 10m pause!
	require.NoError(t, c2.GetJSON(context.Background(), srv.URL+"/ok", nil, &out))

	// 3 consecutive transport failures trigger bounded PauseError (<= 6h).
	for i := range 2 {
		err = c2.GetJSON(context.Background(), deadURL+"/fail", nil, &out)
		require.Error(t, err)
		assert.False(t, errors.As(err, &pe), "failure %d below threshold must not pause yet", i+1)
	}
	err = c2.GetJSON(context.Background(), deadURL+"/fail", nil, &out)
	require.ErrorAs(t, err, &pe, "3rd consecutive transport failure must pause provider")
	assert.LessOrEqual(t, time.Until(pe.RetryAt), maxPause+time.Second)
}

func TestAutoFillTotalBudgetAndMaxProviders(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, true)
	ctx := context.Background()
	const isbn = "9780765382030"
	ep := testutil.WriteEPUB(t, dir, "af.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert", ISBN: isbn})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)
	require.NotNil(t, bk.WorkId)

	// 1. Max providers cap stops after N attempts.
	var calls atomic.Int32
	var provs []Provider
	for i := range 6 {
		id := fmt.Sprintf("af%d", i)
		provs = append(provs, &stubProvider{
			id: id, workType: model.WorkTypePublished,
			search: func(context.Context, Query) ([]Candidate, error) {
				calls.Add(1)
				return nil, nil
			},
			get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
		})
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), provs...)
	svc.autoFillMaxProvidersOverride = 3
	status, err := svc.autoFill(ctx, *bk.WorkId)
	require.NoError(t, err)
	assert.Equal(t, string(model.ScrapeJobNoMatch), status)
	assert.Equal(t, int32(3), calls.Load())

	// 2. Total budget bounds autoFill wall time even with many slow providers.
	var slowProvs []Provider
	for i := range 10 {
		id := fmt.Sprintf("slow%d", i)
		slowProvs = append(slowProvs, &stubProvider{
			id: id, workType: model.WorkTypePublished,
			search: func(pCtx context.Context, _ Query) ([]Candidate, error) {
				select {
				case <-time.After(150 * time.Millisecond):
				case <-pCtx.Done():
					return nil, pCtx.Err()
				}
				return nil, nil
			},
			get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
		})
	}
	svcSlow := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), slowProvs...)
	svcSlow.autoFillBudgetOverride = 120 * time.Millisecond
	svcSlow.perProviderAutoFillOverride = 100 * time.Millisecond
	start := time.Now()
	_, _ = svcSlow.autoFill(ctx, *bk.WorkId)
	assert.Less(t, time.Since(start), 400*time.Millisecond)
}

func TestEnqueueDoesNotResetAttemptsInTightLoop(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, true)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, dir, "enq.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert", ISBN: "9780765382030"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)
	require.NotNil(t, bk.WorkId)

	failing := &stubProvider{
		id: "fail", workType: model.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) { return nil, errors.New("upstream 500") },
		get:    func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), failing)

	// Simulate 2 failures -> attempts=2, status=pending. Calling Enqueue in tight loop must NOT reset attempts to 0.
	for range 2 {
		job, jerr := st.Q.GetScrapeJob(ctx, *bk.WorkId)
		require.NoError(t, jerr)
		svc.process(ctx, job)
	}
	job2, err := st.Q.GetScrapeJob(ctx, *bk.WorkId)
	require.NoError(t, err)
	assert.Equal(t, int64(2), job2.Attempts)

	_, err = svc.Enqueue(ctx, bk.Hash)
	require.NoError(t, err)
	afterLoop, err := st.Q.GetScrapeJob(ctx, *bk.WorkId)
	require.NoError(t, err)
	assert.Equal(t, int64(2), afterLoop.Attempts, "tight-loop Enqueue must preserve attempts")

	// Simulate reaching maxAttempts=5 -> status=failed. Subsequent Enqueue within cooldown returns 409 and preserves attempts=5.
	for range 3 {
		job, jerr := st.Q.GetScrapeJob(ctx, *bk.WorkId)
		require.NoError(t, jerr)
		svc.process(ctx, job)
	}
	failedJob, err := st.Q.GetScrapeJob(ctx, *bk.WorkId)
	require.NoError(t, err)
	assert.Equal(t, string(model.ScrapeJobFailed), failedJob.Status)
	assert.Equal(t, int64(maxAttempts), failedJob.Attempts)

	_, err = svc.Enqueue(ctx, bk.Hash)
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, ae.Status)

	stillFailed, err := st.Q.GetScrapeJob(ctx, *bk.WorkId)
	require.NoError(t, err)
	assert.Equal(t, string(model.ScrapeJobFailed), stillFailed.Status)
	assert.Equal(t, int64(maxAttempts), stillFailed.Attempts)
}

func TestClientCancelDoesNotPoisonLastError(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, false)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, dir, "cancel.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	started := make(chan struct{})
	slow := &stubProvider{
		id: "cancelprov", workType: model.WorkTypePublished,
		search: func(pCtx context.Context, _ Query) ([]Candidate, error) {
			close(started)
			<-pCtx.Done()
			return nil, pCtx.Err()
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), slow)

	reqCtx, cancel := context.WithCancel(ctx)
	go func() {
		<-started
		cancel()
	}()
	_, err = svc.Search(reqCtx, bk.Hash, model.MetadataQuery{})
	require.NoError(t, err)

	// provider_state must NOT have context canceled written to last_error!
	row, dbErr := st.Q.GetProviderState(ctx, "cancelprov")
	if dbErr == nil {
		assert.Empty(t, row.LastError, "client cancel must not poison provider_state.last_error")
	}
}

func TestSearchCandidateCapsAndDeduplication(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, false)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, dir, "caps.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	// 1. Single provider returning 50 unique + 4 duplicates -> capped at 20 and deduped.
	flood := &stubProvider{
		id: "flood", workType: model.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			var out []Candidate
			// Duplicate ISBN entries from same provider.
			out = append(out,
				Candidate{Provider: "flood", ProviderID: "dup-isbn-1", Metadata: model.Metadata{Title: "Dune", Authors: []string{"Frank Herbert"}, ISBN: "9780441172719"}},
				Candidate{Provider: "flood", ProviderID: "dup-isbn-2", Metadata: model.Metadata{Title: "Dune (Repub)", Authors: []string{"Frank Herbert"}, ISBN: "9780441172719"}},
				// Duplicate normalized title/author without ISBN.
				Candidate{Provider: "flood", ProviderID: "dup-title-1", Metadata: model.Metadata{Title: "Dune", Authors: []string{"Frank Herbert"}}},
				Candidate{Provider: "flood", ProviderID: "dup-title-2", Metadata: model.Metadata{Title: "Dune!", Authors: []string{"Frank Herbert"}}},
			)
			for i := range 40 {
				out = append(out, Candidate{
					Provider:   "flood",
					ProviderID: fmt.Sprintf("u-%d", i),
					Metadata:   model.Metadata{Title: fmt.Sprintf("Dune Volume %d", i), Authors: []string{"Frank Herbert"}},
				})
			}
			return out, nil
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), flood)
	res, err := svc.Search(ctx, bk.Hash, model.MetadataQuery{})
	require.NoError(t, err)
	assert.Len(t, res.Candidates, maxCandidatesPerProvider)

	// 2. 15 providers each returning 20 unique candidates (300 total) -> capped globally at 200.
	var many []Provider
	for p := range 15 {
		pid := fmt.Sprintf("many-%02d", p)
		many = append(many, &describableStub{stubProvider: &stubProvider{
			id: pid, workType: model.WorkTypePublished,
			desc: &Descriptor{
				ID: pid, Name: pid, WorkType: model.WorkTypePublished,
				WorkTypes: []model.WorkType{model.WorkTypePublished}, DefaultPriority: (p + 1) * 10, DefaultEnabled: true, DefaultRateLimit: 50,
			},
			search: func(context.Context, Query) ([]Candidate, error) {
				out := make([]Candidate, 0, 25)
				for i := range 25 {
					out = append(out, Candidate{
						Provider:   pid,
						ProviderID: fmt.Sprintf("%s-%d", pid, i),
						Metadata:   model.Metadata{Title: fmt.Sprintf("Dune %s %d", pid, i), Authors: []string{"Frank Herbert"}},
					})
				}
				return out, nil
			},
			get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
		}})
	}
	svcMany := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), many...)
	resMany, err := svcMany.Search(ctx, bk.Hash, model.MetadataQuery{})
	require.NoError(t, err)
	assert.Len(t, resMany.Candidates, maxTotalCandidates)
}

func TestCountryCodeISO3166Allowlist(t *testing.T) {
	for _, valid := range []string{"us", "cn", "jp", "gb", "de", "fr", "tw", "hk"} {
		assert.True(t, ValidCountryCode(valid), "expected %q to be valid ISO-3166-1 alpha-2", valid)
	}
	for _, invalid := range []string{"xx", "zz", "aa", "qq", "US", "usa", "12"} {
		assert.False(t, ValidCountryCode(invalid), "expected %q to be rejected", invalid)
	}

	st, lib, _ := openScrapeTestEnv(t, false)
	ctx := context.Background()
	desc := normalizeDescriptor(Descriptor{
		ID: "appletest", Name: "AppleTest", WorkType: model.WorkTypePublished, DefaultPriority: 10, DefaultEnabled: true,
		SettingsSchema: []SettingField{{Key: "country", Label: "Country", Type: "string"}},
	})
	entry := &providerEntry{
		desc:  desc,
		envFn: EnvLookupFunc(nil),
		factory: func(RuntimeConfig) (Provider, error) {
			return &stubProvider{id: "appletest", workType: model.WorkTypePublished}, nil
		},
	}
	require.NoError(t, entry.rebuild())
	svc := &Service{
		st: st, lib: lib, entries: []*providerEntry{entry}, envFn: EnvLookupFunc(nil),
		interval: time.Millisecond, http: newCoverClient(), wake: make(chan struct{}, 1),
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	_, err := svc.UpdateProvider(ctx, "appletest", model.UpdateMetadataProviderRequest{
		Settings: json.RawMessage(`{"country":"xx"}`),
	})
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)
}

func TestErrorBodyNormalizedAndTruncatedTo240(t *testing.T) {
	multilineBody := "{\n  \"error\": {\n    \"message\": \"" + strings.Repeat("bad-country ", 40) + "\"\n  }\n}"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, multilineBody)
	}))
	defer srv.Close()

	c := NewHTTPClient("norm-prov", 50, "")
	c.SetHTTPClient(srv.Client())
	var out any
	err := c.GetJSON(context.Background(), srv.URL+"/err", nil, &out)
	var ue *UpstreamError
	require.ErrorAs(t, err, &ue)
	assert.NotContains(t, ue.Message, "\n")
	assert.NotContains(t, ue.Message, "\t")
	assert.NotContains(t, ue.Message, "  ")
	assert.LessOrEqual(t, utf8.RuneCountInString(ue.Message), 240)

	st, lib, dir := openScrapeTestEnv(t, false)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, dir, "errnorm.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	prov := &stubProvider{
		id: "norm-prov", workType: model.WorkTypePublished,
		search: func(pCtx context.Context, _ Query) ([]Candidate, error) {
			var v any
			return nil, c.GetJSON(pCtx, srv.URL+"/err", nil, &v)
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), prov)
	_, err = svc.Search(ctx, bk.Hash, model.MetadataQuery{})
	require.NoError(t, err)

	row, err := st.Q.GetProviderState(ctx, "norm-prov")
	require.NoError(t, err)
	assert.NotEmpty(t, row.LastError)
	assert.NotContains(t, row.LastError, "\n")
	assert.NotContains(t, row.LastError, "\r")
	assert.NotContains(t, row.LastError, "\t")
	assert.LessOrEqual(t, utf8.RuneCountInString(row.LastError), 240)
	_ = db.ProviderState(row)
}
