package auth

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexedwards/argon2id"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store"
)

func init() {
	HashParams = &argon2id.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
}

func TestDeviceTouchThrottlingAndClose(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "auth.db"))
	require.NoError(t, err)
	defer st.Close()

	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	u, err := svc.CreateUser(ctx, "alice", "password123", "", false)
	require.NoError(t, err)
	d, key, err := svc.CreateDevice(ctx, u.ID, "Kobo")
	require.NoError(t, err)

	// Device key has exact format xxxx-xxxx-xxxx-xxxx-xxxx-xxxx-xxxx from keyAlphabet (~138.7 bits >= 128 bits).
	assert.Len(t, key, 34)
	for i, ch := range key {
		if i == 4 || i == 9 || i == 14 || i == 19 || i == 24 || i == 29 {
			assert.Equal(t, '-', ch)
		} else {
			assert.True(t, strings.ContainsRune(keyAlphabet, ch), "unexpected char %q", ch)
		}
	}

	// First call touches the device; immediate repeat calls are throttled within deviceTouchInterval.
	md5 := MD5Hex(key)
	_, err = svc.UserByDeviceKeyMD5(ctx, md5)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		ds, err := svc.ListDevices(ctx, u.ID)
		return err == nil && len(ds) == 1 && ds[0].LastUsedAt != nil
	}, 2*time.Second, 10*time.Millisecond)
	ds1, err := svc.ListDevices(ctx, u.ID)
	require.NoError(t, err)
	firstTouch := *ds1[0].LastUsedAt

	time.Sleep(15 * time.Millisecond)
	for range 10 {
		_, err = svc.UserByDeviceKeyMD5(ctx, md5)
		require.NoError(t, err)
	}
	svc.Close() // drains all in-flight touch goroutines cleanly before st.Close()
	ds2, err := svc.ListDevices(ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, firstTouch, *ds2[0].LastUsedAt, "repeated hits within 1 minute must be throttled")
	assert.Equal(t, d.ID, ds2[0].ID)
}

func TestCreateUserPropagatesDBErrorInsteadOfIgnoring(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "closed.db"))
	require.NoError(t, err)
	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	require.NoError(t, st.Close())

	_, err = svc.CreateUser(ctx, "bob", "password123", "bob@example.com", false)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "taken")
}

func TestAccessRevocationTokenVersionAndBasicUsernameCheck(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "revocation.db"))
	require.NoError(t, err)
	defer st.Close()

	svc := New(st, strings.Repeat("k", 40), time.Hour, time.Hour, nil)
	defer svc.Close()

	alice, err := svc.CreateUser(ctx, "alice", "password123", "alice@example.com", false)
	require.NoError(t, err)
	bob, err := svc.CreateUser(ctx, "bob", "password123", "bob@example.com", false)
	require.NoError(t, err)

	// Session 1 and Session 2 for alice.
	t1, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)
	t2, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)

	_, err = svc.VerifyAccess(ctx, t1.Access)
	require.NoError(t, err)
	_, err = svc.VerifyAccess(ctx, t2.Access)
	require.NoError(t, err)

	// Single Logout revokes t1.Access immediately via JTI while t2.Access remains valid.
	require.NoError(t, svc.Logout(ctx, t1.Refresh))
	_, err = svc.VerifyAccess(ctx, t1.Access)
	require.Error(t, err)
	_, err = svc.VerifyAccess(ctx, t2.Access)
	require.NoError(t, err)

	// RevokeAll bumps token_version, revoking t2.Access immediately.
	require.NoError(t, svc.RevokeAll(ctx, alice.ID))
	_, err = svc.VerifyAccess(ctx, t2.Access)
	require.Error(t, err)

	// New login gets incremented token_version and works; SetPassword revokes it.
	t3, err := svc.Login(ctx, "alice", "password123")
	require.NoError(t, err)
	_, err = svc.VerifyAccess(ctx, t3.Access)
	require.NoError(t, err)
	require.NoError(t, svc.SetPassword(ctx, alice.ID, "newpass456"))
	_, err = svc.VerifyAccess(ctx, t3.Access)
	require.Error(t, err)

	// Basic device-key auth requires matching device owner username.
	_, bobKey, err := svc.CreateDevice(ctx, bob.ID, "Kobo")
	require.NoError(t, err)
	_, err = svc.Basic(ctx, "alice", bobKey)
	require.Error(t, err, "device key must not authenticate a different username")
	gotBob, err := svc.Basic(ctx, "bob", bobKey)
	require.NoError(t, err)
	assert.Equal(t, bob.ID, gotBob.ID)
}
