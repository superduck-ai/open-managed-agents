# Cloud Harness 协议模型

[P0 单回合模型](../../../specs/cloud-harness/harness.qnt)从一个已发布的队首纯文本回合开始，检查两个 Worker 在同一线程上的领取、执行、重试和结算。生产流程见 [Cloud Harness Worker](cloud-harness-worker.md)。修改领取条件、重试事务、终态或消息确认语义时，应同时检查对应动作和[场景](../../../specs/cloud-harness/scenarios.qnt)。

25 个模型可导出轨迹。sandbox、toolWake、queueCancel、approvalExecution、subagentWake、budgetHarness、commitUnknown、renewal、metering、requestCrash、softBudget 和 compactionQueue 可逐步重放真实 Go 数据库方法，harness、outbox、toolExecution 和 shardOutbox 额外使用嵌入式 JetStream 和可终止的子进程，运行入口、覆盖范围和负向校准见 [Cloud Harness 轨迹一致性测试](cloud-harness-trace-conformance.md)。

## 运行

在仓库根目录执行以下命令。

| 命令 | 内容 |
| --- | --- |
| `just model-check` | Quint 类型检查和确定性场景，使用 TypeScript 运行器 |
| `just model-verify` | 先执行上述检查，再由 TLC 穷举可达状态、检查死锁、安全性和活性 |
| `just model-traces-check` | 运行 ITF 解析测试并重新生成固定轨迹，逐字节检查仓库语料 |
| `just model-traces` | 导出 25 个模型的随机轨迹，检查动作歧义并选择 PG 样本 |

本地验证使用 Node 24、npm 和 JDK 25。脚本固定 Quint 0.35.0 和 Apalache 0.62.4。第一次运行需要下载工具，后续复用 npm 和 `~/.quint` 缓存。无需启动应用、PostgreSQL 或 NATS。

Quint 定义全部业务动作和性质。脚本把模型编译到临时目录，[Check.tla](../../../specs/cloud-harness/Check.tla) 为各模型分别补充弱公平性，[Check.cfg](../../../specs/cloud-harness/Check.cfg) 选择性质。直接运行发行包内的 TLC，保留默认死锁检测。失败时沿终端输出的状态序列查看最先偏离的字段，将复现步骤写成 Quint 场景。命令退出时清理临时文件。

## P0 事务和消息边界

```mermaid
stateDiagram-v2
    [*] --> ready
    ready --> flight: claim 递增 epoch 并恢复重试
    ready --> delay: busy 租约冲突
    flight --> ready: AckWait 到期
    flight --> nakPending: deferRetry 保存重试并撤销租约
    nakPending --> delay: delayedNak
    nakPending --> ready: Nak 丢失后重投
    delay --> ready: wake
    flight --> acked: 已结算或已挂起后 Ack
    ready --> acked: 终态或挂起后重复投递
    acked --> ready: 预算或工具恢复产生新消息
    acked --> [*]
```

图中只画消息状态。租约和终态独立变化，例如消息已重投时旧 Worker 仍可能持有有效租约。模型允许先发生 AckWait 超时，也允许先发生 PG 租约过期。

| 动作 | 对应实现与抽象 |
| --- | --- |
| `move` | 单个分片切换拉取者，保留已领取的本地票据 |
| `claim`、`busy` | [ClaimHarnessTurn](../../../internal/db/cloud_harness_turns.go) 和 [runWork](../../../internal/harnessworker/worker.go)。领取时递增线程 epoch，租约冲突走延迟重投 |
| `expire`、`crash`、`lostLease` | 过期保留本地票据，允许旧 Worker 迟到。崩溃丢失本地票据，PG 租约等到过期。拒绝过期操作后可丢弃票据 |
| `deferRetry`、`delayedNak` | [DeferModelRetry 和 RevokeModelLease](../../../internal/db/cloud_harness_mapper.xml) 位于同一事务。事务后的 Nak 可丢失。已有重投或延迟时保留现有唤醒路径 |
| `response`、`commit` | 每个持有有效票据的 Worker 至多接收一次成功响应。崩溃清空本地 `received`，保留累计成功响应数 `calls`。只有持有响应和有效租约才能提交成功回复 |
| `finish`、`ack` | 成功时在一个事务里写一条最终回复和终态，失败和策略拒绝不产生模型回复。提交后未 Ack 可重投，终态消息允许直接确认 |

## 迟到 Ack 的反例

把 `step` 中的 `lostLease(w, false)` 改回 `lostLease(w, true)` 后，TLC 在 `init → claim(1) → expire → lostLease(1, true)` 找到违反 `recoverable` 的状态。此时消息已确认，回合仍未结算。

`staleRejectAckTest` 进一步覆盖跨 Worker 接管。A 领取后过期，B 接管同一消息，A 的拒绝结算因租约失效被 PG 拒绝。若 A 此时仍确认消息，B 崩溃后 PG 中回合尚未完成，队列却没有可重投的消息。已领取的 `harness_turns` 也不满足 Outbox 的 `queued` 条件。

修复后的 `lostLease(w, false)` 只清理本地票据。旧 Worker 既不 Ack，也不通过 Nak 改写新持有者的重投时间。Go 单测 `TestWorkerStaleRejectionPreservesRedelivery` 使用嵌入式 JetStream，模拟结算返回 `ErrWorkerEpochMismatch`，让第二次投递无人确认并验证第三次投递。此测试覆盖拒绝结算分支，未使用真实 PG，也不假设默认中间件会产生拒绝。

`parkBudget` 与 `parkTool` 挂起并释放租约。`waiting_budget` 与 `waiting_tool` 结束当前投递，回合保留。重复投递只应确认，不能领取或执行。异步工具（`tc.pool <> ''`）的 `waiting_tool` 状态不再由 `ListReadyInputs` 提前唤醒，而是由 `SettleWaitingHarnessTool` 结算后生成新的独立唤醒 `InputUUID` 并转回 `pending`，避免与挂起阶段复用同一 `tool_result:<tool_uuid>` `Msg-ID` 导致 JetStream 1 小时去重窗静默丢弃唤醒。`reusedToolWakeDedupTest` 验证复用已确认 `Msg-ID` 会破坏 `recoverable`，`TestWorkerToolResumeWakeDistinctIDSurvivesPriorWakeAck` 使用嵌入式 JetStream 验证独立唤醒 ID 不受历史已确认唤醒去重影响。模型假设外部最终提高或移除预算、或完成异步工具，`resumeBudget` 与 `resumeTool(false)` 将新恢复消息抽象为 ready，且只探索原消息已经确认后的恢复。实际预算唤醒过程见[会话预算](session-budget.md)。

## 验收性质

- `uniqueLease` 和 `fenced` 要求最多一张有效票据，epoch 等于从零开始的成功领取次数，过期或旧 epoch 不得结算。
- `once` 和 `consistent` 要求最终公开回复至多一次，且只在成功终态出现。`duplicateProviderTest` 展示响应后崩溃再接管时，成功响应两次而公开回复仅一条。模型不统计失败请求或供应商费用。
- `recoverable` 要求确认唯一消息前已经结算或已持久化预算、工具挂起。`retryPreserved` 用独立的延迟重试次数核对 PG 保存值和下次领取恢复值。这里只抽象同一任务和步骤的重试序号。
- `progress` 要求最终进入成功、策略拒绝或失败终态且消息已确认。只有完成后显式允许自循环。弱公平性 `WF_s(step)` 排除持续有动作可执行却永久停顿的行为。

六个负向场景分别模拟租约丢失后错误确认、异步工具唤醒复用已确认 `Msg-ID`、绕过 epoch 校验、忙时错误 Ack、拆开回复和终态事务、丢弃重试恢复值。每个场景要求指定性质实际被破坏。正常 `step` 不启用故障版本。其余场景覆盖迟到提交和重试拒绝、跨 Worker 接管、连续重试、Nak 或 Ack 丢失等路径。

## P0 结论边界

两个 Worker 各保留至多一张票据。一次执行中，分片迁移、尚有本地执行者时的租约过期、活跃租约期间的重投、忙时退回、崩溃、预算挂起和延迟重试共用四次预算。预算耗尽后，孤立租约仍能过期，消息仍可唤醒，正常执行仍能结算。这个界限约束模型搜索，不改变生产重试策略。

检查只覆盖上述有限协议。模型将 PG 事务视为原子操作，将时间抽象为事件，未建模数据库锁等待、续租与心跳、真实超时长度、Outbox 多副本、32 分片成员视图、工具与用户等待。TLC 的死锁结论仅针对模型中非终态无可执行动作的情况。Go 实现与模型的一致性仍需独立验证。

## P1 混合工具批次

[toolWake.qnt](../../../specs/cloud-harness/toolWake.qnt) 从挂起的 `Read A → web_search B → Read C` 批次开始。A、C 已并行派发，B 由 Runtime Worker 内联执行。两个模型共享 `just model-check` 和 `just model-verify`，分别检查状态空间。

```mermaid
sequenceDiagram
    participant C as C 的事件处理器
    participant PG as PostgreSQL
    participant A as A 的事件处理器
    participant B as Runtime Worker
    C->>PG: 检查 C，结果尚未写入
    A->>PG: 写入 A，生成 B 的待发布唤醒
    C->>PG: 锁内复查 C，写入 C，保留 B 的唤醒
    A->>B: 发布 B 的唤醒
    B->>PG: 完成 B，三项齐备，推进模型
```

`event(id)` 分步执行检查、加锁结算和确认。每一步之间都可插入另一条事件或维护循环的发布。若 B 先于 C 完成，则再次挂起，C 结算后以独立的 `wakeModel` 唤醒模型。允许一次处理失败后重投。重复事件可补发已存唤醒，不得重写结果。

[负向场景](../../../specs/cloud-harness/toolWakeScenarios.qnt) 在首次检查和锁内复查两个位置分别启用旧判断。只要看到任意待发布唤醒就确认 C，会使 `acked` 包含未写入 `stored` 的工具。相同 JetStream 消息 ID 在去重窗口内补发可能不会产生新投递，因此模型不假设已确认的事件可再次送达。

- `ackAfterResult` 要求每个已确认的有效异步事件都已有对应结果。
- `wakePreserved` 要求待执行的 B 和模型各自有待发布或已发布的唤醒。
- `allResults` 要求到达模型阶段时 A、C 已落库。只有执行过 B 才能进入该阶段。
- `progress` 在整体弱公平和有限重投下要求最终推进到模型并确认两条事件。

真实 PostgreSQL 回归使用隔离测试库和 `just test-integration ./internal/db -run '^TestMixedToolEventDuringPendingWakePostgres$' -v`。测试在 A 结算前后检查 C，使用先前检查的结果提交 C，验证重复事件、原唤醒和 B 完成后的状态。模型只涵盖这一混合批次，未模拟发布与回写之间崩溃、无限失败或真实网络时序。

## P1 Outbox 发布与回写

[Outbox 模型](../../../specs/cloud-harness/outbox.qnt)把一次派发拆为读 PG 快照、目标 Stream 接收、发布方收到 PubAck、按版本回写 PG 四步。两个发布者可以同时扫描同一记录。消费者在 Stream 接收后即可持久受理并 Ack，即使发布者还没收到 PubAck。

```mermaid
sequenceDiagram
    participant A as 发布者 A
    participant PG
    participant JS as JetStream
    participant B as 发布者 B
    participant W as 消费者
    A->>PG: scan 第一代
    A->>JS: accept 第一代
    JS-->>A: pubAck
    Note over A: 回写前崩溃
    B->>PG: scan 第一代
    JS->>W: 投递第一代
    W->>PG: commit 第一代
    W->>JS: ack
    B->>JS: 用原 ID 补发，去重命中
    JS-->>B: 重复 PubAck
    W->>PG: advance 产生第二代
    B->>PG: mark 第一代，不清除第二代
```

- `pending` 表示仍可被扫描。领取或结算使记录退出扫描范围，已读出的快照仍可发布。两代分别代表相邻 Turn、不同的恢复输入 UUID、递增的工具派发 attempt 或沙箱 generation 与 attempt 组合。每代使用独立的消息 ID。
- `crash` 只丢弃发布方的本地快照，覆盖未发送、确认丢失和确认后未回写。`expire` 清除去重记录，已入队消息仍在。去重到期后同代消息可以有多份，消费侧按持久状态判断是否已受理。
- `recoverable` 要求未受理的工作仍有消息，或可扫描且补发不会被去重吞掉。`once` 限制每代至多一次持久受理。`progress` 要求最终两代都受理、消息排空、发布者空闲。TLC 对整体步骤施加弱公平，崩溃与去重过期共享两次预算。假设目标 Stream 保留未确认消息、服务最终可用，消费侧遵守先持久受理再 Ack。未覆盖无限故障、已确认写入后 Stream 数据丢失或外部工具副作用恰好一次。
- [负向场景](../../../specs/cloud-harness/outboxScenarios.qnt)单独允许未入队却返回成功，或旧版本回写清除新任务。两者都会破坏 `recoverable`。前者对应未初始化队列和错误 Stream 确认，后者用于防止移除 PG 版本条件。正常模型只允许目标 Stream 接收后确认。

使用隔离的 `TEST_MIGRATION_DATABASE_URL` 执行 `just model-traces-outbox`，逐步检查两代工具结果唤醒的 PG 状态和 JetStream 队列。发布进程在收到确认前后可被终止。详见[重放与故障边界](cloud-harness-trace-conformance.md#p2-outbox-重放)。

运行 `go test ./internal/harnessworker -run '^TestOutbox' -count=1` 检查发布错误、Stream 接管和消费前后补发。隔离 PostgreSQL 回归使用 `just test-integration ./internal/db -run '^Test(SettleWaitingHarnessToolTransitionsAndIdempotency|HarnessSandboxProvisionParkCompleteAndDispatchAttempt|HarnessSandboxProvisionRetireStaleCASAndMultiGenerationIsolation|HarnessTurnQueueDispatchGateAndTerminalCleanup)Postgres$' -v`，覆盖唤醒重扫、旧回写、沙箱代际隔离和队首闸门。

## P1 沙箱创建、回写和回收

[沙箱模型](../../../specs/cloud-harness/sandbox.qnt)从工具等待沙箱开始。第一代最多尝试两次，第二代一次。每次尝试持有独立的沙箱 UUID。模型将 PG 沙箱行、Provision 租约、未返回的请求和 E2B 实例分别保存，允许旧请求在新一代已经就绪后才返回。

```mermaid
sequenceDiagram
    participant W as Tool Worker
    participant PG
    participant E as E2B
    participant M as 租约恢复
    participant R as River 定期扫描
    W->>PG: 绑定本次尝试的 creating 行
    W->>E: 创建，附上 workspace、provision、sandbox UUID
    E-->>W: 返回 provider ID
    Note over W: ID 落库前退出
    M->>PG: 同一事务退役 creating 行并安排重试或失败
    Note over E: 实例仍可能运行，或已超时暂停
    R->>E: 分页查找带标记的 running 和 paused 实例
    R->>PG: 加锁确认归属和退役条件
    PG-->>R: 已退役，允许清理
    R->>E: 按 provider ID 删除，失败下轮重试
```

| 动作 | 范围 |
| --- | --- |
| `bindRow`、`sendCreate`、`created` | 领取与绑定合并，发出 E2B 请求另作一步。外部创建成功独立发生，即使 Worker 已经退出也可能生效 |
| `record`、`complete` | 首次登记外部 ID 和最终提交分开。最终事务将沙箱改为 running、Provision 改为 ready、释放同代等待工具 |
| `crash`、`expire`、`recover` | 丢失本地响应、租约到期和恢复是独立步骤。租约恢复与旧 creating 行退役同事务。即使从未发出外部请求，下一代也能绑定 |
| `pause`、`sweep`、`cleanupFailed`、`kill` | 暂停保留外部资源。扫描可重新发现尚未登记 ID 的实例。允许一次清理失败后丢失本地清理任务 |
| `remove`、`nextGeneration` | 移除会话使当前创建失效。上一代失败或已就绪沙箱正常停止后可开始下一代 |

[反例与回归](../../../specs/cloud-harness/sandboxScenarios.qnt)保留四种旧行为。旧恢复流程先提交 Provision 失败，若回收进程随即退出，只有 PG 行、没有 E2B 实例的沙箱会挡住下一代绑定。没有关联标记时，创建后崩溃会留下无法定位的实例。跳过写入条件会复活上一轮已退役的沙箱。允许过期续租会使已经失效的 Worker 重新获得写权限。

`safe` 检查退役实例可找回、旧尝试无法回写、每代至多释放一次、至多一个 PG running 沙箱，且清理不能命中它。`progress` 要求最终就绪、失败或取消，所有外部请求有结果，剩下的外部资源与 PG 运行记录一致。重试过程中允许新旧外部实例短暂并存。模型采用整体弱公平，假设外部请求最终结束、元数据可查询、定时扫描和删除最终成功。未模拟真实时间、多个租户、无界重试、按工具逐条派发或外部副作用恰好一次。

- `just model-verify` 执行场景并穷举可达状态。
- `go test ./internal/runtime/e2bruntime -run 'Test(VisitProvisionSandboxes|ProvisionDiscoveryAfterClientRestart)' -count=1` 使用本地 HTTP 服务验证 E2B SDK 的创建、分页、重建客户端后发现和删除。
- `just test-integration ./internal/db -run '^TestHarnessSandboxProvision.*Postgres$' -v` 使用隔离 PostgreSQL 验证超时恢复、迟到写入、错配 ID、会话删除、重复回收和代际隔离。

## 回合、工具与调度的分模型检查

下表按验证顺序列出其余模型。每个模型使用同目录的 `<模型名>Scenarios.qnt` 重放固定交错。负向测试显式关闭一项保护，并要求观察到不变量失败。只有正常协议进入 TLC 的 `step`。负向测试说明模型能检测该错误，是否存在对应线上缺陷还需要检查实现和复现。

| 模型 | 交错与检查 | 对应实现 |
| --- | --- | --- |
| [turnQueue](../../../specs/cloud-harness/turnQueue.qnt) | 两个线程各三个已排队输入。每个线程只展开队首，检查错序领取、旧提交、中断推进、挂起时另一线程独立运行及丢失即时通知后的维护重扫 | [队首条件](../../../internal/db/harness_turn_mapper.xml) |
| [queueCancel](../../../specs/cloud-harness/queueCancel.qnt) | 同一根线程两个输入与至多一次中断。检查旧发布快照、重投、旧租约提交不会复活 A 或阻塞 B，队首推进后可从 PG 重扫 | [中断事务](../../../internal/db/harness_interrupt.go)、[空闲判定](../../../internal/db/session_event_state.go) |
| [toolExecution](../../../specs/cloud-harness/toolExecution.qnt) | 单次非幂等工具调用。分开持久受理、Execute Ack、派发、开始、外部副作用、接收响应、结果暂存、终态事件与结算。派发后尚未运行可重排，运行后失联进入 lost。检查提前 Ack、未知结果盲重试、重复终态事件、迟到 OAuth 与审计覆盖。见[跨系统重放](cloud-harness-trace-conformance.md#p2-toolexecution-重放) | [调用租约与终态](../../../internal/db/sandbox_tool_calls.go) |
| [cancellation](../../../specs/cloud-harness/cancellation.qnt) | 以一次中断与执行授权、迟到工具结果、排队唤醒及最终提交竞争。控制通知可丢失。会话归档、终止或删除发生在回合终态后，不能借旧票据复活 | [中断决策](../../../internal/cloudharness/transition_interrupt.go)、[会话移除](../../../internal/db/session_removal.go) |
| [approvalExecution](../../../specs/cloud-harness/approvalExecution.qnt) | 一批两个可并行读取的工具，第二个等待审批。检查审批输家、跨回合旧决定、过期派发快照、同批非当前工具取消、迟到启动和已启动操作的真实结果 | [审批](../../../internal/db/harness_choices.go)、[中断](../../../internal/db/harness_interrupt.go)、[沙箱调用](../../../internal/db/sandbox_tool_calls.go) |
| [subagentWake](../../../specs/cloud-harness/subagentWake.qnt) | 子代理和同批异步 Read 竞争最后一次结算。区分原投递继续、工具唤醒和子代理唤醒，检查模型启动前的策略拒绝、迟到挂起、重复领取及父回合中断 | [子代理结算](../../../internal/db/harness_subagents.go)、[工具事件](../../../internal/db/harness_tool_events.go) |
| [subagent](../../../specs/cloud-harness/subagent.qnt) | 两个子任务在父任务进入等待前后完成、失败或中断。检查最后一份结果触发唤醒、挂起前复查、父任务取消后的迟到回流和至多一次恢复 | [父子委派](../../../internal/db/harness_subagents.go) |
| [approval](../../../specs/cloud-harness/approval.qnt) | 两个响应者竞争同一选择，旧响应可跨越两个回合。检查首个决定生效、拒绝和中断后不可执行、授权不能跨回合转移。选择内容抽象成允许或拒绝 | [审批和派发](../../../internal/db/cloud_harness_mapper.xml) |
| [budgetHarness](../../../specs/cloud-harness/budgetHarness.qnt) | 单回合预算拒绝与提额的两种顺序，检查重试计数、旧投递和旧租约、迟到触顶及在途提交 | [预算与回合重放](cloud-harness-trace-conformance.md#p3-预算与回合重放) |
| [budget](../../../specs/cloud-harness/budget.qnt) | 两个线程共享一个费用上限，每个请求消耗一个抽象单位。请求后计费，已开始请求允许超额完成。检查重复结束事件、触顶后拒绝新请求、上调额度与等待落库之间的竞态及唤醒 | [预算契约](session-budget.md)、[挂起与复查](../../../internal/db/cloud_harness_turns.go) |
| [requestCrash](../../../specs/cloud-harness/requestCrash.qnt) | 请求启动、发送、响应、结算和确认之间的崩溃，验证已持久化用量的恢复、幂等与预算准入 | [请求崩溃重放](cloud-harness-trace-conformance.md#p4-模型请求崩溃) |
| [softBudget](../../../specs/cloud-harness/softBudget.qnt) | 并发结算与首次发送、短重试、延迟重试、崩溃和换代的交错。检查重新准入和失租后的挂起与释放 | [软预算验证](session-budget.md#软预算验证)、[Go 重放](cloud-harness-trace-conformance.md#p4-软预算与-worker-换代) |
| [compactionQueue](../../../specs/cloud-harness/compactionQueue.qnt) | 两个主回合竞争同一线程，检查压缩换代、旧摘要迟到、续跑前中断、三次失败与后继派发 | [压缩和队列重放](cloud-harness-trace-conformance.md#p3-压缩和队列重放) |
| [compaction](../../../specs/cloud-harness/compaction.qnt) | 历史以工具调用和结果组成的前缀表示。允许一次换代、旧摘要迟到和新输入入队。检查调用与结果不拆分，摘要覆盖范围与快照一致，成功后继续或结束，失败耗尽后释放队首 | [压缩事务](../../../internal/db/harness_compaction.go) |
| [ledger](../../../specs/cloud-harness/ledger.qnt) | 两次发送尝试，检查冻结单价、累计用量、差额守恒、失租和预算门禁 | [Token 账本](cloud-harness-llm-ledger.md#协议验证) |
| [usageRollup](../../../specs/cloud-harness/usageRollup.qnt) | 一个开始事件、两个结束事件，交错检查迟到、回放、时间修正、删除与重建 | [会话用量汇总](cloud-harness-llm-ledger.md#会话用量汇总) |
| [metering](../../../specs/cloud-harness/metering.qnt) | 一次计费失败与一次重试。检查系统单价与用量、结算回滚、重复结束、触顶标记延迟与提额竞争 | [模型请求与用量结算](cloud-harness-trace-conformance.md#p4-模型请求与用量结算) |
| [renewal](../../../specs/cloud-harness/renewal.qnt) | 一次续租回滚、响应丢失或等锁跨过租约截止时间，至多一次接管。检查两份租约、旧请求迟到结果及新旧启动重叠时的唯一回复 | [续租与接管](cloud-harness-trace-conformance.md#p4-续租与接管) |
| [commitUnknown](../../../specs/cloud-harness/commitUnknown.qnt) | 一次领取和一次结果写入分别允许回滚或提交后丢失响应。检查未启动补偿只退一次、回滚后复用 epoch 的新租约受保护、重投不重复回复 | [提交结果未知](cloud-harness-trace-conformance.md#p4-提交结果未知) |
| [shardOutbox](../../../specs/cloud-harness/shardOutbox.qnt) | 两个 Worker 的成员视图交错，覆盖发布回写前退出、去重窗口过期、延迟重试、旧租约结果与接管提交 | [分片交接与发布重放](cloud-harness-trace-conformance.md#p3-分片交接与发布重放) |
| [shardOwnership](../../../specs/cloud-harness/shardOwnership.qnt) | 三个 Worker、两个代表性分片。成员依次经历心跳失效、新成员加入和旧成员回归。各 Worker 独立刷新视图，允许短暂无人或多人拉取。视图收敛后每片只有一个拉取者，旧租约的迟到提交不能覆盖接管结果 | [成员视图和分片](../../../internal/harnessworker/affinity.go) |

```mermaid
flowchart LR
    Q[队首派发] --> R[回合执行]
    R --> A[审批或选择]
    A --> T[工具派发及执行]
    T --> S[等待沙箱]
    S --> T
    T --> W[结果与唤醒]
    R --> D[子任务委派]
    D --> W
    W --> R
    R --> B[预算挂起]
    B --> R
    R --> C[历史压缩]
    C --> R
    R --> F[结束或中断]
    F --> Q
```

图中的边是不同模型之间的约定。各模型独立检查，不穷举整张图的笛卡尔积。预算模型假设需要时最终上调额度，等待中的外部操作最终有结果或进入失败路径。分片模型使用固定的相对分数抽象 rendezvous hash，成员变化次数有界，PG 领取与拉取合并，租约与分片视图分别变化。未验证真实心跳时间、32 片散列分布、任意深度的委派、外部系统恰好一次执行或 Go 代码与模型的逐步一致性。

沙箱双崩溃反例由 `TestHarnessSandboxProvisionRecoveryGapPostgres` 重放。测试构造已过期且剩余预算不足的尝试，恢复事务返回后跳过所有外部回调，直接验证第二代可以绑定。另用 `TestHarnessSandboxProvisionRecoveryKillPostgres` 验证外部 ID 已登记时仍会进入提交后的清理路径。
