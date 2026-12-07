# 从 FormaWatch v0.1.0 升级到 v0.2.0

本指南适用于 Linux AMD64 或 ARM64、systemd 252 及以上、Bash 和 sqlite3 3.x 命令行。安装示例使用默认的 `/var/lib/formawatch/formawatch.db`，自定义安装请使用实际路径。备份和恢复可在 VPS 上执行，升级前保留可用的 v0.1.0 二进制与安装文件。

## 1. 停止服务并备份

以下命令在 VPS 的 root shell 中运行。停止服务会暂时停止采集和通知。

```bash
systemctl stop formawatch.service
umask 077
fw_db=/var/lib/formawatch/formawatch.db
fw_backup=$(mktemp -d /var/backups/formawatch-XXXXXXXX)
sqlite3 "$fw_db" ".backup '$fw_backup/formawatch.db'"
sqlite3 -readonly "$fw_backup/formawatch.db" 'PRAGMA integrity_check; PRAGMA user_version;'
cp -a /etc/formawatch "$fw_backup/etc-formawatch"
install -m 0700 /usr/local/bin/formawatch "$fw_backup/formawatch-v0.1.0"
printf 'Backup: %s\n' "$fw_backup"
```

确认完整性检查为 `ok`，并记下备份目录。SQLite 的 `.backup` 包含已提交的 WAL 数据。备份目录含 Telegram 凭据，应保持仅 root 可读。服务在线时也可以用 SQLite `.backup` 创建数据库副本。

## 2. 安装新二进制

先从已核验的 v0.2.0 归档解压并运行 `./formawatch version`。如需立即启用 Telegram 交互，修改现有配置的 `[telegram]` 表，填入 [私聊授权配置](telegram.md)。`[[watch]]` 保持原样即可。

**覆盖提示。** 下一步覆盖二进制和 systemd 单元，启动服务时数据库会应用版本化迁移。包含新低价监控的构建使用 Schema 3。请先完成备份。安装脚本会保留现有配置、凭据和数据库。

```bash
sudo bash deploy/install.sh
sudo systemctl status formawatch.service --no-pager
sudo journalctl -u formawatch.service -b -n 80 --no-pager
```

首次启动保留 SQLite 中已有的规则和状态，并从 TOML 补入 SQLite 缺失的规则 ID。数据库内会记录本次导入。以后启动或重复运行安装流程均沿用 SQLite 中的规则，包括改过阈值、已暂停或已删除的规则。启动时会把上次中断的任务及在途发送标记为中断或送达不确定。已完成的任务、历史快照、已发送通知和去重记录继续保留。

在 Telegram 私聊验证 `/start`、`/status`、`/search 翻滚防护` 和 `/price rolling_guard 0`。通过向导保存一条测试规则，验证暂停、恢复与两步删除。查询已有规则的 `/history`。如果价格和历史正常，可用合适条件触发一次真实价格提醒，验证按钮和复制交易指令。

## 3. 恢复备份或回退

**覆盖提示。** 恢复会把服务状态切回备份时间点。以下步骤先把当前数据库与 WAL 文件移到另一目录，以便保留备份之后的数据用于排查。回退到 v0.1.0 时须恢复 Schema 1 数据库、旧配置和旧二进制。

在 VPS 的 root shell 运行。将 `fw_backup` 改为步骤 1 输出的路径。

```bash
fw_backup=/var/backups/formawatch-XXXXXXXX
fw_db=/var/lib/formawatch/formawatch.db
sqlite3 -readonly "$fw_backup/formawatch.db" 'PRAGMA integrity_check; PRAGMA user_version;'
systemctl stop formawatch.service
umask 077
fw_previous=$(mktemp -d /var/lib/formawatch/before-restore-XXXXXXXX)
for suffix in '' -wal -shm; do
    if test -e "$fw_db$suffix"; then
        mv "$fw_db$suffix" "$fw_previous/"
    fi
done
install -o formawatch -g formawatch -m 0600 "$fw_backup/formawatch.db" "$fw_db"
```

仅当要回退版本时，将升级前的二进制和 TOML 恢复到服务使用的位置。确认原有凭据和 systemd 单元可用，再运行 `systemctl start formawatch.service`。恢复同一代数据库时，只需确认运行中的 FormaWatch 版本支持对应的 Schema。
