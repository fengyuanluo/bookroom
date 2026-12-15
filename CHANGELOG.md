# Changelog

## 0.1.0 — 未发布

首个版本（涵盖初版上线及 2026-11-25 至 2026-12-07 的架构演进，以及 ADR 0021/0022 的 v2 收敛）。

- **OpenAPI 契约与核心框架**：OpenAPI 3 规格从初版 76 个操作演进至当前 **104 条路径 / 127 个操作**，生成 Gin strict server；`GET /openapi.json` 自描述；RFC 9457 错误响应；`serve`、`import`、`user add|passwd|list`、`backup`、`version` CLI；多架构容器镜像。
- **书库、多格式作品聚合与 Readest 同步（ADR 0014、ADR 0018）**：
  - `partialMD5` 内容寻址存储，支持 `EPUB / PDF / MOBI / AZW / AZW3 / CBZ / CBR / FB2 / FBZ / TXT / MD` 共 11 种格式入库、内嵌元数据与封面解析、键集分页、书单树、标签与阅读状态。
  - 书单作用域按需物化与墓碑复活（ADR 0014）；Readest 云契约对齐 v0.12.26（`/api/sync`、`merge.go`、`/api/sync/replicas`、`/api/sync/replica-keys`、`/api/sync/vocabulary`、`/api/storage/*`），统计聚合下推 SQL（`stat_books`/`stat_pages`），GoTrue 登录兼容 `readest.koplugin`。
  - 引入 `works` / `library_books` / `user_work_states` 三表正交作品聚合模型（迁移 `00006_works.sql` 与 Go 迁移 `00007`）：保守自动归组、主版本格式优先级与置顶（`PUT /api/v1/works/{workId}/primary`）、单文件拆分迁移（`POST /api/v1/books/{hash}/move`）、整部作品查询与删除（`GET/DELETE /api/v1/works/{workId}`）、自定义封面替换/删除（`PUT/DELETE /api/v1/books/{hash}/cover`）、$O(N)$ 重复作品扫描与合并（`GET /api/v1/works/duplicates`、`POST /api/v1/works/merge`）以及 `SyncWorkStateTx` 跨格式状态收敛。
  - KOSync 协议（设备密钥登录，EPUB XPointer 与 Readest 作品进度互通）与 OPDS 1.2 目录（按作品输出多格式获取链接）。
- **v2 极简架构：Legado 书源引擎、SSE 发现与独立 Web 容器（ADR 0021）**：
  - 归档跨仓共享 Go SDK 与旧外部聚合搜索服务；服务端以 `api/openapi.yaml` 为唯一契约真相源，撤销服务端跨域代理与 Web 静态托管（旧代理、推荐搜索路由与旧多源聚合协议统一返回 `410 Gone (Retired per ADR 0021)`）。Web 由独立 Next.js `standalone` 容器同域分流运行。
  - 全兼容三分支 Legado 3.x 文本书源（`bookSourceType=0/3`，明确拒绝 WebView 依赖返回 `422 unsupported_browser_capability`）；内置纯 Go ZIP/RAR/7z 解压与 GBK/Big5/UTF-16 转码（`internal/packager`）；`mainJs`、标准 `ExploreKind`、`RuleSub`、`ReplaceRule`。
  - 不可信规则与 Goja 脚本隔离在 `bookroom legado-worker` 子进程（`GOMEMLIMIT`、50ms `statm` RSS 硬看门狗 `SIGKILL` + 自动重启、`oom_score_adj=1000`）；SSRF 守卫收敛至 `internal/netutil`，仅对 `BOOKROOM_TRUSTED_SOURCE_HOSTS` 精确放行受信源并透传上游 `problem+json`。
  - 新增 `GET /api/v1/discover/search` SSE 并发搜书与 `internal/searchrank` 4 桶排序、`/api/v1/discover/{catalog,sources/{sourceId}/kinds,books,book,cover,import}` 与 `/api/v1/legado/*` 书源/订阅/替换规则管理。
  - 连载 EPUB3 版本化（迁移 `00013`、`serial_chapters`、`book_versions`）：确定性增量追更、旧章字节恒定、原子版本切换与进度继承；TXT 章节源为一次性静态快照。
- **Legado 管理对齐阅读Sigma（ADR 0022）**：
  - 书源摘要物化排序/筛选列（迁移 `00020`）、多维分页与分组管理、多选批量与按选导出；两阶段导入（preview/commit）自动跳过不兼容源；迁移 `00021` 一次性清理存量音频/图片/视频与 WebView 依赖源。
  - `POST /api/v1/legado/sources/check` 分阶段 SSE 校验（域名、搜索、发现、详情、目录、正文），按失败阶段写入失效分组并更新 `respond_time`，绝不改写 `bookSourceComment`；支持 `deep`/`quick`/`search_only` 模式、源级与 per-host 并发控制、分阶段预算、12 秒 SSE 心跳与 `done` 截断统计。
  - 新增 `GET /api/v1/discover/book` 单书详情；`GET /api/v1/discover/search` 的 `scope` 支持按分隔符匹配分组 token。
- **模块化 28 源元数据刮削引擎与 Agent 诊断（ADR 0019）**：
  - 重构 `internal/scrape` 为 `providers/<id>/` 独立自注册子包架构，新增 `Descriptor`、`Configurable`、`CoverHeaderProvider`、`PauseResetter`、`HTTPClient` 统一限流分类与双层密钥脱敏器，并将 `provider_state` 扩展为非密钥运行时配置表（迁移 `00008_provider_configs.sql`）。
  - 深度加固原有 5 源（`googlebooks`、`openlibrary`、`hardcover`、`douban`、`xiaoshuohub`），并分批新增 23 个元数据源至 28 源：全球综合（`applebooks`、`ibdb`、`isbndb`、`wikidata`、`wikisource`）、CJK 与轻小说（`weread`、`bangumi`、`ranobedb`、`openbd`、`ndl`）、漫画与图像小说（`mangabaka`、`anilist`、`mangadex`、`mangaupdates`、`jnovelclub`、`comicvine`）、欧美国家书目与学术开放库（`crossref`、`openalex`、`dnb`、`libris`、`fantlab`、`litres` 及 opt-in `lubimyczytac`）。
  - 新增 4 个管理员控制与诊断端点：`PUT /api/v1/metadata/providers/order`、`PATCH /api/v1/metadata/providers/{providerId}`、`DELETE /api/v1/metadata/providers/{providerId}/pause` 与 `POST /api/v1/metadata/providers/{providerId}/test`；支持 8 并发优先级搜索、`WorkType` 路由匹配、排位加权最高 +4 及核心缺口级联 `autoFill`。
- **许可证与文档规范**：补齐根目录 `LICENSE`（AGPL-3.0）、`ACKNOWLEDGMENTS.md`（上游项目、Go 依赖与 28 个元数据源条款致谢）与 `ADR 0019`；`make check` 增加退役依赖/文档漂移门禁（`check-drift`）与只读生成代码漂移校验。
