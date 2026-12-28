-- name: BumpUserTokenVersion :execrows
UPDATE users SET token_version = token_version + 1, updated_at = ? WHERE id = ?;

-- name: SetUserPasswordAndBumpTokenVersion :execrows
UPDATE users SET password_hash = ?, token_version = token_version + 1, updated_at = ? WHERE id = ?;

-- name: InsertRefreshTokenWithJTI :exec
INSERT INTO refresh_tokens (token_hash, user_id, expires_at, created_at, access_jti, access_expires_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: TakeRefreshTokenForLogout :one
DELETE FROM refresh_tokens WHERE token_hash = ? RETURNING user_id, expires_at, access_jti, access_expires_at;

-- name: GetRefreshTokenExpiry :one
SELECT user_id, expires_at, access_jti, access_expires_at FROM refresh_tokens WHERE token_hash = ?;

-- name: InsertRevokedJTI :exec
INSERT INTO revoked_jtis (jti, expires_at) VALUES (?, ?)
ON CONFLICT(jti) DO UPDATE SET expires_at = CASE
  WHEN excluded.expires_at > revoked_jtis.expires_at THEN excluded.expires_at
  ELSE revoked_jtis.expires_at
END;

-- name: ListActiveRevokedJTIs :many
SELECT jti, expires_at FROM revoked_jtis WHERE expires_at > ?;

-- name: GetRevokedJTI :one
SELECT expires_at FROM revoked_jtis WHERE jti = ?;

-- name: DeleteExpiredRevokedJTIs :exec
DELETE FROM revoked_jtis WHERE expires_at <= ?;
