# 0001. 状态存储用 SQLite

## 背景

museloop 是单用户的 agent 调度引擎，跑在 Musey 的 8GB Mac 上，硬约束是：

- 不用 Docker，一切在节点上跑
- 不引入常驻外部服务（守护进程、端口、凭据、升级路径）
- 4~6 个 agent 并发，每秒写量在 0.1 次的量级
- 需要留痕：issue 快照、run 记录、事件流、成本账、产物元数据

候选：SQLite / PostgreSQL / MySQL。

## 决定

用 **SQLite**，WAL 模式，单一写入口。

具体参数照抄 Sortie（`docs/decisions/0002-use-sqlite-for-persistence.md`）：

| 项 | 值 |
|---|---|
| 驱动 | `modernc.org/sqlite`（纯 Go，无 CGO） |
| 连接数 | 写 1 条 + 读 N 条 |
| journal_mode | WAL |
| synchronous | NORMAL |
| busy_timeout | ≥ 5000ms（必设） |
| 写入路径 | 单一写入口（事件循环串行化） |
| 迁移 | `migrations` 表 + 序号 `.sql` 文件，启动幂等执行 |

配两条纪律：写队列必须串行（`busy_timeout` 只是保险不是主力）；保留期必须有上限，
SQLite 文件不会因为删行自动缩小，需要定期 `VACUUM INTO` 或 `auto_vacuum=INCREMENTAL`。

中文全文检索用 FTS5 + `tokenize='trigram'`——默认的 `unicode61` 分词器不做 CJK 分词，
实测插入中文正文后 `MATCH '调度'` 命中 0 条。

## 理由

1. **并发写上限不是瓶颈。** SQLite WAL 的限制是同一时刻一个写者，但实测
   6 进程并发写 = 3.3 万事务/秒、零 SQLITE_BUSY；实际负载 0.1 写/秒，低 3~4 个数量级。
   不设 `busy_timeout` 时 4~6 写者会丢 54%~67% 事务——这是静默丢数据，不是性能问题。
2. **嵌入式是核心优势。** PG/MySQL 要守护进程 + 端口 + 凭据 + 升级路径，正好撞在 8GB 内存这条线上。
   MySQL 另有 `innodb_dedicated_server=ON` 在 8GB Mac 上自动吃 6GB buffer pool 的坑。
3. **参考项目的信号一致。** Sortie 选 SQLite 并写 ADR 0002 明否 PG/MySQL；
   Symphony 规格明确「不要持久化数据库」；LoopForge 用 MySQL 是因为它是多容器多租户平台，
   约束不同不可类比——它自己在测试环境就退回 SQLite。

## 后果

- 单用户单进程假设一旦破，迁移成本要提前评估。换库的目标是 PostgreSQL，不是 MySQL。
- 触发换库的条件：单用户单进程假设被打破，或写入量超出单节点 WAL 的承受范围。

## 参考

- Sortie `docs/decisions/0002-use-sqlite-for-persistence.md`
- Sortie `internal/storage/sqlite/store.go:39,51,66`、`internal/storage/sqlite/migrate.go:18-56`
- 实测脚本 `/tmp/sqlitebench/w.py`
