# 实时监控与公开协议

FormaWatch 使用新单事件缩短发现时间，价格判断由共享 REST 客户端完成。所有监控规则照常执行周期检查。公开新单流只覆盖符合订阅条件、由非离线用户创建的可见订单。已有单的价格、库存、可见性、用户状态和删除变化仍依赖周期校准。 [官方 WebSocket 订阅](https://docs.warframe.market/docs/websockets/subscriptions/)

## 启用

修改 TOML 中已有的 `[realtime]` 段，若缺少该段再追加。下面的配置允许建立实时连接，新建规则默认仍按周期检查。

```toml
[realtime]
enabled = true
default_execution = "polling"
```

1. [校验配置并重启服务](telegram.md)。发送 `/settings`，进入「实时监控」。若页面显示「启用实时连接」，点击它打开实例总开关。
2. 从 `/list` 选择一条兼容规则，切换到混合执行。也可发送 `/edit rolling-guard-sell execution=hybrid priority=2`，请替换规则 ID。
3. 在 `/status` 核对连接和订阅，再看规则详情的最近周期采样与提前确认时间。订阅成功后需要遇到匹配的新单才会有事件确认。
4. 若希望以后新建的兼容规则都使用混合执行，在「实时监控」选择「默认混合」。要恢复单条规则的周期执行，发送 `/edit rolling-guard-sell execution=polling`。「关闭实时连接」影响整个实例。

阈值、观测新低和有效买价新高支持提前确认。新低和新高先由周期检查建立基准。滚动低价、智能低价和离线筛选使用周期检查。机会预览是用户偏好，默认关闭，请从监控详情查看。预览是短期候选价，正式提醒来自 REST 快照。 [Telegram 使用指南](telegram.md)

## 公开契约

- 使用 `wss://ws.warframe.market/socket`、TLS 证书验证、子协议 `wfm` 和可识别的 FormaWatch User-Agent。官方文档标注为 WebSocket API v0.13.0。连接与命令确认分别计时。标准 Ping/Pong 用于检测安静连接，官方概览未定义应用层心跳。 [官方 WebSocket 概览](https://docs.warframe.market/docs/websockets/overview/)
- 每个实例默认共享一个连接。按平台和跨平台布尔值订阅 `@wfm|cmd/subscribe/newOrders`，相同范围合并，Switch 固定使用 `false`。只有同一连接内命令 ID 及对应的 `:ok` 才启用订阅。取消订阅发送原订阅条件。 [官方 WebSocket 订阅](https://docs.warframe.market/docs/websockets/subscriptions/)
- `@wfm|event/subscriptions/newOrder` 使用 `Order` 载荷。商品 ID 和用户信息可能缺失。没有商品 ID 时无法定位规则。缺少部分可选属性时，可以用同一商品和交易方向发起有界 REST 确认。判定完整资格和价格时使用 REST 的真实字段。命令 ID 用于关联命令响应；订单去重使用订单 ID、订单时间和相关属性，并跨重连保留短期记忆。 [官方数据模型](https://docs.warframe.market/docs/data-models/)
- 服务支持匿名公开订阅。无商品级或用户级订阅，也没有公开的断线重放保证。重连确认订阅后按共用预算有限校准，仍由原周期任务覆盖其余查询。REST `recent` 最多返回近四小时的 500 条订单，采用独立刷新节奏，本实现不调用它。 [官方订单 API](https://docs.warframe.market/docs/api/orders/)

## 确认和统计

默认每个查询组在 500 ms 内合并；新实时事件合并到已有批次时会顺延候选有效期（默认 30 秒）。一个组最多保存 16 个候选订单标识，全局最多 128 组；队列满时实时新单优先淘汰待执行的重连校准项。每组两次提前确认至少相隔 5 秒，同时全局最多一个提前确认任务。提前确认预算默认 0.25 请求/秒，同时受配置的全局速率四分之一及现有 REST 限流约束。周期任务优先。短时 REST `429` 限流期间事件不启动 REST 查询但保留健康长连接；持续 30 秒以上的 REST 暂停（如 `403`）或服务端拒绝会使连接进入 `Blocked` 退避；连接退避从约 1 秒到 120 秒，并遵循 `503`/`429` 的 `Retry-After`（上限 1 小时）。 [官方使用规则](https://docs.warframe.market/docs/rules/overview/)

REST 确认只复用开始时间符合候选新鲜度的在途请求。额外确认不写入历史报价序列或原始周期快照。正常行情记录带 `scheduled` 或 `manual` 来源，旧记录标记 `legacy`。事件、通知和规则纪录在同一 SQLite 事务提交。来源为实时的提醒仍使用正式 Outbox 发送。规则修订或停用使旧任务失效。

`/status` 报告连接、订阅、事件、队列、确认和成功投递计数。耗时以本机观测计算，分别记录候选接收到调度、接收到 REST、REST 到通知入队、入队到最近一次成功投递。结构化服务状态区分本地就绪、REST 和 WebSocket。

## 探针

```bash
go run ./cmd/ws-probe -platform pc -crossplay=true -wait 30s
go run ./cmd/ws-probe -platform switch -crossplay=false -wait 30s
```

探针只使用公开匿名订阅，输出生命周期及首个有效事件的字段存在性，不输出卖家资料。正常握手及确认后如果观察窗口内没有事件，探针报告握手和订阅已确认，并以未观测到事件结束。应用不把一段安静时间判为连接故障。 [验证与测量](verification.md)
