# Changelog

## 0.1.0 — 未发布

首个版本（涵盖初版上线及 2026-11-25 至 2026-12-07 的架构演进）。

- **OpenAPI 契约与核心框架**：OpenAPI 3 规格从初版 76 个操作演进至 97 个操作，生成 Gin strict server；`GET /openapi.json` 自描述；RFC 9457 错误响应；`serve`、`import`、`user add|passwd|list`、`backup`、`version` CLI；多架构容器镜像。
- **书库、多格式作品聚合与 Readest 同步（ADR 0014、ADR 0018）**：
  - `partialMD5` 内容寻址存储，支持 `EPUB / PDF / MOBI / AZW / AZW3 / CBZ / CBR / FB2 / FBZ / TXT / MD` 共 11 种格式入库、内嵌元数据与封面解析、键集分页、书单树、标签与阅读状态。
  - 书单作用域按需物化与墓碑复活（ADR 0014）；Readest 云契约对齐 v0.12.26（`/api/sync`、`merge.go`、`/api/sync/replicas`、`/api/sync/replica-keys`、`/api/sync/vocabulary`、`/api/storage/*`），统计聚合下推 SQL（`stat_books`/`stat_pages`），GoTrue 登录兼容 `readest.koplugin`。
  - 引入 `works` / `library_books` / `user_work_states` 三表正交作品聚合模型（迁移 `00006_works.sql` 与 Go 迁移 `00007`）：保守自动归组、主版本格式优先级与置顶（`PUT /api/v1/works/{workId}/primary`）、单文件拆分迁移（`POST /api/v1/books/{hash}/move`）、整部作品查询与删除（`GET/DELETE /api/v1/works/{workId}`）、自定义封面替换/删除（`PUT/DELETE /api/v1/books/{hash}/cover`）、$O(N)$ 重复作品扫描与合并（`GET /api/v1/works/duplicates`、`POST /api/v1/works/merge`）以及 `SyncWorkStateTx` 跨格式状态收敛。
  - KOSync 协议（设备密钥登录，EPUB XPointer 与 Readest 作品进度互通）与 OPDS 1.2 目录（按作品输出多格式获取链接）。
  - 托管 BookRoom Reader Web 静态导出（`BOOKROOM_WEB_DIR`），附带跨源隔离（COOP/COEP）以支持前端搜索。
- **多源搜索、流式代理与统一 Explore 协议（ADR 0015–ADR 0017）**：
  - 外部 BookRoom 搜索源接入、主服务端流式代拉入库（`POST /api/v1/books/import`）、`POST /api/search-source/proxy` 跨域代理与 `search_source` 副本同步（ADR 0015）。
  - NDJSON 流式搜索零缓冲透传、导入响应头超时配置（`BOOKROOM_IMPORT_HEADER_TIMEOUT`）、按鉴权作用域隔离 `singleflight` 去重以及分层候选可选字段（ADR 0016）。
  - 接入 `github.com/fengyuanluo/bookroom-sdk`（v0.3.0），新增统一子源列表（`GET /api/v1/sources`）、4 个 Explore 发现端点（`/api/v1/explore/catalog`、`/api/v1/explore/sources/{sourceId}/kinds`、`/api/v1/explore/sources/{sourceId}/action`、`/api/v1/explore/books`）与受控相关性排序（ADR 0017）。
- **模块化 28 源元数据刮削引擎与 Agent 诊断（ADR 0019）**：
  - 重构 `internal/scrape` 为 `providers/<id>/` 独立自注册子包架构，新增 `Descriptor`、`Configurable`、`CoverHeaderProvider`、`PauseResetter`、`HTTPClient` 统一限流分类与双层密钥脱敏器，并将 `provider_state` 扩展为非密钥运行时配置表（迁移 `00008_provider_configs.sql`）。
  - 深度加固原有 5 源（`googlebooks`、`openlibrary`、`hardcover`、`douban`、`xiaoshuohub`），并分批新增 23 个元数据源至 28 源：全球综合（`applebooks`、`ibdb`、`isbndb`、`wikidata`、`wikisource`）、CJK 与轻小说（`weread`、`bangumi`、`ranobedb`、`openbd`、`ndl`）、漫画与图像小说（`mangabaka`、`anilist`、`mangadex`、`mangaupdates`、`jnovelclub`、`comicvine`）、欧美国家书目与学术开放库（`crossref`、`openalex`、`dnb`、`libris`、`fantlab`、`litres` 及 opt-in `lubimyczytac`）。
  - 新增 4 个管理员控制与诊断端点：`PUT /api/v1/metadata/providers/order`、`PATCH /api/v1/metadata/providers/{providerId}`、`DELETE /api/v1/metadata/providers/{providerId}/pause` 与 `POST /api/v1/metadata/providers/{providerId}/test`；支持动态优先级并发搜索、`WorkType` 路由匹配及核心缺口级联 `autoFill`。
- **许可证与文档规范**：补齐根目录 `LICENSE`（AGPL-3.0）、`ACKNOWLEDGMENTS.md`（上游项目、Go 依赖与 28 个元数据源条款致谢）与 `ADR 0019`。
