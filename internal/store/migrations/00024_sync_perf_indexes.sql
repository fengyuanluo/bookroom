-- +goose Up
CREATE INDEX IF NOT EXISTS book_configs_meta_hash ON book_configs (user_id, meta_hash) WHERE meta_hash IS NOT NULL;
CREATE INDEX IF NOT EXISTS book_notes_meta_hash ON book_notes (user_id, meta_hash) WHERE meta_hash IS NOT NULL;
CREATE INDEX IF NOT EXISTS stat_pages_user_book_updated ON stat_pages (user_id, book_hash, updated_at);

-- +goose Down
DROP INDEX IF EXISTS stat_pages_user_book_updated;
DROP INDEX IF EXISTS book_notes_meta_hash;
DROP INDEX IF EXISTS book_configs_meta_hash;
