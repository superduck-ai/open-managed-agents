# Self-Hosted 环境协议、持久化凭证与跨平台沙箱执行器设计

## 1. 目标与边界

本文档定义 Open Managed Agents（OMA）自托管沙箱（`config.type == "self_hosted"`）的后端协议契约、持久化环境密钥体系、Work 租约状态机、隐含不变量及跨平台执行器边界。

核心架构收口为**单一协议、两个标准客户端**：

1. **官方未修改 `ant` CLI**：开发者不改一行官方代码，仅配置 `ANTHROPIC_BASE_URL` 与环境密钥（`sk-ant-oat01-...`），运行 `ant beta:worker poll`（含 `--on-work`）即可将本机接入 OMA，执行全部 6 大工具（`bash`、`read`、`write`、`edit`、`grep`、`glob`）。
2. **独立 Rust 执行器 `superduck-ai/environment-manager-rs`**：作为跨 macOS、Linux 容器、非 root 宿主机与第三方服务器的唯一受管沙箱执行器（仓库内不再维护临时 Go 客户端 `cmd/oma-local-sandbox` 与 `internal/localsandbox`），零入站监听端口，支持企业代理（`HTTPS_PROXY` / `NO_PROXY`）与自定义 PEM CA 根证书（`--ca-bundle` / `OMA_CA_BUNDLE` / `SSL_CERT_FILE`），以原生 OS 沙箱（macOS Seatbelt / Linux `bwrap`）与路径白名单守卫隔离执行。

---

## 2. 端到端协议与认证边界

### 2.1 凭证与路由矩阵

| 凭证类型 | 签发入口 | 允许访问的端点 | 明确禁止的越权行为 |
| --- | --- | --- | --- |
| Workspace API Key / Platform Session | Workspace 管理面 | `/v1/environments/{id}/keys`（`GET`/`POST`/`DELETE`）、`/api/oauth/organizations/{orgUuid}/environments/{id}/tokens`（`GET`/`POST`/`DELETE`）、`/v1/environments`、`/v1/sessions` | 调用 `/v1/environments/whoami`（返回 `403`） |
| Environment Key（`sk-ant-oat01-...`，SHA-256 持久化于 `environment_keys`） | `POST /v1/environments/{id}/keys` 或 `POST /api/oauth/organizations/{orgUuid}/environments/{id}/tokens` | `GET /v1/environments/whoami`、本环境的 `/v1/environments/{id}/work/poll`、`ack`、`heartbeat`、`stop` | 跨环境 `poll`（`404`/`403`）、跨环境读会话（`403`）、签发或吊销 Key（`401`/`403`）、归档/删除环境后继续认证（`401`） |
| Single-Session Work Token（`oma_work...`，源自 `work.secret` 的 Base64 JSON `{"sessions_token": "..."}`） | 创建 `self_hosted` 会话时全量签发；每次 `poll` 认领或 `reclaim` 原子轮换 | 仅限对应单个 `session_id` 的 `GET /v1/sessions/{id}`、`events`、`events/stream`、`POST /events`，以及对应单个 `work_id` 的 `heartbeat`、`stop` | 访问其他会话或环境、使用被 reclaim 轮换前的旧 token（立即 `401` fencing） |

> 变更要点：
> - 彻底移除 `internal/platformapi/platform_environment_tokens.go` 原有的进程内内存 stub，改为直接依赖持久化 `EnvironmentKeyStore`（由 `*db.DB` 实现），写入与吊销均落库至 PostgreSQL `environment_keys`。
> - `internal/db/environment_key_mapper.xml` 的 `FindAndTouchByHash` 强关联 `environments` 与 `workspaces`，要求 `env.deleted_at IS NULL AND env.archived_at IS NULL AND ws.archived_at IS NULL`，确保环境归档或删除瞬间所有既有环境 Key 立即失效。
> - `internal/sessions/environment_resources.go` 将 `work.secret` 签发条件从“仅挂载 `memory_store`”收口为**所有 `self_hosted` 会话一律签发**，保证任意自托管会话都拥有最小权限单会话 `oma_work` token 与 reclaim secret 轮换防脑裂保护。

### 2.2 全链路协议时序

```mermaid
sequenceDiagram
    autonumber
    participant Client as ant CLI / environment-manager-rs
    participant Proxy as 企业 HTTPS_PROXY + 自定义 CA (可选)
    participant OMA as OMA Server (/v1/*)
    participant PG as PostgreSQL (environment_keys / environment_work)

    Client->>Proxy: GET /v1/environments/whoami (Bearer env_key)
    Proxy->>OMA: CONNECT 隧道透传 (自定义 CA 校验证书)
    OMA->>PG: FindAndTouchByHash (校验未吊销/未归档)
    PG-->>OMA: org_uuid, workspace_uuid, environment_id
    OMA-->>Client: 200 {type:"environment_whoami", organization_uuid, environment_id}

    loop 零入站长轮询
        Client->>OMA: GET /v1/environments/{id}/work/poll?block_ms=...
        OMA->>PG: 事务内 ClaimForEnvironment / ReclaimExpiredForEnvironment + RotateSecret
        PG-->>OMA: work (state=queued, new secret) 或 null
        OMA-->>Client: 200 Work JSON 或 200 null
    end

    Client->>OMA: POST /v1/environments/{id}/work/{work_id}/ack (Bearer env_key)
    OMA->>PG: queued -> starting (清 claim_expires_at, 写 acknowledged_at)
    Client->>OMA: POST /v1/environments/{id}/work/{work_id}/heartbeat?expected_last_heartbeat=NO_HEARTBEAT (Bearer work_token)
    OMA->>PG: starting -> active (写 latest_heartbeat_at, lease_ttl_seconds)

    par SSE 订阅与定时补漏
        Client->>OMA: GET /v1/sessions/{sid}/events/stream (Bearer work_token)
        Client->>OMA: GET /v1/sessions/{sid}/events?order=asc (Bearer work_token)
    and 定时 CAS 续租
        Client->>OMA: POST /work/{work_id}/heartbeat?expected_last_heartbeat=<prev> (Bearer work_token)
    end

    Note over Client: 本地 ResultLedger 幂等校验 + PathGuard + 原生 OS 沙箱执行
    Client->>OMA: POST /v1/sessions/{sid}/events (user.tool_result, 空输出发送 content:[])
    Client->>OMA: POST /v1/environments/{id}/work/{work_id}/stop {"force":true} (Bearer work_token)
    OMA->>PG: -> stopped (不可逆终态)
```

---

## 3. Work 租约状态机与 Reclaim / Fencing 机制

```mermaid
stateDiagram-v2
    [*] --> queued: 创建 self_hosted session\n(全量签发 work.secret)
    queued --> queued: poll 认领 (设置 claim_expires_at)\n每次认领/超时重领原子轮换 work.secret
    queued --> starting: POST /work/{id}/ack\n(写入 acknowledged_at, 清空 claim_expires_at)
    starting --> active: 首个 POST /work/{id}/heartbeat\n(CAS: NO_HEARTBEAT)
    active --> active: 后续 POST /work/{id}/heartbeat\n(CAS: expected_last_heartbeat 严格匹配)
    starting --> queued: ReclaimExpiredForEnvironment\n(self_hosted 且超 60s 未发首次心跳)\n重置时间戳并轮换 work.secret
    active --> queued: ReclaimExpiredForEnvironment\n(self_hosted 且 latest_heartbeat_at 超 TTL)\n重置时间戳并轮换 work.secret
    queued --> stopping: stop(force=false)
    starting --> stopping: stop(force=false)
    active --> stopping: stop(force=false)
    queued --> stopped: stop(force=true)
    starting --> stopped: stop(force=true)
    active --> stopped: stop(force=true)
    stopping --> stopped: stop(force=true)
    stopped --> stopped: 终态不可逆\nstop(force=false) 保持 stopped\nheartbeat 返回 lease_extended=false
```

---

## 4. 隐含不变量清单与实测反例根因修复

### 4.1 隐含不变量与验证载体

| 编号 | 领域 | 隐含不变量 | 验证方式 |
| --- | --- | --- | --- |
| INV-1 | `environment_keys` 鉴权 | 吊销 Key、归档环境或归档 Workspace 后，已有环境 Key 在下一次认证必须立即被拒绝（`401`），且禁止给已归档环境签发新 Key（`400`） | `internal/environments/work_lease_formal_test.go` + `TestSelfHostedKeysWhoamiAndAdversarialAuth` |
| INV-2 | `environment_keys` 作用域 | 环境 Key 严禁跨环境 `poll`、严禁跨环境读取会话、严禁签发/吊销其他 Key；Workspace API Key 严禁调用 `/v1/environments/whoami` | `TestSelfHostedKeysWhoamiAndAdversarialAuth` |
| INV-3 | Work 并发互斥 | 同一时刻针对同一条 `environment_work`，并发 `poll` 最多只有一个 Worker 成功认领；绝不出现两个活跃 Worker 同时持有有效 `work_token` | `TestWorkLeaseAndAuthFormalModelChecking`（16,000 步模型检查）+ `TestSelfHostedWorkLeaseConcurrencyReclaimAndFencing`（8 并发压测） |
| INV-4 | Work Reclaim & Fencing | 任何已 `ack`（`starting`）或运行中（`active`）的 `self_hosted` Worker 崩溃超时后必须可被新 Worker reclaim；每次认领/reclaim 必须原子轮换 `work.secret`，使旧 `work_token` 立即 401 失效，陈旧 CAS 心跳返回 412 | `TestWorkLeaseAndAuthFormalModelChecking` + `TestRealKill9CrashReclaimAndNetworkReplay` |
| INV-5 | Work 终态单调性 | `stopped` 是不可逆终态：`stop(force=false)` 不得将 `stopped` 逆转回 `stopping`；`stopping`/`stopped` 下的 `heartbeat` 必须返回 `lease_extended=false` 且不得修改时间戳或状态 | `TestWorkLeaseAndAuthFormalModelChecking` + `TestWorkLeaseCounterexampleRegressions` |
| INV-6 | 工具执行幂等 | 同一 `tool_use_id` 在断网重放或 `kill -9` 强杀后由新 Worker reclaim 接管时，若本地原子 `ResultLedger` 已记录完成结果则直接复用回传，若记录 `started` 则拒绝重复执行副作用 | `tests/self_hosted_security_and_proxy_test.rs` + `TestRealKill9CrashReclaimAndNetworkReplay` |
| INV-7 | 沙箱隔离与零泄露 | 默认策略严禁授予 `~` 写权限；`PathGuard` 经逐级 `canonicalize` 拦截 `..` 与符号链接逃逸、`:ro` 写入及 `~/.ssh` 等敏感读取；原生 OS 沙箱（Seatbelt / `bwrap`）与环境变量白名单阻断子进程越界写与凭据泄露；进程保持零入站 TCP 监听端口 | `tests/self_hosted_security_and_proxy_test.rs`（含 `proptest` 属性测试）+ `TestRealEnvironmentManagerRustBinaryAndCorporateProxy` |

### 4.2 通过形式化检查与黑盒实测挖出并根因修复的 7 条真实生产反例

1. **`Stop` SQL 逆转终态**：原 `environment_work_mapper.xml` 的 `Stop` 允许 `stopped` 被 `force=false` 改写为 `stopping` 并清除 `stopped_at` -> 根因修复 SQL 保持 `stopped` 不可逆且保留首次 `stopped_at`。
2. **`Heartbeat` 污染终态与缺失时间戳**：原 `Heartbeat` SQL 在 `stopping`/`stopped` 仍更新 `latest_heartbeat_at`，且从 `queued` 直转 `active` 时未补全 `acknowledged_at`/`started_at` -> 根因修复 `HeartbeatEnvironmentWork` 对终态只读返回 `LeaseExtended=false`，SQL 同步补齐时间戳并清空 `claim_expires_at`。
3. **崩溃 Worker 永不回收**：原 `ClaimForEnvironment` 仅认领 `queued` 行，已 `ack` 或 `active` 的 `self_hosted` Worker 被强杀后永不恢复 -> 根因新增 `ReclaimExpiredForEnvironment` 与事务化回收重置。
4. **并发重领脑裂（形式化检查 `seed=29` 捕获）**：`queued` claim 超时重新认领若不轮换 `work.secret`，旧 Worker 会在新 Worker `ack` 后继续持同一 `work_token` 并发写入 -> 根因在 `PollEnvironmentWork` 每次认领/重领/reclaim 时原子调用 `RotateSecret`。
5. **普通 `self_hosted` 会话缺失 `work.secret`**：原 `selfHostedMemoryCredentialRequired` 仅在挂载 `memory_store` 时签发 `work.secret` -> 根因收口为 `selfHostedWorkCredentialRequired`，所有 `self_hosted` 会话一律签发。
6. **空输出 `user.tool_result` 触发 400 死循环**：静默命令（如重定向写入）无 stdout/stderr 时，Rust 执行器发送 `content: [{"type":"text","text":""}]` 违反 `validateContentBlocks` 非空文本契约 -> 根因修改 `build_tool_result_event` 在空输出时发送 `content: []`。
7. **空队列 `200 null\n` 与无 `rg` 宿主机故障**：`environment-manager-rs` 原 `poller.rs` 仅严格比对 `b"null"`（未裁剪 Go `json.Encoder` 末尾换行 `\n` 且未处理 `204`），同时 `mcp-server` 的 `grep`/`glob` 硬依赖外部 `rg` 二进制 -> 根因修复 `poller.rs` 使用 `trim_ascii()` 并兼容 `204`，为 `grep`/`glob` 补充纯 Rust 零外部依赖降级引擎。

---

## 5. 验收与回归入口

- **OMA 形式化模型检查与单元测试**：
  ```bash
  go test -race -count=1 ./internal/db ./internal/environments ./internal/platformapi ./internal/api ./internal/sessions
  ```
- **OMA 全栈黑盒契约与对抗测试（真实未修改 `ant` + 真实编译 `environment-manager-rs` + PostgreSQL 17）**：
  ```bash
  TEST_MIGRATION_DATABASE_URL="postgres://..." \
  OMA_ENV_MANAGER_BIN="/path/to/environment-manager" \
  go test -tags integration -v -count=1 ./internal/api \
    -run "TestSelfHosted|TestRealUnmodifiedAntCLI|TestRealEnvironmentManagerRustBinary|TestRealKill9CrashReclaim"
  ```
- **`environment-manager-rs` 跨平台安全、代理与属性测试**：
  ```bash
  cargo test --test self_hosted_security_and_proxy_test
  ```
