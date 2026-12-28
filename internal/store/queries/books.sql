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

-- name: PullBooksPage :many
SELECT * FROM books
WHERE user_id = sqlc.arg(user_id) AND synced_at > sqlc.arg(since)
  AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR book_hash = sqlc.narg(book) OR meta_hash = sqlc.narg(meta))
ORDER BY synced_at ASC, book_hash ASC
LIMIT sqlc.arg(lim);

-- name: CountBooksSinceAll :one
SELECT COUNT(*) FROM books
WHERE user_id = sqlc.arg(user_id) AND synced_at > sqlc.arg(since);

-- name: CountBooksSinceFiltered :one
SELECT COUNT(*) FROM books
WHERE user_id = sqlc.arg(user_id) AND synced_at > sqlc.arg(since)
  AND (book_hash = sqlc.narg(book) OR meta_hash = sqlc.narg(meta));

-- name: PullBooksPageAfter :many
SELECT * FROM (
SELECT * FROM (
  SELECT b.* FROM books b
  WHERE b.user_id = sqlc.arg(user_id) AND b.synced_at = sqlc.arg(since) AND b.book_hash > sqlc.arg(after_hash)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR b.book_hash = sqlc.narg(book) OR b.meta_hash = sqlc.narg(meta))
  ORDER BY b.book_hash ASC
  LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT b.* FROM books b
  WHERE b.user_id = sqlc.arg(user_id) AND b.synced_at > sqlc.arg(since)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR b.book_hash = sqlc.narg(book) OR b.meta_hash = sqlc.narg(meta))
  ORDER BY b.synced_at ASC, b.book_hash ASC
  LIMIT sqlc.arg(lim)
)
)
ORDER BY synced_at ASC, book_hash ASC
LIMIT sqlc.arg(lim);

-- name: BooksAtSyncedAt :many
SELECT * FROM books
WHERE user_id = sqlc.arg(user_id) AND synced_at = sqlc.arg(synced_at)
  AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR book_hash = sqlc.narg(book) OR meta_hash = sqlc.narg(meta))
ORDER BY book_hash
LIMIT sqlc.arg(lim);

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

-- name: MaxUserBookSyncedAt :one
SELECT CAST(COALESCE(MAX(synced_at), 0) AS INTEGER) FROM books WHERE user_id = ?;

-- name: BatchSetBookProgressIfOlder :exec
UPDATE books SET
  progress = (SELECT json_extract(j.value, '$.progress') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  updated_at = MAX(COALESCE(books.updated_at, 0), COALESCE(CAST((SELECT json_extract(j.value, '$.updated_at') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1) AS INTEGER), 0)),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE books.user_id = sqlc.arg(user_id)
  AND books.book_hash IN (SELECT key FROM json_each(sqlc.arg(items)) WHERE type = 'object')
  AND books.deleted_at IS NULL
  AND (
    books.updated_at IS NULL
    OR EXISTS (
      SELECT 1 FROM json_each(sqlc.arg(items)) AS j
      WHERE j.key = books.book_hash
        AND j.type = 'object'
        AND (
          (json_extract(j.value, '$.updated_at') IS NOT NULL
           AND CAST(json_extract(j.value, '$.updated_at') AS INTEGER) >= books.updated_at)
          OR (CAST(json_extract(j.value, '$.allow_expected_match') AS INTEGER) = 1
              AND books.progress IS json_extract(j.value, '$.expected_progress'))
        )
    )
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
  group_id = (SELECT json_extract(j.value, '$.group_id') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  group_name = (SELECT json_extract(j.value, '$.group_name') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  group_updated_at = (SELECT json_extract(j.value, '$.clock') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE books.user_id = sqlc.arg(user_id)
  AND books.book_hash IN (SELECT key FROM json_each(sqlc.arg(items)) WHERE type = 'object');

-- name: BatchSetBookReadingStatus :exec
UPDATE books SET
  reading_status = (SELECT json_extract(j.value, '$.reading_status') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  reading_status_updated_at = (SELECT json_extract(j.value, '$.clock') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE books.user_id = sqlc.arg(user_id)
  AND books.book_hash IN (SELECT key FROM json_each(sqlc.arg(items)) WHERE type = 'object');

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
  group_id = (SELECT json_extract(j.value, '$.group_id') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  group_name = (SELECT json_extract(j.value, '$.group_name') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  group_updated_at = (SELECT json_extract(j.value, '$.group_updated_at') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  reading_status = (SELECT json_extract(j.value, '$.reading_status') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  reading_status_updated_at = (SELECT json_extract(j.value, '$.reading_status_updated_at') FROM json_each(sqlc.arg(items)) AS j WHERE j.key = books.book_hash AND j.type = 'object' LIMIT 1),
  synced_at = MAX(CAST(sqlc.arg(synced_at) AS INTEGER), books.synced_at + 1)
WHERE books.user_id = sqlc.arg(user_id)
  AND books.book_hash IN (SELECT key FROM json_each(sqlc.arg(items)) WHERE type = 'object')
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

-- name: PullConfigsPage :many
-- Oldest-first page by effective timestamp max(c.updated_at, c.deleted_at); each UNION ALL arm owns
-- exactly one effective-timestamp source so a tombstone whose updated_at is small cannot crowd
-- live rows out of an arm's pre-limit (books.sql PR #18 review fix). Arm 1 owns rows where
-- updated_at >= deleted_at (or deleted_at IS NULL); arm 2 owns rows where deleted_at > updated_at.
SELECT * FROM (
SELECT * FROM (
  SELECT c.* FROM book_configs c
  WHERE c.user_id = sqlc.arg(user_id) AND c.updated_at > CAST(sqlc.arg(since) AS INTEGER)
    AND (c.deleted_at IS NULL OR c.updated_at >= c.deleted_at)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c.book_hash = sqlc.narg(book) OR c.meta_hash = sqlc.narg(meta))
  ORDER BY c.updated_at ASC, c.book_hash ASC LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT c.* FROM book_configs c
  WHERE c.user_id = sqlc.arg(user_id) AND c.deleted_at > CAST(sqlc.arg(since) AS INTEGER)
    AND c.deleted_at > COALESCE(c.updated_at, 0)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c.book_hash = sqlc.narg(book) OR c.meta_hash = sqlc.narg(meta))
  ORDER BY c.deleted_at ASC, c.book_hash ASC LIMIT sqlc.arg(lim)
)
)
ORDER BY MAX(COALESCE(updated_at, 0), COALESCE(deleted_at, 0)) ASC, book_hash ASC
LIMIT sqlc.arg(lim);

-- name: PullConfigsPageAfter :many
SELECT * FROM (
SELECT * FROM (
  SELECT c.* FROM book_configs c
  WHERE c.user_id = sqlc.arg(user_id) AND c.updated_at = CAST(sqlc.arg(since) AS INTEGER) AND c.book_hash > sqlc.arg(after_hash)
    AND (c.deleted_at IS NULL OR c.updated_at >= c.deleted_at)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c.book_hash = sqlc.narg(book) OR c.meta_hash = sqlc.narg(meta))
  ORDER BY c.book_hash ASC LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT c.* FROM book_configs c
  WHERE c.user_id = sqlc.arg(user_id) AND c.updated_at > CAST(sqlc.arg(since) AS INTEGER)
    AND (c.deleted_at IS NULL OR c.updated_at >= c.deleted_at)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c.book_hash = sqlc.narg(book) OR c.meta_hash = sqlc.narg(meta))
  ORDER BY c.updated_at ASC, c.book_hash ASC LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT c.* FROM book_configs c
  WHERE c.user_id = sqlc.arg(user_id) AND c.deleted_at = CAST(sqlc.arg(since) AS INTEGER) AND c.book_hash > sqlc.arg(after_hash)
    AND c.deleted_at > COALESCE(c.updated_at, 0)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c.book_hash = sqlc.narg(book) OR c.meta_hash = sqlc.narg(meta))
  ORDER BY c.book_hash ASC LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT c.* FROM book_configs c
  WHERE c.user_id = sqlc.arg(user_id) AND c.deleted_at > CAST(sqlc.arg(since) AS INTEGER)
    AND c.deleted_at > COALESCE(c.updated_at, 0)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c.book_hash = sqlc.narg(book) OR c.meta_hash = sqlc.narg(meta))
  ORDER BY c.deleted_at ASC, c.book_hash ASC LIMIT sqlc.arg(lim)
)
)
ORDER BY MAX(COALESCE(updated_at, 0), COALESCE(deleted_at, 0)) ASC, book_hash ASC
LIMIT sqlc.arg(lim);

-- name: ConfigsAtEffective :many
-- Tie completion for rows at effective timestamp; split by indexable updated_at/deleted_at arms so
-- SQLite can use book_configs_updated / book_configs_deleted rather than a full scan.
SELECT * FROM (
  SELECT c.* FROM book_configs c
  WHERE c.user_id = sqlc.arg(user_id)
    AND c.updated_at = CAST(sqlc.arg(effective_at) AS INTEGER)
    AND (c.deleted_at IS NULL OR c.updated_at >= c.deleted_at)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c.book_hash = sqlc.narg(book) OR c.meta_hash = sqlc.narg(meta))
  UNION ALL
  SELECT c.* FROM book_configs c
  WHERE c.user_id = sqlc.arg(user_id)
    AND c.deleted_at = CAST(sqlc.arg(effective_at) AS INTEGER)
    AND c.deleted_at > COALESCE(c.updated_at, 0)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR c.book_hash = sqlc.narg(book) OR c.meta_hash = sqlc.narg(meta))
)
ORDER BY book_hash
LIMIT sqlc.arg(lim);

-- name: PullNotesPage :many
SELECT * FROM (
SELECT * FROM (
  SELECT n.* FROM book_notes n
  WHERE n.user_id = sqlc.arg(user_id) AND n.updated_at > CAST(sqlc.arg(since) AS INTEGER)
    AND (n.deleted_at IS NULL OR n.updated_at >= n.deleted_at)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n.book_hash = sqlc.narg(book) OR n.meta_hash = sqlc.narg(meta))
  ORDER BY n.updated_at ASC, n.book_hash ASC, n.id ASC LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT n.* FROM book_notes n
  WHERE n.user_id = sqlc.arg(user_id) AND n.deleted_at > CAST(sqlc.arg(since) AS INTEGER)
    AND n.deleted_at > COALESCE(n.updated_at, 0)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n.book_hash = sqlc.narg(book) OR n.meta_hash = sqlc.narg(meta))
  ORDER BY n.deleted_at ASC, n.book_hash ASC, n.id ASC LIMIT sqlc.arg(lim)
)
)
ORDER BY MAX(COALESCE(updated_at, 0), COALESCE(deleted_at, 0)) ASC, book_hash ASC, id ASC
LIMIT sqlc.arg(lim);

-- name: PullNotesPageAfter :many
SELECT * FROM (
SELECT * FROM (
  SELECT n.* FROM book_notes n
  WHERE n.user_id = sqlc.arg(user_id) AND n.updated_at = CAST(sqlc.arg(since) AS INTEGER)
    AND (n.book_hash > sqlc.arg(after_hash) OR (n.book_hash = sqlc.arg(after_hash) AND n.id > sqlc.arg(after_id)))
    AND (n.deleted_at IS NULL OR n.updated_at >= n.deleted_at)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n.book_hash = sqlc.narg(book) OR n.meta_hash = sqlc.narg(meta))
  ORDER BY n.book_hash ASC, n.id ASC LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT n.* FROM book_notes n
  WHERE n.user_id = sqlc.arg(user_id) AND n.updated_at > CAST(sqlc.arg(since) AS INTEGER)
    AND (n.deleted_at IS NULL OR n.updated_at >= n.deleted_at)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n.book_hash = sqlc.narg(book) OR n.meta_hash = sqlc.narg(meta))
  ORDER BY n.updated_at ASC, n.book_hash ASC, n.id ASC LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT n.* FROM book_notes n
  WHERE n.user_id = sqlc.arg(user_id) AND n.deleted_at = CAST(sqlc.arg(since) AS INTEGER)
    AND (n.book_hash > sqlc.arg(after_hash) OR (n.book_hash = sqlc.arg(after_hash) AND n.id > sqlc.arg(after_id)))
    AND n.deleted_at > COALESCE(n.updated_at, 0)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n.book_hash = sqlc.narg(book) OR n.meta_hash = sqlc.narg(meta))
  ORDER BY n.book_hash ASC, n.id ASC LIMIT sqlc.arg(lim)
)
UNION ALL
SELECT * FROM (
  SELECT n.* FROM book_notes n
  WHERE n.user_id = sqlc.arg(user_id) AND n.deleted_at > CAST(sqlc.arg(since) AS INTEGER)
    AND n.deleted_at > COALESCE(n.updated_at, 0)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n.book_hash = sqlc.narg(book) OR n.meta_hash = sqlc.narg(meta))
  ORDER BY n.deleted_at ASC, n.book_hash ASC, n.id ASC LIMIT sqlc.arg(lim)
)
)
ORDER BY MAX(COALESCE(updated_at, 0), COALESCE(deleted_at, 0)) ASC, book_hash ASC, id ASC
LIMIT sqlc.arg(lim);

-- name: NotesAtEffective :many
-- Tie completion split by indexable updated_at/deleted_at arms (see ConfigsAtEffective).
SELECT * FROM (
  SELECT n.* FROM book_notes n
  WHERE n.user_id = sqlc.arg(user_id)
    AND n.updated_at = CAST(sqlc.arg(effective_at) AS INTEGER)
    AND (n.deleted_at IS NULL OR n.updated_at >= n.deleted_at)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n.book_hash = sqlc.narg(book) OR n.meta_hash = sqlc.narg(meta))
  UNION ALL
  SELECT n.* FROM book_notes n
  WHERE n.user_id = sqlc.arg(user_id)
    AND n.deleted_at = CAST(sqlc.arg(effective_at) AS INTEGER)
    AND n.deleted_at > COALESCE(n.updated_at, 0)
    AND ((sqlc.narg(book) IS NULL AND sqlc.narg(meta) IS NULL) OR n.book_hash = sqlc.narg(book) OR n.meta_hash = sqlc.narg(meta))
)
ORDER BY book_hash, id
LIMIT sqlc.arg(lim);

-- name: BatchUpsertBooks :exec
INSERT INTO books (
  user_id, book_hash, meta_hash, format, title, source_title, original_filename, author, group_id, group_name,
  group_updated_at, tags, progress, reading_status, reading_status_updated_at, cover_hash, cover_updated_at,
  page_count, metadata, metadata_updated_at, created_at, updated_at, deleted_at, uploaded_at, synced_at
)
SELECT
  json_extract(j.value, '$.user_id'), json_extract(j.value, '$.book_hash'), json_extract(j.value, '$.meta_hash'),
  json_extract(j.value, '$.format'), json_extract(j.value, '$.title'), json_extract(j.value, '$.source_title'),
  json_extract(j.value, '$.original_filename'), json_extract(j.value, '$.author'), json_extract(j.value, '$.group_id'),
  json_extract(j.value, '$.group_name'), json_extract(j.value, '$.group_updated_at'), json_extract(j.value, '$.tags'),
  json_extract(j.value, '$.progress'), json_extract(j.value, '$.reading_status'),
  json_extract(j.value, '$.reading_status_updated_at'), json_extract(j.value, '$.cover_hash'),
  json_extract(j.value, '$.cover_updated_at'), json_extract(j.value, '$.page_count'),
  json_extract(j.value, '$.metadata'), json_extract(j.value, '$.metadata_updated_at'),
  json_extract(j.value, '$.created_at'), json_extract(j.value, '$.updated_at'), json_extract(j.value, '$.deleted_at'),
  json_extract(j.value, '$.uploaded_at'), json_extract(j.value, '$.synced_at')
FROM json_each(sqlc.arg(items)) AS j
WHERE true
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

-- name: BatchUpsertConfigs :exec
INSERT INTO book_configs (
  user_id, book_hash, meta_hash, location, xpointer, progress, rsvp_position, search_config, view_settings,
  tts_packs, created_at, updated_at, deleted_at
)
SELECT
  json_extract(j.value, '$.user_id'), json_extract(j.value, '$.book_hash'), json_extract(j.value, '$.meta_hash'),
  json_extract(j.value, '$.location'), json_extract(j.value, '$.xpointer'), json_extract(j.value, '$.progress'),
  json_extract(j.value, '$.rsvp_position'), json_extract(j.value, '$.search_config'),
  json_extract(j.value, '$.view_settings'), json_extract(j.value, '$.tts_packs'),
  json_extract(j.value, '$.created_at'), json_extract(j.value, '$.updated_at'), json_extract(j.value, '$.deleted_at')
FROM json_each(sqlc.arg(items)) AS j
WHERE true
ON CONFLICT (user_id, book_hash) DO UPDATE SET
  meta_hash = excluded.meta_hash, location = excluded.location, xpointer = excluded.xpointer,
  progress = excluded.progress, rsvp_position = excluded.rsvp_position, search_config = excluded.search_config,
  view_settings = excluded.view_settings, tts_packs = excluded.tts_packs, updated_at = excluded.updated_at,
  deleted_at = excluded.deleted_at;

-- name: BatchUpsertNotes :exec
INSERT INTO book_notes (
  user_id, book_hash, id, meta_hash, type, cfi, xpointer0, xpointer1, page, text, style, color, note, global,
  ink, crosspoint, created_at, updated_at, deleted_at
)
SELECT
  json_extract(j.value, '$.user_id'), json_extract(j.value, '$.book_hash'), json_extract(j.value, '$.id'),
  json_extract(j.value, '$.meta_hash'), json_extract(j.value, '$.type'), json_extract(j.value, '$.cfi'),
  json_extract(j.value, '$.xpointer0'), json_extract(j.value, '$.xpointer1'), json_extract(j.value, '$.page'),
  json_extract(j.value, '$.text'), json_extract(j.value, '$.style'), json_extract(j.value, '$.color'),
  json_extract(j.value, '$.note'), json_extract(j.value, '$.global'), json_extract(j.value, '$.ink'),
  json_extract(j.value, '$.crosspoint'), json_extract(j.value, '$.created_at'),
  json_extract(j.value, '$.updated_at'), json_extract(j.value, '$.deleted_at')
FROM json_each(sqlc.arg(items)) AS j
WHERE true
ON CONFLICT (user_id, book_hash, id) DO UPDATE SET
  meta_hash = excluded.meta_hash, type = excluded.type, cfi = excluded.cfi, xpointer0 = excluded.xpointer0,
  xpointer1 = excluded.xpointer1, page = excluded.page, text = excluded.text, style = excluded.style,
  color = excluded.color, note = excluded.note, global = excluded.global, ink = excluded.ink,
  crosspoint = excluded.crosspoint, created_at = excluded.created_at, updated_at = excluded.updated_at,
  deleted_at = excluded.deleted_at;
