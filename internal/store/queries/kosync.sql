-- name: GetKosyncProgress :one
SELECT * FROM kosync_progress WHERE user_id = ? AND document = ?;

-- name: UpsertKosyncProgress :exec
INSERT INTO kosync_progress (user_id, document, progress, percentage, device, device_id, timestamp)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, document) DO UPDATE SET
  progress = excluded.progress, percentage = excluded.percentage, device = excluded.device,
  device_id = excluded.device_id, timestamp = excluded.timestamp;

-- name: GetKosyncLink :one
SELECT book_hash FROM kosync_links WHERE user_id = ? AND document = ?;

-- name: SaveKosyncLink :exec
INSERT INTO kosync_links (user_id, document, book_hash) VALUES (?, ?, ?)
ON CONFLICT (user_id, document) DO NOTHING;

-- name: UserBookHashesByFilenameMD5 :many
SELECT b.book_hash FROM books b JOIN library_books l ON l.hash = b.book_hash
WHERE b.user_id = ? AND b.deleted_at IS NULL AND l.filename_md5 = ?
ORDER BY b.updated_at DESC;

-- name: UserBooksByTitle :many
SELECT b1.book_hash, b1.title, b1.source_title, b1.author, b1.updated_at FROM books b1
WHERE b1.user_id = sqlc.arg(user_id) AND b1.deleted_at IS NULL AND b1.format = 'EPUB'
  AND lower(b1.title) = lower(sqlc.arg(title))
UNION
SELECT b2.book_hash, b2.title, b2.source_title, b2.author, b2.updated_at FROM books b2
WHERE b2.user_id = sqlc.arg(user_id) AND b2.deleted_at IS NULL AND b2.format = 'EPUB'
  AND b2.source_title IS NOT NULL AND lower(b2.source_title) = lower(sqlc.arg(title))
ORDER BY updated_at DESC;

-- name: LibraryHashesByFilenameMD5 :many
SELECT hash FROM library_books
WHERE filename_md5 = ?
ORDER BY created_at DESC;

-- name: LibraryBooksByTitle :many
SELECT hash, title, authors, updated_at FROM library_books
WHERE format = 'EPUB' AND title = sqlc.arg(title) COLLATE NOCASE
ORDER BY updated_at DESC;
