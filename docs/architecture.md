# 架构

BookRoom 是一个进程：Gin HTTP 服务、一个 SQLite 文件、一个数据目录、一个后台刮削 goroutine。设计取舍见 `docs/adr/`，本文讲代码怎么组织、数据怎么流动。

```mermaid
flowchart LR
  subgraph Clients
    R[Readest fork<br/>Tauri / Web]
    KP[KOReader +<br/>readest.koplugin]
    KO[KOReader / CrossPoint<br/>KOSync + OPDS]
    A[Agent / 脚本]
  end
  R -- "/api/sync /api/storage<br/>/api/sync/replicas" --> H
  KP -- "/auth/v1 + /api/sync" --> H
  KO -- "/kosync  /opds" --> H
  A -- "/api/v1  /openapi.json" --> H
  R -. "Web 版跨域代理<br/>/api/opds/proxy …" .-> H
  H[httpapi<br/>生成的 strict server] --> S[服务层<br/>auth library readest<br/>kosync opds stats scrape proxy]
  S --> DB[(SQLite WAL<br/>读池 + 单写连接)]
  S --> FS[数据目录<br/>library/ covers/ objects/]
  W[scrape worker] --> S
  W -- 限速 HTTP --> M[28 个模块化元数据源<br/>出版书 / 网文 / 漫画 / 学术]
```

## 分层

| 层 | 包 | 职责 | 手写还是生成 |
|---|---|---|---|
| 契约 | `api/openapi.yaml` | 全部 99 个操作、请求响应结构、鉴权方式（共享 Schema 与 `bookroom-sdk/schema/common.openapi.yaml` 同步，见 ADR 0020） | 共享部分机械同步 + 私有操作手写，唯一真相源 |
| 路由与类型 | `internal/api` | Gin 路由、参数绑定、`StrictServerInterface`、内嵌规格（**仅允许 `httpapi` 与 `cmd/bookroom` 引用**，由 `internal/arch_test.go` 守卫） | oapi-codegen 生成 |
| HTTP 适配 | `internal/httpapi` | 实现 `StrictServerInterface`：把 API 类型与 `internal/model` 领域对象互转；按规格 `security` 鉴权；按协议族渲染错误；规格校验中间件 | 手写，薄 |
| 领域模型 | `internal/model` | 跨服务共享的纯 Go 领域结构（`Work`、`BookFile`、`WorkState`、`Candidate` 等），**零 Gin 与零 `internal/api` 依赖** | 手写 |
| 服务 | `internal/{auth,library,readest,kosync,opds,stats,scrape,proxy}` | 业务规则，仅依赖 `internal/model` 与 `bookroom-sdk`，不依赖 Gin 或 `internal/api` | 手写 |
| 数据访问 | `internal/store` + `internal/store/db` | 连接池、事务、迁移；类型安全的查询 | 迁移与查询 SQL 手写，Go 代码 sqlc 生成 |
| 入口 | `cmd/bookroom` | `serve`、`import`、`user`、`backup` 命令，依赖装配 | 手写 |

规则：服务只返回 `apperr.Error`（带 HTTP 状态和稳定代码）或普通 error；HTTP 层决定线格式，并负责 `internal/api` ↔ `internal/model` 的双向映射（`internal/arch_test.go` 永久禁止任何非传输层包 import `internal/api`）。服务之间只有 `scrape → library`、`readest → library` 两条依赖。

### 方案 A+ 搜索与生态边界（ADR 0020）

- **数据面严格解耦**：BookRoom 主库仅提供本地单馆藏的浏览、搜索（`/api/v1/sources` 固定只返回 `id: "library"`）与受 SSRF 守卫的流式/导入代理，**绝不在服务端聚合或混排外部搜索源结果**；多源聚合搜索与社区源托管由 `bookroom-search` 或基于 `bookroom-sdk/provider` 的独立服务承担。
- **控制面推荐挂载与代签凭证**：当管理员配置 `BOOKROOM_PAIR_SEARCH_URL` / `BOOKROOM_RECOMMENDED_SEARCH_SOURCES` 与独立 `BOOKROOM_DELEGATED_SEARCH_SECRET` 时，已登录用户可通过 `GET /api/v1/search-sources/recommendations` 与 `POST /api/v1/search-sources/{sourceId}/token` 获取推荐外部搜索源并签发短生命周期的专用搜索 JWT（`iss="bookroom"`、`aud="bookroom-search"`、`scope="search"`），与主库登录/存储令牌物理隔离。

## 服务一览

| 包 | 拥有的数据 | 要点 |
|---|---|---|
| `auth` | `users` `refresh_tokens` `devices` `revoked_jtis` | Argon2id 密码；HS256 访问令牌（默认 1 h，绑定 `users.token_version` 登出/改密即时吊销）+ 轮换的刷新令牌（只存 SHA-256，用过即删）；独立存储签名密钥（`BOOKROOM_STORAGE_SECRET` / `storage.key`）与独立代签搜索密钥（`BOOKROOM_DELEGATED_SEARCH_SECRET`）；设备密钥只存 `sha256(md5hex(key))`，正好对上 KOSync 发来的 `x-auth-key`；OPDS Basic 认证校验用户名匹配且缓存 5 分钟，改密码或吊销即清空 |
| `library` | `works` `library_books` `user_work_states`，文件与封面 | `bookroom-sdk/hash.PartialMD5`（与 KOReader 金向量一致）+ `full_sha256`/`size` 409 碰撞守卫（`SRV-LIB-001`）；`protocol.ComputeWorkKey` 与 `VerifiedPartialMd5`；EPUB OPF / PDF Info / CBZ·CBR ComicInfo / 文件名解析；多格式作品保守自动归组、主版本选择、重复扫描与合并拆分（ADR 0018）；按需物化与跨格式同步用户的 Readest 书单和阅读状态（ADR 0014、ADR 0018）；元数据编辑、锁定和传播；列表、书单、标签、发现分面 |
| `readest` | `books` `book_configs` `book_notes` `stat_*` `replicas` `replica_keys` `vocabulary` `files` | `/api/sync` 合并规则逐函数移植自 Readest v0.12.26（`merge.go` 与 `pages/api/sync.ts` 同名对照）；推送落库后调 `SyncWorkStateTx` 同步同作品其他活文件状态；存储签名 URL；副本 CRDT；生词本同步 |
| `kosync` | `kosync_progress` `kosync_links` | 协议逐字节兼容；EPUB XPointer 写进 Readest 的书配置并同步作品进度，防回退规则照搬 Readest 的 CrossPoint 实现 |
| `opds` | — | OPDS 1.2 Atom：根导航、最新、按书名、在读、书单层级、标签、OpenSearch，25 部作品一页，单条目输出多格式获取链接 |
| `stats` | — | 从 `stat_pages` 实时聚合，按时区切天，连续天数取全部历史 |
| `scrape` | `scrape_jobs` `provider_state` | 28 个自注册元数据源（`internal/scrape/providers/*` + `all/batch_*.go`），统一 `Provider` 与可选 `Describable`/`Configurable`/`CoverHeaderProvider`/`PauseResetter` 接口；每源独立令牌桶限流与双层密钥脱敏；支持运行时非密钥配置、优先级重排与 Agent `/test` 探针；后台按动态优先级级联精确匹配补缺（ADR 0019） |
| `proxy` | — | Readest Web 版的跨域代理与外部导入代拉；拨号时 SSRF 校验（`code.dny.dev/ssrf`，`PROXY_ALLOW_PRIVATE` 不含 CGNAT `100.64.0.0/10`，内网域名由 `BOOKROOM_PROXY_ALLOW_INTERNAL_NAMES` 单独控制，`PROXY_TRUSTED_HOSTS` 拒绝对回环/私网放行且默认限 `80/443`），每次重定向重查，跨源去掉凭据，`import` 时拒绝与主库令牌相同的 `X-Upstream-Authorization`（`400`） |

## 关键数据流

### 入库

1. 上传流式写进 `tmp/`（受 `BOOKROOM_MAX_UPLOAD_BYTES` 限制）；服务端导入命令则先按格式优先级（`EPUB > AZW3 > MOBI > AZW > FB2 > FBZ > CBZ > PDF > TXT > MD > CBR`）排序待导入文件，再硬链接原文件（符号链接改走文件复制）。
2. 计算 partialMD5；已在书库则直接返回（幂等；若管理员显式指定了与已有记录冲突的 `workId` 则返回 `409`）。
3. 解析内嵌元数据；`TXT`、`MOBI` 等无内嵌元数据的格式从文件名取书名作者（规则移植自 Readest `extractTxtFilenameMetadata`）。
4. 文件放到 `library/<哈希前两位>/<哈希>/<哈希>.<扩展名>`。
5. 一个事务里：按管理员显式 `workId` 或保守自动归组（精确 ISBN-13 → 归一化书名+作者，校验卷册标与作者黑名单）挂入已有 `works` 并补全空未锁定字段，或新建 `works`；确认采用封面时写入 `covers/<作品32位十六进制前两位>/`；插入 `library_books` 并重算 `primary_hash`；仅当需要为用户物化（如带显式书单或 `import` 默认物化）时插入一条 Readest 书记录并同步 `user_work_states`（CBR 除外，ADR 0012、ADR 0014、ADR 0018）；按 `work_id` 排队刮削任务。
6. 唤醒刮削 worker。

### Readest 同步

- **拉取** `GET /api/sync?since=`：书记录按服务端写入的 `synced_at` 游标（服务端合并改写行时也会推进，不碰 `updated_at`）；配置和批注按 `updated_at`/`deleted_at`；统计按 `updated_at`。带 `limit` 时只返回一页并补齐到最后一个毫秒，客户端用严格的 `> cursor` 不会漏行。
- **推送** `POST /api/sync`：整个批次一个写事务。书记录整行 LWW，阅读状态、封面、元数据组、书单组各有字段级时钟（墓碑行复活时清空死前书单与阅读状态，以当前 `user_work_states` 铺底）；配置保留被省略的列、朗读包取并集；批注同一 ID 跨书副本按最近变更去重、墓碑优先；翻页事件重复时保留更长的时长；整批落库后按去重 `work_id` 调用 `SyncWorkStateTx` 将书单与阅读状态同步刷齐到同作品其他活 `books` 行，再回读权威行返回客户端。
- **管理员在 Readest 里改元数据**：合并后若该文件在书库且元数据时钟新于所属 `works.updated_at`，写回 `works`、锁定改动的字段并传播给其他用户的活 `books` 行（不传播单文件 `page_count`）。

### KOSync ↔ Readest

`PUT /kosync/syncs/progress` 先存 KOSync 自己的位置；若是 EPUB XPointer（以 `/body` 开头），解析文档 ID 对应的书（已保存的链接 → 书哈希 → 原始文件名的 MD5 → 书名 + 第一作者；同作品下存在多个 EPUB 时优先选主版本），写进该用户的书配置并调用 `SyncWorkStateTx` 更新作品阅读进度。`GET` 时比较 KOSync 记录与 Readest 配置的更新时间，返回较新的一个。

### 刮削

```mermaid
sequenceDiagram
  participant L as library
  participant W as scrape worker
  participant P as 元数据源 (28 个)
  L->>W: 入库后按 work_id 排队 + 唤醒
  W->>W: 取到期任务，按生效优先级遍历已启用源
  alt 非网文且有 ISBN
    W->>P: 适用出版/漫画/学术源按 ISBN 查询
  else 无 ISBN 且非纯出版书
    W->>P: 支持 webnovel 的源按书名+作者查询
  end
  P-->>W: 候选
  W->>W: 只接受精确匹配（核心缺口补齐即提前结束）
  W->>L: 仅写空的、未锁定的字段（不锁定）
  Note over W,P: 429 / 配额低水位 / 不可达 → 持久化 paused_until 与脱敏 last_error，任务改期
```

手动流程：`POST …/metadata/search` 以 6 并发（单源 8 秒超时）查询符合 `workType` 的适用源，返回打分候选（基准 30 分、ISBN 一致 +40 / 不一致 -40、书名相似度最高 +25、作者相似度最高 +15、有封面 +10、动态优先级排位加权最高 +10）；`POST …/metadata/apply` 写入所选字段并锁定，封面下载经 `code.dny.dev/ssrf` 拨号守卫并在跨主机重定向时剥离 `Referer`/`Authorization`/`Cookie`。运行时治理与探活通过 `/api/v1/metadata/providers*` 完成（见 [ADR 0019](adr/0019-modular-metadata-providers.md)）。

## 并发与性能

- 写操作全部走单连接写池，事务以 `BEGIN IMMEDIATE` 开始，不会在事务中途升级锁；读操作走独立读池，WAL 下与写并发。
- 列表用键集分页（`FROM works w LEFT JOIN user_work_states u`，零 `GROUP BY`，游标里是排序列值和作品 ID `w`），索引覆盖每种排序，页内按 `work_id IN (...)` 批量水合 `files[]`；计数把作品过滤和用户状态过滤分开，默认列表不必把每部作品都与用户行连接。相关性搜索（`listRelevance`）采用单趟 `ORDER BY w.created_at DESC, w.id DESC LIMIT 2001` 探针配合 9 列精简投影（无书单/阅读状态过滤时跳过 `user_work_states` 连接），超过 2,000 命中时复用该 `probeRows[:2000]` 窗口消除重复回退扫描，并通过单条件拆分 `UNION ALL` + `ORDER BY +w.created_at DESC` 让 `works_norm_title` / `works_norm_author`（迁移 `00012`）/ `works_isbn` / `works_title` 全部命中索引，结合 `Service.scorer`（`PrepareQuery`/`ScorePrepared`）与 `Store.QueryRead` 语句缓存，裁出本页 `<= 50` 条后再按主键批量水合完整作品与用户状态。重复作品扫描采用单趟 $O(N)$ 哈希分桶与并查集，严禁 $O(N^2)$ 两两字符串比较。启动和每小时执行 `PRAGMA optimize`，导入后也执行，保证规划器选中部分索引。
- 两万本书的实测（AMD EPYC 9575F，`GOMAXPROCS=4`，`make bench` `-benchtime 50x` 三轮中位值）：

| 操作 | 耗时 |
|---|---|
| 列表首页 / 按书名 / 第 300 页（键集） | ≈ 1.6 ms（`1.58 / 1.54 / 1.71 ms`） |
| 两字中文相关性搜索（2 万命中取 2 千打分水合 50 条） | ≈ 9.4 ms（`2.45 MB`, `26.8k allocs`） |
| 罕见词搜索 / 发现罕见词（全表 LIKE 单趟探针） | ≈ 14.5 / 14.2 ms（`~50 KB`, `317 allocs`） |
| 按书单 / 按标签 | ≈ 2.9 / 5.9 ms |
| 书单树 | ≈ 0.7 ms |
| Readest 分页拉取 500 本 | ≈ 2.4 ms |
| Readest 一次推送 100 本 | ≈ 15.9 ms |
| 新设备一次拉全量 2 万本（含 JSON 编码） | ≈ 173 ms |

## 安全

- 鉴权完全由规格的 `security` 驱动：同一操作的多个方案取或，方案内取与；`bearerAuth: [admin]` 表示仅管理员。共享书库的删除和元数据写入仅管理员可做。
- 存储 URL 是 HS256 签名的 30 分钟能力令牌（独立 `BOOKROOM_STORAGE_SECRET` / `DATA_DIR/storage.key` 密钥，禁止与 `JWT_SECRET` 共用），绑定用户、对象键和读写方向；代签搜索令牌使用独立 `BOOKROOM_DELEGATED_SEARCH_SECRET`（禁止与 `JWT_SECRET`、`STORAGE_SECRET` 共用）。
- 代理：仅 http(s)；拨号时拒绝回环、链路本地、CGNAT（`100.64.0.0/10`）与私网（可通过 `BOOKROOM_PROXY_ALLOW_PRIVATE` 仅放行 RFC 1918 / ULA 私网；回环、链路本地与 CGNAT 始终拒绝；单标签/内网后缀域名需显式配置 `BOOKROOM_PROXY_ALLOW_INTERNAL_NAMES`）；`BOOKROOM_PROXY_TRUSTED_HOSTS` 启动校验禁止回环/链路本地/私网/CGNAT 字面量及 `localhost`，未指定端口默认仅放行 `80/443`；响应头白名单（剥离 `WWW-Authenticate`）、非安全 MIME 改为 `application/octet-stream`、加 `CSP: sandbox`。
- 刷新令牌、设备密钥只存哈希；登录对不存在的用户也做一次 Argon2 运算，避免按耗时探测用户名。
- 请求体：上传受配置上限约束，其余 32 MiB。

## 数据表

| 表 | 主键 | 说明 |
|---|---|---|
| `users` `refresh_tokens` `devices` `revoked_jtis` | | 账号、凭据与持久化 JTI 吊销表（迁移 `00011`） |
| `works` | `id`（`wk_<32hex>`） | 共享作品元数据、独占封面、锁定字段、刮削来源、主版本与置顶哈希 |
| `library_books` | `hash` | 共享书库物理文件表（关联 `work_id`） |
| `user_work_states` | `(user_id, work_id)` | 保存作品级书单、阅读状态并缓存最新进度 |
| `books` | `(user_id, book_hash)` | Readest 书记录（列名与 Readest 一致） |
| `book_configs` | `(user_id, book_hash)` | 阅读位置、显示设置、朗读包 |
| `book_notes` | `(user_id, book_hash, id)` | 高亮、批注、书签、手写 |
| `stat_books` `stat_pages` | | KOReader 格式的阅读统计 |
| `replicas` `replica_keys` | | 客户端配置 CRDT 与加密盐 |
| `vocabulary` | `(user_id, id)` | Readest 生词本 |
| `files` | `(user_id, file_key)` | 每用户存储对象（书库文件不在此表） |
| `kosync_progress` `kosync_links` | | KOSync 位置与文档→书链接 |
| `scrape_jobs` `provider_state` | `work_id` / `provider` | 按作品排队的刮削队列与元数据源运行态（`paused_until` 及迁移 `00008` 新增的 `enabled`、`priority`、`rate_limit`、`settings_json`、`last_error`） |

时间一律存 UTC 毫秒整数；SQL 基本只用 SQLite 与 PostgreSQL 都支持的写法，例外清单见 ADR 0003。
