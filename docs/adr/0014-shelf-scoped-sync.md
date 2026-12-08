# 大书库与小书单：按需物化 Readest 书记录

Status: implemented
Check: `go test ./internal/library/... ./internal/readest/...` (`EnsureUserBook`, `00004_shelf_scoped_books.sql`, `auth.New` decoupled from `library`)

> 演进说明：[ADR 0018](0018-multi-format-works.md) 引入多格式作品层后，入库与设书单延续按需单代表物化，并通过 `user_work_states` 与 `SyncWorkStateTx` 在同一作品的多个已物化格式行之间同步书单和阅读状态。

取代 ADR 0013 的全量投影。共享书库（`library_books`）可以放几万到几十万本书；若把整座书库全部投影进每个用户的 `books` 表，客户端首次登录就会拉取全量书记录和封面、改写几十 MB 的 `library.json`，在移动端与墨水屏上直接卡死。

改成**大书库 + 小书单**模型：`library_books` 持有全部共享书，而用户的 `books` 表只保存该用户真正放进书单、标记了阅读状态、或主动打开阅读/导入的书。客户端 `/api/sync` 只同步这批小书单；查找与浏览全库一律走服务端分页接口 `GET /api/v1/books`（键集分页，每次只取一页）。

## 具体规则

- **入库不广播：** `IngestFile`/`IngestReader` 只写 `library_books`。仅当调用方显式同时指定 `AddedBy` 与非空 `Shelf`（如上传表单带 `shelf` 或 `bookroom import -user ... -shelf ...`）时，才只为该用户写入一条带书单的 `books` 行；新建账号不再全量复制 `library_books`。
- **按需物化与复活：**
  - `PUT /api/v1/books/{hash}/state` 设置非空书单或阅读状态时，若该用户尚未有 `books` 行则以 `library_books` 的权威元数据、封面哈希和 `uploaded_at` 物化一行；若该行此前被用户在客户端删除（带 `deleted_at` 墓碑），则清掉墓碑、以严格更大的时间戳刷新库元数据并复活，让所有同步设备重新恢复该书。清空书单/状态对不存在或已删除的行是空操作，不会制造空壳行。
  - 客户端通过 `POST /api/sync` 推送一本在 `library_books` 中存在、但该用户尚无 `books` 行（或从墓碑复活）的书时，服务端先以 `library_books` 的权威元数据、封面哈希、原始文件名、页数和 `uploaded_at` 铺底，再合并客户端的书单、阅读状态和进度。
- **删出个人书单不隐藏共享书库：** 客户端删除一本书只给该用户的 `books` 行打 `deleted_at` 墓碑（用于跨设备同步移出书单），不影响 `GET /api/v1/books` 的搜索和浏览；该书在书库列表中以空 `state` 显示，用户随时可以重新加入书单。管理员 `DELETE /api/v1/books/{hash}` 才会从共享书库移除并给持有该书的用户打墓碑。
- **元数据传播与按需下载不变：** 管理员修改或刮削更新 `library_books` 时，`PropagateLibraryMetadata` 只更新已经拥有该书 `books` 行的用户；`/api/storage/download` 与 `GET /api/v1/books/{hash}/{file,cover}` 直接读 `library_books`，不依赖 `books` 行存在。
- **KOSync 回退到书库：** `kosync.resolve` 先查用户自己的 `books`，查不到再按哈希、`filename_md5`、EPUB 书名+第一作者回退查 `library_books`，因此通过 OPDS 下载但未加入书单的书仍能关联并写入 `book_configs`。
- **存量库迁移：** 迁移 `00004_shelf_scoped_books.sql` 清理此前 ADR 0013 自动投影产生的无书单、无阅读状态、无进度、且无 `book_configs`/`book_notes`/`stat_books`/`stat_pages` 的未触碰行，保留全部已入书单、已读、有批注/统计、墓碑或非共享书库的记录。客户端升级后执行一次全量拉取对账，清理本地残留的未入书单云端占位行。

## 考虑过的方案

- 在 `/api/sync` 增加 `only_shelved=true` 查询参数、服务端仍保留全量投影：仍会造成 `用户数 × 书库数` 的写放大与建用户阻塞，且原版 Readest / `readest.koplugin` 不会传自定义参数。
- 新建独立的 `shelves` / `shelf_books` 表并放弃 Readest `books` 表：会破坏 Readest `/api/sync` 的线格式兼容，客户端和 `readest.koplugin` 无法复用现有同步协议。

## 后果

- 书库规模与客户端同步体积彻底解耦：十万本书的书库，新设备首次登录只拉取用户自己的书单（新账号为 0 本），毫秒级完成。
- `library_books` 与 `books` 之间不再有建用户钩子依赖（`auth.New` 传 `nil`）。
- 客户端需要提供分页的"浏览书库"入口与"加入书单"操作，让用户在空书单或日常找书时能浏览全库并把书放进书单。
