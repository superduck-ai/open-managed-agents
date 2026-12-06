# 托管沙箱回收

## 范围与配置

回收长期 idle 的 cloud Session 沙箱，不改变公开 Session、Code Session 的状态或 ID。
短期空闲继续使用原有 E2B pause 策略；running、requires_action 和启动中的沙箱不回收。
JetStream 中已经存在的未处理输入不阻止 idle 回收；回收期间或之后到达的新输入负责触发恢复。
自托管 Environment、单独终止或删除 Session 的清理策略不属于本功能。
Cloud Session 归档使用下述归档清理协议。

允许丢失沙箱本地工作目录、进程状态、临时文件和未上传的写缓存，不做 checkpoint。
数据库事件、transcript 和已经提交的 Filestore 文件继续保留。

```yaml
e2b:
  sandbox_timeout: 20s

sandbox_lifecycle:
  enabled: true
  dry_run: false
  idle_timeout: 15m
  idle_pause_enabled: true
  idle_pause_grace: 0s
  pool_enabled: true
  pool_max_idle_per_env: 2
  pool_idle_ttl: 30m
```

默认 `dry_run: false` 启用真实回收与主动 Pause。孤儿沙箱（`creating` 超龄，或父 Session、Work、CodeSession 已删除、归档、终止）和已进入 `stopping` 的目标不受 `dry_run` 或 `enabled: false` 阻塞。
`e2b.sandbox_timeout` 默认值为 `20s`。配置已移除 `brain_sandbox_prewarm`，默认 `idle_timeout` 从 `24h` 调整为 `15m`。
修改 YAML 后重启生效，多实例应使用一致配置。新消息所需的重建沿用 Environment Runner。
Worker 会把“是否允许新领取”作为显式条件传给事务；关闭或 dry-run 不再通过特殊时间值影响 SQL。

## 数据与回收协议

只保留下列新增字段，不新增独立的运行时状态机或消息 outbox：

| 表 | 字段 | 语义 |
| --- | --- | --- |
| code_sessions | idle_since | 连续 idle 起点；heartbeat 不刷新，重复 idle 保留，业务输入、非 idle 状态和凭证轮换清空 |
| code_sessions | port_last_access_at | 最近一次经端口网关的访问（见 `session-port-access.md`）；在 `idle_timeout` 内的 Session 不被领取回收，端口访问不清空 `idle_since` |
| environment_sandboxes | stop_reason | idle 回收使用 `idle_timeout`，Session 归档使用 `session_archived`，用于识别删除重试及已回收记录 |

复用已有的沙箱状态：

```mermaid
stateDiagram-v2
    creating --> running: 准备完成并登记租约
    creating --> stopping: 创建失败 / 超龄(>3m) / 会话移除
    running --> paused: 工具空闲防抖结束(显式 Pause) 或 租约到期
    paused --> running: 工具提交 / 端口访问按需唤醒
    running --> stopped: 可池化会话清洗并归还热池(stop_reason=pool_returned)
    running --> stopping: idle 到期 / Work 停止 / 会话终止归档删除
    paused --> stopping: idle 到期 / Work 停止 / 会话终止归档删除
    stopping --> stopping: Provider Kill 失败，River sweep 重试
    stopping --> stopped: Provider Kill 成功或 404，结算 stopping_ms
```

1. 扫描候选，仅作为提示，不授权删除。
2. 按 organization UUID、workspace UUID、sandbox UUID 定位不可变的沙箱记录。
3. 事务按 Session → Code Session → Work / Sandbox 锁定，复查 idle 时间、端口访问时间（`port_last_access_at` 为空或早于 cutoff）、cloud 类型、
   活跃且未归档的父 Session和 Work 状态，并排除存在 pending、dispatched、running 或 cancel_requested 工具调用的会话；不查询 JetStream backlog。
4. 条件领取成功后保留 `idle_since` 作为并发输入 fence，递增 worker epoch、撤销旧 lease 和 OAuth hash，
   沙箱改为 stopping。
5. 提交后执行 Provider DELETE，不在数据库事务中调用网络。
6. 删除成功或 404 后，在完成事务中标记 stopped。

回收逻辑直接依赖已有的 `E2BProvider`，不另定义删除接口。
Provider 直接调用 SDK 的 `e2b.Kill`，不再自行构造 API client 或 DELETE 请求；不调用 Connect，404 由 SDK 视为已删除。
`SandboxApiOpts.ApiUrl` 允许包级 Kill 直接使用 Provider 的 `e2b.api_url` 配置；配置为空时沿用 SDK 的环境变量及默认值。
API key、domain、超时仍按请求传参；配置的 access token 通过 SDK 的 Headers 传递，不写入进程环境。
Debug 模式仍执行同一个 DELETE，不会在数据库已推进到 stopped 时假装删除成功。
任务每次从数据库读取同一 sandbox UUID 对应的 Provider ID，不删除 replacement。
删除失败保持 stopping，River 重试；任务耗尽重试后，下一轮扫描仍可重新投递。
删除成功但落库前退出时，下次 DELETE 得到 404 并完成记录。关闭回收开关不遗弃已领取的删除。

## Session 归档清理

Cloud Session 的 archive 在同一个 Yourbatis 事务内归档 Session、终止对应 Code Session，
停止关联 Work，并将所有有 Provider ID 且未 stopped 的关联沙箱标记为
`stopping + session_archived`。事务失败时这些状态一起回滚；重复 archive 不重新打开已删除的沙箱。
归档保持 Session 历史、Transcript 和已持久化 Filestore 文件不变，不执行文件或对象清理。
沙箱本地临时文件和未上传缓存不保留。

archive 事务提交后，HTTP handler 清理 Worker 消费资源，并按 Session 和租户范围查询待删除沙箱。
每个服务实例最多启动 4 个即时删除 goroutine；名额使用非阻塞信号量获取，先取得名额再启动，
不创建等待名额的 goroutine。每个任务有独立的 30 秒超时，不随归档请求结束而取消。
任务在事务外执行 Provider DELETE，完成后将沙箱写为 stopped，并释放名额。
归档接口不等待 Provider DELETE；成功响应表示归档和持久化清理意图已提交，不保证沙箱已删除。
即时归档清理不受 `sandbox_lifecycle.enabled`、`dry_run` 或 idle 时间限制。

名额已满时不启动即时任务，直接投递去重的 `sandbox_reclaim`。即时删除失败时保持 stopping，
使用独立的 5 秒入队时限投递 River 重试，并记录结构化警告。删除超时不会取消重试入队。
投递失败、即时任务超时或进程退出不撤销归档，
每分钟 River sweep 仍从持久化清理意图补投。HTTP handler 对查询或投递失败记录错误，
但归档仍返回成功。重复 archive 可以再次尝试尚未删除的目标，已完成目标不重复删除。
并发归档与 River 重试可能同时删除同一固定 Provider ID；Provider DELETE 的幂等语义及 SDK
对 404 的成功处理使两者收敛。后台删除失败由 River 重试，任务耗尽后下一次 sweep 再次投递。
已停止的 Work 不阻碍发现待删除沙箱。完成后仅更新沙箱为 stopped，不调用消息恢复路径。

候选及删除目标按 Work 关联沙箱，Code Session 作为可选的最新 Worker 记录读取。因此 Worker
尚未创建或记录已删除时仍能清理。归档立即停止 queued/starting Work；已在 Provider 创建中的
Runner 后续写入沙箱状态时会重新检查归档标记，将迟到的 Provider ID 持久化为待删除状态，
不能把归档沙箱重新标记为 running，也不能用 Runner 的失败清理覆盖后台删除重试状态。
已完成归档清理的沙箱拒绝后续状态覆盖。自托管 Environment 不进入该归档清理协议。

```mermaid
sequenceDiagram
    participant API as Session archive
    participant DB as PostgreSQL
    participant River
    participant Provider
    API->>DB: 事务归档、终止 Worker、停止 Work、标记沙箱 stopping
    DB-->>API: 提交成功
    alt 即时删除名额可用
        API->>Provider: goroutine DELETE 固定 Provider ID（30s 超时）
    else 名额已满
        API->>River: 投递 sandbox_reclaim
    end
    API-->>API: 返回归档成功响应，不等待删除
    alt 删除成功或 404
        Provider-->>DB: 删除路径将沙箱写为 stopped
    else 删除失败或进程退出
        River->>DB: 从 stopping 意图恢复并补投
        River->>Provider: 重试 DELETE
        River->>DB: 删除成功后写入 stopped
    end
```

升级前已经归档的 Session 不会自动补写 `session_archived`；再次调用 archive 可补记清理意图。
单个 Thread 归档不触发整个 Session 的沙箱删除。Agent 归档也不等同于 Session 归档；
只调用 Agent archive 的测试清理不会触发这条删除路径。

## 与现有消息流程衔接

接受可转发 public 输入的 Session 事务会清空 `idle_since`，随后在 Code Session 行锁内直接发布到
JetStream。这样输入若先于回收领取提交，候选会失效；直接发布与 Code Session termination 也不会
跨越行锁。回收不读取 JetStream pending，也不把 Redis 当作恢复依据。

回收后 Work 保持 active，沙箱为 stopped。没有新输入时不重排、不重建。

- 删除期间收到输入：Session 事件先清空 `idle_since`，再直接进入 JetStream。删除完成后通过既有
  `ScheduleRecoveryForCodeSession` 原子地重排 Work。
- 删除完成后收到输入：正常消息入口找不到 running 沙箱时调用同一恢复方法。空 Provider ID 只允许
  匹配 `stopped + idle_timeout` 且 `idle_since IS NULL` 的沙箱，不能恢复任意缺失目标。
- 恢复沿用现有路径：旧沙箱记录标为 failed，Work 改为 queued，Runner 复用 Code Session 并创建新沙箱。
- 启动失败清理必须按该次启动的 `worker_epoch` 原子终止 Code Session。恢复已轮转 epoch 时，旧启动清理不修改状态、凭据或 Worker 事件队列；只有匹配 epoch 的活动实例实际被终止后才清理队列。若清理先完成，恢复不能重新激活已终止的 Code Session。
  `stop_reason=idle_timeout` 保留原回收原因。旧记录被退役后不能再次重排新 Work。
- 对仍为 running 的沙箱，正常消息入口的 SetTimeout、worker lease 恢复和 Provider not-found 处理保持不变。

正常回收本身不会调用 Provider 唤醒。`idle_since IS NULL` 表示领取后发生过新输入，是重建所需的
竞态信号；已归档或终止的 Session 不重排。

## 迁移

已应用的 `00057_sandbox_lifecycle.sql` 保持不变；`00058_simplify_sandbox_reclamation.sql`
删除试验版的 runtime_state、runtime_wake_requested、runtime_pending 及专属索引，并重建 idle 索引。
存量 idle 起点仍由 00057 从迁移时间开始观察，不使用旧 updated_at 回推。
升级前停止旧版本进程，再迁移并启动新版本；旧版本不能与删除字段后的 schema 混用。
回滚 00058 只能恢复字段默认值，不能还原已删除的 wake 标志。

## River 与模块边界

`internal/riverjobs` 负责共享 River client、官方 migrator 和连接池复用。资源 worker 仍由 deployments、
environments 注册；启动组装一次性注册全部 worker 和队列。Deployment 使用持久化调度，详见
[Scheduled Deployment 执行](./deployments-api-contract.md#scheduled-deployment-执行)。

当前使用 `superduck-ai/river v0.46.0-oma-v0.0.1` fork 的 DurablePeriodicJob：

- 固定 schedule ID / kind 为 `sandbox_lifecycle_sweep`，UTC 五字段 cron `* * * * *`。
- 配置一致时启动不重新 upsert，保留数据库 next_run_at；River migrator 管理 river_periodic_job。
- 一个 sweep 按 UUID 游标分批读取，每批 100 条，避免 OFFSET 漂移和固定第一页阻塞后续记录。
- 仅注册 `sandbox_lifecycle_sweep` 和 `sandbox_reclaim`，使用 sandbox_lifecycle 队列，当前并发 4。
- 任务参数只携带稳定 UUID 和租户 scope，不持久化 token、路径、消息 body 或 Provider 返回内容。
- 同参数的未完成任务去重，completed 不参与去重，避免一次 no-op 阻止后续 idle 周期。
- Worker 每次执行重新读取策略和业务状态；周期调度、任务重试都不代表业务只会执行一次。

若此前运行过带后台唤醒的试验版本，升级前停止旧 worker，并通过 River 管理接口取消遗留的
`sandbox_wake` 未完成任务；当前版本不保留该 kind 的兼容 worker。

应用 SQL 全部经 Yourbatis Mapper。River 内部表由 River API 管理，应用不直接执行其 SQL，不创建额外连接池。
River client 使用 `riverdatabasesql.NewWithPgxListener(database.SQLDB(), database.ListenerPool())`，
启用 PostgreSQL LISTEN/NOTIFY，同时保留 River 默认轮询兜底；migrator 不需要监听，继续使用普通 SQL driver。
SQL 和事务仍经现有 `database/sql` 包装层，监听复用同一个 pgxpool 获取连接。River 会 hijack 一条专用监听连接，
它不再计入池的 MaxConns，因此每个运行实例通常比池上限额外占用一条连接。必须先停止 River，再关闭 DB；
仅关闭连接池不会关闭被 hijack 的连接。部署若使用 PgBouncer，当前共享数据库地址必须支持 session pooling
或直连 PostgreSQL，不能使用 transaction pooling 承载 LISTEN。
正常回收输出结构化 Info 日志，dry-run 输出候选；候选在锁定后失效、目标已消失或完成状态已由其他任务推进时输出 Debug 日志。
失败交给 River 重试记录，不输出消息或凭据。

## 验收

- 不安全候选、错误租户和领取前刚到达的新输入拒绝领取；已有 JetStream pending 不阻止回收。
- 领取后旧 worker 不能续租；Provider 删除失败保留 stopping；完成后重复执行不再删除。
- 删除期间的新输入不会连接旧沙箱，完成后只启动一次 replacement，保留 Code Session 身份。
- 没有输入时不会重排，stopping 或其他原因停止的沙箱不能被空 Provider ID 的恢复调用重排。
- dry-run 不删除；heartbeat 和重复 idle 上报不延长 idle_since。

真实 PostgreSQL 用例位于 `tests/sandbox_lifecycle_test.go`；Mapper 测试检查 SQL 和参数绑定。
`internal/runtime/e2bruntime/lifecycle_test.go` 验证 SDK 显式 API URL、鉴权透传、Debug 模式直接 DELETE、删除失败与 404 幂等。
回收与 River 集成测试也使用真实 `E2BProvider`，通过本地 HTTP 服务模拟 E2B 删除响应。
`tests/sandbox_lifecycle_river_test.go` 验证 durable schedule 的 sweep → reclaim 投递、LISTEN 连接及
重复启动不重置 next_run_at。每轮等待三个候选沙箱全部回收，测试队列轮询设为一小时，并用独立 sweep 队列避免同队列通知限流干扰。
验证初始化不重置调度后，移除本次登记的生产 cron，仅由专用的一次性调度驱动测试，避免跨整分钟时生产 sweep 与 reclaim 同队列的通知限流影响断言。生产仍保留默认轮询兜底。

sweep 对每页至多 100 个候选过滤策略后，通过 River `InsertMany` 在同一事务中入队，再统一通知消费者。逐条提交可能让消费者提前取完前几条，后续通知在限流窗口内被抑制，留下任务等待兜底轮询。批量提交保证本页任务在通知生效前全部可见，保留按 sandbox 参数和活跃状态去重的规则；空页或全部被策略过滤时不入队。
投递超时时记录目标 Session、Worker、Work、Sandbox 的状态及对应 reclaim job 状态，供定位失败使用；诊断不改变调度行为或验收期限。
原有 `tests/session_sandbox_recovery_test.go` 验证消息触发的 lease 恢复及缺失沙箱重建没有回归。

本地运行 `just test`、`just lint`、`just dead-code`、`just duplicates`、`just complexity`。
集成测试使用 `CONFIG_FILE` 指向隔离数据库配置，不修改开发数据库。

归档用例位于 `tests/session_archive_sandbox_test.go`，覆盖清理意图写入失败的事务回滚、跨 workspace
拒绝、自托管排除、Provider 删除失败和 404 重试、重复归档/删除、历史保留、禁止重建、
无 Worker 和归档后 Provider allocation 完成。`tests/sandbox_lifecycle_river_test.go` 同时验证 idle
和关闭 idle 回收/dry-run 下归档沙箱的真实 River 调度。Provider DELETE 使用本地 HTTP fixture，
不代表真实云端计费或资源释放验收。

归档即时删除测试使用生产 HTTP handler，阻塞 Provider 响应后确认归档仍返回成功；
四个任务占满名额时，第五次归档不启动即时删除并保存 River 任务。
解除阻塞后，即使原归档请求已经结束，即时删除仍将沙箱写为 stopped。
失败路径验证归档成功、stopping 状态保留、重试任务持久化及再次归档通过 Provider 404 完成删除。
并发测试强制即时删除与后台回收同时到达 Provider，以 204/404 返回检查双方收敛为 stopped。

## Sandbox 准备阶段的租约

Provider 的存活 TTL、Work 的 heartbeat 和 Code Session 的 Worker lease 是独立租约。准备包、文件系统与 Manager 时 Sandbox 仍为 `creating`，不能依赖仅选择 `running` Sandbox 的 Worker heartbeat 来保活；prewarm 也可能早于 Worker 启动。

Runner 成功创建 Provider Sandbox 后，立即保存 Provider ID，并为本次 Sandbox UUID 启动准备期租约。租约开始时同步做一次状态检查，成功后才执行准备 I/O；Provider 创建时已设置完整 TTL，因此这次检查只在距 Sandbox 记录创建已超过 TTL 三分之一时才调用 `SetTimeout`。后续间隔为原 Provider TTL 的三分之一，每次仍续原 TTL，不延长包准备、MCP readiness 或公开按需准备的 timeout。每次续租重新检查同一 Work、未终止/归档/删除的 Session、当前 pending Sandbox UUID 和 Provider ID，以及 `creating`/`running` 状态。网络调用在数据库事务外执行，保留已有多租户与 UUID 查询边界。

租约只归当前创建调用持有，不由扫描器或其他 Worker 为所有 `creating` 记录保活。完成准备后停止并等待 goroutine 退出，运行态续租仍由既有 Worker 策略负责；idle/requires_action 的保活策略不变。同步准备 I/O（包括包准备、文件写入和 readiness）使用有准备 deadline 的上下文。rclone 与 Manager 后台启动使用从调用方父上下文派生的独立运行上下文，在整个准备阶段通过取消回调关联准备上下文；准备失败、续租错误、owner 失效或 deadline 到期会终止尚在启动以及已提交的后台命令，并保留既有 Sandbox 失败清理。只有全部准备与 runtime metadata 发布成功后才解除该关联，随后停止准备续租不取消已启动命令，准备 deadline 也不再作用于它们。父上下文取消始终有效，不使用 `WithoutCancel` 脱离调用方生命周期。交接前已观察到准备取消时拒绝交接；失败退出取消运行上下文，成功退出保留到父上下文结束。 已发布的非恢复 Managed Code Session 在交接失败时先使用独立有界清理上下文终止，再执行一次 Sandbox/Work 失败清理；恢复启动保留原 Code Session 和 durable queue，仅清理本次 Sandbox 并沿用可恢复重排策略。请求取消、续租错误、owner 状态失效或 attempt 被替换会取消准备上下文。单次续租时限不超过一个续租周期，不重试至 Provider TTL 被静默耗尽。

准备 owner 还受 Sandbox 创建起既有三分钟 pending 年龄上限约束；按需入口已有的150秒上限更短时继续优先。进程退出会失去本地租约，Provider TTL 自然停止保活；以后请求发现超龄 pending attempt 时，通过既有失败清理/可恢复 Work 重排路径退役旧 attempt，而不是无限等待。取消后的失败落库使用独立有界清理上下文，不能因请求已经取消而遗留 `creating`；旧 attempt 的清理先对旧记录单独持久化 failed、原因与停止时间，再清理其独立 Provider；不能停止或重排已被新 attempt 接管的 Work，也不能删除 replacement 的 Provider ID。若两条记录共享 Provider ID，只退役旧记录，不删除该 Provider。旧记录落库失败时记录错误并停止本次清理，不先 Kill 制造仍为 creating 的孤儿记录。

```mermaid
flowchart LR
    C[Provider 创建成功] --> I[立即登记 Provider ID]
    I --> L[Runner 首次状态检查（超过 1/3 TTL 时续租）]
    L --> P[包 / 文件系统 / Manager 准备]
    P --> R[就绪并停止准备租约]
    R --> W[既有 Worker 运行态续租]
    L -->|失败| F[有界失败清理]
    P -->|取消 / owner 失效 / 超龄| F
```

replacement 回归明确构造旧行仍为 creating 的场景，不先将其标为 failed，并分别检查不同和共享 Provider ID。回归用隔离 PostgreSQL schema 驱动真实 Runner 准备路径，验证短 TTL 下超过 TTL 的准备过程实际续期；虚拟时间测试原30秒 TTL 下准备75秒、续租错误、取消、截止与 handoff。普通回归使用对 context 敏感的 Provider 覆盖 rclone 真实文件系统启动链和 Manager 后台启动合同：成功交接后停止续租并跨越准备 deadline 不终止后台命令，父取消仍终止；准备过程中父取消、续租失败和 deadline 到期打断阻塞启动；后续准备失败及已取消 owner 拒绝交接并终止已启动命令。CI Docker Provider 保留原 `CommandContext` 行为，不通过修改 fixture 隐藏失败。终止、归档、替换、取消清理和超龄 attempt 退役单独检查。受控准备测试不证明真实包源、pandas 安装或 import 成功，后者仍由新 SHA 的独立黑盒验收。


## 工具调用衔接

Manager 首次领取登记 tool_call_ready_at，Runner 据此完成准备。沙箱进入 stopping、stopped 或 failed 时，数据库触发器在同一事务把执行中的工具调用写为 lost。已保存结果的 finalizing 继续执行后处理。状态和租约规则见 [沙箱工具调用领取](sandbox-tool-call-claim.md)。

工具调用提交触发的按需准备由提交入口在进程内按 Code Session 合并，传给 Runner 的父 context 脱离单个 HTTP 请求的取消，但保留 Runner 的 150 秒准备上限、续租失败、owner 失效与 deadline 取消。上文“父上下文取消始终有效”中的父上下文在该入口指这次合并后的准备调用，而非某次提交请求；否则准备耗时超过 DSH 35 秒请求超时时，每次重试都会取消并清理上一次准备，沙箱永远无法就绪。回归 `TestEnsureSessionSandboxSurvivesCallerCancellation` 验证调用方取消后准备继续、重试加入同一次准备。

## 工具驱动租约、主动 Pause 与多租户热池复用

Brain 模式移除心跳续租与启动前预热。系统改为按工具调用按需唤醒沙箱，在工具结束后主动 Pause，并通过五元组租户热池在多个 Session 间复用底层沙箱。

### 1. 工具驱动租约与主动休眠

- `POST /v1/code/sessions/{id}/worker/heartbeat` 对 `worker_transport=claim` 的 Brain 会话跳过 `SetTimeout`，模型思考与生成期间不再续租沙箱。
- 工具提交前调用 `EnsureSessionSandbox`（在调用方上下文取消后通过 5 秒宽限 + `scheduleSandboxQuiesceIfIdle` 防止孤儿沙箱）。`createEnvironmentSandboxWithResult` 在 Brain 模式下先于获取物理容器预构建 `rclone-filestore` 配置、通过单语句 `FindCredentialForSandboxIssue` 签发 `SandboxIngressToken` 构建 `managerLaunch` 并预先订阅本地与 NATS `oma.sbx.<sandbox_uuid>.ready` 通道完成 `Flush`（零容器接触、不计入 `preparing_ms`）；池领取路径 `AcquirePooledSandbox` 通过单语句原子 CTE `SandboxPoolMapper.AcquireIdle` 一步完成 `idle_paused` 领取、绑定与拿锁后 `clock_timestamp()` 重置 `preparing` 计时；对 8 秒内刚热释放的池条目跳过 `tryAcquire` 中的串行 `SetTimeout`，将其并入 `run.parallel` 作为 `lease_extend` 阶段与 `manager_start`、`filestore` 全并行（Brain 模式下已有活跃 `existingLaunch` 时，`environment_work.metadata.provider_sandbox_id` 直接并入 `MarkRunningAtomic` 的 `updated_work` CTE 原子同步，跳过独立 `work_metadata` 写事务与冗余 `HeartbeatEnvironmentWork`；并通过 `E2BProvider.connects` `singleflight` 合并为单次 `POST /connect`）。
- 在 `manager_start` 阶段对无 Git 仓库资源的 Brain 会话注入 `SKIP_GIT_CONFIG=true`，使用预构建的 `managerLaunch` 与预订阅 `readySub`，通过 `WriteFile` 写入 `/tmp/oma-em-<code_session_id>.json` 并以 `chmod 0600 && exec 3<payload && rm -f payload && exec environment-manager ... <&3 3<&-` 单次 `StartBackgroundCommand` 启动后等待推送唤醒：`POST /v1/code/sandbox/tool-calls/claims` 统一通过纯只读 `AuthenticateClaim` 鉴权（零写锁零 WAL），在 `creating` 状态下先完成 NATS 订阅后调用 `NotifySandboxToolCallReadyLocalFirst` 优先唤醒本 Pod Runner，跨 Pod 推送 NATS 并以 100ms 延迟异步 `TouchSandboxToolCallReady` 兜底（无 NATS 且本地未命中时直接调用 `TouchSandboxToolCallReady`），并跳过首轮注定空的 `ClaimSandboxToolCalls` 事务（200ms 兜底防微小窗口竞态）。`run.parallel` 完成后通过单语句原子 CTE `MarkRunningAtomic`（`FOR NO KEY UPDATE OF work` 按 `work -> sandbox` 锁序互斥归档/删除）一步从 `preparing` 切入 `tool_executing`，直接返回就绪沙箱与租约起点。
- `ensureSessionSandbox` 与 `extendSandboxForToolCall` 优先检查持久化在 PostgreSQL 中的 `lease_expires_at`（剩余租期大于 `2/3 * sandbox_timeout` 即视为新鲜）再回退本地节流缓存，消除多副本跨 Pod 冗余 `SetTimeout`；`extendSandboxForToolCall` 使用有界 5 秒 `WithoutCancel` 上下文。工具终态到达后通过 `scheduleSandboxQuiesceIfIdle` 直接异步执行 `QuiesceSessionSandbox`，由 `EnvironmentSandboxMapper.TransitionIdleSandboxAtomic` 在单条原子 SQL 内复查 `port_serving` 与活跃工具数。
- 迁移 `00176_session_events_model_request_end_idx.sql` 与 `00180_sandbox_tool_calls_active_session_idx.sql` 分别覆盖 `span.model_request_end` 计费回填与活跃工具调用检查，避免大表全表扫描。
- 工具结果、取消或内存定稿到达终态后执行 `QuiesceSessionSandbox`，解析沙箱五元组（本地 `poolKeys` 未命中时按 `pool_entry_uuid` 回查 `SandboxPoolMapper.FindByUUID` 并回填）并按统一双态收敛：
  - **高并发/多会话热归池（单轨温池释放）**：当 `SandboxPoolCoordinator.HasWaiters` 命中本 Pod 等待者，或 `CountPendingCreatingSandboxesForKey`（200ms 正结果缓存、不对 0 负缓存）检测到同五元组存在 `creating` 排队沙箱或同环境存在超过 1 个活跃会话时，直接调用 `ReleaseSandboxToPool`：
    1. `BeginSandboxPoolReturn` 调用 `TransitionIdleSandboxAtomic` 按 `CodeSession FOR NO KEY UPDATE -> Sandbox FOR UPDATE` 锁序复查活跃工具为 0 并切入 `state='stopping'`、`stop_reason='pool_returning'`，阻断其他副本派发；
    2. 必要时补发 `SetTimeout` 唤醒/续租后运行 `set -eu` 隔离清洗脚本（按 `/proc/$pid/exe` 终止 `environment-manager` 与杂散用户进程、对可写 FUSE 挂载执行 `sync -f` 后同步 `umount`/`fusermount3 -u`/`fusermount -u` 并校验零残留、终止 `rclone-filestore`、在内核只读 bind-mount 保护下清理 `/home/user`、`/tmp`、`/var/tmp`、`/dev/shm`、`/root/.claude/*`、并比对 `/run/oma-pool-baseline.sha256` 基线指纹；任一步失败即销毁容器）；
    3. 按需补发 `min(sandbox_timeout, 10s)` 温池短租约（避免 2GB 快照读写抖动，超时无人领用由 Provider 自动休眠），通过单语句原子 CTE `RetractAndReleaseSandboxToPool`（`RetractAndReleaseBySandbox`）在 1 次 DB 往返内原子结算阶段耗时、推进至 `stopped`（`pool_returned`，旧 Filestore Token 立即失效）并将池条目放回 `idle_paused`；
    4. 通过 `notifyPoolReturned` 唤醒本地及跨 Pod NATS `oma.pool.returned` 等待者，若空闲条目超过上限同步淘汰最旧条目。
  - **单会话原地 Pause**：无并发等待者且同环境无多活跃会话时，通过 `TryPauseSandboxIfIdle`（复用 `TransitionIdleSandboxAtomic`）原子切入 `paused`，通过 NATS 广播 `oma.sbx.<sandbox_uuid>.paused` 立即优雅中止在途长轮询，再调用 `provider.Pause`（失败按 `500ms`/`1500ms` 重试，连续失败则销毁并标 `pause_failed`）。Pause 期间若被同会话新工具唤醒则补发 `SetTimeout`，保留同会话多轮工具间的本地文件与上下文连续性；长空闲达 `idle_timeout` 后由 `SandboxLifecycle` 直接回收销毁。
  - 若原会话在旧沙箱处于 `pool_returning` 归还窗口内收到新一轮工具调用，`ensureSessionSandbox` 在 `waitForProvisionedSandbox` 中短暂等待结算完成（100ms 步长，最长 15s）后自动重试分配新沙箱。
- 无额外包安装需求的 Managed Agent 启动路径使用 `runnerRun.parallel` 并行执行准备阶段：冷启并行执行 `packages`、`manager_install`（完成后并行 `writePoolBaselineCommand` 与 `manager_start`）与 `filestore`；热池复用（`reusedFromPool == true`）跳过 `packages`、`manager_install`、`outputs_alias` 与冗余状态更新，仅并行 `lease_extend`（8s 内新鲜归池）、`manager_start` 与 `filestore`。`startRcloneFilestore` 创建 `0700` 的 `/tmp/rclone-mounts` 目录、设置 `RCLONE_VFS_WRITE_BACK=200ms`（避免内置 `Write` 工具 `.tmp -> close -> rename` 原子写与 `0s` 抢跑上传竞态）并以 `--rc --rc-addr unix:///tmp/rclone-mounts/rc.sock --rc-no-auth` 启动本地 RC，通过单次 `rcloneWaitAndCleanupCommand`（55ms 初等 + 5ms/10ms 退避）就地删配置后方切入 `running`；Brain 模式下启动 `environment-manager` 时导出 `RCLONE_RC_SOCKET=/tmp/rclone-mounts/rc.sock`，由 `environment-manager` 在可能写入可写 FUSE 挂载目录（`/mnt/session/outputs`、`/mnt/user-data/outputs`、`/mnt/memory`）或黑盒 `bash` 工具结束、上报 `PUT /tool_calls/{id}/result` 之前通过本地 UDS 主动触发非 `.tmp.` 队列项立即上传并等待写回清零（跳过只读与非挂盘写入工具），确保工具终态触发 `0ms` 原地 Pause 或热池归还时后端数据 100% 落盘且零空转损耗。
- `E2BProvider` 缓存活跃 `*e2b.Sandbox` 句柄（TTL 取 `min(max(timeout-2s, timeout/2, 1s), 28s)`），通过 `singleflight` 合并并发 `POST /connect`，由统一泛型 `withSandboxHandle` 在陈旧句柄失败时驱逐并重连重试一次。

### 2. 五元组多租户热池与防雪崩调度

迁移 `00174_sandbox_lifecycle_attribution_and_pool.sql` 新增 `environment_sandbox_pool` 表，按五元组隔离复用边界：

`(organization_uuid, workspace_uuid, environment_uuid, template, network_policy_hash)`

- `network_policy_hash` 对解析后的 `AllowInternetAccess` 与排序去重后的 `AllowOut`、`DenyOut` 计算 SHA-256；若环境存在自定义包清单（`buildPackageManifest`），则将包清单一并纳入哈希，确保网络策略或依赖包不同的环境不共享实例。归池清洗先终止 `environment-manager` 与杂散进程，再顺序卸载全部 `fuse.rclone*` 并终止 `rclone`，最后卸载 `/mnt/memory` 只读 bind mount 并清理 `/mnt/memory`、`/mnt/session`、`/root/.claude/skills`、`/workspace` 与 `/root` 残留（复用时每次仍重建 `/mnt/session/outputs` 软链）。
- 领取顺序与防雪崩调度（Single-Poller Queue）：
  1. 同 `poolKey` 在进程内同一时刻仅允许 1 个 Leader 协程访问 PostgreSQL，其余等待协程在持锁期间注册内存 channel（无丢失唤醒间隙），静默休眠等待本地或跨 Pod NATS `oma.pool.returned` 唤醒；
  2. Leader 先调用 `AcquirePooledSandbox`（`FOR UPDATE SKIP LOCKED`）原子领用 `idle_paused` 实例；
  3. 若当前活跃池数（`creating + dbLive`）低于上限 `poolActiveCap()`（显式配置 `pool_max_active_per_env > 0` 时严格封顶，否则为 `max(pool_max_idle_per_env*5, 10)`）且不在 2s 冷启失败退避期内，允许最多 `pool_max_concurrent_creates`（`<=0` 时默认 2）路并发冷启，并在 `provider.Create` 前调用 `MarkSandboxPreparingStarted` 重置 `phase_started_at`；
  4. 达到活跃上限时尝试 `stealPausedSandboxForPool`：通过 `ClaimPausedSandboxForPoolSteal` 抢占已稳定进入 `paused` 至少 4 秒且无 `git_repository`、无活跃工具调用（带完整租户 scope）的同五元组沙箱，复用同一条 `sanitizeAndReleaseSandbox` 完整清洗并释放回池后立即 `AcquirePooledSandbox` 接管；
  5. 若均未命中，Leader 在同一把锁下写入 `pollCooldown`（`250ms -> 1500ms`）并注册等待者，休眠直至归还信号到达。
- 高并发数据库查询热路径优化：索引迁移 `00175`/`00176`/`00177`/`00179`/`00180` 全部使用 `-- +goose NO TRANSACTION` 与 `CREATE INDEX CONCURRENTLY IF NOT EXISTS`，避免锁表阻塞线上写入；`00178` 使用 `plpgsql STABLE` 计划缓存与短路优化 `oma_session_activity_metrics`；非统计读路径使用 `GetSessionCore` 跳过活动投影；`EnvironmentKeyMapper.FindAndTouchByHash` 对 `last_used_at` 做 60s 节流消除并发排他锁争用；`GET /worker/internal-events` 在游标已追平时零扫描短路；`workerevents.JetStreamBroker` 使用内存 JetStream consumer 与并发信号量，仅对不可变配置冲突回退复用存量 consumer，并在实时 `Info(ctx)` 确认 `NumPending == 0 && NumAckPending == 0 && NumWaiting == 0` 时才清理空闲 consumer；`GET /worker/events/stream` 在订阅 broker 前先校验数据库 `worker_epoch`；`codesessions.Service` 通过 4 并发 `brainClaimSem` 限制 `BrainWorkSignal` 惊群；默认 `pgxpool.MaxConns` 为 28。
- `SandboxLifecycle` 每分钟 sweep 通过 `reclaimPooledSandboxes` 统一执行三项闭环：`ReconcileExpiredRunningSandboxes`、`ClaimOrphanedLeasedPooledSandboxes`、`ClaimExpiredPooledSandboxes`（按 `pool_idle_ttl` 清理）及 `ListDrainingPooledSandboxes` 销毁。

```mermaid
sequenceDiagram
    participant Tool as Tool Call Submit/Result
    participant Runner as Environment Runner
    participant Pool as PG Sandbox Pool (5-tuple)
    participant E2B as E2B Provider (Handle Cache)
    Tool->>Runner: EnsureSessionSandbox
    alt 同 Session 原地 paused 命中
        Runner->>E2B: SetTimeout(20s) 热唤醒（保留 /home/user）
    else 新 Session 或热池领用
        Runner->>Pool: Single-Poller -> AcquirePooledSandbox (SKIP LOCKED)
        alt 热池命中
            Pool-->>Runner: idle_paused provider_sandbox_id
            Runner->>E2B: 8s 内并行 lease_extend + manager_start + filestore
        else 低于 activeCap 且获创建权
            Runner->>E2B: Create + RegisterLeasedPoolSandbox + 写基线指纹
        else 满载且存在可偷取 paused 沙箱
            Runner->>Pool: ClaimPausedSandboxForPoolSteal -> sanitizeAndRelease -> Acquire
        end
    end
    Tool->>E2B: 执行工具 (按租约新鲜度节流续租)
    Tool->>Runner: 最后工具终态 -> QuiesceSessionSandbox
    alt 存在本地/跨 Pod 等待者或同环境多活跃会话
        Runner->>Pool: BeginSandboxPoolReturn -> 严格清洗 -> RetractAndReleaseSandboxToPool
        Runner-->>Pool: NATS oma.pool.returned 唤醒接班
    else 单会话空闲
        Runner->>Pool: TryPauseSandboxIfIdle (原子复查活跃工具==0)
        Runner->>E2B: 广播 paused + 原地 Pause(provider_sandbox_id)
    end
```

### 3. 逐毫秒存活时间归因

`00174_sandbox_lifecycle_attribution_and_pool.sql` 在 `environment_sandboxes` 扩展 6 个互斥的毫秒累加字段与租约跟踪字段：

`preparing_ms`、`tool_executing_ms`、`port_serving_ms`、`idle_running_ms`、`paused_ms`、`stopping_ms`，以及 `phase_state`、`phase_started_at`、`lease_expires_at`、`provider_lease_count`。

- 所有状态迁移都在同一数据库事务内结算上一阶段耗时，涵盖 `DB.TransitionSandboxPhase`、`MarkEnvironmentSandboxRunningWithPhase`、`UpdateEnvironmentSandboxState`、`BeginRemovalStop`、`BeginCodeSessionTerminationStop`、`BeginSandboxReclamation`、`CompleteSandboxReclamation`、`BeginSandboxPoolReturn`、`TryPauseSandboxIfIdle`、`RetractAndReleaseSandboxToPool`、`ReconcileExpiredRunningSandboxes` 与 `ScheduleRecoveryForCodeSession`。总和满足 `Σ phase_ms == stopped_at - created_at`；若 `idle_running` 跨越 `lease_expires_at`，事务按租约到期时间切分 `idle_running_ms` 与 `paused_ms`。
- `SandboxAttribution.EffectiveUtilization()` 计算 `(tool_executing_ms + port_serving_ms) / (preparing_ms + tool_executing_ms + port_serving_ms + idle_running_ms + stopping_ms)`。组装层通过 `DB.SetSandboxPhaseObserver` 绑定 `environments.RecordSandboxAttributionDelta`，每次事务提交产生的 `SandboxPhaseDelta` 自动上报 OTel 计数器 `oma.sandbox.lifetime.ms`（按 `oma.sandbox.phase` 分维），使 OTel 与 DB 账本保持一致。

### 4. 孤儿沙箱与过度续租不变量

- `EnvironmentSandboxMapper.UpdateState` 与 `MarkRunningAtomic` 同时检查 `sessions.deleted_at IS NOT NULL` 与 `sessions.archived_at IS NOT NULL`，阻止已删除或已归档会话的创建中沙箱被写为 `running`。
- `handler.go` 的 `killSandboxForWork` 及 `runner.go` 的 `failCreatedSandbox`、`stopCreatedSandbox` 先持久化 `stopping`、`stop_reason` 与池 `draining`，仅在 `Provider.Kill` 成功或返回 404 后写入终态，失败由 River sweep 重试。
- `SandboxLifecycleMapper.ListCandidates` 扫描所有 `state='stopping'`（排除 3 分钟内正常 `pool_returning`）、超龄 `creating`（超过 3 分钟）以及父 Session、Work、CodeSession 已停、删、终止的 `running` 或 `paused` 孤儿；孤儿与 `stopping` 重试不受 `dry_run` 阻塞，且 `BeginSandboxReclamation` 仅在 `target.Orphan == true` 时走孤儿认领分支。`TerminateManagedAgentCodeSession` 在同一事务中调用 `BeginCodeSessionTerminationStop`。
- `SandboxLifecycle.reclaimPooledSandboxes` 每分钟除清理超时 `idle_paused` 与 `draining` 池条目外，同步回收 30 秒以上关联沙箱已终态的僵尸 `leased` 池条目（`ClaimOrphanedLeasedPooledSandboxes`），并将租约过期超 5 秒且活跃工具为 0 的 `running` 孤儿按 `lease_expires_at` 精确拆分后推进至 `paused`（`ReconcileExpiredRunningSandboxes`）；同时 `ensureSessionSandbox` 在调用方上下文取消后等待进行中的准备完成并在 5 秒宽限后触发 `scheduleSandboxQuiesceIfIdle`，防止 0 工具调用的沙箱长期滞留。
- `portgateway` 允许按需唤醒 `paused` 沙箱，且 `wake()` 与 `renewIfDue()` 在调用 `SetTimeout` 前重新查询 `FindSessionPortTarget`，拒绝续租或唤醒已进入 `stopping`、`stopped`、`failed` 或已移除的沙箱，成功后续记 `port_serving` 归因。

回归与隔离不变量测试位于 `tests/sandbox_lifecycle_invariants_test.go`。
