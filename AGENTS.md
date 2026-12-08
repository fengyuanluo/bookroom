# AGENTS.md

BookRoom：Go + Gin + SQLite 的自托管书库服务端，兼容 Readest 云契约、KOSync 与 OPDS 1.2。先读 `docs/architecture.md` 与 `GLOSSARY.md`。

## 必须遵守

- **`api/openapi.yaml` 是接口唯一真相源**：先改规格（只做向后兼容新增），再同步 `bookroom-sdk/schema/common.openapi.yaml` 与执行 `make generate`，最后实现 `internal/httpapi`。**绝不手改** `internal/api/api.gen.go` 或 `internal/store/db/*`。
- **外部协议线格式禁止破坏**：Readest 兼容端点（`/api/sync*`、`/api/storage/*`、`/auth/v1/*`）、`/kosync/*`、`/opds*` 由客户端决定；Readest 合并逻辑位于 `internal/readest/merge.go`（与上游 `v0.12.26` `pages/api/sync.ts` 同名对照，禁止对 `INV-1.1` / `1.5(a)` / `1.6` 做单边 CRDT 分叉，详见 `docs/compatibility.md`）。
- **严格分层边界（`internal/arch_test.go` 守卫）**：handler 调服务只传 `rc(ctx)`（不逃逸 `*gin.Context`）；服务只返回 `apperr`；`internal/model` 保持 **100% 脱离 `internal/api` / Gin**；元数据子包禁止 import `internal/library`。
- **生态工作区与 SDK 同步**：本地联合开发通过父级 `../go.work` 挂载 `../bookroom-sdk`；修改共享 Schema 或 `relevance`/`netutil`/`protocol` 后，必须跑通 `make check-contract`（`sync-openapi -check -target api/openapi.yaml -exclude StreamFrame`）并验证 `BookRoom-Reader/apps/readest-app` 契约零漂移。
- **性能与内存门禁**：相关性搜索 `listRelevance` 严禁把 `works.norm_title` 喂给 `bookroom-sdk/relevance`（仅传原始 `works.title`），改动后必须通过 `TestListRelevanceAllocationBudget` 与 `make bench` 2 万书基准。
- **安全与 SSRF / 完整性 / 缓存不变量**：代理与刮削拨号统一经 `bookroom-sdk/netutil` 守卫；`Storage.Put` 与 `POST /api/v1/books/import` 对同 `partialMD5` 但 `size`/`full_sha256` 冲突强制返回 `409 Conflict`；封面响应（`/api/v1/books/{hash}/cover`、`/opds/books/{hash}/cover`）保持 `Cache-Control: private`（仅 `?v=` 命中非空 `coverHash` 时返回 `immutable`）。
- **元数据源治理**：28 个内置源通过嵌入 `scrape.BaseProvider` 与 `RegisterSimple`/`RegisterConfigured` 自注册，保留 `EnvLookupFunc(cfg)` 兼容性；密钥仅从环境变量注入，严禁写入 SQLite 或硬编码。
- **决策与术语**：新架构取舍写 `docs/adr/NNNN-*.md`；术语变更同步 `GLOSSARY.md`（只写术语不写实现）。

## 命令

```bash
make generate        # 规格或 SQL 改动后
make test            # 全部测试
make check           # 提交前：vet、gofmt、check-contract、生成代码无漂移、race 测试
make bench           # 两万本书列表与同步基准
```

## 验证

- 端点改动：在 `internal/httpapi` 写端到端测试（`newEnv` + `e.call` + `e.expect`），外部服务用 `httptest` 假冒。
- 合并规则改动：在 `internal/readest/merge_test.go` 覆盖新分支。
- 查询改动：运行 `go test -count=1 ./internal/library -run '^TestListRelevanceAllocationBudget$'` 与 `make bench`。

## Agent Skills 目录（`.agents/skills/`）

完整 4 仓 12 技能生态目录见 [`docs/agent-skills.md`](docs/agent-skills.md)。

| Skill | 角色 | 用途 |
|---|---|---|
| [`bookroom-library`](.agents/skills/bookroom-library/SKILL.md) | 使用端 | 登录、检索、上传/导入、作品管理、统计、设备密钥与刮削探测 API 调用 |
| [`bookroom-ops`](.agents/skills/bookroom-ops/SKILL.md) | 使用端 | `serve`/`import`/`user`/`backup` CLI、环境变量、Docker/Caddy（COOP/COEP/`flush_interval -1`）、28 源与客户端接入 |
| [`bookroom-dev-api-and-db`](.agents/skills/bookroom-dev-api-and-db/SKILL.md) | 开发端 | OpenAPI SSoT、`make generate`、`mapper_model.go`、`arch_test` 与 goose/sqlc/Tx 模式 |
| [`bookroom-dev-sync-and-perf`](.agents/skills/bookroom-dev-sync-and-perf/SKILL.md) | 开发端 | Readest/KOSync 不变量、`token_version`/`revoked_jtis`、`listRelevance` 零退化、`BaseProvider` 与 Fuzz 门禁 |
| [`bookroom-ecosystem-release`](.agents/skills/bookroom-ecosystem-release/SKILL.md) | 开发端 | 4 仓协同发布顺序、`go.work` 切换与跨仓契约/金向量一致性巡检脚本 |
