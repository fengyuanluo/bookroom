# 0018. 多格式作品聚合、正交存储与单代表同步

Status: implemented
Check: `go test ./internal/library/... ./internal/readest/... ./internal/opds/...` (`works` + `library_books` + `user_work_states`, `00006_works.sql`, `SyncWorkStateTx`)

在保留 [ADR 0002](0002-content-addressed-library.md) 按 `partialMD5` 内容寻址文件存储和 [ADR 0014](0014-shelf-scoped-sync.md) 按需物化 Readest 书记录的前提下，在物理文件之上引入**作品（Work）**书目聚合层，消除同一部书存在 EPUB、MOBI、PDF、TXT 等多格式文件时的重复卡片、元数据割裂与书单状态漂移。

## 决策

### 1. 三表正交数据模型（零双写冗余）

- **`works`（书目与封面唯一真源）**：主键 `id` 匹配 `^wk_[0-9a-f]{32}$`。保存书名与作者（附带检索列 `norm_title`、`norm_author`）、丛书、简介、出版社、ISBN、标签、`work_type`、`webnovel`、独占封面（`cover_file`、`cover_hash`）、`locked_fields`、`metadata_source`，以及生效主版本 `primary_hash` 与管理员显式置顶 `pinned_hash`。后台刮削队列 `scrape_jobs` 主键由 `book_hash` 迁为 `work_id`。
- **`library_books`（纯物理文件表）**：主键仍为 32 位小写十六进制 `partialMD5`（`hash`），外键 `work_id NOT NULL REFERENCES works(id) ON DELETE RESTRICT`，仅保存 `format`、`size`、`file_name`、`original_filename`、`filename_md5`、`page_count`、`added_by` 与时间戳，磁盘布局维持 `library/<hash[:2]>/<hash>/<hash>.<ext>` 不变。
- **`user_work_states`（用户作品状态投影表）**：主键 `(user_id, work_id)`，保存作品级书单 `group_name`、阅读状态 `reading_status` 及其字段时钟，以及最近阅读进度 `progress`、`progress_book_hash` 与 `last_read_at`。严格维持不变量：一行 `(user_id, work_id)` 存在，当且仅当该用户在该作品下至少有 1 行未删除的 Readest `books` 记录。

### 2. 主版本优先级与平滑迁移

- **默认格式优先级**：未设置 `pinned_hash` 时，`primary_hash` 按 `EPUB > AZW3 > MOBI > AZW > FB2 > FBZ > CBZ > PDF > TXT > MD > CBR` 自动选出，同格式按 `created_at DESC, hash ASC` 决胜。管理员可通过 `PUT /api/v1/works/{workId}/primary` 置顶任意成员文件或传 `null` 恢复自动优先级。
- **零文件搬运迁移与防碰撞 ID**：SQL 迁移 `00006_works.sql` 将存量 `library_books` 按确定性 `'wk_' || hash` 1:1 初始化为作品，封面文件命名剥离 `wk_` 前缀（`<32hex>-<coverHash16>.<ext>`）以保持 `covers/<前2位>/` 256 目录分桶和存量封面零搬运；紧接 `store.Open()` 内同步执行 Go 迁移 `00007` 在单事务内完成 NFKC 与书名/作者归一化的 `norm_title`、`norm_author` 回填。运行期一切新建作品与单文件拆分新建作品统一生成 `'wk_' || hex(crypto/rand 16B)`，避免创始文件被拆分时与原作品 `'wk_' || hash` 主键碰撞。

### 3. Readest 单代表物化与跨格式状态收敛

- **保持 Readest 云契约不变**：Readest 客户端与 `readest.koplugin` 仍以文件 `book_hash` 同步 `books`、`book_configs`、`book_notes` 和阅读统计；批注、CFI/页码定位和翻页统计天然属于具体文件，不做跨格式坐标换算。
- **单代表按需物化与 `SyncWorkStateTx`**：入库带书单或首次在作品上设置书单/阅读状态时，若请求文件为 Readest 支持格式则物化该文件（若请求为 `CBR` 则回退物化作品内最优可读文件，纯 `CBR` 作品仍按 [ADR 0012](0012-cbr-outside-readest.md) 返回 `409`）。当用户主动打开同一作品的第二个格式产生多行活 `books` 记录时，所有写路径（`POST /api/sync`、`kosync.Put`、`library` 状态与书单操作）统一调用事务原语 `SyncWorkStateTx`：按字段时钟 LWW 收敛书单与阅读状态并同步刷写到同作品全部活 `books` 行；墓碑行复活时清空死前书单与状态，统一以当前 `user_work_states` 铺底防止旧值倒灌。
- **纯阅读时钟同源与顺延保护**：水合单文件 `BookFile.{progress, lastReadAt}` 与计算作品级 `Book.state.{progress, lastReadAt, lastReadHash}` 时，统一联查活 `books` 与活 `book_configs`，仅合法非空 `[cur, total]`（`total > 0`）参与比较，时间优先取 `book_configs.updated_at`（回退 `books.updated_at`），避免改书单或传播元数据推高 `books.updated_at` 污染阅读顺序。删除单文件或拆分/迁移移走某用户在原作品唯一持有的活文件且原作品仍有可读文件时，自动在新代表可读文件上补物化继承原书单与阅读状态。

### 4. 保守自动归组与 $O(N)$ 重复扫描

- **入库归组宁拆勿错**：显式指定 `workId` 仅限管理员（非管理员返 `403`，未知作品返 `404`，同 `hash` 已归属其他作品返 `409`）。未指定 `workId` 时依次尝试精确 ISBN-13 匹配与归一化 `(norm_title, norm_author)` 匹配，并执行五道防误合校验：① 作者国籍前缀剥离后必须保留非空主体；② 空作者与“佚名/Unknown/合集”等泛化作者禁止按书名自动合并；③ 双边携带不同非空 ISBN 禁止合并；④ 同格式单边缺失 `series_index` 禁止合并，跨格式同时比对书名与原始文件名中的卷册标记（防止套装书共用 ISBN 或多卷本互相吞并）；⑤ 命中多于 1 个候选作品视为歧义，直接新建独立作品。新文件挂入已有作品时，用其内嵌元数据与封面对目标作品空且未锁定的字段执行补空（`applyFill`）。
- **确定性 $O(N)$ 重扫**：`GET /api/v1/works/duplicates` 单趟扫描 `works` 表，投入带卷标后缀 `|<vol>` 的三类哈希桶（精确 ISBN、归一化书名+作者、剥离末尾版本词后的书名+作者）做并查集聚类，按 `(confidenceRank ASC, minWorkId ASC)` 键集游标分页，不做 $O(N^2)$ 两两字符串相似度计算，保证两万作品规模下毫秒级响应且边翻页边合并时游标不漏项。

### 5. REST 演进、Explore 分面与 OPDS / CLI 适配

- **极简正交路由（新增 8 个操作）**：`GET /api/v1/books` 与 `GET /api/v1/explore/books` 按作品分页返回 `BookPage`（列表键集游标升级为作品 ID `w`，旧文件游标返回 `400`）。`Book` 新增 `workId` 与 `files: BookFile[]`，`BookState` 新增 `lastReadHash`；主库严禁填充专供外部在线源标记按需打包的 `availableFormats` 字段。
- **顶层文件投影不变量**：单文件寻址路由（`/api/v1/books/{hash}*`、`POST /api/v1/books`、`POST /api/v1/books/import`）返回的 `Book` 顶层文件属性固定投影 `{hash}` 自身（`addedAt = lb.CreatedAt`）；集合路由与 `/api/v1/works/*` 路由顶层投影代表文件（带 `format=<FMT>` 过滤时取作品内最优 `<FMT>` 文件，否则取 `primary_hash`，`addedAt = w.CreatedAt`）。
- **删除与管理边界**：`DELETE /api/v1/books/{hash}` 仅删除单个物理文件（删空最后一个文件时连带清理空作品）；新增 `DELETE /api/v1/works/{workId}` 删除整部作品及全部文件；新增 `PUT|DELETE /api/v1/books/{hash}/cover`、`POST /api/v1/books/{hash}/move`、`GET /api/v1/works/{workId}`、`PUT /api/v1/works/{workId}/primary`、`GET /api/v1/works/duplicates`、`POST /api/v1/works/merge`。
- **统计口径、OPDS 与 CLI**：`Shelf.count/totalCount`、`RenameShelfResult.moved`、`Tag.count` 及 Explore 全部分面计数统一为作品数；OPDS 1.2 按作品分页，输出稳定 `<id>urn:bookroom:work:{workId}</id>` 与按 `files[]` 排序的多条带 `length` 获取链接；CLI `bookroom import` 先按格式优先级对目录内文件排序再入库，使高优先级格式率先建作品并物化进目标书单。

## 考虑过的方案

- **平行新建全套 `/api/v1/works` CRUD，保留 `/api/v1/books` 按单文件返回**：需要重复复制十余个列表、元数据、刮削、封面与状态端点，且破坏现有客户端、SDK 与外部搜索源开放协议对 `GET /api/v1/books` 按作品聚合的约定。
- **在 `/api/v1/books/{id}` 上用 `{workId | hash}` 多态参数混用单文件与作品**：`DELETE /api/v1/books/{id}` 会因参数前缀不同而在“删单文件”与“删整部作品全部文件”之间跳变，爆炸半径截然不同，同时破坏 `BookHash` 正则强校验。
- **在列表查询中对 `library_books` 做 `GROUP BY work_id` 动态聚合**：两万本书规模下无法走覆盖索引键集分页，会导致列表延迟回退；拆出 `works` 与 `user_work_states` 后主列表查询零 `GROUP BY`，维持 2 ms 级基准耗时。

## 后果

- 书库浏览、搜索、分面计数与 OPDS 目录不再因同书多格式出现重复条目，客户端可在同一作品详情内按需切换或下载任意格式。
- 单文件身份 `partialMD5` 与磁盘内容寻址保持不变，KOReader Binary 模式与 Readest 云同步无需改动底层协议。
- 管理员修改作品元数据不再向客户端传播单文件的 `page_count`，避免跨格式页数互相覆盖。
