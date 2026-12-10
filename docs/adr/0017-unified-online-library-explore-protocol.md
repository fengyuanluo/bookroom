# 0017. 统一子源发现、在线书库展示与透传协议

Status: superseded by [ADR 0021](0021-slim-v2-architecture.md)
Check: retired (replaced by standard Legado 3.x `ExploreKind` + `GET /api/v1/discover/catalog` / `/books`; `bookroom-sdk` archived)

在 ADR 0015 与 ADR 0016 的多源搜索契约之上，统一主 BookRoom 书库与外部聚合搜索源（如 `bookroom-search` 及其接管的 Legado 书源与在线目录）的子源发现、分类展示、交互筛选和分页浏览协议。按方案 A+ 数据面严格解耦原则（`ARCH-013/014`），`BookRoom` 主书库在 `/api/v1/sources` 与 `/api/v1/explore/catalog` 中**只暴露本地单一 `id: "library"` 子源**（`mode: "library"`），永不在服务端代理或聚合外部 BRS 渠道；客户端直接或经 `/api/search-source/proxy` 访问外部搜索端的独立 `/api/v1/sources` 与 `/api/v1/explore/*`。

## 决策

### 1. 采用 `github.com/fengyuanluo/bookroom-sdk` 作为共享线协议与算法基座

- 将跨服务端共用的 Wire 类型（`protocol`）、Legado 发现规则与 6 列弹性网格布局（`explore`）以及中英文相关性排序（`relevance`）沉淀至零第三方依赖的 `github.com/fengyuanluo/bookroom-sdk`。
- BookRoom 仍以 `api/openapi.yaml` 作为 HTTP 契约唯一真相源，通过新增与 `bookroom-sdk/protocol` 1:1 对齐的 OpenAPI Schema（`SubSource*`、`Explore*`、`FlexChildStyle`）生成服务端接口，并在端到端测试中同时使用 `bookroom-sdk/client` 验证线格式完全互通。

### 2. 统一子源发现（`GET /api/v1/sources`）

- 新增 `GET /api/v1/sources` 返回 `SubSourceListResponse`。
- BookRoom 主库以单个 `library` 子源呈现（`id: "library"`、`name: "BookRoom Library"`、`group: "Library"`、`kind: "library"`、`enabled: true`、`supportsSearch: true`、`supportsExplore: true`、`formats` 为当前支持的全部电子书/漫画格式），使客户端无需区分“主库”与“外部源”即可使用同一套发现与筛选界面。

### 3. 双模式 Explore 展示、筛选与透传协议

- 新增四个端点构成统一 Explore 契约：
  - `GET /api/v1/explore/catalog`：返回协议版本 `protocolVersion: 1`、模式 `mode`（`library | passthrough | hybrid`）、源列表 `sources` 及结构化分面筛选组 `filters`（`shelf`、`tag`、`format`、`status`、`workType`、`sort`）。
  - `GET /api/v1/explore/sources/{sourceId}/kinds`（可选 `?refresh=true`）：按源返回 `ExploreKind[]`；未知 `sourceId` 返回 `404`。
  - `POST /api/v1/explore/sources/{sourceId}/action`：执行交互式动作（透传模式供 `text` / `toggle` / `select` / `button` 更新状态并刷新分类；BookRoom `library` 模式刷新返回最新分类），未知 `sourceId` 返回 `404`。
  - `GET /api/v1/explore/books`：按 `sourceId`、`kindId` 与显式查询参数（`q`、`shelf`、`recursive`、`tag`、`format`、`status`、`workType`、`sort`、`order`、`page`、`cursor`、`limit`）分页返回 `BookPage`。
- **6 列弹性网格与无状态 `kindId`**：BookRoom 主库的快捷视图（全部、最近添加、最近更新、在读、未读、读完）、用户高频书单及共享高频标签通过 `bookroom-sdk/explore.CalculateFlexRows(..., 6)` 计算每项 1..6 跨度；各视图使用无状态可解码 `kindId`（如 `all`、`sort:added`、`status:reading`、`shelf:<path>`、`tag:<name>`），在 `GET /api/v1/explore/books` 中解码并与显式过滤条件按 `AND` 组合后直接复用 `library.Service.List` 键集分页（点击父级书单 `kindId` 默认递归包含子书单）。
- **受控相关性排序**：当 `GET /api/v1/explore/books` 带非空 `q` 且显式指定 `sort=relevance` 时，若命中总数 `<= 500` 则使用 `bookroom-sdk/relevance.Rank` 做中英文与占位词加权排序；若命中数超过 500 则回退至键集排序，防止两万本书库全表重排引发延迟退化。

### 4. Web 代理白名单扩展

- 在 `internal/proxy.validSearchSourcePath` 中放行全部 5 个新协议路径（严格要求 `sourceId` 匹配 `[A-Za-z0-9._-]+` 并拒绝 `.`、`..`、编码斜杠/点号与错误方法），使 Web 版客户端通过 `POST /api/search-source/proxy` 即可透明访问外部源的发现目录与交互动作。

## 考虑过的方案

- **仅在主库保留原有 `/api/v1/books` + `/api/v1/shelves` + `/api/v1/tags`，不为 BookRoom 实现 `/api/v1/explore/*`**：客户端仍需为“主库浏览”和“外部源发现”维护两套代码，违背统一协议设计。
- **在 SQLite 中持久化生成随机 `ek_*` `kindId` 映射表**：主库书单与标签随用户实时变化，无状态可读编码（`shelf:...`、`tag:...`、`status:...`、`sort:...`）无需额外表或缓存淘汰即可在多实例和重启后保持稳定。
- **在 `q` 非空时无条件对全库匹配结果做内存相关性重排**：当 1 个单字查询命中数千上万本书时会导致明显延迟；限定 `sort=relevance` 且候选 `<= 500` 时才在内存重排，兼顾精度与两万本书库的毫秒级分页性能。

## 后果

- Readest 客户端只需一套 `exploreClient` 即可同时驱动主 BookRoom 在线书库筛选展示与 `bookroom-search` 的 Legado 规则透传发现页。
- `library.Service.List` 默认排序路径保持键集分页不变，`make bench` 两万本书基准测试无性能回退。
