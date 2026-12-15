package scrape

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/testutil"
)

func TestSafeRedirectPolicyBlocksDowngradeAndStripsCrossOriginHeaders(t *testing.T) {
	hc := newSafeHTTPClient(time.Second)
	require.NotNil(t, hc.CheckRedirect)

	via := httptest.NewRequest(http.MethodGet, "https://origin.example/start", nil)
	via.Header.Set("Authorization", "Bearer secret")
	via.Header.Set("X-Goog-Api-Key", "goog-key")
	via.Header.Set("Cookie", "sid=1")
	via.Header.Set("Referer", "https://origin.example/")

	next := httptest.NewRequest(http.MethodGet, "https://cdn.example/next", nil)
	next.Header.Set("Authorization", "Bearer secret")
	next.Header.Set("X-Goog-Api-Key", "goog-key")
	next.Header.Set("Cookie", "sid=1")
	next.Header.Set("Referer", "https://origin.example/")
	require.NoError(t, hc.CheckRedirect(next, []*http.Request{via}))
	assert.Empty(t, next.Header.Get("Authorization"))
	assert.Empty(t, next.Header.Get("X-Goog-Api-Key"))
	assert.Empty(t, next.Header.Get("Cookie"))
	assert.Empty(t, next.Header.Get("Referer"))

	// Credentialed https -> http downgrade must be refused.
	downgrade := httptest.NewRequest(http.MethodGet, "http://origin.example/next", nil)
	downgrade.Header.Set("Authorization", "Bearer secret")
	require.Error(t, hc.CheckRedirect(downgrade, []*http.Request{via}))

	// Redirect chains beyond MaxRedirects are rejected.
	chain := make([]*http.Request, 6)
	for i := range chain {
		chain[i] = httptest.NewRequest(http.MethodGet, "https://origin.example/hop", nil)
	}
	require.Error(t, hc.CheckRedirect(httptest.NewRequest(http.MethodGet, "https://origin.example/loop", nil), chain))
}

func TestSearchLateProviderDoesNotWriteStateAfterReturn(t *testing.T) {
	st, lib, dir := openScrapeTestEnv(t, false)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, dir, "late.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	release := make(chan struct{})
	returned := make(chan struct{})
	late := &stubProvider{
		id: "late-prov", workType: model.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			defer close(returned)
			<-release
			return nil, errors.New("late transport failure")
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), late)
	svc.searchTotalBudgetOverride = 40 * time.Millisecond
	svc.perProviderSearchOverride = 40 * time.Millisecond
	svc.searchWaitSlackOverride = 20 * time.Millisecond

	_, err = svc.Search(ctx, bk.Hash, model.MetadataQuery{})
	require.NoError(t, err)
	close(release)
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("late provider did not return")
	}
	time.Sleep(50 * time.Millisecond)

	row, dbErr := st.Q.GetProviderState(ctx, "late-prov")
	if dbErr == nil {
		assert.Empty(t, row.LastError, "a provider finishing after Search returned must not write provider_state")
	}
}

type probeIsoProvider struct {
	BaseProvider
	base string
	c    *HTTPClient
}

func (p *probeIsoProvider) Search(ctx context.Context, q Query) ([]Candidate, error) {
	var out struct {
		Title string `json:"title"`
	}
	if err := p.c.GetJSON(ctx, p.base+"/search", nil, &out); err != nil {
		return nil, err
	}
	return []Candidate{{Provider: "probe-iso", ProviderID: "1", Metadata: model.Metadata{Title: out.Title}}}, nil
}

func (p *probeIsoProvider) Get(ctx context.Context, id string) (Candidate, error) {
	return Candidate{Provider: "probe-iso", ProviderID: id, Metadata: model.Metadata{Title: "Dune"}}, nil
}

func TestTestProviderFactoryNilRestoresLivePauseState(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "probe.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)
	ep := testutil.WriteEPUB(t, dir, "dune.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	bk, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := int(status.Load()); code != http.StatusOK {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(code)
			return
		}
		_, _ = io.WriteString(w, `{"title":"Dune"}`)
	}))
	defer srv.Close()

	desc := normalizeDescriptor(Descriptor{
		ID: "probe-iso", Name: "ProbeIso", WorkType: model.WorkTypePublished,
		DefaultPriority: 10, DefaultEnabled: true, DefaultRateLimit: 10, SampleQuery: Query{Title: "Dune"},
	})
	p := &probeIsoProvider{base: srv.URL}
	p.BaseProvider, p.c = NewBase(desc, true, srv.URL, "")
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(100)

	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), p)

	status.Store(http.StatusTooManyRequests)
	probe, err := svc.TestProvider(ctx, "probe-iso", model.TestMetadataProviderRequest{})
	require.NoError(t, err)
	assert.False(t, probe.Ok)
	assert.Equal(t, model.ProviderDiagnosisRateLimited, probe.Diagnosis.Category)

	status.Store(http.StatusOK)
	res, err := svc.Search(ctx, bk.Hash, model.MetadataQuery{Provider: new("probe-iso")})
	require.NoError(t, err)
	require.Empty(t, res.Errors, "factory-less TestProvider must not leave the live HTTPClient paused")
	require.Len(t, res.Candidates, 1)
}
