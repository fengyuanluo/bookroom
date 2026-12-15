# 0019. 模块化 28 源元数据刮削架构、安全配置分离与 Agent 诊断探针

Status: implemented (amended by [ADR 0021](0021-slim-v2-architecture.md): SSRF guard moved to `internal/netutil`)
Check: `go test ./internal/scrape/...` (`internal/scrape/providers/*`, `internal/scrape/all`, `00008_provider_configs.sql`)

此前 `internal/scrape` 将 Google Books、Open Library、Hardcover、豆瓣与小说汇硬编码在单包文件里，增删源需同时修改 `config.Config`、`cmd/bookroom/main.go` 与集中测试，且无法在运行时开关、重排优先级或独立探活。为在保留原有 `Provider` 契约的前提下扩展至 28 个元数据源并支持运行时治理与 Agent 诊断，将刮削子系统重构为自注册独立子包插件架构。

## 决策

### 1. 独立子包自注册与批装配（零冲突扩展）

- **每源独立子包**：每个元数据源放在 `internal/scrape/providers/<id>/` 下（含 `<id>.go` 与 `<id>_test.go`），避免多源共享包内私有符号命名冲突。
- **静态注册表与批引入**：在子包 `init()` 中调用 `scrape.Register(Descriptor, Factory)` 注册静态描述符与工厂函数（重复注册相同 `ID` 直接 `panic`）；`internal/scrape/all/batch_*.go` 按领域通过空白导入装配全部启用批次，`cmd/bookroom/main.go` 仅引入 `_ "bookroom/internal/scrape/all"` 并调用 `scrape.BuildFromRegistry(...)`。
- **泛化环境变量查找**：`scrape.EnvLookupFunc` 优先兼容原 5 个源在 `config.Config` 中的结构体字段，随后自动回退至 `os.Getenv("BOOKROOM_" + ...)`。新增源不再修改 `internal/config/config.go` 与 `cmd/bookroom/main.go`。
- **向后兼容的可选接口**：保留原有 `Provider` 接口（`ID`、`Name`、`WorkType`、`Enabled`、`Search`、`Get`）不变，新增可选能力接口：
  - `Describable`：暴露 `Descriptor`（多 `WorkTypes`、语言、`DefaultPriority`、`DefaultEnabled`、`DefaultRateLimit`、`RequiresAuth`、`AuthEnvVars`、`RiskLevel`、`Capabilities`、`SourceProject`、`DocsURL`、`SettingsSchema`、`SampleQuery`）。
  - `Configurable`：支持运行时配置变更后热重配。
  - `CoverHeaderProvider`：按域名后缀白名单下发防盗链请求头（如 `douban` 仅对 `doubanio.com` 及其子域附加 `Referer: https://book.douban.com/`），主服务下载封面时经 `internal/netutil` 拨号防护并在跨主机重定向时剥离 `Referer`、`Authorization` 与 `Cookie`。
  - `PauseResetter`：支持管理员清除持久化冷却时同步重置内存限流/暂停窗口。
- **全客户端 SSRF 与路径安全基线**：所有元数据源共用的 `scrape.HTTPClient` 默认内置 `internal/netutil` 拨号守卫并限制最多 5 跳 `http`/`https` 重定向（禁止 `userinfo` 并在跨主机跳转时剥离 `Authorization`、`X-Goog-Api-Key`、`Cookie` 与 `Referer`）；各源 `Get(id)` 统一通过 `SafePathSegment` / `SafeDOIPath` 拦截 `.`/`..`/分隔符注入，且 `BOOKROOM_*_URL` 上游地址只接受环境变量而不暴露运行时 `baseUrl` 修改。

### 2. SQLite 非密钥运行时配置与环境变量密钥分离

- **迁移 `00008_provider_configs.sql`**：在 `provider_state` 表保留 `provider`、`paused_until`、`updated_at` 的基础上，扩展 `enabled`（`INTEGER`、`NULL` 表示继承默认或环境变量）、`priority`（`INTEGER`）、`rate_limit`（`REAL`，范围 `(0, 50]`）、`settings_json`（`TEXT NOT NULL DEFAULT '{}'`）与 `last_error`（`TEXT NOT NULL DEFAULT ''`）。
- **密钥严禁入库与回显**：所有 `Secret: true` 字段（API Key、Token、AppSecret）只能通过 `BOOKROOM_*` 环境变量注入。`PATCH /api/v1/metadata/providers/{providerId}` 拒绝写入密钥、未知设置键或超长配置值（单值 `<= 512`，`country`/`language` 按正则白名单校验，否则返回 `400`），且在缺少必填凭据时拒绝强制开启（返回 `409 Conflict`）；`GET /api/v1/metadata/providers` 仅返回 `requiresAuth`、`configured` 与 `authEnvVars`（环境变量名），永不回显密钥内容；所有错误在写入 `last_error` 与返回 HTTP 响应前均经过 `HTTPClient` 与 `RedactString`/`RedactError` 双层脱敏。
- **先建后落盘与 `null` 重置**：`UpdateMetadataProviderRequest` 对 `enabled`、`priority`、`rateLimit`、`settings` 使用 `json.RawMessage` 区分字段省略与显式 `null`（传 `null` 清除 SQLite 覆写恢复默认；`settings` 对象内某键传 `null` 仅删除该键），更新时先调用 `Factory` 验证并构造新 `Provider` 实例，再原子持久化至 SQLite 并替换内存实例、重排优先级列表。

### 3. 动态优先级并发搜索、`WorkType` 隔离与级联 `autoFill`

- **优先级与缺省开关分层**：`priority` 越小越优先。通用综合书目源位于 `10~60`（`googlebooks`、`openlibrary`、`applebooks`、`ibdb`、`hardcover`、`isbndb`），网文与 CJK/ACG 专精源位于 `100~150`（`xiaoshuohub`、`weread`、`bangumi`、`ranobedb`、`mangabaka`、`anilist`），区域国家书目/漫画与学术开放源位于 `210~340`（`openbd`、`ndl`、`mangadex`、`mangaupdates`、`jnovelclub`、`comicvine`、`crossref`、`openalex`、`dnb`、`libris`、`wikidata`、`wikisource`、`fantlab`、`litres`），网页抓取 opt-in 源位于 `900+`（`douban`、`lubimyczytac`）。其中高风险抓取源、慢速区域/学术源与小众源默认 `DefaultEnabled: false`，需管理员显式启用；其中 `ranobedb`、`bangumi`、`wikidata` 与 `litres` 声明 `Capabilities.ISBN: false`，避免被误用于出版物 ISBN 自动精确匹配或因无 ISBN 字段受到不当扣分。
- **并发搜索与动态排名加权**：`Service.Search` 按 `WorkType` 过滤适用源（网文查询不发往纯出版书源，非网文查询不发往纯网文源；支持多 `WorkTypes` 如 `weread`/`bangumi`/`anilist`/`mangabaka`/`mangaupdates`/`jnovelclub`/`crossref`/`openalex`/`ndl`/`wikidata`/`wikisource` 按目标类型路由），使用 8 并发信号量、每源 8 秒超时与整体 15 秒总截止时间执行查询；`scoreWithRank` 对未声明 `Capabilities.ISBN` 且未返回 ISBN 的源在 ISBN 查询下免扣 `-40` 分，并将动态优先级排位加权收窄至 `0..4` 分（使封面加分与排位加权之和低于作者精确匹配）。
- **级联 `autoFill`**：后台 `autoFill` 按当前生效优先级依次尝试已启用且未处于暂停期的源（单源 12 秒超时），`Search` 与 `Get` 返回后均须通过 `exactMatch` 与 `WorkType` 冲突二次守卫，再写入空且未锁定字段；每次写入后重查作品核心缺口（简介、出版社、语言、作者、封面），补齐即提前终止。

### 4. Agent 诊断探针与源选型剪枝

- **4 个管理与诊断端点**：在 `api/openapi.yaml` 保持 `MetadataProvider` 原有 `required` 字段零破坏扩展的同时，新增 `PUT /api/v1/metadata/providers/order`、`PATCH /api/v1/metadata/providers/{providerId}`、`DELETE /api/v1/metadata/providers/{providerId}/pause` 与 `POST /api/v1/metadata/providers/{providerId}/test`（仅管理员 `bearerAuth: [admin]`）。
- **隔离探针**：`TestProvider` 使用 15 秒超时，在存在 `Factory` 时基于当前配置构造一次性独立 `Provider` 实例执行探针（不共享线上实例及其 `*HTTPClient` 暂停窗口），不指定查询时自动使用各源 `SampleQuery`，可选执行 `fetchDetail` 与经 `internal/netutil` 守卫的 `probeCover`，返回耗时、候选数、最佳候选与 10 类结构化 `diagnosis`（`ok`、`no_results`、`missing_credentials`、`auth_failed`、`rate_limited`、`antibot_challenge`、`network_error`、`decode_error`、`upstream_http_error`、`disabled`），既支持在生产源冷却期独立探活，也不会写入书库或污染线上 `paused_until` 与 `last_error`。
- **源矩阵剪枝**：阶段一实测验证后，排除已关停源（Aladin）、强反爬/Cloudflare 拦截源（Kobo、Romance.io、Moly、Amazon、Google Scholar、Goodreads 私有前端密钥）、海外超时无公开 API 源（NLC）及纯有声书源（BookRoom 与客户端均不支持音频格式），并加固原有 5 源（Google Books 改用 `X-Goog-Api-Key` 请求头、Open Library `/api/books` 快路径与语言码归一、Hardcover 角色过滤与 `isbn_10` 回退、豆瓣 `<br>` 解析与 `.doubanio.com` 白名单防盗链、小说汇标签去重与非网文守卫）。

## 考虑过的方案

- **在 `internal/scrape` 单包内平铺 `provider_<id>.go`**：28 个源共享包命名空间，并行开发时辅助类型与常量极易撞名，且新增源仍要触碰集中配置。
- **将 API Key 随 `settings_json` 一并存入 SQLite**：会放大数据库备份与接口返回时的凭据泄漏半径，违背全局“凭据仅从环境变量注入、不落盘”的边界。
- **保留所有可抓取网页源并默认开启**：容易触发上游封禁、CAPTCHA 或条款争议；保留 `douban` 与 `lubimyczytac` 为默认关闭的 `scraping` opt-in 源，并在 `ACKNOWLEDGMENTS.md` 与运维文档明示风险。

## 后果

- 28 个元数据源均独立封装测试、零公共文件耦合，后续新增源只需添加一个子包和一行空白导入。
- 管理员和 Agent 可通过标准 OpenAPI 端点完成运行期启停、调速、排序、清暂停与根因诊断，无需重启服务。
- `MetadataProvider` 仅新增可选字段，旧客户端与原有 `Provider` 测试桩保持兼容。
