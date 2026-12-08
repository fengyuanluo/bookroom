package auth

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexedwards/argon2id"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store"
)

// regression: argon2-oom-semaphore — verify cap = max(1, min(4, memLimitMiB/160)) and GOMEMLIMIT detection.
func TestArgon2ConcurrencyCapFormulaAndMemLimitDetection(t *testing.T) {
	cases := []struct {
		memMiB int64
		want   int
	}{
		{0, 1},
		{128, 1},
		{160, 1},
		{319, 1},
		{320, 2},
		{479, 2},
		{480, 3},
		{512, 3},
		{639, 3},
		{640, 4},
		{2048, 4},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, argon2ConcurrencyCap(tc.memMiB), "memMiB=%d", tc.memMiB)
	}

	// Verify active debug.SetMemoryLimit feeds directly into MemLimitMiB and Service semaphore capacity.
	prev := debug.SetMemoryLimit(512 << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	assert.Equal(t, int64(512), MemLimitMiB())

	svc := New(nil, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()
	assert.Equal(t, 3, cap(svc.argonSem))

	// Verify cgroup v2 > cgroup v1 > meminfo precedence without reading host OS limits directly.
	tmp := t.TempDir()
	cg2 := filepath.Join(tmp, "memory.max")
	cg1 := filepath.Join(tmp, "memory.limit_in_bytes")
	mi := filepath.Join(tmp, "meminfo")
	require.NoError(t, os.WriteFile(cg2, []byte("536870912\n"), 0o600))
	require.NoError(t, os.WriteFile(cg1, []byte("1073741824\n"), 0o600))
	require.NoError(t, os.WriteFile(mi, []byte("MemTotal:       4194304 kB\n"), 0o600))
	assert.Equal(t, int64(536870912), detectMemoryBytesFromPaths(cg2, cg1, mi))

	require.NoError(t, os.WriteFile(cg2, []byte("max\n"), 0o600))
	assert.Equal(t, int64(1073741824), detectMemoryBytesFromPaths(cg2, cg1, mi))

	// Kernel unlimited sentinel (>= 1<<50) falls back to /proc/meminfo.
	require.NoError(t, os.WriteFile(cg1, []byte("9223372036854771712\n"), 0o600))
	assert.Equal(t, int64(4194304*1024), detectMemoryBytesFromPaths(cg2, cg1, mi))
}

// regression: argon2-oom-semaphore — real Authenticate, missing-user dummyHash Authenticate, CreateUser, and
// SetPassword share one argon2Sem, wait strictly on ctx.Done() without premature rejection, and serialize bounded concurrency.
func TestArgon2SemaphoreSharedAcrossRealAndMissingUsersAndHonorsCtx(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "argon2-sem.db"))
	require.NoError(t, err)
	defer st.Close()

	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()

	alice, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)

	// Constrain to 1 slot so serialization and blocking are deterministic under test.
	svc.argonSem = make(chan struct{}, 1)

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once
	var inFlight atomic.Int32
	var maxObserved atomic.Int32

	recordConcurrency := func() func() {
		cur := inFlight.Add(1)
		for {
			prev := maxObserved.Load()
			if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
				break
			}
		}
		return func() { inFlight.Add(-1) }
	}

	svc.hashCompare = func(password, hash string) (bool, error) {
		done := recordConcurrency()
		defer done()
		firstOnce.Do(func() {
			close(firstEntered)
			<-releaseFirst
		})
		return argon2id.ComparePasswordAndHash(password, hash)
	}
	svc.hashCreate = func(password string, params *argon2id.Params) (string, error) {
		done := recordConcurrency()
		defer done()
		return argon2id.CreateHash(password, params)
	}

	// Holder 1 occupies the single Argon2id slot via real-user Authenticate.
	holderDone := make(chan error, 1)
	go func() {
		_, aerr := svc.Authenticate(ctx, "alice", "password123")
		holderDone <- aerr
	}()
	<-firstEntered

	// Missing-user dummyHash path must wait on the SAME semaphore and abort cleanly on ctx.Done().
	missCtx, missCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer missCancel()
	_, err = svc.Authenticate(missCtx, "no-such-user", "password123")
	require.ErrorIs(t, err, context.DeadlineExceeded, "missing-user dummyHash path must block on argonSem and honor ctx.Done()")

	// CreateUser and SetPassword must also wait on the SAME semaphore and honor ctx.Done().
	createCtx, createCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer createCancel()
	_, err = svc.CreateUser(createCtx, "bob", "password123", "", false)
	require.ErrorIs(t, err, context.DeadlineExceeded, "CreateUser must honor ctx.Done() on shared argonSem")

	pwCtx, pwCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer pwCancel()
	err = svc.SetPassword(pwCtx, alice.ID, "newpassword123")
	require.ErrorIs(t, err, context.DeadlineExceeded, "SetPassword must honor ctx.Done() on shared argonSem")

	// Queue BOTH a missing-user login and a real-user login while slot is still full; neither rejects prematurely,
	// and both proceed cleanly once the holder releases the slot.
	queuedMissDone := make(chan error, 1)
	queuedRealDone := make(chan error, 1)
	go func() {
		_, aerr := svc.Authenticate(ctx, "queued-missing", "wrong")
		queuedMissDone <- aerr
	}()
	go func() {
		_, aerr := svc.Authenticate(ctx, "alice", "password123")
		queuedRealDone <- aerr
	}()
	// Confirm neither returned early while semaphore is held.
	select {
	case err := <-queuedMissDone:
		t.Fatalf("missing-user request bypassed semaphore: %v", err)
	case err := <-queuedRealDone:
		t.Fatalf("real-user request bypassed semaphore: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseFirst)
	require.NoError(t, <-holderDone)
	require.ErrorContains(t, <-queuedMissDone, "invalid username or password")
	require.NoError(t, <-queuedRealDone)

	// CreateUser & SetPassword succeed now that slot is free.
	_, err = svc.CreateUser(ctx, "bob", "password123", "", false)
	require.NoError(t, err)
	require.NoError(t, svc.SetPassword(ctx, alice.ID, "newpassword123"))

	assert.Equal(t, int32(1), maxObserved.Load(), "argon2Sem must strictly cap concurrent Argon2id hashes to 1")
}
