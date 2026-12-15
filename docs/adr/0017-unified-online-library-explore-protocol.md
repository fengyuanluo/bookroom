# 0017. 统一子源发现、在线书库展示与透传协议

Status: superseded by [ADR 0021](0021-slim-v2-architecture.md)
Check: retired (`410 Gone (Retired per ADR 0021)`; replaced by standard Legado 3.x `ExploreKind` + `GET /api/v1/discover/catalog` / `/books`; shared cross-repo SDK archived)

在 ADR 0015 与 ADR 0016 的多源搜索契约之上，统一主 BookRoom 书库与外部聚合搜索源（如旧聚合搜索服务及其接管的 Legado 书源与在线目录）的子源发现、分类展示、交互筛选和分页浏览协议。按方案 A+ 数据面严格解耦原则（`ARCH-013/014`），`BookRoom` 主书库在 `/api/v1/sources` 与 `/api/v1/explore/catalog` 中**只暴露本地单一 `id: "library"` 子源**（`mode: "library"`）；ADR 0021 已移除服务端搜索源代理与旧多源聚合路由（统一返回 `410 Gone`），现行发现改用 `/api/v1/discover/*` 与 Legado 3.x 书源引擎。

## 决策

### 1. 采用跨仓共享 SDK 作为线协议与算法基座（已归档）

- 历史方案曾将跨服务端共用的 Wire 类型（`protocol`）、Legado 发现规则与 6 列弹性网格布局（`explore`）以及中英文相关性排序（`relevance`）沉淀至零第三方依赖的共享 SDK。ADR 0021 已归档该 SDK；现行实现收敛在本仓 `internal/searchrank`、`internal/model` 与 `api/openapi.yaml`。
- BookRoom 以 `api/openapi.yaml` 作为 HTTP 契约唯一真相源，服务端接口由 `oapi-codegen` 生成，端到端测试直接验证线格式。

### 2. 统一子源发现（`GET /api/v1/sources`）

- 新增 `GET /api/v1/sources` 返回 `SubSourceListResponse`。
- BookRoom 主库以单个 `library` 子源呈现（`id: "library"`、`name: "BookRoom Library"`、`group: "Library"`、`kind: "library"`、`enabled: true`、`supportsSearch: true`、`supportsExplore: true`、`formats` 为当前支持的全部电子书/漫画格式），使客户端无需区分“主库”与“外部源”即可使用同一套发现与筛选界面。

### 3. 双模式 Explore 展示、筛选与透传协议

- 新增四个端点构成统一 Explore 契约：
  - `GET /api/v1/explore/catalog`：返回协议版本 `protocolVersion: 1`、模式 `mode`（`library | passthrough | hybrid`）、源列表 `sources` 及结构化分面筛选组 `filters`（`shelf`、`tag`、`format`、`status`、`workType`、`sort`）。
  - `GET /api/v1/explore/sources/{sourceId}/kinds`（可选 `?refresh=true`）：按源返回 `ExploreKind[]`；未知 `sourceId` 返回 `404`。
  - `POST /api/v1/explore/sources/{sourceId}/action`：执行交互式动作（透传模式供 `text` / `toggle` / `select` / `button` 更新状态并刷新分类；BookRoom `library` 模式刷新返回最新分类），未知 `sourceId` 返回 `404`。
  - `GET /api/v1/explore/books`：按 `sourceId`、`kindId` 与显式查询参数（`q`、`shelf`、`recursive`、`tag`、`format`、`status`、`workType`、`sort`、`order`、`page`、`cursor`、`limit`）分页返回 `BookPage`。
- **6 列弹性网格与无状态 `kindId`**：BookRoom 主库的快捷视图（全部、最近添加、最近更新、在读、未读、读完）、用户高频书单及共享高频标签通过 6 列弹性布局计算每项 1..6 跨度；各视图使用无状态可解码 `kindId`（如 `all`、`sort:added`、`status:reading`、`shelf:<path>`、`tag:<name>`），在 `GET /api/v1/explore/books` 中解码并与显式过滤条件按 `AND` 组合后直接复用 `library.Service.List` 键集分页（点击父级书单 `kindId` 默认递归包含子书单）。
- **受控相关性排序**：当 `GET /api/v1/explore/books` 带非空 `q` 且显式指定 `sort=relevance` 时，若命中总数 `<= 500` 则使用 `internal/searchrank` 做中英文与占位词加权排序；若命中数超过 500 则回退至键集排序，防止两万本书库全表重排引发延迟退化。

### 4. Web 代理白名单扩展（已于 ADR 0021 退役）

- 旧服务端搜索源代理曾放行 5 个发现协议路径；ADR 0021 已移除该代理与旧多源聚合路由（相关请求返回 `410 Gone (Retired per ADR 0021)`），现行客户端直接调用 `/api/v1/discover/*` 或独立 Next.js Web 容器同源路由。

## 考虑过的方案

- **仅在主库保留原有 `/api/v1/books` + `/api/v1/shelves` + `/api/v1/tags`，不为 BookRoom 实现 `/api/v1/explore/*`**：客户端仍需为“主库浏览”和“外部源发现”维护两套代码，违背统一协议设计。
- **在 SQLite 中持久化生成随机 `ek_*` `kindId` 映射表**：主库书单与标签随用户实时变化，无状态可读编码（`shelf:...`、`tag:...`、`status:...`、`sort:...`）无需额外表或缓存淘汰即可在多实例和重启后保持稳定。
- **在 `q` 非空时无条件对全库匹配结果做内存相关性重排**：当 1 个单字查询命中数千上万本书时会导致明显延迟；限定 `sort=relevance` 且候选 `<= 500` 时才在内存重排，兼顾精度与两万本书库的毫秒级分页性能。

## 后果

- Readest 客户端只需一套发现接口即可驱动主 BookRoom 在线书库筛选展示与 Legado 书源发现页（ADR 0021 后旧外部搜索端已退役）。
- `library.Service.List` 默认排序路径保持键集分页不变，`make bench` 两万本书基准测试无性能回退。
