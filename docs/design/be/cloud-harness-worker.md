# 云端 Harness Worker

`environment_runner.cloud_harness: true` 默认关闭；开启后，新建云端 Session 默认选择 `cloud_harness`，同时支持在 `POST /v1/sessions` 请求中通过可选字段 `execution_runtime`（`"cloud_harness"` 或 `"oma_brain_dsh"`，省略时按默认规则解析；`"cloud_harness"` 仅允许用于 `cloud` 类型环境）按会话选择运行引擎，并在 Session 响应中返回非空的 `execution_runtime`。`/api/bootstrap` 通过 `session_execution_runtimes`（`available`、`default`）向前端暴露可选引擎，Console 新建 Session 弹窗据此提供 Harness 选择并在 Session 列表与详情头部展示对应引擎。由于 `oma-brain-dsh` 仅认领 `worker_transport = "claim"` 的会话而 `oma-harness-worker` 仅处理 `execution_runtime = "cloud_harness"` 的队列，两套 Worker 可在同一个 `oma-server` 下并发运行；本地 `scripts/restart-dev.sh` 在 `cloud_harness: true` 时会同时拉起 `oma-harness-*`（LLM 推理回合）、`oma-tool-worker`（MCP 与沙箱工具/启动无状态执行池）与 `oma-brain`。新建 `cloud_harness` 会话在 `POST /v1/sessions` 阶段同步完成 `code_session` 初始化及运行时元数据绑定，不再创建 `environment_work` 也不依赖 `EnvironmentRunner` 的后台轮询协程。已有 Harness Session 的运行时记录在数据库中，这些会话的输入投递需要保持开关开启。

文本输入使用 `initial_events` 或 Session Events API 中的 `user.message`。选择响应也使用 Session Events API。通过 Session SSE 发布文本预览和最终回复，并将最终回复写入 Session Events 历史。每条输入单独排队，同一 Session 按接收顺序处理。模型使用 Agent 上配置的 ID，由受信任的 `oma-harness-worker` 在进程内通过 `messages.DirectExecutor` 解密所属供应商凭证并按 `api_backend`（`messages` -> `/v1/messages`、`chat_completions` -> `/v1/chat/completions`）复用常驻连接池直连上游供应商，实时预览与已提交事件经进程内 `codesessions` / `sessions` 事件汇聚直推 NATS `sessionfanout`（公开 HTTP `/v1/messages` 与 `/v1/chat/completions` 网关仅服务外部不可信沙箱，拒绝 `cloud_harness` 回环请求）。下面是直接生成文本的路径。

```mermaid
sequenceDiagram
    participant C as Session API (oma-server)
    participant D as PostgreSQL
    participant N as NATS (JetStream + sessionfanout)
    participant W as oma-harness-worker (直连运行时)
    participant U as 上游模型供应商
    C->>D: 同事务提交公开用户事件和内部输入
    C->>N: InputSender 发布输入至 OMA_HARNESS_TURNS
    W->>N: Messages(PullMaxMessages=1, PullExpiry=30s) 持续拉取
    W->>D: 确认内部队首并领取回合租约（返回 Session + Watermark）
    W->>W: L1/L2 对账加载线程历史并合入本次输入
    W->>D: BeginHarnessModelTurn 同事务确认用户输入并提交 span.model_request_start
    W->>N: sessionfanout 发布用户输入确认与 span.model_request_start
    W->>U: DirectExecutor 常驻连接池直连上游流式接口并实时观测用量与错误
    U-->>W: 返回上游 SSE 流
    W->>N: 进程内按块顺序直发 sessionfanout 实时预览（必要时落库 thinking 完成事件）
    W->>W: 按模型结果决定完成、执行工具或等待选择
    W->>D: EndModelRequest 校验租约 epoch 并同事务提交公开回复、会话历史和回合状态
    W->>N: sessionfanout 发布最终事件并即时派发后续工具/回合 Outbox
    W->>N: DoubleAck 确认并结束当前投递
```

`internal/cloudharness` 定义共享的状态机与传输契约（`Work`、`Transition`、`StepInput`、`InputSender`）、事件驱动纯函数回合调度核心 `Reduce(TurnState, TurnEvent) -> TurnDecision`（按领域拆分为 `transition_model.go`、`transition_tool.go`、`transition_compaction.go`、`transition_interrupt.go`，统一收口模型结束/失败重试、工具批次/审批/子 Agent 推进、压缩结果与用户中断的下一步状态转移决策；`internal/db` 事务仅负责加锁读取最小状态、校验租约与按 `TurnDecision` 执行持久化写入和 Outbox 派发）以及唯一的单步模型编排核心 `StepPipeline`。OMA 的 Worker 从 JetStream 每次领取一条输入，通过 `StepPipeline.RunModelStep` 驱动单步模型调用，并由 PostgreSQL 租约与 NATS Outbox 编排外部回合与工具调度。`oma-harness-worker` 作为受信任控制面服务直接持有 `secrets.Service`、`tunnels.Broker` 与 `codesessions.Handler`，在进程内直连上游供应商、查询/发现 MCP 工具目录、读取会话技能、等待工具批次并完成控制面工具结算，不再依赖 `oma-server` 的 HTTP 内部接口或 `OMA_API_URL`。

模型适配层调用一次 Fantasy 的 `LanguageModel.Stream`，按流事件触发 Worker 的 `OnTextDelta`、`OnReasoningStart` 和 `OnReasoningEnd`，同时收集并校验工具参数（非合法 JSON 对象时归一为 `INVALID_TOOL_ARGUMENTS`），并按到达顺序保留完整的推理块（含文本、Anthropic `signature` / `redacted_thinking` 数据及路由来源/请求前缀 SHA-256 `prefix_digest`、OpenAI Responses 加密推理元数据以及空推理占位语义）。模型流正常结束后，适配层返回包含 `Reasoning`、`Text` 与 `Calls` 的 `ModelCompleted`，并在多步工具续跑时将其还原为有序的 `fantasy.ReasoningPart` 回传（跨 provider/model 切换自动降级剥离异构推理块，Anthropic 路由在系统提示词、工具或前缀历史因压缩/剪枝/卸载变更导致 `prefix_digest` 不一致时自动剥离过期签名块）。适配层同时支持透传采样参数（`Temperature` / `TopP` / `TopK` / penalty）、`UserAgent` 与自定义请求头，内置基于 `Keepalive` 与分片到达重置的 5 分钟流空闲超时看门狗（`DefaultStreamIdleTimeout` -> `TIMEOUT`），并将 `*fantasy.ProviderError` 与内容拒绝（`CONTENT_REFUSED`）统一归一化为结构化 `*llm.Error`；模型以 `FinishReasonStop` 正常结束但无文本（含空内容或仅含推理块）时允许正常结束并保留用量与推理块，空内容消息（及推理块因跨路由/前缀不匹配被剥离后变空的助手消息）在派生发往上游的对话历史时自动省略，不向上游注入空助手消息。

线程执行层先准备输入，再执行模型，最后提交模型结果。输入阶段校验消息和工具结果是否匹配当前工作。模型完成阶段根据回复决定下一项工作。纯文本结束回合，普通工具生成工具任务，根线程的 `AskUserQuestion` 进入等待用户选择。Worker 在进程内直接调用 `ApplyHarnessModelFrame(HarnessModelFinish)` / `EndModelRequest` 完成结算：事务按 `worker_epoch` 校验租约并一起提交历史、公开事件和下一阶段，提交后立即异步触发工具执行或下一队首回合的 Outbox 派发。工具由下一项已领取任务执行。这对应 Infinity 先同步历史、再执行工具动作的顺序。

Worker 按平台规则、Environment、Agent 或 specialist 指令、工作目录与 Memory 目录的顺序组装 system 文本。时间上下文由独立的 `ext/timecontext` 插件（`oma-time-context`，内置 Go 标准库 `_ "time/tzdata"`）在 `PreStepMiddleware` 中按 10 分钟最短间隔持久化注入到对话历史（带 `<system-reminder>` 边界，默认使用 `Asia/Shanghai` 时区），不改写 system 前缀。每次模型请求按实际选中的模型查询所属组织的模型目录，并将命中的 `CatalogModel` 直接传给进程内 `DirectExecutor`，根据供应商 `api_backend` 选择 Fantasy 的 `anthropic`（请求上游 `/v1/messages`）、`openaicompat`（请求上游 `/v1/chat/completions`，含 `stream_options.include_usage=true` 及压缩摘要请求）或 `openai`（请求上游 `/v1/responses`，并强制对所有路由模型启用 Responses API）适配器；若当前 Agent 或子 Agent 快照配置了合法 `model.effort`（`low`/`medium`/`high`/`xhigh`/`max`，子 Agent 与内联子 Agent 均不继承父 Agent 的 `effort`，Compaction 首次摘要请求沿用当前线程的 `effort`），Anthropic 路径对齐 Crush 通过 `anthropic.ProviderOptions.Effort` 开启对应强度（输出 `output_config.effort` 与 `thinking: {type: "adaptive"}`，不对 `effort` 自动附加 `anthropic-beta: interleaved-thinking-2025-05-14`），OpenAI-compat 路径通过 `openaicompat.ProviderOptions.ReasoningEffort` 透传，Responses 路径通过 `openai.ResponsesProviderOptions` 设置 `reasoning_effort` / `reasoning_summary` / `include` 并在传输层对非 OpenAI 命名模型补写缺失的 `reasoning.effort`。`DirectExecutor` 在读取上游响应体的同时原位解析完成时间、token 用量、上游请求 ID 与错误分类，并按块语义区分同序号思考块与文本块；推理正文与签名仅随完成帧私有字段提交并写入 `harness_conversation_history`，对外 `agent.thinking` 预览与公开事件继续保持零内容脱敏。首轮、工具续跑和子 Agent 请求都将配置的 `max_output_tokens` 传给 Fantasy。模型未配置该字段时使用 256,000 token（与 DSH `llm-deepseek` 默认值一致）。规则按 Harness 的工具与线程能力调整，详见 [Agent 分层系统提示词](agent-system-prompt.md)。

## 静态步骤扩展管线（阶段 1）

为在不修改核心模型循环的前提下挂载提示词段落、动态上下文、步骤前注入、压缩决策与错误恢复，`internal/cloudharness` 独立承载静态编译期装配的 `Extension`、`ExtensionBuilder`、`PromptAssembler` 与不可变 `StepPipeline`（核心包与除 `ext/llm/fantasy` 外的全部扩展包仅依赖 Go 标准库，零 OMA 内部包与零第三方依赖，且禁止核心包反向 import `ext/*`，由 `internal/cloudharness/boundary_test.go` 在单测中静态守卫）；所有通用内置扩展剥离至 `internal/cloudharness/ext/{compaction,llm,promptctx,systemprompt,timecontext,tokenmeter,toolpolicy,persistence,attachment,preset,subagent,skill}` 子包（其中 `ext/llm/retry` 与 `ext/llm/fantasy` 作为同级独立子插件，同级插件隔离由 `boundary_test.go` 守卫；仅 `ext/llm/fantasy` 允许依赖第三方 `charm.land/fantasy` / `golang.org/x/net/http2` SDK，仍严禁依赖任何 OMA 内部包，使 `internal/harnessworker` 对 `charm.land/fantasy` 保持零直接依赖），通过编译器强制校验其仅消费公开 `Extension` API：

- **`PromptAssembler`**：将可缓存的 `PromptSection`（按 `(Order, Name)` 排序、首尾空白规范化后去空拼接、同 `Name` 后注册覆盖、支持唯一 `Complete` 整段覆写并在冲突时报错）与 cache-safe 的 `PromptContext`（禁止重名、按 `(Order, Name)` 排序、支持注册级与单步级 `SuppressOptionalContext` 仅保留 `Required: true`）解耦；提供 `RefreshContexts` 支持 `PreStepMiddleware` 在路由/压缩准备后仅重算运行时上下文，并由 `StepPipeline.PrepareStep` 在 `RunPreStep` 后置守卫 `Complete` 与可选上下文抑制不变量。
- **管线执行闭环由 `cloudharness` 自身拥有，宿主按步显式装配**：
  - `StepPipeline.PrepareStep` 统一执行 `AssemblePrompt -> RunPreStep -> EnforceInvariants`（`PreStepMiddleware` 按 `(priority, seq)` 形成 waterfall，可改写提示词/历史、通过 `PreStepRequest.RefreshContexts` 刷新上下文、返回 `InjectedMessages`，或以 `Reject: true` 短路返回包装 `ErrStepRejected` 的 `*StepRejectedError`；在 `oma-harness-worker` 中由 `settle` 执行 `HarnessModelRejected`，仅在结算成功后 `DoubleAck`，不发起模型请求，根线程收敛为 `completed`/`end_turn`。子线程将拒绝写成父批次中的失败结果，由最后一个完成的任务推进父回合，详见[子代理与异步工具重放](cloud-harness-trace-conformance.md#p3-子代理与异步工具重放)）。根线程和子线程共用的 `Finish` 仅对 `HarnessModelRejected` 允许缺少 `model_started_at`，仍校验会话、线程、回合、运行状态、epoch 和租约有效期。若拒绝结算返回 `ErrWorkerEpochMismatch`，旧 Worker 不得推断回合已中断，不发送 Ack 或 Nak，保留新持有者的投递或等待 AckWait 重投。
  - `StepPipeline.ExecuteModel` 统一执行模型尝试、失败时的 `ModelErrorMiddleware`（决定 `ModelErrorPropagate` 或携带改写后历史/提示词的 `ModelErrorRetry`，外层熔断默认上限 `DefaultMaxModelErrorRetries = 16`，由各恢复扩展独立管理自身重试预算）与成功后的 `PostModelMiddleware`；每次步内重试前依次执行 `RefreshPromptContexts -> RunRetryContext -> EnforceInvariants -> InjectedMessages 去重与合并 -> ProjectHistory`，确保溢出压缩或错误恢复改写历史后自动补录被裁掉的 `runtime-context` / `time-context` 快照并重跑历史投影（且不重复执行 `PreStepMiddleware`）。
  - `StepPipeline.RunModelStep` 与纯函数 `ComputeModelTransition` 作为唯一单步模型编排真源，统一串联 `PrepareStep -> InjectedMessages 去重 -> ProjectHistory -> OnModelStart -> ExecuteModel -> ComputeModelTransition -> Commit -> CheckTurnStopping`；已移除仅用于内存单测的 `AgentSystem` / `MemoryInputQueue` / `DeferQueue` 驱动壳，由分布式 `oma-harness-worker`（`runModelStep`）按步构造 `stepExecution`（通过显式 `stepParams` 与 `stepHistorySeqs` 绑定 `session`/`claim`/`model`/持久化 store 与序列边界，不再通过 `context.WithValue` 传递或共享跨步可变压缩状态）直接驱动；`ext/llm/fantasy.FantasyModel.CompletePrompt` 实现 `PromptModel` 接口，直接消费每步及重试后的 `AssembledPrompt`。
- **通用内置扩展（Capability Seam 注入，位于 `internal/cloudharness/ext/*`）**：`ext/systemprompt` 对齐 DeepSeek Harness `dsh-system-prompt` 的高收益云端能力（中心化稀疏槽位常量 `OrderPlatform`/`OrderEnvironment`/`OrderPolicy`/`OrderToolGuidance`/`OrderAgentInstructions`/`OrderSessionContext` 等、工具排序配置 `DefaultSandboxToolOrder` 与 `<unlisted-tools>`、可选 `PersonaPrefix`/`PersonaSuffix` 与 `IncludeRuntimeContext` 抑制、opt-in 严格 `{{name}}` 变量插值，以及基于 `MessageSourceRuntimeContext` + 压缩边界无状态去重的持久化 runtime-context 快照）；`ext/promptctx` 提供 `NewBasePromptExtension`、`NewTimeContextExtension`、`NewPreStepInjectorExtension` 与 `NewHistoryProjectorExtension`；`ext/timecontext` 提供对齐 `oma-brain-dsh` 的 `New`、`NewOMAWrapper` 与 `NewOMAExtension`（内置 Go 标准库 `_ "time/tzdata"`，默认使用 `Asia/Shanghai`，在 `PreStepMiddleware` 中按 10 分钟刷新间隔生成带 `source.kind=time-context` / `form=snapshot` / `sampled_at_ms` / `sections` 的持久化时间快照，支持耗时计算及外层 `<system-reminder>` 边界包装，压缩任务不经 `PreStepMiddleware` 自动不注入）；`ext/tokenmeter` 提供对齐 DeepSeek Harness `dsh-token-meter` 的独立 token 计量扩展（保留 Go UTF-8 字节密度 + `ROLE_OVERHEAD`/`BLOCK_OVERHEAD` 启发式、规范请求信封摘要 `EnvelopeDigest`、Tools Schema 计价、按路由动态图片/文件定价 `RoutePricing` 与 `ErrImagePricingMismatch` 校验、以及基于最近一次成功请求真实用量的 **Provider Usage 锚点 + 带符号 Surface Delta** 计量，不引入单机日志全量重放或客户端投影）；`ext/compaction` 提供共享压缩契约（`ToolPairingCache`、`CheckpointMessage`、`HistoryPruner`、`SummaryErrorRecoverer`、`TokenMeter` / `ContextualTokenMeter`）与 OMA 默认兼容的 `NewAutoCompactionExtension`，并在三个独立子包中分别承载对齐 DeepSeek Harness 的插件 `ext/compaction/basic`（上下文溢出识别复用 `ext/llm`）、`ext/compaction/pruner` 与 `ext/compaction/imageoffload`（三者彼此零互相 import，由 `boundary_test.go` 静态守卫）；`ext/toolpolicy` 提供纯算法输出截断（`TruncateToolOutput`）与落盘预览格式化（`SpillStore` / `FormatSpilledText`）。`oma-harness-worker` 仅作为薄宿主适配层向这组通用扩展注入 OMA Provider（默认装配 `system-prompt`——注册 `DefaultSandboxToolOrder()` 并将 L0/L1/L3/L4 拆分为具名有序段 `oma:platform`/`oma:environment`/`oma:instructions`/`oma:session`、保持渲染结果逐字节兼容——以及 `oma-time-context`、`tool-skill`、`repeat-guard`、`mcp-instructions`、`token-meter`、`compaction-image-offload`、`compaction-basic` 与 `llm-retry`——内置 `pruner` 与 `imageoffload` 摘要恢复并完全对齐 `dsh-compaction-basic` 的单轨自动压缩模型（`PostModelAutoCompact: false`，仅在 `PreStep` 步前压力检查与 `ModelError` 溢出恢复中同步执行压缩，并在表面替换后通过 `ResettableTokenMeter` 立即清零过期 `TokenAnchor`，消除回合末尾无效压缩及与 `TurnStoppingHook` 续跑的状态机互斥），并通过 `llm.Caller` 默认接入 `ext/llm/fantasy.Client`；同一次 `directModelRun` 内步内重试复用已开启的 `span.model_request_start`；媒体懒加载在图片预算校验与卸载通过后再按需从 S3/LRU 拉取）。调用方可通过 `Worker.WithCompactionConfig`、`Worker.WithLLMCaller`、`Worker.WithLLMRetryPolicy`、`Worker.WithLLMRetryInlineMaxDelay`、`Worker.WithStreamIdleTimeout`、`Worker.WithExtensions` 或 `Worker.WithStepPipeline` 静态配置或叠加扩展。
- **两级 LLM 重试与跨 Worker 重调度（`ext/llm` / `ext/llm/fantasy` / `ext/llm/retry`）**：`ext/llm` 提供对齐 DeepSeek Harness `dsh-llm` 的纯标准库模型契约（统一 provider-neutral `Failure`/`Code` 错误分类、上下文溢出/配额文本分类器、`Retry-After` 解析、`RetryPolicy` 解析与 `ResolveDelay`、`ComputePrefixDigest` 与 `Caller`/`CallRequest`/`StreamCallbacks`），独立子插件 `ext/llm/fantasy` 实现 `llm.Caller` 并收拢 Fantasy provider 构造、工具投影、错误归一化、流空闲超时看门狗与跨模型/签名回放隔离，独立子包 `ext/llm/retry` 对齐 `dsh-llm-retry` 在 `ModelErrorMiddleware`（优先级 300，位于 `imageoffload` 50 与 `compaction-basic` 200 之后）提供两级重试恢复：默认 `!req.Streamed` 保护 SSE 实时预览、`normal` 模式当服务端 `Retry-After > maxDelay` 时快速放弃交回下游（`always` 模式回退本地退避且提供 `OnDownstreamError` 告警回调）、为同一 `(provider, policyKey)` 连续退避链生成并复用稳定 `RetryID`、在 `ctx.Deadline()` 剩余时间不足本次等待时提前停止等待；并支持 `InlineMaxDelay`（`harnessworker` 默认 `DefaultLLMRetryInlineMaxDelay = 5s`）：无已观测费用或用量的短退避（`<= 5s`）先通过 `SaveState` 在原地退避前将 `(turn_uuid, task_uuid, step_number, retry_id, provider, policy_key, retry)` 写入 `harness_thread_state.execution.llm_retry` 并在同一租约内重试，长退避（`> 5s`）或已观测到供应商金额、非零 token 或缓存写入明细的可重试失败返回 `*llmretry.DeferredRetryError`，经 `HarnessModelDeferRetry` 原子落库 `execution.llm_retry`、重置 turn 状态为 `pending` 并释放租约，再由 `Worker.settle` 调用 NATS `message.NakWithDelay(delay)` 交由任意空闲 worker 在到期后从 `ClaimHarnessTurn.LLMRetry` 接续同一轮 `RetryID` 与剩余重试预算；新 turn、step/tool 推进或中断时自动清理 `execution.llm_retry` 且 `row.llmRetry(task)` 按 `(turn_uuid, task_uuid, step_number)` 校验防止跨步串扰；不可恢复错误或预算耗尽走 `HarnessModelTerminalError` 立即落库终态（不触发 3 次 NATS 重投放大）并顺序写入 `span.model_request_end -> session.error (retry_status=exhausted) -> session.usage -> session.status_idle (retries_exhausted)`。`Worker` 还提供 `WithLLMRetryPolicy` 与 `WithLLMRetryInlineMaxDelay` 等静态装配方法。独立压缩（`runCompactionStream`）与步内压缩（`summarizeCompactionRegion`）共用 `executeCompactionModelCall`，复用轻量 `llm-retry` 管线在未观测到用量/费用且 `delay <= InlineMaxDelay` 时执行原地短退避重试（每次重发前经 `CheckRetry` 复检预算与租约）；一旦已观测到用量/费用或退避超出 `InlineMaxDelay`，立即结算当前尝试且不写入 `execution.llm_retry`（独立压缩透传 `*llmretry.DeferredRetryError` 供外层按延迟重投，步内压缩解包为底层错误交回外层压缩引擎处理）。

```mermaid
flowchart LR
    A["AssemblePrompt (PromptSection + ToolGuidance + PromptContext)"] --> B["RunPreStep (compaction-basic -> repeat-guard -> time-context -> skills -> mcp-instructions -> custom)"]
    B -- "Reject" --> R["HarnessModelRejected"]
    R -- "提交成功" --> RA["DoubleAck"]
    R -- "租约失效" --> RL["保留现有投递，等待接管或重投"]
    B -- "Accept + Injected Dedup" --> H["ProjectHistory (compaction-image-offload -> media-resolver)"]
    H --> C["Model Attempt (Image Budget Pre-flight + FantasyModel.Complete)"]
    C -- "Error" --> E["RunModelError (image-offload -> compaction-basic -> llm-retry)"]
    E -- "Inline Retry (delay <= 5s)" --> RC["RefreshContexts -> RunRetryContext -> ProjectHistory"]
    RC --> C
    E -- "Deferred Retry (delay > 5s)" --> D["HarnessModelDeferRetry -> execution.llm_retry + NATS NakWithDelay"]
    E -- "Propagate" --> F["HarnessModelTerminalError -> session.error(exhausted) + usage + idle"]
    C -- "Success" --> P["RunPostModel (auto-compaction -> custom)"]
    P --> T["ComputeModelTransition -> Commit"]
    T -- "Pending == nil" --> S["CheckTurnStopping"]
```

### 重复工具调用提醒

Worker 默认注册 `ext/repeatguard`。它在 `PreStep` 优先级 20 读取工具裁剪和自动压缩之后的当前线程 History。只有最后一条是工具结果才检测，按调用 ID 配对完整的 assistant 批次，同一批次的相同调用计一次。用户输入和外部 Agent 消息划分轮次，运行时注入不划分轮次。

工具名、参数、结果文本和失败标志全部相同才计数。参数原文不同时比较去除多余空白、重排对象键后的 JSON，保留数组顺序和数字精度。按同一调用的重复次数和最近 5 轮的工具结果变化选择提醒。

| 级别 | 触发条件 | 提醒内容 |
| --- | --- | --- |
| L1 | 同一调用在本轮第 3 个批次或最近 5 轮中第 3 个不同轮次返回相同结果 | 尽量复用已有结果，允许合理轮询 |
| L2 | 同一调用已有 L1 且本轮达到 5 个批次或最近 5 轮均有重复，或整体检测发现最近 10 个批次中至少 8 个没有新结果 | 列出重复工具，要求先用一句话说明选择和依据，再从新方向验证、询问缺失输入、给出结论或按规则转人工三类行动中选一 |
| L3 | 本轮已经发出 L2 且最近 10 个批次均未产生新结果，或前两轮任一轮发出过 L3 且本轮最近 3 批连续没有新结果 | 要求立即纯文本回复，不再调用工具，说明阻塞原因、各项尝试得到的结论及所需的具体信息或决定 |

整体窗口可跨轮，但本轮至少要有 3 个完整批次，复发时无需凑满 10 批。一个批次中每个调用都在最近 5 轮内更早的完整批次返回过相同结果，才视为没有新结果。对照范围包括 10 批窗口以前的保留历史。并行调用互不作为同批证据，含新结果或无法可靠比较的批次不会计入。最新批次必须全部为已知结果才触发整体提醒。相同结果不能证明业务没有进展，所以各级均只建议，不拦截或重试工具，不强制终止，不缓存结果，不替代写操作的幂等保护。

每步至多注入一条 `repeat-guard/notice`。注入 ID 优先取最后一个输入的去重 ID 加前缀，缺失时使用工具调用 ID。用消息来源的调用 ID 和 `repeatLevel` 在 History 中恢复级别，缺失或为零的旧提醒按 L1 读取。同一轮的可见历史内只允许向更高级别升级。跨轮恢复历史证据和最近两轮的 L3 记录，复发提醒优先于单个调用的提醒。L1、L2 引用工具名，L3 使用固定文案。各级均不插入参数或结果。

最多回看 128 条消息、64 个结果。单次参数上限 8 KiB，结果上限 64 KiB，候选对比较预算 256 KiB。跳过已知轮询工具、空文本、媒体、裁剪和外置结果。遇到压缩检查点或不完整批次停止回溯，只计保留的完整后缀。窗口淘汰或压缩后可能重新提醒，也可能漏检。无需新增会话状态、数据库字段或摘要协议。

用 `go test ./internal/cloudharness/ext/repeatguard -bench . -benchmem` 检查检测规则和性能，Worker 默认装配由 `TestWorkerPreStepPipelineRunsBuiltInAndCustomExtensions` 校验。

注入消息的来源与形式共同决定协议。`repeat-guard` 只接受带有工具调用 ID 的 `notice`，级别允许 0 至 3，不接受上下文区段或快照更新标记。`runtime-context` 保持原有快照约束。Worker 在准备初始请求以及追加重试上下文时调用 `codesessions.ValidateHarnessInjectedMessage`，提交阶段复用相同校验。非法注入通过 `ErrInvalidHarnessInjection` 单独识别，保留原有 `ErrProtocol` 错误链，其他协议错误不因此直接判为终态。

## 工具目录组合与跨进程异步工具调度（阶段 2）

由于工具执行横跨 `oma-harness-worker`（同步/策略预检）、`oma-tool-worker`（异步派发与 MCP 执行）与 `oma-server`（沙箱结果结算），进程内同步工具管道已移除，`internal/cloudharness` 定位为无状态纯算法与单步模型管线内核：

- **工具目录纯函数组装（`internal/cloudharness`）**：
  - 模型出站请求须保留工具输入 Schema 的完整语义，包括顶层 `required`、`additionalProperties`、`$defs` 和嵌套 `$ref`。Messages 使用 `github.com/superduck-ai/fantasy` 的修复版，避免重建 Schema 时丢失约束。升级或移除 `go.mod` 中的替换前，运行 `go test ./internal/cloudharness/ext/llm/fantasy -run TestOutboundToolSchema -count=1`，在本地 HTTP 接收端核对 Messages、Chat Completions 和 Responses 三种请求。
  - 核心包保留 `ToolPool`（`sandbox`/`builtin`/`host`/`control`/`mcp`）、`ToolDefinition`、`ToolExecution`、`ToolRegistry`、`ToolStep`、`MergeToolDefinitions`、`OrderToolDefinitions` 与 `NewToolStep`。
  - `MergeToolDefinitions(layers ...[]ToolDefinition)` 统一校验定义（非空名、保留名 `<unlisted-tools>`、合法 JSON Schema 与池枚举），强制同层重名报错并允许后层覆盖前层；`NewToolStep` 按 `DefaultSandboxToolOrder()` + `<unlisted-tools>` 稳定排序（未列项按 `sandbox -> builtin -> host -> control -> mcp` 与名称排序），保证 KV Cache 前缀稳定。`ToolDefinition.Guidance` 随 `ToolStep` 可见性自动并入 `PromptAssembler`；`ext/llm/fantasy.ProjectToolStep` 仅向模型投影 `{Name, Description, InputSchema}`。
- **OMA 宿主显式编排与 NATS 异步派发边界**：
  - `oma-harness-worker` 在 `composeToolStep` 中直接收集核心工具、执行工具（`HarnessExecutionToolDefinitions`）与按需 MCP 工具目录（无 MCP 配置时不触发查询/发现），经 `MergeToolDefinitions` + `NewToolStep` 冻结本步 `ToolStep`。
  - `internal/codesessions` 直接以强类型函数处理策略判断（`harnessToolAsks` / `harnessPermissionAllowsExecution`）、同步工具分池路由（`completeHarnessTool` / `executeHarnessToolCompletion`：`ToolPoolControl` 路由 `skill` 与 `subagent` 委派、`ToolPoolHost` 路由 Web 工具、`ToolPoolSandbox` 路由沙箱结果结算）、协议结果归一化（`harness_tools.go` 通过单次解析的 `parseSandboxToolRawOutput` 与 `projectSandboxToolOutput` 分离受 64 KiB 上限约束的正文 `Body` 与截断后追加的受保护诊断 `Footers`：新版单块沙箱结果信任 `content[0]`，旧版双块结果剥离与 `structuredContent` 深度相等的冗余 JSON 摘要块并按纯 `stdout` 精确判定确定性恢复 `stderr`、非零 `[Exit code: N]`、`[execution error: ...]` 与 `timed_out` 提示；`harness_mcp_calls.go` 的 `normalizeMCPToolResult`）以及共享的 64 KiB 输出上限与落盘（`harness_tool_spill.go` 的 `applyHarnessToolOutputLimit`：超限时优先经 `FilestoreToolSpillStore` 落盘至 Session Filestore `/tool_results/` 并返回 ≤ 16 KiB 头尾预览与 `/mnt/user-data/tool_results/...` 路径提示，`Read` 工具、无沙箱读取能力的 MCP-only 线程或落盘失败自动降级为 64 KiB 硬截断；Control 池不经输出截断）。
  - PG 与 NATS JetStream 负责异步工具并发池/排他屏障、派发与回传结算（`OMA_HARNESS_TOOL_EXECUTE`、`OMA_HARNESS_TOOL_EVENTS`、PG Outbox `publishDispatchableHarnessToolExecutions`、`handleSandboxToolExecution` 与 `internal/mcpworker` 执行循环）。

```mermaid
flowchart LR
    Src["Core + Execution + Lazy MCP ToolDefinition slices"] --> Merge["cloudharness.MergeToolDefinitions + NewToolStep"]
    Merge --> Proj["ext/llm/fantasy.ProjectToolStep -> []fantasysdk.Tool"]
    Merge --> Guid["ToolGuidance -> PromptAssembler"]
    Call["Model ToolCall"] --> Policy["codesessions policy (harnessToolAsks / harnessPermissionAllowsExecution)"]
    Policy -- "Ask" --> ParkAsk["PendingApproval -> re-check on Allow"]
    Policy -- "Allow (Control / Host)" --> Sync["executeHarnessToolCompletion (skill / subagent / web)"]
    Policy -- "Allow (Sandbox / MCP)" --> NATS["OMA_HARNESS_TOOL_EXECUTE -> oma-tool-worker / mcpworker -> OMA_HARNESS_TOOL_EVENTS"]
    ParkAsk --> Sync
    ParkAsk --> NATS
    NATS --> Norm["Protocol Normalize + harness_tool_spill.applyHarnessToolOutputLimit"]
    Sync --> Settle["Settle / PublishHarnessToolResult"]
    Norm --> Settle
```

## 历史投影与回合结束检查点（阶段 3）

参考 DeepSeek Harness 的 `deriveMessages()` 消息投影与 `agent/turn-stopping` 串行检查点，`internal/cloudharness` 新增两项纯标准库扩展机制并接入 `internal/harnessworker`：

- **可组合历史投影链（`HistoryProjector`）与图片 S3 懒加载**：在持久化历史送入模型请求前，按 `(priority, seq)` 依次执行无副作用投影（`StepPipeline.ProjectHistory` 自动浅拷贝历史切片，绝不原地修改持久化真相源）。`ext/promptctx.NewHistoryProjectorExtension` 与 `ext/compaction/imageoffload` 提供通用能力；`oma-harness-worker` 先完成 `compaction-image-offload` 投影与基于元数据的请求预算判定，再在发送前仅对保留且未卸载的图片执行 `resolveHistoryMedia` 懒加载（命中进程内 64 MiB 字节 LRU 或回源 S3），避免为已卸载图片产生任何对象存储读取。
- **串行回合结束检查点（`TurnStoppingHook`）**：仅在模型自然结束（无待执行工具或挂起动作）时、**事务提交前**按 `(priority, seq)` **串行执行全部注册钩子**（无 `next()` 短路，“数据决定结果”——汇集所有钩子返回的 `ContinueMessages` 并带入 `ModelStepCommit`）。在 `oma-harness-worker` 中，`EndModelRequest` 在同一个 PG 事务内提交本次助手回复并将 `ContinueMessages` 原子推进为当前回合的下一个 `HarnessTurnContinueTask`（`task_kind = "turn_continue"`，递增 `step_number` 与 `turn_continuations`，上限 `HarnessMaxTurnContinuations = 8`，并保留粘性 `hit_max_tokens`），不提前发布 `session.status_idle`、不被后续排队用户输入插队，由 `Worker.settle` 直接衔接同投递续跑或崩溃后由 NATS 重投恢复（可选 `Worker.WithTurnContinuationHandler` 仍保留用于提交后观测或自定义回调）。
- **完成前约束复查**。稳定平台提示要求在首次声明完成前，分别核验功能、路径、字面格式、数量及禁止项。已有证据充分时直接复用。提示不拼接用户内容，不增加每步动态消息，适用主任务和子任务。
  - 默认 Worker 不根据用户关键词或工具成败自动追加复查。模型在正常执行过程中利用已有证据自行核验，工具失败仍如实出现在历史中。仅显式注册的 `TurnStoppingHook` 可以在此检查点返回续写消息，沿用原有持久化、上限与恢复机制。回归用例 `TestDefaultTurnStopDoesNotReviewToolResults` 和 `TestTurnStopUsesOnlyExplicitReview` 分别验证默认行为与扩展隔离。

```mermaid
flowchart LR
    H["Durable History"] --> HP["ProjectHistory (media-resolver -> image-offload -> custom)"]
    HP --> M["Model Attempt & Commit"]
    M -- "Natural Stop (no tool calls)" --> TS["CheckTurnStopping (serial: goal -> deliverables -> custom)"]
    TS -- "ContinueMessages == 0" --> Done["Turn Done"]
    TS -- "ContinueMessages > 0" --> Cont["Worker HarnessTurnContinueTask / TurnContinuationHandler"]
```

版本 5 的新投递、工具派发与异步工具回传拆分为四个独立 JetStream WorkQueue Stream，全部采用无分片共享 durable pull consumer，将消息分区与 Worker 水平扩展解耦：

- **`OMA_HARNESS_TURNS`**（`oma.harness.turns.v1.<session_uuid>.<thread_uuid>`，共享 durable consumer `oma_harness_turns` 过滤 `oma.harness.turns.v1.*.*`，`MaxWaiting = 2048`、`MaxAckPending = -1` 解除多节点总在途 1,000 上限）：承载新会话轮次（`user_input`，包括根线程用户输入与子线程委派轮次）；`Nats-Msg-Id` 为 `turn_uuid`（根线程为 `user.message` UUID，子线程为 `delegation_tool_uuid`）。
- **`OMA_HARNESS_RESUMES`**（Stream 捕获 `oma.harness.resumes.v1.>`，在同一个 WorkQueue Stream 上按子通道拆分为两个互斥共享 durable pull consumer，各自 `MaxWaiting = 2048`、`MaxAckPending = -1`）：
  - **交互式续跑通道 `oma_harness_continuations`**（过滤 `oma.harness.resumes.v1.*.*.interactive`，Core NATS Sticky 直投主题后缀 `.continuation`）：承载在途回合的交互式续跑输入，包括选择/审批响应（`choice_response:<event_uuid>`）、异步工具完成（`tool_result:<wake_uuid>`）、子 Agent 批次回流（`subagent_result:<delegation_tool_uuid>`）与预算恢复（`budget_resumed:<wake_uuid>`）。
  - **后台恢复通道 `oma_harness_resumes`**（过滤 `oma.harness.resumes.v1.*.*`，Core NATS Sticky 直投主题后缀 `.resume`）：承载租约过期 Sweeper 与持久化退避的后台恢复引用（`turn_recovery:<recovery_uuid>`）。升级既有环境时，`Provision` 会在创建或更新全局及 `oma_harness_continuations` consumer 前先清理遗留的分片 consumer（`oma_harness_turns_sNN`、`oma_harness_resumes_sNN`），避免 WorkQueue Stream 因与 `.sNN.*.*` 过滤前缀重叠而报 `filtered consumer not unique on workqueue stream`（`err_code=10100`）。
  - **共享 80% Resume 配额仲裁与防队头阻塞**：两类 Resume 共享原有的 `80%` Resume 配额池（64 槽下至多 `51` 槽，严格保留向上取整 `20%` 即 `13` 槽的新 Turn 预留），由 `resumeQuotaArbiter` 仲裁：当存在活跃或 `100ms` 热窗口内的交互式续跑流量时，优先授予 `oma_harness_continuations` 并将 `turn_recovery` 动态限高在 `max(1, cap/4)`（64 槽下 `12/51`），同时以有界连续授予阈值（`minInteractiveBeforeFloor = 4`、`maxInteractiveGrantStreak = 64`）保底 `max(1, cap/5)` 恢复推进，防止任一通道饥饿或因单拉取协程 `peek` 与 NATS 拉取往返间隙被长耗时恢复抢占；交互式续跑空闲超过 `100ms` 后定时器自动将 `turn_recovery` 扩容回完整 `100%` Resume 配额（`51/51`）。Outbox 派发侧按会话触发即时唤醒 `TriggerHarnessSessionWake`（携带 `(organization_uuid, workspace_uuid, session_uuid)` 精确过滤，避免被前页无关会话失败记录队头阻塞），无作用域扫描通过 `directResumeScan` 游标跨页推进；Sticky Direct 返回 `Accepted` 时统一（含 `choice_response`）调用 `DeferHarnessInputFallback` 将 `fallback_at` 推迟 2 秒，消除即时扫描与维护循环对已受理直投的 0 ms 重复全局补发。
  - **扩缩容亲和生命周期与写缓存上界**：`Worker` 通过共享 `affinityLifecycle` 跟踪异步 Redis 亲和刷新协程并在停机排空开始时立即取消在途写请求且抑制新发起的 `recordSessionAffinity`（停机退出的旧实例不再覆盖已迁移到新 Worker 的 Redis 亲和指向），排空前先显式 `FlushTimeout` 刷新直投退订以缩短缩容窗口内的直投无效期；本地直投写节流表 `affinityWriteCache` 在清理过期条目后若仍超过 `4,096` 项，按半数窗口驱逐旧条目，严格避免大规模扩缩容会话切换期间的内存无界增长。
- **`OMA_HARNESS_TOOL_EXECUTE`**（`oma.harness.tool.execute.v1.<pool>.<session_uuid>.<thread_uuid>`，Stream 捕获 `oma.harness.tool.execute.v1.>`，按 `<pool>` 拆分互斥共享 consumer：`oma_harness_tool_execute_sandbox` 过滤 `oma.harness.tool.execute.v1.sandbox.>`，`oma_harness_tool_execute_mcp` 过滤 `oma.harness.tool.execute.v1.mcp.>`，两者统一由独立无状态进程 `cmd/oma-tool-worker` 消费，详见 [云端 Harness 外部 MCP 异步执行](cloud-harness-mcp-worker.md)）：承载异步工具执行指令（单消息上限 1 MiB，`Nats-Msg-Id` 为 `tool_exec:<tool_uuid>:<attempt>`）。采用 PG Outbox（`harness_tool_calls.dispatch_state = 'queued'` 且 `published_at IS NULL`）派发，迁移 `00197` 在 `harness_tool_calls` 上新增 `concurrency_safe` 与 `staged` 派发态实现对齐 `dsh-agent-loop` 的有界并发池（默认上限 10）+ 排他屏障调度：只读沙箱工具（`read`/`grep`/`glob`）与目录声明 `read_only=true` 的 MCP 工具标记 `concurrency_safe=true`，其余工具（`write`/`edit`/`bash` 及非只读 MCP）形成排他屏障；批次创建、审批通过（`pending_approval -> staged`）与每次工具结算（`SettleWaitingHarnessTool` / `finishToolBatchTx` / 子 Agent 回流）在同一线程行锁事务内调用 `promoteToolBatchFrontierTx` 仅将当前活跃前沿提升为 `staged -> queued` 并即时触发 Outbox 发布，屏障后的工具保持 `staged` 直到前置完成；普通工具失败继续推进前沿，用户中断立刻短路并将 `staged` 工具记为 `ABORTED_BEFORE_DISPATCH`。消费侧先查 PG 校验回合与工具任务有效、已授权且未中断，完成持久受理后立刻 `DoubleAck` Execute，绝不持有 JetStream `AckWait` 等待工具执行完成。
- **`OMA_HARNESS_TOOL_EVENTS`**（`oma.harness.tool_events.v1.<session_uuid>.<thread_uuid>.<call_uuid>.<kind>`，Stream 与共享 consumer `oma_harness_tool_events` 仅过滤 `oma.harness.tool_events.v1.*.*.*.terminal`）：承载工具调用的持久化终态事件（单消息上限 64 KiB，`Nats-Msg-Id` 为 `tool_event:<call_uuid>:terminal`；大结果仍通过 `event_payload_blobs` / MinIO 引用还原）。同一命名空间下未来的 `...<call_uuid>.delta` 增量输出不命中该 Stream filter，直接走零落盘 Core NATS。

各类投递都带组织、工作区、会话与线程范围。纯文本输入事件及子 Agent 委派提示词上限为 512 KiB，包含图片块的用户消息上限为 4 MiB（超过 32 KiB 持久化阈值时自动经 `event_payload_blobs` 外置；含图片回合在 `OMA_HARNESS_TURNS` 仅发布轻量唤醒标记 `load_from_db=true`，由 Worker 直接从 PG 与对象存储还原并在发起模型请求前解析 `base64`/`file`/`url` 图片源），`OMA_HARNESS_TURNS` 与 `OMA_HARNESS_RESUMES` 单消息上限均为 1 MiB。

Turn、Resume、工具派发、工具事件和沙箱创建发布时均通过 `WithExpectStream` 指定目标 Stream。队列未初始化或 subject 被其他 Stream 接管时发布返回错误，调用方不得据此回写已发布。目标 Stream 对相同消息 ID 的重复确认仍算成功。发布与 PG 回写之间若发生崩溃，维护循环按原消息 ID 补发仍符合派发条件的记录。并发时序与验证边界见 [Outbox 模型](cloud-harness-protocol-model.md#p1-outbox-发布与回写)。

Session API 在同一个事务中写入公开用户事件和内部 `harness_turns` 记录（子线程委派时在同一事务写入 `harness_turns` 并记录 `parent_turn_uuid` 与 `delegation_tool_uuid`）。`harness_turns` 按 `(session_uuid, thread_uuid)` 充当单在途队头闸门：只有当前线程无活跃回合（不含 `pending`、`running`、`waiting_choice`、`waiting_tool`、`waiting_subagent`）且本条为该线程队首未发布记录时，才发布到 `OMA_HARNESS_TURNS` 并记录 `published_at`。Session 激活时持有 Session 与 Code Session 行锁，只发布各线程的队首待派发回合，取得 PubAck 后切换到 active。active Session 的 Events API 在提交后检查新记录是否满足队头闸门；满足时立即发布并等待 PubAck（发布失败返回 503，客户端复用 `Idempotency-Key` 重试），前面已有活跃或排队回合时直接落库返回、不提前发往 NATS。当活跃回合进入终态（`completed`、`failed`、`interrupted`）或在排队阶段被取消时，事务原子删除对应 `harness_turns` 行，并立即触发维护循环派发同线程下一条队首回合；1 秒维护循环同时兜底补发崩溃遗漏的队首回合与待恢复唤醒。

Claim 按 Session、最新 Code Session、线程执行状态的顺序加锁。Session 锁串行化同一会话的输入、终止和回合推进。Code Session 通过工作区和会话 UUID 定位，直接复用锁定行构造领取结果。仅线程队首可由 queued 转为 claimed。领取在同一事务内递增线程的 `worker_epoch`，写入 `harness_thread_leases` 并清理对应唤醒。读取历史水位时，只有根线程尚无记录才创建根节点并重新读取。子线程的层级由委派事务创建。

排队、缺少 Code Session、租约占用和授予失败通过 `HarnessClaimConflict` 区分，保留 `errors.Is(err, ErrWorkerEpochMismatch)`。PG 租约剩余时长来自 `LockCurrentTurn`，仅用于诊断。恢复投递必须带上持久化的 `resume_input_uuid`，原队列消息迟到时不能顶替恢复消息。

### 模型超时与恢复投递

单次 Delivery 的 `-timeout` 默认 120 秒，限制领取新步骤、工具执行和连续调度。已领取的模型与压缩步骤保留 Worker 生命周期、控制取消和租约保护，可以跨过调度期限。到期后不再领取下一步。若已持久化不同输入标识的待调度 Wake，可确认旧消息，否则保留重投路径。

Worker 对每次模型调用独立计时，从调用供应商开始，包含等待连接与响应头的时间。`-model-first-token-timeout` 默认 120 秒，首个有效输出后切换为 `-model-stream-idle-timeout`（默认 120 秒）。非空正文、推理、工具名和参数增量算进展，纯心跳和空增量不续期。`-model-request-timeout` 默认 600 秒，持续输出也不延长。以上三个参数均须为正。三类失败沿用 TIMEOUT 与现有恢复策略，错误原因分别标记 first token、stream idle 和 request total。

一次投递可以顺序执行多个模型和工具步骤，原始消息携带的输入标识可能已过期。模型请求异常后若状态机决定继续尝试，直投与 JetStream 都在 Finish 事务中将当前步骤置为 pending、释放租约、分配新的 turn_recovery 标识并写入两秒后可调度的 Wake。任务 UUID 与步骤号不变。单独的延迟重试路径保留 next_dispatch_at，达到重试上限则按原规则结束。

模型步骤的无进展恢复复用 `harness_thread_state.attempts`。首次领取算第 1 次，普通失败释放后重新领取继续计数。模型步骤仍为 running 且本次领取达到 `HarnessModelAttempts`（含首次共 3 次）时，不再释放重跑。超过上限的领取只处理失败结算，不再请求模型。工具结果推进到新模型步骤时计数归零，主动停机交接、正常退避、排空及预算暂停不消耗这份额度。工具调度和压缩任务遵循各自的重试策略。

Worker 先核对数据库中的任务和状态，已推进的任务、已提交的终态与新 Wake 沿用原处理。非法注入或耗尽恢复额度走 `HarnessModelStepFailure`，持有有效租约时允许在模型未启动的情况下原子结算失败，闭合未提交的工具结果。只有结算成功才确认投递。普通 `HarnessModelTerminalError` 仍要求已经开始模型请求。该路径与策略拒绝的正常结束分开。回归覆盖 `TestInvalidInjectionFailsBeforeModelStart`、`TestRepeatGuardCommitContract`、`TestHarnessStepFailureRecoveryPostgres` 和 `TestHarnessLLMRetryPersistenceAndResetPostgres`。

Worker 读取到同一任务已经提交新恢复标识和 Wake，或成功调用 ReleaseTurn 提交恢复时，确认旧消息，记录 harness recovery scheduled。任务已经推进时沿用下一步执行路径。无法确认恢复已持久化时保留重投路径。迟到的旧消息仍必须通过恢复标识、租约与 epoch 校验。

Resume Outbox 的维护 Leader 每轮最多检查 64 个没有租约、没有 Wake 且已到退避时间的 pending 线程。迁移 00234 为这些候选线程提供部分索引。首次发现只写 recovery_check_at，给已发布但尚未领取的消息保留 10 秒。再次检查时仍满足条件才旋转恢复标识并写入 Wake，避免 JetStream 在一小时去重窗口内吞掉同 ID 的补发。行锁使用 SKIP LOCKED，领取时清空检查时间。同一未领取步骤后续修复间隔至少一分钟。中断、终态、等待工具或预算的线程不参与。

```mermaid
flowchart TD
    A[模型超时] --> B{状态机允许重试}
    B -->|是| C[同一事务写入 pending 和新 Wake 并释放租约]
    B -->|否| D[结束回合]
    C --> E[确认旧消息并等待恢复投递]
    E --> F[领取当前步骤并递增 epoch]
    G[发现无租约无 Wake 的 pending] --> H[等待 10 秒后重新检查]
    H -->|仍未领取且退避已结束| I[新恢复标识和 Wake]
    I --> F
```

隔离 PostgreSQL 测试使用 TestHarnessDeadlineRecoveryPostgres 注入已过期的上下文，TestHarnessModelTimeoutWakePostgres 验证工具后异常时同一步恢复，TestHarnessOrphanWakePostgres 模拟丢失 Wake、退避、重复领取与中断。测试直接推进检查时间，无需等待生产超时。

Claim 提交后，Worker 才加载历史、准备工具、解析供应商并构造请求。准备期间不持有会话锁。此时工作进程退出仍可按未启动领取回收，不能提前写入模型启动标记。正常模型步骤的持久化边界如下。

```mermaid
sequenceDiagram
    participant W as Worker
    participant P as PostgreSQL
    participant M as 模型供应商
    W->>P: Claim 并提交 epoch 与租约
    W->>W: 准备上下文和请求
    W->>P: ModelStart 同事务校验预算、锁定租约、确认输入、写启动事件和首次 Arm
    W->>M: 请求
    M-->>W: 响应与用量
    W->>P: Observe 独立保存用量证据
    W->>P: ModelEnd 绑定计费事件、写历史并推进任务或结束回合
```

以上只列出直接模型步骤的正常写入。会话用量同步、工具投递、重试和异常恢复各有独立的提交边界。ModelEnd 的历史、工具任务或回合完成状态不可分开提交。保留 Session 锁以保护预算、输入确认和跨线程事件顺序，避免把供应商 I/O 放进事务。

每次按 epoch 生成模型请求 ID。命中 LLM 退避策略时，若已观察到 token 用量，先将本次结束事件、费用账本、重试状态与租约释放一起提交，再延迟重投。下次领取生成独立的请求 ID，沿用 RetryID 并重新检查预算。这样无效工具参数等可重试结果的用量不会被下一次响应覆盖。参见[计量重放](cloud-harness-trace-conformance.md#p4-模型请求与用量结算)。

未观察到用量的短重试可复用原请求 ID。每次重发前都在同一事务内[重新检查预算和租约](session-budget.md#软预算验证)。预算触顶时只关闭原请求，再由 Worker 处理预算挂起。失租或复查失败时不再发送。预算挂起前再锁定线程验证租约，失租时请求重投并跳过普通释放，保留当前回合状态。

请求按启动时冻结的系统价格计算。[可恢复的 Token 账本](cloud-harness-llm-ledger.md#可恢复的-token-账本)登记每次直连发送，包括短重试和压缩摘要。旧配置 environment_runner.harness_llm_shadow 仅保留解析兼容。Worker 启动后定期补记失租尝试，正常完成和恢复使用同一会话锁，均按尝试 UUID 绑定收费记录。恢复不会替旧 Worker 提交回复或确认消息。

PG 心跳、请求启动和结果写入共用同一套持有权检查。先按租户、活跃 Code Session、线程、输入和 epoch 锁定线程与租约行，再以 `clock_timestamp()` 校验 PG 租约。Redis 模式要求对应的无到期时间租约仍存在。等锁期间失租返回 `ErrWorkerEpochMismatch`。`StartModel` 在同一语句内校验持有权并用 UPDATE RETURNING 返回回合，重复启动和工具任务均被拒绝。`LockModelTurn` 直接返回加锁后的回合，结算无需再次查询。PG 续租还会在 UPDATE 时重新检查旧租约与目标截止时间。

续租返回错误时心跳取消本地执行。原 Worker 仍可能在有效期内完成结算，否则释放或等待到期接管。旧请求的取消无法保证供应商中止执行。PG 仅保证失租后的迟到结果不能再次写入本轮回复和用量事件。见[续租与接管重放](cloud-harness-trace-conformance.md#p4-续租与接管)。

### Redis 活性租约 + PostgreSQL Epoch Fencing

配置了 Redis 时（`deps.Redis != nil`），系统直接启用 Redis 活性租约（`internal/harnesslease`），无需额外开关，将“活性探测（Liveness）”与“安全栅栏（Safety）”解耦，消除在途回合每 5 秒对 `harness_thread_state` 的非 HOT 心跳写放大：

- **Write-Ahead 活性注册（`internal/harnesslease.Tracker`）**：Worker 在调用 `ClaimHarnessTurn` 之前生成 `tokenHash`，先通过 Lua `acquireScript`（基于 Redis 服务端 `TIME`）将确定性成员 `workspace_uuid|session_uuid|thread_uuid|turn_uuid|token_hash` 写入单个有序集合 `oma:harness:leases`（默认 TTL 15s），再执行 PG `ClaimHarnessTurn`（传入 `RedisLease=true` 与 `WorkerID`，PG 将 `lease_expires_at` 与 `execution->>'lease_until'` 置为 `NULL` 并记录 `lease_worker_id`、`lease_claimed_at` 供排障定位）。
- **批量 Pipeline 续租与失活早停**：每个 Worker 仅运行一个进程级续租协程（默认周期 3s），通过单次 Lua `renewBatchScript`（仅当 `ZSCORE` 仍存在时续期，绝不复活已被撤销的成员）续租全部活跃回合；遇到瞬时 Redis 错误容忍连续重试至 TTL 窗口耗尽前（默认至少 2 次），确认被 Sweeper 逐出或持续失活时取消本地 `runCtx` 并以 `ErrWorkerEpochMismatch` 结算。JetStream `message.InProgress()` 与 PG 租约彻底解耦，仅在 `message != nil` 时独立续期。
- **PostgreSQL 纯 Safety 栅栏**：对于 `lease_token_hash IS NOT NULL AND lease_expires_at IS NULL AND execution->>'lease_until' IS NULL` 的 Redis 租约回合，`scopedLease`、`paramsLease`、`LockModelLease`、`LockRecovery` 与凭证查询不再比较墙钟时间，仅校验 `state = 'running' AND worker_epoch = E`（及 `lease_token_hash`）。`ReleaseTurn` 在单条 UPDATE 中原子清空 `lease_token_hash`、`lease_expires_at`、`lease_worker_id`、`lease_claimed_at`；旧 PG `ListExpiredRunningTurns` 自动跳过 `lease_expires_at IS NULL` 的记录；`ClaimHarnessTurn` 对 `running` 的 Redis 租约不再在领取路径内直接接管，统一交由 Sweeper 回收。
- **单 Leader Sweeper 与孤儿对账（`internal/harnesslease.Sweeper` + `internal/codesessions/harness_redis_sweep.go`）**：`oma-server` 通过 Redis Leader Lease（`oma:harness:lease_sweeper`，5s TTL）选举单一副本每秒调用 `SweepExpired`，对每个过期成员按**单会话独立短事务**执行 `RecoverHarnessTurnByToken`（校验 `lease_token_hash = T AND state = 'running'` 后置 `pending`、清空租约列并写 `turn_recovery` 唤醒；会话已删/归档/终止时调用 `ClearLeaseByToken`），PG 成功后才执行 `ZREM`。Leader 每 5 分钟额外扫描 `lease_claimed_at <= NOW() - 2m` 的在途 Redis 租约并通过 `checkAliveScript` 批量核对 Redis，对因极端情况丢失成员的孤儿回合执行同样的 `RecoverHarnessTurnByToken` 自愈。迁移 `00226` 同步新增 `lease_worker_id`、`lease_claimed_at` 与对应部分索引，并移除被 `00219` 取代的冗余索引 `harness_thread_wake_pending_idx`。

常驻 Worker 停机时，成员心跳循环观察到服务取消后，先尝试删除自身 KV 成员键，再同步停止监听器。监听器的退订可能阻塞，其他节点可以在此期间重新分配分片。所有退出路径共享一次注销，正常监听重连不注销。注销仍有 2 秒超时，失败后依赖原有 TTL。成员删除只影响路由，不能释放或抢占 PostgreSQL 租约。

Harness Worker 使用 `db.OpenHarnessWorker`，仍通过 Yourbatis、pgx/stdlib 和同一个 pgxpool 访问 PostgreSQL。pgx v5.10.0 在查询中断后可能进入异步关闭，先经独立连接尝试 CancelRequest，再关闭原连接。取消连接迟迟无法建立或收到响应时，原连接可能仍持有事务锁，池也可能迟迟无法回收名额。驱动的 15 秒清理期限比两次各 5 秒的释放窗口之和更长。

Worker 在每个物理连接的 BeforeConnect 中独立包装拨号函数。只有 pgconn.AfterConnect 成功后才启用，当前驱动此后仅为 CancelRequest 再次拨号。每次取消拨号及该连接后续读写共享 500 ms 预算，保留更短的上游期限。此限制覆盖该 Worker 内全部取消场景，首次建连、地址回退、正常查询、API 和工具 Worker 沿用既有配置。驱动升级需复核后续拨号的用途。取消通道超时后由 pgx 继续清理原连接，服务端可能仍在执行语句，不能把通道超时当成回滚成功、提交失败或允许接管的证据。

常驻 Worker 停机导致初始 user_input 的 Claim 失败时，仅处理错误链全为 context.Canceled 的情况。DB 在上下文已结束的失败路径用 HarnessClaimFailure 标记阶段，保留错误文本和解包语义。单次运行、续跑、超时、混合回滚错误和租约冲突均不触发快速交接。

领取事务直接按 workspace_uuid 与 session_uuid 锁定未删除会话，使用锁定行的 external_id 查询代码会话。每次领取只借用一次连接，不在事务前加载会话。持锁后仍核对组织、运行时、归档和终止状态，再依次锁定输入状态与回合，核验投递身份并申请租约。会话缺失仍返回 ErrNotFound。会话查询期间取消属于 transaction 阶段。

| 阶段 | 事务边界与处理 |
|---|---|
| begin | 尚未进入事务回调，立即 Nak |
| transaction | 回调返回错误，Yourbatis 不会提交，立即 Nak |
| commit | 回调已成功，客户端收到取消时服务端可能已经提交。不得只凭返回的 epoch 主动释放。仅在满足下述原子核验时立即 Nak，否则保留延迟重投 |

提交结果未知时，若已经拿到本轮 running 的初始模型领取信息，使用脱离停机取消、受结算超时限制的上下文开启独立事务。先按原领取的锁顺序获取相同会话行锁，等待旧事务提交或回滚，再在下一条语句中按 PostgreSQL READ COMMITTED 的新快照执行条件 UPDATE。单独 UPDATE 可能在旧事务尚未提交时看不到新建的回合行，导致错误地认为无租约。要求同租户和活跃代码会话、会话与线程、输入回合、本次随机访问令牌的哈希、两个 epoch 和两个有效租约均匹配；模型尚未启动，未进入后续任务、工具、重试或恢复输入。匹配后同一条 UPDATE 清除租约、将执行状态改为 pending，并从 attempts 中扣除本次尚未启动的领取，最低为零。同一事务登记新的 turn_recovery 唤醒身份，原 user_input 副本不能再领取该回合。保留 epoch 和此前真实的失败次数。重复补偿不再匹配，已经启动的模型请求也不退次数。见[提交结果未知的重放](cloud-harness-trace-conformance.md#p4-提交结果未知)。只在确认恰好更新一行时立即重投。若原事务回滚，下一位领取者可能复用相同数字的 epoch，令牌核验阻止旧进程误释放。正常领取路径不增加数据库往返。

若停机时模型执行仅因服务上下文取消而中断，且无控制取消、心跳错误或模型退避，允许快速交接。仍在 running 的回合必须先成功释放，流中断结算也可能已将回合转为 pending。已确认新 Wake 的 pending 任务按上文确认旧投递。其余停机快速交接路径多读一次 PostgreSQL，核对同一回合、任务和 epoch，状态为 pending、模型租约已失效、无待唤醒或重试记录后调用一次 JetStream Nak。读取失败或状态不符沿用延迟重投。Nak 失败不再二次发送，依赖 JetStream 未确认消息重投。新的领取仍需通过原有租约和 epoch 校验。单次运行、超时、工具和压缩任务不走快速交接。

上述快速交接在读取任务或释放 running 租约时，若 5 秒结算期限耗尽且操作返回期限超时，允许用独立的 5 秒上下文复查一次。复查重新读取任务，仅对同一任务且仍在 running 的记录按原租约执行带 epoch 条件的释放。若首次提交成功但回执丢失，复查到 pending 后直接核验释放状态。旧 epoch 冲突不重试。二次超时、最终核验失败或任务不匹配时不触发即时交接。正常请求不增加数据库往返。

`harness_turns` 通过 `(session_uuid, thread_uuid)` 关联会话与线程，复用公开事件 UUID（或子线程 `delegation_tool_uuid`）作为 `turn_uuid` 和 JetStream 去重键。`input_message` 保存正文和可选 metadata，外置内容入队时保存对象引用。投递方仅更新 queued 行，Worker 在推理前补齐文档准备并规范化图片，持当前租约更新 claimed 行。两处均仅写回不超过 32 KiB 且不含实际 NUL 的序列化输入。超限时保留原记录，正常推理使用已准备的内容，中断时若仅有外置引用则放弃前缀。详见[会话历史设计](cloud-harness-session-history.md#第六阶段--一致性收尾)。队列按数据库内部 `id` 排序，PubAck 更新 `published_at`，状态为 `queued` 或 `claimed`；领取前取消或回合终态结算时直接删除对应行，保持热表极薄。已取消或已结算的重复投递查不到记录时由 Worker 直接确认。迁移 `00178` 最初建立 `harness_inputs`，迁移 `00186` 将其重命名为 `harness_turns`、补充 `thread_uuid` 列并清理已取消/已终态历史行，迁移 `00187` 增加 `parent_turn_uuid` / `delegation_tool_uuid` 与按线程租约列并放开子线程 `harness_thread_execution_check`。删除会话时同步清理 `harness_turns`。归档或删除整个会话，或归档最后一个存活线程使会话终止时，按 `oma.harness.{turns,resumes}.v1.*.<session_uuid>.>`、`oma.harness.tool_events.v1.<session_uuid>.>` 与 `oma.harness.tool.execute.v1.*.<session_uuid>.>` 清空该会话的 JetStream 残留消息；归档空闲子线程时仅删除该子线程的 `harness_turns` 行并按 `oma.harness.{turns,resumes}.v1.<shard>.<session_uuid>.<thread_uuid>`、`oma.harness.tool.execute.v1.*.<session_uuid>.<thread_uuid>` 与 `oma.harness.tool_events.v1.<session_uuid>.<thread_uuid>.>` 清空该子线程残留消息，只要会话仍然存活，根线程和其他线程已发布的 Turns、Resumes、Tool Execute 与 Tool Events 都能继续消费。

服务端接受输入时返回并实时发布 `processed_at=null` 的接收回执。Worker 发起首个模型请求时，模型网关在现有启动事务中为同一条用户事件写入 `processed_at` 并记录模型开始。两条事件共用本次启动时间，提交后按用户输入确认、模型开始的顺序发布。模型重试沿用首次确认时间。

排空宽限期到期时，Worker 用独立取消原因关闭未完成的模型流。在既有结算事务内，`HarnessModelDrained` 保留请求结束事件、`incomplete_response` 和已知用量，按原租约与 epoch 将回合改为 pending，只扣回当前领取增加的一次 attempts，保留更早的模型错误计数、延迟重试和继续执行上下文。直投同时写入 turn_recovery 唤醒。普通取消、截止时间超时和真实模型错误不走该分支。旧租约重放不能再次退回次数。

重复排空可能反复启动同一未提交的模型调用。交接只恢复已持久化的进度。若每次尝试都在生成完成前被取消，回合无法前进。连续发布需要为接管者留出足够的执行时间，包含模型请求和提交时间。

回复、空闲状态和回合终态在同一个事务提交。模型请求失败会重试，达到尝试上限时进入 `failed`。重投时，Worker 从当前已提交的阶段继续。回合结算或挂起后，Worker 确认队列投递。模型请求可能在外部调用成功但提交前中断时重新发出，公开回复只能由有效租约提交一次。

Infinity 的 AWS 部署使用 SQS FIFO，按线程设置 MessageGroupId，默认每次 Lambda 调用接收一条投递。不同消息组可并行调用。同一批含多个线程时，Infinity 的 `AgentSystem::step` 按线程分组，并发执行各组，等待全部结束。

OMA 对应的并发边界是一条投递。直接执行 `oma-harness-worker` 时，进程从共享全局队列 `OMA_HARNESS_RESUMES`（优先）或 `OMA_HARNESS_TURNS` 领取一条投递后退出。常驻模式 `-serve` 采用**“无实体邮箱化”的 Sticky + Global Fallback** 调度架构，彻底消除 32 分片上限与集群成员共识：

- **Redis 离线冷启动**。Harness Worker 先解析必填的 Redis URL，再用 1 秒上下文探测连接。连接被拒绝、网络超时或 EOF 时记录告警并保留原客户端，继续启动全局 Turn 和 Resume 消费者。Redis 恢复后，正常亲和写入会重建目录，无需再次重启。启动上下文取消、无效 URL 或收到明确的认证拒绝仍返回错误。离线时无法验证密码，恢复后仍需正确凭据。API Server 等使用 `redisclient.Open` 的组件保留原来的启动检查。Worker 就绪不代表依赖 Redis 的 Tunnel 绑定或 OAuth 刷新租约可用。
- **Redis 软亲和目录与无 Presence 探测**：Worker 每次启动生成独立 `incarnation` 并订阅 Core NATS 定向 Subject `oma.harness.dispatch.v1.<worker_id>.<incarnation>.*`（按 `.turn` / `.resume` 区分路由类型）。仅 Root Thread（`thread_uuid == session_uuid`）在领取成功后异步更新 Redis 单键 `oma:harness:affinity:session:<session_uuid>`（`SETEX 1800`，30min TTL）：命中 Direct 快路径时按 `5min` 节流续期（仅写入成功后刷新本地时间戳），从 Global 队列领取（首次绑定或跨节点迁移）时无条件立即覆盖。不再维护 `OMA_HARNESS_WORKERS` 心跳 KV 与全局成员 Watch；节点离线或重启后，NATS Server 原生返回 `No Responders` 触发快速降级。
- **无前置写直投快路径（`Accepted` 协议）**：即时派发路径先查 Redis（`50ms` 严格 Fail-Open），命中后向目标 Worker 发起 `50ms` Core NATS Request；目标节点非 Draining 且通过统一容量控制（并发上限至少为 2 时，Direct Resume 与 Global Resume 共享最多 `80%` 的槽位，为 Turn 保留至少 `20%`）后立即返回 `Accepted` 并异步执行 `ClaimHarnessTurn`，不写入 JetStream 亦不提前回写 `published_at`。收到 `Busy`、`Draining`、`No Responders`、`Timeout` 或无亲和记录时，立即降级发布至共享全局队列。
- **全局共享队列、原子 Pending 唤醒与持久化恢复**：所有常驻 Worker 并发拉取 `oma_harness_resumes` 与 `oma_harness_turns`（无节点数上限，并发上限至少为 2 时按 `(limit+4)/5` 向上取整预留 Turn 槽位，单槽 Worker 允许 Turn 与 Resume 竞争唯一的槽位）。迁移 `00219_harness_execution_recovery.sql` 在 `harness_thread_state` 上新增 `next_dispatch_at`（业务最早允许 `Claim` 的时间，`Claim` SQL 强制校验）与 `fallback_at`（维护循环最早介入时间）两列及局部索引（`idx_harness_thread_state_running_lease`、`idx_harness_thread_state_wake_pending`）。迁移 `00228_harness_thread_execution_columns.sql` 将原 29 键 `execution` JSONB 拆解为强类型标量列（`execution_state`、`wake_pending`、`turn_number`、`step_number`、`attempts`、`task_uuid`、`tool_uuid`、`task_kind`、`parent_turn_uuid`、`delegation_tool_uuid`、`resume_input_uuid`、`resume_input_kind`、`model_started_at`）与 4 个无索引、按变化内聚的 JSONB 列（`trace_context`、`compaction_state`、`continuation_state`、`llm_retry`），移除 `execution->>'worker_epoch'` 与 `execution->>'lease_until'` 双写，将全部部分索引改建到标量列 `execution_state` 与 `wake_pending` 上并设置 `fillfactor = 70`、`autovacuum_vacuum_scale_factor = 0.02`、`autovacuum_analyze_scale_factor = 0.02` 以恢复 HOT 更新；同时将 `GrantModelLease` 与 `Claim` 合并为单条 `UPDATE ... RETURNING worker_epoch`，并将 `RevokeModelLease` 内联至 `ParkTool`、`ParkBudget`、`DeferModelRetry`、`AdvanceTask`、`StartCompaction`、`AdvanceCompactionContinue` 与 `AdvanceTurnContinue`。所有将执行态推进为可执行 `pending` 的事务（含 `AdvanceTask`、`StartCompaction`、`AdvanceCompactionContinue`、`AdvanceTurnContinue`、`AdvanceRunningTools`、`AdvanceRunningCompaction`、`ParkBudget(!parked)`、`ReleaseTurn`、`DeferModelRetry`、`AbandonUnstartedClaim`）在同一事务内原子写入 `wake_pending = true` 与 `turn_recovery` 唤醒意图；进程内续跑通过 `HarnessTask.InputUUID` 同步携带新恢复身份立即 `Claim`（不等待 `fallback_at`），进程崩溃后由维护循环自动恢复。1 秒维护循环对超期未发布 Turn 兜底发布全局队列，并通过有界多批循环（单 tick 最多 8 批 × 64 条）执行 `RecoverExpiredHarnessTurnsWithEvents`（先查询 `ListExpiredRunningTurns` 再按确定顺序通过 `SessionMapper.LockForRecovery` 的 `FOR UPDATE SKIP LOCKED` 锁住 `sessions -> code_sessions -> harness_thread_state`，重置回合的同时为存在公共线程的会话写入并广播 `session.thread_status_rescheduled` / `session.status_rescheduled`）与 `publishReadyHarnessResumesWithRoute` 批量发布。接管 Worker 在 `ClaimHarnessTurn` 领取处于 `rescheduling` 的会话或线程时在同一事务内写入并随后广播 `session.thread_status_running` / `session.status_running`。
- **普通队列上的过期副本**。直投已领取但 Accepted 丢失时，同一输入可能同时留在 `oma_harness_turns`。Worker 仅为来自该队列的初始用户输入标记来源，后续任务不继承标记。事务锁定当前回合并核对输入和任务身份后，若初始模型仍为 `running`、没有恢复身份且两份租约按 PG 时钟均已失效，复用 Sweeper 的条件更新，将回合原子改为 `pending`，写入新的 `turn_recovery` 身份和 `wake_pending`。该分支不授予租约、不增加 epoch 或尝试次数，同时为存在公共线程的会话写入并由 Worker 广播 `session.thread_status_rescheduled` / `session.status_rescheduled`，提交确认后才 ACK 原消息并释放普通槽。提交失败或结果未知走重投。提交后 ACK 丢失时，原输入因身份过期被 ACK，不能覆盖新唤醒。维护循环负责发布持久化的恢复消息，实际接管须通过共享恢复配额。普通副本在判定和提交期间仍短暂占用普通槽。
- **满载时的入场顺序**。直投只尝试立即获取槽位，失败返回 Busy，由发送端走全局队列。已拉取的全局消息先等适用的 Resume 配额，再等总槽位。空闲时同步获取。发生竞争时，每个拉取器至多为当前一条消息启动一个等待协程，保持对槽位的阻塞发送，拉取器独立续发 JetStream `InProgress`。心跳不再导致等待者退出通道队列。取消或心跳失败时等待协程返回，归还已获得的配额和槽位，再对未开工消息 Nak。
- **直投模型重试**。直投没有可重投的 JetStream 原消息。模型流取消或出错且状态机决定回到 `pending` 时，`Finish` 在清除租约的同一条更新中生成新的 `turn_recovery` 输入，设置 `wake_pending`，并将兜底投递时间设为两秒后。这样即使原进程在事务提交后退出，恢复扫描仍可发布 Resume。队列投递继续使用原消息重投，完成和最终失败均不创建恢复唤醒。
- **在途任务排空**。进程以 `-serve` 运行时，`-drain-timeout` 默认 10 秒，0 表示立即取消，负数拒绝启动。SIGTERM 或中断会立刻停止接单并退回未获得槽位的消息。已经获得执行许可的全局和直投任务在宽限期内可执行、续租和结算，沿用原任务期限和控制取消。宽限期到期产生 `context.Canceled`，继续走已有停机交接规则。单次运行不启用排空。宽限期只约束发出取消信号的时间，部署还需为迭代器关闭、结算复查和遥测关闭预留时间。SIGKILL 无法排空，连续强杀可能跨多个 AckWait，见[单条消息的重复中断](cloud-harness-protocol-model.md#单条消息的重复中断)。
- **滚动停机**。直投的最终取消检查、回复 Accepted 和登记执行协程与取消订阅互斥，确保停机等待覆盖已经接受的执行。取消后先停止拉取，再等待执行结束。接替实例按共享消费者重投继续处理，未领取的直投仍依赖 PG 维护扫描。持续高负载下可能没有空闲槽位供直投命中。公平性检查关注回退后两类全局消息能否持续入场，见[持续负载模型](cloud-harness-protocol-model.md#持续负载与滚动重启)。
- **提交后的空闲通知**。模型提交与输入请求在每个事件批次内合并会话、线程空闲通知，最多触发一次 Turn 扫描。线程空闲额外唤醒一次 Resume。输入已有直接投递列表时只保留必要的 Resume 唤醒。Worker 即时 Turn 查询限定在当前组织、工作区和会话内，定时维护仍覆盖全局。详见[会话级即时扫描](cloud-harness-reliability-benchmark.md#空闲事件的会话级即时扫描)。
- **根回合模型启动**。仅在 HarnessModelStart 且有效线程 UUID 等于会话 UUID 时，事件准备复用 CodeSession 的会话外部 ID 和租约内的租户、会话身份，先核对 CodeSession UUID、组织、工作区和会话 UUID。这个临时会话只提供身份，不能用于预算或状态判定。内部启动载荷省略显式线程归属，由原写入事务读取当前主线程并填入事件的线程 UUID 和外部 ID。启动事务仍校验会话、预算、租约和 epoch，确认输入与写入启动事件保持原子性。预算拒绝后的对账会重新读取会话。子线程、模型结束及其他事件保持原路径。
- **事件写入中的线程读取**。持有 Session 锁时，事件目标与主线程的工作区、会话 UUID 和线程外部 ID 匹配且主线程 UUID 已加载，才能直接复用该 UUID。子线程单独按会话范围解析。Cloud Harness 写入历史时，只有首个源事件展开的第一条事件可以用初始主线程状态去重。线程状态写入后，生成的 `session.usage` 重新检查是否存在 running 或 rescheduling 线程，只有同一批紧随其后的 `session.status_idle` 可以复用该次判断。跨源事件、跨事务不复用，镜像事件保留独立去重语义。
- **Turn 与 Resume 维护扫描**。每个 Service 分别保存两条队列的扫描进度。每轮首次查询在同一个 PG 快照中读取当前最大排序位置，后续查询只取上次位置之后、本轮上界以内的就绪行。每页最多 64 条。首次 Turn 保留 2 秒直投宽限，每次维护扫描一页，仍需符合线程队首和活动会话条件。Resume 每次维护最多扫描 8 页，部分失败时继续下一页。任一队列整页失败时保留进度并结束该队列本次维护，下次向后扫描。短页、空页或到达上界后结束本轮，下次从头扫描。期间新插入的行和已越过位置上新就绪的唤醒最迟从下一轮起参与竞争。即时直投仍独立读取第一页，不改变维护进度。
- 同一 Service 对同类队列的维护发布重叠时只运行一份。排序位置仅用于 DB 内部分页，不参与租约、消息去重或发布确认。发布失败时首次 Turn 仍未标记 `published_at`，Resume 保留 `wake_pending`，成功回写仍按对应身份匹配。重启会丢失内存游标并从头扫描，多个实例可以读到同一条记录。最终前进依赖至少一个维护实例能持续运行，且数据库与发送操作能够返回。
- **恢复输入**。当原始用户输入尚未写入模型历史时，`turn_recovery` 只携带唤醒身份。Worker 用唤醒 UUID 校验领取，用领取成功后返回的回合和线程标识读取原始输入，沿用大输入的载荷还原、图片规范化与输入事件去重流程。已提交的续跑步骤仍从各自检查点恢复。普通消息缺失正文仍报错。
- **进程级投递背压**：满载时暂停发起新 Pull，空闲 Pull 不占用执行名额。已发出的 Pull 返回后等待名额期间每 5 秒发送 `InProgress`，不提前领取数据库租约；停机时立即取消直投订阅、排空全局迭代器并退回未启动消息。
- **线程前缀缓存**：每个 Harness Worker 在构造时创建一个按线程 ID 索引的并发安全 LRU，容量为 1024 个线程。同一 Worker 的投递副本共享缓存与锁，模型调用写入的系统提示词和工具定义可供后续压缩投递读取。读写时复制工具列表及每个工具的输入 schema 字节。不同 Worker 独立维护缓存，进程重启或条目淘汰后按未命中处理。

等待用户选择或长时间执行的沙箱工具时，处理循环确认本次投递并释放执行容量，下一条外部结果输入按同一 `session_uuid` 亲和提示优先直投回原 Worker 恢复回合。常驻模式记录当前已领取的投递数与近期会话，同一投递连续执行模型和工具步骤时只计一次。

## 会话亲和性与混合历史缓存（L1 内存 + L2 JSONL + PG 水位线）

PostgreSQL 始终作为会话历史的单一真相源（Single Source of Truth）与唯一写者；Worker 节点不直写本地未提交状态，而是利用 `ClaimHarnessTurn` 事务顺带返回的线程水位线（零额外数据库 RTT）驱动进程内 L1 内存缓存与本地 L2 JSONL 磁盘缓存的增量对账。该混合持久化引擎已按独立纯标准库插件边界拆分为三层（彼此零循环依赖，同级插件禁止互相 import，由 `internal/cloudharness/boundary_test.go` 静态守卫）：

- **共享持久层契约（`internal/cloudharness/ext/persistence`）**：定义权威源接口 `RemoteHistorySource`、本地日志存储接口 `LocalLogStore`、`MessageCodec`（内置兼容 OMA 线格式的 `JSONMessageCodec`）及统一错误契约（明确区分高版本不兼容 `ErrFormatUnsupported`、编码不匹配 `ErrEncodingMismatch` 与数据损坏 `ErrCorruption`）。
- **独立 L2 JSONL 插件（`internal/cloudharness/ext/persistence/jsonl`）**：实现 `LocalLogStore`（`boundary_test.go` 仅豁免标准库外的 `github.com/klauspost/compress/zstd`），对齐 DeepSeek Harness `dsh-session-persistence-jsonl` 默认启用 Zstandard 独立帧拼接编码（`CompressionZstd` -> `<thread[:2]>/<thread>.jsonl.zstd`，可选 `CompressionNone` -> `.jsonl`，单根目录单编码并拒绝反向后缀产物），提供可逆防路径穿越文件名编码、版本化 `v=4` Header 门禁（Header 独占首帧，包含三水位与版本契约；遇到更高或旧版本文件返回 `ErrFormatUnsupported`，触发安全回源 PG 重建）、行首标量（`seq`、`kind`、`id`、`time`）快速扫描、Zstd 帧结构扫描与撕裂尾帧前缀恢复 + 截断/重写自愈、追加写失败先回滚偏移再降级原子重写、`tmp + rename` 原子替换、磁盘容量/TTL 淘汰账本、`Stat`/`List` 仅解首帧的轻量头扫描以及可选 POSIX `flock(2)` + inode 校验跨进程写锁。
- **独立分层混合缓存插件（`internal/cloudharness/ext/persistence/tiered`）**：纯通过 `RemoteHistorySource` 与 `LocalLogStore` 组合 L1（64 路分段锁 + stdlib FNV-1a + 独立 `accountedBytes` 与条目上限 `maxEntries` 的 LRU 账本，L2 写盘后立即剥离 `RawData` 避免双份驻留，并按已解码消息体积乘以 2× Go 堆开销系数计量）、L2 本地日志与远端权威源，封装四分支水位线对账、写后增量回填（`SyncCommitted`/`AppendCommitted`）与指标观测；`internal/harnessworker/history_cache.go` 仅保留薄 PG 适配器（`pgHistorySource`、`dbMessageCodec`）与 `ConversationCache` 兼容外观。

- **领取事务零额外 RTT 水位线**：`ClaimHarnessTurn` 在持有线程状态锁的同一事务内一并返回 `Session` 元数据、`TurnNumber` / `StepNumber`（`harness_thread_state.execution` 持久化计数，工具回模型与压缩续跑均自增）与 `HarnessThreadWatermark{Exists, TailSeq, CheckpointSeq, CompactedThroughSeq, LatestMessageAt, ServerNow}`（全部单表来自 `harness_thread_hierarchy`，维护不变式 `0 <= compacted_through_seq <= checkpoint_seq <= tail_seq`；`ServerNow` 为 PG `NOW()` 权威时钟，供 `time-context` 跨节点一致节流与耗时计算）。工具续跑时通过 `LoadHarnessToolContinuation` 合入工具批次与累计调用计数，避免重复读取 `sessions` 行。
- **严格不可变与序号不复用**。迁移 `00222` 移除 `history_epoch` 与历史 DELETE/UPDATE 修改路径，数据库层通过 `BEFORE UPDATE`/`BEFORE DELETE` 触发器强制 `harness_conversation_history` 仅追加（仅整会话删除事务经 `SET LOCAL oma.allow_history_session_delete = 'on'` 放行）。中断且未提交 `AssistantMessage` 的回合改为追加 `turn_discarded` 条目，摘要修订改为追加新的压缩事件组，从而以 `checkpoint_seq` 作为摘要版本并消除 `history_epoch` 与摘要 SHA-256 计算开销。
- **延迟预热校验**。`SyncCommitted` 在读取 PG 前记住 L1 条目身份与预期起始 `TailSeq`，读取结束后在分段锁内同时核对条目身份和起始 `TailSeq` 一致性。条目已被重建或驱逐、或读取区间不完整就跳过写回，由后续加载补齐。
- **L1 进程内字节预算与条目上限 LRU**：`tiered.Cache` 按 64 路分段锁隔离线程工作集，并以独立全局账本字段 `accountedBytes` 与条目上限（默认 `64 MiB` 字节预算 + `2048` 最大线程条目）在 `O(1)` 时间内无竞态维护线程级 LRU，保存不可变 `SequencedEntry` 切片、折叠后的工作集 `Surface` 与可见消息 ID 集合（L2 落盘及 L2 水合阶段均不保留冗余 `RawData` 原始 JSON 字符串，按已解码消息内容与结构开销乘以 2× Go 堆系数估重）；`exact_hit` 直接复用已折叠的 `Surface` 快照且未压缩线程的 `HasMessageID` 在内存中 `O(1)` 完成。普通模型步骤在进程内 `EndModelRequest` 提交 PG 成功后，通过 `SyncCommitted` 按领取水位线增量回读已落库的权威条目并追加到当前亲和 Worker 的 L1 与 L2 JSONL，使后续同节点续聊与原地重启后首轮续聊直接落入 0 行 SQL 的 `exact_hit`。缓存命中计数、复用消息数、PG 拉取行数、内存/磁盘占用及最近一次恢复记录通过 `StatusTracker` 实时暴露给 `just dev-ctl status` 与 `harness-status` 面板。
- **Worker 进程内存上限与单步运行态**：`oma-harness-worker` 启动时若未显式设置 `GOMEMLIMIT` 环境变量，自动读取容器 cgroup v2/v1 内存上限并按 80% 配置 `debug.SetMemoryLimit`（无容器限制时默认 `384 MiB`），避免 `HeapIdle` 虚高触发 OOMKill；同时 `tokenmeter.Meter`、`pruner.ProjectionEngine` 与 `imageoffload.Engine` 均按单步 `stepExecution` 实例化，仅持有当前活跃线程的单步状态，不再在插件内部维护跨线程 LRU 映射。
- **L2 本地分桶 JSONL 持久化**：配置 `-cache-dir`（开发环境按 `worker-1/2/3` 隔离目录）后，由 `ext/persistence/jsonl.Store` 默认以带 XXH64 校验和的独立 Zstandard 帧拼接落盘至 `<thread_uuid[:2]>/<encoded_thread_uuid>.jsonl.zstd`（可通过 `CompressionNone` 切回明文 `.jsonl`，单根目录严格校验编码一致，遇到对立后缀返回 `ErrEncodingMismatch`）。首帧写入版本化 Header（`v=4`，独占一行，含 `session_uuid`、`thread_uuid`、`checkpoint_seq`、`compacted_through_seq`，而 `TailSeq` 由日志条目序列推导），后续每批追加写入独立 Zstd 帧，帧内每行采用行首标量前缀（`seq`、`kind`、`id`、`time`）+ 尾部内联原始 `raw` JSON（免二次字符串反转义、单次 `json.Unmarshal` 解码）保存有序日志条目。常规回合增量校验磁盘尺寸一致后采用 `O_APPEND` 单次顺序追加（写入失败先截断回旧偏移再升级为原子重写）；触发上下文压缩或全量重建时通过同目录 `.tmp` 临时文件 + `os.Rename` 原子替换；进程被 `SIGKILL` 留下撕裂尾帧、半截行、断号或损坏尾部时，重启加载在 Zstd 模式下会先从撕裂尾帧尽可能恢复完整合法记录并截断重写为完整校验帧（保留前置已提交字节不变），完整帧校验和损坏或含未换行半截 JSONL 则按 `ErrCorruption` 拒绝并清理，随后由 PG 水位线补齐缺失尾部。`Stat`/`List` 仅流式扫描并解压首帧 Header，不解压后续事件帧。磁盘账本默认执行 `2 GiB` 容量预算与 `72h` 空闲过期淘汰；单条线程历史若超过整个 L2 磁盘预算则跳过落盘并移除该线程已有磁盘副本。
- **四分支水位线对账**：
  1. **精确命中（`CheckpointSeq`、`CompactedThroughSeq` 与 `TailSeq` 完全一致且快照校验合法）**：直接克隆返回已缓存的 `Surface` 切片，**0 行 `harness_conversation_history` 读取**。
  2. **增量追加（`CheckpointSeq` 与 `CompactedThroughSeq` 一致，且 `TailSeq > cacheTail`）**：仅按 `(cacheTail, TailSeq]` 拉取新增条目，校验序号连续后追加至 L1/L2 并重折叠更新 `Surface`（包含故障切换期间其他副本写入的新回合在原副本恢复 failback 后的自动追平）。
  3. **压缩推进或同覆盖修订（`CheckpointSeq > cacheCheckpoint`）**：裁剪缓存中 `seq <= CompactedThroughSeq` 的旧条目、按需补齐 `(max(cacheTail, CompactedThroughSeq), TailSeq]` 增量并重构 `Surface`，随后原子重写 L2 JSONL。
  4. **回滚、权威复核或异常自愈（本地水位领先于 Claim 时先复核 PG 权威水位、水位倒退或序号缺失/Checkpoint 丢失）**：立即丢弃失效本地 L1/L2 条目并回退至 PG 冷构建（严格校验 `(CompactedThroughSeq, TailSeq]` 连续性与水位匹配，失败返回 `ErrIncompleteHistory`）。

```mermaid
flowchart TD
    C["ClaimHarnessTurn (同事务返回 Session + 三水位)"] --> L1{"命中 L1 内存?"}
    L1 -- "否" --> L2{"命中 L2 JSONL (v7 帧校验 + 截断自愈)?"}
    L1 -- "是" --> V{"校验三水位合法性"}
    L2 -- "是" --> V
    L2 -- "否" --> Cold["PG 冷加载 (CompactedThroughSeq, TailSeq] + 连续性校验 -> 写 L1 & 原子写 L2"]
    V -- "本地领先先复核 / 异常或倒退" --> Cold
    V -- "CheckpointSeq 推进" --> Comp["裁剪 <= CompactedThroughSeq + 补拉增量 -> 原子重写 L2"]
    V -- "三水位完全一致" --> Hit["精确命中: 复用 Surface (0 行历史 SQL)"]
    V -- "Checkpoint 一致且 TailSeq 增长" --> Delta["增量拉取 (cacheTail, TailSeq] -> 更新 L1 & O_APPEND 追加 L2"]
```

## 会话持久化

[迁移 00208](../../../internal/db/migrations/00208_harness_budget_and_continuation.sql) 在执行状态约束中允许[预算挂起](session-budget.md)状态 `waiting_budget`，并允许有任务 UUID、无工具 UUID 的 `turn_continue` 续写任务。部署前需应用迁移。回滚到旧约束前需先处理仍保留这两种值的执行行，包括已结束但仍记录续写任务类型的行。

`HarnessConversationStore` 与独立的 `HarnessStateStore` 提供 Cloud Harness 私有模型历史、元数据与待选项的持久化，两者使用同一个 PG 连接池和回合租约，不实现通用 CRUD 存储接口；写路径多表原子提交由 `internal/db` 事务方法编排，消费方（如 `harnessworker`）按需定义窄接口。外部入口校验 `session` 后，内部 Harness 子表均直接按 `session_uuid` 和线程单表读写（仅后台跨会话扫描唤醒/未发布输入时关联 `sessions`）。

- `harness_conversation_history` 按 `(session_uuid, thread_uuid, entry_seq)` 保存严格 Append-Only 的私有模型历史日志，按 `(session_uuid, thread_uuid, entry_id)` 保证写入幂等。`entry_kind` 使用 `system/message`、`developer/message`、`user/message`、`assistant/message`、`tool/result` 等事件名。请求头快照写为 `request/header`。工具结果使用原助手调用的步骤坐标，替换记录由 `is_replacement` 标记。详见[历史事件与回放](cloud-harness-session-history.md)。模型工作集由纯函数 `cloudharness.FoldSurface` 确定性折叠 `(compacted_through_seq, tail_seq]` 生成。
- `harness_tool_calls` 按 `session_uuid`、线程、助手消息 `message_id` 与 `call_index` 保存每条工具调用的稳定 `tool_uuid`、原始 `call_id`、工具名、参数、审批状态（`approval_required`、`decision`、`deny_message`）、异步派发状态（迁移 `00188` 新增的 `pool`、`dispatch_state`、`published_at`、`dispatched_at`、`sandbox_call_uuid`）以及最终结果（`result_text`、`result_failed`、迁移 `00191` 新增的可选图片结果列 `result_media` 与 `mcp_result_media`）。
- `harness_thread_hierarchy` 用 `thread_uuid` 标识线程。`root_thread_uuid` 和 `parent_thread_uuid` 引用这个标识，`spawn_entry_seq` 记录子线程可继承的父线程日志截止序号。线程行同时保存触发工具 ID、线程标志以及三水位（`tail_seq`、`checkpoint_seq`、`compacted_through_seq`）和最近有效消息时间 `latest_message_at`（通过 PG `NOW()` 统一维护）。
- `harness_thread_state` 按 `(session_uuid, thread_uuid)` 仅保存当前回合热执行态（仅保留主键，无任何二级索引，见下节迁移 `00229`）。冷上下文（`version`、`metadata`、`pending_user_choices`、`token_anchor`）拆分至 `harness_thread_context`，活跃租约拆分至 `harness_thread_leases`，待投递唤醒拆分至 `harness_thread_wakes`。

Worker 在持有租约时读取已提交的历史，并按稳定的消息 ID 将尚未写入的输入合入模型请求。模型网关成功提交时，从内部输入记录读取正文，在一个事务内追加本次输入和助手消息、写入公开事件和批次工具记录并推进执行阶段。线程行锁保护历史去重和消息计数。Session 删除时清理对应的会话持久化表。公开 API、SSE 与 Webhook 从 `session_events` 的公共事件字段读取。执行检查点只供 Worker 和网关使用。

输入在模型成功前可由原 NATS 投递、已保存的工具结果批次或子线程委派事件重新构造。模型失败且仍可重试时，Worker 归还原投递，下一次领取时重建同一步。模型成功时，历史键使用原输入事件 UUID、各工具的 `<tool_uuid>:result` 或委派工具 UUID。用户选择回答只保存对应工具结果和唤醒引用，等续跑的模型成功后再与同批次其他工具结果按调用顺序一起追加到模型历史。回合中断或模型耗尽重试时，提交当前批次全部可用的工具结果以闭合已提交的多个工具调用；若批次中仍有未完成调用且回合被中断，为每个未完成调用写入中断结果。兼容升级前已写入的暂存输入，回滚时按当前线程及 `turn_uuid` 清除尚无助手结果的历史。

| `harness_thread_state` 字段 | 写入时机 |
| --- | --- |
| `metadata` | Worker 收到可处理的输入后，将其中的可选元数据写入根线程。缺省元数据沿用根线程现有值。 |
| `pending_user_choices` | 模型请求用户选择时写入，提交回答或拒绝时按对应 ID 移除，所有待处理项完成后在同一事务里保存恢复输入引用。 |

迁移 `00172` 删除原有 `state_data`，新状态表从空表开始。迁移会清空原列中的执行检查点、去重 ID、元数据、订阅和待选项。会话历史表和消息计数继续保存已有历史。

迁移 `00174` 删除 `cloud_harness_turns` 和 `cloud_harness_tools`。迁移 `00175` 在 `harness_thread_state` 增加执行字段，并删除 `session_events.harness_execution`。旧执行检查点不迁移。公开事件与会话历史继续保留。迁移 `00176` 删除线程级 `processed_message_ids`。迁移 `00177` 删除持久化的 `pending`。迁移 `00179` 删除 Agent 订阅状态 `harness_thread_state.active_subscriptions` 和 `harness_thread_hierarchy.is_subscription_event`。迁移 `00180` 新增 `harness_tool_calls` 以支持单条助手消息内的多工具调用批次，并移除 `harness_conversation_history` 上的旧单工具执行列（不迁移旧单工具执行数据）。迁移 `00181` 移除 `harness_thread_state` 上的 `organization_uuid` 和 `workspace_uuid` 列，唯一约束收敛为 `(session_uuid, thread_uuid)`。迁移 `00182` 移除 `harness_conversation_history` 上的 `organization_uuid` 和 `workspace_uuid` 列，唯一约束与索引收敛为基于 `(session_uuid, thread_uuid)`。迁移 `00183` 移除 `harness_compaction_summaries` 上的 `organization_uuid` 和 `workspace_uuid` 列，唯一约束收敛为 `(session_uuid, thread_uuid, up_to_seq)`。迁移 `00184` 移除 `harness_thread_hierarchy` 上的 `organization_uuid` 和 `workspace_uuid` 列，索引收敛为 `(session_uuid)`；所有 Harness 子表的单会话读写均直接按 `session_uuid` 单表访问。迁移 `00185` 扩展 `harness_thread_state` 的 `harness_thread_execution_check` 约束，允许 `task_kind` 为 `compaction` 与 `compaction_continue`（`task_uuid` 非空且 `tool_uuid` 为空）。迁移 `00191` 在 `harness_tool_calls` 上新增 `result_media` 与 `mcp_result_media` 可空文本列，用于持久化沙箱工具与 MCP 工具返回的校验后图片媒体列表。

### 模型结果结算重试

[结算逻辑](../../../internal/sessions/harness_settlement.go)只在主线程的 `HarnessModelEnd` 复用已准备好的事件与模型结果。必须有完成结果，且没有待办、压缩请求、压缩摘要或后续消息。模型调用和公开事件准备只执行一次。每次写入都开启新事务，重新校验原租约和 epoch，等待期间不持有事务或会话事件锁。

仅当写入返回单一错误链中的 PostgreSQL 序列化失败（`40001`）或死锁（`40P01`）时才重试。三次等待分别在 [20, 40)、[40, 80)、[80, 160) 毫秒内随机取值，共用原有 5 秒结算期限。取消、租约冲突、连接中断、提交结果不明和提交后的发布错误仍交由 Worker 核对持久化状态。

四次写入均明确回滚且上下文有效时，用原租约单独尝试一次 `HarnessModelTerminalError`。成功后回合为 `failed`，发布 `session.error` 和原有的 `retries_exhausted` 空闲原因，不写入未提交的助手回复。Worker 回读失败终态后 ACK。若失败终态也写不进去，仍按原有规则核对状态并可能重投。结果仅保存在进程内，进程退出或重新领取后仍可能再次调用模型。

## 工具执行

### 沙箱终态结果的持久化和恢复

原生沙箱输出在生成模型文本后、写入长输出附件或截断之前，统一将非法 UTF-8 和 NUL 转换为 U+FFFD。工具结果快照在构造时执行相同约束，确保公开事件与数据库文本一致。校验过的原始沙箱对象和摘要保持不变。

沙箱终态事件和未结算补偿事件都先核对线程、工具和调用身份。取回对象、转换和提交共用一次 5 秒尝试。对象摘要不匹配或 SQLSTATE 22 类数据错误直接改用固定的失败回执。其他故障以沙箱完成时间为起点按 2、4、8 秒退避，最多等待 30 秒后在下一次失败时降级。有效的迟到结果仍正常提交。补偿和 Worker 切换不会重置期限。

降级结果使用原工具身份和原结算事务，设置 Failed 和 TOOL_RESULT_UNAVAILABLE，提示先核对副作用。已完成的工具不重新执行。重复事件仍由现有事务判定是否忽略或补发唤醒。上下文取消时交还队列。数据库连续不可用时无法保证按时提交降级回执，保留待处理状态并延迟 30 秒重投，不把失败确认成成功。回归覆盖二进制文本、溢出附件、损坏对象、重试期限、重复投递和中断。

### 工具派发与结算

Cloud Harness 与 Brain 共用 Bash、Read、Write、Edit、Grep、Glob 的工具定义及沙箱执行队列。根线程向模型提供已启用的沙箱工具。单条助手消息可以包含多个 `tool_use`（工具调用 ID 在同条消息内必须唯一）。如果批次内存在评估为 `ask` 的结构化调用或 `AskUserQuestion`，网关在同一事务内保存全部工具记录、为所有阻塞项登记待确认的公开事件，并发出包含全部阻塞 `event_ids` 的 `requires_action`。用户可分次或同批提交对应的 `user.tool_confirmation` 与 `user.custom_tool_result`；每个确认分别记录在对应工具行上，`allow` 只授权该次调用并在提交沙箱前再次检查当前策略，`deny` 返回明确拒绝说明（附带可选的 `deny_message`）作为失败工具结果交给模型。仅当批次内所有阻塞项都已处理后，对应线程才转回 `running` 并按调用顺序执行剩余未完成的工具（若全部阻塞项均已取得结果则直接续跑模型）。子线程同样支持 `always_ask` 审批：预定义子 Agent 独立使用自身快照中的工具与权限策略（`inline` 子 Agent 继承父线程快照中的 `model`、`tools`、`mcp_servers` 与 `skills`），子线程触发 `always_ask` 时将 `agent.tool_use` 与带 `requires_action` 的 `session.thread_status_idle` cross-post 到主线程事件流，客户端无需填写 `session_thread_id`、直接提交 `user.tool_confirmation(tool_use_id)` 即可按 `tool_use_id` 路由回对应子线程恢复执行，同时在主线程和目标子线程各持久化一条相同 `tool_use_id`、不同事件 `id` 的响应副本（`POST /v1/sessions/{id}/events` 仅返回主副本，不重复回传派生副本）。沙箱按需创建，并通过迁移 `00196` 在 `environment_sandboxes` 直接保存 `session_uuid` 与 `code_session_uuid`（无外键，兼容历史 `work_uuid`）；新建 Cloud Harness 会话不再插入 `environment_work` 行，直接同步初始化 `code_sessions` 与 `sessions.metadata`。沙箱身份要求 Session 运行时和 Code Session 的 transport 都为 `cloud_harness`，不再依赖 `environment_work` 是否存在。沙箱 Manager 需要支持工具领取协议。本地镜像仍带 `0.1.0` 时，可通过 `environment_runner.manager_artifact` 安装与沙箱架构匹配的 `0.1.1` 或更新构件。宿主工具尚未接入；沙箱 `Read` 与外部 MCP 工具返回的有效图片结果（PNG/JPEG/GIF/WebP，单张上限 5 MiB 且魔数与声明 MIME 匹配）会持久化到 `harness_tool_calls` 与模型历史并作为 `agent.tool_result` 的 `image` 块回传，同时通过 `ext/llm/fantasy` 透传给 Anthropic `messages` 与 OpenAI `chat_completions` 模型后端，其他非文本块（如 `audio`、`resource`、`resource_link`）继续按错误拒绝。外部 MCP（`pool = 'mcp'` 独立 Worker、多阶段协议/SSE 流处理与 CMA 鉴权重连契约）的完整设计见 [云端 Harness 外部 MCP 异步执行与独立 MCP Worker](cloud-harness-mcp-worker.md)。

[工具调用与并行结算](cloud-harness-session-history.md)沿用现有调度和事务。结构化助手消息中的调用必须与待执行列表逐项一致。同步和异步工具共用一份结果快照生成公开载荷与持久化结果。沙箱回调核对执行身份和尝试次数，MCP 回调核对线程和执行回合，无法解析子线程时重试。批次按原始调用位置校验，重复身份、位置空洞及未完成结果不能进入下一轮推理。

模型请求不再设置 `disable_parallel_tool_use`。模型完成时，网关在同一个事务内写入助手历史行与对应批次的全部 `harness_tool_calls` 记录：无需审批的沙箱工具直接标记 `pool = 'sandbox'`、`dispatch_state = 'queued'`（`published_at = NULL`），待审批批次的工具标记 `dispatch_state = 'pending_approval'`，控制面工具（`skill`、`subagent`/`send_message`/`list_agents`）与被拒工具保持内联。模型完成（或审批全部通过将剩余非拒绝异步工具批量转为 `queued`）后，网关立即触发 Outbox 将批次内所有 `queued` 工具并行发布到 `OMA_HARNESS_TOOL_EXECUTE`（`oma.harness.tool.execute.v1.<pool>.<session_uuid>.<thread_uuid>`）并回写 `published_at`，1 秒维护循环兜底补发崩溃遗漏项。

`oma-tool-worker` 内置的 `oma_harness_tool_execute_sandbox` 消费者（独立可配置并发 `environment_runner.sandbox_tool_execute_concurrency`，默认 `128`，与 `mcpworker` 默认 `16` 隔离）收到 Execute 消息后，先查 PostgreSQL（绑定 `dispatch_attempt`）校验会话活跃、回合未中断、工具处于 `queued` 且已授权；复检当前策略后统一走异步 PG + NATS 沙箱准备路径：

- **快路径（热沙箱直派）**：命中有效 `running` 沙箱且 `SetTimeout` 续期成功时，直接在单个 PG 事务内锁定活跃 `code_sessions` 与 `harness_thread_state`，二次校验回合活跃且 `harness_tool_calls` 仍处于 `queued` 与匹配 `dispatch_attempt`，原子完成幂等写入 `sandbox_tool_calls` 与更新 `harness_tool_calls.dispatch_state = 'dispatched'`，唤醒沙箱长轮询并立刻 `DoubleAck`。
- **慢路径（挂起 & 独立 `OMA_HARNESS_SANDBOX_PROVISION` 队列）**：无可用沙箱（或原沙箱 `SetTimeout` 返回 404 标 `failed` 后），在遵循严格锁序（`sessions -> code_sessions -> harness_thread_state -> harness_sandbox_provisions / harness_tool_calls`）的事务内二次检查无 `running` 沙箱后，将工具标为 `dispatch_state = 'waiting_sandbox'` 并绑定当前 `sandbox_provision_generation`，按需创建该代次 `harness_sandbox_provisions` 行（部分唯一索引保证每 `code_session` 至多 1 个活跃代次、`max_attempts = 3`、`deadline_at = created_at + sandbox_provision_timeout` 默认 `4m`），发布到 `OMA_HARNESS_SANDBOX_PROVISION`（`AckWait = 15s`，去重键 `sandbox_provision:<code_session_uuid>:<generation>:<attempt>`）后立刻 `DoubleAck` 原工具消息，毫秒级释放消费槽位。
- **沙箱创建回写**。每次尝试创建独立的 PG 沙箱行，并在 E2B 创建请求中携带关联标识。首次登记 provider ID 时加锁校验会话、generation、attempt、Worker、租约、截止时间及绑定的 creating 行。过期租约无法续期，迟到的成功或失败不能结算。最终提交只接受已登记且相同的 provider ID。创建后、登记前的崩溃由 [沙箱回收扫描](sandbox-lifecycle.md#cloud-harness-创建失败后的补偿清理) 补偿。
- **持久受理即 `DoubleAck` 与有界重试/CAS 收敛**：`oma_harness_sandbox_provision` 消费者运行在 `oma-tool-worker` 进程内（并发由 `environment_runner.sandbox_provision_concurrency` 控制，默认 `16`），在 PG 抢占 `running` 与 30s 租约后立刻 `DoubleAck`，在 Core NATS `oma.harness.control.v1.<session>.all`（仅响应归档/终止，忽略单回合 `user.interrupt`）与 10s 租约续期保护下执行单次 `ProvisionSessionSandboxForAttempt`（无需 `environment_work`，原子绑定 `creating` 沙箱 `session_uuid` / `code_session_uuid` 与 `provision.sandbox_uuid`；失败时仅通过 `RetireStaleCreatingSandbox` 退役 `creating` 行）。就绪后通过单事务 CAS（`environment_sandboxes.state='creating' -> 'running'`、`provision.state='running' -> 'ready'`、批量将同代 `waiting_sandbox` 翻回 `queued` 并递增 `dispatch_attempt`）立即触发 Outbox 重放 `tool_exec:<tool_uuid>:<attempt>`；可重试失败按 `2s / 8s` 退避并在 `deadline_at` 剩余预算（`>= 30s`）内重试；不可重试或耗尽后落库 `failed`，在事务外逐条调用 `SettleWaitingHarnessTool`（`is_error = true`）结算失败结果并唤醒模型；`oma-tool-worker` 1s 维护循环同步负责 Outbox 补发、30s 过期租约回收接管、MCP 租约回收与失败/就绪工具重放。

```mermaid
sequenceDiagram
    participant X as OMA_HARNESS_TOOL_EXECUTE
    participant H as handleSandboxToolExecution
    participant PG as PostgreSQL
    participant SP as OMA_HARNESS_SANDBOX_PROVISION
    participant PW as SandboxProvisionWorker
    participant E2B as E2B Provider

    X->>H: tool_exec:<tool_uuid>:<attempt>
    H->>PG: 校验策略与回合 + 查 running 沙箱
    alt Fast Path (沙箱已 running)
        H->>E2B: SetTimeout 续期
        H->>PG: DispatchHarnessSandboxToolCall
        H->>X: 唤醒沙箱 + 立即 DoubleAck
    else Slow Path (无可用沙箱)
        H->>PG: ParkHarnessToolWaitingSandbox (锁 sessions -> code_sessions)
        H->>SP: 发布 sandbox_provision:<cs>:<gen>:<attempt>
        H->>X: 立即 DoubleAck 释放槽位
        SP->>PW: 拉取 provision
        PW->>PG: ClaimHarnessSandboxProvision (置 running + 30s 租约)
        PW->>SP: 立即 DoubleAck
        PW->>E2B: ProvisionSessionSandboxForAttempt (无 environment_work, 每 10s 续租)
        alt 启动成功
            PW->>PG: CompleteHarnessSandboxProvision (CAS creating->running, waiting_sandbox->queued, attempt+1)
            PW->>H: TriggerHarnessToolExecuteDispatch
        else 失败收敛
            PW->>PG: ScheduleHarnessSandboxProvisionRetryOrFail (2s/8s 退避或置 failed)
            PW->>H: OnSandboxProvisionFailed -> SettleWaitingHarnessTool(is_error=true)
        end
    end
```

Runtime Worker 处理工具批次时，先同步完成批内控制面工具（`skill`、被拒工具结果、子 Agent 委派），随后对异步工具批次在进程内调用 `codesessions.Handler.WaitHarnessToolBatch` 进行最多 1 秒的整批短等待（查 PG 并监听 Core NATS `oma.harness.batch.v1.<session_uuid>.<thread_uuid>.<message_id>.done`）。1 秒内整批全部工具齐备时，Runtime Worker 在当前投递循环内直接无缝进入下一轮模型推理（或压缩），零 Resume 跨实例交接；超过 1 秒仍未齐备时调用 `ParkHarnessTool`（PG 事务锁内二次检查批次，防挂起竞态）将回合置为 `waiting_tool` 并撤销租约，Worker `DoubleAck` 原 Turn 释放算力。

每次短等待检查在同一条 SQL 的快照中匹配当前回合、任务和工具批次，仅返回消息 ID 和整批是否就绪。每项已有结果或已委派子线程时整批就绪。任务已推进或批次不存在时结束等待，避免旧 Worker 继续等待已失效的任务。

沙箱调用进入终态（`succeeded`、`failed`、`cancelled`、`expired`、`lost`）时，OMA 沙箱网关在 PG 提交后继续发布 Core NATS `oma.tc.<call_uuid>.done`（供 DSH Brain 长轮询唤醒），并对 `cloud_harness` 会话向 `OMA_HARNESS_TOOL_EVENTS` 发布轻量终态引用事件。`oma-server` 内置的 `oma_harness_tool_events` 消费者作为异步工具结果的单写者（有限并发拉取），收到事件后按当前 `harness_thread_state` 与批次状态幂等分支：

- **异步工具尚未结算且回合活跃（`running` / `pending` / `waiting_tool` / `waiting_subagent`）**：还原结果（含超过 32 KiB 的 MinIO 对象与 SHA-256 校验），在进程内按 `session_uuid` 串行执行单个 PG 事务写库（更新该工具 `harness_tool_calls` 结果为 `dispatch_state = 'completed'` 并插入公开 `agent.tool_result`）与 SSE 广播（避免同会话并行工具在事务提交后于锁外并发广播导致 SSE 与历史顺序倒挂），释放锁后再异步入队 Webhook 并按同批次剩余未完成项决定推进：
  - 回合已挂起且下一项是内联工具时，在事务中推进到 `pending` 并为该任务生成独立的 `wake_uuid`。同批其他异步工具可以在这条唤醒发布前完成，此时仍应各自落库，保留已有唤醒。
  - 下一项仍需等待异步工具时，保持当前回合状态，确认已结算的工具事件。
  - 批内仅剩在途子 Agent：转入 `waiting_subagent`（若原为 `running` 则撤销租约并发布 `batch.done` 唤醒原 Worker 立即释放算力），不发 Resume。
  - 整批全部工具齐备且回合仍处于 1 秒短等待内（`running` / `pending`）：推进到 `model` 或 `compaction` 并撤销旧工具租约，通过 Core NATS `oma.harness.batch.v1.<session_uuid>.<thread_uuid>.<message_id>.done` 瞬时唤醒原 Runtime Worker 就地续跑（不发 `OMA_HARNESS_RESUMES`）。
  - 整批全部工具齐备且回合已挂起（`waiting_tool`）：推进到 `pending` + `wake_pending = true`（`model` 或 `compaction`），向 `OMA_HARNESS_RESUMES` 发布 `tool_result:<wake_uuid>` 并清除 `wake_pending`，最后 `DoubleAck`。
- **当前工具已结算且仍有待发布的工具唤醒**。首次检查和事务锁内复查均按回合及事件的 `tool_uuid` 查询结果。仅当该工具的 `result_text IS NOT NULL`（包括空字符串）、回合为 `pending`、`wake_pending = true` 且 `resume_input_kind = tool_result` 时，复用持久化的 `resume_input_uuid` 补发唤醒，跳过结果写入和重复 SSE。[混合批次模型](cloud-harness-protocol-model.md#p1-混合工具批次)覆盖并发到达和重投。
- **已结算、已中断或已取消**：直接 `DoubleAck`。

`OMA_HARNESS_TOOL_EVENTS` 发布失败时降级唤醒本地输入维护循环；1 秒定时维护循环继续保留作为崩溃兜底，除了补发未发布的 `OMA_HARNESS_TOOL_EXECUTE` 与待发布恢复消息外，还会扫描已进入终态超过 2 秒但尚未在 `harness_tool_calls` 结算的 `sandbox_tool_calls`，以相同去重键重放 `OMA_HARNESS_TOOL_EVENTS`（绝不重跑工具本身）。

恢复 Worker 领取 `OMA_HARNESS_RESUMES`（`tool_result`）后直接进入已推进的下一阶段（如 `model` 或 `compaction`），并从 PostgreSQL 读取该助手消息批次的全部工具结果按原调用顺序合入下一次模型请求（由 Fantasy 归并到同一条 Anthropic `user` 消息的 `tool_result` 块中）。模型成功时，以各工具稳定的 `<tool_uuid>:result` 标识把批次全部结果和新的助手消息一起写入历史。每个主回合及每次子线程委派在已执行工具数达到 16 后不再提供工具。

Harness 在沙箱结果适配层统一兼容新版单块结果与 DSH 交互使用的旧版双块结果，且不修改线上协议或 `oma-brain-dsh/`：

- **单次解析与 Body / Footer 分离**：`parseSandboxToolRawOutput` 将 `content[]` 与 `structuredContent` 解析为强类型 DTO，并由 `projectSandboxToolOutput` 将结果拆分为正文 `Body`（含从旧版摘要恢复的 `stderr`，经 `applyHarnessToolOutputLimit` 受 64 KiB 截断/落盘约束）与受保护尾注 `Footers`（在截断/落盘之后按 `[execution error: ...]`、`[Exit code: N]`、超时提示、`[wall_time: ...]` 的固定顺序追加，确保不被大输出淹没，且 `[wall_time: ...]` 始终位于末行）。
- **新版单块镜像与透传特例**：无冗余 JSON 摘要块、`structuredContent.rawOutput != nil`、非 `bash` 工具或摘要与 `structuredContent` 不一致时，信任生产者 `content[]`，不做 `stderr` 子串猜补；干净成功且 `stdout == ""`、`preview == "(no output)"` 时，公开 `agent.tool_result` 和下一次模型请求共用原样空串。
- **旧版双块镜像兼容**：当 `content` 中存在与 `structuredContent` 深度相等的 JSON 摘要块且仍有非摘要文本时剥离该摘要块。若首个剩余文本块精确等于 `stdout`（或空 `stdout` 对应的 `"(no output)"`），确定性补齐非空 `stderr`（`stderr:\n...`）、非零 `[Exit code: N]`（非 `deadline` 时）、`[execution error: ...]` 与 `timed_out`；若首个剩余文本块已被旧镜像自行格式化（不等同纯 `stdout`），保留原预览文本不重复拼入 `stderr`，仅对缺失的短元数据（执行错误、按数字边界判定的非零退出码、超时提示）做幂等补齐。

```mermaid
sequenceDiagram
    participant N as OMA_HARNESS_TURNS / RESUMES
    participant X as OMA_HARNESS_TOOL_EXECUTE
    participant E as OMA_HARNESS_TOOL_EVENTS
    participant W as Runtime Worker
    participant P as PostgreSQL
    participant A as OMA API / Tool & Event Consumers
    participant S as Sandbox Runner
    N->>W: 用户输入
    W->>P: 提交模型结果（同事务写 harness_tool_calls: pool=sandbox, queued）
    A->>X: PG Outbox 并行发布 tool_exec:<tool_uuid>（回写 published_at）
    par Tool Worker 持久受理即 ACK
        X->>A: oma_harness_tool_execute_sandbox 拉取
        A->>P: 校验有效且未中断 -> 拉沙箱 + 写 sandbox_tool_calls + 标 dispatched
        A-->>S: Core NATS 唤醒 oma.cs.<code_session_uuid>.calls
        A->>X: 持久受理完成，立刻 DoubleAck Execute
        S->>A: 长轮询领取 -> 执行 -> PUT .../result 落库终态
        A->>E: Publish tool_event:<call_uuid>:terminal
    and Runtime Worker 1 秒整批短等待
        W->>A: GET .../batch?wait_ms=1000（订阅 batch.done）
    end
    E->>A: oma_harness_tool_events 单写者拉取 -> 写工具结果 + 即时广播 SSE
    alt 整批 1 秒内全部齐备（state=running）
        A->>P: 同事务推进 model / compaction 并撤销旧工具租约
        A-->>W: Core NATS 瞬时唤醒 batch.done
        W->>W: 就地续跑下一轮模型（不发 Resume）
        W->>N: 终态后 DoubleAck
    else 超过 1 秒仍未齐备
        W->>P: ParkHarnessTool（锁行二次检查 -> waiting_tool）并撤销租约
        W->>N: DoubleAck 并释放算力
        Note over E,A: 批次最后一个工具终态到达时：置 pending + wake_pending=true
        A->>N: Publish OMA_HARNESS_RESUMES (tool_result:<wake_uuid>)
        A->>E: DoubleAck
        N->>W: 任意空闲 Worker 接力下一轮模型 / 压缩
        W->>N: DoubleAck
    end
```

## Skill 加载与 `skill` 工具

Cloud Harness 对齐 DSH Brain 的 Skill 发现、策略校验与按需加载逻辑，按纯标准库插件族拆分为两个包（由 `boundary_test.go` 守卫零非 stdlib 依赖与 `ext/skill/*` 同级零互引），并复用 Session 启动时已固定的 Filestore `/skills` 不可变快照与只读挂载（详见 [Managed Agent Skills Runtime](managed-agent-skills-runtime.md)）：

- **`internal/cloudharness/ext/skill`**（对齐 `dsh-skill` 模型契约）：提供纯标准库的 Skill 数据契约、校验与渲染接缝（`IsName`、`Summary` / `Definition` / `CatalogSnapshot` / `ResourceBase` / `InvocationPolicy`、`NormalizeSummaries` / `ValidateDefinition`、函数回调类型 `ListFunc` / `LoadFunc`、`<skill_content>` 权威渲染与 XML 转义、`Error` 结构化错误码）。不引入多提供方 `Registry`、YAML 解析器或本地文件系统依赖。
- **`internal/cloudharness/ext/skill/toolskill`**（对齐 `dsh-tool-skill`）：提供 `tool-skill` 扩展（`New`）与无状态工具构建/执行入口（`BuildToolDefinition` / `Execute`），直接消费 `ListFunc` / `LoadFunc` 回调，在 `PreStepMiddleware` 中串行编排持久化目录发布/去重/替换/压缩后重发（`UserMessageSource.Kind = "skill-catalog"`、`Form = "catalog"`）以及直接用户消息与多模态文本块中空格边界 `/<name>` 显式触发注入（`Kind = "skill-invocation"`、`Form = "instructions"`），并在 `Execute` 与显式触发阶段校验摘要归一、名称一致性、`ExcludedSkills` 与 `ModelInvocable` / `UserInvocable` 策略。
- **工具暴露边界**：`oma-harness-worker` 在 `defaultExtensions` 挂载 `tool-skill`（启用 `DisableToolRegistration` 避免无 skill 线程继承工具），通过轻量函数回调直接调用进程内 `codesessions.Handler.HarnessSkillDocuments`，并按 `(code_session_id, thread_id, subagent_id, snapshot_hash)` 维护 Worker 侧有界 FIFO 目录缓存（`defaultSkillCatalogCacheMaxEntries = 256`，仅缓存成功解析的不可变会话目录摘要，瞬时失败不写缓存）。仅当当前执行线程（根 Session 或子线程）的 `AgentSnapshot` 配置了至少一个 skill 时，才在 `buildToolStep` 中通过 `toolskill.BuildToolDefinition` 向模型暴露 `skill` 工具；无 skill 时隐藏该工具、通过 `ResolveScope` 跳过目录发现，并在系统提示词中显式声明 `## Skills unavailable`（提示模型本会话未配置 skill 且不要搜索文件系统）。inline 子 Agent 继承父 Agent 的 `skills[]`，预定义子 Agent 使用自身快照中的 `skills[]`。`skill` 工具不触发审批，也不发布公开的 `agent.tool_use` 与 `agent.tool_result` 事件。
- **目录发现与持久化去重**：Worker 在普通模型步骤前通过租约鉴权接口读取当前线程可见的 skill 元数据与 `SKILL.md` YAML frontmatter（不含正文，不创建沙箱），命中 Worker 侧目录缓存后在同一线程的后续工具轮次与压缩续跑中零网关请求复用。`codesessions` 适配器严格校验 kebab-case 名称、`/root/.claude/skills/<dir>/SKILL.md` 路径、重复 key、同 Agent 内重名与 `disable-model-invocation` / `user-invocable` 布尔策略（拒绝不支持的 camelCase 变体字段）。`toolskill` 过滤可被模型调用的条目后计算 SHA-256 摘要，并与当前可见对话历史中的最新 `skill-catalog` 消息比对；首次发现、目录读取失败降级为 `incomplete` 后恢复、或上下文压缩后，向模型追加 `<system-reminder>` / `<available_skills>` 目录消息，并在 `worker/events` 完成帧中通过 `injected_messages`（服务端校验 `Form == "catalog"` / `"instructions"`）与本步历史同事务写入 `harness_conversation_history`（`UserMessage.Source` 持久化在 `message_data` JSON 中，无需数据库迁移）。
- **用户显式 `/<name>` 触发**：仅对根线程直接用户消息扫描 `UserMessage.Text` 与 `UserMessage.Blocks`（`type = "text"`）中空格边界的 `/<name>` 令牌（子线程委派、工具续跑、压缩续跑通过 `AllowUserInvocation = false` 关闭扫描）；先在当前归一化目录中校验命中且 `user-invocable = true`（含 `disable-model-invocation: true`）再按需通过 `?directory=<dir>` 加载完整 `SKILL.md`（对未知名称或 `user-invocable: false` 不发起正文请求），并将渲染后的 `<skill_content>` 作为 `skill-invocation`（`form = "instructions"`）消息紧跟在目录之后注入。
- **`skill` 工具执行**：提交 `skill` 工具任务时网关直接返回 `succeeded`，跳过 `sandbox_tool_calls` 与沙箱创建；结算阶段服务端通过内联 Filestore `ListFunc` / `LoadFunc` 回调调用 `toolskill.Execute` 按当前租约线程快照读取目标 `SKILL.md`，校验 `model-invocable` 与名称一致性后按 Filestore 原文渲染 `<skill_content>`（包含 `/root/.claude/skills/<dir>` 资源基路径提示，不套用 64 KiB 沙箱输出截断）并写入 `harness_tool_calls`。附属参考文件由模型按需调用 `Read`/`Bash` 在沙箱只读挂载中读取。

## 用户选择

Cloud Harness 的 Session 输入拒绝携带 `subscription_event` 的用户消息。

Agent 显式启用 `ask_user_question` 后，Harness 向根线程模型提供与 Brain（DSH）对齐的 `AskUserQuestion`（子线程禁用）。参数采用 `questions` 列表，每题必填唯一 `id` 与 `question`，可选 `header`、`options` 与 `multi_select`（支持多题、多选及无选项开放式问题）。API 继续发布 `agent.custom_tool_use` 和带 `requires_action` 的 `session.status_idle`，并将完整问题列表保存在 `UserChoice.Questions`（保留首题 `Prompt`/`Choices` 向后兼容）。客户端通过 `user.custom_tool_result` 返回 `{answers:[{id,selected,custom?}]}`（单选自由文本替代选择，多选自由文本补充选择；单题单选同时兼容纯文本选项）或 `is_error: true` 拒绝回答。API 同事务校验并恢复 Session 的 running 状态、保存回答，随后通过 JetStream 发布选择响应引用，恢复原回合。重复或错误引用的回答无法推进当前回合。

## 子 Agent 委派

Harness 读取 Code Session 已固定的 `subagents` 配置，遵守 CMA `multiagent_20261001` 的一层委派、25 个未归档子线程上限（`HarnessMaxSubagentThreads = 25`）、inline 开关与预定义 Agent 名单。为保持类 Infinity 的无状态分布式架构并将工具契约、参数校验与动态提示词从宿主解耦，Subagent 能力按纯标准库插件族拆分为四个包（`boundary_test.go` 守卫零非 stdlib 依赖与 `ext/subagent/*` 同级零互引，不引入无生产调用方的进程内 `spawninprocess` 执行器或内存激活表）：

- **`internal/cloudharness/ext/preset`**：轻量不可变 Preset 注册表（`Definition` / `Registry`），以透明 `Opaque` 负载承载冻结 `AgentSnapshot`，按 `(Order, ID)` 稳定排序并校验白名单。
- **`internal/cloudharness/ext/subagent`**：无状态能力接缝（`Provider` / `Controller` / `Registry` / `Capabilities` / `PresetSelection` / `CheckDepth` / `ValidatePrompt` / `ErrorCode`），以显式两阶段 `DispatchResult`（`DispatchImmediate` 对应即时工具结果，`DispatchParked` 对应挂起等待子线程回流）适配云端分布式调度。
- **`internal/cloudharness/ext/subagent/tooldelegation`**：注册 `subagent(description?, prompt, agent_preset?)` 工具（`ToolPoolControl`，预定义名单自动生成 `agent_preset` 枚举与说明；禁用 inline 时强制要求选择 `agent_preset`），并通过 `ToolDefinition.Guidance` 在 `systemprompt.OrderToolGuidance`（`tool:subagent`）动态注入 `## Delegating to subagents` 指导段落（从 L0 静态模板迁出，子线程或关闭委派时随工具不可见而自动退场；关闭委派时 L0 仍保留 `## Subagents disabled`）。
- **`internal/cloudharness/ext/subagent/toolcontrol`**：注册 `send_message(agent, message)`、`list_agents()`（返回 `{active, limit, agents: [{agent, name, status}]}`，标记 `IsConcurrencySafe`）与 `interrupt_agent(agent)`（`EnableInterrupt = true`）。`oma-harness-worker` 在 `buildToolStep` 中直接消费完整 `ToolDefinition`（含 `Guidance` 与池元信息），`internal/codesessions` 通过薄宿主适配器 `distributedSubagentBackend` 将其绑定到 `db.StartHarnessSubagent`、`db.ListSessionThreads` 与 `db.InterruptHarnessSubagent`（复用 `interruptHarnessChildTx` 与 `oma.harness.control.v1` 取消信号；空闲子线程中断为幂等 no-op，未知或已归档/终止线程返回错误）。

主线程可用 `subagent` 创建线程，用 `send_message(agent, message)` 继续同一会话的空闲子线程，用 `list_agents` 查看线程 ID、状态与容量，用 `interrupt_agent(agent)` 停止运行中的子线程。预定义子 Agent 使用自身模型、系统提示词和工具权限策略（指定 `agent_preset` 委派时不强制要求 `description`）。`inline` 子 Agent 继承父线程模型、工具、MCP 与 skills 并在省略 `description` 时使用默认名称。子 Agent 的执行限制包括禁止嵌套委派（一层深度上限）和用户问卷。

所有子线程统一创建独立上下文（不暴露 `fresh_context` 参数，不继承父线程历史，包括时间上下文节流在内各线程独立计时），父 Agent 通过 `prompt` 显式交代任务与授权限制。续聊始终使用原子线程的历史。线程父子关系和模型历史分别保存在 `session_threads` 和 `harness_thread_hierarchy` / `harness_conversation_history`。

父线程提交委派工具调用后，当前 Worker 在同一个 PG 事务里登记或恢复子线程、在父工具行记录 `subagent_thread_uuid`、向 `harness_turns` 写入独立子线程轮次（`turn_uuid = delegation_tool_uuid`）并写入公开委派消息；提交后立即唤醒派发循环将子轮次发布到 `oma.harness.turns.v1.<shard>.<session_uuid>.<child_thread_uuid>`（与父线程共享同一 `session_uuid` 分片）。若同批次还有其他未启动的委派或普通工具，父线程继续推进并可与已派发子线程并行执行；当批次内所有未完成工具均已委派为在途子线程时，父线程进入 `waiting_subagent`、撤销父租约，父 Worker 确认当前投递并释放容量。

子线程首次输入在直接投递和 JetStream 中均使用 v5 的 `load_from_db=true`。领取事务核对已登记的子 Turn、父 Turn 和委派工具，返回 `harness_turns.input_message` 中的原文。旧投递携带的文本不参与模型输入。压缩续跑和中断恢复使用同一来源。委派、回传和公开消息的关联规则见[会话历史设计](cloud-harness-session-history.md#多线程投递与子代理结果回传)。

每个子线程拥有独立的 `harness_thread_state`、租约、`worker_epoch`、工具配额（16 次）和压缩状态（3 次上限）。子线程结算时，同一事务删除子 Turn、核对父工具与子线程绑定、写入父工具结果和对应事件。步骤被拒绝时子线程保持 `end_turn`，公开 `agent.tool_result.is_error` 和模型侧失败标志均为真。

父批次尚未完成时不唤醒模型。若最后一项由子线程结算，处于 `waiting_subagent` 或 `waiting_tool` 的父线程通过 `subagent_result` 唤醒，仍在执行或待执行工具任务的父线程可原地推进。后续按批次决策进入模型推理或压缩。

```mermaid
sequenceDiagram
    participant P as 父线程 Worker
    participant D as PostgreSQL
    participant T as OMA_HARNESS_TURNS
    participant C as 子线程 Worker
    participant R as OMA_HARNESS_RESUMES
    P->>D: StartHarnessSubagent（写 child harness_turns，标记 subagent_thread_uuid）
    alt 批次内已无未启动工具
        D-->>P: 父线程转入 waiting_subagent 并撤销父租约
        P->>T: DoubleAck 释放容量
    else 批次内仍有其他工具/委派
        D-->>P: 父线程继续执行同批下一个工具
    end
    D->>T: 发布子线程 Turn（oma.harness.turns.v1.<session>.<child>）
    T->>C: 投递子 Turn 引用
    C->>D: 领取租约并读取已登记的委派正文
    C->>D: 结算子线程和父工具结果，检查批次是否完成
    C->>T: DoubleAck 子线程投递
    opt 批次完成且父线程正在等待
        D->>R: 通过唤醒循环发布 subagent_result
        R->>P: 领取父线程新租约，继续推理或压缩
    end
```

普通测试覆盖工具策略、预定义 Agent 选择、子线程路由与单线程清理。定向 PostgreSQL 回归覆盖旧租约拒绝、上下文隔离、子线程独立领取/沙箱工具挂起恢复、多子线程并行执行与 fan-in 唤醒、同批混合工具并发、报告回传、继续原线程、压缩保护、单子线程中断恢复父线程及主线程中断级联停止。

## 上下文压缩

Cloud Harness 默认启用自动上下文压缩，触发策略与摘要模板对齐 Crush：

- **触发阈值**：每次普通模型请求完成后，Worker 读取当前线程所用模型的 `context_window`（未配置时默认 1,000,000，与 DSH `llm-deepseek` 默认值一致），以网关返回的 `input_tokens + cache_read_input_tokens + cache_creation_input_tokens + output_tokens` 作为上下文占用（上游返回全零用量时回退到基于本次提示词与回复字符数的近似估算）。当 `context_window > 200,000` 时保留 `20,000` token 缓冲，否则保留 `20%`；剩余空间小于等于阈值时标记需要压缩。单回合（及单次子线程委派）自动压缩次数上限为 3 次，防止循环压缩。
- **纯文本结束触发**：本步没有待执行工具时，事务先提交公开 `agent.message` 与对话历史，暂不发布 `session.status_idle`，直接推进到 `task_kind = compaction`（`compact_continue = false`）。独立任务完成帧携带读取时的尾序号 `compacted_through_seq`，加锁后若线程尾序号变化则拒绝提交。成功时同事务向 `harness_conversation_history` 追加完整压缩事件组、推进 `harness_thread_hierarchy` 三水位并写入 `agent.thread_context_compacted`（携带 `pre_compaction_tokens` 且不暴露摘要正文），随后结算回合（根线程发布 `session.status_idle`，子线程使用压缩前保留的原始报告回报父线程）。
- **工具调用中途触发**：本步产生工具调用或用户选择时，事务先记录待压缩标记并正常执行完整工具批次。批次全部工具结算后，事务将全部工具结果写入 `harness_conversation_history` 以闭合工具调用，再推进到 `task_kind = compaction`（`compact_continue = true`）。压缩提交成功后推进到 `task_kind = compaction_continue`，Worker 以原始用户请求（或子线程委派任务）构造续跑提示在压缩后的新上下文中继续执行。
- **首次摘要请求**沿用当前线程的模型、`thinking` / `effort`、`system`、`tools` 与工具选择策略。主请求没有开启推理时，压缩也不会强制开启。优先从进程内 `threadPrefixes` LRU 读取前缀，跨 Worker 或重启后可使用持久化的 `RequestHeader`，独立任务缺少工具时可用 `buildToolStep` 重建。摘要请求不注入时间提醒。步内使用 `BuildSummarizationMessages`，独立任务使用 `templates/harness_summary.md.tpl`，均将禁止调用工具的摘要指令放在末尾。OpenAI `chat_completions` / `responses` 路由按 `provider + model + thread_id + system + tools` 派生 `prompt_cache_key`，没有线程 ID 时使用首条消息指纹。前缀一致有利于摘要复用旧历史。续跑时检查点已替换部分历史，应独立计算其缓存命中率。
- **摘要校验**仅接受完整的非空文本。返回 `max_tokens` 时，即使已有部分正文也按 `compaction_truncated` 结算。纯思考且没有正文、空白正文、工具调用结束原因或正文中夹带工具调用均按 `invalid_response` 结算。任何摘要请求返回的工具调用都不会执行。截断信号只能证明输出触顶，无法单凭该信号推断思考消耗量。
- **一次降级**仅在首轮收到上述无效结果且请求已结算时触发。保留模型、系统提示和待压缩内容，在请求副本中去掉工具声明与历史推理块，追加简短交接指令。Messages 发送 `thinking.type=disabled`，Chat Completions 和 Responses 使用推理强度 `none`。不支持关闭推理的模型在 `environment_runner.compaction_inherit_reasoning` 中填写完整的 `provider/model` ID，降级时仍继承主请求的推理设置。两次调用各自受原有输出上限约束，步内取模型上限和摘要预算的较小值，独立任务沿用模型上限。降级可能损失部分前缀缓存且额外计费，不自动扩大输出上限。取消、准入拒绝、结算失败和传输错误不触发此降级，传输重试由原有 LLM 策略管理。
- **结算和恢复**。请求携带 `X-OMA-Model-Purpose: compaction`，网关和 `worker/events` 抑制公开消息与思考预览，每次请求独立记录 `span.model_request_start/end` 和用量。步内在原租约内打开新的摘要请求。独立任务将 `compaction_summary_fallback` 标记随 `llm_retry` 写入同一回合、任务和步骤，重新领取租约后执行降级，避免重用原请求 ID。降级仍失败时不写入检查点，独立任务按终态错误结算，不再从首次策略重试。其他独立任务失败沿用原有重试上限。回归测试覆盖 `TestInStepSummaryFallback`、`TestRunCompactionStreamMarksCompactionAndSuppressesPreviews` 和隔离 PostgreSQL 的 `TestHarnessCompactionFallbackPostgres`。
- **设计参考**。SuperDuck Code 的 `src/services/compact/compact.ts` 说明了共享前缀时保持推理参数一致的原因。MiniMax Code 的 `packages/harness/src/compaction/execution/checkpoint-provider.ts` 在共享前缀误调工具时隔离重试。DeepSeek Harness 的 `packages/compaction/compaction-basic/src/summarizer.ts` 拒绝被输出上限截断的检查点。
- **自动压缩失败冷却**。按线程、模型请求配置、系统提示、工具和候选消息计算摘要指纹，排除运行时提醒与保留的尾部消息。生成失败或摘要未缩小后，同一候选区域 5 分钟内跳过自动压力压缩，继续使用原历史。Redis 只保存带过期时间的指纹标记，写入不可用时回退到进程内有界缓存。取消、手动压缩、真实上下文溢出恢复不受此冷却限制。单测覆盖跨 Worker 命中、候选变化、过期、截断拒绝与模型覆盖。
- **对齐 DeepSeek Harness 的独立压缩扩展包组（`internal/cloudharness/ext/compaction/...`，纯标准库，继续使用 OMA 现有 `cloudharness.Message` 与 PG 会话日志）**：
  - **共享契约包 `ext/compaction`**（对齐 `packages/compaction/compaction`）：提供 `ToolPairingCache` / `ToolPairingBalancedBefore` / `ToolPairingBalancedAfter` 工具配对边界守卫、`CheckpointMessage` / `FrameSummary`、以及 `HistoryPruner`、`SummaryErrorRecoverer`、`TokenMeter` 等跨插件接口契约（同时保留 `NewAutoCompactionExtension`）。
  - **独立插件 `ext/compaction/pruner`**（对齐 `compaction-tool-result-pruner`）：实现 `compaction.HistoryPruner`，按 Unicode 码点（rune）裁剪超阈值工具结果文本（默认阈值 `8192`、头 `4096`、尾 `1024`，固定标记 `Marker`），保留 `ToolResult.Media`（含已卸载标记）且单趟幂等收敛；优先于 LLM 摘要执行，剪枝即可降压时直接跳过摘要调用。
  - **独立插件 `ext/compaction/imageoffload`**（对齐 `compaction-image-offload`）：提供 `RequiredOffloadCount`（对齐 DSH 数量/字节量子步长）、`ProjectTextOnlyImages`（纯文本模型临时占位投影）、`NewEngine`（支持 `PreStepPriority` 步前应用已记录卸载标记、`HistoryProjector` 重放、`ReplaceRecorded` 从外部持久化状态回填、响应 `IMAGE_OFFLOAD_REQUIRED` 的 `ModelErrorMiddleware` 及实现 `compaction.SummaryErrorRecoverer` 的摘要区间恢复 `RecoverSummaryError`）与 `NewRecentLimitExtension`，按请求顺序从最旧的 `UserMessage` / `ToolResult` 图片标记 `Offloaded: true`（不改写原始持久化消息，排除 `AssistantMessage`），`ext/llm/fantasy` 在渲染请求时自动将已卸载图片投影为占位文本而不解码原始图片字节。
  - **独立插件 `ext/compaction/basic`**（对齐 `compaction-basic`，仅依赖 `ext/compaction` 共享契约，不直接 import `pruner` 或 `imageoffload`）：提供按 `provider/model` 覆盖的预算与保留策略（`ResolveConfig` / `ResolveTargetPolicy` / `ResolveCompactSpec`）、`PreStepMiddleware` 步前压力压缩（可配置 `PreStepPriority` 优先于时间/技能/MCP 注入执行，使压缩后自动重注最新上下文）、`ModelErrorMiddleware` 上下文溢出步内强制压缩与重试（溢出重试计数收敛于 `StepPipeline.ExecuteModel` 步内局部 `ExecutionState`，随单步结束自动销毁；拦截已流式输出的 `Streamed` 尝试，识别 Anthropic/OpenAI/DashScope 溢出文案，保留 durable prune 降级重试及取消优先语义）、`PostModelMiddleware` 兼容后置自动压缩、`OnCompacted` 持久化回调、`<compacted-summary>` 检查点包装与缩减校验及 `CompactNow`。
- **`oma-harness-worker` 默认压缩、图片规范化 S3 外置与卸载装配**：
  - **独立附件规范化与远程存储插件（`internal/cloudharness/ext/attachment` + `ext/attachment/remote`，对齐 `dsh-attachment` / `attachment-remote-store`）**：
    - `ext/attachment` 为纯 Go 标准库抽象层，定义 `Store` / `RemoteBackend` / `Limits` / `NormalizationPolicy` / `ImageRef` 契约，并实现确定性入库规范化 `NormalizeImage`：准入上限校验（默认单图 `50 MiB`、`64 MP`、`65,535 px`）、合规单帧 PNG/JPEG/WebP 零重编码直通、JPEG EXIF 方向旋转与元数据剥离、按总像素预算 `2048×2048` + 长边上限 `8192 px` 两步等比区域平均缩图、不透明图按 JPEG 质量阶梯 `[85, 75, 60]` 压缩、透明图保 PNG 透明通道并在超 `4 MiB` 时按 `max(1.1, sqrt(actual / (0.95 * maxBytes)))` 渐进缩边。
    - `ext/attachment/remote`（`attachment-remote-store`）组合准入校验、并发限流（默认 2 路）、`NormalizeImage`、`RemoteBackend` 远程读写、SHA-256 与媒体类型完整性校验以及 64 MiB 进程内字节 LRU 缓存（同时复用通用 `ByteCache` 服务 `file_id` 读取）。
    - OMA 宿主侧通过 `internal/brainattachments.NewRemoteStore` 将 `brain_image_attachments` + `storage.ObjectStore` 适配为 `attachment.RemoteBackend`（保留既有租户隔离、内容去重与随会话删除的自动对象 GC）。`sessions` 层与 Worker 输入归一化在提交用户 `base64` 图片、用户 `file_id` 引用图片及 Sandbox/MCP `ToolMedia` 进入 `harness_tool_calls` / `harness_conversation_history` 前统一经 `attachment-remote-store`（`brainattachments.NormalizeFileImage` / `SaveImage`）规范化并存入 S3，持久化行只留 `attachment_sha256`、`size_bytes`、`width`、`height` 并清空内联 `data`（同时保持 Files API 原始对象字节不变，供沙箱挂载与原样下载；无对象存储的测试环境自动降级为内联或元数据保留，读取端兼容存量数据）。
  - **扩展优先级、Usage 锚点持久化与按路由动态计量**：`Worker.defaultExtensions()` 默认挂载 `token-meter`（`PostModelPriority = 10` 早于 `compaction-basic`，内存侧按单步持有当前活跃线程锚点；每次普通模型成功提交时随 `HarnessModelFinal` / `RecordHarnessModelEvents` 原有提交事务原子落盘到 `harness_thread_state.token_anchor`，零额外写事务，步骤启动时经 `GetStepState` 回填，压缩提交同事务清空）、`compaction-image-offload`（`PreStepPriority = 5` 早于 `compaction-basic` 的 `10`，使步前压缩计量能看到已卸载标记、避免幽灵 token 虚高；`HistoryProjector` 与 `ModelErrorMiddleware` 优先级 `50`）、`compaction-tool-result-pruner-projection`（`PreStepPriority = 6` 早于 `compaction-basic` 的 `10`，`HistoryProjector` 优先级 `55`，内存侧按单步持有当前活跃线程已剪枝索引并在无记录时走零拷贝 O(1) 快路径，命中时仅按 `head_chars`/`tail_chars` 以 O(head+tail) UTF-8 偏移确定性重放剪枝，确保后续步骤与独立摘要任务均看到已剪枝上下文、避免假超阈值误剪新工具结果）与 `compaction-basic`（`PreStepPriority = 10`、`Priority = 200`、`PostModelAutoCompact = false`），并由同一个 `token-meter` 适配层驱动 `compaction-basic`（支持路由定价缩减校验与启发式 `ShadowedTokens` 分离）与 `pruner`（`8192 / 4096 / 1024`），单趟规范化计入当前步骤全部 `ToolStep` Schema，并按当次步骤 `modelConfig` 动态解析图片定价（纯文本模型按占位文本计价，视觉模型按 `ImageInput.TokensPerMegapixel` 估算未卸载图片，缺尺寸时回退 `1600`，已卸载图片仅计占位文本且不改写既有 Usage 锚点）。
  - **量子批量卸载、按不可变日志持久化与 S3 懒加载**：每次普通模型尝试与步内摘要请求发起前，若目标模型显式声明仅支持纯文本输入（`input_modalities` 不含 `image`），则仅做临时 `ProjectTextOnlyImages` 文本占位投影，不读 S3 亦不写入永久卸载记录；视觉模型则基于元数据 `size_bytes` 零 S3 I/O 校验模型 `image_input`（默认 `max_images = 20`、`max_request_image_bytes = 12 MiB`、数量量子 `min(10, max_images)`、字节量子 `4 MiB`）与代理请求体上限（`32 MiB - 128 KiB` 缓冲），超限时零上游 RTT 返回 `IMAGE_OFFLOAD_REQUIRED` 触发最旧图片批量卸载并原地重试（序列化后仍超体限时按单张卸载回退）。通过预算后，再调用 `resolveHistoryMedia` 仅对保留且未卸载的 `UserMessage` 与 `ToolResult.Media` 从进程内 64 MiB LRU 或 S3 懒加载图片字节。卸载决策按不可变条目序号 `{entry_seq, image_indexes}` 追加为 `image_offload` 日志条目并在 `FoldSurface` 中确定性合并，使 Worker 重启或 failover 时保持 KV Prompt Cache 前缀稳定，并在摘要推进 `compacted_through_seq` 后自动淘汰已压缩区间的旧卸载标记。
  - **步内摘要与公开事件原子提交**。Worker 将封装摘要、线程标识、幂等 `compaction_id`、覆盖序号 `compacted_through_seq` 及保留区裁剪目标作为内部 StepSummary 传给模型事件写入路径，在同一个 PG 事务内校验租约与 epoch、写入 `agent.thread_context_compacted`、追加 包含保留区裁剪事件对的完整压缩事件组、更新三水位并清理 `token_anchor`。任一检查或写入失败都回滚整笔事务。
  - **提交结果确认与通知边界**。步内摘要提交返回不确定错误且上下文有效时，按线程和压缩 ID 回读检查点，核对正文、覆盖序号及保留区剪枝。失租或状态冲突直接失败。只有确认成功才用新摘要继续推理或重试，随后按保留区更新本步的消息序号。实时推送、Webhook 入队及缓存处理在提交之后。直读和缓存恢复共用完整性检查，详见[会话历史设计](cloud-harness-session-history.md#上下文压缩与模型历史恢复)。
  - **步内工具裁剪与通知**。单独裁剪时，每条被裁剪的工具结果依次写入 `compaction/prune` 和 `tool/result`。提交后用确定性 ID `prune:<thread_id>:<seqs...>` 发布一次 `agent.thread_context_compacted`。同一步继续生成摘要时，保留区裁剪事件随摘要提交，只发布一次通知。摘要复用独立的 DirectExecutor 客户端，按 `min(requestedMaxTokens, model.max_output_tokens)` 限制输出。

```mermaid
flowchart TD
    M["普通模型请求完成"] --> C{"剩余上下文 <= 阈值?"}
    C -- 否 --> N["按既有路径结束或执行工具"]
    C -- 是 --> T{"是否包含工具调用?"}
    T -- 否 --> S1["提交历史与回复 -> compaction (continue=false)"]
    S1 --> D1["写摘要 + agent.thread_context_compacted -> 结束回合/回报父线程"]
    T -- 是 --> S2["标记待压缩 -> 执行完整工具批次"]
    S2 --> S3["闭合全部工具结果到历史 -> compaction (continue=true)"]
    S3 --> D2["写摘要 + agent.thread_context_compacted -> compaction_continue 续跑"]
```

## 输出上限截断（`max_tokens`）语义与回合级粘滞状态

对齐 DeepSeek Harness `dsh-agent-loop` 的 `FinishReasonLength` / `max_tokens` 语义，普通模型步骤在命中单次输出上限时正常保留已生成内容并干净收敛，不触发重试或失败错误：

- **流式协议与转换层（`internal/cloudharness` + `ext/llm/fantasy`）**：
  - `ModelCompleted.FinishReason` 显式透传 `FinishReasonStop` / `FinishReasonToolCalls` / `FinishReasonMaxTokens`（并同步传入 `TurnStoppingInput.FinishReason`）；普通模型请求开启 `allowMaxTokens=true`（压缩摘要请求仍保持关闭，防止摘要被截断后静默入库）。
  - 命中 `FinishReasonMaxTokens` 时，无论工具调用 JSON 是否完整，`ext/llm/fantasy` 与 `ComputeModelTransition` 均丢弃当步全部 `Calls`（永不派发半截或截断前的工具调用）：
    - 已产出正文文本（含 `thinking + text` 或 `text + 截断 tool_use`）：保留已流式文本并写入 `harness_conversation_history`，按终态收敛。
    - 仅产出 `thinking`（零正文）：保留 `agent.thinking` 与 `span.model_request_end` + `usage`，按终态收敛。
    - 仅产出 `tool_use`（零正文、零 thinking）：丢弃 `Calls`，不向 `harness_conversation_history` 追加空 `AssistantMessage`，仅落盘 `span.model_request_end` + `usage`，按终态收敛。
- **公开事件与内部 Turn Span 契约**：
  - 遵循 CMA 公开事件契约，公开 `session.status_idle` / `session.thread_status_idle` 仍使用 `stop_reason.type="end_turn"`，不向外部暴露非标准枚举；后续用户消息可基于已持久化历史正常续写。
  - 内部可观测性 Turn Span（`oma.session.turn`）的 `oma.session.turn.stop_reason` 记为 `"max_tokens"`（与 `oma-brain-dsh` 对齐）。
- **回合级粘滞（sticky `hit_max_tokens`）与子线程回报**：
  - 当模型步骤命中 `FinishReasonMaxTokens` 且同回合触发后置自动压缩（`PostModelAutoCompact`）时，`StartCompaction` 将 `hit_max_tokens` 以单调逻辑或（`COALESCE((execution->>'hit_max_tokens')::boolean, false) OR ...`）持久化在 `harness_thread_state.execution` JSONB 中（零数据库 Schema 迁移），并随 `HarnessTurnClaim.HitMaxTokens` 传递至后续压缩或模型步骤。
  - 压缩完成结算回合（`Worker.settle` -> `emitCompletedCompactionTurnSpan`）或后续模型步骤结束回合时，只要 `claim.HitMaxTokens` 为真或当步命中 `FinishReasonMaxTokens`，Turn Span 均保持 `oma.session.turn.stop_reason="max_tokens"`；开启新回合时 `CreateForInput` 重建 `execution` JSONB，自动重置 `hit_max_tokens`。
  - 子线程命中 `max_tokens`（含经后置压缩后结算）并回报父线程时，`session.thread_status_idle` 保持 CMA 兼容的 `stop_reason.type="end_turn"`，`agent.thread_message_received` / `agent.thread_message_sent` 保持子线程原始 `report` 文本，仅在父线程 `harness_tool_calls.result_text` / `agent.tool_result`（`is_error=false`）包装末尾附加 `[Subagent reached its max output token limit before finishing; send a follow-up message if needed.]` 提示父 Agent 视需要继续追问。

## 停止执行与带外控制通道（`oma.harness.control.v1`）

控制台的停止按钮通过 Session Events API 提交 `user.interrupt`。请求指定子线程的 `session_thread_id` 时，直接定位并停止该子线程的活跃或已排队委派轮次，释放其租约与 `harness_turns` 行，向父工具写入中断错误结果；若父线程处于 `waiting_subagent` 且该批次全部工具已结算，则通过 `subagent_result` 唤醒父线程继续。省略线程 ID 或指定主线程时，先级联停止该会话下所有活跃及排队子线程，再停止主线程当前回合（并闭合包含已委派子线程在内的批次工具历史）；如果主线程没有活跃回合，则取消第一条待领取的用户输入。待答问卷随回合中断清除，且支持单请求批次 `[user.interrupt, user.message]`（无论会话处于 `running` 或 `requires_action`）在一次事务内完成中断并立即转向新回合。

中断按整批工具处理。当前工具仍保留按调用标识取消的路径，其他已受理的沙箱调用通过 `sandbox_call_uuid` 在同一事务内逐个锁定，并核对租户和工具 UUID。尚未启动的调用直接取消，已启动的请求停止，已完成的结果保持原样。写入中断历史时，`FinishTool` 保留已取消工具的 `dispatch_state = cancelled`。参见[审批与执行回归](cloud-harness-trace-conformance.md#p3-审批与工具执行)。

中断事务撤销对应线程租约，结算已打开的模型请求和待处理的工具调用，并沿用 `user.interrupt` 的 `processed_at` 写入空闲事件（同批 `[user.interrupt, user.message]` 随后派生的 `session.status_running` 保证 `processed_at` 单调不减，避免 List Events 与 SSE 乱序）。若主线程在中断当前或队首回合后仍有下一条待处理的排队根回合且会话未终止、未触及预算上限，同一事务在 `session.status_idle` 之后立即为该排队回合原子写入 `session.status_running` 与 `session.thread_status_running`，确保排队回合续跑期间 `GET /sessions` 保持 `running` 且完成后正常发出 `session.status_idle`。被中断的会话和线程在公开事件中使用 `stop_reason.type=end_turn`；每个未完成的工具调用（不含隐藏的 `skill`）与被中断的子线程委派均按 CMA 契约产出公开 `agent.tool_result`（`is_error=true`，内容为 `"Tool execution was interrupted before completion. Please retry."`），且被中断的子线程仅发出自身 `session.thread_status_idle(end_turn)`，不再向主线程发送 `agent.thread_message_sent`/`agent.thread_message_received` 汇报。被停止的回合在 Harness 内部记为 `interrupted`。排队的沙箱调用直接取消，运行中的调用由现有沙箱取消协议停止。单子线程被中断后，若子线程处于运行态，API 立即触发唤醒循环向 `OMA_HARNESS_RESUMES` 发布 `subagent_result`，由任意 Worker 恢复父线程；若子线程处于 `requires_action`（`waiting_choice`），定向中断仅取消待确认工具并将子线程置为 `idle/end_turn`，不自动触发父线程新模型采样（当父线程无其它在途兄弟任务时同步收敛为 `idle/end_turn`）；重复停止已经空闲的子线程不会推进父任务。已停止的子线程可以通过 `send_message` 接受新任务。

为避免活跃 Worker 在模型流式输出、上下文压缩或工具等待期间必须等到下一次 5 秒心跳续租才发现中断，OMA 在同一全局 NATS 连接上提供 **Core NATS 带外控制通道**（`version = 1`，不落 JetStream Stream；PostgreSQL 状态与 5 秒租约续租仍为最终真相源与兜底）：

- **发布方单消息前缀路由**：
  - 单线程取消（子线程 `user.interrupt`、归档子线程 `thread_archived`）：发布 1 条消息到 `oma.harness.control.v1.<session_uuid>.<thread_uuid>`，携带 `thread_uuid`（与可选 `turn_uuid`）。
  - 会话级取消（主线程 `user.interrupt`、会话终止/删除 `session_terminated`、预算触顶 `budget_reached`）：发布 1 条消息到 `oma.harness.control.v1.<session_uuid>.all`（`thread_uuid` 为空）。其中主线程 `user.interrupt` 携带被中断主回合的 `root_turn_uuid`，会话终止/预算触顶的 `root_turn_uuid` 为空表示无条件取消该会话下全部活跃 Worker。
  - 消息载荷支持 `action = "cancel"`（当前生效）与 `action = "replay"`（协议预留）。
- **进程级常驻通配订阅、先注册后领取（Register-before-Claim）与 `root_turn_uuid` 精准过滤**：
  - Worker 在 `Bind` 启动期（以及惰性首次监听时）建立全进程唯一的常驻通配订阅 `oma.harness.control.v1.>` 并完成首次 `Flush`（仅发布控制信号的 API Server `Provision` 端不建该订阅）。NATS 回调先按 `msg.Subject` 前缀零分配截取 `session_uuid` 查询进程内路由表，非本节点活跃会话直接丢弃、不做 JSON 反序列化。
  - Worker 处理投递时，在调用 `ClaimHarnessTurn` 之前先将本地 `watcher` 注册到 `session_uuid` 路由表以缓存领取窗口内先到的控制消息；稳态下通过校验连接 `CONNECTED` 状态与 `Stats().Reconnects` 重连代次直接放行（零每轮 `SUB/UNSUB` 与零网络 RTT），仅当 NATS 发生过断线重连、重连代次递增时才加锁执行一次 `FlushWithContext` 重新对齐订阅同步屏障，结束后从路由表注销清理。
  - `ClaimHarnessTurn` 返回后，Worker 将自身 `(session_uuid, thread_uuid, turn_uuid, root_turn_uuid)` 绑定到 `watcher`（根线程 `root_turn_uuid = turn_uuid`，子线程 `root_turn_uuid = parent_turn_uuid`）。若缓存或后续消息命中（单线程比对 `thread_uuid` 与 `turn_uuid`；`.all` 广播比对 `root_turn_uuid == "" || root_turn_uuid == myRootTurnUUID`），立即取消 `runCtx`，毫秒级中止上游模型 HTTP 流、跳过错误结束帧并快速进入 `settle` 确认投递。
  - 利用 `root_turn_uuid` 精准隔离：主线程中断仅发 1 条 `.all` 消息即可同时命中主线程与该回合派生的全部并行子线程，且绝不会误杀同一 `[user.interrupt, user.message]` 批次刚启动的新回合 `T2`。
- **流式中断结构化前缀捕获与原子持久化**：
  - 当运行中的 `cloud_harness` 会话收到 `user.interrupt` 时，API Server 在进入 PG 中断事务前，先经同一控制主题通过 Core NATS Request-Reply（`Queue.RequestCancel`，750ms 有界超时、无响应或超时静默降级为空）通知目标线程的活跃 Worker 停止流式输出并回传已交付的结构化前缀（`HarnessInterruptedPreview{TurnUUID, ThreadUUID, WorkerEpoch, Text, Blocks}`，按流式顺序保留已闭合与未闭合的非空白 `reasoning` / `text` 块，剔除所有 `tool_call`；保留 `Text` 兼容旧版载荷）。
  - Worker 侧 `workerModelStream` 通过互斥锁将“向 SSE 推送 `event_delta` / 累积 `reasoning` 增量（不向 SSE 泄漏私密 thinking 正文）”与“取消时设置 `stopped=true` 并快照结构化块”严格串行化，文本按首个非空增量排序，每块记录预览成功发布的字节数。发布失败后的文本仍用于正常完成，中断只截取此前发布成功的部分，冻结后拒绝迟到 delta。该水位不代表客户端已接收。
  - PG 中断事务先确认请求已开始且未结束，按 `(turn_uuid, thread_uuid, worker_epoch)` 完整匹配快照归属后，在 `span.model_request_end(cancelled)` 之前原子写入复用稳定预览事件 ID 的公开 `agent.thinking`（不含私密正文、去重已落盘块）与按块保序的 `agent.message`，并将本轮用户输入与标记 `interrupted=true` 的结构化 `AssistantMessage` 一并写入 `harness_conversation_history`；后续模型回放时对 `interrupted=true` 且无上游签名/加密凭据的 `reasoning` 块自动过滤，确保刷新页面与多轮续聊均安全一致；未产出非空白块时仍不写入空事件。前缀无效或只能取得外置输入引用时两侧均不追加前缀，读取或写入失败回滚，详见[会话历史写入方案](cloud-harness-session-history.md)。
- **中断工具结果的模型侧双态语义（不改公开 CMA 契约）**：公开 `agent.tool_result` 继续保持 CMA 契约文案（`"Tool execution was interrupted before completion. Please retry."`），而写入 `harness_conversation_history` 的模型侧工具结果按 `harness_tool_calls` 中断前的派发状态区分：未派发/待审批/等待沙箱创建记为 `TOOL_NOT_STARTED`（可安全重试），已派发（`dispatch_state = 'dispatched'` 或已记录 `dispatched_at`/`sandbox_call_uuid`/`subagent_thread_uuid`）记为 `TOOL_OUTCOME_UNKNOWN`（提醒模型仅重试只读/幂等操作，有副作用须先检查状态或询问用户）。

```mermaid
sequenceDiagram
    participant Client
    participant API as OMA API Server
    participant PG as PostgreSQL
    participant NATS as Core NATS (control.v1)
    participant WRoot as Worker (Root T1)
    participant WChild as Worker (Child C1, parent=T1)

    Note over WRoot,WChild: 启动期已常驻订阅 oma.harness.control.v1.>；ClaimHarnessTurn 前先注册本地路由 watcher
    Client->>API: POST /events [user.interrupt, user.message(T2)]
    API->>PG: 事务内中断 T1 + C1、撤销租约、入队 T2
    API->>NATS: Publish oma.harness.control.v1.<session>.all (action=cancel, root_turn_uuid=T1)
    par 毫秒级广播并按 root_turn_uuid 过滤
        NATS-->>WRoot: 匹配 root_turn_uuid=T1 -> cancel(runCtx) -> 中止模型流 -> DoubleAck
        NATS-->>WChild: 匹配 parent_turn_uuid=T1 -> cancel(runCtx) -> 中止模型流 -> DoubleAck
    end
    API->>API: 派发 T2 到 OMA_HARNESS_TURNS (root_turn_uuid=T2，不受 T1 控制消息影响)
```

```json
{"events":[{"type":"user.interrupt","session_thread_id":"sthr_..."}]}
```

## 排队输入与公开历史

CMA 允许在创建会话时提交 `initial_events`，也允许在普通 `running` 状态下继续提交 `user.message`。服务端按接收顺序处理输入，排队期间 `processed_at` 为 `null`。List Events 按 `processed_at` 排序，默认升序。[Events and streaming](https://platform.claude.com/docs/en/managed-agents/events-and-streaming) · [List Events](https://platform.claude.com/docs/en/api/beta/sessions/events/list)

OMA 在接收事务中原子写入 `session_events` 和 `harness_turns`（带 `Idempotency-Key` 时在同一事务中将 `session_input_requests.handoff_completed` 置为 `true`），并在同一事务内直接判定当前会话是否存在活跃 `code_sessions` 以及可立即派发的队首 `DispatchableHarnessTurns`，避免事务外重复执行 `GetSession`、`GetCodeSessionBySessionExternalID` 与 `FindDispatchableHarnessTurn`。所有 `harness_turns` 入队入口（含 `session_events`、`CreateSessionWithEvents`、`deployments` 与子线程委派/回复）统一经过单会话排队上限检查（`HarnessMaxQueuedTurnsPerSession = 64`，利用 `harness_turns_queue_idx` 做有界索引计数且不额外加会话锁），达到上限时直接返回 `db.ErrHarnessTurnQueueFull`（公开 API 映射为 `429 rate_limit_error`，子线程工具返回容量不足错误），防止失控会话无限堆积。事务提交并向 `sessionfanout` 广播接收事件后，`POST /v1/sessions/{id}/events` 立即启动按 `session_uuid` 追踪的后台投递协程异步执行 JetStream `SendToInputQueue` 与 `MarkHarnessTurnPublished`，HTTP 主路径无需阻塞等待 3 节点 JetStream 磁盘 Raft 共识与二次 `published_at` 更新即可直接返回 `200 OK`；若进程在后台投递完成前崩溃，`RunHarnessTurnMaintenance` 每秒扫描 `harness_turns`（`published_at IS NULL`）与 `harness_thread_state` 待唤醒输入进行幂等补发，同时在独立后台协程中每秒运行纯 PostgreSQL 过期租约 Sweeper（`RecoverExpiredHarnessTurns`），并在回收到过期回合时唤醒维护循环的全局队列补发路径（`allowDirect=false`），确保 JetStream 多数派丢失或发布阻塞不会拖慢过期租约回收。

为避免多副本部署时 1 秒 Outbox 轮询与 5 秒 Token 漏账恢复随副本数线性放大，`internal/harnesslease.LeaderElector` 通过单 RTT 原子 Lua 脚本（`GET` 检查为空或属于当前 `ownerID` 时同一步 `SET ... PX` 抢锁或续租）按职责角色维护 Redis 租约（键前缀 `oma:harness:leader:`）：`oma-server` 与 `oma-tool-worker` 的定时 tick 分别竞选 `turn_outbox`、`resume_outbox`、`tool_execute_outbox` 与 `tool_maintenance`（TTL `3s`，其中 `resume_outbox` 与 `tool_execute_outbox` 在两类进程间共享同一角色键以消除跨进程重叠扫描），`oma-harness-worker` 的 `recoverTokenUsage` 竞选 `token_recovery`（TTL `15s`）。事件驱动的快路径唤醒（`sweeperWake`、`resumeWake`、`turnWake`、`toolExecuteWake`）不受 Leader 门禁限制以维持低延迟；优雅停机时通过 owner 校验 Lua 脚本主动释放租约，未配置 Redis 或 Redis 异常时记录告警并自动降级为本地全员幂等轮询。

会话删除/终止（`PurgeHarnessSession`）在清理 JetStream 主题前先取消并排空该会话在途异步投递，子线程归档（`PurgeHarnessThread`）则先等待在途根回合发布完成再精确清理子线程主题，确保零僵尸消息残留。以创建会话时的 `initial_events` 或 A 执行 Bash 时收到 B 为例：

| 查询时点 | 实时 SSE | Session 和 Thread 的 List Events |
| --- | --- | --- |
| B 已接受，仍在排队 | B 的接收回执带原事件 ID 和 `processed_at: null`。 | 立即可见且带 `processed_at: null`；升序排在所有已确认事件之后（按写入 `id` 升序），降序排在所有已确认事件之前（按写入 `id` 降序）。 |
| A 的工具和回复已完成，B 开始处理 | 服务端用同一事件 ID 发布 B 的确认。 | 原 B 记录取得处理时间，排在处理时间更早的 A 工具结果和回复之后。 |

历史按 `(processed_at ASC NULLS LAST, id ASC)` 分页，降序按 `(processed_at DESC NULLS FIRST, id DESC)` 分页，同时间以写入顺序打破平局；现有 B-tree 索引 `session_events_processed_order_idx` 直接满足两种方向。带游标翻页时先通过 `FindCursor` 解析锚点的 `(id, processed_at)`，再按已确认段（`processed_at IS NOT NULL`）与排队段（`processed_at IS NULL`）分段做索引定位（降序跨段时按 `id` 去重，避免并发确认导致重复行）。`created_at[gt|gte|lt|lte]` 时间范围筛选仍只比较非空 `processed_at`。

实时 SSE 和输入投递仍可按 ID 查到待处理记录。对照实时 SSE 和最终历史时，按事件 ID 合并接收与确认版本，在确认出现的位置比较已处理事件。

## SSE 预览

Worker 按流内顺序提交思考块和模型完成。模型完成批次中的正文、工具调用和结束事件，其公开处理时间取网关结束时间与该请求最后一个已发布思考块的处理时间中较晚者；并发工具结算在持有会话锁的同一事务内将 `processed_at` 钳位到不早于该会话已写入的最大处理时间，避免不同副本时钟偏移导致处理时间倒挂。每个线程通过 `session_threads.public_event_seq` 在写入或 `MarkInputProcessed` 的同一语句内原子分配稠密递增的 `session_events.thread_seq`（仅针对已处理的公开历史事件）。Harness 实时 SSE 订阅按 `thread_seq` 检测多副本 NATS 乱序：连续序号直接投递（零额外 DB 查询），迟到重复序号内存丢弃，仅在出现序号跳号时通过 `session_events_write_order_idx`（`(workspace_uuid, session_external_id, id) WHERE deleted_at IS NULL AND processed_at IS NOT NULL`）按写入顺序补拉并透传锚点 `id` 跳过重复 `FindCursor` 查询。待处理 ID 仍可作为重连锚点；实时 SSE 继续发送排队回执。

Session 和主 Thread 的 SSE 连接可以通过 `event_deltas[]=agent.message` 请求文本预览。有文本输出时，事件顺序为 `span.model_request_start`、`event_start`、按内容块索引发送的 `event_delta`、最终 `agent.message`、`span.model_request_end`。文本预览和最终回复共用同一事件 ID，ID 由模型请求派生。新增的块索引按正文首次出现的顺序分配，最终回复沿用这些索引。请求 `event_deltas[]=agent.thinking` 时，Worker 的 `OnReasoningStart` 触发 `event_start`，`OnReasoningEnd` 触发同 ID 的 `agent.thinking` 状态。模型请求成功结束时会补发尚未提交的 thinking 状态。

Cloud Harness 的模型流不再经过 `oma-server` 的 `/v1/messages` 或 `/v1/code/sessions/{code_session_id}/worker/events` HTTP 回环：Worker 在进程内由 `DirectExecutor` 发起上游请求前直接调用 `BeginHarnessModelTurn` 提交 `span.model_request_start`（直接复用已领取的 `CodeSession` / `Subagent` 快照与进程内主线程 ID 缓存），在读取上游流时直接通过 `ApplyHarnessModelFrame` 与 `sessionfanout` Core NATS 推送预览，并在流结束时将 `DirectExecutor` 内存观测到的结束时间、用量和错误事实与最终输出一起通过 `EndModelRequest` 落库（成功帧携带 `next`）。回合因超时等未完成退出时，进程内 `AbortHarnessModelStream` 按当前租约结算失败尝试；已被 `user.interrupt` 撤销租约时幂等忽略 `ErrWorkerEpochMismatch`。

每个 SSE 连接只展示自己收到过开始事件的模型请求。发布失败时停止发送该回复的后续文本片段，接收端发现内部序号缺口也只保留已收到的连续前缀。失败的模型请求通过 `span.model_request_end.event_ids` 关闭对应预览。公开历史只保存最终事件，重新连接后可补拉历史。

本地在 `.run/config.yaml` 启用 Harness 后，从 Herdr 控制分屏执行 `just restart`。后端就绪后，`oma-harness-1`、`oma-harness-2`、`oma-harness-3` 三个分屏同时启动常驻 Worker，`harness-status` 显示每个 Worker 进行中的 agent loop 数量及总活跃投递数。后端已经就绪时，也可以单独执行 `just restart-harness` 在前台启动同一个启动器。

`internal/harnessworker` 的普通单测通过嵌入式 JetStream 验证单进程能在任何一条投递完成前启动八条投递，以及空闲时仅保留一个拉取请求。重启脚本回归覆盖同一 PID 下的并发计数和交错阶段。

在配置了 PostgreSQL、NATS、Redis 和模型供应商的独立测试环境中启动 OMA，然后构建并运行 Worker。

```sh
go build -o /tmp/oma-harness-worker ./cmd/oma-harness-worker
CONFIG_FILE=/absolute/path/config.yaml /tmp/oma-harness-worker
```

定向真实验证使用隔离 JetStream 和空的测试 Workspace，并从本机供应商文件选择一个 Messages 模型。测试先消费激活期首轮输入并验证 Session 和主 Thread 预览与最终回复对齐，随后在空闲可派发队首上制造一次发布失败（503）并用原幂等键重试成功，再在队首未消费时提交后续输入验证非队首直接落库排队、不提前发布且无法抢先领取。第二轮验证网关故障后的重投和会话恢复，结算后自动派发并完成第三轮排队输入。最后重放已结算投递，并核对 Session 和 Thread 的历史事件。

```sh
CONFIG_FILE=/absolute/path/config.yaml \
LIVE_WORKER_API_URL=http://127.0.0.1:18080 \
LIVE_HARNESS_WORKER=/tmp/oma-harness-worker \
LIVE_HARNESS_PROVIDERS=/absolute/path/model-providers.yaml \
go test -tags=integration ./tests/liveworker -run '^TestCloudHarnessText$' -count=1 -v
```

## Span-First 可观测性与 Trace 锚点

Cloud Harness 不采用 DSH Session v4 原生事件账本，而是由控制面与 `oma-harness-worker` 在各执行阶段结束时直接上报闭合的 OpenTelemetry GenAI Span：

- **Trace Anchor 传播（零数据库 Schema 迁移）**：
  - 根回合入队时提取可选 W3C `traceparent`/`tracestate` 存入 `harness_turns.input_message`（`trace_parent`、`trace_state`），领取时派生成 `HarnessTraceAnchor` 并持久化到 `harness_thread_state.execution` JSONB（`trace_id`、`turn_span_id`、`parent_span_id`、`trace_state`、`trace_sampled`、`turn_started_at`、`segment_started_at`）。
  - 选择题/审批暂停时将 `turn_segment_kind="pause"` 的回合 Span 闭合；恢复继续时在同一 `trace_id` 下轮转新的 `turn_span_id` 与 `segment_started_at`，保持单段 Trace 连续性。
  - 派生子 Agent 线程时将父工具 `delegationToolUUID` 通过 `tracecontext.SpanIDFromUUID` 映射为子回合的 `parent_span_id`。
  - MCP 工具采用确定性 `SpanIDFromUUID(tool.UUID)` 生成 Span ID；活跃回合被中断（`user.interrupt`、归档、中止、预算上限）时，由 `Service.PublishHarnessControl` 为所有被中断回合补发 `oma.session.turn`（`stop_reason="interrupted"`、`status=UNSET`）。
- **双路输出（`internal/agentspans.Sink`）**：
  - 所有 closed span（`oma.session.turn`、`oma.model_request`、`oma.tool_use <tool>`、`oma.mcp_tool_use <tool>`、`oma.compaction`）经异步有界队列（容量 4096、批大小 128、周期 250ms）以 OTLP HTTP/Protobuf 写入 OpenObserve Traces 流 `observability.openobserve.spans_stream`（默认 `oma_agent_spans`），并固定写入类型化零默认值以保证首次查询列存在；在 `content_capture_enabled=true` 时同步记录完整拼装的 `Prompt.System`（`oma.system.instructions` 与 `gen_ai.system_instructions`）、可用工具目录 `oma.request.tools` 以及当步新注入的上下文/RuntimeReminder（`oma.context.messages`）。
  - `oma.model_request` Span 额外导出 KV Cache 诊断属性：`oma.model_request.purpose`（`main`、`compaction`、`in_step_compaction`）、`oma.prompt_cache.bucket`（`cold`、`warm`、`post_compaction`）、`oma.prompt_cache.total_input_tokens` 与 `oma.prompt_cache.hit_ratio`（无输入 Token 时为 `-1`）。独立压缩与步内压缩的模型请求以 `ExportCustomer=false` 上报内部 `oma.model_request` Span，不对外导出至客户 OTLP。
  - 带 `ExportCustomer=true` 且采样的 Span 同时通过共享 `telemetryexport.Exporter`（JetStream `OMA_TELEMETRY_EXPORT`）投递至客户配置的 OTLP 目标；策略拒绝工具、`AskUserQuestion` 与内置 delegation 工具仅写内部诊断 Span，不对外导出。

## 不可变私有 Transcript 日志与三水位缓存对账（迁移 00222）

迁移 `00222_harness_immutable_transcript_log.sql` 将 Cloud Harness 私有模型历史收敛为单一、严格 Append-Only 的线程日志（升级门禁拒绝非空旧版表升级，降级门禁拒绝含非 `message` 条目的日志回退），移除了 `harness_compaction_summaries` 表、`harness_thread_state.{image_offloads, tool_prunes}` 可变 JSONB 列以及 `harness_thread_hierarchy.history_epoch` 与旧触发器：

- **统一不可变日志（`harness_conversation_history`）**：列名正名为 `entry_seq`、`entry_id`、`entry_kind`、`entry_data`，迁移 `00232` 后承载五类模型消息、回合作废、图片卸载和压缩事件组。数据库层通过 `BEFORE UPDATE` 与 `BEFORE DELETE` 触发器强制 Append-Only（仅整会话删除事务经 `SET LOCAL oma.allow_history_session_delete = 'on'` 放行）。中断且未提交 `AssistantMessage` 的回合改为追加 `turn_discarded` 条目，可见消息查询（`HasVisibleMessageID`/`FindVisibleMessageByID`/`ListTurnMessages`）自动过滤已作废回合，且写路径拒绝复用已占用或已作废的 `entry_id`。
- **三水位分离与单表点查（`harness_thread_hierarchy`）**：维护满足 `0 <= compacted_through_seq <= checkpoint_seq <= tail_seq` 的三水位与 `latest_message_at`（统一由 PG `NOW()` 与已落库 `created_at` 维护，控制条目不污染时间上下文）。部分压缩（保留最近尾部消息）通过分离 `compacted_through_seq` 与 `checkpoint_seq` 避免丢失保留区间 `(compacted_through_seq, checkpoint_seq)`，且折叠后的工作集摘要项对应 `compacted_through_seq` 而非 `checkpoint_seq`，防止连续压缩扩大覆盖范围；`FindWatermark` 收敛为单表主键点查，`LoadLatestCompactionSummaryUpTo` 走 `harness_history_checkpoint_idx` 索引点查，不再执行 `LATERAL JOIN` 或现场计算摘要 SHA-256。
- **纯函数折叠（`cloudharness.FoldSurface`）**：两阶段线性扫描 `(compacted_through_seq, tail_seq]`，先聚合 `turn_discarded`、`image_offload`（索引并集幂等合并）与 `compaction/prune` 和对应的 `tool/result`（直接使用持久化的替换结果），再一次性生成不可变工作集。属性测试守卫 `Fold(All) == Fold(After(compacted_through_seq)) == IncrementalFold(Prev, Delta)`，且 PG 对 `LoadHistoryUpTo`（测试辅助入口）执行先截断前缀再折叠的语义。
- **原子 `CommitCompaction` 与 L2 JSONL v7 缓存**：步骤内/独立 Compaction 在同一 PG 事务内完成租约校验、按 `compaction_id` 校验并幂等写入 包含保留区裁剪事件对的完整压缩事件组、更新三水位、清空 `token_anchor` 并写入公开 `agent.thread_context_compacted` 事件。`ext/persistence/jsonl` 升级至 `SchemaVersion = 7`（自动拒绝并重建旧版 L2 文件），`ext/persistence/tiered` 按四分支（`exact_hit` 直接复用 L1 已折叠 `Surface` / `delta_sync` / `compaction_sync` / `invalid_or_stale` 权威水位复核与连续性校验，缺失返回 `ErrIncompleteHistory`）对账。

## 线程状态四表生命周期拆分（迁移 00229）

[迁移 00229](../../../internal/db/migrations/00229_harness_thread_state_split.sql) 在 `00228` 列化执行态的基础上，将三个独立生命周期彻底拆出 `harness_thread_state`，使热表 `harness_thread_state` 仅保留主键 `(session_uuid, thread_uuid)`、零二级索引，实现全回合生命周期（包括 `Claim`、`ReleaseTurn`、`Finish`、`StartModel`、`SaveLLMRetry`、`MarkCompactAfterTools`、`UpdateTurnTraceSegment`）100% HOT 更新：

```mermaid
flowchart LR
    HTS["harness_thread_state\nPK (session_uuid, thread_uuid)\n无二级索引 / fillfactor=70\n活跃回合热执行态"]
    HTC["harness_thread_context\nPK (session_uuid, thread_uuid)\n无二级索引 / fillfactor=80\n冷上下文: version, metadata, choices, token_anchor"]
    HTL["harness_thread_leases\nPK (session_uuid, thread_uuid)\n瞬态表 / fillfactor=60\n仅活跃租约: token_hash, expires_at, worker_id, claimed_at"]
    HTW["harness_thread_wakes\nPK (session_uuid, thread_uuid)\n瞬态表 / fillfactor=70\n仅待唤醒: id, input_uuid, input_kind, next_dispatch_at, fallback_at"]
    HTS -->|"1. 锁顺序: 先锁状态表"| HTL
    HTS -->|"1. 锁顺序: 先锁状态表"| HTW
    HTC -.->|"独立冷读写 (HarnessStateMapper)"| HTS
```

- **`harness_thread_context`**：承载低频冷上下文（`version`、`metadata jsonb`、`pending_user_choices jsonb`、`token_anchor jsonb`），零二级索引，由 `HarnessStateMapper` 独立维护。
- **`harness_thread_leases`**：仅存在活跃运行租约行（领取时 `UPSERT`，释放/暂停/恢复/中断/完成时 `DELETE`），独占 `harness_thread_leases_token_idx`（`token_hash` 唯一索引）、`idx_harness_thread_leases_expires`（PG 租约过期扫表）与 `idx_harness_thread_leases_redis_claimed`（Redis 租约滞留扫表）。
- **`harness_thread_wakes`**：仅存在待发布唤醒行（调度时 `UPSERT` 且 `ON CONFLICT ... DO UPDATE SET id = DEFAULT` 推进游标避免 `HarnessDispatchScan` 漏扫，发布确认或 `Claim` 后 `DELETE`），独占 `idx_harness_thread_wakes_id` 与 `idx_harness_thread_wakes_ready`（`(fallback_at, next_dispatch_at, id)`）。
- **并发与锁顺序不变式**：多表 CTE 写入统一先更新 `harness_thread_state` 再操作 `harness_thread_leases` / `harness_thread_wakes`；`LockModelLease`、`LockModelRetry` 与 `HarnessLLMMapper.LockRecovery` 通过 `FOR UPDATE OF hts, l`（`h, l`）在严格 `state -> lease` 顺序下与只更新 `harness_thread_leases` 的 `RenewTurn` 串行化，防止过期回收或用量结算抢占正在续租的租约。
- **回滚与存量迁移**：`-- +goose Up` 将 `execution_input_uuid IS NULL` 的纯上下文行迁至 `harness_thread_context` 并从 `harness_thread_state` 清理；`-- +goose Down` 完整恢复全部列、约束、4 个二级索引与纯上下文行并删除 3 张新表。

## 长耗时工具超时诊断

- **沙箱 `cancelled(deadline)` 保留部分输出与超时指引**：`harnessSandboxResultWithSpill` 区分 `CancelReason == "deadline"` 与用户中断。用户/空原因中断保持 `"Tool call interrupted."`；deadline 取消复用统一的 `projectSandboxToolOutput` 提取已产出的部分输出与恢复的 `stderr`（并抑制重复的 `[Exit code: 124]` 与第二条超时提示），对 `Body` 执行 64 KiB 截断/落盘后依次追加执行错误尾注与 `[Tool call timed out after <elapsed> (limit <limit>s)...]`（`bash` 额外提示增大 `timeout` 至 600s 或传 `on_timeout="background"`），防止超时诊断尾注被截断；非 `deadline` 路径下 `structuredContent.timed_out == true` 时同样在尾注中补充超时提示。
- **正常慢工具 `>= 30s` 耗时尾注**：沙箱工具（`succeeded` / `failed`）与外部 MCP 工具（`succeeded` / `failed`）在执行 64 KiB 截断/落盘及追加受保护诊断尾注之后，仅当耗时 `>= 30s` 且正文不含已有耗时/超时标记时在末行追加 `[wall_time: <duration>]`；沙箱直接复用已解析的 `structuredContent.duration_ms`，缺失或非正数时回退 `CreatedAt -> FinishedAt/UpdatedAt`。`< 30s` 的常规命令保持原始输出不变；`ext/repeatguard` 在判重前剥离末尾 `[wall_time: ...]` 行，避免耗时波动绕过重复调用检测。

### 原生 Bash 输出与同批工具的文本预算

环境的 `config.environment` 可传 `OMA_BASH_INLINE_BYTES` 和 `OMA_BASH_PREVIEW_BYTES` 给 Manager，默认各为 30000。前者决定是否截断，后者限制首尾正文，截断标记和诊断另计。服务端从 structuredContent 读取生效值和各流的原始字节数，按 `harness bash output` 事件记录调用、大小、耗时和预算。旧 Manager 缺少字段时保留原预览。执行成功和失败都以 Manager 提供的合并预览为准，stdout/stderr 快照只用于兼容、诊断和原始流检索。

合并日志包含退出状态行，不能当作原始 JSON 解析。完整单流文件仅在 Manager 显式返回路径时可用。沙箱本地路径随沙箱回收失效。Bash 输出持久化始终开启（不再依赖 `OMA_BASH_PERSIST_OUTPUT` 环境变量）：已结束且发生截断的命令在捕获正常且不超过 1 MiB 时通过 `combined_base64` 交由服务端写入 Session Filestore `/tool_results/`（沙箱路径 `/mnt/user-data/tool_results/...`）；超出 1 MiB 或 `combined_base64` 不可用时，Manager 直接写入读写挂载的 `/mnt/user-data/tool_results/`（`vfs_cache_mode=writes`）。仅当 Filestore 上传/写入失败时，才显式降级为沙箱本地 `/tmp/tool-outputs/...`，并在工具结果文案中明确告知该路径为临时路径、沙箱替换后会失效，不对不完整的预览再次落盘。完整 JSON 和 JSONL 使用各自的扩展名，长行提示按字段或字节范围读取。

多工具批次使用 48 KiB 软预算。在首次结算前，按同一 assistant 消息的调用数均分，最小 1 KiB。为控制查询开销，结果小于 48 KiB / 10 的调用不额外加载批次。Read 按已有行号提示续读，Bash 复用完整引用，其余可检索的文本可以落盘。失败、媒体、已落盘内容、超长单行 Read 及无法可靠检索的结果可能超额。模型历史沿用已结算文本，重启或配置改变不重新执行预算分配。覆盖见 harness_output_budget_test.go、toolpolicy/output_test.go 和 environments/bash_policy_test.go。
