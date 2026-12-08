package auth

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/store"
)

// regression: INV-3.2 — Authenticate followed by RevokeAll, SetPassword, or DeleteUser before token issuance
// must abort in issueVerified and leave zero refresh tokens in the database.
func TestLoginTokenIssuanceAbortsAfterRevokeAllSetPasswordOrDelete(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "login-tx.db"))
	require.NoError(t, err)
	defer st.Close()

	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()

	admin, err := svc.CreateUser(ctx, "admin", "password123", "", true)
	require.NoError(t, err)
	alice, err := svc.CreateUser(ctx, "alice", "password123", "alice@example.com", false)
	require.NoError(t, err)

	countUserRefreshTokens := func(userID string) int {
		t.Helper()
		var n int
		err := st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = ?`, userID).Scan(&n)
		require.NoError(t, err)
		return n
	}

	// 1. Authenticate -> RevokeAll -> issueVerified must fail 401 with 0 refresh tokens stored.
	authU, err := svc.Authenticate(ctx, "alice", "password123")
	require.NoError(t, err)
	require.NoError(t, svc.RevokeAll(ctx, alice.ID))
	_, err = svc.issueVerified(ctx, authU)
	ae, ok := apperr.As(err)
	require.True(t, ok, "expected apperr on stale token_version after RevokeAll, got %v", err)
	assert.Equal(t, http.StatusUnauthorized, ae.Status)
	assert.Zero(t, countUserRefreshTokens(alice.ID), "no refresh token may survive RevokeAll")

	// 2. Authenticate -> SetPassword -> issueVerified must fail 401 with 0 refresh tokens stored.
	authU, err = svc.Authenticate(ctx, "alice", "password123")
	require.NoError(t, err)
	require.NoError(t, svc.SetPassword(ctx, alice.ID, "newpassword123"))
	_, err = svc.issueVerified(ctx, authU)
	ae, ok = apperr.As(err)
	require.True(t, ok, "expected apperr on stale token_version after SetPassword, got %v", err)
	assert.Equal(t, http.StatusUnauthorized, ae.Status)
	assert.Zero(t, countUserRefreshTokens(alice.ID), "no refresh token may survive SetPassword")

	// 3. Authenticate -> DeleteUser -> issueVerified must fail 401 with 0 refresh tokens stored.
	authU, err = svc.Authenticate(ctx, "alice", "newpassword123")
	require.NoError(t, err)
	require.NoError(t, svc.DeleteUser(ctx, admin.ID, alice.ID))
	_, err = svc.issueVerified(ctx, authU)
	ae, ok = apperr.As(err)
	require.True(t, ok, "expected apperr on deleted user, got %v", err)
	assert.Equal(t, http.StatusUnauthorized, ae.Status)
	assert.Zero(t, countUserRefreshTokens(alice.ID))
}

// regression: INV-3.2 — concurrent Login and RevokeAll must never leave a valid refresh token after RevokeAll finishes
// unless that token corresponds to the post-RevokeAll token_version (which cannot exist because RevokeAll happened after).
func TestLoginAndRevokeAllConcurrentNoOrphanTokens(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "login-race.db"))
	require.NoError(t, err)
	defer st.Close()

	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()

	alice, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)

	for range 40 {
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)

		var tok Tokens
		var loginErr, revErr error
		go func() {
			defer wg.Done()
			<-start
			tok, loginErr = svc.Login(ctx, "alice", "password123")
		}()
		go func() {
			defer wg.Done()
			<-start
			// Slight yield lets RevokeAll contend with both pre-Argon2 and post-Argon2 issue stages.
			revErr = svc.RevokeAll(ctx, alice.ID)
		}()
		close(start)
		wg.Wait()
		require.NoError(t, revErr)

		if loginErr == nil {
			u, uerr := svc.User(ctx, alice.ID)
			require.NoError(t, uerr)
			// Either Login committed before RevokeAll (so tok is invalidated on Refresh and tv < u.TokenVersion),
			// OR RevokeAll ran before Authenticate (so tok has tv == u.TokenVersion and is valid post-RevokeAll).
			if tok.User.TokenVersion < u.TokenVersion {
				_, rerr := svc.Refresh(ctx, tok.Refresh)
				require.Error(t, rerr, "stale pre-RevokeAll login token must be rejected by Refresh")
				_, verr := svc.VerifyAccess(ctx, tok.Access)
				require.Error(t, verr, "stale pre-RevokeAll access token must be rejected by VerifyAccess")
			}
		}
		// Reset by revoking any post-RevokeAll login before next iteration.
		require.NoError(t, svc.RevokeAll(ctx, alice.ID))
	}
}
