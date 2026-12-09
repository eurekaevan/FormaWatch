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
