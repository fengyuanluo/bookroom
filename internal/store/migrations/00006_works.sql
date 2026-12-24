-- Multi-format works schema: orthogonal works (bibliographic metadata + cover + primary file),
-- library_books (physical files), user_work_states (work-level shelf/status/progress projection),
-- and work-keyed scrape_jobs.

-- +goose Up

CREATE TABLE works (
  id              TEXT PRIMARY KEY,
  primary_hash    TEXT NOT NULL,
  pinned_hash     TEXT,
  title           TEXT NOT NULL,
  authors         TEXT NOT NULL DEFAULT '[]',
  norm_title      TEXT NOT NULL DEFAULT '',
  norm_author     TEXT NOT NULL DEFAULT '',
  series          TEXT NOT NULL DEFAULT '',
  series_index    REAL,
  description     TEXT NOT NULL DEFAULT '',
  publisher       TEXT NOT NULL DEFAULT '',
  published       TEXT NOT NULL DEFAULT '',
  language        TEXT NOT NULL DEFAULT '',
  isbn            TEXT NOT NULL DEFAULT '',
  tags            TEXT NOT NULL DEFAULT '[]',
  work_type       TEXT NOT NULL DEFAULT 'unknown',
  webnovel        TEXT,
  cover_file      TEXT NOT NULL DEFAULT '',
  cover_hash      TEXT NOT NULL DEFAULT '',
  locked_fields   TEXT NOT NULL DEFAULT '[]',
  metadata_source TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL
);
CREATE INDEX works_created    ON works (created_at, id);
CREATE INDEX works_updated    ON works (updated_at, id);
CREATE INDEX works_title      ON works (title COLLATE NOCASE, id);
CREATE INDEX works_authors    ON works (authors COLLATE NOCASE, id);
CREATE INDEX works_worktype   ON works (work_type);
CREATE INDEX works_isbn       ON works (isbn) WHERE isbn != '';
CREATE INDEX works_norm_group ON works (norm_title, norm_author) WHERE norm_title != '' AND norm_author != '';

INSERT INTO works (
  id, primary_hash, pinned_hash, title, authors, norm_title, norm_author,
  series, series_index, description, publisher, published, language, isbn,
  tags, work_type, webnovel, cover_file, cover_hash, locked_fields,
  metadata_source, created_at, updated_at
)
SELECT
  'wk_' || hash, hash, NULL, title, authors, '', '',
  series, series_index, description, publisher, published, language, isbn,
  tags, work_type, webnovel, cover_file, cover_hash, locked_fields,
  metadata_source, created_at, updated_at
FROM library_books;

CREATE TABLE scrape_jobs_new (
  work_id     TEXT PRIMARY KEY REFERENCES works (id) ON DELETE CASCADE,
  status      TEXT NOT NULL,
  attempts    INTEGER NOT NULL DEFAULT 0,
  next_run_at INTEGER NOT NULL,
  last_error  TEXT NOT NULL DEFAULT '',
  updated_at  INTEGER NOT NULL
);
INSERT INTO scrape_jobs_new (work_id, status, attempts, next_run_at, last_error, updated_at)
SELECT 'wk_' || hash, status, attempts, next_run_at, last_error, updated_at
FROM scrape_jobs
WHERE EXISTS (SELECT 1 FROM works w WHERE w.id = 'wk_' || scrape_jobs.hash);
DROP TABLE scrape_jobs;
ALTER TABLE scrape_jobs_new RENAME TO scrape_jobs;
CREATE INDEX scrape_jobs_due ON scrape_jobs (status, next_run_at);

CREATE TABLE library_books_new (
  hash              TEXT PRIMARY KEY,
  work_id           TEXT NOT NULL REFERENCES works (id) ON DELETE RESTRICT,
  format            TEXT NOT NULL,
  size              INTEGER NOT NULL,
  file_name         TEXT NOT NULL,
  original_filename TEXT NOT NULL,
  filename_md5      TEXT NOT NULL,
  page_count        INTEGER,
  added_by          TEXT,
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL
);
INSERT INTO library_books_new (
  hash, work_id, format, size, file_name, original_filename, filename_md5,
  page_count, added_by, created_at, updated_at
)
SELECT
  hash, 'wk_' || hash, format, size, file_name, original_filename, filename_md5,
  page_count, added_by, created_at, updated_at
FROM library_books;
DROP TABLE library_books;
ALTER TABLE library_books_new RENAME TO library_books;
CREATE INDEX library_books_work         ON library_books (work_id, created_at DESC, hash);
CREATE INDEX library_books_format_work  ON library_books (format, work_id);
CREATE INDEX library_books_filename_md5 ON library_books (filename_md5);

CREATE TABLE user_work_states (
  user_id                   TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  work_id                   TEXT NOT NULL REFERENCES works (id) ON DELETE CASCADE,
  group_name                TEXT NOT NULL DEFAULT '',
  group_updated_at          INTEGER NOT NULL DEFAULT 0,
  reading_status            TEXT NOT NULL DEFAULT '',
  reading_status_updated_at INTEGER NOT NULL DEFAULT 0,
  progress                  TEXT,
  progress_book_hash        TEXT,
  last_read_at              INTEGER,
  updated_at                INTEGER NOT NULL,
  PRIMARY KEY (user_id, work_id)
);
CREATE INDEX user_work_states_shelf     ON user_work_states (user_id, group_name, work_id) WHERE group_name != '';
CREATE INDEX user_work_states_status    ON user_work_states (user_id, reading_status, work_id) WHERE reading_status != '';
CREATE INDEX user_work_states_last_read ON user_work_states (user_id, last_read_at DESC, work_id);

DROP INDEX IF EXISTS books_status_live;
CREATE INDEX IF NOT EXISTS kosync_links_book_hash ON kosync_links (book_hash);

INSERT INTO user_work_states (
  user_id, work_id, group_name, group_updated_at, reading_status, reading_status_updated_at,
  progress, progress_book_hash, last_read_at, updated_at
)
SELECT
  s.user_id,
  s.work_id,
  s.group_name,
  s.group_updated_at,
  s.reading_status,
  s.reading_status_updated_at,
  CASE
    WHEN s.c_valid = 1 AND (s.b_valid = 0 OR s.b_progress = s.c_progress OR COALESCE(s.c_updated_at, 0) >= COALESCE(s.b_updated_at, 0)) THEN s.c_progress
    WHEN s.b_valid = 1 THEN s.b_progress
    ELSE NULL
  END,
  CASE
    WHEN s.b_valid = 1 OR s.c_valid = 1 THEN s.book_hash
    ELSE NULL
  END,
  CASE
    WHEN s.c_valid = 1 AND (s.b_valid = 0 OR s.b_progress = s.c_progress OR COALESCE(s.c_updated_at, 0) >= COALESCE(s.b_updated_at, 0))
      THEN COALESCE(s.c_updated_at, s.b_updated_at)
    WHEN s.b_valid = 1 THEN s.b_updated_at
    ELSE NULL
  END,
  s.row_updated_at
FROM (
  SELECT
    b.user_id AS user_id,
    l.work_id AS work_id,
    b.book_hash AS book_hash,
    COALESCE(b.group_name, '') AS group_name,
    COALESCE(b.group_updated_at, 0) AS group_updated_at,
    COALESCE(b.reading_status, '') AS reading_status,
    COALESCE(b.reading_status_updated_at, 0) AS reading_status_updated_at,
    b.progress AS b_progress,
    b.updated_at AS b_updated_at,
    c.progress AS c_progress,
    c.updated_at AS c_updated_at,
    COALESCE(b.updated_at, l.updated_at) AS row_updated_at,
    CASE
      WHEN b.progress IS NOT NULL
        AND json_valid(b.progress)
        AND json_type(b.progress) = 'array'
        AND json_array_length(b.progress) = 2
        AND json_type(b.progress, '$[0]') IN ('integer', 'real')
        AND json_extract(b.progress, '$[0]') >= 0
        AND json_type(b.progress, '$[1]') IN ('integer', 'real')
        AND json_extract(b.progress, '$[1]') > 0
      THEN 1 ELSE 0
    END AS b_valid,
    CASE
      WHEN c.progress IS NOT NULL
        AND json_valid(c.progress)
        AND json_type(c.progress) = 'array'
        AND json_array_length(c.progress) = 2
        AND json_type(c.progress, '$[0]') IN ('integer', 'real')
        AND json_extract(c.progress, '$[0]') >= 0
        AND json_type(c.progress, '$[1]') IN ('integer', 'real')
        AND json_extract(c.progress, '$[1]') > 0
      THEN 1 ELSE 0
    END AS c_valid
  FROM books b
  JOIN library_books l ON l.hash = b.book_hash
  LEFT JOIN book_configs c ON c.user_id = b.user_id AND c.book_hash = b.book_hash AND c.deleted_at IS NULL
  WHERE b.deleted_at IS NULL AND l.format != 'CBR'
) s;

-- +goose Down
-- Reversible when works map 1:1 to library_books; aborts cleanly inside the transaction once multi-file works exist
-- so goose_db_version is never desynchronized from the physical schema.
CREATE TEMP TABLE _goose_down_00006_guard (blocked INTEGER NOT NULL);
-- +goose StatementBegin
CREATE TEMP TRIGGER _goose_down_00006_check
BEFORE INSERT ON _goose_down_00006_guard
WHEN NEW.blocked > 0
BEGIN
  SELECT RAISE(ABORT, '00006_works downgrade blocked: multi-file works exist');
END;
-- +goose StatementEnd
INSERT INTO _goose_down_00006_guard (blocked)
SELECT CASE WHEN COUNT(*) > COUNT(DISTINCT work_id) THEN 1 ELSE 0 END FROM library_books;
DROP TRIGGER _goose_down_00006_check;
DROP TABLE _goose_down_00006_guard;

CREATE TABLE library_books_old (
  hash              TEXT PRIMARY KEY,
  format            TEXT NOT NULL,
  size              INTEGER NOT NULL,
  file_name         TEXT NOT NULL,
  original_filename TEXT NOT NULL,
  filename_md5      TEXT NOT NULL,
  title             TEXT NOT NULL,
  authors           TEXT NOT NULL DEFAULT '[]',
  series            TEXT NOT NULL DEFAULT '',
  series_index      REAL,
  description       TEXT NOT NULL DEFAULT '',
  publisher         TEXT NOT NULL DEFAULT '',
  published         TEXT NOT NULL DEFAULT '',
  language          TEXT NOT NULL DEFAULT '',
  isbn              TEXT NOT NULL DEFAULT '',
  tags              TEXT NOT NULL DEFAULT '[]',
  page_count        INTEGER,
  work_type         TEXT NOT NULL DEFAULT 'unknown',
  webnovel          TEXT,
  cover_file        TEXT NOT NULL DEFAULT '',
  cover_hash        TEXT NOT NULL DEFAULT '',
  locked_fields     TEXT NOT NULL DEFAULT '[]',
  metadata_source   TEXT NOT NULL DEFAULT '',
  added_by          TEXT,
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL
);
INSERT INTO library_books_old (
  hash, format, size, file_name, original_filename, filename_md5,
  title, authors, series, series_index, description, publisher, published, language, isbn,
  tags, page_count, work_type, webnovel, cover_file, cover_hash, locked_fields,
  metadata_source, added_by, created_at, updated_at
)
SELECT
  l.hash, l.format, l.size, l.file_name, l.original_filename, l.filename_md5,
  w.title, w.authors, w.series, w.series_index, w.description, w.publisher, w.published, w.language, w.isbn,
  w.tags, l.page_count, w.work_type, w.webnovel, w.cover_file, w.cover_hash, w.locked_fields,
  w.metadata_source, l.added_by, l.created_at, w.updated_at
FROM library_books l
JOIN works w ON w.id = l.work_id;

CREATE TEMP TABLE _scrape_jobs_old AS
SELECT l.hash AS hash, s.status, s.attempts, s.next_run_at, s.last_error, s.updated_at
FROM scrape_jobs s
JOIN library_books l ON l.work_id = s.work_id;

-- NOTE: Down drops user_work_states without back-writing work-state changes into books;
-- books rows retain their own per-book group_name/reading_status/progress columns.
DROP TABLE user_work_states;
DROP TABLE scrape_jobs;
DROP TABLE library_books;
DROP TABLE works;

ALTER TABLE library_books_old RENAME TO library_books;
CREATE INDEX library_books_created         ON library_books (created_at, hash);
CREATE INDEX library_books_updated         ON library_books (updated_at, hash);
CREATE INDEX library_books_title           ON library_books (title COLLATE NOCASE, hash);
CREATE INDEX library_books_authors         ON library_books (authors COLLATE NOCASE, hash);
CREATE INDEX library_books_filename_md5    ON library_books (filename_md5);
CREATE INDEX library_books_worktype_format ON library_books (work_type, format);

CREATE TABLE scrape_jobs (
  hash        TEXT PRIMARY KEY REFERENCES library_books (hash) ON DELETE CASCADE,
  status      TEXT NOT NULL,
  attempts    INTEGER NOT NULL DEFAULT 0,
  next_run_at INTEGER NOT NULL,
  last_error  TEXT NOT NULL DEFAULT '',
  updated_at  INTEGER NOT NULL
);
INSERT INTO scrape_jobs (hash, status, attempts, next_run_at, last_error, updated_at)
SELECT hash, status, attempts, next_run_at, last_error, updated_at FROM _scrape_jobs_old;
DROP TABLE _scrape_jobs_old;
CREATE INDEX scrape_jobs_due ON scrape_jobs (status, next_run_at);

DROP INDEX IF EXISTS kosync_links_book_hash;
CREATE INDEX IF NOT EXISTS books_status_live ON books (user_id, reading_status, book_hash) WHERE deleted_at IS NULL;
