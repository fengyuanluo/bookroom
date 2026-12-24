-- name: InsertWork :exec
INSERT INTO works (
  id, primary_hash, pinned_hash, title, authors, norm_title, norm_author,
  series, series_index, description, publisher, published, language, isbn,
  tags, work_type, webnovel, cover_file, cover_hash, locked_fields,
  metadata_source, field_sources, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetWork :one
SELECT * FROM works WHERE id = ?;

-- name: GetWorksByIDs :many
SELECT * FROM works WHERE id IN (sqlc.slice(ids));

-- name: GetWorksByISBN :many
SELECT * FROM works
WHERE isbn = ? AND isbn != ''
ORDER BY created_at ASC, id ASC;

-- name: GetWorksByNormTitleAuthor :many
SELECT * FROM works
WHERE norm_title = ? AND norm_author = ? AND norm_title != '' AND norm_author != ''
ORDER BY created_at ASC, id ASC;

-- name: UpdateWorkMetadata :exec
UPDATE works SET
  primary_hash = ?, pinned_hash = ?,
  title = ?, authors = ?, norm_title = ?, norm_author = ?,
  series = ?, series_index = ?, description = ?, publisher = ?, published = ?,
  language = ?, isbn = ?, tags = ?, work_type = ?, webnovel = ?,
  cover_file = ?, cover_hash = ?, locked_fields = ?, metadata_source = ?,
  field_sources = ?, updated_at = ?
WHERE id = ?;

-- name: UpdateWorkPrimary :exec
UPDATE works SET
  primary_hash = ?, pinned_hash = ?, updated_at = ?
WHERE id = ?;

-- name: DeleteWork :execrows
DELETE FROM works WHERE id = ?;

-- name: InsertLibraryBook :exec
INSERT INTO library_books (
  hash, work_id, format, size, file_name, original_filename, filename_md5,
  full_sha256, page_count, added_by, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: SetLibraryBookFullSha256 :exec
UPDATE library_books SET full_sha256 = ? WHERE hash = ? AND full_sha256 = '';

-- name: GetLibraryBook :one
SELECT * FROM library_books WHERE hash = ?;

-- name: GetLibraryBookWithWork :one
SELECT sqlc.embed(l), sqlc.embed(w)
FROM library_books l
JOIN works w ON w.id = l.work_id
WHERE l.hash = ?;

-- name: ListLibraryBooks :many
SELECT * FROM library_books WHERE superseded_at IS NULL ORDER BY created_at;

-- name: ListLibraryBooksByWork :many
SELECT * FROM library_books
WHERE work_id = ? AND superseded_at IS NULL
ORDER BY created_at DESC, hash ASC;

-- name: ListLibraryBooksByWorks :many
SELECT * FROM library_books
WHERE work_id IN (sqlc.slice(work_ids)) AND superseded_at IS NULL
ORDER BY work_id ASC, created_at DESC, hash ASC;

-- name: GetLibraryBooksByHashes :many
SELECT * FROM library_books WHERE hash IN (sqlc.slice(hashes));

-- name: GetLibraryBooksWithWorkByHashes :many
SELECT sqlc.embed(l), sqlc.embed(w)
FROM library_books l
JOIN works w ON w.id = l.work_id
WHERE l.hash IN (sqlc.slice(hashes));

-- name: MoveLibraryBookWork :exec
UPDATE library_books SET work_id = ?, updated_at = ? WHERE hash = ?;

-- name: MoveAllLibraryBooksWork :exec
UPDATE library_books SET work_id = ?, updated_at = ? WHERE work_id = ?;

-- name: MoveLibraryBooksWorkIDs :exec
UPDATE library_books SET work_id = ?, updated_at = ? WHERE work_id IN (sqlc.slice(work_ids));

-- name: DeleteWorksByIDs :execrows
DELETE FROM works WHERE id IN (sqlc.slice(ids));

-- name: DeleteLibraryBook :execrows
DELETE FROM library_books WHERE hash = ?;

-- name: DeleteLibraryBooksByWork :execrows
DELETE FROM library_books WHERE work_id = ?;

-- name: GetUserWorkState :one
SELECT * FROM user_work_states WHERE user_id = ? AND work_id = ?;

-- name: GetUserWorkStatesByWorks :many
SELECT * FROM user_work_states
WHERE user_id = sqlc.arg(user_id) AND work_id IN (sqlc.slice(work_ids));

-- name: UsersWithWorkState :many
SELECT user_id FROM user_work_states WHERE work_id = ?;

-- name: WorkUsersWithState :many
SELECT work_id, user_id FROM user_work_states WHERE work_id IN (sqlc.slice(work_ids));

-- name: WorkUsersWithLiveBooks :many
SELECT DISTINCT l.work_id, b.user_id
FROM books b
JOIN library_books l ON l.hash = b.book_hash
WHERE b.deleted_at IS NULL AND l.work_id IN (sqlc.slice(work_ids));

-- name: UpsertUserWorkState :exec
INSERT INTO user_work_states (
  user_id, work_id, group_name, group_updated_at, reading_status, reading_status_updated_at,
  progress, progress_book_hash, last_read_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, work_id) DO UPDATE SET
  group_name = excluded.group_name,
  group_updated_at = excluded.group_updated_at,
  reading_status = excluded.reading_status,
  reading_status_updated_at = excluded.reading_status_updated_at,
  progress = excluded.progress,
  progress_book_hash = excluded.progress_book_hash,
  last_read_at = excluded.last_read_at,
  updated_at = excluded.updated_at;

-- name: DeleteUserWorkState :exec
DELETE FROM user_work_states WHERE user_id = ? AND work_id = ?;

-- name: DeleteUserWorkStatesByWorks :exec
DELETE FROM user_work_states WHERE user_id = ? AND work_id IN (sqlc.slice(work_ids));

-- name: BatchUpsertUserWorkStates :exec
INSERT INTO user_work_states (
  user_id, work_id, group_name, group_updated_at, reading_status, reading_status_updated_at,
  progress, progress_book_hash, last_read_at, updated_at
)
SELECT
  sqlc.arg(user_id),
  json_extract(j.value, '$.work_id'),
  COALESCE(json_extract(j.value, '$.group_name'), ''),
  COALESCE(json_extract(j.value, '$.group_updated_at'), 0),
  COALESCE(json_extract(j.value, '$.reading_status'), ''),
  COALESCE(json_extract(j.value, '$.reading_status_updated_at'), 0),
  json_extract(j.value, '$.progress'),
  json_extract(j.value, '$.progress_book_hash'),
  json_extract(j.value, '$.last_read_at'),
  json_extract(j.value, '$.updated_at')
FROM json_each(sqlc.arg(items)) AS j
WHERE true
ON CONFLICT (user_id, work_id) DO UPDATE SET
  group_name = excluded.group_name,
  group_updated_at = excluded.group_updated_at,
  reading_status = excluded.reading_status,
  reading_status_updated_at = excluded.reading_status_updated_at,
  progress = excluded.progress,
  progress_book_hash = excluded.progress_book_hash,
  last_read_at = excluded.last_read_at,
  updated_at = excluded.updated_at;

-- name: EnqueueScrapeJob :exec
INSERT INTO scrape_jobs (work_id, status, attempts, next_run_at, last_error, updated_at)
SELECT sqlc.arg(work_id), 'pending', 0, sqlc.arg(next_run_at), '', sqlc.arg(updated_at)
WHERE NOT EXISTS (
  SELECT 1 FROM scrape_jobs AS existing
  WHERE existing.work_id = sqlc.arg(work_id)
    AND existing.status = 'running'
    AND existing.updated_at > sqlc.arg(stale_before)
)
ON CONFLICT (work_id) DO UPDATE SET
  status = 'pending',
  attempts = CASE WHEN scrape_jobs.status IN ('pending', 'failed') THEN scrape_jobs.attempts ELSE 0 END,
  next_run_at = excluded.next_run_at,
  last_error = CASE WHEN scrape_jobs.status = 'failed' THEN scrape_jobs.last_error ELSE '' END,
  updated_at = excluded.updated_at;

-- name: GetScrapeJob :one
SELECT * FROM scrape_jobs WHERE work_id = ?;

-- name: NextDueScrapeJob :one
SELECT * FROM scrape_jobs WHERE status = 'pending' AND next_run_at <= ? ORDER BY next_run_at LIMIT 1;

-- name: UpdateScrapeJob :exec
UPDATE scrape_jobs
SET status = sqlc.arg(status), attempts = sqlc.arg(attempts), next_run_at = sqlc.arg(next_run_at), last_error = sqlc.arg(last_error), updated_at = sqlc.arg(updated_at)
WHERE work_id = sqlc.arg(work_id) AND (status != 'running' OR updated_at <= sqlc.arg(stale_before));

-- name: UpdateScrapeJobIfRunning :execrows
UPDATE scrape_jobs
SET status = ?, attempts = ?, next_run_at = ?, last_error = ?, updated_at = ?
WHERE work_id = ? AND status = 'running' AND updated_at = sqlc.arg(expected_updated_at);

-- name: ListUserHiddenShelves :many
SELECT path FROM user_hidden_shelves WHERE user_id = ? ORDER BY path ASC;

-- name: UpsertUserHiddenShelf :exec
INSERT INTO user_hidden_shelves (user_id, path, updated_at)
VALUES (?, ?, ?)
ON CONFLICT (user_id, path) DO UPDATE SET
  updated_at = excluded.updated_at;

-- name: DeleteUserHiddenShelf :exec
DELETE FROM user_hidden_shelves WHERE user_id = ? AND path = ?;
