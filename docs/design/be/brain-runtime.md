# 沙箱外 Agent 与 CCRv2

当前执行端为 `oma-brain-dsh`。Go 后端负责准备 Code Session 并接受执行端领取，执行端通过原有 CCRv2 完成注册、输入接收、模型代理、工具审批、事件持久化、状态更新和心跳。后端没有独立的 Brain assignment 表或完成状态补丁；领取状态保存在 `code_sessions` 行上。领取接口、状态机、并发与测试的完整设计见 [Brain Worker 领取](brain-worker-claim.md)。

本地在仓库根目录运行 `just restart-brain`，复用 `oma-brain-dsh/scripts/restart.sh`，先构建，再停止当前 Brain 目录启动的 Bun 入口进程，并在前台启动新进程。构建失败时保留旧进程，旧进程未能在 30 秒内退出时取消重启。

## DSH 版本与文档基准

Brain 的直接 DSH 依赖与控制台轨迹视图的 7 个直接 DSH 依赖统一固定为 `0.2.2-alpha.2`，Cordis 固定为 `4.0.6-alpha.1`，满足上游 `~4.0.6-alpha.1` 的 peer 约束。两个应用各自提交 Bun lockfile，传递的 DSH 包也必须解析到同一发布版本；不能用 `latest`、`next` 或版本范围替代精确依赖。

官方发布标签为 `dsh-v0.2.2-alpha.2`，文档固定到提交 `f3803c96974ad4a94195fb97e5c637e9c2a3afe3`：

- [架构与插件组合](https://github.com/deepseek-ai/deepseek-harness/blob/f3803c96974ad4a94195fb97e5c637e9c2a3afe3/docs/architecture.zh.md)。
- [核心运行时与 Agent 生命周期](https://github.com/deepseek-ai/deepseek-harness/blob/f3803c96974ad4a94195fb97e5c637e9c2a3afe3/docs/subsystems/core.zh.md)。
- [子系统文档](https://github.com/deepseek-ai/deepseek-harness/blob/f3803c96974ad4a94195fb97e5c637e9c2a3afe3/docs/subsystems/README.zh.md)，包括 Session、持久化、压缩、工具、子 Agent 与遥测。
- [配置目录](https://github.com/deepseek-ai/deepseek-harness/blob/f3803c96974ad4a94195fb97e5c637e9c2a3afe3/docs/config-catalog.zh.md)。
- [Session 格式与发布状态](https://github.com/deepseek-ai/deepseek-harness/blob/f3803c96974ad4a94195fb97e5c637e9c2a3afe3/docs/session-format-status.zh.md)。

从 `0.2.1-alpha.2` 升级时，JSONL 持久化入口改为 `import * as JsonlPersistence`，通过 `ctx.plugin(JsonlPersistence, config)` 挂载上游模块；不再依赖已移除的默认类导出。服务仍通过 `ctx.sessionPersistence` 使用，消费者继续在注入作用域中完成关闭。Session 写入格式仍为 V4，OMA 的 Header/Event 复制、审批与恢复合同不变。OTLP instrumentation scope 的版本从已安装 `dsh-session/package.json` 读取，模块和独立二进制都使用实际打包版本。

从 `0.2.1-rc.4` 升级到本次 alpha 时，`dsh-tools` 只保留工具注册与分派，原生执行由新增的 `dsh-tool-executor-native` 插件提供；内核依次挂载两者，删除已移除的 `mode: "native"` 配置。程序化调用改用 `tools.execute({ calls: [...] })`，每个调用包含原始 JSON 字符串参数，结果从 `results[].result` 读取。OMA 的工具审批、参数验证和持久化屏障继续由原有 hook 执行。

模型选择通过 `agent.model.select({ provider, model })` 写入原生 `model/selection` 事件，必须在 step 准备前完成。`agent/request` 只配置当前已选模型的预算，不再覆盖路由。Worker metadata 仍是 OMA 恢复模型选择的来源；打开原生日志后重新应用该选择，使远程配置优先于历史最后一次请求。新版切换模型的压缩检查要求 adapter 提供上下文容量，生产 adapter 继续读取 OMA 模型配置。

普通 `sessions.fork()` 不再自动设置 `parentSession`；独立 fork 不归入父 assignment 的遥测。OMA 子 Agent 创建路径继续显式写入 `parentSession`、`origin: "subagent"` 和 delegation depth，并沿该关系选择凭证。Session writer 仍为 V4，但新增事件不代表旧运行时可读取新日志；启用新版本后不保证直接降回 `0.2.1-rc.4`。这是 alpha 发布，真实模型、沙箱和跨实例行为仍需单独集成验收。

升级验收运行 Brain 的 `bun run typecheck` 与 `bun run verify:executable`，后者构建模块和独立二进制，并用本地协议 fixture 执行普通单测；前端运行 `bun test`、`bun run build` 和根目录的 `just web-format-check`。原生轨迹的 host 合同、主题来源与浏览器 fixture 见 [UPSTREAM.md](../../../web/src/features/observability/trajectory/UPSTREAM.md)。根目录继续运行 `just test`、`just duplicates` 与 `just complexity`。这些检查不代表真实模型、沙箱、外部存储或跨实例集成验收；`verify-be` 仍需用户另行明确要求。`verification/` 中的历史报告与指纹不随升级改写。

## 时间上下文插件扩展

`src/plugins/time-context.ts` 组合原生 `@deepseek-ai/dsh-time-context`，复用采样、时区、刷新调度和会话投影。先加载原插件，再注册 `prepend: true` 的 `agent/pre-step` 中间件；等待 `next()` 返回后，只为新生成的 `source.kind=time-context`、`form=snapshot` 消息增加简短提醒标签和边界说明，同步转换content与source.sections，然后交给DSH入日志。拒绝或取消的step原样返回。普通用户内容不按正文标签或时间模板识别。

包装属于持久消息本身，编码器直接转换content；恢复和重试不再次包装历史，动态时间保持user角色，system提示词没有插件专属规则。原生插件默认十分钟刷新机制保持不变。已有裸时间历史不会被此扩展追溯改写；新快照才包含边界。实现与验收范围见[时间上下文插件扩展](time-context-user-projection.md)。

DSH 内核尊重显式设置的 `DSH_HOME`，并将配置路径归一为绝对路径；未设置或为空时，源码与模块构建默认使用当前应用目录的 `.dsh`，即 `oma-brain-dsh/.dsh/`，不依赖启动 cwd。独立二进制默认使用实际可执行文件所在目录的 `.dsh`，不使用构建机器路径或 Bun 虚拟文件系统路径。显式相对路径按启动 cwd 解析，支持 `~` 家目录前缀。附件与缓存使用该 home，已有数据不自动迁移。

会话主存储由直接注册的 `JsonlPersistence` 管理。路径优先级为 `OMA_BRAIN_TRANSCRIPT_DIR`、已解析 `DSH_HOME` 下的 `transcripts/`、应用默认 `.dsh/transcripts/`。通过重启脚本启动且未覆盖配置时，仍位于当前 checkout 的 `oma-brain-dsh/.dsh/transcripts/`。嵌入 bridge 可传 `localRoot`，未指定时使用隔离临时目录。

启动领取器前创建并探测 DSH_HOME、附件目录和 transcript 根目录。探测实际创建独占临时文件，写入并 fsync、重命名后清理，不只依赖 access 权限位。探测不创建可能被 JSONL 枚举误认为项目目录的临时目录。非法路径、只读或其他 I/O 失败以带设置名、解析路径和错误码的 ConfigurationError 拒绝启动，不发出领取或注册请求；已有目录权限不被修改。测试覆盖不同 cwd、显式 home、只读/非目录路径、探测清理，以及从不同 cwd 启动的独立二进制。

## 私有持久化写入类型

DSH 日志统一使用 `type: "dsh_log"`，`data` 原样保存原生 `SessionHeader` 或单条 `SessionEvent`，不再增加 `dsh_header`、header/event 包装、sessionId、inherited 或额外的记录分类字段。私有 payload 不使用 subtype；后端私有事件入口增加该 type，原有 transcript 类型继续保留，公开事件入口不增加该类型。后端只解析顶层路由与身份字段，data 保持原始 JSON。`CcrPersistArgs` 将 type 与 data 类型关联，由客户端和后端接口共用；类型回归由 `oma-brain-dsh/tests/ccrv2-persistence-types.test.ts` 配合 `bun run typecheck` 验证。

本地创建和追加只通过原生 JSONL；独立 `CcrReplication` 在后台读取并上传本地尾部。远程创建时先确认原生 Header，再上传逐条 Event，每条 payload 只包含一个原生对象。HTTP 上传器继续通过请求的 events 数组合并上传，保留队列容量、顺序、重试和确认约束。复制器等待本次所有事件确认后推进已复制前缀；部分确认后失败时重试沿用各事件身份。本地 append/flush 不等待远程，远程失败在后台重试。工具执行、公开事件发布、后续模型请求与输入 ACK 前显式等待本地日志及远程确认。

日志格式版本直接使用原生 Header 的 version，恢复时由 DSH assertVersion 校验，不写额外的 schema_version。恢复使用原生 seq 字段识别 Event，其他日志记录按 Header 校验；先读取 Header，再逐条校验 Event 的类型与序号连续性。相同 seq、相同内容的重复记录只应用一次，不同内容则报错。当前仍不支持 fork，内存 inherited 固定为 0，不写入原生对象。会话恢复直接使用 DSH `agents.resume()`，不再保存 BrainState、逐调用阶段或工具结果副本。本次不兼容旧批次和额外包装格式，不提供迁移或回滚读取兼容。

私有事件 UUID 不哈希完整 data。Event UUID 为 `dsh_log:<code-session-id>:<dsh-session-id>:<seq>`，Header UUID 为 `dsh_log:<code-session-id>:<dsh-session-id>:header`。ID 各部分使用 encodeURIComponent 编码。主线程的 DSH Session ID 使用 code-session-id，子线程使用传输层 agent_id；Header 的 Session ID 使用原生 id。传输层保留 uuid 和 agent_id，不将其注入 data。读取子线程历史时以 agentId 选择 subagents 私有流，并按返回记录的传输层 agent_id 过滤每一页结果，再将原始 payload 交给恢复逻辑，避免不同子线程相同 seq 相互混淆。Brain 统一使用 DSH 原生 subagent，在根日志写入 `plugin:oma/subagent-runtime` 固定会话归属，并用 `plugin:oma/input-completion` 区分父 agent 的单个 turn 结束与包含子任务的整个输入完成；它们仍走同一 Header/Event 复制链，不引入独立远程状态表。恢复与终态合同见 [子智能体委派设计](subagent-delegation.md#dsh-原生-subagent-委派)。同一 Event 的身份不受 flush 分组或 JSON 属性顺序影响，入队前 JSON 快照和 HTTP 确认行为保持不变。

ccrv2-client.test.ts 覆盖原生对象直存、单事件身份、跨页子线程隔离和重试稳定性。local-transcript.test.ts 覆盖原生可忽略扩展保留、必需未知事件拒绝和 Header 规范化与直接使用原生 JSONL 一致；ccrv2.test.ts 覆盖 Header 与 Event 直接保存和恢复，拒绝不支持的 Header 版本、缺失 Header、序号缺口及冲突事件。session、subagents 和 crash 测试覆盖持久化顺序、子线程恢复和工具结果不重复执行。

## 本地主存储与异步复制

模型流中断后，DSH 会以 `assistant/message` 的 `interrupted: true` 保存已经收到的文本前缀。该记录保留在原生日志中，供恢复和上下文使用；Brain 不再把它投影为新的公开缓冲消息。模型代理已经负责公开请求的输出及取消结束事件，重新投影这个前缀会在 `span.model_request_end` 后产生没有所属开放请求的消息。普通完成消息的投影和已经发布的预览保持原有路径；主线程和子线程采用相同规则。

`JsonlPersistence` 直接拥有 sessionPersistence 服务、固定 session 路径和原生 session.lock。每次领取后的首次打开都先读取并校验远程历史，再获取本地原生写锁对账，同一领取代内不重复对账。本地缺失则补齐 Header/Event；本地是远程前缀时追加远程尾部，再交给 agents.resume；本地领先时保留本地尾部并异步上传。历史或 Header 不一致且互不为前缀时直接报错并停止恢复，保留原 session 路径和日志内容，不自动移动、覆盖、拼接或重建。远程缺失时保留并上传已有本地日志；远程读取失败、记录损坏或本地锁冲突时不恢复执行，保留本地文件。没有本地盘的新实例只能恢复远程已确认前缀，未复制的普通尾部依赖保留原磁盘。

冷恢复会把候选远程记录写入独立临时原生 JSONL 实例，关闭 writer 后用新 reader 回读，完整校验跨事件生命周期关系，通过后才修改本地文件。临时文件始终释放并清理；序号连续但回合关系非法的远程历史同样不能触发本地修改或追加。

复制器首次校验前缀后维护已确认 seq，通过 session/created、session/event 更新活动 Session 的增量视图。检查点先固定本次事件边界，再逐个等待本会话及其子线程的原生 `sessions.flush(session)`，只上传该边界内的新尾部，不能把 flush 期间追加但未确认落盘的事件提前上传。不重复打开或扫描 JSONL，也不再比较或深拷贝已确认前缀。无变化的预览帧只等待已有确认。直接操作原生 handle 而没有 Session 事件时，按 revision 检测变化再读取未缓存后缀。缓存随 forget/关闭清理。后台复制同样只等待目标 Session 的持久化屏障，不调用服务级全局 flush；本会话的落盘失败仍阻止其上传和远程确认，其他会话的失败不阻塞本会话。复制器自身触发的 flush 不重复安排后台任务。直接操作原生 handle 的 append 已经完成耐久写入，复制器按落盘 revision 读取，不替调用方刷新其他 writer。

lease/epoch/认证终止会 fence 主线程及所有子线程，旧任务不能采用新一代凭据。关闭等待原生结果复制确认及队列 drain，再释放领取。没有自动保留期限或清理任务，磁盘回收由部署管理；旧格式与旧 Brain receipt 需要显式迁移，不能拼接。

```mermaid
sequenceDiagram
    participant D as DSH
    participant L as Native JSONL
    participant R as CCRv2 replication
    D->>L: Append Header/Event
    L-->>D: Local completion
    L->>R: Background tail upload and retry
    D->>R: Checkpoint before tool/publication/ACK
    R-->>D: Remote confirmation
    D->>D: Continue execution
```

## 启动与多节点恢复

```mermaid
sequenceDiagram
    participant R as Environment Runner
    participant C as OMA API / CCRv2
    participant D as DSH
    R->>R: 领取 Environment Work
    R->>C: Create / RecoverManagedAgentCodeSession
    R->>C: DispatchWorker 置位 worker_claim_requested_at
    C-->>C: Core NATS oma.brain.work.available 唤醒长轮询
    D->>C: POST /v1/code/brain/claims（fleet token、X-Worker-ID）
    C-->>D: session ID、新 epoch、ingress token、model token
    D->>C: worker/register
    D->>C: GET /v2/sessions/{id}
    D->>C: 恢复私有事件并连接输入流
```

Runner 在 brain 模式下把 `metadata.config.worker_transport` 写为 `claim`，创建或恢复 Code Session 后调用 `DispatchWorker`，只置位领取请求，不下发凭据。DSH 以部署级 fleet token（`code_session.brain_claim_token_file`，brain 模式必填）长轮询领取；一次领取在同一事务内锁定一行、推进 epoch、替换模型凭据 hash 并写入领取者与 30 秒领取期限，提交后签发带 epoch 的 ingress JWT。JWT 验证只检查签名、claims 和请求路径绑定，不因 owner 切换导致 epoch 变化而判定 token 无效。资源读取校验会话与租户归属；注册、心跳、状态与事件写入、工具调用、代理和流订阅在执行授权阶段检查当前 epoch，旧 owner 返回 `409 conflict_error`。写入携带的 epoch 必须匹配签名 claims，数据库事务继续执行 epoch fence。凭据只出现在这一个 HTTPS 响应里，因此同一 epoch 只有一个持有方，不再依赖消息中间件的投递语义。

可领取条件：`worker_transport = claim`、Code Session active、领取期限已过，租约为空或已超过宽限期，并且存在领取请求或公共会话处于 `running`/`rescheduling`。因此首次启动、执行端崩溃和空闲后收到新输入都走同一条件；idle 会话租约失效后不会被领取。`EnvironmentWorkMapper.ClaimNext` 领取云环境的 queued Work，以及已确认但尚无活动 Code Session 的自托管 Work；Brain 执行端崩溃恢复由 HTTP claim 处理，不再由 Work 轮换凭据。

`claim` transport 的租约为 20 秒加 10 秒宽限，其他 transport 保持 60 加 10 秒；register 和 heartbeat 按 Code Session 的 transport 选择参数，领取 SQL 用同一宽限期判断租约是否失效。注册在同一事务内清除领取请求与期限；worker 事件流连接时把连续领取失败次数归零。准入失败时 DSH 调用 release：临时性失败按次数指数退避，连续 5 次领取都没有完成准入时（约 155 秒），后端发布 `session.error` 和 `session.status_idle(retries_exhausted)` 并停止重试；任务信封、会话配置或 assignment 校验失败属于永久性失败，DSH 以 `permanent` 原因 release，后端立即发布同样的事件。DSH 正常退出时先排空：停止领取，拒绝新的 Bash/Write/Edit/外部 MCP dispatch（返回 "Brain worker is shutting down; the tool was not executed." 的工具错误，不记录派发阶段），Read/Glob/Grep 在排空窗口内仍允许执行，保持原有最多重试一次的行为，且不计入副作用调用的排空等待；它们仍参与活动 keepalive，并会在随后统一取消会话时停止。排空在 `OMA_BRAIN_SHUTDOWN_DRAIN_MS`（默认 20 秒）内等待已 dispatch 的副作用调用记录结果；超时仍未完成的会话以 `{kind: "hook", reason: "oma-worker-shutdown"}` 取消本轮，由 DSH 记录中断工具结果并以失败结果结束本轮，等待至多 5 秒收尾，不把会话阻断；进程强制退出时限为排空时长加 8 秒。随后 release 准入中的领取和仍有活跃 turn 的会话，使其他进程立即接管；关闭空闲会话时以 `idle` 原因只清除租约，之后的新输入可以立即被领取；崩溃时等待租约与宽限期过去。耗尽与永久失败都推进 epoch，失败公开后旧凭据无法再注册。

Brain 会话收到新输入时不再通过 sandbox 续期路径延长 worker 租约或安排 Work 恢复；沙箱由工具调用提交入口按需准备。

### AskUserQuestion 与 requires_action 跨重启恢复

当 Brain 在等待 `AskUserQuestion`（或确认审批）期间发生重启、SIGTERM 或崩溃时，服务端和 DSH 以现有公开 `session_events`、待审批元数据、epoch 租约与私有 DSH 日志为唯一事实来源完成恢复，不新增公开 `/v1` 契约或数据库迁移：

- **在线交接与唤醒**：用户提交工具确认、`user.custom_tool_result`、`user.tool_result` 或未结案中断时，`insertSessionEventsTx` 在提交公开事件的同一事务内先为活跃 `claim` 会话登记领取请求（防止提交后、发布前进程崩溃导致离线会话死锁）；随后 `sendToolDecision` 在 `claim` 模式下设置唤醒标记，`publishControlResponse` 在行锁内按规范公开 ID、请求 ID、provider call、事件类型与归一化线程归属重新校验待审批条目，不因并发 `worker_epoch` 递增而误拒，若待审批键已被快路径恢复结案且对应输入事件已落库结案则幂等返回成功，同时保留自动策略决定的严格 epoch 校验。转发 `control_request`/`interrupt` 时单独触发唤醒，若目标线程已在更新的 `user.message` 轮次则跳过过时中断发布；成功发布后的同一行锁事务中按中断事件创建时间仅清除目标作用域中不晚于该中断的待审批键，并按实际被移除的 `request_id` 清理 `worker_requires_action_details`，避免误清其他线程或后续轮次的新审批。
- **停靠释放与关闭抑制**：SIGTERM 时 DSH 在取消前快照仅等待用户确认的会话（`parkedOnApproval`：存在 `confirmation` 审批、无在途派发或模型请求、无未暂停子线程），停止后以 `idle` 释放领取（活跃工作仍以 `shutdown` 交还）。`CcrSession.stop()` 显式标记停机状态，抑制延迟取消（`SHUTDOWN_CANCEL`）导致的审批 `finally` 状态覆盖及 `afterRun`/`replay` 提前完成、发布与 ACK，同时保留底层持久化/租约异常并拒绝 `receive()`。
- **离线恢复接口与单次续跑**：Worker 专用只读端点 `GET /v1/code/sessions/{code_session_id}/worker/question-result?worker_epoch=N&call_id=X`（`Cache-Control: no-store`，严格校验当前正 epoch 与租户/会话归属）按已持久化的主线程 `agent.custom_tool_use` 锚点统一支持 `AskUserQuestion` 与合法自定义工具名恢复（即使后续 `POST /v1/sessions/{id}` 已移除该工具也能取回已接受的结果），暴露回答内容块、`is_error` 与输入窗口内中断标记，对 `RequestOAuth` 及保留/非自定义工具名严格返回 `not_requested`，还原外置大对象失败返回非 2xx；`is_error: true` 且内容为空时按工具区分 `"User declined to answer."` 与 `"Custom tool execution failed."`。DSH 在发送自定义工具 `control_request` 前向会话日志持久化并复制 `plugin:oma/custom-tool` 锚点记录，并在工具执行返回 `INVALID_ARGS` 时持久化并复制 `plugin:oma/tool-args-error` 记录，使恢复直接消费原始校验结论而不依赖重启后的当前工具快照；`SHUTDOWN_CANCEL`（`deferToolResults`）期间不再为未启动调用伪造 `tool/call`，保持 `maxParallelToolCalls: 25` 基准不变。根会话 `agents.resume()` 前仅将 `AskUserQuestion` 或已落盘 `plugin:oma/custom-tool` 锚点的开放调用视作外部自定义工具：任一仍为 `pending` 时若存在运行中子线程先修复并发布子线程空闲状态再停靠（零部分写入），随后抛出 `SessionParkedError` 并通过 `retireIdle` 释放 `idle` 且不写根状态或打开入站流；全部落定后按实时相同 `validatedExternalToolResult`（允许空 `content: []`）、校验与错误兜底逻辑写入 `tool/result`，对已落盘 `plugin:oma/tool-args-error` 的兄弟调用直接写入 `ToolArgsError`（`INVALID_ARGS`）且不查后端。若开放步中所有已启动调用均已验证结案且仍存在确认未启动（无 `tool/call`）的剩余调用（例如排他屏障后或超出 `maxParallelToolCalls: 25` 并发上限的兄弟调用），`agents.resume()` 延后关闭开放步，由 `runRecoveryContinuation` 先通过真实工具执行器按序续跑剩余未启动调用（保留用户中断与停靠关机语义，绝不重放已启动的不确定调用），全部结案后再关闭步骤并续跑一次模型请求；若期间发生中断或不可续跑条件则立即以 `interruptedTurnClosers` 闭合开放步。`beforeModelRequest` 在实时和恢复回答后均强制先复制 `step/start` 再发模型请求；重投或未匹配的 `control_response` 仅确认不提前写 `idle`。缺失 `oma_published_events` 水位时推迟到 `runtime.open()` 之后仅对未完成输入（无 `plugin:oma/input-completion`）补发未发布后缀，不重复发布已完成输入。

## 活跃会话输入

遵循 CMA 的输入队列契约：正常 running/rescheduling 时接收 `user.message`，不再返回忙时 409；同一请求也可以提交多条消息。输入在已有 `session_events` 中持久化，排队期间 `processed_at` 为 null。迁移 80 恢复该列可空，不增加表。

投递复用 CCRv2 和 JetStream。两个 consumer 均不显式设置 `MaxAckPending`，使用 NATS 服务端默认值；当前 NATS 2.14.6 默认为 1000。保持按序逐条拉取，控制回复通道仍单独投递。不能再以 `MaxAckPending: 1` 把追加输入阻塞到当前 turn 完成。每次接纳输入后，只将本次收到的事件通过既有 CCRv2 投递路径发布到 NATS，复用稳定事件 ID 去重；不扫描或补投数据库中其他尚未处理的消息。同一批输入保留请求顺序，跨请求按 NATS 实际接收顺序交付。数据库提交与 NATS 发布之间仍无 outbox，不新增发布失败的恢复机制。DSH 将普通输入接到现有 `consumeInbound` 的串行任务链，每条输入分别调用 `receive` 并启动独立 turn；当前 turn 的工具调用、文本回复、持久化、结果发布与投递确认完成后，才开始下一条输入。不再提前调用 steering，也不让下一条输入进入当前 turn 的工具后续请求。控制输入保留独立任务链，因此排队不会阻塞 `user.interrupt` 或工具审批。Worker 收到消息即报告 `received`，轮到该消息执行时才报告 `processing`；每个 turn 在原生终态和公开结果确认后确认自己的输入。已有 pending 映射合并队列内的重复投递，原生用户消息身份防止重投再次执行。未完成投递继续由 JetStream 保留，异常恢复沿用当前 turn 的不重放策略。不保留旧 Worker 执行快照兼容。

```mermaid
sequenceDiagram
    participant Input as CCRv2 input
    participant Queue as DSH task queue
    participant Agent
    Input->>Queue: A received
    Queue->>Agent: Run A
    Input->>Queue: B received, queued
    Agent-->>Queue: A answer and turn completion
    Queue-->>Input: Persist, publish, acknowledge A
    Queue->>Agent: Run B with completed A history
    Agent-->>Queue: B answer and turn completion
    Queue-->>Input: Persist, publish, acknowledge B
```


DSH 开始模型执行前等待首个 `processing` 回执确认；后端通过已有 ACK 引用定位公开消息，写入一次处理时间并首次向 SSE 发布该消息。`processed` 回执兼容没有单独发送 processing 的执行端。排队期间的消息只出现在提交响应和历史中，SSE 实时投递及游标重放跳过尚未处理的消息，避免要求客户端合并同 ID 的不同载荷。CMA 文档明确规定排队期间 `processed_at` 为 null，并示范按 ID 去重；只在处理时发布是本实现据此采用的兼容策略，并非文档明示的推送时机。重复回执不重复修改时间，消息正文和大对象引用保持不变。

队列非空时，前一轮的普通 `idle/end_turn` 不结束公开会话；最后一条处理完成后才公开 idle。处于 `requires_action` 或 `budget_reached` 暂停时，新消息返回 400，仍需先提交相应工具结果或解除预算暂停。显式中断继续保留 `user.interrupt`，公开 stop reason 为 `end_turn`，不添加取消提示消息。

用户消息可以包含 `image` 和 `document` 块。服务端投递前把内联内容和 Files 引用物化为会话私有文件；Brain/claim 模式的 URL 图片先由后端下载并走同一物化路径。Brain 将 file_id 图片读取并归一化为远端存储支持的原生 DSH image，AI SDK 适配器按模型图片预算生成内联变体，参与能力投影、计量及 offload；base64 图片走同一路径。Brain 不再定义 oma-image，旧日志不兼容；oma-document 保持代理展开语义。私有日志只保存引用，本地图片缓存不是恢复依赖。详见 [消息附件](message-media-attachments.md) 与 [远端图片附件](brain-image-attachments.md)。

本地测试覆盖并发提交、批量及大消息、处理时间、暂停拒绝和队列排空，以及工具执行中追加多条输入时的回合隔离、完成顺序、重复投递去重和控制通道独立处理；真实模型的 `session-active-input` 用例需单独运行验证。

## 会话配置

启动数据统一放在 `code_sessions.metadata.config`。公共 `GET /v2/sessions/{id}` 返回 `{ "session_context": { ... } }`。执行端必须从 `session_context` 对象读取以下字段；缺失或非对象的响应应拒绝启动：

- `cwd`、`model`、`model_effort`、`system_prompt`、`custom_system_prompt`、`append_system_prompt`。`model_effort` 仅在会话 Agent 快照含合法 `model.effort` 时出现，取值为 `low`、`medium`、`high`、`xhigh` 或 `max`。Brain 把它写入启动配置。服务端通过统一解析器按该路由的 `(upstream_model_id, api_backend)` 发布 `efforts` 字符串数组：命中人工目录时发布精确子集，未命中或未配置目录时发布 5 档透传列表 `["low","medium","high","xhigh","max"]`（永不发 `[]` 或 `null`），且不设默认值，因此只有显式选择才会进入请求。Messages 写成 `output_config.effort`，Chat Completions 写成 `reasoning_effort`，Responses 写成 `reasoning.effort`。档位不在列表里时，请求不带该参数；省略时不改写提供商默认。当携带 `reasoningEffort` 的请求收到上游 HTTP 400/422 明确拒绝 effort 参数时，Brain 不重试也不静默降级，直接以 `UNSUPPORTED_EFFORT` 结束本轮，并向用户输出包含模型引用、协议后端与档位名的安全可操作提示（不泄露上游原始响应体或凭据），而不吞为通用失败兜底；无关 400/422 仍按普通 `HTTP_ERROR` 处理。会话 `model` 覆盖会整体替换模型对象，因此覆盖里省略 effort 不会保留智能体原来的级别。档位在 step 开始前通过 `model.select()` 写入；`agent/request` 不改已经确定的档位。每次用户输入开始前先按当前目录重选。`set_model` 同样按新模型目录重选：仍列出原档位就保留，否则后续请求不带该参数。同一次 step 内目录刚拿掉已选定的档位时，这一次请求仍发送进入 step 时的档位，模型信息暂时仍声明该档位，避免这一步被拒绝。请求回调先固定本次正文，再记录下一步的选择。
- `runtime_skills`：Skill 名称、描述、固定版本及沙箱内 `SKILL.md` 路径。Brain 的 OMA Skill provider 通过内部 Session Skills 接口读取相同快照，以 DSH 原生 `skill` 工具加载；目录以持久化 user-role 消息发布，不进入 system prompt。详见 [Skill 运行时](managed-agent-skills-runtime.md)。
- `runtime_tools`：从 Session 固化的工具配置解析出的内置工具白名单，使用 DSH 工具名。禁用工具不列入，需审批工具仍列入；没有内置 toolset 时返回空数组。
- `custom_tools`：仅对主线程从当前会话快照解析出的 `type: "custom"` 客户端工具数组（`{ name, description, input_schema }`，无自定义工具或子线程请求时恒为空数组 `[]`，Brain 缺省兼容 `context.custom_tools ?? []`）。DSH 仅在根会话挂载独立插件并直接调用 `ctx.tools.register(...)` 原样透传 `input_schema` 给模型，不调用 `defineTool()` 或 `@deepseek-ai/dsh-tools` 的 `validateJsonSchemaValue`（避免拒绝 `type: ["string", "null"]`、`minItems`/`maxItems` 等标准 JSON Schema）；描述长度与 Go 一致按 Unicode 码点数（`Array.from(description).length`）校验，注册前拦截与已注册工具的大小写冲突，声明 `isConcurrencySafe: () => true` 并在 `execute()` 入口先按开放式 JSON Schema（含 `required`、`type` 联合类型、`properties`/`patternProperties` 与 `additionalProperties: false`、`prefixItems`/`items`/`minItems`/`maxItems`）校验入参，非法调用直接抛 `ToolArgsError`（零幽灵 `control_request`），配合 `maxParallelToolCalls: 128` 并行挂起多个自定义工具与问卷调用（不做跳过 schema 校验的投机 prefetch），使用 `finalizeContent` 保持实时与重启恢复错误正文一致，并在 `oma_refresh_tools: true` 时随 `GET /v2/sessions/:id` 热更新。
- `subagents`：由会话 Agent 快照中的固定版本引用解析出的子 Agent 定义及工具权限。
- `runtime_tools`：主 Agent 启用的沙箱工具名，按与权限执行相同的规则从会话 Agent 快照计算；缺失时注册全部沙箱工具。
- `runtime_tool_permissions`：以沙箱 MCP 工具名（`bash`、`read`、`write`、`edit`、`grep`、`glob`）为键的策略表，值为 `allow`、`ask` 或 `deny`，由 Go 用与 `can_use_tool` 审批相同的 `resolveAgentToolPermission` 从当前线程的 Agent 快照计算。 API 的 `auto` 策略在这个运行时提示表中映射为 `ask`，表示必须把调用交给 Go 原有自动权限引擎判定，而不是本地放行或预先创建用户确认；服务端仍从真实线程快照解析 Automatic 标记、真实用户意图和实际审批结果。不得将 `auto` 原样下发给仅接受三态提示的 Brain，或将其映射为 `allow`。创建时写入 Code Session 的表仅用于启动；`session_context` 每次读取最新 Session 或子线程快照重新计算权限，包括创建时未带权限表的旧会话。DSH 在每次模型请求前读取该上下文并更新权限表。自托管会话不下发本地放行表，所有调用都通过后端审批和外部结果路由。读取或校验失败时不发送模型请求，不沿用旧的放行结果；响应缺失该字段时清空本地表，所有工具走审批请求。会话只允许在 idle 时更新工具策略，因此下一轮模型执行前即可应用 `allow` 改为 `ask` 或 `deny` 的变化。
- 原有 `outcomes` 和 `mcp_config`。DSH 目前不使用这两个字段：执行端只连接 Go 构造的沙箱 MCP（`/v2/ccr-sessions/{id}/sandbox/mcp`），不连接 `mcp_config` 中的用户 MCP 服务器，因此 Agent 上配置的 `mcp_toolset` 在 brain 模式下不可用，也不执行 outcomes。这是当前的范围限制，扩展时可复用沙箱工具的 `RemoteTool` 与网关转发模型。

创建 Code Session 时，Go 对 prompt、Skill 和子 Agent 字段按 schema 解析，拒绝类型错误；子 Agent 定义从固定版本快照解析后写入配置。MCP 声明、outcomes 与未识别扩展字段在 JSON 边界原样透传，避免改写第三方字段或高精度数字。

系统规则按稳定性分层组装，详见 [agent-system-prompt](agent-system-prompt.md)。`append_system_prompt` 由 Go 按 Environment 的 `networking` 与 `packages` 渲染。Memory 目录来自已解析的挂载资源，通过公共 `memory_catalog_prompt` 字段单独提供给执行端，DSH 将其放在 Agent 指令之后的会话层。Skill 和子 Agent 配置在创建 Code Session 时固定，凭据恢复不重新解析，因此不会因 Agent 或 Skill 更新而漂移。

DSH 在本地把公共配置转换为运行时对象，并根据 OMA_API_URL 构造工具调用接口。Go 提供会话上下文。

## 惰性沙箱

已注册工具的权限预检挂在每个运行时可并发的 `tools/execute` 包装层，在工具定义校验与执行前调用现有 Go 权限桥，覆盖普通工具、外部 MCP 与内部委派工具。未知工具在 `tools/pre-execute` 入口报告不可用，后端直接拒绝，不进入用户审批等待。不能在已注册工具的串行预调度阶段等待审批，否则会阻止同一批并行工具发起各自的审批。后端仍是公开调用事件的唯一发布者。`ToolExecution` 复用同一 bridge、同一 call ID 的预检结果，不重复审批或发布。结果进入日志后释放预检缓存，轮次结束清空残留；缓存不是执行恢复依据，重启仍依赖持久日志和后端稳定事件 ID。内部委派工具仅在会话配置启用 subagents 时允许。旧 `send_to_agent`、`archive_agent` 已移除；统一加载官方 `subagent`、`list_agents`、`send_message`、`interrupt_agent`，后端按同一委派权限规则校验，子线程不获得再次委派权限。未知工具及运行时报告不可用的工具直接拒绝，不生成审批等待或伪造策略评估。预检不会创建沙箱，也不执行工具。调用事件和结果使用原有同线程稳定 ID 关联，线程消息事件继续保留。

```mermaid
sequenceDiagram
    participant DSH as DSH 工具分发
    participant Go as Go 权限与事件入口
    participant Tool as 工具实现
    DSH->>Go: 实际调用身份、输入、可用性
    Go->>Go: 判定权限并幂等发布调用
    Go-->>DSH: 权限决定
    DSH->>Tool: 允许时执行，复用预检结果
    Tool-->>DSH: 成功或错误结果
    DSH->>Go: 原调用 ID 关联结果
```

DSH 内嵌 Bash、Read、Write、Edit、Grep、Glob 的工具定义，按有效白名单注册。审批通过后，以 Code Session、线程与原生 call ID 提交持久调用。根线程使用 root，子线程使用真实线程 ID。服务端重新校验权限并按需准备沙箱，Manager 主动领取。完整协议见 [沙箱工具调用领取](sandbox-tool-call-claim.md)。

沙箱 Manager 的代理、Git 签名与工具领取使用绑定具体 sandbox_uuid 的 role=sandbox 凭据，生命周期独立于 Brain owner epoch。工具领取和结果入口逐次校验租户及沙箱生命周期，Worker 接口要求当前 owner JWT。

registerWorkerTask 将服务端 session_context.mcp_config 保存为 external_mcp_config，供外部 MCP 连接使用。内置沙箱工具通过领取协议执行。

Brain 宿主机上的外部 MCP 请求经现有 `/v2/ccr-sessions/{id}/mcp?mcp_url=...` 代理发送。后端校验当前 Session 身份与网络策略，并由 Vault 注入远端凭证。Brain 只向 OMA 发送当前 assignment 的 ingress token，不把该 token 发到远端 MCP。HTTP 和旧式 SSE 的每次实际请求都使用该通道，包括 SSE 返回的消息地址。已有同 Session named Tunnel 网关请求保持原路由。普通沙箱的远端连接仍使用沙箱 HTTP(S) Proxy/MITM。此适配不改写 `external_mcp_config`，不保存 Vault 秘密。

根会话在第一次模型请求前并行连接全部外部服务器并执行 `tools/list`，初始化耗时取决于最慢的服务器而不是各服务器之和；每个服务器仍各自使用下述发现超时。全部服务器结束后再按配置顺序上报失败、校验工具名并注册工具，因此模型工具目录顺序与 `session.error` 顺序不受响应先后影响。Streamable HTTP 使用 MCP SDK 的自动版本协商，旧式 SSE 使用 legacy initialize；SDK 聚合分页目录。当前外部传输支持 `http`、`streamable-http` 和 `sse`，不支持 stdio、WebSocket 或主机命令。配置缺失时保留原有无外部 MCP 行为。单个服务器连接或发现失败时关闭该服务器连接，发布 `mcp_connection_failed_error` 或 `mcp_authentication_failed_error`，其余服务器继续注册，下一次工具刷新时重新发现。非法配置、非法工具名或名称冲突会停止初始化并关闭全部连接；发现期间会话停止同样中止全部服务器并关闭连接。发现和调用保留服务器协议 headers，代理入口的 Authorization 使用当前 Session 凭据。后端删除入口凭据并注入 Vault 凭据。禁止自动跟随 HTTP 重定向，不将沙箱或模型凭据拼接到外部请求。

DSH 将发现的工具注册为 `mcp__<server>__<tool>`，服务器名中的 `.` 转为 `_`，远端调用仍使用原始工具名。拒绝服务器名归一化冲突及完整工具名碰撞，避免将权限或调用路由到错误服务器。显式配置为 `enabled: false` 的工具不注册；其他工具仍必须通过 Go 的实际权限判定，目录过滤不能替代权限检查。服务器名保留在带前缀的审批工具名中，Go 按现有快照解析原始服务器与工具身份，发布裸工具名的 `agent.mcp_tool_use`，关联结果按既有 CCRv2 转换成为 `agent.mcp_tool_result`。DSH 不自行重复发布一套公共 MCP 事件。DSH 从本线程的 `tool/call` 记录工具名，在对应 `tool/result` 的内部 `tool_result` block 中携带 `tool_name`；Go 在结果映射边界根据该身份选择 `agent.mcp_tool_result` 和 `mcp_tool_use_id`，引用与原调用相同的稳定公开事件 ID。内部 `tool_name` 不进入公开结果。内置工具继续使用 `agent.tool_result` / `tool_use_id`，无身份的旧 Worker 结果不从正文猜测 MCP 类型。调用身份按线程和 provider call ID 隔离，结果消费后或轮次结束时释放；恢复补发时从原生 assistant/message 和 tool/call 重建工具身份，不依赖进程内缓存或重放工具。失败与成功 MCP 结果使用相同关联规则，保留 `is_error` 和原始 content，不使用子 Agent 文本启发式过滤 MCP 文档中的 `agentId:` 或 `<usage>`。

外部工具复用 `ToolExecution` 的参数 schema 校验、审批后参数再校验和 DSH 原生日志检查点。它们不触发沙箱 provision；工具声明为串行执行。当前结果沿用 Brain 的文本结果边界，非文本 MCP content 不在本次支持范围内。MCP 返回 `isError` 时记录失败结果；外部 MCP tools/call 收到官方 SDK `ProtocolError` 的 `InvalidParams`（例如已删除的工具名）时，保留服务端错误文案并记录已知失败结果，允许模型及后续轮次继续，不记 unknown、不重放旧调用。其他协议错误如 InternalError 不据此推定执行结果已知；断流或超时作为原生工具错误返回，并明确提示先核实外部状态；Worker 崩溃时由 DSH 原生恢复补齐未知结果，不再阻断整个会话。外部 MCP 网关在处理入口设置 `X-Oma-Mcp-Not-Forwarded: true`：鉴权、策略拒绝、未配置的服务器，以及 `httptrace` 未观测到建立上游连接（`GotConn`）的失败（如连接被拒、DNS 失败、凭据注入被拒）都保留该标记；一旦建立连接，即使请求只写出一部分就失败也不带标记，响应丢失同样按未知处理。Tunnel 目标在命令进入队列前失败（目标无效、Tunnel 已归档或不存在、channel 无效、请求体超限、不支持的方法）时由 `tunnels.IngressHandler.ServeTunnel` 设置同名标记；`Enqueue` 开始后的失败，包括 `Enqueue` 本身返回错误，都保留未知语义。DSH 只在 `tools/call` 响应带该标记，或连接 OMA 网关本身被拒/无法解析（`ConnectionRefused`、`ENOTFOUND` 等）时，记录 `MCP tool call was not executed: ...` 的已知失败结果，不阻断会话、不重放；沙箱 MCP 对连接 OMA 网关失败采用同一判定。主动用户中断按下述本地中断结果收尾，不把本地取消当作远端停止确认。发现和列表请求超时为 30 秒，工具调用超时为 185 秒。网关会移除直接上游返回的 `X-Oma-Mcp-Not-Forwarded` 响应头，防止已转发请求被上游标记为未转发。会话过期后重新发起工具请求前，DSH 清除前次未转发证据，后一次请求的结果独立判定。

每个线程拥有自己的外部连接、发现目录、审批与结果记录器。固定子 Agent 从其版本快照解析 MCP 配置，自定义子 Agent 使用派生快照；子线程请求携带线程身份。释放线程或初始化回滚会关闭该线程的连接，关闭失败向上传递。恢复会话时重新发现目录，并沿用现有执行日志恢复规则，不重放已完成或结果未知的调用。当前目录是单次运行时快照，不订阅 `tools/list_changed` 热更新。

```mermaid
sequenceDiagram
    participant Go as Go session_context
    participant DSH as DSH root session
    participant MCP as External MCP
    participant Model as Model
    Go->>DSH: mcp_config → external_mcp_config
    DSH->>MCP: initialize / tools/list (all pages)
    MCP-->>DSH: tool schemas
    DSH->>Model: mcp__server__tool schemas
    Model-->>DSH: tool call
    DSH->>Go: can_use_tool (prefixed name + call ID)
    Go-->>DSH: allow / deny / updated input
    DSH->>Go: durable native tool/call and changed-argument notice
    DSH->>MCP: tools/call (original tool name)
    MCP-->>DSH: result
    DSH->>Go: durable native tool/result and public tool_result
```

`internal/codesessions/mapper_mcp_result_test.go` 覆盖成功/失败 MCP 结果、根/子线程稳定关联、普通工具回归及内容保留；`oma-brain-dsh/tests/tool-results.test.ts` 覆盖缺少调用身份、同 call ID 的跨线程隔离、身份消费与轮次结束清理。`oma-brain-dsh/tests/external-mcp.test.ts` 使用本地受控 MCP、模型和 CCRv2 服务覆盖注册配置保留、分页发现、多服务器并行发现及配置顺序注册与失败上报、发现期间停止、禁用工具、真实 SDK HTTP/SSE 传输、模型工具目录、原始参数与结果 ID、拒绝与非法参数不调用、MCP 错误结果、断流后 unknown、主动中断本地收尾、子会话归属、恢复及根连接释放。`tests/external-mcp-session.test.ts` 另覆盖已标记未转发的 404 触发会话重建后，实际调用返回 503 时仍保持未知结果；Go 网关普通单测覆盖上游收到完整工具请求后返回同名标记时，网关移除该标记。运行入口为 `cd oma-brain-dsh && bun test tests/external-mcp.test.ts tests/external-mcp-session.test.ts`。这些普通测试不代表 Qoder/OMA 双端真实用例通过，也不覆盖 Microsoft Learn 可达性、真实模型选择工具、公开 SSE/历史的最终兼容断言或并行场景；双端回归与并行场景仍需单独授权。

并行发现的连接释放回归通过本地 HTTP/SSE MCP 服务和实际 SDK 传输验证。HTTP/HTTP、SSE/SSE 与 HTTP/SSE 组合在发现中停止后，服务端必须观察到未完成的 `tools/list` HTTP 请求取消，SSE 服务还必须观察到事件流断开；已经返回完整目录的 SSE 服务也必须关闭。单台 SSE 发现失败时，其连接必须在其他服务器仍等待发现结果时关闭，随后健康服务器仍能向模型提供工具。这些断言均在测试兜底清理之前完成，停止路径还检查没有模型请求或 `session.error`。

网关使用普通 CCRv2 身份、租户、epoch 和租约检查，调用共用 Environment 沙箱准备与续期能力，并转发 MCP 协议。Go 不再内嵌另一份工具目录或模拟 initialize/tools/list。沙箱创建复用 `environment_work`、`environment_sandboxes`：创建记录时短暂锁定 Work，多个请求等待同一份创建结果；远端创建和工具执行不持有数据库锁。

DSH 对沙箱 MCP 先尝试 `server/discover` 协商 2026-07-28，旧版服务回退到 initialize。Go 在沙箱创建时用 `server/discover` 检查嵌入式 MCP，成功后才把沙箱标为 `running`；后续工具调用不重复探测。网关透传新版 MCP 请求头及请求范围内的 SSE 响应流，固定设置 `X-Accel-Buffering: no`。所有工具使用普通 `tools/call`，Rust 不声明 Tasks 能力，Brain 不创建或查询 Tasks。用户中断通过官方客户端的 AbortSignal 关闭当前 HTTP 请求；Rust 按新版协议取消执行并清理 Bash 进程组。连接关闭后没有该请求的最终响应，因此本地 abort 不能证明远端已停止。结果缺失时记录失败工具结果并提示核实远端状态，不重放原调用；后续新输入可以继续。

网关在请求进入处理函数时设置 `X-Oma-Sandbox-Not-Forwarded: true`，在向沙箱发出请求前移除；若转发失败且 `httptrace` 未观测到建立连接（例如沙箱刚过期或重建导致连接被拒、DNS 失败），网关重新设置该标记，因为沙箱不可能收到请求。连接一旦建立，写到一半失败或响应丢失都不带标记，由 DSH 按未知结果处理；`WroteRequest` 回调发生在刷新到网络之前，不能证明请求没有到达沙箱。`tools/call` 的响应写超时延长到 15 分钟，覆盖 Bash 600 秒上限加沙箱准备时间，避免服务端 10 分钟 `WriteTimeout` 截断长命令结果。DSH 只信任 `tools/call` 响应上的该标记，收到时记为失败工具结果，文案包含最多 500 字符的网关错误，不记为未知结果、不 block 会话；工具已执行但返回非 text 内容时同样记为失败结果。

非 `notifications/*` 请求在转发前使用 provider `SetTimeout` 唤醒并续期沙箱，随后解析 MCP endpoint。续期按 provider 沙箱 ID 在进程内节流：同一沙箱在 `e2b.sandbox_timeout` 的 1/3 内已成功续期（包括 worker 心跳路径）时跳过，失败的续期不计入；记录的时间取发起续期前的时间，同一沙箱只保留较新的记录，因此始终是 TTL 设置时间的下界。Runner 准备沙箱时也会返回 TTL 最近一次被设置的时间下界并计入节流：复用或加入已有沙箱时为本次续期时间，本次新建时为沙箱记录的创建时间，新建沙箱因此不再额外续期；沙箱准备租约在开始时校验状态，只有距沙箱记录创建已超过 1/3 TTL 时才调用 `SetTimeout`，之后每 1/3 TTL 续期；因此转发时沙箱剩余寿命至少为 2/3 TTL，长时间工具调用仍由心跳续期。多实例各自节流，最坏情况每实例一次续期。E2B 非本地端口模式下，服务 host 由沙箱 ID 和端口确定，provider 按沙箱 ID 与端口缓存 5 分钟，避免每次请求都调用 `Connect`；本地端口查询模式不缓存。Brain 沙箱启动 `environment-manager task-run`，设置 `ENVRUNNER_SKIP_CLAUDE_CODE=true`；Manager 初始化工作目录并在同一进程中启动 `/mcp`，不运行独立的 `mcp-server` CLI。启动命令清空 `MCP_ALLOWED_HOSTS`，使 E2B 动态服务域名可以通过 Go 网关访问，Rust 仍拒绝未经允许的浏览器 Origin。沙箱网关仅转发新版协议需要的 MCP 请求头和可选参数头，不发送旧版 MCP 会话头及 OMA 自定义 client ID、scope。未知执行结果留在 DSH 私有日志中处理，不写后端 Brain blocked 状态。

本地协议联调可启动 Rust Manager，将其嵌入式 `/mcp` 地址设为 `OMA_RUST_MCP_URL`，运行 `TestProbeSandboxMCPReadyAgainstRustServer` 和 `TestBrainMCPRustServerInterop`；两项分别覆盖 Go 创建阶段的探测和 Go 网关到真实 Rust 工具的转发。同一地址也用于 DSH 的 `tests/sandbox-contract.test.ts`：它通过 `tools/list` 读取真实 server 的工具 schema，按类型、枚举、必填项和 `additionalProperties` 与 DSH 内置定义逐项比对，防止两份工具契约漂移；未设置 `OMA_RUST_MCP_URL` 时跳过。

`environment_runner.brain_sandbox_prewarm` 默认关闭。开启后，Runner 先完成沙箱准备，再发布任务；预热失败不会派发 Worker，避免已执行任务依赖失败的 Work。纯文本也可能预热沙箱。空闲回收和归档清理继续由共用 SandboxLifecycle 负责。

## 事件与执行状态

模型代理统一发布消息、工具调用和 model request end。Thinking 只作为无正文的状态事件公开，沿用稳定消息 ID。DSH 使用标准 CCRv2 私有事件恢复日志、公开事件及 worker 状态更新。所有执行端统一用 CCRv2 `result` 结束回合：DSH 先保存完成状态及待发送事件，等待消息、工具结果和 model span 发布完成，再发送稳定 UUID 的 result，最后确认输入 ACK。worker idle 只更新执行端状态和空闲时间，不推导公开回合结束；running 和 requires_action 的同步保留。注册不再协商终止事件能力，也不再在 worker binding 中保存该能力。

成功 result（含旧客户端未填写 subtype 的成功结果）映射为 `idle/end_turn`；失败 result 复用后端的安全错误分类，映射为 session.error 和 `idle/retries_exhausted`。DSH 不再自行发送公开终止事件或重复的 session.error，详细安全提示仍通过已有 system.message 发布。已确认的用户取消发送非失败 result，保留内部取消状态。后端直接按 result 的成功或失败字段映射，不查询历史推断取消，也不将失败 result 改判为正常结束。

result 复用既有事件 ID 去重、epoch 校验和队列过滤；普通成功结束在有待处理输入时不使公开 Session idle。主线程失败后的子线程结束不能覆盖会话的失败 stop reason。回归覆盖 result 与 worker idle 的各种到达顺序、重复 result、重新注册、迟到状态、中断后同会话继续，以及子线程失败原因保留。

公开 `user.interrupt` 经后端转换为 CCRv2 `control_request/interrupt`；执行端的两种中断入口都记录取消意图。主动中断保留内部取消处理，公开 `session.status_idle.stop_reason.type` 按 CMA 契约使用 `end_turn`，允许同会话继续；保留 `user.interrupt`，不生成 `Turn cancelled` 消息。这表示当前 Agent 回合已中断，不承诺远端进程已清理完成。

内置工具通过提交、长轮询等待与显式取消接口执行。连接中断后按原身份重连。用户取消等待沙箱确认，保留部分输出或实际结果。Worker shutdown 保留未完成调用供新 owner 查询。外部 MCP 继续使用官方客户端与 HTTP transport。

用户中断直接使用 DSH 原生取消，保留原生 aborted 回合及工具结果，不再追加 `oma-interruption` 消息或输入完成标记。后续模型上下文由原生日志和新用户消息构成；同一已接纳输入的重投不会重新执行。

同一线程的原生 call ID 关联唯一持久调用。已提交调用重新等待，lost 返回未知结果并提示核实副作用。恢复读取结果后完成原输入的交付，再接受新输入。

Rust Manager 保存 started 标记与结果 ledger，重复交付重报结果。Bash、grep 与 glob 使用现有取消和进程组 guard，进程退出后提交停止确认。明确请求的后台 Bash 保留原有语义。

```mermaid
sequenceDiagram
    participant Brain
    participant MCP as Rust MCP
    participant Bash
    Brain->>MCP: tools/call
    MCP->>Bash: Execute
    Brain->>MCP: Close HTTP request on interrupt
    MCP->>Bash: Cancel and clean up process group
    Note over Brain: Persist native interruption result
    Brain->>Brain: Finish turn successfully and allow next input
    Note over MCP,Bash: Remote cleanup may still be in progress
```

隔离协议测试先构建真实 Rust mcp-server，再在 oma-brain-dsh 运行 `OMA_TEST_MCP_BINARY=/absolute/path/to/mcp-server bun test tests/mcp-cancellation.test.ts --timeout 20000`。测试使用真实本机 MCP 与 Bash，覆盖断流后进程停止、结果未知时禁止重放、服务端失联和正常结果。进程停止通过本机观测断言，不是客户端获得了远端取消确认。`tests/runtime.test.ts` 覆盖主动与非主动取消分类、自然完成竞态和持久化失败；`tests/ccrv2.test.ts` 覆盖两个中断入口的成功 result、工具错误结果、恢复、重复输入与下一轮。真实模型、后端映射后的公开 SSE/历史与完整 session-interrupt-continue 场景仍需单独验收。

工具审批：云沙箱内策略为 `allow` 的内置工具由 DSH 本地放行，不发送 `can_use_tool`，也不上报 `requires_action`；公开 `agent.tool_use`（`evaluated_permission: allow`）仍由模型代理在 `span.model_request_end` 时按稳定事件 ID 发布。`ask`、`deny` 和策略缺失的工具继续使用现有 CCRv2 控制请求，由 Go 判定并发布对应公开事件。`/sandbox/mcp` 网关是最终执行点：关联公开 Session 时，每次 `tools/call` 都从该 Session 或指定子线程的最新 Agent 快照重新计算权限，工具名不在表中或为 `deny` 即返回 403，且不创建、续期或转发沙箱；`ask` 工具的人工审批仍由 DSH 执行。模型中的标准工具名在 MCP 边界转换为对应 server 名称。原始参数和审批后的参数分别保留；执行前再次校验有效参数。只读工具的并行策略与按 callId 记录的执行状态由 DSH 管理，Go 不为每次工具执行维护独立状态机。

DSH 将等待后端权限判定与等待用户确认分开：发送 `can_use_tool` 及等待自动批准/拒绝期间保持 `running`，不发布 `requires_action`。控制请求持久化确认后，执行端通过既有 Worker 状态读取接口核对匹配 request ID 的待确认工具记录；只有后端确实保存待确认请求时才发布 `requires_action`。审批结果可先于状态读取返回，此时立即结束等待并取消读取，不允许迟到结果重新暂停 Worker。待确认记录仍是后端输入拒绝的依据，真实用户审批与 `budget_reached` 暂停继续拒绝普通输入。

权限更新回归由 `tests/brain_tool_permission_updates_test.go` 覆盖同一会话的更新 API、最新上下文和网关拒绝，DSH 的 `tests/parallel-tools.test.ts` 覆盖 `allow` 改为 `ask` 后等待审批、改为 `deny` 后不再执行、刷新失败时停止模型请求，以及缺失权限表时回退审批；`tests/parallel-subagents.test.ts` 对保留的子 Agent 线程验证相同的策略更新。每次模型请求增加一次上下文读取，工具调用仍跳过 `allow` 的审批与状态写入。

DSH 的工具执行屏障直接建立在原生日志上：在工具体执行前刷新本地日志并等待远程复制确认，任一失败时不执行工具体。模型请求沿用 dsh 原生流程，日志异步复制，不无条件等待远程确认；完成 turn 后确认原生终态日志，再发布由其生成的公开结果，最后 ACK。审批参数变化时先确认公开参数提示，并保留原有模型上下文，不再保存 approvedCalls 或工具结果副本。只读失败仍最多重试一次；其他调用不自动重试。排空使用进程内活动副作用调用和结果确认队列，结果已到达但复制未确认时不能提前释放领取；这些集合不作为恢复日志。

权限确认的 `control_response` 在解除工具等待前，先同步等待 `processing` 回执。后端据此持久化并投递已处理的 `user.tool_confirmation`，再由 Brain 应用允许或拒绝决定，避免工具结果先于已处理确认落库。`processing` 不消费投递消息；失败时不解除审批、不发送最终 ACK，重投仍可重试。同一进程已处理过的控制输入不重复报告 processing。主线程和子线程遵循同一路径。

控制输入的最终 processed 回执先显式排入当前状态发布队列，等待该 HTTP 发布确认及原生日志检查点后再发送。最终回执链独立于控制输入接收；状态或最终回执等待不能阻止后续审批和中断。本屏障约束 Brain 自身的因果发布，不提供所有 API 并发写入的全局 outbox 顺序保证。`tests/ccrv2.test.ts` 覆盖处理回执失败后不放行、重试、主/子线程允许与拒绝屏障、重复投递及最终回执不阻塞中断。

带代理请求身份的文本块与 thinking 状态在 block-end 时立即写入原生 assistant-block 日志，待该次模型流的 end 帧后发布持久 fallback。文本增量与 thinking 起始预览继续实时发送，无代理身份的输出保持原有时点。此顺序使 Messages 代理已有的 message_stop 完成屏障先发布消息、thinking 状态和结束 span，避免 Brain 的 block-end 抢存输出后，代理按更早 EndedAt 写入结束 span，导致历史中 thinking 晚于 end。缓存按线程和 attempt 隔离；日志恢复与同身份幂等规则不变。父、子线程的延迟终态回归同时检查实时预览、提前落盘、终态前未发布完成块及终态后恰一次来源正确的完成块。

### 原生日志恢复与协议输出

不保存额外交付快照、完成列表、发布游标或独立 outbox 文件，也不新增平台专属日志类型。dsh 原生日志格式、Header 和已产生的事件保持原样。外部普通输入已有的身份通过原生 `MessageId` 和 `freezeMessage` 公开 API 构造用户消息，使用原生 `id` 字段，不添加 inputId 字段或自定义 source。进程内维护已接纳输入的索引及待发队列，关闭后不单独保存。重启时从每个原生 turn 的首条 user-source 消息恢复输入身份，避免把审批参数上下文误认成新输入；原生回合终态用于生成完成或中断结果。无效输入和在原生接纳前被取消的输入，依赖服务端已确认的 processed 状态，不额外写占位日志。

普通输入先报告 processing。`agent/request` 钩子早于原生消息接纳，仅用于权限更新和必要的取消检查；不拦截 `llm/stream`，主线程和子线程均不在模型请求前无条件等待复制或排空公开输出。原生日志后台复制，工具执行、公开事件发布和 ACK 仍等待确认；确认前崩溃可能需要重新请求模型。已在原生日志中的输入重投不重新执行模型或工具，待原生结果及公开输出确认后再次 ACK。运行中的同一输入重投不提前 ACK，由原执行路径完成确认。

公开消息、工具结果和回合终态直接从原生 Header/Event 重建。恢复只补发发布水位之后的事件，保持同一公开 UUID，重叠部分由服务端幂等去重。水位保存在 worker metadata 的 `oma_published_events`，按主线程和子线程 ID 记录已发布到的原生日志事件数；每轮结束的发布确认后和恢复时的补发确认后各写入一次，写入落后只会多补发。恢复仍扫描完整本地日志重建输入身份、工具名和未完成输入，不依赖水位。metadata 中没有水位的存量会话把领取时已有的日志视为已发布，只补发恢复期间新增的事件和未完成输入的终态；水位存在但缺少某个线程时，该线程从头补发。主线程消息身份使用输入 ID 与原生 turn/step，子线程使用原生 turn/step 和事件 seq，不依赖重启时的主输入。工具结果产生后主动异步发布待发队列，发布仍先等待原生日志远程确认，不等待下一次模型请求或整轮结束，因此模型继续生成时界面也能看到工具完成。每批持久公开输出在发送前等待捕获时已有的流式预览确认，避免工具触发的后台发布越过先前预览；不等待之后产生的预览，也不逐帧串行等待 HTTP。发送失败保留进程内队列并重试，成功后仅消费本批捕获的队列前缀，保留等待期间新产生的事件。工具名按同一线程的原生 assistant/message 和 tool/call 推导。控制响应、进度、压缩提示及未写入原生模型日志的临时通知依赖服务端已接收事件和当前进程重试，不承诺在进程崩溃后重建。

主线程在 checkpoint 时读取 DeepSeek Harness TokenMeter 的 `contextPressure` 和 `contextBreakdown`。预计已用量优先取 `projectedTokens`，缺失时取 `pressureTokens`，容量取 `contextWindow`。系统提示词、工具定义和对话消息使用原生估算值，合计可能与以模型用量为基准的预计已用量不同。这五个数值通过现有 Worker metadata 的 `oma_context_usage` 随追踪信息一起去重上报。主线程处理实时事件和回放时都按请求模型区分用量。切换模型后，收到新模型带用量的回复之前不展示旧读数。缺少读数、请求模型与当前配置不一致或投影异常时清除此键。回合结束时随发布水位再次确认快照，再更新空闲状态。计量不参与计费、预算或回合完成判断。

Console 通过 `GET /api/console/organizations/{orgUuid}/workspaces/{workspaceId}/sessions/{session_id}/context` 读取快照，复用工作区资源权限与 Session 读取授权。只返回五个数字，旧会话无快照或数据无效时返回 `null`。不回传其他 Worker 元数据，不改变公开 Session 或事件定义。单测对照原生投影，并检查切换模型、投影失败和字段过滤行为。

CCRv2 传输层的旧 subtype envelope、Brain/Grok checkpoint、独立交付快照和批量 dsh_log 仍由协议适配层拒绝，不自动迁移。原生 JSONL 内的 Header 和 Event 则统一交给 dsh 原生格式校验：保留可忽略的未知扩展，拒绝原生不支持的必需事件，不按平台专属类型名称增设判断。Header 的缺省值和规范化直接采用原生 JSONL 回读结果，Brain 不手工补字段。主线程、子线程和已有本地日志遵循同一原生规则。

`tests/model-replication.test.ts` 覆盖主线程及子线程在复制延迟时继续请求模型、工具执行前确认、工具结果确认后在下一模型请求期间发布，以及公开结果确认前禁止 ACK、持久消息不能越过先前未确认的预览。`tests/input-recovery.test.ts` 覆盖原生身份去重、同内容不同输入、重启补发稳定身份、无额外交付记录及原生本地/远程事件一致性。`tests/session-reacquisition.test.ts` 覆盖 A→B→A 接管、远程新增子线程、历史不一致时保留原路径及损坏历史拒绝。`tests/review-reproduction.test.ts` 覆盖预览增量读取、会话 writer 故障隔离和原生持久化屏障。

```mermaid
sequenceDiagram
    participant CCR as CCRv2
    participant B as Brain
    participant D as DSH JSONL
    CCR->>B: Deliver input ID
    B->>D: Native user message with existing identity
    B->>B: Execute model through native dsh flow
    D-->>B: Flush native tool call
    B->>CCR: Confirm native replication
    B->>B: Execute tool
    D-->>B: Native messages, tool results and turn end
    B->>CCR: Confirm native replication
    B->>CCR: Publish derived events with stable UUIDs
    CCR-->>B: Publication confirmed
    B-->>CCR: ACK input
    Note over B,D: On restart, resume native log and regenerate public history
```

恢复先按原调用身份查询已有 tool/call 的内置工具，恢复实际结果或服务端终态。新 epoch 查询到 404 时写 TOOL_NOT_STARTED，lost 写 TOOL_OUTCOME_UNKNOWN。尚未记录 tool/call 的请求及外部 MCP 由 SDK 原生恢复处理。公开事件使用稳定 UUID 幂等发布。

OMA 同步路径的子线程名称、persona、模型和工具限制使用 DSH 原生 `subagent/descriptor` 保存；DSH 官方工具路径由原生 descriptor 保存执行信息，`plugin:oma/subagent-config` 保存 OMA 名称、inline 属性、系统指令与工具清单。Header 的 parentSession 和传输层 agent_id 保留归属关系。恢复先从本地原生列表发现子线程；每次恢复枚举远程子线程并补齐缺失本地文件，以覆盖根日志未变化而子线程在其他实例新增的情况。通过原生描述符重建配置，并查询后端归档状态。恢复期间暂存线程 idle 通知，完成主线程和子线程原生日志重放后再排入发布队列，保证修复出的工具结果先于对应 idle 通知发布，公开恢复结果确认后才更新 Worker idle；远程恢复失败时不提前发布 idle。归档状态由服务端确认结果决定，不从未发送的进程内通知恢复。已完成原生回合恢复为 end_turn，未闭合回合恢复为 interrupted。无论公开状态是否 idle，只要 DSH 判断日志存在未闭合回合，就调用原生 resume 修复该线程；不采样模型、不重放工具。初始化中断只留下 Header 且后端没有公开线程、日志未开始 turn 时忽略该孤立记录；已开始执行的线程或其他查询错误不得被静默跳过。

`tests/crash.test.ts` 覆盖 SIGKILL 后主线程与并行子线程的原生日志修复、已确认兄弟结果保留、旧输入去重和新输入继续。`tests/session.test.ts` 覆盖原生日志检查点失败、公开事件重试、原生终态、公开发布与 ACK 顺序。`tests/parallel-subagents.test.ts` 覆盖独立子线程的失败隔离，不再测试已删除的运维解锁流程。

## 迁移与部署

Brain 实现尚未部署，不保留开发阶段创建独立 Brain 表、延迟沙箱字段和迁回 CCRv2 的中间迁移。最终模型直接复用现有 Code Session、公共配置与 CCRv2 私有事件，无需新增表或专用索引。应用过这些中间迁移的本地开发数据库需要重建；旧 Rust/Grok 客户端和旧 registration-token 任务不再兼容。

后端与 DSH 需要一起更新；JetStream `OMA_BRAIN_TASKS` stream 已删除，迁移 83 为 `code_sessions` 增加领取列。多实例后端继续共用 CCRv2 签名密钥、数据库、NATS 和事件对象存储；任一实例的派发都通过 Core NATS 唤醒所有实例上的长轮询，通知丢失只会让领取退回到每秒一次的兜底查询。

## 可观测

服务端 trace、指标与 DSH 的 `traceparent` 透传约定见 `docs/design/be/server-observability.md` 的 P8 节：Runner 派发时把 `traceparent` 写入 `code_sessions.worker_claim_trace_parent`，领取响应以 `trace_parent` 字段下发，DSH 原样附加到同一会话凭据发出的请求与沙箱 MCP 配置中，服务端只把它作为 span link。领取长轮询不建 HTTP span，由领取耗时、排队等待与领取队列 gauge 覆盖。

DSH 的服务级诊断日志与指标（任务准入、领取失败、会话退役原因、任务失败位置、租约与心跳、回调失败）在配置 `OTEL_EXPORTER_OTLP_ENDPOINT` 后通过 OTLP 写入与 oma-server 相同的 `oma_server` 流，`service.name=oma-brain`，见 `server-observability.md` 的 P9.3 节。agent loop 内部可观测属于二期独立插件，不与服务端数据关联。

## 验证边界

普通测试覆盖并发领取互斥、领取期限与宽限期边界、idle 排除、失败退避与耗尽后的公开错误、旧 epoch 注册与心跳拒绝、20 秒租约、恢复保留配置、子 Agent 固定版本、惰性沙箱并发创建、MCP 转发和消息顺序。DSH 的测试使用真实原生 loop、受控模型/MCP/CCRv2 与领取服务，覆盖容量背压、准入失败与停机 release。

真实模型、实际云沙箱和端到端 SSE 对比通过 verify-be 的相关场景单独验收；仅在用户明确要求时执行，不以普通测试代替。


DSH Brain 源码作为主仓库的 `oma-brain-dsh/` 普通目录维护，使用自己的 Bun
依赖锁和 build/typecheck/test 命令。历史验收模板位于
`oma-brain-dsh/verification/testdata/`，属于复制到相应历史后端 harness 的输入数据，
不是独立的 Go package；当前后端验收继续使用 `tests/liveworker/` 中的场景。

任务准入对无效 JSON、无效任务身份以及明确拒绝的 HTTP 400/401/403/404/409/410/422 执行 JetStream TERM 并记录脱敏诊断。其他准入失败延迟 5 秒重投，最多尝试 10 次后 TERM；退出取消不终止任务。TERM 不引入 dead-letter 存储，后续恢复仍由已有 Work 恢复机制负责。

Session 创建在解析实际 Agent 版本快照和 Environment 后、生成 Session/Thread/Work 或资源前，校验声明的全部 MCP URL。limited 网络且 allow_mcp_servers 未开启时，每个主机和端口必须匹配 allowed_hosts，复用 networkpolicy 的规范化及通配符规则，否则公开 API 返回400且不持久化 Session。allow_package_managers 不豁免 MCP 主机检查。unrestricted 或 allow_mcp_servers=true 跳过此创建阶段主机限制。此校验不访问 DNS、不握手也不校验凭据；运行时连接、代理策略和审计仍各自生效。公开合同见 https://platform.claude.com/docs/en/managed-agents/mcp-connector#provide-authentication-at-session-creation 。


### Brain 公开回复与 Thinking 状态

普通模型请求的完整 `agent.message`、无正文 `agent.thinking` 与 `span.model_request_end` 统一由 Go 模型代理发布，包括 `worker_transport=claim` 的 DSH Brain。响应观察器在 Messages 的 `message_stop`、Chat Completions 的 `[DONE]` 或响应结束时汇总结果。`EndModelRequest` 按完整消息、已有工具事件、end 的顺序提交同一批次；现有 Session 事务保证批次原子写入，fanout 保持批次顺序。消息与 end 使用实际请求结束时间，历史分页用数据库插入次序处理同时间戳事件。错误或取消可只有 end，不制造完整回复。

Brain 在 `block-start` 生成 `event_start`，普通文本生成 `event_delta`，思考正文与签名不公开。预览经过串行检查点和 CCRv2 FIFO 上传队列。代理和 Brain 使用 code session ID、上游 message ID、原始 block index 与事件类型生成一致的事件 ID；end 保留本请求的 `event_ids`。SSE 收到完整消息或 end 后丢弃相关的迟到预览，其他并行请求和子线程的预览不受影响。

Brain 在 `block-end` 或完整 `assistant/message` 路径保留带 `model_request_start_id` 的完成块回传。流式完成块等待模型流 end 帧后，仅在 outcome 对应的原生记录是正常提交、未标记 `interrupted` 的 `assistant/message` 时释放本次 attempt 的缓冲。取消、错误尝试、异常断流及 abandoned 不补发公开完成块。恢复时忽略带代理请求身份的 assistant-block 日志，直接从正常完成的 `assistant/message` 按原生消息块顺序重建公开输出；中断消息不投影，独立模型的块日志仍按记录顺序重放。不预扫描历史或维护成功块 ID 集合。起始预览与文本增量不等待该屏障。代理观察超过 4 MiB 的帧、响应或累计内容时，会保留转发并记录 `observation_limit`；Brain 正常提交的完整块因此仍能进入公开 transcript。代理成功观察时，现有稳定事件 ID 和 Session 事务内的 Worker/proxy echo 去重避免重复消息。成功提交的完整块回传可能晚于 end；失败或取消请求不通过该回传新增 thinking 或完整消息。思考块仍不携带正文。无代理请求 ID 的独立模型沿用原有完成块路径。

DSH 的 `compaction` 和 `session-title` 内部调用通过 `X-OMA-Model-Purpose` 声明用途。代理在请求边界读取并移除该 header，不转发给模型供应商；这些调用保留 span、usage 和计费，不生成完整消息、thinking 预览、工具投影或公开消息关联 ID。内部调用不覆盖 Brain 的业务响应 ID。普通调用不发送用途 header。

```mermaid
sequenceDiagram
    participant Upstream as 模型上游
    participant Proxy as Go 模型代理
    participant Brain as DSH Brain
    participant Events as 事件事务与 fanout
    Upstream->>Proxy: 模型增量
    Proxy->>Brain: 原始 SSE 与请求 ID
    Brain->>Events: event_start / event_delta
    Upstream->>Proxy: 响应完成
    Proxy->>Events: 同批写入完整消息、工具事件、model_request_end
    Events-->>Events: 按批次顺序广播，关闭相关预览
    Proxy->>Brain: 转发完成帧
    Brain->>Brain: 保存原生 assistant/message
    Note over Brain,Events: 迟到预览被过滤，恢复不重复发布代理拥有的完整消息
```

Server 与 Brain 必须成对更新，升级前排空正在执行的请求；混合版本可能重复发布或缺少完整回复。历史事件不重排、不回填。旧版已保存但未公开的代理关联回复仍可在原生 transcript 中读取，新版恢复不会把它追加到旧 end 之后。

普通单测覆盖 `TestModelReplyPublicationOwnership`、`TestModelProxyPublishesReplyAndEndTogether`、`TestStreamConnectionRequestEndRetiresOnlyItsPreviews`、`TestNATSFanoutDeliversPreviewAndFinalAcrossInstances`，以及 `assistant-thinking.test.ts`、`model-output-order.test.ts`、`session-reacquisition.test.ts`、`chat-completions.test.ts`、`model-metadata.test.ts`、`compaction-budget.test.ts`。验证同一次读取内的最终内容与结束帧、Messages/Chat/非流式响应、失败与取消、单批顺序、主/子线程预览、恢复不重复发布及内部摘要隔离。跨实例 fanout 顺序使用嵌入式 NATS 验证；真实 PostgreSQL、完整服务 SSE 和真实模型的验收需另行运行。


## Vault environment placeholders in Brain sandboxes

Brain sandbox startup carries resolved Vault environment placeholders in startup_context.environment_variables. Both eager/prewarm launch and lazy/replacement sandbox creation use the current managed-agent launch preparation. The sandbox receives opaque placeholders, never Vault secret values. Existing reserved-name filtering, attachment precedence and MITM requirements remain at PrepareEnvCredentialMount. Reusing a running sandbox does not restart it.

Regression TestBrainSandboxUsesEnvironmentLifecycle covers lazy and prewarm sessions bound to a real stored Vault credential and checks the provider launch payload for the exact stored placeholder and absence of the secret. These two scenarios failed before the mapping was wired into the Brain manager payload. This launch regression does not prove runtime HTTP/HTTPS egress substitution.

## 外部 MCP 大结果落盘

外部 MCP 执行成功返回后，Brain 按 Unicode 码点计算文本输出字符数。超过 100,000 字符时，通过本 Session 已绑定的 SandboxExecutor 将完整文本写入 `/tmp/tool-outputs/mcp_<随机ID>.txt`，再向模型和 CCRv2 工具结果发布含真实路径的头尾预览。恰好 100,000 字符保持内联；文件使用同一会话沙箱，随沙箱替换而失效。内部落盘不向模型注册或执行额外的用户 Write 工具，也不制造公开工具调用事件；后续 Read 仍经过正常工具权限和执行路径。

落盘是外部调用完成后的本地结果处理，不重试外部 MCP。保存失败返回明确的工具错误，不宣称文件已保存，不把完整输出重新塞回模型上下文。保留原 MCP 业务错误状态；取消继续遵循原执行取消流程。回归覆盖阈值与 Unicode、原文精确保留、独立文件名、写失败和取消，以及生产 Session 作用域中 MCP 结果经过沙箱保存后才进入下一次模型请求。真实 MCP RUN004 验证隐藏在预览之外的标记由实际 Read 读取。


## Self-hosted 外部工具执行

Self-hosted 的 queued Work 只由外部 SDK worker 领取、确认和续租。内置 Runner 仅在外部确认后创建 Brain 模型协调器，不创建 E2B 沙箱，不替外部 worker 确认或改写 Work CAS 心跳。协调器的 Code Session 租约独立恢复；外部 worker 的正常心跳不能掩盖已失效的模型租约。

内置工具仍通过既有权限入口发布准确的公开调用。允许的 self-hosted 调用保存原调用身份并等待外部 worker 的真实 `user.tool_result`，通过既有控制响应通道把原文本和错误标记送回 Brain。Brain 保留日志、结果和模型续跑流程，跳过沙箱 provision/call。结果必须匹配本会话保存的调用和线程；确认允许只确认授权，不代替工具结果。Cloud 和独立 Code Session 继续使用原执行路径。

普通回归覆盖结果关联拒绝、成功与失败字节保留、禁止本机沙箱执行和 cloud 执行顺序。Files EXT002 的外部 SDK worker 另行进行真实 API、SSE/history、容器字节及清理复测；本地回归不代表真实用例通过。


外部 MCP 的当前执行适配仅向模型和公开工具结果投影文本。远端已成功返回合法 image、audio、resource 或 resource_link 内容时，在该适配边界转为明确的“不支持非文本内容”工具失败，并持久化已知失败结果；模型仍可处理该工具错误和后续文本输入。不会将已收到的结果标为远端执行未知，不阻塞会话进行结果协调，也不会重放远端调用。此行为不代表已实现图片理解、二进制公开投影或资源自动下载。传输中断、协议解析失败或无法确定远端执行结果的原有未知结果保护保持不变。

Self-hosted 的允许调用不得在模型输出预览阶段成为可执行事件。实际 worker 回调先登记请求身份，再在同一公开事件批次发布调用和携带准确 `event_ids` 的 `requires_action` 状态。快速外部结果凭已登记的精确调用及线程关联接受，不依赖稍后到达的 Brain worker 状态上报；cloud 的模型预览行为保持原样。

### Self-hosted Work credentials

New self-hosted session Work items with attached Memory Stores carry a URL-safe base64 JSON secret containing a random per-Work `sessions_token`. The token is not a workspace API key. Authentication compares the stored Work secret and rechecks the live Work lease and unarchived session. It permits only that session read/event stream/event submission and that Work heartbeat/stop. Attached Memory Store reads are allowed; memory mutations additionally require a live `read_write` attachment. Store management, unrelated sessions/work/stores, Files, Vaults and Messages are denied. Stop, archive, deletion, lease expiry or attachment removal revoke the corresponding access. Raw secret payloads and tokens must never enter runtime logs.

工具结果持久化诊断仅记录 code-session/thread/call 标识的 SHA-256 关联摘要、阶段 start/confirmed、UTF-16 长度及是否含 NUL。confirmed 仅在状态保存得到确认后发出；HTTP 批量写入失败记录同一 code-session 标识的 SHA-256 关联摘要，避免把不同会话的错误混淆。诊断不记录工具正文、输入、认证信息或任意异常文本，也不改变写入确认、重试、工具结果或恢复语义。

### Model request retries

模型请求只对 `RATE_LIMIT`、`SERVER`、`TIMEOUT`、`TRANSPORT` 和 `EMPTY_RESPONSE` 重试。HTTP 408 映射为 `TIMEOUT`，429 映射为 `RATE_LIMIT`，5xx 映射为 `SERVER`；其他 4xx 为非重试错误，认证、额度和上下文窗口错误优先按专属分类处理。每个失败步骤最多重试四次，单次等待包含抖动在内不超过 30 秒。`tests/model-retry.test.ts` 通过完整 Brain 会话覆盖永久 4xx 仅请求一次和 408/429/5xx 恢复，并用确定性随机源验证实际等待上限。

### Runtime 与协议适配边界

`runtime/` 负责 DSH Agent 生命周期、原生事件转发、工具执行顺序、审批协调、取消、上下文刷新和有界重试。它不直接导入 `ccrv2/`；runtime contracts 不声明后端 Agent 快照、HTTP 错误 DTO 或公开事件 envelope。对照 Harness 的 `dsh-agent-loop`，原生 Session/Event 和 `agent/request-error` 保持为执行层接口；本次不改变重试策略、审批检查点或工具未知结果的恢复策略。

- `ccrv2/runtime-diagnostics.ts` 把通用 `model-retry` / `input-failed` 事实和原生 Session/Event 映射成现有 Worker 日志字段。根会话与子 Agent 分别使用自己的 session ID；错误正文、模型响应及输入内容不进入运行日志，日志 sink 失败不改变执行结果。
- `ccrv2/tool-transport.ts` 解析 OMA 网关未转发响应和连接失败。runtime 仅接收 `ToolNotForwardedError` 这个执行事实，不解析 HTTP Response。
- `ccrv2/subagents.ts` 直接接收 DSH 生成的 UUID，把预定义 Agent 快照映射到公开线程创建事件。传给 runtime 的子 Agent 配置只包含名称、说明、提示词、模型和工具；恢复从原生 subagent descriptor 重建线程，并查询后端确认线程状态。
- `oma-sandbox/output.ts` 在沙箱 MCP 边界投影成功 Bash 的结构化 stdout；失败、stderr、截断或不一致元数据保留完整诊断文本。runtime 只做通用 MCP 文本提取。投影不修改原始响应；格式异常仍交给工具结果校验，避免被误判成远端执行结果未知。
- 已有 MCP 连接与鉴权通知由 CCRv2 回调构造公开 `session.error`。runtime 保留发现失败的事实回调，以等待适配层完成处理，不构造协议字段。

回归覆盖日志白名单与 sink 失败、协议 ID 和快照兼容、runtime 配置不携带快照，以及 Bash 投影后模型上下文与公开工具结果保持相同文本。真实 Worker、后端持久化服务和模型调用仍需单独集成验证。

## Native DSH context compaction

Brain mounts the pinned `@deepseek-ai/dsh-token-meter`, `dsh-compaction-basic`, `dsh-compaction-tool-result-pruner` and `dsh-compaction-image-offload` plugins. `dsh-compaction` and `dsh-commands` satisfy package/API dependencies; automatic compaction does not require a commands service or a `/compact` product entry. The Read-specific recovery implementation is removed. Ordinary model retries remain separate and do not retry context overflow themselves.

The native engine checks pressure before each step. Its defaults are `thresholdRatio=0.8`, `headroomTokens=65536`, `retainRatio=0.16`, `compactionRetries=1` and `maxOverflowRetries=1`. Given adapter capacity `W` and the effective request output reservation `O`, the trigger is `floor(min(0.8*W, W-O-65536))`; the retained-tail budget is `floor((W-O)*0.16)`. The native selector preserves valid message/tool pairing and indivisible units, so the actual retained size can exceed that budget. Pressure first invokes the optional model-free pruner, which uses the native 8192-character threshold and 4096/1024-character excerpts across tool names. If pressure remains, the engine summarizes a balanced old span. Provider-confirmed `CONTEXT_WINDOW_EXCEEDED` bypasses the normal pressure threshold and attempts bounded recovery. A successful response or idle transition resets its overflow retry sequence.

```mermaid
flowchart TD
    Step[Agent pre-step] --> Meter[Token-meter pressure check]
    Meter -->|Above threshold| Prune[Native tool-result pruner]
    Prune -->|Still above threshold| Summary[Native balanced-span summary]
    Overflow[CONTEXT_WINDOW_EXCEEDED] --> Recovery[Native bounded recovery]
    Recovery --> Prune
    Prune --> Journal[Append-only journal and surface replacement]
    Summary --> Journal
    Journal --> Flush[Flush owning thread journal]
    Flush --> Notify[Publish thread_context_compacted]
    Notify --> Request[Next model request]
```

Summary requests use the same authenticated OMA model route with `purpose=compaction` and the native structured checkpoint instruction. The native requested generation budget defaults to 65536 tokens. OMA sets a route output ceiling for compaction requests from the selected model's `max_output_tokens`, or 32768 when omitted. Before invoking the AI SDK, the request converter takes the smaller of the requested budget and this ceiling; a smaller explicit summary budget stays unchanged. The route resolves the actual request session and model, including child sessions and the legacy `oma` provider, rather than applying a process-wide model limit. This rule applies to both Messages and Chat Completions and does not change ordinary calls' explicit-budget precedence. The native pressure headroom remains 65536 tokens, and its journal records the requested summary budget while the adapter enforces the wire-level ceiling. Compaction calls declare `X-OMA-Model-Purpose: compaction`; the proxy strips this internal header before forwarding and records spans and usage without publishing summary text. Ordinary model replies and request ends are finalized together by the proxy. Existing tool permission and tool-event handling remains at the backend boundary. Summaries reuse the conversation prefix and tool schemas. They do not replace the business model-response ID or publish an assistant response to CCRv2. Native `compaction/start`, `compaction/summary`, `compaction/end`, `compaction/prune` and replacement events remain in the private append-only DSH journal; summaries replace the model-visible surface through a checkpoint user message. Original user, assistant and tool events remain available for history and replay. This reduces model context, not stored transcript size.

The CCRv2 adapter in `src/ccrv2/compaction.ts` owns compaction notification state and coalesces successful summary and prune changes until the next log flush. The runtime only forwards native session events and invokes generic `onOpen` and `afterFlushLog` adapter hooks; it does not inspect compaction events, measure pressure, track notification sequences or scan recovery history. The event hook includes the owning native session, and child bridges forward the same lifecycle hooks. Each native session has independent transient state. After the runtime flushes the owning root or child journal, the adapter publishes `agent.thread_context_compacted` with the token-meter's estimated pre-compaction pressure, before the next ordinary model request. A coalesced notification reports the first available pre-compaction measurement in the pending batch; the latest journal sequence is only its deduplication cursor and is not exposed as a public pressure timestamp. Each summary end clears the transient start measurement, including failed attempts, so an end without a matching live start measures current pressure rather than reusing an earlier episode. Failed summary attempts alone do not publish success. Replacement tool results stay private so each real execution still has exactly one public tool result. Failed persistence prevents the next model request and success notification.

Pending compaction is cleared only after its callback confirms remote replication of the owning journal and enqueues the notification. The adapter keeps an in-memory per-thread sequence cursor to avoid enqueueing the same notification twice in one process. Notifications use the existing pending publication queue, which retains entries when publication fails. Before the next model request, pending compaction notifications must be published successfully. Ordinary requests without pending compaction remain independent of replication lag.

Notification IDs are deterministic from session, thread and journal sequence. Restart scans the native journals and reconstructs the latest successful summary or prune notification for each opened session; the backend deduplicates previously published IDs. No BrainState, separate outbox checkpoint or custom native log event is added. A recovered notification omits `pre_compaction_tokens` when the original transient measurement is unavailable. The generic runtime only invokes adapter lifecycle hooks after local journal flush; remote confirmation and notification publication remain in CCRv2.

Every ordinary model step flushes the local JSONL journal. Before an ordinary root or child model request with queued public output, CCRv2 confirms the owning journal replication and waits for that output to be accepted by the backend. Requests without pending output retain asynchronous replication. This prevents a following request from overtaking its preceding tool result. The barrier uses the existing serialized publisher without recursively draining child runtimes. A rejected publication prevents the following request. Backend acceptance does not imply durable Core NATS delivery. Remote replication otherwise remains asynchronous unless a compaction callback, tool dispatch, public output or delivery checkpoint requires confirmation. Explicit replication checkpoints upload individual new native events, and repeated clean checkpoints perform no backend writes. 真实服务定向验收使用 `chat brain-compaction`，覆盖根/子线程通知、日志持久化和跨进程恢复；本次合并仅运行普通单测与静态检查，真实服务场景需另行执行。

Regression coverage checks 100 clean flushes after approximately 4 MiB of history produce zero backend writes and a subsequent dirty flush sends only the new event; this is an in-process contract check, not a production latency benchmark.

Model configuration comes from the unified provider catalog introduced on main. `GET /v2/sessions/{id}` publishes tenant-scoped `session_context.models`, containing each route's `id`, `api_backend`, optional `context_window`, `max_output_tokens`, `input_modalities` and `image_input`. Before publication the [model capabilities catalog](model-capabilities-catalog.md) fills both capacities only when the provider entry sets neither, and fills `input_modalities` independently, matched by upstream model ID, so Brain receives effective values without its own lookup. Brain consumes this catalog directly at registration and refresh, with no temporary capacity map or additional database lookup. Qualified IDs and available unambiguous legacy aliases retain the catalog's keys. Provider credentials and upstream URLs remain on the server.

The per-request callback is `refreshSessionContext`, shared by root and child requests with the child's thread header when applicable. It reads model configs and runtime tool permissions in one request, validates both before replacing either, then updates the session-owned model metadata and returns the tool permissions for the runtime to apply. Invalid model configs or permissions stop that turn before calling the model; they do not silently retain a stale budget or partially apply the other field. A later turn can retry after the server returns valid context. Missing optional model configs clear the previous metadata, matching registration semantics.

Each root session registers a DSH adapter under the internal provider route `oma:<session_id>`. Its model-info callback reads that session's assignment by the exact requested model ID, returning the selected catalog entry's context window, output limit and input modalities. Children use the same session-owned provider route and select their own model entry. This keeps identical model names in different tenants from sharing limits through the process-wide DSH adapter registry. The registration belongs to the root's plugin scope and is released with that scope. The model token, HTTP backend and upstream model string continue to use the existing OMA proxy route.

Ordinary agent request configuration binds the session-owned provider and replaces any logged previous-model output budget with the automatic budget fitted to the selected model's context window. CCR records the root's choice through `agent.model.select({ provider, model })` before step preparation. The native `model/selection` event persists that choice, and opening a restored runtime reapplies worker metadata before another step starts. Children use their own configured model without inheriting the root's selection. Thus set_model, configuration refresh and session restoration do not reuse a previous model's cap. Adapter metadata and the actual Messages/Chat Completions request use the same source. Auxiliary compaction requests bypass this hook and receive their output ceiling from the OMA route before SDK serialization. The generic AI SDK adapter still supports caller-specified request caps, with an optional route ceiling taking precedence when supplied.

`SessionRuntime` owns the single final `configureModel` call for each ordinary request. DSH fixes the selected provider and model when step preparation begins. Within `agent/request`, the order is session-context refresh, journal flush, protocol `beforeRequest`, native request-config resolution, then `configureModel` to bind the selected model's budget. This hook does not override the prepared route. CCR owns root selection and restoration; it does not bind the budget again. Children use the same runtime budget-binding path with their own selection. Regression tests count one binding per model request across root calls, children, model switching and restoration, and verify invalid refreshes leave the previous context unchanged without sending a model request.

Model-specific `context_window` and `max_output_tokens` take precedence, whether saved on the provider entry or supplied by the capabilities catalog. When a capacity is still omitted, Brain uses 262144 context tokens and 32768 output tokens as inputs to the native compaction check. Removing a configured limit recomputes the automatic budget for the remaining configuration. The adapter metadata, runtime request budget and both API routes read the same unified catalog. Native step preparation captures the next model choice before prompt assembly. Model-switch pressure checks require target-model context capacity and compact history when necessary before the request proceeds; a failed check preserves the previous request header. Bounded overflow recovery remains available for a request rejected by the upstream context limit.

```mermaid
flowchart LR
    Routes[Tenant-scoped provider model catalog] --> Context[session_context.models]
    Context --> Assignment[Brain assignment and request refresh]
    Assignment --> Adapter[Session-owned DSH adapter]
    Adapter --> Meter[Selected model window for DSH]
    Adapter --> Request[Selected model output cap for AI SDK]
```

Image-offload recovery follows the native `IMAGE_OFFLOAD_REQUIRED` contract. OMA's adapter enforces configured image count, request variant bytes and the serialized proxy request limit; native image pricing uses the same target dimensions. Previously offloaded native images serialize as OMA placeholders without reading bytes. The remote AttachmentStore preserves normalized images across Brain instances. URL images are materialized by the backend into private file references before Brain delivery. The oma-image type and its historical decoding path have been removed; oma-document blocks retain proxy expansion and do not participate in offload. A huge uncompressible system prompt, tool schema, document or indivisible message can still exceed the upstream window. See [remote image attachments](brain-image-attachments.md).

Regression coverage uses in-process fake models and persistence. It covers pressure-triggered conversation summaries, summary failure, one bounded overflow retry, root/child Bash-result pruning, journal durability before retry and notification, public result uniqueness, replay and process restart, request-budget parity for both backends, auxiliary-response identity and offloaded-image placeholders. Compaction-budget tests exercise real AI SDK serialization with an in-process upstream that rejects budgets above configured limits, including native summary execution, root/child routes, missing limits, smaller explicit budgets and ordinary-call precedence. They do not establish real-provider summary quality, billing, image-budget behavior or production performance; verify-be remains an explicitly requested acceptance path.

### Repository sources in Brain sandbox startup

Brain sandbox startup forwards the server-resolved Git source URL, checkout ref and mount path through `startup_context.sources`, both when creating the runtime and when provisioning a sandbox lazily or during prewarm. Lazy provisioning resolves the current public Session resources before constructing the manager request. Source payloads exclude repository credentials; the outbound proxy continues to inject those after requests leave the sandbox. An empty source list is encoded as an array. Setting only the working directory cannot initialize a repository.

领取接口对缺少或错误的 fleet token 返回 401，对缺少 `X-Worker-ID` 或越界的 `block_ms` 返回 400；release 接受 `admission_failed`、`shutdown`、`idle` 与 `permanent` 四种原因，领取已不属于调用方时返回 409。响应设置 `Cache-Control: no-store`，运行日志只记录 `worker_id`、`code_session_id`、`worker_epoch` 等元数据，不记录凭据。

## 模型 API backend

统一模型配置使用 `session_context.models`，替换旧 `model_backends`。Server 与 Brain 必须成对更新：先停止接收新会话并等待现有任务结束，停止旧 Brain 与所有旧 Server，再执行数据库迁移并启动新版 Server、Brain。不能按混合版本滚动发布；旧 Brain 读取不到 `model_backends` 时可能按 Messages 路由，新 Brain 读取旧 Server 时同样可能回退。回滚也须同步恢复 Server、Brain 和数据库结构，迁移前需备份模型参数。

Provider 的 `api_backend` 决定 Brain 模型适配器，当前支持 `messages`、`chat_completions` 和 `responses`。
`GET /v2/sessions/{id}` 为 claim transport 在 `session_context.models` 返回当前组织 的
模型路由索引，每项包含模型参数和 Provider 的 api_backend，不包含上游 URL 或 Key。映射构建失败返回 500 `api_error`，
公开文案为 `Could not resolve model API backends`；MCP 配置构建失败保留独立的 MCP 错误文案。
子 Agent 继承与覆盖模型、运行时切换模型均按实际
请求 model 查表。旧服务端没有该字段时沿用 Messages；显式映射中缺少模型或 backend 不支持时失败。

```mermaid
flowchart LR
    Runtime[Brain 主 Agent / 子 Agent] --> Adapter["llm-ai-sdk 插件<br/>AiSdkAdapter"]
    Adapter -- route / history / 回调 --> OMA["OMA 模型配置<br/>model.ts · model-provider.ts"]
    OMA --> SDK["@ai-sdk/anthropic / @ai-sdk/openai-compatible"]
    Adapter -- doStream --> SDK
    SDK --> Transport[OMA fetch transport]
    Transport --> Proxy[Go 模型代理]
    Proxy --> Lifecycle[请求 span / 公开事件 / 用量]
    Proxy --> Provider[Organization Provider]
```

DSH 仍使用 provider `oma`，它表示平台模型适配器，不是用户配置的 Provider。路由映射在会话注册与
恢复时读取，Go 每次代理请求重新解析 Provider 并检查 backend。运行期间修改 Provider backend
可能使旧映射失效，此时明确报错并要求重新加载会话配置，不静默切换协议或自动重发。

Brain 只依赖 Vercel AI SDK 的 provider 层：`@ai-sdk/anthropic` 处理 Messages，
`@ai-sdk/openai-compatible` 处理 Chat Completions，`@ai-sdk/openai` 处理 Responses，三者都输出同一种 `LanguageModelV4`
stream part，并精确锁定版本。Brain 不引入 `ai` 核心包，也不使用其 `streamText`、重试或
工具执行循环；只调用 `doStream`，SSE 解析、协议字段编码和分片工具参数累积由 SDK 负责。
三种 provider 都以字符串追加累积工具参数，大参数流保持线性耗时，
`chat-completions.test.ts` 用 400 KB 参数守住该性质。

### 通用 adapter 与 OMA 配置的边界

协议转换位于 `oma-brain-dsh/src/llm-ai-sdk/`，按 DSH 插件形态组织（`name`、`inject: ["llm"]`、
`apply`、`Config`），只依赖 `@ai-sdk/*` 与 `@deepseek-ai/*`，不导入任何 OMA 模块；
`tests/llm-ai-sdk.test.ts` 守护该依赖方向。它目前只有 OMA 一个使用者，因此留在仓库内；
出现第二个使用者时可原样发布为独立 DSH 插件包，并补充模型目录、上下文窗口和配置化路由。

- `route.ts`：`AiSdkRoute` 描述一次调用使用的 `LanguageModelV4`、replay 格式名、是否需要签名
  reasoning、默认输出上限和 provider options；`AiSdkAdapterOptions` 定义 `route`、`history`
  与 `onCallStart`、`onRequestBody`、`onMessageID` 回调。
- `prompt.ts`：把 DSH 历史转换为 AI SDK prompt。系统提示合并为首条 system 消息；
  工具调用参数解析失败时保留 `__unparsedToolInput` 占位对象；工具结果支持文本与原生图片，
  错误结果映射为 `error-text`。Messages 图片保留在 tool_result 内，Chat 图片在连续工具结果后投影为 user 内容。Messages 的已选档位写入 `providerOptions.anthropic.effort`，由 SDK 序列化为 `output_config.effort`；这条路由不把 AI SDK 的通用 `reasoning` 交给 `@ai-sdk/anthropic`，避免它按模型名改写成 `thinking.budget_tokens`。Chat 仍传递该通用参数，由兼容 SDK 写成 `reasoning_effort`。Responses 也传递该通用参数；`@ai-sdk/openai` 只对 o 系列和 gpt-5 及以上把档位写入 `reasoning.effort`。Responses 路由在交给传输层之前，若正文还没有 `reasoning.effort`，就补上已选档位，不启用 `forceReasoning`，因此不改 system 消息角色，也不去掉 `temperature`。传输层只转发已经定稿的正文。需要签名的路由只在同格式 replay 带有 `signature` 或
  `redactedData` 时回传 thinking，否则降级为文本；其他路由以 reasoning 回传
  （Chat 为 `reasoning_content`）。temperature 与 stop 原样传递，每次调用附带 DSH
  `attributionHeaders()`。
- `stream.ts`：把 stream part 映射为 DSH `StreamChunk`。内容块按 SDK part ID 首次出现顺序
  编号：Messages 的文本与 thinking 对应原生 content block index，Chat 依次为 reasoning、
  文本和各工具，与 Go observer 的编号一致（规则见 `messages-proxy.md`）。block-end 在终态统一发出；`tool-calls` 必须含工具，
  `stop` 不能含工具，`length` 映射为 max-tokens，其余结束原因或缺少终态均视为
  `TRANSPORT` 失败，无内容为 `EMPTY_RESPONSE`。
- `adapter.ts`：`AiSdkAdapter` 串联上述步骤，处理取消并把错误转换为 `LlmError`。
- `index.ts`：插件入口，按 `providers` 注册 adapter。

OMA 侧只提供配置，由 `plugin.ts` 以 `providers: ["oma"]` 加载插件：

- `model-provider.ts`：按会话取得 assignment 与实际模型的 backend，每次请求用当前 model token
  创建 provider，Messages 使用 `authToken`（Bearer），Chat 使用 `apiKey`（Bearer）。自定义 fetch
  只允许向对应 Go 代理路径发送 POST，删除 `x-api-key`，为子 Agent 设置
  `X-Claude-Code-Agent-Id`，禁止重定向，流空闲超时 300 秒。两种协议的普通请求使用当前模型的[自动输出预算](#默认输出预算)。
  直接调用适配器且指定 `maxTokens` 时优先使用该值。Messages 关闭 SDK 默认的
  `eager_input_streaming`；Chat 把 `max_tokens` 改名为 `max_completion_tokens`，未配置时也发送默认上限。
- `chat-reasoning.ts`：Chat 响应进入 AI SDK 前按与 Go 相同的规则规范化 reasoning 字段，
  只保留 `reasoning_content`，弥补 SDK 只识别 `reasoning_content ?? reasoning` 的差异。
  按完整 SSE 事件处理：多行 `data:` 先按规范拼接再解析，只有负载包含 `"reasoning` 的事件
  才会改写为单行 `data:`，其余事件与 `id:`、`event:` 等字段原样通过；跨网络分片的行先缓冲，
  保留 CRLF，并移除失效的 `content-length`。
- `model.ts`：`omaModelOptions` 组合路由，并用回调维护 `modelResponses`、记录系统提示诊断；
  `history` 把旧 `kind=pi-ai` replay 中的 `thinkingSignature` 转为 `oma-messages-v1` 签名。

错误以 `LlmError` 抛出，由 DSH 运行时转换为终态 finish chunk。HTTP 错误优先读取响应体
`error.message`，按上下文超限、额度耗尽、429、401/403、5xx 分类；流内错误同样分类。
对已实际观察的 HTTP 400 `InternalError.Algo.InvalidParameter: Range of input length should be [1, N]`，
只有原请求包含非空文本输入时才识别为上下文超限，交给既有的一次有界压缩恢复。
空输入、缺少请求证据、其他参数范围及非 400 响应保持原错误分类，不能把所有参数错误当作可压缩重试。
该识别补足字符估算低估 Unicode 输入时的恢复路径，不改变 token 估算、压缩阈值或重试上限。
取消时 adapter 主动取消 SDK stream，从而关闭到 Go 代理的 HTTP 响应体。

replay 继续使用 `oma-messages-v1` 与 `oma-chat-completions-v1`。response 保存模型消息 ID、
Go Request-Id 与原始结束原因；blocks 保存每个内容块的公开事件索引，Messages 另存
thinking 签名或 redacted 数据。CCRv2 实时预览、完成消息与历史恢复使用这些元数据生成
同一组稳定事件 ID。旧 `kind=pi-ai` replay 中的 `thinkingSignature` 仍可回传。

Worker 单测位于 `oma-brain-dsh/tests/chat-completions.test.ts` 与 `adapters.test.ts`，覆盖异常流、
HTTP 与流内错误、取消、工具分片、大参数线性耗时、用量尾帧、历史编码、公开身份、
主子模型 backend 选择和凭据轮换。

`Read(file_path)` 沿用沙箱现有 MCP read 工具。Brain 对图片结果校验、归一化并保存到远端 AttachmentStore 后，才生成包含原生 image 的 tool/result；日志不保存图片字节。文本结果继续保留原有 rawOutput 语义，图片转换失败返回工具错误。完整链路与黑盒验收见 [远端图片附件](brain-image-attachments.md#read-图片工具结果黑盒验收)。

`oma-brain-dsh/tests/chat-runtime.test.ts` 通过原生 Brain 与本地协议 fixture 执行工具审批、工具结果下一轮回传、关闭后历史恢复，确认恢复不会重复执行已完成的工具。该测试不连接真实模型或 Worker 沙箱。

### 默认输出预算

Messages 和 Chat Completions 使用同一套自动预算。Brain 取模型的 `max_output_tokens`（缺省 32768）作为候选上限，按当前上下文窗口（缺省 262144）调用原生压缩校验。候选值过大时，选择能通过校验的最大正整数。若连 1 token 都无法通过，则保留候选值并沿用原生告警。模型目录中的声明值保持不变。

| 上下文窗口 | 声明输出上限 | 普通请求自动预算 | 元数据 `defaultMaxTokens` |
| --- | --- | --- | --- |
| 缺省 | 缺省 | 32768 | 省略 |
| 100000 | 缺省 | 21980 | 21980 |
| 200000 | 199999 | 121980 | 121980 |

配置了输出上限或自动预算发生下调时，`defaultMaxTokens` 报告有效的自动预算。会话每轮按当前模型重新绑定预算。直接调用适配器时，普通请求显式传入的 `maxTokens` 优先。Chat 通过 `max_completion_tokens` 发送选定的上限，推理和正文共享预算。

`purpose=compaction` 的摘要请求使用独立上限，取请求预算和模型声明上限（缺省 32768）的较小值。上表最后一行中，摘要请求 65536 token 时仍可使用 65536。

## 懒加载沙箱的 Provider 过期恢复

Brain 保持运行而沙箱已被 Provider 删除时，下一次 MCP 调用先连接原沙箱。可恢复的 paused 沙箱继续复用；明确的 Provider 404 映射为 `sandboxruntime.ErrSandboxNotFound`。Runner 只把该错误对应的原沙箱记录标记为 failed，并沿用当前 Work 和 Code Session 创建 replacement，重新准备挂载和环境管理器。临时网络错误、鉴权错误或服务端错误保留原记录并返回错误，不据此销毁或替换沙箱。

并发 MCP 请求通过既有 Work 事务锁及 `CreateEnvironmentSandbox` 的 pending 检查复用同一个 replacement。恢复不更换宿主机 Brain 的 Code Session 或 worker epoch。Provider 已删除的临时文件与进程无法保留，持久化事件和已提交 Filestore 内容不受影响。

本地端口查询前也执行 SDK Connect，使 paused 恢复及过期错误分类与云端一致。端口查询本身返回 404 时同样识别为沙箱已删除。单测检查暂停连接、缺失分类及服务端错误保留；实际开发环境验收包含首次 Bash 调用、超过 TTL 后再次调用和环境信息查询。

## 端口地址工具

`launch.tools` 含 `get_port_url` 时，Brain 注册同名工具；服务端只在启用 `session_ports` 时下发它，Brain 不需要知道部署开关，经 `POST /v2/ccr-sessions/{id}/port-url` 用 ingress token 取地址，不访问沙箱，子线程调用带 `X-OMA-Session-Thread-ID`。
该工具与 web 工具同在 host-tools 插件中注册，工具列表刷新时一起增删。端口范围在本地先校验，成功结果是纯文本 URL。工具描述说明只监听 127.0.0.1 的服务可直接访问，避免模型建议改成 0.0.0.0。合同、开启方式与错误见 [Session 端口访问](session-port-access.md#agent-内置工具-get_port_url)。服务端启用 `session_ports` 前必须先部署包含该工具的 Brain，否则默认配置的 Agent 的 `launch.tools` 会被旧 Brain 以 `Invalid launch tools` 拒绝。

## DSH 自定义工具与问卷工具

主 Agent 显式启用 `ask_user_question` 后，Brain 注册 `AskUserQuestion`，不访问沙箱。
参数采用 DeepSeek 的 `questions`：每题必填唯一 `id`、`question`，可选 `header`、`options`、`multi_select`。
答案为 `{answers:[{id,selected,custom?}]}`；单选自由文本替代选择，多选自由文本补充选择。
沿用 `agent.custom_tool_use` / `user.custom_tool_result` 和现有控制通道，按调用 ID、问题 ID 关联答案。
服务端通过 `externalResult` 返回结果，不再兼容旧 Claude Code 的 `updatedInput.answers`。

对于 `Agent.tools` 或会话覆盖中声明的通用 `type: "custom"` 客户端工具，Brain 经 `session_context.custom_tools` 直接调用 `ctx.tools.register` 注册并启用并发安全（`isConcurrencySafe: () => true`），调用时不触发沙箱冷启动，复用相同的 `control_request` → `agent.custom_tool_use` + `requires_action` → `user.custom_tool_result` → `control_response.externalResult` 与跨重启 `/worker/question-result` 恢复路径：

```mermaid
sequenceDiagram
    participant Client
    participant Server as OMA Go Server
    participant Brain as oma-brain-dsh
    participant Model as LLM
    Brain->>Server: GET /v2/sessions/:id
    Server-->>Brain: session_context { runtime_tools, custom_tools }
    Brain->>Model: Prompt + verbatim custom input_schema
    Model-->>Brain: tool_use (1..N custom tools)
    Brain->>Server: control_request (can_use_tool)
    Server-->>Client: agent.custom_tool_use + session.status_idle(requires_action)
    Client->>Server: user.custom_tool_result (processed_at=now)
    Server->>Brain: control_response (externalResult)
    Brain->>Model: Next request with tool_result
```

不新增依赖、接口或存储；取消、线程归属、epoch 与恢复沿用现有机制。

## 会话关闭与复制确认

关闭会话时，先停止并等待子 Agent，再确认根会话及子线程的原生日志复制队列，之后才销毁根 Agent 和共享沙箱 Provider；根 Agent 销毁后再次刷新并排空复制队列，保留关闭期间产生的最终事件。复制失败仍完成资源清理并返回错误，不能在工具结果尚未确认时提前销毁共享 Provider。

## 运行时标价与预算

`GET /v2/sessions/{id}` 在已有 ingress 和线程权限校验后返回 `session_context.billing`。Brain 注册时保存到 `assignment.launch.billing`，每次请求前与工具权限一起刷新。字段包含共享会话预算、累计费用、剩余金额、触顶状态，以及主模型和配置子模型的价格快照；未知价格为 null，不向 Worker 暴露完整目录或凭据。

对于 Messages、Chat Completions 和 Responses，模型代理用 `X-Oma-Session-Budget: reached` 标记预算拒绝。Brain 保留原请求并查询会话预算状态，提高或移除预算后重发同一请求。旧日志中的 `budget_paused` 完成记录和预算终止事件仍能重放，不额外发布通用失败或成功结果。`model_price_unavailable` 停止当前请求，价格恢复后可重新发起输入。子线程共用会话预算，最终费用以服务端请求结算为准。

## 供应商限流与重试

供应商 HTTP429 的明确 `concurrency allocated quota exceeded. please try again later.` 并发限流信息按 `RATE_LIMIT` 处理，复用每步最多4次的现有有限退避和 Retry-After 上限。其他真实账户余额、credit 或 insufficient_quota 耗尽继续为不可重试 `QUOTA`，400工具输入错误和 context overflow 也不变。回归使用同一真实供应商文字通过实际 HTTP适配器及完整 Brain 重试流程验证，原失败及尝试不会改判或重置。

### Responses 适配

Provider backend 支持 `responses`，通过原生 OpenAI provider 调用 `/v1/responses`，显式 `store=false`。重放格式为 `oma-responses-v1`；工具结果通过 `function_call_output` 续接，未提供的 finish reason 不写入重放对象。原生运行时回归覆盖实际工具执行及下一轮响应。代理解析终态用量与费用并结算会话预算，公开输出使用与 Brain 一致的响应 ID 与内容块索引，沿用稳定 ID 去重。

### Responses 加密推理重放

Responses 使用 `store: false` 时，Brain 将推理块的 `itemId` 与 `reasoningEncryptedContent` 写入重放状态，工具执行后的下一轮和会话恢复均通过 SDK 的 OpenAI provider options 还原。仅 `oma-responses-v1` 格式读取这些字段，避免跨协议重放；Anthropic 签名和隐藏推理仍使用原有状态字段。
