-- Covering partial indexes for reading stats active buckets, library work_type/format facets,
-- and per-user live reading_status counts.

-- +goose Up
CREATE INDEX IF NOT EXISTS stat_pages_active ON stat_pages (user_id, start_time, book_hash, duration) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS library_books_worktype_format ON library_books (work_type, format);
DROP INDEX IF EXISTS books_status;
CREATE INDEX IF NOT EXISTS books_status_live ON books (user_id, reading_status, book_hash) WHERE deleted_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS books_status_live;
CREATE INDEX IF NOT EXISTS books_status ON books (user_id, reading_status);
DROP INDEX IF EXISTS library_books_worktype_format;
DROP INDEX IF EXISTS stat_pages_active;
