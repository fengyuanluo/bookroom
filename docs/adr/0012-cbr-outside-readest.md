# CBR 书只进书库，不进 Readest 书库

Status: implemented
Check: `go test ./internal/library/... ./internal/httpapi/... -run CBR` (`ReadestCanOpen`, pure-CBR `PUT /state` -> `409`)

Readest 的格式表（`libs/document.ts` 的 `EXTS`）没有 CBR，foliate-js 也读不了 RAR。所以 CBR 书只出现在原生 API 和 OPDS 里，不投影进任何用户的 Readest 书记录；没有书记录就没有书单和阅读状态，`PUT /api/v1/books/{hash}/state` 对 CBR 返回 409，上传时附带的书单被忽略。KOReader 等 OPDS 阅读器照常从目录下载 CBR。

## 考虑过的方案

- 照常投影：Readest 会显示一本下载后打不开的书（文件名扩展名变成 `undefined`）。
- 入库时把 CBR 转成 CBZ：文件字节变了，书哈希和 KOReader 算出的对不上，违背 ADR 0002。

## 后果

- 引入多格式作品聚合（[ADR 0018](0018-multi-format-works.md)）后，`CBR` 置于自动主版本格式优先级最末（`EPUB > AZW3 > MOBI > AZW > FB2 > FBZ > CBZ > PDF > TXT > MD > CBR`）：同时含 `CBR` 与可读格式（如 `PDF`、`CBZ`）的混合作品默认以可读格式为主版本，并通过该可读文件物化书单与阅读状态；纯 `CBR` 作品仍不在 Readest 物化（设置状态返回 `409`，上传附带书单忽略）；OPDS 条目照常暴露作品下含 `CBR` 在内的全部格式。
- 客户端 fork 以后若支持 CBR，把 `library.ReadestCanOpen` 改为放行，再对现有用户补一次投影即可。
