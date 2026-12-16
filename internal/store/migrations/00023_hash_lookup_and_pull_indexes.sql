-- +goose Up
-- F-15: serial hash migration updates these tables by book_hash alone; their PKs lead with
-- user_id, so without a book_hash-leading index every chapter append full-scanned them inside
-- the single-writer transaction. F-17/F-35: deleted-stat-books and storage list/usage indexes.
CREATE INDEX IF NOT EXISTS book_configs_book_hash ON book_configs (book_hash);
CREATE INDEX IF NOT EXISTS book_notes_book_hash ON book_notes (book_hash);
CREATE INDEX IF NOT EXISTS stat_books_book_hash ON stat_books (book_hash);
CREATE INDEX IF NOT EXISTS stat_pages_book_hash ON stat_pages (book_hash);
CREATE INDEX IF NOT EXISTS user_work_states_progress_book_hash
  ON user_work_states (progress_book_hash) WHERE progress_book_hash IS NOT NULL;
CREATE INDEX IF NOT EXISTS user_work_states_work ON user_work_states (work_id, user_id);
CREATE INDEX IF NOT EXISTS kosync_links_book_hash ON kosync_links (book_hash);
CREATE INDEX IF NOT EXISTS stat_books_deleted ON stat_books (user_id, deleted_at, book_hash)
  WHERE deleted_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS files_stored_created ON files (user_id, stored, created_at, file_key);
CREATE INDEX IF NOT EXISTS files_stored_updated ON files (user_id, stored, updated_at, file_key);
CREATE INDEX IF NOT EXISTS files_stored_size ON files (user_id, stored, file_size, file_key);
CREATE INDEX IF NOT EXISTS files_stored_key ON files (user_id, stored, file_key);

-- +goose Down
DROP INDEX IF EXISTS files_stored_key;
DROP INDEX IF EXISTS files_stored_size;
DROP INDEX IF EXISTS files_stored_updated;
DROP INDEX IF EXISTS files_stored_created;
DROP INDEX IF EXISTS stat_books_deleted;
DROP INDEX IF EXISTS user_work_states_work;
DROP INDEX IF EXISTS user_work_states_progress_book_hash;
DROP INDEX IF EXISTS stat_pages_book_hash;
DROP INDEX IF EXISTS stat_books_book_hash;
DROP INDEX IF EXISTS book_notes_book_hash;
DROP INDEX IF EXISTS book_configs_book_hash;
