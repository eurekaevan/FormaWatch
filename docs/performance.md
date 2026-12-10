# 性能基准与可靠性验收

以正式 v0.6.0 提交 `7ede1752c570802fcc8e3ca14dc6c38c4502ff7e` 为比较基线。在同一机器、同一 Go 版本和相同 SQLite 配置下，以相同的数据种子、参数、`GOMAXPROCS` 和重复次数执行。保留原始 Go benchmark 输出及环境文件。

```sh
bash tests/perf/prepare-baseline.sh /path/to/private/v060-source
FW_BENCH_COMMIT=7ede1752c570802fcc8e3ca14dc6c38c4502ff7e \
  bash tests/perf/benchmark.sh /path/to/private/v060-results /path/to/private/v060-source
bash tests/perf/benchmark.sh /path/to/private/v070-results
```

基线脚本从正式 Git 提交提取源码，只叠加供比较的基准夹具。基准脚本记录环境并输出 CPU、Heap、Allocation、Mutex 和 Block Profile，也保存运行时 goroutine 调度跟踪。使用仓库工具链中的 `go tool pprof`，或在系统未附带该工具时使用独立的 `pprof`。长期验收使用模拟提供方和系统实际施加的 CPU、内存、Swap 限制。短跑、故障演练和加速验证作为独立证据。发布前需要至少 24 小时真实墙钟运行。

性能和发行验收的实测结果见 [验证报告](verification.md)。

## 账本历史变动与筛选数据质量

在候选源码和上述脚本准备的基线源码中分别执行以下命令。将 `BENCH_CPU` 设为当前进程可用的逻辑 CPU 编号。两个版本固定到同一核心，交替运行，每版五次。

```sh
GOMAXPROCS=1 taskset -c "$BENCH_CPU" go test -mod=readonly -p=1 -run '^$' \
  -bench '^Benchmark(LedgerHistoricalChanges|LocalScreenerMixedQuality)$' \
  -benchmem -benchtime=250ms ./internal/storage ./internal/bot
```

账本夹具用 10、100、1,000 和 10,000 笔交易覆盖部分出售和跨批次 FIFO，分别测历史补录和成本更正。计时包含持久化提交及受影响标的的库存验证。每次迭代后在计时范围外恢复夹具和审计行。筛选夹具用 10、50 和 100 个变体覆盖完整评分、部分评分、过期报价和缺失报价，开始计时前核对四类结果。市场数据由本地传输提供。

## 半小时历史分桶实验

在带有验证证据的工作区中，使用 Go overlay 编译独立的分桶实验。读基准比较当前查询、顺序读取和预建桶，写基准比较固定 4,000 次持久化写入。数据库由测试在临时目录创建。

```sh
history_overlay=$(mktemp)
jq -n --arg test "$PWD/internal/storage/history_bucket_experiment_test.go" \
  --arg fixture "$PWD/dist/v0.7.0-evidence/history-bucket-experiment.go.txt" \
  '{Replace:{($test):$fixture}}' > "$history_overlay"
GOMAXPROCS=1 taskset -c "$BENCH_CPU" go test -mod=readonly \
  -overlay "$history_overlay" -run '^$' -v -bench '^BenchmarkHistoryBucketCandidates$' \
  -benchmem -benchtime=250ms -count=5 ./internal/storage
GOMAXPROCS=1 taskset -c "$BENCH_CPU" go test -mod=readonly \
  -overlay "$history_overlay" -run '^$' -bench '^BenchmarkHistoryBucketWrites$' \
  -benchmem -benchtime=4000x -count=5 ./internal/storage
```

## 混合调度容量回归

```sh
go test -count=3 -v ./internal/scheduler \
  -run '^TestHybrid(ConfirmationAndPeriodicIsolation|IndependentQueriesShareMarketBudget)$'
```

共享查询用例启动环回 WebSocket，核对候选去重、REST 确认、SQLite 通知队列及周期采样。独立查询用例直接填充候选队列，通过本地 Market 传输核对超额轮询需求、同一请求预算及两类任务的推进。两项用例均不访问公开市场。

## 受限混合负载

在 Linux 本地文件系统选择空的工作目录。脚本启动独立的 systemd 用户单元，限制为 1 CPU、512 MiB 内存和 0 Swap。模拟申请使用本地 fixture，测试二进制不会读取生产 Token。

```sh
bash tests/perf/soak.sh baseline 2m dist/soak-baseline
bash tests/perf/soak.sh mixed 24h dist/soak-24h
```

短跑与基准对照应顺序执行。进程向私有目录持续写入 `test.log`。结束时生成 `summary.json` 和 `goroutine.pprof`，并在关闭任务后检查 SQLite 完整性。运行期间采样包含 cgroup 真正限额、RSS、堆、GC、文件描述符、数据库和 WAL、调度、通知及处理延迟。进程同时包含环回 WebSocket fixture，HTTP 走进程内测试传输。重型分析调用实际历史查询、回放、图表、评分和账本计算，Telegram worker 隔离由独立的饱和、取消及 Panic 回归覆盖。

v0.7.0 发布门禁读取 `docs/v0.7.0-soak.json`。持续运行结束后先审核趋势、错误和队列，再使用 `bash tests/perf/verify-soak.sh PATH_TO_SUMMARY` 检查门禁。校验要求本次工作源码指纹一致、真实经过至少 24 小时、符合资源限制且已实际经过确认和投递等路径。72 小时增强验收使用相同命令和 `72h` 时长。
