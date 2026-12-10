-- +goose Up
-- ADR 0002 / 0021: Mark superseded serial EPUB revisions in library_books without deleting
-- historical content-addressed files or breaking existing hash lookups.
ALTER TABLE library_books ADD COLUMN superseded_at INTEGER;

CREATE INDEX IF NOT EXISTS idx_library_books_active
  ON library_books (work_id, created_at DESC)
  WHERE superseded_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS idx_library_books_active;
ALTER TABLE library_books DROP COLUMN superseded_at;
