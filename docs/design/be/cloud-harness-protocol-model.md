# Cloud Harness 协议模型

[P0 单回合模型](../../../specs/cloud-harness/harness.qnt)从一个已发布的队首纯文本回合开始，检查两个 Worker 在同一线程上的领取、执行、重试和结算。生产流程见 [Cloud Harness Worker](cloud-harness-worker.md)。修改领取条件、重试事务、终态或消息确认语义时，应同时检查对应动作和[场景](../../../specs/cloud-harness/scenarios.qnt)。

25 个模型可导出随机轨迹，stickyDispatch 另有 3 条固定 ITF 轨迹。sandbox、toolWake、queueCancel、approvalExecution、subagentWake、budgetHarness、commitUnknown、renewal、metering、requestCrash、softBudget 和 compactionQueue 可逐步重放真实 Go 数据库方法，harness、outbox、toolExecution 和 shardOutbox 额外使用嵌入式 JetStream 和可终止的子进程，运行入口、覆盖范围和负向校准见 [Cloud Harness 轨迹一致性测试](cloud-harness-trace-conformance.md)。

## 运行

在仓库根目录执行以下命令。

| 命令 | 内容 |
| --- | --- |
| `just model-check` | Quint 类型检查和确定性场景，使用 TypeScript 运行器 |
| `just model-verify` | 先执行上述检查，再由 TLC 穷举可达状态、检查死锁、安全性和活性 |
| `just model-verify-routing` | 检查直投、配额、扫描、组合故障、公平性、重投、长任务滚动、租约时序和退出确认等模型的场景和 TLC 性质 |
| `just model-sweep-pg` | 使用隔离的 `TEST_MIGRATION_DATABASE_URL` 验证分批、跳锁、并发恢复和两条队列的发布进度 |
| `just model-traces-check` | 运行 ITF 解析测试并重新生成固定轨迹，逐字节检查仓库语料 |
| `just model-traces` | 导出 25 个模型的随机轨迹，检查动作歧义并选择 PG 样本 |

本地验证使用 Node 24、npm 和 JDK 25。脚本固定 Quint 0.35.0 和 Apalache 0.62.4。第一次运行需要下载工具，后续复用 npm 和 `~/.quint` 缓存。无需启动应用、PostgreSQL 或 NATS。

Quint 定义全部业务动作和性质。脚本把模型编译到临时目录，[Check.tla](../../../specs/cloud-harness/Check.tla) 为各模型分别补充弱公平性，[Check.cfg](../../../specs/cloud-harness/Check.cfg) 选择性质。直接运行发行包内的 TLC，保留默认死锁检测。失败时沿终端输出的状态序列查看最先偏离的字段，将复现步骤写成 Quint 场景。命令退出时清理临时文件。

## Sticky 直投与全局回退

当前路由用 `just model-verify-routing` 单独检查，同一组场景也进入 `just model-check` 和 `just model-verify`。原 shardOwnership、shardOutbox 仅保留为历史回归。harness 的 owner 表示测试选中的下一位消费者，不能用它推导 Worker 独占某个分片。Redis 映射过期、写入失败、旧 incarnation、无响应者、Busy 和 Draining 在模型中归并为走全局队列的结果。缓存命中率和节点数上限不在证明范围内。

```mermaid
flowchart TD
    A[PG 队首未发布或当前代 wake_pending] --> B{即时派发}
    B -->|Accepted| C[仅内存直投副本]
    B -->|未命中或拒绝| G[JetStream 全局队列]
    B -->|接受后回包丢失| C
    B -->|超时| G
    A -->|到达维护时间| G
    G -->|PubAck 后按输入身份回写| P[登记已发布]
    G --> L[PG Claim]
    C --> L
    L -->|到达 next_dispatch_at 且身份匹配| R[持有新 epoch]
    R -->|有效租约| D[提交]
    R -->|继续任务或延迟重试| W[原子写 pending 和新唤醒身份]
    R -->|过期后 Sweeper| W
    W -->|进程内续跑| L
    W -->|fallback_at 和业务时间均到达| G
```

- [stickyDispatch](../../../specs/cloud-harness/stickyDispatch.qnt) 把未发布队首与可恢复唤醒统一为当前代持久意图。Accepted 不移除意图，Core NATS 回包丢失允许直投与全局副本并存。只有匹配输入代次的全局发布回执可以清理对应意图。局部续跑可早于维护窗口，但不能早于业务时间。模型拆开过期和 Sweeper，分别检查过期未接管和接管后的迟到提交。范围为一个逻辑回合、最多三代输入，时间用事件推进，队列按代次合并。完整 PubAck 窗口、重复投递与重试事实仍由 outbox、harness 等模型补充。
- [resumeQuota](../../../specs/cloud-harness/resumeQuota.qnt) 检查 Direct 和 Global Resume 共用配额、全局投递先占配额再等总槽位、取消归还和停机排空。空载起步抽样并发 1 至 7、32 和 64，最多七次入场，另有 32 和 64 槽临近满载的初态。64 槽从 2 个直投 Resume、48 个全局 Resume 和 12 个 Turn 起步，检查最后一个 Resume 配额在全局预占、取消和直投竞争时仍保留第 13 个 Turn 槽。分开计数的错误变体会把配额占用推到 52。嵌入式 NATS 回归 `TestDirectResumeEnforcesTurnsQuota/mixed64` 持有 51 个 Resume，检查溢出直投回退，并让交替走直投和全局队列的 13 个 Turn 同时在场。只验证容量与有限负载下的排空，无法证明单个请求等待上界。[newResumesQuotaSlots](../../../internal/harnessworker/serve.go) 和模型在上限至少为 2 时都为新 Turn 预留向上取整的 20%。单槽 Worker 共享唯一的槽位，避免 Resume 无法执行。`smallLimitTest` 检查 4 槽下 3 个 Resume 与 1 个 Turn 同时入场，`smallSplitTest` 展示分开计数会破坏预留。
- [resumeFairness](../../../specs/cloud-harness/resumeFairness.qnt) 在 5 槽缩放模型（1 个 Turn 预留、4 个共享 Resume 配额、热窗口下 `recoveryHotCap = 2`、恢复保底 `recoveryFloor = 1`）中检查交互式续跑（`oma_harness_continuations` / `.continuation`）与后台恢复（`oma_harness_resumes` / `.resume`）的双队列配额仲裁。覆盖两阶段预占（已获 Resume 配额但在总槽位排队时不重复让位给新 Turn）、Sticky Direct 不插队全局等待者、交互式热窗口限高与空闲冷却后自动扩容回 `4/4` 满配额，以及三类流量在持续满载下的联合活性 `□◇grantTurn ∧ □◇grantInteractive ∧ □◇grantRecovery`。[九条场景](../../../specs/cloud-harness/resumeFairnessScenarios.qnt)包含纯 FIFO 导致交互式续跑被恢复积压阻塞、以及无上界优先导致后台恢复饥饿两个负向变体；TLC 在 4 个初态下穷举 1,202 个可达状态。
- [affinityMigration](../../../specs/cloud-harness/affinityMigration.qnt) 建模 3 个 Worker 在有界扩缩容（上线、排空缩容、直接强杀、重连替换）、并发负载繁忙拒绝、PG 租约恢复与异步 Redis 亲和刷新下的迁移安全性与收敛性。验证单一有效租约、`drainingClobber = false`（排空/已停止 Worker 的迟到亲和写入不得覆盖已迁移到新 Worker 的目录项）以及在有界扰动下全回合完成且亲和目录最终收敛到在线健康 Worker 的 `incarnation`。包含 6 条正负向[场景](../../../specs/cloud-harness/affinityMigrationScenarios.qnt)（含关闭排空写抑制的负向反例 `drainingWriteMutantClobbersMigrationTest`）；TLC 在 2 个初态下穷举 654,291 个生成状态（160,247 个不同可达状态），零违例。
- [leaseSweep](../../../specs/cloud-harness/leaseSweep.qnt) 按总数建模 513 条过期记录，租约恢复和维护发布分别限制为每 tick 最多 8 批，每批 64 条。检查过期、待发布和已发布的总数守恒，覆盖首轮只处理 512 条、跳过锁、回滚和无进展退出。假设锁最迟下一 tick 解除，至多一次事务中止、一次整批发布失败且维护持续运行。五个 tick 的上界只适用于该模型。其中持续无进展场景保留旧实现的反例。模型没有把发布成功当成执行成功。
- [wakeScan](../../../specs/cloud-harness/wakeScan.qnt) 按页抽象维护发布，每次读取一页。初始 9 页，允许前 0、1、4 或 8 页持续失败，最多再追加 2 页，故障可以在任意一步恢复。检查每轮读取有界、上界固定、失败项保留和所有可成功发布的页最终清空。故障一直存在时仅要求健康页前进。`blockedPrefixTest` 复现旧策略重复读取第一页，`lateRepairTest` 覆盖两次追加后才恢复的 35 次读取。读取次数和维护周期不等价，单个周期可读取多页。

### 租约时长与续租间隔

[leaseTiming](../../../specs/cloud-harness/leaseTiming.qnt) 从上一次成功授予租约、模型已启动的状态开始。三组时长均以秒计。下一次续租在预定心跳后额外延迟 0 到 31 秒，按整秒枚举。失效条件为心跳间隔加额外延迟大于或等于租约时长。到期时即使 Sweeper 尚未运行，原执行也不能提交。

| 租约 / 心跳 | 触发过期的最小额外延迟 | 64 个持续执行的会话每 30 秒续租次数 |
| --- | ---: | ---: |
| 30 / 5（生产） | 25 | 384 |
| 15 / 3（实验） | 12 | 640 |
| 10 / 2（实验） | 8 | 960 |

[七个场景](../../../specs/cloud-harness/leaseTimingScenarios.qnt)覆盖边界、扫描前旧提交、接管后旧提交和关闭校验后的双提交反例。模型允许过期回合重新启动模型，但只能有一次结果提交。TLC 在 96 个初态下检查了 4,497 个不同状态。活性以前进的时钟、一次有限延迟、最终扫描与接管、接替者成功完成为前提。不计时钟偏差、后续持续故障和供应商侧幂等。表中余量从上次成功续租对应的时间戳计算，不能当作线上安全停顿时长。

真实数据库的 [renewal 轨迹](../../../internal/db/harness_renewal_postgres_test.go)分别验证过期和主动释放。过期但尚未生成新唤醒时可按原投递竞争。主动释放会创建新的 `turn_recovery` 唤醒，原输入必须被拒绝，重放读取持久化的唤醒并按其身份重新领取。检查使用 `TEST_MIGRATION_DATABASE_URL` 指向隔离 PostgreSQL，执行 `just test-integration ./internal/db -run '^TestHarnessTraceRenewal$' -v`。

### 确认持有进程退出后提前回收

[confirmedExit](../../../specs/cloud-harness/confirmedExit.qnt) 跟踪一个已领取的初始直投、一次接管和最多两次回收尝试。模型把真实子进程退出与父进程取得退出证据分开，按三个逻辑时钟步抽象租约到期。通信中断不妨碍旧持有者在 PG 可用时提交。暂停可恢复，旧 PID 可被复用，原进程的退出证据也可能在新 epoch 领取后才到达。

- 只有父进程确认持有者退出、凭据属于同一子进程、本次领取仍然有效且模型尚未启动时才允许提前补偿。模型把领取身份和令牌校验抽象为匹配同一代。补偿和到期扫描竞争同一个 running 状态，最多生成一个唤醒。
- [场景](../../../specs/cloud-harness/confirmedExitScenarios.qnt)覆盖暂停后继续执行、网络分区、PID 复用、缺失和迟到的证据、启动后不可退还尝试次数，以及重复补偿。分别去掉退出确认、子进程身份、领取代次和启动状态检查，可以复现四个反例。
- TLC 检查 500 个可达状态。活性依赖时间前进、维护扫描和唤醒最终成功、接管者能执行完成。模型没有覆盖永久失联、重复崩溃或外部模型请求的幂等性。运行入口为 `just model-verify-routing`。提前回收支持[可选 Supervisor 与基准实验](cloud-harness-reliability-benchmark.md#确认子进程退出后的提前回收)。

### 空闲提交和即时回合扫描

[idleDispatch](../../../specs/cloud-harness/idleDispatch.qnt) 建模同一批会话、线程空闲事件，一个同线程后继任务、另一个线程的可调度任务和另一个会话的 API 发布。会话内两个任务在提交后可调度，第三个任务的 API 可在发送前或写标记前崩溃。即时扫描按会话选择，丢失通知或扫描失败时依赖独立的全局定时维护。模型中发送集合表示至少有一次可投递消息，跨会话误扫用独立计数检查。

[六条场景](../../../specs/cloud-harness/idleDispatchScenarios.qnt)包含重复触发和跨会话发布重叠两个反例。TLC 穷举 292 个可达状态。活性假设定时维护和领取最终推进，不包含永久不可用、任意长积压、同会话并发去重或真实延迟上限。运行 `just model-verify-routing`。实际验收见[并发压测](cloud-harness-reliability-benchmark.md#空闲事件的会话级即时扫描)。

### 并发租约登记

[workerSupervisor](../../../specs/cloud-harness/workerSupervisor.qnt) 用两个子进程和三条不同租约检查登记、启动、完成注销、同时死亡、按进程确认退出、单条补偿失败和过期接管。第一个子进程持有两条，第二个持有一条。每条领取只能处于执行、待恢复、完成中的一个阶段。每次补偿都必须取得该条租约对应的进程退出证据。漏登记、模型已启动和补偿失败的路径依赖过期扫描。模型将过期扫描与实际重投抽象为可推进的动作，假定幸存者最终成功，不覆盖持续崩溃和真实时间上界。

[七个场景](../../../specs/cloud-harness/workerSupervisorScenarios.qnt)中，覆盖上一条记录和共享不同子进程的退出证据分别触发反例。TLC 检查 17,838 个可达状态。进程身份、epoch 与模型启动判定的单条细节由 confirmedExit 覆盖。Go 测试另检查半条管道记录、晚到的旧代注销、重复登记、并发上限及 SIGTERM 与 SIGKILL 的区别。

### 单条消息的重复中断

[deliveryRecovery](../../../specs/cloud-harness/deliveryRecovery.qnt) 跟踪同一条 JetStream 消息从拉取到确认的过程。与下节按类别检查的公平性分开验证。用 `just model-verify-routing` 运行[场景](../../../specs/cloud-harness/deliveryRecoveryScenarios.qnt)和 TLC。

```mermaid
stateDiagram-v2
  ready --> held: 拉取
  held --> ready: 停机退回
  held --> running: 获得槽位
  running --> draining: 停止接单
  draining --> ready: 超时且成功交接
  running --> done: 确认
  draining --> done: 确认
  held --> lost: 强杀
  running --> lost: 强杀
  draining --> lost: 强杀
  lost --> ready: AckWait 到期
```

每个等待步代表 5 秒，强杀后按完整 15 秒 AckWait 建模。年龄只累计这部分等待，6 代表至少 30 秒，投递次数 3 代表至少三次。实际重投从最近一次投递或续期计时，可能另受排队影响。模型假定消息再次可用后最终能拉取、获得槽位并完成处理，退回和快速交接成功。未覆盖 PG 释放失败、网络分区或直投丢失。

- 两次连续中断后第三次成功，对应压测中第一次和第四次替换相隔 15 秒的 Resume。重复执行相同的中断序列，饱和计数后回到完全相同的状态，构成单条消息无限等待的反例。
- TLC 检查的是中断最终停止时必达确认态。无限次强杀或持有消息后反复退回不满足前提。排空超时只代表执行取消，具体重投路径取决于租约交接结果。
- 复测时将首次开工等待、原始入队至成功确认、停止信号至替代实例首次开工分列。对照两槽和五槽、4 个进程、每 5 秒替换一个实例，分别记录 SIGKILL 和停止接单的结果。按原消息 ID 核对重复中断，不能用类别 P99 代替最老未完成消息年龄。

#### 长任务在连续滚动中的进展

[rollingDuration](../../../specs/cloud-harness/rollingDuration.qnt) 跟踪一个从头重做的全局模型任务。每步推进到下一个 Worker 排空期限，持有者可以命中本次轮换，也可以继续执行。间隔取 11 或 36 秒，服务时长取 1、5、30 秒，用 1 秒代表能在排空期限内完成的短任务。初次执行还允许在 6 秒预热期间开始。重开等待取 0 至 5 个整秒，未被中断的执行保留进度。恰好在期限完成按成功处理，交接计数在 4 饱和。

- 中断最终停止时任务最终完成。11 秒间隔下，短任务和 5 秒任务最多中断一次。若接手延迟达到 7 秒，5 秒任务可能再次中断。
- 36 秒间隔下，即使接手等待 5 秒，余下 31 秒也能容纳一次完整的 30 秒执行。此结论依赖执行和接手上界，不能直接作为通用部署参数。
- 把进展条件加强为无条件最终完成，TLC 在 11 秒间隔、30 秒服务的状态中发现循环。[场景](../../../specs/cloud-harness/rollingDurationScenarios.qnt)中的 `observedTest` 对应 4 个进程滚动时观测到的中断、继续、中断、中断序列，仅重现顺序和近似时间。无限循环允许反复部署，单次替换四个进程不能单独构成该循环。

该模型从首次开工开始，不建模选主、领取耗时、工具副作用、断点恢复、排队无界或 PG 提交。真实执行能否在排空期内完成需要单独观察。

### 持续负载与滚动重启

[workerFairness](../../../specs/cloud-harness/workerFairness.qnt) 在两个槽位持续满载的循环中检查 `□◇grantTurn` 和 `□◇grantResume`。每步释放一个槽位后立即补满，或将调度切换到新的满载实例。Turn、Resume 两个全局消费者始终有积压，Sticky 请求也不断到达。直投未命中容量时交由对应全局队列。检查的是两类全局消息都会反复入场，不保证每次 Sticky 都能直接命中，也不推导单条消息的最长等待时间。

- `turn`、`resume` 的 0、1、2、3 分别表示可拉取、下次释放前必须进入等待、等待 Resume 配额、已排队等待总槽位。已有等待者优先，同步到达时枚举两种顺序。`grant` 的 1、2 表示 Global Turn、Global Resume，3、4 表示 Direct Turn、Direct Resume。一个槽位最多连续释放两次，另一个槽位必须随后释放。每个拉取器最多错过一次释放。这些是抽象的服务和拉取进度假设。
- `restart` 清空本实例的等待顺序，仍保留两类全局积压。允许随时反复滚动。活性前提是反复存在连续至少 5 次释放的稳定窗口，包含最终不再重启的执行。把前提中的 5 改为 4，TLC 能找到 Resume 每次即将获得槽位就重启的循环。这个数字只适用于上述两槽模型，不是生产滚动间隔。
- [场景](../../../specs/cloud-harness/workerFairnessScenarios.qnt)中的 `gap` 为 1 或 2 时，模拟旧心跳处理让 Turn 或 Resume 暂时失去排队位置。持续在该窗口释放槽位，后来者可重复插队。正常步使用 0。将 `release` 里传给 `releaseWith` 的最后一个参数分别改成 1 和 2，可以校准两类饥饿反例。
- [Go 回归](../../../internal/harnessworker/serve_test.go)用虚拟时钟在心跳回调中释放并立即竞争许可，覆盖 Turn、Resume 和 Resume 配额。嵌入式 JetStream 测试验证持有 Resume 配额但未获得总槽位的旧实例退出后，新实例在 AckWait 前接到重投。此处没有模拟生产集群的连续部署、PG 维护进程一起重启或无界网络故障。

#### 64 槽混合负载观测

2026-12-17 用 4 个独立 Worker 进程、嵌入式 JetStream 和独立 Redis 8 运行 520 个闭环会话。每会话串行，每 4 次允许 3 次直投，Resume 使用 TurnRecovery。处理函数等待 250 ms，走全局队列时执行 DoubleAck。预热 2 秒，每组测量 30 秒。滚动组从第 4 秒起每 5 秒停止一个进程接单，排空后同名换代。下表为从全局入队至首次开工的 P99，单位 ms，按稳态 / 滚动排列。

| Resume 会话占比 | Global Turn | Global Resume |
| --- | ---: | ---: |
| 10% | 501 / 1001 | 34 / 244 |
| 50% | 359 / 753 | 367 / 755 |
| 90% | 47 / 84 | 604 / 930 |
| 95% | 1.08 / 1.01 | 667 / 1006 |

窗口内共 237,613 次发送，每个测量秒两类全局任务都有开工。90% 和 95% 两档共观察到 13,877 次 Turn 在本进程已有 51 个 Resume 运行时开工。95% 时只有 26 个 Turn 会话，理论可用槽位至多 4 × 51 + 26 = 230，占 89.84%，稳态观察到 89.61%。该实验测量调度和排队，未经过 PG 领取和业务执行，不能将观察到的最长等待用作活性保证。

#### 250 ms、5 秒和 30 秒任务混跑

沿用 4 个进程、每进程 64 槽和 520 个闭环会话。短任务保留 75% 的直投资格，5 秒和 30 秒任务走全局队列，执行期间按首跳错峰和 5 秒周期发送 InProgress。Resume 会话约按 60%、20%、20% 分配时长。95% Resume 组的 Turn 都是短任务，50% 组的 Turn 按 80%、10%、10% 分配时长。预热 6 秒后测量 60 秒，滚动组在第 7、18、29、40 秒依次停止接单，排空 1 秒后取消未完成长任务并通过即时 Nak 重新投递。

| Resume 会话占比 | 短 Global Turn 排队 P99，稳态 / 滚动 ms | 短 Global Resume 排队 P99，稳态 / 滚动 ms | 多次中断的任务数 |
| --- | ---: | ---: | ---: |
| 50% | 843 / 1248 | 575 / 813 | 10 |
| 95% | 0.68 / 0.69 | 4879 / 4514 | 3 |

95% Resume 组有一条在预热期发出的消息被取消三次，从首次停止接单到最终完成耗时 64.03 秒。将四次停接的间隔改为 36 秒，观测窗口延长至 130 秒，157 次取消涉及 157 条不同消息，停接至最终完成最长 31.05 秒。取消到重新开工最长 43.33 ms。该对照观察到重复中断减少，不代表所有部署都能获得同样效果。排队按窗口内发送的全局消息统计，中断按四次停接涉及的全部任务统计。测试替换了业务执行体和 PG 领取，结论只覆盖可重新执行的全局模型任务交接。直投丢失与 PG 租约接管单独用 harness-bench 验证。

引入交互式续跑（`oma_harness_continuations`）与后台恢复（`oma_harness_resumes`）双通道隔离及 `resumeQuotaArbiter` 动态热窗口仲裁后，在同一 4 进程 × 64 槽、520 个闭环会话（95% Resume 组：296 个 250 ms 交互式续跑会话与 198 个 5 秒 / 30 秒 `TurnRecovery` 会话并发竞争）下复测 60 秒窗口：

| 场景（95% Resume，64 槽 × 4 进程） | 60s 完成总数 | 短 Global Turn 排队 P99 (ms) | 短 Global Resume 排队 P50 / P99 / Max (ms) | 短 Direct Resume 命中数（P99 ms） | 每秒最少开工 Turn / Resume |
| --- | ---: | ---: | ---: | ---: | ---: |
| 跨通道混跑 · 稳态 | 43,605 | 1.26 | 282.50 / 377.63 / 438.56 | 7,733 (3.48) | 24 / 435 |
| 跨通道混跑 · 滚动重启 | 42,845 | 0.97 | 331.35 / 654.80 / 945.00 | 12,574 (3.95) | 22 / 207 |
| 同通道对照（全为 `TurnRecovery`） | 14,796 | 0.79 | 2006.58 / 4901.02 / 4978.03 | 132 (2.91) | 24 / 24 |

跨通道混跑下，短交互式 Global Resume 排队 P99 从 4,879 ms / 4,514 ms 降至 377.63 ms（稳态）和 654.80 ms（滚动重启，40 次交接零重复中断），5 秒与 30 秒后台恢复合计稳定占用约 18.7% 总槽位且持续完成，20% 新 Turn 预留完整保留（5,142 / 5,446 次在 51 个 Resume 满配额时立即开工）。同通道对照表征非抢占边界：同一子通道内部在发起上游模型流前无法预知响应时长，若同通道的 51 个配额被长请求同时占满，同通道后续消息仍需等待首个在途请求释放。

### 组合故障与进度

[dispatchRecovery](../../../specs/cloud-harness/dispatchRecovery.qnt) 把一个首次 Turn 和一次过期后的恢复输入放入同一个状态空间。两个发布者可以先后持有同一代快照，发送和 PG 回写分开调度。每个发布者需等待回执处理或回执丢失才能重复发布。JetStream 同代副本合并，旧代可以迟到。模型还允许一次目标发送失败或回执丢失、直投副本丢失、过期行暂时被锁，以及各一项竞争中的 Turn 和 Resume。两个槽位中最多一个供 Resume 使用，直投接受即占用槽位。

`prefix` 代表维护扫描越过前方持续失败的一页。旧实现中首次 Turn 在 Accepted 后、Claim 前丢失，PG 没有运行租约，Sweeper 不会介入。若只重复扫描失败页，另一线程的目标 Turn 会永久等待。将 `prefixWith(true)` 改为 `prefixWith(s.gen == 2)` 可重现仅 Resume 能向前扫描的活性反例。[固定场景](../../../specs/cloud-harness/dispatchRecoveryScenarios.qnt)还覆盖全局回退失败、满载接管、两发布者跨代迟到及不校验输入或 epoch 的错误变体。

`safe` 检查待领取时存在持久化意图或全局消息、槽位限制和至多一次提交。`progress` 要求目标与两个竞争任务最终完成。结论仅适用于有限负载、锁最终释放且维护持续运行的模型。无限新流量下的排队公平性和真实延迟不在范围内。PG 回归 `TestHarnessSweepAcceptedTurnBehindFailuresPostgres` 用发送替身模拟 Accepted 后未领取，同时恢复另一条过期租约，检查第 65 条首次 Turn 能否在第二个周期进入全局发布路径。该回归没有逐步重放组合模型的 ITF。

各专项模型和组合模型分别穷举，PG 事务视为原子操作。进度结论依赖维护持续运行、发送有结果和各模型声明的故障范围。stickyDispatch 已接入固定轨迹重放，resumeQuota 有嵌入式 NATS 单测。leaseSweep 和 wakeScan 对应的 [PG 回归](../../../internal/codesessions/harness_sweep_postgres_test.go)直接调用生产维护方法，用可控发送替身检查 513 条积压、4 个并发恢复者、跳锁和解锁、64 或 512 条连续失败、混合失败与扫描中新增任务，未做逐步 ITF 对照。现有重放的边界见[轨迹一致性](cloud-harness-trace-conformance.md)。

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
| `move` | 在重放中切换下一位全局消费者，保留已领取的本地票据 |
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

两个 Worker 各保留至多一张票据。一次执行中，切换投递目标、尚有本地执行者时的租约过期、活跃租约期间的重投、忙时退回、崩溃、预算挂起和延迟重试共用四次预算。预算耗尽后，孤立租约仍能过期，消息仍可唤醒，正常执行仍能结算。这个界限约束模型搜索，不改变生产重试策略。

检查只覆盖上述有限协议。模型将 PG 事务视为原子操作，将时间抽象为事件，未建模数据库锁等待、续租与心跳、真实超时长度、Outbox 多副本、Redis 软亲和与 Core NATS 直投、工具与用户等待。TLC 的死锁结论仅针对模型中非终态无可执行动作的情况。Go 实现与模型的一致性仍需独立验证。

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
| [tieredTranscript](../../../specs/cloud-harness/tieredTranscript.qnt) | 描述早期抽象设计（封段受限于压缩边界，不含接管、空闲检查与会话删除回收；实际已实施协议见下一行 `transcriptSegments`）。3 条有序日志、单调压缩边界、最多 4 个段槽与 1 次并发竞态或上传损坏故障预算。检查 `Append <-> Seal <-> CommitManifest <-> PruneHotTail <-> TieredRead` 并发下的 `noDataLossOnPrune`、`noGapInRead`、`coldBoundaryRespected`、活跃段区间互斥与孤儿 GC 安全，负向场景分别关闭活跃覆盖校验、完整性校验、孤儿态校验、压缩边界校验与读空洞重试。TLC 穷举 61,888 个不同状态 | [不可变日志迁移](../../../internal/db/migrations/00222_harness_immutable_transcript_log.sql)、[分层持久化](../../../internal/cloudharness/ext/persistence/tiered/reconcile.go) |
| [transcriptSegments](../../../specs/cloud-harness/transcriptSegments.qnt) | 对应已实施的 Transcript 封段与清理协议（`maxSeq = 3`、`maxSegs = 4`、`maxTurns = 2`、2 个 Worker，`maxFaults`/`maxSlowExpiries`/`maxExports`/`maxAborts` 均为 1；离开 `pending` 时段 `token` 归零，`deleteSession` 归零无用标量/集合并保留 `exporter`/`pruner`）。检查 `watermarks`、`noDataLoss`、`coldBoundary`、`activeRowsKept`、`attachedContiguous`、`singlePending`、`exportComplete`、`latestCorrect`、`noOrphanObjects` 与活性 `progress`（`eventually(done)`）。[场景集](../../../specs/cloud-harness/transcriptSegmentsScenarios.qnt)含 17 个场景：负向场景分别关闭 `compacted` 上界（`pruneBeyondCompactedTest`）、`sealed` 覆盖检查（`pruneBeyondSealedTest`）、对象完整性核对（`pruneUnverifiedObjectTest`）、活跃回合空闲检查（`pruneActiveTurnTest`）、`prunedLatest` 兜底（`discardWithoutFallbackTest`）、导出原子快照（`nonAtomicExportTest`）和 GC 宽限期保护（`gcDuringUploadTest`）；并验证损坏拦截、空闲等待、过期接管拒绝旧令牌发布（`staleAttachRejectedTest`）与会话删除回收。TLC（`-workers auto`，15 核）穷举 7,617,080 个不同状态（生成 675,998,753 状态，深度 42，耗时 13min 22s），零错误且 `progress` 成立 | [封段](../../../internal/harnesstranscript/seal.go)、[清理](../../../internal/harnesstranscript/prune.go)、[导出](../../../internal/harnesstranscript/export.go)、[段持久化与锁序](../../../internal/db/harness_transcript_segments.go) |
| [ledger](../../../specs/cloud-harness/ledger.qnt) | 两次发送尝试，检查冻结单价、累计用量、差额守恒、失租和预算门禁 | [Token 账本](cloud-harness-llm-ledger.md#协议验证) |
| [usageRollup](../../../specs/cloud-harness/usageRollup.qnt) | 一个开始事件、两个结束事件，交错检查迟到、回放、时间修正、删除与重建 | [会话用量汇总](cloud-harness-llm-ledger.md#会话用量汇总) |
| [metering](../../../specs/cloud-harness/metering.qnt) | 一次计费失败与一次重试。检查系统单价与用量、结算回滚、重复结束、触顶标记延迟与提额竞争 | [模型请求与用量结算](cloud-harness-trace-conformance.md#p4-模型请求与用量结算) |
| [renewal](../../../specs/cloud-harness/renewal.qnt) | 一次续租回滚、响应丢失或等锁跨过租约截止时间，至多一次接管。检查两份租约、旧请求迟到结果及新旧启动重叠时的唯一回复 | [续租与接管](cloud-harness-trace-conformance.md#p4-续租与接管) |
| [commitUnknown](../../../specs/cloud-harness/commitUnknown.qnt) | 一次领取和一次结果写入分别允许回滚或提交后丢失响应。检查未启动补偿只退一次、回滚后复用 epoch 的新租约受保护、重投不重复回复 | [提交结果未知](cloud-harness-trace-conformance.md#p4-提交结果未知) |
| [stickyDispatch](../../../specs/cloud-harness/stickyDispatch.qnt) | 直投回包丢失、全局回退、唤醒换代与过期提交 | [派发](../../../internal/harnessworker/input.go)和[领取](../../../internal/db/cloud_harness_mapper.xml) |
| [resumeQuota](../../../specs/cloud-harness/resumeQuota.qnt) | 共享配额和排空 | [Worker 入场](../../../internal/harnessworker/serve.go) |
| [idleDispatch](../../../specs/cloud-harness/idleDispatch.qnt) | 空闲事件合并、会话隔离和维护兜底 | [提交唤醒](../../../internal/sessions/cloud_harness.go)、[扫描](../../../internal/codesessions/harness_turns.go) |
| [workerSupervisor](../../../specs/cloud-harness/workerSupervisor.qnt) | 多进程并发登记和分条回收 | [Supervisor](../../../internal/harnesssupervisor/supervisor.go) |
| [confirmedExit](../../../specs/cloud-harness/confirmedExit.qnt) | 退出确认、过期竞争与迟到回收 | [父进程实验](../../../cmd/harness-bench/confirmed_exit.go) |
| [leaseTiming](../../../specs/cloud-harness/leaseTiming.qnt) | 续租延迟、过期接管、迟到提交 | [租约时序](#租约时长与续租间隔) |
| [workerFairness](../../../specs/cloud-harness/workerFairness.qnt) | 持续到达、槽位移交、心跳和滚动重启 | [Worker 入场](../../../internal/harnessworker/serve.go) |
| [dispatchRecovery](../../../specs/cloud-harness/dispatchRecovery.qnt) | 直投、全局回退、过期接管与容量竞争 | [组合回归](../../../internal/codesessions/harness_sweep_postgres_test.go) |
| [wakeScan](../../../specs/cloud-harness/wakeScan.qnt) | 失败页跨周期前进、固定上界与重试 | [分页查询](../../../internal/db/harness_wakes.go) |
| [leaseSweep](../../../specs/cloud-harness/leaseSweep.qnt) | 多批恢复、跳锁与发布进度 | [维护循环](../../../internal/codesessions/harness_turns.go) |
| [shardOutbox](../../../specs/cloud-harness/shardOutbox.qnt)、[shardOwnership](../../../specs/cloud-harness/shardOwnership.qnt) | 历史分片视图、发布与接管 | [兼容轨迹](cloud-harness-trace-conformance.md#p3-分片交接与发布重放) |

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

图中的边是不同模型之间的约定。各模型独立检查，不穷举整张图的笛卡尔积。预算模型假设需要时最终上调额度，等待中的外部操作最终有结果或进入失败路径。历史分片模型使用固定的相对分数抽象 rendezvous hash，成员变化次数有界，PG 领取与拉取合并，租约与分片视图分别变化。未验证真实心跳时间、32 片散列分布、任意深度的委派、外部系统恰好一次执行或 Go 代码与模型的逐步一致性。

沙箱双崩溃反例由 `TestHarnessSandboxProvisionRecoveryGapPostgres` 重放。测试构造已过期且剩余预算不足的尝试，恢复事务返回后跳过所有外部回调，直接验证第二代可以绑定。另用 `TestHarnessSandboxProvisionRecoveryKillPostgres` 验证外部 ID 已登记时仍会进入提交后的清理路径。

## Quint 关键反例 Go 自动回归

将调度与监控 Quint 模型（`resumeQuota`、`resumeFairness`、`affinityMigration`、`deliveryRecovery`、`workerFairness`、`workerSupervisor`）中的关键负向反例与结构不变量固化为确定性 Go 回归测试（默认随 `go test ./...` 与 CI 执行），并通过 `just model-regressions` 单独触发：

- `internal/harnessworker/quint_counterexamples_test.go`：
  - `TestQuintCounterexampleResumeFairnessReservedResumeNotDisplacedByTurns`（`resumeFairnessScenarios.qnt: reservedResumeDoesNotGetDisplacedTwiceByTurnsTest`）：验证已获 Resume 配额、正在等待 `deliverySlots` 的 Global Resume 保持 FIFO 槽位顺序，不被后续 Turns 连续抢占。
  - `TestQuintCounterexampleResumeFairnessDirectYieldsToWaitingGlobalResume`（`directDoesNotOvertakeWaitingGlobalResumeTest` & `directAdmittedWhenGlobalQueuesEmptyTest`）：验证存在等待中 Global Resume 时 Direct `tryAcquireResumeQuota` 返回 `false`（回退全局队列），待全局队列清空后恢复直投准入。
  - `TestQuintCounterexampleResumeFairnessInteractiveFloodPreservesRecoveryFloor`（`interactiveFloodPreservesRecoveryFloorTest` & `unboundedMutantStarvesRecoveryTest`）：验证交互式续跑洪峰下 `turn_recovery` 仍稳定获得 `recoveryFloor`（`max(1, resumeCap/5)`）配额保底，不发生饥饿。
  - `TestQuintCounterexampleResumeQuotaSmallLimitsAndCancelNoLeak`（`smallLimitTest`、`singleTest`、`cancel64Test`、`lateAdmissionTest`）：验证 `limit=1`/`4` 配额边界，以及等待 `deliverySlots` 时取消 Global Resume 不泄漏 Resume 配额。
  - `TestQuintCounterexampleAffinityMigrationNewIncarnationNoResponders`（`affinityMigrationScenarios.qnt: restartNewIncarnationTriggersNoRespondersTest`）：验证同 `worker_id` 换 `incarnation` 重启且 Redis 尚存旧 `incarnation` 时，直投触发 `No Responders` 自动回退全局队列、由新实例领取并刷新 Redis 后恢复直投命中、零重复执行。
  - `TestQuintCounterexampleDeliveryRecoveryLostBeforeAdmission`（`deliveryRecoveryScenarios.qnt: lostBeforeAdmissionTest`）：验证 Worker 在未取得槽位前关闭退出时立即通过 `drainIterator`/`nakUnstartedDelivery` 释放未启动消息，存活 Worker 无需等待 15 秒 `AckWait` 即可快速接管。
  - `TestQuintCounterexampleWorkerFairnessStickyCannotOvertakeWaitingGlobal`（`workerFairnessScenarios.qnt: stickyOvertakeTest`）：验证满槽位下 Direct Turn 不能抢占已排队的 Global Turn 释放出的槽位。
- `internal/harnesssupervisor/quint_counterexamples_test.go`：
  - `TestQuintCounterexampleSupervisorNoOverwriteAndProcessScopedCompensation`（`workerSupervisorScenarios.qnt: overwriteTest`、`sharedTest`、`startedTest`）：验证同一 Worker 进程内并发登记的多条租约互不覆盖，已移除租约不触发退出补偿，且跨进程强杀 `SIGKILL` 只补偿已退出子进程的未完成租约，绝不误触其它存活进程。
