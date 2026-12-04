-- ADR 0014: shelf-scoped Readest sync. Remove untouched ADR 0013 auto-projected rows
-- from `books` while keeping every row the user has shelved, marked with a reading
-- status, read (progress/config/notes/stats), tombstoned, or stored outside the
-- shared library.

-- +goose Up
DELETE FROM books
WHERE deleted_at IS NULL
  AND (group_name IS NULL OR group_name = '')
  AND (reading_status IS NULL OR reading_status = '')
  AND (progress IS NULL OR progress = '')
  AND EXISTS (SELECT 1 FROM library_books l WHERE l.hash = books.book_hash)
  AND NOT EXISTS (SELECT 1 FROM book_configs c WHERE c.user_id = books.user_id AND c.book_hash = books.book_hash)
  AND NOT EXISTS (SELECT 1 FROM book_notes n WHERE n.user_id = books.user_id AND n.book_hash = books.book_hash)
  AND NOT EXISTS (SELECT 1 FROM stat_books sb WHERE sb.user_id = books.user_id AND sb.book_hash = books.book_hash)
  AND NOT EXISTS (SELECT 1 FROM stat_pages sp WHERE sp.user_id = books.user_id AND sp.book_hash = books.book_hash);

-- +goose Down
-- Irreversible: under ADR 0014 books are added to a user's `books` rows on demand.
SELECT 1;
