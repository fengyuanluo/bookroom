---
name: bookroom-library
description: Operate a running BookRoom library server via its REST API to authenticate, search and filter works, upload or import books by URL, manage shelves and covers, view reading stats, test metadata providers, mint KOReader/OPDS device keys, and use Legado discovery/book sources. Activate when interacting with a live BookRoom server or automating library operations.
---

# BookRoom Library Operations (Consumer)

Use the native `/api/v1` endpoints with Bearer JWT tokens (`Authorization: Bearer <accessToken>`). Every native API error uses RFC 9457 `application/problem+json` (`type: "/problems/<code>"`).

## Helper Script

Use [`./scripts/bookroom_api.sh`](./scripts/bookroom_api.sh) for common API calls without hand-crafting headers:

```bash
export BOOKROOM_URL="https://library.example.com"
export BOOKROOM_USER="admin"
export BOOKROOM_PASSWORD="<password>"

./.agents/skills/bookroom-library/scripts/bookroom_api.sh --help
export BOOKROOM_TOKEN=$(./.agents/skills/bookroom-library/scripts/bookroom_api.sh login | jq -r .accessToken)

./.agents/skills/bookroom-library/scripts/bookroom_api.sh search "三体"
./.agents/skills/bookroom-library/scripts/bookroom_api.sh shelves
./.agents/skills/bookroom-library/scripts/bookroom_api.sh upload ./book.epub "小说/科幻"
./.agents/skills/bookroom-library/scripts/bookroom_api.sh import-url "https://example.com/book.epub"
./.agents/skills/bookroom-library/scripts/bookroom_api.sh works <workId>
./.agents/skills/bookroom-library/scripts/bookroom_api.sh stats summary
./.agents/skills/bookroom-library/scripts/bookroom_api.sh scrape-test bangumi
./.agents/skills/bookroom-library/scripts/bookroom_api.sh devices list
```

## Critical API Guardrails

1. **Always set an explicit `User-Agent` (avoid Python `urllib` default)**: Reverse proxies or WAFs in front of BookRoom frequently reject `Python-urllib/...` with `403 Forbidden` (especially on `DELETE`). Prefer `curl` or explicitly pass `User-Agent: BookRoom-Client/1.0`.
2. **Respect `409 Conflict` integrity & work-ownership errors — NEVER auto-retry**:
   - `POST /api/v1/books`, `POST /api/v1/books/import`, and `PUT /api/storage/objects/{token}` verify `partialMD5`, byte `size`, and `full_sha256`. A `409 Conflict` means a different file collides on `partialMD5`, or a target `workId` already owns the hash differently, or a CBR work cannot materialize into Readest. Surface the `detail` / `error` to the user and stop.
3. **Cover cache busting & thumbnailing (`coverHash`)**:
   - Request covers with `/api/v1/books/{hash}/cover?v=<coverHash>&w=320`.
   - Allowed `w` values: `1..2048`, snapped server-side to `{160, 320, 640}` buckets; oversized/bomb images return `422`.
   - Responses carry `Cache-Control: private, max-age=31536000, immutable` when `?v=` matches non-empty `coverHash` (otherwise `private, max-age=300`).
4. **Confirm before `DELETE`**:
   - `DELETE /api/v1/books/{hash}` permanently deletes a single physical file (and drops empty parent works).
   - `DELETE /api/v1/works/{workId}` permanently deletes an entire work and ALL attached files.
   - Always confirm target `hash`/`workId` and scope with the user before sending any `DELETE` request.
5. **Single-use refresh tokens**: `POST /api/v1/auth/refresh` rotates and invalidates the presented `refreshToken` atomically. Persist the newly returned pair before issuing further refreshes.
6. **Legado discovery & retired routes**: use `/api/v1/discover/*` for multi-source SSE search and book import, and `/api/v1/legado/*` (admin) for source management/validation. Old cross-domain proxy and recommended search-source routes were retired by ADR 0021 and return `410 Gone`; do not treat old external aggregation guidance as current API.

## Detailed Reference

See [`./references/api-cheatsheet.md`](./references/api-cheatsheet.md) for the full `/api/v1` parameter cheatsheet, upload/import semantics, pagination cursors, and protocol auth differences.
