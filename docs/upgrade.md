# 升级到 FormaWatch v0.3.0

本指南适用于 Linux AMD64 或 ARM64、systemd 252 及以上、Bash 和 sqlite3 3.x 命令行。安装示例使用默认的 `/var/lib/formawatch/formawatch.db`，自定义安装请使用实际路径。备份和恢复可在 VPS 上执行，升级前保留当前可用的二进制与安装文件。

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
install -m 0700 /usr/local/bin/formawatch "$fw_backup/formawatch-before-upgrade"
printf 'Backup: %s\n' "$fw_backup"
```

确认完整性检查为 `ok`，并记下备份目录。SQLite 的 `.backup` 包含已提交的 WAL 数据。备份目录含 Telegram 凭据，应保持仅 root 可读。服务在线时也可以用 SQLite `.backup` 创建数据库副本。

## 2. 安装新二进制

先从已核验的 v0.3.0 归档解压并运行 `./formawatch version`。如需立即启用 Telegram 交互，修改现有配置的 `[telegram]` 表，填入 [私聊授权配置](telegram.md)。`[[watch]]` 保持原样即可。

**覆盖提示。** 下一步覆盖二进制和 systemd 单元，启动服务时数据库会应用版本化迁移。此版本使用 Schema 4。Schema 1–3 会按顺序应用缺少的迁移。请先完成备份。安装脚本会保留现有配置、凭据和数据库。

```bash
sudo bash deploy/install.sh
sudo systemctl status formawatch.service --no-pager
sudo journalctl -u formawatch.service -b -n 80 --no-pager
```

现有 Schema 3 数据库会保留规则、暂停状态、低价基准、突破事件、快照、通知、目录和消费位置。若数据库已有 TOML 导入标记，仍以 SQLite 规则为准；从 Schema 1 的首次导入可补齐缺失规则 ID。迁移事务失败会自动回滚。旧交互向导按钮会过期，可输入 `/start` 开始新的导航，已有语言偏好继续生效。

在 Telegram 私聊发送 `/start`，再发送商品名称，选择必要属性后点击「盯新低价」。确认普通页面复用导航消息。查看已有规则的历史，测试暂停和恢复，然后在隔离测试规则上验证预警与「已购入」按钮。

## 3. 恢复备份或回退

**覆盖提示。** 恢复会把服务状态切回备份时间点。以下步骤先把当前数据库与 WAL 文件移到另一目录，以便保留备份之后的数据用于排查。旧版二进制无法打开 Schema 4。回退时成套恢复升级前的数据库、配置和二进制。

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
