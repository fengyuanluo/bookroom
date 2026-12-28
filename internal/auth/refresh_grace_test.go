package auth

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefreshGraceWindowIdempotentRetry(t *testing.T) {
	svc, ctx := fix3Service(t)
	svc.SetRefreshGrace(30 * time.Second)
	_, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)

	first, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)

	rotated, err := svc.Refresh(ctx, first.Refresh)
	require.NoError(t, err)
	require.NotEqual(t, first.Refresh, rotated.Refresh)

	// Retrying the just-consumed token within the grace window (e.g. lost mobile HTTP 200)
	// must idempotently return the same successor token pair without revoking the session.
	replay, err := svc.Refresh(ctx, first.Refresh)
	require.NoError(t, err)
	assert.Equal(t, rotated.Access, replay.Access)
	assert.Equal(t, rotated.Refresh, replay.Refresh)
	assert.Equal(t, rotated.ExpiresAt, replay.ExpiresAt)
	assert.Positive(t, replay.ExpiresIn)

	// Both the returned access token and successor refresh token stay valid.
	_, err = svc.VerifyAccess(ctx, replay.Access)
	require.NoError(t, err)

	// Once the successor is legitimately rotated, the predecessor's grace window closes
	// immediately and replaying the old predecessor triggers family reuse revocation.
	next, err := svc.Refresh(ctx, replay.Refresh)
	require.NoError(t, err)
	require.NotEqual(t, replay.Refresh, next.Refresh)

	_, err = svc.Refresh(ctx, first.Refresh)
	require.Error(t, err, "predecessor replay after successor rotation must fail")
	_, err = svc.Refresh(ctx, next.Refresh)
	require.Error(t, err, "family must be revoked after post-rotation reuse")
	_, err = svc.VerifyAccess(ctx, next.Access)
	require.Error(t, err, "family access tokens must be revoked after post-rotation reuse")
}

func TestRefreshGraceWindowConcurrentRetries(t *testing.T) {
	svc, ctx := fix3Service(t)
	svc.SetRefreshGrace(30 * time.Second)
	_, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)

	first, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]Tokens, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = svc.Refresh(ctx, first.Refresh)
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range workers {
		require.NoError(t, errs[i], "worker %d should receive the rotated pair via grace window", i)
		assert.Equal(t, results[0].Refresh, results[i].Refresh)
		assert.Equal(t, results[0].Access, results[i].Access)
	}
	_, err = svc.VerifyAccess(ctx, results[0].Access)
	require.NoError(t, err)
	_, err = svc.Refresh(ctx, results[0].Refresh)
	require.NoError(t, err)
}

func TestRefreshGraceWindowExpiryRevertsToTheftRevocation(t *testing.T) {
	svc, ctx := fix3Service(t)
	svc.SetRefreshGrace(40 * time.Millisecond)
	_, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)

	first, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)
	rotated, err := svc.Refresh(ctx, first.Refresh)
	require.NoError(t, err)

	time.Sleep(60 * time.Millisecond)

	// Replaying after the grace window expires must revoke the family.
	_, err = svc.Refresh(ctx, first.Refresh)
	require.Error(t, err)
	_, err = svc.Refresh(ctx, rotated.Refresh)
	require.Error(t, err)
	_, err = svc.VerifyAccess(ctx, rotated.Access)
	require.Error(t, err)
}

func TestRefreshGraceWindowInvalidatedByLogoutAndRevocations(t *testing.T) {
	t.Run("LogoutSession invalidates predecessor grace", func(t *testing.T) {
		svc, ctx := fix3Service(t)
		svc.SetRefreshGrace(30 * time.Second)
		_, err := svc.CreateUser(ctx, "alice", "password123", "", false)
		require.NoError(t, err)

		first, err := svc.Login(ctx, "alice", "password123")
		require.NoError(t, err)
		rotated, err := svc.Refresh(ctx, first.Refresh)
		require.NoError(t, err)

		require.NoError(t, svc.LogoutSession(ctx, rotated.Refresh, rotated.Access))
		_, err = svc.Refresh(ctx, first.Refresh)
		require.Error(t, err, "predecessor must not resurrect a logged-out successor")
	})

	t.Run("RevokeLocalSession invalidates predecessor grace", func(t *testing.T) {
		svc, ctx := fix3Service(t)
		svc.SetRefreshGrace(30 * time.Second)
		alice, err := svc.CreateUser(ctx, "alice", "password123", "", false)
		require.NoError(t, err)

		first, err := svc.Login(ctx, "alice", "password123")
		require.NoError(t, err)
		rotated, err := svc.Refresh(ctx, first.Refresh)
		require.NoError(t, err)

		require.NoError(t, svc.RevokeLocalSession(ctx, alice.ID, rotated.Access))
		_, err = svc.Refresh(ctx, first.Refresh)
		require.Error(t, err)
	})

	t.Run("RevokeOtherSessions invalidates other session grace but keeps caller", func(t *testing.T) {
		svc, ctx := fix3Service(t)
		svc.SetRefreshGrace(30 * time.Second)
		alice, err := svc.CreateUser(ctx, "alice", "password123", "", false)
		require.NoError(t, err)

		s1First, err := svc.Login(ctx, "alice", "password123")
		require.NoError(t, err)
		_, err = svc.Refresh(ctx, s1First.Refresh)
		require.NoError(t, err)

		s2First, err := svc.Login(ctx, "alice", "password123")
		require.NoError(t, err)
		s2Rot, err := svc.Refresh(ctx, s2First.Refresh)
		require.NoError(t, err)

		require.NoError(t, svc.RevokeOtherSessions(ctx, alice.ID, s2Rot.Access))
		_, err = svc.Refresh(ctx, s1First.Refresh)
		require.Error(t, err, "other session grace must be revoked")

		replay, err := svc.Refresh(ctx, s2First.Refresh)
		require.NoError(t, err, "caller session grace remains intact")
		assert.Equal(t, s2Rot.Refresh, replay.Refresh)
	})

	t.Run("RevokeAll and SetPassword invalidate predecessor grace", func(t *testing.T) {
		svc, ctx := fix3Service(t)
		svc.SetRefreshGrace(30 * time.Second)
		alice, err := svc.CreateUser(ctx, "alice", "password123", "", false)
		require.NoError(t, err)

		first, err := svc.Login(ctx, "alice", "password123")
		require.NoError(t, err)
		_, err = svc.Refresh(ctx, first.Refresh)
		require.NoError(t, err)

		require.NoError(t, svc.RevokeAll(ctx, alice.ID))
		_, err = svc.Refresh(ctx, first.Refresh)
		require.Error(t, err)

		second, err := svc.Login(ctx, "alice", "password123")
		require.NoError(t, err)
		_, err = svc.Refresh(ctx, second.Refresh)
		require.NoError(t, err)

		require.NoError(t, svc.SetPassword(ctx, alice.ID, "newpassword123"))
		_, err = svc.Refresh(ctx, second.Refresh)
		require.Error(t, err)
	})
}
