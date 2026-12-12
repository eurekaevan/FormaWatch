# 备份与恢复

安装器使用 `/var/backups/formawatch` 保存升级前的一致性备份。目录仅 root 可读，每个受管理目录含 Manifest、原二进制、TOML、主 Unit、sysusers 配置（若存在）及实际 SQLite 数据库快照。凭据留在生产凭据目录。备份包含使用者的本地交易及通知资料，复制到其他主机时也须限制访问。

## 管理命令与手动备份

从 v0.8.0 起，`sudo formawatchctl backup` 在上述目录下创建 `manual-*`，保存 `config` 和经完整性检查的 `database`，不会停止运行中的服务。用 `sudo formawatchctl backups` 列出目录。凭据、二进制和 systemd 文件需另行保管。`configure` 创建的 `config-*` 只含旧配置。这两类手动备份都不参与自动升级备份轮换，也不能作为 `rollback` 的目标。定期核对空间并将需要的备份移到独立的私有位置，卸载会删除整个备份目录。

`sudo formawatchctl recover` 尝试恢复未完成的升级或回滚。`sudo formawatchctl rollback --yes` 恢复上次已提交升级前的状态，包含当时的管理脚本（若有）。回滚后新产生的数据不会自动合并。若管理命令不可用，可使用可信发行包中的安装器按下文操作。

## 核对备份

```bash
sudo ./formawatch db-check --database '/var/backups/formawatch/<backup-id>/database'
```

将 `<backup-id>` 换成安装器报告的备份目录名，使用解压后且已经核验的 v0.4.0 或更新候选二进制。检查 SQLite 完整性、外键及 Schema，使用 Manifest 中的 SHA256 核对二进制。SQLite 快照由 `VACUUM INTO` 取得，包含已提交的 WAL 帧。安装器在旧服务及协作写入者退出后建立最终回滚备份。

## 自动回滚与恢复事务

新版本迁移、启动或就绪检查失败时，安装器停止新版并自动恢复匹配的旧二进制、Schema、配置与 systemd 文件。中断后，从可信候选发行包目录运行：

```bash
sudo bash deploy/install.sh recover
```

安装器检查持久化事务。旧版本恢复前，新版数据库与 WAL/SHM 会以 `formawatch` 服务用户身份隔离保留供诊断，状态目录内的写回与替换均在 `formawatch` 权限下完成且不向子进程暴露安装器锁文件描述符。即使现网数据库已损坏或缺失、或 `journalctl` 诊断失败，`recover` 仍可继续从已校验备份还原。保持安装器报告的活动事务目录与文件权限；跨文件拷贝恢复中途断电时可重复执行 `recover`。

如安装器报告无法判断状态，先检查它给出的备份路径及 `journalctl -u formawatch.service` 输出。保留原数据库、WAL/SHM 与事务元数据，核对 Manifest 及备份完整性后恢复。恢复动作必须停掉所有写入者，恢复经过校验的整套备份并复查 Schema，避免旧二进制接触新版数据库。手动替换主数据库前，将旧主文件和同名 WAL/SHM 一并移到安全位置。保持数据库原本的所有者及私有权限。

## 成功升级后的手动回滚

```bash
sudo bash deploy/install.sh rollback --yes
```

此命令恢复最近一次有效升级前的匹配版本。它先保存当前状态（若服务已失败且现网数据库损坏，则跳过在线快照并直接隔离现网文件，确保不阻碍回滚）。备份点之后新增的规则、价格或通知可能无法合并回较旧 Schema，已发出的 Telegram 消息也无法从数据库恢复操作撤回。

手动回滚尚未提交就中断时，`recover` 会恢复发起该回滚前的版本和数据库，再次回到较旧版本需要重新执行 `rollback --yes`。v0.3.0 在旧服务启动验证期间即可恢复采样和投递；如果这段时间再次发生回滚或中断，外部已投递的消息仍会保留。

从 Schema 7 回滚到 Schema 6 前，在 Telegram 输入 `/trade` 导出交易、持仓、成本及收益 CSV，保存到私有位置。CSV 便于核账，完整恢复以 Schema 7 SQLite 快照为准。安装器报告的 **Pre-rollback state** 下保留新版快照，其中包含交易记录、修订与成本重建所需的历史。旧版本继续使用回滚时间点的数据库，后续在旧版运行产生的状态需要单独核对。

灾难恢复时停止相关服务，核对同一代二进制及 SQLite 快照，可用 `./formawatch db-check --database <快照>` 验证完整性。将备份放入单独的私有状态目录，使用匹配的二进制验证。只需导出或核对时，使用独立配置与隔离的 Telegram 测试凭据，避免生产 Bot 出现第二个 long polling 消费者。保留原始快照，避免把新版库存成本写入旧 `trade_price` 字段。

详细升级操作见 [生产升级](upgrade.md)。

## 彻底卸载 systemd 部署

从可信的 FormaWatch 项目目录或解压归档运行以下命令。如需留档，请在执行前把数据库或导出文件保存到独立目录。

```bash
sudo bash deploy/install.sh uninstall --yes
```

命令停止并禁用 `formawatch.service`，移除二进制、管理脚本 `/usr/local/bin/formawatchctl`（若有）、systemd 主 Unit 与专属 drop-in、sysusers 配置、系统用户和组。它会清除 `/etc/formawatch`、`/var/lib/formawatch`、`/var/backups/formawatch`，以及实际配置的 SQLite 文件和对应的 WAL、SHM、写入锁与运行状态文件。自定义数据库位于其他目录时，只删除对应的数据库文件及伴随文件，同目录其他文件继续保留。

如果旧二进制无法从损坏或缺失的配置、数据库中识别路径，请显式提供原数据库文件的绝对路径。例如：

```bash
sudo bash deploy/install.sh uninstall --yes --database /srv/formawatch/prices.db
```

仍有未完成的升级或回滚时，先运行 `sudo bash deploy/install.sh recover`。卸载前还需停止其他数据库写入进程，卸载专属目录下的挂载点。系统日志由 journald 管理。命令的清理范围是本机 systemd 部署，外部导出的文件和 Telegram Bot 由用户自行管理。
