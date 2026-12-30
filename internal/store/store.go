// Package store opens the SQLite database, applies migrations and hands out sqlc queries.
//
// SQLite allows one writer at a time, so writes go through a dedicated single-connection pool whose
// transactions start with BEGIN IMMEDIATE (no lock upgrades, no SQLITE_BUSY mid-transaction), while reads use
// a separate pool that WAL lets run concurrently with the writer.
package store

import (
	"container/list"
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"bookroom/internal/store/db"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Store is the database handle shared by every service.
type Store struct {
	R  *sql.DB     // read pool
	W  *sql.DB     // single-connection write pool
	Q  *db.Queries // queries on the read pool
	WQ *db.Queries // queries on the write pool, outside a transaction

	stmtMu    sync.Mutex
	readStmts map[string]*list.Element
	stmtLRU   *list.List // front = most recently used; values are *readStmtEntry
	closed    bool

	// versionDB is a dedicated single-connection handle used only for PRAGMA data_version.
	// Because it never writes, SQLite advances its data_version whenever the write pool (or any
	// other process) commits, giving every service a cheap global change counter.
	versionDB *sql.DB
}

const maxReadStmtCache = 256

type readStmtEntry struct {
	query string
	stmt  *sql.Stmt
}

// QueryRead executes query against the read pool using a bounded LRU prepared-
// statement cache (F-43): when full, the least-recently-used statement is evicted
// and closed instead of permanently refusing new (hot) queries, which the previous
// fill-once cache allowed varying IN-arity shapes to do.
func (s *Store) QueryRead(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if s == nil || s.R == nil {
		return nil, errors.New("store: read pool unavailable")
	}
	s.stmtMu.Lock()
	if s.closed {
		s.stmtMu.Unlock()
		return s.R.QueryContext(ctx, query, args...)
	}
	if el, ok := s.readStmts[query]; ok {
		s.stmtLRU.MoveToFront(el)
		stmt := el.Value.(*readStmtEntry).stmt
		s.stmtMu.Unlock()
		rows, err := stmt.QueryContext(ctx, args...)
		if err != nil && isClosedStmtError(err) {
			return s.R.QueryContext(ctx, query, args...)
		}
		return rows, err
	}
	s.stmtMu.Unlock()

	prepared, err := s.R.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}

	s.stmtMu.Lock()
	if s.closed {
		s.stmtMu.Unlock()
		_ = prepared.Close()
		return s.R.QueryContext(ctx, query, args...)
	}
	if s.readStmts == nil {
		s.readStmts = make(map[string]*list.Element, 32)
		s.stmtLRU = list.New()
	}
	if el, ok := s.readStmts[query]; ok {
		stmt := el.Value.(*readStmtEntry).stmt
		s.stmtLRU.MoveToFront(el)
		s.stmtMu.Unlock()
		_ = prepared.Close()
		rows, err := stmt.QueryContext(ctx, args...)
		if err != nil && isClosedStmtError(err) {
			return s.R.QueryContext(ctx, query, args...)
		}
		return rows, err
	}
	el := s.stmtLRU.PushFront(&readStmtEntry{query: query, stmt: prepared})
	s.readStmts[query] = el
	var evicted []*sql.Stmt
	for s.stmtLRU.Len() > maxReadStmtCache {
		back := s.stmtLRU.Back()
		entry := back.Value.(*readStmtEntry)
		delete(s.readStmts, entry.query)
		s.stmtLRU.Remove(back)
		evicted = append(evicted, entry.stmt)
	}
	s.stmtMu.Unlock()
	for _, stmt := range evicted {
		_ = stmt.Close()
	}
	rows, err := prepared.QueryContext(ctx, args...)
	if err != nil && isClosedStmtError(err) {
		return s.R.QueryContext(ctx, query, args...)
	}
	return rows, err
}

func isClosedStmtError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "statement is closed")
}

// Open opens (creating if needed) the database at path and migrates it to the latest schema.
func Open(ctx context.Context, path string) (*Store, error) {
	mmapBytes := int64(268435456)
	if raw := strings.TrimSpace(os.Getenv("BOOKROOM_SQLITE_MMAP_BYTES")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
			mmapBytes = v
		}
	}
	if path == ":memory:" {
		var rnd [16]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, fmt.Errorf("store: random memory db name: %w", err)
		}
		path = "file:memdb_" + hex.EncodeToString(rnd[:]) + "?mode=memory&cache=shared"
	}
	isMem := strings.Contains(path, ":memory:") || strings.Contains(path, "mode=memory")
	if isMem {
		mmapBytes = 0
	}
	mkPragmas := func(cacheKiB int) url.Values {
		v := url.Values{}
		pragmas := []string{
			"busy_timeout(10000)",
			"synchronous(NORMAL)",
			"foreign_keys(1)",
			"temp_store(MEMORY)",
			fmt.Sprintf("cache_size(-%d)", cacheKiB),
		}
		if !isMem {
			pragmas = append(pragmas,
				"journal_mode(WAL)",
				"journal_size_limit(16777216)",
				"wal_autocheckpoint(4000)",
			)
		}
		if mmapBytes > 0 {
			pragmas = append(pragmas, fmt.Sprintf("mmap_size(%d)", mmapBytes))
		}
		for _, p := range pragmas {
			v.Add("_pragma", p)
		}
		return v
	}
	w, err := sql.Open("sqlite", sqliteDSN(path, mkPragmas(32768), true))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	r, err := sql.Open("sqlite", sqliteDSN(path, mkPragmas(16384), false))
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	maxRead := min(16, max(8, runtime.NumCPU()))
	r.SetMaxOpenConns(maxRead)
	// Keep read connections warm so per-connection page caches do not repeatedly go cold.
	r.SetMaxIdleConns(maxRead)
	r.SetConnMaxIdleTime(15 * time.Minute)
	s := &Store{R: r, W: w, Q: db.New(r), WQ: db.New(w)}
	if err := s.migrate(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	// 0x10002: analyze tables that never had statistics, so the planner picks the partial and covering
	// indexes from the first query on.
	if _, err := w.ExecContext(ctx, "PRAGMA optimize=0x10002"); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("store: optimize: %w", err)
	}
	vp := url.Values{}
	for _, p := range []string{"busy_timeout(10000)", "query_only(1)"} {
		vp.Add("_pragma", p)
	}
	vdb, err := sql.Open("sqlite", sqliteDSN(path, vp, false))
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	// PRAGMA data_version is per-connection: a pool would hand out different
	// epochs for the same DB state and version-keyed caches could stale-hit
	// (audit2 B2-01). Keep exactly one connection; the pragma is cheap.
	vdb.SetMaxOpenConns(1)
	vdb.SetMaxIdleConns(1)
	s.versionDB = vdb
	return s, nil
}

func sqliteDSN(path string, params url.Values, txImmediate bool) string {
	q := params.Encode()
	if txImmediate {
		if q != "" {
			q += "&"
		}
		q += "_txlock=immediate"
	}
	if path == ":memory:" {
		return "file::memory:?" + q
	}
	if strings.HasPrefix(path, "file:") {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		return path + sep + q
	}
	u := &url.URL{Scheme: "file", Path: path, RawQuery: q}
	return u.String()
}

// DataVersion returns SQLite's cross-connection commit counter (PRAGMA data_version).
// It changes whenever another connection commits, so callers can use it as a cheap
// cache-invalidation epoch without subscribing to individual write paths.
func (s *Store) DataVersion(ctx context.Context) (int64, error) {
	if s == nil || s.versionDB == nil {
		return 0, errors.New("store: version handle unavailable")
	}
	var v int64
	if err := s.versionDB.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// Backup writes a consistent copy of the database to path (VACUUM INTO), safe while the server runs.
func (s *Store) Backup(ctx context.Context, path string) error {
	// F-43: VACUUM INTO only reads the source; running it on the read pool keeps
	// the single writer free for application writes during the copy.
	if _, err := s.R.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// Optimize refreshes planner statistics that went stale (run periodically and after bulk imports).
func (s *Store) Optimize(ctx context.Context) error {
	_, err := s.W.ExecContext(ctx, "PRAGMA optimize")
	return err
}

// NewMigrationProvider constructs the goose migration provider with all embedded SQL and Go migrations registered.
func NewMigrationProvider(dbConn *sql.DB) (*goose.Provider, error) {
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return nil, err
	}
	return goose.NewProvider(goose.DialectSQLite3, dbConn, sub, goose.WithGoMigrations(migration00007, migration00021))
}

func (s *Store) migrate(ctx context.Context) error {
	p, err := NewMigrationProvider(s.W)
	if err != nil {
		return fmt.Errorf("store: migrations: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	return nil
}

// Close closes cached prepared statements and both pools.
func (s *Store) Close() error {
	s.stmtMu.Lock()
	s.closed = true
	var stmts []*sql.Stmt
	if s.stmtLRU != nil {
		for el := s.stmtLRU.Front(); el != nil; el = el.Next() {
			stmts = append(stmts, el.Value.(*readStmtEntry).stmt)
		}
	}
	s.readStmts = nil
	s.stmtLRU = nil
	s.stmtMu.Unlock()

	errs := make([]error, 0, len(stmts)+3)
	for _, st := range stmts {
		if st != nil {
			errs = append(errs, st.Close())
		}
	}
	if s.versionDB != nil {
		errs = append(errs, s.versionDB.Close())
	}
	errs = append(errs, s.R.Close(), s.W.Close())
	return errors.Join(errs...)
}

// CheckpointWALTruncate folds WAL frames into the main DB and truncates the WAL file.
func (s *Store) CheckpointWALTruncate(ctx context.Context) error {
	if s == nil || s.R == nil {
		return nil
	}
	// Checkpointing does not need the writer connection (F-43).
	var busy, logFrames, checkpointed int
	if err := s.R.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 {
		slog.Warn("store: wal_checkpoint(TRUNCATE) incomplete due to busy readers",
			"busy", busy, "log", logFrames, "checkpointed", checkpointed)
	}
	return nil
}

// Tx runs fn in one write transaction, committing when fn returns nil.
func (s *Store) Tx(ctx context.Context, fn func(q *db.Queries) error) error {
	return s.TxRaw(ctx, func(_ *sql.Tx, q *db.Queries) error {
		return fn(q)
	})
}

// TxRaw runs fn in one write transaction, exposing both the raw *sql.Tx and sqlc *db.Queries.
func (s *Store) TxRaw(ctx context.Context, fn func(tx *sql.Tx, q *db.Queries) error) error {
	start := time.Now()
	defer func() {
		if dur := time.Since(start); dur > 2*time.Second {
			slog.Warn("store: slow write transaction", "duration", dur)
		}
	}()
	tx, err := s.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx, db.New(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

// IsNotFound reports whether err is a no-rows result.
func IsNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }
