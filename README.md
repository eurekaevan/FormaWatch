# FormaWatch v0.7.5

**Warframe Market Monitoring & Market Analytics**

FormaWatch 是运行在 Linux VPS 上的 Warframe Market 监控与市场分析工具。通过 Telegram 搜索商品、监控挂牌价、查看本地采样、[站内市场历史](docs/analytics.md#warframe-market-市场历史)和可见市场深度。支持买入与出售机会评分、五种监控策略的离线信号回放、自定义商品池筛选和可选市场简报。v0.7.0 改进回放、SQLite 读写隔离与分析任务调度，并提供本地和 Telegram 运维诊断。v0.7.5 接入 Warframe Market Statistics 市场历史、趋势图、市场涨跌筛选与市场简报，优化 Telegram 卡片布局与快捷复制，将旧交易记录收敛为 Telegram `/trade` 只读查阅与导出，并新增 systemd 彻底卸载命令。服务使用 Go、SQLite WAL 和原生 systemd，适合个人自托管。默认使用原有周期监控和本地筛选，定期简报默认关闭。

- [Telegram 命令与权限设置](docs/telegram.md)
- [实时监控与公开协议](docs/realtime.md)
- [新低价监控](docs/new-low.md)
- [市场智能、图表及数据口径](docs/market-intelligence.md)
- [机会评分、回测与筛选方法](docs/analytics.md) · [旧交易记录与导出](docs/trading.md)
- [生产升级](docs/upgrade.md) · [备份与恢复](docs/recovery.md)
- [验证及性能报告](docs/verification.md)

## 在 Fedora 上构建和预演

以下命令适用于 Fedora Linux 45、Bash 和 Go 1.27.4。在项目目录执行：

```bash
go mod download all
go mod verify
go vet -mod=readonly ./...
go test -mod=readonly -race -count=1 -timeout=5m ./...
CGO_ENABLED=0 go build -mod=readonly -trimpath -o "/tmp/formawatch-$(go env GOARCH)" ./cmd/formawatch
"/tmp/formawatch-$(go env GOARCH)" version
"/tmp/formawatch-$(go env GOARCH)" validate --config formawatch.example.toml
"/tmp/formawatch-$(go env GOARCH)" check --config formawatch.example.toml --dry-run
```

交叉构建时，在同一个 Go 1.27.4 环境下执行：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -mod=readonly -trimpath -o /tmp/formawatch-amd64 ./cmd/formawatch
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -mod=readonly -trimpath -o /tmp/formawatch-arm64 ./cmd/formawatch
```

最小兼容性探针仅依赖标准库。带着源码到目标 Linux VPS 后，在项目目录使用 Go 1.27.4 执行：

```bash
GO111MODULE=off go build -o /tmp/formawatch-api-probe ./cmd/api-probe
FORMAWATCH_TELEGRAM_TOKEN_FILE=/path/to/private/token /tmp/formawatch-api-probe
```

探针访问 0 级翻滚防护的 `/top` 接口，并调用 Telegram `getMe`。Telegram 凭据文件需要仅所有者可读，探针只输出接口结果和记录数量。生产配置所选的订单接口和收件人可另用 `doctor` 核对。

## 配置

复制 `formawatch.example.toml` 为 `formawatch.toml`，可选的 `[[watch]]` 用于首次导入，每条初始规则需要一个稳定的 `id`。默认按 PC 跨平台、英语商品名、每分钟轮询，Telegram 默认关闭。示例中的阈值用于演示，可按自己的目标价调整。配置解析拒绝未声明字段。

| 规则字段 | 含义 |
|---|---|
| `slug` | Warframe Market 商品链接中的 slug |
| `mode` | `threshold` 为默认固定阈值，`new_low` 为观测新低；另支持 `rolling_low`、`smart_low`、`new_high` |
| `execution` 和 `priority` | 默认 `polling`。支持加速的规则可设为 `hybrid`，优先级为 0–2 |
| `side` 和 `target_platinum` | `sell` 提醒挂牌价 ≤ 目标价，`buy` 提醒挂牌价 ≥ 目标价。价格以每笔交易的白金计 |
| `rank` | 精确 Mod 等级。`0` 匹配未强化订单，省略时匹配所有等级。服务用商品元数据验证等级上限 |
| `seller_status` | `ingame` 默认只看游戏内在线。`online` 包含网站在线和游戏内在线，另支持 `offline` 与 `any` |
| `min_quantity` | 订单最少挂牌数量，默认 1。批量订单的每笔件数会单独显示 |
| `interval` 和 `cooldown` | 规则级轮询周期和同一订单的新状态提醒冷却。省略时继承 `[monitoring]` |
| `enabled` | 默认 `true`。初始导入时选择规则是否启用 |
| `platform`、`crossplay`、`language` | 可覆盖 `[market]` 默认值。Switch 白金订单使用 `crossplay = false` |
| `order_source` | `all` 默认读取接口返回的可见订单并在本地过滤。`top` 读取在线订单，每侧最多 5 条，支持服务器端精确 `rank`，其余过滤条件在本地执行 |

全局限流、HTTP 超时、重试、403 探测、元数据缓存、日志和保留周期均可在示例中修改。SQLite 路径可用绝对路径，或相对于 TOML 所在目录的路径。基础设施配置在下次启动时读取。首次导入后，监控规则以 SQLite 为准。使用 Telegram 管理规则，修改会即时更新调度。

| 命令 | 行为 |
|---|---|
| `run` | 按规则周期常驻运行。SIGTERM 或 Ctrl+C 时取消请求并等待工作退出 |
| `check` | 立即检查所有启用规则一次，输出 JSON 快照和跳过或失败结果。启用 Telegram 时会处理到期通知 |
| `validate` | 校验 TOML 的字段、类型及本地语义，退出码 2 表示配置或 CLI 参数无效；加 `--database-path` 仅输出配置的数据库路径且不打开数据库 |
| `doctor` | 核对运行环境、配置的 SQLite WAL、第一个启用规则的商品元数据与订单，以及启用时的 Telegram `getMe`、`getChat`，以及开启交互时的 Webhook 冲突 |
| `doctor --telegram-test` | 额外发送一条明确标记的测试消息，需要启用 Telegram |
| `diagnostics` | 输出本机只读运行状态、SQLite 维护与备份诊断，支持 `--json`，参见 [运行指标与本地诊断](docs/diagnostics.md) |
| `version` | 输出版本、提交、构建日期、Go 版本及目标架构 |

`run --dry-run` 和 `check --dry-run` 从已有数据库读出规则，或在首次运行前使用初始配置，在临时 SQLite 执行市场检查。每规则最多输出 20 条提醒预览。它们不会修改生产状态或发送 Telegram 消息。`doctor --dry-run` 检查配置的数据库和市场 API，跳过 Telegram。生产实例运行时，使用日志观察实时状态，再安排独立的诊断窗口，以免额外查询消耗同一出口的限流配额。

## 发布 GitHub Release

正式发布由 GitHub Actions 的 **Release → Run workflow** 显式启动。选择 `main`，输入与源码一致的版本（例如 `v0.7.5`），发行标题可留空使用默认标题或手动填写。工作流先构建 AMD64 / ARM64 归档，校验并完成兼容性验证，然后用同一批归档创建发行。原来依赖提交消息的发布触发已移除。已正式发布的标签及产物保持固定，修正使用新的补丁版本。

[GitHub Releases](https://github.com/eurekaevan/FormaWatch/releases)

## 在 VPS 上下载和预演

以下命令适用于 Linux AMD64 或 ARM64 上的 Bash。等待对应 Release 发布后，将 `fw_tag` 设为要安装的版本。新版发布后可修改该变量重新下载。

```bash
fw_tag=v0.7.5
case "$(uname -m)" in
    x86_64) fw_arch=amd64 ;;
    aarch64) fw_arch=arm64 ;;
    *) printf 'Unsupported architecture: %s\n' "$(uname -m)" >&2; exit 1 ;;
esac
fw_asset="formawatch_${fw_tag#v}_linux_${fw_arch}.tar.gz"
fw_url="https://github.com/eurekaevan/FormaWatch/releases/download/$fw_tag"
fw_dir=$(mktemp -d "./formawatch-${fw_tag}.XXXXXX") && cd "$fw_dir" &&
    curl -fLsS --retry 3 -O "$fw_url/$fw_asset" &&
    curl -fLsS --retry 3 -O "$fw_url/checksums.txt" &&
    sha256sum --check --strict --ignore-missing checksums.txt &&
    tar -xzf "$fw_asset" &&
    ./formawatch version &&
    ./formawatch check --config formawatch.example.toml --dry-run
```

看到 `listing_snapshot` 表示已成功从 Warframe Market 获取订单。预演使用示例规则和临时数据库，跳过 Telegram。

## 在 VPS 上安装

以下命令适用于 Linux AMD64 或 ARM64、systemd 252 及以上、Bash。在已解压的发行归档目录执行。

下面为首次安装命令。已部署旧版本的实例请使用[生产升级流程](docs/upgrade.md)。

```bash
sudo bash deploy/install.sh
sudo journalctl -u formawatch.service -n 40 -f
```

首次安装使用 `deploy/formawatch.toml`，监控游戏内在线卖家挂牌的 0 级翻滚防护，阈值为 15 白金。脚本会隐藏输入并询问缺失的 Bot Token 和数字 Chat ID。私聊需要先给 Bot 发过 `/start`。凭据保存在 `/etc/formawatch/credentials/`，由 systemd 的 `LoadCredential` 提供给服务。

交互模式默认关闭。要启用交互，请按 [Telegram 使用说明](docs/telegram.md) 配置自己的数字授权 ID。升级已有实例时由升级安装器自动备份数据库。

首次安装也可以用 `sudo bash deploy/install.sh path/to/config.toml` 指定配置。为 systemd 部署的自定义配置应启用 Telegram，并将 `[database].path` 设为绝对可写路径（例如 `/var/lib/formawatch/formawatch.db`）；安装器在写入二进制前会拦截相对路径，避免与 `ProtectSystem=strict` 冲突。安装后可编辑 `/etc/formawatch/formawatch.toml` 并重启服务。日志中的 `listing_snapshot` 表示采集成功，`telegram_delivered` 表示提醒已提交给 Telegram。确认轮询稳定后，可开启开机启动。

要清空 systemd 部署以便重新安装，请从可信的项目目录或解压归档运行 `sudo bash deploy/install.sh uninstall --yes`。这会永久删除配置、凭据、本地数据库和安装器备份。 [卸载范围与自定义数据库路径](docs/recovery.md#彻底卸载-systemd-部署)

```bash
sudo systemctl enable formawatch.service
```

本地开发可使用独立目录里的两个 `0600` 文件。设置 `FORMAWATCH_TELEGRAM_TOKEN_FILE` 和 `FORMAWATCH_TELEGRAM_CHAT_ID_FILE` 指向它们。

## 行为与运行限制

- 后台任务和即时查询共享限流器、相同条件的并发请求以及默认 15 秒的订单缓存；若定时巡检命中缓存但智能监控尚未观测该采样（或已达规则周期），会自动补拉新鲜快照避免饿死。下一周期从任务完成时计算。相同数据库上的 `run` 和非预演 `check` 互斥。API 默认每秒 1 个请求，使用 `FormaWatch/<version>` 标识。多个实例共享出口时，需要统筹总请求量。
- 全量模式只覆盖 API 返回的可见挂牌，单条超出价格/库存/`perTrade` 合理范围的第三方异常挂单会被单独忽略，不会影响同商品其余合格挂牌。`/top` 先截取排行，后续的库存和在线状态过滤可能漏掉排名靠后的合格订单。统计覆盖该规则过滤后的返回订单，包含买卖两侧数量、最低价、最高价、均值与中位数。沿用旧配置的无 Rank 规则可包含多个等级。Bot 创建规则和即时查价时，支持 Rank 的商品需要指定等级。
- SQLite 的 `listing_snapshots` 保存挂牌报价、规则配置和观察计数。新增订单以当前规则首次采集到该订单 ID 为准。订单从结果消失时只标记为当前不可见。采集数据无法确认成交及成交价。默认保留 90 天，从启动时开始每天清理到期的快照、通知、价格事件、低价事件与已删除规则的状态记录。订单去重状态至少保留其冷却所需的时间。
- 同一规则下，同一订单首次进入阈值或在阈值内变价可触发消息。相同价格持续符合条件时，冷却期过后也不会重复提醒。冷却内的价格变化要在后续轮询中仍符合条件才会提醒。规则修改后，新一轮会重新评估挂牌是否符合条件。旧版本待发送提醒取消，同一订单的发送历史和冷却状态保留。
- 短暂掉线或 `5xx` 使用有界指数退避加 Jitter。`429` 优先服从服务端等待时间（上限钳制为 1 小时），Telegram 还读取 JSON 的 `parameters.retry_after`。Market `403` 在日志告警，启用 Telegram 时另发异常通知，并持久化市场暂停窗口，默认至少 30 分钟后由下一次到期任务试探恢复。服务会直接拒绝重定向。
- 通知先落库，再经单一发送器向 Telegram 提交。请求超时或 `5xx` 的响应可能丢失，重试可能产生少量重复。固定阈值提醒会在订单离开观察范围或通知过期时取消。每规则每轮最多入队 20 条固定阈值提醒，队列最多积压 1000 条此类提醒。新低价及智能价格事件在网络/限流/超时等可重试故障下持久化重试，直到送达或用户完成、删除该规则；遇到永久 4xx 拒绝（如 Bot 被拉黑或无效会话）时停止无限重试。
- 使用本机磁盘保存 SQLite 和 WAL，服务运行时使用 SQLite 的在线备份机制，或先停止服务再归档数据库。备份应按生产数据库同样的访问权限保存。

## 验证与来源

当前验证结果见 [验证报告](docs/verification.md)。正常单元测试用 Go 的 `httptest` 在进程内模拟外部响应，生产验收另需在目标 VPS 验证真实的 Warframe Market 与 Telegram 请求、systemd 启停和长时间运行。

接口与工具资料核对日期为 2026-12-07。

- [Warframe Market API 客户端规则](https://docs.warframe.market/docs/rules/overview/)
- [Warframe Market API v2 订单](https://docs.warframe.market/docs/api/orders/)
- [Warframe Market API v2 商品元数据](https://docs.warframe.market/docs/api/manifests/)
- [Telegram Bot API](https://core.telegram.org/bots/api)
- [systemd.exec Credentials](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html#Credentials)
- [Go 官方发行页](https://go.dev/dl/)

- [性能基准与持续运行测试](docs/performance.md)
- [运行指标与本地诊断](docs/diagnostics.md)
- [SQLite 维护](docs/database.md)
