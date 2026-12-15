package auth

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/store"
)

func TestRefreshExpiredTokenCommitDeleteBeforeUnauthorized(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "refresh-expired.db"))
	require.NoError(t, err)
	defer st.Close()

	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()
	_, err = svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)
	tok, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)

	past := time.Now().Add(-time.Hour).UnixMilli()
	_, err = st.W.ExecContext(ctx, `UPDATE refresh_tokens SET expires_at = ? WHERE token_hash = ?`, past, hashToken(tok.Refresh))
	require.NoError(t, err)

	_, err = svc.Refresh(ctx, tok.Refresh)
	ae, ok := apperr.As(err)
	require.True(t, ok, "expected apperr for expired refresh token, got %v", err)
	assert.Equal(t, http.StatusUnauthorized, ae.Status)

	var remaining int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM refresh_tokens WHERE token_hash = ?`, hashToken(tok.Refresh)).Scan(&remaining))
	assert.Zero(t, remaining, "expired refresh token deletion must commit instead of rolling back")
}

func TestIsJTIRevokedFailClosedWhenOverflowDBQueryFails(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jti-failclosed.db"))
	require.NoError(t, err)
	defer st.Close()

	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()

	svc.revokedMu.Lock()
	svc.revokedOverflow = true
	svc.revokedMu.Unlock()

	// Unknown jti with a healthy DB remains unrevoked.
	assert.False(t, svc.isJTIRevoked(ctx, "missing-jti"))

	// With overflow set, a DB error (canceled context) must fail closed.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	assert.True(t, svc.isJTIRevoked(canceled, "missing-jti"), "overflow cache miss must fail closed on DB error")
}
