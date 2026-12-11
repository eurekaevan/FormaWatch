# FormaWatch v0.4.0 验证与性能报告

核验日期为 2026-12-08。开发机为 Fedora Linux 45 x86_64，Intel Core Ultra 9 185H，Go 1.27.4。部署验收使用 Debian 12 AMD64 和 ARM64 QEMU 来宾，PID 1 是 systemd 252，使用 SQLite CLI 3.40.1 检查夹具。两家 API 由来宾内 TLS 服务模拟。正式 v0.3.0 两个架构的归档与校验清单匹配：AMD64 SHA256 为 `d879f5c523ff11fd23a9f1c8c87729f34ac8b0b4d4033a05fbc83dd3695c4a34`，ARM64 为 `ee71017026e7fb2519d6fc65fe292f587132968c910ea5c457eaaf3de0206a4a`，二进制提交为 `652cff2a0954faf40da9ab7eb2f71ebb7c0a12b9`。

## 验证状态

| 门槛 | 验证方式 |
| --- | --- |
| Go 自动化与竞态 | `go mod verify`、`go mod tidy -diff`、`go vet -mod=readonly ./...`、`go test -mod=readonly -race -count=1 -timeout=3m ./...`、golangci-lint 通过 |
| 监控兼容与行情 | 保留 v0.3.0 回归，并核对交易/端点隔离、等价响应共享、缓存和时间戳去重、空响应、失败、乱序、滚动边界、智能分位数与重新武装、新高跨重启、事件事务和通知重试 |
| Telegram | 进程内测试覆盖三种规则创建、偏好和窗口、暂停/恢复/完成/重新激活、最高价确认重置、历史与深度、PNG/CSV multipart、迟到结果与单消息导航 |
| 发行包 | GoReleaser 2.20.0 配置校验及双架构无 CGO 构建。归档 smoke 核对 SHA256、架构、版本、归档路径、文件模式、脚本及 TOML。Linux AMD64 原生执行，ARM64 使用 QEMU 用户态执行 |
| systemd 升级与失败恢复 | 最终 AMD64 和 ARM64 候选均使用相应架构的正式 v0.3.0 归档，在 Debian QEMU 来宾通过 A–J，并核对维护门控期间没有 API 请求 |
| 公开 Warframe Market | 使用候选 AMD64 二进制和临时配置执行 `smart_low` 预演，Telegram 关闭。真实商品元数据和 `/v2/orders/item/rolling_guard` 成功，API 响应版本为 0.25.0，最后一次采集到 11 条合格卖单。单次采样没有产生价格事件 |
| 远端工作流及 VPS | 工作流通过 actionlint，六个 GitHub Action 固定提交经各上游版本标签核对。当前工作树未推送，远端 hosted CI、原生 ARM64 Runner、生产 VPS 和专用 Telegram Bot 尚未验收 |

## systemd A–J

| 用例 | 验收内容 |
| --- | --- |
| A | 真实 v0.3.0 → v0.4.0、Schema 4 → 5；核对阈值、新低纪录、暂停、完成、删除、历史、偏好、收藏、导航及已发和待发事件 |
| B | 错误校验和、架构、TOML 与凭据权限拒绝；旧 PID 保持运行 |
| C | 在停机后注入 DDL 冲突，确认迁移触发并恢复旧版本、Schema 和夹具 |
| D | Schema 5 和 `READY=1` 之后启动钩子失败，恢复旧版本和 Schema |
| E | 替换二进制后、Schema 5 已就绪但尚未提交时分别 SIGKILL；下一次预检检测到未完成事务，`recover` 恢复旧版本 |
| F | 只存在于 WAL 的已提交哨兵保存在新库和升级前备份，手动恢复后仍存在 |
| G | 自定义 SQLite 路径、TOML、凭据、文件模式及 drop-in 逐项比对 |
| H | 重复运行同版本入口，PID、备份及使用者条目保持稳定 |
| I | 两家模拟 API 返回故障；本地就绪后明确降级，响应恢复后状态恢复 |
| J | 显式确认手动回滚，回滚前另存 Schema 5 与新增哨兵，验证旧服务和 Schema 4 |
| 附加 | 停止且禁止开机启动的实例升级及手动回滚后均保持原状态 |
| 重启恢复 | 安装 v0.4.0 二进制、Schema 仍为 4 时中断安装器，再重启来宾。核对 boot ID 变化和 Schema 5 初始化后仍处于维护门控。执行 `recover` 后恢复到 active 的 v0.3.0、Schema 4，WAL 哨兵值 804 保留 |
| 手动回滚中断 | 用最终 AMD64 候选完成升级并写入 Schema 5 哨兵。手动回滚恢复 v0.3.0 和 Schema 4 后，在旧服务的 `ExecStartPost` 期间 SIGKILL，事务仍处于 `starting`。执行 `recover` 恢复 active 的 v0.4.0、Schema 5 及哨兵 1207，原备份指针继续可用。再次执行 `recover` 确认无活动事务，再次显式回滚恢复 v0.3.0 |

在**全新的隔离 systemd 虚拟机**安装 `curl`、`sqlite3`、`openssl`、`python3`、`util-linux`，将真实 v0.3.0 和本次 GoReleaser 的两个候选归档及校验文件复制进去，然后运行：

```bash
printf '%s\n' formawatch-systemd-acceptance | sudo tee /etc/formawatch-disposable-test >/dev/null
sudo bash tests/deploy/systemd-upgrade.sh \
  baseline/formawatch_0.3.0_linux_amd64.tar.gz baseline/checksums.txt \
  candidate/formawatch_0.4.0_linux_amd64.tar.gz candidate/checksums.txt \
  candidate/formawatch_0.4.0_linux_arm64.tar.gz
```

在 ARM64 来宾使用 ARM64 基线与候选归档，第五个参数改用 AMD64 候选归档来验证架构拒绝。脚本会在来宾安装系统服务和写入测试 TLS 配置，并校验一次性环境标志。如果测试失败，检查来宾日志及 `/var/backups/formawatch` 中的相关事务。

## 性能观测

| 观测 | 数据 |
| --- | --- |
| 90 天单序列历史 | 每分钟一次，共 129,600 条有效价格，半小时桶等权统计，20 次。平均 68.38 ms/次，约 1.19 MB Go 分配/次。数据库逻辑页 17,702,912 字节，批量写入后测到 WAL 17,819,032 字节 |
| 90 天 PNG | 买卖各 4,320 点和 36 个事件，20 张。AMD64 平均 11.22 ms/张；QEMU 用户态 ARM64 平均 128.61 ms/张。两者约 5.55 MB Go 分配/张 |
| 订单 API 请求 | 本地缓存开启、两轮立即检查，元数据预装；1、10、100 条规则分别共享 1、2、5 种查询，实际订单请求分别为 1、2、5 次 |
| AMD64 来宾守护进程及停机 | 一条活跃规则为 21,616 KiB RSS，约 3.04 秒内耗用单核的 3.62%。数据库 167,936 字节，WAL 144,232 字节。活动实例升级总耗时 26.301 秒，systemd 记录停止至就绪 9.339 秒 |
| ARM64 来宾守护进程及停机 | 一条活跃规则为 23,628 KiB RSS，约 3.08 秒内耗用单核的 5.20%。数据库 167,936 字节，WAL 144,232 字节。活动实例升级总耗时 29.329 秒，systemd 记录停止至就绪 11.972 秒 |

这些数据来自合成工作负载和隔离来宾，实际 VPS 的 IO、延迟与观察增长会受规则、端点、轮询间隔及 SQLite checkpoint 影响。重跑查询和图表采样：

```bash
go test -run '^$' -bench 'Benchmark(ReadSeries90Days|Render90Days)$' -benchmem -benchtime=20x ./internal/storage ./internal/chart
go test ./internal/monitor -run TestSchedulerSharesRequestsAndDoesNotStoreFailedSamples -count=1 -v
```

## 验收边界

- 来源和每笔交易件数无法可靠恢复的旧样本仍归入原历史。新统计与图表从可比样本开始累积。
- ACK 丢失或提交后手动回滚时，Telegram 已经收到的消息可能保留或重试。手动回滚先保存当前数据，旧 Schema 是否能合并升级后的变动需另行评估。
- 本地归档从当前工作树构建，版本字符串中的提交为底层检出基线。候选未打正式标签。这里的 systemd 验收为隔离环境结果，未发送真实 Telegram 消息或操作生产 VPS。验收后更新的本报告和运行日志保存在工作区，候选归档保留测试时的原始字节。

## 新增实现与测试索引

| 路径 | 作用 |
| --- | --- |
| `internal/app/readiness.go` | 系统服务就绪通知、升级维护门控和运行状态报告 |
| `internal/storage/deployment.go` | 只读诊断、Schema 查询及一致性 SQLite 备份 |
| `internal/storage/migrations/005_market_intelligence.sql` | 新样本、持久策略状态和统一价格事件，保留 001–004 |
| `internal/domain/analytics.go` | 定义可比序列、最优挂牌、价格点及分布统计 |
| `internal/domain/strategy.go` | 定义统计策略参数、触发规则及解释性提醒 |
| `internal/storage/analytics.go` | 索引时间范围查询、半小时代表价和原始分页导出 |
| `internal/storage/strategy.go` | 将规则消重、基准、事件与通知在同一事务中写入 |
| `internal/bot/intelligence.go` | 商品中心智能设置、确认及规则状态文字 |
| `internal/bot/analysis.go` | 行情交互、覆盖统计、趋势和异步附件 |
| `internal/bot/depth.go` | 按交易单位计算可见档位、玩家和库存 |
| `internal/chart/chart.go` | 本地 PNG、采样断点、滚动区间及确认事件 |
| `internal/telegram/media.go` | 与现有 Telegram 传输共用限制及响应解析的附件请求 |
| `licenses/golang.org-x-image.txt` | 随归档提供字型组件依赖的再分发许可 |
| `internal/chart/chart_test.go` | PNG 内容、缺口和参考负载 |
| `internal/monitor/engine_test.go` | 真实调度入口的订单请求规模与失败无样本 |
| `internal/storage/strategy_test.go` | 状态、时间窗口、事务、导出分页及历史查询负载 |
| `tests/deploy/release-smoke.sh` | 归档文件、校验和、可执行权限及二进制检验 |
| `tests/deploy/systemd-upgrade.sh` | 在隔离虚拟机执行安装、故障注入和升级验收 |
| `tests/deploy/schema4-fixture.sql` | 建立 v0.3.0 原生 Schema 4 保留验证数据 |
| `tests/deploy/providers.py` | 本机 TLS 故障模拟和维护期间的请求计数 |
| `docs/market-intelligence.md` | 记录统计定义、可配置政策及 Telegram 口径 |
| `docs/recovery.md` | 记录备份内容、回滚、恢复及数据保留约束 |

新模型包括 `BestListing`、`PricePoint`、`Distribution` 和 `SignalPolicy`，分别承载最优挂牌、独立观察点、统计分布及监控配置。存储返回 `PriceSample`、`SeriesHistory` 和 `StrategyState`，为分页导出、历史查询和重启后的持久基准服务。包内 `seriesReader` 让相同的统计查询可在普通读取及监控事务中调用。图表的 `Series` 承载买卖价格及事件标记。

## v0.5.0 实时监控验证

2026-12-09 使用公开服务进行独立只读探测。PC 跨平台订阅完成 `wfm` 握手和匿名命令确认，收到一条包含商品 ID、用户平台、跨平台字段和在线状态的有效新单。Switch 非跨平台订阅也完成握手及匿名命令确认，25 秒观察窗口内没有新单。两次探测均未提供账户凭据。 [官方订阅契约](https://docs.warframe.market/docs/websockets/subscriptions/)

### 可复现本地测量

Linux AMD64、Intel Core Ultra 9 185H、Go 1.27.4。延迟样本来自本地 WebSocket、SQLite 及模拟 REST，无生产账号或真实 Telegram 投递。夹具运行五种策略，周期为 3 秒。事件合并窗口缩为 20 ms，并保留共享 REST 预算。P95 使用 20 次独立运行的最近秩。

| 测量 | 结果 |
|---|---:|
| 候选接收至调度 P95 | 1.024 秒 |
| 候选接收至 REST 确认 P95 | 1.025 秒 |
| REST 确认至事务中通知入队完成 P95 | 2.08 毫秒 |
| 1、10、100 条活跃规则的无关事件索引过滤 | 约 21–33 ns/op，0 B/op |
| 每轮受控重复/合并结果 | 1 个重复事件、1 次合并、2 次 REST 提前确认 |

端到端夹具验证两批候选。第一批订单已消失，保留 60 p 纪录。第二批的卖单和买单同组确认，各使用 REST 返回价格，低价、阈值和新高共排队 3 条提醒。后续轮询无重复提醒。饱和用例验证容量为 2 时丢弃额外 200 个查询组，并按优先级和子预算只启动一个确认。无关事件数字测量解码后的索引查找，完整事件吞吐、空闲 RSS、长期 SQLite 增长、真实 Telegram 送达延迟及公开服务尾延迟未测量。

```bash
go test ./internal/scheduler -run TestHybridConfirmationAndPeriodicIsolation -count=20 -v
go test ./internal/scheduler -run '^$' -bench BenchmarkRealtimeUnrelatedEvents -benchmem -count=3 -benchtime=250ms
go test -mod=readonly -race -count=1 -timeout=3m ./...
```

### 发行验收矩阵

`tests/deploy/baselines.tsv` 固定 v0.4.0 与 v0.3.0 的提交、资产、Schema 和 SHA256。CI 用同一批归档验证 AMD64 和 ARM64，并在真实 systemd VM 运行升级、备份回退和中断恢复。首次安装和重复安装运行独立用例。维护门控及 HTTP 503 使用 VM 内本地 TLS 提供方，不接触生产市场或 Telegram。 [升级指南](upgrade.md)

## v0.5.5 交互、稳定性与部署加固验证

核验日期为 2026-12-09，环境为 Linux x86_64、Go 1.27.4。

| 项目 | 验证方式与结果 |
|---|---|
| 静态检查与构建 | `go vet ./...`、`go build ./...` 全部通过；`./cmd/formawatch version` 输出 `0.5.5` |
| 全量竞态测试 | `go test -race -count=1 ./...` 全部 12 个测试包通过 |
| Telegram 交互回归 | 新增回归用例覆盖：通知按钮触发底部新消息与 Toast、智能监控通知按钮与商品页报价过滤、偏好设置 `switch`/`离线` 自动联动、`/history <slug> 7d` 路由至 `price_samples`、4096 UTF-16 截断、坏 `bot_replies` 毒丸自动丢弃、以及 `answerCallbackQuery` 400 不降级健康状态与 `Retry-After` 1 小时上限 |
| 引擎、实时与存储回归 | 新增回归用例覆盖：第三方极端异常挂单单条跳过、智能规则不被缓存巡检饿死、实时合并续期 `CandidateTTL`、队列满优先淘汰 `Reconciliation`、`NewHigh` 兼容 `perTrade=0`、更换目标清理孤儿通知、`Prune` 清理过期 `low_price_events`、`Signal` 参数修改重置 `strategy_state`、`RealtimeProfile` 兼容 `>= 1e6` 浮点基准 |
| 部署脚本检查 | `bash -n deploy/install.sh` 通过；实测验证便携 `major:minor` 设备号解析、FD 8/9 关闭语法以及 `install_first` 拒绝相对 `database.path` |
| 未覆盖边界 | 本次本地验证未在真实 root + systemd 虚拟机执行 `deploy/install.sh` 端到端安装/升级/回滚，亦未对接真实外部 API/Telegram 端点（交由 CI 虚拟机矩阵与发布流程验收） |

## v0.6.0 · Advanced Market Analytics & Trading Intelligence

### 基线与本地验证

2026-12-09 核对工作树。`main` 与正式 `v0.5.5` 标签都指向 `1c4060c17bd8bf97ba2149a8855df46f444f8583`，Schema 6。下载正式 Release 两个架构的归档，校验发行清单以及每个归档。本次在 `tests/deploy/baselines.tsv` 固定这三个 SHA256。Schema 1–6 迁移保持发布版本，v0.6.0 追加 Schema 7。 [v0.5.5 正式发行](https://github.com/eurekaevan/FormaWatch/releases/tag/v0.5.5)

| 门槛 | 开发工作树实测结果 |
| --- | --- |
| 依赖及静态检查 | `go mod verify`、`go vet -mod=readonly ./...`、golangci-lint、`actionlint`、`goreleaser check`、部署脚本 Bash 语法、`git diff --check` 通过 |
| 单元、集成与竞态 | `go test -mod=readonly -race -count=1 -timeout=3m ./...` 通过 |
| 可比序列和评分 | 配置及采集来源隔离、交易包装、缓存和事件采样排除、缺失一侧和负价差、覆盖及缺口、过期、部分评分、双侧方向和结果确定性 |
| 挂牌回放 | 五策略、严格排除当前点、暖机、乱序/重复时间、冷却/迟滞、区间扩大后的信号一致、右端观察不足、取消/超时、数据与参数上限。Telegram 参数选择在确认前不改规则、不入价格预警队列 |
| 账本 | 标准 20/15 p 购入、32/18 p 出售例子，FIFO 部分出售的数量与成本守恒，补录、修订、撤销、未知成本、异用户隔离、库存不足、并发幂等、原子完成、事件关联、重启、清理和 CSV 防公式注入 |
| 筛选与简报 | 用户商品池隔离、最低分过滤、缺样显示未知、本地筛选网络计数为零、空闲刷新共享按次限流、取消、同周期去重、时区日期和 DST 重复时钟、关闭状态、价格队列优先、发送失败与重启不确定状态 |

### 本地性能

Fedora Linux AMD64，Intel Core Ultra 9 185H，Go 1.27.4。命令 `go test -mod=readonly -run '^$' -bench 'Benchmark(Replay90Days|LedgerReadAndRebuild|ReadSeries90Days|LocalScreener|RealtimeUnrelatedEvents)' -benchmem -benchtime=350ms -p 1 ./internal/domain ./internal/storage ./internal/bot ./internal/scheduler`。回放基准输入有 90 天评估与 30 天预热。筛选使用每个变体 170 个周期样本与一个持久化确认价。数据按测试确定性生成，数值只描述本机该次运行。整个命令含构建及夹具约 14.33 秒墙钟、18.08 秒用户态 CPU、2.05 秒内核态 CPU，`time` 报告的进程峰值 RSS 为 231,388 KiB。

| 负载 | 每次耗时 | Go 分配 |
| --- | ---: | ---: |
| 90 天回放，4 组 Smart Low，7 天滚动窗 | 428 ms | 2.73 MB |
| 90 天回放，4 组 Smart Low，30 天滚动窗 | 1.39 s | 2.79 MB |
| 90 天现有 SQLite 序列读取 | 193 ms | 1.19 MB |
| 账本查询和明细重建，10 / 100 / 1,000 条 | 0.228 / 1.34 / 11.4 ms | 31.4 / 273 / 2,793 KB |
| 本地筛选，10 / 100 个变体 | 14.8 / 153.5 ms | 0.498 / 4.94 MB |
| 1 / 10 / 100 条规则时无关实时事件过滤 | 64.9 / 56.5 / 72.2 ns | 0 B |

现有 90 天读取夹具在测量时约 18.6 MB 主文件与 18.8 MB WAL。基准未对长期运行规模、生产 VPS 资源、外部限流响应或并发下通知延迟作数量承诺。真实 systemd 故障与恢复验证独立于上表。

### 新增文件与数据类型

| 文件 | 用途 |
| --- | --- |
| `internal/domain/opportunity.go` | `QualityGrade`、`DataQuality` 记录历史覆盖与来源，`PriceLevel`、`DepthSide`、`MarketDepth` 共享可见盘口计算，`ScoreComponent`、`Opportunity` 保留权重、分项及评分有效性。 |
| `internal/domain/replay.go` | `ReplayOptions` 保存可复现参数，`ReplaySignal` 记录带基准的触发与后续挂牌观察，`ReplayResult` 保存单参数组合的指标。 |
| `internal/domain/ledger.go` | `PositionItem` 隔离实际库存标的，`TradeKind`、`Trade` 表达确认及更正，`Allocation`、`Realization`、`Position`、`Ledger` 保留可重建的 FIFO 成本分配、收益与持仓。 |
| `internal/storage/ledger.go` | `TradeChange` 在同一 SQLite 事务处理交易和可选的规则完成。 |
| `internal/storage/digest.go` | `DigestPreference` 表达用户时区、商品池与发送修订，存储方法按周期去重并持久化实际投递。 |
| `internal/storage/migrations/007_trading_intelligence.sql` | 追加账本、修订、简报与来源关联，迁移已有收藏表并保留已有记录。 |
| `internal/bot/advanced_analysis.go` | 商品评分、监控回放、参数确认、回放图表和 CSV 的 Telegram 页面。 |
| `internal/bot/ledger.go` | 成交确认、更正、持仓和账本导出页面，`positionValue` 独立承载两侧参考报价。 |
| `internal/bot/screener.go` | `screenFilter` 保存筛选条件，`screenRow` 携带报价分数与变化，用于用户商品池和本地筛选。 |
| `internal/bot/digest.go` | 根据当地日历生成手动或定期简报，定期任务只读取所选本地范围。 |
| `internal/domain/advanced_test.go` | 验证评分、前视隔离、FIFO 守恒及回放基准。 |
| `internal/storage/trading_test.go` | 验证存储隔离、事务、更正与简报状态，并测量账本重建。 |
| `tests/deploy/schema6-fixture.sql` | 给正式 v0.5.5 建立含实时、策略和采样来源状态的升级夹具。 |
| `docs/analytics.md`、`docs/trading.md` | 分别定义评分、回放、筛选口径，以及可核对的成本与恢复语义。 |

原文件中增加 `ReferenceQuote` 表达最新成功响应及空价，`CallbackBinding` 将预警来源绑定到原修订，`runningQuote` 保存用户任务的当前取消句柄，`idleRequest` 标记共享市场客户端的空闲预算请求。`waitObserved` 仅用于测试确定地观察已合并请求。FIFO 内部批次与持仓计算结构均由账本原始记录重建。没有新增外部依赖或公共接口层。

### 发行归档与 systemd 验证

最终本地候选构建时间为 `2026-12-09T12:15:15Z`。归档的 `worktree-` 构建标识引用本地源码清单，SHA256 为 `e98b6570dda944b696c48304db106b4501965ffc02d488089aceacc90fab0700`。`checksums.txt` SHA256 为 `bb382e4fd405648993a831d89bb8c2ecf2b45fdd353df88af833361caca5713f`。归档保存在 `dist/v0.6.0/`，实测日志和源码清单保存在 `dist/v0.6.0-evidence/`。验证报告在归档构建后补齐。

| 归档 | SHA256 |
| --- | --- |
| `formawatch_0.6.0_linux_amd64.tar.gz` | `57ed95be4f3044b970a03ded847f693321e36d53e7de52346121bda1a85de8bd` |
| `formawatch_0.6.0_linux_arm64.tar.gz` | `605426502fdc761634f45168dbe3aa80cd85dce4207bf463a5e483349587c429` |

部署来宾运行 Debian 12 systemd 252，AMD64 和 ARM64 均由 QEMU 执行。Market REST、WebSocket 与 Telegram 使用来宾内的受控 TLS 服务。较早一次临时来宾中的跨版本、回滚及简报结果用于排查，下面的发布验收只记录最终归档的结果。

同一批归档通过双架构的 SHA256、包内容、ELF 架构、静态链接、版本及配置检查，两侧均在对应架构的 Linux 进程中运行候选程序。开发工作树通过全量竞态测试。 [AMD64 归档日志](../dist/v0.6.0-evidence/amd64-release-smoke.log) · [ARM64 归档日志](../dist/v0.6.0-evidence/arm64-release-smoke.log) · [竞态测试日志](../dist/v0.6.0-evidence/go-race.log)

AMD64 全新安装和重复安装通过。测试同时核对了简报默认关闭、维护门控持有时服务可报告本地 READY、简报在门控解除后投递一次，以及服务重启时同周期保持一份投递。 [全新安装日志](../dist/v0.6.0-evidence/amd64-fresh.log)

v0.5.5 的两条正式基线都在正常升级中验证了未 checkpoint 的 WAL，并检查了旧数据库、凭据、用户偏好、收藏和规则状态。两侧均通过受控 Telegram 确认一个 2 件、41 p 的实际交易，重复提交只保留一笔，手动回滚后从独立的 Schema 7 快照读回该笔交易且 `integrity_check` 为 `ok`。恢复的旧安装保持 Schema 6。

并行 QEMU 运行的单活跃规则夹具中，AMD64 的升级总耗时 45.1 秒、停机至就绪 14.6 秒，读取到 19,820 KiB RSS。ARM64 的升级总耗时 50.3 秒、停机至就绪 20.3 秒，读取到 20,416 KiB RSS。两侧数据库主文件为 212,992 字节，测量时 WAL 为 181,312 字节。该测量覆盖本地 systemd 就绪及受控数据路径。

| 真实 systemd 场景 | 最终候选结果 |
| --- | --- |
| v0.5.5 AMD64 → v0.6.0 | A–J 通过，含真实交易确认、手动回滚及新版账本快照。 [日志](../dist/v0.6.0-evidence/amd64-v055.log) |
| v0.5.5 ARM64 → v0.6.0 | A–J 通过，含真实交易确认、手动回滚及新版账本快照。 [日志](../dist/v0.6.0-evidence/arm64-v055.log) |
| v0.4.0 AMD64 → v0.6.0 | A–J 通过。 [日志](../dist/v0.6.0-evidence/amd64-v040.log) |
| v0.4.0 ARM64 → v0.6.0 | A–J 通过。 [日志](../dist/v0.6.0-evidence/arm64-v040.log) |
| v0.3.0 AMD64 → v0.6.0 | A–J 通过，覆盖 Schema 4–7 连续迁移。 [日志](../dist/v0.6.0-evidence/amd64-v030.log) |
| v0.6.0 AMD64 全新安装和重复安装 | 通过，默认关闭简报、维护门控和简报重启去重验证通过。 [日志](../dist/v0.6.0-evidence/amd64-fresh.log) |

A–J 同时覆盖预检保护、迁移和 READY 后失败自动回滚、两处 SIGKILL 恢复、市场及 Telegram 降级、WebSocket 不可用时继续 REST 采样、同版本重装不替换进程，以及保留原有停用和停止状态。

ARM64 Go 测试的 10 个套件在并行来宾运行中通过。WebSocket 套件的 `TestUnsafeHandshakes/untrusted_TLS_certificate` 首轮先触发连接超时。其他来宾退出后，在独立 ARM64 来宾用相同测试二进制重跑整个 WebSocket 套件，通过了证书分类和其余用例。两次运行都保留日志。 [ARM64 首轮日志](../dist/v0.6.0-evidence/arm64-go-tests.log) · [WebSocket 隔离复测](../dist/v0.6.0-evidence/arm64-ws-retry.log)

正式发布、托管 GitHub Actions、真实 Telegram Bot、线上 Warframe Market 和生产 VPS 验收仍未执行。这里的 Linux ARM64 执行环境为 QEMU 来宾，未测量物理 ARM64 VPS 的资源或网络性能。

## v0.7.0 · Performance, Scalability & Observability

基线为正式 v0.6.0，提交 `7ede1752c570802fcc8e3ca14dc6c38c4502ff7e`，Schema 7。正式清单及 AMD64、ARM64 归档分别下载并核对 SHA256，三个摘要固定在 `tests/deploy/baselines.tsv`。候选继续使用 Schema 7。 [正式发行](https://github.com/eurekaevan/FormaWatch/releases/tag/v0.6.0)

### 性能与数据语义

Fedora Linux 7.3.8、AMD64、Intel Core Ultra 9 185H，Go 1.27.4，固定到一个逻辑 CPU，`GOMAXPROCS=1`。下表是五次 500 ms Go 基准的中位数。SQLite 3.53.4，WAL、`synchronous=2`、自动 checkpoint 1,000 页，应用仍采用 5 秒 busy timeout 及单 Writer。历史压力样本为 129,600 条。回放完整样本为 5,760 个半小时观测；额外夹具保留空价和连续缺口。

| 负载 | v0.6.0 | v0.7.0 候选 |
| --- | ---: | ---: |
| 90 天回放、7 天窗口、4 个参数 | 141.825 ms | 1.874 ms |
| 90 天回放、30 天窗口、4 个参数 | 475.624 ms | 1.668 ms |
| 含缺口回放、30 天窗口、12 个参数 | 923.515 ms | 4.889 ms |
| 90 天完整历史查询并计算分布 | 65.685 ms | 76.021 ms |
| 90 天历史读取期间的示例写入 | 50.716 ms | 0.104 ms |
| 1,000 笔交易读取与完整 FIFO 重建 | 3.666 ms | 3.639 ms |
| 10,000 笔交易读取与完整 FIFO 重建 | 43.131 ms | 42.924 ms |
| 100 变体本地筛选 | 51.463 ms | 79.311 ms |

7 天及 30 天主要回放目标分别下降 98.7% 和 99.6%。30 天、4 参数的分配量从约 2.79 MB/op 降至 1.01 MB/op。冻结参考测试覆盖全部五种策略，对信号、基准、抑制、冷却和后续挂牌数据进行精确比较。

同一回放负载的 CPU Profile 中，基线的滚动 `float64` 排序累计占采样 CPU 时间的 94.67%。候选的坐标压缩整数排序占 5.88%，数据覆盖判断累计占 26.27%。Allocation Profile 指向基线的 `replayOne` 和候选的回放、样本复制及窗口构造。两次剖析的迭代数不同，分配量对照采用上文的每次运行值。两份进程退出时的 `inuse_space` 采样均为空，运行中的堆使用量来自下文的受限负载采样。 [基线 CPU](../dist/v0.7.0-evidence/baseline/cpu-top.txt) · [候选 CPU](../dist/v0.7.0-evidence/candidate/cpu-top.txt) · [基线分配](../dist/v0.7.0-evidence/baseline/alloc-top.txt) · [候选分配](../dist/v0.7.0-evidence/candidate/alloc-top.txt)

长读期间写连接平均排队时间从 50.635 ms 降到基准可测的 0 ms。单独历史查询仍低于 100 ms，首次配对结果存在变慢，保留在表中。完整账本基准仍扫描所有交易。历史页面现在只读取请求页的完整记录，单标的持仓使用原索引读取单标的。100 变体筛选低于 100 ms，配对样本耗时增加，分配量从 4.92 MB/op 降至 4.05 MB/op，每次分配次数从约 102,459 降至 77,824。筛选复用评分参考窗完成 24 小时变化计算。

SQLite 计划中，90 天历史仍经 `(series,collected_at)` 主键按范围读取，原分桶与时间排序使用临时 B-tree。账本页先从覆盖索引 `trades_history` 选出页内主键，再按整数主键查询和排序页内记录。单标的复用 `trades_position`。保留清理先用时间索引选出至多 1,000 条键，再用主键删除。没有新增索引、聚合表或派生账本状态，基准数据库大小与 WAL 大小保持约 18.64 MB 和 18.77 MB。

### 历史分桶实验

单逻辑 CPU 上对现有 90 天历史查询及分布统计进行 5 秒剖析。SQLite 虚拟机累计占 92.5% 的 CPU 采样，临时排序相关调用出现在热路径。分配剖析中的累计分配量主要来自 `readSeries` 本身及 SQLite 行读取。 [CPU 剖析](../dist/v0.7.0-evidence/history-query-cpu-top.txt) · [分配剖析](../dist/v0.7.0-evidence/history-query-alloc-top.txt)

用带空报价及采样间断的对齐 UTC 90 天范围，对照顺序扫描及预建半小时桶。每个方案测量五次，每项 250 ms。两个原型在这组用例中返回与现有查询相同的样本计数、价格及时间。顺序扫描使用原表主键范围，预建桶使用 `(series,bucket)` 主键后回查原始价格，两个实验读取计划均省去临时排序。

| 90 天夹具 | 现有查询 | 顺序读取原样本 | 预建桶 |
| --- | ---: | ---: | ---: |
| 密集，129,600 条观察 | 56.55 ms | 37.08 ms | 8.30 ms |
| 稀疏，4,320 条观察 | 9.77 ms | 1.31 ms | 6.45 ms |

顺序扫描将密集用例的分配量从约 0.82 MB/op 增至 1.33 MB/op，稀疏用例降至约 0.33 MB/op。单独的写入实验为 12 条序列各预置 90 天原始样本，每轮执行 4,000 次持久化事务。按来源增量维护分桶后，提交中位数从 21.57 µs 增至 43.11 µs，初始库空间从 11,440,128 增至 16,343,040 字节。迟到观察和空报价在增量结果与完整重建之间逐行一致。两种方案的末次 WAL 文件均为 4,136,512 字节。 [读取实验](../dist/v0.7.0-evidence/history-bucket-experiment.log) · [写入实验](../dist/v0.7.0-evidence/history-bucket-writes.log) · [实验夹具](../dist/v0.7.0-evidence/history-bucket-experiment.go.txt)

候选保留基于原始采样的查询和 Schema 7。现有 90 天查询达到 100 ms 目标，持久化聚合会使本次实验的核心写入耗时约翻倍，还需处理任意范围边界、来源策略和保留清理。顺序扫描的优劣取决于采样密度，实验结果计入后续优化依据。

### 可靠性和发布状态

在 1 CPU、512 MiB 及 0 Swap 的 systemd cgroup 中完成一次 80 秒混合负载。实际执行 6 轮计算、13 次实时确认、19 次本地 Telegram 更新和 19 条通知投递。结束时 Outbox 无待发、无确认失败，cgroup 无 OOM。采样峰值 RSS 45.95 MiB，cgroup 内存峰值 48.37 MiB。末次采样的堆分配 10.10 MiB，24 个 Goroutine，15 个文件描述符，SQLite 主文件约 11.64 MiB，WAL 约 3.96 MiB。实时确认 P95 3.51 s（13 样本），在默认合并、最短确认间隔及预算下超过 3 s 目标。本地菜单处理 P95 50.14 ms（19 样本），未计公网传输。测试同时包含程序内模拟提供方。

SQLite 快照并发、查询排队取消、被动 checkpoint、锁解除后投递恢复、使用 SQLite 页限额注入的 `SQLITE_FULL`、保留批次、任务队列饱和和 Panic 恢复均有本地回归。页限额用例覆盖写事务回滚。后文的独立来宾测试覆盖真实 ENOSPC 下的备份失败和恢复。

24 小时测试按用户指示停止。此前长跑的最后一条采样为 39 分 35 秒，宿主机重启后原单元已退出，未生成长跑合格报告。72 小时测试未启动。长期资源趋势、物理 VPS 与线上供应方验收仍未验证。正式发布门禁保留，未执行正式发布或推送。 [性能运行说明](performance.md)

### 运维诊断回归

通过模拟 Telegram API 执行 `/status` 和四个二级页面。同一条消息完成八次编辑。主页面显示最近成功响应的实际时间、随后发生的 Market HTTP 403、Telegram 降级及待发提醒。二级页面显示容量超额、缓存命中率、小样本延迟、SQLite 清理与 checkpoint、异常计数和分析队列。查看页面没有发起额外的市场请求。越权用户和旧消息按钮不能打开诊断，从分析页取消任务只影响当前会话。 [诊断竞态日志](../dist/v0.7.0-evidence/operational-diagnostics-race.log)

从校验过的 AMD64 归档直接提取二进制，在隔离目录对自定义路径的 Schema 7 数据库运行 `diagnostics`。近期快照输出 `recent`，超龄、未来时间和旧版本快照输出 `stale`，共享权限的快照输出 `unreadable`。首轮复制出的数据库夹具权限过宽，命令退出并拒绝读取。改为 0600 后，JSON 与文本输出均通过，数据库、配置和诊断文件内容摘要不变。回归测试另外覆盖持有应用 Writer Lock、符号链接和尾随 JSON 的情况。 [归档 JSON 输出](../dist/v0.7.0-evidence/packaged-diagnostics-snapshot.json) · [归档文本输出](../dist/v0.7.0-evidence/packaged-diagnostics-snapshot.txt)

Telegram 任务页显示任务类型及运行或排队时长。隔离测试覆盖实际 worker 开始、完成、队列饱和及状态页导航。诊断回归使用本地端点与受控状态快照。 [任务生命周期竞态日志](../dist/v0.7.0-evidence/analysis-job-list-race.log)

### 变更清单

- `internal/domain/replay.go` 的窗口标识和分位数状态用于复用同次回放的精确统计。最低价使用单调队列，Smart Low 使用坐标压缩后的秩计数结构。新增参考测试文件保存 v0.6.0 的原始算法。
- `internal/storage/diagnostics.go` 的 `Checkpoint` 和 `Diagnostics` 提供 SQLite 文件、连接及维护指标。SQLite 继续使用现有 Schema 7 与原始交易权威记录。未修改迁移 001–007。
- `internal/metrics/` 固定类型承载延迟、计数、队列、运行时和调度快照，使用进程内的固定数量的直方图桶。它不增加外部服务或依赖。
- `internal/app/diagnostics.go` 的运行时快照和升级状态类型支持原子本地状态文件及只读诊断命令。新增测试核对权限、路径和只读行为。
- `internal/app/soak_test.go` 提供独立受限系统测试，`tests/perf/` 提供基线提取、基准、源码指纹、systemd 长跑及发布门禁校验。
- `tests/deploy/schema7-fixture.sql` 提供 90 天、12 条历史序列、100 条规则、10,000 笔交易、修订及简报数据。升级脚本同时核对真实通知和 FIFO 成本汇总。
- `docs/performance.md`、`docs/diagnostics.md` 与 `docs/database.md` 记录执行方法、指标口径和维护操作。

当前混合负载测试在同一测试进程运行环回 WebSocket，REST 和 Telegram 使用受控传输。高负载计算覆盖数据读取、回放、图表、评分及账本，Telegram 的分析 worker 调度和取消由独立回归验证。原始发布配置、业务数据库和真实生产 VPS 未用于性能及故障注入。

受限单元的两个 80 秒样本分别执行正常监控与监控加分析。测试使用相同数据规模、请求预算和 systemd 限制，运行时段的宿主负载有所不同。延迟值是有限样本的直方图上界。

| 指标 | 正常监控 | 监控和分析 |
| --- | ---: | ---: |
| 周期调度等待 P95，8 样本 | 1.05 ms | 0.90 ms |
| 实时确认 P95，13 样本 | 3.507 s | 3.505 s |
| 价格写入 P95，53 样本 | 16.36 ms | 14.16 ms |
| 入队后至发送 P95，19 样本 | 3.049 s | 3.052 s |
| 本地 Telegram Update P95，19 样本 | 18.19 ms | 50.14 ms |
| 采样峰值 RSS | 27.49 MiB | 45.95 MiB |
| 末次堆分配 | 1.14 MiB | 10.10 MiB |
| 末次 Goroutine / FD | 23 / 15 | 24 / 15 |
| 约 75 秒测量窗口的进程 CPU | 0.473 s | 0.954 s |

两组均送出 19 条通知，结束时没有待发。SQLite 主文件均为 12,210,176 字节，WAL 均为 4,157,112 字节。核心采样、写入和通知延迟在这个短样本中无明显退化，交互延迟增加，仍低于 300 ms 本地处理目标。样本量和时长尚不足以证明长期稳定性。

额外对照测试在 10,000 笔交易中读取第 601 页，连续三次的中位数从 104.71 ms 降至 2.27 ms。每次分配量从约 20.96 MB 降至 21.54 KB。完整账本汇总或同一标的的历史更正仍需重读相应的原始记录，账本继续完整保留。

在独立 Debian 12 来宾挂载 8 MiB 的局部文件系统，候选 `db-backup` 真正遇到空间耗尽，返回 SQLITE_FULL 并移除不完整备份。切回可用磁盘后备份成功，完整性检查和交易记录摘要吻合。另一个回归在 Telegram 已收到发送后注入 SQLite 写锁，候选只重试持久化投递状态，同一个 Telegram 发送请求只执行一次。

### 通知积压与连接故障

模拟端点连续拒绝两轮通知发送，共返回 12 次 HTTP 503。6 条新低价通知通过真实监控写入 SQLite 的持久化队列，超过普通通知重试额度后仍保持待发送。关闭并重开数据库后，未到期的通知继续退避。到期后 Telegram 夹具对每个价格恰好接受一次发送，队列清空，进程重启后的指标记录 6 次重试及成功。调度计时使用 Go 测试的虚拟时钟，SQLite 与通知派发使用实际实现。普通运行及连续十次竞态测试通过。 [恢复日志](../dist/v0.7.0-evidence/telegram-outage-recovery.log) · [竞态日志](../dist/v0.7.0-evidence/telegram-outage-race.log)

Market REST 使用环回 TCP 分别注入响应体截断及响应停滞。两种故障均在初次请求加一次重试后返回网络错误，未产出伪造行情。服务端确认两次停滞请求均因超时关闭。同一客户端随后获取有效报价，健康错误清除。五次竞态复测通过。首轮测试夹具传入了空 HTTP 客户端，导致测试崩溃，修正夹具后复测。全量 Go 测试、vet 与 lint 通过。 [传输故障日志](../dist/v0.7.0-evidence/market-transport-fault-race.log) · [首轮夹具错误](../dist/v0.7.0-evidence/market-transport-fixture-init.log) · [全量回归日志](../dist/v0.7.0-evidence/fault-go-test.log)

DNS 回归在 HTTP 拨号处注入两次解析超时。客户端返回 DNS 网络错误，未生成行情，环回服务也未收到请求。故障解除后，同一客户端获得有效报价并清除错误状态。此用例覆盖客户端对解析错误的处理，不依赖系统 DNS 或公开端点。Market 测试包通过竞态检测。 [DNS 竞态日志](../dist/v0.7.0-evidence/market-dns-fault-race.log)

### 中断后的数据恢复

长跑中断前的最后一次采样记录了 159 轮分析、384 次实时确认和 253 条通知投递，待发队列为零。该时间段的采样峰值 RSS 为 56.32 MiB，文件描述符峰值为 15。这些是未完成测试的采样结果。

在宿主机重启后，使用最终 AMD64 归档的 `db-check` 和 `db-backup` 检查市场数据与账本。恢复演练使用原始数据库和 WAL 的独立副本，未重启长跑。恢复前后 Schema 均为 7，完整性检查通过。10,039 笔交易、39 条交易修订、253 条通知、43 条价格事件和 43,898 条价格样本的有序内容摘要逐表一致。

### 追加对照

固定同一逻辑 CPU 和 `GOMAXPROCS=1`，交替执行两个版本，每个版本重复五次。90 天历史查询的中位数为 76.06 → 78.11 ms。100 变体筛选的中位数为 56.68 → 40.01 ms，下降 29.4%。首次配对的筛选耗时较高，原始结果保留。 [原始基准 JSON](../dist/v0.7.0-evidence/benchmark-results.json) · [交替复测](../dist/v0.7.0-evidence/matched-history-screener-rerun.log) · [SQLite 查询计划](../dist/v0.7.0-evidence/sqlite-plans.txt)

补充基准固定在同机的逻辑 CPU 5，`GOMAXPROCS=1`，两个版本交替执行，每版五次，单项 250 ms。历史交易夹具覆盖部分出售与跨批次 FIFO，补录和更正的计时包含持久化提交。10,000 笔场景分为 100 个标的，单次修改集中于一个标的。混合筛选夹具含完整评分、部分评分、旧报价和缺失数据，100 变体场景每类 25 个。

| 补充负载 | v0.6.0 中位数 | v0.7.0 中位数 |
| --- | ---: | ---: |
| 历史补录 / 10 笔 | 0.159 ms | 0.170 ms |
| 历史更正 / 10 笔 | 0.178 ms | 0.182 ms |
| 历史补录 / 100 笔 | 0.170 ms | 0.173 ms |
| 历史更正 / 100 笔 | 0.191 ms | 0.191 ms |
| 历史补录 / 1,000 笔 | 0.360 ms | 0.373 ms |
| 历史更正 / 1,000 笔 | 0.384 ms | 0.385 ms |
| 历史补录 / 10,000 笔 | 2.983 ms | 3.002 ms |
| 历史更正 / 10,000 笔 | 3.096 ms | 2.995 ms |
| 混合筛选 / 10 变体 | 4.093 ms | 3.026 ms |
| 混合筛选 / 50 变体 | 19.704 ms | 14.643 ms |
| 混合筛选 / 100 变体 | 41.166 ms | 27.953 ms |

账本写入在这些夹具中的中位数变化为 −3.3% 至 +6.9%，分配量接近原值。100 变体混合筛选耗时下降 32.1%，每次分配量由约 3.81 MB 降至 3.15 MB。 [补充原始输出](../dist/v0.7.0-evidence/benchmark-matrix-paired.log) · [补充基准 JSON](../dist/v0.7.0-evidence/benchmark-matrix-paired.json)

低积压确认场景以 1 req/s 全局预算、0.25 req/s 确认预算、500 ms 合并窗和 5 秒最短重查间隔运行。20 次独立运行各完成一次 REST 确认并去重，确认 P50 997.73 ms，P95 998.45 ms，P99 及 Max 均为 998.63 ms。该场景达到 3 秒目标。前述持续混合负载的 P95 约 3.51 秒，候选调度和预算等待占其主要部分。 [受控确认日志](../dist/v0.7.0-evidence/controlled-default-confirm.log) · [受控测试差异](../dist/v0.7.0-evidence/controlled-default-confirm.patch)

REST-only 调度微基准验证了 1、10、100 条启用规则。共享查询时每轮只执行一次回调，独立查询时分别执行 1、10、100 次回调。100 条独立规则执行一轮的中位数约 1.3 ms。回调为本地替身，该结果只描述分组和调度开销。 [v0.6.0](../dist/v0.7.0-evidence/source-v060-monitor-groups.log) · [v0.7.0](../dist/v0.7.0-evidence/controlled-confirmation-monitor-groups.log)

混合调度集成测试在本地分别启动 5、10、100 条共享查询的规则，使用默认 1 req/s 市场限流、0.25 req/s 确认预算、500 ms 合并窗及 5 秒同查询重查间隔。每组收到 404 条 WebSocket 帧，去重 400 条，完成两次周期采样和两次实时 REST 查询。已从 REST 消失的挂牌未改变价格纪录，随后确认的两个挂牌分别生成 3、8、98 条不同规则的持久化通知，全部经 SQLite 队列认领并完成，后续周期未重复排队。100 条规则中，紧接前次确认的第二批等待约 4.52 秒，主要耗时发生在 REST 开始前。本用例直接从 SQLite 队列完成投递状态，不经过 Telegram 传输。 [共享组集成日志](../dist/v0.7.0-evidence/hybrid-shared-scale.log)

独立查询场景为 100 条每 60 秒采样的规则注入 100 个待确认查询。基础轮询需求为 1.667 req/s，高于 1 req/s 市场预算。三次运行均在约 5 秒内完成 4 次周期请求和 2 次确认请求，仍有 96 条待调度规则、98 个待确认查询。检查覆盖同一市场限流器、调度公平性及过载诊断，候选直接注入调度队列，REST 使用进程内传输。整个调度测试包启用竞态检测连续通过三次。 [独立组集成日志](../dist/v0.7.0-evidence/hybrid-independent-scale.log) · [调度竞态日志](../dist/v0.7.0-evidence/hybrid-race.log)

### 补充模糊测试与数据库增长

在 Linux AMD64 上对 TOML 加载、市场 WebSocket 新订单、Telegram 回调和回放参数差分各运行约 20 秒模糊测试，分别处理 78,639、281,908、156,158 和 298,178 个输入，均通过。回放差分使用冻结的 v0.6.0 实现，Telegram 用例验证无效回调不会改变会话。 [TOML](../dist/v0.7.0-evidence/FuzzConfigLoad.log) · [WebSocket](../dist/v0.7.0-evidence/FuzzNewOrderFrame.log) · [Telegram](../dist/v0.7.0-evidence/FuzzCallbackData.log) · [回放](../dist/v0.7.0-evidence/FuzzReplayMatchesV060.log)

虚拟 48 周增长测试向实际 SQLite 数据库累计写入 580,608 条行情观测，覆盖 12 条序列，并按 28 天保留窗口逐周清理和执行被动 checkpoint。第 4 周起清理后样本维持在 48,384 条。第 8 到第 48 周，主库从 5,029,888 增至 5,054,464 字节，WAL 从 3,938,752 增至 3,959,352 字节。48 笔真实交易账本夹具均保留，FIFO 库存数量、成本及数据库完整性通过核对。这项测试通过推进夹具时间验证存储增长。 [增长日志](../dist/v0.7.0-evidence/virtual-growth.log)

### 任务页更新前的归档和升级矩阵

同一批本地 GoReleaser 归档通过 Linux AMD64 与 ARM64 的 SHA256、包结构、ELF 架构、静态链接、版本和配置检查。归档在验收过程中保持字节不变。下列日志、SHA256 清单和源码指纹随工作区报告保存。 [发行校验清单](../dist/v0.7.0/checksums.txt) · [源码清单](../dist/v0.7.0-evidence/runtime-source.sha256)

| Debian 12 systemd 来宾场景 | 结果 |
| --- | --- |
| 正式 v0.6.0 AMD64 → v0.7.0 | A–J 通过。 [日志](../dist/v0.7.0-evidence/rc-v060-amd64.log) |
| 正式 v0.6.0 ARM64 → v0.7.0 | A–J 通过。 [日志](../dist/v0.7.0-evidence/rc-v060-arm64-retry.log) |
| 正式 v0.5.5 → v0.7.0 | AMD64 和 ARM64 均通过。 [AMD64](../dist/v0.7.0-evidence/rc-v055-amd64.log) · [ARM64](../dist/v0.7.0-evidence/rc-v055-arm64.log) |
| 正式 v0.4.0 → v0.7.0 | AMD64 和 ARM64 均通过。 [AMD64](../dist/v0.7.0-evidence/rc-v040-amd64.log) · [ARM64](../dist/v0.7.0-evidence/rc-v040-arm64.log) |
| 正式 v0.3.0 AMD64 → v0.7.0 | A–J 跨 Schema 通过。 [日志](../dist/v0.7.0-evidence/rc-v030-amd64.log) |
| v0.7.0 AMD64 首次和同版本重复安装 | 均通过，同时通过维护门控与简报重启去重。 [日志](../dist/v0.7.0-evidence/rc-fresh-amd64.log) |

v0.6.0 双架构验证都使用 103,680 条历史样本、100 条附加规则、10,000 笔交易和未 checkpoint 的 WAL。升级及备份恢复式回滚均核对了原始记录、修订、库存和收益。两侧夹具的 FIFO 已实现收益为 16,000 p，已分配成本为 14,000 p，已知成本和未知成本出售各 2,000 笔。自动回滚与两处 SIGKILL 中断恢复通过。手动回滚将新增交易保存在独立的新版快照，恢复的 v0.6.0 数据库不包含该笔新增交易。两个来宾的备份均为 21,143,552 字节。AMD64 和隔离复测的 ARM64 停机至就绪分别为 19.81 秒和 11.17 秒。两个来宾运行时的宿主负载不同。

最终源码通过 Go 全量竞态测试、模块验证、vet、lint、actionlint、GoReleaser 检查及 FIFO Fuzz。ARM64 来宾运行了原生 ARM64 Go 测试，WebSocket TLS 超时分类在隔离来宾复测通过。归档测试、单元测试、基准、受控混合负载和 systemd 升级各有独立证据。托管 CI、真实 Warframe Market、真实 Telegram 以及物理生产 VPS 均未验收。 [AMD64 竞态日志](../dist/v0.7.0-evidence/rc-go-race.log) · [ARM64 测试](../dist/v0.7.0-evidence/rc-native-arm64.log) · [ARM64 WebSocket 复测](../dist/v0.7.0-evidence/rc-native-arm64-ws-retry.log)

补充模糊测试与增长测试只修改了五个现有 Go 测试文件。更新后再次通过全量竞态测试、vet 和 lint。增长用例单独执行耗时 2.65 秒，启用竞态检测后的整个 SQLite 测试包耗时 121.08 秒。随后扩展了现有的调度、通知与市场客户端测试文件，以及两个基准脚本中的测试路径。归档构建清单中用于生成发行包的文件与构建时 SHA256 一致，AMD64 和 ARM64 归档也通过原始校验清单验证。 [追加竞态日志](../dist/v0.7.0-evidence/extended-race.log) · [追加 lint 日志](../dist/v0.7.0-evidence/extended-lint.log)

### 含任务页更新的候选归档

新构建以 `worktree-65cd05557778f778f6d74d5d6bcf2cbbbf83a847766fa62564adb0eb6c3a8f74` 标识源码，归档在 `dist/v0.7.0-ops/`。两个架构通过归档校验和原生任务页回归，全量竞态测试通过。AMD64 systemd 来宾通过首次安装、同版本重装及简报重启去重。v0.3.0、v0.4.0 和 v0.5.5 的完备升级矩阵仍对应上一批归档。 [新归档校验清单](../dist/v0.7.0-ops/checksums.txt) · [新归档源码清单](../dist/v0.7.0-evidence/ops-runtime-source.sha256) · [全量竞态](../dist/v0.7.0-evidence/ops-go-race.log) · [AMD64 首装](../dist/v0.7.0-evidence/ops-fresh-amd64.log)

两次从正式 v0.6.0 出发的升级均记录了大库完整性和一致的 FIFO 结果。原运行在最后的回滚及停用状态检查期间中断。恢复验证从保存的来宾磁盘继续，使用同一归档单独检查剩余路径。 [AMD64 原运行](../dist/v0.7.0-evidence/ops-v060-amd64.log) · [ARM64 原运行](../dist/v0.7.0-evidence/ops-v060-arm64.log)

恢复验证在两个架构均通过。来宾先处理未完成事务并核对回到 v0.6.0 后的 Schema 7、SQLite 完整性及原 WAL 夹具记录，再执行停用且禁用状态的 v0.7.0 升级和备份恢复式回滚。两边的服务状态、数据库完整性和记录均通过复核。本次证据由原运行和恢复验证组成。 [AMD64 恢复验证](../dist/v0.7.0-evidence/ops-resumed-amd64.log) · [ARM64 恢复验证](../dist/v0.7.0-evidence/ops-resumed-arm64.log)

### 含备份时间的候选归档

存储页读取由安装器在升级提交时写入的备份时间。AMD64、ARM64 隔离来宾使用 `dist/v0.7.0-backup/` 中的同一批归档，验证停用状态下从 v0.6.0 升级、服务账户可读取时间但不可读取备份数据库、回滚清除时间记录，以及回滚后的服务状态、SQLite 完整性和 WAL 夹具。该批归档已通过全量 Go 测试、诊断竞态回归和归档校验。此前完整升级矩阵对应各自记录的归档。 [AMD64](../dist/v0.7.0-evidence/backup-status-amd64.log) · [ARM64](../dist/v0.7.0-evidence/backup-status-arm64.log) · [校验清单](../dist/v0.7.0-backup/checksums.txt) · [源码清单](../dist/v0.7.0-evidence/backup-runtime-source.sha256)

### 验收层级与边界

含备份时间的候选源码通过全量竞态检测。与来宾矩阵并行时，SQLite 测试包耗时 247.46 秒，高于 CI 原设的 3 分钟上限。CI 的竞态测试上限调整为 5 分钟，本地用相同命令通过。 [竞态日志](../dist/v0.7.0-evidence/backup-full-race.log)

| 层级 | 证据范围 |
| --- | --- |
| Source Implemented | 回放、SQLite、账本读取、队列隔离、混合调度、运行指标及诊断已经进入源码。 |
| Unit Tested | 参考回放差分、FIFO 不变量、取消和过载保护、SQLite 及通知恢复有自动化回归。含备份时间的候选源码通过全量 Go 测试及诊断竞态复跑。 |
| Benchmark Verified | 正式 v0.6.0 与候选同机比较。回放达到相对目标，历史、筛选及部分账本写入的绝对值及波动见原始记录。 |
| Load Tested | 受限 cgroup 短跑及 100 规则的受控调度回归通过。短跑和早期性能证据随对应工作树记录。 |
| Soak Tested | 24 小时按用户要求跳过，已有中断采样，未产生合格报告。72 小时未启动。 |
| Upgrade Verified | 各批候选归档独立记录。隔离 Debian systemd 来宾覆盖旧版本、备份、回滚与中断恢复。 |
| Production Verified | 未触及生产 VPS，托管 GitHub Actions 和线上提供方均未验收。正式发布门禁待验收。 |

### 含备份时间的归档完整复测

以下八个场景使用 `dist/v0.7.0-backup/` 中的同一批归档。旧版归档与发行校验清单均匹配固定 SHA256。七条升级路径均通过 A–J 及停用、禁用状态保留检查。

| 场景 | 验证日志 |
| --- | --- |
| v0.6.0 → v0.7.0 | [AMD64](../dist/v0.7.0-evidence/matrix-v0.6.0-amd64.log) · [ARM64](../dist/v0.7.0-evidence/matrix-v0.6.0-arm64.log) |
| v0.5.5 → v0.7.0 | [AMD64](../dist/v0.7.0-evidence/matrix-v0.5.5-amd64.log) · [ARM64](../dist/v0.7.0-evidence/matrix-v0.5.5-arm64.log) |
| v0.4.0 → v0.7.0 | [AMD64](../dist/v0.7.0-evidence/matrix-v0.4.0-amd64.log) · [ARM64](../dist/v0.7.0-evidence/matrix-v0.4.0-arm64.log) |
| v0.3.0 → v0.7.0 | [AMD64](../dist/v0.7.0-evidence/matrix-v0.3.0-amd64.log) |
| v0.7.0 首装、重复安装和简报重启去重 | [AMD64](../dist/v0.7.0-evidence/matrix-fresh-amd64.log) |

v0.6.0 双架构以同一大库夹具和未 checkpoint 的 WAL 验证升级。备份各为 21,143,552 字节，FIFO 已实现收益均为 16,000 白金，已分配成本均为 14,000 白金。并行来宾的停机至就绪时间为 AMD64 22.04 秒、ARM64 20.80 秒。安装器备份状态、自动回滚、两处中断恢复、手动回滚保留新版交易、WebSocket 降级及继续 REST 采样均由这些日志覆盖。

### 含备份时间的候选源码受限短测

基于与归档源码清单相同的工作树构建测试二进制。宿主机两次实测均运行 80 秒，使用 1 CPU、512 MiB 和 0 Swap 的 systemd cgroup。基线只执行监控，混合组额外完成 6 轮分析。两组均完成 13 次实时确认、处理 19 次本地 Telegram 更新并投递 19 条通知，结束时待发数和 OOM 事件均为零，随后通过 SQLite 完整性检查。

| 指标 | 正常监控 | 监控和分析 |
| --- | ---: | ---: |
| 周期调度等待 P95（各 8 样本） | 0.90 ms | 1.03 ms |
| 实时确认 P95（各 13 样本） | 3.506 s | 3.503 s |
| 价格写入 P95（各 53 样本） | 11.07 ms | 16.38 ms |
| 通知排队 P95（各 19 样本） | 2.032 s | 2.021 s |
| 本地 Telegram Update P95（各 19 样本） | 15.11 ms | 11.31 ms |
| 采样峰值 RSS | 25.78 MiB | 43.54 MiB |
| cgroup 内存峰值 | 33.71 MiB | 48.15 MiB |
| 最后一次采样的堆分配、Goroutine、FD | 1.70 MiB、23、15 | 11.18 MiB、24、15 |
| 第 5 秒到最后一次采样的进程 CPU | 0.189 s | 0.730 s |

价格写入的 P95 **报告上界**增加约 48%，这组短测未能验证 25% 对照目标。各组 53 次写入的第 51 个样本均落在 8.192–16.384 ms 的桶内。基线的报告上界被实测最大值 11.07 ms 截断，混合组报告完整桶上界，现有数据不能确定真实 P95 的增幅。精确最大值为 11.07 和 16.88 ms，中位数报告上界均为 2.048 ms。实时确认 P95 约为 3.50 秒，包含默认请求预算和调度等待。两个数据库的末次主文件与 WAL 分别为 12,210,176 和 4,157,112 字节。

价格写入时钟覆盖整次 `ObserveSnapshot`，包含规则处理和持久化操作。16 个累计采样点显示混合组在 15–20 秒间出现最慢价格写入，同期写连接累计等待增加约 15.99 ms。20 秒后至结束，写连接的等待次数和总时间没有继续增长，期间又完成四轮分析。两组 SQLite 的 BUSY、LOCKED 及读连接等待次数均为零。更早候选的另一轮同类短测中，价格写入 P95 上界由 16.36 ms 降至 14.16 ms。两轮短测方向不同，当前证据能定位慢写的时间段，无法将它归因为持续的分析竞争。 [两轮累计采样](../dist/v0.7.0-evidence/price-commit-samples.tsv)

第一次 QEMU 来宾尝试在准备夹具时触发测试超时。保存的数据库只有 22,720 条价格样本和 3,532 笔交易。后续改用宿主机受限 cgroup，80 秒测量仍在完整夹具准备结束后开始。 [宿主环境](../dist/v0.7.0-evidence/final-host-short-environment.txt) · [正常监控](../dist/v0.7.0-evidence/final-host-short-baseline/summary.json) · [混合负载](../dist/v0.7.0-evidence/final-host-short-mixed/summary.json) · [来宾中断记录](../dist/v0.7.0-evidence/final-short-vm.log)

### 当前交付与待验收项

已完成完整升级矩阵的归档位于 `dist/v0.7.0-backup/`。AMD64、ARM64 归档均匹配各自的校验清单。 [归档 SHA256](../dist/v0.7.0-backup/checksums.txt) · [构建源码清单](../dist/v0.7.0-evidence/backup-runtime-source.sha256)

归档验收后，发布门禁校验脚本补充了报告类型检查。静态夹具覆盖 24 小时边界、字符串时长和计数、非整数计数、无有效周期采样、OOM 异常、约束或源码指纹不匹配，以及多份 JSON 串接。常规 CI 执行这组静态回归。验收工具的改动会更新后续报告的指纹。 [门禁脚本](../tests/perf/verify-soak.sh) · [静态回归](../tests/perf/verify-soak-test.sh)

最新工作树增加趋势、图表和简报的实际采样时间标注。Telegram 测试包通过竞态检测。对应的 AMD64、ARM64 候选包位于 `dist/v0.7.0-timestamps/`，通过归档校验和 AMD64 二进制启动检查。为尽快收尾已停止这批归档的双架构升级复验，完整升级矩阵对应上一批归档。 [最新归档 SHA256](../dist/v0.7.0-timestamps/checksums.txt) · [最新构建源码清单](../dist/v0.7.0-evidence/timestamps-runtime-source.sha256) · [Telegram 竞态日志](../dist/v0.7.0-evidence/analysis-timestamps-race.log)

- **混合负载对照**。按用户要求停止后续压测。逐次记录价格写入耗时的独立探针只完成第一组正常监控，配对的混合组运行中止，后续组未启动。价格写入 P95 增幅是否符合 25% 目标仍待验证。 [探针日志](../dist/v0.7.0-evidence/price-probe-vm.log) · [正常监控原始耗时](../dist/v0.7.0-evidence/price-probe-1-baseline/price-commit-ns.json)
- **长期运行**。真实 24 小时验收按用户要求跳过，72 小时验收也未执行。长期资源趋势缺少对应墙钟时长的证据。
- **正式发布**。本地隔离升级矩阵已通过。托管 CI 和生产验收仍待验证，正式 v0.7.0 尚未发布。

## v0.7.5 · Market Statistics, Telegram UX & Clean Uninstall

核验日期为 2026-12-11，环境为 Linux x86_64、Go 1.27.4。

| 项目 | 验证方式与结果 |
|---|---|
| 静态检查与发布配置 | `go mod verify`、`go vet -mod=readonly ./...`、`golangci-lint run --modules-download-mode=readonly`（0 issues）、`goreleaser check` 全部通过 |
| 双架构静态构建与 CLI 烟雾检查 | `CGO_ENABLED=0` 静态构建 `linux/amd64` 与 `linux/arm64` 二进制以及 `cmd/api-probe`、`cmd/ws-probe` 均通过；`formawatch version` 输出 `0.7.5`，`validate` 与 `validate --database-path` 在 `formawatch.example.toml` 与 `deploy/formawatch.toml` 上通过 |
| 全量竞态测试与有界基准 | `go test -mod=readonly -race -count=1 -timeout=5m ./...` 全部 13 个测试包通过（含市场历史缓存/协议校验/预算隔离/失败退避、市场历史与图表/CSV/简报/涨跌筛选交互、可展开引用纯文本回退与原生按钮样式、统一「完成监控」与只读 `/trade` 归档、以及旧 `holdings` 简报等待重选池回归）；`FW_BENCH_COUNT=1 FW_BENCH_TIME=1x FW_BENCH_PROFILES=0 bash tests/perf/benchmark.sh` 通过 |
| 部署脚本检查 | `deploy/*.sh`、`tests/deploy/*.sh`、`tests/perf/*.sh` 全部通过 `bash -n` 语法检查；`bash deploy/install.sh --help` 输出包含 `uninstall --yes [--database FILE]` |
| 未覆盖边界 | 本次本地验证未在 root + systemd 虚拟机执行 `tests/deploy/systemd-upgrade.sh` 端到端升级/回滚/卸载场景，亦未连接线上 Warframe Market、Telegram Bot 或生产 VPS（交由托管 GitHub Actions CI 矩阵与正式发布流程验收） |
