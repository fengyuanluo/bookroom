package scrape

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/testutil"
)

func fix5Service(entries ...*providerEntry) *Service {
	return &Service{
		entries:  entries,
		envFn:    EnvLookupFunc(nil),
		interval: time.Millisecond,
		http:     newCoverClient(),
		wake:     make(chan struct{}, 1),
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func fix5Entry(p Provider) *providerEntry {
	return &providerEntry{
		desc: normalizeDescriptor(Descriptor{
			ID: p.ID(), Name: p.ID(), WorkType: model.WorkTypePublished,
			DefaultPriority: 10, DefaultEnabled: true, DefaultRateLimit: 50,
		}),
		provider: p,
		envFn:    EnvLookupFunc(nil),
	}
}

// F-37: candidates are count/field capped before scoring; similarity is
// bounded on pathological strings.
func TestSanitizeCandidatesAndSimilarityBounds(t *testing.T) {
	in := make([]Candidate, 5000)
	for i := range in {
		in[i] = Candidate{
			ProviderID: strings.Repeat("x", 5000),
			Metadata: model.Metadata{
				Title:       strings.Repeat("题", 2000),
				Description: strings.Repeat("d", 20000),
				Authors:     make([]string, 100),
				Tags:        make([]string, 100),
			},
		}
	}
	out := sanitizeCandidates(in)
	require.Len(t, out, maxRawCandidates)
	assert.LessOrEqual(t, utf8.RuneCountInString(out[0].Title), maxCandidateTitle)
	assert.LessOrEqual(t, utf8.RuneCountInString(out[0].Description), maxCandidateDesc)
	assert.Len(t, out[0].Authors, 10)
	assert.Len(t, out[0].Tags, 20)

	start := time.Now()
	s := similarity(strings.Repeat("a", 20000), strings.Repeat("b", 20000))
	assert.Less(t, time.Since(start), time.Second)
	assert.GreaterOrEqual(t, s, 0.0)
}

// F-13/F-41: identical searches singleflight through the cache; a leader
// cancellation does not fail followers or negative-cache the query.
func TestProviderSearchCacheSingleflightLeaderCancel(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	p := &stubProvider{
		id: "cacheprov", workType: model.WorkTypePublished,
		search: func(ctx context.Context, q Query) ([]Candidate, error) {
			calls.Add(1)
			once.Do(func() { close(started) })
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []Candidate{{Provider: "cacheprov", ProviderID: "1", Metadata: model.Metadata{Title: "Dune"}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	entry := fix5Entry(p)
	svc := fix5Service(entry)
	q := Query{Title: "Dune"}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := svc.providerSearchCached(leaderCtx, entry, q, 5*time.Second)
		leaderDone <- err
	}()
	<-started
	followerDone := make(chan []Candidate, 1)
	go func() {
		cands, err := svc.providerSearchCached(context.Background(), entry, q, 5*time.Second)
		assert.NoError(t, err)
		followerDone <- cands
	}()
	time.Sleep(50 * time.Millisecond)
	cancelLeader()
	close(release)
	require.Len(t, <-followerDone, 1, "follower must not be poisoned by leader cancel")
	<-leaderDone
	assert.Equal(t, int32(1), calls.Load())

	// Cached: a third identical search does not hit the provider again.
	cands, err := svc.providerSearchCached(context.Background(), entry, q, 5*time.Second)
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, int32(1), calls.Load(), "identical search must be served from cache")
}

// F-13: the global provider-call semaphore bounds concurrency across
// independent searches.
func TestProviderCallSemaphoreBoundsConcurrency(t *testing.T) {
	svc := fix5Service()
	var inFlight, maxSeen atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < providerCallConcurrency*3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := svc.acquireProviderCall(context.Background())
			if err != nil {
				return
			}
			cur := inFlight.Add(1)
			for {
				old := maxSeen.Load()
				if cur <= old || maxSeen.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			inFlight.Add(-1)
			release()
		}()
	}
	wg.Wait()
	assert.LessOrEqual(t, maxSeen.Load(), int32(providerCallConcurrency))
}

// F-13: cover fetch rejects oversized bodies instead of truncating, and
// caches by URL.
func TestFetchCoverTruncationAndCache(t *testing.T) {
	var hits atomic.Int32
	bigPNG := append(testutil.PNG(t), make([]byte, 1200)...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.Contains(r.URL.Path, "big") {
			_, _ = w.Write(bigPNG)
			chunk := make([]byte, 64<<10)
			for range 200 {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
			return
		}
		_, _ = w.Write(bigPNG)
	}))
	defer srv.Close()
	p := &stubProvider{id: "coverprov", workType: model.WorkTypePublished}
	svc := fix5Service()
	svc.SetCoverHTTPClient(srv.Client())

	cov, ext := svc.fetchCover(context.Background(), p, srv.URL+"/big.png")
	assert.Nil(t, cov, "oversized cover must be rejected, not truncated")
	assert.Empty(t, ext)

	cov, ext = svc.fetchCover(context.Background(), p, srv.URL+"/c.png")
	require.NotEmpty(t, cov)
	assert.Equal(t, "png", ext)
	before := hits.Load()
	cov2, _ := svc.fetchCover(context.Background(), p, srv.URL+"/c.png")
	assert.Equal(t, cov, cov2)
	assert.Equal(t, before, hits.Load(), "second cover fetch must hit the cache")
}

// F-38/F-39: probe context respects live pause but never mutates it; the
// shared transport is one pool with HTTP/2 attempted.
func TestProbeRespectsPauseWithoutMutating(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := NewHTTPClient("probeprov", 50, "")
	c.SetHTTPClient(srv.Client())
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	_, err := c.Do(WithProbe(context.Background()), req)
	var pe *PauseError
	require.ErrorAs(t, err, &pe)
	assert.True(t, c.pausedUntilTime().IsZero(), "probe 429 must not pause the live client")

	// Live request pauses; a subsequent probe is short-circuited by the
	// pause without hitting upstream.
	req2, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	_, err = c.Do(context.Background(), req2)
	require.ErrorAs(t, err, &pe)
	assert.False(t, c.pausedUntilTime().IsZero())
	before := hits.Load()
	req3, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	_, err = c.Do(WithProbe(context.Background()), req3)
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, before, hits.Load(), "probe must not bypass the live pause")

	tr := sharedSafeTransport
	assert.True(t, tr.ForceAttemptHTTP2)
	assert.Equal(t, 8, tr.MaxConnsPerHost)
	c1 := newSafeHTTPClient(time.Second)
	c2 := newSafeHTTPClient(2 * time.Second)
	assert.Same(t, c1.Transport.(*http.Transport), c2.Transport.(*http.Transport), "providers must share one transport pool")
}

// F-39: JSON decode rejects overflow instead of silently truncating.
func TestDecodeJSONRejectsOverflow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"title":"%s"}`, strings.Repeat("a", MaxBodyBytes))
	}))
	defer srv.Close()
	c := NewHTTPClient("bigprov", 50, "")
	c.SetHTTPClient(srv.Client())
	var out struct {
		Title string `json:"title"`
	}
	err := c.GetJSON(context.Background(), srv.URL, nil, &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds")
}

// F-38: priority-only update does not rebuild; a rebuild adopts pause state.
func TestUpdateProviderPriorityOnlyAndAdoption(t *testing.T) {
	st, lib, _ := openScrapeTestEnv(t, false)
	ctx := context.Background()
	var builds atomic.Int32
	factory := func(rc RuntimeConfig) (Provider, error) {
		builds.Add(1)
		p := &adoptStub{id: "adoptprov"}
		p.BaseProvider, p.c = NewBase(normalizeDescriptor(Descriptor{
			ID: "adoptprov", Name: "Adopt", WorkType: model.WorkTypePublished,
			DefaultPriority: 10, DefaultEnabled: true, DefaultRateLimit: 50,
		}), true, "https://example.com", "")
		return p, nil
	}
	desc := normalizeDescriptor(Descriptor{
		ID: "adoptprov", Name: "Adopt", WorkType: model.WorkTypePublished,
		DefaultPriority: 10, DefaultEnabled: true, DefaultRateLimit: 50,
	})
	entry := &providerEntry{desc: desc, factory: factory, envFn: EnvLookupFunc(nil)}
	require.NoError(t, entry.rebuild())
	svc := fix5Service(entry)
	svc.st, svc.lib = st, lib

	// Pause the live client, then change only priority: no rebuild, pause kept.
	live := entry.provider.(*adoptStub)
	live.c.mu.Lock()
	live.c.until = time.Now().Add(time.Hour)
	live.c.mu.Unlock()
	before := builds.Load()
	_, err := svc.UpdateProvider(ctx, "adoptprov", model.UpdateMetadataProviderRequest{
		Priority: []byte("5"),
	})
	require.NoError(t, err)
	assert.Equal(t, before, builds.Load(), "priority-only update must not rebuild the provider")

	// Change rate limit: rebuild happens but pause state is adopted.
	_, err = svc.UpdateProvider(ctx, "adoptprov", model.UpdateMetadataProviderRequest{
		RateLimit: []byte("25"),
	})
	require.NoError(t, err)
	assert.Greater(t, builds.Load(), before)
	updated, ok := svc.snapshotEntry("adoptprov")
	require.True(t, ok)
	newLive := updated.provider.(*adoptStub)
	assert.False(t, newLive.c.pausedUntilTime().IsZero(), "rebuild must adopt the live pause window")
}

type adoptStub struct {
	BaseProvider
	id string
	c  *HTTPClient
}

func (p *adoptStub) Search(context.Context, Query) ([]Candidate, error) { return nil, nil }
func (p *adoptStub) Get(context.Context, string) (Candidate, error) {
	return Candidate{}, ErrNotFound
}

// F-12: claimDueJob claims each due job once and reclaims stale leases.
func TestClaimDueJobOnceAndStaleLease(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, true)
	ctx := context.Background()
	svc := fix5Service()
	svc.st, svc.lib = st, lib
	ep := testutil.WriteEPUB(t, dir, "claim.epub", testutil.EPUB{Title: "Claim", Author: "A"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)
	require.NotNil(t, bk.WorkId)
	workID := *bk.WorkId
	now := time.Now()
	_, err = st.W.ExecContext(ctx,
		`INSERT INTO scrape_jobs (work_id, status, attempts, next_run_at, last_error, updated_at) VALUES (?,'pending',0,?,'',?)
		 ON CONFLICT(work_id) DO UPDATE SET status='pending', next_run_at=excluded.next_run_at, updated_at=excluded.updated_at`,
		workID, now.UnixMilli(), now.UnixMilli())
	require.NoError(t, err)
	job, ok := svc.claimDueJob(ctx)
	require.True(t, ok)
	assert.Equal(t, workID, job.WorkID)
	_, ok = svc.claimDueJob(ctx)
	assert.False(t, ok, "a claimed (running, fresh lease) job must not be claimed twice")

	// Stale lease is reclaimable.
	_, err = st.W.ExecContext(ctx,
		`UPDATE scrape_jobs SET updated_at = ? WHERE work_id = ?`,
		now.Add(-scrapeJobLease-time.Minute).UnixMilli(), workID)
	require.NoError(t, err)
	job, ok = svc.claimDueJob(ctx)
	require.True(t, ok)
	assert.Equal(t, workID, job.WorkID)
}

// PR #18 review fix: Run must wait for spawned workers on shutdown, and a
// worker interrupted mid-autoFill must return its claimed 'running' job to
// 'pending' immediately (without attempt/backoff) using a detached context.
func TestRunGracefulShutdownRequeuesClaimedJob(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, true)
	ctx := context.Background()
	const isbn = "9780765382030"
	ep := testutil.WriteEPUB(t, dir, "shutdown.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert", ISBN: isbn})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)
	require.NotNil(t, bk.WorkId)
	workID := *bk.WorkId

	started := make(chan struct{})
	slow := &stubProvider{
		id: "slowprov", workType: model.WorkTypePublished,
		search: func(pCtx context.Context, _ Query) ([]Candidate, error) {
			close(started)
			<-pCtx.Done()
			return nil, pCtx.Err()
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), slow)
	now := time.Now()
	_, err = st.W.ExecContext(ctx,
		`INSERT INTO scrape_jobs (work_id, status, attempts, next_run_at, last_error, updated_at) VALUES (?,'pending',0,?,'',?)
		 ON CONFLICT(work_id) DO UPDATE SET status='pending', attempts=0, next_run_at=excluded.next_run_at, updated_at=excluded.updated_at`,
		workID, now.UnixMilli(), now.UnixMilli())
	require.NoError(t, err)

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		svc.Run(runCtx)
		close(runDone)
	}()
	<-started
	cancel()
	<-runDone

	job, err := st.Q.GetScrapeJob(ctx, workID)
	require.NoError(t, err)
	assert.Equal(t, string(model.ScrapeJobPending), job.Status, "shutdown must return claimed running job to pending")
	assert.Equal(t, int64(0), job.Attempts, "shutdown requeue must not increment attempts")
	assert.LessOrEqual(t, job.NextRunAt, time.Now().UnixMilli(), "requeued job must be immediately due")
}
