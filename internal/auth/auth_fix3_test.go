package auth

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexedwards/argon2id"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/store"
)

func fix3Service(t *testing.T) (*Service, context.Context) {
	t.Helper()
	prev := HashParams
	HashParams = &argon2id.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	t.Cleanup(func() { HashParams = prev })
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fix3.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	svc := New(st, strings.Repeat("k", 40), time.Hour, 24*time.Hour, nil)
	t.Cleanup(svc.Close)
	return svc, ctx
}

// F-26: password change, admin reset and RevokeAll all delete device keys in the same transaction.
func TestFix3CredentialChangeDeletesDevices(t *testing.T) {
	svc, ctx := fix3Service(t)
	alice, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)

	_, key1, err := svc.CreateDevice(ctx, alice.ID, "kobo")
	require.NoError(t, err)
	_, err = svc.UserByDeviceKeyMD5(ctx, MD5Hex(key1))
	require.NoError(t, err)

	require.NoError(t, svc.ChangePassword(ctx, alice.ID, "password123", "newpassword123"))
	_, err = svc.UserByDeviceKeyMD5(ctx, MD5Hex(key1))
	require.Error(t, err, "device key must die with the password change")
	devs, err := svc.ListDevices(ctx, alice.ID)
	require.NoError(t, err)
	assert.Empty(t, devs)

	_, key2, err := svc.CreateDevice(ctx, alice.ID, "boox")
	require.NoError(t, err)
	require.NoError(t, svc.SetPassword(ctx, alice.ID, "resetpassword1"))
	_, err = svc.UserByDeviceKeyMD5(ctx, MD5Hex(key2))
	require.Error(t, err, "device key must die with an admin reset")

	_, key3, err := svc.CreateDevice(ctx, alice.ID, "kindle")
	require.NoError(t, err)
	require.NoError(t, svc.RevokeAll(ctx, alice.ID))
	_, err = svc.UserByDeviceKeyMD5(ctx, MD5Hex(key3))
	require.Error(t, err, "device key must die with RevokeAll")
	// Basic auth with the device key as password is dead too (snapshot cache cleared).
	_, err = svc.Basic(ctx, "alice", key3)
	require.Error(t, err)
}

// F-48: reusing a consumed refresh token revokes that login chain, including the pair the
// legitimate rotation just issued, without touching other sessions or device keys.
func TestFix3RefreshReuseRevokesFamily(t *testing.T) {
	svc, ctx := fix3Service(t)
	alice, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)
	_, key, err := svc.CreateDevice(ctx, alice.ID, "kobo")
	require.NoError(t, err)

	first, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)
	rotated, err := svc.Refresh(ctx, first.Refresh)
	require.NoError(t, err)
	_, err = svc.VerifyAccess(ctx, rotated.Access)
	require.NoError(t, err)

	_, err = svc.Refresh(ctx, first.Refresh)
	require.Error(t, err, "reuse of a consumed refresh token must be rejected")

	_, err = svc.Refresh(ctx, rotated.Refresh)
	require.Error(t, err, "the rotated pair must be revoked after reuse")
	_, err = svc.VerifyAccess(ctx, rotated.Access)
	require.Error(t, err, "access tokens must be revoked after reuse")
	_, err = svc.UserByDeviceKeyMD5(ctx, MD5Hex(key))
	require.NoError(t, err, "device keys are not part of the refresh family and survive reuse revocation")
	// A separate login session is untouched too.
	other, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)
	_, err = svc.VerifyAccess(ctx, other.Access)
	require.NoError(t, err)

	// The account itself still works with the password.
	_, err = svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)
}

// F-31/F-48: the Argon2 queue is bounded; excess waiters get a retryable 429 instead of piling up.
func TestFix3Argon2QueueBounded(t *testing.T) {
	svc, ctx := fix3Service(t)
	svc.argonSem = make(chan struct{}, 1)
	svc.argonSem <- struct{}{} // occupy the only slot

	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	const callers = argon2MaxWaiters + 16
	var wg sync.WaitGroup
	results := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := svc.acquireArgon2(waitCtx)
			if err == nil {
				svc.releaseArgon2()
			}
			results <- err
		}()
	}
	// The excess must be rejected promptly while the slot is still occupied.
	rejected := 0
	deadline := time.After(3 * time.Second)
	for rejected < callers-argon2MaxWaiters {
		select {
		case err := <-results:
			ae, ok := apperr.As(err)
			require.True(t, ok, "expected apperr, got %v", err)
			assert.Equal(t, http.StatusTooManyRequests, ae.Status)
			rejected++
		case <-deadline:
			t.Fatalf("only %d/%d excess waiters rejected", rejected, callers-argon2MaxWaiters)
		}
	}
	cancel()
	wg.Wait()
	close(results)
	for err := range results {
		assert.Error(t, err)
	}
}

// F-53: VerifyAccess/Basic snapshots never outlive revocation.
func TestFix3AuthCachesInvalidateOnRevoke(t *testing.T) {
	svc, ctx := fix3Service(t)
	alice, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)
	tok, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)
	_, err = svc.VerifyAccess(ctx, tok.Access) // populates the user cache
	require.NoError(t, err)
	_, err = svc.Basic(ctx, "alice", "password123") // populates the basic snapshot
	require.NoError(t, err)

	require.NoError(t, svc.RevokeAll(ctx, alice.ID))
	_, err = svc.VerifyAccess(ctx, tok.Access)
	require.Error(t, err, "cached user must not resurrect a revoked token")

	require.NoError(t, svc.SetPassword(ctx, alice.ID, "newpassword123"))
	_, err = svc.Basic(ctx, "alice", "password123")
	require.Error(t, err, "basic snapshot must not survive a password change")
	_, err = svc.Basic(ctx, "alice", "newpassword123")
	require.NoError(t, err)
}

// F-48: two concurrent Refresh calls with the same token must rotate at most once; the loser
// must be rejected and must trip reuse detection for the family instead of racing past it.
func TestFix3ConcurrentRefreshReuseDetection(t *testing.T) {
	svc, ctx := fix3Service(t)
	_, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)
	first, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	okCount := 0
	var mu sync.Mutex
	var rotated Tokens
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tok, err := svc.Refresh(ctx, first.Refresh)
			if err != nil {
				errs <- err
				return
			}
			mu.Lock()
			okCount++
			rotated = tok
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	require.Equal(t, 1, okCount, "exactly one concurrent Refresh may succeed")
	for err := range errs {
		require.Error(t, err)
	}
	// The single winner's rotated pair must be revoked: the losers are reuse.
	_, err = svc.Refresh(ctx, rotated.Refresh)
	require.Error(t, err, "rotated pair must be revoked after concurrent reuse")
	if _, err := svc.VerifyAccess(ctx, rotated.Access); err == nil {
		t.Fatal("access token must be revoked after concurrent refresh reuse")
	}
}

// F-48: revokeRefreshFamily must keep its in-memory family tracking when the DB transaction is
// aborted by a canceled context, so a later reuse still revokes the chain.
func TestFix3RevokeRefreshFamilyKeepsStateOnTxError(t *testing.T) {
	svc, ctx := fix3Service(t)
	_, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)
	first, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)
	rotated, err := svc.Refresh(ctx, first.Refresh)
	require.NoError(t, err)

	famID := svc.familyOf(hashToken(rotated.Refresh))
	require.NotEmpty(t, famID)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	err = svc.revokeRefreshFamily(canceled, famID)
	require.NoError(t, err, "revoke uses WithoutCancel so a dead caller ctx does not abort it")

	// Family state is dropped only after success; both tokens are now dead.
	require.Empty(t, svc.familyOf(hashToken(rotated.Refresh)))
	_, err = svc.Refresh(ctx, rotated.Refresh)
	require.Error(t, err)
}

// F-53: an in-flight SQLite load that captured a pre-invalidation epoch must not insert a
// stale user snapshot after RevokeAll/SetPassword dropped the cache.
func TestFix3CacheEpochDropsStaleLoad(t *testing.T) {
	svc, ctx := fix3Service(t)
	u, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)

	epoch := svc.userEpoch.Load()
	svc.dropCachedUser(u.ID) // bumps the epoch
	svc.storeCachedUserIfEpoch(u, epoch)
	_, ok := svc.cachedUser(u.ID)
	require.False(t, ok, "stale epoch must not populate the user cache")

	sBefore := svc.basicEpoch.Load()
	svc.clearBasicCache()
	require.NotEqual(t, sBefore, svc.basicEpoch.Load(), "invalidation bumps the basic epoch")
}
