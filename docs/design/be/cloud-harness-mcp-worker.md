# 云端 Harness 外部 MCP 异步执行

> **状态：已实现**。本文档仅面向 `execution_runtime = "cloud_harness"` 的云端 Harness 会话；DSH Brain（`oma-brain-dsh`）与既有 CCRv2 MCP 链路保持不变。

## 背景与目标

Cloud Harness 已在 [云端 Harness Worker](cloud-harness-worker.md) 中落地异步工具执行底座（`OMA_HARNESS_TOOL_EXECUTE`、`OMA_HARNESS_TOOL_EVENTS` 与 PG Outbox `harness_tool_calls`），Phase 1 仅启用了 `pool = "sandbox"`。外部 MCP 调用具有跨网络长尾延迟、多阶段协议往返、长 SSE 流式响应与不可重复执行的副作用特征，不适合在模型推理回合循环或 `oma-server` 请求线程中同步阻塞执行。

本期在 Cloud Harness 中接入外部 MCP（含普通远程 HTTP/SSE 与规范 Tunnel MCP），遵循 **CMA（Claude Managed Agents）官方 MCP 与 Vault OAuth 契约**：

- **独立无状态工具 Worker 进程（`cmd/oma-tool-worker`）**：将异步工具执行与沙箱准备从推理分片进程 `oma-harness-worker` 与 API 网关 `oma-server` 中按角色解耦，统一由 `cmd/oma-tool-worker`（启动入口 `just restart-tool-worker`，并由 `just restart` 与 `just dev-ctl tool-worker` 管理）承载 `internal/mcpworker`（`pool = "mcp"`）、沙箱工具派发（`pool = "sandbox"`）与 `SandboxProvisionWorker`（`OMA_HARNESS_SANDBOX_PROVISION`）。MCP 流量仍保持出网安全隔离——**不直连上游 MCP Server，全部 MCP 流量统一经过 `oma-server` HTTP MCP 代理**。
- **全异步执行池（`pool = "mcp"`）**：复用 `OMA_HARNESS_TOOL_EXECUTE`（新增互斥 consumer `oma_harness_tool_execute_mcp`）与 `OMA_HARNESS_TOOL_EVENTS`，与 `pool = "sandbox"` 状态机对称，原生支持单条助手消息内 `sandbox` + `mcp` + `subagent` 混合批次并行、1 秒整批短等待与 `waiting_tool` 挂起释放推理算力。
- **按 CMA 契约处理鉴权与 OAuth（无会话内交互式 OAuth 弹窗挂起）**：
  - Agent 仅声明 `mcp_servers` 与 `mcp_toolset`，Session 通过 `vault_ids` 挂载 Vault 凭据（`static_bearer` / `mcp_oauth`），支持 `limited` 网络下的 `allowed_hosts` / `allow_mcp_servers` 校验。
  - OMA 代理层自动完成凭据匹配注入、`mcp_oauth` 过期自动 Refresh 及 401 一轮自动刷新重试；无匹配凭据时以无鉴权方式尝试连接。
  - 发现或调用期遇到不可自动恢复的认证/连接失败时，不阻断会话，发布 `session.error`（`mcp_authentication_failed_error` / `mcp_connection_failed_error`）；调用方在会话外通过 Vault 轮换凭据，**下一次 `session.status_idle → session.status_running` 自动重连失败的 MCP Server**。
  - 不在 Cloud Harness 中实现合成工具 `mcp__<prefix>__connect`、`waiting_oauth` 或对话中途 `RequestOAuth` 挂起与自动重放。
- **完整协议与能力对齐**：统一采用 MCP Streamable HTTP（`mcp.StreamableClientTransport`，由官方 `go-sdk/mcp` 处理协议版本协商、`Mcp-Session-Id` 与 `text/event-stream` SSE 流式响应消费，不兼容已废弃的 `2024-11-05` Legacy SSE）、`always_ask` 审批（含子线程跨线程审批）、Tunnel 命名网关、超 64 KiB / 100,000 字符文本截断、非文本内容拒绝，以及 `user.interrupt` 毫秒级带外取消。

## 总体拓扑与信任边界

```mermaid
flowchart LR
    HW["oma-harness-worker\n(推理与回合状态)"]
    API["oma-server\n(结算单写者 / 发现 / Vault / Tunnel / MCP Proxy)"]
    PG[("PostgreSQL\nharness_tool_calls\nharness_mcp_catalogs")]
    NATS["NATS JetStream + Core NATS"]
    MW["oma-tool-worker\n(internal/mcpworker + sandbox 执行/启动池)"]
    UP["上游 MCP Server\n(Remote HTTP/SSE / Tunnel)"]

    HW -->|"GET .../mcp-tools (回合租约)"| API
    API <--> PG
    MW <-->|"直连 PG: 受理 / 租约续期 / 写格式化终态"| PG
    API -->|"JetStream Outbox: OMA_HARNESS_TOOL_EXECUTE (mcp)"| NATS
    NATS -->|"oma_harness_tool_execute_mcp"| MW
    NATS -.->|"Core NATS 取消: oma.harness.control.v1"| MW
    MW -->|"MCP HTTP/SSE 流量 (Worker Token + X-OMA-MCP-Call-ID)"| API
    API -->|"发现 + 执行统一经 SSRF 校验 + Vault 注入/自动刷新 + Tunnel 路由"| UP
    MW -->|"JetStream: OMA_HARNESS_TOOL_EVENTS (pool=mcp)"| NATS
    NATS -->|"oma_harness_tool_events (单写者结算)"| API
```

### 进程职责与安全隔离

| 组件 | 持有凭据 | 网络访问 | 核心职责 |
| --- | --- | --- | --- |
| `oma-harness-worker`（推理模块） | PG（读/领租约）、NATS、短期回合租约 Token | OMA API、NATS、PG | 模型推理、拉取已发现 MCP 工具列表、1 秒整批短等待与 `ParkHarnessTool` |
| `oma-server` | PG、Vault KEK/KMS、NATS、Redis | 上游 MCP（经 SSRF/NetworkPolicy）与 Tunnel | `harness_tool_calls` Outbox、进程内 MCP 工具发现（`GET .../mcp-tools` 复用 `internal/mcpclient` 与直接上游 transport）、MCP HTTP Proxy（内部 Worker 鉴权 + 活跃调用状态校验 + Vault 注入/自动刷新与 Tunnel 转发）、超时/失联扫描与 `oma_harness_tool_events` 单写者结算、公开事件与 SSE 广播 |
| `oma-tool-worker`（`internal/mcpworker` + Sandbox 池） | PG、NATS、Worker 代理通信 Token（`code_session.brain_claim_token_file`）、E2B 凭据与沙箱签发私钥 | OMA MCP Proxy、E2B、NATS、PG | 在独立无状态进程中同时承载 `pool = "mcp"`（复用 `internal/mcpclient` 经 OMA MCP Proxy 执行，不直连上游 MCP Server）与 `pool = "sandbox"` 工具派发 / `SandboxProvisionWorker` 异步沙箱启动；直连 PG 完成受理、租约续期与终态写入 |

## MCP HTTP 代理鉴权扩展

`oma-tool-worker`（`internal/mcpworker` 模块）的全部 MCP 网络流量统一复用 `oma-server` 既有代理端点（[mcp_proxy.go](../../../internal/codesessions/mcp_proxy.go)），确保 SSRF 防护、线程级 `mcp_servers` 白名单、`static_bearer` / `mcp_oauth` 注入与 401 自动刷新重试、Tunnel 路由与 `X-Oma-Mcp-Not-Forwarded: true` 语义完全一致：

- 普通远程 MCP：`GET/POST/DELETE /v2/ccr-sessions/{code_session_id}/mcp?mcp_url=<target_url>`（子线程携带 `X-OMA-Session-Thread-ID`；当请求携带内部 `X-OMA-MCP-Call-ID` 时，代理按 `harness_tool_calls.mcp_server_name` 解析声明 URL 并做精确 canonical 绑定，防止跨服务器目标替换与凭据误注入）。
- 规范 Tunnel MCP：`GET/POST/DELETE /v2/ccr-sessions/{code_session_id}/mcp/{server_name}`。

Cloud Harness 模式下，Runtime Worker 的 `harness_thread_state` 模型租约会在 1 秒短等待超时调用 `ParkHarnessTool` 时主动撤销，因此 MCP 代理不能复用模型租约 Token。`oma-server` 在代理鉴权边界复用 `BrainClaimAuthenticator` 校验内部 Worker 身份，并按 `X-OMA-MCP-Call-ID: <tool_uuid>` 直接关联校验 `harness_tool_calls` 实时状态（`pool = 'mcp'`、`mcp_state = 'running'`、`mcp_lease_expires_at > now()`、`mcp_deadline_at > now()` 及活跃会话与 `mcp_server_name` 匹配，**独立于回合模型租约**；调用落终态、被 `user.interrupt` 取消、Worker 退出释放租约或租约过期后立即失效），映射到既有 `SessionCredentialClaims` 与 `upstreamProxyIdentity`（转发上游前剥离所有内部头）。

外部/DSH 沙箱请求不持有内部 Worker 密钥，仍严格走原有 `SessionCredentialToken` 鉴权路径。

代理层对 `/v2/ccr-sessions/{id}/mcp`（含命名 Tunnel 路由）保持 `httputil.ReverseProxy{FlushInterval: -1}` 与 `X-Accel-Buffering: no`，并在长 SSE 响应上通过 `http.ResponseController.SetWriteDeadline(time.Time{})` 避免被普通短请求写超时截断。

## 工具发现（`tools/list`）、目录缓存与 `idle → running` 重连

由于 `oma-harness-worker` 在各回合与恢复之间无状态切换，MCP 工具发现结果持久化在 PostgreSQL 中；协议版本协商、Session 管理与 SSE 流消费统一交由官方 `github.com/modelcontextprotocol/go-sdk/mcp` 处理。

### 数据表：`harness_mcp_catalogs`

按 `(session_uuid, thread_uuid, server_name)` 缓存当前线程的外部 MCP 发现快照：

- 关键列：`server_prefix`、`server_url`、`config_sha256`、`status`（`ready` | `auth_failed` | `connection_failed`）、`tools_json`（每项含 `name`、`remote_name`、`description`、`input_schema`、`read_only`）、`instructions`（握手 `InitializeResult.instructions` 清洗后的字面量正文）、`last_attempt_turn_uuid`、`error_code`、`discovered_at`、`updated_at`。
- 会话删除时经 `deleteHarnessConversation` 同步清理。
- **子线程隔离与复用**：预定义子 Agent 按自身 `AgentSnapshot` 中的 `mcp_servers` 与 `mcp_toolset` 独立发现与缓存（沿用会话 `vault_ids`）；`inline` 子 Agent 继承父线程快照，当 `config_sha256` 一致时可直接复用根线程的 `ready` 目录，调用期仍按子线程 `X-OMA-Session-Thread-ID` 校验代理白名单。

### 发现与重连时机（对齐 CMA）

1. **入口**：`oma-harness-worker` 在普通模型请求前（与 `GET .../skills` 并列），若当前线程快照声明了非空 `mcp_servers`，调用 `GET /v2/ccr-sessions/{code_session_id}/harness/turns/{turn_uuid}/mcp-tools`（复用共享 `harnessTurnRequestScope` 校验回合租约 Token）。
2. **缓存命中与新回合自动重连**：
   - `status = 'ready'` 且 `config_sha256` 匹配的服务器直接命中缓存，不产生网络 I/O。
   - 此前失败（`auth_failed` / `connection_failed`）的服务器，若 `last_attempt_turn_uuid != turn_uuid`（即经历了新的 `session.status_idle → session.status_running` 新用户回合，或新的子线程委派回合），**自动重新尝试连接并发现**；同一回合内后续模型步不再重复探测已失败的服务器。
3. **进程内并行发现**：对需要发现或重连的服务器，`oma-server` 在 `GET .../mcp-tools` 请求内并行执行发现（单服务器超时 30 秒，全局并发上限 32，直接继承 HTTP `r.Context()`）：
   - 复用共享协议客户端 `internal/mcpclient`（基于官方 `go-sdk/mcp`）与直接上游 `http.RoundTripper`（复用 `authorizeMCPProxyTarget` + `mcpUpstreamTransport` 的 SSRF、Vault 自动注入/刷新与 Tunnel 转发，无需额外的 `io.Pipe` 代理包装层）：统一使用 `StreamableClientTransport`（关闭 SDK 自动重试与独立 GET SSE）。
   - 由 SDK 自动完成 `initialize` 协议版本协商与分页 `tools/list`（最多拉取 20 页），发现结束后关闭本次会话（会话关闭 `DELETE` 请求单独施加 3 秒超时并排空响应体）。
   - 提取 `initialize` 返回的 `instructions`：剔除 `\x00` 并修剪尾部空白（仅含空白时忽略），对齐 DSH 施加 `32 KiB`（32,768 UTF-8 字节，含 `### MCP server: <server_name>\n\n` 归属头）硬上限；超限时在调用 `tools/list` 前即以 `connection_failed`（`error_code = "mcp_instructions_too_large"`）拒绝本次发现。仅在 `tools/list` 与工具名/策略校验全部通过后原子落库并对外发布。
   - 按 `mcp_toolset`（`default_config.enabled` 与 `configs[].enabled`）过滤工具，按 `mcpnames.ToolPrefix(serverName)` 生成 `mcp__<prefix>__<remote_name>`，校验工具名格式 `^mcp__[a-zA-Z0-9_-]+$` 与跨服务器唯一性，提取 `annotations.readOnlyHint == true` 为 `read_only`。
4. **失败语义（不阻断会话）**：
   - **`auth_failed`**（代理自动刷新重试后仍返回 `401 / 403`）：记录 `status = 'auth_failed'` 与 `last_attempt_turn_uuid`，并发布 `session.error`（`error.type = "mcp_authentication_failed_error"`、`mcp_server_name`）。
   - **`connection_failed`**（连接超时、传输/协议错误、握手 `instructions` 超 32 KiB 或非法/重复工具名）：记录 `status = 'connection_failed'` 与 `last_attempt_turn_uuid`，并发布 `session.error`（`error.type = "mcp_connection_failed_error"`、`mcp_server_name`）。

### 模型工具暴露、握手指令注入、校验与权限评估

- `HarnessExecutionTools` 与 `harnessRequestMCPToolsAllowed` 仅允许当前线程 `harness_mcp_catalogs` 中 `status = 'ready'` 且策略允许的 `mcp__*` 工具定义。
- `GET .../mcp-tools` 同步返回 `server_instructions`（仅包含 `status = 'ready'`、过滤后至少保留 1 个允许工具且 `instructions` 非空的服务器，按 `server_name` 排序）。`oma-harness-worker` 不重写 System Prompt（保护 Prompt Cache），而是对齐 Skill Catalog 的受控增量注入机制（`UserMessageSource.Kind = "mcp-instructions"`）：
  - 对比历史可见的最近一次 `mcp-instructions` 快照与本次就绪集合，无变化时不注入任何消息；
  - 新增、重连后内容变更或断开/失效撤回时，追加一条 `<system-reminder>` 持久化消息：对变更/撤回的服务器输出 `The earlier instructions supplied by MCP server "<name>" no longer apply.`，对新增/变更的服务器以字面量 `### MCP server: <name>` 分节注入（中和 `<system-reminder>` 标签，保留 `{{...}}` 字面量并声明低信任边界）；
  - Compaction 后旧注入移出可见窗口时自动重新注入当前活跃集合；若某 MCP Server 从活跃集合移除，也会自动注入对应撤销声明。
- 网关在模型完成事务中按 `mcp_toolset` 权限策略（默认 `always_ask`，支持 `always_allow` / `always_ask` / `auto` 映射为 `ask` / `deny`）评估每个调用：
  - 公开事件写入 `agent.mcp_tool_use`（携带 `mcp_server_name`、裸工具名 `name` 与 `evaluated_permission`）。
  - 评估为 `ask` 的 MCP 工具与沙箱工具一致进入 `dispatch_state = 'pending_approval'` 并触发 `requires_action`（子线程同样支持跨线程审批副本与 `user.tool_confirmation(tool_use_id)` 路由）。

## `pool = "mcp"` 异步执行与防重放屏障

### 路由、队列与单表状态模型

- **`sessioncontract.HarnessToolPool(name)`**：将 `mcp__*` 映射到 `HarnessToolPoolMCP`（`"mcp"`）。
- **`OMA_HARNESS_TOOL_EXECUTE`**：新增互斥 durable pull consumer `oma_harness_tool_execute_mcp`，过滤 `oma.harness.tool.execute.v1.mcp.>`，由 `oma-harness-worker` 内的 `internal/mcpworker` 模块消费；沿用去重键 `Nats-Msg-Id = tool_exec:<tool_uuid>`。
- **直接复用 `harness_tool_calls` 单表（不建镜像表与独立租约表）**：
  - 在 `harness_tool_calls` 上新增 `mcp_worker_uuid`、`mcp_server_name`、`mcp_state`（`''` | `running` | `succeeded` | `failed` | `auth_failed` | `connection_failed` | `cancelled` | `expired` | `lost`）、`mcp_deadline_at`、`mcp_lease_expires_at`、`mcp_result_text`、`mcp_result_failed`、`mcp_finished_at` 及对应运行态/未结算部分索引。
  - `user.interrupt` 的 `CancelTurnToolExecutions` 在单条 SQL 内同步将 `mcp_state = 'running'` 置为 `'cancelled'`，无需跨表取消；会话删除时由 `DeleteToolCalls` 一并清理。
  - `result_text` 仍保持由 `oma-server` 单写者 `SettleWaitingHarnessTool` 写入，`mcp_result_text` 保存 Worker 写入的已格式化有界结果，保证两阶段单写者边界不变。

### 持久受理即 ACK（At-Most-Once 副作用保护）

`internal/mcpworker` **绝不能**在持有 JetStream `AckWait`（10 秒）期间同步等待慢 MCP 返回，否则超时重投会导致有副作用的外部 MCP 工具被重复执行：

```mermaid
sequenceDiagram
    participant N as OMA_HARNESS_TOOL_EXECUTE (mcp)
    participant E as OMA_HARNESS_TOOL_EVENTS
    participant R as OMA_HARNESS_RESUMES
    participant HW as oma-harness-worker (推理)
    participant API as oma-server (Proxy + Event Consumer)
    participant PG as PostgreSQL (harness_tool_calls)
    participant MW as oma-harness-worker (mcpworker)
    participant UP as 上游 MCP Server

    HW->>API: 提交模型结果（含 mcp__* 调用）
    API->>PG: 同事务写 harness_tool_calls (pool=mcp, queued) + agent.mcp_tool_use
    API->>N: PG Outbox 发布 tool_exec:<tool_uuid>
    par MCP Worker 持久受理即 ACK
        N->>MW: oma_harness_tool_execute_mcp 拉取
        Note over MW: 先订阅 oma.harness.control.v1.<session>.>（预缓冲中断信号）
        MW->>PG: 复检策略 -> 单 SQL 原子 UPDATE queued->dispatched + mcp_state=running
        MW->>N: 持久受理完成，立刻 DoubleAck Execute
        Note over MW: 进程级单协程每 5s UPDATE mcp_lease_expires_at RETURNING uuid
        MW->>API: MCP 多阶段协议 + tools/call（经 /v2/ccr-sessions/{id}/mcp，带 Worker Token + X-OMA-MCP-Call-ID）
        API->>UP: SSRF 校验 + Vault 注入/自动刷新 + Tunnel 路由
        UP-->>API: JSON-RPC 或 text/event-stream SSE 流
        API-->>MW: 逐帧透传（FlushInterval=-1, X-Oma-Mcp-Not-Forwarded）
        MW->>PG: 格式化/截断结果 -> CAS 写 mcp_state / mcp_result_text（失败时标目录失败）
        MW->>E: Publish tool_event:<tool_uuid>:terminal (pool=mcp)
    and Runtime Worker 1 秒整批短等待
        HW->>API: GET .../batch?wait_ms=1000（订阅 batch.done）
    end
    E->>API: oma_harness_tool_events 按 pool=mcp 单写者结算
    API->>PG: 写 harness_tool_calls.result_text + agent.mcp_tool_result（必要时附 session.error）并推进批次
    alt 整批 1 秒内全部齐备
        API-->>HW: Core NATS 瞬时唤醒 batch.done -> 就地续跑模型
    else 超过 1 秒已挂起为 waiting_tool
        API->>R: Publish OMA_HARNESS_RESUMES (tool_result:<tool_uuid>)
        R->>HW: 任意空闲 Worker 接力下一轮模型 / 压缩
    end
```

关键原子步骤：

1. **派发受理**：
   - `internal/mcpworker` 在受理前先建立 `oma.harness.control.v1.<session_uuid>.>` 监听缓冲，消除受理与订阅之间的取消竞态窗口。
   - 复检当前线程快照中的 `mcp_toolset` 策略；若已被策略禁用，原子调用 `FailQueuedHarnessMCPToolCall` 写入拒绝文本、`DoubleAck` 并发布 `OMA_HARNESS_TOOL_EVENTS` 交由 `oma-server` 单写者结算。
   - 否则调用单条 SQL `StartToolCall`（含 `harness_thread_state` 活跃回合守卫与活跃 `code_sessions` 守卫）原子完成 `dispatch_state = 'dispatched'`、`mcp_state = 'running'`、`mcp_deadline_at = now + 185s` 与 `mcp_lease_expires_at = now + 15s`。
   - 拿到受理结果后**立即 `DoubleAck` Execute 消息**，随后才经 `oma-server` 代理发起网络调用（工具参数在校验为 JSON 对象后以原始 `json.RawMessage` 直传 SDK）。
2. **进程级租约续期与带外取消**：
   - Core NATS `oma.harness.control.v1.<session_uuid>.>`（按 `thread_uuid` / `turn_uuid` / `root_turn_uuid` 过滤）收到取消信号时立刻 `cancel()` 整个 MCP Client 的 HTTP context，毫秒级断开上游/代理 SSE 连接并写入 `cancelled`。
   - 每个 `mcpworker` 实例仅运行 **1 个续租协程**，每 5 秒对名下在途调用执行单条 `RenewWorkerLease`（`UPDATE harness_tool_calls SET mcp_lease_expires_at = now + 15s WHERE mcp_worker_uuid = ... AND mcp_state = 'running' RETURNING uuid`），返回仍活跃的 `tool_uuid` 集合并与本地在途快照对账，作为 NATS 控制广播偶发丢失的无竞态兜底。
3. **崩溃、退出与超时收敛（严禁静默重跑副作用）**：
   - `tools/call` 发出后收到连接错误，且没有代理明确未转发的证据时，保留 `connection_failed` 分类，并在工具结果中提示远端结果未知，重复有副作用的操作前应核对外部状态。SDK 将 HTTP 传输失败包装为 JSON-RPC 拒绝时，优先识别其中的网络错误。握手失败不追加这一提示，明确未转发、认证失败和上游明确返回的 JSON-RPC 错误按各自合同处理。调用链不会据此自动重发。复现与验收见 [可靠性基准 V3.17](cloud-harness-reliability-benchmark.md)。
  - Worker 优雅排空退出时调用 `ReleaseHarnessMCPWorkerLease`，将残留 `running` 调用置为 `lost` / `expired` 并发布 `OMA_HARNESS_TOOL_EVENTS`。
   - `oma-server` 1 秒维护循环调用 `ExpireStaleHarnessMCPToolCalls`（`FOR UPDATE SKIP LOCKED`）检测 `mcp_deadline_at <= now()`（置 `expired`）或 `mcp_lease_expires_at <= now()`（置 `lost`），以及扫描已落终态超过 2 秒但尚未结算的 `harness_tool_calls` 行重放 `OMA_HARNESS_TOOL_EVENTS` 兜底。对可能已转发到上游的调用返回明确不确定诊断文本，**绝不自动重试**。

## MCP 协议、传输层与结算格式

- **Streamable HTTP（唯一传输）**：`internal/mcpclient` 基于官方 `github.com/modelcontextprotocol/go-sdk/mcp` 的 `StreamableClientTransport`（`MaxRetries: -1`、`DisableStandaloneSSE: true`、`CheckRedirect -> http.ErrUseLastResponse`），关闭客户端反向能力（空 `&mcp.ClientCapabilities{}`），进度通知经零落盘 Core NATS `.delta` 转发。`classifyCallError` 区分 `context.DeadlineExceeded`（`expired`）与 `context.Canceled`（`cancelled`）；`expired` 结果经 `FormatHarnessMCPResultWithTiming` 附带实际等待耗时与超时上限（`185s`），同时保留远端结果未知提示；`succeeded` / `failed` 且耗时 `>= 30s` 的调用在截断/落盘后统一追加 `[wall_time: <duration>]`。
- **结算格式与溢出落盘 / 截断**：
  - Worker 在写入 `mcp_result_text` / `mcp_result_media` 前统一调用 `codesessions.FormatHarnessMCPResultWithSpill`（独立 5 秒 spill 超时，与 8 秒 DB 写超时隔离）：提取文本或 `structuredContent`、校验并保留合法的 `image` 内容块（PNG/JPEG/GIF/WebP，魔数匹配且受 `HarnessToolMediaMaxBytes` 约束）、剔除 `\x00`、拒绝 `audio`/`resource`/`resource_link` 等不支持的非文本内容。
  - 当文本超过 `HarnessToolResultMaxBytes`（64 KiB）且当前线程启用了沙箱读取工具（`read`/`grep`/`bash`）时，优先将全文幂等落盘至 Session Filestore `/tool_results/<tool>-<call_id>.txt`（沙箱只读路径 `/mnt/user-data/tool_results/...`），返回 ≤ 16 KiB 的头尾预览与落盘路径提示；仅启用 MCP（无沙箱读取能力）或落盘超时/失败时自动降级为 64 KiB UTF-8 边界截断并标注 `[Tool result truncated]`。
  - `oma_harness_tool_events` 消费者构造公开 `agent.mcp_tool_result`（字段为 `mcp_tool_use_id`），在 `auth_failed` / `connection_failed` 时同步发布 `session.error`，并在 `CompleteHarnessMCPToolCall` 同事务将对应 `harness_mcp_catalogs` 标为失败以便下回合自动重连。

## 测试与验收覆盖

已落地三层自动化验证：

1. **单元测试**：
   - `internal/db/harness_mcp_mapper_test.go`：验证 `HarnessMCPMapper` 全部 SQL statement 绑定、动态 `<choose>` 分支、参数顺序与 `sensitive=true` 标记。
   - `internal/mcpclient/client_test.go` 与 `internal/mcpworker/worker_test.go`：验证官方 `go-sdk/mcp` Streamable HTTP 分页发现、代理 URL 重写与 SSE `progress` 通知、重定向拦截、401/403 与 `X-Oma-Mcp-Not-Forwarded`、JSON-RPC 错误分类及在途调用取消对账。
   - `internal/codesessions/harness_mcp_test.go`：验证 `BrainClaimAuthenticator` 代理鉴权、`ResolveHarnessMCPExecutionTarget` 策略过滤、`FormatHarnessMCPResult` 与 `agent.mcp_tool_result` 载荷。
2. **PostgreSQL 集成测试（`internal/db/harness_mcp_postgres_test.go`、`internal/codesessions/harness_mcp_postgres_test.go`）**：
   - 验证 `00197_harness_mcp_worker.sql` 迁移、目录缓存、单表 CAS 派发与重复忽略、跨服务器代理绑定与凭据隔离、`mcp_lease_expires_at` / `mcp_deadline_at` 过期收敛、未结算事件重放扫描、子线程 `HarnessTurnRootUUID`，以及 `user.interrupt` 取消在途 MCP 调用并发出 `agent.mcp_tool_result`。
3. **全链路黑盒集成测试（`internal/api/cloud_harness_mcp_blackbox_postgres_test.go`）**：
   - 隔离临时 PostgreSQL 库 + 真实 Vault + 嵌入式 NATS JetStream + 真实 `api.NewServer` + 真实 `harnessworker.Worker` + 真实 `mcpworker.Worker` + 可控 Fake Anthropic LLM 与 Fake MCP Server，端到端验证 Vault 注入、并行长 SSE 挂起/恢复、认证失败→Vault 轮换→下回合自动重连、非文本内容拒绝与 `user.interrupt` 实时取消。
