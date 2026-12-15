# AGENTS.md

BookRoom：Go + Gin + SQLite 的自托管书库服务端，兼容 Readest 云契约、KOSync 与 OPDS 1.2，并内置 Legado 3.x 文本书源引擎。先读 `docs/architecture.md`、`docs/adr/0021-slim-v2-architecture.md` 与 `GLOSSARY.md`。

## 必须遵守

- **`api/openapi.yaml` 是唯一接口真相源**：先改规格（只做向后兼容新增），再执行 `make generate`，最后实现 `internal/httpapi`。**绝不手改** `internal/api/api.gen.go` 或 `internal/store/db/*`。跨仓共享 Go SDK 已按 ADR 0021 归档，禁止重新引入。
- **外部协议线格式禁止破坏**：Readest 兼容端点（`/api/sync*`、`/api/storage/*`、`/auth/v1/*`）、`/kosync/*`、`/opds*` 由客户端决定；Readest 合并逻辑位于 `internal/readest/merge.go`（与上游 `v0.12.26` `pages/api/sync.ts` 同名对照，禁止对 `INV-1.1` / `1.5(a)` / `1.6` 做单边 CRDT 分叉，详见 `docs/compatibility.md`）。
- **严格分层边界（`internal/arch_test.go` 守卫）**：handler 调服务只传 `rc(ctx)`（`ginCtx(` 仅允许出现在 `internal/httpapi`）；服务只返回 `apperr`；`internal/model` 保持 **100% 脱离 `internal/api` / Gin**；`internal/scrape/providers/*` 禁止 import `internal/store`、`internal/httpapi`、`internal/legado`、`internal/library`；严格 DAG 禁止服务层反向依赖。ADR 0021 机械禁止退役代理目录与 `go.mod` 中的退役依赖。
- **v2 架构（ADR 0021/0022）**：服务端是纯 API 服务，不托管 Web 静态文件；Web 由独立 Next.js standalone 容器同域分流。旧跨域代理与推荐搜索路由返回 `410 Gone` + `problem+json`。不可信 Legado 规则只在 `legado-worker` 子进程执行（`GOMEMLIMIT` + RSS 看门狗），受信源仅由 `BOOKROOM_TRUSTED_SOURCE_HOSTS` 精确放行。
- **性能与内存门禁**：相关性搜索 `listRelevance` 严禁把 `works.norm_title` 喂给 `internal/searchrank`（仅传原始 `works.title`），改动后必须通过 `TestListRelevanceAllocationBudget`（`go test -count=1 ./internal/library -run '^TestListRelevanceAllocationBudget$'`）与 `make bench` 2 万书基准。
- **安全与 SSRF / 完整性 / 缓存不变量**：刮削、Legado 引擎、外部导入与封面代理拨号统一经 `internal/netutil` 守卫；`Storage.Put` 与 `POST /api/v1/books/import` 对同 `partialMD5` 但 `size`/`full_sha256` 冲突强制返回 `409 Conflict`；封面响应（`/api/v1/books/{hash}/cover`、`/opds/books/{hash}/cover`）保持 `Cache-Control: private`（仅 `?v=` 命中非空 `coverHash` 时返回 `immutable`）。
- **元数据源治理**：28 个内置源通过嵌入 `scrape.BaseProvider` 与 `RegisterSimple`/`RegisterConfigured` 自注册，保留 `EnvLookupFunc(cfg)` 兼容性；密钥仅从环境变量注入，严禁写入 SQLite 或硬编码。
- **决策与术语**：新架构取舍写 `docs/adr/NNNN-*.md`；术语变更同步 `GLOSSARY.md`（只写术语不写实现）。

## 命令

```bash
make generate        # 规格或 SQL 改动后
make test            # 全部测试
make check           # 提交前：vet、gofmt、退役依赖/文档漂移（check-drift）、生成代码只读校验、race 测试
make bench           # 两万本书列表与同步基准
```

## 验证

- 端点改动：在 `internal/httpapi` 写端到端测试（`newEnv` + `e.call` + `e.expect`），外部服务用 `httptest` 假冒。
- 合并规则改动：在 `internal/readest/merge_test.go` 覆盖新分支。
- 查询改动：运行 `go test -count=1 ./internal/library -run '^TestListRelevanceAllocationBudget$'` 与 `make bench`。
- 架构改动：运行 `go test -race -count=1 ./internal -run TestArch`。

## Agent Skills 目录（`.agents/skills/`）

当前仓库内置 5 个 Agent Skills（使用端 2 个 + 开发端 3 个），详见 [`docs/agent-skills.md`](docs/agent-skills.md)。

| Skill | 角色 | 用途 |
|---|---|---|
| [`bookroom-library`](.agents/skills/bookroom-library/SKILL.md) | 使用端 | 登录、检索、上传/导入、作品管理、统计、设备密钥、刮削探测与 Legado 发现 API 调用 |
| [`bookroom-ops`](.agents/skills/bookroom-ops/SKILL.md) | 使用端/运维 | `serve`/`import`/`user`/`backup` CLI、`BOOKROOM_*` 环境变量、Docker/Caddy、28 源与客户端接入 |
| [`bookroom-dev-api-and-db`](.agents/skills/bookroom-dev-api-and-db/SKILL.md) | 开发端 | OpenAPI SSoT、`make generate`、`mapper_model.go`、`arch_test` 与 goose/sqlc/Tx 模式 |
| [`bookroom-dev-sync-and-perf`](.agents/skills/bookroom-dev-sync-and-perf/SKILL.md) | 开发端 | Readest/KOSync 不变量、`token_version`/`revoked_jtis`、`listRelevance` 零退化、`BaseProvider`、`internal/netutil` 与 Fuzz 门禁 |
| [`bookroom-ecosystem-release`](.agents/skills/bookroom-ecosystem-release/SKILL.md) | 开发端 | 单仓 OpenAPI 契约发布、金向量与外部 Reader 契约零漂移巡检脚本 |
