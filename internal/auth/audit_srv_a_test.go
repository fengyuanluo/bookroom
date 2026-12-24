package auth

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexedwards/argon2id"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func TestAuditSrvA_S1_03_RevokeOtherSessionsAtomic(t *testing.T) {
	prev := HashParams
	HashParams = &argon2id.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	t.Cleanup(func() { HashParams = prev })

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "s103.db"))
	require.NoError(t, err)
	defer st.Close()

	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()

	u, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)
	keepTok, err := svc.Login(ctx, u.Username, "password123")
	require.NoError(t, err)
	otherTok, err := svc.Login(ctx, u.Username, "password123")
	require.NoError(t, err)

	curOther := otherTok
	for iter := range 300 {
		var (
			wg         sync.WaitGroup
			refreshed  Tokens
			refreshErr error
			revokeErr  error
		)
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			revokeErr = svc.RevokeOtherSessions(ctx, u.ID, keepTok.Access)
		}()
		go func() {
			defer wg.Done()
			<-start
			refreshed, refreshErr = svc.Refresh(ctx, curOther.Refresh)
		}()
		close(start)
		wg.Wait()

		require.NoError(t, revokeErr, "iter %d", iter)
		if refreshErr != nil {
			curOther, err = svc.Login(ctx, u.Username, "password123")
			require.NoError(t, err)
			continue
		}
		var cnt int
		require.NoError(t, st.R.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM refresh_tokens WHERE token_hash = ?`, hashToken(refreshed.Refresh)).Scan(&cnt))
		if cnt == 0 {
			_, verr := svc.VerifyAccess(ctx, refreshed.Access)
			require.Error(t, verr, "iter %d: deleted refresh_tokens row must also revoke paired access JTI", iter)
		}
		curOther = refreshed
	}
}

type noopTxDriver struct{}
type noopTxConn struct{ txs *atomic.Int64 }

func (noopTxDriver) Open(string) (driver.Conn, error)     { return &noopTxConn{}, nil }
func (c *noopTxConn) Prepare(string) (driver.Stmt, error) { return nil, io.EOF }
func (c *noopTxConn) Close() error                        { return nil }
func (c *noopTxConn) Begin() (driver.Tx, error) {
	c.txs.Add(1)
	return noopTx{}, nil
}

type noopTx struct{}

func (noopTx) Commit() error   { return nil }
func (noopTx) Rollback() error { return nil }

type noopTxConnector struct{ txs atomic.Int64 }

func (c *noopTxConnector) Connect(context.Context) (driver.Conn, error) {
	return &noopTxConn{txs: &c.txs}, nil
}
func (c *noopTxConnector) Driver() driver.Driver { return noopTxDriver{} }

func TestAuditSrvA_S1_06_EmptyLogoutNoWriteTx(t *testing.T) {
	conn := &noopTxConnector{}
	wdb := sql.OpenDB(conn)
	defer wdb.Close()
	st := &store.Store{W: wdb, WQ: db.New(wdb)}
	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()

	require.NoError(t, svc.LogoutSession(context.Background(), "", ""))
	assert.Zero(t, conn.txs.Load())
}

func TestAuditSrvA_S1_02_ChangePasswordPolicyBeforeArgonAndUserCached(t *testing.T) {
	prev := HashParams
	HashParams = &argon2id.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	t.Cleanup(func() { HashParams = prev })

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "s102.db"))
	require.NoError(t, err)
	defer st.Close()

	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()

	var compareCalls atomic.Int32
	origCompare := svc.hashCompare
	svc.hashCompare = func(password, hash string) (bool, error) {
		compareCalls.Add(1)
		return origCompare(password, hash)
	}

	u, err := svc.CreateUser(ctx, "bob", "password123", "", false)
	require.NoError(t, err)

	err = svc.ChangePassword(ctx, u.ID, "password123", "short")
	require.Error(t, err)
	assert.Zero(t, compareCalls.Load(), "short new password must be rejected before Argon2id")

	// UserCached populates cache and invalidates on SetPassword.
	u1, err := svc.UserCached(ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), u1.TokenVersion)
	require.NoError(t, svc.SetPassword(ctx, u.ID, "newpassword123"))
	u2, err := svc.UserCached(ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), u2.TokenVersion)
}
