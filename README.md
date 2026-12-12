# FormaWatch

FormaWatch 在 Linux 上定期读取 Warframe Market 挂牌，通过 Telegram 通知你何时出现符合条件的买单或卖单。你可以在私聊中查价、设置监控、比较市场走势、回放历史信号，也可以只在命令行预演。服务使用 Go、SQLite WAL 和 systemd。

> **版本说明**　本页与使用指南对应当前源码。在线向导与管理命令从 v0.8.0 起提供，需等该版本正式发布。下方手动下载示例使用 v0.7.5。该标签的部署模板和缺省监控只看游戏内在线。当前源码新增三档报价，新监控默认覆盖网站在线和游戏内在线。已有数据库中的规则沿用保存的条件。详见[变更记录](CHANGELOG.md)。

## 从这里开始

| 你想做什么 | 操作入口 |
|---|---|
| 快速安装与日常管理 | [中文向导](#中文安装向导) · [管理菜单](#管理服务) · [在线升级](docs/upgrade.md) |
| 手动部署 | [下载与预演](#在-vps-上下载和预演) → [安装服务](#在-vps-上安装) → [启用 Telegram 私聊](docs/telegram.md) |
| 从源码运行 | [构建与预演](#在-fedora-上构建和预演) → [配置与命令](#配置) |
| 查价、复制密语、添加第一条提醒 | [Telegram 操作示例](docs/telegram.md#第一次查价和设置提醒) |
| 选择策略 | [五种监控与参数](docs/market-intelligence.md#监控策略) · [新低价与重置](docs/new-low.md) · [实时加速](docs/realtime.md) |
| 看趋势、深度、评分和回测 | [市场分析操作指南](docs/telegram.md#智能监控与市场分析) · [计算方法](docs/analytics.md) |
| 筛选多个商品、订阅日报或周报 | [商品池和市场简报](docs/telegram.md#商品池和市场简报) · [旧交易记录导出](docs/trading.md) |
| 排查漏报、延迟和数据不足 | [按现象排查](docs/diagnostics.md#按现象排查) · [SQLite 维护](docs/database.md) |
| 更新或迁移服务 | [升级](docs/upgrade.md) · [备份、回滚与卸载](docs/recovery.md) |
| 验证构建与运行表现 | [验证报告](docs/verification.md) · [性能与可靠性](docs/performance.md) |

### 只想先试一次

在解压的 Linux 发行包目录执行以下命令。第一条检查配置，第二条通过网络查询示例商品，在临时数据库中生成预览，跳过 Telegram 投递。

```bash
./formawatch validate --config formawatch.example.toml
./formawatch check --config formawatch.example.toml --dry-run
```

看到 `listing_snapshot` 表示已取得市场快照。即使没有订单触发提醒，检查也可正常完成。若配置指向已初始化的数据库，预演会读取其中的规则。要单独试验新规则，请在空目录中放一份示例配置，让相对数据库路径指向该目录。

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
| `rank` | 精确 Mod 等级。`0` 匹配未强化订单。固定阈值和新低价在 TOML 中省略时可匹配多个等级，精确交易序列要求对应属性也为空。服务用商品元数据验证等级上限 |
| `seller_status` | 新监控默认 `online`，包含网站在线和游戏内在线。`ingame` 仅匹配游戏内在线，另支持 `offline` 与 `any`。已保存监控沿用各自的状态设置。 |
| `min_quantity` | 订单最少挂牌数量，默认 1。批量订单的每笔件数会单独显示 |
| `interval` 和 `cooldown` | 规则级轮询周期和同一订单的新状态提醒冷却。省略时继承 `[monitoring]` |
| `enabled` | 默认 `true`。初始导入时选择规则是否启用 |
| `platform`、`crossplay`、`language` | 可覆盖 `[market]` 默认值。Switch 白金订单使用 `crossplay = false` |
| `order_source` | `all` 默认读取接口返回的可见订单并在本地过滤。`top` 读取在线订单，每侧最多 5 条，支持服务器端精确 `rank`，其余过滤条件在本地执行 |

### 配置文件与运行中的规则

| 位置 | 用途 | 生效时间 |
|---|---|---|
| `formawatch.example.toml` | 本地示例。两条规则、完整可见订单、Telegram 关闭 | 通过 `--config` 选择该文件时 |
| `deploy/formawatch.toml` | systemd 首装模板。一条规则、有限样本、Telegram 通知开启、交互关闭 | 首次安装复制到 `/etc/formawatch/formawatch.toml` |
| `[[watch]]` | 初始规则。每条使用唯一 `id` | 数据库首次导入时。后续修改请用 Telegram 的 `/edit` |
| Telegram 偏好 | 个人默认监控条件、报价过滤、语言和时区 | 保存后用于后续操作 |
| SQLite | 当前规则、价格纪录、采样、通知状态和个人偏好 | 管理监控后即时生效 |

`validate` 输出的规则数量来自 TOML。查看正在运行的规则请用 `/list`。想把已有规则切换为两种在线状态，在 Telegram 发送 `/edit rolling-guard-sell status=online`，把示例 ID 换成实际值并按提示确认。若要同时扩大订单范围，在同一条命令追加 `source=all`。

全局限流、HTTP 超时、重试、403 探测、元数据缓存、日志和保留周期均可在示例中修改。SQLite 路径可用绝对路径，或相对于 TOML 所在目录的路径。基础设施配置在下次启动时读取。首次导入后，监控规则以 SQLite 为准。使用 Telegram 管理规则，修改会即时更新调度。

### 从终端启动

在发行包目录执行。首次使用先复制示例，再编辑 `formawatch.toml`，保留想监控的 `[[watch]]`。使用源码构建时，将下面的 `./formawatch` 换成前面生成的二进制路径。

```bash
cp -n formawatch.example.toml formawatch.toml
```

使用示例默认设置时，程序将采样写入配置文件旁的 `formawatch.db`，并向终端输出日志。按 Ctrl+C 正常停止。首次正式启动前，请核对初始规则。

```bash
./formawatch validate --config formawatch.toml &&
    ./formawatch run --config formawatch.toml
```

若要从终端启用 Telegram，先设置 `[telegram]` 下的 `enabled = true`，准备两个权限为 `0600` 的文件，分别存放 Bot Token 和收件人的数字 Chat ID。将下列路径替换成实际位置，在同一个终端导出后再启动程序。系统服务使用安装器管理的凭据。

```bash
export FORMAWATCH_TELEGRAM_TOKEN_FILE="$HOME/.config/formawatch/telegram_token"
export FORMAWATCH_TELEGRAM_CHAT_ID_FILE="$HOME/.config/formawatch/telegram_chat_id"
./formawatch doctor --config formawatch.toml
```

### 命令行速查

除数据库工具和版本查询外，以下命令都可用 `--config 文件路径` 选择配置，默认读取当前目录的 `formawatch.toml`。

| 命令 | 行为 |
|---|---|
| `run` | 按规则周期常驻运行。SIGTERM 或 Ctrl+C 时取消请求并等待工作退出 |
| `check` | 立即检查所有启用规则一次，输出 JSON 快照和跳过或失败结果。启用 Telegram 时会处理到期通知 |
| `validate` | 校验 TOML 的字段、类型及本地语义，退出码 2 表示配置或 CLI 参数无效；加 `--database-path` 仅输出配置的数据库路径且不打开数据库 |
| `doctor` | 核对运行环境、数据库完整性和已保存规则。当前源码遇到规则解码或校验错误会报告失败。另检查第一个启用规则的商品元数据与订单，以及启用时的 Telegram `getMe`、`getChat`，以及开启交互时的 Webhook 冲突 |
| `doctor --telegram-only` | 仅检查 Telegram 连接及交互模式的 webhook 冲突，不发送测试消息，不访问市场和数据库 |
| `doctor --telegram-test` | 额外发送一条明确标记的测试消息，需要启用 Telegram |
| `diagnostics` | 输出本机只读运行状态、SQLite 维护与备份诊断，支持 `--json`，参见 [运行指标与本地诊断](docs/diagnostics.md) |
| `preflight` | 检查已有数据库、Schema 兼容性和智能规则，启用 Telegram 时还会读取凭据。部署升级使用[安装器预检](docs/upgrade.md) |
| `db-check`、`db-backup` | 通过 `--database` 指定绝对路径，检查或生成一致性快照。见[数据库操作](docs/database.md) |
| `version` | 输出版本、提交、构建日期、Go 版本及目标架构 |

`run --dry-run` 和 `check --dry-run` 从已有数据库读出规则，或在首次运行前使用初始配置，在临时 SQLite 执行市场检查。每规则最多输出 20 条提醒预览。它们不会修改生产状态或发送 Telegram 消息。`doctor --dry-run` 检查配置的数据库和市场 API，跳过 Telegram。生产实例运行时，使用日志观察实时状态，再安排独立的诊断窗口，以免额外查询消耗同一出口的限流配额。

## 维护者发布 GitHub Release

正式发布由 GitHub Actions 的 **Release → Run workflow** 显式启动。选择 `main`，输入与源码一致的版本（例如 `v0.8.0`），发行标题可留空使用默认标题或手动填写。工作流先构建 AMD64 / ARM64 归档，校验并完成兼容性验证，然后用同一批归档创建发行。原来依赖提交消息的发布触发已移除。已正式发布的标签及产物保持固定，修正使用新的补丁版本。

[GitHub Releases](https://github.com/eurekaevan/FormaWatch/releases)

## 中文安装向导

适用于 Linux AMD64 / ARM64、systemd 247+ 和 Bash。在线安装还需 curl、CA 证书及 GitHub 和 Telegram 网络访问。先通过 BotFather 创建 Bot，私聊它发送 `/start`，准备好 Token 和自己的数字 Chat ID。请使用专用 Bot，避免与其他轮询进程或 webhook 冲突。

**等正式 Release 包含 install.sh 后**，在可信终端下载并检查脚本，再执行安装。请勿将 Token 写入命令行。

```bash
fw_dir=$(mktemp -d) && cd "$fw_dir" &&
    curl -q --proto '=https' -fsSLo install.sh https://github.com/eurekaevan/FormaWatch/releases/latest/download/install.sh &&
    cat install.sh
```

```bash
sudo bash install.sh
```

要固定版本，使用 `sudo bash install.sh --version v0.8.0`。安装器会为当前架构下载同一标签的归档和校验清单，检查 SHA256、归档路径、文件类型、ELF 架构与版本。脚本本身需来自可信渠道，同源校验和不能抵御发行渠道被篡改。已解压并验证新版完整发行包时，使用 `sudo bash deploy/install.sh wizard` 可跳过 GitHub 下载，仍需连接 Telegram。

1. 默认开启私聊管理。隐藏输入 Token 和通知 Chat ID，确认本人私聊后才会授权。群通知可填写负数 Chat ID，管理员另填自己的正数用户 ID。管理员 ID 同时写入两份私聊白名单。请仔细核对，程序只能验证通知目标可查询，无法确认管理员身份归属。
2. 向导通过 `doctor --telegram-only` 调用 getMe、getChat，交互模式还检查 webhook。失败可重新输入。此检查不会打开数据库、查询市场或发送消息，不能证明推送权限。安装完成后服务按配置正常工作。
3. 接受推荐值即可跳过参数设置。默认 PC 跨平台，`all` 全部订单，`online` 覆盖网站和游戏内在线，每 60 秒采样，冷却 1 小时，保留 90 天，UTC 显示时间，实时加速关闭。自定义时 Switch 自动关闭跨平台，`offline` 需要 `all`。混合模式只作用于支持的规则。
4. 默认不添加示例，开机启动默认开启。确认摘要后才写入配置并启动。私聊 Bot 发送 `/start` 添加监控。关闭私聊管理时请选择示例监控，或使用[手动部署](#在-vps-上安装)传入自己的规则。

## 管理服务

安装后运行 `sudo formawatchctl`，在中文菜单选择一次操作。也可直接运行下表中的命令。已有旧版请先用[新版安装器升级](docs/upgrade.md)。

| 命令（前缀为 `sudo formawatchctl`） | 用途 |
| --- | --- |
| `status`、`logs` | 查看 systemd 状态，或跟踪最近 60 行及后续日志，Ctrl+C 退出 |
| `start`、`stop`、`restart` | 控制服务，保留开机启动设置。可另用 `sudo systemctl enable formawatch.service` 或 `disable` 调整 |
| `doctor` | 使用服务账户及 systemd 凭据运行诊断，访问外部服务，不发送测试消息 |
| `configure` | 用编辑器修改临时 TOML，校验并预检数据库，确认后备份原配置。运行中的服务会重启，启动失败时尝试恢复原配置。停止的服务保持停止 |
| `backup`、`backups` | 保存 SQLite 一致性快照和配置，或列出本机备份目录内容。详见[备份范围](docs/recovery.md) |
| `check-update`、`preflight`、`upgrade` | 查看版本、预检或执行升级，支持[固定版本与本地归档](docs/upgrade.md) |
| `recover`、`rollback --yes` | 分别用于恢复中断事务和将数据库、程序恢复到上次升级前。先阅读[回滚说明](docs/recovery.md) |
| `uninstall --yes` | **永久删除**服务、凭据、配置、数据库及本机备份，务必先将需要的备份移到独立目录 |

`configure` 使用 root 环境中的 `EDITOR`（单个可执行文件，默认 vi），保留手写配置与注释，禁止借此变更数据库路径。可设置 `[monitoring].seller_status` 和 `[telegram].default_timezone`。规则和用户偏好中的显式设置优先。`[[watch]]` 仅在数据库首次初始化时导入，修改已有规则请使用 [Telegram 管理功能](docs/telegram.md)。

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

首次安装使用 `deploy/formawatch.toml`，监控 0 级翻滚防护的卖单，阈值为 15 白金。安装前可查看模板的 `seller_status` 和 `order_source` 确认版本对应的覆盖范围。脚本会隐藏输入并询问缺失的 Bot Token 和数字 Chat ID。私聊需要先给 Bot 发过 `/start`。凭据保存在 `/etc/formawatch/credentials/`，由 systemd 的 `LoadCredential` 提供给服务。

交互模式默认关闭。要启用交互，请按 [Telegram 使用说明](docs/telegram.md) 配置自己的数字授权 ID。升级已有实例时由升级安装器自动备份数据库。

首次安装也可以用 `sudo bash deploy/install.sh path/to/config.toml` 指定配置。为 systemd 部署的自定义配置应启用 Telegram，并将 `[database].path` 设为绝对可写路径（例如 `/var/lib/formawatch/formawatch.db`）；安装器在写入二进制前会拦截相对路径，避免与 `ProtectSystem=strict` 冲突。安装后可编辑 `/etc/formawatch/formawatch.toml` 并重启服务。日志中的 `listing_snapshot` 表示采集成功，`telegram_delivered` 表示提醒已提交给 Telegram。确认轮询稳定后，可开启开机启动。

要清空 systemd 部署以便重新安装，请从可信的项目目录或解压归档运行 `sudo bash deploy/install.sh uninstall --yes`。这会永久删除配置、凭据、本地数据库和安装器备份。 [卸载范围与自定义数据库路径](docs/recovery.md#彻底卸载-systemd-部署)

```bash
sudo systemctl enable formawatch.service
```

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
