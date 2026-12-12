# 升级 FormaWatch

## 在线升级至 v0.8.0 或更新版本

v0.8.0 沿用 Schema 7。**待该版本发布后**，已安装旧版的用户先按 [README](../README.md#中文安装向导) 下载并审阅新版独立 `install.sh`，无需重新输入 Bot 凭据。先执行第一条命令，核对版本、数据库路径和服务状态并确认预检成功后，再执行第二条。

```bash
sudo bash install.sh preflight --version v0.8.0
sudo bash install.sh upgrade --version v0.8.0
```

新版在 `/usr/local/bin/formawatchctl` 安装同一管理脚本。之后可直接执行以下命令。省略版本时每次分别解析 GitHub 最新稳定标签，若需确保升级目标与预检相同，请为两条命令都指定相同的 `--version vX.Y.Z`。

```bash
sudo formawatchctl check-update
sudo formawatchctl preflight
sudo formawatchctl upgrade
```

预检和升级也接受 `--archive FILE --checksums FILE`，与 `--version` 互斥。新版向导与在线升级需要包含管理脚本的发行包。安装旧版请使用该版本随附的安装器。已有配置、凭据、开机启动状态和数据库内的监控条件保留。回滚至没有管理脚本的旧版会移除该命令，请保留新版安装器以备恢复。降级请使用[备份回滚](recovery.md)。

## 手动升级示例（v0.7.0 至 v0.7.5）

目标为运行 systemd 247+（推荐 252+）的 Linux AMD64 或 ARM64 VPS（兼容 Ubuntu 22.04+、Debian 11+、RHEL 9+ 等主流 LTS 发行版）。v0.6.0、v0.7.0 与 v0.7.5 均使用 Schema 7，v0.5.0 与 v0.5.5 均使用 Schema 6，正式 v0.4.0（Schema 5）和 v0.3.0（Schema 4）均可连续迁移到 Schema 7。现有 TOML、Telegram 凭据、动态规则、价格历史和通知状态继续使用。安装器从现有 TOML 解析数据库路径，并保留服务停用、启用及自定义 systemd drop-in 状态。升级入口核对服务身份及标准二进制、TOML 与凭据路径。自定义 SQLite 路径须为绝对路径、允许服务用户写入、被 systemd 沙箱允许，并能安全恢复主文件与 WAL/SHM。将自定义的沙箱路径放在 systemd drop-in，发行包会更新主 Unit。

v0.7.5 继续使用 Schema 7。原有 TOML、凭据、自定义数据库路径和 systemd drop-in 可直接沿用。安装器仍会在停止服务后创建一致性备份，并验证应用就绪后提交升级。升级后需注意以下行为变化：

- 旧交易记录与修订历史继续保留在 Schema 7 SQLite，可在 Telegram 直接输入 `/trade` 只读查阅和导出 CSV；交易录入、更正、撤销和持仓估值界面已移除，预警与规则详情统一使用「完成监控」。
- 若升级前有定期市场简报使用原持仓商品池（`holdings`），升级后会暂停发送，需在 Telegram「市场简报」重新选择可用商品池后恢复。
- 市场历史、趋势图、汇总 CSV、市场涨跌筛选与市场简报接入 Warframe Market Statistics，机会页新增独立的近 7 天站内关单参考价，无须本地预先采样。

## 取得并校验发行包

从 [项目正式 Release](https://github.com/eurekaevan/FormaWatch/releases) 下载目标架构的 `formawatch_0.7.5_linux_amd64.tar.gz` 或 `formawatch_0.7.5_linux_arm64.tar.gz`，并从同一发行来源取得 `checksums.txt`。进入这些文件所在的专用目录：

```bash
sha256sum --check --strict --ignore-missing checksums.txt
tar -xzf formawatch_0.7.5_linux_amd64.tar.gz
./formawatch version
```

ARM64 使用对应文件名。SHA256 用于检测下载错误和归档内容不一致；同时控制归档和校验文件的一方可以重新生成校验值。信任发行渠道仍是前提。

## 预检及升级

```bash
sudo bash deploy/install.sh preflight --archive formawatch_0.7.5_linux_amd64.tar.gz --checksums checksums.txt
sudo bash deploy/install.sh upgrade --archive formawatch_0.7.5_linux_amd64.tar.gz --checksums checksums.txt
```

如果解压目录中只有一份当前架构的归档且同目录含 `checksums.txt`，检测到已有安装时也可使用 `sudo bash deploy/install.sh`。本地开发构建请以非生产配置直接运行 `go build ./cmd/formawatch` 生成的程序。正式升级入口核对归档、校验和、架构及版本，拒绝意外降级。

预检读取现行配置与凭据，检查当前运行进程、数据库 Schema、权限、安装事务和磁盘空间。预检阶段不接触第三方 API，也不升级 Schema。通过后短暂停机，以 SQLite 的一致性快照做备份，替换版本并检查本次新进程发出的 `READY=1`。在安装器提交前，新进程迁移并初始化本地组件，外部工作处于维护门控。Telegram 更新、市场采集与通知、简报生成与发送均在门控解除后开始。默认就绪超时为 90 秒，安装器接受 `--health-timeout SECONDS`，systemd Unit 本身也有 `TimeoutStartSec`。成功的升级前备份默认保留 3 份，可使用 `--keep-backups COUNT` 调整。

检查结果区分版本、Schema、备份目录、本地就绪和外部可用性。第三方故障只影响运行状态，本地就绪成功后服务可以降级运行。更晚的状态可从 systemd 和日志查看：

```bash
sudo systemctl status formawatch.service --no-pager
sudo journalctl -u formawatch.service -b -n 80 --no-pager
```

升级失败返回非零并尝试自动回滚。发现未完成的事务时从已解压发行包运行 `sudo bash deploy/install.sh recover`。成功之后的显式回滚、故障处理与彻底卸载见 [备份与恢复](recovery.md)。在隔离的验收环境重跑完整升级场景可使用 `tests/deploy/systemd-upgrade.sh`，它会安装及替换来宾中的 systemd 服务和应用数据。参见 [验证报告](verification.md)。

## 启用实时加速

先完成升级并确认现有监控照常运行。旧 TOML 无须改动。要启用时，在现有配置加入 `[realtime]` 和 `enabled = true`，通过 `validate` 检查后重启服务，再在 Telegram 的实时监控设置和规则详情选择混合执行。已存在的规则保持原执行方式，历史价格纪录保留。滚动低价、智能低价和离线筛选保持周期检查。

升级提交前，维护门控只允许本地就绪检查。连接公开 WebSocket 或 Telegram 的操作在门控解除后开始。若实时订阅失败，`/status` 显示连接状态，原周期监控继续运行。回退时使用安装器恢复同一备份中的旧二进制、旧配置和旧 Schema，成功回退前的新版数据仍由安装器另存。 [实时监控说明](realtime.md)
