# 开发

## 环境

- Go ≥ 1.26.10（`go.mod` 为 `go 1.26.10`、`toolchain go1.27.3`；oapi-codegen v2.9 生成的代码需要）
- [sqlc](https://sqlc.dev) v1.31.1（`make generate` 用；oapi-codegen 作为 Go tool 依赖，无需单独安装）
- 无 cgo：SQLite 驱动是纯 Go 的 `modernc.org/sqlite`

```bash
make generate        # 规格与 SQL 改动后重新生成
make test            # 全部测试
make check           # CI 同款：vet + gofmt + check-drift + check-generated（只读）+ race 测试
make check-generated # 只读校验生成代码与规格/SQL 一致（不改工作区）
make check-drift     # 校验 go.mod/活跃文档无退役依赖（ADR 0021）
make bench           # 两万本书的列表与同步基准
```

## 目录

```
api/openapi.yaml            接口契约（唯一真相源，104 paths / 127 operations）
api/oapi-codegen.yaml       生成配置
internal/api/               生成的 Gin 路由、类型、strict server 接口（勿手改）
internal/httpapi/           实现 strict server：handlers_*.go、鉴权、错误渲染、SSE 与流式响应
internal/model/             跨层共享领域模型（零 Gin / internal/api / internal/store）
internal/store/migrations/  goose 迁移（SQL + Go 迁移 00007/00021，同时是 sqlc 的 schema）
internal/store/queries/     sqlc 查询
internal/store/db/          生成的查询代码（勿手改）
internal/                   服务与引擎：auth library readest kosync opds stats scrape
                            legado legadoworker serial packager searchrank netutil hash apperr config
internal/scrape/providers/  独立自注册元数据源子包（28 个）
internal/scrape/all/        按批次空白导入注册各元数据源子包
internal/testutil/          生成测试用 EPUB/CBZ/PNG
cmd/bookroom/               CLI（含 legado-worker）与依赖装配
docs/                       本文档体系与 ADR
research/                   设计期调研
```

旧服务端跨域代理包与共享 Go SDK 已按 ADR 0021 归档：**不要创建退役代理目录或重新引入退役依赖**，`internal/arch_test.go` 与 `make check-drift` 会机械拦截。Web 端由独立 Next.js `standalone` 容器维护，本服务仅提供 API。

## 加一个端点

1. 在 `api/openapi.yaml` 写好路径、`operationId`、请求响应 schema、`security`（管理员专属用 `bearerAuth: [admin]`，公开用 `security: []`）。只做向后兼容的新增（CI 用 oasdiff 卡破坏性变更）。
2. `make generate`。编译会报 `*Server` 缺少新方法。**绝不手改** `internal/api/api.gen.go` 或 `internal/store/db/*`；`make check-generated` 以只读方式校验生成物无漂移。
3. 在 `internal/httpapi/handlers_*.go` 实现它：取参数 → 调服务 → 返回生成的响应类型。调服务时传 `rc(ctx)`（请求自己的 context）：`*gin.Context` 会被池化复用，不能逃逸到 `database/sql` 或 HTTP 客户端里。当前用户用 `currentUser(ctx)`；`ginCtx(` 只允许在 `internal/httpapi` 内使用。
4. 业务放在服务包里；预期内的失败返回 `apperr`（如 `apperr.NotFound("…")`），HTTP 层会按协议族渲染成 problem+json、Readest、KOSync 或 OPDS 的格式。需要特定协议的错误体时用 `apperr.WithBody`。
5. 返回文件用 `fileResponse`（自带 Range、ETag、条件请求），返回上游原样内容用 `passthrough`，SSE 用 `discoverWriter` + `text/event-stream`（写失败立即取消请求，长连接发送心跳）。
6. 写集成测试（见下文）。旧代理与旧推荐搜索路由保持 `410 Gone (Retired per ADR 0021)`，不要复活。

原生 API（`/api/v1/*`）的请求会先经过规格校验中间件，handler 拿到的参数已满足 schema 约束；其他协议族为了兼容客户端的宽松输入不做规格校验，handler 自己检查。

## 加一张表或一个查询

- 新迁移：`internal/store/migrations/0000N_描述.sql`（或 Go 迁移，参考 `cleanup_unsupported_legado_sources.go`），带 `-- +goose Up` / `-- +goose Down`。启动时自动执行，迁移文件嵌入二进制。
- 新查询：写进 `internal/store/queries/*.sql`（`-- name: X :one|:many|:exec|:execrows`），同一条语句里参数要么全用 `?`、要么全用 `sqlc.arg()`，混用会让 sqlc 生成错位的编号。
- 时间存 UTC 毫秒整数；不要用 `INSERT OR REPLACE`；SQLite 专有语法的现有例外见 ADR 0003，新增要同步记录。
- 写操作用 `store.Tx`（单写连接，`BEGIN IMMEDIATE`）或 `st.WQ`；读用 `st.Q` / `st.R`。
- 动态 SQL（列表过滤）集中在 `library/query.go`、`readest/storage.go`，一律参数化。

## 新增一个元数据源

新增元数据源无需修改 `internal/config/config.go`、`cmd/bookroom/main.go` 或 `api/openapi.yaml`：

1. **新建独立子包**：创建 `internal/scrape/providers/<id>/<id>.go` 与 `<id>_test.go`。
2. **声明静态描述符并自注册**：在包内定义 `scrape.Descriptor`（`ID`、`Name`、`WorkType`、`WorkTypes`、`Languages`、`DefaultPriority`、`DefaultEnabled`、`DefaultRateLimit`、`RequiresAuth`、`AuthEnvVars`、`RiskLevel`、`Capabilities`、`SourceProject`、`DocsURL`、`SettingsSchema`、`SampleQuery`），并在 `init()` 调用 `scrape.Register`（或 `RegisterSimple`/`RegisterConfigured`，重复 `ID` 启动即 panic）。
3. **实现工厂与接口**：在 `New(rc scrape.RuntimeConfig)` 中通过 `rc.ResolveEnabled("BOOKROOM_<ID>_ENABLED", descriptor.DefaultEnabled)`、`rc.Rate(descriptor.DefaultRateLimit)`、`rc.Setting(...)`、`rc.GetEnv(...)` 读取运行态配置与环境变量；使用 `scrape.NewHTTPClient` 共享限流与错误分类（`*scrape.AuthError`、`*scrape.PauseError`、`*scrape.AntiBotError`、`*scrape.UpstreamError`、`scrape.ErrNotFound`）。所有 `Secret: true` 密钥仅从环境变量读取，严禁写入 SQLite 或硬编码进源码，并必须传入 `NewHTTPClient` / `AddSecret` 保证日志与错误脱敏。
4. **按需实现可选接口**：实现 `scrape.Describable` 与 `scrape.PauseResetter`；若封面 CDN 强制要求防盗链请求头，实现 `scrape.CoverHeaderProvider` 并严格限定合法域名后缀白名单。
5. **注册与测试**：在 `internal/scrape/all/` 添加 `_ "bookroom/internal/scrape/providers/<id>"`，使用 `httptest.Server` 编写无外网依赖的单测（覆盖 `Search`、`Get`、错误分类与密钥脱敏），同步更新 `internal/scrape/registry_test.go`、`docs/operations.md` 与 `ACKNOWLEDGMENTS.md`，提交前运行 `make check`。

`internal/scrape/providers/*` 必须保持纯插件边界：禁止 import `internal/store`、`internal/httpapi`、`internal/legado` 与 `internal/library`（由 `internal/arch_test.go` 与 `internal/scrape/arch_test.go` 双重守卫）。

## Legado 引擎与 worker 约定

- `internal/legado` 不直接依赖 HTTP 传输或 `library`/`serial`/`readest`；不可信规则与 Goja 脚本在 `internal/legadoworker` 管理的子进程中执行，父进程只经 NDJSON RPC 通信。
- 网络访问统一经 `internal/netutil` 守卫；`BOOKROOM_TRUSTED_SOURCE_HOSTS` 仅对 `is_trusted` 书源精确放行，禁止扩大为全局 `AllowPrivate`。
- 书源校验 SSE 与发现搜索 SSE 必须处理写失败/客户端断连，长连接见 ADR 0022 的并发、分阶段预算与 12 秒心跳约定。

## 测试

| 层 | 位置 | 做法 |
|---|---|---|
| 纯逻辑 | `library/library_test.go`、`readest/merge_test.go`、`scrape/scrape_test.go`、`legado/*_test.go`、`searchrank/rank_test.go`、`netutil/netutil_test.go` | partialMD5 金向量（含 1 GiB 稀疏文件的 12 段采样）、ISBN、文件名解析、Readest 合并规则、HLC 字段合并、元数据源解析与 SSRF/重定向策略、4 桶相关性排序、Legado 规则与脚本隔离 |
| 架构守卫 | `internal/arch_test.go`、`internal/scrape/arch_test.go` | `internal/api` 引用范围、严格包 DAG、provider 插件边界、ADR 0021 退役依赖/目录/`ginCtx` 断言 |
| 端到端 | `internal/httpapi/*_test.go` | `newEnv` 起一个完整服务（临时数据目录、真 SQLite、真路由），用 HTTP 调用；外部服务用 `httptest` 假冒并通过 `envOptions` 注入 |
| CLI | `cmd/bookroom/main_test.go` | 用环境变量驱动 `run()` |
| 基准 | `library/bench_test.go`、`readest/bench_test.go` | 两万本书的列表、书单、同步拉取与推送 |

测试里 Argon2 参数调低（`auth.HashParams`），整套 race 测试约 25 秒。新测试应能捕捉用户可见的错误；不要测试生成代码或装配。

## 约定

- 代码注释与标识符用英文，文档与 ADR 用中文；术语以 `GLOSSARY.md` 为准。
- Go 1.26.10 / toolchain go1.27.3 风格：`new(expr)` 取值指针、`for range n`、`min`/`max`、`cmp.Or`。
- 生成代码随提交入库；`make check-generated` 以只读方式保证它与规格和 SQL 一致，`make check-drift` 保证退役依赖不会回流。
- 改变架构的取舍写 ADR（`docs/adr/NNNN-slug.md`，一段话说清背景、决定、原因）。
