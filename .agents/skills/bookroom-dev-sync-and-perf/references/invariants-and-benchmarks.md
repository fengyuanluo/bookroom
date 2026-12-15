# Sync, Performance, Provider & Fuzz Reference

## 1. Benchmark & Allocation Gates

Run before and after any `internal/library` or `internal/readest` query optimization:

```bash
# 20k-book benchmarks (library + readest)
make bench

# Compare before vs after
go test ./internal/library ./internal/readest -run '^$' -bench . -benchtime 50x -benchmem -count=3 > new.bench
benchstat old.bench new.bench

# Strict allocation regression gate (requires non-race build; ~26.8k allocs / ~2.45 MB nominal)
go test -count=1 -v ./internal/library -run '^TestListRelevanceAllocationBudget$'
```

Budget thresholds in `internal/library/relevance_alloc_test.go`:
- `AllocsPerOp() <= 33000` (pre-opt baseline was `~80,000`)
- `AllocedBytesPerOp() <= 3100000` (pre-opt baseline was `~8 MB`)
- Keep `const relevanceCandSelectCols = w.id, w.title, w.authors, w.series, w.description, w.isbn, w.tags, (w.cover_file != ''), w.created_at` free of `norm_title`! `buildRelevancePreFilterArms` uses `store.NormWorkTitle(q)` against indexed `w.norm_title` (`00012_works_norm_indexes.sql`), while `ScorePrepared` ALWAYS scores raw `r.title` via `internal/searchrank`.

## 2. Five Pure Fuzz Targets

| Target | Package / File | Scope |
|---|---|---|
| `FuzzValidateAndParseEPUB` | `internal/library/fuzz_archives_test.go` | ZIP container/OPF XML parsing & ZIP bomb bounds |
| `FuzzValidateAndParseCBZ` | `internal/library/fuzz_archives_test.go` | CBZ archive validation & `ComicInfo.xml` |
| `FuzzValidateAndParseCBR` | `internal/library/fuzz_archives_test.go` | CBR archive validation |
| `FuzzSafeObjectKeyName` | `internal/readest/fuzz_storage_test.go` | Storage key traversal, backslash, NUL & `%`-encoding rejection |
| `FuzzKosyncPureParsers` | `internal/kosync/fuzz_parsers_test.go` | Document ID validation & `progress` JSON page parsing |

Run short smoke fuzzing:
```bash
go test ./internal/library -run=^$ -fuzz=FuzzValidateAndParseEPUB -fuzztime=5s
go test ./internal/library -run=^$ -fuzz=FuzzValidateAndParseCBZ -fuzztime=5s
go test ./internal/library -run=^$ -fuzz=FuzzValidateAndParseCBR -fuzztime=5s
go test ./internal/readest -run=^$ -fuzz=FuzzSafeObjectKeyName -fuzztime=5s
go test ./internal/kosync -run=^$ -fuzz=FuzzKosyncPureParsers -fuzztime=5s
```

## 3. Metadata Provider Scaffold (`internal/scrape/base.go`)

For standard `BOOKROOM_<ID>_ENABLED` toggleable providers:

```go
func init() { scrape.RegisterSimple(descriptor, New) }

type Provider struct {
    scrape.BaseProvider
    c *scrape.HTTPClient
}

func New(enabled bool) *Provider {
    p := &Provider{}
    p.BaseProvider, p.c = scrape.NewBase(descriptor, enabled, defaultBase, "")
    return p
}
```

Rules when adding/updating a provider:
- Embed `scrape.BaseProvider` (inherits `ID`, `Name`, `WorkType`, `Descriptor`, `ResetPause`, `SetHTTPClient`, `applyRuntime`, and canonical `Enabled()` messages for both standard `"disabled by BOOKROOM_..."` and `RiskScraping` `"scraping; enable with BOOKROOM_... at your own risk"`).
- Use `scrape.RegisterConfigured` + `rc.ResolveBase(envVar, defaultBase)` for custom settings (`country`, `language`, `contact`, API keys/tokens, `BOOKROOM_<ID>_URL`).
- If the test field is named `Endpoint` (e.g. `anilist`, `hardcover`, `wikidata`, `wikisource`), implement `func (p *Provider) SetBaseURL(u string) { p.Endpoint = u }`.
- Keep `c *scrape.HTTPClient` on `Provider` so package tests (`p.c.SetHTTPClient(...)`, `p.c.SetRateLimit(...)`) compile cleanly, and keep `internal/scrape/registry.go:EnvLookupFunc(cfg)` working for legacy config fields.
- Pass ALL secret values into `NewBase(..., secrets...)` so `HTTPClient` redacts them in `AuthError`/`UpstreamError`/`PauseError`. Blank-import new packages in `internal/scrape/all/`.

## 4. `internal/netutil` SSRF & Redirect Invariants

- `internal/netutil` is the single in-repo SSRF guard (zero third-party dependencies). Policies set `AllowLoopback: false`, `AllowPrivate: false`, `AllowCGNAT: false`; `AllowInternalNames` stays off by default; `TrustedHosts` are validated with `netutil.ValidateTrustedHost` (rejects loopback/link-local/private/CGNAT/`localhost`).
- Redirect handling uses `netutil.RedirectPolicy{MaxRedirects: 5, BlockCredentialedDowngrade: true, StripHeadersOnCrossOrigin: ...}`. Consumers: `internal/scrape/client.go`, `internal/legado/fetcher`, `internal/httpapi/import_fetch.go`, and Legado cover/source fetch. Preserve cross-origin stripping of `X-Goog-Api-Key`, `Authorization`, `Cookie`, `Referer`, and `X-Upstream-Authorization`.
- Only `BOOKROOM_TRUSTED_SOURCE_HOSTS` may pass `TrustedHosts` for `is_trusted` Legado sources; never globally enable private/loopback dialing.
- The retired server proxy package and its routes must remain absent (`410 Gone`, ADR 0021); do not route new code through a proxy package.

## 5. Key Migration & Regression Test References

- Auth token revocation: `00010_auth_token_version.sql`, `00011_revoked_jtis.sql`, `internal/auth/session_revocation_test.go`.
- Integrity collision guard (`409` on `Storage.Put` & `ImportBook`): `00009_library_integrity.sql`, `internal/library/integrity_search_w1_test.go`, `internal/httpapi/integrity_upload_import_test.go`.
- Readest CRDT & clock skew: `internal/readest/crdt_property_test.go`, `internal/readest/clock_clamp_test.go`, `internal/readest/sync_pull_pagination_test.go`.
- KOSync anti-regression: `internal/kosync/progress_property_test.go`.
- Legado/serial structure: `00013_legado_and_serials.sql`, `00015_legado_book_vars.sql`, `00020_legado_source_sort_columns.sql`, `internal/legado/corpus_test.go`, `internal/legadoworker/supervisor_test.go`.
