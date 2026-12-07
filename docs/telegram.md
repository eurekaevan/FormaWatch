# Telegram 使用说明

FormaWatch 通过 Telegram Long Polling 接收私聊命令。通知和交互使用同一个 Bot。初次配置时，确认 Bot Token 对应的 Bot 已开始和你私聊。已有的 `telegram_chat_id` 凭据是你的私聊 ID 时，它与 Telegram User ID 相同。群组 ID 不能用于交互权限。

在已有 `[telegram]` 表中添加以下选项，把示例数字替换成你自己的 ID。

```toml
[telegram]
enabled = true
interactive = true
allowed_user_ids = [123456789]
allowed_chat_ids = [123456789]
```

省略 `allowed_chat_ids` 时，列表中的授权用户可在自己的私聊使用 Bot。每条命令及按钮都核对消息发送者和私聊 ID。价格通知仍发送给 `telegram_chat_id` 凭据指定的收件人。收件人同时满足交互权限时，价格通知附带快捷按钮和复制联系指令。

应用首次修改 TOML 后重启服务。日常规则修改通过 Telegram 即时生效。

| 命令 | 示例和操作 |
|---|---|
| `/start`、`/help` | 打开菜单或查看命令 |
| `/search` | `/search 翻滚防护` 或 `/search rolling guard`。点商品进入价格查询 |
| `/price` | `/price rolling_guard 0`。省略等级时，支持 Rank 的商品会要求选择等级 |
| `/watch` | 不带参数进入向导。选择固定目标价或新低价。可用 `/watch rolling_guard sell 15 0` 或 `/watch rolling_guard new_low 0` |
| `/list` | 看列表、规则 ID 和状态。可用 `/list rolling-guard-sell` 打开该规则 |
| `/edit` | `/edit rolling-guard-sell target=12 interval=90s cooldown=2h` |
| `/pause`、`/resume` | 按规则 ID 操作。不带参数时打开规则选择 |
| `/unwatch` | 按规则 ID 请求删除，然后点击确认 |
| `/history` | `/history rolling-guard-sell 30d`。支持 `24h`、`7d`、`30d`、`90d`。也能通过 slug 选择已有监控 |
| `/settings` | 修改报价和目录显示语言。可用 `/settings refresh` 请求同步本地目录 |
| `/status` | 查看监控、市场、Telegram、通知、目录和 SQLite 状态 |
| `/cancel` | 关闭当前的交互流程 |

新低价监控的模式、重置和通知行为见 [新低价监控](new-low.md)。

`/watch` 和 `/edit` 接受 `target`、`interval`、`side`、`rank`、`platform`、`crossplay`、`status`、`min_quantity`、`cooldown`、`source` 等 `字段=值`。有额外交易属性的商品支持 `charges`、`subtype`、`amber_stars`、`cyan_stars`，使用 `source=all`。`status=ingame` 筛选游戏内在线。`status=online` 同时接受网站在线和游戏内在线。规则详情内的“修改规则”也接受同样的输入。

商品目录使用官方提供的中英文名称，缺少简体中文翻译时显示英文。首次同步需要市场 API 可用。之后可在已有目录上离线搜索。价格页会指明返回的订单来源、过滤条件、采集时间及缓存命中。历史页按规则和市场条件统计已保存的挂牌快照。最低价和最高价取该方向观察到的挂牌极值，均值、中位数和首末变化使用每次采集的最优价。

向导默认 10 分钟过期，打开另一个菜单会清除上一轮按钮。通知的规则按钮可用 7 天，规则改动后旧版本按钮会失效。消息有时会因网络重试而重复，已提交的规则变更和更新消费位置会持久化。

交互启动前会检查该 Bot 是否已配置 Webhook。若有 Webhook 或 Telegram 返回 HTTP 409，轮询会退避并保留已有 Webhook 与待处理更新。同一个 Bot 只能由一个实例轮询。本机同一 Linux 网络命名空间内有互斥锁，跨主机部署由 Telegram 的冲突响应告警。价格采集在交互故障期间继续运行。
