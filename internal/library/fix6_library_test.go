package library

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// F-16: token expansion is bounded.
func TestFix6BoundedSearchTokens(t *testing.T) {
	got := boundedSearchTokens("a bb ccc dddd eeeee ffffff ggggggg hhhhhhhh iiiiiiiii jjjjjjjjjj")
	assert.Len(t, got, maxSearchTokens)
	assert.NotContains(t, got, "a", "1-char ASCII token dropped in multi-token query")
	assert.Equal(t, []string{"修"}, boundedSearchTokens("修"), "single CJK token kept")
	assert.Equal(t, []string{"x"}, boundedSearchTokens("x"), "single token kept")
}

// F-34: singleflight coalesces loads and a leader cancellation does not poison followers.
func TestFix6DoFlightCoalescesAndLeaderCancel(t *testing.T) {
	svc, _, _ := openTestLib(t)
	var loads atomic.Int32
	started := make(chan struct{})
	load := func(ctx context.Context) (any, error) {
		if loads.Add(1) == 1 {
			close(started)
		}
		time.Sleep(50 * time.Millisecond)
		return 7, nil
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	results := make([]any, 6)
	errs := make([]error, 6)
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0], errs[0] = svc.doFlight(leaderCtx, "test-flight", load)
	}()
	<-started
	for i := 1; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := context.Background()
			if i == 0 {
				ctx = leaderCtx
			}
			results[i], errs[i] = svc.doFlight(ctx, "test-flight", load)
		}(i)
	}
	time.Sleep(10 * time.Millisecond)
	cancelLeader()
	wg.Wait()
	assert.Equal(t, int32(1), loads.Load(), "concurrent loads coalesced to one")
	for i := range 6 {
		require.NoError(t, errs[i], "caller %d", i)
		assert.Equal(t, 7, results[i])
	}
}

// F-34/F-35: concurrent facets/tags/duplicates/list stay consistent (race subset).
func TestFix6ConcurrentCacheReads(t *testing.T) {
	svc, _, uid := openTestLib(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				if _, err := svc.ExploreFacets(ctx, uid); err != nil {
					t.Error(err)
					return
				}
				if _, err := svc.Tags(ctx); err != nil {
					t.Error(err)
					return
				}
				if _, err := svc.ScanDuplicates(ctx, uid, 50, ""); err != nil {
					t.Error(err)
					return
				}
				page, err := svc.List(ctx, uid, ListQuery{Sort: "added", Limit: 50})
				if err != nil {
					t.Error(err)
					return
				}
				if page.Total != 0 || len(page.Items) != 0 {
					t.Errorf("empty library page = %+v", page)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// F-35/F-40: Spool round-trips without hashing; CoverMIMEs caps ids.
func TestFix6SpoolAndCoverMIMEsCap(t *testing.T) {
	svc, _, _ := openTestLib(t)
	p, err := svc.Spool(strings.NewReader("hello spool"))
	require.NoError(t, err)
	defer os.Remove(p)
	raw, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, "hello spool", string(raw))

	hashes := make([]string, 5001)
	_, err = svc.CoverMIMEs(context.Background(), hashes)
	require.Error(t, err)
}
