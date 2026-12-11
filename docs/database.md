# SQLite 维护

FormaWatch v0.7.5 使用 Schema 7 和 SQLite WAL。应用保留原来的进程写锁及单条写连接，写事务仍为 IMMEDIATE。历史、旧交易记录和大文件导出读取使用独立的只读 WAL 连接。读事务可以保有一致性快照，长读仍可能推迟已经写入 WAL 的页回收。Warframe Market Statistics 汇总仅保存在进程内存缓存中，不写入 SQLite。

服务启动后及每 24 小时清理历史。市场样本等大表每批最多删除 1,000 行，每批提交。旧交易记录、修订历史和合法库存的原始记录始终保留。仍被待发或发送中通知引用的市场样本不执行清理。升级维护门控解除前不启动清理和 checkpoint。

清理后尝试一次 PASSIVE checkpoint。默认自动 checkpoint、持久化和同步设置沿用 SQLite 及既有部署。用 `diagnostics --json` 检查主文件、WAL、页数、空闲页和 checkpoint 的已提交页。PASSIVE 的已 checkpoint 页少于 WAL 页时，关注长期读事务和随时间持续增长的 WAL。不要移除 WAL 或 SHM 文件。物理空间回收应在独立维护窗口内先做一致性备份，再评估阻塞式操作。

备份、升级和回滚继续使用 [升级指南](upgrade.md) 和 [恢复指南](recovery.md)。保持每个数据库只有一个 FormaWatch Writer。
