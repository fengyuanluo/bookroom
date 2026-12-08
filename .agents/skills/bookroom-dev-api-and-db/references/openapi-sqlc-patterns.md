# OpenAPI, Codegen, Architecture & SQLite Reference

## Architecture Boundaries (`internal/arch_test.go`)

`TestArchitectureBoundaries` parses every `.go` file AST and enforces 4 hard compile boundaries:
1. Only `internal/api`, `internal/httpapi`, and `cmd/bookroom` may import `bookroom/internal/api`. Domain/service packages (`model`, `library`, `scrape`, `readest`, `kosync`, `opds`, `stats`, `auth`, `proxy`, `store`, `apperr`, `config`) are forbidden.
2. Packages under `internal/scrape/providers/*` MUST NOT import `bookroom/internal/library`.
3. `internal/model` MUST NOT import `bookroom/internal/store`.
4. Domain/service packages MUST NOT import `github.com/gin-gonic/*`, `github.com/getkin/kin-openapi*`, or `github.com/oapi-codegen/*`.

## OpenAPI + `oapi-codegen` + `sdk/sync-openapi`

- Contract file: `api/openapi.yaml` (`api/oapi-codegen.yaml` targets `internal/api/api.gen.go`, implementing `StrictServerInterface`).
- Contract sync check (`Makefile`):
  ```bash
  (cd ../bookroom-sdk && go run ./cmd/sync-openapi -check -target /root/Coding/apps/BookRoom/api/openapi.yaml -exclude StreamFrame)
  ```
- Native `/api/v1/*` routes pass through `kin-openapi` spec validation middleware (`internal/httpapi/server.go`); non-native compatibility routes (`/api/sync*`, `/api/storage/*`, `/auth/v1/*`, `/kosync/*`, `/opds*`) skip strict schema validation to tolerate real-world client quirks and validate in handlers/services.

## `internal/model` <-> `internal/api` Mapping (`internal/httpapi/mapper_model.go`)

- `internal/model` structs intentionally declare fields in the **exact alphabetical order** of oapi-codegen's generated `internal/api` structs. When a struct pair has identical field types (no differing named enums or slice clones required), use direct Go struct conversion (`api.QuotaInfo(q)`).
- Always deep-clone slices/maps exposed back to `httpapi` (`slices.Clone`, `cloneSlicePtr`, `maps.Copy`) so concurrent handlers cannot mutate cached domain slices.
- Use `mapPtr`, `mapPtrEnum`, `mapSlice`, and `mapPtrSlice` instead of hand-written nil-check loops.

## SQLite Storage, `sqlc` & Goose Idioms (`internal/store/store.go`, `sqlc.yaml`)

- **Dual pools**:
  - `Store.W` / `Store.WQ`: single connection (`SetMaxOpenConns(1)`) opened with `&_txlock=immediate` so `Store.Tx(ctx, func(q *db.Queries) error)` begins `BEGIN IMMEDIATE` and never hits `SQLITE_BUSY` mid-transaction on lock upgrade.
  - `Store.R` / `Store.Q`: `max(4, NumCPU())` connections under WAL with `busy_timeout(10000)`, `journal_mode(WAL)`, `synchronous(NORMAL)`, `foreign_keys(1)`, `cache_size(-32000)`.
- **Dynamic read caching**: `Store.QueryRead(ctx, sql, args...)` caches up to `maxReadStmtCache = 256` prepared statements on `R` under `stmtMu` (`RWMutex`), ideal for parameterized filters in `internal/library/query.go` and `explore.go`.
- **`sqlc.yaml`**: points `schema: internal/store/migrations`, `queries: internal/store/queries`, outputs `internal/store/db` with `emit_pointers_for_null_types: true` and `emit_empty_slices: true`. Remember: never mix positional `?` and `sqlc.arg(name)` in one SQL statement.
- **SQLite exceptions**: Documented in `docs/adr/0003-sqlite-only.md`. Dynamic queries belong in `library/query.go`, `library/explore.go`, and `readest/storage.go` with strict parameter binding.

## Handler & E2E Test Template

- **Long-running paths (`internal/httpapi/server.go:305`)**: `POST /api/v1/books`, `/api/v1/books/import`, `/api/storage/objects/*`, `/api/opds/proxy`, `/api/search-source/proxy`, and `GET/HEAD` book downloads extend HTTP read/write deadlines to `30m` via `http.NewResponseController` (note: wrappers implementing `Unwrap() http.ResponseWriter` preserve deadline control).
- **E2E tests**: Construct `e := newEnv(t, envOptions{...})` (real temporary SQLite + Gin router; inject fake HTTP providers or `httptest.Server` via `envOptions`), issue requests with `e.call(...)`, and assert responses with `e.expect(resp, wantStatus, &out)`.
