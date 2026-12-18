# Managed Agent 到 Claude Code 权限桥接设计

> 目标：在不修改 `environment-manager` 的前提下，把 Managed Agents 的 tool permission policy 映射到 Claude Code 运行时，让 MCP 和 agent toolset 的 `always_allow` / `always_ask` / `enabled=false` 语义在 Claude Code session 中正确生效。

---

## 1. 背景与结论

Managed Agents API 的权限模型定义在 agent snapshot 的 `tools` 中：

- `agent_toolset_20260401` 默认 `always_allow`；`ask_user_question` 例外：未显式配置时写入路径保持声明数组不补充合成条目，运行时同样 deny，避免已有 snapshot 或纯 API 会话进入无人处理的 HITL 等待。用户显式配置后可以主动开启。
- 当前 DSH 的内置工具配置仅接受 `bash`、`read`、`write`、`edit`、`glob`、`grep`、`web_fetch`、`web_search`、`ask_user_question` 共 9 项；控制台列表和配置 schema 使用同一范围。
- 旧的 `task`、`cron_*`、规划模式、worktree、`notebook_edit`、`schedule_wakeup`、`skill`、`task_output`、`task_stop`、`todo_write` 不再作为内置工具接受，运行时按未知工具处理。已有数据库快照不做批量迁移；重新提交工具配置时需移除旧项。
- 子代理工具继续由多代理配置授权，MCP 发现和 Skill 目录读取机制保持原有行为。
- `mcp_toolset` 默认 `always_ask`。
- `default_config` 定义 toolset 默认行为。
- `configs[]` 定义单个工具的覆盖行为。

Claude Code 运行在 `environment-manager` 中，它通过 MCP config 加载 MCP server，并在工具执行前通过 `control_request / can_use_tool` 请求权限。二者不是同一个权限模型：

- Managed Agents 的 policy 是 API 产品契约，需要支持 default policy 和 per-tool override。
- Claude Code 的 CLI 参数，如 `--allowed-tools`、`--disallowed-tools`、`--permission-mode`，只能表达启动时的部分本地权限配置。
- `mcp_toolset.default_config` 对未来或未知 MCP tool 也生效，无法只靠启动时的 allow list 完整表达。

因此主方案是：`environment-manager` 继续只负责启动和透传；`claude-api-server` 在 Claude Code 发出 `can_use_tool` 时，按 session 的 `agent_snapshot.tools` 计算 effective policy，再向 Claude Code 发送 `control_response` 或向 Managed Agents client 暴露等待确认事件。

`--permission-mode bypassPermissions` 不作为 `always_allow` 的实现。它绕过范围太大，只适合本地排障或隔离环境中的临时诊断，不应承载 Managed Agents 的产品语义。

---

## 2. 三层映射

### 2.1 连接层

`managedAgentSessionConfig` 从 Agent Snapshot 准备原始 MCP 与工具声明。Code Session 创建或恢复后，Runner
传入当前身份与 SessionIngressToken，由 Code Session 包的同一构建器先识别目标，再分别构建普通 MCP 和 Tunnel MCP。
普通 MCP 保留自己的连接协议；Tunnel MCP 固定使用 HTTP，按 server name 生成 Session Runtime Gateway URL：

```json
{
  "mcpServers": {
    "weather_service": {
      "type": "http",
      "url": "http://oma-runtime.internal/v2/ccr-sessions/cse_123/mcp/weather_service",
      "headers": {
        "Authorization": "Bearer sk-ant-si-..."
      }
    }
  }
}
```

Tunnel Channel 名为 `sse` 或 `stdio` 也使用上述 HTTP 连接配置。工具权限与非连接扩展选项保留；
运行时地址和 Token 只进入最终配置，不写回 Agent Snapshot 或 Code Session 源声明。
`session_context` 通过鉴权后使用同一构建器和当前凭据返回配置，并设置 `Cache-Control: no-store`。

最终配置通过以下字段传给 `environment-manager`：

```json
{
  "mcp_config_file": {
    "path": "/tmp/managed-agent-mcp-config.json",
    "content": "...base64...",
    "mode": 384
  },
  "claude_code_args": {
    "mcp-config": "/tmp/managed-agent-mcp-config.json"
  }
}
```

`environment-manager` 已经会把 `claude_code_args` 展开成 Claude Code CLI 参数，因此不改变 v0 stdin schema，
也不要求 environment-manager 理解 Agent policy。MCP config file 保持 `0600`；Runner 只改写其中的 Tunnel
条目，并完整保留 payload 顶层 `mcp_servers`。Tunnel header 复用本次运行的 SessionIngressToken，与 worker/relay 共用 Session 身份，
由 Gateway 分别校验正数 worker epoch 和 MCP 目标权限。Runtime Gateway 按 Agent Snapshot 中的精确 server name 解析原始 URL 并执行网络策略，只允许 Tunnel
进入进程内 `TunnelInvoker`。普通 remote MCP 保留原始 URL，继续走 Sandbox HTTP(S) Proxy/MITM 与 Vault。

### 2.2 静态提示层

显式 `mcp_toolset.configs[]` 可以继续写进 MCP config 的 `tools` 配置，作为 Claude Code 启动时可见的静态提示：

```json
{
  "name": "get_weather",
  "enabled": true,
  "permission_policy": "always_allow"
}
```

Claude Code MCP config 的 `tools[].permission_policy` 使用 `always_allow` / `always_ask` 枚举；运行时 control response 使用 `allow` / `ask` / `deny` 决策值。两者在各自的序列化边界映射。

这层只能作为优化，不能作为最终权限裁决：

- `default_config.permission_policy` 适用于 server 下所有工具，包括 session 启动时尚未枚举的 MCP tool。
- Claude Code `--allowed-tools` 需要具体工具名，例如 `mcp__weather_service__get_weather`，无法完整表达“这个 MCP server 的所有当前和未来工具都按 default policy 处理”。
- 启动参数可能和运行时事件存在版本差异，最终行为必须以 server 端 agent snapshot 为准。

可选优化：对显式 `configs[]` 中的 allow/deny tool 生成 `allowed-tools` / `disallowed-tools`，减少 Claude Code prompt 次数。但即使做了该优化，runtime permission handler 仍是最终裁决者。

### 2.3 运行时权限层

Claude Code 执行工具前发出内部事件：

```json
{
  "type": "control_request",
  "request_id": "req_...",
  "request": {
    "subtype": "can_use_tool",
    "tool_name": "mcp__weather_service__get_weather",
    "tool_use_id": "tool_...",
    "input": { "location": "Beijing" }
  }
}
```

`claude-api-server` 必须在 worker batch endpoint 和单事件 endpoint 中统一处理该事件：

- 直接解析 `control_request`，不保存私有 outbound event log。
- 调用统一 permission handler 计算 effective policy。
- `can_use_tool` 对 `allow` / `ask` / `deny` 都先发布同一扁平工具事件；模型代理也会补发无需权限回调的自动允许调用，事件 ID 相同以保证去重。
- 非法 JSON 在 Worker 的参数校验阶段失败，不会进入 `can_use_tool`。模型代理保留这类内置工具的 ID、名称和原始 input，包装成 `__unparsedToolInput: {raw, len}`，在模型 end 前发布 `agent.tool_use`；之后接收 Worker 的错误 `agent.tool_result`。两者使用同一 provider tool ID 派生的公开 `sevt_...` ID。调用标记 `evaluated_permission=deny`，不制造策略 `evaluation` 或等待确认请求。这里的 deny 表示参数被拒绝，不表示已执行权限策略。assistant 工具块仍不投影，避免重复事件；此兼容分支仅覆盖内置工具，不覆盖 custom/MCP。
- 对 `allow` / `deny` 再生成 inbound `control_response`，响应 UUID 由原始 `request_id` 稳定派生以保证重试幂等。
- 对 `ask` 将后续确认所需的 provider tool id、`request_id`、`input` 和 thread 信息按 public event id 分别保存在 Code Session 私有 worker metadata，等待客户端发送确认事件。

---

## 3. Effective Policy 模型

内部派生类型：

```ts
type ResolvedToolPermission = "allow" | "ask" | "deny";

type ToolIdentity =
  | { kind: "mcp"; serverName: string; toolName: string }
  | { kind: "agent_toolset"; toolName: string }
  | { kind: "unknown"; toolName: string };
```

### 3.1 Tool identity

MCP tool 按 Claude Code 工具名解析：

```text
mcp__<server>__<tool>
```

例如：

```text
mcp__weather_service__get_weather
=> serverName = weather_service
=> toolName = get_weather
```

API 允许 server name 使用 `A-Za-z0-9_.-`。已核对的 Claude Code `2.1.251` 会把其中的 `.`
替换为 `_`，所以配置名 `tunnel_<id>.main` 在权限请求中表现为 `mcp__tunnel_<id>_main__<tool>`。
不能直接拿运行时名查 `mcp_server_name`，也不能只按第一个 `__` 切分：连续点会变成连续下划线。

权限边界从当前 session snapshot 的 `mcp_servers[].name` 与 `mcp_toolset.mcp_server_name` 收集
已声明 server，以完整的原名或运行时前缀匹配。只有唯一匹配才恢复配置中的 server name 并计算
权限；未知名、归一化重名或多个 server 前缀都能匹配时保持 `ask`，不让精确拼写优先取得另一方
的 allow。缺少 toolset 的 server 也参与歧义检查；只含 toolset 的旧 snapshot 继续可用。

工具后缀完整保留（包括 `__`），单工具覆盖仍按原有精确名称匹配。公开的 `agent.mcp_tool_use`
使用恢复后的配置 server name，Worker `request_id`、原始工具名与确认关联保持不变。此转换只用于
权限身份识别，不改写 Agent Snapshot、Tunnel 地址或 Runtime Gateway 的精确路由名。

agent toolset 的工具名需要归一化到 Managed Agents 配置使用的名字。建议建立显式映射，避免大小写或 Claude Code 内部命名差异造成误判：

| Managed Agent name | Claude Code tool name examples |
| ------------------ | ------------------------------ |
| `bash`             | `Bash`                         |
| `edit`             | `Edit`                         |
| `read`             | `Read`                         |
| `write`            | `Write`                        |
| `glob`             | `Glob`                         |
| `grep`             | `Grep`                         |
| `web_fetch`        | `WebFetch`                     |

`WebSearch` / `web_search` 归一化为内置 `web_search`，`WebFetch` / `web_fetch` 归一化为 `web_fetch`。按各自的 Agent 工具配置和 toolset 默认权限计算 allow/ask/deny；缺省遵循现有 enabled + always_allow，显式禁用仍为 deny。Brain 向模型注册小写名称，并把实际网络请求交给 oma-server。外部 self-hosted Worker 经 can_use_tool 发起调用时，继续沿用既有外部执行确认路径。

无法识别的工具按 `unknown` 处理。`unknown` 不应被默认放行；除非后续有明确产品决策，默认按 `ask` 或 deny-safe 策略处理。

### 3.2 Policy 解析优先级

MCP tool：

1. 根据 snapshot 中的 server 声明唯一解析 `mcp__<server>__<tool>`；无法唯一归属时返回 ask。
2. 在 agent snapshot 的 `tools[]` 中找到 `type=mcp_toolset` 且 `mcp_server_name=<server>` 的 toolset。
3. 如果存在 `configs[]` 且 `name=<tool>`，使用该 config。
4. 否则使用该 toolset 的 `default_config`。
5. 如果缺少 toolset，按 MCP 默认 `always_ask` 兼容旧 snapshot。

agent toolset：

1. 归一化 Claude Code tool name 到 Managed Agent tool name。
2. 找到 `type=agent_toolset_20260401` 的 toolset。
3. 如果存在 `configs[]` 且 `name=<tool>`，使用该 config。
4. 否则若工具是 `ask_user_question`，返回 deny；其余工具使用 `default_config`。
5. 如果缺少 agent toolset，`ask_user_question` 仍 deny，其余工具按默认 `always_allow` 兼容既有 agent。

最终映射：

| Managed Agent effective config        | Runtime permission    |
| ------------------------------------- | --------------------- |
| `enabled=false`                       | `deny`                |
| `permission_policy.type=always_allow` | `allow`               |
| `permission_policy.type=always_ask`   | `ask`                 |
| 缺失或无法解析                        | `ask`，并记录诊断日志 |

`enabled=false` 优先级高于 permission policy。也就是说，即使 policy 是 `always_allow`，只要 tool 被禁用，运行时也必须 deny。

---

## 4. 事件桥接

### 4.1 `always_allow`

当 permission handler 解析为 `allow`：

1. 不公开内部 `control_request`；先发布 `evaluated_permission=allow` 的扁平 canonical tool-use event。
2. 生成 inbound `control_response`：

```json
{
  "type": "control_response",
  "response": {
    "subtype": "success",
    "request_id": "req_...",
    "response": {
      "behavior": "allow",
      "toolUseID": "tool_...",
      "updatedInput": { "location": "Beijing" }
    }
  }
}
```

3. inbound event source 使用 `auto-approve`。
4. duplicate worker event 不重复写入 control response。

### 4.2 `enabled=false`

当 permission handler 解析为 `deny`：

1. 不公开内部 `control_request`；先发布 `evaluated_permission=deny` 的扁平 canonical tool-use event。
2. 生成 inbound `control_response`，`behavior` 为 `deny`。
3. 如果 Claude Code control protocol 需要 message 字段，使用稳定、非敏感文案，例如 `Tool is disabled by the agent permission policy.`
4. 只持久化需要投递给 worker 的 inbound `control_response`；原始 `control_request` 不落库。

### 4.3 `always_ask`

当 permission handler 解析为 `ask`：

1. 不自动发送 Claude Code `control_response`。
2. 将该阻塞请求投影成 Managed Agents public event 契约：
   - `agent.tool_use` 或 `agent.mcp_tool_use` 带 `evaluated_permission=ask`。
   - 一次正常工具调用只产生一条 public tool use 事件；assistant `tool_use` block 不做 public 投影。非法 JSON 在权限请求之前被拒绝时，由模型代理生成拒绝调用事件，不进入 `requires_action`。
   - public event 只保留 `id`、`type`、`name`、`input`、`evaluated_permission`、`processed_at` 及可选 thread/MCP 字段，不公开 provider tool id、worker `request_id`、`content` 或 `message`。
   - 事件 id 由 `code_session_id + provider tool id` 稳定派生；provider tool id、`request_id`、原始 input 和 thread 信息只保存在 Code Session 私有 worker metadata。
   - session 进入 idle / requires_action 状态。
   - `stop_reason.event_ids` 包含阻塞 tool use public event 的 `id`，例如 `agent.tool_use.id` 或 `agent.mcp_tool_use.id`（`sevt_...`），不是 Claude Code worker `request.tool_use_id`。
   - `stop_reason` 遵循 SDK union shape，只包含官方字段 `type` / `event_ids`；public status 不返回 `requires_action_details`。
3. 等待 API client 使用 `stop_reason.event_ids` 中的 public event id 发送：

```json
{
  "type": "user.tool_confirmation",
  "tool_use_id": "sevt_...",
  "result": "allow"
}
```

4. 收到 confirmation 后，server 以 public event id 从私有 worker metadata 恢复 provider tool id、`request_id`、原始 input 和 thread 信息，再生成 Claude Code inbound `control_response`：
   - `result=allow` -> `behavior=allow`，`updatedInput` 保持原始 `request.input`。
   - `result=deny` -> `behavior=deny`，携带 `deny_message`。
5. 子线程工具确认使用相同语义：cross-post 到 primary 的阻塞 public event 带 `session_thread_id`，`stop_reason.event_ids` 指向该 public event id；server 把私有映射中的 `session_thread_id` 保留到 worker `control_response`。
6. `user.tool_confirmation` 本身保留为 public session event，用于审计和 Session Detail 只读回放。

`AskUserQuestion` 按 custom tool 合同发布 `agent.custom_tool_use`；客户端使用同一个 public event id 发送 `user.custom_tool_result`，将答案对象编码为单个 text content block。server 从私有映射恢复调用身份，通过 `control_response.externalResult` 回传 `content` / `isError`。答案采用 DeepSeek 的 `{answers:[{id,selected,custom?}]}`，不再兼容旧 Claude Code 问卷。不扩展 `user.tool_confirmation` 的 `updated_input` 或 `answers` 字段。

### 4.4 Batch 与单事件一致性

Claude Code 可能通过 `/worker/events` batch endpoint 上报 `can_use_tool`。因此 permission handler 不能只挂在单事件 `appendWorkerEvent` 路径上。

要求：

- `AppendWorkerOutputEventsForEpoch` 和 `appendWorkerEvent` 处理 `control_request / can_use_tool` 时调用同一逻辑。
- 对重复 `control_request` 必须保持幂等，不重复写入 auto response 或 public tool event。
- `control_request`、`control_response`、`control_cancel_request` 仍是内部协议事件，默认不泄漏到 public session events。

---

## 5. 与 Claude Code CLI 参数的关系

本设计保留 `claude_code_args["mcp-config"]` 作为必需启动参数。其他 Claude Code 权限参数只作为可选优化或诊断手段。

| Claude Code 参数                      | 设计定位                                                                     |
| ------------------------------------- | ---------------------------------------------------------------------------- |
| `--mcp-config`                        | 必需，用于加载 Managed Agent MCP servers。                                   |
| `--allowed-tools`                     | 可选优化，只适合显式已知 allow tools。                                       |
| `--disallowed-tools`                  | 可选优化，只适合显式已知 disabled tools。                                    |
| `--permission-mode dontAsk`           | 不用于 Managed Agents 默认实现，会把 ask 变成自动 deny，不符合确认事件契约。 |
| `--permission-mode bypassPermissions` | 仅限本地排障，不作为 `always_allow` 的产品实现。                             |

原因：

- Managed Agents 的 `always_ask` 需要公开等待确认事件，而不是让 Claude Code 自己在容器内交互式询问。
- Managed Agents 的 `default_config` 是 server 级产品语义，必须由 server 端按 agent snapshot 决定。
- CLI 参数是启动配置，无法可靠替代运行时事件桥接、审计和 API confirmation 流程。

---

## 6. 实现边界

新增 Code Session 专用的 `/v2/ccr-sessions/{code_session_id}/mcp/{server_name}` Runtime Gateway，不修改 `environment-manager`。

实现应集中在 `claude-api-server`：

- Managed Agent 准备阶段只保存 MCP 源声明；Runner 在取得当前 Code Session identity 后分别构建普通 MCP 与 Tunnel MCP，再生成 MCP config file 和 `claude_code_args["mcp-config"]`。普通 SSE 保持 SSE，Tunnel 的 `sse` Channel 使用 HTTP；恢复时使用新凭据，持久化源配置保持原样。
- Code Session handler 负责 SessionIngressToken 的 JWT/path/正数 epoch 绑定；加载边界通过 `ParseMCPProxyPolicy` 一次性把 Agent Snapshot 的 server name → exact URL 与 Environment host/port policy 编译为单一授权对象。named Runtime Gateway 授权后只执行 TunnelInvoker；普通 MCP 使用 query-based proxy、拨号期 SSRF 防护和 Vault 凭据注入。
- Code session service 新增 policy-aware permission handler。
- Session events 接收 `user.tool_confirmation` / `user.custom_tool_result` 后，从 Code Session 私有 worker metadata 恢复生成 Claude Code `control_response` 所需的请求上下文。
- 日志只记录 tool name、server name、resolved permission、code session id、request id 等诊断字段；不要记录 secret、header value 或完整 tool input。

非目标：

- 不把所有 session 改成 `bypassPermissions`。
- 不改变 public Managed Agents API 字段。
- 不要求 `environment-manager` 理解 Managed Agent permission policy。
- 不要求启动前枚举 MCP server 的全部 tools。

---

## 7. 测试与验收

### 7.1 Effective policy 单元测试

覆盖：

- MCP `configs[]` 覆盖 `default_config`。
- MCP `default_config=always_allow` 且 `configs=[]` 自动 allow。
- MCP 带点、连续点及开头点的 server name 能恢复到 snapshot 声明，兼容保留原名的 Worker。
- 归一化重名、重叠 server 前缀、未知 server 与空工具后缀不自动放行；无 toolset 的声明也参与检查。
- MCP 无 toolset 的旧 snapshot 默认 ask。
- MCP `enabled=false` 自动 deny。
- agent toolset 默认 allow。
- 新 Agent 未显式配置 `ask_user_question` 时保持声明数组不被改写，运行时仍按 deny 处理；显式开启时保留用户配置。
- 已有 snapshot 未声明 `ask_user_question` 时运行时 deny；显式 allow/ask 配置仍按 config 生效。
- agent toolset 单工具 config 可覆盖为 ask 或 deny。
- 无法解析的 tool name 默认 ask，并产生诊断日志。

### 7.2 Code session 测试

覆盖：

- batch `/worker/events` 中的 `can_use_tool` 会进入 permission handler。
- 单事件 worker append 路径和 batch 路径行为一致。
- worker `result.stop_reason` 为字符串时，public `session.status_idle.stop_reason` 会规范化为 SDK 对象 union，例如 `{ "type": "end_turn" }`。
- `always_allow` 生成 inbound `control_response`，source 为 `auto-approve`。
- 带点 Tunnel 名和连续点 server 名生成 allow 回应且不产生 requires_action，public event 保留配置名。
- duplicate worker event 不重复生成 auto response。
- ephemeral 与隐藏 worker output 不落库；durable public output 依靠稳定 public event ID 去重。
- `always_ask` 不 auto approve。
- `enabled=false` 生成 deny response。
- internal `control_request` 不出现在 public session events。
- `always_ask` 生成的 `session.status_idle.stop_reason` 遵循 SDK union shape，`event_ids` 包含阻塞 `agent.tool_use` / `agent.mcp_tool_use` 的 public event id，public status 不含 `requires_action_details`。
- assistant 原始 `tool_use` 不做 public 投影；`can_use_tool` 产生唯一扁平 tool-use event，`stop_reason.event_ids` 指向这条事件，用该 id 发送 confirmation 仍能生成 Claude Code `control_response`。
- tool result 的关联 ID 会从 provider tool id 转换为对应 public event id，public 响应不出现 provider tool id 或 worker `request_id`。
- `AskUserQuestion` 使用 `agent.custom_tool_use` / `user.custom_tool_result` 并通过 `externalResult` 回传结果。

### 7.3 Confirmation 测试

覆盖：

- `always_ask` tool call 暂停后，用 `stop_reason.event_ids` 中的 public event id 发送 `user.tool_confirmation(result=allow)` 会生成 Claude Code allow response。
- 用 public event id 发送 `user.tool_confirmation(result=deny, deny_message=...)` 会生成 Claude Code deny response。
- subagent cross-post 的 permission request 能通过 public blocking event id 路由回原 code session，并在 worker response 中保留 `session_thread_id`。

### 7.4 集成验收

使用以下 agent 配置新建 session：

```yaml
name: MyMcpTest
model:
  id: claude-sonnet-4-6
mcp_servers:
  - name: weather_service
    type: url
    url: http://host.docker.internal:39090/mcp
tools:
  - type: agent_toolset_20260401
    default_config:
      enabled: true
      permission_policy:
        type: always_allow
  - type: mcp_toolset
    mcp_server_name: weather_service
    configs: []
    default_config:
      enabled: true
      permission_policy:
        type: always_allow
```

期望：

- 新 session 的 agent snapshot 包含 `weather_service` 和 `mcp_toolset`。
- 当 `weather_service` 是 Tunnel 时，`/tmp/managed-agent-mcp-config.json` 中只有该条目被改为 named Runtime Gateway，并附加本次运行共用的 SessionIngressToken；普通 MCP 条目保持原始 URL。
- Claude Code init event 显示 MCP server connected。
- 调用 `mcp__weather_service__get_weather` 时不再卡在 permission prompt。
- 生成对应 auto `control_response` 并写入入站队列，不保存 `can_use_tool` outbound 日志。

再将 `mcp_toolset.default_config.permission_policy` 改为 `always_ask` 后新建 session，期望：

- session 暂停并公开等待确认。
- `session.status_idle.stop_reason.event_ids` 指向阻塞 tool use 的 public event id。
- `session.status_idle.stop_reason` 不包含 `tool_use_id`、`tool_name`、`request_id`、`session_thread_id` 等非 SDK 字段。
- 客户端用该 public event id 发送 `user.tool_confirmation` 后，Claude Code 继续执行。

---

## 8. 兼容性说明

已创建的 session/code session 使用创建时的 agent snapshot，不会自动跟随 agent 最新配置变化。验证权限配置修改时必须新建 session。

本次修复权限身份匹配，不迁移既有对话。`control_response` 能否在原任务完成前到达 Worker 属于
独立的入站投递修复；只修正权限决策，不能解除共享 `MaxAckPending=1` consumer 的循环等待。

旧 snapshot 中如果存在 `mcp_servers` 但缺少对应 `mcp_toolset`，按 MCP 默认 `always_ask` 处理，避免无意放行。

`user.tool_confirmation.tool_use_id` 只使用 `session.status_idle.stop_reason.event_ids` 中的 public event id；Claude Code worker `request.tool_use_id` 不属于 public 合同。

如果后续 Claude Code MCP config 正式支持 server-level default permission policy，可以把静态提示层扩展为写入该字段；runtime permission handler 仍应保留为最终裁决和审计路径。
