# CCR v2 Worker 事件到 Session SSE 的多实例扇出

## 结论

`POST /v1/code/sessions/{code_session_id}/worker/events` 与 Session SSE 可能落在不同 API 实例。服务端通过 `sessionfanout.EventBus` 和 Core NATS subject `oma.s.<session_id>` 按 session 扇出实时事件，不新增 PostgreSQL 表：

- NATS fanout 复用组装层的全局 `nats.Conn`，只拥有自己的订阅。每个实例按实际建立的 SSE session 动态增加普通订阅，不使用 Queue Group；所有订阅该 session 的实例各收到一份消息。不同 session 不共享业务 subject。
- 收到的每条 Worker raw stream event 在每个 API 实例转换一次，session Hub 只投递转换后的事件；每条 SSE 连接只负责线程、事件类型和 preview 生命周期过滤。
- `ephemeral: true` 的 `stream_event` 只经过消息总线，不持久化到 PostgreSQL 或 JetStream。
- Worker ingress JWT 中已验证的 `session_id`、`public_session_id` 和 `workspace_uuid` 直接组成 stream route；生产端不为每批 preview 重新查询 code session、public session 或 primary thread。
- 最终公开事件仍幂等写入现有 `session_events`，事务提交后再通过对应 session subject 通知已订阅实例。
- 消息总线中断时允许丢失预览；最终事件仍可通过 Sessions Events API 获取。
- 消息总线只传递事件，不保存 message、block 或 SSE 连接的关联状态。

```mermaid
sequenceDiagram
    participant W as Worker
    participant A as API A
    participant R as Core NATS
    participant B as API B
    participant DB as PostgreSQL
    participant C as SSE client

    C->>B: GET session events stream
    B->>R: SUB oma.s.session_id + PING
    R-->>B: PONG confirms SUB processed
    B-->>C: SSE connected
    W->>A: POST /v1/messages
    A->>DB: span.model_request_start
    W->>A: POST worker events
    A->>R: PUB oma.s.session_id one raw stream_event
    R-->>B: session fanout
    B-->>C: event_start / event_delta
    A->>DB: append final agent.message + span.model_request_end
    A->>R: PUB oma.s.session_id persisted event
    R-->>B: session fanout
    B-->>C: agent.message / agent.thinking
    A-->>W: completed model response
    W->>A: final assistant echo
    A->>DB: read completed request; skip echo
    A->>R: PUBLISH session.status_terminated
    R-->>B: terminal session fanout
    B-->>C: session.status_terminated
    C->>B: close SSE
    B->>R: UNSUB oma.s.session_id
```

## Preview 转换

实际 Worker 协议中的 `content_block_delta` 已经是真正的增量片段，不是 full-so-far snapshot。后端不累计或比较文本：

- Preview 的 `message_start.message.id` 与最终 assistant payload 的 `message.id` 都在各自 Worker JSON 解码边界修剪首尾空白，再参与确定性 ID 计算。
- `content_block_start` 根据 block type 发送一次 `event_start`。
- `text_delta.text` 原样映射成 `event_delta.delta.content.text`，公开 `delta.index` 固定为 `0`。
- thinking 和 redacted thinking 只在 `content_block_start` 生成一次无正文状态预览；thinking delta 和签名不生成公开内容 delta，原生 `event_delta` 中的 thinking 内容也被丢弃。
- 缺少 message start、block start 或消息总线重连后丢失上下文时，后续 delta 直接舍弃。
- `parent_tool_use_id` 为空时归属主线程；非空时使用既有确定性 child thread ID。
- Preview JSON envelope 没有自己的 `id`、`created_at` 或 `processed_at`；关联 ID 位于 `event_start.event.id` / `event_delta.event_id`，同时写入对应 SSE 帧的 `id:`。内部接收时间只用于转换与清理，不进入公开 preview envelope。

预览和最终事件共享确定性 ID：

最终 assistant content 数组中的兼容标量 block 也按 `agent.message` 和原始 block index 使用同一公式，确保 final event 能替换并清理对应 preview。

```text
seed = "assistant-preview-v1"
     + NUL + message.id
     + NUL + decimal(original_content_block_index)
     + NUL + public_event_type

id = "sevt_" + first_16_bytes_hex(
    SHA-256(code_session_id + NUL + "public" + NUL + seed)
)
```

最终 assistant 包含完整 content 数组时，数组下标就是原始 block index。若 Worker 按单 block 输出，可显式携带顶层 `content_block_index`；该字段只用于映射，不能进入公开事件。

## SSE 连接语义

`event_deltas[]` 只接受 `agent.message` 和 `agent.thinking`，超过 100 个值或包含其他值返回 `400`。每个订阅者只接收自己已经见过 `event_start` 的后续 delta，避免中途连接收到孤立 delta。

建立 SSE 时先注册本机 subscriber，再订阅 session。NATS 通过 `FlushWithContext` 等待服务端处理 SUB，确认成功后才向客户端发送 `: connected`。确认任务最多运行 5 秒并受 fanout 生命周期约束；单个请求取消会停止自身等待，但不会取消同 subject 的共享确认。多个 SSE 连接订阅同一 session 时复用同一个 broker 订阅、确认结果和实例级 preview converter。NATS subject 的 session ID 只允许字母、数字、下划线和连字符，拒绝通配符、点号和空白；subject 路由不能替代 API 鉴权与 Hub workspace 匹配。

实例维护 `subject → subscription state` registry，只用于让同一进程内订阅同一 session 的 SSE 连接复用一个 NATS subscription、首次确认结果和引用计数。registry mutex 只保护 map、引用计数和 ready/result 等内存状态；`FlushWithContext`、publish、handler、reset callback 和 subscription unsubscribe 均不在锁内执行。第一个订阅者启动确认，其他并发订阅者等待同一个 ready 结果。

每个成功建立的 SSE 都持有一个引用，连接结束时释放；最后一个引用释放后取消对应 broker subscription。实例收到 `session.status_terminated` 后，将终态事件加入本地 SSE 队列并清理该 session 的 preview 状态；broker subscription 仍由活跃 SSE 的引用生命周期管理，避免终态强制删除后旧连接的延迟释放误伤新订阅。idle 和 thread terminated 也不会主动退订。订阅恢复和回调调度直接使用 nats.go 的既有能力，不在应用层维护 generation 或手动重订阅状态机。

Hub subscriber 只以 `workspace_uuid + session_id` 匹配转换后的 preview 或持久事件。线程范围、`event_deltas[]` 类型和 `event_start`/`event_delta` 配对由 SSE 连接自己的状态过滤。Worker raw payload 每个实例只转换一次；各 SSE 连接不重复解析，也不维护 message/block 或去重状态。单连接缓冲区为 256 个 delivery；缓冲区满时关闭连接，而不是丢弃某个中间 delta 后继续发送，从而保证客户端只看到连续前缀。

主线程 preview 在 fanout 内表示为 primary scope，不携带生产端查出的 thread ID。SSE 建立时接收实例已经确保 primary thread 存在，并在连接状态中记录 primary scope，因此可以直接匹配主线程 preview。`parent_tool_use_id` 非空时仍使用确定性 child thread ID 精确匹配，不会将主线程 preview 写入子线程 SSE。

Worker HTTP 重试可能重复发布 ephemeral 事件。每个 API 实例按 `session_id + code_session_id + worker_epoch + payload.uuid` 做有界临时去重；该状态与活动 preview 状态均不进入 PostgreSQL。同一实例上的多个 SSE 共享转换结果，不复制 message/block 状态机和去重 LRU。

实例级 converter 使用一个 mutex 保护 message/block 和去重状态；Worker JSON 在锁外解析，锁内只进行内存状态转换。转换完成并释放 converter 锁后，Hub 再获取自己的锁广播事件，两把锁不嵌套。连接进入 `RECONNECTING` 时，每个活跃 session 只收到一次 `reconnect` reset：清空该 session 的 converter 状态和去重键，并向该 session 的 Hub 连接投递 reset marker。连接按队列顺序清空 `activePreviewIDs`，之后缺少上下文的 delta 会被丢弃；`DISCONNECTED`、恢复后的 `CONNECTED` 等相邻状态不会重复触发 reset。

每个已订阅 session 都有一个普通异步 NATS subscription。nats.go 负责其 pending queue、回调串行执行和重连后的自动恢复；应用不再叠加第二层消息队列、消费协程、overflow reset 或 generation 过滤。恢复窗口和任一进程处理能力不足时均允许丢失预览或断开慢 SSE；这条链路不是逐 token 可靠传输，最终状态仍以 PostgreSQL 和历史 API 为准。

## 故障与发布顺序

- `/worker/events` 必须先完成整批解析和 worker epoch gate，再发布任何 preview。
- 批量与单事件入口在分类前使用同一套 payload 规范化逻辑；已通过批量协议校验的事件会补齐缺失的 `session_id`、`created_at` 和 `timestamp`，stream fanout 发布规范化后的 payload。
- 同一请求内保持原始事件顺序；每个 stream event 独立发布为一个 fanout envelope，避免 Worker ingress 批次形成超大 broker 消息或让单次发布失败连带丢失同批 preview。Core NATS 保留同一发布连接的发送顺序，不承诺多个发布者之间的 session 全局顺序。
- 一批已持久化事件若包含多个 session，发布前按 session 分组，每个 envelope 只进入对应 session subject。
- 持久化事件的 fanout wire contract 只包含 SSE 路由与响应所需的 `external_id`、`workspace_uuid`、`session_id`、`thread_id`、`event_type`、`payload` 和 `processed_at`；不序列化完整数据库事件模型。
- Preview 的 fanout 序列化或 broker publish 失败只记录结构化元数据，不记录原始 payload，也不中断同一 worker batch 中后续的 control 或持久事件。
- 应用关闭时先取消 fanout 上下文、取消 NATS subscriptions 并等待接收协程退出，再由组装层 drain 全局 NATS 连接。
- 后端可以先发布：旧 Worker 的 ephemeral stream 不影响持久化合同；包含 `message.id` 的最终 assistant 会使用新的稳定 ID。
- 不需要 migration、outbox、Redis Streams 或新的 Yourbatis Mapper。

Session 与 Thread SSE 对持久化事件写入 `id: <event.id>`，使用公开事件 ID；`event_start` 的 SSE `id:` 等于 `event_start.event.id`，`event_delta` 的 SSE `id:` 等于 `event_delta.event_id`。Thinking 与文本各有自己的预览和最终事件 ID，同一组预览与最终事件共享 ID。SSE `id:` 可供客户端展示，但不作为回放游标；`Last-Event-ID` 仍不触发服务端回放。本版不解决数据库提交后发布前的崩溃窗口。最终事件的可靠恢复依赖客户端通过历史 API 补拉；需要可靠通知时再引入事务 outbox。启用 JetStream 只是基础设施就绪，不会自动持久化 Core NATS 消息。

## 验收

- `just generate` 后运行 `go test -race ./internal/sessionfanout ./internal/sessions ./internal/natsclient -count=1`。
- NATS bus 测试覆盖非法 subject/envelope、取消、关闭共享连接边界、畸形消息日志脱敏、真实 server 重启与自动恢复、引用计数订阅复用、跨实例广播、顺序和退订再订阅。
- Sessions 集成测试使用独立 NATS 连接模拟发布实例和两个 SSE 实例，覆盖同实例多连接、preview/final/terminal 的 SSE 编码以及 workspace/session 隔离。
- `TEST_NATS_URL=nats://127.0.0.1:4222,nats://127.0.0.1:4223,nats://127.0.0.1:4224 go test ./internal/sessions -run TestNATSFanout -count=1 -v` 可复跑同一集成链路到本地 Compose 集群；测试使用唯一 session subject，不改数据库。

## 每次模型请求的生命周期

对于 code-session OAuth 发起的 `POST /v1/messages`，代理在调用上游前生成并持久化
`span.model_request_start`，沿用上述 PG + NATS 投递路径。每次 HTTP 尝试（包括 Worker 重试）
各自拥有一对 start/end；工具执行和整轮 `result` 不属于同一次模型请求。
start 写入失败时不转发上游请求；生命周期事件的写入错误必须返回调用方，不能静默跳过。
普通 `system`（init、hook 等）和成功 `result` 不生成公开消息；显式 `system.message` 仍保留。
Worker `assistant.error` 非空或 `is_api_error_message: true` 时，该消息属于 API 错误诊断，不映射为公开 `agent.message` 或 `agent.thinking`；失败仍由 `result(is_error=true)` 的安全错误与结束事件表达。正常 assistant 消息不按文本内容过滤。
`system/task_started` 仅在 `task_type` 为 `local_agent`、`remote_agent` 或 `in_process_teammate` 时生成子线程创建、运行与委派消息事件。`local_bash`、工作流、监控、其他类型以及缺失类型均不创建子线程，Bash 结果继续归属原工具调用。`task_notification` 通过已登记的 task/tool-use ID 查找线程，未找到则不发布线程状态，不能推导 ID 补建线程。关联复用持久化的 `session.thread_created`，排除历史中非智能体或缺失类型的 `task_started`；不带任务类型的原生线程创建事件仍保持兼容。同批事件按顺序登记与结束，重放使用稳定事件 ID。此变更不删除已有误分类线程。

`system/compact_boundary` 映射为官方类型 `agent.thread_context_compacted`。`system/task_notification` 的线程 idle 使用官方 stop_reason `end_turn`，失败、终止或用户停止（`stopped`）时写 `session.thread_status_terminated` 且不带 stop_reason；Worker 的 `completed` 等状态值不再写入 stop_reason.type。
失败 `result` 生成 `session.error`，使用官方 `unknown_error` / exhausted 表达无法进一步归因的执行失败，只公开已知失败类别的安全文案，不透传原始错误、结果和凭据字段。`exhausted` 已明确本轮失败，因此紧随错误生成 `session.status_idle`，其 `stop_reason.type` 为 `retries_exhausted`；错误和结束事件在同一公开事件事务中写入。结束事件使用由原 result UUID 和固定 suffix 派生的稳定 ID，重投不会再次结束下一轮。成功 `result` 生成稳定 ID 的 `idle/end_turn`。

Worker result 的 `is_error` 是回合完成结果的权威字段。`is_error=true` 即使出现在 `user.interrupt` 之后，也保留 `session.error` 与 `idle/retries_exhausted`；不根据历史中的 cancelled/http_error 或中断时序把失败改写为成功。`is_error=false` 生成稳定 ID 的 `idle/end_turn`，保留模型 span、部分消息及实际 usage。相同 result 的重放不得重复记录错误或结束下一轮。`TestSessionWorkerInterruptedResult` 覆盖中断、退避、预算失败、跨轮及 idle/result 顺序，真实 `chat.upstream-errors` 验证退避中断后的失败结束及下一条消息恢复。

```mermaid
sequenceDiagram
    participant Worker
    participant API
    participant PG
    participant Client
    Worker->>API: result(is_error=true)
    API->>PG: 同一事务写入错误与失败结束事件
    PG-->>API: error → thread idle → usage → session idle
    API-->>Client: exhausted / retries_exhausted
    Worker->>API: worker_status=idle
    API->>PG: 沿用本轮失败原因，去重
```

同一回合后续普通 Worker idle 保留最近的 `retries_exhausted`，不能改回 `end_turn`。仅线程已处于 idle 时读取历史原因，正常 running → idle 不增加历史查询；批次内每个成功写入的主线程状态同步更新事务中的线程快照，后续事件按新状态判断。新一轮 running 是原因继承的边界，下一轮正常 idle 仍为 `end_turn`。若 Worker idle 先于失败 result，先前 idle 事实保持不可变，失败结果另写原因更正的 idle 事件；累计 usage 不重复写入。当前 Worker 协议不提供回合标识，首次到达且没有源时间的结果按接收时间归属；携带早于最近线程 running/rescheduled 时间的失败结束事件不会改写新一轮状态。要完全区分跨轮乱序的首次无时间结果，需要 Worker 提供回合标识，不能由服务端猜测。

失败结果可能在普通 idle 之前生成、之后才提交。更正的 thread/session idle 在完成原始源时间的跨回合校验后，将 `processed_at` 提升到至少为该线程最近状态的处理时间。历史按 `(processed_at, id)` 排序，同时间按写入顺序排列，因此旧 idle 在前、更正在后；不会因源时间较早而让历史最终原因退回 `end_turn`。原 idle 和错误事件保持不可变。此时间调整只发生在失败更正路径，正常 running → idle 不增加查询。

失败结束在 Session → Worker 锁内清除该线程的有效待确认工具 metadata，主线程同时清除 requires_action_details；其他线程请求及无关 metadata 保留。清理和错误、状态写入共用 Yourbatis 事务。其他线程仍有有效待确认请求时，整体 Session idle 仍可使用 requires_action 原因；其他线程仍运行时，不提前生成整体 Session idle。
内部 transcript 入口保持不变；不会把 stdout 诊断写入恢复用 transcript。未单独上报到内部入口的
init/hook/result 不另行持久化。成功 `result` 不驱动 Session 状态；所有 `result` 均不使用 `duration_api_ms` 或汇总 usage 补造 span。
接受主线程 `user.message` 时激活本轮，在同一事务内更新 Session/主线程为 running，并按
`session.status_running → session.thread_status_running → user.message` 写入、广播，沿用 Qoder 的激活顺序。
这里 running 表示任务已激活，不表示模型 HTTP 请求已发出。事务在 Session 锁内判断当前状态，
已处于 running 时不重复写入状态对；Worker 后续上报或并发输入也复用这个去重规则。
发送接口仍只返回客户端提交的事件。正常 idle 和无新消息的恢复执行继续由 Worker 状态上报驱动；
工具审批仍使用带 `requires_action` 原因的 idle。
Worker 初始化的 idle 不代表已接受任务执行完毕。内部字段 `worker_turn_started` 记录当前 Worker
是否已显式上报 running：注册 Worker 或接受新一轮主线程消息时清零，显式 running 置为 true。
普通 idle 只在该标记为 true 时同步公开状态；metadata-only 更新不改变标记。
完成后保留标记，保证“Worker 状态已写入、公开事件写入失败”时重试 idle 仍能补齐结束事件。
这避免启动时出现 `running → user.message → idle → running`；标记不进入公开 API。
成功 result 与 Worker idle 的先后顺序不会产生两条结束事件；失败 result 可更正已发布的普通 idle 原因，重投已处理 result 不会结束新一轮。
Session 与 thread 的 running/idle 事件分别表达整体任务状态和线程状态。公开事件桥接按
`session.status_running → session.thread_status_running`、`session.thread_status_idle → session.usage → session.status_idle`
生成主线程配套事件，两者共用时间戳，保留相同的 stop_reason（包括 requires_action.event_ids），
配套 ID 由原状态事件 ID 派生，重复发布保持幂等。子线程仍由 task 事件驱动。
本轮用户消息与前置 running 对共用服务端接收时间；已接纳输入在写入时确定 `processed_at`。
批次写入失败时状态转换和事件一起回滚；子线程输入不激活主线程。

`internal/db/session_events.go` 通过 `insertSessionEventsTx` 接纳实时输入，通过 `insertSessionHistoryTx` 写入启动历史或幂等补写事件，两者共用事件持久化和状态更新。写入时先锁 Session，再锁 Code Session；实时输入会校验整批事件。主线程空闲、Worker 未运行且没有待确认工具时，只接纳一条 `user.message`，再按 session.status_running → session.thread_status_running → user.message 写入。忙碌时返回 409，事务不写任何事件。发送接口只返回提交的用户事件。界面在忙碌时保留未提交草稿并禁用发送；本次不实现客户端待发队列。

Deployment 的 `initial_events` 在创建新 Session 的同一事务内写为启动历史，可以包含多条消息；它们不经过活动回合的输入接纳校验。后续通过 Session 发送接口提交的消息仍受上述每轮一条的规则约束。

```mermaid
flowchart TD
    A[锁定 Session → Code Session] --> B{整批输入可接纳?}
    B -->|否| C[409 冲突，整批回滚]
    B -->|是| D[写入服务端接收时间 processed_at]
    D --> E[提交后广播并投递 Worker]
    E --> F[Worker ACK 只确认内部投递]
```

`processed_at` 表示服务端接收并接纳输入的时间，不表示模型完成回复：

- 主线程空闲且没有待确认工具时：单条主线程消息在接收时确定 `processed_at`，提交后广播。
- 忙碌时：消息不落库，没有事件 ID；客户端直调也得到冲突响应。
- Worker ACK：只确认内部投递，不修改公开事件时间，也不重复广播。

接纳判断与事件写入共用 Session 事务锁，再锁定对应的 Code Session 行，读取 Worker 状态和主线程待确认请求。待确认 metadata 已写入而 Worker 尚未上报 `requires_action` 时也拒绝新消息；并发发送只有一条能被接纳。运行中的 interrupt、待确认工具的确认与结果按各自状态校验，整批请求不部分写入。

`system.message` 在接收时设置处理时间并广播。工具确认和 `AskUserQuestion` 回答（`user.custom_tool_result`）生成的 `control_response` 使用顶层 `id` 携带原始公开输入 ID，`uuid` 仍标识控制响应。Worker 用外层 `event_id` 回 ACK；ACK、重投和清理仍属于内部投递通道，不触碰公开 Session 事件。工具控制响应发布成功与清理对应待确认 metadata 共用同一个 Worker 行锁，发布失败保留请求以便重试，发布前在锁内复核 Worker epoch。清理同时移除对应的旧格式请求，避免旧值重新生效。

Worker 注册和立即接纳的新一轮主线程输入清除 worker_turn_started，显式 running 上报才置为 true；初始化 idle 不结束任务。成功 result 不驱动 idle；失败 result 以 retries_exhausted 结束本轮。result 不补造模型 span；正常结束状态由 Worker 状态上报产生，模型 span 由下文的代理请求生命周期产生。Session 已进入 `running` 时，归档返回 HTTP 400，即使 Worker 尚未开始执行。已接纳但 Worker 尚未开始的回合可以直接删除：事务按 Session → Worker 锁定并复核，撤销 Worker 凭证，并经统一写入入口写入 session.thread_status_terminated → session.status_terminated；提交后清空该 Worker 的 JetStream 投递队列，再广播状态事件并投递 webhook。已开始执行的回合仍拒绝归档、删除。归档后的 Session 不能再激活 Worker。

已知风险：输入接纳在发送事务内提交，Worker 投递（`QueuePublicSessionEvents`）在提交之后执行，两者之间没有 outbox。投递失败时接口返回错误，但本轮已进入 running，且没有自动补投；Worker 收不到输入也不会上报 running，历史保留一条已处理但未执行的 `user.message`。忙碌状态也阻止再发消息，不能以重发掩盖恢复缺口。后续通过事务内 outbox 或推迟接纳到投递成功来修复，见 [#388](https://github.com/superduck-ai/open-managed-agents/issues/388)。

状态动作由同一事务生成公开事件、确定顺序、去重和更新 Session/Thread。主线程结束顺序为 thread idle → session idle；其他线程仍在运行或 rescheduling 时不结束 Session。线程状态汇总按 running、rescheduling、idle、terminated 的优先级决定 Session 状态。idle 去重同时比较 stop_reason 的 type、detail 和去重排序后的 event_ids；待确认集合变化仍写入新状态事件。状态 payload 保持内联，供事务比较原因；普通大事件仍走对象存储。

待确认工具统一调用 `managedagentsevents.PendingToolEventIDs`：SQL 只锁定并读取 metadata，不再单独实现 JSON 判断。接受旧的精确键或 `managed_agent_tool_permission_request:<public_event_id>`；请求必须具有 public_event_id、request_id、provider_tool_use_id，带后缀的键必须匹配 ID。同一 ID 的新键优先于旧键，null/空请求无效，缺省、空或 null 的 session_thread_id 都归主线程。公开 Session 等待列表包含全部线程，Thread 列表和接纳判断只看对应线程。Worker payload 中过期的 requires_action.event_ids 不覆盖已清理的 metadata。metadata 更新请求中的 null 仍表示删除该键。Worker 上报不带具体工具 ID 的通用 requires_action 时，Session/主线程仍转为 idle；没有待确认工具则不制造工具 event_ids。线程状态显式指定 owner_session_thread_id 时保留其历史/SSE 归属；未指定 owner 的协调事件仍归主线程。

Session 和 Thread 的公开历史同时返回已确认事件和仍在排队的事件（`processed_at: null`），升序按 `(processed_at ASC NULLS LAST, id ASC)`、降序按 `(processed_at DESC NULLS FIRST, id DESC)`，默认 asc。`created_at[gt|gte|lt|lte]` 按 Claude 合同只比较非空 `processed_at`。cursor 只携带公开事件 ID，服务端先解析该事件的 `(id, processed_at)` 再按已确认段/排队段分段索引定位；cursor 引用的事件必须存在于当前 workspace/session（允许软删除），否则返回 400。迁移 `00080` 允许排队输入以空处理时间入库，`00065` 的并发索引直接支持上述排序与分段游标定位。SSE 重放仍仅按写入顺序返回已确认事件。

公开事件 JSON 与持久事件 SSE 不回显内部 `created_at`；新写入的公开事件 payload 也不存放该字段。实时投递与激活重放共用事件转换：Worker 消息的 `created_at`、`timestamp` 取内部事件记录的接收时间 `SessionEvent.CreatedAt`；缺失接收时间应报错，不能退回投递时刻。列表仍保留 Claude 的 `created_at[...]` 查询名及上述 `processed_at` 比较规则。用户消息内容只接受有效的 text、image、document 块，用户不能提交平台专用的 redacted 块。空更新或同值更新不产生 `session.updated`；发生更新时事件只包含实际变化的字段。闲置 Session 归档写入 thread/session terminated 状态事件并终止关联 Worker；线程归档也通过同一事件入口写入和广播状态。`session.deleted` 广播后结束活动 SSE 连接。

验证：`tests/session_input_state_test.go` 覆盖服务端接收时间、忙碌冲突、公开等待列表、合法控制输入、多线程状态和时间筛选；`internal/db/code_session_input_state_postgres_test.go` 覆盖实际 JSONB 读取及并发锁。`tests/session_worker_status_test.go` 覆盖输入原子性、Worker 重注册、初始化 idle、结束重试，并发和批量拒绝、对象存储 payload，以及 ACK 前后的 SSE/history 顺序。

回归由 `tests/session_review_regressions_test.go` 覆盖工具结果 ACK 不改公开时间、通用 requires_action、显式线程归属、未启动回合清理及删除 SSE、分页边界；`tests/worker_event_publication_test.go` 覆盖工具响应发布失败、并发 running 和上传期间 Worker 换代；迁移测试验证旧待发输入和未确认工具结果阻止删列。

关联使用现有标识，不增加请求注册表：

- 代理将 start ID 作为响应 `request-id`，Worker 的 `assistant.request_id` 原样带回，
  映射为消息的 `model_request_start_id`。原上游 request ID 保留在 end 的
  `upstream_request_id` 中，供诊断使用。只有 code-session 请求覆盖响应 request ID。
- start/end 的 `request_id` 都是 start ID，end 另外通过 `model_request_start_id` 精确引用 start。
- `message_start.message.id` 加内容块索引，继续生成 preview 和最终消息共用的公开 event ID。
  end 的 `event_ids` 列出这些消息 ID；`tool_use_ids` 记录该请求产生的工具调用 ID。
- 子请求的 `x-claude-code-agent-id` 对应 `task_started.task_id`，由已持久化的
  `session.thread_created` 找到 thread。该注册表按页读取，不另设内存缓存。
  CCR 投递晚于代理请求时，代理在转发前最多等待 10 秒；超时或取消返回错误，绝不退回主线程。
  最终子消息继续通过 `parent_tool_use_id` 指向同一个确定性 thread ID。

代理逐帧观察响应，不修改 SSE body。code-session 上游请求不转发客户端的 `Accept-Encoding`，由 Go Transport 协商并透明解压，观测器因此读到明文帧，客户端收到的是解压后的响应。`message_start.usage` 与 `message_delta.usage` 按字段合并，
其中输出 token 数是本次请求累计值。代理在 thinking 块开始时立即发布一次无正文 `agent.thinking`，在向 Worker 转发起始帧前完成持久化。正常 `message_stop` 将尚未发布的消息、允许公开的工具调用和 model request end 放入同一批次，已发布的 thinking 不重复加入；provider error 不补发完整消息，仍发布 end；
非流式响应完成、HTTP 错误、网络错误、缺失 stop 的 EOF 和客户端取消也会收尾。非流式响应已完整读取但向客户端写入失败时，end 保留已知用量并标记 `stream_error`。
取消后的落库使用独立 5 秒 context；end 持久化失败在该期限内每 250 毫秒重试，成功即停止，期限耗尽时记录 start ID 和错误，不记录原始响应。
单帧、累计文本和非流式 JSON 的观察缓冲上限为 4 MiB，超过上限仍原样转发，但 end 标记
`observation_limit`（观测超过上限，不代表模型本身失败，`is_error=false`），保留已观察到的 usage。非流式响应已完整观测后客户端才断开，不标记为 `cancelled`。进程被强制杀死的恢复不由请求内 defer 保证。

DSH `worker_transport=claim` 同样由模型代理在一个事务批次中发布完整回复、无正文 thinking、已有工具事件和 `span.model_request_end`，并按该顺序 fanout。Brain 负责预览和原生 transcript，不再回传或恢复补发带代理请求 ID 的完整回复。end 保留 `event_ids`，SSE 过滤已完成消息的迟到预览。内部 compaction/session-title 请求通过被代理消费的用途 header 排除公开输出，仍记录 span 与 usage。详见 [Brain 公开回复与 Thinking 状态](../brain-runtime.md#brain-公开回复与-thinking-状态)。

代理最终消息与 end 在同一批次写入；最终消息和预览使用原始 content block index 生成的事件 ID。Worker 的 assistant echo 可能省略 thinking，使文本块索引偏移；它也可能含有代理未发布的 server tool/result 等块。代理消息与 Worker echo 因此按同一 model request、内容块类型与文本摘要，在已有 Session 行锁事务中跨来源去重，先写入的一份保留，另一来源独有的块继续写入。Worker 独有块使用独立于预览索引的 ID，避免索引偏移误撞代理文本 ID。去重元数据仅在存储层使用，历史和 SSE 恢复为原公开 payload。非流式 Worker echo 即使先于代理 end 到达也遵循同一规则；代理失败时仍由 Worker 兜底。
end 使用 `model_usage` 和 `is_error`，通过 `model_request_start_id` 关联 start。`model_usage` 中未知的 token 字段保持缺失；中英文 OpenAPI 均将这些字段列为可选，避免把未知用量误报为零。
`event_ids`、`tool_use_ids` 和诊断字段仍是本地扩展，不是 CMA 保证字段。`tool_use_ids` 是 provider 原始工具调用 ID（如 `toolu_...`），不是公开事件 ID，客户端不能用它直接关联 `agent.tool_use` 等公开事件。

默认允许的工具可能由 Worker 直接执行，不经过 `can_use_tool` 回调。模型代理因此保留工具名称与完整 input；流式 input 从 `input_json_delta` 拼接，非流式 input 从 response content 读取。在成功模型响应结束时，按 Session agent snapshot 解析权限，对 `allow` 调用生成含 `evaluated_permission: allow` 与 `evaluation.type: always_allow` 的公开工具事件，并在同一批次的模型 end 之前持久化与广播。事件 ID 与权限回调、工具结果使用同一个 provider tool ID 映射，因此后来到达的回调不会生成重复调用。`ask`、`deny` 继续由原权限桥处理；代理记录调用不会批准工具或发送确认响应。子线程自动允许的调用保留子线程归属。

完整模型响应中的工具 input 非法或不是 JSON object 时，观测器保留工具 ID/名称，把 input 包装为 `__unparsedToolInput: {raw, len}` 并标记参数拒绝，模型 end 仍标记 `invalid_response`。这类内置工具不论 snapshot 的权限策略是什么，都在 end 前发布 `evaluated_permission: deny` 的调用事件，不生成策略 evaluation 或确认请求；失败响应只发布参数被拒绝的调用，同响应里的正常调用不由此分支发布。Worker 的错误工具结果可能早于 assistant echo，因此不能等 echo 再补调用。代理在转发流式 message_stop 前持久化调用；结果使用同一稳定 ID，历史和 SSE 都先看到调用再看到结果。非流式响应仍在完整 body 转发后结束观察，不保证这项提前顺序。此分支不覆盖 custom/MCP、观测超限、传输失败或缺少 ID/名称的响应。

Worker 的 runtime idle 不一定表示用户回合完成：模型返回工具调用后，工具执行和下一次模型请求仍属于同一回合。Worker idle 只更新内部运行状态，不结束公开回合。requires_action 发布前读取主线程最近的模型 end、中断或错误事实；成功模型 end 含有 `tool_use_ids` 且没有持久化的待确认请求时，不发布 requires_action 对应的公开暂停或 usage 快照。这也覆盖自动允许工具在等待内部许可回调时短暂上报的 requires_action，避免它被无待确认请求的状态映射变为 end_turn。真正的待确认请求仍按现有路径暂停并等待用户确认；最终回合完成或已确认的用户取消统一由 CCRv2 result 收敛。该检查使用公开事件与待确认 metadata 读取边界，不引入第二份工具链状态。验收包含缺少权限回调的流式/非流式 Bash、回调重投去重，以及 Write→Read 的中间 idle/requires_action；外部 `oma-verify` 的三条内置工具用例检查 SSE/历史调用与结果 ID、真实文件内容、最终唯一 idle 和累计 usage。
SSE 在最终消息后关闭该消息的预览，在 end 后只关闭其 `event_ids` 列出的预览，并忽略这些预览迟到的 start/delta；同线程重叠请求互不影响，不要求错误路径一定有最终消息。只有订阅了 stream delta 的连接记录已结束的预览 ID。

历史排序、游标与 `created_at[...]` 筛选规则见上文；代理事件沿用同一写入入口。事件批次不按随机 ID 重排，
也不再人为增加毫秒。实时缓存同时间戳保持服务端顺序，全量历史同步以分页返回顺序校正缓存。事件桥接和响应保留小数秒，代理时间截到 PostgreSQL
可保存的微秒精度。不回填或重写旧 Session 的错误 span。

验收覆盖 `tests/model_request_lifecycle_test.go`：发送前 start 持久化、并发主/子请求、晚到 task 映射、
失败/取消、一次瞬时 end 持久化失败后的重试与单次 usage、晚到 result 不产生额外 span，以及 同时间戳写入顺序、created_at 筛选和双向分页。
`tests/sessions_api_test.go` 验证 `stopped` 子任务的公开终止事件和持久化线程状态。
Claude Code 2.1.251 和 2.1.278 的独立假网关验证确认了上述 header/task/message 关联；
这不等同于 Linux sandbox 与真实模型供应商的完整 E2E。

`tests/session_worker_status_test.go` 验证初始化/重复 idle、Worker 重注册、结束发布重试，以及正常 idle 去重、失败与 idle 的并发/乱序、更正原因后重投幂等、仅一次 usage、下一轮清除失败原因、迟到结果和失败工具请求清理；同时覆盖真实 SSE 与历史的主线程状态顺序、公开诊断过滤和审批原因。失败源时间早于已提交 idle 的回归用例同时检查 thread/session 历史正序、倒序和重投，确保最后原因均为 `retries_exhausted`；mapper 测试检查 assistant 错误诊断不会生成公开内容。

## 累计用量与线程状态

每个 `span.model_request_end` 仅在首次插入时累计 Session 与所属线程的实际计数。
当前报告 input/output/cache-read，以及上游确实返回的 5 分钟 / 1 小时 cache-creation 分项；
nil 保持缺失，显式 0 保留。没有来源的计费金额、session_active_milliseconds、server_tool_use 不填估计值。

每次真正发布 Session idle，紧前发布 `session.usage`，`budget` 为 null。
`session.usage` 由 `sessionStatusEventsTx` 在 thread idle 与 session idle 之间派生，写入时在 Session 行锁内用最新累计值生成快照，
避免同批 end/idle 或并发线程读到旧值；Session 已为 idle 的重复上报不再生成 usage。重复 end 不重复累计，重复事件 ID 不重新推动状态。
线程状态和事件同一事务提交。仍有 running/rescheduling 线程时，仅发布线程 idle，不发布 Session usage/idle。

### Thinking 状态合同

公开 `agent.thinking` 只表示块开始，不携带正文、签名或脱敏数据。代理在块起始帧即时发布，DSH Worker 在 reasoning block-start 创建预览；两者及最终回传都使用原始 message ID 与 block index 生成同一个稳定事件 ID。thinking delta 不再公开发送，完整 Worker 回传也会清除 thinking 内容。代理只对 thinking 输入保留容量计数，与 text/input 共用现有 4 MiB 上限，不再累计正文。模型内部签名推理和原始上游响应保持原协议；历史事件不重写。起始发布失败时，请求结束以同一 ID 回补无正文状态。详细时序与回归入口见 [Brain 运行时](../brain-runtime.md#thinking-状态事件)。 改动前已持久化的带正文事件不改写数据库，而是在读取时隐藏：历史、线程事件、发送响应与 SSE 共用的响应构造会去掉 `agent.thinking` 的 `content` 与 `message`。

Worker 输入的 processing/processed 回执先在同一个 Yourbatis 事务中按 Session → Worker 的顺序持锁，校验 Worker 的租户、Session 归属、active 状态和 epoch，再提交尚未处理消息的处理时间，并沿用原路径清除 Worker 空闲计时。凭据轮换先完成时拒绝旧 epoch；处理事务先持锁时，轮换等待提交。事务提交后恢复大消息载荷并广播 SSE，随后在 epoch 锁内执行投递 ACK。ACK 阶段失败不会回滚已经提交的处理时间；回执重试沿用相同事件 ID，保持处理时间不变。此流程不承诺 PostgreSQL 与 JetStream ACK 跨系统原子提交。回归见 `tests/worker_delivery_retry_test.go` 和 `tests/worker_processing_epoch_test.go`。


## 排队用户事件的实时 SSE 生命周期

2026-10-17 CMA 合同修正。当前发送接口允许已运行会话中的用户消息进入队列；本节覆盖上文旧的“忙碌一律409”和“接收即processed_at”描述。Qoder的忙碌409属于另一平台合同，不作为OMA的排队合同。

`normalizeInputEvent` 将 `user.message` 的初始 `processed_at` 设为 null。事务提交后，`publishSessionEvents` 必须广播该未处理版本，不能因 `ProcessedAt` 为零值而跳过。该发布发生在 `QueuePublicSessionEvents` 投递之前。后续处理确认仍通过既有路径广播同一 ID 的时间戳版本；实时 SSE 保留两次投递，客户端按 ID 升级确认状态，不能按 ID 丢弃第二版或重复计为两条消息。原始内容和线程归属保持不变，最终history仍是一条消息的最新状态。

排队版本与处理版本共用现有session fanout、workspace/session路由及连接线程过滤，不新增数据库行、消息ID、跨租户广播或模型调用。此修正针对已连接的实时SSE，不合成历史 null 帧。待处理事件可作为 SSE 重连锚点，公开历史在确认后才返回该事件。

普通回归 `TestQueuedUserMessagePublishesNullThenProcessedSSE` 覆盖fanout、Hub、连接接受和SSE序列化的两版同ID事件。外部 `CHAT-ACK-005` 在Bash运行时发送第二条消息，校验同ID原始null先于时间戳、最终history归并一致、任务完成及清理；send响应null不替代原始SSE证据。


### 工具确认后迟到的 requires_action 报告

Worker 状态转换为公开工具暂停报告时，必须携带当时待确认工具的公开 `event_ids`。公开状态事务随后根据当前待确认请求校验报告。工具确认已投递并清除请求后，迟到的带工具ID报告没有待确认请求支撑，必须丢弃，不得降级为 `idle/end_turn`。线程级工具暂停须有本线程待确认请求，会话级工具暂停须有当前待确认请求。

保留没有工具ID的 Worker `requires_action` 分支。这包括 CMA 自托管环境无法完成工作项而暂停、没有客户端工具确认可回答的故障。工具暂停和这类故障暂停不能混用，不能仅因为当前没有待确认工具就把所有暂停报告丢弃。

回归覆盖公开状态转换保留一个或多个工具ID、确认后迟到报告、其他线程仍待确认、有效线程/会话暂停、正常结束及自托管无工具暂停。外部 CHAT-STATE-002 必须观察 `requires_action`、公开确认、工具结果、最终回复，然后才出现自然 `idle/end_turn`。
