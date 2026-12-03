# 云端 Harness 外部 MCP 异步执行与独立 MCP Worker

> **状态：设计稿（待实现）**。本文档仅面向 `execution_runtime = "cloud_harness"` 的云端 Harness 会话；DSH Brain（`oma-brain-dsh`）与既有 CCRv2 MCP 链路保持不变。

## 背景与目标

Cloud Harness 已在 [云端 Harness Worker](cloud-harness-worker.md) 中落地异步工具执行底座（`OMA_HARNESS_TOOL_EXECUTE`、`OMA_HARNESS_TOOL_EVENTS` 与 PG Outbox `harness_tool_calls`），Phase 1 仅启用了 `pool = "sandbox"`。外部 MCP 调用具有跨网络长尾延迟、多阶段协议往返、长 SSE 流式响应与不可重复执行的副作用特征，不适合在推理 Worker（`oma-harness-worker`）或 `oma-server` 请求线程中同步阻塞执行。

本期在 Cloud Harness 中接入外部 MCP（含普通远程 HTTP/SSE 与规范 Tunnel MCP），遵循 **CMA（Claude Managed Agents）官方 MCP 与 Vault OAuth 契约**：

- **独立 Worker 进程（`oma-mcp-worker`）**：新增 `cmd/oma-mcp-worker`，与 `oma-server`、`oma-harness-worker` 解耦部署；不直连 PostgreSQL、不持有 Vault 主密钥（KEK/KMS）、也不直连上游 MCP Server，**全部 MCP 流量统一经过 OMA HTTP MCP 代理**。
- **全异步执行池（`pool = "mcp"`）**：复用 `OMA_HARNESS_TOOL_EXECUTE`（新增互斥 consumer `oma_harness_tool_execute_mcp`）与 `OMA_HARNESS_TOOL_EVENTS`，与 `pool = "sandbox"` 状态机对称，原生支持单条助手消息内 `sandbox` + `mcp` + `subagent` 混合批次并行、1 秒整批短等待与 `waiting_tool` 挂起释放推理算力。
- **按 CMA 契约处理鉴权与 OAuth（无会话内交互式 OAuth 弹窗挂起）**：
  - Agent 仅声明 `mcp_servers` 与 `mcp_toolset`，Session 通过 `vault_ids` 挂载 Vault 凭据（`static_bearer` / `mcp_oauth`），支持 `limited` 网络下的 `allowed_hosts` / `allow_mcp_servers` 校验。
  - OMA 代理层自动完成凭据匹配注入、`mcp_oauth` 过期自动 Refresh 及 401 一轮自动刷新重试；无匹配凭据时以无鉴权方式尝试连接。
  - 发现或调用期遇到不可自动恢复的认证/连接失败时，不阻断会话，发布 `session.error`（`mcp_authentication_failed_error` / `mcp_connection_failed_error`）；调用方在会话外通过 Vault 轮换凭据，**下一次 `session.status_idle → session.status_running` 自动重连失败的 MCP Server**。
  - 不在 Cloud Harness 中实现合成工具 `mcp__<prefix>__connect`、`waiting_oauth` 或对话中途 `RequestOAuth` 挂起与自动重放。
- **完整协议与能力对齐**：支持 Streamable HTTP（含 `Mcp-Session-Id` 跨 Worker 复用与 404 恢复）、legacy SSE 自动降级、SSE 流式响应消费、`always_ask` 审批（含子线程跨线程审批）、Tunnel 命名网关、超 100,000 字符大输出落沙箱与非文本内容拒绝，以及 `user.interrupt` 毫秒级带外取消。

## 总体拓扑与信任边界

```mermaid
flowchart LR
    HW["oma-harness-worker\n(推理与回合状态)"]
    API["oma-server\n(PG 单写者 / 策略 / Vault / Tunnel / MCP Proxy)"]
    PG[("PostgreSQL\nharness_tool_calls\nharness_mcp_catalogs\nharness_mcp_tool_calls")]
    NATS["NATS JetStream + Core NATS"]
    MW["oma-mcp-worker\n(独立无状态 MCP 协议执行器)"]
    UP["上游 MCP Server\n(Remote HTTP/SSE / Tunnel)"]

    HW -->|"GET .../mcp-tools (回合租约)"| API
    API <--> PG
    API -->|"Core NATS RPC: oma.harness.mcp.discover.v1"| NATS
    API -->|"JetStream Outbox: OMA_HARNESS_TOOL_EXECUTE (mcp)"| NATS
    NATS -->|"oma_harness_mcp_discover / oma_harness_tool_execute_mcp"| MW
    NATS -.->|"Core NATS 取消: oma.harness.control.v1"| MW
    MW -->|"1. start / heartbeat / result (Worker Token)"| API
    MW -->|"2. MCP HTTP/SSE 流量 (短期 Call/Discovery Token)"| API
    API -->|"SSRF 校验 + Vault 注入/自动刷新 + Tunnel 路由"| UP
    API -->|"JetStream: OMA_HARNESS_TOOL_EVENTS (pool=mcp)"| NATS
    NATS -->|"oma_harness_tool_events (单写者结算)"| API
```

### 进程职责与安全隔离

| 组件 | 持有凭据 | 网络访问 | 核心职责 |
| --- | --- | --- | --- |
| `oma-harness-worker` | PG（读/领租约）、NATS、短期回合租约 Token | OMA API、NATS、PG | 模型推理、拉取已发现 MCP 工具列表、1 秒整批短等待与 `ParkHarnessTool` |
| `oma-server` | PG、Vault KEK/KMS、NATS、Redis、MinIO | 上游 MCP（经 SSRF/NetworkPolicy）与 Tunnel | 策略校验、`harness_tool_calls` Outbox、`queued -> dispatched` 原子屏障、签发短期代理 Token、MCP HTTP Proxy（Vault 注入/自动刷新与 Tunnel 转发）、`oma_harness_tool_events` 单写者结算、公开事件与 SSE 广播 |
| `oma-mcp-worker` | 部署级 MCP Worker 通信 Token（`code_session.mcp_worker_token_file`）与 NATS 凭证 | **仅 OMA API 与 NATS** | 执行完整 MCP 协议栈（Streamable HTTP / legacy SSE、多阶段握手、`Mcp-Session-Id`、SSE 流消费、W3C Trace Context）；不读 PG、不解封 Vault 信封、不直连外部网络 |

## MCP HTTP 代理鉴权扩展

`oma-mcp-worker` 全部 MCP 网络流量统一复用 `oma-server` 既有代理端点（[mcp_proxy.go](../../../internal/codesessions/mcp_proxy.go)），确保 SSRF 防护、线程级 `mcp_servers` 白名单、`static_bearer` / `mcp_oauth` 注入与 401 自动刷新重试、Tunnel 路由与 `X-Oma-Mcp-Not-Forwarded: true` 语义完全一致：

- 普通远程 MCP：`GET/POST/DELETE /v2/ccr-sessions/{code_session_id}/mcp?mcp_url=<target_url>`（子线程携带 `X-OMA-Session-Thread-ID`）。
- 规范 Tunnel MCP：`GET/POST/DELETE /v2/ccr-sessions/{code_session_id}/mcp/{server_name}`。

Cloud Harness 模式下，Runtime Worker 的 `harness_thread_state` 模型租约会在 1 秒短等待超时调用 `ParkHarnessTool` 时主动撤销，因此 MCP 代理不能复用模型租约 Token。`oma-server` 在代理鉴权边界新增两种短期 **Harness MCP Proxy Token**（数据库中仅保存 SHA-256 摘要，解析后映射到既有 `SessionCredentialClaims` 与 `upstreamProxyIdentity`）：

1. **Discovery Token**：绑定 `(code_session_id, session_uuid, thread_uuid, turn_uuid, worker_epoch, server_name)`，有效期 60 秒，仅用于该次 `tools/list` 发现；发现完成、超时或回合租约失效后立即作废。
2. **Call Token**：绑定 `(code_session_id, session_uuid, thread_uuid, mcp_call_uuid, server_name)`，**独立于回合模型租约**，只要 `harness_mcp_tool_calls.state = 'running'` 且 `lease_expires_at > now()` 即有效；调用上报终态、被 `user.interrupt` 取消或租约过期后立即撤销。

代理层对 `/v2/ccr-sessions/{id}/mcp`（含命名 Tunnel 路由）保持 `httputil.ReverseProxy{FlushInterval: -1}` 与 `X-Accel-Buffering: no`，并在长 SSE 响应上通过 `http.ResponseController.SetWriteDeadline(time.Time{})` 避免被普通短请求写超时截断。

## 工具发现（`tools/list`）、目录缓存与 `idle → running` 重连

由于 `oma-harness-worker` 在各回合与恢复之间无状态切换，MCP 工具发现结果与 Streamable HTTP 会话标识持久化在 PostgreSQL 中。

### 数据表：`harness_mcp_catalogs`

按 `(session_uuid, thread_uuid, server_name)` 缓存当前线程的外部 MCP 发现快照与协议会话状态：

- 关键列：`server_prefix`、`server_url`、`transport_type`、`config_sha256`、`status`（`ready` | `auth_failed` | `connection_failed`）、`tools_json`（每项含 `name`、`remote_name`、`description`、`input_schema`、`read_only`）、`mcp_session_id`（可空，Streamable HTTP 跨调用复用）、`protocol_version`、`last_attempt_turn_uuid`、`error_code`、`discovered_at`、`updated_at`。
- 会话删除或子线程归档时级联清理。
- **子线程隔离与复用**：预定义子 Agent 按自身 `AgentSnapshot` 中的 `mcp_servers` 与 `mcp_toolset` 独立发现与缓存（沿用会话 `vault_ids`）；`inline` 子 Agent 继承父线程快照，当 `config_sha256` 一致时可直接复用根线程的 `ready` 目录，调用期仍按子线程 `X-OMA-Session-Thread-ID` 校验代理白名单。

### 发现与重连时机（对齐 CMA）

1. **入口**：`oma-harness-worker` 在普通模型请求前（与 `GET .../skills` 并列），若当前线程快照声明了非空 `mcp_servers`，调用 `GET /v2/ccr-sessions/{code_session_id}/harness/turns/{turn_uuid}/mcp-tools`（携带回合租约 Token）。
2. **缓存命中与新回合自动重连**：
   - `status = 'ready'` 且 `config_sha256` 匹配的服务器直接命中缓存，不产生网络 I/O。
   - 此前失败（`auth_failed` / `connection_failed`）的服务器，若 `last_attempt_turn_uuid != turn_uuid`（即经历了新的 `session.status_idle → session.status_running` 新用户回合，或新的子线程委派回合），**自动重新尝试连接并发现**；同一回合内后续模型步不再重复探测已失败的服务器。这样调用方在会话外通过 Vault `Update Credential` 轮换凭据后，下一次用户输入即可自动恢复该 MCP Server，无需重启会话。
3. **并行发现（Core NATS RPC）**：对需要发现或重连的服务器，`oma-server` 签发 Discovery Token，向 Core NATS 队列组 `oma.harness.mcp.discover.v1`（queue group：`oma_harness_mcp_discover`）并行扇出发现请求（单服务器超时 30 秒，且订阅 `oma.harness.control.v1` 支持回合中断立即取消）：
   - `oma-mcp-worker` 通过 OMA MCP 代理连接：先尝试 Streamable HTTP；若配置 `type == "http"` 且收到非鉴权类 `400 / 404 / 405`，自动降级为 legacy SSE。
   - 执行 `initialize` → `notifications/initialized` → `tools/list`；若为 Streamable HTTP 且上游返回 `Mcp-Session-Id`，将其随发现结果返回保存供后续 `tools/call` 复用；若为 legacy SSE，发现后关闭 SSE 连接。
   - 按 `mcp_toolset`（`default_config.enabled` 与 `configs[].enabled`）过滤工具，按 `mcpnames.ToolPrefix(serverName)` 生成 `mcp__<prefix>__<remote_name>`，校验工具名格式 `^mcp__[a-zA-Z0-9_-]+$` 与跨服务器唯一性，提取 `annotations.readOnlyHint == true` 为 `read_only`。
4. **失败语义（不阻断会话）**：
   - **`auth_failed`**（代理自动刷新重试后仍返回 `401 / 403`）：记录 `status = 'auth_failed'` 与 `last_attempt_turn_uuid`，并发布 `session.error`（`error.type = "mcp_authentication_failed_error"`、`mcp_server_name`）。
   - **`connection_failed`**（连接超时、传输/协议错误或非法/重复工具名）：记录 `status = 'connection_failed'` 与 `last_attempt_turn_uuid`，并发布 `session.error`（`error.type = "mcp_connection_failed_error"`、`mcp_server_name`）。
   - **基础设施不可用**（无 `oma-mcp-worker` 在线或 NATS RPC 失败）：不写入失败缓存，返回可重试错误给 `oma-harness-worker` 触发重投，避免误报上游 MCP 故障。

### 模型工具暴露、校验与权限评估

- `HarnessExecutionTools` 在原有沙箱工具、`AskUserQuestion`、`skill` 与子 Agent 工具基础上，合入当前线程 `harness_mcp_catalogs` 中 `status = 'ready'` 服务器的工具定义。
- `validHarnessTools` 校验模型输出的 `mcp__*` 工具调用存在于当前线程已发现目录中。
- 网关在模型完成事务中按 `mcp_toolset` 权限策略（默认 `always_ask`，支持 `always_allow` / `always_ask` / `auto` 映射为 `ask` / `deny`）评估每个调用：
  - 公开事件写入 `agent.mcp_tool_use`（携带 `mcp_server_name`、裸工具名 `name` 与 `evaluated_permission`）；MCP 工具计入单回合 `HarnessMaxToolCalls = 16` 上限。
  - 评估为 `ask` 的 MCP 工具与沙箱工具一致进入 `dispatch_state = 'pending_approval'` 并触发 `requires_action`（子线程同样支持跨线程审批副本与 `user.tool_confirmation(tool_use_id)` 路由）。

## `pool = "mcp"` 异步执行与防重放屏障

### 路由、队列与数据表

- **`sessioncontract.HarnessToolPool(name)`**：将 `mcp__*` 映射到 `HarnessToolPoolMCP`（`"mcp"`）。
- **`OMA_HARNESS_TOOL_EXECUTE`**：新增互斥 durable pull consumer `oma_harness_tool_execute_mcp`，过滤 `oma.harness.tool.execute.v1.mcp.>`，由独立进程 `oma-mcp-worker` 消费；沿用去重键 `Nats-Msg-Id = tool_exec:<tool_uuid>`。
- **`harness_tool_calls` 最小扩展**：仅新增 `mcp_call_uuid uuid`（与 `sandbox_call_uuid` 对称）及未结算 MCP 终态部分索引；既有 `dispatch_state` 状态集合（`pending_approval`、`queued`、`dispatched`、`completed`、`cancelled`）保持不变。
- **新增 `harness_mcp_tool_calls` 表**（与 `sandbox_tool_calls` 职责对称）：
  - 标识与范围：`uuid`（`call_uuid`）、`organization_uuid`、`workspace_uuid`、`session_uuid`、`thread_uuid`、`code_session_uuid`、`execution_turn_uuid`、`tool_uuid`。
  - 调用元数据：`server_name`、`server_url`、`remote_tool_name`、`read_only`。
  - 租约与状态：`state`（`running` | `succeeded` | `failed` | `auth_failed` | `connection_failed` | `cancelled` | `expired` | `lost`）、`not_forwarded`、`proxy_token_hash`、`worker_id`、`lease_expires_at`、`deadline_at`。
  - 结果存储：`result_json`（≤ 32 KiB 内联）或 `result_blob_key` / `result_bytes` / `result_sha256`（> 32 KiB 写入 `event_payload_blobs` / MinIO）、`finished_at`、`created_at`、`updated_at`。

### 持久受理即 ACK（At-Most-Once 副作用保护）

`oma-mcp-worker` **绝不能**在持有 JetStream `AckWait`（45 秒）期间同步等待慢 MCP 返回，否则超时重投会导致有副作用的外部 MCP 工具被重复执行：

```mermaid
sequenceDiagram
    participant N as OMA_HARNESS_TOOL_EXECUTE (mcp)
    participant E as OMA_HARNESS_TOOL_EVENTS
    participant R as OMA_HARNESS_RESUMES
    participant HW as oma-harness-worker
    participant API as oma-server (API + Proxy + Event Consumer)
    participant PG as PostgreSQL
    participant MW as oma-mcp-worker
    participant UP as 上游 MCP Server

    HW->>API: 提交模型结果（含 mcp__* 调用）
    API->>PG: 同事务写 harness_tool_calls (pool=mcp, queued) + agent.mcp_tool_use
    API->>N: PG Outbox 发布 tool_exec:<tool_uuid>
    par MCP Worker 持久受理即 ACK
        N->>MW: oma_harness_tool_execute_mcp 拉取
        MW->>API: POST /v1/code/harness/mcp-calls/start
        API->>PG: 锁会话/回合 -> 复检策略 -> 写 harness_mcp_tool_calls(running) + 标 dispatched + 签发 Call Token
        API-->>MW: 返回 call_uuid, proxy_token, target, mcp_session_id
        MW->>N: 持久受理完成，立刻 DoubleAck Execute
        Note over MW: 先订阅 oma.harness.control.v1.<session>.> 并启动 15s 心跳
        MW->>API: MCP 多阶段协议 + tools/call（经 /v2/ccr-sessions/{id}/mcp）
        API->>UP: SSRF 校验 + Vault 注入/自动刷新 + Tunnel 路由
        UP-->>API: JSON-RPC 或 text/event-stream SSE 流
        API-->>MW: 逐帧透传（FlushInterval=-1, X-Oma-Mcp-Not-Forwarded）
        MW->>API: PUT /v1/code/harness/mcp-calls/{call_uuid}/result（含新 mcp_session_id）
        API->>PG: CAS 落终态、外置大结果、更新 mcp_session_id、撤销 proxy_token
        API->>E: Publish tool_event:<call_uuid>:terminal (pool=mcp)
    and Runtime Worker 1 秒整批短等待
        HW->>API: GET .../batch?wait_ms=1000（订阅 batch.done）
    end
    E->>API: oma_harness_tool_events 按 pool=mcp 单写者结算
    API->>PG: 写 harness_tool_calls 结果 + agent.mcp_tool_result（必要时附 session.error）并推进批次
    alt 整批 1 秒内全部齐备
        API-->>HW: Core NATS 瞬时唤醒 batch.done -> 就地续跑模型
    else 超过 1 秒已挂起为 waiting_tool
        API->>R: Publish OMA_HARNESS_RESUMES (tool_result:<tool_uuid>)
        R->>HW: 任意空闲 Worker 接力下一轮模型 / 压缩
    end
```

关键原子步骤：

1. **派发受理（`POST /v1/code/harness/mcp-calls/start`）**：
   - `oma-server` 校验回合活跃且 `harness_tool_calls.dispatch_state == 'queued'`；若已取消、已派发或回合非活跃，返回 `status: "ignored"`，Worker 直接 `DoubleAck`。
   - 复检当前线程的 `mcp_toolset` 策略；若已被策略禁用，直接在服务端结算拒绝结果（同 `sandbox` 池的 `settleDeniedHarnessToolExecution`）并返回 `ignored`。
   - 否则在单个 PG 事务内写入 `harness_mcp_tool_calls`（`state = 'running'`，默认租约 45 秒，单次调用超时默认 185 秒）、更新 `harness_tool_calls.dispatch_state = 'dispatched'` 与 `mcp_call_uuid`，签发短期 `proxy_token`，并携带 `harness_mcp_catalogs` 中已缓存的 `mcp_session_id` / `protocol_version` / `input_schema`。
   - `oma-mcp-worker` 拿到 `started` 响应后**立即 `DoubleAck` Execute 消息**，随后才发起网络调用。
2. **心跳与带外取消**：
   - `oma-mcp-worker` 在发起 HTTP/SSE 请求前先订阅 Core NATS `oma.harness.control.v1.<session_uuid>.>`（按 `thread_uuid` / `turn_uuid` / `root_turn_uuid` 过滤），收到取消信号时立刻 `cancel()` 整个 MCP Client 的 HTTP context，立即断开上游/代理 SSE 连接并上报 `cancelled`。
   - 后台每 15 秒调用 `POST /v1/code/harness/mcp-calls/{call_uuid}/heartbeat` 续期 `lease_expires_at`（同时维持 `Call Token` 在长 SSE 期间持续有效）；响应携带 `cancelled: true` 作为 NATS 控制消息丢失的兜底。
3. **崩溃与超时收敛（严禁静默重跑副作用）**：
   - `oma-server` 后台扫描器检测 `state = 'running'` 且 `lease_expires_at < now()` 或 `deadline_at < now()` 的 `harness_mcp_tool_calls`：CAS 置为 `lost`（租约过期）或 `expired`（总超时），撤销 `proxy_token_hash`，并发布 `OMA_HARNESS_TOOL_EVENTS`。对可能已转发到上游的调用返回明确不确定诊断文本（`"Remote tool outcome is unknown. Verify external state before repeating operations with side effects."`），**绝不自动重试**。
   - 1 秒维护循环同步扫描已进入终态超过 2 秒但尚未在 `harness_tool_calls` 结算的 `harness_mcp_tool_calls`，以相同 `Nats-Msg-Id` 重放 `OMA_HARNESS_TOOL_EVENTS` 兜底。

## MCP 多阶段协议与 SSE 流式响应处理

**核心原则**：MCP 协议级的所有多阶段 HTTP 往返以及整条 SSE 响应流的消费，全部封装在 `oma-mcp-worker` 进程内单次 `harness_mcp_tool_calls` 执行生命周期中由标准 MCP Go Client 完成，**不拆分为多条 JetStream 消息或多次 PG 阶段流转**。

### 1. 多阶段交互处理

- **Streamable HTTP（默认，跨 Worker 复用 `Mcp-Session-Id`）**：
  - **热路径**：`start` 返回了缓存的 `mcp_session_id` 与 `protocol_version` 时，Worker 直接经 OMA 代理发 `POST tools/call`（携带 `Mcp-Session-Id` 与 W3C `_meta.traceparent`/`tracestate`），跳过重复握手。
  - **冷路径**：无缓存 `mcp_session_id` 时，在本次调用内依次执行 `POST initialize` → `POST notifications/initialized` → `POST tools/call`，并将上游返回的最新 `Mcp-Session-Id` 随 `PUT .../result` 回写到 `harness_mcp_catalogs`。
  - **Session 过期 404 恢复**：携带既有 `Mcp-Session-Id` 的 `POST tools/call` 收到上游 `HTTP 404` 时，在当前执行内自动重新 `initialize` + `tools/list`，严格核对目标工具仍存在、未被禁用且 `inputSchema` 未发生变化后，重发一次 `tools/call` 并回写新 `Mcp-Session-Id`；若工具定义已变化则拒绝重放并报错收敛。
- **Legacy SSE（`type == "sse"` 或 `400 / 404 / 405` 自动降级）**：
  - Legacy SSE 依赖单条存活的 `GET` SSE 长连接（先建 `GET` SSE → 接收 `event: endpoint` → 多次 `POST` 发送 `initialize` / `notifications/initialized` / `tools/call` → 响应通过原 `GET` SSE 流按 JSON-RPC `id` 异步推回），无法跨进程序列化；因此整条 `GET SSE + POST` 交互均在单次调用内闭环完成，拿到最终 JSON-RPC 响应后立即关闭 SSE 连接。
- **统一代理重写（`http.RoundTripper`）**：
  - `oma-mcp-worker` 的底层 HTTP `RoundTripper` 将 MCP Client 发出的**每一次底层请求**（包括初始 `GET` SSE、Legacy SSE 中 `event: endpoint` 返回的新相对/绝对地址 `POST`，以及 `DELETE`）全部改写为经 OMA `/v2/ccr-sessions/{code_session_id}/mcp?mcp_url=<target>`（Tunnel 场景走 `/v2/ccr-sessions/{code_session_id}/mcp/{server_name}`）转发，附加 `Authorization: Bearer <proxy_token>` 与 `X-OMA-Session-Thread-ID`，并强制 `redirect: "error"`。

### 2. SSE 流式响应（`Content-Type: text/event-stream`）消费

当 `POST tools/call`（或 `initialize`）返回 `text/event-stream` 时：

1. **流内帧分类**：
   - **`notifications/progress` / `notifications/message`**：长耗时 MCP 任务期间推送的进度或日志通知。Worker 持续读取以维持流活性，并可通过既有预留的**零落盘 Core NATS** 通道 `oma.harness.tool_events.v1.<session_uuid>.<thread_uuid>.<call_uuid>.delta`（不命中 `OMA_HARNESS_TOOL_EVENTS` 的 `.terminal` filter，不写 PG/JetStream）向外转发实时进度。
   - **服务端反向请求**（`sampling/createMessage`、`elicitation/create`、`roots/list` 等）：OMA MCP Client 握手时不声明对应 capabilities；若上游仍主动发来，统一按 JSON-RPC `MethodNotFound` 拒绝。
   - **最终 JSON-RPC Response（匹配请求 `id`）**：读取到最终 `result` 或 `error` 后结束流消费，调用 `PUT /v1/code/harness/mcp-calls/{call_uuid}/result` 落终态。
2. **中途断流（未收到最终 Response 即 EOF）**：
   - 若为 Streamable HTTP 且流内下发了 SSE `id:`（服务端支持断点续传），MCP Client 可按协议用 `GET` + `Mcp-Session-Id` + `Last-Event-ID` 续读结果流（不重发 `POST tools/call`，无副作用风险）。
   - 若无法续读且未收到 `X-Oma-Mcp-Not-Forwarded: true`，**严禁重发 `POST tools/call`**，直接以不确定结果收敛，由模型/用户核对外部状态。

## 鉴权失败、凭据轮换与 CMA 配套能力

- **自动注入与刷新**：由 `oma-server` 的 `wrapMCPVaultTransport` 在每次代理 `RoundTrip` 时按会话 `vault_ids` 动态解析，支持 `static_bearer` 与 `mcp_oauth`（含过期自动 refresh 与上游 401 一轮强制 refresh 重试），凭据更新、归档或删除对运行中会话自动生效，无需重启会话。
- **刷新失败与 401/403 处理**：代理自动刷新仍失败并返回 `401 / 403` 时，`oma-mcp-worker` 上报 `state = 'auth_failed'`。`oma_harness_tool_events` 结算该调用时：
  1. 写入失败的 `agent.mcp_tool_result`（`is_error = true`）；
  2. 同步发布 `session.error`（`error.type = "mcp_authentication_failed_error"`、`mcp_server_name`）；
  3. 同步将 `harness_mcp_catalogs` 对应服务器标记为 `auth_failed`（记录当前 `turn_uuid`），使其在下次 `idle → running` 新回合自动重连。
- **CMA 配套能力对齐**：Vault 侧的 `vault_credential.refresh_failed` webhook 与 `POST /v1/vaults/{vault_id}/credentials/{credential_id}/mcp_oauth_validate` 真探测按 [vault-runtime.md](vault-runtime.md) 独立演进，与本设计完全正交；外部应用收到 `mcp_authentication_failed_error` 或 `vault_credential.refresh_failed` 后完成 OAuth 轮换并调用 `Update Credential`，下一次用户输入即可自动恢复连接。

## 结算格式、大输出与非文本内容处理

`oma_harness_tool_events` 消费者在 `envelope` 中增加 `pool`（`"sandbox"` | `"mcp"`，缺省兼容 `"sandbox"`），按池分发结算：

- **`pool = "sandbox"`**：保持既有 `sandbox_tool_calls` 读取与 `agent.tool_result` 构造不变。
- **`pool = "mcp"`**：读取 `harness_mcp_tool_calls`（必要时从 `event_payload_blobs` / MinIO 还原并校验 SHA-256），构造公开 `agent.mcp_tool_result`（字段为 `mcp_tool_use_id`，而非 `tool_use_id`）：
  - **非文本内容拒绝**：若上游返回包含 `image`、`audio`、`resource` 或 `resource_link` 块，收敛为失败结果（`is_error = true`，`"MCP tool returned unsupported non-text content. The remote call completed and was not retried."`）。
  - **大文本输出处理（对齐 CMA 100,000 字符规则）**：
    - 原始 MCP 响应超过 32 KiB 时先经 `event_payload_blobs` 外置存储，避免撑爆 PG 行与 NATS 消息。
    - 面向模型的文本超过 100,000 字符（或会话未启用沙箱工具时超过 `HarnessToolResultMaxBytes = 64 KiB`）：
      - 会话启用了沙箱工具时，将完整输出写入沙箱 `/tmp/tool-outputs/mcp_<uuid>.txt`，并向模型返回含文件路径及首尾各 1,000 字符预览的 `<persisted-output>` 文本；若写沙箱失败，返回明确错误且**绝不重试已完成的 MCP 调用**。
      - 会话未启用沙箱工具时，按 `HarnessToolResultMaxBytes` 截断并标注 `[Tool result truncated]`。
  - **未转发拦截错误**：若响应携带 `X-Oma-Mcp-Not-Forwarded: true`（如被代理策略拒绝或上游不可达前失败），返回 `"MCP tool call was not executed: <detail>"`，明确告知模型远端操作未执行。
  - **连接/认证错误事件**：`state` 为 `auth_failed` 或 `connection_failed` 时，除写入失败的 `agent.mcp_tool_result` 外，同步发布对应 `session.error`（`mcp_authentication_failed_error` 或 `mcp_connection_failed_error`）。

## 本地开发与优雅退出

- 新增独立启动入口 `cmd/oma-mcp-worker`（支持 `-api-url`、`-serve`、`-concurrency` 等参数）及本地重启脚本 `just restart-mcp-worker`，由 `just dev-init` / `.run/generated/config.yaml` 管理 `code_session.mcp_worker_token_file`。
- 收到 `SIGINT` / `SIGTERM` 时执行排空（`OMA_MCP_WORKER_SHUTDOWN_DRAIN_MS`，默认 20 秒）：立即停止拉取新的 `oma_harness_tool_execute_mcp` 与 `oma_harness_mcp_discover` 任务，保持在途调用的心跳并等待结果上报；排空超时后取消剩余出站 HTTP/SSE 请求并上报 `cancelled`，确保退出干净且不触发重放。

## 测试与验收计划

实现阶段需覆盖以下验证层次：

1. **单元测试**：
   - `internal/mcpworker`：Streamable HTTP 握手与 `Mcp-Session-Id` 复用、404 会话过期重连与 schema 漂移拦截、Legacy SSE 自动降级与 `event: endpoint` 代理重写、SSE 流式帧消费（`progress` / `message` / 最终 Response / `Last-Event-ID` 续读 / 中途 EOF 不重发）、重定向拒绝、非文本与大输出处理、带外取消与排空退出。
   - `internal/harnessworker`：`oma_harness_tool_execute_mcp` consumer 绑定、`OMA_HARNESS_TOOL_EVENTS` 的 `pool` 路由与向后兼容编解码。
   - `internal/codesessions`：Harness MCP Proxy Token（Discovery Token / Call Token 独立于模型租约）、`HarnessExecutionTools` / `validHarnessTools` 目录校验、`mcp_toolset` 权限评估（含默认 `always_ask`）及 `agent.mcp_tool_use` / `agent.mcp_tool_result` 映射。
2. **PostgreSQL + 嵌入式 JetStream 集成测试**：
   - 混合批次并发（`bash` + `mcp__*` + `subagent`）的 1 秒短等待就地续跑与超时 `waiting_tool` 挂起恢复。
   - `queued -> dispatched` 原子屏障后立刻 `DoubleAck`，验证 JetStream 重投不会二次派发。
   - 发现失败（`auth_failed` / `connection_failed`）不阻断会话并产出 `session.error`；轮换 Vault 凭据后在下一次 `idle → running` 新回合自动重连成功。
   - 代理层 Vault `static_bearer` / `mcp_oauth` 自动注入、过期刷新与 401 一轮自动刷新重试；刷新失败收敛 `mcp_authentication_failed_error`。
   - 长 SSE 执行中途 `user.interrupt` 立即断流取消；Worker 崩溃租约超时转 `lost` 且不重放；1 秒维护循环重放未结算 MCP 终态事件。
   - 子线程预定义 / `inline` MCP 目录隔离、线程白名单校验与跨线程 `always_ask` 审批。
3. **真实验收（Live E2E）**：
   - 启动 `oma-server` + `oma-harness-worker` + `oma-mcp-worker`，对接真实 Streamable HTTP（含长 SSE 响应与 `Mcp-Session-Id`）、legacy SSE 与 Tunnel MCP Server，验收工具发现、Vault 自动刷新、凭据轮换后新回合重连、超 100,000 字符大输出落沙箱、`waiting_tool` 恢复与中途停止。
