-- +goose Up
CREATE TABLE user_hidden_shelves (
  user_id    TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  path       TEXT NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (user_id, path)
);

-- +goose Down
DROP TABLE user_hidden_shelves;
