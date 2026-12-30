package serial

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/blobstore"
	"bookroom/internal/legado"
	"bookroom/internal/library"
	"bookroom/internal/store"
	"bookroom/internal/testutil"
)

type resilienceRT func(*http.Request) (*http.Response, error)

func (f resilienceRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeSolidPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := range 16 {
		img.SetRGBA(i%4, i/4, c)
	}
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, img))
	return b.Bytes()
}

// txProbeStore checks for every blob op whether the single SQLite writer connection is held.
type txProbeStore struct {
	blobstore.Store
	st     *store.Store
	on     atomic.Bool
	mu     sync.Mutex
	inTx   []string
	total  int
	prePut func(key string)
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
	if p.prePut != nil {
		p.prePut(k)
	}
	return p.Store.Put(ctx, k, r, n, o)
}

func (p *txProbeStore) PutFromFile(ctx context.Context, k, l string, o blobstore.PutOptions) (bool, error) {
	p.probe("PutFromFile", k)
	return p.Store.PutFromFile(ctx, k, l, o)
}

func (p *txProbeStore) Open(ctx context.Context, k string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	p.probe("Open(GET)", k)
	return p.Store.Open(ctx, k)
}

func (p *txProbeStore) Stat(ctx context.Context, k string) (blobstore.ObjectInfo, error) {
	p.probe("Stat(HEAD)", k)
	return p.Store.Stat(ctx, k)
}

func (p *txProbeStore) Delete(ctx context.Context, k string) error {
	p.probe("Delete", k)
	return p.Store.Delete(ctx, k)
}

func (p *txProbeStore) assertClean(t *testing.T, name string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Empty(t, p.inTx, "zero S3 ops permitted inside SQLite write tx [%s]", name)
	p.inTx, p.total = nil, 0
}

func newResilienceSerial(t *testing.T, rt http.RoundTripper) (*Service, *store.Store, *testutil.FakeS3, *txProbeStore, string) {
	t.Helper()
	fake := testutil.NewFakeS3(t, "bkt", "", "", "us-east-1")
	cfg := blobstore.S3Config{Endpoint: fake.APIServer.URL, Region: "us-east-1", Bucket: "bkt", PathStyle: true}
	if rt != nil {
		cfg.HTTPClient = &http.Client{Transport: rt}
	}
	s3, err := blobstore.NewS3(cfg.WithCredentials(fake.AccessKey, fake.SecretKey))
	require.NoError(t, err)
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "b.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	_, err = st.W.Exec(`INSERT INTO users (id, username, email, password_hash, is_admin, created_at, updated_at) VALUES ('u1','u1','u@e','h',1,1,1)`)
	require.NoError(t, err)
	p := &txProbeStore{Store: s3, st: st}
	svc := New(st, dir)
	svc.ConfigureBlobStore(p)
	return svc, st, fake, p, dir
}

func sampleEPUBInput(cov []byte) IngestInput {
	return IngestInput{
		UserID: "u1", SourceID: "s", BookURL: "https://e/b", Title: "书", AuthorList: []string{"a"}, Format: "EPUB",
		CoverBytes: cov, CoverMIME: "image/png",
		Chapters: []ChapterInput{
			{Title: "一", URL: "https://e/1", Content: "正文一"},
			{Title: "二", URL: "https://e/2", Content: "正文二"},
		},
	}
}

func TestSerialS3TxProbeZeroNetworkInTx(t *testing.T) {
	svc, st, _, p, _ := newResilienceSerial(t, nil)
	ctx := context.Background()
	p.on.Store(true)

	r1, err := svc.IngestBook(ctx, sampleEPUBInput(testutil.PNG(t)))
	require.NoError(t, err)
	p.assertClean(t, "IngestBook EPUB new")

	_, err = svc.AppendChapters(ctx, r1.WorkID, []ChapterInput{{Title: "三", URL: "https://e/3", Content: "三"}}, nil, "")
	require.NoError(t, err)
	p.assertClean(t, "AppendChapters")

	chs := []ChapterInput{{Title: "x", URL: "https://e/1", Content: "xx"}}
	_, err = svc.RebuildAllChapters(ctx, r1.WorkID, chs, nil, "")
	require.NoError(t, err)
	p.assertClean(t, "Rebuild")

	_, err = st.W.Exec(`UPDATE library_books SET full_sha256=''`)
	require.NoError(t, err)
	_, err = svc.RebuildAllChapters(ctx, r1.WorkID, chs, nil, "")
	require.NoError(t, err)
	p.assertClean(t, "Rebuild unchanged legacy row full_sha256=''")

	txt := sampleEPUBInput(testutil.PNG(t))
	txt.Format, txt.Title = "TXT", "txt"
	_, err = svc.IngestBook(ctx, txt)
	require.NoError(t, err)
	p.assertClean(t, "IngestBook TXT new")
	_, err = svc.IngestBook(ctx, txt)
	require.NoError(t, err)
	p.assertClean(t, "IngestBook TXT re-import with cover")

	a := AudioIngestInput{
		UserID: "u1", SourceID: "s", BookURL: "https://e/a", Title: "听书", AuthorList: []string{"a"},
		CoverBytes: makeSolidPNG(t, color.RGBA{1, 2, 3, 255}), CoverMIME: "image/png",
		Chapters: []legado.Chapter{{Index: 0, Title: "1", URL: "https://e/a/1"}},
	}
	_, err = svc.IngestAudiobook(ctx, a)
	require.NoError(t, err)
	p.assertClean(t, "Audiobook new")

	a.CoverBytes = makeSolidPNG(t, color.RGBA{200, 2, 3, 255})
	_, err = svc.IngestAudiobook(ctx, a)
	require.NoError(t, err)
	p.assertClean(t, "Audiobook re-ingest upstream cover changed")
}

func TestSerialS3NoWriterStallOnSlowS3Delete(t *testing.T) {
	inDel := make(chan struct{}, 8)
	slow := resilienceRT(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete {
			inDel <- struct{}{}
			time.Sleep(1500 * time.Millisecond)
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	svc, st, _, _, _ := newResilienceSerial(t, slow)
	ctx := context.Background()
	txt := sampleEPUBInput(testutil.PNG(t))
	txt.Format = "TXT"
	_, err := svc.IngestBook(ctx, txt)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { _, e := svc.IngestBook(ctx, txt); done <- e }()
	<-inDel

	t0 := time.Now()
	_, err = st.W.Exec(`UPDATE users SET updated_at=2`)
	w := time.Since(t0)
	require.NoError(t, err)
	require.NoError(t, <-done)
	require.Less(t, w, 500*time.Millisecond, "unrelated SQLite write must not be blocked by post-commit S3 DELETE (waited %v)", w)
}

func epubHasCover(t *testing.T, b []byte) bool {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	require.NoError(t, err)
	for _, f := range zr.File {
		if f.Name == "OEBPS/cover.xhtml" {
			return true
		}
	}
	return false
}

func TestSerialS3AppendTransientCoverFailure(t *testing.T) {
	var fail atomic.Bool
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		if fail.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/covers/") {
			return nil, errors.New("connection reset by peer")
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	svc, _, fake, _, _ := newResilienceSerial(t, rt)
	ctx := context.Background()
	r1, err := svc.IngestBook(ctx, sampleEPUBInput(testutil.PNG(t)))
	require.NoError(t, err)
	b1, ok := fake.GetBytes(blobstore.BookKey(r1.Hash, r1.Hash+".epub"))
	require.True(t, ok)
	require.True(t, epubHasCover(t, b1))

	fail.Store(true)
	_, err = svc.AppendChapters(ctx, r1.WorkID, []ChapterInput{{Title: "三", URL: "https://e/3", Content: "三"}}, nil, "")
	require.Error(t, err, "transient cover read failure must abort AppendChapters")

	_, err = svc.RebuildAllChapters(ctx, r1.WorkID, []ChapterInput{{Title: "三", URL: "https://e/3", Content: "三"}}, nil, "")
	require.Error(t, err, "transient cover read failure must abort RebuildAllChapters")
}

func TestSerialS3DeleteWorkAndLastBookCleanSupersededVersions(t *testing.T) {
	t.Run("DeleteWork", func(t *testing.T) {
		svc, st, fake, p, dir := newResilienceSerial(t, nil)
		ctx := context.Background()
		lib, err := library.NewWithBlobStore(st, dir, 64<<20, false, p)
		require.NoError(t, err)

		r, err := svc.IngestBook(ctx, sampleEPUBInput(testutil.PNG(t)))
		require.NoError(t, err)
		for _, c := range []string{"3", "4", "5"} {
			_, err = svc.AppendChapters(ctx, r.WorkID, []ChapterInput{{Title: c, URL: "https://e/" + c, Content: c}}, nil, "")
			require.NoError(t, err)
		}
		require.NoError(t, lib.DeleteWork(ctx, r.WorkID))

		var n int
		require.NoError(t, st.R.QueryRow(`SELECT COUNT(*) FROM library_books`).Scan(&n))
		require.Zero(t, n)
		require.Empty(t, fake.Keys(), "DeleteWork must remove active and superseded EPUB versions plus cover")
	})

	t.Run("DeleteLastActiveBook", func(t *testing.T) {
		svc, st, fake, p, dir := newResilienceSerial(t, nil)
		ctx := context.Background()
		lib, err := library.NewWithBlobStore(st, dir, 64<<20, false, p)
		require.NoError(t, err)

		r, err := svc.IngestBook(ctx, sampleEPUBInput(testutil.PNG(t)))
		require.NoError(t, err)
		latestHash := r.Hash
		for _, c := range []string{"3", "4", "5"} {
			upd, err := svc.AppendChapters(ctx, r.WorkID, []ChapterInput{{Title: c, URL: "https://e/" + c, Content: c}}, nil, "")
			require.NoError(t, err)
			latestHash = upd.Hash
		}
		require.NoError(t, lib.Delete(ctx, latestHash))

		var n int
		require.NoError(t, st.R.QueryRow(`SELECT COUNT(*) FROM library_books`).Scan(&n))
		require.Zero(t, n)
		require.Empty(t, fake.Keys(), "Delete(lastHash) must remove superseded EPUB versions plus cover")
	})
}

func TestSerialS3PrepareCoverCreatedFlagNoClobberRace(t *testing.T) {
	for _, backend := range []string{"s3", "local"} {
		t.Run(backend, func(t *testing.T) {
			svc, _, fake, p, dir := newResilienceSerial(t, nil)
			if backend == "local" {
				l, err := blobstore.NewLocal(dir)
				require.NoError(t, err)
				p.Store = l
			}
			p.prePut = func(k string) {
				if backend == "local" {
					require.NoError(t, p.Store.Put(context.Background(), k, strings.NewReader("x"), 1, blobstore.PutOptions{}))
				} else {
					fake.PutRaw(k, []byte("x"), "image/png")
				}
			}
			_, _, created, err := svc.prepareCoverFileCtx(context.Background(), "wk_"+strings.Repeat("a", 32), testutil.PNG(t), "image/png")
			require.NoError(t, err)
			require.False(t, created, "created must be false when NoClobber detects pre-existing object")
		})
	}
}

func TestSerialS3AmbiguousPutOrphanCleanup(t *testing.T) {
	var cancel atomic.Pointer[context.CancelFunc]
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		if fn := cancel.Load(); fn != nil && r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/library/") {
			req := r.Clone(context.Background())
			req.Body = r.Body
			resp, err := http.DefaultTransport.RoundTrip(req)
			if err == nil {
				resp.Body.Close()
			}
			(*fn)()
			return nil, context.Canceled
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	svc, st, fake, _, _ := newResilienceSerial(t, rt)
	r, err := svc.IngestBook(context.Background(), sampleEPUBInput(nil))
	require.NoError(t, err)
	before := len(fake.Keys())

	ctx, c := context.WithCancel(context.Background())
	cancel.Store(&c)
	_, err = svc.AppendChapters(ctx, r.WorkID, []ChapterInput{{Title: "3", URL: "https://e/3", Content: "3"}}, nil, "")
	require.Error(t, err)

	var n int
	require.NoError(t, st.R.QueryRow(`SELECT COUNT(*) FROM library_books`).Scan(&n))
	require.Equal(t, 1, n)
	require.Len(t, fake.Keys(), before, "ambiguous PUT must not leave an orphan EPUB in S3")
}

type peerWhoKey struct{}

func TestSerialS3CancelledPeerNeverDeletesUncommittedBlob(t *testing.T) {
	t.Run("cancelled_B_first_serialized_before_A", func(t *testing.T) {
		bAtPut, bGo := make(chan struct{}), make(chan struct{})
		bctx, bcancel := context.WithCancel(context.WithValue(context.Background(), peerWhoKey{}, "B"))
		rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/library/") && r.Context().Value(peerWhoKey{}) == "B" {
				close(bAtPut)
				<-bGo
				bcancel()
				return nil, context.Canceled
			}
			return http.DefaultTransport.RoundTrip(r)
		})
		svc, st, fake, _, _ := newResilienceSerial(t, rt)
		in := sampleEPUBInput(nil)
		in.Format = "TXT"

		aAtHook := make(chan struct{})
		svc.TestHookFailBeforeCommit = func() error {
			close(aAtHook)
			return nil
		}

		bErr := make(chan error, 1)
		go func() { _, e := svc.IngestBook(bctx, in); bErr <- e }()
		<-bAtPut

		type res struct {
			r   IngestResult
			err error
		}
		aRes := make(chan res, 1)
		go func() { r, e := svc.IngestBook(context.Background(), in); aRes <- res{r, e} }()

		// bookLocks must serialize A behind B rather than letting A race into commit while B is mid-PUT.
		select {
		case <-aAtHook:
			t.Fatal("A reached commit while B still held bookLocks mid-PUT")
		case <-time.After(100 * time.Millisecond):
		}

		close(bGo)
		require.Error(t, <-bErr)
		a := <-aRes
		require.NoError(t, a.err)

		var n int
		require.NoError(t, st.R.QueryRow(`SELECT COUNT(*) FROM library_books WHERE hash=?`, a.r.Hash).Scan(&n))
		require.Equal(t, 1, n)
		_, ok := fake.GetBytes(blobstore.BookKey(a.r.Hash, a.r.Hash+".txt"))
		require.True(t, ok, "A's committed blob must exist in S3")
	})

	t.Run("A_paused_before_commit_cancelled_B_waits_and_never_deletes_A", func(t *testing.T) {
		svc, st, fake, _, _ := newResilienceSerial(t, nil)
		in := sampleEPUBInput(nil)
		in.Format = "TXT"

		aHook, aGo := make(chan struct{}), make(chan struct{})
		var hookOnce sync.Once
		svc.TestHookFailBeforeCommit = func() error {
			hookOnce.Do(func() {
				close(aHook)
				<-aGo
			})
			return nil
		}

		type res struct {
			r   IngestResult
			err error
		}
		aRes := make(chan res, 1)
		go func() { r, e := svc.IngestBook(context.Background(), in); aRes <- res{r, e} }()
		<-aHook

		// Launch peer B with a context that cancels while waiting for A's bookLocks release.
		bctx, bcancel := context.WithCancel(context.Background())
		bErr := make(chan error, 1)
		go func() { _, e := svc.IngestBook(bctx, in); bErr <- e }()
		time.Sleep(50 * time.Millisecond)
		bcancel()
		close(aGo)

		a := <-aRes
		require.NoError(t, a.err)
		require.Error(t, <-bErr)

		var n int
		require.NoError(t, st.R.QueryRow(`SELECT COUNT(*) FROM library_books WHERE hash=?`, a.r.Hash).Scan(&n))
		require.Equal(t, 1, n)
		_, ok := fake.GetBytes(blobstore.BookKey(a.r.Hash, a.r.Hash+".txt"))
		require.True(t, ok, "cancelled peer B must never delete A's committed blob")
	})
}

func TestSerialS3AudioReingestSameCoverHeals(t *testing.T) {
	svc, st, fake, p, _ := newResilienceSerial(t, nil)
	ctx := context.Background()
	a := AudioIngestInput{
		UserID: "u1", SourceID: "s", BookURL: "https://e/a", Title: "听书", AuthorList: []string{"a"},
		CoverBytes: testutil.PNG(t), CoverMIME: "image/png",
		Chapters: []legado.Chapter{{Index: 0, Title: "1", URL: "https://e/a/1"}},
	}
	_, err := svc.IngestAudiobook(ctx, a)
	require.NoError(t, err)

	var cf string
	require.NoError(t, st.R.QueryRow(`SELECT cover_file FROM works`).Scan(&cf))
	k := blobstore.CoverKey(cf)
	require.NoError(t, p.Store.Delete(ctx, k))

	_, err = svc.IngestAudiobook(ctx, a)
	require.NoError(t, err)
	_, ok := fake.GetBytes(k)
	require.True(t, ok, "audiobook re-ingest must heal missing cover %s and not delete it post-commit", k)
}

func TestSerialS3AppendVsDeleteWorkConsistency(t *testing.T) {
	svc, st, fake, p, dir := newResilienceSerial(t, nil)
	ctx := context.Background()
	lib, err := library.NewWithBlobStore(st, dir, 64<<20, false, p)
	require.NoError(t, err)

	for i := range 15 {
		in := sampleEPUBInput(testutil.PNG(t))
		in.BookURL = fmt.Sprintf("https://e/%d", i)
		r, err := svc.IngestBook(ctx, in)
		require.NoError(t, err)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := range 4 {
				_, _ = svc.AppendChapters(ctx, r.WorkID, []ChapterInput{{Title: fmt.Sprint(j), URL: fmt.Sprintf("https://e/x/%d", j), Content: "c"}}, nil, "")
			}
		}()
		go func() {
			defer wg.Done()
			require.NoError(t, lib.DeleteWork(ctx, r.WorkID))
		}()
		wg.Wait()
	}

	var n int
	require.NoError(t, st.R.QueryRow(`SELECT COUNT(*) FROM library_books`).Scan(&n))
	require.Zero(t, n)
	require.Empty(t, fake.Keys(), "no orphan blobs after concurrent AppendChapters vs DeleteWork")
}

func assertBookLocksFree(t *testing.T, s *Service, label string) {
	t.Helper()
	for i := range s.bookLocks {
		if !s.bookLocks[i].TryLock() {
			t.Errorf("[%s]: bookLocks[%d] leaked", label, i)
			continue
		}
		s.bookLocks[i].Unlock()
	}
}

func runWithin(t *testing.T, d time.Duration, label string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("[%s]: deadlock, not finished in %v", label, d)
	}
}

func TestSerialS3LockStressNoDeadlock(t *testing.T) {
	var flaky atomic.Bool
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		if flaky.Load() && r.Method == http.MethodPut && rand.Intn(12) == 0 {
			resp, err := http.DefaultTransport.RoundTrip(r)
			if err == nil {
				resp.Body.Close()
			}
			return nil, errors.New("reset after commit")
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	svc, st, fake, _, _ := newResilienceSerial(t, rt)
	ctx := context.Background()

	var works []string
	for i := range 3 {
		in := sampleEPUBInput(testutil.PNG(t))
		in.BookURL = fmt.Sprintf("https://e/%d", i)
		r, err := svc.IngestBook(ctx, in)
		require.NoError(t, err)
		works = append(works, r.WorkID)
	}

	flaky.Store(true)
	runWithin(t, 120*time.Second, "stress", func() {
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				rnd := rand.New(rand.NewSource(int64(g + 1)))
				for i := range 10 {
					c, cancel := context.WithCancel(ctx)
					if rnd.Intn(3) == 0 {
						time.AfterFunc(time.Duration(rnd.Intn(50))*time.Millisecond, cancel)
					}
					switch rnd.Intn(5) {
					case 0, 1, 2:
						in := sampleEPUBInput(makeSolidPNG(t, color.RGBA{uint8(rnd.Intn(4)), 0, 0, 255}))
						in.Format, in.Title = "TXT", fmt.Sprintf("txt%d", rnd.Intn(3))
						_, _ = svc.IngestBook(c, in)
					case 3:
						_, _ = svc.AppendChapters(c, works[rnd.Intn(3)], []ChapterInput{{Title: "n", URL: fmt.Sprintf("%d-%d", g, i), Content: "c"}}, nil, "")
					case 4:
						_, _ = svc.RebuildAllChapters(c, works[rnd.Intn(3)], []ChapterInput{{Title: "n", URL: "u", Content: fmt.Sprintf("r%d", rnd.Intn(3))}}, nil, "")
					}
					cancel()
				}
			}(g)
		}
		wg.Wait()
	})
	assertBookLocksFree(t, svc, "stress")

	rows, err := st.R.Query(`SELECT hash, file_name FROM library_books`)
	require.NoError(t, err)
	want := map[string]bool{}
	for rows.Next() {
		var h, f string
		require.NoError(t, rows.Scan(&h, &f))
		want[blobstore.BookKey(h, f)] = true
	}
	rows.Close()

	have := map[string]bool{}
	for _, k := range fake.Keys() {
		if strings.HasPrefix(k, "library/") {
			have[k] = true
			require.True(t, want[k], "unexpected orphan library blob %s", k)
		}
	}
	for k := range want {
		require.True(t, have[k], "committed row missing blob %s", k)
	}
}

func TestSerialS3RetryBranchReleasesLocks(t *testing.T) {
	for _, hookErr := range []error{nil, errors.New("commit fail")} {
		svc, st, _, p, _ := newResilienceSerial(t, nil)
		ctx := context.Background()
		in := sampleEPUBInput(testutil.PNG(t))
		in.Format = "TXT"
		r, err := svc.IngestBook(ctx, in)
		require.NoError(t, err)
		other, err := svc.IngestBook(ctx, sampleEPUBInput(nil))
		require.NoError(t, err)

		moved := false
		p.prePut = func(k string) {
			if strings.HasPrefix(k, "covers/") && !moved {
				moved = true
				_, err := st.W.Exec(`UPDATE library_books SET work_id=? WHERE hash=?`, other.WorkID, r.Hash)
				require.NoError(t, err)
			}
		}
		if hookErr != nil {
			svc.TestHookFailBeforeCommit = func() error { return hookErr }
		}
		runWithin(t, 20*time.Second, "retry", func() {
			res, err := svc.IngestBook(ctx, in)
			require.True(t, moved)
			if hookErr == nil {
				require.NoError(t, err)
				require.Equal(t, other.WorkID, res.WorkID)
			} else {
				require.Error(t, err)
			}
		})
		svc.TestHookFailBeforeCommit = nil
		assertBookLocksFree(t, svc, "retry")
		runWithin(t, 20*time.Second, "work lock reuse", func() {
			svc.workLocks.lock(other.WorkID)()
			svc.workLocks.lock(r.WorkID)()
		})
	}
}

func TestSerialS3LibraryDeleteVsSerialReimport(t *testing.T) {
	inDel, goDel := make(chan struct{}), make(chan struct{})
	var once sync.Once
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/library/") {
			once.Do(func() { close(inDel); <-goDel })
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	svc, st, fake, p, dir := newResilienceSerial(t, rt)
	ctx := context.Background()
	lib, err := library.NewWithBlobStore(st, dir, 64<<20, false, p)
	require.NoError(t, err)

	in := sampleEPUBInput(nil)
	in.Format = "TXT"
	r, err := svc.IngestBook(ctx, in)
	require.NoError(t, err)

	delErr := make(chan error, 1)
	go func() { delErr <- lib.Delete(ctx, r.Hash) }()
	<-inDel

	type res struct {
		r   IngestResult
		err error
	}
	reimportRes := make(chan res, 1)
	go func() {
		r2, err := svc.IngestBook(ctx, in)
		reimportRes <- res{r2, err}
	}()

	// Shared leaf bookBlobLocks must prevent re-import from committing while library.Delete's
	// S3 DELETE is still in flight on the wire.
	select {
	case <-reimportRes:
		t.Fatal("serial re-import raced ahead of in-flight library.Delete blob deletion")
	case <-time.After(100 * time.Millisecond):
	}

	close(goDel)
	require.NoError(t, <-delErr)
	r2 := <-reimportRes
	require.NoError(t, r2.err)

	var n int
	require.NoError(t, st.R.QueryRow(`SELECT COUNT(*) FROM library_books WHERE hash = ?`, r2.r.Hash).Scan(&n))
	require.Equal(t, 1, n)
	_, ok := fake.GetBytes(blobstore.BookKey(r2.r.Hash, r2.r.Hash+".txt"))
	require.True(t, ok, "re-imported TXT blob must exist in S3 after concurrent library.Delete")
}
