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
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	// UpdatedAt moves on password change / RevokeAll; the HTTP layer uses it to retire signed
	// storage URLs issued before the last credential change (F-48).
	UpdatedAt time.Time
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
	// basicEpoch is bumped on every invalidation. A cache load captures it before querying SQLite
	// and refuses to insert if it changed, so a concurrent revocation cannot be overwritten by a
	// stale in-flight snapshot.
	basicEpoch atomic.Uint64

	// userCache backs VerifyAccess so the hot path does not hit SQLite per request (F-53). Entries
	// are dropped on password change, RevokeAll and account deletion, so revocation stays immediate
	// within this process; the short TTL bounds staleness from any other writer.
	userMu    sync.Mutex
	userCache map[string]cachedUser
	userEpoch atomic.Uint64

	// refreshTombstones remembers consumed refresh-token hashes so presenting one again is treated
	// as token theft and revokes the whole session family (F-48). When refreshGrace > 0, a just-
	// rotated token may be replayed idempotently within the grace window until its successor is
	// used, logged out, revoked, or expired. In-memory only until the store schema grows a
	// family/tombstone table.
	refreshGrace      time.Duration
	refreshMu         sync.Mutex
	refreshTombstones map[string]refreshTombstone
	graceBySuccessor  map[string]string // successor refresh hash -> predecessor tombstone hash
	refreshFamilies   map[string]*refreshFamily
	tokenFamily       map[string]string // refresh hash -> family ID
	// refreshing claims a refresh-token hash while its rotation transaction is in flight, so two
	// concurrent presentations of the same token cannot both rotate it and slip past reuse
	// detection before the tombstone is recorded. refreshWait lets waiters block until the
	// in-flight rotation commits its tombstone.
	refreshing  map[string]bool
	refreshWait map[string]chan struct{}

	argonWaiting atomic.Int32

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
	user    User
	expires time.Time
}

type cachedUser struct {
	user    User
	expires time.Time
}

type refreshGraceEntry struct {
	successorHash string
	accessJTI     string
	tokens        Tokens
	until         time.Time
}

type refreshTombstone struct {
	userID   string
	familyID string
	expires  time.Time
	grace    *refreshGraceEntry
}

// refreshFamily is one login chain: every rotation inherits it, so reuse of a consumed token
// revokes exactly that chain (its refresh tokens and access JTIs), not the account's other
// sessions or device keys.
type refreshFamily struct {
	userID  string
	hashes  map[string]bool
	jtis    map[string]time.Time
	expires time.Time
}

const (
	basicCacheTTL        = 5 * time.Minute
	userCacheTTL         = 5 * time.Second
	maxCachedUsers       = 1024
	deviceTouchInterval  = time.Minute
	maxInMemRevokedJTIs  = 2048
	jtiPruneInterval     = 10 * time.Minute
	maxRefreshTombstones = 16384
	// Argon2 admission (F-31/F-48): at most this many callers may queue for a hashing slot and
	// none waits longer than argon2MaxWait; excess load gets a retryable 429 instead of piling
	// up goroutines holding decoded request bodies.
	argon2MaxWaiters = 32
	argon2MaxWait    = 5 * time.Second
)

// New builds the service, loading persisted unexpired JTIs into memory. onCreate may be nil.
func New(st *store.Store, secret string, accessTTL, refreshTTL time.Duration, onCreate UserHook) *Service {
	now := time.Now()
	s := &Service{
		st: st, secret: []byte(secret), accessTTL: accessTTL, refreshTTL: refreshTTL, onCreate: onCreate,
		basicCache: map[[32]byte]basicEntry{}, userCache: map[string]cachedUser{},
		refreshTombstones: map[string]refreshTombstone{},
		graceBySuccessor:  map[string]string{},
		refreshFamilies:   map[string]*refreshFamily{},
		tokenFamily:       map[string]string{},
		refreshing:        map[string]bool{},
		refreshWait:       map[string]chan struct{}{},
		revokedJTIs:       map[string]time.Time{}, lastJTIPrune: now,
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

// SetRefreshGrace configures a short idempotent replay window for recently rotated refresh
// tokens. Within this window, retrying the just-consumed token returns the already-minted
// successor pair instead of revoking the family, provided the successor has not been rotated,
// logged out, revoked, or expired. A zero duration disables the grace window (strict single-use).
func (s *Service) SetRefreshGrace(d time.Duration) {
	if d < 0 {
		d = 0
	}
	s.refreshMu.Lock()
	s.refreshGrace = d
	s.refreshMu.Unlock()
}

// Close stops scheduling asynchronous device-touch writes and waits for any in-flight ones to finish.
func (s *Service) Close() {
	s.touchMu.Lock()
	s.touchClosed = true
	s.touchMu.Unlock()
	s.touchWG.Wait()
}

func toUser(id, username string, email *string, admin int64, created int64, tokenVersion int64) User {
	u := User{ID: id, Username: username, IsAdmin: admin != 0, TokenVersion: tokenVersion, CreatedAt: time.UnixMilli(created).UTC(), UpdatedAt: time.UnixMilli(created).UTC()}
	if email != nil {
		u.Email = *email
	}
	return u
}

func fromRow(r db.User) User {
	u := toUser(r.ID, r.Username, r.Email, r.IsAdmin, r.CreatedAt, r.TokenVersion)
	u.UpdatedAt = time.UnixMilli(r.UpdatedAt).UTC()
	return u
}

// CreateUser adds an account. Usernames are case-insensitive and may not contain ':' or whitespace (KOSync
// and HTTP Basic both reserve ':').
func (s *Service) CreateUser(ctx context.Context, username, password, email string, admin bool) (User, error) {
	username = strings.TrimSpace(username)
	if len(username) > 256 || len(password) > 1024 || len(email) > 320 {
		return User{}, apperr.BadRequest("username, password or email too long")
	}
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
		if !strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n") {
			return User{}, apperr.BadRequest("email is invalid")
		}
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

// UserCached loads an account using the short-TTL epoch-guarded user cache backed by VerifyAccess.
// Password changes, RevokeAll and account deletion invalidate cached entries immediately.
func (s *Service) UserCached(ctx context.Context, id string) (User, error) {
	if u, ok := s.cachedUser(id); ok {
		return u, nil
	}
	epoch := s.userEpoch.Load()
	u, err := s.User(ctx, id)
	if err != nil {
		return User{}, err
	}
	s.storeCachedUserIfEpoch(u, epoch)
	return u, nil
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
	s.dropCachedUser(id)
	s.clearGraceForUser(id)
	return nil
}

// Authenticate checks a login (username or email) and password.
func (s *Service) Authenticate(ctx context.Context, login, password string) (User, error) {
	if len(login) > 256 || len(password) > 1024 {
		return User{}, apperr.Unauthorized("invalid username or password")
	}
	r, err := s.st.Q.GetUserByLogin(ctx, strings.TrimSpace(login))
	if store.IsNotFound(err) {
		// Spend comparable time under the shared semaphore so response timing does not reveal which usernames exist.
		if _, cerr := s.compareArgon2Hash(ctx, password, dummyHash()); cerr != nil {
			if ae, ok := apperr.As(cerr); ok && ae.Status == http.StatusTooManyRequests {
				return User{}, cerr
			}
			if ctx.Err() != nil {
				return User{}, cerr
			}
		}
		return User{}, apperr.Unauthorized("invalid username or password")
	}
	if err != nil {
		return User{}, err
	}
	ok, err := s.compareArgon2Hash(ctx, password, r.PasswordHash)
	if err != nil {
		if ae, ok := apperr.As(err); ok && ae.Status == http.StatusTooManyRequests {
			return User{}, err
		}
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

func argon2BusyError() error {
	ae := apperr.New(http.StatusTooManyRequests, "rate-limited", "too many authentication attempts; retry shortly")
	ae.Header = http.Header{"Retry-After": {strconv.Itoa(2)}}
	return ae
}

func (s *Service) acquireArgon2(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.argonSem == nil {
		return nil
	}
	// Fast path: a free slot never counts as waiting.
	select {
	case s.argonSem <- struct{}{}:
		return nil
	default:
	}
	if s.argonWaiting.Add(1) > argon2MaxWaiters {
		s.argonWaiting.Add(-1)
		return argon2BusyError()
	}
	defer s.argonWaiting.Add(-1)
	timer := time.NewTimer(argon2MaxWait)
	defer timer.Stop()
	select {
	case s.argonSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return argon2BusyError()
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

// dummyHash is computed lazily so commands that never authenticate (version, backup) do not pay
// an Argon2 hash at package init (F-31).
var dummyHash = sync.OnceValue(func() string {
	h, _ := argon2id.CreateHash("bookroom-timing-equalizer", argon2id.DefaultParams)
	return h
})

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
		out, err = s.issue(ctx, q, fromRow(ur), uuid.NewString(), time.Now())
		return err
	})
	return out, err
}

// Refresh consumes a refresh token and issues a new pair. Presenting an already-consumed token
// again is treated as theft: that login chain (its refresh tokens and access JTIs) is revoked
// before answering 401 (F-48). Other sessions and device keys are untouched.
func (s *Service) Refresh(ctx context.Context, refresh string) (Tokens, error) {
	if len(refresh) > 1024 {
		return Tokens{}, apperr.Unauthorized("refresh token is invalid or already used")
	}
	hash := hashToken(refresh)
	// Serialize rotations of the same token hash: a second concurrent presentation waits for the
	// in-flight rotation to commit its tombstone, then retries and hits reuse detection instead of
	// racing past it.
	releaseClaim, err := s.claimRefresh(ctx, hash)
	if err != nil {
		return Tokens{}, err
	}
	defer releaseClaim()
	if familyID, userID, grace, reused := s.lookupRefreshTombstone(hash); reused {
		if grace != nil {
			tok, ok, rotatedReuse, gerr := s.verifyGraceReplay(ctx, hash, userID, grace)
			if gerr != nil {
				return Tokens{}, gerr
			}
			if ok {
				return tok, nil
			}
			if rotatedReuse {
				_ = s.revokeRefreshFamily(context.WithoutCancel(ctx), familyID)
				return Tokens{}, apperr.Unauthorized("refresh token reuse detected; session revoked")
			}
			return Tokens{}, apperr.Unauthorized("refresh token is invalid or already used")
		}
		_ = s.revokeRefreshFamily(context.WithoutCancel(ctx), familyID)
		return Tokens{}, apperr.Unauthorized("refresh token reuse detected; session revoked")
	}
	familyID := s.familyOf(hash)
	if familyID == "" {
		familyID = uuid.NewString() // token issued before this process started: start its chain here
	}
	var out Tokens
	expired := false
	var consumedUser string
	var consumedExpiry time.Time
	err = s.st.Tx(ctx, func(q *db.Queries) error {
		row, err := q.TakeRefreshToken(ctx, hash)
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
		consumedUser = row.UserID
		consumedExpiry = time.UnixMilli(row.ExpiresAt)
		out, err = s.issue(ctx, q, fromRow(ur), familyID, time.Time{})
		return err
	})
	if err != nil {
		// A concurrent rotation may have consumed the token first and recorded its tombstone
		// while this transaction waited; honor grace if active, otherwise treat as reuse.
		if famID, userID, grace, reused := s.lookupRefreshTombstone(hash); reused {
			if grace != nil {
				if tok, ok, rotatedReuse, gerr := s.verifyGraceReplay(ctx, hash, userID, grace); gerr == nil && ok {
					return tok, nil
				} else if gerr == nil && !rotatedReuse {
					return Tokens{}, apperr.Unauthorized("refresh token is invalid or already used")
				}
			}
			_ = s.revokeRefreshFamily(context.WithoutCancel(ctx), famID)
			return Tokens{}, apperr.Unauthorized("refresh token reuse detected; session revoked")
		}
		return Tokens{}, err
	}
	if expired {
		return Tokens{}, apperr.Unauthorized("refresh token expired")
	}
	s.recordRefreshRotation(hash, hashToken(out.Refresh), consumedUser, familyID, consumedExpiry, out)
	return out, nil
}

// claimRefresh marks hash as being rotated in this process. A concurrent presentation of the
// same token waits for the in-flight rotation to finish (so it observes the recorded tombstone
// and trips reuse detection) instead of proceeding past the pre-tombstone state.
func (s *Service) claimRefresh(ctx context.Context, hash string) (func(), error) {
	for {
		s.refreshMu.Lock()
		if s.refreshing == nil {
			s.refreshing = map[string]bool{}
			if s.refreshWait == nil {
				s.refreshWait = map[string]chan struct{}{}
			}
		}
		if !s.refreshing[hash] {
			s.refreshing[hash] = true
			s.refreshMu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					s.refreshMu.Lock()
					delete(s.refreshing, hash)
					if ch, ok := s.refreshWait[hash]; ok {
						delete(s.refreshWait, hash)
						close(ch)
					}
					s.refreshMu.Unlock()
				})
			}, nil
		}
		ch := s.refreshWait[hash]
		if ch == nil {
			ch = make(chan struct{})
			if s.refreshWait == nil {
				s.refreshWait = map[string]chan struct{}{}
			}
			s.refreshWait[hash] = ch
		}
		s.refreshMu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *Service) familyOf(hash string) string {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	return s.tokenFamily[hash]
}

// revokeRefreshFamily deletes every refresh token in the chain and revokes its access JTIs.
// The in-memory family tracking is only dropped after the SQLite transaction succeeds, so a
// canceled client context or transient DB error does not lose the chain while tokens stay live.
func (s *Service) revokeRefreshFamily(ctx context.Context, familyID string) error {
	if familyID == "" {
		return nil
	}
	s.refreshMu.Lock()
	fam := s.refreshFamilies[familyID]
	var hashes []string
	jtis := map[string]time.Time{}
	if fam != nil {
		for h := range fam.hashes {
			hashes = append(hashes, h)
		}
		for j, exp := range fam.jtis {
			jtis[j] = exp
		}
	}
	s.refreshMu.Unlock()
	if fam == nil {
		return nil
	}
	now := time.Now()
	txCtx := context.WithoutCancel(ctx)
	err := s.st.Tx(txCtx, func(q *db.Queries) error {
		for _, h := range hashes {
			if _, err := q.TakeRefreshToken(txCtx, h); err != nil && !store.IsNotFound(err) {
				return err
			}
		}
		for j, exp := range jtis {
			if exp.After(now) {
				if err := q.InsertRevokedJTI(txCtx, db.InsertRevokedJTIParams{
					Jti: j, ExpiresAt: exp.UnixMilli(),
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		// Keep the family registered for a later retry; revocation still applies at the DB next time.
		return err
	}
	for j, exp := range jtis {
		s.cacheRevokedJTI(j, exp)
	}
	s.refreshMu.Lock()
	if s.refreshFamilies[familyID] == fam {
		delete(s.refreshFamilies, familyID)
	}
	for h := range fam.hashes {
		delete(s.tokenFamily, h)
		s.clearGraceBySuccessorLocked(h)
	}
	s.clearGraceForFamilyLocked(familyID)
	s.refreshMu.Unlock()
	return nil
}

func (s *Service) clearTombstoneGraceLocked(t *refreshTombstone) {
	if t.grace == nil {
		return
	}
	if s.graceBySuccessor != nil {
		delete(s.graceBySuccessor, t.grace.successorHash)
	}
	t.grace = nil
}

func (s *Service) clearGraceBySuccessorLocked(successorHash string) {
	if successorHash == "" || s.graceBySuccessor == nil {
		return
	}
	predHash, ok := s.graceBySuccessor[successorHash]
	if !ok {
		return
	}
	delete(s.graceBySuccessor, successorHash)
	if t, exists := s.refreshTombstones[predHash]; exists && t.grace != nil && t.grace.successorHash == successorHash {
		t.grace = nil
		s.refreshTombstones[predHash] = t
	}
}

func (s *Service) clearGraceForHash(hash string) {
	s.refreshMu.Lock()
	if t, ok := s.refreshTombstones[hash]; ok && t.grace != nil {
		s.clearTombstoneGraceLocked(&t)
		s.refreshTombstones[hash] = t
	}
	s.refreshMu.Unlock()
}

func (s *Service) clearGraceForFamilyLocked(familyID string) {
	if familyID == "" {
		return
	}
	for k, t := range s.refreshTombstones {
		if t.familyID == familyID && t.grace != nil {
			s.clearTombstoneGraceLocked(&t)
			s.refreshTombstones[k] = t
		}
	}
}

func (s *Service) clearGraceForUser(userID string) {
	if userID == "" {
		return
	}
	s.refreshMu.Lock()
	for k, t := range s.refreshTombstones {
		if t.userID == userID && t.grace != nil {
			s.clearTombstoneGraceLocked(&t)
			s.refreshTombstones[k] = t
		}
	}
	s.refreshMu.Unlock()
}

func (s *Service) clearGraceForUserJTIs(userID string, jtis map[string]bool) {
	if len(jtis) == 0 {
		return
	}
	s.refreshMu.Lock()
	for k, t := range s.refreshTombstones {
		if t.grace == nil {
			continue
		}
		if (userID == "" || t.userID == userID) && jtis[t.grace.accessJTI] {
			s.clearTombstoneGraceLocked(&t)
			s.refreshTombstones[k] = t
		}
	}
	s.refreshMu.Unlock()
}

func (s *Service) clearGraceForUserExceptJTI(userID, keepJTI string) {
	if userID == "" {
		return
	}
	s.refreshMu.Lock()
	for k, t := range s.refreshTombstones {
		if t.userID == userID && t.grace != nil && t.grace.accessJTI != keepJTI {
			s.clearTombstoneGraceLocked(&t)
			s.refreshTombstones[k] = t
		}
	}
	s.refreshMu.Unlock()
}

func (s *Service) hasLiveTombstone(hash string) bool {
	now := time.Now()
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	t, ok := s.refreshTombstones[hash]
	return ok && t.expires.After(now)
}

func (s *Service) lookupRefreshTombstone(hash string) (familyID, userID string, grace *refreshGraceEntry, reused bool) {
	now := time.Now()
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	t, ok := s.refreshTombstones[hash]
	if !ok {
		return "", "", nil, false
	}
	if !t.expires.After(now) {
		s.clearTombstoneGraceLocked(&t)
		delete(s.refreshTombstones, hash)
		return "", "", nil, false
	}
	if t.grace != nil {
		if t.grace.until.After(now) && t.grace.tokens.ExpiresAt.After(now) && !s.refreshing[t.grace.successorHash] {
			cp := *t.grace
			return t.familyID, t.userID, &cp, true
		}
		// Grace expired or successor is already being rotated: close grace and treat as reuse.
		s.clearTombstoneGraceLocked(&t)
		s.refreshTombstones[hash] = t
	}
	return t.familyID, t.userID, nil, true
}

// verifyGraceReplay checks SQLite and revocation state before returning cached successor tokens.
// It returns ok=true only if the successor refresh token is still live, its access JTI is not
// revoked, and the user still exists at the same token_version.
func (s *Service) verifyGraceReplay(ctx context.Context, predHash, userID string, grace *refreshGraceEntry) (tok Tokens, ok bool, rotatedReuse bool, err error) {
	now := time.Now()
	if !grace.tokens.ExpiresAt.After(now) {
		s.clearGraceForHash(predHash)
		return Tokens{}, false, false, nil
	}
	row, qerr := s.st.Q.GetRefreshTokenExpiry(ctx, grace.successorHash)
	if qerr != nil {
		if store.IsNotFound(qerr) {
			s.clearGraceForHash(predHash)
			return Tokens{}, false, s.hasLiveTombstone(grace.successorHash), nil
		}
		return Tokens{}, false, false, qerr
	}
	if row.UserID != userID || row.ExpiresAt <= now.UnixMilli() {
		s.clearGraceForHash(predHash)
		return Tokens{}, false, false, nil
	}
	if (grace.accessJTI != "" && s.isJTIRevoked(ctx, grace.accessJTI)) ||
		(row.AccessJti != "" && s.isJTIRevoked(ctx, row.AccessJti)) {
		s.clearGraceForHash(predHash)
		return Tokens{}, false, false, nil
	}
	u, uerr := s.User(ctx, userID)
	if uerr != nil {
		if ae, isAE := apperr.As(uerr); isAE && ae.Status == http.StatusNotFound {
			s.clearGraceForHash(predHash)
			return Tokens{}, false, false, nil
		}
		return Tokens{}, false, false, uerr
	}
	if u.TokenVersion != grace.tokens.User.TokenVersion {
		s.clearGraceForHash(predHash)
		return Tokens{}, false, false, nil
	}
	out := grace.tokens
	out.User = u
	rem := int(time.Until(out.ExpiresAt).Seconds())
	if rem < 1 {
		rem = 1
	}
	out.ExpiresIn = rem
	return out, true, false, nil
}

func (s *Service) pruneTombstonesLocked(now time.Time) {
	if len(s.refreshTombstones) < maxRefreshTombstones {
		return
	}
	for k, t := range s.refreshTombstones {
		if !t.expires.After(now) {
			s.clearTombstoneGraceLocked(&t)
			delete(s.refreshTombstones, k)
		}
	}
	// Still full of live tombstones: drop arbitrary entries to stay bounded. Losing a
	// tombstone only loses reuse detection for that token, never grants access.
	for k, t := range s.refreshTombstones {
		if len(s.refreshTombstones) < maxRefreshTombstones {
			break
		}
		s.clearTombstoneGraceLocked(&t)
		delete(s.refreshTombstones, k)
	}
}

func (s *Service) recordRefreshTombstone(hash, userID, familyID string, expires time.Time) {
	s.recordRefreshRotation(hash, "", userID, familyID, expires, Tokens{})
}

func (s *Service) recordRefreshRotation(consumedHash, successorHash, userID, familyID string, consumedExpiry time.Time, issued Tokens) {
	if consumedHash == "" || userID == "" || !consumedExpiry.After(time.Now()) {
		return
	}
	now := time.Now()
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if s.refreshTombstones == nil {
		s.refreshTombstones = map[string]refreshTombstone{}
	}
	if s.graceBySuccessor == nil {
		s.graceBySuccessor = map[string]string{}
	}
	// Consuming consumedHash proves the client received it: immediately close the grace window
	// of whichever predecessor token minted consumedHash.
	s.clearGraceBySuccessorLocked(consumedHash)
	var grace *refreshGraceEntry
	if s.refreshGrace > 0 && successorHash != "" && issued.ExpiresAt.After(now) {
		until := now.Add(s.refreshGrace)
		if issued.ExpiresAt.Before(until) {
			until = issued.ExpiresAt
		}
		jti, _, _ := s.parseAccessJTI(issued.Access)
		grace = &refreshGraceEntry{
			successorHash: successorHash,
			accessJTI:     jti,
			tokens:        issued,
			until:         until,
		}
	}
	s.pruneTombstonesLocked(now)
	if prev, exists := s.refreshTombstones[consumedHash]; exists {
		s.clearTombstoneGraceLocked(&prev)
	}
	s.refreshTombstones[consumedHash] = refreshTombstone{
		userID:   userID,
		familyID: familyID,
		expires:  consumedExpiry,
		grace:    grace,
	}
	if grace != nil {
		s.graceBySuccessor[successorHash] = consumedHash
	}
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
	if refresh == "" && len(toRevoke) == 0 {
		return nil
	}
	var pairedJTI string
	var pairedExp time.Time
	var logoutUser string
	var logoutExpiry time.Time
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		if refresh != "" {
			row, err := q.TakeRefreshTokenForLogout(ctx, hashToken(refresh))
			if err != nil && !store.IsNotFound(err) {
				return err
			}
			if err == nil {
				logoutUser = row.UserID
				logoutExpiry = time.UnixMilli(row.ExpiresAt)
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
	revokedJTIs := map[string]bool{}
	for _, item := range toRevoke {
		s.cacheRevokedJTI(item.jti, item.exp)
		revokedJTIs[item.jti] = true
	}
	if pairedJTI != "" {
		s.cacheRevokedJTI(pairedJTI, pairedExp)
		revokedJTIs[pairedJTI] = true
	}
	if refresh != "" {
		h := hashToken(refresh)
		s.refreshMu.Lock()
		s.clearGraceBySuccessorLocked(h)
		s.refreshMu.Unlock()
		if logoutUser != "" {
			s.recordRefreshTombstone(h, logoutUser, s.familyOf(h), logoutExpiry)
		}
	}
	s.clearGraceForUserJTIs(logoutUser, revokedJTIs)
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

// deleteUserDevicesTx removes every device key of the user inside an open transaction, so a
// password change/reset or RevokeAll cannot leave a planted device key behind (F-26). It uses the
// existing ListDevices/DeleteDevice queries; a bulk-delete query is a cross-group store request.
func deleteUserDevicesTx(ctx context.Context, q *db.Queries, userID string) error {
	rows, err := q.ListDevices(ctx, userID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := q.DeleteDevice(ctx, db.DeleteDeviceParams{ID: r.ID, UserID: userID}); err != nil {
			return err
		}
	}
	return nil
}

// RevokeAll revokes every refresh token and device key and bumps token_version so all active
// access tokens fail immediately.
func (s *Service) RevokeAll(ctx context.Context, userID string) error {
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		if err := q.DeleteUserRefreshTokens(ctx, userID); err != nil {
			return err
		}
		if err := deleteUserDevicesTx(ctx, q, userID); err != nil {
			return err
		}
		_, err := q.BumpUserTokenVersion(ctx, db.BumpUserTokenVersionParams{UpdatedAt: time.Now().UnixMilli(), ID: userID})
		return err
	})
	if err == nil {
		s.clearBasicCache()
		s.dropCachedUser(userID)
		s.clearGraceForUser(userID)
	}
	return err
}

// RevokeLocalSession revokes only the caller's access token JTI and any refresh
// token paired with it, leaving other logged-in sessions and device keys intact.
func (s *Service) RevokeLocalSession(ctx context.Context, userID, accessToken string) error {
	jti, exp, ok := s.parseAccessJTI(accessToken)
	if ok && exp.After(time.Now()) {
		if err := s.revokeJTI(ctx, jti, exp); err != nil {
			return err
		}
	}
	if s.st == nil || s.st.W == nil {
		if ok && jti != "" {
			s.clearGraceForUserJTIs(userID, map[string]bool{jti: true})
		} else {
			s.clearGraceForUser(userID)
		}
		return nil
	}
	if ok && jti != "" {
		_, err := s.st.W.ExecContext(ctx,
			`DELETE FROM refresh_tokens WHERE user_id = ? AND access_jti = ?`, userID, jti)
		s.clearGraceForUserJTIs(userID, map[string]bool{jti: true})
		return err
	}
	if s.st.WQ != nil {
		err := s.st.WQ.DeleteUserRefreshTokens(ctx, userID)
		s.clearGraceForUser(userID)
		return err
	}
	return nil
}

// RevokeOtherSessions revokes all other web sessions for userID while preserving
// the caller's active session (accessToken + paired refresh token) and device keys.
func (s *Service) RevokeOtherSessions(ctx context.Context, userID, accessToken string) error {
	if s.st == nil || s.st.W == nil {
		return nil
	}
	keepJTI, _, _ := s.parseAccessJTI(accessToken)
	nowMs := time.Now().UnixMilli()
	type otherJTI struct {
		jti string
		exp time.Time
	}
	var toRevoke []otherJTI
	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`DELETE FROM refresh_tokens WHERE user_id = ? AND access_jti != ?
		 RETURNING access_jti, access_expires_at`,
		userID, keepJTI)
	if err != nil {
		return err
	}
	for rows.Next() {
		var j string
		var expMs int64
		if err := rows.Scan(&j, &expMs); err != nil {
			_ = rows.Close()
			return err
		}
		if j != "" && expMs > nowMs {
			toRevoke = append(toRevoke, otherJTI{jti: j, exp: time.UnixMilli(expMs)})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	q := db.New(tx)
	for _, item := range toRevoke {
		if err := q.InsertRevokedJTI(ctx, db.InsertRevokedJTIParams{
			Jti: item.jti, ExpiresAt: item.exp.UnixMilli(),
		}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, item := range toRevoke {
		s.cacheRevokedJTI(item.jti, item.exp)
	}
	s.clearGraceForUserExceptJTI(userID, keepJTI)
	return nil
}

// issue mints a token pair. authTime is the password-authentication time
// (zero for refresh-minted pairs): step-up checks must use it, not iat, so a
// stolen refresh token cannot mint a "recently authenticated" access token
// and create a persistent device key (audit2 B2-08).
func (s *Service) issue(ctx context.Context, q *db.Queries, u User, familyID string, authTime time.Time) (Tokens, error) {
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
	if !authTime.IsZero() {
		claims["auth_time"] = authTime.Unix()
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
	s.registerRefreshFamily(familyID, u.ID, hashToken(refresh), jti, exp, now.Add(s.refreshTTL))
	return Tokens{Access: access, Refresh: refresh, ExpiresAt: exp.UTC(), ExpiresIn: int(s.accessTTL.Seconds()), User: u}, nil
}

func (s *Service) registerRefreshFamily(familyID, userID, hash, jti string, accessExp, refreshExp time.Time) {
	if familyID == "" {
		return
	}
	now := time.Now()
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if s.refreshFamilies == nil {
		s.refreshFamilies = map[string]*refreshFamily{}
		s.tokenFamily = map[string]string{}
	}
	if len(s.refreshFamilies) >= 8192 {
		for id, fam := range s.refreshFamilies {
			if !fam.expires.After(now) {
				for h := range fam.hashes {
					delete(s.tokenFamily, h)
				}
				delete(s.refreshFamilies, id)
			}
		}
	}
	fam := s.refreshFamilies[familyID]
	if fam == nil {
		fam = &refreshFamily{userID: userID, hashes: map[string]bool{}, jtis: map[string]time.Time{}}
		s.refreshFamilies[familyID] = fam
	}
	fam.hashes[hash] = true
	fam.jtis[jti] = accessExp
	if refreshExp.After(fam.expires) {
		fam.expires = refreshExp
	}
	s.tokenFamily[hash] = familyID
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
	if u, ok := s.cachedUser(sub); ok {
		if int64(tvFloat) != u.TokenVersion {
			return User{}, apperr.Unauthorized("access token has been revoked")
		}
		return u, nil
	}
	epoch := s.userEpoch.Load()
	u, err := s.User(ctx, sub)
	if err != nil {
		return User{}, apperr.Unauthorized("user no longer exists")
	}
	if int64(tvFloat) != u.TokenVersion {
		return User{}, apperr.Unauthorized("access token has been revoked")
	}
	s.storeCachedUserIfEpoch(u, epoch)
	return u, nil
}

func (s *Service) cachedUser(id string) (User, bool) {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	e, ok := s.userCache[id]
	if !ok || !time.Now().Before(e.expires) {
		if ok {
			delete(s.userCache, id)
		}
		return User{}, false
	}
	return e.user, true
}

func (s *Service) storeCachedUserIfEpoch(u User, epoch uint64) {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	if s.userEpoch.Load() != epoch {
		// An invalidation raced with this load; never resurrect a revoked snapshot.
		return
	}
	if s.userCache == nil {
		s.userCache = map[string]cachedUser{}
	}
	if len(s.userCache) >= maxCachedUsers {
		now := time.Now()
		for k, e := range s.userCache {
			if !e.expires.After(now) {
				delete(s.userCache, k)
			}
		}
		for k := range s.userCache {
			if len(s.userCache) < maxCachedUsers {
				break
			}
			delete(s.userCache, k)
		}
	}
	s.userCache[u.ID] = cachedUser{user: u, expires: time.Now().Add(userCacheTTL)}
}

func (s *Service) dropCachedUser(id string) {
	s.userMu.Lock()
	s.userEpoch.Add(1)
	delete(s.userCache, id)
	s.userMu.Unlock()
}

// AccessIssuedAt returns the auth_time (password authentication time) of a
// valid access token for step-up checks (F-26/B2-08). Refresh-minted tokens
// carry no auth_time and report false. The name is kept for callers.
func (s *Service) AccessIssuedAt(token string) (time.Time, bool) {
	parsed, err := jwt.Parse(token, func(t *jwt.Token) (any, error) { return s.secret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("bookroom"), jwt.WithExpirationRequired())
	if err != nil {
		return time.Time{}, false
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return time.Time{}, false
	}
	at, ok := claims["auth_time"].(float64)
	if !ok || at <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(at), 0), true
}

// VerifyCurrentPassword checks a password against the account, for step-up confirmation.
func (s *Service) VerifyCurrentPassword(ctx context.Context, userID, password string) error {
	u, err := s.User(ctx, userID)
	if err != nil {
		return err
	}
	if _, err := s.Authenticate(ctx, u.Username, password); err != nil {
		if ae, ok := apperr.As(err); ok && ae.Status == http.StatusTooManyRequests {
			return err
		}
		return apperr.Unauthorized("current password is wrong")
	}
	return nil
}

// ChangePassword verifies the current password, sets a new one and revokes refresh tokens.
func (s *Service) ChangePassword(ctx context.Context, userID, current, next string) error {
	if len(current) > 1024 {
		return apperr.BadRequest("password too long")
	}
	if len(next) < 8 || len(next) > 1024 {
		return apperr.BadRequest("password must be 8 to 1024 characters")
	}
	u, err := s.User(ctx, userID)
	if err != nil {
		return err
	}
	if _, err := s.Authenticate(ctx, u.Username, current); err != nil {
		if ae, ok := apperr.As(err); ok && ae.Status == http.StatusTooManyRequests {
			return err
		}
		return apperr.BadRequest("current password is wrong")
	}
	return s.SetPassword(ctx, userID, next)
}

// SetPassword replaces a password without checking the old one (admin reset).
func (s *Service) SetPassword(ctx context.Context, userID, password string) error {
	if len(password) < 8 || len(password) > 1024 {
		return apperr.BadRequest("password must be 8 to 1024 characters")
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
		if err := q.DeleteUserRefreshTokens(ctx, userID); err != nil {
			return err
		}
		return deleteUserDevicesTx(ctx, q, userID)
	})
	if err == nil {
		s.clearBasicCache()
		s.dropCachedUser(userID)
		s.clearGraceForUser(userID)
	}
	return err
}

// CreateDevice issues a device key. The key is returned once; only sha256(md5hex(key)) is stored.
func (s *Service) CreateDevice(ctx context.Context, userID, name string) (Device, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return Device{}, "", apperr.BadRequest("device name is required (max 100 characters)")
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
	u := toUser(row.ID, row.Username, row.Email, row.IsAdmin, row.CreatedAt, row.TokenVersion)
	u.UpdatedAt = time.UnixMilli(row.UpdatedAt).UTC()
	return u, nil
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
	if username == "" || password == "" || len(username) > 256 || len(password) > 1024 {
		return User{}, apperr.Unauthorized("credentials required")
	}
	// Snapshot cache first (F-53): OPDS clients authenticate every cover request, and a hit must
	// cost neither a device lookup nor a user lookup. Password change, RevokeAll, device deletion
	// and account deletion all clear this cache, so snapshots cannot outlive revocation here.
	key := sha256.Sum256([]byte(strings.ToLower(username) + "\x00" + password))
	s.basicMu.Lock()
	e, ok := s.basicCache[key]
	s.basicMu.Unlock()
	if ok && time.Now().Before(e.expires) {
		return e.user, nil
	}
	epoch := s.basicEpoch.Load()
	var u User
	if row, err := s.st.Q.GetDeviceUser(ctx, DeviceKeyHash(MD5Hex(password))); err == nil && strings.EqualFold(username, row.Username) {
		s.touchDevice(row.DeviceID)
		u = toUser(row.ID, row.Username, row.Email, row.IsAdmin, row.CreatedAt, row.TokenVersion)
		u.UpdatedAt = time.UnixMilli(row.UpdatedAt).UTC()
	} else {
		var aerr error
		u, aerr = s.Authenticate(ctx, username, password)
		if aerr != nil {
			return User{}, aerr
		}
	}
	s.basicMu.Lock()
	if s.basicEpoch.Load() != epoch {
		s.basicMu.Unlock()
		return u, nil
	}
	if len(s.basicCache) >= 1024 {
		now := time.Now()
		for k, ent := range s.basicCache {
			if !ent.expires.After(now) {
				delete(s.basicCache, k)
			}
		}
		for k := range s.basicCache {
			if len(s.basicCache) < 1024 {
				break
			}
			delete(s.basicCache, k)
		}
	}
	s.basicCache[key] = basicEntry{user: u, expires: time.Now().Add(basicCacheTTL)}
	s.basicMu.Unlock()
	return u, nil
}

func (s *Service) clearBasicCache() {
	s.basicMu.Lock()
	s.basicEpoch.Add(1)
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
