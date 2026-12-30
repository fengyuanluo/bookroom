package readest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/blobstore"
	"bookroom/internal/library"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

type resilienceRT func(*http.Request) (*http.Response, error)

func (f resilienceRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type cancelAfterPutStore struct {
	blobstore.Store
	cancel context.CancelFunc
}

func (c *cancelAfterPutStore) PutFromFile(ctx context.Context, k, l string, o blobstore.PutOptions) (bool, error) {
	ok, err := c.Store.PutFromFile(ctx, k, l, o)
	if c.cancel != nil {
		c.cancel()
	}
	return ok, err
}

func newResilienceReadestStorage(t *testing.T, rt http.RoundTripper) (*Storage, *cancelAfterPutStore, *testutil.FakeS3, *store.Store, *library.Service, string) {
	t.Helper()
	st, _, dir := openReadestStore(t)
	fake := testutil.NewFakeS3(t, "bkt", "", "", "us-east-1")
	cfg := blobstore.S3Config{Endpoint: fake.APIServer.URL, Bucket: "bkt", PathStyle: true}
	if rt != nil {
		cfg.HTTPClient = &http.Client{Transport: rt}
	}
	b, err := blobstore.NewS3(cfg.WithCredentials(fake.AccessKey, fake.SecretKey))
	require.NoError(t, err)
	c := &cancelAfterPutStore{Store: b}
	lib, err := library.NewWithBlobStore(st, dir, 64<<20, false, c)
	require.NoError(t, err)
	s, err := NewStorage(st, lib, dir, strings.Repeat("k", 40))
	require.NoError(t, err)
	t.Cleanup(s.Close)
	return s, c, fake, st, lib, dir
}

func TestReadestS3OverwriteDisconnectCommitsInSync(t *testing.T) {
	s, c, fake, _, lib, _ := newResilienceReadestStorage(t, nil)
	key := "u1/Readest/Fonts/a.ttf"
	require.NoError(t, s.storeObject(context.Background(), "u1", key, strings.NewReader("OLD-CONTENT"), nil))

	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel // client disconnects immediately after S3 PUT succeeds
	err := s.storeObject(ctx, "u1", key, strings.NewReader("NEW-LONGER-CONTENT-XXXX"), nil)
	require.NoError(t, err, "detached DB commit must finish cleanly once S3 PUT succeeded")

	got, ok := fake.GetBytes(blobstore.ObjectKey("u1", key))
	require.True(t, ok)
	require.Equal(t, "NEW-LONGER-CONTENT-XXXX", string(got))

	f, ferr := s.st.Q.GetFile(context.Background(), db.GetFileParams{UserID: "u1", FileKey: key})
	require.NoError(t, ferr)
	require.Equal(t, int64(len("NEW-LONGER-CONTENT-XXXX")), f.FileSize)

	leftovers, _ := filepath.Glob(filepath.Join(lib.TmpDir(), "s3bak-*"))
	require.Empty(t, leftovers, "backup temp file must be removed after commit")
}

func TestReadestS3OverwriteDBFailureRestoresPrevious(t *testing.T) {
	s, _, fake, st, lib, _ := newResilienceReadestStorage(t, nil)
	key := "u1/Readest/Fonts/b.ttf"
	require.NoError(t, s.storeObject(context.Background(), "u1", key, strings.NewReader("OLD-CONTENT"), nil))

	// Inject a genuine SQLite failure on the overwrite UPDATE (MarkFileStored / ReserveFile upsert).
	_, err := st.W.Exec(`
CREATE TRIGGER fail_files_update BEFORE UPDATE ON files
BEGIN
  SELECT RAISE(ABORT, 'injected db update failure');
END;`)
	require.NoError(t, err)

	err = s.storeObject(context.Background(), "u1", key, strings.NewReader("NEW-LONGER-CONTENT-XXXX"), nil)
	require.Error(t, err)

	got, ok := fake.GetBytes(blobstore.ObjectKey("u1", key))
	require.True(t, ok)
	require.Equal(t, "OLD-CONTENT", string(got), "previous S3 object must be restored when SQLite commit fails")

	f, ferr := s.st.Q.GetFile(context.Background(), db.GetFileParams{UserID: "u1", FileKey: key})
	require.NoError(t, ferr)
	require.Equal(t, int64(len("OLD-CONTENT")), f.FileSize)

	leftovers, _ := filepath.Glob(filepath.Join(lib.TmpDir(), "s3bak-*"))
	require.Empty(t, leftovers, "backup temp file must be cleaned up after rollback")

	// Also verify a brand-new upload (!hadExisting) deletes the newly uploaded S3 key on DB insert failure.
	_, err = st.W.Exec(`
CREATE TRIGGER fail_files_insert BEFORE INSERT ON files
BEGIN
  SELECT RAISE(ABORT, 'injected db insert failure');
END;`)
	require.NoError(t, err)

	newKey := "u1/Readest/Fonts/new.ttf"
	err = s.storeObject(context.Background(), "u1", newKey, strings.NewReader("FRESH-OBJECT"), nil)
	require.Error(t, err)
	_, ok = fake.GetBytes(blobstore.ObjectKey("u1", newKey))
	require.False(t, ok, "new S3 object must be deleted when SQLite insert fails")
}

func TestReadestS3PurgeUserBatchSpeed(t *testing.T) {
	t.Parallel()
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		time.Sleep(40 * time.Millisecond)
		return http.DefaultTransport.RoundTrip(r)
	})
	s, _, fake, _, _, dir := newResilienceReadestStorage(t, rt)
	for i := range 1500 {
		fake.PutRaw(blobstore.ObjectKey("u1", fmt.Sprintf("u1/f%d", i)), []byte("x"), "")
	}
	t0 := time.Now()
	err := s.PurgeUser("u1")
	dur := time.Since(t0)
	require.NoError(t, err)
	require.Empty(t, fake.Keys())
	require.Less(t, dur, 5*time.Second, "batch DeleteObjects must complete 1500 objects quickly (took %v)", dur)
	_, statErr := os.Stat(filepath.Join(dir, "pending-purges", "u1"))
	require.ErrorIs(t, statErr, os.ErrNotExist, "marker file must be removed once PurgeUser succeeds")
}

func TestReadestS3PurgeUserPoisonKeyAndDurableMarkerRetry(t *testing.T) {
	t.Run("batch_delete_poison_and_restart_sweep", func(t *testing.T) {
		s, _, fake, st, lib, dir := newResilienceReadestStorage(t, nil)
		for i := range 50 {
			fake.PutRaw(blobstore.ObjectKey("u1", fmt.Sprintf("u1/f%d", i)), []byte("x"), "")
		}
		poison := blobstore.ObjectKey("u1", "u1/f3")
		var failPoison atomic.Bool
		failPoison.Store(true)
		fake.FailDeleteKey = func(key string) error {
			if failPoison.Load() && key == poison {
				return errors.New("poison error")
			}
			return nil
		}

		err := s.PurgeUser("u1")
		require.Error(t, err)
		require.Equal(t, []string{poison}, fake.Keys(), "all 49 healthy objects must be deleted despite 1 poison key")

		marker := filepath.Join(dir, "pending-purges", "u1")
		_, statErr := os.Stat(marker)
		require.NoError(t, statErr, "pending purge marker must remain on disk while objects are left")

		// Clear transient failure and simulate process restart: NewStorage startup sweep cleans it up.
		failPoison.Store(false)
		s2, err := NewStorage(st, lib, dir, strings.Repeat("k", 40))
		require.NoError(t, err)
		t.Cleanup(s2.Close)

		require.Eventually(t, func() bool {
			if len(fake.Keys()) != 0 {
				return false
			}
			_, err := os.Stat(marker)
			return errors.Is(err, os.ErrNotExist)
		}, 5*time.Second, 25*time.Millisecond, "startup sweep must finish pending user purge and remove marker")
	})

	t.Run("single_delete_fallback_poison_and_sweep", func(t *testing.T) {
		poison := blobstore.ObjectKey("u1", "u1/f3")
		var failPoison atomic.Bool
		failPoison.Store(true)
		rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
			if failPoison.Load() && r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, poison) {
				return nil, errors.New("reset")
			}
			return http.DefaultTransport.RoundTrip(r)
		})
		s, _, fake, _, _, dir := newResilienceReadestStorage(t, rt)
		fake.DisableBatchDelete = true
		for i := range 50 {
			fake.PutRaw(blobstore.ObjectKey("u1", fmt.Sprintf("u1/f%d", i)), []byte("x"), "")
		}

		err := s.PurgeUser("u1")
		require.Error(t, err)
		require.Equal(t, []string{poison}, fake.Keys(), "fallback concurrent delete must delete all 49 other objects")

		marker := filepath.Join(dir, "pending-purges", "u1")
		_, statErr := os.Stat(marker)
		require.NoError(t, statErr)

		failPoison.Store(false)
		s.SweepPendingPurges(context.Background())
		require.Empty(t, fake.Keys())
		_, statErr = os.Stat(marker)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})
}

func TestReadestS3PurgeOver1000AndIsolation(t *testing.T) {
	s, _, fake, _, _, _ := newResilienceReadestStorage(t, nil)
	for i := range 2300 {
		fake.PutRaw(blobstore.ObjectKey("u1", fmt.Sprintf("u1/f%d", i)), []byte("x"), "")
	}
	fake.PutRaw(blobstore.ObjectKey("u10", "u10/keep"), []byte("x"), "")
	require.NoError(t, s.PurgeUser("u1"))
	require.Equal(t, []string{blobstore.ObjectKey("u10", "u10/keep")}, fake.Keys(), "only u10 must survive")
}

func TestReadestS3AmbiguousPutCtxAlive(t *testing.T) {
	var dropPutResp atomic.Bool
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if dropPutResp.Load() && r.Method == http.MethodPut && err == nil {
			resp.Body.Close()
			return nil, errors.New("read: connection reset by peer")
		}
		return resp, err
	})
	s, _, fake, _, _, _ := newResilienceReadestStorage(t, rt)
	key := "u1/Readest/Fonts/a.ttf"
	require.NoError(t, s.storeObject(context.Background(), "u1", key, strings.NewReader("OLD-CONTENT"), nil))

	// Overwrite: server commits PUT then drops reply while caller ctx stays alive.
	dropPutResp.Store(true)
	err := s.storeObject(context.Background(), "u1", key, strings.NewReader("NEW-LONGER-CONTENT-XXXX"), nil)
	require.Error(t, err)
	dropPutResp.Store(false)

	got, ok := fake.GetBytes(blobstore.ObjectKey("u1", key))
	require.True(t, ok)
	f, ferr := s.st.Q.GetFile(context.Background(), db.GetFileParams{UserID: "u1", FileKey: key})
	require.NoError(t, ferr)
	require.Equal(t, "OLD-CONTENT", string(got), "failed overwrite with live ctx must restore previous S3 object")
	require.Equal(t, f.FileSize, int64(len(got)))

	// New upload: server commits PUT then drops reply while caller ctx stays alive -> must delete orphan.
	dropPutResp.Store(true)
	newKey := "u1/Readest/Fonts/new.ttf"
	require.Error(t, s.storeObject(context.Background(), "u1", newKey, strings.NewReader("FRESH"), nil))
	dropPutResp.Store(false)
	_, ok = fake.GetBytes(blobstore.ObjectKey("u1", newKey))
	require.False(t, ok, "failed new upload with live ctx must not leave orphan S3 object")
}

type afterPutHookStore struct {
	blobstore.Store
	after func()
}

func (h *afterPutHookStore) PutFromFile(ctx context.Context, k, l string, o blobstore.PutOptions) (bool, error) {
	ok, err := h.Store.PutFromFile(ctx, k, l, o)
	if f := h.after; f != nil {
		h.after = nil
		f()
	}
	return ok, err
}

func TestReadestS3PurgeDuringOverwriteNoResurrection(t *testing.T) {
	s, c, fake, _, _, _ := newResilienceReadestStorage(t, nil)
	hook := &afterPutHookStore{Store: c}
	s.blobs = hook
	key := "u1/Readest/Fonts/a.ttf"
	require.NoError(t, s.storeObject(context.Background(), "u1", key, strings.NewReader("OLD"), nil))

	hook.after = func() {
		_, err := s.st.W.Exec(`DELETE FROM users WHERE id='u1'`)
		require.NoError(t, err)
		require.NoError(t, s.PurgeUser("u1"))
	}
	err := s.storeObject(context.Background(), "u1", key, strings.NewReader("NEW"), nil)
	require.Error(t, err)
	require.Empty(t, fake.Keys(), "rollback must not resurrect object of a concurrently deleted/purged user")
}

func TestReadestS3CloseWithHungSweepAndNoLeak(t *testing.T) {
	st, _, dir := openReadestStore(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pending-purges"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pending-purges", "u9"), nil, 0o600))

	hung := make(chan struct{}, 64)
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		hung <- struct{}{}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	b, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:   "http://127.0.0.1:1",
		Bucket:     "b",
		PathStyle:  true,
		HTTPClient: &http.Client{Transport: rt},
	}.WithCredentials("ak", "sk"))
	require.NoError(t, err)
	lib, err := library.NewWithBlobStore(st, dir, 1<<20, false, b)
	require.NoError(t, err)

	runtime.GC()
	base := runtime.NumGoroutine()
	for range 20 {
		s, err := NewStorage(st, lib, dir, "k")
		require.NoError(t, err)
		<-hung
		t0 := time.Now()
		s.Close()
		s.Close()
		require.Less(t, time.Since(t0), 2*time.Second)
	}
	time.Sleep(200 * time.Millisecond)
	require.LessOrEqual(t, runtime.NumGoroutine(), base+3)
	_, err = os.Stat(filepath.Join(dir, "pending-purges", "u9"))
	require.NoError(t, err, "marker must survive cancelled sweep")
}

func TestReadestS3PurgeUserAsyncRespectsBudgetAndClose(t *testing.T) {
	st, _, dir := openReadestStore(t)
	started := make(chan struct{}, 4)
	rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	b, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:   "http://127.0.0.1:1",
		Bucket:     "b",
		PathStyle:  true,
		HTTPClient: &http.Client{Transport: rt},
	}.WithCredentials("ak", "sk"))
	require.NoError(t, err)
	lib, err := library.NewWithBlobStore(st, dir, 1<<20, false, b)
	require.NoError(t, err)
	s, err := NewStorage(st, lib, dir, "k")
	require.NoError(t, err)

	t0 := time.Now()
	require.NoError(t, s.PurgeUserAsync("u2", 100*time.Millisecond))
	require.Less(t, time.Since(t0), time.Second, "PurgeUserAsync must return once syncBudget expires")
	<-started
	_, err = os.Stat(filepath.Join(dir, "pending-purges", "u2"))
	require.NoError(t, err, "marker must be persisted immediately")

	closeStart := time.Now()
	s.Close()
	require.Less(t, time.Since(closeStart), 2*time.Second)
	_, err = os.Stat(filepath.Join(dir, "pending-purges", "u2"))
	require.NoError(t, err, "marker must remain when background purge is interrupted by Close")
}

func TestReadestS3PreparePurgeUserCrashWindow(t *testing.T) {
	s, _, fake, st, _, dir := newResilienceReadestStorage(t, nil)
	ctx := context.Background()
	key := blobstore.ObjectKey("u1", "u1/keep.bin")
	fake.PutRaw(key, []byte("live-data"), "")

	// 1. Crash BEFORE Auth.DeleteUser commits: user still exists in SQLite -> SweepPendingPurges
	// must remove the stale "preparing" marker WITHOUT deleting the live user's S3 objects.
	require.NoError(t, s.PreparePurgeUser("u1"))
	marker := filepath.Join(dir, "pending-purges", "u1")
	_, err := os.Stat(marker)
	require.NoError(t, err)

	s.SweepPendingPurges(ctx)
	_, err = os.Stat(marker)
	require.ErrorIs(t, err, os.ErrNotExist, "stale preparing marker for live user must be cleared")
	_, exists := fake.GetBytes(key)
	require.True(t, exists, "live user's S3 object must NOT be deleted when crash occurred before DB user deletion")

	// 2. Crash AFTER Auth.DeleteUser commits (before PurgeUserAsync runs): user is gone from SQLite ->
	// SweepPendingPurges must purge all objects and remove the marker.
	require.NoError(t, s.PreparePurgeUser("u1"))
	_, err = st.W.Exec(`DELETE FROM users WHERE id = 'u1'`)
	require.NoError(t, err)

	s.SweepPendingPurges(ctx)
	require.Empty(t, fake.Keys(), "deleted user's objects must be purged from preparing marker")
	_, err = os.Stat(marker)
	require.ErrorIs(t, err, os.ErrNotExist)
}
