# 会话成本

2026-10-14。对照 [用量与成本核对](usage-cost-module-research.md) 里的 CMA 与 Qoder Cloud Agents。本文定 OMA 记什么、在哪记。运行时单价、冻进 `usage` 的金额、控制台成本页，以及 Admin `usage_report` / `cost_report` 按本文实现。不实现 Credits 余额。

## 记两笔，都挂在会话上

OMA 的模型来自组织自己的 Provider，没有 Anthropic 发票，也没有 Credits 资源包。CMA 费用页上的网页搜索、代码执行容器小时，OMA 没有对应的计费产品。Qoder 的服务账号限额、按小时出账和预付余额同样对不上。

适合 OMA 的是两边都有、而且 OMA 已经有一半的那两笔：

| 笔 | 计量 | 现在 |
| --- | --- | --- |
| 模型 | 已观察到的 token：未缓存输入、输出、缓存读取、5 分钟与 1 小时缓存写入 | `span.model_request_end` 首次插入时累加进 `sessions.usage` 和线程 `usage` |
| 运行 | 会话状态为 `running` 的时长 | 没有。沙箱 `stopped_at - created_at` 含 `idle` 期间容器还活着的时间，不能用 |

运行时长采用 CMA 的口径，记账时点比 Qoder 更早：

- 只计 `running`。`idle`、`rescheduling`、`terminated` 不计。
- 多个线程重叠时，会话状态已经按 `running`、`rescheduling`、`idle` 的顺序折叠（`sessionStatusAfterThread`）。会话仍是 `running` 就继续计，不把各线程时长相加。
- 时长在状态离开 `running` 的同一事务里加上。Qoder 要等沙箱按小时结算，所以当次 `session.usage` 会缺一截。OMA 没有这道结算，不必留这个缺口。

线程不单独记运行时长。CMA 的线程费用也不含会话运行时间。

## 接口

调用方仍是现有的会话事件写入。不新增成本模块的对外类型。

```mermaid
sequenceDiagram
    participant Worker
    participant Events as 会话事件写入
    participant Session as sessions 行

    Worker->>Events: 状态变为 running
    Events->>Session: 记录 runtime_running_since 并推进引用计数积分
    Worker->>Events: 离开 running
    Events->>Session: 用 runtime_running_since 结算 session_active_milliseconds 并清零起点
    Events->>Events: idle 时用冻结的活跃积分与已结算 usage 统一渲染 session.usage 快照
```

累计会话运行时长只放一个键：`sessions.usage.session_active_milliseconds`，单位是毫秒整数。模型请求耗时另记为 `usage.model_request_milliseconds`，是各次模型请求起止时间之差的毫秒合计，重叠请求分别累加，不参与运行时金额。token 累加使用 `usage || jsonb_build_object(...)`，只覆盖 token 键，不会清掉这个键。线程 `usage` 不加它。没有这段时长时不要写 0。

为对齐 CMA 契约，`GET` 会话/线程响应与 `session.usage` 快照统一通过 `sessioncontract` 的渲染器输出完整的 `usage`（含 `active_seconds`、`cache_creation`、`server_tool_use`、`list_cost`、`model_cost_usd`、`tool_cost_usd`、`model_request_milliseconds`、可选 `session_active_milliseconds` 与 `runtime_cost_usd` 及 `budget`），而持久化在 `sessions.usage` 与 `session_threads.usage` JSONB 中的记录不再写入派生的 `active_seconds`。迁移 `00233_session_activity_refcount.sql` 移除了 `session_thread_activity_spans` 表、四个触发器、`activity_dirty` 标记与 `oma_session_activity_*` SQL 函数，改为在 `sessions` 上维护 4 个非索引活动积分标量（`activity_active_threads`、`activity_union_micros`、`activity_sum_micros`、`activity_last_at`）以及独立的计费起点列 `runtime_running_since`，在 `session_threads` 上保留 `activity_running_since` 与 `activity_closed_micros`：

- 每次有效线程状态迁移在 `sessions FOR UPDATE` 锁内经纯 Go 状态机完成（重复状态与镜像事件为 no-op，轻微时间回拨钳制为 `delta = 0` 并记录告警日志）：`sum_micros += active_threads * delta`，当 `active_threads > 0` 时 `union_micros += delta`。
- 写路径锁查询（`LockByUUID`、`LockSessionForEvents`、`LockForRecovery`、`LockForResourceMutation`）直接读取标量列；批量闲置结算（`tryInsertIdleSettlementBatchTx`）先在内存中完成活动迁移与运行费用结算，再用冻结后的标量渲染 `session.usage` 快照，最后通过 `SettleIdleState` 单条 SQL 落盘。
- 读路径（`Find*`、`ListPage`、`ReadRollup`、`SumActiveSeconds`）仅对标量列做 $O(1)$ 减法，不访问 `session_events` 或任何历史区间表。
- 会话 `terminated` 时通过 `CloseRunningBySession` 单条集合 SQL 关闭全部运行中线程并清零 `activity_active_threads`。

当前这段 `running` 的计费起点保存在 `sessions.runtime_running_since`（仅在内部使用，不写入公开 JSON）。离开 `running` 时仍遵循既有契约：用离开事件的 `processed_at` 减去起点，差值大于 0 时把整毫秒加进 `usage.session_active_milliseconds` 并按当时的 `runtime_cost.usd_per_hour` 冻住 `runtime_cost_usd`，随后清空 `runtime_running_since`。下一次进入 `running` 时重新记录起点。

`idle` 的实际写入顺序是线程 `idle`、`session.usage`、会话 `idle`。无论普通路径还是批量结算路径，线程活动收口与运行费用结算均发生在生成 `session.usage` 之前，快照与随后 `GET /v1/sessions/{id}` 读取的是同一份已冻结的积分标量与费用。`rescheduling` 和 `terminated` 不发 `session.usage`，在会话状态离开 `running` 时结算到同一行。

用事件上的 `processed_at`，不用写入时的墙钟。同一状态事件重试时，状态没有再次从 `running` 离开，时长只加一次。这和 token 只在 `span.model_request_end` 首次插入时累加是同一条规则。

`session.usage` 快照继续在真正的会话 `idle` 之前发出，`budget` 仍为 null，payload 通过统一渲染器补齐全部契约字段并与 `GET` 保持同源。

模型调用失败且上游没有给出 token 时，维持现在的行为：不补 0，也不产生金额。

## 明确不做

- 不把沙箱 `state = running` 或 `stopped_at` 算进成本。容器在会话 `idle` 时通常仍在运行。
- 不建价目表、Credits 余额、资源包或服务账号限额。没有单价时，`list_cost` 继续不出现。检查器已经会在没有 `list_cost` 时不画成本点。
- 不在这一版拒绝超预算的用户消息。OMA 的 `session.usage` 现在固定带 `budget: null`。
- 不记网页搜索次数，也不记代码执行容器小时。

运行时长按 `runtime_cost.usd_per_hour` 计价，并在累加的那次事务里把当时的金额冻进 `usage.runtime_cost_usd`。历史不随以后的改价重算。会话预算触顶和提高预算上限时，运行费用取这份已冻住的金额，按半分向上折成美分后计入累计费用。Token 价目仍只在文档里，不写入 `usage`。不带 `workspace_id` 的成本查询只对组织管理员开放。

## 验收

先写失败，再写成功：

- 乱序：离开事件不晚于这段 `session.status_running`，时长不变，下一段从新的 `running` 另计。
- 重试：同一次离开 `running` 投递两次，`session_active_milliseconds` 只加一次。
- 折叠：一个线程已 `idle`、另一个仍 `running`，会话时长不截止。
- `rescheduling` 截止当前这段；再次 `running` 另起一段。
- 成功路径：`running` 到 `idle` 的时长进入随后那条 `session.usage` 的 `session_active_milliseconds`。token 累加与现在一致。沙箱停止不改变这个数。

分析页 `/cost` 读取这些 `session.usage` 快照里的 `runtime_cost_usd`。这个金额在一段 `running` 结束时，按当时的 `runtime_cost.usd_per_hour` 写成小数点后 6 位的十进制美元金额，之后改配置不会改写它。没写这项时不写入新金额，成本页提示未配置。页面把相邻快照的差额按 UTC 日相加。工作区、模型缩小计入范围；分组决定每日图的拆分。没有该字段的旧快照在配置了单价之后，按当前配置折算。正在 `running`、尚未写入快照的时长不出现在这张图里。
