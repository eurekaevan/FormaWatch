# FormaWatch v0.1.0

FormaWatch 是运行在 Linux VPS 上的 Warframe Market 挂牌监控服务。它定期读取 API v2 的买卖订单，将符合阈值的订单推送到 Telegram，并在本地 SQLite 保存状态和历史报价。它只向外建立 HTTP 连接。

## 在 Fedora 上构建和预演

以下命令适用于 Fedora Linux 45、Bash 和 Go 1.27.4。在项目目录执行：

```bash
go mod download all
go mod verify
go vet -mod=readonly ./...
go test -mod=readonly -race -count=1 -timeout=3m ./...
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

复制 `formawatch.example.toml` 为 `formawatch.toml`，给每条 `[[watch]]` 一个稳定的 `id`。默认按 PC 跨平台、英语商品名、每分钟轮询，Telegram 默认关闭。示例中的阈值用于演示，可按自己的目标价调整。配置解析拒绝未声明字段。

| 规则字段 | 含义 |
|---|---|
| `slug` | Warframe Market 商品链接中的 slug |
| `side` 和 `target_platinum` | `sell` 提醒挂牌价 ≤ 目标价，`buy` 提醒挂牌价 ≥ 目标价。价格以每笔交易的白金计 |
| `rank` | 精确 Mod 等级。`0` 匹配未强化订单，省略时匹配所有等级。服务用商品元数据验证等级上限 |
| `seller_status` | `ingame` 默认只看游戏内在线。`online` 包含网站在线和游戏内在线，另支持 `offline` 与 `any` |
| `min_quantity` | 订单最少挂牌数量，默认 1。批量订单的每笔件数会单独显示 |
| `interval` 和 `cooldown` | 规则级轮询周期和同一订单的新状态提醒冷却。省略时继承 `[monitoring]` |
| `enabled` | 默认 `true`。设为 `false` 后重启可暂停该规则 |
| `platform`、`crossplay`、`language` | 可覆盖 `[market]` 默认值。Switch 白金订单使用 `crossplay = false` |
| `order_source` | `all` 默认读取接口返回的可见订单并在本地过滤。`top` 读取在线订单，每侧最多 5 条，支持服务器端精确 `rank`，其余过滤条件在本地执行 |

全局限流、HTTP 超时、重试、403 探测、元数据缓存、日志和保留周期均可在示例中修改。SQLite 路径可用绝对路径，或相对于 TOML 所在目录的路径。配置变更在下次启动时读取。

| 命令 | 行为 |
|---|---|
| `run` | 按规则周期常驻运行。SIGTERM 或 Ctrl+C 时取消请求并等待工作退出 |
| `check` | 立即检查所有启用规则一次，输出 JSON 快照和跳过或失败结果。启用 Telegram 时会处理到期通知 |
| `validate` | 校验 TOML 的字段、类型及本地语义，退出码 2 表示配置或 CLI 参数无效 |
| `doctor` | 核对运行环境、配置的 SQLite WAL、第一个启用规则的商品元数据与订单，以及启用时的 Telegram `getMe`、`getChat` |
| `doctor --telegram-test` | 额外发送一条明确标记的测试消息，需要启用 Telegram |
| `version` | 输出版本、提交、构建日期、Go 版本及目标架构 |

`run --dry-run` 和 `check --dry-run` 用临时 SQLite 执行市场检查，输出最多 20 条每规则的提醒预览。它们不会修改生产状态或发送 Telegram 消息。`doctor --dry-run` 检查配置的数据库和市场 API，跳过 Telegram。生产实例运行时，使用日志观察实时状态，再安排独立的诊断窗口，以免额外查询消耗同一出口的限流配额。

## 发布 GitHub Release

把提交推送到 `main` 时，Release 工作流会检查新增提交的消息。消息含有 `v0.1.0` 或 `v0.2.0-rc.1` 这样的版本文字时，对应提交通过依赖校验、测试和 lint 后，工作流会自动创建同名 Git 标签并发布。

以下命令适用于 Fedora Linux 45 上的 Git 和 Bash。以首次发布 `v0.1.0` 为例，在 `main` 上暂存本次要发布的变更后执行：

```bash
git commit -m '发布 v0.1.0'
git push origin main
```

每条发布提交消息应只写一个版本。有多个不同版本时，工作流会报错并列出候选版本。提交消息里单独出现的 `v` 开头的语义版本也会被当作发布指令，包括对依赖版本的引用。一次推送包含多条发布提交时，各版本从各自的提交构建，同一版本重复出现时采用本次推送中最后一个匹配的提交。GoReleaser 会发布两种架构的静态二进制归档和 `checksums.txt`。归档包含示例配置和 systemd 部署文件。[GitHub Releases](https://github.com/eurekaevan/FormaWatch/releases)

## 在 VPS 上下载和预演

以下命令适用于 Linux AMD64 或 ARM64 上的 Bash。等待对应 Release 发布后，将 `fw_tag` 设为要安装的版本。新版发布后可修改该变量重新下载。

```bash
fw_tag=v0.1.0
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

**覆盖提示**。下面的 `install` 和 `sudoedit` 会更新指定的应用二进制、服务定义与配置路径。升级已有安装时，先保留现有配置，且跳过复制示例配置的那一行。密钥写入命令启用了 Bash 的 `noclobber`，已有凭据文件会拒绝覆盖。

```bash
sudo install -m 0755 ./formawatch /usr/local/bin/formawatch
sudo install -D -m 0644 deploy/formawatch.sysusers.conf /etc/sysusers.d/formawatch.conf
sudo systemd-sysusers /etc/sysusers.d/formawatch.conf
sudo install -d -m 0750 -o root -g formawatch /etc/formawatch
sudo install -m 0640 -o root -g formawatch formawatch.example.toml /etc/formawatch/formawatch.toml
sudo install -m 0644 deploy/formawatch.service /etc/systemd/system/formawatch.service
sudoedit /etc/formawatch/formawatch.toml
```

部署时将 `[database].path` 设为 `"/var/lib/formawatch/formawatch.db"`。准备给 Bot 发过 `/start` 的 Telegram 私聊或有发送权限的群组，将 `[telegram].enabled` 设为 `true`。Token 和数字 Chat ID 使用两个独立的凭据文件。以下命令隐藏输入，且只接收第一次写入：

```bash
sudo install -d -m 0700 /etc/formawatch/credentials
systemd-ask-password 'Telegram bot token' | sudo bash -c 'umask 077; set -C; cat > /etc/formawatch/credentials/telegram_token'
systemd-ask-password 'Telegram numeric chat ID' | sudo bash -c 'umask 077; set -C; cat > /etc/formawatch/credentials/telegram_chat_id'
```

本地开发可使用独立目录里的两个 `0600` 文件。设置 `FORMAWATCH_TELEGRAM_TOKEN_FILE` 和 `FORMAWATCH_TELEGRAM_CHAT_ID_FILE` 指向它们。生产服务优先使用 systemd 的 `CREDENTIALS_DIRECTORY`，Token 和 Chat ID 均由 `LoadCredential` 提供。

在首次启动或服务已停止时，用同一服务用户与同一密钥来源执行诊断。下面第二条命令会实际发送一条 Telegram 测试消息。接收消息后再启动守护进程。

```bash
sudo -u formawatch /usr/local/bin/formawatch validate --config /etc/formawatch/formawatch.toml
sudo systemd-run --wait --collect --pipe --property=User=formawatch --property=Group=formawatch \
  --property=StateDirectory=formawatch --property=StateDirectoryMode=0700 --property=UMask=0077 \
  --property=LoadCredential=telegram_token:/etc/formawatch/credentials/telegram_token \
  --property=LoadCredential=telegram_chat_id:/etc/formawatch/credentials/telegram_chat_id \
  /usr/local/bin/formawatch doctor --config /etc/formawatch/formawatch.toml --telegram-test
sudo systemctl daemon-reload
sudo systemctl enable --now formawatch.service
sudo journalctl -u formawatch.service -f
```

## 行为与运行限制

- 同一轮到期且请求参数相同的规则共享一次订单查询，任务完成后才开始计算下一周期。相同数据库上的 `run` 和非预演 `check` 互斥。API 默认每秒 1 个请求，使用 `FormaWatch/<version>` 标识。多个实例共享出口时，需要统筹总请求量。
- 全量模式只覆盖 API 返回的可见挂牌。`/top` 先截取排行，后续的库存和在线状态过滤可能漏掉排名靠后的合格订单。统计覆盖该规则过滤后的返回订单，包含买卖两侧数量、最低价、最高价、均值与中位数。未指定 Mod 等级时统计可能混合多个等级。
- SQLite 的 `listing_snapshots` 保存挂牌报价、规则配置和观察计数。新增订单以当前规则首次采集到该订单 ID 为准。订单从结果消失时只标记为当前不可见。采集数据无法确认成交及成交价。默认保留 90 天，从启动时开始每天清理到期记录。订单去重状态至少保留其冷却所需的时间。
- 同一规则下，同一订单首次进入阈值或在阈值内变价可触发消息。相同价格持续符合条件时，冷却期过后也不会重复提醒。冷却内的价格变化要在后续轮询中仍符合条件才会提醒。修改阈值、过滤、市场或收件人会重建该规则的去重口径。调整轮询周期和冷却时长会沿用历史去重。
- 短暂掉线或 `5xx` 使用有界指数退避加 Jitter。`429` 优先服从服务端等待时间，Telegram 还读取 JSON 的 `parameters.retry_after`。Market `403` 在日志告警，启用 Telegram 时另发异常通知，并持久化市场暂停窗口，默认至少 30 分钟后由下一次到期任务试探恢复。服务会直接拒绝重定向。
- 通知先落库，再经单一发送器向 Telegram 提交。请求超时或 `5xx` 的响应可能丢失，重试可能产生少量重复。进程退出时尚未确认的发送会记录为 `uncertain`，重启不会自动重发该次发送。待发价格通知会在订单离开观察范围或通知过期时取消。每规则每轮最多入队 20 条，队列最多积压 1000 条价格通知。
- 使用本机磁盘保存 SQLite 和 WAL，服务运行时使用 SQLite 的在线备份机制，或先停止服务再归档数据库。备份应按生产数据库同样的访问权限保存。

## 验证与来源

当前验证结果见 [CHANGELOG.md](CHANGELOG.md)。正常单元测试用 Go 的 `httptest` 在进程内模拟外部响应，生产验收另需在目标 VPS 验证真实的 Warframe Market 与 Telegram 请求、systemd 启停和长时间运行。

接口与工具资料核对日期为 2026-12-07。

- [Warframe Market API 客户端规则](https://docs.warframe.market/docs/rules/overview/)
- [Warframe Market API v2 订单](https://docs.warframe.market/docs/api/orders/)
- [Warframe Market API v2 商品元数据](https://docs.warframe.market/docs/api/manifests/)
- [Telegram Bot API](https://core.telegram.org/bots/api)
- [systemd.exec Credentials](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html#Credentials)
- [Go 官方发行页](https://go.dev/dl/)
