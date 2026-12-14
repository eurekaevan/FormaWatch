# Changelog

## v0.8.5 · Batch Management, Config UX & Full Bilingual Telegram

- 新增 Telegram 监控批量管理：支持按状态、买卖方向与策略筛选、按商品名/slug/规则 ID 搜索、跨页保留选择、全选筛选结果与一键暂停运行中规则；修改前逐条展示新旧值、不兼容原因与重建基准提示，提交时按修订号防并发覆盖。
- 优化市场简报配置流程：移除草稿态改为单项即时保存，首次打开按非空商品池智能预选，支持整点小时与中文冒号时间输入，新增 `/digest` 快捷命令（`preview`、`on`、`off` 及参数直配）并展示最近一次有效投递状态。
- 全面梳理并修复配置交互体验：偏好设置分组页原地刷新并自动联动/隐藏冲突项，常用周期/冷却/最低库存/时区提供一键预设，`/cancel` 按层级返回上级；看板与详情支持原地切启停、执行方式与实时优先级，`/watch` 补齐等价规则去重，智能低价切换 1 天窗口自动钳制覆盖参数，策略回测按模式展示可用参数并隐藏失效应用按钮，商品多属性支持逐级回退，自定义商品池按变体去重并支持原地管理与增量筛选。
- 补全 `/settings locale en` 完整英文支持：覆盖市场简报正文（含定时调度与预览）、市场历史/深度/本地分析/机会评分/策略回测、筛选器、旧交易记录、系统诊断页、监控向导/详情/看板、批量管理、参数校验错误及推送通知正文（按结构锚定本地化，保留商品名、玩家名与 `/w` 密语指令），同步更新文档并新增零中文泄漏回归测试。
- 加固配置校验、CLI 与部署脚本：`preflight` 校验全部已保存规则，`formawatch` 收敛 `--dry-run` 适用子命令并补齐数据库命令用法校验，校验 `telegram.default_timezone` 并统一 `deploy/formawatch.toml` 默认 `order_source = "all"`，修复 `deploy/install.sh` 对带引号 TOML 段头和向导交互的处理。

## v0.8.0 · Installer Wizard, Multi-Status Pricing & Interaction Hardening

- 新增中文安装向导、独立下载脚本和 `formawatchctl` 管理菜单。支持指定稳定版本、校验归档、启动前检查 Telegram、配置预检和手动备份。原有解压安装和本地归档升级入口继续可用；支持带参数的 `$EDITOR`。
- 可设置监控默认状态 `monitoring.seller_status` 和 Telegram 默认显示时区 `telegram.default_timezone`。SQLite 仍为 Schema 7。
- 商品卡并列展示游戏内在线、网站在线和离线的挂牌价与订单数。查看订单沿用实际报价来源，智能监控的报价和订单按每笔件数匹配。新监控与首装模板默认使用 `online`。
- Telegram 文字回复始终发新消息，提示和收藏保留后台报价并保持按钮 Token 稳定，附件发送后更新原页面。固定菜单入口可跨会话使用，文字与按钮分别限流，持续失败的单条更新可跳过；补齐「完成监控」Toast、设置周期勾选、英文状态与冲突提示国际化，且 `/status` 与「分析任务」保留当前任务直至手动取消。
- 修复定时轮询快照缓存被无条件绕过（改为仅在规则实质编辑时清空 `scheduled_at`）、简报未按专属时区渲染、规则冲突/上限覆写导航世代、通知校验前写入孤儿回调、市场协议错误误计成功指标及历史缓存时钟回拨淘汰失效、统计图边界裁剪与无中文字体回退、`/edit` `=0` 静默重置与回测冷却上限校验、无引用已删规则墓碑清理，并随包分发 `golang.org/x/text` 许可证。
- 固定阈值告警发送前重新核实订单和有效期，交互回复投递前复核授权。共享响应的相同采样优先保留周期来源。简报直接沿用计划时刻，修复跨夏令时的统计时间偏移。`doctor` 会报告已保存规则读取及校验错误。

## v0.7.5 · Market Statistics, Telegram UX & Clean Uninstall

- 市场历史、趋势图、市场汇总 CSV、市场简报与「市场涨跌与活跃度」筛选接入 Warframe Market Statistics（进程内按需缓存、空闲预算分批刷新，旧版 `/v1/` 接口故障与 v2 订单接口隔离）；机会页新增独立的近 7 天站内关单参考价。
- Telegram 预警、报价、监控详情、机会评分与市场简报优先显示关键数据，完整明细收纳至可展开引用块（解析失败自动纯文本回退并保留按钮）。报价页支持直接复制新鲜最优买卖单，订单页改为两列紧凑复制按钮，主菜单直接提供「市场机会」与「市场简报」，复制、完成与删除确认使用原生按钮样式。
- 预警和规则详情统一使用「完成监控」，移除交易录入、更正、撤销、持仓估值及筛选中的持仓池。旧记录继续保留在 Schema 7 SQLite，可通过 Telegram 直接输入 `/trade` 只读查阅和导出 CSV（已从快捷命令菜单移除）。使用原持仓池的简报须重新选池后才会发送。
- 新增 `deploy/install.sh uninstall --yes [--database FILE]` 彻底清除本机 systemd 部署和安装器备份，并新增 `formawatch validate --database-path` 输出配置数据库路径。Schema 保持 7。

## v0.7.0 · Performance, Scalability & Observability

- 滚动回放使用精确 Type 7 分位数和增量最低价，并复用相同窗口的统计。冻结的 v0.6.0 参考实现验证了信号、基准、抑制和后续挂牌统计。
- SQLite 历史、导出与账本读取使用独立的只读连接。交易历史按页读取，单标的持仓从对应原始交易重建。市场数据保留使用有界批次和被动 WAL checkpoint。
- 重型交互分析使用单 worker 和有界队列。混合调度在周期任务和符合预算的候选确认之间交替。
- 新增 `diagnostics` 文本和 JSON 输出，扩展 Telegram `/status` 性能、存储、任务与异常诊断。任务页显示任务类型及运行或排队时长。
- 追加正式 v0.6.0 AMD64、ARM64 升级基线。Schema 保持 7。发行验收状态见 [验证报告](docs/verification.md)。

## v0.6.0 · Advanced Market Analytics & Trading Intelligence

- 基于周期采样、覆盖度与新鲜 REST 快照计算可解释的买入与出售机会评分。
- 增加五种策略的挂牌信号回测、参数比较、PNG 图表、CSV 和按修订确认的参数应用。
- 增加真实交易账本、FIFO 成本分配、期初库存、更正与撤销审计、参考估值和四种账本 CSV。
- 增加本地市场筛选、自定义商品池、可见流动性代理指标，以及默认关闭的每日或每周简报。
- SQLite 追加 Schema 7。升级保留旧成交价格与历史来源，手动回滚独立保留新版数据库。
- 增加正式 v0.5.5 归档的 AMD64 和 ARM64 systemd 升级门禁、跨版本升级测试和账本回滚恢复检查。

## v0.5.5 · Telegram Interaction, Reliability & Deployment Hardening

- **Telegram 交互修复**：点击通知快捷按钮、发送图表/CSV 附件后，或在插入新消息后输入命令时自动在底部发送新导航消息，避免静默编辑历史旧消息；通知按钮按监控模式匹配（阈值改目标价、新低/新高重置纪录、滚动/智能低价调整设置），快捷操作附带 Toast 反馈。
- **Bot 状态与容错加固**：修复从智能监控进入商品页后报价过滤报错、偏好设置中 `switch`/`离线` 缺少联动字段、`/history <slug> [period]` 对智能规则查错表、收藏页取消收藏空页、`/cancel` 残留草稿跳转、同步分析漏发附件等问题；新增 4096 UTF-16 消息安全截断、坏会话/坏回复防毒丸清理，以及过期 `answerCallbackQuery` 不污染健康状态。
- **监控与实时加速修复**：定时巡检检测到智能规则尚未观测缓存样本时自动补拉新鲜快照，消除智能监控饿死；单条第三方异常挂单改为按条跳过避免致盲整件商品；修复实时事件合并未续期 `CandidateTTL`、重连校准挤掉实时事件、短 REST 429 踢断健康 WebSocket、`NewHigh` 漏判 `perTrade=0` 与 `CheckEarly` 名称被清空等问题。
- **存储、HTTP、图表与部署加固**：`Retry-After` 上限统一钳制为 `1h`，永久 4xx 拒绝不再无限重排持久事件；`BootstrapRules` 更换目标时清理旧目标通知并为暂停规则重置 `handled`；`Prune` 定期清理 `low_price_events` 与软删规则状态；`RealtimeProfile` 显式转换 `REAL` 基准；图表画线改用 Bresenham 算法并钳制坐标；`deploy/install.sh` 关闭 `runuser` 继承锁 FD、收敛状态目录写操作到 `formawatch` 身份、兼容旧版 `coreutils` 的锁归属检测，并支持数据库损坏时的降级回滚与恢复。

## v0.5.0 · Real-time Market Monitoring & Hybrid Event Engine

- 新单事件可提前触发 REST，支持阈值、新低及新高，保留原检查周期。
- 实时连接默认关闭。Telegram 支持执行方式、总开关、优先级、未确认机会预览和连接诊断。
- Schema 6 记录采样和价格事件来源、最近周期采样与提前确认时间。历史口径保留，提前确认与统计采样隔离。
- 发行验收固定使用 v0.4.0 和 v0.3.0 正式归档，覆盖维护门控、不可用 WebSocket 和备份回滚。

Discover faster. Verify smarter. Trade with confidence.

## v0.4.0 · Market Intelligence & Production Reliability

- 新增滚动低价、智能低价和有效买单历史新高。阈值和观测新低保留原语义。
- Schema 5 新增可共享的可比价格样本、策略状态、可追踪的价格事件及投递状态。
- Telegram 商品中心新增智能监控、行情统计、市场深度、PNG 图表和 CSV。
- systemd 安装器新增正式归档预检、一致性备份、本地就绪、事务恢复和自动及手动回退。
- 发布改为手动触发，验证通过后发布同一批 AMD64 和 ARM64 归档。

Watch smarter. Trade better. Upgrade safely.

## v0.3.0 · Interaction & UX Overhaul

- 直接发送商品名称搜索，在统一商品详情查看报价、订单、历史，或一键创建新低价监控。固定目标价按买入或出售意图创建。
- Telegram 普通交互复用持久化导航消息，市场请求在限量后台任务中运行，过期页面的结果被丢弃。预警保留原消息。
- 新增结构化偏好、生命周期、监控仪表盘、收藏、最近搜索、预警中心及批量暂停和恢复。
- Schema 4 保留旧规则、低价纪录、通知、历史和 Bot 消费位置，兼容旧语言偏好。

## v0.2.1 · 2026-12-07

- 修正 Telegram Webhook 冲突错误文字。此版本的功能基线包含以下 v0.2 变更。

## v0.2.0 功能基线

- 新增新低价监控，可在 Telegram 管理独立价格纪录及确认重置。最低价、突破事件和待发提醒在同一事务保存。

- 新增私聊 Telegram 命令、Inline Keyboard、多步向导、管理员数字 ID 授权和持久化 Long Polling 消费位置。
- 新增中英文商品目录、搜索分页、即时分属性报价、历史挂牌统计和运行状态。
- 监控规则以 SQLite 为运行时数据源，支持动态添加、编辑、暂停、恢复和删除。保留旧规则、历史和通知状态。
- 即时行情和后台任务共用市场请求限流及短期缓存，通知提供规则操作及复制交易指令。
- 补充 [Telegram 使用说明](docs/telegram.md)、[升级与恢复指南](docs/upgrade.md) 和 [验证报告](docs/verification.md)。

## v0.1.0 · 2026-12-07

- 新增 Linux Go 守护进程、TOML 配置校验、单次检查、诊断、版本信息和预演。
- 支持多个 Warframe Market API v2 规则、全量可见订单和 Top 订单、双向阈值、挂牌统计、缓存、限流和低频故障恢复。
- 新增 SQLite WAL 版本化迁移、挂牌快照、任务运行状态和持久化 Telegram 通知队列。
- 新增 systemd 非 root 部署和 Credentials、GitHub Actions、GoReleaser 与 Linux AMD64/ARM64 构建配置。

### 验证状态

环境为 Fedora Linux 45、Go 1.27.4 和 SQLite 3.54.1，核验日期为 2026-12-07。

| 项目 | 结果 |
|---|---|
| Go 标准库连通性探针 | CGO 关闭时成功编译为 Linux AMD64 和 ARM64 静态二进制。Fedora 沙箱运行时，Warframe Market 请求被网络权限阻断，Telegram 缺少凭据 |
| Go 依赖与静态检查 | `go mod verify`、`go mod tidy -diff`、`go vet` 和 `gofmt` 检查均通过 |
| 全量 Go 测试 | `go test -mod=readonly -race -count=1 ./...` 通过，使用锁定的 `modernc.org/sqlite`，覆盖迁移、持久化、429 重试及服务重启后的通知去重 |
| Linux 二进制 | AMD64 和 ARM64 均通过 `CGO_ENABLED=0` 静态构建。当前工作区无法读取 Git 历史，验证构建使用 `-buildvcs=false` |
| 本机进程验收 | AMD64 二进制通过版本与示例配置检查，启动后响应 SIGTERM 并以状态码 0 退出，数据库保留 WAL 模式且完整性检查通过。ARM64 已检查 ELF 架构与链接方式 |
| 发布工具 | GitHub Actions、GoReleaser 和 golangci-lint 的 YAML 可解析。待运行独立的 golangci-lint 和 GoReleaser 检查 |
| VPS 生产验收 | 待核对真实 Go HTTP 请求、Telegram 测试消息、systemd 启停和持续运行。当前环境限制外部网络和 systemd 验证所需套接字，且未提供 Telegram 测试凭据 |
| Git 历史 | 当前工作区缺少可读取的仓库历史，文件已写到项目目录。导入原有仓库时可沿用其历史 |
