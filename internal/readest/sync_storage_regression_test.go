package readest

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/auth"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func openReadestStore(t *testing.T) (*store.Store, auth.User, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "readest.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u1", Username: "reader", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))
	return st, auth.User{ID: "u1", Username: "reader"}, dir
}

// regression: invalid stat_pages filtering and future clock skew clamping on book_configs.
func TestPushFiltersInvalidStatPagesAndClampsConfigFutureSkew(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)

	neg := -5.0
	inf := math.Inf(1)
	overDur := float64(86400*365 + 1)
	overPage := float64(int64(1)<<53 + 1024)
	validTP := 200.0
	invalidTP := -1.0

	_, err := svc.Push(ctx, user, model.ReadestPushRequest{
		StatPages: &[]model.ReadestStatPage{
			{BookHash: "b1", Page: neg, StartTime: 1000, Duration: 10},
			{BookHash: "b1", Page: 1, StartTime: neg, Duration: 10},
			{BookHash: "b1", Page: 1, StartTime: 1000, Duration: neg},
			{BookHash: "b1", Page: 1, StartTime: 1000, Duration: inf},
			{BookHash: "b1", Page: 1, StartTime: 1000, Duration: overDur},
			{BookHash: "b1", Page: overPage, StartTime: 1000, Duration: 10},
			{BookHash: "b1", Page: 1, StartTime: 1000, Duration: 10, TotalPages: &invalidTP},
			{BookHash: "b1", Page: 2, StartTime: 2000, Duration: 45, TotalPages: &validTP},
		},
	})
	require.NoError(t, err)

	pulled, err := svc.Pull(ctx, user.ID, PullParams{Since: "0", Type: "stats"})
	require.NoError(t, err)
	require.Len(t, pulled.StatPages, 1)
	assert.Equal(t, float64(2), pulled.StatPages[0].Page)
	assert.Equal(t, float64(45), pulled.StatPages[0].Duration)

	// Clock skew: +10 years clamped to now+60s, while +2s skew is preserved verbatim.
	now := time.Now().UnixMilli()
	wayFuture := float64(now + 10*365*86400*1000)
	nearFuture := float64(now + 2000)
	clamped, _ := configFromWire(&model.ReadestConfigIn{BookHash: "b1", UpdatedAt: &wayFuture}, user.ID, now)
	require.NotNil(t, clamped.UpdatedAt)
	assert.Equal(t, now+maxConfigFutureSkewMs, *clamped.UpdatedAt)

	preserved, _ := configFromWire(&model.ReadestConfigIn{BookHash: "b1", UpdatedAt: &nearFuture}, user.ID, now)
	require.NotNil(t, preserved.UpdatedAt)
	assert.Equal(t, int64(nearFuture), *preserved.UpdatedAt)
}

// regression: concurrent storage Put/Delete consistency between DB stored flag and disk object.
func TestStorageConcurrentPutDeleteConsistency(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)
	sg, err := NewStorage(st, lib, dir, "secret")
	require.NoError(t, err)

	key := user.ID + "/Readest/fonts/custom.woff2"
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = sg.storeObject(ctx, user.ID, key, strings.NewReader("font-payload"), nil)
		}()
		go func() {
			defer wg.Done()
			_ = sg.Delete(ctx, user, key)
		}()
	}
	wg.Wait()

	// DB stored=1 state must strictly match on-disk file existence after concurrent Put/Delete.
	f, err := st.Q.GetFile(ctx, db.GetFileParams{UserID: user.ID, FileKey: key})
	_, statErr := os.Stat(sg.objectPath(user.ID, key))
	if err == nil && f.Stored == 1 {
		assert.NoError(t, statErr, "stored=1 in DB must have file present on disk")
	} else {
		assert.True(t, os.IsNotExist(statErr), "deleted/missing DB record must not leave orphan file on disk")
	}

	// Failed DB write during storeObject (unknown user violating FK) must not create object or .part on disk.
	badKey := "no-such-user/Readest/fonts/fail.woff2"
	err = sg.storeObject(ctx, "no-such-user", badKey, strings.NewReader("bad-payload"), nil)
	require.Error(t, err)
	_, statErr = os.Stat(sg.objectPath("no-such-user", badKey))
	assert.True(t, os.IsNotExist(statErr))
	_, statErr = os.Stat(sg.objectPath("no-such-user", badKey) + ".part")
	assert.True(t, os.IsNotExist(statErr))
}
