-- Additional indexes for token cleanup, KOSync title lookup, and incremental config/note sync.

-- +goose Up
CREATE INDEX IF NOT EXISTS refresh_tokens_expires ON refresh_tokens (expires_at);
CREATE INDEX IF NOT EXISTS books_title_lower ON books (user_id, lower(title));
CREATE INDEX IF NOT EXISTS books_source_title_lower ON books (user_id, lower(source_title)) WHERE source_title IS NOT NULL;
CREATE INDEX IF NOT EXISTS book_configs_deleted ON book_configs (user_id, deleted_at);
CREATE INDEX IF NOT EXISTS book_notes_deleted ON book_notes (user_id, deleted_at);

-- +goose Down
DROP INDEX IF EXISTS book_notes_deleted;
DROP INDEX IF EXISTS book_configs_deleted;
DROP INDEX IF EXISTS books_source_title_lower;
DROP INDEX IF EXISTS books_title_lower;
DROP INDEX IF EXISTS refresh_tokens_expires;
