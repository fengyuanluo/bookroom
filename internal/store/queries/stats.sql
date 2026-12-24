-- name: UpsertStatBook :exec
-- Readest v0.12.26 (#7664): live upsert does not overwrite deleted_at, preventing stale devices from undoing a deletion.
INSERT INTO stat_books (user_id, book_hash, title, authors, updated_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (user_id, book_hash) DO UPDATE SET
  title = excluded.title, authors = excluded.authors, updated_at = excluded.updated_at;

-- name: DeleteStatBook :exec
-- Readest v0.12.26 (#7664): deletion stamps server current time into updated_at and deleted_at.
INSERT INTO stat_books (user_id, book_hash, title, authors, updated_at, deleted_at)
VALUES (sqlc.arg(user_id), sqlc.arg(book_hash), sqlc.arg(title), sqlc.arg(authors), sqlc.arg(now), sqlc.arg(now))
ON CONFLICT (user_id, book_hash) DO UPDATE SET
  title = CASE WHEN excluded.title != '' THEN excluded.title ELSE stat_books.title END,
  authors = CASE WHEN excluded.authors != '' THEN excluded.authors ELSE stat_books.authors END,
  updated_at = excluded.updated_at, deleted_at = excluded.deleted_at;

-- name: UpsertStatPage :exec
-- Readest v0.12.26 (#8023 / migration 036): keep existing ext (reading speed) when a longer duplicate omits it.
INSERT INTO stat_pages (user_id, book_hash, page, start_time, duration, total_pages, ext, updated_at, deleted_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, book_hash, page, start_time) DO UPDATE SET
  duration = excluded.duration, total_pages = excluded.total_pages, ext = COALESCE(excluded.ext, stat_pages.ext),
  updated_at = excluded.updated_at, deleted_at = excluded.deleted_at
WHERE excluded.deleted_at IS NOT NULL OR (stat_pages.deleted_at IS NULL AND excluded.duration > stat_pages.duration);

-- name: PullStatPagesPage :many
SELECT * FROM stat_pages
WHERE user_id = sqlc.arg(user_id) AND updated_at > sqlc.arg(since)
  AND (sqlc.narg(book) IS NULL OR book_hash = sqlc.narg(book))
ORDER BY updated_at ASC, book_hash ASC, page ASC, start_time ASC
LIMIT sqlc.arg(lim);

-- name: PullStatPagesPageAfter :many
SELECT * FROM (
SELECT * FROM (
  SELECT p.* FROM stat_pages p
  WHERE p.user_id = sqlc.arg(user_id) AND p.updated_at = sqlc.arg(since)
    AND (
      p.book_hash > sqlc.arg(after_hash)
      OR (p.book_hash = sqlc.arg(after_hash) AND p.page > CAST(sqlc.arg(after_page) AS INTEGER))
      OR (p.book_hash = sqlc.arg(after_hash) AND p.page = CAST(sqlc.arg(after_page) AS INTEGER) AND p.start_time > CAST(sqlc.arg(after_start_time) AS INTEGER))
    )
    AND (sqlc.narg(book) IS NULL OR p.book_hash = sqlc.narg(book))
  ORDER BY p.book_hash ASC, p.page ASC, p.start_time ASC
  LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT p.* FROM stat_pages p
  WHERE p.user_id = sqlc.arg(user_id) AND p.updated_at > sqlc.arg(since)
    AND (sqlc.narg(book) IS NULL OR p.book_hash = sqlc.narg(book))
  ORDER BY p.updated_at ASC, p.book_hash ASC, p.page ASC, p.start_time ASC
  LIMIT sqlc.arg(lim)
)
)
ORDER BY updated_at ASC, book_hash ASC, page ASC, start_time ASC
LIMIT sqlc.arg(lim);

-- name: StatPagesAt :many
SELECT * FROM stat_pages
WHERE user_id = sqlc.arg(user_id) AND updated_at = sqlc.arg(updated_at)
  AND (sqlc.narg(book) IS NULL OR book_hash = sqlc.narg(book))
ORDER BY book_hash, page, start_time
LIMIT sqlc.arg(lim);

-- name: StatSummaryRange :one
-- Totals for live (not statistics-deleted) page events in [from_s, to_s).
SELECT
  CAST(COALESCE(SUM(p.duration), 0) AS INTEGER) AS total_seconds,
  CAST(COUNT(DISTINCT p.book_hash || char(0) || p.page) AS INTEGER) AS total_pages,
  CAST(COUNT(DISTINCT p.book_hash) AS INTEGER) AS books_read
FROM stat_pages p
LEFT JOIN stat_books b ON b.user_id = p.user_id AND b.book_hash = p.book_hash
WHERE p.user_id = sqlc.arg(user_id) AND p.start_time >= sqlc.arg(from_s) AND p.start_time < sqlc.arg(to_s)
  AND p.start_time >= 0 AND p.duration >= 0
  AND p.deleted_at IS NULL AND (b.deleted_at IS NULL OR p.start_time * 1000 >= b.deleted_at);

-- name: StatActiveBuckets :many
-- Distinct 15-minute UTC buckets across all history; every modern IANA zone offset is a multiple of 15 min,
-- so all events in one bucket fall on the same local calendar day.
SELECT DISTINCT CAST((p.start_time / 900) * 900 AS INTEGER) AS bucket
FROM stat_pages p
LEFT JOIN stat_books b ON b.user_id = p.user_id AND b.book_hash = p.book_hash
WHERE p.user_id = sqlc.arg(user_id) AND p.start_time >= 0 AND p.duration >= 0
  AND p.deleted_at IS NULL AND (b.deleted_at IS NULL OR p.start_time * 1000 >= b.deleted_at)
ORDER BY bucket ASC;

-- name: StatDailyAgg :many
-- Per-day totals within a constant-UTC-offset interval [from_s, to_s).
SELECT
  CAST(((p.start_time + sqlc.arg(offset_s) + 8640000000) / 86400) - 100000 AS INTEGER) AS day_num,
  CAST(SUM(p.duration) AS INTEGER) AS seconds,
  CAST(COUNT(DISTINCT p.book_hash || char(0) || p.page) AS INTEGER) AS pages
FROM stat_pages p
LEFT JOIN stat_books b ON b.user_id = p.user_id AND b.book_hash = p.book_hash
WHERE p.user_id = sqlc.arg(user_id) AND p.start_time >= sqlc.arg(from_s) AND p.start_time < sqlc.arg(to_s)
  AND p.start_time >= 0 AND p.duration >= 0
  AND p.deleted_at IS NULL AND (b.deleted_at IS NULL OR p.start_time * 1000 >= b.deleted_at)
GROUP BY day_num
ORDER BY day_num ASC;

-- name: StatBooksAgg :many
-- Per-book reading totals in [from_s, to_s), ordered by reading time descending.
SELECT
  p.book_hash,
  CAST(COALESCE(MAX(b.title), '') AS TEXT) AS title,
  CAST(COALESCE(MAX(b.authors), '') AS TEXT) AS authors,
  CAST(SUM(p.duration) AS INTEGER) AS seconds,
  CAST(COUNT(DISTINCT p.page) AS INTEGER) AS pages,
  CAST(MAX(p.start_time + p.duration) AS INTEGER) AS last_read
FROM stat_pages p
LEFT JOIN stat_books b ON b.user_id = p.user_id AND b.book_hash = p.book_hash
WHERE p.user_id = sqlc.arg(user_id) AND p.start_time >= sqlc.arg(from_s) AND p.start_time < sqlc.arg(to_s)
  AND p.start_time >= 0 AND p.duration >= 0
  AND p.deleted_at IS NULL AND (b.deleted_at IS NULL OR p.start_time * 1000 >= b.deleted_at)
GROUP BY p.book_hash
ORDER BY seconds DESC, last_read DESC, p.book_hash ASC
LIMIT sqlc.arg(lim);

-- name: PullStatBooksPage :many
SELECT * FROM stat_books WHERE user_id = sqlc.arg(user_id) AND updated_at > sqlc.arg(since)
ORDER BY updated_at ASC, book_hash ASC
LIMIT sqlc.arg(lim);

-- name: PullStatBooksPageAfter :many
SELECT * FROM (
SELECT * FROM (
  SELECT sb.* FROM stat_books sb
  WHERE sb.user_id = sqlc.arg(user_id) AND sb.updated_at = sqlc.arg(since) AND sb.book_hash > sqlc.arg(after_hash)
  ORDER BY sb.book_hash ASC
  LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT sb.* FROM stat_books sb
  WHERE sb.user_id = sqlc.arg(user_id) AND sb.updated_at > sqlc.arg(since)
  ORDER BY sb.updated_at ASC, sb.book_hash ASC
  LIMIT sqlc.arg(lim)
)
)
ORDER BY updated_at ASC, book_hash ASC
LIMIT sqlc.arg(lim);

-- name: StatBooksAtUpdatedAt :many
SELECT * FROM stat_books WHERE user_id = sqlc.arg(user_id) AND updated_at = sqlc.arg(updated_at)
ORDER BY book_hash
LIMIT sqlc.arg(lim);

-- name: DeletedStatBooksSince :many
SELECT * FROM stat_books
WHERE user_id = sqlc.arg(user_id) AND deleted_at IS NOT NULL AND deleted_at > CAST(sqlc.arg(since) AS INTEGER)
ORDER BY deleted_at ASC, book_hash ASC
LIMIT sqlc.arg(lim);

-- name: DeletedStatBooksByHashes :many
SELECT * FROM stat_books
WHERE user_id = sqlc.arg(user_id) AND deleted_at IS NOT NULL AND book_hash IN (sqlc.slice(hashes));

-- name: BatchUpsertStatBooks :exec
INSERT INTO stat_books (user_id, book_hash, title, authors, updated_at)
SELECT sqlc.arg(user_id), json_extract(j.value, '$.book_hash'), json_extract(j.value, '$.title'),
  json_extract(j.value, '$.authors'), sqlc.arg(now)
FROM json_each(sqlc.arg(items)) AS j
WHERE true
ON CONFLICT (user_id, book_hash) DO UPDATE SET
  title = excluded.title, authors = excluded.authors, updated_at = excluded.updated_at;

-- name: BatchDeleteStatBooks :exec
INSERT INTO stat_books (user_id, book_hash, title, authors, updated_at, deleted_at)
SELECT sqlc.arg(user_id), json_extract(j.value, '$.book_hash'), json_extract(j.value, '$.title'),
  json_extract(j.value, '$.authors'), sqlc.arg(now), sqlc.arg(now)
FROM json_each(sqlc.arg(items)) AS j
WHERE true
ON CONFLICT (user_id, book_hash) DO UPDATE SET
  title = CASE WHEN excluded.title != '' THEN excluded.title ELSE stat_books.title END,
  authors = CASE WHEN excluded.authors != '' THEN excluded.authors ELSE stat_books.authors END,
  updated_at = excluded.updated_at, deleted_at = excluded.deleted_at;

-- name: BatchUpsertStatPages :exec
INSERT INTO stat_pages (user_id, book_hash, page, start_time, duration, total_pages, ext, updated_at, deleted_at)
SELECT sqlc.arg(user_id), json_extract(j.value, '$.book_hash'), json_extract(j.value, '$.page'),
  json_extract(j.value, '$.start_time'), json_extract(j.value, '$.duration'),
  json_extract(j.value, '$.total_pages'), json_extract(j.value, '$.ext'), sqlc.arg(now),
  json_extract(j.value, '$.deleted_at')
FROM json_each(sqlc.arg(items)) AS j
WHERE true
ON CONFLICT (user_id, book_hash, page, start_time) DO UPDATE SET
  duration = excluded.duration, total_pages = excluded.total_pages, ext = COALESCE(excluded.ext, stat_pages.ext),
  updated_at = excluded.updated_at, deleted_at = excluded.deleted_at
WHERE excluded.deleted_at IS NOT NULL OR (stat_pages.deleted_at IS NULL AND excluded.duration > stat_pages.duration);
