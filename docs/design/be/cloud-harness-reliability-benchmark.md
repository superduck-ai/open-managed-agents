# Cloud Harness 可靠性基准

V1 覆盖文本回合进程恢复，V2 增加工具副作用、审批、中断竞争、缓存回迁和模型限流。两个档位独立运行。下文区分当前实现和后续验收目标。执行契约见 [Cloud Harness Worker](cloud-harness-worker.md) 和 [MCP Worker](cloud-harness-mcp-worker.md)。

当前调度与验收方式见 [V3.30](#v330-直投与全局队列恢复) 和 [V3.31](#v331-accepted-故障窗口)。旧报告保留当时的架构和时序，不能直接用作新架构的性能基线。

## 1. 要验证的承诺

在 PostgreSQL 已提交的数据可读、JetStream 最终可用、至少一个合格 Worker 可接管、外部依赖在脚本约定时间内恢复且重试预算充足的条件下，已接收的输入应按线程顺序推进，故障前已提交的步骤应保留，旧执行者无法覆盖新结果，任务在规定期限内到达预期结果。用户中断、审批等待、重试耗尽分别有自己的预期。外部调用允许重试，单次逻辑提交与外部副作用分开核对。

首版只验证 API 与 Harness Worker 进程故障下的文本回合。报告必须注明版本、拓扑、时钟、负载、故障范围和观察期限。不能据此推断真实模型任务质量、生产可用性、跨地域容灾或任意工具的恰好一次执行。生产可用性另按线上有效请求、错误和观察窗口计算。

## 2. 执行架构

独立 Go 入口 [cmd/harness-bench](../../../cmd/harness-bench) 管理隔离配置、进程和报告。基准入口显式运行，普通单测、服务启动和提交钩子均不触发。生产构建不包含可远程触发的故障控制入口。

```mermaid
flowchart LR
    C[Controller] --> P[计划账本]
    C -->|公开 API 与 SSE| A[OMA Server]
    A --> D[(PostgreSQL)]
    A --> R[(Redis 亲和目录)]
    A -->|Core NATS 直投| H
    A -->|全局投递或恢复| Q[JetStream]
    Q --> H[三个 Harness Worker]
    H --> D
    H --> M[无状态模型模拟器]
    H -->|工具派发经 Outbox| Q
    Q --> T[Tool Worker]
    T --> X[本地 MCP Server]
    X --> E[(独立副作用账本)]
    M -->|到达屏障| C
    X -->|到达屏障| C
    A --> O[系统观测账本]
    D --> O
    Q --> O
    P --> V[独立校验器]
    O --> V
    E --> V
    V --> R[报告与复现材料]
```

- 每次运行创建独立 Compose 项目、动态端口、数据库、Workspace、凭证和各 Worker 独占缓存目录。PG、Redis、NATS、MinIO 使用真实服务。[Tunnel Broker](../../../internal/tunnels/broker_nats.go) 创建命令流时固定要求三个副本，因此 [基准 Compose](../../../deploy/docker-compose/harness-bench.yaml) 使用三个 JetStream 节点。启动时检查回合流的副本数、全局 Turn Consumer 的 AckWait，并核对三个 Worker 的状态文件、进程与直投订阅启动标记。V1 不注入选主故障。
- V1 使用真实 Server 和三个独立 Harness Worker 进程。V2 加入真实 `oma-tool-worker`，仅派发 MCP 工具。模拟器实现 Streamable HTTP MCP 的初始化、发现、调用与取消，经测试 Workspace 和 Session 注册。参考 [现有黑盒用例](../../../internal/api/cloud_harness_mcp_blackbox_postgres_test.go)。doctor 和包含工具的计划均先从实际进程完成发现和一次调用。生产网络策略限制回环地址，基准通过 Go overlay 为本次模拟器的精确地址 `http://127.0.0.1:<动态端口>/mcp` 选择本地 transport。其他 URL 仍走原路径。预检失败时报告 MCP preflight blocked 并以非零退出。该预检不覆盖生产出网策略、真实第三方鉴权和远程取消。真实 Sandbox 另设环境验收。
- 模型模拟器实现首选供应商的 Messages 流协议。根据只读 TaskPlan 和本次请求中实际可见的历史计算下一步。每轮输入带唯一标记，回复包含前序标记摘要。验证角色、顺序、工具配对与结果后才响应，发现缺失、重复、未来排队输入泄漏时记录失败。相同语义输入产生相同输出，禁止按请求计数、PG 进度或 Controller 预期步号推进。故障脚本只能改变传输或错误响应。压缩场景按约定摘要和保留尾部比较。真实供应商另跑协议冒烟。
- 校验器独立实现期望序列，禁止调用生产 Reduce、缓存投影或模拟器的决策函数。上线前用人为缺失、重复、乱序、旧写入、误报成功和未命中样本反测校验器。

## 3. 三份账本和判定口径

| 账本 | 最少记录 | 权威范围 |
|---|---|---|
| 计划 | run、case、逻辑输入 ID、幂等键、线程顺序、步骤、预期结果、期限、故障脚本 | 应发生的业务结果 |
| 系统观测 | 请求回执、Session 与 Thread 历史、SSE、模型请求摘要、PG 持久化快照、Worker 身份与 epoch、投递序号及故障时间线 | OMA 实际接收、执行和公开的结果 |
| 外部副作用 | 独立持久化的操作 ID、每次尝试、幂等键、效果提交序号、响应状态 | 工具实际产生的效果 |

按 run、case、session、thread、turn、逻辑步骤及操作 ID 建立映射。尝试号、Worker 和 epoch 只用于追踪。PG 只读取证经 Yourbatis Mapper，终态会删除队首记录，运行中采样与最终历史都要保留。API 回包丢失时使用原幂等键重试，分别统计提交意图、已确认、确认未知、已拒绝，未能对账的输入阻断验收。不能只统计已完成任务。V1 的外部工具断言明确标为范围外。

| 编号 | 逐项验收条件 |
|---|---|
| INV-01 | 每个预期接收的逻辑输入最终能对账，重复请求只产生一次逻辑接收 |
| INV-02 | 同线程只有有效租约可推进，重投不能并发提交同一步 |
| INV-03 | 同线程按已接受顺序处理，排队输入不会提前进入当前模型上下文 |
| INV-04 | 新 epoch 生效后旧 epoch 写入被拒，权威历史和状态无旧写入 |
| INV-05 | 每个预期逻辑输出恰好提交一次，允许多次模型尝试及合法中间消息 |
| INV-06 | 接管与回迁后的实际模型上下文符合计划，已提交前缀完整，未提交预览不进入历史 |
| INV-07 | 持久化结果与公开历史一致。SSE 允许断开、重复传输和预览重置，客户端按事件 ID 合并并回读后无残留半截消息。显式中断按产品契约允许保存已交付前缀 |
| INV-08 | 在期限内达到计划指定的成功、失败或中断结果，不能用 failed 代替应成功的恢复。合法等待达到脚本唤醒条件后重新计时 |
| INV-09 | 结算后无活跃租约、孤立任务或持续重投，下一条输入可继续执行 |
| INV-10 | 已确认中断的回合不复活。完成先提交时只允许完成分支，依据持久化顺序判定 |
| INV-11 | 审批前无执行，拒绝后无副作用。并行工具逐个对账，子任务按合同汇合一次 |
| INV-12 | 幂等工具按稳定操作键最多产生一次效果，预期成功时恰好一次。非幂等工具丢回包后，未经可验证查询不得报成功或自动重做，须暴露不确定性并保留审计证据 |

V2 通过 F09 的两种脚本验证 INV-12。幂等用例同时检查真实链路传递的键，不能由模拟器推测补齐。非幂等模拟器每次调用都实际计数。独立账本仅供事后核对，不向 OMA 泄露结果。若当前 MCP 路径无法表达未知结果，记录合同缺口并阻断该项，不能借用用户中断路径的语义判通过。

## 4. 故障注入和命中证据

后续黑盒轨计划使用正式构建随机终止、暂停、恢复进程或断开依赖。精确轨先使用模拟器屏障和外部可观测状态，仅在外部无法区分顺序时引入测试构建探针。按实际 Claim、任务 ID、epoch、进程身份匹配，SessionShard 仅用于定位候选。屏障一次性命中，有超时和释放机制。每次持久化目标、前置事实、动作确认、后置事实、单调时差与时间戳。仅发送信号不足以算命中。

| ID | 目标窗口与证据 | 手段 |
|---|---|---|
| F01 | 输入事务已提交，首次投递尚未开始，维护补发后唯一 | Server 提交后屏障，覆盖并发补发竞争 |
| F02 | PubAck 已收到，published_at 尚未写入 | 发布返回后屏障 |
| F03 | Claim 已成功，持有者退出，另一 Worker 取得新 epoch | Claim 观测与进程信号，若要求模型开始前须额外证明 |
| F04 | 模型已收到请求且未发首帧 | 模型屏障 |
| F05 | 已发部分帧且客户端已观察到预览，未发结束帧 | 模型屏障与 SSE 双确认 |
| F06 | 模型末帧附近断连或崩溃 | 模拟器只证明发送侧，精确的 Worker 收齐后提交前需独立接收侧证据 |
| F07 | 最终结果已提交，投递尚未 ACK，随后真实重投 | Worker 结算屏障与投递序号 |
| F08 | 审批等待已落库，故障后批准或拒绝 | 公开事件与工具账本 |
| F09 | 工具效果已持久化，尚未返回 HTTP 响应 | MCP 屏障，杀 Tool Worker 或断连 |
| F10 | 多工具部分结果已提交，其余仍在途 | 分操作屏障与公开结果 |
| F11 | 中断与 Worker 冻结或崩溃并发 | 控制请求、PG 顺序、重投与下一轮 |
| F12 | 压缩检查点前后切换持有者 | 摘要请求屏障及持久化水位线 |
| F13 | 最后一个子任务与父唤醒意图已提交，恢复消息尚未发布 | 提交后发布前屏障 |

当前通过 go build -overlay 在临时副本中加入 F01、F02、Claim 返回和 F07 探针，匹配锚点缺失或不唯一时构建失败。进程内探针通过本机临时 HTTP 端点发送投递和租约身份，F04、F05 在模型侧阻塞。V3 增加摘要保存成功和子任务唤醒发布前两个探针。优先复用依赖注入及测试入口，探针只阻塞或通知，不改变事务结果。F06 发送侧只列为近似窗口，精确断言缺证据时记未覆盖。不得把模拟器 flush 当成 Worker 已解析或提交的证明。

### 接管和回迁

[Worker](../../../internal/harnessworker/worker.go) 每 5 秒先续 30 秒 PG 租约，有 JetStream 消息时再调用 InProgress。[回合队列](../../../internal/harnessworker/queue.go) 的 AckWait 为 15 秒，普通延迟重投为 2 秒。[Redis 亲和目录](../../../internal/harnessworker/affinity.go) 仅用于路由，写入权限由 PG 租约与 epoch 决定。

```mermaid
sequenceDiagram
    participant A as Worker A
    participant C as Controller
    participant B as Worker B
    participant D as PostgreSQL
    A->>D: Claim epoch E
    C->>A: SIGSTOP
    C->>C: 确认其他进程收到真实重投
    B->>D: 尝试领取
    D-->>B: 旧租约有效，不能推进
    alt 租约仍有效
        C->>A: SIGCONT
        C->>C: 验证没有并发提交且唯一完成
    else 租约过期且新持有者已领取
        B->>D: Claim epoch E+1
        C->>A: SIGCONT
        A->>D: 尝试旧 epoch 写入
        D-->>A: 拒绝
    end
```

- **during-handoff** 要观察到 B 收到重投且不能推进，恢复 A 时租约仍有效。记录实际 NAK 和重投间隔。15～30 秒仅为典型窗口。
- **after-lease** 在 B 已取得更高 epoch、尚未结算时恢复 A。正常路径若本地取消，只能证明本地停止。另用测试驱动持原始租约调用真实写入边界，要求明确拒绝且无持久化变更。缺少到达证据不能声称已验证 DB fencing。
- **failback** 预热 A，B 接管推进多轮，再让 A 以相同身份和原缓存目录重新加入。用隔离 Redis 指定回切目标，确认下一轮实际回到 A，核对历史摘要与水位线。重启只覆盖旧 L2，另用保留进程的暂停恢复覆盖旧 L1。未发生回迁记 miss。

## 5. 交付顺序和运行档位

| 阶段 | 必交范围 | 退出条件 |
|---|---|---|
| V1 进程恢复 | baseline、kill-before-publish（F01）、kill-after-publish（F02）、kill-in-model（F03～F05 分别命中）、kill-after-commit（F07）、stale-worker-during-handoff、stale-worker-after-lease | 每组覆盖单轮及同线程至少三轮排队，INV-01～09 全部满足，附真实重投、旧写拒绝、跨 Worker 上下文及无故障对照 |
| V2 工具和控制 | F06 发送侧、F08～F11、failback、模型限流与耗尽 | 加入 INV-10～12，分别验证取消先赢和完成先赢、幂等与非幂等工具、L1 与 L2 回迁 |
| V3 长任务与基础设施 | F12、F13、缓存损坏、直投后宕机、三节点 NATS 选主、PG 断连、扩缩容、滚动发布、长稳 | 各类故障单独报告，验证未注入会话、恢复后积压消退与资源趋势。PG 主从切换和真实 Sandbox 仅在对应拓扑具备时单独验收 |

V1 smoke 以一条三轮用例验证恢复。排队 A、B、C，在 A 已收到部分预览时杀实际持有者，观察另一进程接管，逐轮核对 A 只提交一次、B 只看见已提交的 A、C 看见完整 A/B，重连后历史一致。standard 和 release 额外包含两个暂停窗口和事务屏障。状态机属性测试可并行维护，后续对租约、提交与 ACK、中断竞争做有界模型检查，分别报告模型假设和实现验证。

以下规模为初始预算。一个任务指一个独立 TaskPlan，可含多轮。一次进程故障命中多条在途任务仍只算一次故障，另报受影响任务数。每个必测窗口至少独立命中一次，V1 按窗口轮转分配单轮和三轮任务，种子决定输入标记。故障任务串行运行，无故障任务按并发上限分批。

| 档位 | 任务数 | 并发上限 | 有效故障动作 | 用途 |
|---|---:|---:|---:|---|
| smoke | 12 | 3 | 1 | 本地基线与 F05 冒烟 |
| v2 | 12 | 1 | 12 | 工具、控制、回迁和模型异常，每个窗口一次 |
| v3 | 9 | 逐项注入 | 9 | 压缩、子任务、缓存与基础设施，另有 11 个独立会话 |
| standard | 200 | 20 | 16 | V1 全窗口回归 |
| release | 10,000 | 100 | 300 | 分批长跑，按声明版本覆盖全部必测窗口 |
| soak | 持续 24～72 小时 | 16 | 固定速率与种子 | 资源泄漏、积压、隔离性 |

- 默认 `prod-timing` 使用原始参数。可选 `fast-timing` 仅在测试构建支持协调缩放后启用，保持 KV、心跳、重投、租约的相对顺序并核对生效值。快速档单列，不能替代生产时钟验收。禁止用缩短租约的结果承诺生产恢复时间。
- release 先用 standard 校准耗时，按故障类型估算串行恢复批次、重启、预热和排空成本。300 次若每次独占 75 秒，仅等待就需 6 小时 15 分钟。按隔离栈并行、同栈限故障预算，禁止用扩大单次影响面凑次数。归档分批结果与未完成配额。
- 预检读取实际资源配置。当前回合 Stream 为 64 MiB、DiscardNew，开发 Compose 的 PG 连接上限为 200，基准以运行值为准。记录 Stream 字节、积压、拒绝发布、重投、PG 活跃与占用连接、池等待、Worker RSS、goroutine 和非目标会话延迟。容量耗尽单列归因，仍要核对全部已接收任务。无法读取的指标注明缺失。

## 6. 门禁与报告

正式运行前冻结计划、故障配额、重试上限、观察期限和负载。V1 本地确定性任务建议从故障动作确认起给单次接管 180 秒，正常回合 30 秒，结算后继续观察至少两个实际 AckWait 并确认目标积压清零。按任务分别计时，观察期可并行。以上是测试超时初值，校准后按版本固定，超时记失败。人为暂停、等待用户和依赖不可用的时长单列，禁止事后排除慢样本。

- **正确性**按输入、逻辑步骤、工具操作及任务分别输出总量和违例明细。任何必测不变量违例均失败，后续重试成功不抹去违例。
- **恢复**分开测量动作确认到新 Claim、首次有效持久化进展、最终收敛。原持有者续跑无需新 Claim，单列。按窗口列出到期未恢复数、受影响任务成功数与总数、独立故障批次数以及 P50/P95/P99、最大值。分位数注明样本量和超时截尾，小样本展示原值。先建立生产时钟基线，再冻结回归阈值，不预设 60 秒 P99。
- **覆盖**分别计入计划、已尝试、已证实命中、未命中、阻塞和跳过。必测缺项、观察缺口、配额不足或清理失败都不能通过。真实业务违例优先保留为失败，即便同时存在基础设施问题。报告分开列出正式构建和测试探针构建。
- **判定**只有全部计划对账、预期终态全部满足、零不变量违例、必测证据完整且清理成功才通过。相关任务按故障批次分组，不将同一崩溃波及的任务视作独立样本，不从零违例直接换算生产可用性。

以下命令在仓库根目录运行。依赖 Go、just、Docker Compose 和支持 Unix 信号的环境。doctor 会构建并启动隔离栈，验证服务、Worker 注册、Provider、Agent、Environment 与流配置，结束时清理。

```sh
just harness-bench doctor
just harness-bench run --profile smoke --seed 42
just harness-bench run --case after-lease
just harness-bench run --profile v2 --seed 42
just harness-bench run --case F09,F09-idempotent,F10
just harness-bench run --profile v3 --seed 42
just harness-bench run --profile rolling --rounds 30 --seed 42
just harness-bench run --profile rolling --rounds 30 --rps 5 --seed 42
just harness-bench run --case F12-before,F12-after,F13
just harness-bench run --profile soak --duration 24h --interval 10s --seed 42
just harness-bench run --profile standard --timing prod-timing
just harness-bench run --profile release --timing prod-timing
just harness-bench run --profile release --seed 42 --timing prod-timing --shards 10
just harness-bench replay <run-id> --case <case-id>
just harness-bench gc
```

使用 `run --case` 按逗号分隔的名称顺序执行子集。V1 可选 `baseline`、`F01`、`F02`、`F03`、`F04`、`F05`、`F07`、`during-handoff`、`after-lease`，每项使用三轮输入。重放时使用报告中具体的任务 ID。标准档的 16 次故障覆盖 8 个窗口的单轮和三轮，发布档含 300 次故障。快速时钟和独立黑盒构建尚未提供。

### V3 故障与长稳

V3 使用隔离 Compose 栈、真实 Worker 进程和确定性模型。每个窗口都运行独立会话并核对输入、回复、PG 终态及两份公开历史。独立会话和主任务共享基础设施，在注入期间或恢复阶段执行，计时包含在该窗口耗时内。缺少独立会话即失败。拓扑类窗口从发起操作开始计时，进程故障从停止确认开始计时。

| 用例 | 动作与验收 |
|---|---|
| F12-before、F12-after | 第二轮模拟模型返回上下文超限，让 Worker 自行触发压缩。分别在摘要请求尚未返回及摘要已持久化时杀死持有者。以首轮实际持久化记录数作为前缀水位，校验切换前后水位和摘要哈希、不同 PID、更高租约 epoch、重投次数、恢复请求中摘要与未完成输入。两个窗口分别应请求摘要两次、一次 |
| F13 | 创建允许内联子任务的协调 Agent。等父任务进入 waiting_subagent 后才放行唯一子任务。发布前核对 PG 待发记录中的父回合、子任务标识和事件类型，杀死实际发布者。要求其他进程重新发布，父模型收到结果，Session 和主 Thread 各有一次创建、接收和正确配对的成功工具结果 |
| failback-corrupt | 停掉原节点，在其私有目录破坏指定会话已有的压缩缓存。替代节点完成两轮后回迁，要求 PostgreSQL 冷加载、零缓存复用、完整四轮历史 |
| sticky-recovery | 同会话冷启动、直投完成、直投领取后宕机。核对 Accepted、恢复唤醒、新进程领取与单次模型执行。 |
| nats-election | 请求三副本回合流的 Leader 主动退位，确认 Leader 改变及两副本追平。未覆盖主机断电或网络分区 |
| pg-disconnect | 在本栈 PostgreSQL 内终止当前数据库的其他客户端连接，要求至少一个后端确认终止，再核对独立会话和在途任务。单节点不覆盖主从切换 |
| scale、rolling | 以运行状态、进程身份和直投订阅启动标记验证 3→4→3 和逐台同版本滚动重启。每次替换后都验证独立会话。跨版本兼容和真实 Sandbox 另行验收 |

长稳单独运行，默认每 10 秒启动一个单轮会话，持续 24 小时。间隔至少 1 秒，不得大于总时长。超过 72 小时、积压导致错过一个完整间隔或超过并发上限均失败。可指定短时长自检，报告注明目标时长，少于 24 小时无法作为长稳结论。固定速率测试使用基线会话，不重复注入 V3 窗口。重放单个会话不重建负载。

resources.jsonl 记录起止、故障用例完成时及长稳约每分钟的 Worker RSS 总和、缓存字节数、PG 客户端数、四条流的消息量和字节数。observations.jsonl 在探针事件上记录进程 goroutine 数。canaries.jsonl 和 arrivals.jsonl 分别记录独立会话和长稳会话结果。保留原始趋势供复核，未设泄漏判定阈值，也未直接测量 PG 池等待和发布拒绝次数。完整运行仍需通过末尾排空观察。

### 连续滚动重启

`run --profile rolling` 在同一套基础设施上串行执行，默认 10 轮。`--rounds` 只接受正整数，仅用于该档。每轮新建一个主会话，模型流部分输出后按 w1、w2、w3 顺序逐台发送 SIGTERM。数字种子固定任务计划，实际会话 UUID 和原持有者可能不同。每轮结束后保留现有进程、持久化数据和缓存。上一轮的新 PID 必须与下一轮对应的旧 PID 一致。

单轮验收也用于 V3 的 rolling 和定向 rolling。每台旧进程须正常退出，新进程须以不同 PID 就绪。三个 Worker 重新就绪后，执行一个独立会话，核对成功后才替换下一台。主会话仅在租约释放探针到达时放行，确认新进程以更高 epoch 领取同一回合，并在替换原持有者之前观察完成探针。每轮要求主任务恰好两次成功领取、接管方一次模型提交、终态及会话和线程两份公开历史正确。模型流会重新请求，不保证外部调用仅发生一次。单轮重放不还原前几轮积累。

report.json 的 replacements 保存三组旧新 PID、发信号、退出和新进程就绪时间。Recovery stages 从本轮第一台停机开始，Shutdown stages 从持有者收到停机信号的发送时刻开始。进程就绪耗时包括旧进程退出、持有者交接与完成检查、新进程启动和成员检查。独立会话在收敛后运行，不度量替换期间持续请求的可用率。资源采样覆盖开始、逐轮和排空后，额外记录 Worker KV 流的消费者总数，可能包含短暂存在的查询消费者。四条队列排空后持续观察两个 AckWait。RSS、PG 连接和缓存作为趋势证据，短时测试不作泄漏定论。

### 滚动重启期间持续并发请求

仅 `run --profile rolling` 可选 `--rps`，省略时保留原有串行基准。指定 1–64 的整数后，在滚动前 20 秒、全部轮次和滚动后 20 秒连续按固定速率发起新会话。滚动期包含每台替换、收敛后检查和逐轮采样。每次替换从发出 SIGTERM 到观察到 3 个 Worker 就绪之间，至少有一条负载输入必须在此期间首次提交且收到回执。全程必须观察到并发。低速率可能不足以覆盖每次替换。限制 64 个同时在途的负载会话，错过一个完整调度间隔或在途已满时记漏发，不用补发掩盖。漏发、请求失败、窗口证据不足均导致验收失败。

并发负载会话完整记录发布、认领和提交事件，等待通道只接收 model-commit。重复发布的 F01、F02 和模型部分输出不占用该通道，避免核验前发生探针反压。仍用全量时间线校验接管顺序、最终写入者和唯一提交。定向故障注入保留原事件屏障。

一个负载请求对应一个独立单轮会话，包含创建会话、提交、同幂等键重试、等待完成及 PG 和两份历史校验。仅对这些会话，模拟模型在部分输出后等待 250 ms，使停机可以命中执行中状态。每个会话要求最终领取者只提交一次模型结果。PG 终态可能早于 Worker 完成回调，控制器在历史核验后保持会话探针注册，最多再等 5 秒接收提交事件，缺失或重复即失败。若出现再次成功领取，要求新进程、同一回合、更高 epoch 和更高投递次数。主任务与收敛后独立会话继续原有验收，不计入负载指标。

- arrivals.jsonl 记录计划、实际启动、首次提交、回执、历史核验结束（Verified）、提交证据核验结束（End）时间及交接数。成功率按实际启动时刻分组，失败计入分母，漏发另列。成功会话的端到端 P50、P95、P99 使用升序最近秩，含验证开销。跨窗口完成仍计入启动窗口的延迟。完成吞吐按窗口内实际成功完成数除以窗口秒数。停压后的在途会话会等待结束，计入成功率和延迟。
- backlog.jsonl 每 250 ms 尝试读取四条工作流的消息总量，含正在处理且尚未确认的消息、主任务和独立会话。采样峰值不等于纯排队长度，短暂峰值可能遗漏。停止发压后沿用全流排空与 30 秒观察。report.json 的 traffic 记录三个窗口、峰值并发、负载交接数以及按替换顺序排列的回执计数。

### V3.1 阶段计时和重投对照

控制器以 Go overlay 构建隔离 Worker，默认 production 使用生产停机交接逻辑。fixed 在同一释放检查通过后恢复原有 retryDelay，供对照。lease-tail 仅存在于基准构建。下列命令使用同一种子，按顺序执行。完整 v2 和 v3 仍按原命令验收，v3 的独立会话要求保持不变。

```sh
just harness-bench run --case F12-before,F12-after,F12-before,F12-after --recovery-only --seed 42
just harness-bench run --case F12-before,F12-after,F12-before,F12-after --recovery-only --strategy lease-tail --seed 42
just harness-bench run --case graceful,graceful --seed 42
just harness-bench run --case graceful,graceful --strategy fixed --seed 42
```

- recovery-only 仅接受定向 F12，去除独立会话的共享负载。常规隔离验证中，原任务恢复与独立会话可以重叠。计时使用探针事件自带的同机时间，避免控制器完成独立会话后才消费事件带来的偏差。必须在故障窗口内验证的用例保留原有顺序。
- lease-tail 仅接受定向 F12。仅对明确的正剩余租约取 min(固定延迟, 剩余租约 + 50ms)。记录固定、候选和实际请求的重投延迟，按同一计划比较，未命中缩短窗口不算实验通过。单次调度缩短上限不能累加推算端到端收益，提前释放、续租和消息排队均可能改变结果。
- graceful 在模型流部分输出时向持有租约的进程发送 SIGTERM。要求释放事件与原 PID 和租约匹配，不同进程以更高 epoch 接管，最终状态和公开历史一致。探针只在生产代码核对 PG 释放状态后记录事件。production 要求观察到成功的即时 Nak，fixed 禁止出现该事件。旧参数 immediate 仅接受定向 graceful，行为与 production 相同。此场景不覆盖有外部副作用的工具、任意业务错误或网络分区。
- 实验配置写入 manifest 和 report，普通 replay 使用 production。复现实验应使用原定向参数和种子。

### 领取事务内停机

```sh
just harness-bench run --case claim-cancel,claim-cancel,claim-cancel --strategy fixed --seed 42
just harness-bench run --case claim-cancel,claim-cancel,claim-cancel --seed 42
just harness-bench run --case claim-committed,claim-committed,claim-committed --seed 42
```

claim-cancel 必须单独编排，可重复。隔离 Worker 在第一次投递的 GrantModelLease 和 Claim 更新成功、事务后续查询前通知控制器。控制器对实际持有事务的进程发送 SIGTERM，让后续查询看到取消，由真实 Yourbatis 走失败回滚路径。探针不伪造 DB 错误。要求原 PID 的 claim_error 为 canceled、claim_phase 为 transaction，重新投递时同一回合由不同进程以投递序号 2 和 epoch 1 首次成功领取，PG 终态及两份公开历史一致。该窗口的 takeover_at 表示首次成功领取。fixed 保留原先 2 秒退避，production 必须捕获成功的即时 Nak。常规滚动不会注入事务暂停，observations.jsonl 中可用 claim_phase 区分 lookup、begin、transaction 和 commit。错误类别与阶段是独立字段，单有 canceled 不足以证明可立即重投。

claim-committed 仅使用 production，单独编排。隔离构建中让真实 PostgreSQL 事务完成提交，在返回给 Worker 之前暂停并发送 SIGTERM，显式以取消错误模拟提交回执丢失。控制器要求旧进程携带已分配的 epoch 1，在原子释放成功后即时 Nak。原副本已失效，其他进程应通过全局 Resume 队列首次投递的 turn_recovery 在 epoch 2 领取并完成。该窗口没有模拟底层网络断连。普通滚动负载不启用这两个故障点，使用原始 PG 和驱动返回值。

### 优雅停机分段观测

用下列定向场景验收 Worker 的默认 10 秒排空期限。使用三个 Worker 进程，启动时不传 `-drain-timeout`。真实 PG、Redis、NATS 和 HTTP 服务配合可控模型流，直投用例先在同一会话完成一次全局投递，再要求原进程命中直投。

```sh
just harness-bench run --case drain-global,drain-direct,graceful,drain-direct-timeout --seed 42
```

- `drain-global` 和 `drain-direct` 在模型部分输出后发送 SIGTERM，第 9 秒放行余下响应。检查停止接单后仍续租，原进程在投递结束前完成唯一提交，无超时释放或接管。
- `graceful` 和 `drain-direct-timeout` 阻塞至排空计时器触发。要求从 `grace_start` 到 `grace_expired` 为 10 至 11 秒，随后释放租约。全局消息即时 Nak，直投通过 PG 待唤醒和全局 Resume 恢复。不同进程以更高 epoch 接管，同一回合只有一次成功提交和一次完成确认。
- `report.json` 的停机阶段记录续租、取消、释放、提交和完成时间。1 秒容差用于本地计时器调度。进程退出和接管耗时另计，10 秒只约束发出取消的时间。测试不覆盖真实供应商请求和工具副作用。

运行 `just harness-bench run --case repeat-global,repeat-direct --seed 42` 验证连续中断。每次模型流独立计时 15 秒，收到首段后定向向当前持有者发 SIGTERM，按默认 10 秒排空。连续四次检查续租、超时、释放、进程更换、同回合更高 epoch 接管及独立探活。第五次留出完整执行窗口，核验五次模型调用、唯一合法提交、最终 ACK、PG 终态及会话和线程历史。直投预热单独计算。每次停机阶段见 `faults.jsonl`，模型取消耗时见 `observations.jsonl`。该场景刻意追踪当前持有者，验证有限轮次的最坏交错，不代表固定顺序发布的实际命中概率。

定向 graceful 记录停止接收、直投退订、全局轮询退出、已启动投递结束和进程退出。旧 watch-first 策略已移除。

`just harness-bench run --case graceful --strategy release-timeout --seed 42` 仅用于定向受控停机。隔离构建在首次 Claim 成功后、执行前等待 SIGTERM。另一个 Yourbatis 事务通过 LockCurrentTurn 持有同一行锁，实际阻塞首次 ReleaseHarnessTurn，直到 5 秒期限到达再回滚阻塞事务。控制器要求相同 PID 和租约的 release-timeout 证据、确认释放、即时 Nak、跨进程更高 epoch 接管与最终核验。用 Shutdown stages 从信号起计，普通恢复表从确认释放起计。滚动负载不注入此阻塞。

graceful 和 rolling 另存 `deliveries.jsonl`。按 turn、sequence、delivery 和 pid 关联消息。fetch 是成功返回消息的拉取起点，received 是本地收到消息的时间。claim_start、claim_end、settle、task_read、release_start、release_end、nak 分别记录认领、结算和退回过程。无消息返回的拉取不写记录。Nak 记录调用结果，实际重投以更高投递序号的 received 为准。未观察到首次接收的样本不能据此归因。

包含 graceful 或 rolling 的测试计划会启用停机探针。控制器按原 PID 和接管 PID 关联 stages。consumers_started 表示接管进程已启动全局轮询，可能早于 SIGTERM。各阶段耗时不可累加。


report.json 中的 RecoveryMS 保留原口径。故障任务 phases 的时间为首次观察到对应事实的时间，缺失项为 null。report.md 展示相对 fault_confirmed_at 的毫秒偏移。所有进程运行在同一宿主机。

| 字段 | 观测依据 |
|---|---|
| fault_confirmed_at | 停止或暂停确认、模型故障、成员收敛或基础设施操作确认。rolling 取首次发出停机信号，graceful 取释放屏障。基础设施和优雅停机的 RecoveryMS 仍从操作发起计时 |
| first_redelivery_at | 故障后首个进入 Claim 路径且 NumDelivered 大于 1 的消息在 Worker 开始处理时的时间 |
| takeover_at | 同一回合新 PID、递增的投递次数及更高 epoch 已经验证。新消息、正常续跑或仅观察到成员切换不推断接管 |
| first_progress_at | 故障后最早的摘要写入成功、模型提交成功或完成探针。若 PG 已先观察到完成，则以该完成时间作为更早的持久化证据。其他持久化路径可能更早，探针未覆盖时不推算 |
| completed_at | 最终主回合已查证 PG completed 时的观察时间，如有更早的该回合提交后 ACK 前探针则取该探针时间 |
| claim_attempts、claim_failures | 整个用例各回合及子任务的 Claim 尝试数和错误原因分桶，包含准备阶段。已结算的重复投递可能返回 not_found，不能将该计数直接当成业务失败数 |
| converged_at | 套件顶层字段，仅在全部任务结束、队列清空、两个 AckWait 的观察及成员检查完成后记录 |

### 当前报告的证据边界

V1 对首条输入重复提交相同幂等键，核对每轮回执、模型请求中的有序标记、最终 PG 回合状态、Session 与主 Thread 公开历史。F05 在收到部分预览后断开客户端，故障恢复后使用首条输入 ID 作为 Last-Event-ID 重连并核对回复。暂停测试确认原节点离开 KV、其他进程重投受阻。旧租约验证以新进程持有更高 epoch 时直接调用 RenewHarnessTurn 返回 ErrWorkerEpochMismatch 为证据，仅覆盖续租写入边界。

V2 的 12 项按下表执行。每项有 210 秒总期限，普通最终状态等待 30 秒，F10 允许 180 秒，F06 单独等待最多 155 秒重投接管。每项只有一个样本，不能据此推算线上分位数。

| 用例 | 注入条件 | 通过条件 |
|---|---|---|
| F08、F08-deny | PG 进入 waiting_choice，重启原 Harness Worker 后提交允许或拒绝 | 公开确认关联原调用，结果晚于确认，允许执行一次，拒绝零执行 |
| F09、F09-idempotent | 本地 MCP 将效果写入独立文件并完成 fsync，响应前杀 Tool Worker | 公开结果和模型上下文均明确首次结果未知。非幂等操作只调用一次。幂等脚本由模型再次发起调用，参数带同一操作键，工具端去重，两次调用仅首次生效。该测试不保证所有外部工具都支持幂等 |
| F10 | 同批两个只读 lookup 请求同时在途。先放行 A，观察到 A 的公开结果后停止原 Harness Worker，再放行 B | A、B 各调用一次，无写入副作用。模型收到完整配对结果后才能继续，Session 和主 Thread 的结果都要逐项匹配 |
| F11、F11-completed | 在模型首个输出之前或完成提交后 ACK 之前冻结 Worker，提交 user.interrupt，读取 PG 终态后解冻 | 分别为 interrupted 和 completed。前者公开保留两次输入，下一轮模型请求仅含第二次输入。后者保留首轮回复。两者均校验后续回合 |
| failback-l1、failback-l2 | A 完成一轮，暂停或杀死 A，B 连续完成两轮，再恢复 A 或使用原目录重启 | 用基准专属 Redis 亲和提示指定 B 和回切目标 A，核对直投领取、进程身份和四轮上下文，末次 LastLoad 必须来自 l1_memory 或 l2_jsonl，且 delta_sync 同时复用缓存并补读 PG |
| rate-limit、exhausted | 一次或持续返回 429 和 Retry-After | 一次重试后成功，或按默认预算耗尽，出现 session.error、retries_exhausted 且无成功回复 |
| F06 | 模拟器已发送文本与 stop_reason，暂缓 message_stop，杀持有者 | 不同进程在更高 epoch 重投接管，最终回复唯一。只证明发送侧窗口 |

F10 单独使用声明 `readOnlyHint: true` 的 MCP 工具 `lookup`，由生产调度器判定能否并行。F08、F09 继续使用有副作用的 `record`。控制器在 20 秒内等到两个不同操作的 HTTP 请求，确认二者都未取消后才允许 A 响应。B 必须保持连接直到原 Harness Worker 停止，Tool Worker 持续运行。两个请求可按任意顺序到达。串行调度、请求重复、过早断连、缺少证据或时序不符均失败。

`report.json` 的 F10 结果和 `faults.jsonl` 保存六个时间点。AEntered、BEntered 都必须早于 AReleased，之后严格按 AObserved、OwnerStopped、BReleased 排列。AObserved 表示控制器读到了 A 的公开结果。释放时间表示控制器完成放行信号的时刻。只读请求写入 `effects.jsonl` 供审计，标记为 `tool=lookup`、`applied=false`。

回迁每轮最多等待 70 秒领取，覆盖一次 15 秒 AckWait。若第一次观察到 Claim 时投递次数已大于一，report.json 的 FirstClaimRedelivered 单列受影响轮数，observations.jsonl 记录轮次和耗时。即使所有 Worker 都已就绪，也可能等到重投。仅凭这个现象无法定位首次投递的接收者。

任务完成后在整个套件末尾等待回合流排空，再按秒采样两个回合 Consumer 的 AckWait 周期并核对 Worker 注册，同时检查恢复、工具执行和工具事件流没有积压。此检查不能捕获两次采样之间已消失的短暂积压。恢复计时从确认停止或发出暂停信号到该用例历史核对完成，包含控制器恢复服务的耗时。报告按窗口统计成功样本，失败和未运行数必须结合计划总数查看。V1 暂未自动汇总首次持久化进展、完整资源压力指标或所有旧租约写入路径。子任务在 V3 单独验收。

成功启动后在 `tmp/harness-bench/<run-id>/` 保存 manifest.json、tasks.jsonl 和按需生成的 faults.jsonl、observations.jsonl，退出时写 report.json 和 report.md（含 `kv_cache` 前缀命中率、冷热请求数、最大 `cache_control` 断点及超限/失配原因汇总）。工具计划将预检及每次实际调用的操作 ID、幂等键、尝试序号、生效标志和时间写入 effects.jsonl。套件收尾重新从磁盘逐项对账，未计划的操作也会失败。预检标识为 feedface，不计入故障样本。记录 Git SHA、已跟踪文件差异摘要、二进制摘要、拓扑、实际时钟、种子、任务计划、检查点、相对偏移、目标角色、命中证明与清理结果。仅持久化合成测试数据和允许的诊断字段，不落凭据、原始请求体或租约令牌。

replay 在新环境使用当前代码按 tasks.jsonl 中同一计划和命名屏障重建单个用例，按角色重新定位进程，保留原报告。若故障依赖队列竞争或特定并发，标为单例未复现并提供原批次参数。相同种子不能保证操作系统调度相同。

Controller 使用独立进程组和运行登记，捕获退出信号后停止注入、释放屏障、恢复暂停进程、终止并等待子进程，再删除自有 Compose 项目及卷，保留报告。gc 只处理登记、标签、进程身份都匹配且运行锁已释放的过期资源，不能按名称前缀批量删除。预检失败、异常中断、清理重试均需保留结果。

### V3.8 滚动负载下的发布与数据库观测

```sh
just harness-bench run --profile rolling --rounds 30 --rps 50 --seed 42
just harness-bench run --profile rolling --rounds 30 --rps 50 --seed 42 --strategy coalesce
```

两组使用相同的负载发生器、并发上限、时序和验收条件。默认策略保留每次触发立即调度的行为。仅隔离构建的 coalesce 实验组在每个 Worker 进程内串行执行即时回合扫描。扫描期间的触发合并为一次后续扫描，持续有新触发时继续执行。API 直接发布、定时维护、其他 Worker、恢复输入和工具执行路径不参加合并。实验策略只允许使用带 rps 的 rolling，线上二进制不含实验开关。

- arrivals.jsonl 和 report.json 按负载请求开始时间归属窗口。Attempts、Sent 分别统计活跃请求关联的 F01、F02 观测次数。F02 表示队列发送调用返回成功，可能包含 JetStream 去重。Repeated 是多次尝试的请求数，SamePID 表示其中至少有一个进程多次尝试。WorkerAttempts 只计来自 Worker 的尝试。请求核验结束后的发布可能不在观测内。执行唯一性仍按最终写入者和模型提交证据校验。
- scans.jsonl 按 Worker 进程记录完成的全局回合扫描，包含开始时间、进程、进入时并发数和耗时。按开始时间归属窗口，覆盖该进程的全部回合，含探测会话。退出时未完成的扫描无结束记录。取样与请求数没有一一对应关系。
- resources.jsonl 复用起止和逐轮的 pg_stat_activity 查询，区分活跃、空闲、事务内空闲以及等待锁的客户端连接，排除采样连接。报告列出各项独立峰值，锁等待可能与活跃重叠。离散快照无法排除短暂争用。MeanMessages 是对应窗口内所有消息采样的均值，包含未确认消息。

### V3.9 跨进程发布与 Claim 竞争

```sh
just harness-bench run --profile rolling --rounds 30 --rps 50 --seed 42 --strategy coalesce
just harness-bench run --profile rolling --rounds 30 --rps 50 --seed 42 --strategy api-only
```

仅带持续流量的 rolling 支持 api-only。该策略在隔离构建下抑制 Harness Worker 即时回合扫描，保留 API 直接发布、唤醒与每秒维护扫描，不干预模型恢复和工具执行。此时 scans.jsonl 只采 API，其他策略仍只采 Harness Worker。两组应核对 manifest 的二进制摘要和时序参数，分别报告各窗口的漏发、失败、吞吐、P99、积压和替换收敛情况。只统计成功请求的延迟不足以判定容量达标。

CrossPID 统计同一输入在两个或更多进程中触发 F01 的请求数。MixedWorker 统计既有 Harness Worker 又有其他进程尝试的请求数。两个指标与 SamePID 可能重叠。api-only 用于估计移除 Worker 扫描后剩余的竞争，需要核对 WorkerAttempts 与 CrossPID 是否归零。单 API、独立会话的实验无法覆盖 API 故障、多副本扫描与同线程队列交接。取消即时扫描可能让等待中的下一回合依赖定时补偿，因此该策略不进入生产构建。

在隔离栈启动后，可在另一终端按本轮输出目录名指定 RUN_ID，使用只读管理查询采样，随栈清理结束。两组宜以相同频率从预热前开始采样，并按滚动开始时间对齐。采样会增加一个连接并访问锁管理器，常规验收默认关闭。

```sh
docker exec -i "oma-bench-${RUN_ID}-postgres-1" psql -XAt -U bench -v ON_ERROR_STOP=1 \
  < cmd/harness-bench/diagnostics/blockers.sql | grep --line-buffered '^{' > "tmp/harness-bench/${RUN_ID}/pg-detail.jsonl"
```

pg-detail.jsonl 每 250 ms 记录语句类别计数和 pg_blocking_pids 返回的阻塞关系，不落盘 SQL 或业务内容。kind 为等待方类别，statement 为阻塞方当前或最近语句类别，event 为阻塞方采样时的等待事件。terminal 仅表示当时未观察到该连接继续等待重量锁。MarkPublished 更新 published_at，Claim 的 SetQueuedState 更新同一行的 state。两者可能并发，即使队列只发送一次也会竞争。等待连接数、阻塞关系数与独立事务数含义各异。排队中的等待者也可能阻塞其他请求，快速结束的等待可能没有配对，连续采样也可能重复观察同一事务。

### V3.10 停机取消与数据库锁回收

```sh
go test ./internal/db -run '^TestHarnessCancelTransport$' -count=1
just test-integration ./internal/db -run '^TestHarness(CanceledTransactionReleasesLock|ModelReleased|ClaimConflict|AbandonUnstarted|AbandonWhileCommitting)Postgres$' -v
just harness-bench run --profile rolling --rounds 30 --rps 50 --seed 42 --strategy api-only
```

集成用例使用 TEST_MIGRATION_DATABASE_URL 指向的隔离 PostgreSQL。先锁定回合，再让该事务等待另一行并触发查询取消，拦住 pgx 发出的取消拨号。要求外部连接能释放原租约，容量为 1 的 Worker 池能再次领取，同一个 2 秒窗口内旧 epoch 释放被拒绝、新 owner 能正常释放。单测用进程内管道覆盖取消连接迟迟未返回响应的情况。

滚动复测沿用 V3.9 出错的 api-only 实验组，按回合关联 deliveries.jsonl 的 release_start、release_end、重投与 Claim，另查 pg-detail.jsonl 的事务等待。事务年龄是采样时事务已存在的时长，不是连续阻塞时长。没有观测到超时只能作为本轮结果。持续流量的漏发、请求失败、积压和滚动验收仍单独判定，不因锁回收用例通过而调整门槛。

### V3.12 持续负载与进程强制退出

```sh
just harness-bench run --profile crash --rounds 1 --rps 6 --seed 42
```

crash 仅使用生产策略。每轮依次运行 crash-single、crash-repeat、crash-pair 和 crash-all。触发点为独立探测会话已经领取回合且模拟模型已经返回首段文本。控制器按种子生成案例 ID，再由 ID 派生 100 至 2000 ms 的等待时间和同批退出的其他 Worker。当前持有者由实际投递决定。复测时保留 seed、rps、rounds 和 manifest，实际 PID 与回合归属可以变化。

- 单节点场景终止持有者。重复场景还会等接管者开始生成文本，再终止接管者。双节点和全节点场景在等待任何进程退出前向同批进程发完 SIGKILL。
- 控制器仅操作本轮启动且进程名和运行状态匹配的 Worker。逐个核对操作系统退出信号，确认进程退出，再启动同名新进程并复核 PID 和三节点就绪状态。实验不删除租约、不主动释放任务、不改写消息可见时间。
- 每次接管都要有带正剩余租期的冲突记录、同一回合的新进程、递增的 epoch 和投递序号。最终仅最后的持有者能产生一次 model-commit，随后核对回合终态和两套历史。报告逐次列出退出至接管耗时，重复场景的总恢复时间包含两次等待。
- 沿用首尾各 20 秒的并发流量、最多 64 个在途请求和每个替换窗口至少一个独立提交回执的门槛。并发退出的多个替换窗口可以重叠。负载请求的终态观察上限为 180 秒，以覆盖多次租约自然过期。超过 30 秒的成功请求独立列出，不能直接按原 rolling 的 30 秒超时口径比较。漏发、核验失败、缺失提交证据或积压未清空均不能通过。
- 结束时等待队列清空，额外观察两个 AckWait。保留 tasks.jsonl、faults.jsonl、observations.jsonl、deliveries.jsonl、arrivals.jsonl、backlog.jsonl、resources.jsonl 和两份报告。硬退出可能截断进程本地探针，缺少证据需单独排查。SIGKILL 后旧进程无法恢复执行，存活但失联的旧写者需要单独验证。

### V3.13 网络分区与旧写者隔离

```sh
just harness-bench run --profile partition --seed 42
```

partition 独立运行三个生产时序场景。控制器为每个 Harness Worker 分配独立的本地 TCP 转发端口，覆盖 PostgreSQL 和 NATS 的三个地址。转发仅连接本轮 Compose 分配的 loopback 端口，API 和控制器保持直连。模拟模型返回首段内容后，控制器断开目标进程已有的指定连接，拒绝后续连接，并要求看到实际重连被拒。进程和探针控制通道保持存活。

|场景|断开通道|必须观察到的接管条件|
|---|---|---|
|partition-both|PG 与 NATS|旧 Worker 续租失败，其他进程重投时遇到有效租约，等待后以更高 epoch 领取。确认新持有者开始生成后才恢复旧进程连接。|
|partition-pg|PG|旧进程保持 NATS 连通，续租失败并在重投时出现 Claim 错误。恢复 PG 后，原进程必须等待剩余租约，使用更高 epoch 重新领取。|
|partition-nats|NATS|旧进程仍可续租。控制器必须在其他进程领取前通过 HarnessModelReleased 确认原回合已回到 pending，旧 epoch 及任务匹配，模型租约已失效。仅观察到路由失败或续租停止不能证明允许提前接管。|

每次接管均要求同一回合、同一代码会话和更高 epoch。原消息重投还要求递增的投递次数。对报告正剩余租期的冲突，按 V3.12 的时间下界检查提前接管。控制器在新持有者提交前等待三进程就绪，然后通知原进程内的延迟写入探针以原租约依次调用 RenewHarnessTurn、RecordHarnessModelEvents 的 HarnessModelEnd 路径和 ReleaseHarnessTurn。仅明确匹配 ErrWorkerEpochMismatch 的结果计为拒绝，超时、网络错误、其他错误及成功均使验证失败。旧写者是隔离构建中主动发起的迟到操作，使用原进程、原数据库连接池及真实 DB 方法。正常业务执行仍按原有心跳失败逻辑取消。

逐回合核验两个成功 Claim、唯一新持有者提交、最终状态、会话与线程历史，以及全部队列的清空与两个 AckWait 的观察期。报告 partition 字段记录进程、epoch、网络断开与重连拒绝计数、切断和恢复时刻、接管及旧写入结果。该测试模拟连接被断开及重连失败，未覆盖静默丢包、非对称延迟、多机时钟偏差或外部工具副作用。

### V3.14 基础设施故障与任务恢复

运行 `just harness-bench run --profile infra --seed 42`。独立 Compose 栈使用三个 Harness Worker、三节点 JetStream、真实 PostgreSQL 和 Redis，以及可暂停的模拟模型。每个场景先等到原回合已领取、模型已输出部分内容且三个进程就绪，再注入故障。只允许默认生产时序和策略，三个场景按顺序执行。

|场景|故障证据|恢复门禁|
|---|---|---|
|pg-restart|停止 PostgreSQL 容器并确认退出，至少 6 秒后启动同一容器，比较两次 postmaster 启动时间。|原回合恰好重新领取一次，投递序号和 epoch 递增，可由同一进程领取。对每个带正剩余租期的冲突使用 V3.12 的时间下界。恢复后独立会话必须成功。|
|nats-election|复用 V3 的 OMA_HARNESS_TURNS 流主动切主，确认新 Leader 与原 Leader 不同，两个副本在线且已同步。|切主后验证独立会话，再放行原任务。该场景不覆盖节点宕机、集群失去多数派或元数据 Leader 切换。|
|redis-unavailable|Redis PING 成功后停止容器，确认退出且 PING 失败，至少 6 秒后启动，等待 PING 恢复。|原回合必须在确认停机后、发出启动命令前完成，停机期间和恢复后各完成一个独立会话。|

只有 infra 档位为 PostgreSQL 和 Redis 配置全栈共享的本地 TCP 转发端口。容器退出后关闭连接并拒绝重连，启动后重新读取 Compose 动态端口，再恢复转发。故障仅作用于本次运行创建的容器。测试不改变应用的租约、心跳或重投参数。

逐回合核对代码会话、领取顺序和最后持有者的唯一模型提交，检查 completed、会话 idle、输入处理以及会话和线程历史。最后要求所有队列清空并连续观察两个 AckWait。报告的 infra 字段保留故障和写入证据。停机时长从确认容器退出计至恢复检查通过，包含主动等待；RecoveryMS 从开始注入计至校验完成，包含独立会话及控制器开销。阶段表以容器确认退出或切主确认为起点，同进程升 epoch 不计为跨进程接管。该档位验证单回合恢复，不推断持续负载下的成功率或生产延迟分位数。

### V3.15 持续输入下的 PostgreSQL 重启和 JetStream Leader 宕机

运行 `just harness-bench run --profile infra-load --rps 6 --seed 42`。支持每秒 1–64 条输入，使用生产策略，不接受单独选例或轮数。每个场景预建 40 秒所需的独立会话，按固定速率发起单回合请求，模拟模型每次延迟 250ms。约第 3 秒另启动一个带部分输出屏障的长回合，在确认领取后注入故障。长回合和探活会话单独验收，不进入负载统计。

- PostgreSQL 沿用 V3.14 的容器重启、postmaster 身份和重新领取校验。
- JetStream 读取 OMA_HARNESS_TURNS 的三节点流信息，仅对本次 Compose 栈中的实际 Leader 容器发送 SIGKILL。确认退出后要求剩余节点选出不同 Leader，且能在原节点停机期间完成独立会话。单次流信息查询限时 500ms，防止选举时丢失的响应阻塞整个检查。至少停机 6 秒后启动原节点，核对它已回到集群、两个副本均在线且已同步，再验证恢复后的独立会话。此场景覆盖单节点故障，未测试多数派丢失。

每次输入记录首次请求错误。服务恢复后，首次未取得回执的输入使用原幂等键按目标速率共享的重试额度再尝试一次。等到计划发射窗口结束且对应回合已发出完成标记后，以最多 8 路并发重复提交并核对回执一致，检查回合完成、唯一合法写入者、会话及线程历史。漏发、未恢复、错误写入或证据缺失均判失败。首次失败即使重试成功也计入首次失败率。通过表示所有逻辑输入最终完成，不保证故障期间 HTTP 可用。

|报告项|口径|
|---|---|
|First receipt / While stopped|全窗口首次取得回执数及确认容器退出至请求重启之间发起的输入首次取得回执数，分母分别为计划总数与该时段实际发起数。|
|Finished while stopped|上述停机时段内发起并在请求启动前完成的输入数。|
|P99 / Recovery|从首次发起至 Worker 完成标记的 P99，含重试等待。恢复时间从依赖恢复检查通过算到恢复前已发起的负载输入全部完成，已完成记零。|
|Pending peak / Stream peak|客户端已发起尚未完成的逻辑输入峰值，含等待重试的请求。另按 250ms 采样主流消息数，包含在途消息及探活回合，采样失败单列，不补零。|

逐请求结果保存在 `outage-inputs.jsonl`，故障和流采样分别见 `faults.jsonl` 与 `backlog.jsonl`。两场结束后沿用所有队列连续两个 AckWait 的排空检查。该档位只测已有会话的消息提交，未覆盖故障时创建会话、真实模型或跨机网络。

本档位的隔离构建在 RecordHarnessModelEvents 成功返回且阶段为 HarnessModelEnd 时记录模型提交。提交后的预算检查等操作仍可能因数据库断开而报错，重投时 Worker 会直接确认已经完成的回合。完成时刻取正常 F07 或同回合重投时明确读到 completed 的时间。仅观察到 settled、状态缺失、其他终态或读取错误都不算成功。重投完成同样需要唯一模型提交、正确 epoch、相同回执和一致的持久化历史。逐请求记录的 CompletedOnRedelivery 区分两条路径。

#### 三项依赖同时故障

运行 `just harness-bench run --profile infra-load --strategy combined --rps 6 --seed 42`。沿用上述回执、幂等重试、唯一提交、历史与队列排空检查。三次均先停 Redis 并切断全部三个 NATS 客户端入口，继续接收输入 3 秒后停止 PG，确认三项同时不可用至少 10 秒。每次要求存在 NATS 隔离后、PG 停机前首次获得回执且解除隔离后才完成的输入。记录断开的连接数、拒绝重连数和重启前后的 PG postmaster 启动时间。

| 场景 | 发射窗口 | 恢复次序和额外检查 |
|---|---:|---|
| combined-pg-first | 40 秒 | 先恢复 PG，再恢复 NATS |
| combined-nats-first | 40 秒 | 先恢复 NATS，再恢复 PG |
| combined-expiry | 60 秒 | 强杀已通过 Sticky 直投领取长回合的 w1。先恢复 PG，在 NATS 仍隔离时查到原回合为 pending 且 epoch 未变，再恢复 NATS，要求通过 Global 的 turn_recovery 接管 |

三场均在 Redis 离线时完成独立探活，最后以空目录重启 Redis。第三场再补齐 Worker。恢复耗时从 Redis 就绪算起，包含同键重试排队。各时间点见 `report.json` 的 `infra.Combined`，其中 `Reconnected` 表示开始解除代理隔离，`NATSUp` 表示流查询成功。NATS 节点间复制保持正常，PG 使用原数据卷重启，未覆盖多数派或持久化数据丢失。有限时间内排空只能验证这些故障轨迹的恢复。

### V3.16 提交成功后的响应丢失

使用 `just harness-bench run --profile response-loss --seed 42` 在独立的三节点 JetStream 栈按生产时序验证五个单回合场景。该档位不接受自选用例、负载参数或实验策略。使用真实 PostgreSQL、API 和 Harness Worker，模型由测试端提供可暂停的流式响应。

|场景|注入位置|必须观察到的结果|
|---|---|---|
|api-reply|本地 HTTP 代理已收到成功状态和唯一事件 ID，在向调用方发送响应前关闭连接。|调用方收到 EOF，重试两次均返回代理保存的原始 ID。|
|model-reply|HarnessModelEnd 数据库调用成功返回后，隔离构建向上层返回超时。|Worker 读到终态，正常完成 DoubleAck。|
|ack-request|回合完成后，隔离构建跳过普通完成路径的 DoubleAck 调用并返回超时。|真实 JetStream 重投，同一流序号的后续投递读到 completed，并在终态路径完成 DoubleAck。|
|ack-reply|真实 DoubleAck 成功后向 Worker 返回超时。|JetStream 已确认该消息，观察期内不得重投。|
|model-and-ack|同时丢弃模型提交返回值和第一次 ACK 请求。|第二次投递走终态确认路径，原回合只提交一次。|

每个场景在模型输出暂停时和最后一次 ACK 观测后，用原请求体和原幂等键各重试一次。以会话 UUID 路由探针，按回合 UUID、PID、代码会话与 epoch 核对唯一领取和唯一写入者，统计实际模型请求次数。Worker 在领取前可能退回投递，因此只要求重投的投递次数大于领取时的次数，且流序号一致。所有场景保留观察至队列连续两个 AckWait 为空，随后再次检查数据库终态、会话和主线程历史，要求输入仅处理一次且回复唯一。多次调用模型、重复提交、错误终态、错误回执或与预期不符的投递序列均判失败。

报告的 loss 字段包含回执、匹配次数、事件序列及故障和恢复时刻。耗时从丢失观测至最后一次 ACK 观测，不含后续排空期。HTTP 场景实际断开测试连接；模型与 ACK 场景在隔离构建的调用边界注入超时，未模拟数据库协议包丢失、真实超时等待或外部工具副作用。

### V3.17 外部工具已执行但结果丢失

执行 `just harness-bench run --profile tool-loss --seed 42`。沿用 MCP 预检、三节点 JetStream、真实 PostgreSQL、独立 Tool Worker 和受控的本地 MCP 服务。每次 record 调用先将操作、幂等键、尝试序号和是否生效写入独立的 effects.jsonl 并同步到磁盘。仅在该写入完成后注入故障。测试控制器依据 Tool Worker 探针的进程号、会话、执行回合和工具 UUID 定位正在执行的调用，通过现有 DB 接口读取首个调用的状态。

|场景|故障位置|验收条件|
|---|---|---|
|tool-disconnect|外部服务记录成功后中止 HTTP 响应，Worker 继续运行|调用进入 connection_failed，模型和公开结果显式说明远端结果未知，外部操作只执行一次。该服务器失效后允许后续模型步不再声明此工具。|
|tool-before-save|Worker 已收到成功结果，尚未保存时强制退出|首个调用由 running 变为 lost，返回不确定结果，无重做。|
|tool-after-save|成功结果已入库，Worker 发布完成事件前强制退出|首个调用保持 succeeded，通过持久化结果恢复原始成功内容，无重做。|
|F09|外部服务已写入，尚未发送响应时杀死 Worker|首个调用由 running 变为 lost，返回不确定结果，无重做。|
|F09-idempotent|同 F09，模拟模型看到结果未知后主动用原操作和原幂等键再请求一次|有两次工具调用和两份配对结果，外部服务仅首次写入生效。|

每个场景核验模拟模型收到的历史、会话与主线程的公开工具结果、输入和最终回复。所有场景完成后再观察两个 AckWait，重读落盘账本核对有无迟到或未计划的操作。报告的 tool_loss 字段记录工具 UUID、进程号、故障时刻、首个调用状态和操作计数。该测试不证明任意第三方服务具备幂等性，未覆盖外部存储自身故障、真实模型的重试决策或 Sandbox 工具。

### V3.18 Sandbox 工具副作用一致性

执行 `just harness-bench run --profile sandbox-loss --seed 42`。每个故障窗口都分别运行 Write 覆盖写和 Bash 追加写。六个独立会话使用真实 PostgreSQL、JetStream、服务端、Tool Worker 和 Harness Worker。基准预建 Sandbox 记录，模拟 E2B 续租和模型，使用基准环境签发的 Sandbox 凭证走真实 HTTP 领取、启动和结果接口。本地执行器核对工具名、完整参数和首次 attempt 后，只在独立临时目录执行固定动作。每次操作追加一条独立记录，防止覆盖同一内容掩盖重复执行。

|场景后缀|故障窗口|验收条件|
|---|---|---|
|crash|文件和操作记录可读后杀死执行子进程，不再续租或上报|运行租约与宽限期内持续尝试领取，禁止重新派发。等待后台扫描自然判定 lost，再补报成功。结果只能进入 late_result，模型和两份公开历史必须明确提示结果未知。|
|ack|代理收到结果 PUT 的 HTTP 200 后关闭下游连接，调用方收到 EOF|重传前数据库已为 succeeded。重传相同结果返回原调用和状态，摘要不变。|
|worker|文件已写入、结果尚未上报时，按模型步骤提交探针的 PID 强制重启发起调用的 Harness Worker，执行端存活|原调用仍可上报成功，后续模型步骤收到原结果。两个重启场景串行运行，避免相互影响。|

每组都重传同一结果，再用相同 attempt 和不同内容上报，要求冲突返回 HTTP 409。会话与主线程各有且仅有一对关联的工具事件。所有任务完成后观察两个 AckWait，再核对终态、attempt、可领取任务和操作记录。报告的 sandbox 字段记录调用 UUID、故障证据、结果重传与冲突检查。该场景验证同一次工具调用的恢复语义，未覆盖真实 E2B 镜像、远端 Manager 实现、宿主机掉电持久性或模型主动发起新调用的跨调用去重。

### V3.19 Sandbox 取消与结果上报竞态

执行 `just harness-bench run --profile sandbox-cancel --seed 42`。复用 V3.18 的隔离环境、真实 HTTP 接口和本地执行器。七个独立会话并发运行，分别校验 Sandbox 调用和 Harness 回合。用户中断走 `user.interrupt`，超时场景每 10 秒通过 HTTP 续租，等待实际的 180 秒执行期限，检查停止原因为 deadline。恢复耗时从确认停止请求开始计算，等待期限的时间单独记录在 cancel.ElapsedMS。

|场景|时序|验收条件|
|---|---|---|
|sandbox-write-before-start|已领取，用户中断后才发送 started|调用 cancelled，迟到的启动不能生效，目录为空|
|sandbox-bash-stop|启动后用户中断，执行器确认停止|调用从 cancel_requested 转为 cancelled，目录为空|
|sandbox-write-upload|写入后成功 PUT 已收到 HTTP 100 Continue，用户中断后放行正文|Sandbox 保留 succeeded，回合保持 interrupted|
|sandbox-bash-competing|追加写入后成功和停止两个 PUT 均收到 HTTP 100 Continue，中断后同时放行|一份报告成功，另一份返回 409，保留胜者状态与摘要，文件仅追加一次|
|sandbox-write-completed|回合完成后用户中断|已完成回合和成功结果均保留|
|sandbox-bash-deadline-stop|达到执行期限后确认停止|调用 cancelled，模型收到中断错误，回合正常收尾|
|sandbox-write-deadline-success|已完成写入，直至收到超时停止请求才上报成功|调用 succeeded，模型收到原始成功结果，回合正常收尾|

用户中断发生在回合完成前时，公开工具结果按 CMA 契约显示中断，不能据此推断文件未写入。每组检查迟到冲突结果、会话和主线程历史、回合终态与空闲状态。有已提交结果时还会重放原结果。观察两个 AckWait 后复核调用终态、派发次数、待领任务和文件。未覆盖真实远端进程收到停止信号后的响应时延。

### V3.20 同一回合并行 Sandbox 工具部分完成后的恢复

执行 `just harness-bench run --profile sandbox-batch --seed 42`。沿用 V3.18 的本地执行器、模拟模型和 E2B 续租，四个会话依次注入故障。每个模型步骤一次发出三个并发安全的 Read 和一个必须串行执行的 Write。通过真实 HTTP 领取并启动 A、B。B 的独立进程就绪后保持在读取中，缺失文件场景则在打开文件前等待。检查 A、B 同时 running 后才完成 A。确认同一批次的 A 已结算、B 仍 running、C 为 dispatched、Write 仍 staged 后注入故障。所有场景均重传 A 的原始结果。

|场景|故障及验收条件|
|---|---|
|sandbox-batch-cancel|用户中断整个回合。保留 A，确认 B 收到停止请求，拒绝 C 的迟到启动，Write 从未派发。内部历史区分已派发结果未知与派发前取消，公开工具结果符合现有中断契约。|
|sandbox-batch-worker|杀死并重启模型提交探针对应的 Harness Worker。先完成 C 再放行 B，验证乱序结果归属和后续模型步骤。|
|sandbox-batch-failure|B 打开不存在的文件并报告失败。A、C 的成功结果保留，写入一次。|
|sandbox-batch-loss|杀死 B 的本地读取进程，停止报告。等待生产租约、宽限期和维护扫描使 B 进入 lost，模型及公开历史提示结果未知。|

后续写入只允许在前三项都有结果时执行。按调用 UUID、attempt 和文件操作记录检查重复执行，检查模型历史以及会话、主线程各四对工具事件。观察两个 AckWait 后再次检查终态、可领取任务和文件。这里的 Write 使用固定输入，验证同批串行调度，未覆盖依赖读取内容的条件写入、真实远端 Sandbox Manager 或多工具跨服务原子回滚。

### V3.21 长会话步内压缩恢复

运行 `go run ./cmd/harness-bench run --profile compaction --seed 42`。每个场景先完成六轮对话，首轮包含一次 Write 和对应结果。第七轮由模拟模型返回上下文超限错误，触发生产步内压缩流程。检查摘要请求包含前六轮内容及配对工具记录，第八轮输入不能混入被压缩的历史。

| 场景 | 注入点与验收条件 |
|---|---|
| compact-reply | 仅在基准构建中，在摘要与公开事件事务首次成功提交后、实时推送前返回超时。确认回读后继续执行，摘要仅保存一次。 |
| compact-queue | 暂停摘要响应，提交第八轮输入并确认数据库中已排队，再放行摘要。验证两轮模型请求按序恢复。 |
| compact-crash | 摘要响应阻塞时杀死持有租约的 Worker。确认重投和新 Worker 接管，允许模型收到两次摘要请求，成功保存只能有一次。 |

核对摘要内容的 SHA-256、覆盖序号、恢复后的历史及后续模型请求，会话和主线程各有一次 `agent.thread_context_compacted`。检查 Write 的执行次数和本地文件记录，等待两个 AckWait 后复查。模型超限由模拟响应触发，工具使用本地执行器。未覆盖真实模型窗口、远端沙箱、数据库网络断开、多次连续压缩或提交与通知之间的进程崩溃。

### V3.22 连续三次步内压缩恢复

运行 `go run ./cmd/harness-bench run --profile compact-chain --seed 42`。每个会话有 12 轮问答，第 7、9、11 轮通过模拟上下文超限触发压缩。前两次正常完成，第三次分别注入 V3.21 的保存响应丢失、并发输入和 Worker 宕机。单次压缩仍用 `compaction` 独立复跑。

- 以压缩前实际持久化的消息数作为覆盖序号。第二、三次摘要请求必须依次带上前一份摘要和新增的两轮完整问答。新摘要带上前一份封装摘要的 SHA-256 和最近输入标记。每次恢复检查模型收到的最新摘要、未压缩尾部及顺序，拒绝旧消息或工具记录重复出现。
- 报告的 Prior 记录前两次覆盖序号，Prefix 和 Through 分别记录最后一次预期和实际覆盖序号。序号严格递增，终态及队列排空后按序号反向回读三个检查点，核对全文及最新摘要后的两轮历史，复查首次 Write 的数据库记录与文件。宕机组允许第三次摘要请求重试一次，所有场景均要求成功保存三次，恢复后模型请求共六次。
- 会话和主线程分别按升序跟随 next_page 读取全部公开事件。即使某页可见事件为空也继续读取，遇到重复游标即失败。两处各需 12 对问答、三次压缩通知和一对工具调用及结果。

本场景验证跨压缩的数据传递和恢复，模拟模型无法评估真实摘要的语义保真度。未覆盖第三次摘要提交后、发布通知前进程崩溃的窗口。

### V3.23 步内摘要提交后、实时推送前宕机

运行 `go run ./cmd/harness-bench run --profile compact-commit --seed 42`。沿用 V3.22 的 12 轮会话和三次压缩。基准构建在第三次 `RecordHarnessModelEvents` 摘要事务提交后阻塞返回，此时尚未调用实时推送。控制器校验探针 PID、租约、数据库摘要覆盖序号及哈希，并通过会话历史读取三条不同的压缩事件 ID，再终止持有租约的 Worker。

接管必须有重投、不同 PID 和更高 epoch。三份摘要合计只允许请求三次、成功保存三次。恢复后的会话和主线程压缩事件 ID 必须与宕机前相同且顺序一致。排空后再次读取会话事件和摘要，复查恢复历史和 Write 文件。测试证明持久化历史可读，未验证在线 SSE、Webhook 送达或迁移前历史补发。

数据库回归使用隔离 PostgreSQL，设置 TEST_MIGRATION_DATABASE_URL 后运行 `just test-integration ./internal/db -run '^TestHarnessStepSummaryAtomicPostgres$' -v`。验证失效 epoch 不可写入、越界覆盖序号导致已插入的事件一起回滚，以及同一事件在合法参数下与摘要一起提交。

### V3.24 SSE 断线续传与跨 API 实例恢复

运行 `go run ./cmd/harness-bench run --profile sse-recovery --seed 42`。在 V3.23 的第三次压缩提交后、实时推送前杀死 Worker。两个独立 API 进程共享同一套隔离依赖。以第 10 轮结束时的空闲事件为起点，从第 11 轮开始对照三条真实 HTTP SSE 路径。

| 路径 | 断点 | 验收 |
|---|---|---|
| 持续在线 | 连接始终保留在主 API | Worker 退出后在接管前读到第三次压缩通知。CatchUpMS 为退出确认至客户端读到该事件的间隔。 |
| API 退出 | 第二个 API 的连接收到压缩通知后终止该 API，确认连接中断 | 第 11 轮结束后，使用该压缩事件的 Last-Event-ID 连接主 API，补齐第 11 轮剩余事件，再实时接收第 12 轮。 |
| 客户端主动断开 | 收到第 11 轮首条运行事件后取消订阅 | 在第二个 API 退出后，从首条事件的 Last-Event-ID 重连主 API，补到第三次压缩通知，再接收接管及第 12 轮事件。 |

校验 SSE 的 id、event 与 JSON 中的 ID、类型一致，未请求增量预览时禁止出现预览。用户输入可先出现一次未处理状态，再由同一 ID 转为已处理。只把已处理版本计入持久事件序列，拒绝重复待处理、重复终态和缺失确认。三条路径分别按原始接收顺序与分页历史逐条比对 ID、类型和消息内容，最终空闲后继续观察 3.5 秒。统计以单个组合场景为单位。未覆盖未处理输入本身作为重连游标、慢消费者、代理缓冲或 Webhook 送达。

### V3.25 Webhook 投递故障验证

运行 `go run ./cmd/harness-bench run --profile webhook --seed 42`。本基准采用比[当前 Webhook 投递合同](../webhook-subscriptions.md)更严格的端到端验收标准。业务回合提交后，即使 Worker 在 Webhook 入队前宕机，也要求接收端最终观察到该事件。当前合同允许此窗口丢失，未补发时基准必须以失败退出。

使用隔离 PostgreSQL、三节点 JetStream、真实 API 和 Harness Worker、本地模拟模型与 HTTP 接收端。先创建四个空会话，再从 Webhook API 注册一个仅匹配 `session.status_idled` 的订阅，避免把创建时的空闲通知误计入回合完成。只有该基准的隔离配置启用本地 HTTP 投递。接收端用本次订阅返回的临时签名密钥校验每次请求，不在报告里写入密钥或 HTTP 正文。

| 场景 | 故障注入 | 通过条件 |
|---|---|---|
| hook-response-lost | 接收端已记录效果，随后直接关闭连接，不发送响应 | 再次收到相同事件，返回 204，按 ID 去重后只有一个效果。报告中的 0 表示无响应。 |
| hook-503 | 先后两次返回 503 | 第三次返回 204，失败统计清零。 |
| hook-restart | 首次返回 503 并确认数据库记录失败，在下一次投递前终止并重启承载消费者的 API 进程 | 新旧 PID 不同，重启后重试成功。 |
| hook-before-enqueue | 回合末尾事务提交后阻塞返回，先读取到持久化的 session.status_idle，再杀死写入 Worker | 终态任务重投且 ACK 后仍应交付一次 Webhook。没有发布时报告失败。 |

串行执行。每个场景对照会话、主线程历史和独立 Webhook 流序号增量，要求发布一次、队列清空、接收端只产生一次效果。重试要求签名有效、事件 ID 与正文不变，间隔至少 5 秒。Retry span 是首次到末次接收的时间差，没有请求时的 0 不能解释为立即恢复。所有场景结束后额外观察两个回合 AckWait（30 秒），复查迟到请求及队列积压。HTTP 可能重复，单次业务效果依赖接收端去重。没有覆盖公网、真实第三方、接收端自身重启或最大次数耗尽后的补偿。

2026-12-16 的种子 42 运行中，前三项通过。入队前宕机时已确认业务终态并完成重投确认，Webhook 流序号没有增长，接收端没有收到请求。原始报告保存在运行工作区 `tmp/harness-bench/812d4d5711564893ba1a0adf5ea6969e/`。此结果说明入队前存在缺口，不能从 JetStream 重试成功推断端到端无丢失。后续变更见[独立评审提案](cloud-harness-webhook-delivery-proposal.md)。

### V3.26 模型已返回、回合结算事务回滚

运行 `go run ./cmd/harness-bench run --profile settlement --seed 42`。使用隔离 PostgreSQL、3 个 NATS 节点、3 个 Harness Worker 及模拟模型。每个场景使用独立单轮会话。同一输入在模型输出期间和 ACK 后用相同幂等键重试，要求回执一致。

| 场景 | 故障位置 | 验收重点 |
|---|---|---|
| baseline | 无 | 一次模型请求，一次结算 |
| model-reply | 数据库已提交，返回调用方前模拟响应丢失 | 一次模型请求，确认终态 |
| rollback-once | 模型返回成功后，首次结算提交前回滚 | 确认回滚，恢复后只有一次成功结算 |
| rollback-sustained | 同一回合连续三次在结算提交前回滚 | 同时验证可恢复性和三次模型请求预算 |

V3.26 至 V3.28 的四例基准通过独立 Go build overlay 在事务外取得故障决策。V3.29 更新了注入错误类型和验收条件，见下文。在 `recordHarnessEventsTx` 完成且尚未提交时返回专用错误，触发真实事务回滚。事务返回后才记录 `model-rollback`。不在持锁时等待探针网络请求。此注入模拟确定回滚，不覆盖数据库断网、未知提交结果或无限期故障。

同一回合重领必须保持回合 UUID 和流序号，epoch 与投递次数递增。模型提交、回滚与丢响应证据必须来自当前领取者。允许同一领取者重试结算。校验最终 PG 终态、会话和主线程各一条相同回复、唯一成功提交和 ACK。队列排空后再观察两个 AckWait 并复查。每例执行阶段限时 60 秒，模拟模型最多提供四份成功响应。第 4 次请求用于观察恢复，超过三次即判定调用预算失败。此预算参考 `HarnessModelAttempts`，是本基准的额外要求，生产状态机仅对特定模型错误执行该检查。

每份模拟响应返回 10 个输入、5 个输出 token。报告并列展示模拟请求总量和排空后 `sessions.usage`，V3.26 最初按成功回复校验会话用量，V3.28 起按实际返回完整用量的模型调用次数校验累计值。两者不能直接代表供应商账单或客户费用。首个故障到 ACK 的时间从首次观察到回滚或响应丢失开始计算，正常对照不计算恢复耗时。

2026-12-16 种子 42 的工作区原始报告 `tmp/harness-bench/5b1dc7eda8034ff3923124bbff53adc6/report.md` 记录了 3/4 通过。连续回滚三次后第 4 次模型请求才完成结算，首次回滚至 ACK 为 6238 ms。四次投递均属于同一回合，历史中模型请求开始事件 4 条、结束事件 1 条、最终回复 1 条。已确认存在重复请求，尚未由此证明持续故障下的最大调用次数。

同种子复测目录为 `tmp/harness-bench/dad0d7c3f1cb47728aba70ac06ce3116/`，仍为 3/4，连续回滚后首次故障至 ACK 为 6847 ms。两次均完成清理。复测在排空观察期内另做了一次只读数据库采样，保存在 `attempts.csv`。按 turn UUID 与 epoch 核对，8 条尝试均为 `started`，输入与输出计数为空，定价为 `unresolved`，4 条已关联结算事件。正常对照也出现该状态。Worker 报告缺失价格文件，见 `price-warnings.txt`。该采样未覆盖长期账本恢复，不能确认停留原因或实际费用。后续应按[模型用量账本设计](cloud-harness-llm-ledger.md)分别验证响应流关闭、尝试回写和定价。

### V3.27 流式响应关闭与模型尝试账本

复现命令如下。两个 profile 使用同一随机种子、独立环境和相同的模拟 Messages SSE 响应。第二组为 `bench/claude-sonnet-4-6` 安装只读的合成价格快照。以登记时是否实际取得价格判断分组。

```sh
go run ./cmd/harness-bench run --profile ledger --seed 42
go run ./cmd/harness-bench run --profile ledger-priced --seed 42
```

每组含正常请求与首次结算回滚两种场景，各自增加一个在读取 Facts 前显式关闭响应体的对照。只在这两个 profile 内使用[诊断 overlay](../../../cmd/harness-bench/ledger_overlay.go)。原路径只增加探针。对照路径在流式调用返回后，释放 DirectCall 的互斥锁再执行 Close，避免关闭时再次取锁。报告的 Forced close 统计这项人为干预，计入通用报告的故障命中数。探针包含本地通信，不把这两组耗时作为性能基线。

[校验逻辑](../../../cmd/harness-bench/ledger.go)沿用 V3.26 的回执、租约归属、回滚、唯一成功回合提交、历史回复及队列收敛校验。另按每次模型请求要求登记、响应体关闭、观察回写、模型结束事件和完整用量。模拟模型每次返回 10 个输入和 5 个输出 token。独立账本按请求累计，最终用户可见回复仍只有一条。Observed 表示 ObserveHarnessLLM 调用返回成功。数据库行状态另用只读采样核对。

2026-12-16 两组各 2/4 通过，均收敛且清理成功。下表每行是单组结果，两组的请求数、事件数与用量一致。

| 场景 | 请求 | Close | 观察回写 | 结束事件 | 会话输入/输出 | 尝试状态 |
|---|---:|---:|---:|---:|---:|---|
| baseline | 1 | 0 | 0 | 1 | 10/5 | started |
| ledger-close | 1 | 1 | 1 | 1 | 10/5 | settled |
| rollback-once | 2 | 0 | 0 | 1 | 10/5 | 两条 started |
| ledger-close-rollback | 2 | 2 | 2 | 2 | 20/10 | 两条 settled |

原路径共 6 次调用，均有登记和 Facts，均未调用响应体 Close。显式关闭的 6 次调用全部完成观察回写，3 条有价格记录为 confirmed，3 条无价格记录为 unresolved。显式关闭且首次回滚时，原尝试最终关联结束事件，第二次请求也完成结算。仅凭最终状态无法区分前台恢复和后台扫描各自的贡献。

证据保存在工作区 `tmp/harness-bench/` 下，缺价组为 `157ae82816394de4b6e94b1097d60fb4`，有价组为 `f6b3af0bd2fe425088e5426f3a52f445`。除标准 report.json、report.md 和 observations.jsonl 外，本轮在队列排空观察期内单独采集了 attempts.csv，按回合 UUID 和 epoch 与探针逐条核对，生成 ledger-trace.csv。后两份文件不由基准自动生成。

本次仅验证模拟 Messages SSE 及确定回滚。未覆盖真实供应商扣费、其他协议、回调提前退出或进程宕机。显式关闭只用于定位原因，未改变生产逻辑。V3.28 的回归要求原路径独立通过，并保留重复请求预算检查。详见[用量账本的关闭路径分析](cloud-harness-llm-ledger.md#流式响应关闭路径)。

### V3.28 响应生命周期回归

按种子 42 依次执行 `settlement`、`ledger`、`ledger-priced`。沿用 V3.26 的回滚注入、三次调用预算和 V3.27 的两组价格对照。每次模拟请求都成功返回 10 个输入、5 个输出 token，故会话用量必须与该场景实际调用次数成比例。正常回复数及成功结算次数仍各为 1。短重试和相同回合的新 epoch 都不能丢失已返回的用量。

原路径必须自行关闭响应体并完成回写。显式关闭对照保留原探针，Close calls 统计方法入口次数，包括诊断探针主动追加的关闭。每次请求只能有一次成功的观察回写和一条结束事件。用量齐全与重复调用预算分开验收，记录齐全不抵消超预算失败。

2026-12-16 同一源码副本的复测结果如下。工作区在首次 V3.26 完成后出现 Mapper 接口与生成文件不同步，后续从包含未提交修改的源码副本全量生成，再串行执行全部三组。每个运行目录均在 `tmp/harness-bench/` 下，包含 report.json、report.md、observations.jsonl，以及本轮单独采集与关联的 attempts.csv、ledger-trace.csv。

| Profile | 通过 | 已结算尝试 | 运行目录 |
|---|---:|---:|---|
| settlement | 3/4 | 8/8 | `b0ec76893dac4897956029c6777f54a7` |
| ledger | 4/4 | 6/6 | `bcbf2bcbccb948c2b76395d58f03f7ff` |
| ledger-priced | 4/4 | 6/6 | `a30d6ab1419c41acb70f103f7f4515a2` |

20 条尝试均已关联结束事件，无待恢复项。两组账本场景均在读取 Facts 前完成观察回写。合成价格组的 6 条记录全部为 confirmed，无价格环境保留 unresolved。三组均完成队列收敛及环境清理。唯一失败为连续三次确定回滚后发起第 4 次请求，首次回滚至 ACK 为 6342 ms，累计输入/输出为 40/20，仍只有一次回合提交。这项结果不能证明供应商实际计费，也没有修复重复请求。

### V3.29 主线程模型结果结算重试

通过 `go run ./cmd/harness-bench run --profile settlement --seed 42` 复测。沿用原事务提交前的注入位置，overlay 将原先的通用错误换成模拟的 PostgreSQL `40001`，真实 PostgreSQL 事务回滚。单测另覆盖 `40P01`。本轮没有制造真实并发冲突或死锁，也没有把通用错误纳入重试范围。

`settlement`、`ledger` 和 `ledger-priced` 在三次模型请求预算之外，逐例要求只领取一次、调用一次模型。正常对照、提交后丢响应、一次回滚和三次回滚都应完成一次成功结算。新增 `rollback-limit` 要求四次明确回滚后只提交一次失败终态，确认失败回合的 ACK，会话和主线程无助手回复，只有一次错误事件及一次 `retries_exhausted` 空闲事件。该场景允许失败终态写入成功，未覆盖数据库持续不可写。详见[重试范围](cloud-harness-worker.md#模型结果结算重试)。

2026-12-16 种子 42 的四组结果如下。目录位于 `tmp/harness-bench/`，均含 report.md 和 report.json。前三组另有本轮采样的 attempts.csv 和 ledger-trace.csv。首组在工作区运行，其余三组用相同改动的隔离源码副本全量生成后串行运行，均已收敛并清理。

| Profile | 通过 | 运行目录 |
|---|---:|---|
| settlement | 5/5 | `8a752f5727ad4ad9b19860f10fb76c6e` |
| ledger | 4/4 | `0dd7f110b43a4205a71e7d54ef2fa3ee` |
| ledger-priced | 4/4 | `05be630fa12a41c989d4a2cf95f741c4` |
| response-loss | 5/5 | `edfb37afe07543e0967cdba83d59b540` |

一次、三次和四次回滚从首次回滚到 ACK 分别为 66、257 和 268 毫秒。三次回滚场景从 V3.28 的四次模型请求降到一次。两轮注入的错误类型不同，单次耗时只作观察。前三组的 13 条模型尝试均完成用量结算，每条输入和输出分别为 10 和 5 个 token。模拟价格仅用于验证账本，无法据此推算实际费用。

### V3.30 直投与全局队列恢复

运行以下两组定向验证，基准通过 Go overlay 采集事件。仅在基准构建中写入直投订阅启动标记和进程 incarnation。就绪检查同时核对 Worker 名称、PID、状态文件、启动标记和子进程存活。实际投递以领取证据为准。

```sh
go run ./cmd/harness-bench run --case sticky-recovery,graceful,failback-l1,failback-l2,failback-corrupt --seed 42
go run ./cmd/harness-bench run --profile settlement --seed 42
```

- `route` 区分 direct 与 global。直投的 accepted 只证明目标接受请求，direct-end 记录处理终态。直投没有流序号、投递次数或 JetStream ACK。全局队列的 F07 位于 ACK 前，普通运行的 global-ack 在 DoubleAck 成功后发出。结算场景单独检查 ack-confirmed 或 failed-ack。
- `resume_kind=turn_recovery` 标识恢复唤醒，计数与传输方式重叠。恢复消息可能在另一条流上首次投递。报告将 recovery_received_at 与 first_redelivery_at 分开。相同消息的重投要求流序号相同且投递次数增加。跨进程接管还要求回合身份一致且 epoch 增加。
- `sticky-recovery` 替换旧的 kv-unavailable 场景。首次提交由全局队列领取，第二次由原进程直投完成。第三次确认 Accepted 和直投领取，在执行业务前发送 SIGKILL。等待期间另开独立会话。要求新 Worker 经全局恢复唤醒完成原回合，三个回合只调用三次模拟模型，核对 PG 终态、会话与主线程回复和队列排空。
- 三个缓存回切场景使用本轮隔离 Redis 写入目标 Worker 的真实 incarnation，核对实际执行进程和历史加载来源。该步骤验证指定回切后的缓存正确性，不测量自然亲和命中率。

2026-12-16 种子 42 的证据位于 `tmp/harness-bench/`。测试在包含工作区改动的隔离源码副本中运行，使用真实 PostgreSQL、Redis、三节点 NATS 和三个 Worker，模型由基准模拟。

| 运行目录 | 结果 |
|---|---|
| `5b70677e91fc488386dfb6d73ed0949c` | 修复前失败。30,878 ms 后接管，恢复领取反复出现，未观察到 F07。运行时日志显示 missing harness turn input。 |
| `e98393911b084f598d03f111e7784c11` | 首次复测 2/2。直投恢复与优雅停机均通过。 |
| `6280e69d34cf4d4a825424e8ecdab80d` | 路由与缓存回切 5/5。直投宕机后 30,327 ms 收到恢复唤醒，30,353 ms 接管，30,419 ms 观察到 F07。 |
| `e8a66a1db9794c57a146b8c9f0497d0d` | 结算回归 5/5。每例仅一次模型调用，四次回滚时进入预期失败终态。 |
| `79728c2ed83244a4b9065e3876bb5607` | 同步 Resume 扫描分页改动后复测 1/1。30,181 ms 接管，30,277 ms 观察到 F07，随后确认全局 ACK 并排空。 |

原始用户输入恢复使用领取后返回的回合身份读取持久化消息，见 [Worker 输入恢复](cloud-harness-worker.md)。本批次不覆盖 Accepted 后领取前宕机、Accepted 回包丢失、真实数据库死锁或持续负载性能。

### V3.31 Accepted 故障窗口

运行 `go run ./cmd/harness-bench run --profile accepted --seed 42`，另用种子 73 重跑。该档位采用生产时序，固定串行执行三例。真实 API、三个 Worker、三节点 NATS、Redis、PostgreSQL 与模拟模型运行在隔离环境。Go build overlay 只在该档位插入以下故障和屏障。

| 场景 | 故障窗口 | 必须观察到的证据 |
|---|---|---|
| accepted-before-claim | 接收者已占用槽位并响应，发送者收到 Accepted，接收者在 Claim 前被 SIGKILL | 原接收者没有领取。维护扫描从待发布回合重新发布，出现 scan-published。另一 PID 在 Turns 流首次领取、提交并确认 ACK。 |
| accepted-reply-lost | 接收者已占用槽位，抑制 Core NATS 回包，直投仍执行 Claim。直投成功领取后暂停到观察到全局竞争。 | 发送者未收到 Accepted，立即路径走全局发布。全局 Claim 遇到有正剩余时间的有效租约。直投唯一提交。相同流序号重投后读到 completed 并确认 ACK。 |
| accepted-stale-owner | 直投成功领取后、开始业务前 SIGSTOP，并通过操作系统确认进程暂停。新 Worker 收到 turn_recovery 后先持有新租约，再恢复旧 Worker。 | 新旧进程不同，回合相同，epoch 递增。旧进程的续租、模型提交和释放均返回 ErrWorkerEpochMismatch。旧直投处理返回后才允许新持有者提交。 |

每个场景先提交一轮预热并确认全局 ACK，第二轮必须直投至同一进程。整例只允许两次模拟模型调用，目标回合仅有一次成功模型提交。排空后继续观察两个 AckWait，再核对 PG 终态、会话与主线程历史以及写入者。报告的 epochs 和 commits 仅统计目标回合，阶段表的领取计数包含预热。失败归因可对照 observations.jsonl 和 faults.jsonl。

时间起点分别为确认进程退出、抑制回包、确认进程暂停。终点均为目标回合最后一条 JetStream 消息确认成功。响应丢失场景中的 direct-end 更接近业务完成时间。屏障等待、探针和轮询开销计入本次观察。该档位不测线上延迟分位数、Resume 工具副作用或大批租约同时到期。

2026-12-16 同步 Turn 分页扫描后的复测均通过。下表为故障至最终 ACK 的毫秒数，目录位于 `tmp/harness-bench/`。

| 种子 | 领取前宕机 | 回包丢失 | 旧进程恢复 | 运行目录 |
|---|---:|---:|---:|---|
| 42 | 2305 | 2072 | 30421 | `89f5728569704959b17c114f781f6846` |
| 73 | 2440 | 2070 | 30339 | `2372bb092cca4d1e8fbfd570d7cef9bd` |

两次回包丢失分别在 141 和 160 ms 观察到 direct-end，均有一次 model_lease_held 冲突。旧进程恢复均从 epoch 2 接管至 3。首次试跑 `bf4bb5f4be334002a88a892f460cdc6f` 使用同步分页扫描前的源码，没有单独的 scan-published 断言，保留作对照。

随后同步了 Worker 直投接收互斥锁和槽位释放改动。基准在进入临界区前取得故障决策，在投递协程记录回包抑制，保持探针网络请求在锁外。种子 42 再次运行 accepted，`3ce1ab00597d471286f08a3341e90bc0` 通过 3/3，按上表顺序为 2210、2112、30438 ms。回包丢失后 167 ms 观察到直投完成。额外运行 `go run ./cmd/harness-bench run --case graceful --seed 42`，`5548e790a74b44eea2ab9ddd53ed3e74` 通过，释放后 19 ms 接管。

直投退订改为在接收互斥锁内执行后，重跑 Worker、基准包单测和 graceful，`f003eebb02484b1fbdbab5b6eddc1b26` 通过，SIGTERM 后 23 ms 观察到进程退出，29 ms 观察到接管。

### V3.32 Pending 原子唤醒与批量过期恢复

设置 `TEST_MIGRATION_DATABASE_URL` 指向独立 PostgreSQL 后执行 `just model-sweep-pg`。每个用例创建独立 schema 并运行迁移。测试直接调用生产恢复和发布函数，以调用轮次衡量进度。发送器可注入失败，未启动消息队列或模型。2026-12-16 在 PostgreSQL 17 上通过全部 8 个顶层测试。

- 在第 96 次更新抛出异常。第一批 64 条可见，第二批 64 条全部保持 running 和原租约状态，无部分唤醒。重试后 128 条全部发布，再扫无重复。
- 每批 64 条，每轮最多 8 批。63、64、65、512 条均一轮完成，513 条分为 512、1，2,000 条分为 512、512、512、464。按原会话、线程、回合和 epoch 核对身份，验证租约清除、唤醒 UUID 唯一和发布成功后清除 wake_pending。
- 预置 2,000 条待发布记录，前 64 条持续发送失败。连续 12 轮在首次发送期间另行插入并恢复 64 条过期记录。第 5 轮结束时原始记录全部尝试一次，后续轮次重试失败页。各轮待发布量含失败页，依次为 2064、1616、1168、720、384、448、192、256、192、256、192、256。整页失败会结束本次调用，下一次从当前游标继续。停止新增并解除故障后，先完成旧扫描范围，剩余 128 条，再扫描一轮清零。2,768 个唤醒均成功发送一次。该结果只覆盖给定到达模式及明确的发送失败，未模拟发布成功后回执丢失，也不能换算为每秒吞吐。

独立运行 `go run ./cmd/harness-bench run --case sticky-recovery --seed 42`。3 个 Worker、3 个 NATS 节点和模拟模型下，直投领取后 SIGKILL，故障确认后 30262 ms 收到恢复唤醒，30273 ms 接管，30346 ms 完成，30459 ms 最终确认，独立会话耗时 150 ms。排空观察 30 秒后队列为零，清理成功。此项仅覆盖单回合端到端接管。两组证据位于 `tmp/harness-bench/52e5973167224fc7925035313ae3e5e5/` 下的 `sweep-postgres.log` 和 `report.json`。

### V3.33 两台 Worker 同时退出后的恢复风暴

运行 `go run ./cmd/harness-bench run --profile storm --seed 42`。使用生产租约、3 个 NATS 节点、PostgreSQL、Redis 和 3 个真实 Worker，模型为可暂停的本地模拟服务。通过 Redis 亲和目录为 80 个独立会话指定 w1 和 w2，各 40 个。确认直投领取，暂停在业务执行前，同时 SIGKILL，验证两个进程退出。仅保留 w3，排空恢复队列后才重建另外两台。

默认 64 个槽位中，恢复任务上限 51，新回合预留 13。让恢复请求停在模型响应中，等 80 条唤醒全部进入 JetStream 且 51 条已进入模型，同时提交 13 个新回合。要求全部新回合都进入模型，采集 PG 快照，放行新回合并等待其全部 ACK，随后才放行恢复请求。最终版本按领取时间再次核对放行前恰好接管 51 条。逐回合检查原回合身份、接管 epoch 递增、全局首次投递、唯一模型调用与提交、ACK、PG 终态和双历史一致性。确认替换进程就绪，持续观察队列 30 秒。

2026-12-16 三轮均通过。饱和时均有 29 条未投递、51 条等待 ACK。时间单位为毫秒，报告目录位于 `tmp/harness-bench/`。

| 版本和种子 | 新请求领取 P50 / 最大 | 新请求 ACK P50 / 最大 | 放行至排空 | 第二台退出至最后恢复 ACK | PG 连接 / 锁等待 | 目录 |
|---|---:|---:|---:|---:|---:|---|
| 初测 42 | 51 / 63 | 406 / 422 | 597 | 31762 | 49 / 0 | `88e5ff5a82134863b35cc88f037b7671` |
| 增加替换进程校验 73 | 43 / 49 | 420 / 430 | 534 | 31989 | 45 / 0 | `b4bf44cbb1e1423c97186ef051dfe931` |
| 同步停机与恢复指标改动 42 | 58 / 64 | 355 / 374 | 651 | 32023 | 47 / 0 | `63744fe5911a4ddc801ebf8d14341a3c` |

新请求计时从提交输入开始，不含会话创建。ACK 耗时包含等待其他新回合就绪和采集 PG 快照。每轮仅 13 个新样本，最近秩 P99 等于最大值。PG 为单次采样。此场景验证恢复饱和时的并发预留，持续吞吐、连接池峰值和 2,000 个真实回合同时恢复仍需分别测量。

### V3.34 恢复槽位满载时的新请求容量

沿用 V3.33 双进程 SIGKILL、80 个原回合和单个存活 Worker。51 个恢复请求停在模拟模型响应中，29 个留在队列。所有新回合使用预先创建的独立会话，模拟模型延迟 250 ms。每档按计划时间持续提交，不等待上一个回合完成。每档结束等待新回合全部 ACK 且新请求流清空，再开始下一档。所有档位结束后才放行恢复任务，检查放行前领取的恢复任务恰好 51 个。核对每个回合的领取、模型提交、ACK、数据库终态和主线程与会话历史。

```sh
go run ./cmd/harness-bench run --profile storm-load --seed 73
go run ./cmd/harness-bench run --profile storm-load --rps 20 --seed 42
```

不传 `--rps` 时按下表顺序每档 8 秒。指定 1 至 64 RPS 时单档 60 秒。ACK 延迟从计划到达算起，含压测端调度偏差。未完成量是截至该时刻已计划但还没有 ACK 的请求，包含执行中请求。每 100 ms 采样新请求 JetStream 消息数，含已投递未确认消息。每 50 ms 采样存活 Worker 的 pgxpool，记录总连接、占用和上限。等待是成功获取连接时空池等待计数和累计等待时长的差值，可能包含新建连接。采样峰值可能低于瞬时峰值。

2026-12-16 种子 73 的 1,920 个新请求和 80 个恢复任务全部完成。时间单位为毫秒。窗口内 ACK/s 不包含窗口结束后排空的请求。最后一列从停止注入算至该档最后一个新请求 ACK。

| RPS | 窗口内 ACK/s | P50 | P95 | P99 | 第 4 秒 / 第 8 秒未完成 | 新请求流峰值 | 池占用峰值 / 上限 | 排空耗时 |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 10 | 9.62 | 351 | 368 | 386 | 3 / 3 | 3 | 3 / 30 | 254 |
| 15 | 14.38 | 371 | 484 | 546 | 6 / 5 | 8 | 7 / 30 | 278 |
| 20 | 18.88 | 369 | 874 | 989 | 7 / 9 | 19 | 23 / 30 | 372 |
| 25 | 22.88 | 481 | 1017 | 1125 | 13 / 17 | 26 | 19 / 30 | 589 |
| 30 | 16.75 | 3038 | 6385 | 6562 | 57 / 106 | 106 | 27 / 30 | 6528 |
| 35 | 18.88 | 3595 | 5384 | 5544 | 73 / 129 | 129 | 27 / 30 | 5506 |
| 45 | 20.50 | 4574 | 6440 | 6523 | 105 / 196 | 194 | 23 / 30 | 6512 |
| 60 | 29.50 | 4126 | 7081 | 7418 | 129 / 244 | 242 | 15 / 30 | 7411 |

30 RPS 及以上各档逐秒观察到未完成量连续增长。20 RPS 的 60 秒复测中，1,200 个新请求全部成功，窗口内 ACK 1,185 个，结束后 502 ms 收齐。P50 / P95 / P99 为 467 / 2340 / 2585 ms，提交调度偏差最大 23 ms。第 15、20、30、60 秒分别有 15、51、9、15 个请求未完成。该轮池占用峰值 30/30，空池等待 27 次累计 1589.516 ms，取消 0 次。第 15 至 20 秒占其中 26 次等待，该时段收到 64 个 ACK。池等待与延迟波动同时出现，尚未做因果隔离。8 秒结果不足以保证长期 P99。

按新回合 UUID 和探针 PID 复核，定速轮服务端发起 1,200 次 F01，存活 Worker 对其中 178 个回合额外发起 440 次。F01 位于发送调用前，包含多个发布方对同一回合的重复尝试。每个新回合仅观察到一次成功领取、一次模型提交和一次全局 ACK。后续可分别测量即时扫描和定时扫描对发布次数及池等待的影响。以上结果只覆盖本机模拟模型与固定恢复压力，未测实际模型、长期稳态或生产故障容量。

运行目录位于 `tmp/harness-bench/`。查看 `report.json`、`report.md`、`observations.jsonl`、`backlog.jsonl` 和 `pool.jsonl`。后两轮另有逐请求 `storm-arrivals.jsonl`。放行后恢复队列排空耗时分别为 918、1097、1662 ms。

| 运行 | 目录 |
|---|---|
| 种子 42 初测 10、25、35、45、60 RPS，1,400 个新请求 | `b8cc6eb1dd2c41a984beb262c8772c9e` |
| 种子 73 八档 | `b414454e233648b897eeb40ce877a5a5` |
| 种子 42 定速 20 RPS | `5f69774bb5fc41ef8b5c578220905f22` |

### 确认子进程退出后的提前回收

支持单个 `sticky-recovery` 场景、`storm`、`storm-load` 和 `rolling`。保持 30 秒租约、5 秒心跳和既有维护周期。以下两条命令分别运行默认策略和实验策略。

```sh
go run ./cmd/harness-bench run --case sticky-recovery --seed 73
go run ./cmd/harness-bench run --case sticky-recovery --strategy confirmed-exit --seed 73
```

```mermaid
sequenceDiagram
    participant W as 直投 Worker
    participant P as Supervisor
    participant DB as PostgreSQL
    participant R as 维护扫描与接管者
    W->>DB: 领取初始模型任务
    W->>P: 子进程专属匿名管道登记领取
    P->>W: 在模型启动前 SIGKILL
    P->>P: Wait 确认退出并匹配领取身份
    P->>DB: AbandonUnstartedHarnessClaim
    DB->>DB: 原子清除租约并写入 pending 和恢复唤醒
    opt 基准核验
        P->>DB: 重复补偿必须不生效
    end
    R->>DB: 读取唤醒并经全局队列重新领取
```

运行 `oma-harness-worker --serve --supervise` 可启用单子进程 Supervisor。默认关闭。父进程转发 SIGINT 和 SIGTERM，状态文件中的 PID 属于子进程。只有父进程 Wait 确认对应子进程死于 SIGKILL 才尝试提前回收。父进程在该时刻打开数据库，连接和补偿共用 5 秒上下文，最多并发 4 条。每条独立执行原有 PostgreSQL 事务，单条失败不取消其余操作。子进程异常退出时父进程仍返回失败，重启由外部进程管理器负责。部署需要管理整个进程组，单独杀死父进程不能证明 Worker 已退出。

每次启动单独创建匿名管道，Worker 在初始直投领取成功后、业务执行前登记，退出本次处理时按相同记录注销。登记包含会话外部 ID、租户、会话、线程、回合、代码会话、epoch 和令牌哈希。管道内容不写入观测或报告。进程内串行写入，每次写入设 50 ms 截止时间，写失败关闭登记通道。父进程保留所有完整的未注销记录，忽略末尾半条记录。出现漏登记、父进程丢失、未确认退出或数据库不可用时依赖原有租约到期扫描。PG 检查令牌哈希、epoch、租约有效期、初始任务和模型未启动等条件。已启动、过期或被接管的旧记录不能提前退还尝试次数。

基准直接使用同一个 Supervisor 启动和回收模块，复用控制器已有数据库连接。SIGKILL 场景逐进程检查成功数量并对每条执行第二次补偿，必须不生效。滚动重启走 SIGTERM 正常交接。基准不包含生产父进程冷建连接耗时。

```sh
go run ./cmd/harness-bench run --profile storm --strategy production --seed 42
go run ./cmd/harness-bench run --profile storm --strategy confirmed-exit --seed 42
go run ./cmd/harness-bench run --profile rolling --rounds 2 --rps 15 --strategy confirmed-exit --seed 42
go run ./cmd/harness-bench run --profile storm-load --rps 20 --strategy confirmed-exit --seed 42
```

本地单故障结果如下。保持 30 秒租约和 5 秒心跳，从父进程确认故障起算，单位为毫秒。ACK 取目标任务接管后的 `global-ack` 观测。

| 策略 | 种子 | 收到恢复消息 | 新 Worker 领取 | 完成 | ACK |
|---|---:|---:|---:|---:|---:|
| production | 73 | 30895 | 30915 | 31061 | 31063 |
| confirmed-exit | 73 | 719 | 771 | 1085 | 1091 |
| confirmed-exit | 42 | 233 | 300 | 715 | 719 |
| confirmed-exit 复测 | 73 | 194 | 241 | 391 | 394 |

另有一次服务就绪检查在 45 秒后超时，未注入故障，不计入恢复样本。四次完成故障注入的运行都由另一进程从 epoch 3 接管到 4，故障回合各观测到一次模型提交，队列排空后继续观察 30 秒。每行只有一次故障，不能据此估计 P99 或并发故障下的恢复上限。

### 并发租约与恢复风暴实测

种子 42，三台 Worker，三节点 NATS，真实 PostgreSQL、Redis 和本地模拟模型。两台 Worker 各持有 40 条初始直投租约，第三台负责接管。下表以第二台退出为起点，单位为毫秒。恢复 P99 包含等待模型屏障放行的时间。每轮 80 条时按最近秩计算的 P99 等于最大值。

| 策略 | 恢复数 | 51 条到达模型屏障 | 接管 P50 | 接管 P99 | 最后恢复 ACK | 13 条新请求领取 P99 |
|---|---:|---:|---:|---:|---:|---:|
| production 复测 | 80 | 30312 | 30164 | 31459 | 31806 | 74 |
| confirmed-exit 初测 | 80 | 1724 | 1299 | 6404 | 7401 | 240 |
| confirmed-exit 复测 | 80 | 1372 | 1102 | 2898 | 3380 | 131 |

首次 production 对照中，有一条已直投领取的任务未观察到 Accepted，API 走全局回退，原全局投递先后被租约挡住 15 次，第 16 次因状态已改变被拒绝。旧验收器误报无直投证据。保留该次失败，不计入上表。修正后单独记录 direct_fallbacks。缺少 Accepted 时要求同一回合的 F02、同一条全局消息连续的租约冲突投递以及最终无效或已完成的处理记录。仍要求直接领取、新 epoch 恢复、唯一模型调用、唯一提交、正确 ACK 与持久化终态。两次复测都没有再次触发回退，回归单测覆盖上述 15 次重投及证据缺失。

两轮滚动重启替换 6 个进程，15 RPS 下 686 个请求全部成功，未漏发。替换窗口内 86 个请求的 P99 和最长耗时均为 523 ms。每次替换期间均有独立提交回执。此场景验证正常停机交接，不能用于估计 SIGKILL 的恢复时间。

持续负载每档单独运行 60 秒。保持 51 个恢复任务在模型屏障，29 个等待槽位，每次都等新请求全部 ACK 后才放行恢复任务。下表新请求耗时从计划到达起算，单位为毫秒。

| RPS | 最终 ACK | 窗口内 ACK/s | 领取 P99 / 最大 | ACK P99 | 中点 / 结束未完成 | 结束后排空新请求 | 放行后排空恢复队列 |
|---|---:|---:|---:|---:|---:|---:|---:|
| 20 | 1200/1200 | 18.92 | 3121 / 3349 | 3705 | 7 / 65 | 3249 | 1947 |
| 15 | 900/900 | 13.37 | 6774 / 7010 | 7653 | 5 / 98 | 7419 | 2164 |

两档各自完成全部 80 条恢复。低速档尾延迟更高，且低速档连接池耗尽时的累计等待更少。两次独立短测存在环境和调度波动，无法推断稳定吞吐上限或把排队单独归因于连接池。上述场景的直投目标由测试固定，无法估计线上自然 Sticky 命中率。

### V3.35 重复发布与连接池竞争

在 V3.34 的定速场景中对照三种策略。早期仅 rolling 支持的扫描实验现也支持带 `--rps` 的 storm-load。实验只改基准构建，生产调度、租约、容量与超时均保持原值。示例中的三组应串行执行，低负载对照将速率改为 5。

```sh
for strategy in production coalesce api-only
do
  go run ./cmd/harness-bench run --profile storm-load --rps 20 --seed 42 --strategy "$strategy"
done
```

- production 保留每次 Worker 即时触发独立扫描。coalesce 在同一进程串行扫描，扫描期间的触发合并为一轮跟进。api-only 保留 API 投递、定时补偿和恢复唤醒，关闭 Worker 即时 Turn 扫描。按 Worker 启动标识识别进程，不依赖停机追踪。
- 每个新回合按 F01 统计发送尝试，记录发布进程、重复回合数和跨进程重叠。F02 位于全局发送成功与标记提交之间。已退出测试的迟到观察可能晚于失败快照。只对完整通过的轮次断言唯一模型提交与全局 ACK。
- `pool.jsonl` 每 50 ms 采样存活 Worker。按采样点对 60 秒窗口做差，统计触发、实际扫描、峰值并发和 pgx 获取连接次数。以扫描上下文区分即时 Turn 扫描及其发布链路和其他操作。获取耗时包含连接建立、调度等，慢获取阈值为 1 ms。pgxpool 原生空池等待单独记录，两种耗时不能相加。F01 按请求归组，包含窗口后排空期间的尝试。
- 同一提交同时产生 `session.status_idle` 与 `session.thread_status_idle` 时，两个分支各调用一次 `TriggerHarnessTurnDispatch`。每个扫描都能读取跨会话的 queued 且 published_at 为空的记录。API 发送成功且标记尚未写入时，扫描仍能选中该行。之后的条件更新只保护标记，无法撤销已经发出的消息。
- 在隔离 PostgreSQL 上设置 `TEST_MIGRATION_DATABASE_URL`，运行 `just test-integration ./internal/codesessions -run '^TestHarnessSweep(PublicationOverlap|AcceptedTurnBehindFailures)Postgres$' -v`。测试在 API 发送后暂停写标记，用可控发送器让两个扫描同时到达、先后到达或都不执行。三种情况下同一回合共发送 3、2、1 次，写入标记后再扫均为零。该测试控制时序，不测实际队列吞吐。

2026-12-16 使用相同 Worker、API 二进制和种子 42，模拟模型延迟 250 ms，保留 51 个恢复请求，另有 29 个等待。下面列出最后一轮三组对照。每档停止注入后继续等待 ACK。超时组没有通过最终恢复审计，未计算其成功子集的延迟。

| RPS | 策略 | 新回合 ACK / 计划 | Worker 额外尝试 | 重复回合 | 触发 / 实扫 / 并发峰值 | 空池等待次数 / 累计 ms | ACK P99 ms |
|---:|---|---:|---:|---:|---:|---:|---:|
| 20 | production | 1200/1200 | 1368 | 392 | 2198/2198/22 | 146/7247.5 | 5859 |
| 20 | coalesce | 1200/1200 | 450 | 450 | 1642/1028/1 | 55/2452.4 | 18980 |
| 20 | api-only | 418/1200，超时 | 0 | 0 | 1088/0/0 | 24/1125.9 | — |
| 5 | production | 300/300 | 6 | 3 | 598/598/2 | 0/0 | 709 |
| 5 | coalesce | 300/300 | 23 | 23 | 586/576/1 | 5/313.1 | 1576 |
| 5 | api-only | 300/300 | 0 | 0 | 596/0/0 | 0/0 | 820 |

20 RPS 全部已注入运行中，production 通过 2/2，coalesce 通过 1/2，api-only 通过 0/3，另一次 coalesce 启动超时。API 组出现领取超时，不能据此推断任务丢失。末轮生产组扫描获取连接 3547 次、累计 2574.6 ms，其他路径 33675 次、累计 5216.4 ms。关闭扫描后仍有其他路径的等待。合并组单回合最多一次 Worker 额外尝试，生产组最多 20 次。合并降低单回合重复次数，却不能消除 API 与 Worker 间的重叠。

各组串行运行期间，宿主机其他容器的负载波动显著。数据能证明发布窗口与竞争路径存在，不能确定连接池等待对 P99 的独立贡献。仅凭此结果不切换生产策略。下一步优先在隔离主机验证同一提交只触发一次 Turn 扫描，并覆盖同线程排队、子任务与 API 故障下的交接。所有运行目录、失败原因及原始报告链接见 `tmp/harness-bench/v335/report.md`，受控复现见同目录 `overlap`。

### 空闲事件的会话级即时扫描

前一节记录的是修改前的全局扫描。现在模型提交和输入请求共用同一个空闲通知处理函数。一个事件批次包含任意次会话或线程空闲事件时，最多触发一次 Turn 扫描。线程空闲仍独立触发一次 Resume 唤醒。输入请求已获得直接投递列表时跳过 Turn 扫描，保留 Resume 唤醒。

```mermaid
flowchart TD
    A[提交空闲事件] --> B{含线程空闲}
    B -->|是| C[唤醒 Resume]
    C --> D{已直接投递}
    B -->|否| D
    D -->|否| E[触发一次 Turn 调度]
    E --> F[Worker 即时路径仅扫描当前会话]
    E --> G[非即时路径通知维护循环]
    H[定时维护] --> I[全局游标补偿]
    G --> I
```

即时路径用组织、工作区和会话 UUID 过滤，保留会话有效性、代码会话 active、同线程前序阻塞、其他线程独立就绪和 64 条批次限制。其他全局触发入口与定时补偿继续使用原来的查询范围。该改动不会消除同会话 API 发布与即时扫描之间的竞争，也不改变原有租约和提交约束。实验策略 coalesce 仍使用全局范围，避免把不同会话的触发合并到第一个会话。

- 单测 `TestWakeAfterHarnessCommit` 覆盖重复事件、两种顺序、已有直接投递和线程唤醒。SQL 绑定由 `TestHarnessTurnMapperBindings` 覆盖。
- 指向独立 PostgreSQL 的 `TEST_MIGRATION_DATABASE_URL` 下运行 `just test-integration -p 1 ./internal/db ./internal/codesessions -run '^TestHarness(TurnQueueDispatchGateAndTerminalCleanup|SubagentDelegatesAndResumes|ParallelSubagentsFanInAndIndependentLeases|SweepSessionIdle|SweepPublicationOverlap|SweepAcceptedTurnBehindFailures)Postgres$' -v`。会话定向测试设置 66 个不同会话，拒绝错误组织和工作区，直接选中第 66 个，再用两轮维护投递其余任务。全局扫描的受控重叠实验仍能复现三次发送。
- 复测采用 `go run ./cmd/harness-bench run --profile storm-load --strategy confirmed-exit --seed 42 --rps 20`，另一档改为 15 RPS。使用真实 PG、Redis、三节点 NATS、三台 Worker 和 250 ms 模拟模型。两台进程同时退出后，第三台持有 51 个恢复任务，另有 29 个排队，持续注入 60 秒独立会话的新请求。

| 运行 | RPS | 新回合 ACK | 领取 P99 / 最大 ms | ACK P95 / P99 ms | 实扫 / 扫描峰值并发 | Worker 额外发送 / 重复回合 | 空池等待次数 | 最后未完成 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 本轮改前 | 20 | 1200/1200 | 1609 / 1849 | 1841 / 2177 | 2386 / 20 | 503 / 191 | 17 | 7 |
| 本轮改后 | 20 | 1200/1200 | 232 / 350 | 482 / 664 | 1193 / 3 | 0 / 0 | 0 | 7 |
| 前次改前 | 15 | 900/900 | 6774 / 7010 | 7341 / 7653 | 1604 / 16 | 718 / 236 | 18 | 98 |
| 本轮改后 | 15 | 900/900 | 3093 / 3285 | 3651 / 3898 | 894 / 9 | 0 / 0 | 28 | 6 |

20 RPS 的两次运行在同一工作区先后完成，15 RPS 改前引用前一次 Supervisor 测量。每个请求从计划到达计算，各组均通过 80 条恢复和队列排空检查。20 RPS 两轮窗口内均完成 1193 条。每个新回合使用独立会话，改后没有观测到 Worker 额外发送。该结果不表示所有同会话并发都不会重复发布。

改后 15 RPS 在第 20～30 秒发生短时积压。从 F02 发送成功观测到 Worker 的 received_at，按这一段计划到达的 150 个请求计算，P99 约为 2917 ms。领取到模型提交 P99 约为 1696 ms。两个分位数不能相加。同期存活 Worker 的空池累计等待没有增加。中点有 54 个未完成，结束时回落到 6 个。F02 至 received_at 包含投递、槽位可用性和消费者调度，不能单凭它判定 NATS 或连接池是根因。每档只运行一次，宿主机没有独占，不能据此推算持续容量或固定收益。

### V3.36 同次提交去重与会话级扫描对照

2026-12-17 另跑一组对照，区分减少触发次数与收窄查询范围的效果。仅去重和会话级版本均通过 `go run ./cmd/harness-bench run --case F07,F13,sticky-recovery,F01 --seed 42`，各命中四次故障，最终队列均为空。单测 `TestWakeAfterHarnessCommit` 还核对直接投递已处理时保留 Resume 的行为。

负载沿用 `go run ./cmd/harness-bench run --profile storm-load --rps 20 --seed 42 --strategy production`，低负载改用 5 RPS。每轮包含 80 个恢复回合。下表的全程计数包含恢复回合，额外发布只统计新回合。两份快照均早于后续分阶段计时探针。原始报告与采样点索引见 `tmp/harness-bench/v336/report.md`。

| 版本 | RPS | 新回合 ACK | 全程 Turn 扫描 | 额外发布 / 重复回合 | ACK P99 ms |
|---|---:|---:|---:|---:|---:|
| 旧逻辑 | 20 | 1200/1200 | 2560 | 156/80 | 526 |
| 仅去重 | 20 | 1200/1200 | 1280 | 153/151 | 571 |
| 会话级 | 20 | 1200/1200 | 1280 | 0/0 | 585 |
| 仅去重 | 5 | 300/300 | 380 | 3/3 | 702 |
| 会话级 | 5 | 300/300 | 380 | 0/0 | 561 |

窗口内 ACK 与扫描计数按各自时间戳统计，50 ms 采样边界可能相差一次。旧逻辑和仅去重版来自同一快照，20 RPS 全程扫描从 2560 降至 1280，但额外发布仍有 153 次。后续会话级快照保留去重并收窄查询范围，两个档位均未观察到新回合的额外发布。每组只跑一次且共享宿主机，不能推断 P99 改善或同会话并发下的唯一投递。

另取幸存 Worker 的窗口结束后首个样本与清空观察期末次留存样本，计算空池等待增量。会话级 20 / 5 RPS 分别增加 1562 / 1611 次，累计 8789.623 / 7271.507 ms，80 个恢复回合从解除阻塞到排空分别用时 643 / 483 ms。累计值可跨并发请求叠加。该区间同时覆盖尾部新请求、集中释放与清空观察，归因需要更细的阶段采样。

### V3.37 恢复槽位满载时的新请求分段计时

2026-12-17 按 V3.35 的 confirmed-exit 方式串行运行 15 和 20 RPS，种子 42。每档持续 60 秒。两台 Worker 被 SIGKILL 后，幸存 Worker 的 64 个槽位中有 51 个恢复请求停在模型屏障，另有 29 个等待，剩余 13 个槽位可处理新请求。新请求沿用独立会话和 250 ms 模拟模型延迟。直到新请求全部 ACK 才解除屏障。

`storm-load` 通过构建 overlay 在原有事件上附加时间戳。每个新请求在 `storm-stages.jsonl` 中有一条记录，单位为微秒。报告按阶段给出 P50、P95、P99、最大值，以及按计划到达至 ACK 排序后最慢 1% 请求的各段平均值。样本数向上取整。每个阶段必须覆盖全部计划请求，缺失或倒序的 Worker 时间点会使运行失败。

- `generator` 为实际发送相对计划到达的带符号墙钟偏移。发压按单调时钟调度，墙钟校时可能产生微小负值，本次最低为 −181 µs。`api` 为发出至 F01，`publish` 截止 F02 或实际收件中更早者。
- `backlog` 为发布后至本次拉取循环开始的间隔，可能包含前一轮阻塞的时间。`capacity` 和 `fetch` 分别计入本轮等待容量和 Next 拉取中与发布后重叠的部分。`reserve` 为收到消息至成功预占。表内排队时间先逐条合计这四段再取分位数。
- `prepare`、`pg_claim`、`model_setup` 分别覆盖预占后至开始领取、领取调用、领取返回至模拟模型收到请求。`provider` 到模拟端开始发送结束数据，`stream_end` 到 Worker 开始结束处理。
- `finish` 覆盖 direct.finish 至提交事件，包含模型结束处理和持久化。`settle` 为提交后至开始确认，`double_ack` 截止确认完成。各段包含调度及探针开销，不能直接当作 SQL 执行时间。

| 版本 | RPS | 60 秒内 ACK / 最终 | ACK/s | ACK P50 / P95 / P99 / 最大 ms | 排队 P99 / 最大 ms | finish P99 ms | 最慢 1% 的 finish 均值 ms | 解除屏障至排空 ms |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 改前 | 15 | 893 / 900 | 14.88 | 396 / 482 / 590 / 678 | 1.826 / 2.683 | 153.539 | 142.255 | 603 |
| 改后 | 15 | 896 / 900 | 14.93 | 330 / 351 / 375 / 410 | 0.562 / 5.144 | 51.701 | 55.658 | 353 |
| 改前 | 20 | 1193 / 1200 | 19.88 | 368 / 414 / 489 / 640 | 1.800 / 11.284 | 110.236 | 126.069 | 896 |
| 改后 | 20 | 1194 / 1200 | 19.90 | 344 / 390 / 420 / 486 | 1.504 / 3.302 | 84.184 | 81.102 | 434 |

四组均恢复 80 个回合，无新回合重复发布，窗口内幸存 Worker 空池等待增量均为零。最慢的 9 / 12 个新请求中，除模拟模型外，平均用时最长的都是 finish。15 RPS 改后排队最大值有所增加。两档 API 和领取阶段也变快，宿主机共享且各组只运行一次，不能将全部变化归因于代码。定速测试未测出吞吐上限，也未复现 V3.35 的秒级积压。

本次只缩短结束事务。Finish 在原运行状态、有效期和执行 epoch 条件上增加线程行 worker_epoch 校验，同一条 UPDATE 结束执行并清空租约，减少一次同行更新。历史消息在已有线程锁内每 64 条执行一次 INSERT。批内保留同 ID 首条，数据库先排除已存在的 ID，再按输入顺序连续编号。返回的插入行数推进消息计数，后续批次出错时整笔事务回滚。未修改调度配额、心跳或重试策略。

回归覆盖 `TestStormStageTimes`、`TestStormTailByRequest`、`TestStormLoadEvidence` 和两个 Mapper 绑定测试。独立 PostgreSQL 17 上通过 `just test-integration -p 1 ./internal/db -run '^TestHarness(ConversationBatch|ConversationStore|WatermarkIncrementalRangeAndClaimMetadata|TurnQueueDispatchGateAndTerminalCleanup|SubagentDelegatesAndResumes|ParallelSubagentsFanInAndIndependentLeases|CompactionAfter.*|CompactionRetriesExhaustedFailsTurn|SubagentCompactionPreservesReport|CompactionInterruptDoesNotPersistSummary)Postgres$' -v` 检查批量写入、跨批去重、原子回滚、租约清理和压缩恢复。四次本地报告索引位于 `tmp/stage/report.md`。

### V3.37 恢复集中释放时的连接池竞争

`storm-load` 在幸存 Worker 的 pgx 获取连接探针上按调用路径互斥计数，使用基准构建 overlay 传递上下文。生产 Worker、连接池配置、租约和发布策略均不变。沿用 50 ms 采样，新增 `recovery_pool`，保留原始 `pool.jsonl`。最后一个注入窗口结束后分三段记录。

| 区间 | 起止 |
|---|---|
| tail | 注入截止至解除模拟模型阻塞，含新请求收尾和统计 |
| release | 解除阻塞至 80 个恢复回合 ACK 且队列为空 |
| post-drain | 队列清空后 1 秒，可能包含恢复实例启动期间的活动 |

增量归到采样结束时刻所在的左闭右开区间。跨边界样本会使释放末尾的获取计入清空后，因此按路径汇总时合并后两段。空池次数和累计等待取 pgx 池级统计。路径计时从开始获取到返回，含连接建立、调度和失败尝试，不含后续持有连接执行 SQL 的耗时。两种计时不可相加，也不能把路径耗时直接当成空池等待。各路径的累计时间可并发重叠。

`Trace.paths` 按 other、claim、work、finish_other、resume、turn、settle、renew、finish_prepare、finish_record、finish_webhook、finish_budget 排列。各项为获取次数、至少 1 ms 的次数及累计纳秒。work 覆盖执行阶段未被更细标记覆盖的获取，resume 统计待发 Resume 扫描，turn 统计即时 Turn 扫描。finish_record 包含结束事件的事务和公开事件发布，finish_webhook 只观察同步入队路径。缺少任一阶段样本，或释放段缺少提交或结算获取证据时，验证失败。

2026-12-17 在共享宿主机运行 `go run ./cmd/harness-bench run --profile storm-load --rps 20 --seed 42 --strategy production`，另以 5 RPS 复测。每轮强杀两台 Worker，幸存者保留 51 个恢复回合占槽和 29 个排队。每轮 60 秒注入，独立会话，模拟模型延迟 250 ms。未注入额外查询延迟或占用连接。三轮均恢复 80 个旧回合，新回合全部 ACK，额外发布为零，最终队列为空。

| 探针 | RPS | 新回合 ACK | ACK P99 ms | 注入期空池次数 | 释放至排空 ms | 释放段空池次数 / 累计 ms | 清空后次数 / 累计 ms |
|---|---:|---:|---:|---:|---:|---:|---:|
| 初测，结束路径合计 | 20 | 1200/1200 | 3753 | 36 | 427 | 783 / 4396.480 | 0 / 0 |
| 细分 | 20 | 1200/1200 | 677 | 9 | 402 | 857 / 5709.314 | 17 / 4.665 |
| 细分 | 5 | 300/300 | 388 | 0 | 474 | 1136 / 6649.433 | 0 / 0 |

三轮 tail 均无空池等待。下表列出细分版从解除阻塞到清空后 1 秒的累计获取时间。两档获取次数相同。

| 路径 | 次数 | 20 RPS ms | 5 RPS ms |
|---|---:|---:|---:|
| 结束准备 | 400 | 801.102 | 1243.815 |
| 事件提交及发布 | 80 | 1392.642 | 1260.061 |
| Webhook 入队 | 240 | 1238.420 | 1225.054 |
| 预算与用量同步 | 240 | 546.898 | 611.839 |
| Resume 扫描 | 80 | 633.336 | 671.944 |
| Turn 扫描 | 80 | 616.995 | 665.914 |
| Claim | 58 | 0.029 | 48.649 |
| 结算 | 80 | 25.204 | 58.215 |
| 其余执行 | 530 | 297.386 | 681.992 |
| 未分类 | 189 | 163.027 | 211.428 |

两档释放时均用满 30 个连接。结束路径累计获取耗时占比约 69.6% 和 65.0%，每回合共 12 次获取。其中 11 次位于事件提交及发布之外。该分布说明哪些路径在等待获取连接，定位长期占用连接的事务还需要获取到归还的持有时间。初测最慢 1% 的新请求平均有 2811 ms 落在 backlog 段，发生在解除阻塞之前。不能用之后的空池峰值解释该轮 P99，亦不能从这几轮推断固定容量。

回归见 `TestRecoveryPoolWindows`、`TestNestedAcquirePaths`。原始报告索引位于 `tmp/harness-bench/v337/report.md`。

### V3.38 恢复期间的连接持有与竞争

V3.37 的获取耗时只覆盖申请连接到拿到连接。V3.38 在 `storm-load` 的 Worker 构建探针中按 pgx 物理连接配对成功的 `TraceAcquireEnd` 和 `TraceRelease`。持有从获取成功起算，到调用归还时结束，包含连接借出期间的 SQL、锁等待、事务提交和应用处理。失败获取不生成持有记录。连接对象只作进程内配对键，`pool.jsonl` 按批写出路径编号、起始时间、获取和持有纳秒数，不记录 SQL、参数或连接标识。路径编号沿用 V3.37 顺序，从 0 开始。

对幸存 Worker，从解除阻塞到队列排空按借还时间重建并发。样本每 50 ms 写一次，时长计算使用单次借还的时间戳。跨界持有按交集累计连接占用，P95 和最大值使用与窗口相交的完整持有时长。读取到排空后 1 秒以覆盖末尾归还。配对异常、仍有排空前借出的未归还连接、无占用证据或峰值超过池上限，均拒绝通过。

将全部连接已借出且另有至少一次最终成功的获取正在进行的区间记为满池竞争时段。按路径对同时借出的连接数积分，单位为连接毫秒。各路径合计应等于竞争时长乘以池上限。该指标只覆盖可观测的借出区间，不含归还回调后的内部处理和取消的获取。pgx 的空池等待仍按原池级计数单独统计。

2026-12-17 运行 `go run ./cmd/harness-bench run --profile storm-load --rps 20 --seed 42 --strategy production`，另以 5 RPS 复测。每档一次，沿用 51 个占槽、29 个排队、独立会话持续注入 60 秒的场景，未启用人工延迟和连接占用。每轮恢复 80 个旧回合，新回合均收到 ACK，未观测到额外发布，最终队列为空。

| RPS | 新回合 ACK | ACK P99 ms | 恢复排空 ms | 满池竞争 ms | 空池等待次数 | 借还样本 |
|---|---:|---:|---:|---:|---:|---:|
| 20 | 1200/1200 | 522 | 380 | 172.779 | 899 | 1977 |
| 5 | 300/300 | 1155 | 462 | 201.633 | 850 | 1978 |

| 路径 | 每轮借出次数 | 20 / 5 RPS 持有 P95 ms | 20 / 5 RPS 满池竞争占比 |
|---|---:|---:|---:|
| 结束事件提交及发布 | 80 | 90.199 / 111.718 | 72.0% / 70.3% |
| 结束准备 | 400 | 5.254 / 6.573 | 9.7% / 11.4% |
| 预算及用量同步 | 240 | 7.821 / 10.498 | 6.4% / 5.8% |
| 其余执行 | 530 | 14.065 / 17.636 | 3.8% / 5.5% |
| Webhook 入队 | 240 | 2.743 / 2.233 | 3.5% / 2.5% |
| Resume 扫描 | 80 | 3.854 / 4.298 | 1.9% / 1.8% |
| Turn 扫描 | 80 | 3.211 / 2.730 | 1.6% / 1.4% |
| Claim | 58 | 24.748 / 27.479 | 0.2% / 0.1% |
| 结算 | 80 | 1.556 / 2.537 | 0.3% / 0.5% |

结束事件提交路径 `finish_record` 在整个释放窗口占用 5558 / 6586 连接毫秒，占全部持有时间的 53.6% / 52.9%。两轮中该路径都曾同时持有全部 30 个连接。满池竞争的占用主要集中在此路径。下一步可在 `RecordHarnessModelEvents` 的事务内区分锁定、事件写入、模型历史、状态推进与提交耗时。现有证据不能定位到某条 SQL，也不能用恢复阶段的竞争解释解除阻塞之前的新请求 P99。

测试覆盖 `TestCheckoutPairing`、`TestHoldContention`。原始报告和借还记录索引位于 `tmp/harness-bench/v338/report.md`。

### 51 个恢复槽位持续占用时的十分钟故障注入

在仓库根目录运行以下命令。普通 `storm-load --rps` 仍按 60 秒执行。`--storm-pressure` 仅用于定速 storm-load，当前支持 1～20 RPS。

```sh
go run ./cmd/harness-bench run --profile storm-load --strategy confirmed-exit --rps 15 --seed 42 --storm-pressure
```

三台 Worker 中两台同时 SIGKILL，确认退出后补偿 80 次领取。幸存 Worker 的 64 个槽位有 51 个恢复回合保持模型流，29 个恢复回合排队，留下 13 个槽位。每个新请求使用独立会话，模型延迟 250 ms。600 秒内持续注入，不在故障之间排空。所有新请求 ACK 后才放行恢复流。最终逐回合检查领取、epoch、模型次数、提交、ACK 和 PG 终态。

长测有一项专用时限。投递默认 2 分钟会导致长请求重新领取，因此该模式下的 Worker 启动参数为 `-timeout 12m`，清单与 Markdown 标明此差异。恢复模型每分钟发送原回复的下一个字符，最后放行时发送余下内容，避免触发 5 分钟流空闲保护。30 秒 PG 租约、5 秒心跳、调度配额和生产默认值均保持原样。

故障只作用在孤立压测栈的幸存 Worker。第 60 秒开始每隔 90 秒注入一次，每次计划持续 10 秒。奇数次在 pgx TraceQueryStart 模拟每次查询额外 4 ms 等待，包括事务内查询。偶数次临时从同一连接池借出 29 条连接，完成后归还。前者未修改 PG 服务端，后者为极端竞争。按 50 ms 采样，校验实际延迟查询数、持有连接数、空池等待和时间覆盖。注入线程也计入池级等待次数。按计划到达时间取故障前、期间和结束后各 10 秒的请求，每组 150 条。ACK 从计划到达起计。排队按每条请求从发布确认或收件较早者至成功预占计算，服务时间从预占至 ACK。

#### 2026-12-17 本地结果

| 起始秒 | 故障 | ACK P99 前 / 中 / 后 ms | 排队 P99 ms | finish P99 ms | 平均服务 ms | 空池等待次数 |
|---:|---|---:|---:|---:|---:|---:|
| 60 | 查询延迟 | 628 / 1499 / 409 | 502 | 856 | 787 | 0 |
| 150 | 连接竞争 | 444 / 1323 / 474 | 430 | 469 | 654 | 4030 |
| 240 | 查询延迟 | 629 / 947 / 433 | 50 | 386 | 740 | 0 |
| 330 | 连接竞争 | 594 / 1931 / 754 | 1041 | 599 | 874 | 4162 |
| 420 | 查询延迟 | 1254 / 955 / 489 | 68 | 383 | 794 | 0 |
| 510 | 连接竞争 | 721 / 5039 / 2311 | 4131 | 1384 | 1012 | 2697 |

- 9000 个新请求全部 ACK，窗口内完成 8993 个，14.99 ACK/s，最后一个在停止发压后 304 ms 完成。ACK P50 / P95 / P99 / 最大为 377 / 1096 / 3300 / 5104 ms，514 条超过 1 秒。排队 P99 / 最大为 2320 / 4196 ms。队列采样峰值为 76 条，连接获取取消 3 次，新回合重复发布 0 次。80 个恢复回合全部完成，解除屏障后 459 ms 排空。
- 最慢 90 条全部在第 510～520 秒到达。其平均 ACK 用时 4077 ms，平均排队 2988 ms，占总时间的 73.3%。其中在本轮拉取开始前已平均等待 2896 ms，Next 本身平均仅 1.3 ms。此后两个 10 秒窗口的 ACK P99 为 2311 和 1763 ms，第 540～550 秒降到 454 ms。
- 13 个槽位承载 15 RPS 时，每条请求可用的平均槽位时间约为 867 ms。预占至 ACK 是近似量，未包含 ACK 后的释放开销。最后一次竞争窗口的平均值为 1012 ms，持续同等负载会积压。将借还区间裁剪至第 510～520 秒，扣除 29 条注入连接（Other 路径持有超过 8 秒），业务路径共持有约 9.99 连接秒，finish_record 3.78 秒、work 2.76 秒、claim 1.51 秒。可优先继续分解结束事件写入事务。连接持有时间包含调度与 I/O 等待。
- 第 360～370 秒未注入故障，ACK P99 也达到 1740 ms。共享宿主机上单次连续运行，每类故障重复三次，窗口间有残留积压。不能据此把所有长尾归因于连接竞争，也不能将 12 分钟投递时限的结果外推为生产 2 分钟时限下的保证。

回归用例为 `TestPressureSchedule`、`TestPressureStream`、`TestPressureSlices`。报告索引在 `tmp/pressure/report.md`。首轮因默认投递超时产生重复领取，第二轮因模型流空闲超时提前停止，均排除在结果之外。

### V3.39 模型结束事务的调用耗时

目标是解释 V3.38 的 `finish_record` 连接持有时间。仅在 `storm-load` 构建 overlay 中给 Yourbatis Executor 增加阶段和 Statement ID，按 pgx 连接关联查询开始、结束和归还。保留原 Executor 的方言、DatabaseID、事务和参数绑定。记录方法名、相对时间和成功状态，不记录 SQL、参数、会话标识或连接地址。原始调用位于 `pool.jsonl` 的 `Data.holds[].tx.calls`，摘要位于 `report.json` 的 `results[].storm.holds.Transactions`。

仅纳入解除阻塞至排空之间开始的结束事务。逐笔要求 BEGIN、提交前各阶段、COMMIT 完整，所有调用成功、互不重叠、位于持有区间内，共 80 个事务。阶段 P95 先在单个事务内求和再排序，方法 P95 按单次调用排序。调用间隙用完整持有时间减去所有 pgx 调用时间计算。pgx 调用包含驱动、网络、服务端执行和结果读取，不等于服务端 SQL 执行时间，调用次数也不代表 TCP 包数。

基准在释放前启动隔离 PostgreSQL 17 的 psql 观察连接，按 3 ms 目标间隔采样 `pg_stat_activity`，收到连续样本才解除阻塞。按宿主机收到样本的时间截取释放窗口。观察连接排除自身，按整个测试库聚合活动和事务内空闲的后端，不关联具体 SQL。采样不足、未覆盖排空或采样进程失败时不通过。原始事件在 `pg-waits.jsonl`，可能漏掉短等待。启动观察连接增加了释放前的准备时间。探针存在额外测量开销，不能直接用前后两版排空时间推算性能变化。

2026-12-17 在同一代码快照上串行运行 `go run ./cmd/harness-bench run --profile storm-load --rps 20 --seed 42 --strategy production`，另一档改为 5 RPS。每档一次，51 个恢复任务占槽、29 个排队，新请求独立会话注入 60 秒，未开启人工查询延迟和连接占用。两档分别收到 1200/1200 和 300/300 个新回合 ACK，各恢复 80 个旧回合，无额外发布，最终队列为空。新请求 ACK P99 为 642 / 1287 ms，均在解除阻塞前完成。恢复排空用时 555 / 388 ms。

| 阶段 | 每事务调用 | 20 / 5 RPS 持有时间占比 | 20 / 5 RPS 阶段 P95 ms |
|---|---:|---:|---:|
| 空闲状态事件及用量结算 | 22 | 46.2% / 47.6% | 59.38 / 49.12 |
| 模型输出及请求结束事件 | 9 | 21.8% / 21.2% | 40.45 / 25.92 |
| 模型对话历史 | 5 | 9.4% / 8.7% | 20.10 / 12.22 |
| COMMIT | 1 | 8.6% / 8.5% | 15.64 / 15.59 |
| 删除回合、读取输入、检查队首 | 3 | 4.3% / 3.8% | 8.79 / 4.95 |
| 会话锁定查询 | 1 | 2.9% / 3.2% | 5.27 / 4.12 |
| 租约锁定查询 | 1 | 2.0% / 2.0% | 6.43 / 3.14 |
| 回合锁定查询 | 1 | 1.5% / 1.6% | 4.10 / 2.75 |
| 状态推进与租约释放 | 1 | 1.7% / 1.6% | 4.25 / 2.42 |
| BEGIN | 1 | 1.0% / 1.2% | 2.03 / 1.96 |
| 调用间隙 | 0 | 0.5% / 0.5% | 0.88 / 0.50 |

160 个事务各有 45 次调用，平均持有连接 101.88 / 73.11 ms。两段事件写入合计占 68.1% / 68.8%。其中每笔事务调用 `SessionThreadMapper.FindByExternalID` 5 次、`List` 2 次、`FindPrimary` 2 次，累计占 **27.7% / 29.6%**。仅空闲阶段的 4 次按 ID 查询和 2 次列表查询合计占 17.4% / 19.8%。另有 5 次 `SessionEventMapper.InsertIfAbsent`，占 10.1% / 10.3%。这些分组与阶段表重叠，不能相加。调用次数适用于本轮普通根线程结束路径。

20 / 5 RPS 分别有 180 / 129 个时间样本，合计 4009 / 2869 个后端观测。其中事务内空闲 1917 / 1266 次，LWLock/WALWrite 677 / 397 次，IO/WalSync 115 / 80 次。未采到 Lock/tuple 或 Lock/transactionid，20 RPS 另有一次 Lock/extend。锁定查询包含正常读写与网络时间，不能视为纯锁等待。WAL 等待存在，不能把全库后端计数换算成单笔 COMMIT 的耗时占比。

下一步优先核对 `session_events.go` 和 `session_event_state.go` 内同事务的线程读取。仅在身份与状态仍有效时复用结果，跨 `SetStatus` 的判断必须读取更新后的状态。不要据此移除租约校验、放宽原子提交或缓存跨事务状态。复测需覆盖多线程、子任务、状态镜像和下一回合排队。

测试见 `TestFinishTransactions`、`TestRecordQueryScope`、`TestStormTransactionOverlay`。原始报告与失败记录见 `tmp/harness-bench/v339/report.md`。

### V3.40 模型结束事务的线程读取复用

沿用 V3.39 的 `storm-load`、`production`、seed 42 和 60 秒注入窗口。2026-12-17 两档各运行一次。每档 80 个旧回合全部恢复，新回合分别完成 1200/1200 和 300/300，无重复发布，两次环境清理成功。

| 指标 | 20 RPS，V3.39 → 本轮 | 5 RPS，V3.39 → 本轮 |
|---|---:|---:|
| 旧回合每笔结束事务 pgx 调用（含 BEGIN、COMMIT） | 45 → 39 | 45 → 39 |
| 其中线程读取次数 | 9 → 3 | 9 → 3 |
| 线程读取占连接持有时间 | 27.7% → 5.3% | 29.6% → 4.9% |
| 结束事务平均持有连接 ms | 101.88 → 50.26 | 73.11 → 55.42 |
| 恢复窗口连接等待次数 | 989 → 812 | 885 → 1237 |
| 恢复排空 ms | 555 → 348 | 388 → 451 |
| 新回合 ACK P99 ms | 642 → 1009 | 1287 → 388 |

逐笔核对两档 160 笔恢复事务，每笔均有两次 `FindEventPrimary`、一次 `HasActiveThread`。空闲阶段调用从 22 次降至 17 次，模型事件阶段从 9 次降至 8 次。此计数限于基准的普通根线程结束路径。子线程、状态镜像、排队、回滚和活跃线程判断通过 12 项真实 PostgreSQL 测试单独验证，包括 `TestHarnessThreadChecksPostgres`、`TestChildStatusMirrorSurvivesAppliedStatePostgres`、`TestSessionEventThreadActivityPostgres`。

本次快照包含线程读取复用、轻量线程查询以及新回合事务观测。单轮对照支持调用次数减少，无法区分各项改动的耗时贡献。20 RPS 新回合尾延迟和 5 RPS 排空时间均有上升，尚不能推断端到端延迟稳定改善。原始报告和分阶段对照见 `tmp/harness-bench/v340/report.md`。

### V3.41 新回合 ACK P99 与 WAL 等待

2026-12-17 在同一隔离快照上串行运行三轮 `storm-load --rps 20 --seed 42 --strategy production`。每轮重新创建 PostgreSQL 17、3 个 NATS 节点和 3 个 Worker。先在默认磁盘卷运行，再仅将隔离库 WAL 目录放在 tmpfs，最后还原磁盘。三轮均开启 WAL I/O 计时、同步提交和 fsync。tmpfs 断电会丢数据，只用于合成负载诊断。

| 新回合注入期 | 磁盘 A | WAL 临时内存盘 B | 磁盘 C |
|---|---:|---:|---:|
| ACK P50 / P99 ms | 349 / 1008 | 315 / 470 | 350 / 1111 |
| 模型结束事务 COMMIT P99 ms | 116.26 | 1.63 | 108.58 |
| 同时等待 LWLock/WALWrite 的后端峰值 | 44 | 0 | 20 |
| 幸存 Worker 连接池占用峰值 / 上限 | 30 / 30 | 20 / 30 | 16 / 30 |
| 获取连接等待次数 | 107 | 0 | 7 |

本轮单独从饱和时刻启动 psql，以 10 ms 目标间隔采集 pg_stat_activity 聚合和 pg_stat_wal 累计计数。按数据库时间截取计划首个到达至最后 ACK，与 storm-stages.jsonl 和 pool.jsonl 对齐。基准原有 pg-waits.jsonl 只覆盖后续解除阻塞窗口。将同一次采样有 IO/WalSync 且至少 5 个 LWLock/WALWrite 等待者作为拥塞标记，三轮分别有 161、0、148 个请求与标记重叠，最慢 12 个中分别有 12、0、12 个。采样时间整体偏移 ±50 ms 后尾部计数不变。请求时间越长，重叠概率越大，不能将重叠时长全算作该请求的等待。C 轮尖峰期间有 191 ms 采样空白。

本机两轮秒级尖峰的主要共同因素是 WAL 同步写入变慢后多个数据库连接排队。A 轮两次主要拥塞均先于连接池满载，C 轮池未满仍出现尖峰。内存组还有发布和收尾延迟。实验未确定底层存储抖动来源，不能外推生产环境或其他负载。保持生产持久性、池大小和租约配置。三轮共完成 3600 个新回合并恢复 240 个旧回合，无重复发布，最终队列为空。采样和复算见 `tmp/harness-bench/v341/report.md`。

### V3.42 线程读取优化与新回合结束事务长测

2026-12-17 运行三次 `go run ./cmd/harness-bench run --profile storm-load --strategy confirmed-exit --rps 15 --seed 42 --storm-pressure`。每轮连续 600 秒、51 个恢复回合保持模型流、29 个等待，幸存 Worker 留出 13 个新请求槽位。沿用长测专用 12 分钟投递时限和 250 ms 新请求模型延迟。未改动生产超时、事务边界、持久性、租约及配额。

事件写入通过 `FindEventPrimary`、`FindEventThread` 按 workspace_uuid 和 session_uuid 读取 UUID、外部 ID、状态与 agent_snapshot，避开活动指标计算。主线程身份复用要求工作区、会话和线程外部 ID 匹配，UUID 非空。子线程单独解析。判断能否生成 usage 和 idle 时，`HasActiveThread` 只检查未删除的 running 或 rescheduling 线程。原有完整线程列表和对外响应不变。

本轮包含同一工作区 V3.40 的状态复用。仅 Cloud Harness 历史批次第一条源事件可向首个派生事件提供主线程状态，不能用于其他线程。写入线程状态后，usage 重新检查活跃线程，其结果只传给紧邻的会话 idle 判断。复用不会跨源事件或事务。这里依赖同一会话事件写入的串行化，直接绕过该边界的并发状态变更不在这组测试保证范围内。

新报告的 `new_transactions` 按幸存 Worker 的连接借出时间，从首个负载窗口开始统计至解除屏障之前，包含停止发压后才完成的新请求。与恢复窗口的 80 个事务分开核验，分别检查事务数、BEGIN / COMMIT、失败调用、阶段完整性和时间顺序。基线从 `pool.jsonl` 按同一边界回算。以下耗时均为毫秒。线程读取用时是每笔事务中 SessionThreadMapper 读调用的总耗时，不含 SetStatus。ACK 从计划到达计算。

| 指标 | 改前 | 改后首轮 | 改后复测 |
|---|---:|---:|---:|
| 每笔新回合结束事务调用数，含 BEGIN / COMMIT | 45 | 39 | 39 |
| 每笔线程读取均值 | 17.28 | 2.13 | 1.43 |
| 连接持有均值 | 41.41 | 37.11 | 26.62 |
| 连接持有 P50 / P95 / P99 | 26.99 / 212.35 / 237.69 | 16.19 / 188.48 / 333.75 | 14.59 / 174.44 / 195.64 |
| 模型输出和请求结束事件写入均值 | 8.47 | 6.89 | 5.12 |
| 回合空闲事件处理均值 | 21.96 | 13.72 | 9.83 |
| COMMIT P99 | 14.14 | 74.77 | 22.48 |
| 排队 P99 | 93 | 3066 | 273 |
| ACK P50 / P95 / P99 / 最大 | 343 / 749 / 1022 / 1507 | 332 / 1232 / 4169 / 6044 | 327 / 718 / 1161 / 2678 |
| 600 秒内 ACK 数 | 8995 | 8995 | 8996 |
| 恢复事务平均持有连接 | 81.55 | 53.47 | 48.34 |
| 解除屏障至恢复排空 | 447 | 434 | 373 |

三次均完成 9000 个新回合和 80 个恢复回合，无新回合重复发布，清理成功。每轮减少 54000 次新回合结束事务调用。定速吞吐约 14.99 ACK/s，未测上限。

| 注入起始秒 | 故障，持续 10 秒 | 改前 ACK P99 | 改后首轮 | 改后复测 |
|---:|---|---:|---:|---:|
| 60 | 每次查询增加 4 ms | 1235 | 782 | 888 |
| 150 | 占用 29/30 条连接 | 1450 | 674 | 479 |
| 240 | 每次查询增加 4 ms | 828 | 778 | 943 |
| 330 | 占用 29/30 条连接 | 1079 | 963 | 2614 |
| 420 | 每次查询增加 4 ms | 851 | 2450 | 732 |
| 510 | 占用 29/30 条连接 | 975 | 624 | 901 |

改后首轮最慢 90 条中有 89 条在第 400～410 秒到达，早于第 420 秒的注入。90 条平均等待预占槽位 3535 ms，平均 ACK 用时 4802 ms。第 270～280 秒和 280～290 秒的 API P99 分别为 413 / 230 ms，领取为 248 / 193 ms，提交阶段为 582 / 456 ms。第 400～410 秒三者为 675 / 384 / 846 ms，按调用开始时刻分组的 COMMIT P99 为 350 ms。长测的 PG 等待采样只覆盖集中释放，不能用这些数字确定尖峰的底层原因。

改后复测最慢 90 条中有 86 条在第 330～340 秒到达。业务请求平均预占至 ACK 耗时 893 ms，超过 13 个槽位在 15 RPS 下约 867 ms 的平均服务时间预算。两轮优化后均与其他短测共享宿主机。首轮最慢窗口没有重叠的短测注入，复测第 330～340 秒与另一轮短测重叠。优化后复测还包含等价的状态复用辅助函数提取。结果支持减少事务调用和降低典型持有时间，未验证端到端 P99 改善。

回归包括 `TestEventThreadIdentity`、`TestEventThreadBindings`、`TestFinishWindowIncludesLateReleases` 及隔离 PostgreSQL 上的 16 个用例。完整运行与回归索引见 `tmp/finish-pressure/report.md`。

### V3.42 普通根线程的写提交与 WAL 构成

2026-12-17 使用工作区快照、`storm-load`、生产策略和 seed 42，在隔离 PostgreSQL 17 上串行执行 20 和 5 RPS 各 60 秒。预创建独立会话，每轮有 51 个占槽和 29 个排队的旧回合。仅分析新请求注入至全部 ACK 后、旧回合释放前的写入。每个新 Turn 平均对应 8 个有 WAL 的业务提交、55 次业务表行变更（21 插入、33 更新、1 删除）。两档各有 8 种写表组合，每种提交次数均等于新 Turn 数。按事务 ID 和涉及的表归类，未读取行内容或逐个绑定 Turn ID。

| 事务 | 业务行变更 | WAL B/Turn，20 RPS | WAL B/Turn，5 RPS |
|---|---:|---:|---:|
| 输入入库和建 Turn | 10 | 8901 | 8730 |
| 发布确认标记 | 1 | 450 | 443 |
| 领取与租约 | 5 | 3198 | 3162 |
| 模型开始及输入确认 | 5 | 4825 | 4748 |
| 调用前记录计费尝试 Arm | 2 | 1698 | 1678 |
| 记录用量证据 Observe | 3 | 1695 | 1704 |
| 模型结束、历史与结算 | 28 | 27834 | 27921 |
| 提交后用量回写 | 1 | 1515 | 1548 |
| 合计，按原始字节取整 | 55 | 50115 | 49933 |

模型结束占约 56%。按物理对象分，普通索引占约 50%，其中 session_events 的索引约占全部业务 WAL 的 27%。按所属业务表分，session_events 约占 39%，harness_conversation_history 约占 18%，包括各自索引和 TOAST。这三种分组互相重叠。两档核心事务均未出现整页镜像，不代表跨 checkpoint 或长历史场景。每轮另有 612 次仅更新 harness_thread_state 的提交，符合 51 个旧回合 60 秒内每 5 秒续租一次的数量，未分摊给新 Turn。

使用 pg_walinspect 按 COMMIT 时间和 XID 归组，按 WAL 记录长度累计，取第一个块引用确定归属，不重复计算多块记录或整页镜像。独立采集 pg_stat_statements 及 pg_stat_wal 快照交叉检查。此口径不包含普通只读查询、无 XID 的 WAL、无关后台事务或 WAL 页填充。8 次业务写提交不等于 8 次物理落盘。压测中每个模型结束事务仍为 39 次 pgx 调用。两轮合计 1500 个新回合与 160 个旧回合均完成，无重复发布，最终队列为空。

5 RPS 结束后对 380 个会话比较 session.usage 的 usage 与会话最终 usage，全部额外具有 model_request_milliseconds、cache_creation、server_tool_use、budget 和 cache_read_input_tokens。不能直接删除提交后回写。索引取舍需另外验证全局唯一性、冲突目标、分页、历史恢复和读取计划。本轮诊断不改变持久性与业务事务边界。证据与复算见 `tmp/harness-bench/v342/report.md`。

### V3.42 长测补充观测（发压期 WAL、连接等待与积压）

2026-12-17 按上述 15 RPS、600 秒、51 个恢复流的 confirmed-exit 长测参数复跑一轮。隔离 PG17 保持 fsync 和同步提交，打开 track_wal_io_timing，独立连接约每 10 ms 采集等待。9000 个新回合全部完成，窗口内 8995 个，无重复发布，80 个恢复回合解除屏障后 454 ms 排空，清理成功。ACK P50 / P95 / P99 / 最大为 337 / 970 / 2629 / 3768 ms，排队 P99 为 1715 ms。

三次占用 29/30 连接期间到达的请求平均预占至 ACK 为 972 / 520 / 604 ms。最慢 90 条全部在第一次占池期间到达，平均 ACK 3100 ms，其中排队 2156 ms，含 backlog 2081 ms。第 150 秒池满，第 151 秒出现密集 WAL 等待，第 152～159 秒未再采到强 WAL 信号，流中消息数仍上升，第 160 秒达到 56。三次占池窗口内开始的 403 次模型结束事务 COMMIT 最长仅 24 ms。连接池累计 5 次获取取消，现有指标不能定位取消方。

强信号定义为同一样本中至少一个 IO/WalSync 和五个 LWLock/WALWrite。剔除注入及随后 20 秒、三次同机短测发压及前后各 15 秒、超过 50 ms 的采样空档后，3598 笔完整 COMMIT 中有 40 笔超过 50 ms，其中 34 笔与强信号重叠，2 笔采到池满。第 321 秒左右开始采样阻塞关系，216 条 transactionid 阻塞关系样本中有 214 条持锁方正在等 WAL，含重复采样。第一次占池与同机短测重叠，无法单独量化宿主机影响或将全库等待归给单笔请求。证据及复算见 `tmp/harness-bench/pressure-wal/report.md`。

### V3.43 session_events 索引审计

2026-12-17 在隔离 PostgreSQL 17 核对 13 个索引。保留四项主键及唯一约束，其中全局 external_id 约束跨工作区，复合键是 InsertIfAbsent 的冲突目标。保留处理顺序、写入顺序、会话激活与时间范围、首条用户消息、活动状态、载荷引用和模型起止引用索引。零扫描不代表无依赖。

24 万行、1201 个会话、2 个工作区的微测覆盖 32 个查询形态和 11 种配置。结果摘要一致，但直接去掉线程创建时间索引后，子线程工具查询的共享缓冲块访问从 1940 增至 164001。去掉类型创建时间索引后，稀有事件分页从 160 增至 3331。去掉会话创建时间索引后，小会话激活从 102 增至 11071。交错写入的小会话去掉写序索引后，按 ID 分页从 23 增至 49。

对线程和类型两项保留原谓词，仅保留等值筛选列，30 个仓库查询形态没有增加缓冲块访问。按 created_at、uuid 排序的两个额外对照均退化。改为只去最后一列 uuid 时，普通对照仅多访问一个块，但 1 万行时间戳相同的独立对照中，从 53 / 54 增至 5023 / 5023。未验证外部 SQL 及真实时间戳分布，暂不迁移。

五轮 20 RPS、seed 42、生产策略各完成 1200 个新回合与 80 个旧回合。两次原始配置的事件索引 WAL 均值为 13708 B/Turn，删除线程索引为 11897，双窄为 12245，仅去 uuid 为 12982。每轮已按 WAL 验证事件表 9 插入、1 更新的平均形态。四轮未通过 V3.42 的全事务断言，其中原始复跑还漏采了开头约 21 ms。索引复算按首个输入提交对齐，并保留旧断言失败证据。原始复跑和双窄组分别有 1、6 条 token_state 在排空后两次检查中保持 started，均有模型结束事件。不能据此判定计费丢失或索引因果。完整矩阵、候选定义、原始报告和复算见 `tmp/harness-bench/v343/report.md`。

### V3.44 模型结束与 Token 账本一致性

2026-12-17 用 PostgreSQL 行锁阻塞观察超过 250 ms，复现结束事件成功但尝试仍为 started。登记结果未知或未落库也能造成缺口。V3.43 的历史样本缺少逐次写入结果，不能逐笔确定原因。[账本设计](cloud-harness-llm-ledger.md)说明结束事务的补记边界。定向 PostgreSQL 回归覆盖上述三种故障、观察已提交但结果未知、过期租约、回滚与重放。

storm-load 使用生产策略、20 RPS、seed 42。在饱和后依次等待 5、14、17 秒，分别对隔离库 harness_llm_attempts 持有 SHARE 锁 600 ms。另跑一轮无人工锁对照。每轮 1200 个新回合全部完成，80 个旧回合全部恢复。排空时与 22 秒后均有 1280 次尝试结清，逐笔匹配模型结束事件和用量记录，待结算笔数为零。

pool.jsonl 按结束事务单列 ledger_replay。注入组 43 笔、无锁组 7 笔触发补记，分别增加 92 和 16 次 pgx 调用。其余事务均为 39 次调用。ACK P99 分别为 1189 和 1110 ms，每组只有一轮，不能据此推断性能变化。证据、复算口径和定向命令见 `tmp/harness-bench/v344/report.md`。

### V3.45 账本超时分段

storm-load 的构建覆盖层在直连登记和观察调用外采集耗时。pool.jsonl 的 Data.ledger 每条记录包括操作、开始时间、剩余预算、总耗时、结果类别、pgx 获取连接与查询区间。获取失败也保留。查询记录 PostgreSQL 后端 PID，不记录 SQL、参数、用量、价格或响应。时间戳为 Unix 纳秒，持续时间为单调时钟纳秒。登记失败时原路径跳过独立观察，因此观察分母需要扣除未确认登记。普通自动提交语句的 pgx 时长包含执行、隐式提交和网络往返，不能单独推算提交时长。

2026-12-17 两轮 production、20 RPS、seed 42，无人工表锁和压力脉冲，各完成 1200 个新回合和 80 个接管回合。额外通过隔离库 pg_stat_activity 每约 10 ms 采样，以 PID、时间交集及查询起始时差不超过 10 ms 核对，舍去调用两端各 10 ms。19 次超时中，1 次获取连接失败，18 次已进查询且获取连接均不足 1 ms。18 次的 415 个匹配样本包含 399 个 LWLock/WALWrite 和 16 个 IO/WalSync。样本数不能直接当作精确耗时。第二轮额外采集其他执行 I/O 的客户端后端，12 次超时窗口均与 WAL 同步重叠。结果支持当前环境中 WAL 同步与写锁等待是主要因素，无法确定底层存储原因或追溯上轮每个超时。

第二轮 7 次补记锁行超过 10 ms，最长 646.622 ms，时间与账本事务 ID 锁等待相符，补记没有直接关联阻塞者 PID。两轮各 1280 笔尝试全部结清，对账通过。未改生产超时、连接池、续租或持久化策略。原始报告、等待采样和复算方法见 `tmp/harness-bench/v345/report.md`。

### V3.46 WAL 存储路径与提交阻塞

2026-12-17，隔离副本的 PostgreSQL 17.11 开启 track_wal_io_timing，保持 fsync、synchronous_commit、full_page_writes 开启及 fdatasync。数据表和索引保留在 OrbStack btrfs 匿名卷，仅在对照组通过 POSTGRES_INITDB_WALDIR 把 WAL 移至 macOS virtiofs 目录。storm-load 生产策略、seed 42、20 RPS、60 秒。采集 pg_stat_wal、pg_stat_checkpointer 增量及 pg_blocking_pids，按 PID 和查询起始时间关联账本超时。

前三轮宿主机可用空间剧烈变化。余量相近时默认卷和共享目录各完成一轮，平均 WAL 同步为 1.251 / 0.358 ms，账本超时 4 / 0，ACK P50 为 302 / 321 ms，P99 为 732 / 455 ms。仅说明本机结果对存储环境敏感，不能推断生产收益或掉电保证。五轮完成负载的 6400 笔尝试全部结清，未见采样窗口内新增 Checkpoint。至少 38 条超时查询在客户端返回后仍被采为其他查询的阻塞者。补记可能继续等原提交放锁。

另有一轮在持续负载前失败，stormHeld 计到 52 个旧回合，门槛 51。该轮有 2 个直投已领取的回合也发生了全局回退。累计模型请求覆盖的旧回合数不能直接等同于 resumes 实时占槽数。保留断言和失败证据，后续需区分 turns、resumes 来源和实际占槽。原始报告、配置、复算和失败时间线见 `tmp/harness-bench/v346/report.md`。

### P0 连接池等待与续租错峰（2026-12-17）

领取成功后按 Turn UUID 的 CRC32 取模，将首拍均匀映射到 2000～5000 ms 的候选时间。首拍触发后恢复每 5 秒一次，在等待数据库前重设周期。30 秒租期、epoch 和过期校验、续租成功后发送 InProgress、失败取消及 Sweeper 接管保持原语义。相位可碰撞，长请求可能多一次续租。此调整不涉及等待领取阶段的心跳。

模型启动只取主线程身份，Worker 遥测复用 CodeSession 服务已有的主线程 ID 缓存。子线程仍以自身 ID 标记。提交后的可选历史预热根据池上限减已借出及建立中连接数估计余量，余量不超过一条时跳过，下次加载用 PG 水位补齐。该快照不提供硬性预留。预算、价格、租约校验和用量结算均不依赖缓存命中。

storm-load 的 pool.jsonl 为 work 成功借用记录首个非生成的 internal/db 调用函数，未匹配记为 unknown。report.json 的 storm.work 和 Markdown 报告按取得连接时点汇总首个负载窗口开始至恢复屏障解除前的获取等待与持有时间，按获取起点计算滚动 500 ms 续租峰值。取消的获取只计入池统计。poolRenewal 纳入 routing 的 Quint 场景和 TLC 检查，覆盖两份租约、有限池阻塞、首拍碰撞、过期接管与延后缓存补齐。

按 51 个恢复流、15 RPS、600 秒和六次故障注入做两组正反顺序对照。四轮的 9000 个新回合及 80 个恢复回合均完成，续租峰值两组都从 51 降到 15。首组 work 累计等待 87.68 → 52.13 秒，ACK P95 / P99 为 1198 / 4931 → 2066 / 4355 ms。反向复测按对照 → 优化列值，work 借用次数 108000 → 98550，累计等待 5.25 → 7.76 秒，ACK P95 / P99 为 471 / 707 → 550 / 721 ms。首组优化版出现 7 个重复发布回合，逐回合核对均仅一次领取、模拟模型响应、提交和 ACK。宿主机空间和同机负载有变化，未证明整体等待或端到端延迟稳定下降。原始报告与复核方法见 `tmp/p0-pool/report.md`。

### V3.47 恢复队列配额与旧回合占槽

`storm` 新增两种故障策略。`--strategy quota-pair` 在每个原持有者上抑制首次普通直投的 Accepted，`--strategy quota-loss` 抑制全部普通直投确认。确认 80 个旧回合已经直投领取并核对发生全局回退的回合数后，强杀两个原持有者。至少 51 个旧回合启动后再等 3 秒，提交 13 个新回合。提交返回后最多等 6 秒，保持旧回合阻塞，要求 51 个旧回合和 13 个新回合同时进入模型阶段，随后沿用原有完成与 ACK 校验。原 production 饱和检查不变。

基准构建写入 slots.jsonl，按 PID 和 delivery_id 对应占槽与释放，记录流名、投递次数、会话、输入标识、是否受恢复配额限制及通道占用。quota.jsonl 记录故障组容量检查时刻与模型启动数。stormHeld 本身是累计启动过模型请求的回合数，须在释放前与真实槽位区间、成功领取、epoch 及全局回退事件交叉核对。恢复消息可能使用新的输入标识，应以会话和原领取关联。进程被强杀时不能期待释放记录。

2026-12-17 两轮对照各有 51 个恢复和 13 个新请求并发。仅丢两次确认时，51 个恢复槽之外还有两个旧回合通过 turns 接管，只启动 11 个新请求。全丢的两轮中，64 和 48 个旧回合分别通过 turns 接管，13 个新请求均未在观察期内启动。恢复消费者没有超过自身配额。普通副本在租约过期后先于 Sweeper 领取 running 回合，可绕过该配额。仅在隔离副本中让普通副本登记持久恢复意图，两个故障组均恢复 51/13 且最终完成。候选未纳入生产路径。原始结果与评审见 `tmp/harness-bench/v347/report.md`。

### Work 事务与账本重放耗时

storm-load 的 work.TokenMethods 按 Mapper 方法和事务阶段汇总 tokenTransaction 的调用次数、累计时间、单次 P95 和最大值。区分连接获取、持有和事务内调用，三者不能直接相加。账本 replay_wait 记录整个等待区间，期间各次借用单独统计。关联 PostgreSQL 时按单次查询的 PID 和起止时间匹配，退避时连接可借给其他请求。

2026-12-17 在 confirmed-exit、15 RPS、seed 42、storm-pressure 下复测 600 秒。最终版 9000 个新回合与 80 个恢复回合全部完成，ACK P95 / P99 为 692 / 741 ms。4 次 Observe 超时后共探测 25 次，退避阶段累计约 773 ms，持有连接合计 20.85 ms。两轮最慢 1% 的平均 backlog 从 2084 ms 变为 0.3 ms，同时池累计等待从 11.85 秒升至 33.92 秒，无法将端到端变化归因于探测过滤。行锁冲突的隔离效果由 TestReplayContentionPostgres 独立验证。本地明细见 `tmp/replay-pool/report.md`。

### V3.48 普通队列过期副本交接

V3.47 的候选方案已纳入生产。普通队列发现符合条件的过期初始模型时，在原领取事务内登记持久化恢复意图。探针把成功交接记作 `settled`，其中 `settled_state=recovery_scheduled`，epoch 为 0。原副本也可能因 Sweeper 先完成交接而失效。两种时序下，旧回合实际接管都必须经过 `turn_recovery` 并提高 epoch。身份、投递序号、提交、模型调用数和 ACK 校验继续生效。

以 seed 42 分别运行 `harness-bench run --profile storm --strategy <策略> --seed 42`。每轮强杀两个持有者，每轮均观察到 51 个恢复槽与 13 个新回合同时在用。原有 80 个回合均经恢复队列接管，13 个新回合均完成，每轮模拟模型请求共 93 次，清理成功。

| 策略 | 丢失 Accepted | 普通副本登记交接 | 新回合领取 P99 | 新回合 ACK P99（含屏障） |
| --- | ---: | ---: | ---: | ---: |
| quota-loss | 80 | 67 | 56 ms | 416 ms |
| quota-pair | 2 | 2 | 57 ms | 376 ms |
| production | 0 | 0 | 53 ms | 324 ms |

全丢场景再复测两轮，均为 51 / 13。两轮交接次数为 50、64，新回合 ACK P99 为 1908、325 ms，最后一轮包含会话 UUID 加锁改动。交接次数取决于 Sweeper 和原副本的锁竞争。每轮的 P99 来自 13 个样本，只用于描述本次运行。两组故障用 quota.jsonl 的检查时刻复核在用槽，对照组取峰值。逐回合复核与原始报告索引见 `tmp/harness-bench/v348/report.md`。

`TestHarnessQueueHandoffPostgres` 覆盖事务回滚、提交响应丢失和原副本重投。`TestHarnessQueueLeaseBoundariesPostgres` 与 `TestHarnessQueueRacePostgres` 覆盖租约状态和并发交接。`TestHarnessQueueCrashPostgres` 在独立子进程调用真实领取事务，分别在提交后 ACK 前和 ACK 后发布前强杀子进程，通过嵌入式 JetStream 和 PostgreSQL 检查重投、唤醒身份、旧持有者隔离及下一次领取。该测试没有启动完整 Worker，恢复发布和最终完成由 storm 集群场景覆盖。

### V3.49 新回合 ACK 与模型屏障

`storm` 继续用包含模型屏障的 `NewAck` 记录提交到 JetStream 确认完成的时间。新增 `results[].storm.barrier`，按请求 ID 保留提交到模拟模型发送首段文本后发出 partial 的耗时、partial 到基准调用 release 的耗时、放行到 ACK 的耗时以及总耗时，单位为微秒。时间顺序异常时拒绝样本。13 个新请求都进入屏障后，基准调用 pgActivity，`snapshot_us` 记录整个调用，包括 Docker Compose 和 psql 进程开销。这段时间包含在每个请求的等待中。

`ack_excluding_wait` 对每个请求的屏障外耗时求和后转换为毫秒，再计算分位数。屏障等待可能与其他处理重叠，扣除值只供诊断。原始 ACK、容量断言、旧回合释放时机与 `storm-load` 口径保持不变。

三轮 quota-loss、seed 42 的原始 ACK P99 分别为 383、401、446 ms，扣除屏障等待后分别为 171、183、159 ms。快照耗时分别为 144.5、146.7、216.3 ms。每轮仅 13 个新请求，P99 对应最大值。未复现 V3.48 的 1908 ms 尖峰。逐请求复核及历史样本限制见 `tmp/harness-bench/v349/report.md`。

### 领取事务按会话 UUID 直接加锁

领取阶段的连接借用计入 claim，模型事件准备阶段的 GetSessionByUUID 仍计入 work。TestHarnessClaimSingleCheckoutPostgres 设置标准库包装层零空闲连接，以成功领取前后 MaxIdleClosed 增量验证仅借用一次。Quint 的 claimLock 在有限竞争下检查领取前状态变化、跨租户、并发领取与未经确认的立即重投。事务内取消和提交回执丢失分别使用 claim-cancel 与 claim-committed 验证。

2026-12-17 沿用 confirmed-exit、15 RPS、seed 42、storm-pressure 的 600 秒场景。上轮与本轮均完成 9000 个新回合和 80 个恢复回合，claim 借用从 18000 降至 9000。领取 P95 从 71.36 降至 68.27 ms，P99 从 79.77 升至 138.58 ms。ACK P99 从 741 升至 3358 ms，本轮最慢 90 个请求均在第二次占池结束后 20 秒内到达，平均 backlog 2434.5 ms。两轮使用共享宿主机和不同工作区快照，只确认领取借用次数下降，未确认端到端收益。本地报告见 `tmp/claim-lock/report.md`。

### V3.50 新回合确认后采集 PG 快照

`storm` 默认等 13 个新回合全部返回 `global-ack` 后再调用 `pgActivity`。采集完成并复核恢复配额后才进入旧回合的放行流程。采集仍同步执行，失败会使场景失败。51 个旧回合在采集期间仍被阻塞，因此快照可以观察恢复负载，不能再代表新旧回合同时挂起时的 PG 活动。并发容量仍依靠放行前的配额检查、槽位记录和领取审计验证。采集耗时仍计入旧回合放行前的等待和场景总时间。

在 `--profile storm` 下显式传入 `--storm-snapshot-in-barrier` 可复现 V3.49 的采集顺序。其他 profile 拒绝该参数。`storm-load` 保持原有逻辑。`results[].storm.barrier` 新增 `snapshot_phase`、`snapshot_start` 和 `snapshot_end`。默认 `after_fresh_ack` 要求快照开始不早于每条新请求的 ACK。对照 `in_barrier` 要求快照完整落在每条新请求从 partial 到放行的区间。两种模式均保留原始 ACK、逐请求屏障耗时和扣除等待的诊断值。跨版本比较应匹配采集时点，V3.49 报告按屏障内采集解读。

同一二进制、`quota-loss`、seed 42，按屏障内、确认后、确认后、屏障内的顺序运行。两组按对照到默认列出，新回合原始 ACK P99 分别为 662 → 205 ms 和 337 → 238 ms。逐请求扣除屏障后的 P99 分别为 142 → 133 ms 和 147 → 173 ms。四轮均达到 51 / 13，旧回合全部通过恢复队列接管。每轮仅 13 个新回合，P99 对应该轮最大值。对照组的采集时间为 450 和 124 ms，变化较大。该实验只验证基准等待的变化，不推断生产性能或历史尖峰的唯一成因。逐轮报告和复核方法见 `tmp/harness-bench/v350/report.md`。

### 模型请求准备阶段的逐回合分解

仅在 storm-load 隔离构建中启用。领取完成后，Worker 在本回合的 context 上记录阶段时间与连接借用，在已有 model-commit 事件中携带快照。首个上游 HTTP 请求发出前冻结采样，Observe、结束结算与提交后的缓存预热不属于启动阶段。只记录阶段名、数据库方法、耗时和历史加载方式，不采集请求内容。每回合在 storm-stages.jsonl 中保存 SetupUS、SetupDB 与 HistorySource。缺少时间点、顺序错误或时间倒退时不接受该回合的测量。

| 区间 | 含义 |
|---|---|
| dispatch、inputs、session、tools | 从 ClaimEnd 到进入文本回合，输入加载、会话解析与工具准备。dispatch 含压测领取探针的上报时间 |
| history、catalog、step_state | 加载历史并检查输入去重，读取供应商目录并选型，加载步骤状态 |
| request_build、upstream、payload | 模型步骤与请求组装，解析模型并定位上游，准备载荷与上游请求 |
| thread、pricing_budget | 校验领取身份和定位线程，读取计价信息、检查预算并组装启动事件 |
| event_prepare、start_record、model_start | 将事件转换为会话事件并准备公开载荷，提交启动事件和首次账本登记，再执行后续通知 |
| ledger_arm、transport | 检查本次尝试是否已登记，必要时独立登记。发起 HTTP 请求至模拟供应商记录 provider-in。后者含模拟器的解析和校验 |

ModelEnd 的租约校验和回合读取合并后，事务追踪以 `lease_turn` 记录这一条 SQL。历史报告中的 `lease` 与 `turn` 使用旧口径。正常首次 Arm 的耗时已计入 `start_record`，跨版本比较应同时查看启动与登记阶段。

17 段互斥时间按微秒相加等于 model_setup。db_wait 和 db_hold 是请求发送前已完成的 Work 连接借用累计获取与持有时间，按释放所在阶段归类。获取时间包含调度和建连，不能直接当作空池阻塞时间。两个资源指标与各阶段重叠，不能追加到总耗时。主阶段表按 ACK 最慢 1% 取均值，Model setup 表独立按 model_setup 最慢 1% 取均值。

2026-12-17 的 confirmed-exit、15 RPS、seed 42、storm-pressure 长测中，9000 个新回合均为独立会话的冷加载，发送前每个回合借用 9 次连接。按准备开始时间归入预定注入窗口，窗口外、查询延迟和占用 29/30 连接时的准备 P99 依次为 42.705、125.811、690.819 ms。最慢 90 个准备阶段的平均耗时为 290.386 ms，其中连接获取累计平均 249.104 ms。该场景不能推断多轮 Sticky 对话缓存命中率。明细见本地 `tmp/model-setup/report.md`。

### V3.51 旧回合恢复期间的持续负载基线

复用 `storm-load`，生产策略、seed 42、独立预建会话，分别用 `--rps 15`、`20`、`25`、`25` 串行跑四个 60 秒窗口。每轮先强杀两个持有者，51 个旧回合在幸存者上占槽，29 个等待。PG 快照在窗口开始前采集。新回合提前放行模型屏障，保留 250 ms 模拟延迟。ACK 从计划到达时刻计时，分位数包含跨越窗口末尾的请求，吞吐只统计窗口内 ACK。与 V3.50 的 13 个同步请求口径不同。

2026-12-17，四轮新回合共 5100 个、旧回合共 320 个，全部完成。窗口吞吐依次为 14.93、19.90、24.87、24.87 ACK/s，P95 为 343、366、405、399 ms，P99 为 372、398、652、499 ms。停发后 245–296 ms 内收到所有新请求 ACK。两轮 25 RPS 最慢 1% 分别集中在第 42 秒和第 16 秒附近，均伴随多条连接长时间持有。首轮有 6 次账本 observe 超时，复测未重现。上述数据只描述本机短窗口，未测出最大稳定容量。原始报告和逐秒复核见 `tmp/harness-bench/v351/report.md`。

### V3.52 25 RPS 下提交与 WAL 等待的关联

2026-12-17，按默认卷、共享目录、共享目录、默认卷顺序复跑 V3.51 的 25 RPS 场景。仅切换 WAL 路径，数据表和索引留在 btrfs，开启 WAL I/O 计时，保持 fsync、同步提交及整页写入。每轮 1500 个新回合、80 个旧回合均完成并对账。每轮分析 3000 个 tokenTransaction 和 finish_record 的 COMMIT，同步采集 PG 活动、WAL 和检查点增量、虚拟机块设备及宿主磁盘吞吐。

默认卷复测中，10 次超过 100 ms 的提交集中于 5 段 WAL 同步等待，每段同期有 9–14 个后端等待 WALWrite 锁。最长应用提交 182.52 ms，按校正后的起始时间匹配的唯一候选后端连续 36 个样本处于 IO/WalSync，跨度 172.92 ms。10 次中仅 3 次能按时间唯一匹配。四轮未见新增检查点。最高 ACK P99 出现在共享目录首轮，最慢 1% 平均积压 621 ms，该轮提交最长 39.83 ms。此次证据支持 WAL 同步等待放大本轮提交延迟，未确定物理存储根因，亦无法逐笔回溯 V3.51 的 425 ms 提交。详见 `tmp/harness-bench/v352/report.md`。

### 根回合启动事件减少两次连接借用

2026-12-17 在前一轮源码快照上复测相同的 600 秒 confirmed-exit、15 RPS、seed 42、storm-pressure 场景。9000 个新回合均为冷加载，发送前 Work 连接借用从每回合 9 次降为 7 次，event_prepare 不再调用 GetSessionByUUID 与 GetSessionThread。主线程标识查询、定价与预算读取、启动事务和账本登记都保留。事件准备 P99 从 29.393 降为 0.119 ms。启动阶段均值从 26.43 降为 21.74 ms，P95 从 99.90 降为 90.24 ms，P99 从 149.90 升至 156.02 ms。两轮 ACK/s 均为 14.99，ACK P99 从 918 升至 937 ms。按准备开始时刻分组，29/30 连接占用窗口的启动 P99 从 690.82 降为 302.71 ms，查询延迟窗口从 125.81 升至 170.74 ms。各一轮，不能推断稳定的整体 P99 改善。报告和差异见本地 `tmp/setup-opt/report.md`。

### V3.53 减少一次提交对 WAL 等待的影响

2026-12-17，沿用 V3.52 的 25 RPS 默认卷场景，按原方案、合并、合并、原方案串行运行。仅在隔离的 benchmark overlay 中将无预算、无后继任务的根线程用量快照读写移入 finish 事务。四轮共 6000 个新回合、320 个旧回合全部完成，结算、事件、token 和去除时间字段的用量快照对账通过。按 WAL 中提交的业务 XID 计数，每回合从 8 次降到约 7 次，业务表行变更均为 55 次。

第 3–58 秒内的 WAL 同步频率从原方案 209–211 次/秒降到合并组 163–171 次/秒，同步耗时却从 249–253 升到 372–453 ms/秒。固定 60 秒采样的客户端 WALWrite 锁等待从 23–45 升到 594–657 后端毫秒/秒。按运行顺序，ACK P99 为 417、849、1996、351 ms。第二轮合并出现 4 次账本超时，少一次独立 observe 提交，最终均结算。该轮最慢 15 个请求均集中在第 12–15 秒，平均积压 1194 ms。

本次未验证出竞争下降。两轮合并期间虚拟磁盘 flush 也更慢，且合并会改变连接借用、持锁时间和失败回滚范围。每组仅两轮，不能把延迟上升单独归因于合并。保留生产事务边界。方法、补丁和原始报告索引见 `tmp/harness-bench/v353/report.md`。

### 同会话多轮与滚动重启

`go run ./cmd/harness-bench run --profile locality --strategy production --rounds 30 --rps 45 --seed 42` 在隔离环境预建会话。默认会话数取 9000 除以轮数的整数部分，可指定 `--sessions` 缩小样本。轮数 1 至 300，总回合数不超过 9000，速率 1 至 64 回合/秒。标准矩阵为 9000 × 1、900 × 10、300 × 30、90 × 100 和 30 × 300。每组独立启动，固定种子和到达计划，按会话轮询，同会话上轮完成后才发下轮。模拟模型先返回首段文本，再等 250 ms。每轮验证完整输入序列和历次回复的累计摘要，结束后分页核对会话与主线程、输入 ID、回复唯一性和队列排空。

- `production` 沿用 Sticky 与全局降级。`global-only` 只在隔离构建中跳过直投尝试，保留 Worker 缓存，观察到直投即失败。
- `rotate` 在计划窗口的四分之一、二分之一和四分之三处依次向三个 Worker 发送 SIGTERM。采样周期为 2 秒，前一个进程干净退出、同名新 PID 加入且成员数恢复到 3 后才开始下一次替换。保留本地磁盘目录。每次替换需有旧进程退出前、新进程就绪后的完成证据。短窗口可能无法满足条件。此场景只覆盖优雅重启。

`locality.jsonl` 每回合记录计划、发起与完成时间，领取次数、进程、路由、历史来源和 PG 拉取行数。复用启动阶段探针，model_setup 从领取事件到模拟上游收到请求，TTFT 从实际发送到 Worker 首段文本，完成终点为 direct-end 或全局确认。二者均不包含计划偏差，不代表客户端 SSE。PG 读取次数按启动阶段 LoadSequencedHistoryRange 的连接借用记录统计，排除提交后预热。直投和精确命中率用首轮之后的回合做分母，增量同步单列。CPU 与 GC 按 PID 汇总回合提交间的进程计数差，不含进程启动和退出。RSS 来自 resources.jsonl 的定时采样。重启时间在 rotations.jsonl，按 signal_at 到 converged_at 计算，与各会话重建缓存所需时间分开。

`historyCache.qnt` 纳入 routing 检查。模型包含 3 次提交、2 个 Worker、至多 2 次重启、1 次同长度改写或末尾删除，以及读取和写回分离的预热。检查持有者读取的版本和权威历史一致，并在有限故障与弱公平调度下最终完成。关闭代次检查可复现重启后同长度误命中、旧前缀拼接新尾部。若预热仅比较长度，延迟写回也会污染已重建的缓存。该有界模型不覆盖任意负载或领取后绕过租约的外部改写。

定向回归使用下列命令。集成用例需要 `TEST_MIGRATION_DATABASE_URL` 指向隔离 PostgreSQL。验收时确认没有跳过用例。

```sh
go test ./internal/harnessworker -run '^TestHistoryEpoch' -count=1
just test-integration ./internal/harnessworker ./internal/db -run '^Test(HistoryEpoch|HarnessHistoryEpoch|HarnessWatermarkIncremental|HarnessConversationStorePostgres)' -v
```

`TestHistoryEpochInterruptPostgres` 经真实中断删除未确认消息，再构造等长替换并重新领取，验证旧租约不能追加，检查 Worker 加载的历史经模型客户端发出的 HTTP 请求。`TestHarnessHistoryEpochRewritePostgres` 覆盖原位改写与普通追加。磁盘兼容性、切换 Worker 后的前缀复用、延迟预热由可控缓存测试覆盖。追加型压测本身不覆盖上述反例。

#### 大规模扩缩容与亲和迁移（`scale-migration`）

`go run ./cmd/harness-bench run --profile locality --strategy scale-migration --sessions 120 --rps 25 --rounds 12 --seed 42` 在真实 PostgreSQL、Redis 8、3 节点 JetStream 与 MinIO 上验证 Worker 动态扩缩容期间的 Sticky 亲和迁移与 L1 缓存重建（每个 Worker 限制 `-max-concurrent-deliveries 4` 与 `database.max_conns = 12`）：

1. **阶段 1（3 节点预热）**：60 个预热会话在 `w1..w3` 连续运行 3 轮，均匀分布为 `w1:20 / w2:20 / w3:20`，验证 Redis 目录与直投命中。
2. **阶段 2（扩容 3 → 9 与溢出迁移）**：拉起 `w4..w9` 组成 9 节点池，引入 60 个冷会话并与原 60 个热会话共同以更高并发突发运行第 4–7 轮。全池 9 节点均有会话落点（每节点 12–15 个），共 `42` 个原属 `w1..w3` 的热会话因槽位繁忙平滑溢出迁移至 `w4..w9`，新老共 `81` 个会话迁移并绑定至新节点且正常触发后续直投。
3. **阶段 3（并发流量下优雅缩容与强杀 9 → 3）**：第 8–12 轮持续流量期间并发对 `w4..w8` 发送 `SIGTERM` 优雅排空退出（退出码 0）并对 `w9` 发送 `SIGKILL` 触发过期租约 `turn_recovery` 恢复（`2` 次接管）。全轮结束后 Redis 目录 100%（`120/120`）收敛回在线 `w1..w3`（`w1:40 / w2:41 / w3:39`，零指向已退出的 `w4..w9` 陈旧指针），曾迁移至 `w4..w9` 的会话全部在 `w1..w3` 重新取得 Warm Direct 命中与 L1 Exact/Delta Hit，120 个会话 1,260 回合全部对账、1,142/1,142 温前缀 KV 命中且四条流 30 秒排空零字节。
4. **256 Worker 扇出与 >1,000 在途单测**：嵌入式 JetStream 同步将 `oma_harness_turns`、`oma_harness_resumes`、`oma_harness_continuations` 的 `MaxAckPending` 设为 `-1` 解除多实例集群 1,000 在途上限（20 Worker × 64 槽同时持满 `1,150` 条 `in-flight` 消息），并在 `64 → 256 → 32` 规模动态拉起与缩容下零 `ErrMaxWaiting` 完成全部投递；排空取消逻辑阻止停机 Worker 的迟到 Redis 异步写入覆盖已迁移的亲和目标。注：生产环境若横向扩展至 64–256 个直连 PG 的常驻 Worker 进程，需同步按拓扑放宽 PostgreSQL `max_connections` 或前置 PgBouncer 连接池，并在平滑扩容低负载场景下理解既有热会话优先保留原 Worker L1/KV 局域性、仅在新会话或槽位饱和溢出时流向新节点的策略边界。

### V3.55 Sticky 与 Global Fallback 正确性回归

按 seed 42、生产时序，运行 `standard`、`v2`、`v3`、`accepted`、`partition`、`infra`、`response-loss`，以及 `storm` 的 production、quota-pair 和 quota-loss。另在独立 PostgreSQL 上运行 Sweep、StickyDispatch、Queue 交接和唤醒测试。持续宕机验证对每次替换都要求新输入的提交与回执均落在信号到就绪之间。

**投递与租约证据。** 相同消息要求路由、恢复类型和流序号一致，投递次数递增。冲突样本必须来自原消息重投。若接管来自新的全局 `turn_recovery` 唤醒，原流与恢复流的序号可以相同，投递次数可以重新从 1 开始。此时按相同 Turn 引用、更高 epoch、有效恢复流序号和正投递次数识别接管，仍检查接收与冲突时间以及剩余租约下界。crash 的每次接管在 JSON 中用 `RecoveryWake` 区分新唤醒。原判定把原消息的第 9 次重投与恢复消息的首次投递直接比较，导致分区和 PG 重启误报。

**直投结算对照。** 对 `settlement`、`ledger`、`ledger-priced` 各运行一次默认策略、一次 `--strategy direct`。直投组在提交前将会话软亲和指向已就绪的 w1 及其当前进程实例。只有实际直投领取、无流序号和投递次数、同一持有者返回匹配终态的 `direct-end` 才通过。落入全局队列即使成功也不算命中。独立 `response-loss` 仍覆盖 JetStream ACK 丢失。亲和预置验证路由和结算，缓存预热及回迁由其他场景验证。

2026-12-17，standard 200/200、V2 12/12、V3 9/9。V1 的 400 个回合均校验两份历史，其中两个无故障单轮任务未采到 model-commit，不能据此声称探针覆盖 400 次提交。直投与默认结算各 13/13，Accepted、分区及基础设施各 3/3，响应丢失 5/5。三轮恢复风暴均接管 80 个旧回合并完成 13 个新回合。详细报告、初始失败、复测和覆盖边界见 `tmp/harness-bench/v355/report.md`。

连续宕机的 2、15 RPS 即时重启各仅覆盖 3/8 个替换窗口，按原门槛均失败。15 RPS 有一条已通过双份历史校验的请求在双机退出时未收到提交探针，无法仅凭历史确认写入者。另用隔离 Go overlay 在成员退出后延迟 1 秒再重启，6 RPS 下 8/8 个窗口观察到回执，1167 个负载请求全部完成，5 次接管均为新的恢复消息。该对照不代表即时重启通过。

### V3.55.1 提交通知缺失与即时重启

分别运行 `just harness-bench run --profile crash --rounds 1 --rps 2 --seed 42` 和同命令的 `--rps 15`。使用生产租约和 ACK 参数。仅 crash 在强杀前等待一个按原速率到达、已建好会话的请求。确认这一波所有目标进程收到 SIGKILL 并退出后即放行提交，继续原有成员检查与重启，不等待输入回执。保留原有替换窗口门槛。故障时刻与请求对齐，适合验证窗口内行为，不能估计随机碰撞概率。多进程同时退出时，窗口可能共用同一条请求。

对单回合负载，沿用同一 Mapper 查询同时读取终态与 execution.worker_epoch。通过两份历史检查后，要求同一回合的最终领取 epoch 与 PG 一致。正常提交事件必须唯一、来自最终领取进程且租约匹配。如果 5 秒内缺少通知，只有该领取进程在领取之后有本轮确认的强杀退出证据才可据此确认写入者。PID 来自领取记录。PG 不直接保存进程号。拒绝用历史成功代替领取、终态、epoch 和进程证据。arrivals.jsonl 的 writer 保存回合、PID、epoch、是否通过退出证据还原及退出时间。

每轮 crash-all 在控制器收到某条负载请求的 model-commit 后、写入观测账本前阻塞该通知，随后强杀全部 Worker。强制核对该请求 ID、终态、PID 及对应替换的退出时间。注入验证的是控制器缺少提交记录时的证明能力，不能据此推断 Worker 在调用探针前已退出。报告中 PGConfirmed 是 epoch 核对数，RecoveredWriters 是缺少通知时的还原数，VerifiedGaps 是命中指定注入的次数。通知等待会计入验证完成时间。

2026-12-17 两轮分别完成 388 和 2922 个负载请求，各 8/8 个进程替换窗口有新输入回执。以确认退出至新进程就绪复核，每个窗口分别有 1 和 2 个回执。每轮各还原 1 条指定丢失通知，另有 3308 条通过提交探针和 PG 双重核对。15 RPS 中 11 个负载回合发生接管，每个回合只观察到一条助手回复。按模型尝试核对，10 个回合的首次尝试没有对应的结束事件，另 1 个回合两次尝试各有独立结束事件。此处未验证每次尝试的账单。原始报告见 `tmp/harness-bench/v3551/report.md`。

### V3.56 Redis 持续离线与亲和目录重建

使用 `go run ./cmd/harness-bench run --profile locality --strategy redis-outage --sessions 100 --rps 25 --rounds 24 --seed 42`。沿用三台 Worker、三节点 NATS 和模拟模型。每次同时提交两个独立会话，每个会话串行推进。会话数须为偶数，轮询一轮至少 3 秒，总时长至少覆盖 66 秒加六轮。该场景只给 Redis 加转发端口，保留生产路由、租约、重试和 ACK 参数。

预热两轮半后，核对所有目录项的 Worker ID、实例标识和就绪进程。仅在本轮独立 Redis 容器关闭自动快照，停止容器，确认退出和 PING 失败后切断转发。持续至少 60 秒，每秒尝试 PING。重启后在转发仍断开时要求 DBSIZE 为零，再放通端口并确认 PING。空库恢复可以排除旧目录随快照恢复的情况。没有主动回填亲和记录。

按实际发送至全局 ACK 或直投完成划分阶段。跨界请求单列，仍须通过逐回合验证。故障期间每个 10 秒区间都要有重叠请求，每个会话都要完成全局领取，禁止直投。全局领取检查 JetStream 序号和投递次数，直投检查二者为零。核对唯一领取、提交、租约和完成进程，按会话检查模型请求总数、输入与回复历史。恢复后跟踪每个会话最近一次全局领取，要求后续直投回到相同进程，并与最终目录中的实例身份一致。最后等待队列排空并连续观察两个 AckWait。

报告的 `locality.redis_outage` 记录停机、重启边界、目录对应进程、阶段路由计数、并发峰值和完成延迟。恢复阶段包含重建目录所需的全局领取。该实验覆盖已创建会话的硬断连和空库恢复，未模拟网络黑洞、间歇性超时或陈旧目录恢复。

2026-12-17 实测，100 个会话在 20 RPS × 20 轮与 25 RPS × 24 轮下分别完成 2000 和 2400 个回合。故障窗口内分别完成 1194 和 1488 个回合，全部经全局队列，完成 P99 分别为 517 和 474 ms。两轮各 100 个会话均重新命中目录。自 PING 恢复至最后一个会话完成首次直投分别为 10.24 和 8.22 秒，包含两次会话轮询的等待。首轮通用故障计数漏记共享停机，已在第二轮修正。分段复核、原始报告与统计口径见 `tmp/harness-bench/v356/report.md`。

### V3.57 Redis 慢响应与返回方向网络黑洞

在 V3.56 的命令中将策略分别替换为 `redis-slow` 和 `redis-blackhole`。基准仅拦截本轮 Redis 代理的返回方向，已有和新建连接都受影响。请求仍可到达 Redis，因此客户端超时后写入可能已经生效。保留生产亲和查询的 50 ms 预算和其他路由参数。

- 慢响应将代理每次向客户端转发数据的动作延后 150 ms。用同一条预热连接反复发送 PING，要求每次至少等待 150 ms 才收到 PONG。
- 黑洞阻塞返回流量。预热连接只发一次 PING，重复以 500 ms 读期限检查，必须超时，断开连接或返回错误都不算命中。放通后必须从同一连接读出挂起的 PONG。
- 首次确认干扰后保持至少 60 秒。每秒绕过代理检查真实 Redis 存活，记录代理活跃连接采样、受影响的响应写入次数。响应写入按 TCP 代理的写操作计数，不能换算成 Redis 命令数。
- 沿用 V3.56 的分段并发、全局领取、租约、历史与排空验证。恢复时读取留存的真实目录并核对 Worker 实例，后续直投须匹配该进程或恢复后最新的全局领取者，再核对最终目录。网络场景的 Rebuilt 表示实际复用成功的会话数。Submit 从请求发出计至 API 输入回执，Completion 计至全局 ACK 或直投完成。
- 报告复用 `locality.redis_outage`。Down 至 Restart 是确认干扰到停止注入的区间，Up 表示探测连接恢复且已读取目录。黑洞下 FailedPings 统计同一个挂起 PONG 的读超时次数。Network 记录故障模式和探测数据。

2026-12-17 两轮分别采用 25 RPS、100 个会话、每会话 24 轮和种子 42。慢响应和黑洞的 1494、1504 个故障期回合全部走全局队列，恢复阶段的 640、622 个回合全部直投。每轮 2400 个回合均完成且队列排空。该实验使用本机真实依赖与模拟模型，未覆盖双向丢包、建连黑洞、跨机网络或更高负载。结果及复核见 `tmp/harness-bench/v357/report.md`。

### V3.58 Redis 停机与执行中 Worker 强杀

使用 `go run ./cmd/harness-bench run --profile locality --strategy redis-crash --sessions 100 --rps 25 --rounds 24 --seed 42`。复用 V3.56 的独立集群、空库恢复、并发与目录验证。在负载会话之外增加一个单独的故障回合，其计数和证据在 `locality.redis_outage.Crash`。

1. 全部负载会话先跑两轮，确认预热直投和目录归属。等待这些请求完成，再为单独回合写入指向 w1 当前实例的测试亲和记录。要求直投已接受、w1 已领取，模拟模型输出首段后保持响应未结束。
2. 停止独立 Redis，确认容器退出和 PING 失败后强杀 w1 并确认退出。此时恢复固定速率负载，剩余两台 Worker 处理新回合。注入期间负载有短暂停顿，无其他未完成负载回合随 w1 一起退出。
3. 不补偿退出租约。基准构建时在 RecoverExpiredHarnessTurns 返回成功后记录每批恢复数量，要求累计恰好一条。目标回合须经全局 recovery 消息领取，核对相同 Turn、不同进程、更高 epoch、JetStream 序号和投递次数。拒绝初始直投额外发布普通全局消息的样本。
4. 第二次模型请求发出首段后暂停。使用旧租约调用 RenewHarnessTurn，要求返回 ErrWorkerEpochMismatch，随后放行响应。核对唯一模型提交、全局 ACK、PG 终态 epoch 和会话与主线程历史。模型请求有两次，不能由唯一提交推导外部计费或工具副作用只发生一次。
5. 接管前和 ACK 后都须有在 Redis 停机期间完整执行的全局负载回合。Redis 在至少 60 秒后恢复，按空目录重建规则检查每个会话最后一次全局领取后的直投及目录实例。全部负载结束后才补回 w1，再核对历史与队列排空。此场景不覆盖 Redis 离线时冷启动 Worker 或旧进程存活时的网络分区。

2026-12-17 同参数三轮复测。三次接管分别耗时 30.119、30.237、30.560 秒，旧租约续租均被拒绝，每轮故障窗口内 1492 个完整负载回合全部经全局队列。完整验收仅第三轮通过。首轮两会话最后一轮降级，缺少该次降级后的直投证据，第二轮两会话未命中预热直投。两轮都在路由核对处退出，未完成负载历史与队列持续排空验证。保留全部原始结果和逐回合复核，见 `tmp/harness-bench/v358/report.md`。

#### Redis 停机期间全部 Worker 冷启动

```sh
go run ./cmd/harness-bench run --profile locality --strategy redis-cold-start --sessions 100 --rps 25 --rounds 24 --seed 42
```

1. 沿用 `redis-crash` 的两轮预热和额外的 Sticky 在途回合。确认模型已经开始输出且直投收到 Accepted 后停止 Redis，核实容器已退出并断开代理。
2. 强杀全部三个 Worker，确认各自被 SIGKILL 终止，移走原缓存目录。用相同 Worker ID 启动三个新进程。用状态文件、进程 PID 和直投订阅就绪信号核验，更换 PID 后才开始余下的负载。旧进程退出至三个进程全部就绪的时间包括缓存目录处理。启动间隙没有持续提交负载。
3. Redis 离线至少 60 秒。核对三个新 PID 都实际完成了 Global 回合，原在途回合由其中一个新进程通过 `turn_recovery` 接管。沿用原有的 Sweeper 次数、旧租约拒绝、唯一提交、会话历史、各窗口并发与队列排空检查。Redis 恢复后检查空目录重建并逐会话验证直投复用。
4. 在 `report.json` 的 `locality.redis_outage.Crash` 查看 `ColdWorkers` 和 `GlobalByPID`。只统计完整处于离线窗口的负载回合。额外在途回合单独计数，其中 `Survivor` 表示接管者 PID。该场景保留已启动的 API Server、PG 和 JetStream，模型服务采用本地可控响应。

2026-12-17 本地复验。修复前三个新进程均因启动 PING 返回 EOF 退出。修复后同参数两轮全部通过，最后一个旧进程退出至全部就绪分别为 0.617 秒和 0.614 秒。每轮离线窗口内 1,492 个普通回合全部走 Global，额外回合在旧进程退出后 30.057 秒和 30.228 秒以更高 epoch 接管。两轮均拒绝旧租约续租，只有一次成功提交，100 个会话全部重建并复用目录。SIGKILL 无法走优雅排空，接管时间包含等待租约失效的时间。

### V3.59 Sticky 直投与 PG 延迟的因果对照

使用 `go run ./cmd/harness-bench run --profile locality --strategy sticky-trace --sessions 100 --rps 25 --rounds 12 --seed 42`。同一负载分别运行下列四个策略。每 80 ms 同时发两个独立会话的请求，同一会话按顺序执行。每组独立启动集群，首轮建立目录，后 11 轮观察直投。所有计时和延迟注入仅在基准构建中启用。

|策略|干预位置|验证目的|
|---|---|---|
|sticky-trace|仅记录事件|测量正常路径|
|sticky-pg|成功执行 Claim 的事务返回提交前，持有连接及事务额外 80 ms|判断单回合领取变慢对 Accepted 的影响|
|sticky-ack|每台 Worker 每接受十次直投，在第十次回复前等待 80 ms|验证回复超时、相邻回调排队和额外领取|
|sticky-stall|从第三轮至倒数第二轮，每轮开始 500 ms 后，阻塞该集群 PG 代理返回方向 500 ms|验证共享 PG 等待与放通后的集中投递|

`sticky.jsonl` 按 Turn UUID 关联调度方、Worker 回调、全部 Claim 尝试和最终领取者。Redis 耗时单列，Core NATS 的 50 ms 期限从 Redis 查询返回后创建请求上下文时开始。Worker 回调开始、调用 Respond 前、Respond 返回、Claim 开始以及调用方观察到回复是独立时间点。Respond 返回不保证调用方已收到响应。回调开始晚于期限、回复前超期、Respond 跨期限、Respond 已返回但调用方超时分别归类。DelayedPredecessors 统计同 PID 前一条被注入延迟的回调覆盖当前请求期限的样本。

PG 统计按成功领取汇总。Acquire 为 pgxpool 借用耗时，Transaction 从进入事务回调至业务逻辑完成，Finish 从回调即将返回至事务封装返回，包含提交和客户端开销。代理阻塞作用于整个集群的 PG 流量，可能先影响 API 输入写入。故障窗口和受阻写操作数见 `faults.jsonl`。跨进程时间线使用同一主机时钟。`sticky-lag.jsonl` 记录 5 ms 采样定时器迟到超过 5 ms 的时段，只能作为进程停顿线索。原始记录中的时间戳为 Unix 纳秒，汇总延迟为微秒。

2026-12-17 四组各完成 1200 个回合。基线、延长 Claim 事务和共享 PG 阻塞各 1100 次热直投均无超时。延迟回复组 108 次注入产生 122 次超时，其中 14 次发生在同 Worker 先前的慢回调期间。122 次额外领取均被租约拒绝。该结果说明回复延迟可增加数据库访问次数，未证明它足以造成 V3.58 的 PG 尖峰。旧样本缺少逐段时间戳，无法唯一还原当时的起因。原始报告与复核见 `tmp/harness-bench/v359/report.md`。

### V3.60 Worker 调度、GC 与 NATS 回调排队

沿用 V3.59 的 locality 链路。运行 `go run ./cmd/harness-bench run --profile locality --strategy runtime-base --sessions 100 --rps 25 --rounds 12 --seed 42`，依次将策略替换为下表其他三项。每组 Worker 均设 `GOMAXPROCS=2`，这只限制 Go 并行度。策略不改变生产配置、租约或 50 ms 直投期限。

|策略|干预|
|---|---|
|runtime-base|仅观测|
|runtime-cpu|每台 Worker 每 2 s 启动 24 个 goroutine 竞争 CPU 200 ms|
|runtime-gc|每台 Worker 每 100 ms 调用一次 runtime.GC|
|runtime-queue|每台 Worker 每第十次接受直投，延后 80 ms 回复，阻塞同订阅后续回调|

CPU 与 GC 按统一时间表在首轮结束后 1 s 启动，最后一轮开始时停止注入。Worker 首次记录后每 250 ms 采集运行时增量至窗口结束后约 2 s。`runtime.jsonl` 保存 PID、实际注入时段、GC 周期数和暂停时间、Go 可运行 goroutine 的调度延迟直方图计数。SlowSamples 只计下界至少 50 ms 的桶，属于采样下界。PauseMaxNS 为单 GC 周期内暂停之和的最大值。两项均不能定位某条消息所在 goroutine 的连续停顿。

基准用独立 modfile 指向临时 NATS Go 客户端副本，在异步订阅持锁入队前记下 Queued。源码锚点缺失或不唯一时构建失败。按 `sticky.jsonl` 对齐同一请求的截止时间和接收端事件，`locality.Sticky.Runtime.Timeouts` 中 pre_queue 包含发送、网络、NATS 服务端及客户端读循环，queued 表示已入队但尚未开始回调，callback 表示回调开始至调用 Respond 前，return 覆盖 Respond 调用及之后的返回链路。缺失接收证据单列 unobserved。QueuedBehindDelay 需要消息在截止前已入队且同进程前一条注入回调跨越其期限。TimeoutsInBurst 按目标 PID 和截止时间归入实际 CPU 窗口。跨进程比较限同一主机。

2026-12-17 同快照四组加一次 GC 复跑共 6000 回合，逐个验证成功领取和模型提交各一次。每组 1100 次热直投。基线零超时。CPU 组 84 次均在入队前超时，其中 80 次截止于目标 Worker 压力窗口，产生 140 次额外领取。回调组 109 次主动延迟连带 12 次队列超时，Claim P99 仅 9.807 ms，CPU 组为 107.010 ms。两轮各强制 1170 次 GC，首次两次超时均发生在 Respond 返回后，复跑零超时。证据支持 CPU 竞争与回调串行阻塞两条不同的超时路径，无法确认 GC 暂停引起超时或还原 V3.58 历史尖峰的唯一原因。详见 `tmp/harness-bench/v360/report.md`。

### V3.61 CPU 竞争与 Claim 事务延迟

运行 `go run ./cmd/harness-bench run --profile locality --strategy wire-base --sessions 100 --rps 25 --rounds 12 --seed 42`。各策略均沿用 V3.60 的 Worker 并行度、运行时采样与直投跟踪。仅隔离基准将 PostgreSQL 流量经过本地主机代理，记录协议时序。每组单独启动集群。

|策略|CPU 竞争|直投期限|
|---|---|---:|
|wire-base|无|50 ms|
|wire-cpu / wire-long|沿用 runtime-cpu 的周期压力|50 / 400 ms|
|wire-lock / wire-lock-long|每台 Worker 每第 18 次直投取得 session 行锁后异步启动 24 个 goroutine 竞争 CPU 200 ms，不等待压力结束|50 / 400 ms|

400 ms 是减少同一 Turn 经全局队列再次领取的实验对照，也会改变回退时点。压力按实际触发的 PID、Turn、开始时间与领取者关联。LockOverlaps 只计压力开始在成功领取者取得 session 行锁至准备提交之间的次数。周期组与持锁组的触发时点与同步程度不同，不能直接相减估算生产收益。

`sticky.jsonl` 中 Winner 的 Backend 为 PG 后端 PID。以 pgxpool 获得连接到进入释放回调为区间，按同一 PID 关联代理观测。Wire 各值为纳秒，报告中 locality.Sticky.Wire 延迟为微秒。成功 Claim 缺少连接、行锁或事务结束证据时基准失败。Hold 按下列互斥区间分解，分位数不能相加。

- Client 累计事务中 ReadyForQuery(T) 到下一次客户端写入的间隔，包括本地传输、代理调度、客户端处理与调度等待。LockedClient 为其中从 LockByUUID 成功返回后起算的子集，该查询执行 SELECT FOR UPDATE。
- Commit 从准备提交后首次客户端写入到 ReadyForQuery(I)，覆盖 PG 提交和代理至 PG 的往返。After 从该响应抵达代理至连接释放回调，事务已结束。
- Other 为借出连接后到首条响应，以及其余语句往返等剩余时间。Slow 统计持有至少 50 ms 的成功领取。各 Majority 计对应区间超过单次持有时间一半的慢样本。

`pg-backends.jsonl` 通过独立 psql 会话每 10 ms 采集隔离库 pg_stat_activity，只保存后端 PID、状态分类和等待类型，不输出 SQL、参数或协议正文。使用 Data.stamp（PG 微秒）与 Data.at（主机接收时间）估算时差，不能使用文件写入时刻。短等待可能漏采，等待采样用于交叉核对，代理时间线用于计算时长。

2026-12-17 两轮 8 组共 9600 回合，成功领取和模型提交均逐回合唯一。带 PG 采样的基线持有 P99 为 9.946 ms。持锁后触发压力的两组各 59 次定向注入，118 次均持有连接超过 50 ms 且采到 idle in transaction。50 / 400 ms 两组持有 P99 分别为 209.577 / 209.180 ms，额外领取次数为 30 / 0。周期性压力下两轮 50 ms 组共 230 次额外领取，成功领取的慢样本仅 1 次。400 ms 周期组无额外领取，慢样本分别为 178 和 5 次。复跑时 3 个提交往返占主导的慢样本均采到 WALWrite 等待。不能据此回推首轮未采样的 PG 内部原因。完整对照与限制见 `tmp/harness-bench/v361/report.md`。

### V3.63 JetStream 丢失多数派及恢复

执行 `just harness-bench run --profile infra-load --strategy quorum --rps 6 --seed 42`。仅操作本轮独立 Compose 栈。持续发压 70 秒，依次预置已知 w1 亲和、w2 亲和和无亲和三类会话，回合之间不共享会话。另一个主回合通过 Core NATS 直投 w1，等领取及部分输出后，对三副本 OMA_HARNESS_TURNS 的 Leader 和一个同步副本同时发送 SIGKILL，逐个确认容器退出。保留第三个 NATS 节点、Redis 与 PG。

- 独立三副本探针流在故障前和恢复后必须获得递增的写入确认。故障期间两次只连接存活节点，要求 Core NATS 往返成功且发布未收到确认。流元数据查询可能返回旧状态。未收到确认仍可能在恢复后写入，不能据此判断消息丢失。
- 确认首次写入未获 ACK 后强杀 w1。沿用组合故障用例，最多等 45 秒观察主回合进入 pending，2 秒后复核状态和 epoch 未变，再检查第二次发布。恢复两个容器，等待业务流 Leader 和两个同步副本、探针写入成功、替换 Worker 就绪和独立探活。主回合必须有两次领取，第二次通过全局 turn_recovery 使用更高 epoch，模型提交仅一次。
- 在 w1 退出后至请求重启 NATS 前，要求有 w2 直投成功完成，同时存在失效亲和和无亲和两类已回执、在请求重启后全局领取的输入。逐条复核同键回执、PG 和公开历史，以首次领取为起点检查所有权变化，以最终领取匹配完成路径。直投要求 direct-end 已完成，全局沿用 F07 或已完成的重投证据。最后检查业务流排空并观察两个 AckWait。报告见 results[].infra.Quorum 及 outage-inputs.jsonl。

2026-12-17，seed 42，第六轮 `e97f77ed1c7b4ddd8c21739b8ef1fd16` 通过，420/420 条负载通过验证，主回合 direct epoch 1 → global turn_recovery epoch 2，唯一模型提交。两节点停机至请求重启 32.30 秒。其间 194 条输入全部首次获得回执，65 条在重启前完成。主回合从 w1 退出到 pending 为 29.28 秒。第五轮同二进制同负载在 45 秒内未观察到 pending，保留为失败。该场景验证一条完整恢复轨迹，未证明 45 秒内稳定回收，也未覆盖永久丢失磁盘数据。详见 `tmp/harness-bench/v363/report.md`。

- **V3.63.1 Sweeper 解耦与稳定性复验（2026-12-17）**：将 `RunHarnessTurnMaintenance` 中的纯 PG 过期回合回收（`RecoverExpiredHarnessTurns`）拆分到独立 `1s` 协程，仅在回收到过期回合时通过内部 `sweeperWake` 触发维护循环的全局补发（`allowDirect=false`），保留 Outbox 有界游标扫描不变。修复后连续 3 轮同参数（`--profile infra-load --strategy quorum --rps 6 --seed 42`）全部通过，且清理成功：
  - `273e93a75ea941d0877d6b3f600f2a2d`：420/420 通过，epoch 1 → 2，唯一提交，`Killed → Pending` **29.170 s**。
  - `af89b8da82654c24872a73e7a4b59631`：420/420 通过，epoch 1 → 2，唯一提交，`Killed → Pending` **29.563 s**。
  - `d3e5e318c4e3446e9b3356023e97f45c`：420/420 通过，epoch 1 → 2，唯一提交，`Killed → Pending` **29.169 s**。

### V3.64 JetStream 容量耗尽、发布拒绝与积压恢复

执行 `just harness-bench run --profile infra-load --strategy jetstream-full --rps 6 --seed 42`。保持生产默认三副本 64 MiB、`DiscardNew`、`WorkQueuePolicy` 流配置不变，持续发压 70 秒（`w1` 亲和、`w2` 亲和与无亲和各占三分之一）。主回合通过 Core NATS 直投 `w1` 并确认部分输出后，向不匹配任何消费者过滤器的非消费填充主题（`oma.harness.turns.v1.bench.fill.pad` 与 `oma.harness.resumes.v1.bench.fill.pad`）写入降序块并排空在途业务消息，直至 `OMA_HARNESS_TURNS` 与 `OMA_HARNESS_RESUMES` 均由 256 字节探针实测触发 JetStream `10077 (maximum bytes exceeded)` 发布拒绝。

- 容量耗尽后强杀 `w1`，在 45 秒内观察主回合进入 `pending` 并在 2 秒后复核状态与 `epoch` 未变，随后再次验证两个流仍拒绝写入，并核对 PostgreSQL 兜底积压（未发布 `harness_turns`、`wake_pending = true`）及 `oma-server` 日志中的 `"maximum bytes exceeded"` 拒绝记录。
- 按填充主题 `Purge` 释放容量并启动替换 Worker 后，检查两个流字节数回落、主回合通过全局 `turn_recovery` 以更高 `epoch` 唯一提交、容灾窗口内 `w2` 直投正常完成且失效亲和与冷会话积压在清理后通过全局队列全量恢复、同键回执与 PG/公开历史一致，最后确认业务流排空并观察两个 `AckWait`。报告见 `results[].infra.StreamFull` 及 `outage-inputs.jsonl`。

2026-12-17，seed 42，连续两轮全部通过且完成清理（`420/420` 验证通过，主回合 `direct epoch 1 → global turn_recovery epoch 2` 唯一提交，0 冲突）：

- `cc571702f05244a7963bd0e4be5a9afe`：`OMA_HARNESS_TURNS` 67,108,692 / 67,108,864 B，`OMA_HARNESS_RESUMES` 67,108,860 / 67,108,864 B，探针拒绝 4 次、Server 拒绝 1,382 次、PG 滞留未发布 Turn 134 条与 `wake_pending` 1 条，`Killed → Pending` 30.576 s，容量释放后 3,038 ms 完成积压收敛（`Direct=65 / Stale=65 / Cold=65`）。
- `b12f8685c2a84895ba9a8d92736a0e1f`：`OMA_HARNESS_TURNS` 67,108,692 / 67,108,864 B，`OMA_HARNESS_RESUMES` 67,108,860 / 67,108,864 B，探针拒绝 4 次、Server 拒绝 1,369 次、PG 滞留未发布 Turn 133 条与 `wake_pending` 1 条，`Killed → Pending` 30.421 s，容量释放后 2,997 ms 完成积压收敛（`Direct=65 / Stale=66 / Cold=65`）。

详见 `tmp/harness-bench/v364/report.md`。

### V3.65 PostgreSQL 主从切换与连接重建

执行 `just harness-bench run --profile infra-load --strategy pg-failover --rps 6 --seed 42`（叠加 `deploy/docker-compose/harness-bench-pg-ha.yaml`）。启动 PostgreSQL 17 同步流复制主从对（主库开启 `wal_level=replica` 与 `pg_hba.conf` 复制规则，从库通过 `pg_basebackup -R` 初始化并以 `application_name=standby1` 进入 `sync_state='sync'`），在 6 RPS 持续发压与主回合运行期间：

- 先切断数据库代理的全部在途长连接并对主库 `postgres` 发送 `SIGKILL`（确认退出且后续永不重启），保持断连 4 秒记录建连拒绝数；随后在从库仍处于 `pg_is_in_recovery()='t'` 只读状态时切通代理暴露约 2.5 秒，验证服务端日志记录到 `read-only transaction`（SQLSTATE `25006`）拒绝。
- 调用 `SELECT pg_promote(true, 30)` 提升 `postgres-standby` 并执行 `CHECKPOINT` 确认时间线 `1 → 2`、`pg_is_in_recovery()='f'` 与 `pg_postmaster_start_time` 切换至新节点，同时核验旧主库仍为退出状态。验证所有 Go 进程无需重启即可自动重建 `pgxpool` 连接，独立探针会话与 360/360 并发负载全部通过同键重试与历史一致性检查，原主回合以 `epoch 1 → 2` 唯一提交，队列排空并观察两个 `AckWait` 后零积压。报告见 `results[].infra.PGFailover` 及 `outage-inputs.jsonl`。

2026-12-17，seed 42，连续两轮全部通过且完成清理（`360/360` 验证通过，主回合 `epoch 1 → 2` 唯一提交，`Conflicts=11`）：

- `dbf088b7906846ed9750b7e7a5b349ae`：`sync`、时间线 `1 → 2`、断开连接 `26` 条、建连拒绝 `302` 次、只读拒绝 `99` 次、升主耗时 `2205 ms`、总故障窗 `8879 ms`，`360/360` 通过（首次成功 `318`，P99 `12485 ms`，恢复 `21316 ms`，`canary=[213]`）。
- `ffcc21c151484b0495e6e401877dbaa8`：`sync`、时间线 `1 → 2`、断开连接 `29` 条、建连拒绝 `303` 次、只读拒绝 `98` 次、升主耗时 `2303 ms`、总故障窗 `8989 ms`，`360/360` 通过（首次成功 `318`，P99 `12815 ms`，恢复 `21447 ms`，`canary=[174]`）。

详见 `tmp/harness-bench/v365/report.md`。

### V3.66 新旧版本 Worker 混合部署、升级与回滚

当前处于开发阶段，尚无已上线的旧版本 Worker 需要维护线上跨版本兼容；本项在开发阶段跳过，不作为当前前置阻塞，待首个生产版本发布后再按线上灰度矩阵补齐混合版本升级/回滚验收。

### V3.67 API Server 宕机与多实例切换

```mermaid
flowchart LR
    P["双实例并行: Primary + Peer + 6 RPS"] --> K["SIGKILL Primary (含未发布F01 Outbox + 在途Turn2 SSE)"]
    K --> T["故障期: Peer在2.5-2.8s接管Outbox + SSE Last-Event-ID续传 + 失败重试切Peer"]
    T --> R["重启恢复: Restarted Primary提交Turn3 -> 跨实例SSE拼接匹配Peer对照流(18/18) + 270/270 6 RPS"]
```

使用 `just harness-bench run --profile api-failover --rps 6 --seed 42` 执行双 `oma-server` 实例故障转移验收：在 3 节点 JetStream、3 个 Harness Worker、PostgreSQL 17、Redis 与模拟模型上同时启动主实例 `server` 与对等实例 `peer`，在持续 6 RPS 负载、主实例持有一条已落库尚未发布（`published_at IS NULL`）的 `F01` outbox 回合以及客户端正在消费主实例 SSE 流期间对 `server` 发送 `SIGKILL` 强杀并保持宕机 10 秒后再重启。

- **验证范围与通过标准**：`OutboxTakenOver=true && OutboxPublisherPID == PeerPID`、SSE 断线前（`Primary`）+ 断线后 `Last-Event-ID` 续传（`Peer`）与全程对等实例对照流逐事件精确一致、`PrimaryErrors > 0`（故障窗连接失败由客户端按原 `Idempotency-Key` 在 `Peer` 重试成功）、`CrossInstanceIdempotent > 0`、停机期与重启后双金丝雀通过，以及 `270/270` 6 RPS 并发负载零遗漏。
- **实测结果（两轮均 `status=passed`、`cleanup_ok=true`）**：
  - 第 1 轮（`da75663092d7431c8aa0542579eed72b`）：`Primary(4332 exited) -> Peer(4981) -> Restarted(6316)`、Outbox 接管 `2784 ms`（发布者 `4981`）、SSE `before=4 + after=14 = total=18`、`LoadVerified=270/270`（`primary_ok=1, primary_err=12, peer_ok=269, cross_idempotent=1, 0 missed`）、`canary_ms=[178, 183]`、`KV Cache warm hit 100.0% (2/2)`。
  - 第 2 轮（`2496275bfec34ac2ad5301d4f7392e7e`）：`Primary(19902 exited) -> Peer(20643) -> Restarted(22079)`、Outbox 接管 `2554 ms`（发布者 `20643`）、SSE `before=4 + after=14 = total=18`、`LoadVerified=270/270`（`primary_ok=1, primary_err=12, peer_ok=269, cross_idempotent=1, 0 missed`）、`canary_ms=[174, 179]`、`KV Cache warm hit 100.0% (2/2)`。

详见 `tmp/harness-bench/v367/report.md`。

### V3.68 Worker OOM 与内存压力

```mermaid
flowchart LR
    S["宿主机 3 Worker (GOMEMLIMIT=64MiB) + 6 RPS×16KiB + 6×3轮对话"] --> C["容器 w4-oom (--memory=96m) 持有 in-flight victim(epoch=1)"]
    C --> K["派发 oom-spike 流式增量 -> Linux cgroup OOMKilled=true (ExitCode=137)"]
    K --> R["Sweeper 恢复 -> 存活 Worker 以 epoch=2 唯一完成 victim & spike + 270/270 + 6/6"]
```

使用 `just harness-bench run --profile oom --rps 6 --seed 42` 执行真实内核级 Worker OOM 与有界内存压力验证：3 个宿主机存活 Worker 设置 `GOMEMLIMIT=64MiB` 持续承受 6 RPS × 16 KiB 并发负载（45s 共 270 会话）与 6 条 3 轮 16 KiB 多轮会话对 L1/L2 缓存的增压；第 4 个交叉编译的 `oma-harness-worker-linux` 运行于 `alpine:3.21` 容器（`--memory=96m --memory-swap=96m`，无 swap），先锁定在途 `oom-victim` 回合（`epoch=1`），再注入持续约 160 MiB 增量流响应（`oom-spike`）触发真实 cgroup v2 `OOMKilled`。

- **验证范围与通过标准**：`OOMKilled=true && OOMExitCode==137`、在途 `oom-victim` 与诱发崩溃的 `oom-spike` 均在租约超时后由存活 Worker 以 `epoch >= 2` 唯一接管提交、3 个存活 Worker PID 不变且健康就绪（`SurvivorsIntact=true`）、L1 内存缓存保持在有界上限（`0 < PeakMemoryCacheBytes <= 3*DefaultMemoryMaxBytes`）且 L2 磁盘缓存正常落盘、`270/270` 大负载与 `6/6` 多轮历史校验全部一致、OOM 窗口与恢复后金丝雀均通过。
- **实测结果（两轮均 `status=passed`、`cleanup_ok=true`）**：
  - 第 1 轮（`dea39a71296c432cbe54ff541aeb601b`）：`OOMKilled=true, ExitCode=137`、Victim 由 `pid=72439` 以 `epoch=2` 接管（`29497 ms`）、`SpikeRecovered=true`（`epoch=2`）、存活 Worker RSS `170128 → 310672 → 310672 KiB`（L1 `7411688 B` / L2 `1152415 B`）、`LoadVerified=270/270`（`0 missed`）、`MultiTurnVerified=6/6`、`canary_ms=[189, 168]`、`KV Cache warm hit 85.7% (12/14)`。
  - 第 2 轮（`8c6fd8fe32a54c2ab154945ded29dd51`）：`OOMKilled=true, ExitCode=137`、Victim 由 `pid=89354` 以 `epoch=2` 接管（`28339 ms`）、`SpikeRecovered=true`（`epoch=2`）、存活 Worker RSS `169520 → 304736 → 304736 KiB`（L1 `7385395 B` / L2 `1148190 B`）、`LoadVerified=270/270`（`0 missed`）、`MultiTurnVerified=6/6`、`canary_ms=[174, 159]`、`KV Cache warm hit 85.7% (12/14)`。

详见 `tmp/harness-bench/v368/report.md`。

### V3.69 网络抖动、丢包、半开连接和间歇性故障

```mermaid
flowchart LR
    L["全链路 TCP 代理 (PG + Redis + NATS×3) + 6 RPS + 6×3轮对话"] --> P1["阶段1: 15-85ms随机抖动 + 1.2%主动断连 (~10s)"]
    P1 --> P2["阶段2: 全链路单向半开静默阻断 (half-open 2.5-4s) + 在途回合"]
    P2 --> P3["阶段3: 4轮间歇震荡 cut/heal (PG/NATS/Redis)"]
    P3 --> V["收敛: 270/270 幂等零重 + 6/6 多轮 + 金丝雀 + Queue=0"]
```

使用 `just harness-bench run --profile net-chaos --rps 6 --seed 42` 执行全链路传输层混沌验证：通过 `partitionLink` 为 PostgreSQL、Redis 与 3 节点 JetStream（`nats1`–`nats3`）全部启用动态混沌代理，在 45s 持续 6 RPS 并发流量（270 会话，含同 `Idempotency-Key` 重试与二次幂等提交）及 6 条 3 轮多轮对话运行期间，按固定随机种子依次注入随机抖动（`15–85 ms`）、1.2% 断连丢包、无 FIN/RST 的单向半开静默阻断（配合在途 `net-chaos-half-open` 回合）以及 4 轮多组件间歇震荡（`cut` 1.5–2.0s 后 `heal`）。

- **验证范围与通过标准**：`JitteredWrites > 0`、`DroppedConns > 0`、`HalfOpenWrites > 0 && HalfOpenCompleted`、`FlapCycles == 4`、`FlapDisconnected > 0 && FlapRefused > 0`、`RetriedRequests > 0`、3 个 Worker PID 全程不变且健康就绪（`WorkersIntact=true`）、故障期与恢复后双金丝雀通过，以及 `270/270` 并发负载与 `6/6` 多轮会话历史校验全部通过。
- **实测结果（两轮均 `status=passed`、`cleanup_ok=true`）**：
  - 第 1 轮（`6c7e911dfbe64c31a9adecbe674f40d5`）：`JitteredWrites=6682`、`DroppedConns=78`、`HalfOpenWrites=166`（`Completed=true`）、`Flap(4轮): disconn=205, refused=1773`、`Retried=60`、`LoadVerified=270/270`（`0 missed`）、`MultiTurnVerified=6/6`、`canary_ms=[198, 296]`。
  - 第 2 轮（`fee7bf8013b443e6b44ecb5f5493b7c5`）：`JitteredWrites=6990`、`DroppedConns=83`、`HalfOpenWrites=175`（`Completed=true`）、`Flap(4轮): disconn=216, refused=1510`、`Retried=68`、`LoadVerified=270/270`（`0 missed`）、`MultiTurnVerified=6/6`、`canary_ms=[1217, 184]`。

详见 `tmp/harness-bench/v369/report.md`。

### V3.71 超长会话、多次压缩和跨 Worker 恢复

```mermaid
flowchart LR
    P1["阶段1-3: w1 两次主动压缩 → 冷切换 w2 (+2压缩) → 回到 w1 触发陈旧 L1 compaction_sync (+1压缩)"] --> P4["阶段4: w1 第6次主动压缩提交前 SIGKILL → 存活 Worker 接管提交 + 金丝雀"]
    P4 --> P5["阶段5: 被动溢出400 → 摘要先提交后 SIGKILL 宿主 → 新 Worker 续跑且 dup=0"]
    P5 --> P6["阶段6-7: w3 (+2主动压缩) → 重启 w1 陈旧 L2 磁盘同步 → 优雅 SIGTERM 交接 → 第60轮收敛"]
    P6 --> A["全量核对: PG 全量检查点逆向遍历 + 6页事件分页 + SSE 断线重放 + 双16轮并行压缩会话 + 360并发负载"]
```

使用 `go run ./cmd/harness-bench run --profile long-compaction --rps 6 --seed 42` 执行超长会话、多次压缩与跨 Worker 恢复验证：在 `96K` 上下文窗口模型配置（`compact/claude-compact-96k`、`context_window=96000`、`max_output_tokens=4096`、`longCompactPadChars=11500`）下，主会话连续执行 60 轮问答并在 6 RPS（60s = 360 条常规背景负载）与 2 条 16 轮多压缩并行伴随会话同时压测期间，串联主动阈值压缩（`TriggerPressure`）、被动溢出压缩（`TriggerContextOverflow`）、冷热跨 Worker 切换与进程崩溃恢复：

- **五重跨 Worker 恢复与缓存一致性**：
  1. **冷 Worker 切换**：`w1` 完成前 2 次主动压缩及 1 轮预热后切到无缓存的 `w2` 继续执行至第 4 次压缩。
  2. **陈旧 L1 内存协调**：切回在 `w1` 时触发 `tiered.Cache` `compaction_sync`（`StaleL1SyncDelta >= 1`），拒绝回退旧摘要或旧消息。
  3. **压缩提交前骤死（`SIGKILL`）**：`w1` 在第 6 次主动压缩摘要响应阻塞时被 `SIGKILL`，存活 Worker 以更高 `epoch` 接管重试并唯一提交（期间完成并发金丝雀），同时确认 `w1` 磁盘 L2 JSONL 文件留存陈旧状态（`StaleL2FileExisted=true`）。
  4. **溢出压缩提交后骤死（`SIGKILL`）**：紧接下一轮触发 `400 prompt is too long` 被动压缩并在摘要落库（摘要覆盖序号与 SHA-256 已更新）后、主回答发送前 `SIGKILL` 宿主 Worker；存活 Worker 直接基于新检查点续跑完成该轮，且未重发任何摘要请求（`PostCommitDuplicateSummaries == 0`）。
  5. **重启陈旧 L2 磁盘同步 + 优雅 `SIGTERM` 交接**：切换 `w3` 完成 2 轮主动压缩后切回重启的 `w1`，校验重启后冷 L1 从陈旧 L2 JSONL 触发 `compaction_sync`（`StaleL2SyncDelta >= 1`），随后对 `w1` 发送 `SIGTERM` 完成排空交接并收尾至第 60 轮。
- **验证范围与通过标准**：`TurnsCompleted == 60`、`Compactions >= 9`（含 `ReactiveCompactions == 1`）、`SummaryRequests == Compactions + 1`（仅提交前崩溃允许重试 1 次）、单次请求 LLM 上下文长度有界（`MaxMessagesToLLM < 40`）且所有消息标记严格从最新 `SummaryUpTo + 1` 连续递增、PG 全量检查点逆向链表与摘要正文逐条一致、Session/Thread 分页历史均跨 `>= 2` 页且一致、自第 30 轮起的 `Last-Event-ID` SSE 断线重放完整覆盖压缩事件与后续回答、2 条伴随会话各自完成 `>= 2` 次压缩、360 条背景负载与双金丝雀全部通过。
- **实测结果（两轮均 `status=passed`、`cleanup_ok=true`）**：
  - 第 1 轮（`ee182c04f059457baa84322fe0fa2717`）：`turns=60`、`compactions=16`（主动 `15` + 被动 `1`、`summary_requests=17`、`max_msgs_to_llm=17`、`distinct_workers=3`）、`cold=w2(true)`、`stale_L1_syncs=+1`、`stale_L2_existed=true`、`stale_L2_syncs=+1`、`mid_compact=36672->36674(epoch=26, 30169ms)`、`post_commit=36674->36673(epoch=28, 30808ms, dup=0)`、`graceful=41111->36673(12805ms)`、`session/thread_pages=6/6`、`sse_replay=true`、`companion=[3, 3]`、`LoadVerified=360/360`（`0 missed`）、`canary_ms=[152, 161]`、`KV Cache warm hit 60.0% (69/115), violations=0`。
  - 第 2 轮（`fb01ecf8f0a8421c88384995a2e228a1`）：`turns=60`、`compactions=16`（主动 `15` + 被动 `1`、`summary_requests=17`、`max_msgs_to_llm=17`、`distinct_workers=3`）、`cold=w2(true)`、`stale_L1_syncs=+1`、`stale_L2_existed=true`、`stale_L2_syncs=+1`、`mid_compact=54659->54661(epoch=26, 30513ms)`、`post_commit=54661->54660(epoch=28, 30843ms, dup=0)`、`graceful=59031->54660(12897ms)`、`session/thread_pages=6/6`、`sse_replay=true`、`companion=[3, 3]`、`LoadVerified=360/360`（`0 missed`）、`canary_ms=[155, 175]`、`KV Cache warm hit 60.0% (69/115), violations=0`。

详见 `tmp/harness-bench/v371/report.md`。

### V3.72 真实 Sandbox 生命周期与工具副作用

```mermaid
flowchart LR
    S1["场景1 真实生命周期: Write → Bash(echo>>log) → Turn2 复用 Bash(wc -l) → archive 30s 内删除容器"] --> S2["场景2 Worker SIGKILL: 真实 Bash 执行 sleep 6 后 SIGKILL 宿主 Worker → 新 Worker/Epoch 接管 · 副作用=1 · Attempt=1"]
    S2 --> S3["场景3 容器被杀: Bash sleep 75 启动后 docker rm -f → 约75s租约过期检出 failed → Turn2 重建新容器并写入新文件"]
    S3 --> G["全量核对: Orphans=0 · 金丝雀 · NATS 排空 · KV Cache Warm Hit 100%"]
```

使用 `go run ./cmd/harness-bench run --profile real-sandbox --seed 42` 接入宿主机真实 `e2b-local`（`http://127.0.0.1:43197`）与真实 Docker 容器镜像 `registry.gz.cvte.cn/oma/managed-agent-sandbox:latest`（通过 `oma-tool-worker` 注入 `environment_runner.manager_artifact` 并在 `agent_mode=brain` 下运行 `environment-manager`）验证真实 Sandbox 生命周期与工具副作用幂等：

- **三段真实容器故障与生命周期场景**：
  1. **完整生命周期与归档回收**：Turn 1 通过真实 `Write` + `Bash` 写入 `/tmp/v372-<id>.txt` 并追加 1 行日志；Turn 2 复用同一 Sandbox (`reused=true`) 累计 4 次工具调用且文件副作用仅 1 次 (`side_effects=1`)；调用 `/v1/sessions/{id}/archive` 后 30s 内真实 E2B Docker 容器完全销毁 (`archive_reclaimed=true`)。
  2. **Bash 执行期间宿主 Harness Worker 进程 `SIGKILL`**：确认真实容器内已写入 `run` 后 `SIGKILL` 宿主 Harness Worker；存活 Worker 在更高 Epoch（`epoch=3`）约 `8.2~8.3s` 接管续跑，同一 `SandboxToolCall` 仅执行 `Attempt=1`，日志行数保持 `1`（无重复执行副作用）。
  3. **Bash 执行期间底层容器 `docker rm -f`**：确认容器内长任务（`sleep 75`）已启动后执行 `docker rm -f` 直接销毁容器；系统经 `sandboxToolCallRunLease + Grace` (~60s+) 检测运行租约丢失并置工具调用失败，Turn 2 触发续期 `ErrSandboxNotFound` 并自动重建新容器完成文件写入与归档回收。
- **配置与清理约束**：`oma-server` 绑定 `0.0.0.0:<port>` 并为容器注入 `code_session.sandbox_api_base_url=http://host.docker.internal:<port>`、E2B `sandbox_timeout=120s`、`environment_runner.agent_mode=brain` 及 `manager_artifact`；运行结束后严格断言 `OrphanContainers == 0` 且宿主机无遗留 `oma-bench-*` 或本次新建的 `e2b-envd-*` 容器。
- **实测结果（连续两轮均 `status=passed`、`cleanup_ok=true`、`Orphans=0`）**：
  - 第 1 轮（`f8c3c34d2f2947f297004162c7f48ef9`，`duration_ms=133228`）：`Lifecycle(sbx=sbxd15e771a1d6a69ba642d353d, calls=4, side_effects=1, reused=true, archive_reclaimed=true)`、`WorkerCrash(sbx=sbx6d7fe3600361852decc68993, 8729->8730, epoch=3, 8238ms, attempt=1, side_effects=1)`、`ContainerKill(dead=sbx79cab2b7bf55da8e901a1ca4, new=sbxb42c9b6048ac344c4703a06f, detected=true, 74790ms, reprovision=true, content_ok=true)`、`Canary=204ms`、`KV Cache warm hit 100.0% (10/10), violations=0`。
  - 第 2 轮（`b47bb67a28f64ba983aec8d507730c0a`，`duration_ms=133574`）：`Lifecycle(sbx=sbx43cf2fad9197a0b79e0fe6ba, calls=4, side_effects=1, reused=true, archive_reclaimed=true)`、`WorkerCrash(sbx=sbxd5867594b84be609f11cde96, 25856->25854, epoch=3, 8329ms, attempt=1, side_effects=1)`、`ContainerKill(dead=sbx7cb295e6328dff9b64fa8aea, new=sbx3640f4d824cdf739a6ec9e82, detected=true, 74746ms, reprovision=true, content_ok=true)`、`Canary=204ms`、`KV Cache warm hit 100.0% (10/10), violations=0`。

详见 `tmp/harness-bench/v372/report.md`。

### V3.73 真实模型供应商异常、重试与计费

```mermaid
flowchart LR
    T1["1 瞬态 429(Retry-After=1s)→500→200: 同 Epoch 内联重试 3次 · $0.010500"] --> T2["2 延迟 Retry-After=6s (>5s内联阈值): 提交 DeferredRetry + NackWithDelay · Epoch≥2 · $0.010500"]
    T2 --> T3["3 Pre-Delta 流断连 (message_start 400 in 后 TCP Reset): 计量结算后跨 Epoch 重试 · 总 1400/500 · $0.011700"]
    T3 --> T4["4 401 authentication_error: 不重试快速终态 · retries_exhausted · $0.000000"]
    T4 --> T5["5 软预算 $1.00 触发暂停 → 拦截新 user.message(400) → 提额至 $200.00 续跑 · $150.000000"]
    T5 --> T6["6 真实供应商注错联调 (Messages 429 / OpenAI 503 代理): 1次注入故障后直连真实上游成功"]
```

使用 `go run ./cmd/harness-bench run --profile provider-chaos --seed 42` 验证模型供应商异常重试策略、跨 Epoch 延迟恢复、流中断计量、软预算门禁与真实供应商协议兼容计费（通过 `totals.ModelCostUSD` 与 `session_cost_rollups` 对账）：

- **六项故障与计费验证场景**：
  1. **瞬态 `429 -> 500 -> 200` 内联重试**：第 1 次 `429`（`Retry-After: 1`）、第 2 次 `500` 均未超出 5s 内联重试上限，第 3 次成功响应（`1000/500` tokens），仅产生 `1` 条 `span.model_request_end` 且计费精确为 `$0.010500`（`attempts=3`）。
  2. **超阈值延迟 `Retry-After=6s` 延迟重投递**：`6s > DefaultLLMRetryInlineMaxDelay(5s)` 触发 `DeferredRetryError`，释放租约并经 JetStream `NackWithDelay` 延迟 `~6.3~6.9s` 后在 `Epoch=2` 重试成功，计费仅按唯一成功调用 `$0.010500` 结算（`attempts=2`）。
  3. **已计量流中断重投（`message_start` 后、首个文本 delta 前 TCP Reset）**：首轮发出 `message_start`（`input_tokens=400`）即劫持关闭连接；因尚未输出可见文本（`stream.emitted=false`）且已产生计量用量（`RequiresSettlement=true`），系统先结算失败尝试的 `400` 输入 token 后跨 `Epoch=2` 重试成功（`1000/500`），累计 `1400/500` tokens、`$0.011700`（`messages=1`，无半截输出残留）。
  4. **不可重试 `401 authentication_error` 快速失败**：第 1 次即进入终态（`attempts=1`），生成 `session.error(model_request_failed_error)` 与 `session.status_idle(retries_exhausted)`，零 token / `$0.000000` 扣费。
  5. **软预算熔断、门禁拦截与调额恢复**：采用高价测试模型（`bench-budget/claude-budget-test`，`$50,000/1M` tokens）配合 `$1.00`（`amount="100"`）预算上限创建会话；Turn 1（`$75.00`）完成后触发 `BudgetReachedAt` 置位，期间新的 `user.message` 被 `budgetGate` 拒绝（`400`）；调用 `POST /v1/sessions/{id}` 上调至 `$200.00` 后 Turn 2 恢复完成，总计 `2000/1000` tokens、`$150.000000`。
  6. **本地真实供应商代理注错联调（Messages + Chat Completions）**：读取本地 `~/.oma-dev/model-providers.yaml`（脚本严禁在报告或日志打印任何 `api_key`），通过本地反向代理为 `messages` 后端首请求注入 `429 (Retry-After=1)`、为 `chat_completions` 后端首请求注入 `503`，随后透传真实上游 `deepseek/deepseek-flash` 返回非空回复并完成真实 token 与费用入账。
- **实测结果（连续两轮均 `status=passed`、`cleanup_ok=true`）**：
  - 第 1 轮（`cc529dbc6d7e40b2a365fe1d5c931be1`，`duration_ms=57673`）：`Transient(attempts=3, 1000/500, $0.010500, ends=1)`、`Deferred(attempts=2, 6897ms, epoch=2, 1000/500, $0.010500)`、`StreamEOF(attempts=2, epoch=2, messages=1, 1400/500, $0.011700)`、`Auth401(attempts=1, model_request_failed_error, retries_exhausted, $0.000000)`、`Budget(paused=true, rejected=true, resumed=true, 2000/1000, $150.000000)`、`RealMessages(deepseek/deepseek-flash, injected=1, upstream_ok=1, 310/3, $0.000482)`、`RealOpenAI(deepseek/deepseek-flash, injected=1, upstream_ok=1, 310/17, $0.000488)`、`Canary=162ms`。
  - 第 2 轮（`2c28e4adfc5d4a16a21c8cd2c75a1d45`，`duration_ms=57582`）：`Transient(attempts=3, 1000/500, $0.010500, ends=1)`、`Deferred(attempts=2, 6336ms, epoch=2, 1000/500, $0.010500)`、`StreamEOF(attempts=2, epoch=2, messages=1, 1400/500, $0.011700)`、`Auth401(attempts=1, model_request_failed_error, retries_exhausted, $0.000000)`、`Budget(paused=true, rejected=true, resumed=true, 2000/1000, $150.000000)`、`RealMessages(deepseek/deepseek-flash, injected=1, upstream_ok=1, 310/18, $0.000489)`、`RealOpenAI(deepseek/deepseek-flash, injected=1, upstream_ok=1, 182/17, $0.000488)`、`Canary=175ms`。

详见 `tmp/harness-bench/v373/report.md`。

### V3.74 持续并发负载下的随机组合故障

```mermaid
flowchart LR
    L["持续并发背景负载: 8 RPS × 60s (480 单轮双提交幂等校验 + 8×4 轮有状态多轮会话)"] --> W1["W1..W3 组合波次: 429/500突发+Redis断流 → SIGKILL+NATS Leader杀 → Redis断流+SIGKILL + 波间金丝雀"]
    W1 --> W4["W4..W6 组合波次: SIGTERM+PG/NATS抖动丢包 → PG/NATS抖动+SIGTERM → NATS Leader杀+429/500突发"]
    W4 --> C["恢复收敛: 3 Worker 在线 · NATS 3 副本同步 · 480/480+8/8 全量历史与 SSE 校验 · 后置金丝雀 · 0 积压"]
```

使用 `go run ./cmd/harness-bench run --profile chaos-load --rps 8 --seed 42` 验证持续并发读写叠加多维随机组合故障的收敛能力与状态一致性：

- **可复现组合故障波次（`--seed 42`，6 波 × 2 并发故障 = 12 次注入）**：
  - 由 `buildChaosWaves(42)` 在 6 类原语（`worker-sigkill`、`worker-sigterm`、`nats-leader-kill`、`redis-outage`、`pg-net-jitter`、`provider-429-burst`）上构造全排列无自撞两两配对：
    `W1[provider-429-burst+redis-outage]`、`W2[worker-sigkill+nats-leader-kill]`、`W3[redis-outage+worker-sigkill]`、`W4[worker-sigterm+pg-net-jitter]`、`W5[pg-net-jitter+worker-sigterm]`、`W6[nats-leader-kill+provider-429-burst]`。
  - 若波次包含 `worker-sigkill` / `worker-sigterm`，被杀 Worker 在该波次同僚基础设施故障重叠窗口完全结束后再重新拉起，确保单节点缺失期间由剩余 Worker 完整承载全部并发读写并验证新进程入群（`membership(3)`）无误。
- **叠加持续并发负载**：`8 RPS × 60s = 480` 条单轮会话（同 `Idempotency-Key` 双重提交核对唯一回执 + 重试收敛 + SSE 重放），同时并行运行 `8` 条 `4` 轮多轮有状态会话，期间执行波中/波后独立金丝雀。
- **实测结果（连续两轮均 `status=passed`、`cleanup_ok=true`、`LoadMissed=0`）**：
  - 第 1 轮（`64d1a95d872a4eeb812aecff91c9b9b2`，`duration_ms=112106`）：`Waves=6/6 (faults=12)`、`Telemetry(provider_429_500=14, proxy_jittered=6474, proxy_dropped=104, proxy_refused=127)`、`Load=480/480 (retried=41, missed=0)`、`Multi=8/8`、`Canary=[175, 211]ms`、`KV Cache warm hit 100.0% (38/38), violations=0`。
  - 第 2 轮（`2c28548609ce4b049517531c19ac975e`，`duration_ms=108245`）：`Waves=6/6 (faults=12)`、`Telemetry(provider_429_500=15, proxy_jittered=6178, proxy_dropped=101, proxy_refused=127)`、`Load=480/480 (retried=44, missed=0)`、`Multi=8/8`、`Canary=[181, 187]ms`、`KV Cache warm hit 100.0% (39/39), violations=0`。

详见 `tmp/harness-bench/v374/report.md`。

### V3.76 Release 验收：10000 任务、100 并发、300 次有效故障

按照第 5 节预算规则，先运行 `standard` 档位校准真实 `prod-timing` 下各故障窗口的耗时基线，再在单机（15 CPU / ~23.5 GiB Docker Memory）上以 10 个完全隔离的子栈并发分片执行完整 10,000 任务（单栈并发 100、`300` 个独立故障任务 + `9,700` 个基线任务）：

```mermaid
flowchart LR
    P["父协调器 (bff8413c...)<br/>单次编译 overlay 二进制 + 生成 10,000 任务计划"] -->|"2s 错峰启动 · 确定性配对分片"| S0["Shard 0..9 (10 个独立 Compose 栈)<br/>每栈: 30 故障(15×1turn + 15×3turn) + 970 基线(100并发)"]
    S0 -->|"各自独立 3 NATS + 3 Worker + PG + Redis + MinIO"| R["每个分片运行结束后 cleanup()<br/>写入 shard report.json 与 resources.jsonl"]
    R -->|"按 canonical 顺序对账 10,000 条结果 + mergeKVCache"| A["聚合报告: 10,000/10,000 通过<br/>300/300 确认故障 · cleanup_ok=true · 0 残留容器"]
```

- **分片与 100 并发工程加固**（`cmd/harness-bench/release_shards.go`、`cmd/harness-bench/api.go`、`cmd/harness-bench/build.go`、`cmd/harness-bench/kv_cache.go`）：
  - `runShardedRelease` 仅编译一次 `go -overlay` 二进制，通过 `installPrebuiltBinaries`（硬链接或 `0700` 拷贝）分发给各分片，消除 10 倍重复编译竞争。
  - `shardForIndex` 按成对轮转把 300 个故障与 9,700 个基线任务均匀分发给 `shards` 个隔离栈（每栈 `1,000` 任务、`30` 个独立故障、完整覆盖全部 8 个 V1 故障窗口及 `15` 单轮 + `15` 三轮配比），总和与未分片 `--seed 42` 计划一一双射。
  - `api.go` 为基准客户端显式配置连接池传输层（`MaxIdleConns=256`、`MaxIdleConnsPerHost=128`）与 `30s` 单次调用超时，防止 100 并发下 macOS 临时端口耗尽。
- **`standard` 校准基线（`--profile standard --seed 42 --timing prod-timing`）**：
  - Run ID `0097485e398e4638882bc909e55301fa`：`200/200` 通过、`16` 次确认故障、总耗时 `6m52.569s`（16 个串行故障 + 184 个 20 并发基线 + 启动与排水）；`KV cache` `406 requests (200 cold, 206 warm)`，命中率 `97.1% (200/206)`，`violations=0`。归档于 `tmp/harness-bench/v376/standard_calibration_report.md`。
- **Release 分片实测（`go run ./cmd/harness-bench run --profile release --seed 42 --timing prod-timing --shards 10`）**：
  - 父 Run ID：`bff8413c25b74e55a1697383fa2463dc`，总结果：`status=passed`、`10000 of 10000 cases passed`、`300 confirmed faults`、`cleanup_ok=true`、`duration_ms=1078833`（`17m58.834s`），测试结束后 `docker ps -a --filter name=oma-bench` 为空。

| 分片 | Run ID | Passed / Planned | 确认故障 | 剩余配额 | Cleanup | 耗时 (ms) | Worker RSS KiB (Start -> End) | PG Conns (Start -> End) |
| ---: | --- | ---: | ---: | ---: | --- | ---: | --- | --- |
| 0 | `3dddabfff3d1430db6093eef0450b8e0` | 1000 / 1000 | 30 | 0 / 0 | true | 1012852 | 170064 -> 378816 | 10 -> 98 |
| 1 | `c13f6386b0384f779d3649019f49cb7f` | 1000 / 1000 | 30 | 0 / 0 | true | 1021382 | 169936 -> 375840 | 9 -> 97 |
| 2 | `c71139b10acb47128586bb27563a66c5` | 1000 / 1000 | 30 | 0 / 0 | true | 1069055 | 169824 -> 461600 | 9 -> 145 |
| 3 | `8eadfe7b8b70469d86a69777379130b3` | 1000 / 1000 | 30 | 0 / 0 | true | 1042016 | 170064 -> 425408 | 10 -> 122 |
| 4 | `945f75ced1a541a89c91240ad9a59eb6` | 1000 / 1000 | 30 | 0 / 0 | true | 1058204 | 170720 -> 449424 | 10 -> 140 |
| 5 | `a8530bd650a14e06aea439fd7975b87f` | 1000 / 1000 | 30 | 0 / 0 | true | 889046 | 169680 -> 386992 | 9 -> 96 |
| 6 | `28169357ab924460a96512f4a7abe67c` | 1000 / 1000 | 30 | 0 / 0 | true | 1032414 | 170464 -> 416960 | 9 -> 115 |
| 7 | `caebcabba7d044c09aa1dd52a99de63c` | 1000 / 1000 | 30 | 0 / 0 | true | 1061260 | 170352 -> 435568 | 9 -> 127 |
| 8 | `222a430d4d684b5a8a0aa5f219bafada` | 1000 / 1000 | 30 | 0 / 0 | true | 1028185 | 168800 -> 414400 | 9 -> 114 |
| 9 | `0b5c85922d0348b7bb8c1e727668615f` | 1000 / 1000 | 30 | 0 / 0 | true | 698403 | 170816 -> 324864 | 9 -> 109 |

- **300 次确认故障按窗口恢复延迟分布（`prod-timing`，ms）**：

| 故障窗口 | 样本数 | P50 (ms) | P95 (ms) | P99 (ms) | Max (ms) | 说明 |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| `F01` | 38 | 3253 | 4936 | 7464 | 7464 | Direct 发送阶段 Server 崩溃，Outbox 扫表接管 |
| `F02` | 38 | 1576 | 3287 | 3627 | 3627 | `published_at` 写前 Server 崩溃，NATS 幂等投递收敛 |
| `F03` | 38 | 32586 | 32967 | 34211 | 34211 | Worker Claim 后崩溃，等待 `30s` Lease 到期接管 |
| `F04` | 38 | 32747 | 33433 | 37694 | 37694 | Model 流提交前 Worker 崩溃，`30s` Lease 到期接管 |
| `F05` | 38 | 31824 | 37447 | 39925 | 39925 | 预览推送后 Worker 崩溃，`30s` Lease 到期重投并重放校验 |
| `F07` | 38 | 14957 | 15069 | 15227 | 15227 | Model 已提交但 ACK 丢失，`15s AckWait` 重投收敛 |
| `during-handoff` | 36 | 16303 | 17857 | 21237 | 21237 | Worker `SIGSTOP` 冻结跨越 `AckWait` 后恢复收敛 |
| `after-lease` | 36 | 32510 | 33145 | 33883 | 33883 | Worker `SIGSTOP` 冻结跨越 `30s` Lease 后由新 Owner 接管 |

- **KV Cache 前缀聚合汇总**：`20,397` 次请求（`10,000` cold、`10,397` warm），warm 命中率 `96.3% (10,014/10,397)`，最大断点 `2/4`，`breakpoint_limit_violations=0`；`383` 次 `history_changed` 均对应多轮会话故障中断后合并重试带来的队列输入聚合，无异常缓存漂移。

详见 `tmp/harness-bench/v376/report.md` 与 `tmp/harness-bench/v376/report.json`。

### V3.77 可靠性报告、上线风险评估与 CI 门禁方案

结合 `V3.63`–`V3.76` 全量实测证据与 `cmd/harness-load` 调度容量基准，形成独立交付文档 [Cloud Harness 可靠性评估报告、上线风险评估与 CI 门禁方案](cloud-harness-reliability-report.md)，并落地仓库可执行的分级门禁配置：

- **综合上线结论（Conditional Go / 有条件灰度上线）**：`INV-01`–`INV-12` 全部核心不变量及 `V3.76`（10,000 任务 / 100 并发 / 300 确认故障）实测通过，零状态/历史分歧。明确标注暂缓前提（`V3.75` Staging ≥24h 长稳观测、`V3.70` 灰度期间租户 Allowlist 与 Stream 字节水位告警、`V3.66` 次版本前补齐混合升级回滚、`V3.25` Webhook 尽力语义）及 `agent_mode=brain` / `manager_artifact >= 0.1.1` 上线配置核对与四条客观回滚红线。
- **四层 CI 门禁落地**：
  - [Justfile](../../../Justfile)：新增 `harness-gate-pr`（串联 `schedule-gate` + `cmd/harness-bench` 单测 + `smoke`）、`harness-gate-nightly`（串联 `harness-load full` + `standard` + 全套基础设施/混沌/压缩/供应商异常矩阵）与 `harness-gate-release`（串联 `standard` 校准 + `10` 分片 `release` 验收）。
  - [cloud-harness-reliability.yml](../../../.github/workflows/cloud-harness-reliability.yml)：固化 PR 快速调度与冒烟（`schedule-gate`、`pr-harness-smoke`）、每日 19:00 UTC 夜间全量混沌矩阵（`nightly-load-full`、`nightly-chaos-matrix`）及发版手动作业（`release-acceptance`），并对 `report.json`（`status == "passed"`、`cleanup_ok == true`、`hits` 与 `breakpoint_limit_violations == 0`）执行硬性断言。

### 调度压测工具固化与性能回归门禁（`cmd/harness-load` & `just schedule-gate`）

将此前基于 `go test -overlay` 与 Node 脚本的 4 Worker × 64 槽混合时长压测工具正式固化为仓库内独立 Go CLI 工具 `cmd/harness-load` 与 `just` 门禁：

- **工具结构**：
  - [internal/harnessworker/schedule_bench.go](../../../internal/harnessworker/schedule_bench.go)：为 `cmd/harness-load` 暴露最小消费者、发压与配额查询接口，保持与生产调度核心一致且不改动 `cmd/harness-bench` overlay 锚点。
  - `cmd/harness-load/`：多进程 Worker 压测协调器与子进程执行器（`runner.go`、`main.go`）、扫描线容量分析与分位数统计（`stats.go`、`stats_test.go`）、无外部依赖本地 HTTP 亲和目录（`affinity_http.go`，支持 `--redis` 切换真实 Redis）与基线门禁校验（`baseline.go`、`baselines.json`）。
  - 入口命令：`just harness-load ...` 与 `just schedule-gate`（串联 `just model-regressions`、JetStream `>1,000 in-flight` / `256 Worker` 扩展性单测，以及 `cmd/harness-load -profile quick -mode all -lane mixed -check-baseline`）。
- **两档 Profile 与实测基线**（2026-12-17）：

| Profile / 模式 | 并发规模与服务时长 | 实测吞吐与利用率 | Short Resume Global P99 | Turn P99 / Turn@Cap | Recovery 完成 / Roll `repeat` / `racP99` |
| --- | --- | --- | --- | --- | --- |
| `quick / steady / mixed`（HTTP） | 4×64 槽，260 源（95% Resume），100ms/1.2s/2.5s，16s | `1601.38/s`，`80.55%`（`n=25,622`） | `3.06 ms`（Direct `17,321`） | `2.03 ms` / `29` | `445` / `0` / `-` |
| `quick / roll / mixed`（HTTP，Wave 步距 `4s > Drain+LongDur=3.5s`） | 同上，每 `4s` 依次优雅重启 1 个 Worker | `1526.56/s`，`77.13%`（`n=24,425`） | `94.32 ms`（Direct `14,762`） | `2.38 ms` / `289` | `417` / `0` / `28.20 ms`（`20` 次中断） |
| `quick / steady / mixed`（真实 Docker `redis:8`） | 同 `quick / steady` | `1599.06/s`，`80.34%`（`n=25,585`） | `3.16 ms`（Direct `17,300`） | `2.08 ms` / `16` | `445` / `0` / `-` |
| `full / steady / mixed` | 4×64 槽，520 源（95% Resume），250ms/5s/30s，60s | `726.58/s`，`89.69%`（`n=43,596`） | `400.52 ms`（Direct `11,042`） | `1.17 ms` / `4,390` | `150` / `0` / `-` |
| `full / roll / mixed` | 同上，每 `11s` 优雅重启 1 个 Worker | `715.12/s`，`88.58%`（`n=42,907`） | `757.14 ms`（Direct `16,793`） | `3.26 ms` / `4,887` | `108` / `0` / `37.94 ms`（`42` 次中断） |

- **门禁阈值（`cmd/harness-load/baselines.json`）**：强制检查 `over_slot_count == 0`、`over_resume_cap_count == 0`、`turn_at_cap >= 1`（`full >= 100`）、`turn_zero_windows == 0`、`resume_zero_windows == 0`、`turn_global_wait_p99 <= 50ms`、`short_global_wait_p99 <= 1000..1500ms`（拦截无仲裁时的 ~4,879 ms 队头阻塞退化）、`recovery_completed > 0`（防恢复饥饿）、以及滚动场景下 `resume_after_cancel_p99 <= 250ms` 与 `repeat_interruptions` 上限（`quick: 0`，`full: 12`）。

## 后续验收 TODO

以下版本为计划编号。勾选代表指定故障场景已取得可复核的通过报告。

- [x] V3.63 [JetStream 丢失多数派及恢复](#v363-jetstream-丢失多数派及恢复)
  - [x] 跟进多数派丢失时 Sweeper 超过 45 秒才回收的风险
- [x] V3.64 [JetStream 容量耗尽、发布拒绝与积压恢复](#v364-jetstream-容量耗尽发布拒绝与积压恢复)
- [x] V3.65 [PostgreSQL 主从切换与连接重建](#v365-postgresql-主从切换与连接重建)
- [ ] V3.66 [新旧版本 Worker 混合部署、升级与回滚](#v366-新旧版本-worker-混合部署升级与回滚)（开发阶段跳过：无已上线旧版 Worker）
- [x] V3.67 [API Server 宕机与多实例切换](#v367-api-server-宕机与多实例切换)
- [x] V3.68 [Worker OOM 与内存压力](#v368-worker-oom-与内存压力)
- [x] V3.69 [网络抖动、丢包、半开连接和间歇性故障](#v369-网络抖动丢包半开连接和间歇性故障)
- [ ] V3.70 多租户隔离与热点会话公平性
- [x] V3.71 [超长会话、多次压缩和跨 Worker 恢复](#v371-超长会话多次压缩和跨-worker-恢复)
- [x] V3.72 [真实 Sandbox 生命周期与工具副作用](#v372-真实-sandbox-生命周期与工具副作用)
- [x] V3.73 [真实模型供应商异常、重试与计费](#v373-真实模型供应商异常重试与计费)
- [x] V3.74 [持续并发负载下的随机组合故障](#v374-持续并发负载下的随机组合故障)
- [ ] V3.75 24～72 小时长稳
- [x] V3.76 [Release 验收，10000 个任务、100 并发、300 次有效故障](#v376-release-验收10000-任务100-并发300-次有效故障)
- [x] V3.77 [可靠性报告、上线风险评估与 CI 门禁方案](#v377-可靠性报告上线风险评估与-ci-门禁方案)

暂缓 V3.11、V3.54、V3.62 和 WAL 写入锁优化。V3.25 的通知丢失修复保留[独立评审](cloud-harness-webhook-delivery-proposal.md)。
