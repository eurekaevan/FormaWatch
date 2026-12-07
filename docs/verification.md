# FormaWatch v0.2.0 验证报告

验证日期为 2026-12-07。使用 Fedora Linux 45（x86_64）、Go 1.27.4 和 SQLite CLI 3.54.1。测试使用临时数据库和 `httptest` 响应，无需真实 Token 或公共网络。

| 验证项目 | 结果 |
|---|---|
| Go 依赖和静态检查 | `go mod verify`、`go mod tidy -diff`、`go vet -mod=readonly ./...` 通过 |
| 自动化测试及竞态检测 | `go test -mod=readonly -race -count=1 -timeout=3m ./...` 通过。覆盖命令、私聊权限、旧按钮、重复 Update、轮询恢复和退出、Webhook 冲突、搜索分页及 Rank 隔离。也模拟了从 Telegram 建规则到调度采集和生成提醒按钮的链路 |
| 调度和市场模拟 | 动态暂停、恢复、删除时取消旧任务。并发修改使用规则版本拒绝过期写入。模拟目录与订单使用同一限流器，重复查询共享采集时间 |
| v0.1.0 数据升级 | 使用 Schema 1 数据库夹具验证历史、已发送通知、任务和去重状态。删除后重启不会重新导入规则 |
| Linux 构建 | `CGO_ENABLED=0` 构建 Linux AMD64 和 ARM64，`file` 验证两者为静态 ELF。AMD64 实际运行 `version` 和两份配置的 `validate` |
| 本机退出、备份及恢复 | AMD64 进程接收 SIGTERM 后干净退出。临时数据库及备份恢复后的副本均通过 SQLite 完整性检查，Schema 版本为 2 |
| CI 配置 | YAML 可解析，安装脚本通过 `bash -n`。本机无 golangci-lint 或 GoReleaser，未运行这两个工具及 GitHub Actions 的远端作业 |
| systemd 单元验证 | `systemd-analyze verify` 在当前沙箱受系统套接字权限阻断。已实际验证原生进程的 SIGTERM 退出 |
| 真实外部服务和 VPS | 用户已在目标 VPS 验证 v0.1.0 的 Market dry-run 和 Telegram 连通性。v0.2.0 运行环境无法解析市场 API 域名，也无 Telegram 测试凭据。真实目录、Long Polling、通知按钮与 VPS systemd 服务验收待验证 |

### 已知限制

- 商品目录使用官方语言数据。官方目录暂缺某个商品的简体中文名称时，显示英文。Riven、玄骸等独立目录与订单模型不在通用商品查询范围。
- 默认简体中文交互。英文偏好影响目录名称排序和报价正文，菜单和管理提示仍保留中文。
- 历史统计以相同规则和相同市场条件下的挂牌快照为单位。已经改过的查询条件不会与当前条件的挂牌价合并。`/top` 每侧最多返回五条。历史值不反映成交情况。
- Telegram 回复和通知使用 API 重试。连接中断时送达结果可能不确定，偶尔可能看到重复消息。规则提交和 Update 消费位置在同一数据库事务内。
- 规则变更会取消旧计划及待发提醒。若 Telegram 已接收发送请求，服务无法撤回该次发送。跨 VPS 搭建多个相同 Bot 实例时，Telegram 409 提示竞争并触发退避，同一个 Bot 应只有一个轮询实例。
- 本次没有连接生产 VPS 或发布 Release。
