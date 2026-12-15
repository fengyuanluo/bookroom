---
name: bookroom-ecosystem-release
description: Coordinate BookRoom OpenAPI contract changes, generated code drift checks, golden test vectors in internal/library/testdata, and external BookRoom Reader TypeScript contract parity. Activate when modifying api/openapi.yaml, shared wire semantics, text normalization, or preparing a release.
---

# BookRoom Contract & Release Workflow

ADR 0021 archived the former cross-repo shared Go SDK and external aggregation search service. BookRoom is the single Server HTTP contract source of truth:

1. `BookRoom` (this repo): `api/openapi.yaml` is the sole OpenAPI SSoT; `api/oapi-codegen.yaml` generates `internal/api/api.gen.go`; `internal/library/testdata/golden_vectors.json` stores hashing/CJK/WorkKey golden vectors; `internal/searchrank` and `internal/model` carry shared algorithms.
2. `BookRoom-Reader` (external TypeScript/Tauri/Android client): `apps/readest-app/src/services/bookroom/contract.gen.ts` is generated from this repo's `api/openapi.yaml` via `scripts/generate-bookroom-contract.mjs`, and `src/__tests__/services/search/golden_vectors.json` mirrors the hashing/CJK vectors when applicable.

## Canonical Change & Release Order (Never Reverse)

1. **Change the BookRoom SSoT first**:
   - Edit `api/openapi.yaml` with backward-compatible additions only (oasdiff breaking-change gate runs in CI).
   - Add/update unit tests and, when normalization/hash/WorkKey rules change, `internal/library/testdata/golden_vectors.json` plus the consuming tests in `internal/library` / `internal/searchrank`.
   - Run `make generate` and `make check` (`vet`, `gofmt`, `check-drift`, read-only `check-generated`, race tests) in this repo. Do not hand-edit generated files.
2. **Update external BookRoom Reader contract last**:
   - In the sibling `BookRoom-Reader` repo, regenerate `contract.gen.ts` via `pnpm --filter @readest/readest-app generate:api` (or the repo's `scripts/generate-bookroom-contract.mjs`).
   - Mirror hashing/CJK golden vectors into `apps/readest-app/src/__tests__/services/search/golden_vectors.json` when the shared algorithm changed, and update the TS normalization/WorkKey parity tests.
   - Verify `pnpm --filter @readest/readest-app check:api`, `tsc --noEmit`, `biome check`, relevant Vitest suites, and `pnpm build-web` (`out/sw.js` emitted).
3. **Deploy order**:
   - Server is a pure API service (ADR 0021); Web is an independent Next.js `standalone` container with same-domain reverse-proxy routing (`/api/v1/*`, `/api/sync*`, `/api/storage/*`, `/auth/v1/*`, `/kosync/*`, `/opds/*`, `/healthz`, `/openapi.json` to Go).
   - Deploy backward-compatible server changes before or alongside clients that consume new optional fields; never require clients to remove fields before server rollout.

## Ecosystem Parity Check Script

Run [`./scripts/check_ecosystem_parity.sh`](./scripts/check_ecosystem_parity.sh) to verify single-repo SSoT and Reader contract drift:

```bash
./.agents/skills/bookroom-ecosystem-release/scripts/check_ecosystem_parity.sh --help
./.agents/skills/bookroom-ecosystem-release/scripts/check_ecosystem_parity.sh --root /root/Coding/apps
```

This checks:
- `internal/library/testdata/golden_vectors.json` is valid JSON and includes the expected vector groups.
- `api/openapi.yaml` exists and parses (operation count reported when Python is available).
- `BookRoom-Reader` `scripts/generate-bookroom-contract.mjs --check` confirms `contract.gen.ts` matches this repo's `api/openapi.yaml`.
