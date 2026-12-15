# OpenAPI, Codegen, Architecture & SQLite Reference

## Architecture Boundaries (`internal/arch_test.go`)

`TestArchitectureBoundaries` parses every `.go` file AST and enforces hard compile boundaries:
1. Only `internal/api`, `internal/httpapi`, and `cmd/bookroom` may import `bookroom/internal/api`.
2. Packages under `internal/scrape/providers/*` MUST NOT import `bookroom/internal/store`, `bookroom/internal/httpapi`, `bookroom/internal/legado`, or `bookroom/internal/library`.
3. `internal/model` MUST NOT import `bookroom/internal/store`.
4. Domain/service packages MUST NOT import `github.com/gin-gonic/*`, `github.com/getkin/kin-openapi*`, or `github.com/oapi-codegen/*`.
5. Leaf utilities (`apperr`, `netutil`, `hash`, `searchrank`) MUST NOT depend on `store`, `library`, `legado`, `serial`, or `httpapi`.
6. Strict service DAG: `config` has zero internal imports; `readest`, `scrape`, `kosync`, `opds`, `stats`, `auth`, and `packager` forbid reverse dependencies on sibling services or `internal/httpapi` (only allowed lower layers such as `store`/`model`/`apperr`/`netutil` are imported).
7. `internal/legado*` MUST NOT import `httpapi`, `library`, `serial`, or `readest`.
8. ADR 0021 mechanical assertions: archived cross-repo SDK, old server proxy import path, and legacy third-party SSRF library imports are forbidden; the old proxy directory must not exist; `go.mod` must not contain retired dependencies; `ginCtx(` may appear only under `internal/httpapi`.
9. `internal/scrape/arch_test.go` additionally verifies provider packages stay flat with 1–2 non-test Go files.

## OpenAPI + `oapi-codegen`

- Contract file: `api/openapi.yaml` (`api/oapi-codegen.yaml` targets `internal/api/api.gen.go`, implementing `StrictServerInterface`).
- The former cross-repo shared SDK and its `sync-openapi` command were archived by ADR 0021; this repo's `api/openapi.yaml` is the single HTTP contract SSoT. `make check-generated` verifies generated Go matches spec and SQL without mutating the working tree.
- External `BookRoom-Reader` contract drift is checked separately with `node scripts/generate-bookroom-contract.mjs --check`.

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

- **Long-running paths (`internal/httpapi/server.go`)**: `POST /api/v1/books`, `/api/v1/books/import`, `/api/storage/objects/*`, `/api/v1/discover/search`, `/api/v1/discover/import`, `/api/v1/legado/sources/check`, `/api/v1/works/{workId}/{check-update,rescrape}`, `/api/v1/legado/rule-subs/{subId}/refresh`, and `GET/HEAD` book downloads extend HTTP read/write deadlines to `30m` via `http.NewResponseController` (wrappers implementing `Unwrap() http.ResponseWriter` preserve deadline control). SSE endpoints send keepalive heartbeats (12s for source check) and cancel upstream work on write failure/disconnect.
- **E2E tests**: Construct `e := newEnv(t, envOptions{...})` (real temporary SQLite + Gin router; inject fake HTTP providers or `httptest.Server` via `envOptions`), issue requests with `e.call(...)`, and assert responses with `e.expect(resp, wantStatus, &out)`.
