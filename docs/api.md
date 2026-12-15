# API 指南

完整契约在 [`api/openapi.yaml`](../api/openapi.yaml)，运行中的服务也在 `GET /openapi.json` 提供同一份。本文讲约定、鉴权和常见用法，末尾是全部端点索引（由规格生成）。

## 五个协议族

| 协议族 | 前缀 | 鉴权 | 错误格式 | 给谁用 |
|---|---|---|---|---|
| 原生 API | `/api/v1` | `Authorization: Bearer <access token>` | RFC 9457 `application/problem+json` | Agent、脚本、客户端 fork 的 BookRoom 专属界面 |
| Readest 云契约 | `/api/sync` `/api/storage` | Bearer | `{"error": "…"}`（副本接口另带 `code`） | Readest 数据层、`readest.koplugin` |
| GoTrue 子集 | `/auth/v1` | 密码 / 刷新令牌 | `{"error", "error_description"}` | `readest.koplugin` 登录 |
| KOSync | `/kosync` | `x-auth-user` + `x-auth-key`（设备密钥的 MD5） | `{"code", "message"}` | KOReader、CrossPoint 等 |
| OPDS 1.2 | `/opds` | HTTP Basic（账号密码或设备密钥） | 纯文本 + `WWW-Authenticate` | 任何 OPDS 阅读器 |

> **已退役路由：`410 Gone (Retired per ADR 0021)`**。旧服务端跨域代理（`/api/opds/proxy`、`/api/kosync`、`/api/bookorbit`、`/api/grimmory`、`/api/hardcover/graphql`、`/api/notion*`、`/api/search-source/proxy`）以及旧推荐搜索/代签路由（`GET /api/v1/search-sources/recommendations`、`POST /api/v1/search-sources/{sourceId}/token`）均已移除，请求返回 RFC 9457 `application/problem+json`（`type: /problems/endpoint_retired`, `status: 410`）。旧多源聚合搜索协议（ADR 0015–0017）同步退役，现行发现搜索由 `GET /api/v1/discover/search`（SSE）与 Legado 3.x 书源引擎提供（ADR 0021/0022）。

Readest 兼容端点保持 Readest 自己的线格式（snake_case、ISO 时间串、`null` 照 PostgREST 输出），因为未修改的 Readest 代码在调用它们；细节和差异见 [compatibility.md](compatibility.md)。

## 原生 API 约定

- **书与作品的身份**：单文件身份为 `hash`（文件内容 `partialMD5`，32 位小写十六进制，与 Readest、KOReader 计算值相同）；作品身份为 `workId`（`wk_` 加 32 位小写十六进制），聚合同一作品的一个或多个文件（`files` 数组），共享书名、作者、封面等元数据以及用户的书单与阅读状态。
- **顶层文件投影**：单文件寻址路由（`/api/v1/books/{hash}*`、`POST /api/v1/books`、`POST /api/v1/books/import`）返回的 `Book` 顶层文件字段（`hash`、`format`、`size`、`pageCount`、`originalFilename`、`addedAt`）固定投影 `{hash}` 自身；集合路由（`GET /api/v1/books`、`GET /api/v1/explore/books`）与作品路由（`/api/v1/works/*`）顶层投影代表文件（指定 `format=<FMT>` 时取作品内最优 `<FMT>` 文件，否则取生效主版本），`addedAt` 为作品创建时间。主库从不填充 `availableFormats`（该字段仅用于外部在线源动态打包）。
- **删除边界**：`DELETE /api/v1/books/{hash}` 仅删除单个物理文件（删光最后一个文件时自动清理空作品）；删除整部作品及全部物理文件用 `DELETE /api/v1/works/{workId}`。
- **书单与计数**：`state.shelf` 是 `/` 分隔的路径；一部作品在每个用户那里至多属于一个书单，书单之外的维度用 `tags`。`BookPage.total`、书单计数、标签计数、发现分面计数与 `POST /api/v1/shelves/rename` 的 `moved` 统一计作品数。
- **分页**：列表返回 `nextCursor`，原样作为下一次的 `cursor`；没有 `nextCursor` 即最后一页。游标与排序方式绑定，换排序要从头开始。`total` 是匹配作品总数。
- **锁定**：任何手工写入的元数据字段（`PATCH /api/v1/books/{hash}`、替换/删除封面或应用候选）自动锁定，后台刮削不再改它；`PUT …/metadata/locks` 可解锁。
- **校验**：请求先按规格校验（类型、枚举、长度、模式、必填），失败返回 400，`detail` 指出字段。
- **时间**：JSON 里是 RFC 3339 UTC。

### 错误

```json
{
  "type": "/problems/not-found",
  "title": "Not Found",
  "status": 404,
  "detail": "no such book",
  "instance": "/api/v1/books/0123…"
}
```

`type` 是相对 URI `/problems/<代码>`，只用于比较、不可访问；代码是稳定的：`bad-request`、`invalid-request`（规格校验失败）、`unauthorized`、`forbidden`、`not-found`、`conflict`、`too-large`、`unsupported-format`、`upstream`（元数据源失败）、`unavailable`、`internal`。

## 鉴权

```bash
# 登录：返回 accessToken（默认 1 小时）与 refreshToken（默认 30 天，用一次即作废）
curl -s localhost:8080/api/v1/auth/login -H 'content-type: application/json' \
  -d '{"username":"admin","password":"…"}'

# 续期
curl -s localhost:8080/api/v1/auth/refresh -H 'content-type: application/json' -d '{"refreshToken":"…"}'

# 设备密钥：给 KOSync / OPDS 客户端当密码，只显示一次，可单独吊销
curl -s localhost:8080/api/v1/devices -H "Authorization: Bearer $TOKEN" \
  -H 'content-type: application/json' -d '{"name":"Kobo Libra"}'
```

用户名不区分大小写，邮箱也可用于登录。管理员专属操作（规格里标 `bearerAuth: [admin]`）：账号管理、从书库删书、修改共享元数据。

## 常见用法

```bash
H="Authorization: Bearer $TOKEN"

# 上传（同一文件重复上传返回 200 和已有的书），顺带放进书单
curl -s localhost:8080/api/v1/books -H "$H" -F file=@三体.epub -F shelf=小说/科幻

# 搜索：书名、作者、丛书名的子串，单个汉字也能命中
curl -s 'localhost:8080/api/v1/books?q=体&sort=title&order=asc&limit=20' -H "$H"

# 书单内（含子书单）
curl -s 'localhost:8080/api/v1/books?shelf=小说&recursive=true' -H "$H"

# 设阅读状态 / 移出书单（null 清除，缺省字段不变）
curl -s -X PUT localhost:8080/api/v1/books/$HASH/state -H "$H" \
  -H 'content-type: application/json' -d '{"readingStatus":"finished","shelf":null}'

# 刮削：先看候选，再应用（所选字段写入并锁定）
curl -s -X POST localhost:8080/api/v1/books/$HASH/metadata/search -H "$H" -H 'content-type: application/json' -d '{}'
curl -s -X POST localhost:8080/api/v1/books/$HASH/metadata/apply -H "$H" -H 'content-type: application/json' \
  -d '{"provider":"openlibrary","providerId":"isbn:9780765382030","fields":["description","cover"]}'

# 元数据源运行时管理与 Agent 诊断（管理员）
curl -s localhost:8080/api/v1/metadata/providers -H "$H"
curl -s -X PATCH localhost:8080/api/v1/metadata/providers/openlibrary -H "$H" -H 'content-type: application/json' \
  -d '{"enabled":true,"rateLimit":3,"settings":{"contact":"admin@example.com"}}'
curl -s -X PUT localhost:8080/api/v1/metadata/providers/order -H "$H" -H 'content-type: application/json' \
  -d '{"providerIds":["applebooks","openlibrary","bangumi"]}'
curl -s -X POST localhost:8080/api/v1/metadata/providers/bangumi/test -H "$H" -H 'content-type: application/json' \
  -d '{"fetchDetail":true,"probeCover":true}'
curl -s -X DELETE localhost:8080/api/v1/metadata/providers/bangumi/pause -H "$H"

# 多格式作品管理（管理员）：上传自定义封面、指定主版本、单文件拆分/迁移、扫描与合并重复作品
curl -s -X PUT localhost:8080/api/v1/books/$HASH/cover -H "$H" -H 'content-type: image/jpeg' --data-binary @cover.jpg
curl -s -X PUT localhost:8080/api/v1/works/$WORK_ID/primary -H "$H" -H 'content-type: application/json' -d "{\"hash\":\"$HASH\"}"
curl -s -X POST localhost:8080/api/v1/books/$HASH/move -H "$H" -H 'content-type: application/json' -d '{"targetWorkId":null}'
curl -s 'localhost:8080/api/v1/works/duplicates?limit=20' -H "$H"
curl -s -X POST localhost:8080/api/v1/works/merge -H "$H" -H 'content-type: application/json' \
  -d "{\"merges\":[{\"targetWorkId\":\"$TARGET_WORK_ID\",\"sourceWorkIds\":[\"$SOURCE_WORK_ID\"]}]}"

# 阅读时长：本月汇总、按天、按书
curl -s 'localhost:8080/api/v1/stats/summary?from=2026-11-01&tz=Asia/Shanghai' -H "$H"
curl -s 'localhost:8080/api/v1/stats/daily?tz=Asia/Shanghai' -H "$H"
curl -s 'localhost:8080/api/v1/stats/books?limit=10' -H "$H"
```

## 给 Agent 的提示

- 读 `/openapi.json`；每个操作都有稳定的 `operationId`、`summary` 和 `description`，可直接映射成工具。
- 先 `GET /api/v1/metadata/providers` 查看全部 28 个元数据源的自描述与运行态（`enabled`、`configured`、`authEnvVars`、`priority`、`rateLimit`、`riskLevel`、`capabilities`、`settingsSchema`、`settings`、`pausedUntil`、`lastError`）。密钥字段只能通过环境变量注入，绝不回显或落盘。
- 需要调整元数据源时，`PATCH /api/v1/metadata/providers/{providerId}` 支持增量更新非密钥配置（传 `null` 清除覆写恢复默认；试图写密钥字段返 `400`，缺必填凭据强开返 `409`）；`PUT /api/v1/metadata/providers/order` 批量按 `10, 20, ...` 重排优先级；`DELETE /api/v1/metadata/providers/{providerId}/pause` 清除冷却状态。
- 用 `POST /api/v1/metadata/providers/{providerId}/test` 做隔离探活与根因诊断：不传查询参数会自动使用各源内置 `SampleQuery`，可选 `fetchDetail` 与 `probeCover`，返回耗时、候选预览与 10 类 `diagnosis.category`（`ok` / `no_results` / `missing_credentials` / `auth_failed` / `rate_limited` / `antibot_challenge` / `network_error` / `decode_error` / `upstream_http_error` / `disabled`），不写入书库或全局暂停状态。
- 批量整理书单用 `PUT /api/v1/books/{hash}/state` 和 `POST /api/v1/shelves/rename`；它们写的就是 Readest 的分组，客户端下次同步即可见。
- 不要调用 Readest 兼容端点做整理工作：它们的合并规则依赖客户端时钟，原生端点会替你盖好时间戳。
- 发现与书源：`GET /api/v1/discover/search?q=…` 以 SSE 流式返回本地书库与 Legado 书源结果；书源管理与分阶段校验（`/api/v1/legado/*`）需要管理员令牌，校验支持 `deep`/`quick`/`search_only` 模式与 12 秒心跳。旧跨域代理与 `/api/v1/search-sources/*` 已退役并返回 `410 Gone`。

## 端点索引（由 `api/openapi.yaml` 生成：104 条路径 / 127 个操作）

### system

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/healthz` | `getHealth` | — | Liveness probe |
| GET | `/openapi.json` | `getOpenAPI` | — | This document as JSON |

### auth

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| POST | `/api/v1/auth/login` | `login` | — | Exchange username and password for a token pair |
| POST | `/api/v1/auth/refresh` | `refreshToken` | — | Rotate a refresh token |
| POST | `/api/v1/auth/logout` | `logout` | — | Revoke a refresh token |
| GET | `/api/v1/me` | `getMe` | bearerAuth | The authenticated user |
| PUT | `/api/v1/me/password` | `changePassword` | bearerAuth | Change the current user's password |

### users

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/users` | `listUsers` | bearerAuth[admin] | List accounts |
| POST | `/api/v1/users` | `createUser` | bearerAuth[admin] | Create an account |
| DELETE | `/api/v1/users/{userId}` | `deleteUser` | bearerAuth[admin] | Delete an account and all of its sync data |
| PUT | `/api/v1/users/{userId}/password` | `resetUserPassword` | bearerAuth[admin] | Set another account's password |

### devices

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/devices` | `listDevices` | bearerAuth | List the current user's device keys |
| POST | `/api/v1/devices` | `createDevice` | bearerAuth | Issue a device key |
| DELETE | `/api/v1/devices/{deviceId}` | `deleteDevice` | bearerAuth | Revoke a device key |

### books

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/books` | `listBooks` | bearerAuth | List and search the library |
| POST | `/api/v1/books` | `uploadBook` | bearerAuth | Ingest a book file |
| POST | `/api/v1/books/import` | `importBook` | bearerAuth | Import a book from an external URL into the shared library |
| GET | `/api/v1/books/{hash}` | `getBook` | bearerAuth | One book file with its work metadata and the current user's state |
| PATCH | `/api/v1/books/{hash}` | `updateBookMetadata` | bearerAuth[admin] | Edit library metadata |
| DELETE | `/api/v1/books/{hash}` | `deleteBook` | bearerAuth[admin] | Remove a single book file from the library |
| GET | `/api/v1/books/{hash}/file` | `downloadBook` | bearerAuth | Download the book file |
| GET | `/api/v1/books/{hash}/cover` | `getBookCover` | bearerAuth | The cover image |
| PUT | `/api/v1/books/{hash}/cover` | `putBookCover` | bearerAuth[admin] | Replace the cover image of the book's work |
| DELETE | `/api/v1/books/{hash}/cover` | `deleteBookCover` | bearerAuth[admin] | Remove the cover image of the book's work |
| POST | `/api/v1/books/{hash}/move` | `moveBook` | bearerAuth[admin] | Split a book file into a new work or move it into another work |
| PUT | `/api/v1/books/{hash}/state` | `updateBookState` | bearerAuth | Set the current user's shelf or reading status of a book's work |

### works

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/works/duplicates` | `listDuplicateWorks` | bearerAuth[admin] | Scan the library for candidate duplicate work groups |
| POST | `/api/v1/works/merge` | `mergeWorks` | bearerAuth[admin] | Merge one or more groups of works into target works |
| GET | `/api/v1/works/{workId}` | `getWork` | bearerAuth | One work with all of its files and the current user's state |
| DELETE | `/api/v1/works/{workId}` | `deleteWork` | bearerAuth[admin] | Remove an entire work and all of its files from the library |
| PUT | `/api/v1/works/{workId}/primary` | `setWorkPrimaryFile` | bearerAuth[admin] | Pin or reset the primary file of a work |
| POST | `/api/v1/works/{workId}/check-update` | `checkSerialWorkUpdate` | bearerAuth | Check an EPUB3 serial work for newly published chapters and append them without shifting existing chapter CFI offsets |
| POST | `/api/v1/works/{workId}/rescrape` | `rescrapeSerialWork` | bearerAuth | Full re-fetch and re-purification rebuild of an EPUB3 serial work (migrating books, book_configs, and book_notes) |

### shelves

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/shelves` | `listShelves` | bearerAuth | The current user's shelf tree, flattened |
| POST | `/api/v1/shelves/rename` | `renameShelf` | bearerAuth | Rename or move a shelf with all sub-shelves |
| GET | `/api/v1/tags` | `listTags` | bearerAuth | Library tags with work counts |

### sources

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/sources` | `listSources` | bearerAuth | List available search and explore sub-sources |

### legado

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/legado/sources` | `listLegadoSources` | bearerAuth[admin] | List all stored Legado book sources |
| POST | `/api/v1/legado/sources` | `importLegadoSources` | bearerAuth[admin] | Import one or an array of Legado 3.x / MD3 / Sigma text book sources (manual imports are never marked trusted) |
| GET | `/api/v1/legado/sources/summary` | `listLegadoSourcesSummary` | bearerAuth[admin] | Paginated and filtered lightweight list of Legado book sources without raw rules or cookies |
| GET | `/api/v1/legado/sources/ids` | `listLegadoSourceIDs` | bearerAuth[admin] | List only the IDs of all Legado book sources matching the summary filters (select-all without paging) |
| GET | `/api/v1/legado/sources/export` | `exportLegadoSources` | bearerAuth[admin] | Export all stored Legado book sources as a standard JSON array |
| POST | `/api/v1/legado/sources/export` | `exportSelectedLegadoSources` | bearerAuth[admin] | Export the selected Legado book sources as a standard JSON array (Legado "export selection") |
| GET | `/api/v1/legado/sources/groups` | `listLegadoSourceGroups` | bearerAuth[admin] | List distinct book source group tokens with source counts |
| POST | `/api/v1/legado/sources/groups/rename` | `renameLegadoSourceGroup` | bearerAuth[admin] | Rename a group token across every book source that carries it |
| POST | `/api/v1/legado/sources/groups/remove` | `removeLegadoSourceGroup` | bearerAuth[admin] | Remove a group token from every book source that carries it; the sources themselves are kept |
| POST | `/api/v1/legado/sources/batch` | `batchLegadoSources` | bearerAuth[admin] | Apply one Legado selection action to many book sources atomically |
| POST | `/api/v1/legado/sources/import/preview` | `previewLegadoSourceImport` | bearerAuth[admin] | Parse pasted text, an uploaded file body, or a remote URL into Legado book sources and classify each against stored sources without writing anything |
| POST | `/api/v1/legado/sources/import/commit` | `commitLegadoSourceImport` | bearerAuth[admin] | Import the selected previewed sources applying Legado import options (custom group, keep name/group/enabled); unsupported sources are re-checked and skipped |
| POST | `/api/v1/legado/sources/check` | `checkLegadoSourcesSSE` | bearerAuth[admin] | Run Legado source validation (domain/search/discovery/info/toc/content) over the selected sources, rewriting their invalid-group markers, streamed over SSE |
| GET | `/api/v1/legado/sources/{sourceId}` | `getLegadoSource` | bearerAuth[admin] | Fetch one complete Legado book source JSON by sourceId for inspection/editing |
| PATCH | `/api/v1/legado/sources/{sourceId}` | `patchLegadoSource` | bearerAuth[admin] | Update Legado source flags/order/group/name |
| DELETE | `/api/v1/legado/sources/{sourceId}` | `deleteLegadoSource` | bearerAuth[admin] | Delete a Legado book source |
| POST | `/api/v1/legado/sources/{sourceId}/test` | `testLegadoSource` | bearerAuth[admin] | Run a live search smoke check against a Legado source |
| GET | `/api/v1/legado/sources/{sourceId}/login-ui` | `getLegadoLoginUI` | bearerAuth[admin] | Fetch dynamic loginUi schema and persisted infoMap for a source |
| POST | `/api/v1/legado/sources/{sourceId}/login-action` | `runLegadoLoginAction` | bearerAuth[admin] | Execute a source loginUi JS action in legado-worker and persist cookies/variables |
| GET | `/api/v1/legado/rule-subs` | `listLegadoRuleSubs` | bearerAuth[admin] | List configured Legado RuleSub subscriptions |
| POST | `/api/v1/legado/rule-subs` | `upsertLegadoRuleSub` | bearerAuth[admin] | Create or update a Legado RuleSub subscription |
| POST | `/api/v1/legado/rule-subs/{subId}/refresh` | `refreshLegadoRuleSub` | bearerAuth[admin] | Fetch and import sources/rules from a RuleSub URL |
| DELETE | `/api/v1/legado/rule-subs/{subId}` | `deleteLegadoRuleSub` | bearerAuth[admin] | Delete a RuleSub subscription |
| GET | `/api/v1/legado/replace-rules` | `listLegadoReplaceRules` | bearerAuth[admin] | List all Legado chapter purification replace rules |
| POST | `/api/v1/legado/replace-rules` | `importLegadoReplaceRules` | bearerAuth[admin] | Import one or an array of Legado ReplaceRules |
| GET | `/api/v1/legado/replace-rules/export` | `exportLegadoReplaceRules` | bearerAuth[admin] | Export all Legado ReplaceRules as JSON array |
| POST | `/api/v1/legado/replace-rules/export` | `exportSelectedLegadoReplaceRules` | bearerAuth[admin] | Export the selected Legado ReplaceRules as a JSON array (Legado "export selection") |
| GET | `/api/v1/legado/replace-rules/groups` | `listLegadoReplaceRuleGroups` | bearerAuth[admin] | List distinct ReplaceRule group tokens with rule counts |
| POST | `/api/v1/legado/replace-rules/groups/rename` | `renameLegadoReplaceRuleGroup` | bearerAuth[admin] | Rename a group token across every ReplaceRule that carries it |
| POST | `/api/v1/legado/replace-rules/groups/remove` | `removeLegadoReplaceRuleGroup` | bearerAuth[admin] | Remove a group token from every ReplaceRule that carries it |
| POST | `/api/v1/legado/replace-rules/batch` | `batchLegadoReplaceRules` | bearerAuth[admin] | Apply one Legado selection action to many ReplaceRules atomically |
| POST | `/api/v1/legado/replace-rules/import/preview` | `previewLegadoReplaceRuleImport` | bearerAuth[admin] | Parse pasted text, an uploaded file body, or a remote URL into ReplaceRules and classify each against stored rules without writing anything |
| POST | `/api/v1/legado/replace-rules/import/commit` | `commitLegadoReplaceRuleImport` | bearerAuth[admin] | Import the selected previewed ReplaceRules applying the Legado custom-group option |
| PATCH | `/api/v1/legado/replace-rules/{ruleId}` | `patchLegadoReplaceRule` | bearerAuth[admin] | Update a Legado ReplaceRule |
| DELETE | `/api/v1/legado/replace-rules/{ruleId}` | `deleteLegadoReplaceRule` | bearerAuth[admin] | Delete a Legado ReplaceRule |

### explore

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/explore/catalog` | `getExploreCatalog` | bearerAuth | Get the unified explore catalog and faceted filters |
| GET | `/api/v1/explore/sources/{sourceId}/kinds` | `getExploreKinds` | bearerAuth | Get explore kinds for a source |
| POST | `/api/v1/explore/sources/{sourceId}/action` | `runExploreAction` | bearerAuth | Run an interactive explore action for a source |
| GET | `/api/v1/explore/books` | `listExploreBooks` | bearerAuth | List works using the unified explore query contract |

### discover

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/discover/catalog` | `getDiscoverCatalog` | bearerAuth | List built-in BookRoom library and enabled Legado sources with ExploreKind definitions |
| GET | `/api/v1/discover/sources/{sourceId}/kinds` | `getDiscoverSourceKinds` | bearerAuth | Lazily evaluate or return cached Legado ExploreKind categories for a single discover source |
| GET | `/api/v1/discover/books` | `listDiscoverBooks` | bearerAuth | Browse books for a discover source and explore category URL |
| GET | `/api/v1/discover/search` | `discoverSearchSSE` | bearerAuth | Multi-source concurrent discovery search streamed over Server-Sent Events (SSE) |
| GET | `/api/v1/discover/cover` | `getDiscoverCover` | bearerAuth | Same-origin SSRF-guarded cover proxy executing optional coverDecodeJs in legado-worker |
| POST | `/api/v1/discover/import` | `importDiscoverBook` | bearerAuth | Fetch and ingest a discover book into BookRoom (EPUB3 serial, one-shot TXT snapshot, or type=3 file download); supports SSE chapter progress when Accept: text/event-stream or ?stream=1 |
| GET | `/api/v1/discover/book` | `getDiscoverBookInfo` | bearerAuth | Fetch live book detail (Legado BookInfo) for one source + bookUrl, annotated with library membership; table of contents is not fetched |

### metadata

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| PUT | `/api/v1/books/{hash}/metadata/locks` | `setMetadataLocks` | bearerAuth[admin] | Replace the set of locked metadata fields |
| POST | `/api/v1/books/{hash}/metadata/search` | `searchBookMetadata` | bearerAuth | Search metadata sources for candidates |
| POST | `/api/v1/books/{hash}/metadata/apply` | `applyBookMetadata` | bearerAuth[admin] | Apply a candidate to the book |
| POST | `/api/v1/books/{hash}/metadata/refresh` | `refreshBookMetadata` | bearerAuth | Queue automatic gap filling |
| GET | `/api/v1/metadata/providers` | `listMetadataProviders` | bearerAuth | Configured metadata sources |
| PUT | `/api/v1/metadata/providers/order` | `reorderMetadataProviders` | bearerAuth[admin] | Reorder metadata providers by priority |
| PATCH | `/api/v1/metadata/providers/{providerId}` | `updateMetadataProvider` | bearerAuth[admin] | Update runtime configuration of a metadata source |
| DELETE | `/api/v1/metadata/providers/{providerId}/pause` | `clearMetadataProviderPause` | bearerAuth[admin] | Clear cooldown pause state of a metadata source |
| POST | `/api/v1/metadata/providers/{providerId}/test` | `testMetadataProvider` | bearerAuth[admin] | Run an isolated live probe against a metadata source |

### stats

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/v1/stats/summary` | `getStatsSummary` | bearerAuth | Reading time totals and streaks |
| GET | `/api/v1/stats/daily` | `getStatsDaily` | bearerAuth | Reading time per calendar day |
| GET | `/api/v1/stats/books` | `getStatsBooks` | bearerAuth | Reading time per book |

### readest-sync

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/api/sync` | `readestPull` | bearerAuth | Pull rows changed since a timestamp |
| POST | `/api/sync` | `readestPush` | bearerAuth | Push local changes and get the authoritative rows back |
| GET | `/api/sync/replicas` | `readestPullReplicas` | bearerAuth | Pull replica rows of one kind after an HLC cursor |
| POST | `/api/sync/replicas` | `readestPostReplicas` | bearerAuth | Push replica rows, or batch-pull several kinds |
| GET | `/api/sync/replica-keys` | `readestListReplicaKeys` | bearerAuth | List the user's encryption salts |
| POST | `/api/sync/replica-keys` | `readestCreateReplicaKey` | bearerAuth | Create an encryption salt |
| DELETE | `/api/sync/replica-keys` | `readestForgetReplicaKeys` | bearerAuth | Forget every salt and the encrypted fields that depend on them |
| GET | `/api/sync/vocabulary` | `readestPullVocabulary` | bearerAuth | Pull vocabulary words changed after a keyset cursor |
| POST | `/api/sync/vocabulary` | `readestPushVocabulary` | bearerAuth | Push vocabulary words and get the merged rows back |

### readest-storage

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| POST | `/api/storage/upload` | `storageUploadUrl` | bearerAuth | Get a signed URL to PUT a file to |
| GET | `/api/storage/download` | `storageDownloadUrl` | bearerAuth | Get a signed download URL for one file |
| POST | `/api/storage/download` | `storageDownloadUrls` | bearerAuth | Get signed download URLs for many files |
| GET | `/api/storage/list` | `storageList` | bearerAuth | List the user's files |
| DELETE | `/api/storage/delete` | `storageDelete` | bearerAuth | Delete one file |
| GET | `/api/storage/objects/{token}` | `storageGetObject` | — | Download target of a signed URL |
| PUT | `/api/storage/objects/{token}` | `storagePutObject` | — | Upload target of a signed URL |

### gotrue

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| POST | `/auth/v1/token` | `gotrueToken` | — | Password or refresh-token grant |
| POST | `/auth/v1/logout` | `gotrueLogout` | bearerAuth | Revoke every refresh token of the user |
| GET | `/auth/v1/user` | `gotrueUser` | bearerAuth | The authenticated user in GoTrue shape |

### kosync

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/kosync/healthcheck` | `kosyncHealthcheck` | — | KOSync health check |
| POST | `/kosync/users/create` | `kosyncCreateUser` | — | Registration (always disabled) |
| GET | `/kosync/users/auth` | `kosyncAuth` | kosyncUser+kosyncKey | Check credentials |
| PUT | `/kosync/syncs/progress` | `kosyncPutProgress` | kosyncUser+kosyncKey | Store the reading position of a document |
| GET | `/kosync/syncs/progress/{document}` | `kosyncGetProgress` | kosyncUser+kosyncKey | The newest position of a document |

### opds

| 方法 | 路径 | operationId | 鉴权 | 说明 |
|---|---|---|---|---|
| GET | `/opds` | `opdsRoot` | basicAuth | Root navigation feed |
| GET | `/opds/books` | `opdsBooks` | basicAuth | Acquisition feed of library works |
| GET | `/opds/shelves` | `opdsShelf` | basicAuth | One shelf level |
| GET | `/opds/tags` | `opdsTags` | basicAuth | Navigation feed of tags |
| GET | `/opds/search` | `opdsSearch` | basicAuth | Search results as an acquisition feed |
| GET | `/opds/opensearch.xml` | `opdsOpenSearch` | basicAuth | OpenSearch description document |
| GET | `/opds/books/{hash}/file` | `opdsDownload` | basicAuth | Acquisition link target |
| GET | `/opds/books/{hash}/cover` | `opdsCover` | basicAuth | Image and thumbnail link target |

## 已退役路由（`410 Gone (Retired per ADR 0021)`）

以下旧路由不再出现在 `api/openapi.yaml`，由 `internal/httpapi` 显式注册 `410 Gone` + RFC 9457 `application/problem+json`（`type: /problems/endpoint_retired`）：

| 方法 | 旧路径 | 退役原因 |
|---|---|---|
| GET / HEAD | `/api/opds/proxy` | 服务端跨域 OPDS 代理已移除（Web 容器独立代理） |
| POST | `/api/kosync`、`/api/bookorbit`、`/api/grimmory`、`/api/hardcover/graphql`、`/api/notion*` | 服务端第三方跨域代理已移除 |
| POST | `/api/search-source/proxy` | 旧外部搜索源代理已移除 |
| GET / POST | `/api/v1/search-sources/recommendations`、`/api/v1/search-sources/{sourceId}/token` | 旧推荐搜索挂载与代签搜索凭证协议已移除 |
| 任意 | 旧多源聚合搜索协议（ADR 0015–0017，见 `docs/search-protocol.md`） | 退役；现行发现搜索由 `GET /api/v1/discover/search` + Legado 书源提供 |
