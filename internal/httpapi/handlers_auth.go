package httpapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/auth"
)

func toAPIUser(u auth.User) api.User {
	out := api.User{Id: u.ID, Username: u.Username, IsAdmin: u.IsAdmin, CreatedAt: u.CreatedAt}
	if u.Email != "" {
		out.Email = &u.Email
	}
	return out
}

func toTokenPair(t auth.Tokens) api.TokenPair {
	return api.TokenPair{AccessToken: t.Access, RefreshToken: t.Refresh, TokenType: "Bearer", ExpiresIn: t.ExpiresIn,
		ExpiresAt: t.ExpiresAt, User: toAPIUser(t.User)}
}

func (s *Server) GetHealth(ctx context.Context, _ api.GetHealthRequestObject) (api.GetHealthResponseObject, error) {
	if err := s.Store.R.PingContext(rc(ctx)); err != nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "unavailable", "database unavailable")
	}
	return api.GetHealth200JSONResponse{Status: "ok", Version: s.Version}, nil
}

func (s *Server) GetOpenAPI(context.Context, api.GetOpenAPIRequestObject) (api.GetOpenAPIResponseObject, error) {
	return rawJSONResponse(s.openapiJSON), nil
}

func (s *Server) checkLoginRateLimit(ctx context.Context, login string) error {
	ip := "unknown"
	if c := ginCtx(ctx); c != nil {
		ip = c.ClientIP()
	}
	// The account bucket key is a hash, never the raw login: an unauthenticated caller must not
	// be able to park megabyte-sized keys in the limiter (F-02).
	acct := strings.ToLower(strings.TrimSpace(login))
	if retryAfter, ok := s.authLimiter.allowTwo("login:ip:"+ip, 10, 2*time.Second, "login:acct:"+shortHashKey(acct), 6, 5*time.Second); !ok {
		return rateLimitedError(retryAfter)
	}
	return nil
}

// credentialFailureReserve pre-consumes a slot from both IP and user buckets so concurrent
// password-guessing attempts cannot bypass the cap via check-then-penalize TOCTOU (S1-02).
// Callers invoke the returned refund function on success or non-credential failures.
func (s *Server) credentialFailureReserve(ctx context.Context, scope, userID string) (func(), error) {
	if s.authLimiter == nil {
		return func() {}, nil
	}
	ip := "unknown"
	if c := ginCtx(ctx); c != nil {
		ip = c.ClientIP()
	}
	retryAfter, refund, ok := s.authLimiter.reserveTwo(scope+":ip:"+ip, 10, 5*time.Second, scope+":user:"+shortHashKey(userID), 6, 5*time.Second)
	if !ok {
		return nil, rateLimitedError(retryAfter)
	}
	return refund, nil
}

func (s *Server) checkRefreshRateLimit(ctx context.Context, refresh string) error {
	ip := "unknown"
	if c := ginCtx(ctx); c != nil {
		ip = c.ClientIP()
	}
	if retryAfter, ok := s.authLimiter.allowTwo("refresh:ip:"+ip, 15, 2*time.Second, "refresh:tok:"+shortHashKey(refresh), 6, 5*time.Second); !ok {
		return rateLimitedError(retryAfter)
	}
	return nil
}

func (s *Server) checkLogoutRateLimit(ctx context.Context, refresh string) error {
	if s.authLimiter == nil {
		return nil
	}
	ip := "unknown"
	if c := ginCtx(ctx); c != nil {
		ip = c.ClientIP()
	}
	tokKey := "logout:empty:" + ip
	if refresh != "" {
		tokKey = "logout:tok:" + shortHashKey(refresh)
	}
	if retryAfter, ok := s.authLimiter.allowTwo("logout:ip:"+ip, 15, 2*time.Second, tokKey, 6, 5*time.Second); !ok {
		return rateLimitedError(retryAfter)
	}
	return nil
}

const accessCookieName = "bookroom_access"

// The access cookie is consumed by the Web client's server-side middleware (ADR 0021), never by
// this API itself: cookie-only requests stay unauthenticated here. It must therefore never travel
// in cleartext when the deployment is HTTPS, including behind a reverse proxy that terminates TLS
// without BOOKROOM_PUBLIC_URL / trusted proxies configured (F-49). Honoring X-Forwarded-Proto for
// the Secure flag alone is safe: spoofing it on a plain-HTTP login only breaks the spoofer's own
// cookie, it cannot weaken anyone else's.
func (s *Server) isSecureCookieRequest(c *gin.Context) bool {
	if s.Cfg != nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.Cfg.PublicURL)), "https://") {
		return true
	}
	if c.Request.TLS != nil {
		return true
	}
	return firstForwardedProto(c.GetHeader("X-Forwarded-Proto")) == "https"
}

func (s *Server) setAccessCookie(ctx context.Context, token string, maxAgeSec int) {
	c := ginCtx(ctx)
	if c == nil {
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     accessCookieName,
		Value:    token,
		Path:     "/api",
		MaxAge:   maxAgeSec,
		HttpOnly: true,
		Secure:   s.isSecureCookieRequest(c),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearAccessCookie(ctx context.Context) {
	c := ginCtx(ctx)
	if c == nil {
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     accessCookieName,
		Value:    "",
		Path:     "/api",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.isSecureCookieRequest(c),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) Login(ctx context.Context, r api.LoginRequestObject) (api.LoginResponseObject, error) {
	if r.Body.Username == "" || r.Body.Password == "" {
		return nil, apperr.BadRequest("username and password are required")
	}
	if len(r.Body.Username) > 256 || len(r.Body.Password) > 1024 {
		return nil, apperr.BadRequest("username or password too long")
	}
	if err := s.checkLoginRateLimit(ctx, r.Body.Username); err != nil {
		return nil, err
	}
	t, err := s.Auth.Login(rc(ctx), r.Body.Username, r.Body.Password)
	if err != nil {
		return nil, err
	}
	s.setAccessCookie(ctx, t.Access, int(t.ExpiresIn))
	return api.Login200JSONResponse(toTokenPair(t)), nil
}

func (s *Server) RefreshToken(ctx context.Context, r api.RefreshTokenRequestObject) (api.RefreshTokenResponseObject, error) {
	if r.Body.RefreshToken == "" || len(r.Body.RefreshToken) > 1024 {
		return nil, apperr.BadRequest("refresh token is required (max 1024 characters)")
	}
	if err := s.checkRefreshRateLimit(ctx, r.Body.RefreshToken); err != nil {
		return nil, err
	}
	t, err := s.Auth.Refresh(rc(ctx), r.Body.RefreshToken)
	if err != nil {
		return nil, err
	}
	s.setAccessCookie(ctx, t.Access, int(t.ExpiresIn))
	return api.RefreshToken200JSONResponse(toTokenPair(t)), nil
}

func (s *Server) Logout(ctx context.Context, r api.LogoutRequestObject) (api.LogoutResponseObject, error) {
	if err := s.checkLogoutRateLimit(ctx, r.Body.RefreshToken); err != nil {
		return nil, err
	}
	var accessToken string
	if c := ginCtx(ctx); c != nil {
		if tok, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer "); ok {
			accessToken = strings.TrimSpace(tok)
		} else if tok, ok := strings.CutPrefix(c.GetHeader("Authorization"), "bearer "); ok {
			accessToken = strings.TrimSpace(tok)
		}
	}
	if err := s.Auth.LogoutSession(rc(ctx), r.Body.RefreshToken, accessToken); err != nil {
		return nil, err
	}
	s.clearAccessCookie(ctx)
	return api.Logout204Response{}, nil
}

func (s *Server) GetMe(ctx context.Context, _ api.GetMeRequestObject) (api.GetMeResponseObject, error) {
	return api.GetMe200JSONResponse(toAPIUser(currentUser(ctx))), nil
}

func (s *Server) ChangePassword(ctx context.Context, r api.ChangePasswordRequestObject) (api.ChangePasswordResponseObject, error) {
	// Validate new password policy before consuming brute-force quota or running Argon2id (S1-02).
	if len(r.Body.NewPassword) < 8 || len(r.Body.NewPassword) > 1024 {
		return nil, apperr.BadRequest("password must be 8 to 1024 characters")
	}
	u := currentUser(ctx)
	refund, err := s.credentialFailureReserve(ctx, "chpw", u.ID)
	if err != nil {
		return nil, err
	}
	if err := s.Auth.ChangePassword(rc(ctx), u.ID, r.Body.CurrentPassword, r.Body.NewPassword); err != nil {
		if ae, ok := apperr.As(err); !ok || ae.Status != http.StatusBadRequest {
			refund()
		}
		return nil, err
	}
	refund()
	return api.ChangePassword204Response{}, nil
}

func (s *Server) ListUsers(ctx context.Context, _ api.ListUsersRequestObject) (api.ListUsersResponseObject, error) {
	users, err := s.Auth.ListUsers(rc(ctx))
	if err != nil {
		return nil, err
	}
	out := api.UserList{Items: make([]api.User, len(users))}
	for i, u := range users {
		out.Items[i] = toAPIUser(u)
	}
	return api.ListUsers200JSONResponse(out), nil
}

func (s *Server) CreateUser(ctx context.Context, r api.CreateUserRequestObject) (api.CreateUserResponseObject, error) {
	email := ""
	if r.Body.Email != nil {
		email = string(*r.Body.Email)
	}
	u, err := s.Auth.CreateUser(rc(ctx), r.Body.Username, r.Body.Password, email, r.Body.IsAdmin != nil && *r.Body.IsAdmin)
	if err != nil {
		return nil, err
	}
	return api.CreateUser201JSONResponse(toAPIUser(u)), nil
}

func (s *Server) DeleteUser(ctx context.Context, r api.DeleteUserRequestObject) (api.DeleteUserResponseObject, error) {
	if err := s.Storage.PreparePurgeUser(r.UserId); err != nil {
		s.Log.Warn("prepare purge user marker", "user", r.UserId, "err", err)
	}
	if err := s.Auth.DeleteUser(rc(ctx), currentUser(ctx).ID, r.UserId); err != nil {
		s.Storage.CancelPurgeUser(r.UserId)
		return nil, err
	}
	if err := s.Storage.PurgeUserAsync(r.UserId, 10*time.Second); err != nil {
		s.Log.Warn("purge user objects", "user", r.UserId, "err", err)
	}
	return api.DeleteUser204Response{}, nil
}

func (s *Server) ResetUserPassword(ctx context.Context, r api.ResetUserPasswordRequestObject) (api.ResetUserPasswordResponseObject, error) {
	if err := s.Auth.SetPassword(rc(ctx), r.UserId, r.Body.Password); err != nil {
		return nil, err
	}
	return api.ResetUserPassword204Response{}, nil
}

func toAPIDevice(d auth.Device) api.Device {
	return api.Device{Id: d.ID, Name: d.Name, CreatedAt: d.CreatedAt, LastUsedAt: d.LastUsedAt}
}

func (s *Server) recentlyAuthenticated(ctx context.Context) bool {
	c := ginCtx(ctx)
	if c == nil {
		return false
	}
	token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	if !ok {
		token, ok = strings.CutPrefix(c.GetHeader("Authorization"), "bearer ")
	}
	if !ok {
		return false
	}
	iat, ok := s.Auth.AccessIssuedAt(strings.TrimSpace(token))
	return ok && time.Since(iat) <= stepUpWindow && time.Until(iat) <= time.Minute
}

func (s *Server) ListDevices(ctx context.Context, _ api.ListDevicesRequestObject) (api.ListDevicesResponseObject, error) {
	ds, err := s.Auth.ListDevices(rc(ctx), currentUser(ctx).ID)
	if err != nil {
		return nil, err
	}
	out := api.DeviceList{Items: make([]api.Device, len(ds))}
	for i, d := range ds {
		out.Items[i] = toAPIDevice(d)
	}
	return api.ListDevices200JSONResponse(out), nil
}

// stepUpWindow is how long a password login counts as recent authentication for issuing a
// persistent device key. Outside it, the current password is required (F-26).
const stepUpWindow = 10 * time.Minute

func (s *Server) CreateDevice(ctx context.Context, r api.CreateDeviceRequestObject) (api.CreateDeviceResponseObject, error) {
	u := currentUser(ctx)
	if r.Body.CurrentPassword != nil && *r.Body.CurrentPassword != "" {
		// Only an explicit password attempt counts against the credential-guessing budget: a
		// freshly password-authenticated session using recent-auth step-up must not inherit a
		// wrong-password penalty.
		refund, err := s.credentialFailureReserve(ctx, "device", u.ID)
		if err != nil {
			return nil, err
		}
		if err := s.Auth.VerifyCurrentPassword(rc(ctx), u.ID, *r.Body.CurrentPassword); err != nil {
			if ae, ok := apperr.As(err); !ok || ae.Status != http.StatusUnauthorized {
				refund()
			}
			return nil, err
		}
		refund()
	} else if !s.recentlyAuthenticated(ctx) {
		return nil, apperr.Unauthorized("current password required to create a device key")
	}
	d, key, err := s.Auth.CreateDevice(rc(ctx), u.ID, r.Body.Name)
	if err != nil {
		return nil, err
	}
	return api.CreateDevice201JSONResponse{Device: toAPIDevice(d), Key: key, KosyncUsername: u.Username}, nil
}

func (s *Server) DeleteDevice(ctx context.Context, r api.DeleteDeviceRequestObject) (api.DeleteDeviceResponseObject, error) {
	if err := s.Auth.DeleteDevice(rc(ctx), currentUser(ctx).ID, r.DeviceId); err != nil {
		return nil, err
	}
	return api.DeleteDevice204Response{}, nil
}

// ── GoTrue subset (readest.koplugin login) ──

func goTrueUser(u auth.User) api.GoTrueUser {
	email := u.Email
	if email == "" {
		email = u.Username
	}
	return api.GoTrueUser{Id: u.ID, Aud: "authenticated", Role: "authenticated", Email: email,
		UserMetadata: &map[string]any{"username": u.Username}}
}

func (s *Server) GotrueToken(ctx context.Context, r api.GotrueTokenRequestObject) (api.GotrueTokenResponseObject, error) {
	var t auth.Tokens
	var err error
	switch r.Params.GrantType {
	case api.Password:
		if r.Body.Email == nil || r.Body.Password == nil {
			return nil, apperr.BadRequest("email and password are required")
		}
		if len(*r.Body.Email) > 256 || len(*r.Body.Password) > 1024 {
			return nil, apperr.BadRequest("email or password too long")
		}
		if err := s.checkLoginRateLimit(ctx, *r.Body.Email); err != nil {
			return nil, err
		}
		t, err = s.Auth.Login(rc(ctx), *r.Body.Email, *r.Body.Password)
		if ae, ok := apperr.As(err); ok && ae.Status == http.StatusUnauthorized {
			err = apperr.BadRequest("Invalid login credentials")
		}
	case api.RefreshToken:
		if r.Body.RefreshToken == nil || len(*r.Body.RefreshToken) > 1024 {
			return nil, apperr.BadRequest("refresh_token is required")
		}
		if err := s.checkRefreshRateLimit(ctx, *r.Body.RefreshToken); err != nil {
			return nil, err
		}
		t, err = s.Auth.Refresh(rc(ctx), *r.Body.RefreshToken)
	default:
		return nil, apperr.BadRequest("unsupported grant_type")
	}
	if err != nil {
		return nil, err
	}
	return api.GotrueToken200JSONResponse{AccessToken: t.Access, TokenType: "bearer", ExpiresIn: t.ExpiresIn,
		ExpiresAt: t.ExpiresAt.Unix(), RefreshToken: t.Refresh, User: goTrueUser(t.User)}, nil
}

func (s *Server) GotrueLogout(ctx context.Context, r api.GotrueLogoutRequestObject) (api.GotrueLogoutResponseObject, error) {
	scope := api.Global
	if r.Params.Scope != nil {
		switch *r.Params.Scope {
		case api.Global, api.Local, api.Others:
			scope = *r.Params.Scope
		default:
			return nil, apperr.BadRequest("unsupported logout scope")
		}
	}
	var accessToken string
	if c := ginCtx(ctx); c != nil {
		if tok, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer "); ok {
			accessToken = strings.TrimSpace(tok)
		} else if tok, ok := strings.CutPrefix(c.GetHeader("Authorization"), "bearer "); ok {
			accessToken = strings.TrimSpace(tok)
		}
	}
	switch scope {
	case api.Local:
		if err := s.Auth.RevokeLocalSession(rc(ctx), currentUser(ctx).ID, accessToken); err != nil {
			return nil, err
		}
	case api.Others:
		if err := s.Auth.RevokeOtherSessions(rc(ctx), currentUser(ctx).ID, accessToken); err != nil {
			return nil, err
		}
	case api.Global:
		if err := s.Auth.RevokeAll(rc(ctx), currentUser(ctx).ID); err != nil {
			return nil, err
		}
	}
	return api.GotrueLogout204Response{}, nil
}

func (s *Server) GotrueUser(ctx context.Context, _ api.GotrueUserRequestObject) (api.GotrueUserResponseObject, error) {
	return api.GotrueUser200JSONResponse(goTrueUser(currentUser(ctx))), nil
}
