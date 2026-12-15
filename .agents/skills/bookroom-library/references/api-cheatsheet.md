# BookRoom API Cheatsheet (Verified Against `api/openapi.yaml`)

## Authentication & Tokens

| Method & Path | Security | Notes |
|---|---|---|
| `POST /api/v1/auth/login` | `[]` | Body: `{"username","password"}` (email accepted). Returns `accessToken` (1h), single-use `refreshToken` (30d), `user`. |
| `POST /api/v1/auth/refresh` | `[]` | Body: `{"refreshToken"}`. Atomically rotates and deletes the presented token. |
| `POST /api/v1/auth/logout` | default Bearer | Revokes the refresh token (if passed) and persists access-token `jti` into `revoked_jtis`. |
| `GET /api/v1/me` / `PUT /api/v1/me/password` | default Bearer | Changing password bumps `users.token_version`, revoking all tokens immediately. |
| `GET/POST /api/v1/devices` / `DELETE /api/v1/devices/{deviceId}` | default Bearer | Mints one-time device key for KOReader `/kosync` and `/opds` Basic Auth. |

> **Client UA Note**: When scripting against reverse-proxied or Cloudflare-protected instances, explicitly set a non-empty `User-Agent` header (e.g. `curl -A 'BookRoom-Client/1.0' ...`). Python `urllib`'s default `Python-urllib/...` agent is commonly blocked (`403`) on `DELETE` endpoints.

## Books, Search, Works, & Shelves

- **List / Search Works**: `GET /api/v1/books`
  - Query params: `q`, `precision` (strict match mode), `shelf`, `recursive` (`true` matches sub-shelves), `tag`, `format` (`EPUB`, `PDF`, `CBZ`, `TXT`, ...), `status` (`unread`, `reading`, `finished`, `abandoned`), `workType`, `sort`, `order`, `sources`, `stream`, `cursor`, `limit` (`<= 500`, default `50`).
  - Pass `nextCursor` verbatim as `cursor`; changing `sort`/`order` invalidates the cursor (`400`).
- **Upload Book**: `POST /api/v1/books` (`multipart/form-data`: `file` required; optional `workId`, `shelf`, `metadata`, `cover`).
  - Deduplicates by `partialMD5` (`201` on create, `200` on idempotent match).
  - Returns **`409 Conflict`** if explicit `workId` conflicts with an existing owner work or if `partialMD5` matches an existing file whose `size` or `full_sha256` differs (`INV-2.1`).
- **Import by URL**: `POST /api/v1/books/import` (`application/json`: `url` required; optional `coverUrl`, `headers`, `filename`, `format`, `expectedHash`, `workId`, `shelf`, `readingStatus`, `materialize`, `metadata`).
  - `X-Upstream-Authorization` is supported on proxy/import routes; sending the BookRoom Bearer token itself in `X-Upstream-Authorization` is rejected (`400`).
  - Returns **`409 Conflict`** on `partialMD5`/`size`/`full_sha256` collision or upstream `409`.
- **Single File**:
  - `GET /api/v1/books/{hash}` — book projection centered on `{hash}`.
  - `PATCH /api/v1/books/{hash}` (`admin`) — updates metadata (`BookMetadataPatch`) and locks modified fields.
  - `PUT /api/v1/books/{hash}/state` — updates user shelf (`null` clears) and `readingStatus`.
  - `GET /api/v1/books/{hash}/file` — downloads original bytes with HTTP `Range` / `206` (`30m` server timeout).
  - `GET /api/v1/books/{hash}/cover?v=<coverHash>&w=<width>` — `w` in `1..2048` snaps to `{160, 320, 640}` buckets; bombs (`>8192px` dim or `>25M` pixels) return `422`. `Cache-Control: private, max-age=31536000, immutable` when `?v=` matches `coverHash`, else `private, max-age=300`.
  - `DELETE /api/v1/books/{hash}` (`admin`) — deletes that physical file only (cleans up empty work; confirm before running!).
- **Multi-Format Works (`admin`)**:
  - `GET /api/v1/works/{workId}` (`wk_<32hex>`), `PUT /api/v1/works/{workId}/primary` (`{"hash"}`), `POST /api/v1/books/{hash}/move` (`{"targetWorkId": null|"wk_..."}`), `GET /api/v1/works/duplicates`, `POST /api/v1/works/merge`, `DELETE /api/v1/works/{workId}` (deletes ALL files in the work; confirm before running!).
- **Shelves & Tags**: `GET /api/v1/shelves`, `POST /api/v1/shelves/rename`, `GET /api/v1/tags`.

## Metadata Scrape & Explore / Search

- `POST /api/v1/books/{hash}/metadata/search`, `POST /api/v1/books/{hash}/metadata/apply` (`admin`), `POST /api/v1/books/{hash}/metadata/refresh`.
- `GET /api/v1/metadata/providers`, `PATCH /api/v1/metadata/providers/{providerId}` (`admin`, non-secret settings only; secrets return `400`, missing credentials return `409`), `PUT /api/v1/metadata/providers/order` (`admin`), `POST /api/v1/metadata/providers/{providerId}/test` (`admin`, isolated diagnostic probe), `DELETE /api/v1/metadata/providers/{providerId}/pause` (`admin`).
- `GET /api/v1/sources` (always returns local `"library"`); old recommended/external search-source routes were retired by ADR 0021 and return `410 Gone`.
- `GET /api/v1/explore/catalog`, `GET /api/v1/explore/sources/{sourceId}/kinds`, `POST /api/v1/explore/sources/{sourceId}/action`, `GET /api/v1/explore/books` (local library explore).
- **Legado Discovery (`/api/v1/discover/*`)**: `GET /api/v1/discover/catalog`, `GET /api/v1/discover/sources/{sourceId}/kinds`, `GET /api/v1/discover/books`, `GET /api/v1/discover/book`, `GET /api/v1/discover/search` (SSE multi-source search), `GET /api/v1/discover/cover`, `POST /api/v1/discover/import` (EPUB3 serial / TXT snapshot / file download; optional SSE progress).
- **Legado Admin (`/api/v1/legado/*`, admin token)**: source CRUD/summary/groups/batch/export, two-stage import preview/commit, `POST /api/v1/legado/sources/check` (SSE validation; `deep`/`quick`/`search_only`), RuleSub subscriptions and replace-rule management.

## Reading Stats

- `GET /api/v1/stats/summary`, `GET /api/v1/stats/daily`, `GET /api/v1/stats/books` — query params: `from`, `to` (`YYYY-MM-DD`), `tz` (IANA timezone, e.g. `Asia/Shanghai`), `limit` (on `/books`).

## Companion Sync & Discovery Protocols

| Protocol | Prefix | Auth | Purpose |
|---|---|---|---|
| Readest Sync | `/api/sync`, `/api/sync/replicas`, `/api/sync/replica-keys`, `/api/sync/vocabulary` | Bearer JWT | Readest cloud sync (`v0.12.26`), HLC CRDT config, vocabulary |
| Readest Storage | `/api/storage/*` | Bearer JWT; `/objects/{token}` uses signed URL token | Signed PUT/GET object grants (`409` on book hash/sha256 mismatch) |
| GoTrue Subset | `/auth/v1/token`, `/auth/v1/logout`, `/auth/v1/user` | Password / refresh / Bearer | `readest.koplugin` auth compatibility |
| KOReader Sync | `/kosync/*` | `x-auth-user` + `x-auth-key` (`md5(deviceKey)`) | Syncs reading progress; bridges EPUB XPointer with Readest |
| OPDS 1.2 | `/opds`, `/opds/books`, `/opds/shelves`, `/opds/tags`, `/opds/search` | HTTP Basic (user + password or device key) | Atom catalogs (25 works/page, Range acquisitions, `?v=&w=` covers) |
