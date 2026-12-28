package httpapi_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/auth"
	"bookroom/internal/model"
)

// F-02: pre-auth bodies are capped at 16 KiB and credential fields at their maxLength, while a
// normal login still works and its access cookie is Secure behind an HTTPS proxy (F-49).
func TestFix3PreAuthBodyTier(t *testing.T) {
	e := newEnv(t)
	big := `{"username":"admin","password":"` + strings.Repeat("x", 20000) + `"}`
	e.expect(e.call("POST", "/api/v1/auth/login", "", big), 413, nil)

	longUser := map[string]string{"username": strings.Repeat("u", 300), "password": "whatever1"}
	e.expect(e.call("POST", "/api/v1/auth/login", "", longUser), 400, nil)

	resp := e.call("POST", "/api/v1/auth/login", "", map[string]string{"username": "admin", "password": "adminpass"},
		"X-Forwarded-Proto", "https")
	cookie := resp.Header.Get("Set-Cookie")
	assert.Contains(t, cookie, "bookroom_access=")
	assert.Contains(t, cookie, "HttpOnly")
	assert.Contains(t, cookie, "Secure", "HTTPS deployments must never emit the access cookie in cleartext")
	e.expect(resp, 200, nil)

	// Ordinary JSON keeps the 1 MiB tier: a >16 KiB authenticated JSON body is not rejected by size
	// (it may still fail validation, but never with 413 at this size).
	bigJSON := map[string]any{"from": strings.Repeat("n", 20000), "to": "x"}
	resp = e.call("POST", "/api/v1/shelves/rename", e.admin, bigJSON)
	assert.NotEqual(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	resp.Body.Close()
}

// F-26/F-48: changing the password kills device keys; refresh reuse revokes the family.
func TestFix3PasswordChangeAndRefreshReuse(t *testing.T) {
	e := newEnv(t)
	_, alice := e.user("alice")
	var dev struct {
		Device struct{ ID string }
		Key    string
	}
	e.expect(e.call("POST", "/api/v1/devices", alice, map[string]string{"name": "Kobo"}), 201, &dev)
	h := []string{"x-auth-user", "alice", "x-auth-key", md5hex(dev.Key)}
	e.expect(e.call("GET", "/kosync/users/auth", "", nil, h...), 200, nil)

	e.expect(e.call("PUT", "/api/v1/me/password", alice,
		map[string]string{"currentPassword": "alicepass1", "newPassword": "newpassword1"}), 204, nil)
	e.expect(e.call("GET", "/kosync/users/auth", "", nil, h...), 401, nil)

	var tp struct{ AccessToken, RefreshToken string }
	e.expect(e.call("POST", "/api/v1/auth/login", "", map[string]string{"username": "alice", "password": "newpassword1"}), 200, &tp)
	var rotated struct{ AccessToken, RefreshToken string }
	e.expect(e.call("POST", "/api/v1/auth/refresh", "", map[string]string{"refreshToken": tp.RefreshToken}), 200, &rotated)
	// Reuse of the consumed token revokes everything, including the rotated pair.
	e.expect(e.call("POST", "/api/v1/auth/refresh", "", map[string]string{"refreshToken": tp.RefreshToken}), 401, nil)
	e.expect(e.call("POST", "/api/v1/auth/refresh", "", map[string]string{"refreshToken": rotated.RefreshToken}), 401, nil)
	e.expect(e.call("GET", "/api/v1/me", rotated.AccessToken, nil), 401, nil)
}

func TestRefreshGraceWindowAndSyncBooksTotalE2E(t *testing.T) {
	e := newEnv(t)
	e.deps.Auth.SetRefreshGrace(30 * time.Second)
	_, alice := e.user("alice")

	var tp struct{ AccessToken, RefreshToken string }
	e.expect(e.call("POST", "/api/v1/auth/login", "", map[string]string{"username": "alice", "password": "alicepass1"}), 200, &tp)

	var rot1 struct{ AccessToken, RefreshToken string }
	e.expect(e.call("POST", "/api/v1/auth/refresh", "", map[string]string{"refreshToken": tp.RefreshToken}), 200, &rot1)

	// Retrying the same refresh token within the grace window succeeds idempotently.
	var replay struct{ AccessToken, RefreshToken string }
	e.expect(e.call("POST", "/api/v1/auth/refresh", "", map[string]string{"refreshToken": tp.RefreshToken}), 200, &replay)
	assert.Equal(t, rot1.AccessToken, replay.AccessToken)
	assert.Equal(t, rot1.RefreshToken, replay.RefreshToken)
	e.expect(e.call("GET", "/api/v1/me", replay.AccessToken, nil), 200, nil)

	// Rotating the successor closes the predecessor's grace window.
	var rot2 struct{ AccessToken, RefreshToken string }
	e.expect(e.call("POST", "/api/v1/auth/refresh", "", map[string]string{"refreshToken": replay.RefreshToken}), 200, &rot2)
	e.expect(e.call("POST", "/api/v1/auth/refresh", "", map[string]string{"refreshToken": tp.RefreshToken}), 401, nil)
	e.expect(e.call("GET", "/api/v1/me", rot2.AccessToken, nil), 401, nil)

	// GET /api/sync reports books_total on paginated pulls and 0 on empty library.
	var emptyPull struct {
		Books      []any `json:"books"`
		BooksTotal *int  `json:"books_total"`
	}
	e.expect(e.call("GET", "/api/sync?since=0&type=books&limit=2", alice, nil), 200, &emptyPull)
	require.NotNil(t, emptyPull.BooksTotal)
	assert.Equal(t, 0, *emptyPull.BooksTotal)

	now := float64(time.Now().UnixMilli())
	e.expect(e.call("POST", "/api/sync", alice, map[string]any{
		"books": []map[string]any{
			{"hash": "11111111111111111111111111111111", "title": "Book 1", "author": "A", "format": "EPUB", "createdAt": now, "updatedAt": now},
			{"hash": "22222222222222222222222222222222", "title": "Book 2", "author": "A", "format": "EPUB", "createdAt": now, "updatedAt": now},
			{"hash": "33333333333333333333333333333333", "title": "Book 3", "author": "A", "format": "EPUB", "createdAt": now, "updatedAt": now},
		},
	}), 200, nil)

	var pagedPull struct {
		Books      []any `json:"books"`
		BooksTotal *int  `json:"books_total"`
	}
	e.expect(e.call("GET", "/api/sync?since=0&type=books&limit=2", alice, nil), 200, &pagedPull)
	require.NotNil(t, pagedPull.BooksTotal)
	assert.Equal(t, 3, *pagedPull.BooksTotal)
}

// F-26/F-48: device creation needs step-up outside the recent-login window and is rate-limited
// on wrong passwords; change-password failures are rate-limited too.
func TestFix3DeviceStepUpAndCredentialRateLimit(t *testing.T) {
	e := newEnv(t)
	aliceID, alice := e.user("alice")

	// Wrong current password is rejected even with a fresh token.
	e.expect(e.call("POST", "/api/v1/devices", alice,
		map[string]string{"name": "Kobo", "currentPassword": "wrongpass"}), 401, nil)
	// Correct current password works.
	e.expect(e.call("POST", "/api/v1/devices", alice,
		map[string]string{"name": "Kobo", "currentPassword": "alicepass1"}), 201, nil)

	// A stale access token (issued 30 minutes ago, still valid) needs the password.
	stale := forgeAccessToken(t, aliceID, "alice", time.Now().Add(-30*time.Minute))
	e.expect(e.call("POST", "/api/v1/devices", stale, map[string]string{"name": "Boox"}), 401, nil)
	e.expect(e.call("POST", "/api/v1/devices", stale,
		map[string]string{"name": "Boox", "currentPassword": "alicepass1"}), 201, nil)

	// Repeated wrong current passwords on change-password eventually rate-limit.
	limited := false
	for range 12 {
		resp := e.call("PUT", "/api/v1/me/password", alice,
			map[string]string{"currentPassword": "wrongpass", "newPassword": "newpassword1"})
		code := resp.StatusCode
		resp.Body.Close()
		if code == http.StatusTooManyRequests {
			limited = true
			break
		}
		require.Equal(t, 400, code)
	}
	assert.True(t, limited, "change-password guessing must be rate-limited")
}

func forgeAccessToken(t *testing.T, userID, username string, iat time.Time) string {
	t.Helper()
	// The env secret is strings.Repeat("s", 40); token_version starts at 1 and nothing here bumps it.
	claims := jwt.MapClaims{
		"iss": "bookroom", "sub": userID, "aud": "authenticated", "role": "authenticated",
		"iat": iat.Unix(), "exp": iat.Add(2 * time.Hour).Unix(), "jti": "fix3-stale-token",
		"tv": 1, "adm": false, "name": username,
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).
		SignedString([]byte(strings.Repeat("s", 40)))
	require.NoError(t, err)
	return tok
}

// F-48: a signed storage URL stops working after the account password changes.
func TestFix3StorageGrantDiesOnPasswordChange(t *testing.T) {
	e := newEnv(t)
	aliceID, alice := e.user("alice")
	user, err := e.deps.Auth.User(context.Background(), aliceID)
	require.NoError(t, err)
	_ = auth.User{}
	res, err := e.deps.Storage.UploadURL(context.Background(), user,
		model.UploadUrlRequest{FileName: "notes.txt", FileSize: 5}, "")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(res.UploadUrl, "/api/storage/objects/"))

	put := func() int {
		req, err := http.NewRequest("PUT", e.srv.URL+res.UploadUrl, strings.NewReader("hello"))
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	require.Equal(t, 200, put())
	// Ensure the credential change lands in a later second than the grant's iat.
	time.Sleep(1100 * time.Millisecond)
	e.expect(e.call("PUT", "/api/v1/me/password", alice,
		map[string]string{"currentPassword": "alicepass1", "newPassword": "newpassword1"}), 204, nil)
	assert.Equal(t, 403, put(), "signed URL issued before the password change must be rejected")
}

// F-51/F-53: problem+json carries code+retryable; openapi.json gzips and honors If-None-Match.
func TestFix3ProblemShapeAndOpenAPIConditional(t *testing.T) {
	e := newEnv(t)
	resp := e.call("GET", "/api/v1/me", "", nil)
	body := e.expect(resp, 401, nil)
	var prob struct {
		Type      string `json:"type"`
		Code      string `json:"code"`
		Retryable bool   `json:"retryable"`
		Status    int    `json:"status"`
	}
	require.NoError(t, json.Unmarshal(body, &prob))
	assert.Equal(t, "/problems/unauthorized", prob.Type)
	assert.Equal(t, "unauthorized", prob.Code)
	assert.False(t, prob.Retryable)
	assert.Equal(t, 401, prob.Status)

	req, err := http.NewRequest("GET", e.srv.URL+"/openapi.json", nil)
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", "gzip")
	resp2, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	raw, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, "gzip", resp2.Header.Get("Content-Encoding"))
	etag := resp2.Header.Get("ETag")
	require.NotEmpty(t, etag)
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	plain, err := io.ReadAll(zr)
	require.NoError(t, err)
	assert.Contains(t, string(plain), `"openapi"`)

	req, err = http.NewRequest("GET", e.srv.URL+"/openapi.json", nil)
	require.NoError(t, err)
	req.Header.Set("If-None-Match", etag)
	resp3, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp3.Body.Close()
	assert.Equal(t, http.StatusNotModified, resp3.StatusCode)
}
