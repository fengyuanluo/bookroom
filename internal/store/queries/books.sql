-- name: GetBooksByHashes :many
SELECT * FROM books WHERE user_id = ? AND book_hash IN (sqlc.slice(hashes));

-- name: GetBook :one
SELECT * FROM books WHERE user_id = ? AND book_hash = ?;

-- name: LiveUserWorkFiles :many
SELECT sqlc.embed(b), l.work_id, c.progress AS cfg_progress, c.updated_at AS cfg_updated_at, c.deleted_at AS cfg_deleted_at
FROM books b
JOIN library_books l ON l.hash = b.book_hash
LEFT JOIN book_configs c ON c.user_id = b.user_id AND c.book_hash = b.book_hash
WHERE b.user_id = sqlc.arg(user_id) AND b.deleted_at IS NULL AND l.format != 'CBR'
  AND l.work_id IN (sqlc.slice(work_ids));

-- name: SyncSiblingBookState :exec
UPDATE books SET
  group_id = sqlc.narg(group_id),
  group_name = sqlc.narg(group_name),
  group_updated_at = sqlc.narg(group_updated_at),
  reading_status = sqlc.narg(reading_status),
  reading_status_updated_at = sqlc.narg(reading_status_updated_at),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE user_id = sqlc.arg(user_id) AND book_hash = sqlc.arg(book_hash) AND deleted_at IS NULL;

-- name: UpsertBook :exec
INSERT INTO books (
  user_id, book_hash, meta_hash, format, title, source_title, original_filename, author, group_id, group_name,
  group_updated_at, tags, progress, reading_status, reading_status_updated_at, cover_hash, cover_updated_at,
  page_count, metadata, metadata_updated_at, created_at, updated_at, deleted_at, uploaded_at, synced_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, book_hash) DO UPDATE SET
  meta_hash = excluded.meta_hash, format = excluded.format, title = excluded.title,
  source_title = excluded.source_title, original_filename = excluded.original_filename, author = excluded.author,
  group_id = excluded.group_id, group_name = excluded.group_name, group_updated_at = excluded.group_updated_at,
  tags = excluded.tags, progress = excluded.progress, reading_status = excluded.reading_status,
  reading_status_updated_at = excluded.reading_status_updated_at, cover_hash = excluded.cover_hash,
  cover_updated_at = excluded.cover_updated_at, page_count = excluded.page_count, metadata = excluded.metadata,
  metadata_updated_at = excluded.metadata_updated_at, created_at = excluded.created_at,
  updated_at = excluded.updated_at, deleted_at = excluded.deleted_at, uploaded_at = excluded.uploaded_at,
  synced_at = MAX(excluded.synced_at, books.synced_at + 1);

-- name: PullBooks :many
SELECT * FROM books
WHERE user_id = sqlc.arg(user_id) AND synced_at > sqlc.arg(since)
  AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR book_hash = sqlc.narg(book) OR meta_hash = sqlc.narg(meta))
ORDER BY synced_at DESC;

-- name: PullBooksPage :many
SELECT * FROM books
WHERE user_id = sqlc.arg(user_id) AND synced_at > sqlc.arg(since)
  AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR book_hash = sqlc.narg(book) OR meta_hash = sqlc.narg(meta))
ORDER BY synced_at ASC
LIMIT sqlc.arg(lim);

-- name: BooksAtSyncedAt :many
SELECT * FROM books
WHERE user_id = sqlc.arg(user_id) AND synced_at = sqlc.arg(synced_at)
  AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR book_hash = sqlc.narg(book) OR meta_hash = sqlc.narg(meta));

-- name: SetBookProgressIfOlder :exec
UPDATE books SET
  progress = sqlc.arg(progress),
  updated_at = MAX(COALESCE(updated_at, 0), COALESCE(sqlc.narg(updated_at), 0)),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE user_id = sqlc.arg(user_id)
  AND book_hash = sqlc.arg(book_hash)
  AND deleted_at IS NULL
  AND (
    updated_at IS NULL
    OR (sqlc.narg(updated_at) IS NOT NULL AND sqlc.narg(updated_at) >= updated_at)
    OR (CAST(sqlc.arg(allow_expected_match) AS INTEGER) = 1 AND progress IS sqlc.narg(expected_progress))
  );

-- name: PropagateWorkMetadata :exec
UPDATE books SET
  title = sqlc.arg(title),
  author = sqlc.arg(author),
  tags = sqlc.narg(tags),
  metadata = sqlc.narg(metadata),
  metadata_updated_at = sqlc.narg(now),
  cover_hash = CASE
    WHEN CAST(sqlc.arg(cover_mode) AS INTEGER) = 1 THEN sqlc.narg(cover_hash)
    WHEN CAST(sqlc.arg(cover_mode) AS INTEGER) = -1 THEN NULL
    ELSE cover_hash
  END,
  cover_updated_at = CASE
    WHEN CAST(sqlc.arg(cover_mode) AS INTEGER) = 1 THEN sqlc.narg(cover_updated_at)
    WHEN CAST(sqlc.arg(cover_mode) AS INTEGER) = -1 THEN sqlc.narg(now)
    ELSE cover_updated_at
  END,
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE book_hash IN (SELECT hash FROM library_books WHERE work_id = sqlc.arg(work_id))
  AND NOT (user_id = sqlc.arg(except_user) AND book_hash = sqlc.arg(except_hash));

-- name: TombstoneLibraryBook :exec
UPDATE books SET
  deleted_at = sqlc.arg(now),
  updated_at = MAX(COALESCE(updated_at, 0), COALESCE(sqlc.arg(now), 0)),
  synced_at = MAX(COALESCE(sqlc.arg(now), 0), books.synced_at + 1)
WHERE book_hash = sqlc.arg(book_hash) AND deleted_at IS NULL;

-- name: TombstoneWorkBooks :exec
UPDATE books SET
  deleted_at = sqlc.arg(now),
  updated_at = MAX(COALESCE(updated_at, 0), COALESCE(sqlc.arg(now), 0)),
  synced_at = MAX(COALESCE(sqlc.arg(now), 0), books.synced_at + 1)
WHERE book_hash IN (SELECT hash FROM library_books WHERE work_id = sqlc.arg(work_id)) AND deleted_at IS NULL;

-- name: SetBookGroup :execrows
UPDATE books SET
  group_id = sqlc.narg(group_id),
  group_name = sqlc.narg(group_name),
  group_updated_at = sqlc.narg(clock),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE user_id = sqlc.arg(user_id) AND book_hash = sqlc.arg(book_hash);

-- name: SetBookReadingStatus :execrows
UPDATE books SET
  reading_status = sqlc.narg(reading_status),
  reading_status_updated_at = sqlc.narg(clock),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE user_id = sqlc.arg(user_id) AND book_hash = sqlc.arg(book_hash);

-- name: BatchSetBookGroup :exec
UPDATE books SET
  group_id = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".group_id'),
  group_name = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".group_name'),
  group_updated_at = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".clock'),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE books.user_id = sqlc.arg(user_id)
  AND json_type(sqlc.arg(items), '$."' || books.book_hash || '"') IS NOT NULL;

-- name: BatchSetBookReadingStatus :exec
UPDATE books SET
  reading_status = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".reading_status'),
  reading_status_updated_at = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".clock'),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE books.user_id = sqlc.arg(user_id)
  AND json_type(sqlc.arg(items), '$."' || books.book_hash || '"') IS NOT NULL;

-- name: SetWorkLiveBooksGroup :execrows
UPDATE books SET
  group_id = sqlc.narg(group_id),
  group_name = sqlc.narg(group_name),
  group_updated_at = sqlc.narg(clock),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE user_id = sqlc.arg(user_id) AND deleted_at IS NULL
  AND book_hash IN (
    SELECT l.hash FROM library_books l
    WHERE l.work_id = sqlc.arg(work_id) AND l.superseded_at IS NULL AND l.format != 'CBR'
  );

-- name: BatchSyncSiblingBookStates :exec
UPDATE books SET
  group_id = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".group_id'),
  group_name = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".group_name'),
  group_updated_at = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".group_updated_at'),
  reading_status = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".reading_status'),
  reading_status_updated_at = json_extract(sqlc.arg(items), '$."' || books.book_hash || '".reading_status_updated_at'),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE books.user_id = sqlc.arg(user_id)
  AND json_type(sqlc.arg(items), '$."' || books.book_hash || '"') IS NOT NULL
  AND books.deleted_at IS NULL;

-- name: DistinctUserShelves :many
SELECT DISTINCT group_name FROM books
WHERE user_id = sqlc.arg(user_id) AND deleted_at IS NULL AND group_name IS NOT NULL AND group_name != '';

-- name: BooksByGroupNames :many
SELECT b.book_hash, b.group_name, b.group_updated_at, COALESCE(l.work_id, '') AS work_id
FROM books b
LEFT JOIN library_books l ON l.hash = b.book_hash
WHERE b.user_id = sqlc.arg(user_id) AND b.deleted_at IS NULL AND b.group_name IN (sqlc.slice(names));

-- name: GetConfigsByHashes :many
SELECT * FROM book_configs WHERE user_id = ? AND book_hash IN (sqlc.slice(hashes));

-- name: GetConfig :one
SELECT * FROM book_configs WHERE user_id = ? AND book_hash = ?;

-- name: UpsertConfig :exec
INSERT INTO book_configs (
  user_id, book_hash, meta_hash, location, xpointer, progress, rsvp_position, search_config, view_settings,
  tts_packs, created_at, updated_at, deleted_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, book_hash) DO UPDATE SET
  meta_hash = excluded.meta_hash, location = excluded.location, xpointer = excluded.xpointer,
  progress = excluded.progress, rsvp_position = excluded.rsvp_position, search_config = excluded.search_config,
  view_settings = excluded.view_settings, tts_packs = excluded.tts_packs, updated_at = excluded.updated_at,
  deleted_at = excluded.deleted_at;

-- name: PullConfigs :many
SELECT c1.* FROM book_configs c1
WHERE c1.user_id = sqlc.arg(user_id) AND c1.updated_at > sqlc.arg(since)
  AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c1.book_hash = sqlc.narg(book) OR c1.meta_hash = sqlc.narg(meta))
UNION
SELECT c2.* FROM book_configs c2
WHERE c2.user_id = sqlc.arg(user_id) AND c2.deleted_at > sqlc.arg(since)
  AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c2.book_hash = sqlc.narg(book) OR c2.meta_hash = sqlc.narg(meta))
ORDER BY updated_at DESC;

-- name: GetNotesByIDs :many
SELECT * FROM book_notes WHERE user_id = ? AND id IN (sqlc.slice(ids));

-- name: UpsertNote :exec
INSERT INTO book_notes (
  user_id, book_hash, id, meta_hash, type, cfi, xpointer0, xpointer1, page, text, style, color, note, global,
  ink, crosspoint, created_at, updated_at, deleted_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, book_hash, id) DO UPDATE SET
  meta_hash = excluded.meta_hash, type = excluded.type, cfi = excluded.cfi, xpointer0 = excluded.xpointer0,
  xpointer1 = excluded.xpointer1, page = excluded.page, text = excluded.text, style = excluded.style,
  color = excluded.color, note = excluded.note, global = excluded.global, ink = excluded.ink,
  crosspoint = excluded.crosspoint, created_at = excluded.created_at, updated_at = excluded.updated_at,
  deleted_at = excluded.deleted_at;

-- name: PullNotes :many
SELECT n1.* FROM book_notes n1
WHERE n1.user_id = sqlc.arg(user_id) AND n1.updated_at > sqlc.arg(since)
  AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n1.book_hash = sqlc.narg(book) OR n1.meta_hash = sqlc.narg(meta))
UNION
SELECT n2.* FROM book_notes n2
WHERE n2.user_id = sqlc.arg(user_id) AND n2.deleted_at > sqlc.arg(since)
  AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n2.book_hash = sqlc.narg(book) OR n2.meta_hash = sqlc.narg(meta))
ORDER BY updated_at DESC;
