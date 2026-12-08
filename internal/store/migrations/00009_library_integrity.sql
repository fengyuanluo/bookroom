-- +goose Up
ALTER TABLE library_books ADD COLUMN full_sha256 TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE library_books DROP COLUMN full_sha256;
