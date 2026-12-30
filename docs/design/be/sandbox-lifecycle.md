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
  sandbox_timeout: 30s

sandbox_lifecycle:
  enabled: true
  dry_run: true
  idle_timeout: 24h
  idle_pause_enabled: false
  pool_enabled: false
  pool_max_idle_per_env: 2
  pool_max_active_per_env: 0
  pool_max_concurrent_creates: 2
  pool_idle_ttl: 30m
```

默认 `dry_run: true`、`idle_pause_enabled: false`、`pool_enabled: false`，上线时需先全量升级 `oma-server`，再升级 `oma-brain-dsh`，最后按环境显式开启真实回收、主动 Pause 与热池。
启用回收时，`dry_run: true` 只汇总新发现的空闲候选，设为 `false` 才会领取并删除。孤儿沙箱（`creating` 超龄，或父 Session、Work、CodeSession 已删除、归档、终止）和已进入 `stopping` 的目标不受 `dry_run` 或 `enabled: false` 阻塞。
`e2b.sandbox_timeout` 默认值为 `30s`，`idle_timeout` 默认值为 `24h`；`environment_runner.brain_sandbox_prewarm` 保留为弃用兼容项（配置时打 Warn 日志并忽略）。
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
正常回收输出结构化 Info 日志。dry-run 每轮 sweep 翻完全部分页后只输出一条 Info 汇总 `idle sandbox reclaim candidates`，字段为 `candidate_count`、`workspace_count`、最多 10 个的 `sample_sandbox_ids` 与 `idle_timeout`；无候选时不输出，也不逐条记录候选，完整候选以数据库查询为准；候选在锁定后失效、目标已消失或完成状态已由其他任务推进时输出 Debug 日志。
失败交给 River 重试记录，不输出消息或凭据。

## 验收

- 不安全候选、错误租户和领取前刚到达的新输入拒绝领取；已有 JetStream pending 不阻止回收。
- 领取后旧 worker 不能续租；Provider 删除失败保留 stopping；完成后重复执行不再删除。
- 删除期间的新输入不会连接旧沙箱，完成后只启动一次 replacement，保留 Code Session 身份。
- 没有输入时不会重排，stopping 或其他原因停止的沙箱不能被空 Provider ID 的恢复调用重排。
- dry-run 不领取新的空闲候选，已领取目标继续重试删除；heartbeat 和重复 idle 上报不延长 idle_since。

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

- `E2BProvider` 使用固定上限（默认 4096 条，LRU 淘汰 + 尾部过期清理）的进程内缓存持有活跃 `*e2b.Sandbox` 句柄（TTL 取 `min(max(timeout-2s, timeout/2, 1s), 28s)`，在远端调用前采样起点）；同时维护全局单调失效版本号与有界（同上限 4096 + `evictedFloor` 水位）的 per-sandbox 最新失效记录（`Pause`/`Kill`/`ResumeSandbox` 递增），查询与连接完成时记录全局版本快照，仅当该沙箱最新失效版本（或未追踪 ID 的 `evictedFloor`）大于快照版本时拒绝旧重试与等待中的 `singleflight` 交付，既防止跨越生命周期变更的旧请求唤醒或访问旧端点，也不会因超过 4096 个历史 ID 后清理无关沙箱而误伤活跃沙箱恢复；指针校验 `refresh` 与 `evictHandle` 防止并发单句柄失败误删新句柄或由迟到续租复活已驱逐的失效句柄。
- `cmd/oma-server` 将同一共享 `E2BProvider` 实例同时注入 Runner、SandboxLifecycle、Heartbeat 与 `environments.Handler` 的 force-stop 路径，确保 force-stop 删除沙箱时直接失效共享进程内句柄缓存与在途连接。
- 并发 `POST /connect` 通过 `singleflight` 合并并在发起前检查调用方 `ctx.Err()`，避免已取消/超时请求在后台唤醒沙箱；共享 `Connect` 返回其发起时间戳，当 `SetTimeout` 搭车复用的连接（以及 409 后重连得到的第二次连接）早于本次续租请求或租期已耗尽时，显式执行一次 `/timeout` 续租并仅在句柄未被驱逐时通过 `refresh` 刷新缓存（第二次仍失败直接返回错误，不再第三次重连），不会对已过期租期返回成功；热路径 `SetTimeout` 遇到调用方取消/超时直接返回而不驱逐句柄或回退 `Connect`；`LocalPortLookup` 命中过期句柄失败时驱逐旧句柄并重连一次。
- `Pause`（当前为 `*E2BProvider` 具体方法，待后续生命周期调用方接入再提升至接口）在 SDK 将 HTTP 409 映射为 `(false, nil)` 时，通过只读 `GetInfo` 确认远端状态为 `paused` 才返回成功，非 `paused` 状态返回错误、404 映射为 `ErrSandboxNotFound`，不调用 `Connect` 避免误唤醒；`ResumeSandbox` 校验非空 `sandboxID` 并将 `timeout <= 0` 归一化为默认超时。
- `RunCommand` 在最外层建立单一总超时预算并直接调用 `executeCommand`（覆盖连接等待与执行），`startE2BCommand` 尊重 `e2b.request_timeout` 与命令超时的较小值（且正数毫秒至少为 1，不做硬编码 5s 截断）；对非幂等命令启动（`RunCommand`/`StartBackgroundCommand`），Provider 层仅在 `httptrace` 证明仅发生一次尝试且从未建立连接或写出字节的纯拨号错误（`unacceptedStartError`）时才对缓存旧句柄重连重试一次，一旦发生任何连接/写入、SDK 内部重试或拿到 PID 后，Provider 层绝不追加重连重放 `Start`；后台命令在 `SendStdin`/`CloseStdin` 失败时使用独立有界清理上下文终止已启动进程。注：固定依赖 `github.com/superduck-ai/e2b-go-sdk@v0.0.2` 内部 `RetryRPCTransportErrorWithBeforeAttempt` 在 `/process.Process/Start` 收到响应头前连接断开（`io.EOF`）仍会触发 SDK 内部重试（以及 `CommandHandle.Wait` 超时 goroutine 残留），这两项存量 SDK 行为将在上游 `superduck-ai/e2b-go-sdk v0.0.3` 单独修复并升级锁定版本。

## 冷启并行准备、rclone RC 刷盘与 NATS 推送唤醒

- Brain 模式下先解析包安装需求（`provisionPackages`），提前预构建 `rclone-filestore` 配置；仅在无需现场安装软件包时提前通过 `FindCredentialForSandboxIssue` 预签发 `SandboxIngressToken`（内部签发允许 `creating` 在绑定 `provider_sandbox_id` 前预签发，外部回调鉴权仍要求 `provider_sandbox_id IS NOT NULL`）构建 `managerLaunch` 并预先订阅 NATS `oma.sbx.<sandbox_uuid>.ready` 完成 `Flush`，再通过 `run.parallel` 并行执行 `packages`、`manager_install`/`manager_start`（startup JSON 统一经 `StartBackgroundCommand` stdin 传入、绝不落盘，无 Git 仓库时注入 `SKIP_GIT_CONFIG=true`）与 `filestore`。冷启完成 `packages` 与 `manager_install` 后并行 `writePoolBaselineCommand` 与 `manager_start`；热池复用（`reusedFromPool == true`）跳过包安装（`provisionCreatedSandboxPackages`）与基线重写，但仍重新应用包源配置（恢复 `/home/user` 下被清洗的 npm/Cargo/Gem 等配置；`oma_replace_block` 仅在内容变更时写入，避免改动 `/etc/profile.d` 基线）、执行现有 `reuseEnvironmentManager` 兼容性检查并并行 `manager_start` 与 `filestore`（默认模板含自定义包的环境热池命中时跳过包安装并在未预构建 launch 时由最终化阶段构建并经 stdin 启动）。准备期对池化与非池化绑定均执行首次 owner/session 存活检查，仅在租约仍新鲜时跳过重复 `SetTimeout`。
- `MarkBrainSandboxRunning` 在 `creating -> running` 受保护状态更新中写入 `tool_call_ready_at = COALESCE(sandbox.tool_call_ready_at, #{params.ToolCallReadyAt})`（已归档场景保持 `stopping` 且不覆盖），确保即使 NATS 快唤醒使 Runner 在 100ms 延迟落库前完成状态推进，`tool_call_ready_at` 仍持久落库且 `IsSandboxToolCallReady` 一致。
- `startRcloneFilestore` 创建 `0700` 的 `/tmp/rclone-mounts` 目录、设置 `RCLONE_CACHE_DIR='/tmp/rclone-mounts/cache'` 与 `RCLONE_VFS_WRITE_BACK=200ms`，以 `--rc --rc-addr unix:///tmp/rclone-mounts/rc.sock --rc-no-auth` 启动本地 RC，通过单次 `rcloneWaitAndCleanupCommand` 就地等待并清理配置；启动 `environment-manager` 时导出 `RCLONE_RC_SOCKET=/tmp/rclone-mounts/rc.sock`。
- `POST /v1/code/sandbox/tool-calls/claims` 使用纯只读 `AuthenticateClaim` 鉴权（零写锁零 WAL，放行 `creating`/`running`/`paused`，遇 `paused` 立即回 `200 {"calls":[]}`），数据库等瞬态存储不可用（`errRuntimeCredentialUnavailable`）统一映射为可重试 HTTP `503`（保留无效签名 `401` 与退役沙箱 `410`）。`toolCallWakeWithOptions` 显式返回 NATS 订阅+Flush 是否成功：成功时在 `creating` 状态经 `NotifySandboxToolCallReady` 推送唤醒 Runner 并以 100ms 延迟异步 `TouchSandboxToolCallReady` 兜底、跳过首轮注定空的 claim 事务（200ms 兜底）；订阅或 Flush 失败时立即清理半成品订阅、同步执行 `TouchSandboxToolCallReady`、不跳过首轮 claim，并以有界 200ms 间隔轮询数据库直至有调用、请求取消或长轮询截止。

### 1. 工具驱动租约与主动休眠

- `POST /v1/code/sessions/{id}/worker/heartbeat` 对 `worker_transport=claim` 的 Brain 会话跳过 `SetTimeout`，模型思考与生成期间不再续租沙箱。
- 工具提交前调用 `EnsureSessionSandbox`（在调用方上下文取消后通过 5 秒宽限 + `scheduleSandboxQuiesceIfIdle` 防止孤儿沙箱）；`SubmitSandboxToolCall` 写入或命中幂等非终态调用后统一通过 `ensureSandboxForPendingToolCall` 复核沙箱仍为 `running` 且 `lease_expires_at` 未过期，若两阶段间隙被并发暂停、归池或租约已过期则立即补调 `EnsureSessionSandbox`，补唤醒失败返回可重试 503；若提交期校验直接落终态（如拒绝受保护 Memory 写入），立即调度 `scheduleSandboxQuiesceForSession`。首次激活发布事件失败仅撤销待激活 `code_sessions`（`RevokePendingManagedAgentCodeSession`），不停止可重排 `environment_work`；创建失败触发 `Provider.Kill` 后使用独立有界上下文完成 Work 重排/停止落库，且 `ClaimNext` 在关联沙箱仍为 `stopping` 时不提前领取排队 Work 避免陷入 `starting`。
- `MarkRunningAtomic` 显式按 `sessions -> environment_work -> environment_sandboxes` 锁序 `FOR NO KEY UPDATE` 互斥归档/删除；会话删除/归档先锁 `sessions` → `code_sessions` 再更新 `environment_work`/`environment_sandboxes`，彻底避免 AB-BA 死锁。准备期在交接落库前同步停止并等待在途准备续租完成，沿用最近一次经 Provider 确认的租约起点（`provider.Create` 或热池复用 `SetTimeout` 发起时刻，或最近一次准备期成功 `SetTimeout` 时刻）计算就绪后的 `lease_expires_at`，避免准备耗时虚增数据库租约或并发漏记；就绪与按需唤醒先进入 `idle_running`，仅在活跃工具调用收到匹配 attempt 与 sandbox 的实时 `started`/`heartbeat` 时经非唤醒路径 `sandboxruntime.RenewRunningLease`（调用只续不唤的 `E2BProvider.SetRunningTimeout` 绝不回退 `POST /connect`，并在数据库行锁内校验 `RequireRunning: true`）切入 `tool_executing`。行锁内通过 `HasRunningToolCall` 保证有活跃已启动工具调用时保留 `tool_executing` 不被无关续租覆盖、无活跃已启动调用时拒绝迟到心跳恢复 `tool_executing`，且只要 `port_protected_until > now` 任意非执行运行态续租（含 `idle_running`）均保留 `port_serving` 不抹除活跃端口时长；当最后一个活跃工具终态（含心跳/事件上报自身落终态、重启恢复的 Memory finalization 与超时 sweep 终态，按 `code_session_uuid` 反查作用域会话）提交时，跳过 Provider 续租并即时通过 `SettleSandboxToolExecutionIfIdle` 回落至 `port_serving`/`idle_running` 并调度 `QuiesceSessionSandbox`。同代 `running -> running` 并发续租在事务与 SQL 层均通过 `GREATEST(lease_expires_at, ...)` 保留更晚到期时间，`paused`/`stopping`/`stopped`/`failed` 继续显式清空 `lease_expires_at`。
- 迁移 `00192_sandbox_lifecycle_attribution.sql`、`00193_sandbox_lifecycle_backfill_and_validate.sql`、`00194_sandbox_lifecycle_indexes.sql` 与独立幂等迁移 `00195_sandbox_port_protection.sql` 在 `environment_sandboxes` 扩展 `paused` 状态、`phase_state`、`phase_started_at`、`lease_expires_at`、`pause_pending_until` 与 `port_protected_until`，并由 `internal/db/sandbox_attribution.go` 的 `computePhaseDelta` 统一结算上一阶段毫秒增量上报 OTel 计数器 `oma.sandbox.lifetime.ms`。`00194` 同时将 `00188` 的 `environment_sandboxes_reclaim_scan_idx` 演进为覆盖 `creating`/`paused` 的 `environment_sandboxes_reclaim_scan_v2_idx`、复用 `00188` 的 `sandbox_tool_calls_active_code_session_idx` 避免重复活跃调用索引，并将 `00189` 的 `environment_sandboxes_template_live_v1_idx` 演进为覆盖 `paused` 的 `environment_sandboxes_template_live_v2_idx`（同步在 `ExistsBlockingSandbox` 纳入 `paused` 沙箱，防止暂停中沙箱的 prebuild 模板被提前回收）。
- 工具终态与 Brain Worker 上报 `worker_status = 'idle'` 后异步执行 `QuiesceSessionSandbox`（与 `SandboxLifecycle` 周期对账开关一致：仅在 `!dry_run && idle_pause_enabled` 且 Brain 模式下执行真实暂停或归池；`dry_run: true` 时记录结构化日志并跳过真实 Pause/归池），按 `pool_entry_uuid` 查询沙箱五元组并区分**保留现场的原地暂停**与**可丢弃本地目录的破坏性归池/驱逐**：
  - **高并发/多会话热归池（仅限非活跃回合）**：当本地 `poolLimiter.hasWaiters` 命中本 Pod 等待者，或 `CountPendingCreatingSandboxesForKey` 检测到同组织、工作区、环境、模板存在待创建沙箱或同环境存在超过 1 个活跃会话时，尝试调用 `ReleaseSandboxToPool`：
    1. 暂停和归池在同一事务中先用 `LockIdleCodeSession` 获取 CodeSession 的 `FOR NO KEY UPDATE` 锁，与提交工具的 `FOR SHARE` 互斥。随后独立执行 `TransitionIdleSandboxAtomic`，通过 READ COMMITTED 的新快照检查等待期间提交的工具调用，锁住沙箱并复查状态、活跃工具与端口保护期限（`port_serving` 优先按 `COALESCE(port_protected_until, lease_expires_at)` 判定，仅在无显式 `port_protected_until` 时回退通用租约，避免已过期的端口被延长的通用租约继续阻塞暂停；结算归因时亦在 `port_protected_until` 处将 `[phase_started_at, port_protected_until]` 记入 `port_serving`、后续运行区间记入 `idle_running`）。破坏性归池和满池驱逐额外启用 `RequireSessionIdle`，要求 Session 不在 `running`/`rescheduling` 且活跃 CodeSession `worker_status = 'idle'`（避免在同回合两次工具调用间隙删除 `/workspace` 或 `/tmp/tool-outputs`），活跃回合中自动降级为原地暂停并在 `worker_status = 'idle'` 上报时立即归池并唤醒等待者。归池还要求当前租约仍属于该沙箱，成功后切入 `stopping` 并标记 `pool_returning`。
    2. 必要时补发 `SetTimeout` 唤醒/续租后运行内嵌清洗脚本 `internal/environments/scripts/pool_sanitize.sh`（`set -eu`，严格按“停写者 → 刷盘并卸载全部存储 → 校验清理根目录非软链且 `/proc/self/mountinfo` 无任何残留或意外挂载（且 `/home/user/.local/share/oma/python` 存在时必须为只读 `ro` 挂载） → 清理目录 → 深度基线校验”的顺序执行：先按 `/proc/$pid/exe` 终止 `environment-manager` 与杂散用户进程并无条件复核零杂散进程；再对可写 `fuse.rclone*` 执行 `sync -f` 后同步 `umount`/`fusermount3 -u`/`fusermount -u` 并校验零残留，给 `rclone-filestore` 留出约 10s 优雅退出等待且禁止静默 `SIGKILL` 视为成功，再卸载 `/mnt/memory`；确认全部清理根无软链、无活跃挂载且 `mountinfo` 可读后才清理 `/home/user`、`/tmp`、`/var/tmp`、`/dev/shm`、`/workspace`、`/root`、`/mnt/*`、`/run/ccr`；最后无 `|| true` 严格执行 `/run/oma-pool-baseline.sha256` 深度递归基线比对——完整遍历 `/var/lib/dpkg/status`、`/usr/local/bin`、`/usr/local/sbin`、`/opt/env-runner`、`/usr/local/lib`、`/usr/lib/node_modules`、`/usr/lib/python3*/{dist,site}-packages`、`/usr/local/share/npm-global`、`/usr/share/nodejs`、`/opt/{node,pnpm,bun}`、`/var/lib/gems`、`/home/user/.local/share/oma/python` 以及 `/etc/environment`、`/etc/hosts`、`/etc/profile.d`、`/etc/ld.so.preload`、`/etc/ld.so.conf.d`、`/var/spool/cron`、`/etc/cron.d` 的路径/类型/inode/权限/大小/mtime/ctime/软链目标并追踪校验每个软链目标文件，严格校验 64 位十六进制 SHA-256 摘要，任一步失败即 fail-closed 销毁容器）；
    3. 在单个数据库事务内先获取环境级 `LockCreates` 事务咨询锁，再原子执行 `RetractAndReleaseSandboxToPool`（推进至 `stopped`/`pool_returned` 并将池条目放回 `idle_paused`），并以新鲜快照 `CountIdleForKey` 统计空闲数（仅在当前池键存在本地等待者或待创建沙箱时临时跳过裁剪，绝不因环境内其他运行中会话跳过裁剪；等待者取消离开且无剩余等待者时主动触发 `TrimExcessIdlePooledSandboxes`），超限时按 `pool_max_idle_per_env` 裁剪最旧空闲项；
    4. 事务提交后通知本地等待者并广播 `oma.pool.returned`，再销毁超量条目。
  - **单会话原地暂停**：无归池需求或处于活跃回合时，`TryPauseSandboxIfIdle` 将状态改为 `paused`，记录本次 `phase_started_at`，并设置 `pause_pending_until`。Runner 广播 `oma.sbx.<sandbox_uuid>.paused` 中断长轮询，在事务外执行 `Provider.Pause`（500ms/1500ms 重试，25 秒超时），404 直接进入失败处理。
    - 暂停失败时区分明确 404（`ErrSandboxNotFound`）与临时故障：临时故障记录告警并通过 `AbortSandboxPause` 清除本次 `pause_pending_until`、将归因回退为 `phase_state = idle_running` 并恢复原 `lease_expires_at`（不计入 `oma.sandbox.pause.actions`，也不把未确认暂停计为 `paused` 归因），同时保持原会话独占 `state = paused` 由后续 `RenewLease` 重连探活无损恢复；明确 404 时由 `BeginSandboxDestruction` 行锁校验后原子推进 `stopping / pause_failed`（并将关联池条目改为 `draining`）并调用 `Kill` 完成销毁。
  - 若原会话在旧沙箱处于 `pool_returning`、`pool_evicted`、`pause_failed` 或 `pool_sanitize_failed` 结算窗口内收到新一轮工具调用，`ensureSessionSandbox` 在 `waitForProvisionedSandbox` 中等待结算完成（100ms 步长，最长 `max(2*RequestTimeout, 70s)`，覆盖清洗预算）后通过 `provisionSessionSandboxWithRetry` 自动重试分配新沙箱（耗尽重试返回 `ErrInvalidState`，绝不返回空沙箱与 `nil` 错误）。
- Runner、工具入口、会话恢复与 `portgateway` 共用 `sandboxruntime.RenewLease`：暂停期间等待 `pause_pending_until` 结束再重连唤醒。`portgateway` 在放行 HTTP/WebSocket 代理前，若初始状态为 `creating` 先在 `WakeTimeout` 内轮询核对同一 `CodeSessionUUID`/`SandboxUUID`/`ProviderSandboxID` 等待就绪（目标更换返 409、超时返 503），并在无新鲜端口保护或观测到 `paused` 时同步完成 `renewPortServingLease` 使独立列 `port_protected_until` 落库后才放行连接（二次查询确认目标缺失或变更才返回 409，数据库超时等瞬态错误保留为可重试 503）；HTTP/SSE 与 WebSocket 代理在完整请求/响应流生命周期内共用绑定流上下文的可取消 `renewDuring` 周期续租循环（不再逐块派生后台续租任务），防止静默长连接超过 30 秒超时被误 Pause 或慢续租堆积等待者。

### 2. 五元组多租户热池与简洁并发调度

迁移 `00196_sandbox_pool.sql`（幂等兼容已部署过渡版本的环境）新增 `environment_sandbox_pool` 表、按模板保护回收的 `environment_sandbox_pool_template_live_v1_idx` 部分索引与 `environment_sandboxes.{pool_entry_uuid, pool_create_hash}`，按五元组隔离复用边界：

`(organization_uuid, workspace_uuid, environment_uuid, template, network_policy_hash)`

- **同环境 Root 信任边界与部署级开关范围声明（Owner Sign-off Required）**：`sandbox_lifecycle.pool_enabled` 默认为 `false`，且为**整个部署级全局开关**（无按环境白名单），开启后将对当前部署服务的**全部符合条件（非 Git 仓库资源）环境**生效。在 CubeSandbox / E2B 提供瞬时干净 VM 快照回滚（snapshot restore）能力之前，同一 `(organization_uuid, workspace_uuid, environment_uuid)` 内的跨会话热池复用属于**同环境 root 信任边界**——尽管 `pool_sanitize.sh` 已强化进程终止、存储卸载、挂载点/软链防删以及依赖树与系统配置（`/etc/environment`、`/etc/hosts`、`/etc/profile.d`、`/etc/ld.so.preload`、`/etc/ld.so.conf.d`、`/var/spool/cron`、`/etc/cron.d`）深度基线校验，仍不等价于全新 VM 隔离；生产开启 `pool_enabled: true` 前必须由负责人针对**整套部署及其服务的全部合格环境**显式评估并批准该同环境信任边界。
- `network_policy_hash` 对解析后的 `AllowInternetAccess`、排序去重后的 `AllowOut`/`DenyOut`、排序后的 `config.environment` 环境变量、自定义包清单（`buildPackageManifest`）以及所需 `environment-manager` 制品版本/校验和（`poolManagerIdentity`）计算 SHA-256，确保网络策略、环境变量、依赖包或 Manager 版本要求不同的环境不共享实例，且池化容器冷启时不注入单会话 `ANTHROPIC_WORK_ID`，但在 Provider `Metadata` 中写入 `oma_sandbox_uuid` 供崩溃对账识别。`EnvironmentPrebuildTemplateMapper.ExistsBlockingSandbox` 在锁内同时检查 `environment_sandboxes` 活跃/暂停沙箱与 `environment_sandbox_pool` 中所有非 `destroyed`（`leased`、`idle_paused`、`draining`）条目，防止仍被热池引用的 prebuild 模板被提前删除。
- 唤醒池化实例失败时，通过单事务 `RetireFailedPoolLeaseAndClearBinding` 原子退役精确匹配的池租约并清空对应 `environment_sandboxes.{pool_entry_uuid, provider_sandbox_id}`（要求两条更新均影响 1 行，否则整体回滚绝不滞留孤儿租约）；并发加入沙箱在续租阶段遇到 `ErrSandboxNotRunning` 时在等待边界翻译为 `(recreate=true, err=nil)`，确保进入 2 次上限的重建重试。
- 迁移 `00196_sandbox_pool.sql` 的 `-- +goose Down` 含防误删守卫：若 `environment_sandbox_pool` 仍存在任何 `leased`/`idle_paused`/`draining` 行或 `environment_sandboxes` 仍存在活跃 `pool_create_hash` 预约，回滚将直接 `RAISE EXCEPTION` 拒绝执行。降级前必须先关闭全部副本的 `sandbox_lifecycle.pool_enabled: false`，等待活跃会话结束并通过生命周期 sweep 将全部池条目与预约排空至 `destroyed`/`failed` 后再执行回滚。
- 每个 Runner 对同一五元组只让一个排队请求查询数据库。优先用 `AcquirePooledSandbox` 和 `FOR UPDATE SKIP LOCKED` 领取空闲实例。领取或预留成功就交给下一位，探活和创建可以并行。归还、完成创建或可淘汰时唤醒本地等待者，并通过 Core NATS 广播 `oma.pool.returned`。消息只携带池键，接收方只唤醒同键的本地等待者，仍由数据库裁定名额和归属。未配置 NATS 或通知丢失时，保留带抖动的 250ms 至 1500ms 退避重试。
- 迁移 `00192_sandbox_lifecycle_attribution.sql` 增加可空的 `environment_sandboxes.pause_pending_until`，`00196_sandbox_pool.sql` 增加 `pool_entry_uuid` 与 `pool_create_hash`（全部采用 `IF NOT EXISTS` 幂等写法以兼容曾部署过历史过渡版本的环境）。所有副本升级后，冷启按同一五元组共享名额。预留和登记分别使用环境级 PostgreSQL 事务咨询锁，持锁期间不调用 Provider。锁获取后用新语句统计空闲、有效租约（含私有暂停和归池中实例）和未完成预约。总数上限为 `pool_max_active_per_env`，配置 0 时取 `max(pool_max_idle_per_env * 5, 10)`。预约上限为 `pool_max_concurrent_creates`，默认 2。不同模板或网络策略独立计数，排空和待销毁实例不计入调度容量。
- 预约记录在待创建沙箱上，复用 `00194` 的待创建索引。登记时校验归属、状态、策略和时间，在同一事务内清空预约并绑定池条目。创建失败离开 `creating` 后立即释放名额。异常中断遗留的预约 3 分钟后不再占用容量，登记失败先核对是否已成功绑定再销毁迟到的实例；若即时销毁失败则通过 `RecordOrphanDrainingPoolSandbox`（`ON CONFLICT DO NOTHING`）落盘 `draining` 交由 sweep 兜底清理。
- 满池且无空闲项时，按暂停时间从早到晚检查私有暂停的租约。仅当原租约仍匹配、仍处于 `paused`、Session 已空闲（不在活跃或等待交互回合）且没有活跃工具或受保护端口（`port_protected_until`）时才允许排空。跳过正在暂停的实例。淘汰时销毁原实例，等待者重新竞争名额。原会话并发续租时若发现租约已进入停止流程，转入重新分配。
- 本地调度基准使用 `go test -tags=integration ./internal/environments -run '^$' -bench '^BenchmarkSandboxPoolScheduling$' -benchtime=1x -count=3`。指定隔离开发库的 `TEST_RUNTIME_DATABASE_URL`。两个 Runner 共享 PostgreSQL，4 个环境各 5 个名额、并发冷启上限 2，模拟创建和持有各 10ms。调度延迟从请求放行计至标记 running，整批耗时包含归池。基准断言每环境创建数不超过 5，检查并发重复租用、累计租约和最终状态，报告 P50、P95、P99 和创建数，不包含真实模型、E2B、文件挂载或跨进程通知。
- 高并发数据库查询热路径优化：`00174` 使用 `plpgsql STABLE` 计划缓存与短路优化 `oma_session_activity_metrics`；`00192` 对 `state` 与 `phase_state` 均采用命名 `NOT VALID` 约束与幂等 DDL 降低锁表窗口，`00193` 在无事务模式下仅回填 `state IN ('running', 'stopping')` 活跃行并分别 `VALIDATE CONSTRAINT`；并发索引迁移 `00194` 使用 `-- +goose NO TRANSACTION` 与 `DROP INDEX CONCURRENTLY IF EXISTS` + `CREATE INDEX CONCURRENTLY`（不使用 `IF NOT EXISTS`），先建 `live_state_v2_idx` 再删 `_v1_idx`；非统计读路径使用 `GetSessionCore` 跳过活动投影；`EnvironmentKeyMapper.FindAndTouchByHash` 对 `last_used_at` 做 60s 节流（`UPDATE` 目标行复核时间窗）消除并发排他锁争用；`GET /worker/internal-events` 在游标已追平时零扫描短路；`workerevents.JetStreamBroker` 使用受限并行 2-lane 订阅（`ensureSem = 8`）与 `InactiveThreshold: 5m` 自动回收，默认保持文件存储新建并对明确的 `storage` 冲突严格校验核心消费配置后兼容复用；`GET /worker/events/stream` 在订阅 broker 前先校验数据库 `worker_epoch`；默认 `pgxpool.MaxConns` 保持 10（支持 URL 与 libpq keyword-value DSN 中的 `pool_max_conns` 覆盖按压测与环境调优），并在 `ClaimBrainWorker` 的单次 DB 认领段用信号量（上限 4，遵守 `block_ms` 截止时间）防止长轮询唤醒惊群耗尽连接池。
- `SandboxLifecycle` 启动配置校验要求：开启 `sandbox_lifecycle.pool_enabled: true` 时必须同时满足 `enabled: true`、`dry_run: false` 与 `idle_pause_enabled: true`，避免半开启状态导致池容量耗尽且无人归池或回收。每分钟 sweep 先执行 `enqueueReclaims`（保障普通回收任务不被外部 Kill 阻塞），再在独立 45 秒总预算与单次 10 秒 Kill 超时内执行 `reclaimPooledSandboxes`：先在 `!dry_run && (idle_pause_enabled || pool_enabled)` 下执行 `ReconcileExpiredRunningSandboxes`，再通过 `reconcileStalePoolReservations` 按 Provider `Metadata["oma_sandbox_uuid"]` 查杀崩溃遗留在 `Create` 与 Postgres 登记之间的孤儿机器并退役超龄预约；随后先统一将孤儿 `leased` 与超时 `idle_paused`（`!dry_run && pool_idle_ttl > 0`）条目转入 `draining` 队列，最后从 `draining` 按 `updated_at ASC` 拉取单个最老优先批次执行 `Kill`（单条失败经 `TouchDrainingPoolSandbox` 退避至队尾且同轮绝不热循环，确保新批次不会饿死旧重试）。

```mermaid
sequenceDiagram
    participant Tool as Tool Call Submit/Result
    participant Runner as Environment Runner
    participant Pool as PG Sandbox Pool (5-tuple)
    participant E2B as E2B Provider (Handle Cache)
    Tool->>Runner: EnsureSessionSandbox
    alt 同 Session 原地 paused 命中
        Runner->>E2B: 等待暂停完成后重新连接
        Runner->>Pool: 校验本次暂停并提交运行租约
    else 新 Session 或热池领用
        Runner->>Pool: poolLimiter -> AcquirePooledSandbox (SKIP LOCKED)
        alt 热池命中
            Pool-->>Runner: idle_paused provider_sandbox_id
            Runner->>E2B: SetTimeout 探活唤醒 + 并行 manager_start & filestore
        else 有冷启名额
            Runner->>Pool: TryReservePoolCreate
            Runner->>E2B: Create
            Runner->>Pool: RegisterLeasedPoolSandbox
        else 满池
            Runner->>Pool: 复查私有暂停租约，符合条件则排空，否则等待
        end
    end
    Tool->>E2B: 执行工具 (按租约新鲜度节流续租)
    Tool->>Runner: 最后工具终态 -> QuiesceSessionSandbox
    alt 存在本地/跨 Pod 等待者或同环境多活跃会话
        Runner->>Pool: BeginSandboxPoolReturn -> 严格清洗 -> RetractAndReleaseSandboxToPool
        Runner-->>Runner: 本地唤醒并广播 oma.pool.returned
    else 单会话空闲
        Runner->>Pool: TryPauseSandboxIfIdle (原子复查活跃工具==0)
        Runner->>E2B: 广播 paused + 原地 Pause(provider_sandbox_id)
        alt 暂停成功
            Runner->>Pool: 清除本次暂停标记
        else 暂停失败且仍符合销毁条件
            Runner->>Pool: 原子认领 stopping + draining
            Runner->>E2B: Kill，失败交由回收任务重试
        end
    end
```

### 3. 逐毫秒存活时间归因（OTel 指标）

`00192_sandbox_lifecycle_attribution.sql`、`00195_sandbox_port_protection.sql`（独立幂等迁移）与 `00196_sandbox_pool.sql` 在 `environment_sandboxes` 仅扩展运行时必需列：`phase_state`、`phase_started_at`、`lease_expires_at`、`port_protected_until`、`pool_entry_uuid`、`pool_create_hash`、`pause_pending_until`（不在数据库持久化无人读取的累计毫秒列）。

- `preparing` 从热池领取、冷启预约或非池化 Create 前开始计时。准备输入和等待容量的时间不计入实例利用率。创建前排队失败且未获得实例时，结算为零。请求端耗时仍由 `EnsureSessionSandbox` 从入口开始统计。
- 所有状态迁移原子 SQL（`TransitionSandboxPhase`、`MarkEnvironmentSandboxRunningWithPhase`、`UpdateEnvironmentSandboxState`、`BeginRemovalStop`、`BeginCodeSessionTerminationStop`、`BeginSandboxReclamation`、`CompleteSandboxReclamation`、`BeginSandboxPoolReturn`、`TryPauseSandboxIfIdle`、`RetractAndReleaseSandboxToPool`、`ReconcileExpiredRunningSandboxes` 与 `ScheduleRecoveryForCodeSession`）只返回切换前的阶段快照 `(prev_state, prev_phase_state, prev_phase_started_at, prev_lease_expires_at, db_now)`，由 `internal/db/sandbox_attribution.go` 中唯一的纯函数 `computePhaseDelta` 统一结算上一阶段毫秒增量（对终态 `stopped`/`failed` 返回零增量，单调钳位时钟，并在运行态跨越 `lease_expires_at` 时自动切分运行态与 `paused`）。
- 组装层通过 `DB.SetSandboxPhaseObserver` 绑定 `environments.RecordSandboxAttributionDelta`，每次事务提交产生的 `SandboxPhaseDelta` 自动上报 OTel 计数器 `oma.sandbox.lifetime.ms`（按 `oma.sandbox.phase` 分维），用于观测系统沙箱有效利用率。

### 4. 孤儿沙箱与过度续租不变量

- `MarkRunningAtomic` 只接受 `creating`。回收认领后，`UpdateState` 禁止从 `stopping` 回到可用态，终态不可重开。已归档或删除的云会话仍能写入 `stopped` 或 `failed` 并保留移除原因。归因结算使用与 `stopped_at` 一致的时间，避免计入写库等待。
- `handler.go` 的 `killSandboxForWork` 及 `runner.go` 的 `failCreatedSandbox`、`stopCreatedSandbox` 先持久化 `stopping`、`stop_reason` 与池 `draining`，仅在 `Provider.Kill` 成功或返回 404 后写入终态，失败由 River sweep 重试。
- `SandboxLifecycleMapper.ListCandidates` 扫描所有 `state='stopping'`（排除 3 分钟内正常 `pool_returning`）、超龄 `creating`（超过 3 分钟）以及父 Session、Work、CodeSession 已停、删、终止的 `running` 或 `paused` 孤儿；孤儿与 `stopping` 重试不受 `dry_run` 阻塞，`BeginSandboxReclamation` 锁行后结合实时数据库状态决定按孤儿或空闲路径认领。`TerminateManagedAgentCodeSession` 在同一事务中调用 `BeginCodeSessionTerminationStop`，而首次激活失败仅调用 `RevokePendingManagedAgentCodeSession` 撤销凭据，不停止可重排 Work。
- `SandboxLifecycle.reclaimPooledSandboxes` 在 `enqueueReclaims` 之后于独立 45 秒总预算与单次 10 秒 Kill 超时内执行：始终清理 `draining` 与 30 秒以上僵尸 `leased` 池条目（不受 `dry_run` 阻塞），在 `!dry_run` 下淘汰超时 `idle_paused` 条目，且仅在 `!dry_run && (idle_pause_enabled || pool_enabled)` 时将租约过期超 5 秒、无活跃工具且无活跃 `port_protected_until` 的 `running` 沙箱按 `lease_expires_at` 精确拆分后推进至 `paused`（`ReconcileExpiredRunningSandboxes`）；同时 `ensureSessionSandbox` 在调用方上下文取消后等待进行中的准备完成并在 5 秒宽限后触发 `scheduleSandboxQuiesceIfIdle`，防止 0 工具调用的沙箱长期滞留。
- `portgateway` 允许按需唤醒 `paused` 沙箱，且在放行代理或 WebSocket 101 握手前，若初始解析为 `creating`，先在 `WakeTimeout` 内轮询重查并严格核对同一 `CodeSessionUUID`、`SandboxUUID` 与 `ProviderSandboxID` 等待其转为 `running`/`paused`（目标更换或终态返 409、超时返 503，绝不以 `creating` 态裸放行）；当当前尚无新鲜端口保护或观测到 `paused` 时，通过 `ensurePortProtected`（按 `provider_sandbox_id` 用 `singleflight` 合并）同步校验 `FindSessionPortTarget` 并完成 `renewPortServingLease` 使 `port_protected_until` 在数据库可见后才放行连接并把刷新后的运行态交给长连接周期保活（异步 `renewIfDue`），拒绝续租或唤醒已进入 `stopping`、`stopped`、`failed` 或已移除的沙箱，成功后续记 `port_serving` 归因并延长独立的 `port_protected_until`。

回归与隔离不变量测试位于 `tests/sandbox_lifecycle_invariants_test.go`。
