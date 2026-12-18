package httpapi_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/netutil"
)

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestKOSyncUsernameMatchLogoutScopesNoStoreMultipartCapAndNetutilPorts(t *testing.T) {
	e := newEnv(t)

	// 1. Default Cache-Control: private, no-store on /api/*, /auth/*, /opds/*.
	resp := e.call("GET", "/api/v1/system", e.admin, nil)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "private, no-store", resp.Header.Get("Cache-Control"))

	opdsResp := e.call("GET", "/opds", "", nil)
	_ = opdsResp.Body.Close()
	assert.Equal(t, "private, no-store", opdsResp.Header.Get("Cache-Control"))

	// 2. KOSync enforces x-auth-user matching device key owner.
	var dev struct {
		Key    string `json:"key"`
		Device struct {
			ID string `json:"id"`
		} `json:"device"`
	}
	e.expect(e.call("POST", "/api/v1/devices", e.admin, map[string]string{"name": "KOSyncReader"}), http.StatusCreated, &dev)

	reqMismatch, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/kosync/users/auth", nil)
	reqMismatch.Header.Set("x-auth-user", "wronguser")
	reqMismatch.Header.Set("x-auth-key", md5Hex(dev.Key))
	rm, err := http.DefaultClient.Do(reqMismatch)
	require.NoError(t, err)
	_ = rm.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, rm.StatusCode)

	reqMatch, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/kosync/users/auth", nil)
	reqMatch.Header.Set("x-auth-user", "admin")
	reqMatch.Header.Set("x-auth-key", md5Hex(dev.Key))
	okResp, err := http.DefaultClient.Do(reqMatch)
	require.NoError(t, err)
	_ = okResp.Body.Close()
	assert.Equal(t, http.StatusOK, okResp.StatusCode)

	// 3. GoTrue logout?scope=others keeps caller access+refresh and device keys, revoking other sessions.
	var sess1, sess2 struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	e.expect(e.call("POST", "/auth/v1/token?grant_type=password", "", map[string]string{"email": "admin", "password": "adminpass"}), http.StatusOK, &sess1)
	e.expect(e.call("POST", "/auth/v1/token?grant_type=password", "", map[string]string{"email": "admin", "password": "adminpass"}), http.StatusOK, &sess2)

	e.expect(e.call("POST", "/auth/v1/logout?scope=others", sess1.AccessToken, nil), http.StatusNoContent, nil)
	// Caller session 1 & KOSync device key MUST still work.
	e.expect(e.call("GET", "/auth/v1/user", sess1.AccessToken, nil), http.StatusOK, nil)
	reqDeviceStillOK, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/kosync/users/auth", nil)
	reqDeviceStillOK.Header.Set("x-auth-user", "admin")
	reqDeviceStillOK.Header.Set("x-auth-key", md5Hex(dev.Key))
	dResp, err := http.DefaultClient.Do(reqDeviceStillOK)
	require.NoError(t, err)
	_ = dResp.Body.Close()
	assert.Equal(t, http.StatusOK, dResp.StatusCode, "scope=others must keep device keys active")

	// Session 2 was revoked.
	e.expect(e.call("GET", "/auth/v1/user", sess2.AccessToken, nil), http.StatusUnauthorized, nil)
	e.expect(e.call("POST", "/auth/v1/token?grant_type=refresh_token", "", map[string]string{"refresh_token": sess2.RefreshToken}), http.StatusUnauthorized, nil)
	// Caller session 1 can still refresh.
	e.expect(e.call("POST", "/auth/v1/token?grant_type=refresh_token", "", map[string]string{"refresh_token": sess1.RefreshToken}), http.StatusOK, &sess1)

	// scope=local revokes only session 1 without touching device keys.
	var sess3 struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	e.expect(e.call("POST", "/auth/v1/token?grant_type=password", "", map[string]string{"email": "admin", "password": "adminpass"}), http.StatusOK, &sess3)
	e.expect(e.call("POST", "/auth/v1/logout?scope=local", sess1.AccessToken, nil), http.StatusNoContent, nil)
	e.expect(e.call("GET", "/auth/v1/user", sess3.AccessToken, nil), http.StatusOK, nil)
	e.expect(e.call("GET", "/auth/v1/user", sess1.AccessToken, nil), http.StatusUnauthorized, nil)

	// 4. UploadBook rejects multipart requests with >16 parts.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for i := 0; i < 18; i++ {
		w, _ := mw.CreateFormField(fmt.Sprintf("extra_%d", i))
		_, _ = w.Write([]byte("x"))
	}
	_ = mw.Close()
	upReq, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/books", &body)
	upReq.Header.Set("Authorization", "Bearer "+sess3.AccessToken)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upResp, err := http.DefaultClient.Do(upReq)
	require.NoError(t, err)
	_ = upResp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, upResp.StatusCode)

	// 5. netutil Guard with AllowPrivate=true MUST still block sensitive ports (e.g. 6379/2375).
	privGuard := netutil.MustGuard(netutil.Policy{AllowPrivate: true})
	errPort := privGuard.CheckPort(6379)
	require.Error(t, errPort)
	assert.Contains(t, strings.ToLower(errPort.Error()), "prohibited port")
	_ = context.Background()
}
