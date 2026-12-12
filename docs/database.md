# SQLite 维护

FormaWatch v0.7.5 使用 Schema 7 和 SQLite WAL。应用保留原来的进程写锁及单条写连接，写事务仍为 IMMEDIATE。历史、旧交易记录和大文件导出读取使用独立的只读 WAL 连接。读事务可以保有一致性快照，长读仍可能推迟已经写入 WAL 的页回收。Warframe Market Statistics 汇总仅保存在进程内存缓存中，不写入 SQLite。

服务启动后及每 24 小时清理历史。市场样本等大表每批最多删除 1,000 行，每批提交。旧交易记录、修订历史和合法库存的原始记录始终保留。仍被待发或发送中通知引用的市场样本不执行清理。升级维护门控解除前不启动清理和 checkpoint。

清理后尝试一次 PASSIVE checkpoint。默认自动 checkpoint、持久化和同步设置沿用 SQLite 及既有部署。用 `diagnostics --json` 检查主文件、WAL、页数、空闲页和 checkpoint 的已提交页。PASSIVE 的已 checkpoint 页少于 WAL 页时，关注长期读事务和随时间持续增长的 WAL。不要移除 WAL 或 SHM 文件。物理空间回收应在独立维护窗口内先做一致性备份，再评估阻塞式操作。

备份、升级和回滚继续使用 [升级指南](upgrade.md) 和 [恢复指南](recovery.md)。保持每个数据库只有一个 FormaWatch Writer。

## 手动备份与检查

在本地实例的配置目录中执行下列 Bash 命令。示例假定 `formawatch` 已在 `PATH` 中，当前用户可读取已初始化的 SQLite 数据库及其 WAL，并能写入当前目录。使用发行包时可将命令名改为 `./formawatch`。

```bash
fw_db=$(formawatch validate --config formawatch.toml --database-path) &&
    fw_backup_dir=$(mktemp -d "$PWD/formawatch-backup.XXXXXXXX") &&
    formawatch db-backup --database "$fw_db" --output "$fw_backup_dir/database" &&
    formawatch db-check --database "$fw_backup_dir/database" &&
    printf 'Backup: %s\n' "$fw_backup_dir/database"
```

`db-backup` 要求输出路径为尚未存在的绝对路径。它用 SQLite 一致性快照包含已提交的 WAL 数据，创建权限为 `0600` 的文件，并在完成前校验备份。`db-check` 检查 SQLite 完整性、外键并输出 Schema 版本。当前结构为 `schema=7`。

该文件只包含数据库。请另行保存匹配版本的配置、凭据及程序版本信息。systemd 升级还需要原二进制和服务文件，使用[安装器备份与回滚](recovery.md)。
