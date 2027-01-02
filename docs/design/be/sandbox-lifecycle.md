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
sandbox_lifecycle:
  enabled: true
  dry_run: true
  idle_timeout: 24h
```

默认 dry-run 汇总新发现的空闲候选；已领取的回收任务继续入队并重试删除。设为 `dry_run: false` 后执行真实删除。
`enabled: false` 停止领取新回收操作；已领取的删除仍会重试完成。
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
    running --> stopping: idle 到期且事务领取成功
    stopping --> stopping: 删除失败，River 重试
    stopping --> stopped: DELETE 成功或 404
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
Provider 通过禁用重定向的直连控制面 `ApiClient` 发出 `DELETE /sandboxes/{id}`（详见文末“E2B Provider 句柄缓存与命令安全重试”），不调用 Connect；仅当收到直连 `204` 或直连 `404` 时由 Provider 确认为已删除。
控制面客户端沿用 SDK 的配置优先级（`e2b.api_url` > `E2B_API_URL` > debug / 自定义域名 / 默认域名），并在拼接路径前去除 API 基础地址尾随 `/`（不改动独立的 `SandboxURL`）；API key、domain、超时与 access token 仍按请求传递，不写入进程环境。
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
并发归档与 River 重试可能同时删除同一固定 Provider ID；Provider DELETE 的幂等语义及 Provider
对直连 404 的确认处理使两者收敛。后台删除失败由 River 重试，任务耗尽后下一次 sweep 再次投递。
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

## E2B Provider 句柄缓存与命令安全重试

- `E2BProvider` 使用固定上限（默认 4096 条，LRU 淘汰 + 尾部过期清理）的进程内缓存持有活跃 `*e2b.Sandbox` 句柄（TTL 取 `min(max(timeout-2s, timeout/2, 1s), 28s)`，在远端调用前采样起点），每个缓存句柄与每次连接 flight 均记录单调 `generation`；同时维护全局单调失效版本号与有界（同上限 4096 + `evictedFloor` 水位）的 per-sandbox 最新失效记录（`Pause`/`Kill`/`ResumeSandbox` 递增）。所有热路径与冷路径（`connect`、冷/热 `SetTimeout`、`ResumeSandbox` 及各类重连）都在发起或加入连接前携带并校验版本快照；当该沙箱最新失效版本（或未在 4096 槽位内追踪 ID 对应的 `evictedFloor`）大于快照版本时拒绝发起与交付。常规情况下，历史失效超过 4096 个后继续清理无关沙箱仅会把 `evictedFloor` 推进到被淘汰的最旧条目版本，不会影响快照版本已不小于 `evictedFloor` 的活跃沙箱恢复；仅当单次在途操作的快照窗口内发生超过 4096 个不同沙箱失效并使 `evictedFloor` 反超该快照时，才保守 fail-closed 拒绝旧重试。`finishConnect` 在写入缓存时同时校验 flight 活跃标记、失效版本、生命周期门禁以及现有缓存句柄的 `generation`，无条件拒绝被更高代句柄或失效事件取代的迟到写入；指针校验 `refresh` 与 `evictHandle` 防止并发单句柄失败误删新句柄或由迟到续租复活已驱逐的失效句柄。
- `cmd/oma-server` 将同一共享 `E2BProvider` 实例同时注入 Runner、SandboxLifecycle、Heartbeat 与 `environments.Handler` 的 force-stop 路径，确保 force-stop 删除沙箱时直接失效共享进程内句柄缓存与在途连接；force-stop 通过 `ListForForceStop` 按 `(workspace_uuid, work_uuid)`（命中索引 `environment_sandboxes_work_v2_idx`）查询该 work 下全部尚未确认 `stopped` 且带有非空 `provider_sandbox_id` 的沙箱（`creating`/`running`/`stopping`/`failed`，保留无沙箱、空 `provider_sandbox_id` 与已确认 `stopped` 的 200/0-`DELETE` 语义，并避免 Runner 准备失败标为 `failed` 后因清理 `DELETE` 失败导致后续 force-stop 重试漏删误报 200），按活跃态（`creating`/`running`/`stopping`）严格优先于 `failed`、同级按 `created_at DESC, uuid DESC` 排序，在有界轮次（最多 4 轮且单次请求内对已处理行防重入，避免归档会话等保持 `stopping` 的行陷入死循环或重复 `DELETE`）内依次完成全部未决尝试的条件领取与远端删除，直至复查无剩余未决行才返回 200。force-stop 两条 `stopping` 写入均按同一 `provider_sandbox_id` 与状态前置条件执行（初始领取若影响 0 行则在同一事务内按 `(workspace_uuid, external_id)` 核验当前行，仅当该行存在且同一 `provider_sandbox_id` 已确认 `state = stopped` 时才跳过重复 `DELETE` 并返回成功，其余如行缺失、`provider_sandbox_id` 变更或非预期状态一律返回错误而不误报 HTTP 200；`Kill` 返回未确认错误时仅在当前仍为 `stopping` 时记录错误，绝不把已确认的 `stopped` 写回 `stopping`，也不写为 `failed` 防止后续重试跳过 `DELETE` 误报成功）。
- 并发 `POST /connect` 由 `sandboxHandleCache` 单一锁下按 `sandboxID` 原子合并并登记在途 flight（含独立 `connectCtx` 取消句柄、失效通知通道与完成通道），保留调用方取消隔离（无 `Pause`/`Kill` 时单个等待者取消不打断同组远端 `Connect`），同时确保陈旧 epoch 调用方直接返回失效错误而不会污染同 `sandboxID` 的新 epoch 调用方；若已有 flight 自身版本快照已落后于 `evictedFloor`，新调用方将其从合并槽摘除（已派发者仍保留在生命周期排空集合中，尚未派发者在进入远端 `e2b.Connect` 前同样被拒绝而不再拨号）并独立发起新连接，避免无关历史淘汰误伤新请求；flight 完成交付时在同一把锁内校验版本、门禁及缓存当前句柄与有效期，对命令/文件/端口等直用路径若当前缓存条目已过期或已缺失则一律触发有界重新获取（`SetTimeout`/`ResumeSandbox` 继续保留独立续租逻辑），有效替换直接交付新句柄，不把已淘汰或已过期端点交给命令首轮 `Start`；共享 `Connect` 返回其发起时间戳，当 `SetTimeout` 搭车复用的连接（以及 409 后重连得到的第二次连接）早于本次续租请求或租期已耗尽时，显式执行一次 `/timeout` 续租并仅在句柄未被驱逐时通过 `refresh` 刷新缓存（第二次仍失败直接返回错误，不再第三次重连），不会对已过期租期返回成功；热路径 `SetTimeout` 遇到调用方取消/超时直接返回而不驱逐句柄或回退 `Connect`；`LocalPortLookup` 仅在端口查询出现真实失活或传输错误（`404`/`409`/网络传输失败）时才驱逐旧句柄并重连一次，对非失活状态码与畸形响应保留缓存句柄且不触发重连。
- `Pause`（当前为 `*E2BProvider` 具体方法，待后续生命周期调用方接入再提升至接口）与 `Kill` 在发出远端控制面请求前，原子推进该沙箱失效版本、驱逐缓存、打开 per-sandbox 生命周期门禁（阻止在途暂停/销毁期间启动新的 `Connect`），并按在途连接是否已派发区分处理：尚未进入远端 `e2b.Connect` 的 flight 立即取消其 `connectCtx` 确保零拨号；已派发至远端的 flight 立即关闭失效通知通道让等待方及时返回失效错误，但不中断其底层 HTTP 请求，而是受调用方 `ctx` 约束等待远端完成排空后再执行直连控制面 `Pause`/`Kill` 请求（调用方 `ctx` 先到期时两者均返回 `ctx.Err()` 且零远端控制面请求）。控制面请求与 `Connect` 共享基础地址尾随 `/` 规范化（覆盖显式 `e2b.api_url` 与 `E2B_API_URL` 环境变量回退，保留前缀路径与 SDK 优先级且不改动独立的 `SandboxURL`）。`Connect` 仅当观测到单次直接 HTTP `200` 或 `201` 响应且返回的 `sandboxID` 与请求一致时才视为成功并写入缓存、清除未决记录；无论成功还是错误路径，只要观测到多次 HTTP 响应（如经过 `302`/`307` 重定向后返回的 `200`/`201`/`404`/`409`/`429`/`504`）均视为不确定结果，且重定向错误会被替换为普通不确定错误而绝不解包为 `ErrSandboxNotFound`（防止误触缺失恢复或误清停止保护）；非 `200`/`201`（如 `202`/`206`/`302`）、`sandboxID` 不匹配、截断状态行、读体中连接重置、EOF、客户端超时、畸形响应及 `408`/`5xx` 网关错误同样视为不确定结果且不入缓存，仅派发前失败（纯拨号失败或未触达服务端）与直连单次完整解析的 4xx 客户端拒绝（排除 408）视为本次请求未唤醒的明确失败。不确定追踪表严格限制在 4096 槽位内，并在每次 `Connect` 派发前预占槽位，每条未决记录绑定有限 TTL（与 `connectTimeout` 一致，默认 `RequestTimeout` 为 60s，未配置时回退 15s）并在容量校验及 `Pause` 查表前惰性清理无活跃派发的过期槽位（零后台 goroutine、杜绝 4096 槽位永久卡死）；达到 4096 上限且无过期槽位时对未追踪新 `sandboxID` 在派发前 fail-closed 拒绝拨号，绝不静默淘汰已有未决沙箱的暂停保护。所有 `/timeout` 续租调用（热缓存路径与 `Connect` 后显式续租路径）同样复用禁用重定向的直连控制面 `ApiClient`，仅接受直连 `204` 或单 JSON 对象 `200`（直连 `404` 映射为 `ErrSandboxNotFound`；`3xx` 重定向、`201`/`202`、非 JSON/空 `200` 与截断响应一律 fail-closed、按指针驱逐旧缓存且不刷新租期）。`Pause`（非破坏性）在在途连接以不确定结果结束或该 `sandboxID` 存在未过期未决记录时直接返回错误且不发出远端暂停请求，且仅当后续新发起的 `Connect` 返回直连单次匹配的 `200`/`201` 或直连单次 `404`、或 `Kill` 确认终止、或 TTL 到期时才清除该未决记录（`409` 在干净沙箱上不新建未决槽位，但也绝不清除既有更早的 `504`/超时/EOF 未决记录；重定向响应、`202`/`206`/`302`/`401`/`403`/`429`/`400`/`408`/5xx/传输失败与 ID 错配同样不清除旧未决记录）。`Kill`（终态破坏性 `DELETE`）与不确定记录解耦：排空当前进程内活跃在途连接后通过禁用重定向的直连控制面请求直接发出 `DELETE /sandboxes/{id}`，无需依赖额外 `Connect` 即可收敛，且仅在收到直连 `204` 或直连 `404` 时才清除该 `sandboxID` 的未决记录并返回成功（`200`/`202`/`3xx` 重定向与其他状态均视为未确认错误并保留未决保护）。`Pause` 同样禁用重定向，仅接受直连 `204`（成功）、直连 `404`（映射为 `ErrSandboxNotFound`）或直连 `409`（通过同一禁用重定向客户端发起只读 `GET /sandboxes/{id}`，要求直连 `200` 且 `info.SandboxID == sandboxID`、远端状态忽略大小写为 `paused` 才返回成功；其余状态码、`3xx` 重定向、ID 错配或非 `paused` 状态一律返回错误，不调用 `Connect` 避免误唤醒）；`ResumeSandbox` 校验非空 `sandboxID`、将 `timeout <= 0` 归一化为默认超时，并在进程内按 `sandboxID` 经 `singleflight.DoChan`（独立有界恢复上下文）合并并发恢复调用，既隔离领队取消对共享等待方的误伤，又由单一 leader 等待同沙箱生命周期门禁结束、失效排空旧连接后再携带新 epoch 发起恢复（防止并发工具唤醒与端口预览互相触发 `invalidateAndDrain` 造成自伤 `errStaleSandboxConnect`；共享调用方若请求更长 TTL 则在恢复完成后通过非破坏性 `SetRunningTimeout` 补齐）。
- `RunCommand` 在最外层建立单一总超时预算并直接调用 `executeCommand`（覆盖连接等待与执行），`startE2BCommand` 尊重 `e2b.request_timeout` 与命令超时的较小值（且正数毫秒至少为 1，不做硬编码 5s 截断）；对非幂等命令启动（`RunCommand`/`StartBackgroundCommand`），Provider 层仅在 `httptrace` 证明仅发生一次尝试且从未建立连接或写出字节的纯拨号错误（`unacceptedStartError`）时才对缓存旧句柄重连重试一次，一旦发生任何连接/写入、SDK 内部重试或拿到 PID 后，Provider 层绝不追加重连重放 `Start`；后台命令在 `SendStdin`/`CloseStdin` 失败时使用独立有界清理上下文终止已启动进程。注：固定依赖 `github.com/superduck-ai/e2b-go-sdk@v0.0.2` 内部 `RetryRPCTransportErrorWithBeforeAttempt` 在 `/process.Process/Start` 收到响应头前连接断开（`io.EOF`）仍会触发 SDK 内部重试（以及 `CommandHandle.Wait` 超时 goroutine 残留），这两项存量 SDK 行为将在上游 `superduck-ai/e2b-go-sdk v0.0.3` 单独修复并升级锁定版本。

## 冷启并行准备、rclone RC 刷盘与 NATS 推送唤醒

- Brain 模式下先解析包安装需求（`provisionPackages`），提前预构建 `rclone-filestore` 配置；仅在无需现场安装软件包时提前通过 `FindCredentialForSandboxIssue` 预签发 `SandboxIngressToken`（内部签发允许 `creating` 在绑定 `provider_sandbox_id` 前预签发，外部回调鉴权仍要求 `provider_sandbox_id IS NOT NULL`）构建 `managerLaunch` 并预先订阅 NATS `oma.sbx.<sandbox_uuid>.ready` 完成 `Flush`（`Subscribe` 或 `Flush` 失败时显式记录告警、取消订阅并退回 DB 轮询），再通过 `run.parallel` 并行执行 `packages`、`manager_install`/`manager_start`（startup JSON 统一经 `StartBackgroundCommand` stdin 传入、绝不落盘，无 Git 仓库时注入 `SKIP_GIT_CONFIG=true`，并行就绪等待独立记录 `oma.runner.sandbox_tool_calls_ready` stage span/指标）与 `filestore`。并行阶段共享可取消子上下文并绑定到后台启动上下文：任一阶段失败立即取消同组在途 `StartBackgroundCommand` 与等待，全部成功后解绑交接。就绪轮询在 30s 预算的最后 1s 收紧为 100ms 并夹紧至截止前完成末次有界查询，避免尾部窗口误超时。需要现场安装软件包时跳过预签发和预订阅，在包安装与挂载完成后只构建一次 launch、打开一次 NATS 就绪订阅并经 stdin 启动 Manager。
- 托管 Brain 沙箱不再在挂载完成后重复执行泛化的 `creating` 状态写回；创建 Provider Sandbox 时向 `resolution.Metadata` 写入 `oma_sandbox_uuid` 追踪数据库尝试行。最终 `MarkBrainSandboxRunning` 在 owner session 锁与 `FOR UPDATE OF work, sandbox` 保护下，仅在尝试 UUID、`external_id`、`provider_sandbox_id`、`state = 'creating'`、当前 `environment_work.state = 'active'` 且 session 未归档/终止时原子推进到 `running` 并写入 `tool_call_ready_at = COALESCE(sandbox.tool_call_ready_at, #{params.ToolCallReadyAt})`、阶段归因与租约截止时间。校验影响行数不为 1 时返回 `ErrInvalidState`，通过条件 `RetireCreating` 仅在确实退役本失败尝试（影响 1 行）时才终止本尝试沙箱，绝不覆盖或误删已由 `force-stop` 领取的 `stopped`/`stopping` 或替代尝试；一般准备失败清理同样在 `LockOwnerSession` 下经条件 `FailOwned` 执行并做有界超时重试：若 `BindEnvironmentSandboxProvider` 提交不确定（`sandboxBindCommitUncertain`）且数据库持续不可用、或并发归档/停止已将该尝试置为 `stopping`/`stopped` 但未绑定本 `provider_sandbox_id`，只要无共享 `provider_sandbox_id` 替代行则立即清理该未发布新建实例杜绝孤儿计费泄漏；若对已归属失败行执行 `Provider.Kill` 发生瞬态失败，通过条件 `DeferFailedKillToStopping`（匹配 `workspace_uuid`/`uuid`/`external_id`/`provider_sandbox_id` 且 `state = 'failed'`）将该尝试转回 `stopping / creation_failed`（`stopCreatedSandbox` 亦先置 `stopping` 并在 `Kill` 失败时保留 `stopping`），由 `SandboxLifecycle` sweep 持续重试清理并阻塞 `ClaimNext` 直至回收完成；成功提交 `running` 后立即发布 `oma.cs.<code_session_uuid>.calls` 唤醒长轮询。
- `startRcloneFilestore` 创建 `0700` 的 `/tmp/rclone-mounts` 目录、设置 `RCLONE_CACHE_DIR='/tmp/rclone-mounts/cache'` 与 `RCLONE_VFS_WRITE_BACK=200ms`，以 `--rc --rc-addr unix:///tmp/rclone-mounts/rc.sock --rc-no-auth` 启动本地 RC，通过单次 `rcloneWaitAndCleanupCommand` 就地等待并清理配置；启动 `environment-manager` 时导出 `RCLONE_RC_SOCKET=/tmp/rclone-mounts/rc.sock`。FAT 实测确认当前镜像内 `rclone-filestore v1.75.0-DEV` 在 `rc.sock` 暴露 `/core/version`，而 `POST /vfs/flush` 返回 `404`；当前由 `RCLONE_VFS_WRITE_BACK=200ms` 缩短异步回写延迟（并非同步上传屏障），外部 Manager RC flush 方法对齐归属 `environment-manager-rs` PR #20。
- `POST /v1/code/sandbox/tool-calls/claims` 使用纯只读 `AuthenticateClaim` 鉴权（零写锁零 WAL，放行 `creating`/`running`/`paused`，遇 `paused` 立即回 `200 {"calls":[]}`），数据库等瞬态存储不可用（`errRuntimeCredentialUnavailable`）统一映射为可重试 HTTP `503`（无效签名或鉴权时已退役沙箱返回 `401`，鉴权通过后领取阶段发现退役返回 `410`）。`toolCallWakeAbortable` 显式返回 NATS 订阅+Flush 是否成功：成功时在 `creating` 状态直接经 NATS 发布 `oma.sbx.<sandbox_uuid>.ready` 唤醒 Runner 并以 100ms 延迟异步 `TouchSandboxToolCallReady` 兜底、跳过首轮注定空的 claim 事务（200ms 兜底），并在 `ErrToolCallSandboxPreparing` 期间保持有界抖动复检直至进入 `running`；订阅或 Flush 失败时立即清理半成品订阅、同步执行 `TouchSandboxToolCallReady`、不跳过首轮 claim，并以有界 200ms 间隔轮询数据库直至有调用、请求取消或长轮询截止。

## 工具驱动租约、主动 Pause、毫秒归因与端口保护

- `POST /v1/code/sessions/{id}/worker/heartbeat` 对 `worker_transport=claim` 的 Brain 会话跳过 `SetTimeout`，模型思考与生成期间不再续租沙箱。
- 工具提交前调用 `EnsureSessionSandbox`（若现有 `running` 且非 `pause_pending` 沙箱的持久化 `lease_expires_at` 剩余超过 `2/3 * ttl`，直接复用跳过同步 Provider `SetTimeout` RPC 与 DB 写入；在调用方上下文取消后通过 5 秒宽限 + `scheduleSandboxQuiesceIfIdle` 防止孤儿沙箱）；`SubmitSandboxToolCall` 写入或命中幂等非终态调用后统一通过 `ensureSandboxForPendingToolCall` 复核沙箱仍为 `running` 且 `lease_expires_at` 未过期，若两阶段间隙被并发暂停或租约已过期则立即补调 `EnsureSessionSandbox`，补唤醒失败返回可重试 503；若提交期校验直接落终态（如拒绝受保护 Memory 写入），立即调度 `scheduleSandboxQuiesceForSession`。首次激活发布事件失败仅撤销待激活 `code_sessions`（`RevokePendingManagedAgentCodeSession`），不停止可重排 `environment_work`；`TerminateManagedAgentCodeSession` 严格按 `sessions`（`FOR NO KEY UPDATE`）→ `code_sessions`（`FOR UPDATE`）锁序校验目标行当前状态：已为 `terminated` 时幂等返回零级联，仅由 `active` 转为 `terminated`（同步递增 `current_worker_epoch`）且不存在其他活跃或更新未终止 `code_sessions`、且 `environment_work.metadata->>'claude_code_session_id'` 仍归属该 `code_session` 时才通过 `BeginCodeSessionTerminationStop` 级联停止 `environment_work` 与沙箱；`WorkerEventExpiryWorker` 遇到已 `terminated` 的旧 `code_sessions` 直接清理 JetStream 与对象载荷不再触发终止级联；`SandboxLifecycleMapper` 关联 `code_sessions` 优先选择活跃且未删除、与 `work.metadata->>'claude_code_session_id'` 匹配的记录，防止历史旧会话遮蔽新会话归属。创建失败触发 `Provider.Kill` 后使用独立有界上下文完成 Work 重排/停止落库，且 `ClaimNext` 在关联沙箱仍为 `stopping` 时不提前领取排队 Work 避免陷入 `starting`。
- `MarkRunningAtomic` 显式按 `sessions -> environment_work -> environment_sandboxes` 锁序 `FOR NO KEY UPDATE` 互斥归档/删除；会话删除/归档先锁 `sessions` → `code_sessions` 再更新 `environment_work`/`environment_sandboxes`，彻底避免 AB-BA 死锁。准备期在交接落库前同步停止并等待在途准备续租完成，沿用最近一次经 Provider 确认的租约起点（`provider.Create` 发起时刻或最近一次成功 `SetTimeout` 时刻）计算就绪后的 `lease_expires_at`，避免准备耗时虚增数据库租约或并发漏记；就绪与按需唤醒先进入 `idle_running`，仅在活跃工具调用收到匹配 attempt 与 sandbox 的实时 `started`/`heartbeat` 时经非唤醒路径 `sandboxruntime.RenewRunningLease`（调用只续不唤的 `E2BProvider.SetRunningTimeout` 绝不回退 `POST /connect`，并在数据库行锁内校验 `RequireRunning: true`）切入 `tool_executing`。行锁内通过 `HasRunningToolCall` 保证有活跃已启动工具调用时保留 `tool_executing` 不被无关续租覆盖、无活跃已启动调用时拒绝迟到心跳恢复 `tool_executing`，且只要 `port_protected_until > now` 任意非执行运行态续租（含 `idle_running`）均保留 `port_serving` 不抹除活跃端口时长；当最后一个活跃工具终态（含心跳/事件上报自身落终态、重启恢复的 Memory finalization 与超时 sweep 终态，按 `code_session_uuid` 反查作用域会话）提交时，跳过 Provider 续租并即时通过 `SettleSandboxToolExecutionIfIdle` 回落至 `port_serving`/`idle_running` 并调度 `QuiesceSessionSandbox`。同代 `running -> running` 并发续租在事务与 SQL 层均通过 `GREATEST(lease_expires_at, ...)` 保留更晚到期时间，`paused`/`stopping`/`stopped`/`failed` 继续显式清空 `lease_expires_at`。
- 迁移 `00203_sandbox_lifecycle_attribution.sql`、`00204_sandbox_lifecycle_backfill_and_validate.sql`、`00205_sandbox_lifecycle_indexes.sql` 与独立幂等迁移 `00206_sandbox_port_protection.sql` 在 `environment_sandboxes` 扩展 `paused` 状态、`phase_state`、`phase_started_at`、`lease_expires_at`、`pause_pending_until` 与 `port_protected_until`，并由 `internal/db/sandbox_attribution.go` 的 `computePhaseDelta` 统一结算上一阶段毫秒增量上报 OTel 计数器 `oma.sandbox.lifetime.ms`。`00205` 同时将 `00188` 的 `environment_sandboxes_reclaim_scan_idx` 演进为覆盖 `creating`/`paused` 的 `environment_sandboxes_reclaim_scan_v2_idx`、复用 `00188` 的 `sandbox_tool_calls_active_code_session_idx` 避免重复活跃调用索引，并将 `00189` 的 `environment_sandboxes_template_live_v1_idx` 演进为覆盖 `paused` 的 `environment_sandboxes_template_live_v2_idx`（同步在 `ExistsBlockingSandbox` 纳入 `paused` 沙箱，防止暂停中沙箱的 prebuild 模板被提前回收）。
- 工具终态与 Brain Worker 上报 `worker_status = 'idle'` 后异步执行 `QuiesceSessionSandbox`（与 `SandboxLifecycle` 周期对账开关一致：仅在 `!dry_run && idle_pause_enabled` 且 Brain 模式下执行真实暂停；`dry_run: true` 时记录结构化日志并跳过真实 Pause）：
  - `TryPauseSandboxIfIdle` 先锁 `code_sessions`（`FOR NO KEY UPDATE`）再在单条原子 SQL 内复核活跃工具数（包含 `pending`/`dispatched`/`running`/`cancel_requested` 及仍在进行结果/Memory 收尾的 `finalizing`，同步覆盖 `ListCandidates`、`Claim` 与 `ReconcileExpiredRunning`）与端口保护期限（`port_serving` 优先按 `COALESCE(port_protected_until, lease_expires_at)` 判定，仅在无显式 `port_protected_until` 时回退通用租约，避免已过期的端口被延长的通用租约继续阻塞暂停；结算归因时亦在 `port_protected_until` 处将 `[phase_started_at, port_protected_until]` 记入 `port_serving`、后续运行区间记入 `idle_running`），将状态改为 `paused` 并设置 `pause_pending_until`，随后广播 `oma.sbx.<sandbox_uuid>.paused` 中断长轮询并在事务外执行 `Provider.Pause`（500ms/1500ms 重试，25 秒超时）。
  - 暂停失败时区分明确 404（`ErrSandboxNotFound`）与临时故障：临时故障记录告警并通过 `AbortSandboxPause` 清除本次 `pause_pending_until`、将归因回退为 `phase_state = idle_running` 并恢复原 `lease_expires_at`（不计入 `oma.sandbox.pause.actions`，也不把未确认暂停计为 `paused` 归因），同时保持原会话独占 `state = paused` 由后续 `RenewLease` 重连探活无损恢复；明确 404 时由 `BeginSandboxDestruction` 行锁校验后原子推进 `stopping / pause_failed` 并调用 `Kill` 完成销毁。
- Runner、工具入口、会话恢复与 `portgateway` 共用 `sandboxruntime.RenewLease`：暂停期间等待 `pause_pending_until` 结束再重连唤醒。`portgateway` 在放行 HTTP/WebSocket 代理前，若初始状态为 `creating` 先在 `WakeTimeout` 内轮询核对同一 `CodeSessionUUID`/`SandboxUUID`/`ProviderSandboxID` 等待就绪（目标更换返 409、超时返 503），并在无新鲜端口保护或观测到 `paused` 时同步完成 `renewPortServingLease` 使独立列 `port_protected_until` 落库后才放行连接（二次查询确认目标缺失或变更才返回 409，数据库超时等瞬态错误保留为可重试 503）；HTTP/SSE 与 WebSocket 代理在完整请求/响应流生命周期内共用绑定流上下文的可取消 `renewDuring` 周期续租循环（WebSocket 代理在 `OpenWebSocket` 握手前即启动 `renewDuring` 保护慢握手，并通过默认 30s Ping / 60s Pong 读超时识别半开黑洞对端及时关闭释放端口保护，同时保持静默健康浏览器页签存活），防止静默长连接超过 30 秒超时被误 Pause 或死连接永久阻止暂停。
- `SandboxLifecycle` 每分钟 sweep 先执行 `enqueueReclaims`，仅在 `!dry_run && idle_pause_enabled` 时执行 `ReconcileExpiredRunningSandboxes` 将过期且无活跃工具/受保护端口的 `running` 沙箱按 `lease_expires_at` 精确拆分后推进至 `paused`（滚动升级默认关闭绝不写 `paused`）。

回归与不变量测试位于 `tests/sandbox_lifecycle_invariants_test.go`。
