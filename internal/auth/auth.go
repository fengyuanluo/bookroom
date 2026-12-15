// Package auth owns accounts, passwords, access/refresh tokens and per-device sync keys.
package auth

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/alexedwards/argon2id"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"bookroom/internal/apperr"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// HashParams are the Argon2id parameters for new password hashes. Tests lower them.
var HashParams = argon2id.DefaultParams

// User is an account as the rest of the server sees it.
type User struct {
	ID           string
	Username     string
	Email        string
	IsAdmin      bool
	TokenVersion int64
	CreatedAt    time.Time
}

// Tokens is a freshly issued access/refresh pair.
type Tokens struct {
	Access    string
	Refresh   string
	ExpiresAt time.Time
	ExpiresIn int
	User      User
}

// Device is a sync key holder; the key itself is only known at creation.
type Device struct {
	ID         string
	Name       string
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

// UserHook runs inside the transaction that creates a user (the library projects itself into the new
// account's Readest rows here).
type UserHook func(ctx context.Context, q *db.Queries, userID string, now int64) error

// Service implements every account operation.
type Service struct {
	st         *store.Store
	secret     []byte
	accessTTL  time.Duration
	refreshTTL time.Duration
	onCreate   UserHook

	basicMu    sync.Mutex
	basicCache map[[32]byte]basicEntry

	revokedMu       sync.Mutex
	revokedJTIs     map[string]time.Time
	revokedOverflow bool
	lastJTIPrune    time.Time

	touchMu     sync.Mutex
	lastTouched map[string]time.Time
	touchClosed bool
	touchWG     sync.WaitGroup

	argonSem    chan struct{}
	hashCreate  func(password string, params *argon2id.Params) (string, error)
	hashCompare func(password, hash string) (bool, error)
}

type basicEntry struct {
	userID  string
	expires time.Time
}

const (
	basicCacheTTL       = 5 * time.Minute
	deviceTouchInterval = time.Minute
	maxInMemRevokedJTIs = 2048
	jtiPruneInterval    = 10 * time.Minute
)

// New builds the service, loading persisted unexpired JTIs into memory. onCreate may be nil.
func New(st *store.Store, secret string, accessTTL, refreshTTL time.Duration, onCreate UserHook) *Service {
	now := time.Now()
	s := &Service{
		st: st, secret: []byte(secret), accessTTL: accessTTL, refreshTTL: refreshTTL, onCreate: onCreate,
		basicCache: map[[32]byte]basicEntry{}, revokedJTIs: map[string]time.Time{}, lastJTIPrune: now,
		lastTouched: map[string]time.Time{},
		argonSem:    make(chan struct{}, argon2ConcurrencyCap(MemLimitMiB())),
		hashCreate:  argon2id.CreateHash,
		hashCompare: argon2id.ComparePasswordAndHash,
	}
	if st != nil && st.Q != nil {
		if rows, err := st.Q.ListActiveRevokedJTIs(context.Background(), now.UnixMilli()); err == nil {
			for _, r := range rows {
				s.cacheRevokedJTI(r.Jti, time.UnixMilli(r.ExpiresAt))
			}
		}
	}
	return s
}

// Close stops scheduling asynchronous device-touch writes and waits for any in-flight ones to finish.
func (s *Service) Close() {
	s.touchMu.Lock()
	s.touchClosed = true
	s.touchMu.Unlock()
	s.touchWG.Wait()
}

func toUser(id, username string, email *string, admin int64, created int64, tokenVersion int64) User {
	u := User{ID: id, Username: username, IsAdmin: admin != 0, TokenVersion: tokenVersion, CreatedAt: time.UnixMilli(created).UTC()}
	if email != nil {
		u.Email = *email
	}
	return u
}

func fromRow(r db.User) User {
	return toUser(r.ID, r.Username, r.Email, r.IsAdmin, r.CreatedAt, r.TokenVersion)
}

// CreateUser adds an account. Usernames are case-insensitive and may not contain ':' or whitespace (KOSync
// and HTTP Basic both reserve ':').
func (s *Service) CreateUser(ctx context.Context, username, password, email string, admin bool) (User, error) {
	username = strings.TrimSpace(username)
	if username == "" || strings.ContainsAny(username, ": \t\r\n") {
		return User{}, apperr.BadRequest("username must be non-empty without ':' or whitespace")
	}
	if len(password) < 8 {
		return User{}, apperr.BadRequest("password must be at least 8 characters")
	}
	hash, err := s.createArgon2Hash(ctx, password)
	if err != nil {
		return User{}, err
	}
	now := time.Now().UnixMilli()
	row := db.User{ID: uuid.NewString(), Username: username, PasswordHash: hash, TokenVersion: 1, CreatedAt: now, UpdatedAt: now}
	if admin {
		row.IsAdmin = 1
	}
	if email = strings.TrimSpace(email); email != "" {
		row.Email = &email
	}
	err = s.st.Tx(ctx, func(q *db.Queries) error {
		if _, err := q.GetUserByLogin(ctx, username); err == nil {
			return apperr.Conflict("username is taken")
		} else if !store.IsNotFound(err) {
			return err
		}
		if row.Email != nil {
			if _, err := q.GetUserByLogin(ctx, email); err == nil {
				return apperr.Conflict("email is taken")
			} else if !store.IsNotFound(err) {
				return err
			}
		}
		if err := q.CreateUser(ctx, db.CreateUserParams{
			ID: row.ID, Username: row.Username, Email: row.Email, PasswordHash: row.PasswordHash,
			IsAdmin: row.IsAdmin, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if s.onCreate != nil {
			return s.onCreate(ctx, q, row.ID, now)
		}
		return nil
	})
	if err != nil {
		return User{}, err
	}
	return fromRow(row), nil
}

// EnsureAdmin creates the bootstrap admin when the database has no users. It reports whether it did.
func (s *Service) EnsureAdmin(ctx context.Context, username, password string) (bool, error) {
	n, err := s.st.Q.CountUsers(ctx)
	if err != nil || n > 0 || username == "" {
		return false, err
	}
	_, err = s.CreateUser(ctx, username, password, "", true)
	return err == nil, err
}

// User loads an account.
func (s *Service) User(ctx context.Context, id string) (User, error) {
	r, err := s.st.Q.GetUser(ctx, id)
	if store.IsNotFound(err) {
		return User{}, apperr.NotFound("no such user")
	}
	if err != nil {
		return User{}, err
	}
	return fromRow(r), nil
}

// ListUsers returns every account.
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.st.Q.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]User, len(rows))
	for i, r := range rows {
		out[i] = fromRow(r)
	}
	return out, nil
}

// DeleteUser removes an account with all of its sync data (ON DELETE CASCADE).
func (s *Service) DeleteUser(ctx context.Context, actorID, id string) error {
	if actorID == id {
		return apperr.BadRequest("an admin cannot delete itself")
	}
	n, err := s.st.WQ.DeleteUser(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.NotFound("no such user")
	}
	s.clearBasicCache()
	return nil
}

// Authenticate checks a login (username or email) and password.
func (s *Service) Authenticate(ctx context.Context, login, password string) (User, error) {
	r, err := s.st.Q.GetUserByLogin(ctx, strings.TrimSpace(login))
	if store.IsNotFound(err) {
		// Spend comparable time under the shared semaphore so response timing does not reveal which usernames exist.
		if _, cerr := s.compareArgon2Hash(ctx, password, dummyHash); cerr != nil && ctx.Err() != nil {
			return User{}, cerr
		}
		return User{}, apperr.Unauthorized("invalid username or password")
	}
	if err != nil {
		return User{}, err
	}
	ok, err := s.compareArgon2Hash(ctx, password, r.PasswordHash)
	if err != nil {
		if ctx.Err() != nil {
			return User{}, err
		}
		return User{}, apperr.Unauthorized("invalid username or password")
	}
	if !ok {
		return User{}, apperr.Unauthorized("invalid username or password")
	}
	return fromRow(r), nil
}

func (s *Service) acquireArgon2(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.argonSem == nil {
		return nil
	}
	select {
	case s.argonSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) releaseArgon2() {
	if s.argonSem != nil {
		<-s.argonSem
	}
}

func (s *Service) createArgon2Hash(ctx context.Context, password string) (string, error) {
	if err := s.acquireArgon2(ctx); err != nil {
		return "", err
	}
	defer s.releaseArgon2()
	fn := s.hashCreate
	if fn == nil {
		fn = argon2id.CreateHash
	}
	return fn(password, HashParams)
}

func (s *Service) compareArgon2Hash(ctx context.Context, password, encodedHash string) (bool, error) {
	if err := s.acquireArgon2(ctx); err != nil {
		return false, err
	}
	defer s.releaseArgon2()
	fn := s.hashCompare
	if fn == nil {
		fn = argon2id.ComparePasswordAndHash
	}
	return fn(password, encodedHash)
}

var dummyHash = func() string {
	h, _ := argon2id.CreateHash("bookroom-timing-equalizer", argon2id.DefaultParams)
	return h
}()

// Login authenticates and issues a token pair, re-checking user existence and token_version inside a write
// transaction so a concurrent RevokeAll, SetPassword, or DeleteUser cannot leave orphaned tokens.
func (s *Service) Login(ctx context.Context, login, password string) (Tokens, error) {
	u, err := s.Authenticate(ctx, login, password)
	if err != nil {
		return Tokens{}, err
	}
	return s.issueVerified(ctx, u)
}

func (s *Service) issueVerified(ctx context.Context, authenticated User) (Tokens, error) {
	var out Tokens
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		ur, err := q.GetUser(ctx, authenticated.ID)
		if store.IsNotFound(err) {
			return apperr.Unauthorized("user no longer exists")
		}
		if err != nil {
			return err
		}
		if ur.TokenVersion != authenticated.TokenVersion {
			return apperr.Unauthorized("session invalidated during login; please retry")
		}
		out, err = s.issue(ctx, q, fromRow(ur))
		return err
	})
	return out, err
}

// Refresh consumes a refresh token and issues a new pair.
func (s *Service) Refresh(ctx context.Context, refresh string) (Tokens, error) {
	var out Tokens
	expired := false
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		row, err := q.TakeRefreshToken(ctx, hashToken(refresh))
		if store.IsNotFound(err) {
			return apperr.Unauthorized("refresh token is invalid or already used")
		}
		if err != nil {
			return err
		}
		if row.ExpiresAt < time.Now().UnixMilli() {
			// Commit the DELETE performed by TakeRefreshToken, then reject outside the tx.
			expired = true
			return nil
		}
		ur, err := q.GetUser(ctx, row.UserID)
		if err != nil {
			return apperr.Unauthorized("user no longer exists")
		}
		out, err = s.issue(ctx, q, fromRow(ur))
		return err
	})
	if err != nil {
		return Tokens{}, err
	}
	if expired {
		return Tokens{}, apperr.Unauthorized("refresh token expired")
	}
	return out, nil
}

// Logout revokes one refresh token and its paired access token JTI.
func (s *Service) Logout(ctx context.Context, refresh string) error {
	return s.LogoutSession(ctx, refresh, "")
}

// LogoutSession revokes one refresh token (and its paired access JTI) plus any caller-supplied access token.
func (s *Service) LogoutSession(ctx context.Context, refresh, accessToken string) error {
	now := time.Now()
	nowMs := now.UnixMilli()
	type jtiExp struct {
		jti string
		exp time.Time
	}
	var toRevoke []jtiExp
	if jti, exp, ok := s.parseAccessJTI(accessToken); ok && exp.After(now) {
		toRevoke = append(toRevoke, jtiExp{jti: jti, exp: exp})
	}
	var pairedJTI string
	var pairedExp time.Time
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		if refresh != "" {
			row, err := q.TakeRefreshTokenForLogout(ctx, hashToken(refresh))
			if err != nil && !store.IsNotFound(err) {
				return err
			}
			if err == nil && row.AccessJti != "" && row.AccessExpiresAt > nowMs {
				pairedJTI = row.AccessJti
				pairedExp = time.UnixMilli(row.AccessExpiresAt)
			}
		}
		for _, item := range toRevoke {
			if err := q.InsertRevokedJTI(ctx, db.InsertRevokedJTIParams{
				Jti: item.jti, ExpiresAt: item.exp.UnixMilli(),
			}); err != nil {
				return err
			}
		}
		if pairedJTI != "" {
			duplicate := false
			for _, item := range toRevoke {
				if item.jti == pairedJTI {
					duplicate = true
					break
				}
			}
			if !duplicate {
				if err := q.InsertRevokedJTI(ctx, db.InsertRevokedJTIParams{
					Jti: pairedJTI, ExpiresAt: pairedExp.UnixMilli(),
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, item := range toRevoke {
		s.cacheRevokedJTI(item.jti, item.exp)
	}
	if pairedJTI != "" {
		s.cacheRevokedJTI(pairedJTI, pairedExp)
	}
	s.maybePruneExpiredJTIs(ctx)
	return nil
}

// RevokeAccessToken adds an access token's JTI to the persisted and in-memory revocation deny-list until it expires.
func (s *Service) RevokeAccessToken(token string) error {
	jti, exp, ok := s.parseAccessJTI(token)
	if !ok || !exp.After(time.Now()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.revokeJTI(ctx, jti, exp)
}

// PruneExpiredJTIs removes expired entries from both the in-memory map and SQLite revoked_jtis table.
func (s *Service) PruneExpiredJTIs(ctx context.Context) error {
	now := time.Now()
	s.revokedMu.Lock()
	for k, v := range s.revokedJTIs {
		if !v.After(now) {
			delete(s.revokedJTIs, k)
		}
	}
	s.lastJTIPrune = now
	s.revokedMu.Unlock()
	if s.st == nil || s.st.WQ == nil {
		return nil
	}
	return s.st.WQ.DeleteExpiredRevokedJTIs(ctx, now.UnixMilli())
}

func (s *Service) parseAccessJTI(token string) (string, time.Time, bool) {
	if token == "" {
		return "", time.Time{}, false
	}
	parsed, err := jwt.Parse(token, func(t *jwt.Token) (any, error) { return s.secret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("bookroom"), jwt.WithExpirationRequired())
	if err != nil {
		return "", time.Time{}, false
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return "", time.Time{}, false
	}
	jti, _ := claims["jti"].(string)
	exp, err := parsed.Claims.GetExpirationTime()
	if err != nil || exp == nil || jti == "" {
		return "", time.Time{}, false
	}
	return jti, exp.Time, true
}

func (s *Service) revokeJTI(ctx context.Context, jti string, exp time.Time) error {
	if jti == "" || !exp.After(time.Now()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var writeErr error
	if s.st != nil && s.st.WQ != nil {
		if err := s.st.WQ.InsertRevokedJTI(ctx, db.InsertRevokedJTIParams{
			Jti: jti, ExpiresAt: exp.UnixMilli(),
		}); err != nil {
			writeErr = fmt.Errorf("auth: persist revoked jti: %w", err)
		}
	}
	// Keep local revocation effective even if SQLite persistence failed.
	s.cacheRevokedJTI(jti, exp)
	s.maybePruneExpiredJTIs(ctx)
	return writeErr
}

func (s *Service) cacheRevokedJTI(jti string, exp time.Time) {
	now := time.Now()
	if jti == "" || !exp.After(now) {
		return
	}
	s.revokedMu.Lock()
	defer s.revokedMu.Unlock()
	if len(s.revokedJTIs) >= maxInMemRevokedJTIs {
		for k, v := range s.revokedJTIs {
			if !v.After(now) {
				delete(s.revokedJTIs, k)
			}
		}
	}
	if _, exists := s.revokedJTIs[jti]; !exists && len(s.revokedJTIs) >= maxInMemRevokedJTIs {
		// Evict one entry so memory stays bounded; mark overflow so misses consult SQLite.
		for k := range s.revokedJTIs {
			delete(s.revokedJTIs, k)
			break
		}
		s.revokedOverflow = true
	}
	s.revokedJTIs[jti] = exp
}

func (s *Service) maybePruneExpiredJTIs(ctx context.Context) {
	now := time.Now()
	s.revokedMu.Lock()
	due := now.Sub(s.lastJTIPrune) >= jtiPruneInterval
	if due {
		for k, v := range s.revokedJTIs {
			if !v.After(now) {
				delete(s.revokedJTIs, k)
			}
		}
		s.lastJTIPrune = now
	}
	s.revokedMu.Unlock()
	if due && s.st != nil && s.st.WQ != nil {
		_ = s.st.WQ.DeleteExpiredRevokedJTIs(ctx, now.UnixMilli())
	}
}

func (s *Service) isJTIRevoked(ctx context.Context, jti string) bool {
	if jti == "" {
		return false
	}
	now := time.Now()
	s.revokedMu.Lock()
	exp, ok := s.revokedJTIs[jti]
	if ok {
		if !exp.After(now) {
			delete(s.revokedJTIs, jti)
			s.revokedMu.Unlock()
			return false
		}
		s.revokedMu.Unlock()
		return true
	}
	overflow := s.revokedOverflow
	s.revokedMu.Unlock()
	if !overflow || s.st == nil || s.st.Q == nil {
		return false
	}
	expMs, err := s.st.Q.GetRevokedJTI(ctx, jti)
	if err != nil {
		if store.IsNotFound(err) {
			return false
		}
		// Fail closed when overflow misses cannot be verified against SQLite.
		return true
	}
	if expMs <= now.UnixMilli() {
		return false
	}
	s.cacheRevokedJTI(jti, time.UnixMilli(expMs))
	return true
}

// RevokeAll revokes every refresh token and bumps token_version so all active access tokens fail immediately.
func (s *Service) RevokeAll(ctx context.Context, userID string) error {
	return s.st.Tx(ctx, func(q *db.Queries) error {
		if err := q.DeleteUserRefreshTokens(ctx, userID); err != nil {
			return err
		}
		_, err := q.BumpUserTokenVersion(ctx, db.BumpUserTokenVersionParams{UpdatedAt: time.Now().UnixMilli(), ID: userID})
		return err
	})
}

func (s *Service) issue(ctx context.Context, q *db.Queries, u User) (Tokens, error) {
	now := time.Now()
	exp := now.Add(s.accessTTL)
	tv := u.TokenVersion
	if tv <= 0 {
		tv = 1
	}
	jti := uuid.NewString()
	claims := jwt.MapClaims{
		"iss": "bookroom", "sub": u.ID, "aud": "authenticated", "role": "authenticated",
		"iat": now.Unix(), "exp": exp.Unix(), "jti": jti, "tv": tv, "adm": u.IsAdmin, "name": u.Username,
	}
	if u.Email != "" {
		claims["email"] = u.Email
	}
	access, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.secret)
	if err != nil {
		return Tokens{}, err
	}
	refresh := randomToken(32)
	if err := q.InsertRefreshTokenWithJTI(ctx, db.InsertRefreshTokenWithJTIParams{
		TokenHash: hashToken(refresh), UserID: u.ID,
		ExpiresAt: now.Add(s.refreshTTL).UnixMilli(), CreatedAt: now.UnixMilli(),
		AccessJti: jti, AccessExpiresAt: exp.UnixMilli(),
	}); err != nil {
		return Tokens{}, err
	}
	return Tokens{Access: access, Refresh: refresh, ExpiresAt: exp.UTC(), ExpiresIn: int(s.accessTTL.Seconds()), User: u}, nil
}

// VerifyAccess validates an access token, checks revocation/token_version, and returns the current account.
func (s *Service) VerifyAccess(ctx context.Context, token string) (User, error) {
	parsed, err := jwt.Parse(token, func(t *jwt.Token) (any, error) { return s.secret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("bookroom"), jwt.WithExpirationRequired())
	if err != nil {
		return User{}, apperr.Unauthorized("invalid or expired access token")
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return User{}, apperr.Unauthorized("invalid access token claims")
	}
	jti, _ := claims["jti"].(string)
	if jti == "" || s.isJTIRevoked(ctx, jti) {
		return User{}, apperr.Unauthorized("access token has been revoked")
	}
	tvFloat, ok := claims["tv"].(float64)
	if !ok {
		return User{}, apperr.Unauthorized("access token missing version")
	}
	sub, err := parsed.Claims.GetSubject()
	if err != nil || sub == "" {
		return User{}, apperr.Unauthorized("token has no subject")
	}
	u, err := s.User(ctx, sub)
	if err != nil {
		return User{}, apperr.Unauthorized("user no longer exists")
	}
	if int64(tvFloat) != u.TokenVersion {
		return User{}, apperr.Unauthorized("access token has been revoked")
	}
	return u, nil
}

// ChangePassword verifies the current password, sets a new one and revokes refresh tokens.
func (s *Service) ChangePassword(ctx context.Context, userID, current, next string) error {
	u, err := s.User(ctx, userID)
	if err != nil {
		return err
	}
	if _, err := s.Authenticate(ctx, u.Username, current); err != nil {
		return apperr.BadRequest("current password is wrong")
	}
	return s.SetPassword(ctx, userID, next)
}

// SetPassword replaces a password without checking the old one (admin reset).
func (s *Service) SetPassword(ctx context.Context, userID, password string) error {
	if len(password) < 8 {
		return apperr.BadRequest("password must be at least 8 characters")
	}
	hash, err := s.createArgon2Hash(ctx, password)
	if err != nil {
		return err
	}
	err = s.st.Tx(ctx, func(q *db.Queries) error {
		n, err := q.SetUserPasswordAndBumpTokenVersion(ctx, db.SetUserPasswordAndBumpTokenVersionParams{PasswordHash: hash, UpdatedAt: time.Now().UnixMilli(), ID: userID})
		if err != nil {
			return err
		}
		if n == 0 {
			return apperr.NotFound("no such user")
		}
		return q.DeleteUserRefreshTokens(ctx, userID)
	})
	if err == nil {
		s.clearBasicCache()
	}
	return err
}

// CreateDevice issues a device key. The key is returned once; only sha256(md5hex(key)) is stored.
func (s *Service) CreateDevice(ctx context.Context, userID, name string) (Device, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Device{}, "", apperr.BadRequest("device name is required")
	}
	key := newDeviceKey()
	now := time.Now()
	d := Device{ID: uuid.NewString(), Name: name, CreatedAt: now.UTC()}
	err := s.st.WQ.CreateDevice(ctx, db.CreateDeviceParams{
		ID: d.ID, UserID: userID, Name: name, KeyHash: DeviceKeyHash(MD5Hex(key)), CreatedAt: now.UnixMilli(),
	})
	return d, key, err
}

// ListDevices returns a user's devices.
func (s *Service) ListDevices(ctx context.Context, userID string) ([]Device, error) {
	rows, err := s.st.Q.ListDevices(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]Device, len(rows))
	for i, r := range rows {
		out[i] = Device{ID: r.ID, Name: r.Name, CreatedAt: time.UnixMilli(r.CreatedAt).UTC()}
		if r.LastUsedAt != nil {
			out[i].LastUsedAt = new(time.UnixMilli(*r.LastUsedAt).UTC())
		}
	}
	return out, nil
}

// DeleteDevice revokes a key.
func (s *Service) DeleteDevice(ctx context.Context, userID, id string) error {
	n, err := s.st.WQ.DeleteDevice(ctx, db.DeleteDeviceParams{ID: id, UserID: userID})
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.NotFound("no such device")
	}
	s.clearBasicCache()
	s.touchMu.Lock()
	delete(s.lastTouched, id)
	s.touchMu.Unlock()
	return nil
}

// UserByDeviceKeyMD5 resolves the x-auth-key a KOSync client sends (lowercase hex MD5 of the key).
func (s *Service) UserByDeviceKeyMD5(ctx context.Context, keyMD5 string) (User, error) {
	row, err := s.st.Q.GetDeviceUser(ctx, DeviceKeyHash(strings.ToLower(strings.TrimSpace(keyMD5))))
	if store.IsNotFound(err) {
		return User{}, apperr.Unauthorized("unknown device key")
	}
	if err != nil {
		return User{}, err
	}
	// Last-use bookkeeping must not slow the sync path or fail it; throttle writes per device.
	s.touchDevice(row.DeviceID)
	return toUser(row.ID, row.Username, row.Email, row.IsAdmin, row.CreatedAt, row.TokenVersion), nil
}

func (s *Service) touchDevice(id string) {
	now := time.Now()
	s.touchMu.Lock()
	if s.touchClosed {
		s.touchMu.Unlock()
		return
	}
	if last, ok := s.lastTouched[id]; ok && now.Sub(last) < deviceTouchInterval {
		s.touchMu.Unlock()
		return
	}
	if len(s.lastTouched) > 4096 {
		clear(s.lastTouched)
	}
	s.lastTouched[id] = now
	s.touchWG.Add(1)
	s.touchMu.Unlock()
	go func() {
		defer s.touchWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.st.WQ.TouchDevice(ctx, db.TouchDeviceParams{LastUsedAt: new(now.UnixMilli()), ID: id})
	}()
}

// Basic authenticates HTTP Basic credentials (OPDS): the password may be a device key or the account
// password. Successful password checks are cached briefly because Argon2id is deliberately slow and OPDS
// clients authenticate every cover request.
func (s *Service) Basic(ctx context.Context, username, password string) (User, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return User{}, apperr.Unauthorized("credentials required")
	}
	if row, err := s.st.Q.GetDeviceUser(ctx, DeviceKeyHash(MD5Hex(password))); err == nil && strings.EqualFold(username, row.Username) {
		s.touchDevice(row.DeviceID)
		return toUser(row.ID, row.Username, row.Email, row.IsAdmin, row.CreatedAt, row.TokenVersion), nil
	}
	key := sha256.Sum256([]byte(username + "\x00" + password))
	s.basicMu.Lock()
	e, ok := s.basicCache[key]
	s.basicMu.Unlock()
	if ok && time.Now().Before(e.expires) {
		return s.User(ctx, e.userID)
	}
	u, err := s.Authenticate(ctx, username, password)
	if err != nil {
		return User{}, err
	}
	s.basicMu.Lock()
	if len(s.basicCache) > 1024 {
		clear(s.basicCache)
	}
	s.basicCache[key] = basicEntry{userID: u.ID, expires: time.Now().Add(basicCacheTTL)}
	s.basicMu.Unlock()
	return u, nil
}

func (s *Service) clearBasicCache() {
	s.basicMu.Lock()
	clear(s.basicCache)
	s.basicMu.Unlock()
}

// MD5Hex is lowercase hex MD5, the form KOSync clients send passwords in.
func MD5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// DeviceKeyHash is what the devices table stores for a key given as its MD5 hex.
func DeviceKeyHash(keyMD5 string) string {
	sum := sha256.Sum256([]byte(keyMD5))
	return hex.EncodeToString(sum[:])
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Errorf("auth: crypto/rand: %w", err))
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Device keys are typed on e-ink keyboards: 28 characters from an unambiguous lowercase alphabet in groups
// of four (~138.7 bits of entropy).
const (
	keyAlphabet    = "23456789abcdefghjkmnpqrstuvwxyz"
	deviceKeyChars = 28
)

func newDeviceKey() string {
	// Rejection-sample bytes < 248 (8 * 31) so every character of the 31-char alphabet is uniform.
	const maxUniform = byte(256 - 256%len(keyAlphabet))
	var sb strings.Builder
	buf := make([]byte, 64)
	written := 0
	for written < deviceKeyChars {
		if _, err := rand.Read(buf); err != nil {
			panic(fmt.Errorf("auth: crypto/rand: %w", err))
		}
		for _, c := range buf {
			if c >= maxUniform {
				continue
			}
			if written > 0 && written%4 == 0 {
				sb.WriteByte('-')
			}
			sb.WriteByte(keyAlphabet[int(c)%len(keyAlphabet)])
			written++
			if written == deviceKeyChars {
				break
			}
		}
	}
	return sb.String()
}
