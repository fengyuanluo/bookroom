-- +goose Up
-- S3-13: partial index for audiobook cover/lookup fallback by works.primary_hash.
CREATE INDEX IF NOT EXISTS works_audiobook_primary_hash
  ON works (primary_hash) WHERE work_type = 'audiobook';
-- S3-19: tie-breaker pull indexes to reduce TEMP B-TREE sorting on incremental sync pagination.
CREATE INDEX IF NOT EXISTS books_synced_hash
  ON books (user_id, synced_at, book_hash);
CREATE INDEX IF NOT EXISTS stat_books_updated_hash
  ON stat_books (user_id, updated_at, book_hash);
CREATE INDEX IF NOT EXISTS stat_pages_updated_pk
  ON stat_pages (user_id, updated_at, book_hash, page, start_time);
CREATE INDEX IF NOT EXISTS replicas_cursor_id
  ON replicas (user_id, kind, updated_at_ts, replica_id);

-- +goose Down
DROP INDEX IF EXISTS replicas_cursor_id;
DROP INDEX IF EXISTS stat_pages_updated_pk;
DROP INDEX IF EXISTS stat_books_updated_hash;
DROP INDEX IF EXISTS books_synced_hash;
DROP INDEX IF EXISTS works_audiobook_primary_hash;
