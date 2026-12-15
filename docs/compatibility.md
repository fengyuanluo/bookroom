# 客户端兼容性与接入

BookRoom 实现了四个外部契约。本文写清每个契约以哪个版本为准、怎么接入、和原版有哪些有意的差异。

> **已退役协议：`410 Gone (Retired per ADR 0021)`**。旧 v1 外部搜索源聚合协议（ADR 0015–0017）、推荐搜索/代签路由 `/api/v1/search-sources/*` 以及服务端跨域代理（`/api/opds/proxy`、`/api/kosync`、`/api/bookorbit`、`/api/grimmory`、`/api/hardcover/graphql`、`/api/notion*`、`/api/search-source/proxy`）均已退役并返回 RFC 9457 `410 Gone`。现行发现搜索与书源管理使用 `/api/v1/discover/*`、`/api/v1/legado/*`。

## Readest 云契约

基准：Readest v0.12.26（`apps/readest-app/src/pages/api/sync.ts`、`pages/api/sync/replicas.ts`、`pages/api/sync/replica-keys.ts`、`pages/api/storage/*`、`libs/replicaSyncServer.ts`、`libs/crdt.ts` 与 Supabase 迁移 `004/005/008/010/019/036`，含 `#7664`、`#8023`、`#8095`）。合并逻辑逐函数移植到 `internal/readest/merge.go`，函数名保持一致以便对照。

| 端点 | 状态 | 说明 |
|---|---|---|
| `GET /api/sync` | 完全兼容 | `since` 毫秒、`type`、`book`、`meta_hash`、`limit`；空的首次拉取同样带一条已删除的占位书（Readest 依赖它规避初始同步竞态）；统计行附 `updated_at_ms`/`deleted_at_ms` |
| `POST /api/sync` | 完全兼容 | 书、配置、批注、`statBooks`、`statPages`；返回权威行 |
| `GET/POST /api/sync/replicas` | 兼容 | 推送、单类拉取、`cursors` 批量拉取；错误码 `AUTH/VALIDATION/UNKNOWN_KIND/SCHEMA_TOO_NEW/CLOCK_SKEW/SERVER`；HLC 时钟偏差 ±60 s |
| `GET/POST/DELETE /api/sync/replica-keys` | 兼容 | 仅 `pbkdf2-600k-sha256`；遗忘时同时删除依赖这些盐的加密字段 |
| `GET/POST /api/sync/vocabulary` | 完全兼容 | 生词本：`since_ts`/`since_id` 键集分页（`updated_at` 服务端毫秒戳）；推送按 Readest `mergeEntries` 合并（`modified_at` 新者赢状态/提示/墓碑，例句并集，删除抹掉之前的例句）；格式错误的行跳过并在 `rejected` 里返回；每次最多 100 行 |
| `POST /api/storage/upload` | 兼容 | 返回签名 PUT URL（`/api/storage/objects/<token>`，30 分钟）；上传书文件（`Readest/Books/<哈希>/...`）若同 `partialMD5` 但 `size`/`full_sha256` 与书库既有文件冲突，返回 `409 Conflict` (`{"error": "..."}`，`ReadestError`，不可重试完整性冲突) |
| `GET/POST /api/storage/download` | 兼容 | 包括 Readest 对未编码 `&`、`+` 的容错，以及"按书哈希 + 扩展名"的回退匹配 |
| `GET /api/storage/list`、`DELETE /api/storage/delete` | 兼容 | 见下文差异 |

有意的差异：

- **书文件进共享书库并按作品归组，同步按书单单代表物化。** `Readest/Books/<哈希>/<名>.<书的扩展名>` 上传完成时服务端校验内容的 partialMD5 与路径里的哈希一致，然后入库并按保守规则挂入作品（ADR 0014、ADR 0018）；下载这类键直接指向书库文件，任何用户都能下载书库里的书。`/api/sync` 只同步用户已加入书单、已设阅读状态或主动打开/上传的书文件；同一作品下若用户打开了多个格式文件，服务端通过 `SyncWorkStateTx` 在该作品的全部活 `books` 行间保持书单与阅读状态一致，而阅读进度、批注与统计按具体文件隔离。查找与浏览全库走按作品聚合的 `GET /api/v1/books`。删除这类存储键等于从书库删除该物理文件，仅管理员可做。`cover.png` 若所属作品还没有封面则采用为作品封面（Readest 为 PDF 渲染的封面即由此入库）。
- **不计配额。** `usage` 为实际占用，`quota` 固定为 2⁵⁰。
- **`temp`/`media` 上传** 存在用户私有区，返回 72 小时有效的签名下载地址，而不是公共 CDN。
- **没有统计冷归档。** 所有翻页事件都在库里，响应格式不变。
- **副本字段只校验信封。** 每个字段顶层必须是 `{v,t,s}`（加密字段的 `{c,i,s,alg,h}` 密文信封位于 `v` 内），字段数 ≤64、总大小 ≤64 KiB、清单文件名合法；各类副本内部字段的形状不校验（由客户端负责），每用户行数上限不强制。
- **鉴权失败** 与 Readest 一样返回 403 `{"error":"Not authenticated"}`（副本接口为 401 `code: AUTH`）。
- **GoTrue 登出 `scope`**：访问令牌为无状态 JWT，未与单个刷新令牌绑定，因此 `POST /auth/v1/logout` 兼容接收 `scope=global|local|others` 但始终吊销该用户的全部刷新令牌；单会话登出请使用 `POST /api/v1/auth/logout`。
- **未实现：** CrossPoint 设备码绑定（`/api/crosspoint/*`，改用原生 KOSync + 设备密钥）、分享链接、邮件投递、Readest Voice、翻译配额路由、支付（ADR 0009 中删除的功能）。
- **CBR 不出现在 Readest 书记录里**（ADR 0012）：纯 CBR 作品不可在 Readest 内设书单或状态（返回 `409`）；若同一作品同时包含 CBR 与 Readest 支持的格式（如 PDF、EPUB），则通过可读格式文件物化与同步书单状态。

### 接入 Readest fork

- API 基址：`NEXT_PUBLIC_API_BASE_URL=https://书库地址`（Readest 自动加 `/api`）。
- 登录：把 Supabase 登录换成 `POST /api/v1/auth/login`（或沿用 GoTrue 形状的 `POST /auth/v1/token?grant_type=password`），令牌放进现有的 `getAccessToken()`；用户 ID 取响应里的 `user.id`，存储键前缀是它。
- 签名 URL 由 `BOOKROOM_PUBLIC_URL`（未设置时取请求的 Host；仅在配置 `BOOKROOM_TRUSTED_PROXIES` 且来源 IP 命中时采信 `X-Forwarded-Proto`/`X-Forwarded-Host`）拼成，客户端必须能访问这个地址。
- **服务端跨域代理已退役（`410 Gone (Retired per ADR 0021)`）**：旧 `/api/opds/proxy`、`/api/kosync`、`/api/bookorbit`、`/api/grimmory`、`/api/hardcover/graphql`、`/api/notion*` 与 `/api/search-source/proxy` 均返回 `410 Gone`。Web 版由独立的 Next.js `standalone` 容器运行（`BUILD_STANDALONE=true`），第三方跨域代理在同源 Next.js 路由内完成，不再经由 BookRoom 服务端转发；Tauri 版继续使用 `@tauri-apps/plugin-http`。

## readest.koplugin

插件用 GoTrue 接口登录，再调用同一套 `/api/sync` 与 `/api/storage`，进度、批注、阅读统计都能同步。

1. 设置项 `supabase_url` 改成书库地址（插件会访问 `<地址>/auth/v1/token`；`supabase_anon_key` 随便填，服务端忽略 `apikey` 头）。
2. `readest-sync-api.json` 里的 `base_url` 改成 `<书库地址>/api`。
3. 用 BookRoom 用户名（或邮箱）和密码登录。

"用代码登录"（`requestDeviceCode`/`pollDeviceToken`）未实现，用密码登录即可。插件自己生成的路径里有双斜杠（`/auth/v1//token`），服务端已兼容。

当 Readest 客户端或 `readest.koplugin` 上传书文件至 `/api/storage/objects/<token>`（`Readest/Books/<哈希>/<文件名>`）时，服务端同样核对真实字节的 `partialMD5`、字节大小与 `full_sha256`；若 `partialMD5` 命中既有书库文件但 `size` 或 `full_sha256` 不一致，服务端返回 `409 Conflict`（JSON `{"error": "..."}`，对应 `ReadestError`），客户端应视为不可重试的完整性冲突并直接提示用户，不得静默吞错或无限重试；若内容与路径中的 `bookHash` 不一致，则返回 `400 Bad Request`。

## KOSync（KOReader、CrossPoint 等）

基准：`koreader/koreader-sync-server` 与 `pid1/kosync-conformance` SPEC v1。七个端点中实现了 `healthcheck`、`users/create`（固定返回 402 / 2005，注册关闭）、`users/auth`、`PUT syncs/progress`、`GET syncs/progress/:document`。

- 服务器：`<书库地址>/kosync`。
- 用户名：任意（建议填 BookRoom 用户名）；密码：在 BookRoom 生成的**设备密钥**。KOReader 发送的是密码的 MD5，服务端只存它的 SHA-256。
- 文档识别：推荐 Binary（partialMD5）模式，直接对上书库的书哈希；Filename 模式也能用，服务端按原始文件名的 MD5 关联到书库里的书。
- 与 Readest 互通：EPUB 的 XPointer 会写进该用户的 Readest 书配置并同步更新作品阅读进度（按书名匹配遇到同作品多个 EPUB 文件时优先命中主版本）；`GET` 返回 KOSync 与 Readest 两边较新的位置（来自 Readest 时 `device` 为 `Readest`）。PDF、CBZ 的页码只在 KOSync 内部同步。
- 兼容细节：未知文档返回 `200 {}`；`timestamp` 为服务端秒；`progress` 原样以字符串存取；不要求 `Accept` 头；`document` 不能含 `:`、`/` 和空白。
- CrossPoint：把校验方式改为 Binary；它的 OPDS 客户端只认 EPUB。

## OPDS 1.2

- 地址：`<书库地址>/opds`，HTTP Basic，用户名 + 账号密码或设备密钥（推荐设备密钥，便于单独吊销）。
- 根目录：最近添加、按书名、在读、书单（逐级导航，书单内先列子书单再列书）、标签、OpenSearch 搜索。
- 每页 25 部作品，带 `first/last/previous/next` 与 `opensearch:totalResults`（作品总数），条目 `<id>` 固定为 `urn:bookroom:work:{workId}`。
- 同一作品按 `files` 顺序（主版本排第一）输出多条获取链接 `http://opds-spec.org/acquisition`，指向各自原文件（支持 Range）并附带字节大小 `length` 与格式 `title`（同作品存在多个同格式文件时附加原始文件名区分）；封面同时给出 `image` 与 `image/thumbnail`。
- TXT 以 `text/plain` 提供；未实现 OPDS 2.0 与 OPDS-PSE（ADR 0001）。
