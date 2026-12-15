-- name: GetKosyncProgress :one
SELECT * FROM kosync_progress WHERE user_id = ? AND document = ?;

-- name: DeleteKosyncProgress :exec
DELETE FROM kosync_progress WHERE user_id = ? AND document = ?;

-- name: UpsertKosyncProgress :exec
INSERT INTO kosync_progress (user_id, document, progress, percentage, device, device_id, timestamp)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, document) DO UPDATE SET
  progress = excluded.progress, percentage = excluded.percentage, device = excluded.device,
  device_id = excluded.device_id, timestamp = excluded.timestamp;

-- name: GetKosyncLink :one
SELECT book_hash FROM kosync_links WHERE user_id = ? AND document = ?;

-- name: DeleteKosyncLink :exec
DELETE FROM kosync_links WHERE user_id = ? AND document = ?;

-- name: SaveKosyncLink :exec
INSERT INTO kosync_links (user_id, document, book_hash) VALUES (?, ?, ?)
ON CONFLICT (user_id, document) DO UPDATE SET book_hash = excluded.book_hash;

-- name: DeleteKosyncLinksByBookHash :exec
DELETE FROM kosync_links WHERE book_hash = ?;

-- name: DeleteKosyncLinksByWork :exec
DELETE FROM kosync_links WHERE book_hash IN (SELECT hash FROM library_books WHERE work_id = ?);

-- name: UserBookHashesByFilenameMD5 :many
SELECT b.book_hash FROM books b JOIN library_books l ON l.hash = b.book_hash
WHERE b.user_id = ? AND b.deleted_at IS NULL AND l.filename_md5 = ?
ORDER BY b.updated_at DESC;

-- name: UserBooksByTitle :many
SELECT b1.book_hash,
       COALESCE((SELECT l.work_id FROM library_books l WHERE l.hash = b1.book_hash), '') AS work_id,
       b1.title, b1.source_title, b1.author, b1.updated_at,
       COALESCE((SELECT CASE WHEN w.primary_hash = b1.book_hash THEN 1 ELSE 0 END FROM library_books l JOIN works w ON w.id = l.work_id WHERE l.hash = b1.book_hash), 0) AS is_primary,
       COALESCE((SELECT l.created_at FROM library_books l WHERE l.hash = b1.book_hash), 0) AS lib_created_at
FROM books b1
WHERE b1.user_id = sqlc.arg(user_id) AND b1.deleted_at IS NULL AND b1.format = 'EPUB'
  AND lower(b1.title) = lower(sqlc.arg(title))
UNION
SELECT b2.book_hash,
       COALESCE((SELECT l.work_id FROM library_books l WHERE l.hash = b2.book_hash), '') AS work_id,
       b2.title, b2.source_title, b2.author, b2.updated_at,
       COALESCE((SELECT CASE WHEN w.primary_hash = b2.book_hash THEN 1 ELSE 0 END FROM library_books l JOIN works w ON w.id = l.work_id WHERE l.hash = b2.book_hash), 0) AS is_primary,
       COALESCE((SELECT l.created_at FROM library_books l WHERE l.hash = b2.book_hash), 0) AS lib_created_at
FROM books b2
WHERE b2.user_id = sqlc.arg(user_id) AND b2.deleted_at IS NULL AND b2.format = 'EPUB'
  AND b2.source_title IS NOT NULL AND lower(b2.source_title) = lower(sqlc.arg(title))
ORDER BY is_primary DESC, updated_at DESC, lib_created_at DESC;

-- name: LibraryHashesByFilenameMD5 :many
SELECT l.hash FROM library_books l
JOIN works w ON w.id = l.work_id
WHERE l.filename_md5 = ?
ORDER BY CASE WHEN l.hash = w.primary_hash THEN 1 ELSE 0 END DESC, l.created_at DESC;

-- name: LibraryBooksByTitle :many
SELECT l.hash, l.work_id, w.title, w.authors, w.updated_at
FROM library_books l
JOIN works w ON w.id = l.work_id
WHERE l.format = 'EPUB' AND w.title = sqlc.arg(title) COLLATE NOCASE
ORDER BY CASE WHEN l.hash = w.primary_hash THEN 1 ELSE 0 END DESC, l.created_at DESC, l.hash ASC;
