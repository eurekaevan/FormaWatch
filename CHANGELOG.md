# Changelog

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
