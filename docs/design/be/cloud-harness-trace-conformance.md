# Cloud Harness 轨迹一致性测试

目前可导出 25 个[协议模型](cloud-harness-protocol-model.md)的随机 ITF 轨迹，另有 stickyDispatch 的 3 条固定轨迹。P1 用 9 条固定轨迹重放 sandbox 和 toolWake。P2 已接入 6 条 Outbox、10 条 ToolExecution 和 10 条主回合固定轨迹，使用嵌入式 JetStream、可终止的子进程和本地 HTTP 替身。P3 已接入队列与取消的 23 条、审批与执行的 9 条、子代理与异步工具的 10 条、预算与回合的 8 条、压缩与队列的 10 条、旧分片交接与发布的 9 条兼容轨迹，以及六组并发事务测试。P4 增加提交结果未知的 7 条、续租与接管的 8 条、用量结算的 7 条、软预算的 17 条和模型请求崩溃的 14 条固定轨迹，在预算恢复、队列中断、提交结果未知、续租和用量结算五个模型上搜索双事务交错，并自动缩减状态偏差。

[Token 账本](cloud-harness-llm-ledger.md#协议验证)的 ledger 和 usageRollup 模型仅导出抽象 ITF 轨迹。用量汇总另有 PostgreSQL 测试逐步对照全量查询。metering 模型重放公开计量和预算事务。softBudget 模型重放 Worker 直连发送、准入、结算与换代。

## 本地运行

| 命令 | 行为 |
| --- | --- |
| `just model-search` | 从预算、队列、提交结果未知、续租和用量结算五个模型提取可交换执行顺序的动作对，逐一串行重放、插入迟到动作并发起并发竞争 |
| `just model-search-calibrate` | 通过 Go overlay 恢复历史预算计数错误，验证缩减和再次复现 |
| `just model-search-replay <path>` | 用当前实现重放搜索目录中的 `minimum.json` 或单个有编号的计划文件 |
| `just model-traces-check` | 运行 Node 解析测试，在新目录执行 Quint 固定场景，核对[语料](../../../internal/db/testdata/harness)的文件清单和内容 |
| `just model-traces-update` | 修改模型或命令序列后显式刷新语料，审查差异后保留 |
| `just model-traces` | 每模型生成 64 条随机轨迹，保存原始 ITF、模型和标准化 JSON，打印可重放样本命令 |
| `just model-traces-pg` | 要求设置隔离库 `TEST_MIGRATION_DATABASE_URL`。先运行每个模型的固定回归，再运行可选的 `HARNESS_TRACE_DIR` 绝对路径下对应模型的样本 |
| `just model-traces-outbox` | 只重放 Outbox，使用隔离 PostgreSQL 和本机临时 JetStream |
| `just model-traces-transcript-segments` | 在隔离 PostgreSQL 上重放 8 条 Transcript 封段与清理固定轨迹（使用 `harnesstranscript.Service` 与 `fakeSegmentStore`），可用 `HARNESS_TRACE_DIR` 追加随机 MBT 轨迹 |
| `just model-traces-execution` | 重放工具执行轨迹并运行迟到 OAuth、并发对象结果的 PG 回归 |
| `just model-traces-main` | 重放主回合，并验证策略拒绝、启动前终态保护和重试状态恢复 |
| `just model-traces-sticky` | 在隔离 PG 重放 3 条固定轨迹，使用 miniredis、嵌入式 NATS 和可终止的直投接收子进程 |
| `just model-traces-shard-outbox` | 用隔离 PG、嵌入式 JetStream 和两个独立连接检查模拟交接、发布回写和接管提交 |
| `just model-traces-compaction-queue` | 检查压缩和后继输入的派发顺序，并让工具结果压缩与用户中断并发提交 |
| `just model-traces-budget-harness` | 重放预算触顶、回合挂起和恢复，并发执行挂起与提额或移除预算 |
| `just model-traces-subagent-wake` | 重放子代理与异步工具的完成顺序，并发提交子代理拒绝和 Read 结果 |
| `just model-traces-approval-execution` | 重放审批与执行，并让允许和拒绝并发争用同一审批 |
| `just model-traces-request-crash` | 在隔离 PostgreSQL 上重放 14 条请求崩溃轨迹和 5 项恢复回归，可用 HARNESS_TRACE_DIR 追加随机轨迹 |
| `just model-traces-soft-budget` | 串行运行预算挂起等锁过期测试和 17 条软预算轨迹，可用 HARNESS_TRACE_DIR 追加生成样本 |
| `just model-traces-metering` | 重放高价、免费、普通单价和重复结算，核对未写触顶标记时的请求门禁及外置事件摘要 |
| `just model-traces-renewal` | 重放心跳结果未知、等锁过期和接管，检查过期目标、启动和完成时的权限 |
| `just model-traces-commit-unknown` | 重放领取与结果写入的未知提交结果，检查重试计数、令牌隔离和补偿等待原事务结束 |
| `just model-traces-queue-cancel` | 重放 queueCancel，并发提交第一个回合和用户中断，检查两种合法结果 |
| `just model-traces-calibrate` | 先跑正常 PG 回归，再用 Go overlay 分别注入沙箱、混合工具、旧唤醒回写、迟到 OAuth、盲重试、冲突审计覆盖、启动前拒绝失败、重试丢失、中断后未恢复运行、漏取消同批调用、子代理拒绝失败、漏唤醒父回合、预算拒绝后未退还尝试次数、摘要越界和刷新后分片重叠，以及预算挂起失租、失租后释放和结束帧后用量覆盖、漏补记和正常提交未绑定共二十个错误变体。旧唤醒回写变体同时检查 Outbox 和 Sticky 换代，后者必须在第 5 步发现新唤醒被清除。必须命中指定的首个分歧，跳过或编译失败均不计成功 |

[导出器](../../../scripts/harness-traces.mjs)把每次运行放在 `tmp/harness-traces/` 的独立目录。随机探索固定 seed 42、最多 24 步。每个可重放模型按新增的相邻动作对贪心挑选最多 4 条，平局优先较长者。沙箱在 `remove` 或从 ready 进入下一代前截断，文件名标为 `-prefix`，控制台单列未支持边界。完整轨迹保留在上级运行目录。初次样本中的 64 条沙箱轨迹全都触及 remove，必须保留定向回归覆盖完成和跨代恢复。

P1 只执行真实 Go 与 PostgreSQL 交互。沙箱远端请求、回复、暂停、清理和工具消息 Ack 用进程内记录模拟。每条轨迹重建隔离 fixture，每次动作返回后重新读取数据库。不会启动 E2B、JetStream 或 Worker 进程。崩溃模拟丢弃本地工作状态，租约用 fixture 直接置为过期。领取和绑定之间的进程退出、真实服务重启和重叠事务尚未覆盖。

## Transcript 封段与清理重放

[模型](../../../specs/cloud-harness/transcriptSegments.qnt)为 MBT 导出的动作歧义补充了 `uploadOk`、`uploadCorrupt`、`expireCrashed` 与 `expireSlow` 包装动作，并固定 8 条覆盖全部核心路径的轨迹语料（`happyPath`、`discardFallback`、`corruptRecovery`、`crashTakeover`、`staleAttach`、`atomicExport`、`pruneContention`、`sessionDeleteGc`，共 146 个不同转移）。

[重放器](../../../internal/harnesstranscript/trace_conformance_postgres_test.go)为每条轨迹创建隔离 PostgreSQL schema 与内存对象存储替身 `fakeSegmentStore`，直接调用生产 `SaveCompactionSummary`、`RecordHarnessModelEvents`（触发 `discardUnvalidatedHarnessHistory`）、`RegisterHarnessSegment`、`uploadSegment`、`readAndDecodeSegment`、`abandonSegment`、`attachSegment`、`TakeOverHarnessSegment`、`FindHarnessPruneState`、`verifyPruneSegmentOverlap`、`PruneHarnessEntries`、`DeleteSession` 与 `LoadHarnessTranscriptSnapshot`。每步重新读取数据库和对象替身校验 25 项完整投影状态。

- 不绕过 `harness_conversation_history` 的 `append-only` 触发器：每条追加消息按 PostgreSQL 实际生成的 `created_at` / `latest_message_at` 建立到模型序号的映射，并将 `svc.now` 推进 8 天以通过 `PruneMinAge` 校验。
- `deleteSession` 在调用真实 `DeleteSession` 前将 `sessions.status` 置为 `terminated`（满足云端 Harness 会话删除前须非 `running` 的前置条件），观测端以 `deleted_at IS NULL` 判断会话存活并同步保留删除后在途 `exportFinish` 的 `lastExport` 结果。
- `gc` 直接删除对象替身条目与 `harness_transcript_segments` 行，模拟 `cleanup/worker.go` 的清理效果；未启动后台 River/S3 进程，也未覆盖真实时钟与跨节点锁竞争。

已实测通过全部 8 条固定轨迹与 `seed=42` 生成的全部 64 条随机 MBT 轨迹（共 72 条，耗时 68.082s）。

## P4 模型请求崩溃

[模型](../../../specs/cloud-harness/requestCrash.qnt)限定一个回合、最多两代 Worker、每代一次发送。每个输入 Token 计 2 美分，预算 8 美分。完整响应含 3 个输入 Token。重复的累计帧不能重复计费。接管后允许请求完成且重投最终送达，或失租后停止重试并由恢复任务收尾。在弱公平假设下，终态无待结算证据，公开 Token 等于持久化的累计值。

[重放器](../../../internal/harnessworker/request_crash_postgres_test.go)通过直连账本，逐步读取 PG 的 worker_epoch、回合状态、请求起止事件、首笔尝试状态、已持久化用量、待处理数、公开用量和费用。HTTP 替身统计真实收包次数。模拟崩溃时放弃收尾，令租约过期，再由新的 Worker 领取。确认调用真实 runWork 和测试消息对象，不启动 JetStream 或终止操作系统进程。

| 窗口 | 预期 |
| --- | --- |
| beforeSend | 已写入启动事件，尚无 HTTP 请求和费用 |
| disconnect | 响应体未交付，取消请求后尝试状态为 unknown |
| loseBuffered | 持有尝试行锁使观察写入超时，确认内存中的 3 个 Token 后放弃结算。首笔状态保留 started |
| loseUsage | 响应已写入账本，公开事务前崩溃。接管时补记第一笔，第二次完成后合计 6 个 Token、12 美分 |
| switchWorker → late | 旧响应可持久化证据，回合提交被 epoch 拒绝，恢复只写入用量 |
| partial | 流式中断已读 1 个 Token，先延迟重投并结算，再由新 Worker 结算 3 个 Token，总计 8 美分 |
| trailing | 结束帧后的 usage 不得更改已确认的计数。移除同一批读取内的终态检查后，负向校准在第 2 步看到 0 个 Token |
| commit → redeliver | 公开事务提交后跳过原消息确认，重投只确认一次，发送数和结束事件数保持不变 |
| sweep | 4 个并发恢复者处理同一会话，再重放一次。有效租约仍存在时不得提前结算，正常结束后不得重复结算 |
| abandon | 无新请求或重投时，后台独立完成结算 |
| improve | 1 个 Token 已结算，后来补齐为 3 个。原记录仅增加 2 个 Token，价格使用启动快照 |

TestHarnessTokenRecoveryPostgres 另行注入 usage_records 约束失败、补记恰好触顶、续租持锁、无重投时启动后台恢复和两次付费发送共用一个 StartID。负向校准分别移除补记和正常结算绑定，要求 lostSweepTest 第 4 步与 afterCommitTest 第 3 步检测到遗留的待结算记录。

## P4 软预算与 Worker 换代

[模型](../../../specs/cloud-harness/softBudget.qnt)的上限为 8 美分，每个输入 Token 计 2 美分。独立的在途请求结算 4 个 Token 时可恰好触顶。主请求最多发送两次。允许第一次失败后结算 1 个 Token 并延迟投递，或未返回用量时在同一请求内短重试。正常完成返回 3 个 Token。短重试复用 StartID，延迟投递即使仍由同一 Worker 处理也必须重新领取、增加 epoch 和创建新请求。

[重放器](../../../internal/harnessworker/soft_budget_postgres_test.go)对每条轨迹建立隔离 PostgreSQL schema，通过真实 Worker 直连客户端、Code Session 服务与会话事件处理器发送、结算并检查预算。HTTP 替身收到请求后先返回响应头，由后续动作交付响应体。另一个在途请求通过追加结束事件模拟，可刻意推迟触顶标记。模型把发布层在结束或拒绝后同步执行的预算复核纳入对应动作。

- 每步从 PG 核对两份租约、epoch、回合状态、预算标记、开始和结束事件、各请求 Token、费用及 usage_records。对照实际 HTTP 收包数和成功通过准入检查的次数。驱动记录尝试阶段、发送时已提交的费用、未知响应和回放结果。
- `crash` 取消未读响应、放弃本地收尾并将租约置为过期。新 Worker 使用新的服务和调用对象，旧对象只用于验证迟到操作。旧结算因失租或终态回合已清理被拒绝，账本必须保持不变。没有可恢复用量时不猜测 Token。
- `loseAtPark` 在拒绝发送和挂起之间使模型租约失效。旧 Worker 不能确认投递、挂起或释放回合。当前执行租约到期后，新 Worker 接管并重新检查预算。另有 [PG 锁等待测试](../../../internal/db/harness_renewal_postgres_test.go)在确认线程行锁存在等待者后使两份租约过期。
- 负向校准分别移除挂起前的租约检查和失租后的释放保护。前者会错误确认消息，后者会把回合改为 pending。两个变体均须在 `lostAtParkTest` 第 5 步暴露偏差。

测试驱动直接安排短重试与延迟投递，消息确认使用进程内替身。没有启动 JetStream 或真实模型服务，也没有杀死 Worker 进程。两个 Go 包的 PG 测试串行执行，避免在同一个隔离数据库上并发初始化扩展。

## P4 模型请求与用量结算

[模型](../../../specs/cloud-harness/metering.qnt)从一个已启动、预算 50 美分的请求开始。首个请求失败但有 1000 个输入 token，按每百万输入 token 1000、0、10 美元的系统单价分别记 100、0 和 1 美分。最多一次事务回滚、一次重复结束、一次提额至 200 美分和一次成功重试。假设后续事务可成功、受阻时最终提额。负向场景分别模拟漏记高价用量、免费被收费、超预算启动和重复入账。

[重放器](../../../internal/db/harness_metering_postgres_test.go)调用真实 PG 事务，检查每一步的请求开始数、结束数、输入 token、已结算记录数、分析金额、预算金额及重试标识。故意省略第一次结束后单独执行的触顶通知，验证重试仍会被已提交费用拦下。blocked 表示启动被拒，提额后直接重试启动。挂起、唤醒和消息投递另由 budgetHarness 模型覆盖。这里的金额均为整美分，未模拟外部供应商账单、任意次数重试或真实断网。

Worker 单测使用本地 HTTP 响应重放曾被内联重试覆盖的 10 个输入和 3 个输出 token。另测直连响应尾部、错误响应、取消清理及费用字段不能由外部 JSON 注入。详见[预算与计费](session-budget.md#cloud-harness-计量与预算恢复)。

## P4 续租与接管

[模型](../../../specs/cloud-harness/renewal.qnt)从旧 Worker 已登记一次请求启动开始。续租可提交后丢失响应、回滚或等锁到期。前两种情况下，原租约仍有效时其他 Worker 不能领取。旧 Worker 可以在有效期内完成，也可以释放或等租约过期。接管后，新 Worker 可以在旧请求返回之前再次启动。旧心跳与旧回复都不得改变接管后的执行状态。模型仅允许一次接管，假设后续动作最终推进。

[数据库重放](../../../internal/db/harness_renewal_postgres_test.go)在真实事务结束后注入相同的超时。等锁测试先锁住线程行，用 `pg_blocking_pids` 确认另一连接正在等待，再把两份截止时间设为当前语句时间并提交。旧实现以事务开始时间判断，导致等锁后的续租、模型启动和完成均可能成功。单独的回归还验证过期的目标时间不能让有效租约提前失效。

每步比对两份租约的截止时间、epoch、启动次数、回复、空闲和用量事件。启动表示数据库接受请求，旧请求的结束由重放动作驱动。测试没有向供应商发起付费请求，也没有模拟网络断连或真实账单。两次启动只产生一份终态事件仍可能对应两次外部执行。

## P4 提交结果未知

[模型](../../../specs/cloud-harness/commitUnknown.qnt)从单个排队输入开始。[重放器](../../../internal/db/harness_commit_unknown_postgres_test.go)在隔离 PostgreSQL 上执行真实领取或结束事务的回调，明确提交或回滚，随后为两种结果返回相同的模拟超时。领取补偿使用原令牌和租约。写入结果未知时读回当前状态，已完成就验证重投不能再领取，仍在运行则释放并重试。每步核对租约、epoch、尝试次数、队列项以及启动、回复、用量和空闲事件。模型中的 ack 以终态重投检查代替。

旧实现的最短偏差为 `claimLost → resolveClaim`。补偿成功后 epoch 为 1，attempts 应为 0，实际为 1。连续两次这样的停机会让首次模型失败就耗尽三次机会。回归还验证已有一次真实失败时再补偿仍保留该次失败。

模型最多一次重复补偿和一次写入回滚后的重试，假设补偿在原租约有效时执行、后续事务可成功。测试直接调用数据库补偿方法，未模拟驱动断网或启动 Worker。生产入口仍只对符合条件的停机取消执行该补偿，普通超时策略不变。

## P4 双事务搜索与反例缩减

三个搜索入口均需设置指向隔离 PostgreSQL 的 `TEST_MIGRATION_DATABASE_URL`。每次运行在 `tmp/harness-traces/.search-*` 生成独立目录并输出路径。每次重放使用新的 Go 测试进程和数据库 fixture。搜索期间仅复用同一次编译的测试二进制，结束后删除。

[搜索器](../../../scripts/harness-search.mjs)合并固定轨迹和每个模型 64 条随机轨迹（seed 42，最多 24 步）。以完整前态和动作查找后态，遇到歧义或缺少要求的窗口即失败。只有同一前态下两种顺序都存在，才能生成并发计划。串行路径还逐个尝试插入一次迟到触顶、旧投递、重复补偿、旧心跳或结算回滚，保留有合法后态的路径。

| 模型 | 动作对 | 如何核对执行顺序 |
| --- | --- | --- |
| metering | 重试与提额、重复结束与新请求提交 | 根据重试是否被拒核对串行结果，迟到结束不能改变账本或用量 |
| renewal | 旧心跳与接管、迟到回复与新提交 | 两种顺序均必须拒绝旧动作，并保留新租约或唯一终态 |
| commitUnknown | 旧领取回滚后的补偿与新领取、补偿与新模型启动 | 两种顺序的最终投影相同。即使复用 epoch，旧令牌也无法释放新租约或退回次数 |
| budgetHarness | 启动与触顶、启动与提额 | 按模型请求是否被预算拒绝，选择对应的串行后态 |
| budgetHarness | 挂起与提额 | 按挂起事务是否进入等待状态，检查尝试次数与唤醒 |
| queueCancel | 提交与中断 | 按提交是否因旧 epoch 被拒绝，核对回复数和被中断的回合 |
| queueCancel | 发布回写与中断 | 两种顺序的最终投影相同。排队输入还没有持有租约的 Worker，无需发出取消信号 |

[并发适配器](../../../internal/db/harness_schedule_postgres_test.go)先逐步核对公共前缀，再通过通道同时放行两个操作。每个计划调度一次，记录操作结果推断的顺序及最终投影。屏障控制调用起点，数据库决定实际加锁顺序。两次串行执行可分别验证两种结果，并发调度不保证命中两种顺序。

首次状态偏差会保留对应的编号计划、日志和 `failure.json`。缩减固定失败动作或并发动作对，去除失败后的后缀，再按长度从短到长枚举前缀子序列。每个候选重新走模型状态图，重新计算预期，并在新 fixture 上比对动作、差异字段及其期望值和实际值。再次复现后写入 `minimum.json`。最短性限于已采集图中的原轨迹子序列。编译错误、跳过、未运行目标测试、超时、事务报错或不稳定复现均不能通过校准。

校准样例从 9 个动作缩到 `reach → start → raiseLimit → park`。历史变体把没有发出的模型请求记作一次尝试，第四步实际为 1、预期为 0。用正常实现重放同一文件应通过。当前仅覆盖上述无参数动作对及状态投影偏差，多事务内部暂停点和任意运行时异常的缩减尚未接入。

## Sticky 直投重放

[Go 驱动](../../../internal/db/harness_sticky_dispatch_postgres_test.go)从真实租约过期后生成的第一代 `turn_recovery` 唤醒开始，扣除准备阶段的 epoch。它用测试时钟条件将首次维护推迟，允许即时直投。发送端走生产 Redis 亲和目录和 Core NATS 请求，目标端用子进程控制接收和回包，父进程驱动生产 PG 领取、模型开始和提交方法。固定轨迹由 `just model-traces-update` 生成，`just model-traces-check` 校验，设置 `HARNESS_TRACE_DIR` 时本模型仍只跑固定轨迹。

| 轨迹 | 故障与断言 |
| --- | --- |
| acceptedCrash | 接收端返回 Accepted，领取前被信号终止。PG 保留唤醒，维护时间到达后经全局队列领取并提交。 |
| lostReply | 子进程收到输入但不回复，发送端超时回退。直投副本先领取，同代重复领取必须返回冲突。 |
| lateReceipt | 第一代直投领取后租约过期，Sweeper 生成第二代输入。延后第一代 PubAck 的 PG 回写，检查新唤醒仍可发布、旧输入无法解析、旧 epoch 提交被拒绝。 |

每步检查 PG 的租约、唤醒、业务时间、回复数量和 JetStream 消息身份。已被当前执行者领取的消息从可领取集合扣除，提交成功后才 Ack。直接接收、回执集合和调用顺序由驱动维护。测试未启动完整 Worker 或维护循环，也没有模拟真实 Redis 网络分区。容量竞争由 [Worker 单测](../../../internal/harnessworker/affinity_test.go)覆盖。

## P3 分片交接与发布重放

这组历史轨迹只保留发布、交接与提交回归。当前路由的验证边界见[协议模型](cloud-harness-protocol-model.md#sticky-直投与全局回退)。

[重放器](../../../internal/db/harness_shard_outbox_postgres_test.go)在测试中模拟新旧拉取者的交接，两个 NATS 连接共享全局持久消费者。发布子进程可在 PubAck 后被终止。若回合仍可派发，重扫快照可在去重窗口内重发，或等到原消息已确认且去重窗口过期再重发。后者产生新消息，必须通过数据库终态确认，不能再调用模型。并发回归在第二次领取后同时提交两个 epoch 的结果，再重放旧快照。负向校准修改重放器的 `owns`，让两个逻辑 Worker 在刷新后都能拉取，要求 `oldOwnerTest` 第 4 步检测到视图未收敛。

成员加入和刷新由命令驱动，直接调整数据库租约时间，缩短测试消费者 AckWait 和去重窗口。外部模型由本地 HTTP 替身响应。检查范围为一次加入、一次换代或延迟重试、一次重扫。未启动生产 Worker 主循环，未验证 KV 心跳失效、跨节点网络分区或多副本选主。活性依赖视图最终刷新、重投可达和后续事务成功。

## P3 压缩和队列重放

[组合模型](../../../specs/cloud-harness/compactionQueue.qnt)从首个回合已领取、第二条输入已排队开始。首回合最多压缩三次，第一次尝试可模拟租约过期，每条轨迹最多保留一个迟到的摘要。最终文本压缩后可放行后继输入。工具调用和结果一起写入历史后才允许压缩，摘要落库后还要完成 `compaction_continue`。在此之前，派发扫描和直接领取都不能越过队首。重试耗尽或中断也要放行后继输入。

[数据库重放](../../../internal/db/harness_compaction_queue_postgres_test.go)使用真实回合事务，直接将两处租约时间置为过期。它检查摘要内容、压缩事件数、覆盖序号、续跑提示数和下一条输入的历史位置。第二个回合提交后，输入序号必须大于摘要覆盖序号。并发回归让工具结果的摘要保存与用户中断竞争。中断先提交时不允许写入摘要，保存先提交时应保留覆盖前三条消息的摘要，两种顺序都应允许第二个回合完成。

负向校准将保存的覆盖序号人为增加 1，要求 `afterToolsTest` 第 3 步报告预期 3、实际 4。工具执行和模型回复使用测试数据，未模拟真实模型生成、消息传输或进程退出。这里的续跑仅指工具结果压缩后的续跑，普通 `turn_continue` 另由独立集成测试覆盖。

## P3 预算与回合重放

[组合模型](../../../specs/cloud-harness/budgetHarness.qnt)从已领取的主回合开始，最多触顶一次、提额一次。模型允许已启动的请求跨过触顶时刻提交。被拒绝的请求必须退还本次领取的尝试次数。先挂起时，恢复事务产生新的唤醒输入，原输入不能再次领取。先提额时，原输入仍可重投。两种路径都要求旧租约不能再次挂起回合。

[PostgreSQL 重放](../../../internal/db/harness_budget_harness_postgres_test.go)用合成的触顶事件调用真实预算事务，逐步比对会话触顶标记、回合状态、尝试次数、epoch 变化、可发布唤醒以及开始和回复事件数。并发测试另检查移除预算和提额后重新启动模型是否恢复会话运行状态。发布只执行数据库回写，未模拟实际计费、供应商请求或消息传输。活性检查假设最终会提额、重投或发布唤醒，且模型调用能完成。

原实现会在 `parkedTest` 的挂起步骤违反数据库 CHECK 约束，在 `raiseFirstTest` 的挂起步骤保留一次未启动请求的尝试次数。负向校准将提额在先的分支改回普通释放，要求第 4 步观测到 `attempts=1`。

## P3 子代理与异步工具重放

[组合模型](../../../specs/cloud-harness/subagentWake.qnt)从父线程已委派子代理并领取同批 Read 开始。子代理可以正常完成、返回终态错误或在模型启动前被拒绝。拒绝时关闭子回合，在父批次中写入失败结果。父线程只有收齐两个结果才能领取下一步模型任务。

| 完成顺序 | 推进方式 |
| --- | --- |
| 子代理先返回，Read 完成时父线程仍在运行 | 原投递继续，不另发唤醒。原工具租约的迟到挂起必须失败 |
| 子代理先返回，Read 完成时父线程已挂起 | Read 结算产生一条 `tool_result` |
| Read 先完成 | 父线程进入 `waiting_subagent`。子代理最后结算时产生一条 `subagent_result` |

[PG 重放器](../../../internal/db/harness_subagent_wake_postgres_test.go)逐步核对父子线程状态、工具结果和待发布唤醒。发布动作直接调用 PG 回写，消费动作检查恢复身份和领取租约，不启动 JetStream。中断后重放旧结果和已发布唤醒，验证父线程无法恢复。另用两个并发事务提交拒绝和 Read 结果，两种顺序都必须只有一个可领取的模型任务。校准要求去掉子代理拒绝标记后在 rejectLast 第 3 步失败，跳过父线程唤醒后在 childWake 第 3 步失败。

[子代理内部工具回归](../../../internal/db/harness_subagents_postgres_test.go)另测子线程自己执行异步 Read。沙箱调用取消后，结算前不能派发恢复消息。工具事件结算后使用新的唤醒 UUID 领取子线程模型任务，子线程报告再唤醒父回合。

## P3 审批与工具执行

[组合模型](../../../specs/cloud-harness/approvalExecution.qnt)让同批两个 Read 共享一次工具调度，第二个需要批准。当前工具指针留在第一个，第二个可以独立提交到沙箱队列。审批通过、解除等待和提升可并行工具在一个事务内完成。`inspect` 保留发布快照，`accept` 重新校验旧回合和工具状态。拒绝不得派发该工具，旧审批不得修改下一回合。对已提交的沙箱调用，中断后的处理取决于实际启动状态。

| 中断发生时 | 重放检查 |
| --- | --- |
| 仍在等待审批或只有发布快照 | 旧决定无效，迟到请求不能创建调用 |
| pending、dispatched | 调用已取消，旧执行者报告 started 也不能让调用重新运行 |
| running | 持久化停止请求。允许停止确认或已经发生的成功结果返回 |
| succeeded | 完成结果保持不变，中断的 Harness 工具记录保留 cancelled |

[PG 重放器](../../../internal/db/harness_approval_execution_postgres_test.go)使用真实审批、派发、领取和报告事务，逐步核对可派发集合、审批决定、Harness 工具与沙箱调用。并发用例检查允许和拒绝只有一方成功。故障校准跳过同批调用的停止操作，必须在 pendingSibling 第 4 步发现沙箱仍为 pending。重放直接调用 DB 接口，没有启动外部执行器，无法证明实际副作用已经停止。

## P3 回合队列与中断

[queueCancel](../../../specs/cloud-harness/queueCancel.qnt) 从同一根线程的两个待处理文本输入 A、B 开始。用户中断按事务执行时的队首生效。测试分别固定两种提交顺序，另用两个并发 Go 调用竞争同一个会话锁。

| 先提交的事务 | A | B | 会话事件 |
| --- | --- | --- | --- |
| 中断 | 已中断，迟到提交必须返回 epoch 不匹配 | 可从 Outbox 重扫，再领取和完成 | 中断时先 idle 再 running，B 完成后再次 idle |
| A 正常完成 | 已完成，只有一条回复 | 随后的中断取消排队中或已领取的 B | B 排队时抑制 A 的普通 idle，中断 B 后 idle |

[PG 重放器](../../../internal/db/harness_queue_cancel_postgres_test.go)逐步查询两条队列记录、输入处理标记、可派发对象、回复归属、会话状态及事件计数。每个公开 idle 对应一条 usage。快照、重投机会和本地票据由驱动保留。旧回合重投直接调用领取方法，控制通知只检查目标，按通知丢失继续尝试提交。这里不启动 JetStream，也不模拟前端发送中断的网络时延。固定轨迹覆盖 34 个状态和 60 条非空转转换，另计初始化。模型变化后应重新对照 TLC 状态数和导出的动作覆盖。负向校准移除中断后下一轮的 running 事件，要求在 cancelWins 第 4 步出现状态分歧。

## P2 主回合重放

[主回合测试](../../../internal/db/harness_main_trace_postgres_test.go)在隔离 PG 创建一个已发布的文本回合。父进程调用生产队列和 DB 方法，按命令切换两个逻辑 Worker，子进程请求本地模型替身并持有响应。`crash` 杀死子进程，`expire` 使 PG 租约过期，`redeliver` 和 `wake` 从同一消费者等待 AckWait 或 NakWithDelay 后的真实重投。提交后丢 Ack 用暂缓确认模拟。下一位消费者和故障预算由驱动维护，不启动完整 Worker 服务。随机轨迹遇到 `parkTool` 或 `parkBudget` 时仅选择此前的前缀。

| 轨迹 | 逐步核对的结果 |
| --- | --- |
| responseCrash、staleCommit、staleAfterCommit、expiredCommit | 外部成功响应可以出现两次。旧租约提交失败，PG 只保留一条回复 |
| lostAck、busyTakeover | 终态重投不增加 epoch，忙时不能确认消息 |
| delayedRetry、lostNak | 延迟或丢失 Nak 后，新持有者从 PG 恢复重试次数 |
| rejected、staleReject | 当前租约可在模型启动前拒绝，旧租约不能拒绝，不产生模型回复 |

每一步读取线程 epoch、租约、重试、队首和事件计数，并检查 Stream 中的消息数。每个终态须有且仅有一条 `session.usage` 和一条 `session.status_idle`。外部响应计数来自 HTTP 替身，不覆盖供应商账单。负向校准分别要求在 rejected 第 2 步和 delayedRetry 第 6 步报告分歧。

## P2 Outbox 重放

[集成测试](../../../internal/db/harness_outbox_trace_postgres_test.go)复用混合工具 fixture。每次进程内续跑都从下一任务读取 `InputUUID`，沿用原 Turn UUID 或前一次唤醒 UUID 会被 PG 拒绝。A 结算生成第一代 wake，唤醒内联 B。B 提交结果后等待 C，C 结算产生第二代 wake，唤醒模型。两个输入 UUID 必须不同。每条轨迹独享 PG schema、仅绑定 loopback 的 NATS Server 和临时文件存储。子进程通过 stdin 接收唤醒快照和调度指令，不传数据库连接串。

```mermaid
sequenceDiagram
    participant P as 调度器
    participant D as PostgreSQL
    participant W as 发布子进程
    participant J as JetStream
    P->>D: scan 读取待发布快照
    P->>W: 启动进程并绑定生产队列
    W->>J: accept 发布带去重 ID 的唤醒
    J-->>W: 网络读屏障截住返回数据
    P->>J: 按序号读取消息和去重 ID
    P->>W: pubAck 释放屏障
    W-->>P: 生产发送方法返回成功
    P->>D: mark 按原输入 UUID 回写
    P->>J: 拉取实际投递
    P->>D: commit 领取并推进任务
    P->>J: ack 双向确认
```

图中是正常顺序。固定轨迹还覆盖扫描后发送前杀进程、入队后确认前杀进程、确认后回写前杀进程、两个发布者同时扫描、旧回写跨代迟到和去重过期后同代两份消息。崩溃要求子进程实际被信号终止。过期通过暂时缩短当前 Stream 的去重窗口实现，另发一个独立探针，直到相同 ID 被重新接受才移除探针并恢复窗口。探针不匹配全局工作队列的消费过滤器。

每步读取 PG 的待发布项、B 的结果、模型任务状态，并枚举 Stream 中仍保存的消息，检查作用域、输入 UUID、去重键及每代数量。第二代提交只表示模型任务已领取，确认前再尝试重复领取，必须被现有租约拒绝。发布者阶段来自进程屏障，seen 是按接受与过期事件记录的历史。真实发布调用为 `Queue.InputSender`，调度器直接执行扫描、回写、消费和 DoubleAck。未启动完整的后台扫描循环、模型调用或生产 Worker 主程序。Ack 和 Mark 相对顺序由轨迹指定，无法据此证明线上调用顺序始终正确。

`just model-traces` 输出的运行目录中，`pg` 子目录只含选出的样本。要重放全部 64 条 Outbox 随机轨迹，设置 `HARNESS_TRACE_DIR` 为该运行目录的绝对路径，再执行 `just model-traces-outbox`。各次运行的 `outbox/coverage.json` 按轨迹统计发送前、确认前、回写前崩溃，跨代旧回写，同代多份消息，确认消费后再次发布和达到 done 的数量。每条轨迹可以命中多个窗口，同一窗口最多计一次。统计来自模型，只有 PG 重放成功才确认实际命中。固定集要求每个窗口至少命中一次，所有轨迹完成。随机轨迹可能在第 24 步截断，逐步一致不代表终态已完成。校准脚本让旧发布者误用当前唤醒 ID，要求 staleMark 第 7 步发现第二代 pending 消失。

## P2 ToolExecution 重放

[执行测试](../../../internal/db/harness_execution_trace_postgres_test.go)将一次非幂等调用拆成独立调度的动作。父进程持有隔离 PostgreSQL、嵌入式 JetStream 和仅监听本机的 HTTP 服务。工具子进程通过管道接收指令，向服务发出请求，在收到响应后等待父进程决定持久化或终止。父进程只在服务确认已计数后才完成 execute，只有 receive 才释放 HTTP 响应。因此杀进程不会抹去外部调用记录，也不会依赖休眠来碰撞时序。

```mermaid
sequenceDiagram
    participant J as JetStream
    participant P as 父进程
    participant D as PostgreSQL
    participant W as 工具子进程
    participant H as HTTP 工具替身
    J->>P: ToolExecute
    P->>D: accept 持久受理
    P->>J: ack 确认执行消息
    P->>D: dispatch 领取并递增 attempt
    P->>W: 启动
    P->>D: begin 确认 started
    W->>H: execute 独立计数
    H-->>W: receive 释放响应
    W-->>P: 返回结果
    P->>D: persist 暂存结果并进入 finalizing
    P->>D: 结束后处理
    P->>J: publish 终态事件
    J-->>P: consume
    P->>D: 结算并核对唤醒 UUID
    P->>J: DoubleAck
```

- 派发后未开始时杀进程，测试使租约过期并调用真实 Sweep。重新领取必须产生新 attempt，旧 attempt 的 started 必须被拒绝。
- 开始后失联，无论外部服务尚未执行、已执行但响应未到、进程已收到响应但未落库，恢复都进入 lost。重放额外尝试领取，要求没有可执行项。保守的 lost 语义允许零次外部效果，无法证明任意外部系统恰好执行一次。
- 取消和后处理分别检查取消未确认时失联、确认停止、后处理失败。重复终态事件在缩短去重窗口后真实重发，要求只结算一次，唤醒身份保持不变。
- 迟到结果只能登记为审计数据。lateOAuth 在第 9 步上报迟到的 oauth_resume，conflictingResult 在第 11 步提交另一份结果。两步都应得到冲突，重新读取的首份审计内容不变。并发 PG 测试还检查同摘要对象重传保留原键。详见[工具结果合同](sandbox-tool-call-claim.md)。

固定轨迹按命令选择 fixture。包含 waitOAuth 的序列使用 Bash，其他序列使用带后处理的 Write。调度器直接调用生产队列、DB 和结算方法。OAuth 上报、超时推进和后处理由测试驱动，没有调用第三方 OAuth、E2B、MCP、对象存储或完整 Worker 主程序。结果暂存和终态事件结算仍由父进程发起，未覆盖每个事务提交过程中断的行为。

`toolExecution/coverage.json` 按轨迹统计故障窗口。固定集要求每个窗口命中且所有轨迹完成。扩大到 64 条随机轨迹时，把 `HARNESS_TRACE_DIR` 设置为 `just model-traces` 打印的运行目录绝对路径，执行 `just model-traces-execution`。仅重放样本则指向其 pg 子目录。统计来自模型，必须同时查看 PG 执行结果。

## 目标与取舍

优先找出两类错误。一类是 Go 在合法输入下走出了模型不允许的状态，另一类是模型把实际可以中断的步骤合并了，导致危险路径根本无法生成。前者用模型驱动真实代码，后者从 Go 事务、外部请求和确认边界反向生成交错。每个确认的问题都要留下能在旧实现失败、修复后通过的最短回归。

第一批选沙箱和混合工具唤醒。两者已有 PostgreSQL 测试、历史反例和可比较的持久状态。先用已知错误校准检测能力，再投入随机探索。暂不将十二个模型合成一个全局状态机。

## 动作包装前的轨迹导出探测

在仓库固定的 Quint 0.35.0 下，对每个模型运行以下命令。将 `sandbox` 换成[脚本](../../../scripts/check-harness-model.sh)中的其他模型名即可。

```sh
cd specs/cloud-harness
mkdir -p ../../tmp/trace-plan/sandbox
npm exec --prefer-offline --yes --package=@informalsystems/quint@0.35.0 -- \
  quint run sandbox.qnt --backend=typescript --mbt --seed=42 \
  --max-samples=64 --n-traces=64 --max-steps=24 \
  --out-itf='../../tmp/trace-plan/sandbox/{seq}.itf.json'
```

12 个模型共导出 768 条 ITF 轨迹。去掉状态未变化的边，把集合和映射排序后，按前态、`mbt::actionTaken` 和 `mbt::nondetPicks` 分组，包装前有 52 组出现不同后态。下表为本次样本中的数量，不能推断线上故障概率。

| 模型 | 有歧义的动作 | 组数 |
| --- | --- | ---: |
| harness | finish 的 failed 与 rejected | 3 |
| approval | decide 的同意与拒绝 | 4 |
| cancellation | signal 的送达结果、closeSession 的终态 | 19 |
| compaction | save 是否续跑 | 3 |
| subagent | settle 的子任务结果 | 21 |
| toolExecution | finalize 成功或失败 | 2 |

现在每个有歧义的分支都有独立动作名。只裁掉带 `done` 守卫且状态相同的 `idleStep`。同一批样本按前态、动作和实际参数分组后没有多后态。首次校验用 TLC 的 `-fp 0 -dump dot` 分别导出包装版本与展开动作体的版本，逐模型对比有向边的起止状态指纹集合，12 个模型共 123,691 条边，差集为空。此对照是一次性检查。

另外三点直接影响实现。

- `sandbox` 的第一个 `bindRow` 可以携带未使用的随机值 `a=2`，实际绑定的是前态中的第 1 次尝试。按动作声明参数白名单，不能把全部 picks 当位置参数。终态空动作只允许在确认终态且前后状态相同时裁掉。非终态无变化的拒绝、重放仍须执行。
- 沙箱第 40 号文件包含两次连续的 `bindRow → crash → expire → recover` 和下一代绑定。64 条中没有连续的 `created → crash → expire → recover`。用 `--observation` 寻找有远端实例且已排队的状态，实际命中 `sendCreate → expire → recover → created`。两条路径终态相近，清理责任不同。覆盖统计必须记录先后顺序和同一个尝试的身份。
- `toolWake.event(A)` 可能代表检查、结算或确认。必须按前态细分，或由适配模型导出显式操作。禁止根据目标后态倒推出应向被测代码返回的结果。

## 两条验证路径

```mermaid
flowchart TD
    M[Quint 合法轨迹与定向场景] --> N[解析动作和参数]
    N --> S[调度器与故障屏障]
    S --> G[实际 Go 方法和消息处理器]
    G --> O[读取 PG、消息与外部调用记录]
    O --> D[核对每步返回、状态与独立不变量]
    N --> D
    R[历史事故与 Go 边界清单] --> S
    O --> A[检查实际交错能否由模型解释]
    A --> D
    D --> F[最小化和回归]
```

**正向重放**。驱动器只能看到动作、参数、前态身份映射和故障计划。期望后态只交给比较器。一次执行后从新的数据库事务、真实消息确认和独立的外部调用日志读取结果。不要用 Go 状态机推算期望值，也不要把 ITF 后态写回数据库。

**反向检查**。从实现枚举锁前读取、事务提交、回调、外部请求和 Ack 的边界，主动暂停或终止其中一方。记录每次调用的开始、返回与可见提交。串行步骤逐步比较，重叠操作枚举满足实际先后约束的合法串行顺序。保留所有能解释当前观测的候选状态。没有候选时报告第一处分歧。达到搜索上限标为未判定。允许无状态变化的内部动作，但不得吞掉可见副作用或重复 Ack。

## 交付顺序与完成条件

| 批次 | 实现内容 | 放行条件 |
| --- | --- | --- |
| 0 轨迹合同 | 在 `specs/cloud-harness` 增加测试用动作包装或显式选择参数，保持原 TLC 状态空间。Node 解析 ITF，`internal/testutil/harnesstrace` 负责重放合同、版本校验和诊断 | 12 个模型均可导出。所有支持的分支能仅凭前态和命令区分。缺失参数、未知动作和版本漂移明确失败。对照包装前后的可达边，不能只比状态数 |
| 1 PG 重放 | 在 `internal/db` 的 integration 测试中复用 `newHarnessControlTurn`、`boundProvisionForTest` 和现有工具事件 fixture。先实现 sandbox、toolWake 的少量完整路径，不支持的路径单列 | 能重新发现沙箱双崩溃和混合工具过早确认。修复版重复 20 次结果相同，能指出第一条错误边。先跑固定轨迹，再引入生成样本 |
| 2 跨系统 | 加入 outbox、toolExecution、harness。用嵌入式 JetStream、本地 HTTP E2B/MCP 替身、隔离 PG 和可退出的 Worker 子进程 | 区分外部未执行、已执行响应丢失、PG 已提交返回丢失。能检测重复副作用、无持久受理的 Ack、过期写入及无法继续推进 |
| 3 组合交错 | 依次覆盖 turnQueue + cancellation、approval + toolExecution、subagent + toolWake、budget + harness、compaction + turnQueue、stickyDispatch + harness | 每组至少有一个确定性竞态、一个故障恢复场景和一个能触发失败的错误变体。每次只关联共享身份和必要字段 |
| 4 持续探索 | 固定回归集、按变更挑选的短探索和夜间扩大搜索分开。仅在获得授权的 CI 或本地隔离环境执行 | 报告已执行、跳过、未支持、超时、未判定和失败。固定回归零跳过，失败可从归档直接重放 |

### 最小轨迹合同

轨迹顶层含 `schema`、`quint`、`model`、模型源码 `sha256`、`seed`、`name` 和 `steps`。init 编号为 0。每步只有 `op`、字符串数组 `args` 和 `expect`。导出器处理 ITF 整数、集合、映射、元组和选中参数，拒绝不安全整数与未知构造器。固定场景由一份命令序列生成 Quint 的 `.then` 链和 Go 输入。Quint 单独给出每步状态，并在末尾断言 `safe and done`。随机场景读取 MBT 动作名和白名单参数。toolWake 仅用前态的 inspected 和 stored 区分检查、结算、确认、重投。

[Go 重放器](../../../internal/testutil/harnesstrace/replay.go)在执行前校验版本、摘要、命令和参数。执行回调只收到命令。独立观测回调返回具名结构体，按字段比较并报告首个分歧。沙箱观测包含 PG 行、租约、代次、尝试、provider 身份和工具释放。工具观测核对结果、任务类型、工具 UUID、原唤醒身份和待发布状态。B 结束后旧工具 ID 仍可能保留，识别下一任务必须同时核对任务类型。

### 已接入的回归

采用 [RecoveryGap 回归](../../../internal/db/harness_sandbox_provision_postgres_test.go) 的相关方法。Quint 的尝试编号 1、2、3 分别映射为 PG 的 `(generation, attempt)` 值 `(1,0)`、`(1,1)`、`(2,0)`。第一代在 fixture 中设为最多两次。已有手写用例通过缩短截止时间直接进入耗尽分支，两种前置条件须分别验证。

| 动作 | 执行与故障 | 独立观测 |
| --- | --- | --- |
| bindRow | 依次调用 Park、Claim、Bind，合并为一个动作 | 当前唯一绑定、worker、lease、creating，外部调用数为零 |
| crash → expire | 丢弃本地票据，使用测试 fixture 让租约确定过期 | PG 仍有旧行，外部列表为空。不得借正常 defer 执行清理 |
| recover | 调用 RecoverExpiredHarnessSandboxProvisions，读取返回的清理 ID，未登记时不运行任何补偿回调 | 旧行已 failed。第一次应可重投，第二次应终止该代。核对未错误释放其他代工具 |
| nextGeneration → bindRow | fixture 插入下一工具，实际 Park、Claim、Bind | 必须成功绑定新 UUID。旧行仍阻塞、旧响应能复活、下一代被错误清理均失败 |

第二条路径把崩溃移到 E2B 已接受 Create、PG 未登记 ID，分别延迟响应、丢弃响应、暂停实例、首次 Kill 失败。恢复后检查远端可发现且最终被删除，新一代的 provider ID 始终未被删除。第三条复用 [混合工具测试](../../../internal/db/harness_tool_events_postgres_test.go)，先检查 C，再结算 A 并挂起 B 的唤醒，最后用旧检查结果提交 C。检查 C 落库先于确认，B 的唤醒仍可消费。

[校准脚本](../../../scripts/harness-trace-calibration.mjs)要求第二次恢复漏掉退役时在 recoveryGap 第 8 步失败。混合工具在 pending wake 时错误复用唤醒，分别在 pendingWake 第 3 步 inspect(C) 和 lockRecheck 第 4 步 settle(C) 失败。已知错误的变体仅用于校准测试灵敏度。

## 如何提高缺陷发现率

1. **先反查模型省略的原子边界**。列出每个动作对应的 PG 事务数、独立外部写入和进程内回调。凡包含两个可独立失败的步骤，都要有中间状态或实现侧屏障。例如模型的 `bindRow` 合并领取与绑定，`consume` 合并结果提交与消息确认，`remove` 合并取消与清理。逐个测试其间退出。
2. **优先检查已有偏差**。沙箱模型中 `remove` 直接退役。实际软删除会移除 Provision 行，尚未发出 Create 的 PG 残留行也不会被外部扫描发现。测试中断、归档、恢复会话和新建尝试后是否有可见影响。另查 `creating` 已存在但外部不存在的历史残留、回收批次中第一条提交而第二条报错、同一工具在不同执行池的 lost 语义。均为待证假设。
3. **强制定向命中**。每个高风险动作必须覆盖操作前、外部成功未回写、提交成功未返回、返回后未 Ack 四类适用窗口。每个窗口先测单故障，再追加恢复进程崩溃、旧 Worker 迟到、取消、重复投递四者之一。生产消息 ID、去重过期和同键重投分别覆盖。用前缀监视器检查同一资源上的顺序，不以某终态是否出现代替。
4. **控制交错**。第一轮限定两个执行者、一次调度切换和一次故障，第二轮扩至三个执行者、两次切换和两次故障。用通道屏障与独立连接控制读、写、提交和返回，禁止依赖 sleep 碰撞。模拟提交结果未知时，一支真实提交后隐藏返回，另一支提交前回滚。需要证明进程退出行为时使用子进程与父进程持有的依赖。只有互不共享行、消息、租约、预算或工具副作用的操作才能合并等价排列。
5. **检查静默卡死**。停止注入故障，恢复调度、执行维护轮次、推进可控时钟直至无新增工作。验证每项未终结任务仍有有效租约、待投递消息、扫描可发现的工作或合法外部等待。缺少恢复路径且连续完整轮次无变化才输出卡死候选。等待审批、预算未上调、服务未恢复和测试超时单列。有限运行不证明永久卡死。
6. **独立校验外部效果**。替身记录按逻辑操作划分的实际调用次数，不能因 PG 只有一行就判为只执行一次。区分非幂等执行、幂等重放和结果未知。额外比较正常执行与插入重复消息、丢失通知、调换独立线程次序之后的业务投影。
7. **用已知错误验证检测器**。在隔离副本中一次恢复一个旧行为，包括拆开恢复事务、移除过期租约条件、放松唤醒 UUID 校验、提前 Ack、允许重复记账。正常实现通过且错误变体失败，才算这一项有效。模型里关闭保护的负向用例不能替代实现侧验证。

## 失败定位与门禁

优先保留新增的动作对、故障窗口、实际拒绝路径、跨代交错和未知提交结果。按首个偏离步骤、被破坏的不变量、受影响资源关系和故障位置去重。最小化时依次删除无关线程、连续动作块和多余故障，每次从新 fixture 重放并要求命中同一窗口与同一失败。若缩减后不再是合法模型轨迹，应保留为实现侧并发用例并说明模型缺口。

每次异常分类为实现错误、模型错误、适配器错误或环境问题。固定输出原始轨迹、最短重放、期望与实际差异、屏障记录、脱敏副作用计数。不要记录 prompt、工具正文或凭据。重点指标为必测窗口命中率、已知错误检出率、独立确认缺陷数、复现率和最小轨迹长度。

沿用 `just model-verify` 检查规范，`just test` 仅运行纯解析和进程内测试。真实数据库重放使用 integration 标签与隔离 PostgreSQL，底层入口为 `just test-integration ./internal/db -run '^TestHarnessTrace' -v`。缺少依赖或未命中故障点不计为通过。首轮建议固定语料在每次相关变更时执行，扩大探索按实测耗时设预算。无需在普通单测里下载 Quint 或访问云端。
