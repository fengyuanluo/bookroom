# 书库投影进每个用户的 Readest 书记录

Status: superseded (by ADR 0014, ADR 0018)
Check: `internal/store/migrations/00004_shelf_scoped_books.sql` + `go test ./internal/readest/...` (`EnsureUserBook`, `SyncWorkStateTx`, `auth.New` receives no projection hook)

> 已被 [ADR 0014](0014-shelf-scoped-sync.md) 与 [ADR 0018](0018-multi-format-works.md) 正式取代（`ARCH-009`）：早期的“全量广播投影进每用户 `books` 表”方案已彻底废止，本文仅保留历史决策索引，具体现行规则以 ADR 0014 与 ADR 0018 为准。

- **原决策摘要**：入库及新建账号时把全库 `library_books` 复制为每个用户的 Readest `books` 行。
- **废止原因**：大书库下会产生 `用户数 × 书库数` 写放大与首次登录全量拉取卡顿。现已由“大书库 + 小书单”按需单代表物化（`user_work_states` + `SyncWorkStateTx`）与键集分页浏览取代。
