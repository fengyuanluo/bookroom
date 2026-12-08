---
name: bookroom-ecosystem-release
description: Coordinate cross-repository contract changes, shared golden test vectors, OpenAPI schema sync, go.work development vs go.mod release pinning, and release ordering across bookroom-sdk, BookRoom, bookroom-search, and BookRoom-Reader. Activate when modifying shared contracts, text normalization, or preparing a multi-repo release.
---

# BookRoom Ecosystem Contract & Release Workflow

The BookRoom ecosystem spans four repositories sharing a single OpenAPI schema SSoT and cross-language normalization/hashing vectors:
1. `bookroom-sdk` (Go zero-dependency core: `schema/common.openapi.yaml`, `protocol`, `relevance`, `netutil`, `ndjson`, `explore`, `provider`, `client`, `testdata/golden_vectors.json`)
2. `BookRoom` (Go server: `api/openapi.yaml` + `internal/library/testdata/golden_vectors.json`)
3. `bookroom-search` (Go search aggregator: `api/openapi.yaml`)
4. `BookRoom-Reader` (TypeScript/Tauri/Android client: `apps/readest-app/src/services/bookroom/contract.gen.ts` + `src/__tests__/services/search/golden_vectors.json`)

## Canonical Change & Release Order (Never Reverse)

1. **`bookroom-sdk` first**:
   - Edit `schema/common.openapi.yaml`, `protocol/`, `internal/textnorm/`, or `testdata/golden_vectors.json`.
   - Run `make check` and `make bench` inside `bookroom-sdk` (enforces `protocol/contract_test.go` reflection lock, 0-alloc `warm_ScorePrepared`, and zero third-party deps).
   - Tag `bookroom-sdk` (`vX.Y.Z`) and push before removing `go.work` overrides when cutting a standalone release.
2. **`BookRoom` & `bookroom-search` in parallel**:
   - During local workspace development, parent `/root/Coding/apps/go.work` overrides `bookroom-sdk` across both Go services—do NOT blindly run `go mod tidy` against an untagged local `bookroom-sdk` change!
   - Propagate schema changes via `sync-openapi`:
     - `BookRoom`: `go run ./cmd/sync-openapi -target ../BookRoom/api/openapi.yaml -exclude StreamFrame`
     - `bookroom-search`: `go run ./cmd/sync-openapi -target ../bookroom-search/api/openapi.yaml`
   - Run `make generate` and `make check` in both repos (if `bookroom-sdk/internal/textnorm` changed, check `NormalizerVersion` + parity tests in `BookRoom/internal/library` and `bookroom-search/internal/search`).
3. **`BookRoom-Reader` last**:
   - Copy updated `bookroom-sdk/testdata/golden_vectors.json` -> `apps/readest-app/src/__tests__/services/search/golden_vectors.json` whenever CJK/author/WorkKey rules change.
   - Regenerate TS contract from `BookRoom` & `bookroom-search` OpenAPI specs: `pnpm --filter @readest/readest-app generate:api` (`contract.gen.ts` is excluded in root `biome.json`).
   - Verify `pnpm --filter @readest/readest-app check:api`, `tsc --noEmit`, `biome check`, Vitest (`goldenVectorsParity.test.ts` + `workGrouping.test.ts`), and `pnpm build-web` (`out/sw.js` emitted).

## Ecosystem Parity Check Script

Run [`./scripts/check_ecosystem_parity.sh`](./scripts/check_ecosystem_parity.sh) to verify all cross-repo invariants in one command:

```bash
./.agents/skills/bookroom-ecosystem-release/scripts/check_ecosystem_parity.sh --help
./.agents/skills/bookroom-ecosystem-release/scripts/check_ecosystem_parity.sh --root /root/Coding/apps
```

This checks:
- Exact byte parity between `bookroom-sdk/testdata/golden_vectors.json` and `BookRoom-Reader/.../golden_vectors.json`, plus JSON validity of `BookRoom/internal/library/testdata/golden_vectors.json`.
- `sync-openapi -check` on both `BookRoom/api/openapi.yaml` (`-exclude StreamFrame`) and `bookroom-search/api/openapi.yaml`.
- `node apps/readest-app/scripts/generate-bookroom-contract.mjs --check` in `BookRoom-Reader`.
