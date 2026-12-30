package readest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"bookroom/internal/auth"
	"bookroom/internal/blobstore"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// signedURLTTL is how long upload and download URLs stay valid (Readest uses 1800 s).
const signedURLTTL = 30 * time.Minute

// unlimitedQuota is reported as the storage quota; BookRoom does not meter storage.
const unlimitedQuota = int64(1) << 50

const (
	maxConcurrentUploads     = 8
	maxUserConcurrentUploads = 4
	maxTrackedPutGrants      = 65536
	staleReservationGrace    = 5 * time.Minute
	staleReservationPruneInt = 5 * time.Minute
)

// Storage implements /api/storage. Book files resolve to the shared library; every other object (fonts,
// textures, replica files) is stored per user under objects/<userID>/... in the active BlobStore.
type Storage struct {
	st                *store.Store
	lib               *library.Service
	blobs             blobstore.Store
	objDir            string
	pendingPurgeDir   string
	publicURL         string
	secret            []byte
	locks             [1024]sync.Mutex
	putMu             sync.Mutex
	usedPutGrants     map[string]time.Time
	inFlightPutGrants map[string]struct{}
	uploadSlots       chan struct{}
	uploadMu          sync.Mutex
	userUploads       map[string]int
	lastPruneMs       atomic.Int64
	sweepMu           sync.Mutex
	closed            bool
	sweepCtx          context.Context
	sweepCancel       context.CancelFunc
	sweepWg           sync.WaitGroup
}

// SetPublicURL pins signed object URLs to an explicit configured origin, ignoring request-derived baseURLs.
func (s *Storage) SetPublicURL(publicURL string) {
	s.publicURL = strings.TrimRight(strings.TrimSpace(publicURL), "/")
}

func (s *Storage) lock(userID, key string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(userID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key))
	mu := &s.locks[h.Sum32()%uint32(len(s.locks))]
	mu.Lock()
	return mu.Unlock
}

// NewStorage builds the storage service, inheriting lib's BlobStore when present.
func NewStorage(st *store.Store, lib *library.Service, dataDir, secret string) (*Storage, error) {
	var blobs blobstore.Store
	if lib != nil {
		blobs = lib.BlobStore()
	}
	if blobs == nil {
		var err error
		blobs, err = blobstore.NewLocal(dataDir)
		if err != nil {
			return nil, err
		}
	}
	sweepCtx, sweepCancel := context.WithCancel(context.Background())
	s := &Storage{
		st:                st,
		lib:               lib,
		blobs:             blobs,
		objDir:            filepath.Join(dataDir, "objects"),
		pendingPurgeDir:   filepath.Join(dataDir, "pending-purges"),
		secret:            []byte("storage:" + secret),
		usedPutGrants:     make(map[string]time.Time),
		inFlightPutGrants: make(map[string]struct{}),
		uploadSlots:       make(chan struct{}, maxConcurrentUploads),
		userUploads:       make(map[string]int),
		sweepCtx:          sweepCtx,
		sweepCancel:       sweepCancel,
	}
	if blobs.Backend() == blobstore.BackendLocal {
		if err := os.MkdirAll(s.objDir, 0o750); err != nil {
			sweepCancel()
			return nil, err
		}
	}
	// If previous runs left incomplete user purges, kick off a bounded background sweep.
	if entries, err := os.ReadDir(s.pendingPurgeDir); err == nil && len(entries) > 0 {
		s.sweepWg.Add(1)
		go func() {
			defer s.sweepWg.Done()
			ctx, cancel := context.WithTimeout(s.sweepCtx, 5*time.Minute)
			defer cancel()
			s.SweepPendingPurges(ctx)
		}()
	}
	return s, nil
}

// Close cancels any background pending-purge sweep and waits for it to exit cleanly.
func (s *Storage) Close() {
	if s == nil {
		return
	}
	s.sweepMu.Lock()
	s.closed = true
	cancel := s.sweepCancel
	s.sweepMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.sweepWg.Wait()
}

// BlobStore returns the underlying object storage backend.
func (s *Storage) BlobStore() blobstore.Store { return s.blobs }

func (s *Storage) isRemoteStorage() bool {
	return s != nil && s.blobs != nil && s.blobs.Backend() == blobstore.BackendS3
}

func (s *Storage) deleteBlobBestEffort(key string) {
	if s == nil || s.blobs == nil || key == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.blobs.Delete(ctx, key); err != nil {
		slog.Warn("readest: delete blob failed", "key", key, "err", err)
	}
}

// objectKind classifies a file name below the user prefix.
type objectKind int

const (
	kindObject objectKind = iota // per-user object
	kindBook                     // Readest/Books/<hash>/<name>.<book ext>: the library file
	kindCover                    // Readest/Books/<hash>/cover.png: the library cover
)

// classify parses `Readest/Books/<hash>/<name>.<ext>` (utils/bookFileKey.ts).
func classify(fileName string) (objectKind, string) {
	parts := strings.Split(fileName, "/")
	if len(parts) != 4 || parts[0] != "Readest" || parts[1] != "Books" || !library.IsHash(parts[2]) {
		return kindObject, ""
	}
	if parts[3] == "cover.png" {
		return kindCover, parts[2]
	}
	if _, ok := library.FormatOf(parts[3]); ok {
		return kindBook, parts[2]
	}
	return kindObject, ""
}

// SafeObjectKeyName ports isSafeObjectKeyName: no backslash, NUL, leading slash, or empty/dot segments, in
// the raw and the percent-decoded form.
func SafeObjectKeyName(name string) bool {
	if name == "" {
		return false
	}
	forms := []string{name}
	decoded, err := url.PathUnescape(name)
	if err != nil {
		return false
	}
	if decoded != name {
		forms = append(forms, decoded)
	}
	for _, f := range forms {
		if strings.ContainsAny(f, "\\\x00") || strings.HasPrefix(f, "/") {
			return false
		}
		for _, seg := range strings.Split(f, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return false
			}
		}
	}
	return true
}

const signedGetWindow = 15 * time.Minute

type grant struct {
	jwt.RegisteredClaims
	Key          string `json:"key"`
	Op           string `json:"op"` // put | get
	Size         int64  `json:"size,omitempty"`
	TokenVersion *int64 `json:"tv,omitempty"`
}

func (s *Storage) sign(userID, key, op string, size int64, ttl time.Duration, tokenVersion ...int64) (string, error) {
	now := time.Now()
	iat := now
	exp := now.Add(ttl)
	if op == "get" && ttl == signedURLTTL {
		iat = now.Truncate(signedGetWindow)
		exp = iat.Add(signedGetWindow + ttl)
	}
	g := grant{
		RegisteredClaims: jwt.RegisteredClaims{Subject: userID, IssuedAt: jwt.NewNumericDate(iat), ExpiresAt: jwt.NewNumericDate(exp)},
		Key:              key, Op: op, Size: size,
	}
	if op == "put" {
		g.ID = uuid.NewString()
	}
	if len(tokenVersion) > 0 {
		g.TokenVersion = new(tokenVersion[0])
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, g).SignedString(s.secret)
}

func (s *Storage) verify(token, op string) (*grant, error) {
	var g grant
	_, err := jwt.ParseWithClaims(token, &g, func(*jwt.Token) (any, error) { return s.secret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || g.Op != op || g.Subject == "" {
		return nil, Fail(http.StatusForbidden, "Invalid or expired signature")
	}
	if !strings.HasPrefix(g.Key, g.Subject+"/") {
		return nil, Fail(http.StatusForbidden, "Invalid or expired signature")
	}
	return &g, nil
}

func isValidHostLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

// sanitizeOrigin accepts only a clean `http(s)://host[:port]` origin (no userinfo, path, query, fragment,
// whitespace, or control chars). Invalid or empty origins fall back to "" so callers emit relative paths.
func sanitizeOrigin(raw string) string {
	if raw == "" || strings.ContainsAny(raw, "\r\n\t @?#\\,") {
		return ""
	}
	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" || strings.TrimSpace(trimmed) != trimmed {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	host := u.Hostname()
	if host == "" || len(host) > 255 {
		return ""
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return ""
		}
	} else if strings.Contains(u.Host, ":") && !strings.HasSuffix(u.Host, "]") {
		// Reject empty/trailing port like `example.com:` while allowing bracketed IPv6 `[::1]`.
		if _, _, err := net.SplitHostPort(u.Host); err == nil {
			return ""
		}
	}
	if _, err := netip.ParseAddr(host); err != nil {
		for _, label := range strings.Split(host, ".") {
			if !isValidHostLabel(label) {
				return ""
			}
		}
	}
	return u.Scheme + "://" + u.Host
}

func objectURL(baseURL, token string) string {
	origin := sanitizeOrigin(baseURL)
	if origin == "" {
		return "/api/storage/objects/" + token
	}
	return origin + "/api/storage/objects/" + token
}

func (s *Storage) objectURL(baseURL, token string) string {
	if s.publicURL != "" {
		return s.publicURL + "/api/storage/objects/" + token
	}
	return objectURL(baseURL, token)
}

// UploadURL issues a signed PUT URL.
func (s *Storage) UploadURL(ctx context.Context, user auth.User, req model.UploadUrlRequest, baseURL string) (model.UploadUrlResponse, error) {
	if !SafeObjectKeyName(req.FileName) {
		return model.UploadUrlResponse{}, Fail(http.StatusBadRequest, "Invalid fileName")
	}
	if req.FileSize <= 0 || req.FileSize > math.MaxInt64/2 {
		return model.UploadUrlResponse{}, Fail(http.StatusBadRequest, "Invalid fileSize")
	}
	if maxUpload := s.lib.MaxUpload(); maxUpload > 0 && req.FileSize > maxUpload {
		return model.UploadUrlResponse{}, Fail(http.StatusRequestEntityTooLarge, fmt.Sprintf("File exceeds %d bytes", maxUpload))
	}
	fileName := req.FileName
	if req.Temp != nil && *req.Temp || req.Media != nil && *req.Media != "" {
		fileName = "temp/" + req.FileName // share images: private here, signed download for 3 days
	}
	fileKey := user.ID + "/" + fileName
	kind, hash := classify(fileName)
	now := time.Now().UnixMilli()
	if kind == kindObject {
		s.maybePruneStaleReservations(ctx, now)
		if err := s.st.WQ.ReserveFile(ctx, db.ReserveFileParams{
			UserID: user.ID, FileKey: fileKey, BookHash: nonEmptyPtr(req.BookHash), ReplicaKind: nonEmptyPtr(req.ReplicaKind),
			ReplicaID: nonEmptyPtr(req.ReplicaId), FileSize: req.FileSize, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return model.UploadUrlResponse{}, err
		}
	} else if req.BookHash != nil && *req.BookHash != "" && *req.BookHash != hash {
		return model.UploadUrlResponse{}, Fail(http.StatusBadRequest, "bookHash does not match fileName")
	}
	token, err := s.sign(user.ID, fileKey, "put", req.FileSize, signedURLTTL, user.TokenVersion)
	if err != nil {
		return model.UploadUrlResponse{}, err
	}
	usage, err := s.st.Q.StorageUsage(ctx, user.ID)
	if err != nil {
		return model.UploadUrlResponse{}, err
	}
	res := model.UploadUrlResponse{UploadUrl: s.objectURL(baseURL, token), FileKey: &fileKey, Usage: &usage, Quota: new(unlimitedQuota)}
	if fileName != req.FileName {
		dl, err := s.sign(user.ID, fileKey, "get", 0, 72*time.Hour, user.TokenVersion)
		if err != nil {
			return res, err
		}
		res.DownloadUrl = new(s.objectURL(baseURL, dl))
	}
	return res, nil
}

func nonEmptyPtr(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}

// exactSizeReader enforces that an upload stream delivers exactly want bytes (matching the signed grant).
type exactSizeReader struct {
	r    io.Reader
	want int64
	read int64
}

func (e *exactSizeReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	e.read += int64(n)
	if e.read > e.want {
		return n, Fail(http.StatusBadRequest, "Uploaded size exceeds declared fileSize")
	}
	if err == io.EOF && e.read != e.want {
		return n, Fail(http.StatusBadRequest, "Uploaded size does not match declared fileSize")
	}
	return n, err
}

func (s *Storage) maybePruneStaleReservations(ctx context.Context, nowMs int64) {
	last := s.lastPruneMs.Load()
	if last != 0 && nowMs-last < staleReservationPruneInt.Milliseconds() {
		return
	}
	if !s.lastPruneMs.CompareAndSwap(last, nowMs) {
		return
	}
	_ = s.pruneStaleReservations(ctx, nowMs)
}

func (s *Storage) pruneStaleReservations(ctx context.Context, nowMs int64) error {
	cutoff := nowMs - (signedURLTTL + staleReservationGrace).Milliseconds()
	_, err := s.st.W.ExecContext(ctx, `DELETE FROM files WHERE stored = 0 AND updated_at < ?`, cutoff)
	return err
}

func (s *Storage) claimPutGrant(token string, g *grant) (func(succeeded bool), error) {
	grantID := g.ID
	if grantID == "" {
		sum := sha256.Sum256([]byte(token))
		grantID = hex.EncodeToString(sum[:])
	}
	now := time.Now()
	exp := now.Add(signedURLTTL)
	if g.ExpiresAt != nil && g.ExpiresAt.Time.After(now) {
		exp = g.ExpiresAt.Time
	}
	s.putMu.Lock()
	defer s.putMu.Unlock()
	if s.usedPutGrants == nil {
		s.usedPutGrants = make(map[string]time.Time)
	}
	if s.inFlightPutGrants == nil {
		s.inFlightPutGrants = make(map[string]struct{})
	}
	if existingExp, used := s.usedPutGrants[grantID]; used && now.Before(existingExp) {
		return nil, Fail(http.StatusForbidden, "Upload grant already used")
	}
	if _, active := s.inFlightPutGrants[grantID]; active {
		return nil, Fail(http.StatusForbidden, "Upload grant already in use")
	}
	if len(s.usedPutGrants) >= maxTrackedPutGrants {
		for k, e := range s.usedPutGrants {
			if !now.Before(e) {
				delete(s.usedPutGrants, k)
			}
		}
		// If still full of unexpired grants, reject to avoid forgetting consumed nonces.
		if len(s.usedPutGrants) >= maxTrackedPutGrants {
			return nil, Fail(http.StatusTooManyRequests, "Too many active upload grants")
		}
	}
	s.inFlightPutGrants[grantID] = struct{}{}
	return func(succeeded bool) {
		s.putMu.Lock()
		delete(s.inFlightPutGrants, grantID)
		if succeeded {
			s.usedPutGrants[grantID] = exp
		}
		s.putMu.Unlock()
	}, nil
}

func (s *Storage) acquireUploadSlot(userID string) (func(), error) {
	if s.uploadSlots == nil {
		return func() {}, nil
	}
	select {
	case s.uploadSlots <- struct{}{}:
	default:
		return nil, Fail(http.StatusTooManyRequests, "Too many concurrent uploads")
	}
	s.uploadMu.Lock()
	if s.userUploads == nil {
		s.userUploads = make(map[string]int)
	}
	if s.userUploads[userID] >= maxUserConcurrentUploads {
		s.uploadMu.Unlock()
		<-s.uploadSlots
		return nil, Fail(http.StatusTooManyRequests, "Too many concurrent uploads for user")
	}
	s.userUploads[userID]++
	s.uploadMu.Unlock()
	return func() {
		s.uploadMu.Lock()
		if n := s.userUploads[userID] - 1; n <= 0 {
			delete(s.userUploads, userID)
		} else {
			s.userUploads[userID] = n
		}
		s.uploadMu.Unlock()
		<-s.uploadSlots
	}, nil
}

// Put receives the bytes of a signed upload.
func (s *Storage) Put(ctx context.Context, token string, body io.Reader) (retErr error) {
	g, err := s.verify(token, "put")
	if err != nil {
		return err
	}
	maxUpload := s.lib.MaxUpload()
	if maxUpload > 0 && g.Size > maxUpload {
		return Fail(http.StatusRequestEntityTooLarge, fmt.Sprintf("File exceeds %d bytes", maxUpload))
	}
	userID, fileName, _ := strings.Cut(g.Key, "/")
	releaseSlot, err := s.acquireUploadSlot(userID)
	if err != nil {
		return err
	}
	defer releaseSlot()
	finishGrant, err := s.claimPutGrant(token, g)
	if err != nil {
		return err
	}
	defer func() { finishGrant(retErr == nil) }()
	switch kind, hash := classify(fileName); kind {
	case kindBook:
		if g.Size > 0 {
			body = &exactSizeReader{r: body, want: g.Size}
		}
		_, _, err := s.lib.IngestReader(ctx, body, path.Base(fileName), library.IngestOptions{
			AddedBy: userID, ExpectHash: hash, SkipProjection: userID,
		})
		return err
	case kindCover:
		if g.Size > 0 {
			body = &exactSizeReader{r: body, want: g.Size}
		}
		data, err := io.ReadAll(io.LimitReader(body, 10<<20+1))
		if err != nil {
			return err
		}
		if len(data) > 10<<20 {
			return Fail(http.StatusRequestEntityTooLarge, "Cover exceeds maximum size")
		}
		u, err := s.st.Q.GetUser(ctx, userID)
		if err != nil {
			if store.IsNotFound(err) {
				return Fail(http.StatusForbidden, "User not found")
			}
			return err
		}
		if u.IsAdmin != 0 {
			if ok, err := s.lib.HasBook(ctx, hash); err != nil {
				return err
			} else if ok {
				_, err := s.lib.SetCoverIfMissing(ctx, hash, data)
				return err
			}
		}
		return s.storeObject(ctx, userID, g.Key, bytes.NewReader(data), &hash)
	default:
		if g.Size > 0 {
			body = &exactSizeReader{r: body, want: g.Size}
		}
		return s.storeObject(ctx, userID, g.Key, body, nil)
	}
}

func (s *Storage) objectPath(userID, key string) string {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return filepath.Join(s.objDir, userID, h[:2], h)
}

func (s *Storage) storeObject(ctx context.Context, userID, key string, body io.Reader, bookHash *string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tmp, err := s.lib.Spool(body)
	if err != nil {
		return err
	}
	defer func() {
		if tmp != "" {
			os.Remove(tmp)
		}
	}()
	st, err := os.Stat(tmp)
	if err != nil {
		return err
	}

	unlock := s.lock(userID, key)
	defer unlock()

	if s.isRemoteStorage() {
		prev, prevErr := s.st.Q.GetFile(ctx, db.GetFileParams{UserID: userID, FileKey: key})
		if prevErr != nil && !store.IsNotFound(prevErr) {
			return prevErr
		}
		hadExisting := prevErr == nil && prev.Stored == 1
		objKey := blobstore.ObjectKey(userID, key)

		// When overwriting an existing S3 object, stream a local backup into tmpDir first so a
		// subsequent SQLite commit failure can restore the previous bytes cleanly.
		var backupTmp string
		defer func() {
			if backupTmp != "" {
				_ = os.Remove(backupTmp)
			}
		}()
		if hadExisting {
			rc, _, oerr := s.blobs.Open(ctx, objKey)
			if errors.Is(oerr, blobstore.ErrNotExist) || errors.Is(oerr, os.ErrNotExist) {
				hadExisting = false
			} else if oerr != nil {
				return oerr
			} else {
				bf, berr := os.CreateTemp(s.lib.TmpDir(), "s3bak-*")
				if berr != nil {
					_ = rc.Close()
					return berr
				}
				backupTmp = bf.Name()
				_, cerr := io.Copy(bf, rc)
				_ = rc.Close()
				if cerr != nil {
					_ = bf.Close()
					return cerr
				}
				if serr := bf.Sync(); serr != nil {
					_ = bf.Close()
					return serr
				}
				if cerr := bf.Close(); cerr != nil {
					return cerr
				}
			}
		}

		userStillExists := func() bool {
			if s.st == nil || s.st.R == nil {
				return true
			}
			uCtx, uCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer uCancel()
			var dummy int
			uerr := s.st.R.QueryRowContext(uCtx, `SELECT 1 FROM users WHERE id = ? LIMIT 1`, userID).Scan(&dummy)
			return !errors.Is(uerr, sql.ErrNoRows)
		}

		restoreOrCleanupS3 := func() {
			// If the user was concurrently deleted/purged, never restore backupTmp and
			// resurrect a deleted user's object; delete the S3 key instead.
			if hadExisting && backupTmp != "" && userStillExists() {
				restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer restoreCancel()
				if _, rerr := s.blobs.PutFromFile(restoreCtx, objKey, backupTmp, blobstore.PutOptions{
					ContentType: "application/octet-stream",
				}); rerr != nil {
					slog.Warn("readest: restore previous s3 object after rollback failed", "key", objKey, "err", rerr)
				}
				return
			}
			s.deleteBlobBestEffort(objKey)
		}

		if _, err := s.blobs.PutFromFile(ctx, objKey, tmp, blobstore.PutOptions{
			ContentType: "application/octet-stream",
		}); err != nil {
			// Unconditionally restore/clean up on any PutFromFile error because a response
			// timeout or dropped reply (even while ctx is still alive) may have already
			// committed the new bytes on the S3 server.
			restoreOrCleanupS3()
			return err
		}

		// Once S3 Put has succeeded, detach from client cancellation with a bounded timeout so a
		// client disconnect immediately after upload does not leave S3 and SQLite out of sync.
		dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer dbCancel()
		now := time.Now().UnixMilli()
		if err := s.st.Tx(dbCtx, func(q *db.Queries) error {
			if err := q.ReserveFile(dbCtx, db.ReserveFileParams{UserID: userID, FileKey: key, BookHash: bookHash,
				FileSize: st.Size(), CreatedAt: now, UpdatedAt: now}); err != nil {
				return err
			}
			return q.MarkFileStored(dbCtx, db.MarkFileStoredParams{FileSize: st.Size(), UpdatedAt: now, UserID: userID, FileKey: key})
		}); err != nil {
			restoreOrCleanupS3()
			return err
		}
		return nil
	}

	p := s.objectPath(userID, key)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	staging := p + ".part"
	if err := os.Rename(tmp, staging); err != nil {
		if cerr := copyStagingFile(tmp, staging); cerr != nil {
			return cerr
		}
		os.Remove(tmp)
	}
	tmp = ""
	backup := ""
	defer func() {
		if staging != "" {
			os.Remove(staging)
		}
		if backup != "" {
			os.Remove(backup)
		}
	}()
	// Flush the staging file before any rename/DB commit so a crash cannot leave stored=1 pointing at
	// unwritten bytes.
	if err := fsyncPath(staging); err != nil {
		return err
	}

	_, prevErr := s.st.Q.GetFile(ctx, db.GetFileParams{UserID: userID, FileKey: key})
	if prevErr != nil && !store.IsNotFound(prevErr) {
		return prevErr
	}
	hadExisting := prevErr == nil
	if hadExisting {
		backup = p + ".bak"
		_ = os.Remove(backup)
		// Preserve the existing inode via a hard link (no rename away from p!) so concurrent
		// readers never observe an ENOENT visibility gap before the single atomic Rename(staging, p).
		if err := os.Link(p, backup); err != nil {
			if os.IsNotExist(err) {
				hadExisting = false
				backup = ""
			} else if cerr := copyStagingFile(p, backup); cerr != nil {
				if os.IsNotExist(cerr) {
					hadExisting = false
					backup = ""
				} else {
					return cerr
				}
			}
		}
	}
	if err := os.Rename(staging, p); err != nil {
		return err
	}
	staging = ""
	syncDir(filepath.Dir(p))

	now := time.Now().UnixMilli()
	if err := s.st.Tx(ctx, func(q *db.Queries) error {
		if err := q.ReserveFile(ctx, db.ReserveFileParams{UserID: userID, FileKey: key, BookHash: bookHash,
			FileSize: st.Size(), CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		return q.MarkFileStored(ctx, db.MarkFileStoredParams{FileSize: st.Size(), UpdatedAt: now, UserID: userID, FileKey: key})
	}); err != nil {
		// DB commit failed: roll back the finalized disk object atomically.
		if hadExisting && backup != "" {
			_ = os.Rename(backup, p)
			backup = ""
		} else {
			_ = os.Remove(p)
		}
		return err
	}
	if backup != "" {
		os.Remove(backup)
		backup = ""
	}
	return nil
}

func fsyncPath(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

func copyStagingFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

// StorageObject resolves a signed download with cacheability metadata.
type StorageObject struct {
	File      library.File
	UserID    string
	Immutable bool
	Hash      string
}

// ResolveObject resolves the target of a signed download along with whether it is an
// immutable shared library object (book or cover) and its content hash.
func (s *Storage) ResolveObject(ctx context.Context, token string) (StorageObject, error) {
	g, err := s.verify(token, "get")
	if err != nil {
		return StorageObject{}, err
	}
	userID, fileName, _ := strings.Cut(g.Key, "/")
	if f, err := s.st.Q.GetFile(ctx, db.GetFileParams{UserID: userID, FileKey: g.Key}); err == nil && f.Stored == 1 {
		objKey := blobstore.ObjectKey(userID, g.Key)
		lf := library.File{
			BlobKey:  objKey,
			Name:     path.Base(fileName),
			MIME:     "application/octet-stream",
			Size:     f.FileSize,
			Modified: time.UnixMilli(f.UpdatedAt),
		}
		if p, ok := s.blobs.LocalPath(objKey); ok {
			lf.Path = p
		}
		return StorageObject{
			File:      lf,
			UserID:    userID,
			Immutable: false,
		}, nil
	}
	switch kind, hash := classify(fileName); kind {
	case kindBook:
		f, err := s.lib.BookFile(ctx, hash)
		if err != nil {
			return StorageObject{}, err
		}
		return StorageObject{File: f, UserID: userID, Immutable: true, Hash: hash}, nil
	case kindCover:
		f, coverHash, err := s.lib.CoverFile(ctx, hash)
		if err != nil {
			return StorageObject{}, err
		}
		etag := coverHash
		if etag == "" {
			etag = hash
		}
		return StorageObject{File: f, UserID: userID, Immutable: true, Hash: etag}, nil
	}
	return StorageObject{}, Fail(http.StatusNotFound, "File not found")
}

// Object resolves the target of a signed download.
func (s *Storage) Object(ctx context.Context, token string) (library.File, error) {
	obj, err := s.ResolveObject(ctx, token)
	return obj.File, err
}

// DownloadURLs signs downloads for the keys the user may read; others map to nil.
func (s *Storage) DownloadURLs(ctx context.Context, user auth.User, keys []string, baseURL string) (map[string]*string, error) {
	// F-40: ids/keys lists are capped (foundation contract: ids <= 5000 here).
	if len(keys) > 5000 {
		return nil, Fail(http.StatusRequestEntityTooLarge, "keys length exceeds max 5000")
	}
	out := make(map[string]*string, len(keys))
	stored := map[string]bool{}
	var own []string
	for _, k := range keys {
		out[k] = nil
		if strings.HasPrefix(k, user.ID+"/") {
			own = append(own, k)
		}
	}
	for start := 0; start < len(own); start += batch {
		rows, err := s.st.Q.StoredFilesByKeys(ctx, db.StoredFilesByKeysParams{UserID: user.ID, Keys: own[start:min(start+batch, len(own))]})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			stored[r.FileKey] = true
		}
	}
	// Batch-resolve shared library books and covers for keys absent from the per-user files table.
	needHashSet := map[string]bool{}
	var needHashes []string
	type classifiedKey struct {
		kind objectKind
		hash string
	}
	classified := make(map[string]classifiedKey, len(own))
	for _, k := range own {
		if stored[k] {
			continue
		}
		kind, hash := classify(strings.TrimPrefix(k, user.ID+"/"))
		classified[k] = classifiedKey{kind: kind, hash: hash}
		if (kind == kindBook || kind == kindCover) && !needHashSet[hash] {
			needHashSet[hash] = true
			needHashes = append(needHashes, hash)
		}
	}
	booksByHash := make(map[string]db.LibraryBook, len(needHashes))
	coverFilesByHash := make(map[string]string, len(needHashes))
	for start := 0; start < len(needHashes); start += batch {
		rows, err := s.st.Q.GetLibraryBooksWithWorkByHashes(ctx, needHashes[start:min(start+batch, len(needHashes))])
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			booksByHash[r.LibraryBook.Hash] = r.LibraryBook
			if r.Work.CoverFile != "" {
				coverFilesByHash[r.LibraryBook.Hash] = r.Work.CoverFile
			}
		}
	}
	remote := s.isRemoteStorage()
	for _, k := range own {
		var blobKey, contentType string
		ok := stored[k]
		if ok {
			blobKey = blobstore.ObjectKey(user.ID, k)
			contentType = "application/octet-stream"
		} else {
			switch ck := classified[k]; ck.kind {
			case kindBook:
				if lb, found := booksByHash[ck.hash]; found {
					ok = true
					blobKey = blobstore.BookKey(lb.Hash, lb.FileName)
					contentType = library.Format(lb.Format).MIME()
				}
			case kindCover:
				if cf, found := coverFilesByHash[ck.hash]; found {
					ok = true
					blobKey = blobstore.CoverKey(cf)
					contentType = library.CoverMIME(cf)
				}
			}
		}
		if !ok {
			continue
		}
		if remote {
			signedURL, presigned, err := s.blobs.PresignGet(ctx, blobKey, blobstore.PresignGetOptions{
				ContentType: contentType,
			})
			if err != nil {
				return nil, err
			}
			if presigned {
				out[k] = new(signedURL)
				continue
			}
		}
		token, err := s.sign(user.ID, k, "get", 0, signedURLTTL, user.TokenVersion)
		if err != nil {
			return nil, err
		}
		out[k] = new(s.objectURL(baseURL, token))
	}
	return out, nil
}

// ListParams are the query parameters of GET /api/storage/list.
type ListParams struct {
	Page, PageSize    int
	SortBy, SortOrder string
	BookHash, Search  string
}

// List lists the user's objects; filtering by bookHash also includes the library file and cover of that book.
func (s *Storage) List(ctx context.Context, user auth.User, p ListParams) (model.StorageListResponse, error) {
	if p.Page < 1 {
		p.Page = 1
	}
	if p.PageSize < 1 || p.PageSize > 1000 {
		p.PageSize = 50
	}
	// F-35: bound deep OFFSET using overflow-safe division; pages beyond the cap return an
	// empty page (total is still reported) instead of wrapping int64 or scanning arbitrarily far.
	const maxStorageOffset = 100000
	deepPage := p.Page-1 > maxStorageOffset/p.PageSize
	col := map[string]string{"created_at": "created_at", "updated_at": "updated_at", "file_size": "file_size", "file_key": "file_key"}[p.SortBy]
	if col == "" {
		col = "created_at"
	}
	dir := "DESC"
	if p.SortOrder == "asc" {
		dir = "ASC"
	}
	where := "user_id = ? AND stored = 1"
	args := []any{user.ID}
	if p.BookHash != "" {
		where += " AND book_hash = ?"
		args = append(args, p.BookHash)
	}
	if p.Search != "" {
		where += ` AND file_key LIKE ? ESCAPE '\'`
		args = append(args, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(p.Search)+"%")
	}
	var total int
	if err := s.st.R.QueryRowContext(ctx, "SELECT COUNT(*) FROM files WHERE "+where, args...).Scan(&total); err != nil {
		return model.StorageListResponse{}, err
	}
	limitArg, offsetArg := 0, 0
	if !deepPage {
		limitArg, offsetArg = p.PageSize, (p.Page-1)*p.PageSize
	}
	rows, err := s.st.R.QueryContext(ctx, fmt.Sprintf("SELECT user_id, file_key, book_hash, replica_kind, replica_id, file_size, stored, created_at, updated_at FROM files WHERE %s ORDER BY %s %s LIMIT ? OFFSET ?", where, col, dir),
		append(args, limitArg, offsetArg)...)
	if err != nil {
		return model.StorageListResponse{}, err
	}
	defer rows.Close()
	files := map[string]db.File{}
	var order []string
	for rows.Next() {
		var f db.File
		if err := rows.Scan(&f.UserID, &f.FileKey, &f.BookHash, &f.ReplicaKind, &f.ReplicaID, &f.FileSize, &f.Stored, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return model.StorageListResponse{}, err
		}
		files[f.FileKey] = f
		order = append(order, f.FileKey)
	}
	if err := rows.Err(); err != nil {
		return model.StorageListResponse{}, err
	}
	pageSize := p.PageSize
	offset := offsetArg
	baseTotal := total
	occupied := make(map[string]bool, len(order)+2)
	for _, k := range order {
		occupied[k] = true
	}

	var synthetic []model.StorageFile
	if p.BookHash != "" {
		matchesSearch := func(key string) bool {
			return p.Search == "" || strings.Contains(strings.ToLower(key), strings.ToLower(p.Search))
		}
		inBaseQuery := func(key string) bool {
			f, err := s.st.Q.GetFile(ctx, db.GetFileParams{UserID: user.ID, FileKey: key})
			return err == nil && f.Stored == 1 && f.BookHash != nil && *f.BookHash == p.BookHash
		}
		if bf, err := s.lib.BookFile(ctx, p.BookHash); err == nil {
			bookBase := path.Base(bf.BlobKey)
			if bookBase == "" || bookBase == "." || bookBase == "/" {
				bookBase = filepath.Base(bf.Path)
			}
			key := fmt.Sprintf("%s/Readest/Books/%s/%s", user.ID, p.BookHash, bookBase)
			if matchesSearch(key) && !inBaseQuery(key) {
				created := bf.Modified.UnixMilli()
				synthetic = append(synthetic, model.StorageFile{FileKey: key, FileSize: bf.Size, BookHash: &p.BookHash,
					CreatedAt: *isoMillis(&created), UpdatedAt: *isoMillis(&created)})
			}
			if cf, _, err := s.lib.CoverFile(ctx, p.BookHash); err == nil {
				coverKey := fmt.Sprintf("%s/Readest/Books/%s/cover.png", user.ID, p.BookHash)
				if matchesSearch(coverKey) && !inBaseQuery(coverKey) {
					size := int64(0)
					if sz, serr := s.lib.CoverSize(ctx, cf.BlobKey); serr == nil {
						size = sz
					}
					mod := cf.Modified.UnixMilli()
					synthetic = append(synthetic, model.StorageFile{FileKey: coverKey, FileSize: size, BookHash: &p.BookHash,
						CreatedAt: *isoMillis(&mod), UpdatedAt: *isoMillis(&mod)})
				}
			}
		}
	}
	// Synthetic library rows occupy positions [baseTotal, baseTotal+len(synthetic)) after the SQL rows,
	// so they are paginated and counted consistently on every page instead of only page 1.
	total = baseTotal + len(synthetic)
	var syntheticPage []model.StorageFile
	if !deepPage {
		for i, sf := range synthetic {
			pos := baseTotal + i
			if pos >= offset && pos < offset+pageSize {
				syntheticPage = append(syntheticPage, sf)
				occupied[sf.FileKey] = true
			}
		}
	}

	// Every other file of the same book or replica comes along (Readest groups them in its UI), but
	// never past the requested page size.
	remaining := pageSize - len(order) - len(syntheticPage)
	if deepPage {
		remaining = 0
	}
	var absorbed []db.File
	if remaining > 0 && (len(order) > 0) {
		seenHash, seenRep := map[string]bool{}, map[string]bool{}
		var hashes, replicaIDs []*string
		for _, k := range order {
			if h := files[k].BookHash; h != nil && !seenHash[*h] {
				seenHash[*h] = true
				hashes = append(hashes, h)
			}
			if r := files[k].ReplicaID; r != nil && !seenRep[*r] {
				seenRep[*r] = true
				replicaIDs = append(replicaIDs, r)
			}
		}
		absorb := func(fs []db.File, err error) error {
			if err != nil {
				return err
			}
			for _, f := range fs {
				if remaining <= 0 {
					break
				}
				if occupied[f.FileKey] {
					continue
				}
				occupied[f.FileKey] = true
				files[f.FileKey] = f
				absorbed = append(absorbed, f)
				remaining--
			}
			return nil
		}
		for start := 0; start < len(hashes) && remaining > 0; start += batch {
			if err := absorb(s.st.Q.StoredFilesByBookHashes(ctx, db.StoredFilesByBookHashesParams{
				UserID: user.ID, Hashes: hashes[start:min(start+batch, len(hashes))],
			})); err != nil {
				return model.StorageListResponse{}, err
			}
		}
		for start := 0; start < len(replicaIDs) && remaining > 0; start += batch {
			if err := absorb(s.st.Q.StoredFilesByReplicaIDs(ctx, db.StoredFilesByReplicaIDsParams{
				UserID: user.ID, Ids: replicaIDs[start:min(start+batch, len(replicaIDs))],
			})); err != nil {
				return model.StorageListResponse{}, err
			}
		}
	}
	res := model.StorageListResponse{Files: make([]model.StorageFile, 0, min(pageSize, len(order)+len(syntheticPage)+len(absorbed))), Page: p.Page, PageSize: pageSize}
	for _, k := range order {
		f := files[k]
		res.Files = append(res.Files, model.StorageFile{FileKey: f.FileKey, FileSize: f.FileSize, BookHash: f.BookHash,
			ReplicaKind: f.ReplicaKind, ReplicaId: f.ReplicaID, CreatedAt: *isoMillis(&f.CreatedAt), UpdatedAt: *isoMillis(&f.UpdatedAt)})
	}
	res.Files = append(res.Files, syntheticPage...)
	for _, f := range absorbed {
		res.Files = append(res.Files, model.StorageFile{FileKey: f.FileKey, FileSize: f.FileSize, BookHash: f.BookHash,
			ReplicaKind: f.ReplicaKind, ReplicaId: f.ReplicaID, CreatedAt: *isoMillis(&f.CreatedAt), UpdatedAt: *isoMillis(&f.UpdatedAt)})
	}
	res.Total = total
	res.TotalPages = (total + pageSize - 1) / pageSize
	return res, nil
}

// Delete removes one object. A library book file removes the book from the library (admins only); a library
// cover is shared and stays.
func (s *Storage) Delete(ctx context.Context, user auth.User, key string) error {
	if !strings.HasPrefix(key, user.ID+"/") {
		return Fail(http.StatusForbidden, "Unauthorized access to the file")
	}
	unlock := s.lock(user.ID, key)
	defer unlock()
	if _, err := s.st.Q.GetFile(ctx, db.GetFileParams{UserID: user.ID, FileKey: key}); err == nil {
		if err := s.st.WQ.DeleteFile(ctx, db.DeleteFileParams{UserID: user.ID, FileKey: key}); err != nil {
			return err
		}
		s.deleteBlobBestEffort(blobstore.ObjectKey(user.ID, key))
		return nil
	} else if !store.IsNotFound(err) {
		return err
	}
	switch kind, hash := classify(strings.TrimPrefix(key, user.ID+"/")); kind {
	case kindBook:
		if ok, err := s.lib.HasBook(ctx, hash); err != nil || !ok {
			if err != nil {
				return err
			}
			break
		}
		if !user.IsAdmin {
			return Fail(http.StatusForbidden, "Only an admin can remove a book from the library")
		}
		return s.lib.Delete(ctx, hash)
	case kindCover:
		if ok, _ := s.lib.HasBook(ctx, hash); ok {
			return nil
		}
	}
	return Fail(http.StatusNotFound, "File not found")
}

func isSafePurgeUserID(userID string) bool {
	return userID != "" &&
		filepath.Base(userID) == userID &&
		!strings.ContainsAny(userID, "/\\.\x00")
}

func (s *Storage) pendingPurgePath(userID string) string {
	return filepath.Join(s.pendingPurgeDir, userID)
}

const pendingPurgePreparingPrefix = "preparing "

func (s *Storage) writePendingPurgeMarker(userID string) error {
	return s.writePendingPurgeMarkerWithContent(userID, time.Now().UTC().Format(time.RFC3339)+"\n")
}

func (s *Storage) writePendingPurgeMarkerWithContent(userID, content string) error {
	if s.pendingPurgeDir == "" {
		return nil
	}
	if err := os.MkdirAll(s.pendingPurgeDir, 0o750); err != nil {
		return err
	}
	return os.WriteFile(s.pendingPurgePath(userID), []byte(content), 0o600)
}

func (s *Storage) removePendingPurgeMarker(userID string) {
	if s.pendingPurgeDir == "" {
		return
	}
	_ = os.Remove(s.pendingPurgePath(userID))
}

// PreparePurgeUser records a durable "preparing" marker under DATA_DIR/pending-purges/<userID>
// BEFORE the user row is deleted from SQLite so a crash between DB deletion and async purge
// startup never leaks S3 objects. Call CancelPurgeUser if DB deletion fails.
func (s *Storage) PreparePurgeUser(userID string) error {
	if !isSafePurgeUserID(userID) {
		return nil
	}
	return s.writePendingPurgeMarkerWithContent(userID, pendingPurgePreparingPrefix+time.Now().UTC().Format(time.RFC3339)+"\n")
}

// CancelPurgeUser removes a prepared purge marker when user deletion in SQLite fails.
func (s *Storage) CancelPurgeUser(userID string) {
	if !isSafePurgeUserID(userID) {
		return
	}
	s.removePendingPurgeMarker(userID)
}

// PurgeUser removes a deleted user's objects from storage synchronously. A durable marker under
// DATA_DIR/pending-purges/<userID> is recorded before deletion and removed only once
// DeletePrefix succeeds cleanly, so partial/timed-out purges are retried on restart or sweep.
func (s *Storage) PurgeUser(userID string) error {
	if !isSafePurgeUserID(userID) {
		return nil
	}
	if err := s.writePendingPurgeMarker(userID); err != nil {
		slog.Warn("readest: write pending purge marker failed", "user", userID, "err", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := s.blobs.DeletePrefix(ctx, blobstore.UserObjectsPrefix(userID)); err != nil {
		slog.Warn("readest: purge user objects incomplete; retaining marker for retry", "user", userID, "err", err)
		return err
	}
	s.removePendingPurgeMarker(userID)
	return nil
}

// PurgeUserAsync records the durable DATA_DIR/pending-purges/<userID> marker immediately and
// runs object deletion in a tracked background goroutine (bounded by Close), waiting up to
// syncBudget before returning so HTTP user deletion stays well within WriteTimeout while small
// purges still finish before the 204 response is sent.
func (s *Storage) PurgeUserAsync(userID string, syncBudget time.Duration) error {
	if !isSafePurgeUserID(userID) {
		return nil
	}
	if err := s.writePendingPurgeMarker(userID); err != nil {
		slog.Warn("readest: write pending purge marker failed", "user", userID, "err", err)
	}
	s.sweepMu.Lock()
	if s.closed {
		s.sweepMu.Unlock()
		return nil
	}
	s.sweepWg.Add(1)
	baseCtx := s.sweepCtx
	s.sweepMu.Unlock()

	done := make(chan error, 1)
	go func() {
		defer s.sweepWg.Done()
		ctx, cancel := context.WithTimeout(baseCtx, 5*time.Minute)
		defer cancel()
		err := s.blobs.DeletePrefix(ctx, blobstore.UserObjectsPrefix(userID))
		if err != nil {
			slog.Warn("readest: purge user objects incomplete; retaining marker for retry", "user", userID, "err", err)
		} else {
			s.removePendingPurgeMarker(userID)
		}
		done <- err
	}()

	if syncBudget <= 0 {
		return nil
	}
	timer := time.NewTimer(syncBudget)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		slog.Info("readest: user object purge continuing in background", "user", userID)
		return nil
	}
}

// SweepPendingPurges retries any leftover DATA_DIR/pending-purges/* markers from previous
// partial or interrupted user deletions.
func (s *Storage) SweepPendingPurges(ctx context.Context) {
	if s == nil || s.pendingPurgeDir == "" || s.blobs == nil {
		return
	}
	entries, err := os.ReadDir(s.pendingPurgeDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		if e.IsDir() {
			continue
		}
		uid := e.Name()
		if !isSafePurgeUserID(uid) {
			continue
		}
		// If the marker was written by PreparePurgeUser before DB user deletion and the
		// user still exists in SQLite, a crash happened before DeleteUser committed: clear
		// the stale marker without deleting the live user's objects.
		if raw, rerr := os.ReadFile(s.pendingPurgePath(uid)); rerr == nil &&
			strings.HasPrefix(string(raw), pendingPurgePreparingPrefix) && s.st != nil && s.st.R != nil {
			var dummy int
			uerr := s.st.R.QueryRowContext(ctx, `SELECT 1 FROM users WHERE id = ? LIMIT 1`, uid).Scan(&dummy)
			if uerr == nil {
				s.removePendingPurgeMarker(uid)
				continue
			}
			if !errors.Is(uerr, sql.ErrNoRows) {
				continue
			}
		}
		if err := s.blobs.DeletePrefix(ctx, blobstore.UserObjectsPrefix(uid)); err != nil {
			slog.Warn("readest: pending user purge retry failed", "user", uid, "err", err)
			continue
		}
		s.removePendingPurgeMarker(uid)
	}
}
