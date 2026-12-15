-- +goose Up
-- Repair historical second-level Unix timestamps written by early serial ingestion code
-- (values in [1000000000, 2000000000] are epoch seconds, not milliseconds) across every
-- table touched by the serial version-switch path, and add the active-format partial index.

UPDATE works SET
  created_at = CASE WHEN created_at BETWEEN 1000000000 AND 2000000000 THEN created_at * 1000 ELSE created_at END,
  updated_at = CASE WHEN updated_at BETWEEN 1000000000 AND 2000000000 THEN updated_at * 1000 ELSE updated_at END
WHERE created_at BETWEEN 1000000000 AND 2000000000
   OR updated_at BETWEEN 1000000000 AND 2000000000;

UPDATE library_books SET
  created_at = CASE WHEN created_at BETWEEN 1000000000 AND 2000000000 THEN created_at * 1000 ELSE created_at END,
  updated_at = CASE WHEN updated_at BETWEEN 1000000000 AND 2000000000 THEN updated_at * 1000 ELSE updated_at END,
  superseded_at = CASE WHEN superseded_at BETWEEN 1000000000 AND 2000000000 THEN superseded_at * 1000 ELSE superseded_at END
WHERE created_at BETWEEN 1000000000 AND 2000000000
   OR updated_at BETWEEN 1000000000 AND 2000000000
   OR superseded_at BETWEEN 1000000000 AND 2000000000;

UPDATE books SET
  group_updated_at = CASE WHEN group_updated_at BETWEEN 1000000000 AND 2000000000 THEN group_updated_at * 1000 ELSE group_updated_at END,
  reading_status_updated_at = CASE WHEN reading_status_updated_at BETWEEN 1000000000 AND 2000000000 THEN reading_status_updated_at * 1000 ELSE reading_status_updated_at END,
  cover_updated_at = CASE WHEN cover_updated_at BETWEEN 1000000000 AND 2000000000 THEN cover_updated_at * 1000 ELSE cover_updated_at END,
  metadata_updated_at = CASE WHEN metadata_updated_at BETWEEN 1000000000 AND 2000000000 THEN metadata_updated_at * 1000 ELSE metadata_updated_at END,
  created_at = CASE WHEN created_at BETWEEN 1000000000 AND 2000000000 THEN created_at * 1000 ELSE created_at END,
  updated_at = CASE WHEN updated_at BETWEEN 1000000000 AND 2000000000 THEN updated_at * 1000 ELSE updated_at END,
  deleted_at = CASE WHEN deleted_at BETWEEN 1000000000 AND 2000000000 THEN deleted_at * 1000 ELSE deleted_at END,
  uploaded_at = CASE WHEN uploaded_at BETWEEN 1000000000 AND 2000000000 THEN uploaded_at * 1000 ELSE uploaded_at END,
  synced_at = CASE WHEN synced_at BETWEEN 1000000000 AND 2000000000 THEN synced_at * 1000 ELSE synced_at END
WHERE group_updated_at BETWEEN 1000000000 AND 2000000000
   OR reading_status_updated_at BETWEEN 1000000000 AND 2000000000
   OR cover_updated_at BETWEEN 1000000000 AND 2000000000
   OR metadata_updated_at BETWEEN 1000000000 AND 2000000000
   OR created_at BETWEEN 1000000000 AND 2000000000
   OR updated_at BETWEEN 1000000000 AND 2000000000
   OR deleted_at BETWEEN 1000000000 AND 2000000000
   OR uploaded_at BETWEEN 1000000000 AND 2000000000
   OR synced_at BETWEEN 1000000000 AND 2000000000;

UPDATE book_versions SET
  created_at = created_at * 1000
WHERE created_at BETWEEN 1000000000 AND 2000000000;

UPDATE serial_sources SET
  last_checked_at = CASE WHEN last_checked_at BETWEEN 1000000000 AND 2000000000 THEN last_checked_at * 1000 ELSE last_checked_at END,
  last_updated_at = CASE WHEN last_updated_at BETWEEN 1000000000 AND 2000000000 THEN last_updated_at * 1000 ELSE last_updated_at END
WHERE last_checked_at BETWEEN 1000000000 AND 2000000000
   OR last_updated_at BETWEEN 1000000000 AND 2000000000;

CREATE INDEX IF NOT EXISTS idx_library_books_format_active
  ON library_books (format, work_id)
  WHERE superseded_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS idx_library_books_format_active;
-- Historical second-level timestamp normalization is irreversible.
SELECT 1;
