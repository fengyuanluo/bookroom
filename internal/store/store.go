// Package store opens the SQLite database, applies migrations and hands out sqlc queries.
//
// SQLite allows one writer at a time, so writes go through a dedicated single-connection pool whose
// transactions start with BEGIN IMMEDIATE (no lock upgrades, no SQLITE_BUSY mid-transaction), while reads use
// a separate pool that WAL lets run concurrently with the writer.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"runtime"
	"sync"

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

	stmtMu    sync.RWMutex
	readStmts map[string]*sql.Stmt
	closed    bool
}

const maxReadStmtCache = 256

// QueryRead executes query against the read pool using a bounded prepared-statement
// cache (up to maxReadStmtCache unique SQL shapes) so hot dynamic list/search queries
// skip repeated SQLite SQL parsing overhead.
func (s *Store) QueryRead(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if s == nil || s.R == nil {
		return nil, errors.New("store: read pool unavailable")
	}
	s.stmtMu.RLock()
	closed := s.closed
	stmt := s.readStmts[query]
	full := len(s.readStmts) >= maxReadStmtCache
	s.stmtMu.RUnlock()

	if stmt != nil {
		return stmt.QueryContext(ctx, args...)
	}
	if closed || full {
		return s.R.QueryContext(ctx, query, args...)
	}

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
	if existing := s.readStmts[query]; existing != nil {
		s.stmtMu.Unlock()
		_ = prepared.Close()
		return existing.QueryContext(ctx, args...)
	}
	if len(s.readStmts) >= maxReadStmtCache {
		s.stmtMu.Unlock()
		_ = prepared.Close()
		return s.R.QueryContext(ctx, query, args...)
	}
	if s.readStmts == nil {
		s.readStmts = make(map[string]*sql.Stmt, 32)
	}
	s.readStmts[query] = prepared
	s.stmtMu.Unlock()
	return prepared.QueryContext(ctx, args...)
}

// Open opens (creating if needed) the database at path and migrates it to the latest schema.
func Open(ctx context.Context, path string) (*Store, error) {
	pragmas := url.Values{}
	for _, p := range []string{"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(NORMAL)", "foreign_keys(1)", "cache_size(-32000)", "journal_size_limit(16777216)"} {
		pragmas.Add("_pragma", p)
	}
	w, err := sql.Open("sqlite", "file:"+path+"?"+pragmas.Encode()+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	r, err := sql.Open("sqlite", "file:"+path+"?"+pragmas.Encode())
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	maxRead := max(4, runtime.NumCPU())
	r.SetMaxOpenConns(maxRead)
	r.SetMaxIdleConns(maxRead)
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
	return s, nil
}

// Backup writes a consistent copy of the database to path (VACUUM INTO), safe while the server runs.
func (s *Store) Backup(ctx context.Context, path string) error {
	_, err := s.W.ExecContext(ctx, "VACUUM INTO ?", path)
	return err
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
	stmts := s.readStmts
	s.readStmts = nil
	s.stmtMu.Unlock()

	errs := make([]error, 0, len(stmts)+2)
	for _, st := range stmts {
		if st != nil {
			errs = append(errs, st.Close())
		}
	}
	errs = append(errs, s.R.Close(), s.W.Close())
	return errors.Join(errs...)
}

// CheckpointWALTruncate folds WAL frames into the main DB and truncates the WAL file.
func (s *Store) CheckpointWALTruncate(ctx context.Context) error {
	if s == nil || s.W == nil {
		return nil
	}
	_, err := s.W.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// Tx runs fn in one write transaction, committing when fn returns nil.
func (s *Store) Tx(ctx context.Context, fn func(q *db.Queries) error) error {
	tx, err := s.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(db.New(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

// IsNotFound reports whether err is a no-rows result.
func IsNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }
