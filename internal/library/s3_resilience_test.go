package library

import (
	"context"
	"errors"
	"image/color"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/blobstore"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/testutil"
)

type resilienceRT func(*http.Request) (*http.Response, error)

func (f resilienceRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type txProbeStore struct {
	blobstore.Store
	st    *store.Store
	on    atomic.Bool
	mu    sync.Mutex
	inTx  []string
	total int
}

func (p *txProbeStore) probe(op, key string) {
	if !p.on.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	c, err := p.st.W.Conn(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total++
	if err != nil {
		p.inTx = append(p.inTx, op+" "+key)
		return
	}
	_ = c.Close()
}

func (p *txProbeStore) Put(ctx context.Context, k string, r io.Reader, n int64, o blobstore.PutOptions) error {
	p.probe("Put", k)
	return p.Store.Put(ctx, k, r, n, o)
}

func (p *txProbeStore) PutFromFile(ctx context.Context, k, l string, o blobstore.PutOptions) (bool, error) {
	p.probe("PutFromFile", k)
	return p.Store.PutFromFile(ctx, k, l, o)
}

func (p *txProbeStore) Open(ctx context.Context, k string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	p.probe("Open", k)
	return p.Store.Open(ctx, k)
}

func (p *txProbeStore) Stat(ctx context.Context, k string) (blobstore.ObjectInfo, error) {
	p.probe("Stat", k)
	return p.Store.Stat(ctx, k)
}

func (p *txProbeStore) Delete(ctx context.Context, k string) error {
	p.probe("Delete", k)
	return p.Store.Delete(ctx, k)
}

func newResilienceLib(t *testing.T, rt http.RoundTripper) (*Service, *store.Store, *testutil.FakeS3, *txProbeStore, string) {
	t.Helper()
	fake := testutil.NewFakeS3(t, "bkt", "", "", "us-east-1")
	cfg := blobstore.S3Config{Endpoint: fake.APIServer.URL, Bucket: "bkt", PathStyle: true}
	if rt != nil {
		cfg.HTTPClient = &http.Client{Transport: rt}
	}
	s3, err := blobstore.NewS3(cfg.WithCredentials(fake.AccessKey, fake.SecretKey))
	require.NoError(t, err)
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "b.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	p := &txProbeStore{Store: s3, st: st}
	svc, err := NewWithBlobStore(st, dir, 64<<20, false, p)
	require.NoError(t, err)
	return svc, st, fake, p, dir
}

func ingestResilienceEPUB(t *testing.T, s *Service, title, salt, workID string) model.Book {
	t.Helper()
	b, _, err := s.IngestFile(context.Background(), testutil.WriteEPUB(t, t.TempDir(), title+".epub",
		testutil.EPUB{Title: title, Author: "作者", ISBN: "", Cover: true, Salt: salt}), IngestOptions{WorkID: workID})
	require.NoError(t, err)
	return b
}

func workIDOfHash(t *testing.T, st *store.Store, hash string) string {
	t.Helper()
	var w string
	require.NoError(t, st.R.QueryRow(`SELECT work_id FROM library_books WHERE hash=?`, hash).Scan(&w))
	return w
}

func TestLibraryS3TxProbeAndNoOrphans(t *testing.T) {
	svc, st, fake, p, _ := newResilienceLib(t, nil)
	ctx := context.Background()
	p.on.Store(true)

	a := ingestResilienceEPUB(t, svc, "甲", "1", "")
	wa := workIDOfHash(t, st, a.Hash)
	a2 := ingestResilienceEPUB(t, svc, "甲", "2", wa)
	_, err := svc.SetCover(ctx, "", a.Hash, makeLargePNG(t, 40, 40, color.RGBA{1, 1, 1, 255}))
	require.NoError(t, err)
	_, err = svc.SetCover(ctx, "", a.Hash, makeLargePNG(t, 40, 40, color.RGBA{2, 1, 1, 255}))
	require.NoError(t, err)
	_, err = svc.MoveFile(ctx, "", a2.Hash, nil)
	require.NoError(t, err)
	b := ingestResilienceEPUB(t, svc, "乙", "3", "")
	wb := workIDOfHash(t, st, b.Hash)
	_, err = svc.MergeWorks(ctx, "", []model.MergeWorksItem{{SourceWorkIds: []string{wb}, TargetWorkId: wa}})
	require.NoError(t, err)
	_, err = svc.MoveFile(ctx, "", a2.Hash, &wa)
	require.NoError(t, err)
	_, err = svc.DeleteCover(ctx, "", a.Hash)
	require.NoError(t, err)
	require.NoError(t, svc.Delete(ctx, b.Hash))
	require.NoError(t, svc.DeleteWork(ctx, wa))

	require.Empty(t, p.inTx, "zero S3 ops permitted inside SQLite write tx")
	require.Empty(t, fake.Keys(), "zero orphan objects permitted after deletes")
}

func TestLibraryS3MoveFileTransientFailure(t *testing.T) {
	var fail atomic.Bool
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		if fail.Load() && r.Method == http.MethodGet {
			return nil, errors.New("connection reset by peer")
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	svc, st, _, _, _ := newResilienceLib(t, rt)
	a := ingestResilienceEPUB(t, svc, "甲", "1", "")
	wa := workIDOfHash(t, st, a.Hash)
	a2 := ingestResilienceEPUB(t, svc, "甲", "2", wa)

	fail.Store(true)
	_, err := svc.MoveFile(context.Background(), "", a2.Hash, nil)
	require.Error(t, err, "transient S3 error must abort split rather than commit stripped work")
	require.Equal(t, wa, workIDOfHash(t, st, a2.Hash), "book must remain on original work after aborted split")
}

func TestLibraryS3ThumbNegativeCacheAndLegacyBackfill(t *testing.T) {
	svc, st, fake, _, dir := newResilienceLib(t, nil)
	ctx := context.Background()
	b := ingestResilienceEPUB(t, svc, "甲", "1", "")
	w := 320

	// (1) Legacy cover without stored cover_hash: backfills SQLite so restarts hit disk thumb directly.
	fake.PutRaw("covers/le/legacy.png", makeLargePNG(t, 800, 1000, color.RGBA{9, 9, 9, 255}), "image/png")
	_, err := st.W.Exec(`UPDATE works SET cover_file='legacy.png', cover_hash=''`)
	require.NoError(t, err)
	fake.ResetCounters()
	for range 5 {
		s2, err := NewWithBlobStore(st, dir, 64<<20, false, svc.blobs)
		require.NoError(t, err)
		_, err = s2.CoverRepresentation(ctx, b.Hash, &w)
		require.NoError(t, err)
	}
	require.Equal(t, 1, fake.CountRequests("api", "GetObject"), "legacy cover_hash backfill must prevent repeated S3 GETs across restarts")

	// (2) Oversized cover (>8192px) -> 422 cached negatively so repeated views don't spam S3.
	fake.PutRaw("covers/bi/big.png", makeLargePNG(t, 9000, 10, color.RGBA{9, 9, 9, 255}), "image/png")
	_, err = st.W.Exec(`UPDATE works SET cover_file='big.png', cover_hash='deadbeefdeadbeef'`)
	require.NoError(t, err)
	fake.ResetCounters()
	for range 20 {
		_, err := svc.CoverRepresentation(ctx, b.Hash, &w)
		require.Error(t, err)
	}
	require.Equal(t, 1, fake.CountRequests("api", "GetObject"), "oversize 422 cover must be negative-cached")
}

func TestLibraryS3ThumbStampedeAndEvictRace(t *testing.T) {
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			time.Sleep(30 * time.Millisecond)
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	svc, _, fake, _, _ := newResilienceLib(t, rt)
	ctx := context.Background()
	b := ingestResilienceEPUB(t, svc, "甲", "1", "")
	_, err := svc.SetCover(ctx, "", b.Hash, makeLargePNG(t, 800, 1000, color.RGBA{1, 1, 1, 255}))
	require.NoError(t, err)
	fake.ResetCounters()

	w := 320
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := svc.CoverRepresentation(ctx, b.Hash, &w)
			require.NoError(t, err)
			require.NotEmpty(t, r.Data)
		}()
	}
	wg.Wait()
	require.Equal(t, 1, fake.CountRequests("api", "GetObject"), "concurrent misses must collapse via singleflight")

	stop := make(chan struct{})
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ws := []int{160, 320, 640}[i%3]
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = svc.CoverRepresentation(ctx, b.Hash, &ws)
			}
		}(i)
	}
	for i := range 20 {
		_, err := svc.SetCover(ctx, "", b.Hash, makeLargePNG(t, 700, 100, color.RGBA{uint8(i), 7, 1, 255}))
		require.NoError(t, err)
	}
	close(stop)
	wg.Wait()

	files, _ := filepath.Glob(filepath.Join(svc.ThumbDir(), "*", "*"))
	for _, f := range files {
		require.False(t, strings.Contains(f, ".part-"), "no temp .part files left behind: %s", f)
	}
}

func TestLibraryS3CoverSizeLeaderCancelIsolation(t *testing.T) {
	started := make(chan struct{}, 4)
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodHead {
			started <- struct{}{}
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	svc, _, fake, _, _ := newResilienceLib(t, rt)
	fake.PutRaw("covers/aa/aa.png", []byte("12345"), "image/png")

	lctx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := svc.CoverSize(lctx, "covers/aa/aa.png")
		leaderDone <- err
	}()
	<-started

	followerRes := make(chan struct {
		sz  int64
		err error
	}, 1)
	go func() {
		sz, err := svc.CoverSize(context.Background(), "covers/aa/aa.png")
		followerRes <- struct {
			sz  int64
			err error
		}{sz, err}
	}()
	time.Sleep(80 * time.Millisecond)
	cancel()

	require.ErrorIs(t, <-leaderDone, context.Canceled)
	res := <-followerRes
	require.NoError(t, res.err, "healthy follower must succeed even after leader disconnects")
	require.Equal(t, int64(5), res.sz)
}

func TestLibraryS3SetSameCoverHealsMissingBlob(t *testing.T) {
	svc, st, fake, _, _ := newResilienceLib(t, nil)
	ctx := context.Background()
	b := ingestResilienceEPUB(t, svc, "甲", "1", "")
	img := makeLargePNG(t, 40, 40, color.RGBA{1, 1, 1, 255})
	_, err := svc.SetCover(ctx, "", b.Hash, img)
	require.NoError(t, err)

	var cf string
	require.NoError(t, st.R.QueryRow(`SELECT cover_file FROM works`).Scan(&cf))
	k := blobstore.CoverKey(cf)
	require.NoError(t, svc.blobs.Delete(ctx, k))

	_, err = svc.SetCover(ctx, "", b.Hash, img)
	require.NoError(t, err)
	got, ok := fake.GetBytes(k)
	require.True(t, ok, "re-uploading same cover key must heal missing blob and not delete it")
	require.Equal(t, img, got)
}
