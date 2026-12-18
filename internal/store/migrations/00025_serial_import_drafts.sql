-- +goose Up
CREATE TABLE IF NOT EXISTS serial_import_drafts (
  source_id    TEXT NOT NULL,
  book_url     TEXT NOT NULL,
  chapter_idx  INTEGER NOT NULL,
  chapter_url  TEXT NOT NULL DEFAULT '',
  title        TEXT NOT NULL DEFAULT '',
  content_zstd BLOB NOT NULL,
  updated_at   INTEGER NOT NULL,
  PRIMARY KEY (source_id, book_url, chapter_idx)
);
CREATE INDEX IF NOT EXISTS idx_serial_import_drafts_updated ON serial_import_drafts (updated_at);

-- +goose Down
DROP INDEX IF EXISTS idx_serial_import_drafts_updated;
DROP TABLE IF EXISTS serial_import_drafts;
