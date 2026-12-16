# Cloud Harness 可靠性基准

V1 覆盖文本回合进程恢复，V2 增加工具副作用、审批、中断竞争、缓存回迁和模型限流。两个档位独立运行。下文区分当前实现和后续验收目标。执行契约见 [Cloud Harness Worker](cloud-harness-worker.md) 和 [MCP Worker](cloud-harness-mcp-worker.md)。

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
    A --> Q[JetStream]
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

- 每次运行创建独立 Compose 项目、动态端口、数据库、Workspace、凭证和各 Worker 独占缓存目录。PG、Redis、NATS、MinIO 使用真实服务。[Tunnel Broker](../../../internal/tunnels/broker_nats.go) 创建命令流时固定要求三个副本，因此 [基准 Compose](../../../deploy/docker-compose/harness-bench.yaml) 使用三个 JetStream 节点。启动时检查回合流的副本数、32 个分片 Consumer 的 AckWait，记录 KV TTL。V1 不注入选主故障。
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

[Worker](../../../internal/harnessworker/worker.go) 每 5 秒先续 30 秒 PG 租约，再调用 InProgress。[回合队列](../../../internal/harnessworker/queue.go) 的 AckWait 为 15 秒，普通延迟重投为 2 秒。[分片](../../../internal/harnessworker/affinity.go) 共 32 个，成员心跳 2 秒、TTL 6 秒。三套时钟独立，以最后一次成功续租、投递进度和 KV 更新为准。分片归属不授予写权限。

```mermaid
sequenceDiagram
    participant A as Worker A
    participant C as Controller
    participant B as Worker B
    participant D as PostgreSQL
    A->>D: Claim epoch E
    C->>A: SIGSTOP
    C->>C: 确认成员过期、分片转移、真实重投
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
- **failback** 预热 A，B 接管推进多轮，再让 A 以相同身份和原缓存目录重新加入。确认目标分片和下一轮实际回到 A，核对历史摘要与水位线。重启只覆盖旧 L2，另用保留进程的暂停恢复覆盖旧 L1。未发生回迁记 miss。

## 5. 交付顺序和运行档位

| 阶段 | 必交范围 | 退出条件 |
|---|---|---|
| V1 进程恢复 | baseline、kill-before-publish（F01）、kill-after-publish（F02）、kill-in-model（F03～F05 分别命中）、kill-after-commit（F07）、stale-worker-during-handoff、stale-worker-after-lease | 每组覆盖单轮及同线程至少三轮排队，INV-01～09 全部满足，附真实重投、旧写拒绝、跨 Worker 上下文及无故障对照 |
| V2 工具和控制 | F06 发送侧、F08～F11、failback、模型限流与耗尽 | 加入 INV-10～12，分别验证取消先赢和完成先赢、幂等与非幂等工具、L1 与 L2 回迁 |
| V3 长任务与基础设施 | F12、F13、缓存损坏、KV 不可用、三节点 NATS 选主、PG 断连、扩缩容、滚动发布、长稳 | 各类故障单独报告，验证未注入会话、恢复后积压消退与资源趋势。PG 主从切换和真实 Sandbox 仅在对应拓扑具备时单独验收 |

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
| kv-unavailable | 临时降低本栈 Worker KV 流的消息大小上限，使心跳写入失败。等键过期并确认三台 Worker 各自接管全部 32 个分片，运行独立会话，恢复原配置并核对分片归属。未覆盖 KV 读中断 |
| nats-election | 请求三副本回合流的 Leader 主动退位，确认 Leader 改变及两副本追平。未覆盖主机断电或网络分区 |
| pg-disconnect | 在本栈 PostgreSQL 内终止当前数据库的其他客户端连接，要求至少一个后端确认终止，再核对独立会话和在途任务。单节点不覆盖主从切换 |
| scale、rolling | 以 KV 成员和各进程实际分片验证 3→4→3 和逐台同版本滚动重启。每次替换后都验证独立会话。跨版本兼容和真实 Sandbox 另行验收 |

长稳单独运行，默认每 10 秒启动一个单轮会话，持续 24 小时。间隔至少 1 秒，不得大于总时长。超过 72 小时、积压导致错过一个完整间隔或超过并发上限均失败。可指定短时长自检，报告注明目标时长，少于 24 小时无法作为长稳结论。固定速率测试使用基线会话，不重复注入 V3 窗口。重放单个会话不重建负载。

resources.jsonl 记录起止、故障用例完成时及长稳约每分钟的 Worker RSS 总和、缓存字节数、PG 客户端数、四条流的消息量和字节数。observations.jsonl 在探针事件上记录进程 goroutine 数。canaries.jsonl 和 arrivals.jsonl 分别记录独立会话和长稳会话结果。保留原始趋势供复核，未设泄漏判定阈值，也未直接测量 PG 池等待和发布拒绝次数。完整运行仍需通过末尾排空观察。

### 连续滚动重启

`run --profile rolling` 在同一套基础设施上串行执行，默认 10 轮。`--rounds` 只接受正整数，仅用于该档。每轮新建一个主会话，模型流部分输出后按 w1、w2、w3 顺序逐台发送 SIGTERM。数字种子固定任务计划，实际会话 UUID 和原持有者可能不同。每轮结束后保留现有进程、持久化数据和缓存。上一轮的新 PID 必须与下一轮对应的旧 PID 一致。

单轮验收也用于 V3 的 rolling 和定向 rolling。每台旧进程须正常退出，新进程须以不同 PID 就绪。KV 成员恢复为 3 且三个进程实际负责的分片分别与 32 个分片的预期归属一致后，执行一个独立会话，核对成功后才替换下一台。主会话仅在租约释放探针到达时放行，确认新进程以更高 epoch 领取同一回合，并在替换原持有者之前观察完成探针。每轮要求主任务恰好两次成功领取、接管方一次模型提交、终态及会话和线程两份公开历史正确。模型流会重新请求，不保证外部调用仅发生一次。单轮重放不还原前几轮积累。

report.json 的 replacements 保存三组旧新 PID、发信号、退出和分片收敛时间。Recovery stages 从本轮第一台停机开始，Shutdown stages 从持有者收到停机信号的发送时刻开始。分片收敛耗时包括旧进程退出、持有者交接与完成检查、新进程启动和成员检查。独立会话在收敛后运行，不度量替换期间持续请求的可用率。资源采样覆盖开始、逐轮和排空后，额外记录 Worker KV 流的消费者总数，可能包含短暂存在的查询消费者。四条队列排空后持续观察两个 AckWait。RSS、PG 连接和缓存作为趋势证据，短时测试不作泄漏定论。

### 滚动重启期间持续并发请求

仅 `run --profile rolling` 可选 `--rps`，省略时保留原有串行基准。指定 1–64 的整数后，在滚动前 20 秒、全部轮次和滚动后 20 秒连续按固定速率发起新会话。滚动期包含每台替换、收敛后检查和逐轮采样。每次替换从发出 SIGTERM 到观察到 3 个成员及正确分片归属之间，至少有一条负载输入必须在此期间首次提交且收到回执。全程必须观察到并发。低速率可能不足以覆盖每次替换。限制 64 个同时在途的负载会话，错过一个完整调度间隔或在途已满时记漏发，不用补发掩盖。漏发、请求失败、窗口证据不足均导致验收失败。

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
just harness-bench run --case graceful,graceful --strategy watch-first --seed 42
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

claim-committed 仅使用 production，单独编排。隔离构建中让真实 PostgreSQL 事务完成提交，在返回给 Worker 之前暂停并发送 SIGTERM，显式以取消错误模拟提交回执丢失。控制器要求旧进程携带已分配的 epoch 1，在原子释放成功后即时 Nak，第二次投递由其他进程在 epoch 2 领取并完成。该窗口没有模拟底层网络断连。普通滚动负载不启用这两个故障点，使用原始 PG 和驱动返回值。

### 优雅停机分段观测

定向 graceful 默认先注销 KV 再调用 watcher.Stop。watch-first 仅在基准构建中复现原先的顺序，两组使用相同的即时 Nak。控制器要求注销成功并核对退订与注销次序。模拟模型在收到释放事件时解除屏障，避免等待原进程退出。RecoveryMS 仍包含进程退出、补齐副本和验证，用 takeover_at 判断实际接管。

`just harness-bench run --case graceful --strategy release-timeout --seed 42` 仅用于定向受控停机。隔离构建在首次 Claim 成功后、执行前等待 SIGTERM。另一个 Yourbatis 事务通过 LockCurrentTurn 持有同一行锁，实际阻塞首次 ReleaseHarnessTurn，直到 5 秒期限到达再回滚阻塞事务。控制器要求相同 PID 和租约的 release-timeout 证据、确认释放、即时 Nak、跨进程更高 epoch 接管与最终核验。用 Shutdown stages 从信号起计，普通恢复表从确认释放起计。滚动负载不注入此阻塞。

graceful 和 rolling 另存 `deliveries.jsonl`。按 turn、sequence、delivery 和 pid 关联消息。fetch 是成功返回消息的拉取起点，received 是本地收到消息的时间。claim_start、claim_end、settle、task_read、release_start、release_end、nak 分别记录认领、结算和退回过程。无消息返回的拉取不写记录。Nak 记录调用结果，实际重投以更高投递序号的 received 为准。未观察到首次接收的样本不能据此归因。

包含 graceful 或 rolling 的测试计划会启用停机探针。各进程将时间写入隔离目录，控制器按原 PID、接管 PID 和会话分片归并至 report.json 的 phases.shutdown。Markdown 中 Shutdown stages 以发出 SIGTERM 为零点，精度为整毫秒。shard_start 表示为该分片创建轮询器之前的时刻，已持有分片时可能早于信号。pollers_done 表示等到全部轮询器结束的时刻，包括进入等待前花费的时间。主进程按收到退出通知的时刻记 exit。各事件可能并行，不可累加。

Watch result 区分正常返回、订阅已失效（watch_already_closed）、超时（watch_stop_timeout）与其他错误（watch_stop_failed）。NATS 客户端会在上下文取消时自动退订。显式 Stop 返回订阅已失效不能证明服务端消费者的删除时间。套件通过只表明交接、历史、排空和环境清理达到要求，须另看退订结果。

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
| failback-l1、failback-l2 | A 完成一轮，暂停或杀死 A，B 连续完成两轮，再恢复 A 或使用原目录重启 | 核对 KV 与实际分片归属、进程身份和四轮上下文，末次 LastLoad 必须来自 l1_memory 或 l2_jsonl，且 delta_sync 同时复用缓存并补读 PG |
| rate-limit、exhausted | 一次或持续返回 429 和 Retry-After | 一次重试后成功，或按默认预算耗尽，出现 session.error、retries_exhausted 且无成功回复 |
| F06 | 模拟器已发送文本与 stop_reason，暂缓 message_stop，杀持有者 | 不同进程在更高 epoch 重投接管，最终回复唯一。只证明发送侧窗口 |

F10 单独使用声明 `readOnlyHint: true` 的 MCP 工具 `lookup`，由生产调度器判定能否并行。F08、F09 继续使用有副作用的 `record`。控制器在 20 秒内等到两个不同操作的 HTTP 请求，确认二者都未取消后才允许 A 响应。B 必须保持连接直到原 Harness Worker 停止，Tool Worker 持续运行。两个请求可按任意顺序到达。串行调度、请求重复、过早断连、缺少证据或时序不符均失败。

`report.json` 的 F10 结果和 `faults.jsonl` 保存六个时间点。AEntered、BEntered 都必须早于 AReleased，之后严格按 AObserved、OwnerStopped、BReleased 排列。AObserved 表示控制器读到了 A 的公开结果。释放时间表示控制器完成放行信号的时刻。只读请求写入 `effects.jsonl` 供审计，标记为 `tool=lookup`、`applied=false`。

回迁每轮最多等待 70 秒领取，覆盖一次 15 秒 AckWait。若第一次观察到 Claim 时投递次数已大于一，report.json 的 FirstClaimRedelivered 单列受影响轮数，observations.jsonl 记录轮次和耗时。即使分片归属已经收敛，也可能等到重投。仅凭这个现象无法定位首次投递的接收者。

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

crash 仅使用生产策略。每轮依次运行 crash-single、crash-repeat、crash-pair 和 crash-all。触发点为独立探测会话已经领取回合且模拟模型已经返回首段文本。控制器按种子生成案例 ID，再由 ID 派生 100 至 2000 ms 的等待时间和同批退出的其他 Worker。当前持有者由实际投递决定。复测时保留 seed、rps、rounds 和 manifest，实际 PID 与分片归属可以变化。

- 单节点场景终止持有者。重复场景还会等接管者开始生成文本，再终止接管者。双节点和全节点场景在等待任何进程退出前向同批进程发完 SIGKILL。
- 控制器仅操作本轮启动且进程名和运行状态匹配的 Worker。逐个核对操作系统退出信号，等待失效成员从 KV 消失，再启动同名新进程并复核 PID、三节点成员和全部分片。KV 只用于观察路由恢复。实验不删除租约、不主动释放任务、不改写消息可见时间。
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
|partition-both|PG 与 NATS|旧 Worker 续租失败，KV 成员失效，其他进程重投时遇到有效租约，等待后以更高 epoch 领取。确认新持有者开始生成后才恢复旧进程连接。|
|partition-pg|PG|旧进程继续持有 NATS 分片，续租失败并在重投时出现 Claim 错误。恢复 PG 后，原进程必须等待剩余租约，使用更高 epoch 重新领取。|
|partition-nats|NATS|旧进程仍可续租。控制器必须在其他进程领取前通过 HarnessModelReleased 确认原回合已回到 pending，旧 epoch 及任务匹配，模型租约已失效。仅观察到 KV 离线或续租停止不能证明允许提前接管。|

每次新领取都要求同一回合、同一代码会话和递增的投递序号。对报告正剩余租期的冲突，按 V3.12 的时间下界检查提前接管。控制器在新持有者提交前等待三进程及分片收敛，然后通知原进程内的延迟写入探针以原租约依次调用 RenewHarnessTurn、RecordHarnessModelEvents 的 HarnessModelEnd 路径和 ReleaseHarnessTurn。仅明确匹配 ErrWorkerEpochMismatch 的结果计为拒绝，超时、网络错误、其他错误及成功均使验证失败。旧写者是隔离构建中主动发起的迟到操作，使用原进程、原数据库连接池及真实 DB 方法。正常业务执行仍按原有心跳失败逻辑取消。

逐回合核验两个成功 Claim、唯一新持有者提交、最终状态、会话与线程历史，以及全部队列的清空与两个 AckWait 的观察期。报告 partition 字段记录进程、epoch、网络断开与重连拒绝计数、切断和恢复时刻、接管及旧写入结果。该测试模拟连接被断开及重连失败，未覆盖静默丢包、非对称延迟、多机时钟偏差或外部工具副作用。

### V3.14 基础设施故障与任务恢复

运行 `just harness-bench run --profile infra --seed 42`。独立 Compose 栈使用三个 Harness Worker、三节点 JetStream、真实 PostgreSQL 和 Redis，以及可暂停的模拟模型。每个场景先等到原回合已领取、模型已输出部分内容且分片归属稳定，再注入故障。只允许默认生产时序和策略，三个场景按顺序执行。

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
