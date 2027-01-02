# Brain Worker 领取（替代 NATS 任务派发）

状态：已实现。运行时概要见 `brain-runtime.md`“启动与多节点恢复”，执行端配置见 `oma-brain-dsh/README.md`。

## 背景与问题

此前的 Brain 启动链路为：Runner 领取 Environment Work → 创建或恢复 Code Session（轮换凭据和 epoch）→ 向 JetStream `OMA_BRAIN_TASKS` 发布携带凭据的任务 → 任一 DSH 进程通过共享 durable consumer `oma_brain` 拉取并准入，完成后 ACK。

这条链路存在两个任务队列：PostgreSQL 中的 `environment_work` 与 JetStream 中的任务消息。两者各自维护超时与归属，判断“任务归谁”的依据并不一致：

| 时钟 | 位置 | 值 |
| --- | --- | --- |
| Work 恢复判定 | `EnvironmentWorkMapper.ClaimNext` | `updated_at` 超过 60 秒 |
| 任务消息保留 | `OMA_BRAIN_TASKS` `MaxAge` | 60 秒，从发布起算 |
| 未确认重投 | consumer `ack_wait` | 60 秒 |
| CCR worker 租约 | `codeSessionWorkerLeaseTTL` + grace | 60 + 10 秒 |

由此产生的问题：

- **崩溃后消息不重投**：`ack_wait` 等于 `MaxAge`，DSH 在准入中崩溃或停机时，消息在重投前已过期，只能等 Work 恢复兜底。
- **同一 epoch 可能被两个进程执行**：`message.ack()` 不确认送达，ACK 丢失后另一进程可以用同一份凭据注册；`worker/register` 允许同一 epoch 重复注册。
- **容量无背压**：满载进程仍拉取任务后 `nak`，累计投递次数，最终被 `term`。
- **凭据落盘**：ingress/model token 以明文写入 JetStream 文件存储的多副本。

调参只能缓解，不能消除双队列带来的不一致。

## 目标与非目标

目标：

- 任务归属只有一个事实来源（PostgreSQL `code_sessions` 行）。
- 同一时刻至多一个 DSH 进程持有某 Code Session 的有效凭据。
- 领取由 DSH 按空闲容量主动发起，满载即停止领取。
- 进程崩溃后，Code Session 在租约过期后可被其他进程重新领取，不依赖消息重投。
- 凭据只经过 HTTPS 响应，不进入消息中间件。

非目标：

- 不改变 Runner 的沙箱准备、vault、memory、skill 解析和 Code Session 创建流程。
- 不改变 CCRv2 的输入投递、事件持久化、工具审批和心跳协议。
- 不做推送式调度（后端为指定 DSH 节点分配任务）。
- 不改变非 `claim` transport（沙箱内 worker）的租约时长。

## 方案概述

Runner 把 Code Session 标记为“需要执行端”。用户消息发布成功后也会设置这个标记。DSH 通过 HTTP 长轮询领取：一次领取在同一事务中锁定一行、推进 epoch、签发新凭据并记录领取者。凭据只返回给这一个领取者，因此同一 epoch 天然只有一个持有方。注册成功后，领取转为 CCR worker 租约，由现有心跳续约；`claim` transport 的租约为 20 秒加 10 秒宽限，租约和宽限都过去后即可再次领取。

```mermaid
sequenceDiagram
    participant R as Go Runner
    participant DB as PostgreSQL
    participant API as OMA API
    participant D as DSH 进程
    R->>DB: 准备沙箱与 Code Session（不变）
    R->>DB: 置位 worker_claim_requested_at
    R-->>API: Core NATS oma.brain.work.available 唤醒各实例的长轮询（无数据，可丢失）
    loop 存在空闲槽位
        D->>API: POST /v1/code/brain/claims (block_ms, X-Worker-ID)
        API->>DB: SKIP LOCKED 选一行，epoch+1，写领取者与期限，替换 token hash
        API-->>D: session_id, worker_epoch, ingress_token, model_token
    end
    D->>API: worker/register（epoch 与 JWT 一致）
    API->>DB: 设置租约，清除 requested 标记
    D->>API: GET /v2/sessions/{id}、恢复私有事件、连接 worker 事件流
    API->>DB: 上报 running 或 requires_action 后重置领取失败计数
    loop 运行中
        D->>API: worker/heartbeat 续约
    end
    Note over D,DB: 崩溃 → 租约过期 → 若公共 Session 仍 running，可再次领取；新领取 epoch+1，旧凭据被拒绝
```

## 数据模型

新增 goose migration `00083_add_code_session_worker_claims.sql`，在 `code_sessions` 上增加列，不新建表、不建外键：

| 列 | 类型 | 含义 |
| --- | --- | --- |
| `worker_claim_requested_at` | `timestamptz null` | 派发、发布输入或周期恢复后请求执行端的时间，注册或执行取得进展后清空 |
| `worker_claim_is_recovery` | `boolean not null default false` | 标记当前 `worker_claim_requested_at` 是否由 `BrainClaimReaper` 恢复回填（迁移 `00209_code_sessions_claim_recovery_flag.sql`）；新输入到达时置 `false`，`ResetExhausted` 仅在为 `true` 时清除恢复标记并保留新鲜用户输入 |
| `worker_claimed_by` | `text null` | 最近一次领取者的 `X-Worker-ID`，用于释放校验和区分耗尽保持期 |
| `worker_claim_expires_at` | `timestamptz null` | 领取期限；注册前保护该行不被他人领取 |
| `worker_claim_attempts` | `integer not null default 0` | 连续没有执行进展的领取次数 |
| `worker_claim_trace_parent` | `text null` | 首次请求执行端时 Runner 的 W3C `traceparent`（migration `00111_code_session_worker_claim_trace.sql`）；仅随带 requested 标记的领取下发，用于把 DSH 回调 link 到派发 span |

部署新服务前按顺序应用迁移 `00187_session_input_claim_exhaustion.sql`、`00190_session_events_control_claim_indexes.sql` 与 `00207`–`00209`。从主分支升级时，新增的 `session_events.claim_exhausted` 与 `code_sessions.worker_claim_is_recovery` 默认为 `false`；`00190` 为 `session_events` 补充控制回复（`session_events_control_reply_lookup_idx`）与中断（`session_events_interrupt_lookup_idx`）的部分索引，供周期恢复任务 `BrainClaimReaper` 的孤立 `requires_action` 分支按索引匹配主/子线程回答、回复类型、事件顺序与中断作用域，避免扫描触发全表扫描。`00207` 与 `00208` 以 `-- +goose NO TRANSACTION` 并发建索引并在 `DO $$` 中校验 `pg_index.indisvalid`，防止中断后的无效索引被记录为升级成功。该标记只用于判断待处理输入是否阻止会话结束，不能代替 Worker 写入的 `processed_at`。

部分索引（迁移 `00207_code_sessions_claim_queue_v2_idx.sql` 与 `00208_code_sessions_claim_reaper_v1_idx.sql`）：

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS code_sessions_claim_queue_v2_idx
    ON code_sessions (worker_claim_requested_at ASC, uuid ASC)
    WHERE deleted_at IS NULL
      AND status = 'active'
      AND worker_claim_requested_at IS NOT NULL
      AND metadata #>> '{config,worker_transport}' = 'claim';

CREATE INDEX CONCURRENTLY IF NOT EXISTS code_sessions_claim_reaper_v1_idx
    ON code_sessions (worker_lease_expires_at ASC NULLS FIRST, uuid ASC)
    WHERE deleted_at IS NULL
      AND status = 'active'
      AND worker_claim_requested_at IS NULL
      AND worker_status IN ('running', 'requires_action')
      AND metadata #>> '{config,worker_transport}' = 'claim';
```

热路径 `LockNextClaimable` 只认领 `worker_claim_requested_at IS NOT NULL` 的排队会话，沿 `code_sessions_claim_queue_v2_idx` 按 `(worker_claim_requested_at ASC, uuid ASC)` 顺序扫描；租约过期恢复（命中 `sessions_live_status_v1_idx`）与孤立 `requires_action` 恢复（命中 `code_sessions_claim_reaper_v1_idx`）通过互不相交的 `UNION ALL` 迁入 15s 单领导者 River 周期任务 `BrainClaimReaper`（`CodeSessionClaimMapper.RequeueRecoverable`，运行在独立 River 连接池并在 10s 预算内连续分批排空，每批独立提交）。命中后回填 `worker_claim_requested_at = NOW()`、`worker_claim_is_recovery = TRUE` 并清空 `worker_claim_trace_parent` 交回快路径认领，同时触发 `notifyBrainWork`；因此非显式请求触发的租约/孤儿恢复存在最多 15 秒的周期发现延迟。

`code_sessions.metadata.config.worker_transport` 取值 `claim`，由 Runner 在 brain 模式下写入（`internal/environments/runner.go` 中 `runtimeResources.workerTransport`），替代原来的 `nats`。

## 状态机

“领取状态”不单独存储，由现有列推导，所有转换都在锁定 `code_sessions` 行的事务内完成。

```mermaid
stateDiagram-v2
    [*] --> Requested: Runner DispatchWorker
    Idle --> Requested: 公共 Session 变为 running 且租约失效
    Requested --> Claimed: claim（epoch+1，签发凭据）
    Claimed --> Requested: 领取期限过期 / release（带退避）
    Claimed --> Registered: worker/register 成功
    Registered --> Connected: 打开事件流，初始 idle 保留 attempts
    Registered --> Requested: 租约过期且公共 Session running
    Connected --> Requested: 租约过期且公共 Session running
    Connected --> Backoff: 未开始执行且公共 Session 仍需运行，释放 idle
    Backoff --> Requested: 退避到期或新消息已投递
    Connected --> Idle: 租约过期且公共 Session 非 running
    Requested --> Failed: 领取时 attempts 已达上限
    Failed --> Idle: 发布 session.error 后重置 attempts
    Requested --> Terminated: Code Session 终止
    Connected --> Terminated: Code Session 终止
```

| 状态 | 判定 |
| --- | --- |
| Requested | `worker_claim_requested_at` 非空，或公共 Session `running`/`rescheduling` 且租约为空或已超过宽限期；同时领取期限为空或已过期 |
| Claimed | `worker_claim_expires_at > now()` 且 `worker_lease_expires_at` 为空 |
| Registered / Connected | `worker_lease_expires_at > now()`；Connected 另有 `connection_status = 'connected'` |
| Idle | 无 requested 标记、租约失效、公共 Session 非 `running` |

可领取条件（全部满足）：

1. `cs.status = 'active'`、`cs.deleted_at is null`、`worker_transport = 'claim'`，且关联的公共 Session 存在且未删除（`s.uuid IS NOT NULL`），两个析取分支都适用，公共会话已删除的行不会再消耗一次领取和凭据轮换。
2. `worker_claim_expires_at is null or worker_claim_expires_at <= now()`。
3. `worker_lease_expires_at is null or worker_lease_expires_at + 宽限期 < now()`。宽限期内旧进程的心跳仍会被接受（见 `RecordCodeSessionWorkerHeartbeat`），不能在这段时间内抢走会话。
4. 热路径认领要求 `worker_claim_requested_at IS NOT NULL`。无显式请求的恢复（关联公共 Session `status IN ('running', 'rescheduling') AND archived_at IS NULL`，或未归档空闲会话的孤儿待操作恢复状态：`s.status = 'idle' AND s.archived_at IS NULL`、元数据中不存在任何有效待审批请求且 `cs.worker_status = 'requires_action'` 或主线程最新状态仍为 `requires_action`）由 15s River 周期任务 `BrainClaimReaper` 回填 `worker_claim_requested_at = NOW()` 与 `worker_claim_is_recovery = TRUE` 后进入同一快路径队列。

第 4 条允许执行端崩溃后的会话在租约失效并经周期恢复（最迟 15s）后接管，也覆盖用户已提交 `AskUserQuestion`/工具确认回复或中断但原执行端离线、待审批键已清除而 `worker_status` 尚未收敛的孤儿场景。公共 Session 为 idle、存在有效待审批键且没有显式请求时保持休眠不可领取。快路径统一按 `(worker_claim_requested_at ASC, uuid ASC)` 排序；保护期内的会话不会被抢占。

## 接口

### 领取

`POST /v1/code/brain/claims?block_ms=25000`

- 鉴权：`Authorization: Bearer <brain fleet token>`。不走 `/v1/*` workspace API key 鉴权；服务端只保存 token hash，用常量时间比较。
- 请求头 `X-Worker-ID`：DSH 进程 UUID，必填，按外部输入修剪一次。
- 请求体：空对象。容量由 DSH 自行控制，一次请求最多领取一个。
- `block_ms`：0 到 30000。
- 响应：
  - `200`：`{"session_id","worker_epoch","ingress_token","model_token","claim_expires_at","trace_parent"}`，设置 `Cache-Control: no-store`。`trace_parent` 可省略：租约过期接管等没有 requested 标记的领取不复用旧派发 trace。
  - `204`：期限内无可领取任务。
  - `401`：fleet token 无效。
  - `400`：缺少 `X-Worker-ID` 或参数越界。

领取事务（`DB.ClaimNextCodeSession`，Mapper 为 `code_session_claim_mapper.xml`）在一个 Yourbatis transaction 内执行两步：

```sql
-- LockNextClaimable（快路径，仅扫 worker_claim_requested_at IS NOT NULL 部分索引）
SELECT cs.uuid, cs.external_id, cs.organization_uuid, cs.workspace_uuid, cs.session_external_id,
       cs.current_worker_epoch, cs.worker_claim_attempts, cs.worker_claim_requested_at,
       cs.worker_claim_trace_parent
FROM code_sessions cs
JOIN sessions s
  ON s.uuid = cs.session_uuid
 AND s.organization_uuid = cs.organization_uuid
 AND s.workspace_uuid = cs.workspace_uuid
 AND s.deleted_at IS NULL
WHERE cs.deleted_at IS NULL AND cs.status = 'active'
  AND cs.metadata #>> '{config,worker_transport}' = 'claim'
  AND cs.worker_claim_requested_at IS NOT NULL
  AND (cs.worker_claim_expires_at IS NULL OR cs.worker_claim_expires_at <= NOW())
  AND (cs.worker_lease_expires_at IS NULL
       OR cs.worker_lease_expires_at < NOW() - make_interval(secs => #{leaseGraceSeconds}))
ORDER BY cs.worker_claim_requested_at ASC, cs.uuid ASC
LIMIT 1
FOR UPDATE OF cs SKIP LOCKED;

-- Claim（attempts 未达上限时）
UPDATE code_sessions
SET current_worker_epoch = current_worker_epoch + 1,
    oauth_access_token_hash = #{params.OAuthAccessTokenHash,sensitive=true},
    worker_lease_expires_at = NULL, worker_registered_at = NULL, connection_status = 'disconnected', idle_since = NULL,
    worker_claimed_by = #{params.WorkerID}, worker_claim_expires_at = #{params.ClaimExpiresAt},
    worker_claim_attempts = worker_claim_attempts + 1, updated_at = NOW()
WHERE uuid = #{params.UUID}
RETURNING current_worker_epoch;
```

- 提交后由 `codesessions.Service.ClaimBrainWorker` 读取签发上下文并签发带 epoch 的 ingress JWT。model token 在事务前生成，事务内只写 hash。
- `worker_claim_attempts` 已达上限（5）时，事务改为 `HoldExhausted`：推进 epoch 并清空 `worker_claimed_by`，清空 requested 标记和已过期的租约（worker 注册后、事件流连接前崩溃时会残留非空的过期租约），把领取期限设为 1 分钟后，不返回凭据。推进 epoch 使仍卡在注册或打开会话中的旧领取者无法在失败公开后完成 register 或心跳，避免已宣告失败的会话被旧凭据重新挂上租约。`worker_claimed_by` 为空表示已经推进过，发布失败后再次进入 hold 时 epoch 不变，失败事件 ID 保持稳定。事务提交后服务发布 `session.error`（`retry_status: exhausted`）与 `session.status_idle(retries_exhausted)`，事件 ID 由 Code Session ID 和 hold 推进后的 epoch 稳定派生，重试发布不会重复；发布成功后 `ResetExhausted` 校验 epoch 与保持期一致且领取者为空，再把 attempts 归零并清空期限，未更新任何行时返回错误并记录告警。发布失败时 1 分钟后再次进入同一路径。无新请求时，公共会话变为 idle 后停止重领。一次长轮询最多连续处理 10 个耗尽的行，然后继续寻找可领取的行。
- 进入耗尽保持期时，服务端清除旧请求与恢复标记。失败事件发布和重置使用独立于领取或释放请求的上下文，在本次保持期结束时超时。保持期内到达的新输入设置 `worker_claim_requested_at` 并将 `worker_claim_is_recovery` 置 `false`；若失败发布超时后由 `BrainClaimReaper` 回填恢复标记（`worker_claim_is_recovery = true`）重入 hold，`ResetExhausted` 仅在 `worker_claim_is_recovery = true` 时清空 `worker_claim_requested_at`，从而确保无新输入的失败会话保持休眠，而保持期内到达的新鲜用户输入在 reset 后依然可被立即领取。
- 写入耗尽事件的事务先锁定公共会话，再锁定同一工作区和会话下的目标 Code Session。只有该行仍为 active、epoch 匹配、领取者为空、尝试次数大于零且保持期限非空时，才写入这批事件。重置后即使 epoch 尚未推进，迟到的发布也会跳过整批事件及随后的重置。
- 首次进入保持期或发生永久准入失败时，服务端在推进 epoch 的同一事务中，将主线程当时未处理的用户消息标记为 `claim_exhausted`。输入写入和耗尽处理共用 Code Session 行锁。同一 epoch 重试发布时不扩大标记范围。
- 如果保持期内有新消息落库，旧的 `session.error` 仍会写入，旧的 `session.status_idle(retries_exhausted)` 不再生效。即使注册清除了 requested 标记，Worker 在消费前崩溃，租约和宽限期结束后仍可按 running 状态接管。新消息处理前普通 result 不能关闭该轮，处理后旧消息不阻止会话回到 idle。
- 领取事务提交后若签发凭据时发现会话已不存在（例如刚被删除），本次视为未领到并继续扫描下一行，不返回 500。
- 领取期限为 30 秒，只需覆盖“领取 → 注册”的两次 HTTP 往返。注册后由租约保护归属。

长轮询等待不能沿用 `environments.pollWorkRoute` 每 50ms 查一次 DB 的做法：

- 处理器通过 worker event broker 的 `BrainWorkSignal` 订阅 Core NATS `oma.brain.work.available`（内存 broker 在进程内广播），收到通知或每 1 秒兜底时查询一次，直到 `block_ms` 到期；客户端断开时立即结束。单次 `ClaimNextCodeSession` 数据库认领通过进程内信号量（上限 4）抑制唤醒惊群，零等待探测（`block_ms=0`）拿不到槽位直接返回空，长轮询在剩余 `block_ms` 期限内等待，不阻塞耗尽事件发布。
- 每个等待中的领取循环约产生每秒 1 次查询。DSH 每个进程默认运行 `OMA_BRAIN_CLAIM_CONCURRENCY=4` 个循环，空闲时单进程约 4 QPS，容量按“进程数 × 并发数”估算。通知只用于缩短延迟，丢失不影响正确性。DSH 自身不连接 NATS。若数据库压力成为问题，可改为只保留一个长轮询循环，其余循环在收到唤醒或空槽位时再领取。

### 释放

`POST /v1/code/brain/claims/{code_session_id}/release`

- 鉴权同领取；请求体 `{"worker_epoch": N, "reason": "admission_failed" | "shutdown" | "idle" | "permanent"}`。
- 仅当 Code Session active、`current_worker_epoch = N` 且 `worker_claimed_by = X-Worker-ID` 时生效。注册前后都可以调用：清空租约、置 `connection_status = 'disconnected'`。`admission_failed` 与 `shutdown` 还把 `worker_claim_requested_at` 设为已有值或当前时间，使会话无论公共状态如何都能再被领取。
- `admission_failed` 把领取期限设为 `now() + min(5s × 2^(attempts-1), 5min)`；连续失败的退避依次为 5、10、20、40、80 秒，第 6 次领取进入耗尽分支，因此临时性故障约 155 秒（另加各次准入耗时）后才公开 `session.error`。
- `permanent` 用于重试也不会成功的失败（任务信封、`session_context` 或 assignment 校验失败）：`FailPermanently` 在同一条 UPDATE 中推进 epoch、清空 `worker_claimed_by`、租约与 requested 标记、把 attempts 提到上限并设置 1 分钟保持期，服务随即走与耗尽相同的发布与重置流程，用户几秒内即可看到 `session.error`。
- `shutdown` 立即可领取，并把 attempts 减一，不计为失败，同时通过 Core NATS 唤醒其他长轮询。DSH 本地容量竞争导致的放弃也使用 `shutdown`。
- DSH 关闭空闲会话或仅在工具确认/`AskUserQuestion` 等待中的会话（`parkedOnApproval`）时释放 `idle`。若本次注册后未开始执行、没有新请求且会话仍满足无请求可领取条件（包括公共会话 `running`/`rescheduling` 以及无待审批键的孤儿 `requires_action`/分裂 `running` 恢复），服务端按 5、10、20、40、80 秒退避，之后进入耗尽处理。存在有效待审批键的停靠会话与正常结束的会话清空租约，无新输入时不再领取。
- 新消息、用户提交的审批回复/问题回答及中断与释放按同一 Code Session 行锁排序。新请求先到时，释放看见新请求就跳过空转退避。释放先到时，新请求解除已注册、已释放、未开始且无旧请求的无进展退避（不限 `worker_status = 'idle'`，同样覆盖 `requires_action` 与分裂 `running`）。每次领取清空旧注册时间，避免把尚未注册的领取误判为空闲释放。活动租约、准入失败的退避及耗尽保持期继续生效。
- 有效 `retries_exhausted` 或 `terminated` 且已无任何线程待审批键时，持久化层清除 `worker_requires_action_details` 并把残留 `worker_status = 'requires_action'` 复位为 `'idle'`，避免耗尽或终止后的会话继续命中孤儿领取；普通工具结算不复位 `worker_status`。
- 不满足条件返回 `409`，DSH 只记录告警。

#### release 后旧事件流上的投递

release 不推进 epoch。DSH 退役时先关闭事件流再 release，但服务前若有延迟拆除上游连接的代理（如 service mesh sidecar），服务端看到的旧流仍会存活数十秒；这段时间内到达的新输入会被 epoch N 的旧流从 JetStream 拉走并写入已无人读取的连接，同时触发重新领取，epoch 推进为 N+1 后旧流在一秒校验间隔内退出。旧流拉走的消息此前只能等 consumer 首个 1 分钟重投窗口。

修复只在旧流退出时归还消息，不改变 release、epoch、租约、接管、宽限期、`FailPermanently` 与耗尽 hold/reset 的状态机：

- 流循环对每条拉到的消息先记录 ack subject，再做（按一秒间隔复用的）epoch 校验，因此因校验失败而被丢弃的那条也会被记录。
- 旧流退出时依次关闭订阅、标记该 epoch 断开，再以独立的五秒超时（`workerDeliveryTimeout`）调用 `ValidateCodeSessionWorkerEpoch`。返回 `ErrWorkerEpochMismatch` 时，对该连接记录过的所有 ack subject 发送 NAK，令 JetStream 立即重投给后续 epoch 的流；已 ACK 的消息由 JetStream 忽略 NAK。epoch 被取代后 ACK 映射与 delivery API 都会拒绝旧 epoch，这些消息只能靠重投。
- epoch 仍是 N（普通断线，worker 可能以同一 epoch 重连并确认）、Code Session 已不存在或校验失败时不 NAK，保持原有的超时重投；校验或 NAK 失败只记录 Warn。
- JetStream 订阅关闭时，读取协程已经 Fetch 但尚未交给流循环的消息会被直接 NAK。这条消息从未写给任何 worker，无条件归还是安全的。
- JetStream 按 stream 序号处理 NAK，不区分是第几次投递：若消息已按退避重投给新流、旧流之后才退出，旧 subject 的 NAK 会再触发一次投递。这只在旧流跨过首个 1 分钟重投窗口后才退出时出现，仍属于至少一次投递。内存 broker 的 ack subject 带投递序号，ACK 接受任一次投递的 subject，NAK 只作用于当前投递，旧投递的 NAK 被忽略。

代理在新领取之前就拆除旧连接（例如 release 后 Brain 被终止、暂无可用容量）时，旧流以 `client_closed` 退出且 epoch 仍为 N，已写出的消息仍等待首个 1 分钟重投窗口；该场景不在本次修复范围内。

```mermaid
sequenceDiagram
    participant DSH
    participant Proxy as 延迟拆连代理
    participant API as oma-server
    participant JS as JetStream
    DSH->>Proxy: 关闭 epoch N 事件流
    DSH->>API: release(idle, N)
    Note over Proxy,API: 上游连接仍存活，旧流继续拉取
    API->>JS: 新输入发布
    JS-->>API: 投递到 epoch N 旧流（写入无人读取的连接）
    DSH->>API: 领取，epoch 推进为 N+1，打开新流
    API->>API: 旧流一秒内校验失败并退出
    API->>API: 关闭订阅 → 标记断开 → 校验 epoch
    API->>JS: epoch 已被取代：对旧流拉取过的消息 NAK
    JS-->>API: 立即重投到后续 epoch 的流
```

### 现有接口的变化

- `worker/register`：在 `RegisterCodeSessionWorkerAtEpoch` 的同一事务内清空 `worker_claim_requested_at` 与 `worker_claim_expires_at`。其余行为不变；旧 epoch 仍按现有 fence 拒绝。
- Worker 本次显式上报 running 或 requires_action 时清除请求标记并重置尝试次数。仅注册、打开事件流或上报初始 idle 都保留尝试次数。仅更新 external_metadata 时，即使上一任 Worker 留下 requires_action，也不会因此清除新请求或重置尝试次数。
- `codesessions.Service.DispatchWorker(ctx, session, codeSessionID)`：由发布 JetStream 改为置位 `worker_claim_requested_at` 并发布无数据的 Core NATS 通知；Runner 在 `finishManagedAgentRuntime` 中传入公共 Session 与 Code Session ID。
- `EnvironmentWorkMapper.ClaimNext`：nats 恢复分支删除，只领取 queued Work；`claim` transport 的崩溃恢复完全由领取条件覆盖。
- 用户消息获得 PubAck 后，claim 模式在同一个行锁事务中登记请求，提交后通知等待中的 Brain。普通输入不触发沙箱续租。
- `workerevents`：删除 `PublishBrainTask` 与 `OMA_BRAIN_TASKS` stream，新增 `BrainWorkSignal`（JetStream broker 用 Core NATS，内存 broker 用进程内广播）。

## 租约时长

`claim` transport 使用独立的租约参数，其他 transport 保持 60 + 10 秒不变：

| 参数 | `claim` | 其他 transport |
| --- | --- | --- |
| 租约 TTL | 20 秒 | 60 秒 |
| 宽限期 | 10 秒 | 10 秒 |
| DSH 心跳间隔（`OMA_CCR_HEARTBEAT_INTERVAL_MS` 默认值） | 6 秒 | 20 秒 |
| 崩溃后最长不可领取时间 | 30 秒 | 70 秒 |

- 常量位于 `internal/codesessions/brain_dispatch.go`，默认值仍是 `ingress.go` 的 `codeSessionWorkerLeaseTTL`、`codeSessionWorkerLeaseGrace`。register 先用 `DB.GetCodeSessionWorkerTransport` 读取 `metadata.config.worker_transport`，再把 TTL 传给 `RegisterCodeSessionWorkerAtEpoch`；注册每次领取只发生一次，这次额外读取可以接受。heartbeat 不额外读取：`RecordCodeSessionWorkerHeartbeat` 接收 `WorkerLeasePolicy`，在原有的 `LockWorkerLeaseByExternalID … FOR UPDATE` 查询中一并取出 transport，再按策略决定 TTL 与宽限期。
- 领取 SQL 用同一宽限期判断租约是否失效，保证“心跳仍被接受”和“可被重新领取”两个判定互斥。
- DSH 心跳按固定节奏发送（下一拍在发出当前请求前就已排期，与请求耗时无关），间隔 6 秒、抖动 ±10%、请求超时 5 秒。上一次成功后若连续 2 拍失败，第 3 拍最晚在 19.8 秒内发出、24.8 秒内到达；即使已越过 20 秒租约，仍在 10 秒宽限内被接受并续约。会话只有在租约加宽限（30 秒）都过去后才能被其他进程接管。DSH 启动时校验 `间隔 × (1 + 抖动) + 超时 < 租约 TTL`，不满足则拒绝启动。
- 代价：每条 Brain 会话每 6 秒一次心跳，每次心跳仍是原来的一个事务（行锁读取、租约更新、Work 续租），只是频率约为原来的 3.3 倍，没有额外的数据库往返；GC 停顿、网络抖动或后端变慢超过约 30 秒时，会话会被判定失效并被其他进程领取，旧进程的写入随即被 epoch fence 拒绝，正在执行的工具调用走现有 blocked 恢复流程。
- 进程正常退出时以 `shutdown` release 准入中的领取和仍有活跃 turn 的会话，不需要等待租约过期；空闲会话以 `idle` release，按上述空闲释放规则判定退避。

## 并发与幂等

| 场景 | 结果 |
| --- | --- |
| 多个 DSH 同时领取 | `FOR UPDATE SKIP LOCKED` 保证每行只被一个事务选中 |
| 领取响应丢失（提交后连接断开） | 领取者拿不到凭据；领取期限过期后他人重领，epoch 再加一 |
| DSH 拿到凭据后崩溃、未注册 | 同上，最长延迟为领取期限（30 秒） |
| 注册后崩溃 | 租约和宽限期过去后（最长 20 + 10 秒），若公共 Session running 则可重领 |
| 旧进程恢复连接 | 其 JWT epoch 小于 `current_worker_epoch`，register、事件流、心跳均被现有 epoch fence 拒绝 |
| 注册与领取并发 | 两者都锁同一 `code_sessions` 行，串行执行；领取会推进 epoch，使在途注册失败 |
| 同一进程重试注册 | 同一 epoch 允许重复注册，行为与现在一致 |
| Runner 创建时返回的凭据 | brain 模式下不再下发；首次领取会再轮换一次。这一次多余的轮换用来换取 Runner 零改动 |

同一 epoch 的凭据只返回给一个 HTTP 响应，因此不需要在 register 时额外绑定 `X-Worker-ID`。`worker_claimed_by` 用于释放校验，进入耗尽保持期后清空。

## DSH 侧变化

- `src/claim.ts` 替代 `src/transport.ts` 的 JetStream 消费：`BrainClaimClient` 调用领取与释放接口，`claimTasks` 运行 `OMA_BRAIN_CLAIM_CONCURRENCY`（默认 4，1–32）个长轮询循环，每个循环在“可用槽位 - 正在领取或准入的数量 > 0”时才发起 `block_ms=25000` 的请求，否则等待槽位释放（会话退役时唤醒，最多 150 毫秒重查）。
- `src/capacity.ts` 的 `SessionCapacity` 负责槽位：有效上限为 `min(maxSessions, maxActiveSessions)`（`OMA_BRAIN_MAX_ACTIVE_SESSIONS` 默认等于 `maxSessions`），可用槽位为该上限减去占用会话数（包括忙碌、初始化中以及打开后尚未收到首条入站消息的 15 秒保护窗口内的会话）和当前预留数；准入时先同步预留一个槽位，若占用加预留超过上限直接拒绝，若“会话数 − 退役中会话数 + 预留数”超过同一上限，就淘汰最久空闲且不在保护窗口和退役中的会话，直到满足上限；没有可淘汰的会话时释放预留、抛出 `CapacityExhaustedError` 并以 `shutdown` 原因 release。会话写入本地表后释放预留，因此并发准入不会选中同一个空闲会话，也不会超过活跃上限。
- 启动日志的 `max_active_sessions` 和指标 `oma.brain.sessions.capacity` 都使用有效上限。升级前检查节点资源。只配置 `OMA_BRAIN_MAX_SESSIONS=1000` 时，上限将从旧版的 24 恢复至 1000。需要保持 24 的部署应显式配置 `OMA_BRAIN_MAX_ACTIVE_SESSIONS=24`。
- 启动时先做 `block_ms=0` 的领取作为探测，成功后才打印 ready：401/403 转为 `ConfigurationError` 并退出，提示核对 `OMA_BRAIN_CLAIM_TOKEN`；其他错误（后端仍在启动、网络抖动）按 1、2、5、10、30 秒退避重试。探测领到的会话交给第一个循环准入。运行期领取失败使用同一退避；运行中遇到 401/403（例如 fleet token 被轮换）时不退出进程，因为已有会话使用各自的 per-session 凭据仍可继续运行，只在每段连续拒绝的开始以 error 级别输出一次与启动相同的提示，并继续退避重试。
- 准入失败默认以 `admission_failed` release，由服务端 `worker_claim_attempts` 统一裁决何时公开失败。`register` 的确定性 4xx 不单独判为 `permanent`：404/410 表示会话已不存在或不再 active，release 不会命中、会话也不会再被领取，不存在 155 秒重试链；409 表示其他进程已推进 epoch 接管，不是该会话的失败；401/403 通常是部署级凭据或签名配置问题，判为 `permanent` 会让所有受影响会话同时失败，保留重试给运维修复配置的时间。`PermanentAdmissionError`（任务信封、`session_context`、assignment 校验失败）以 `permanent` release；停机期间以 `shutdown`。SIGTERM 时先停止会话，再 release 准入中的领取和忙碌会话，然后等待会话关闭。
- 同一会话被再次领取时一定是更高 epoch，本地旧会话直接退役。
- 新增 `OMA_BRAIN_CLAIM_TOKEN`（必填）与 `OMA_BRAIN_CLAIM_CONCURRENCY`；删除 `NATS_URL` 与 `@nats-io/*` 依赖。心跳默认间隔改为 6 秒，启动时校验 `间隔 × (1 + 抖动) + 超时 < 20000 ms`。
- 删除 `shouldTerminateTask` 及“第 10 次 TERM”逻辑；失败上限由服务端 `worker_claim_attempts` 统一判定。
- `scripts/verify.ts` 不再启动 NATS 容器，只构建产物并运行测试。

## 权限边界

- fleet token 每个部署只有一个，所有 DSH 进程共用，可以领取任意租户的 Brain 会话，信任级别与当前 NATS 账号相同。以后如需按 environment 隔离 Brain 集群，可改用现有 environment key，并在领取 SQL 中增加 `environment_uuid` 条件。配置项为 `code_session.brain_claim_token_file`，与 JWT 签名密钥同样以文件方式挂载，不进入 `config.Config` 的明文字段，也不写日志。
- fleet token 只能调用领取与释放两个接口；领取之后的所有 CCRv2 调用继续使用 per-session ingress JWT，租户、epoch 与租约校验不变。
- 领取 SQL 关联 `sessions` 时显式带上 `organization_uuid`、`workspace_uuid`，与现有多租户规则一致。
- 运行日志只记录 `worker_id`、`session_id`、`worker_epoch`、`attempts`、`reason`，不记录响应体或 token。

## 错误合同

在 `internal/codesessions/errors.go` 中新增：

- `brainClaimUnauthenticated()`（401）
- `brainClaimInvalidRequest(message, cause)`（400）
- `brainClaimFailure(cause)`（500）
- `mapBrainClaimReleaseError(err)`：`db.ErrPreconditionFailed` 映射为 409，其余为 500

handler 只调用这些函数；DB 层返回 `ErrPreconditionFailed`、`ErrNotFound` 等现有可识别错误。`code_session.brain_claim_token_file` 由 `main` 在组装阶段通过 `codesessions.LoadBrainClaimAuthenticator` 读取，经 `ServerDeps.BrainClaims` 注入 Handler；文件少于 32 个字符或无法读取时 `run` 返回错误，服务以可读的启动错误退出，资源包不 panic。

## 可观测

链路、指标与日志约定见 `server-observability.md` 的 P8 节，本节只列与领取直接相关的部分：

- `Request` 在 `worker_claim_requested_at` 为空时写入 `worker_claim_trace_parent`，同一请求周期内的重复派发不覆盖首个值。
- 领取长轮询（`POST /v1/code/brain/claims`）不建 HTTP span、不计入 `http.server.request.duration`，访问日志不适用 2 秒慢响应规则；由 `oma.brain_claim.poll.duration{oma.outcome=claimed|empty|error|canceled|timeout}` 覆盖。
- 领取成功时建根 span `oma.brain_claim.issue` 并 link 到派发 trace，带 requested 标记的领取记录 `oma.brain_claim.queue_wait`。
- 释放与耗尽只记日志：`brain worker released code session`（Info，带 `reason`）、`brain worker claims exhausted`、`brain worker reported permanent admission failure`（Warn），看板按 `body` 统计。
- 状态快照提供 `oma.brain_claims.pending{oma.state=waiting|claimed|takeover}` 与 `oma.brain_claims.oldest_waiting_age`，替代原 `OMA_BRAIN_TASKS` stream/consumer gauge；`takeover` 统计执行端崩溃后、公共会话仍在运行而等待接管的行，DSH 另报 `oma.brain.sessions.capacity` 用于计算利用率。
- DSH 侧由 `oma_task_admitted`/`oma_task_admission_failed`、`oma_task_claim_failed`/`oma_task_release_failed` 日志覆盖准入结果和服务端看不到的领取请求失败。

## 测试与验证

已实现的自动化测试（失败场景在前）：

- `internal/db/code_session_claim_mapper_test.go`：领取、释放、请求、耗尽保持、重置与永久失败语句的 SQL 片段与参数绑定，token hash 标记为 sensitive；心跳行锁查询带出 `worker_transport`；请求只在首次写入 trace，领取只对 requested 行返回 trace。
- `internal/db/code_session_claims_postgres_test.go`（`TEST_MIGRATION_DATABASE_URL`）：非 claim transport、idle 会话、跨组织请求和未持有领取的 release 被拒绝；8 个并发领取只成功 1 个；领取期限、release 退避与立即释放；旧 epoch 注册被拒；注册清除请求、初始 idle 不重置 attempts；宽限期内不可领取且旧心跳仍成功，超过宽限期后接管并拒绝旧心跳；耗尽后的 hold、以 epoch 守卫的 reset 与新输入后恢复领取；注册后、连接前崩溃残留的过期租约在耗尽时被清空，reset 后可再次领取；`FailPermanently` 只允许当前领取者调用，并使会话在 reset 前保持耗尽；耗尽与永久失败都推进 epoch，旧 epoch 的注册被拒，发布失败后再次 hold 时 epoch 不变，以被围栏的旧 epoch reset 失败；`idle` release 只允许当前领取者调用，清空租约后 idle 会话不可领取、新输入后立即可领取；首个请求的 trace 不被重复请求覆盖并随领取返回，租约接管领取不返回 trace。
- `TestBrainClaimDelayedFailurePreservesFreshInput` 覆盖发布延迟时的注册后崩溃、消费前收到 result 和永久准入失败，并验证接管后可正常结束。
- 回归用例用 5 个无进展会话竞争 2 个槽，验证退避和耗尽。另测新输入优先、释放前后到达、耗尽发布重试期间到达、失去 PubAck、提交后取消请求，以及子线程失败不能解除主线程尚未处理的输入保护。
- `internal/workerevents/brain_test.go`：取消订阅后不再收到通知；Core NATS 与内存 broker 都能唤醒订阅者，且不再创建 `OMA_BRAIN_TASKS`。
- `internal/codesessions/brain_dispatch_test.go`：fleet token 文件长度与读取校验、Bearer 比较、`block_ms` 边界、transport 判定与租约参数。
- `internal/codesessions/worker_stream_redelivery_test.go`：旧流退出时 epoch 已被取代则对记录的消息去重 NAK；epoch 仍为当前值（普通断线）、Code Session 不存在、校验失败与没有投递时都不 NAK，NAK 失败返回错误。`internal/workerevents/nak_test.go`：嵌入式 JetStream 中被放弃的消息在 NAK 前不会重投、NAK 后立即以第二次投递到达新订阅、已 ACK 的消息忽略 NAK；订阅关闭时已 Fetch 但未交出的消息立即以第二次投递到达新订阅；内存 broker 仅重新分发未确认消息，新订阅接管后旧投递的 NAK 不会重复分发，旧投递的 subject 仍可 ACK。
- `internal/codesessions/telemetry_test.go`：领取轮询 outcome、`oma.brain_claim.issue` 的 link 与排队等待、释放 conflict 归类、耗尽计数，claim transport 唤醒时跳过沙箱续期（`brain_claim`）。
- `internal/config`：brain 模式缺少 `code_session.brain_claim_token_file` 时拒绝启动。
- `tests/brain_worker_claim_test.go`（真实 PostgreSQL 与 HTTP 服务）：鉴权与参数错误；长轮询在派发后被唤醒、第二个 worker 领不到、注册成功且心跳返回约 20 秒租约；宽限期边界接管与旧 worker fence；release 冲突、失败退避、5 次后发布 `session.error` 与 `retries_exhausted` 并保持 idle；耗尽与 `permanent` 后旧凭据注册被拒；`permanent` release 立即发布同样的事件，新输入后可重新领取；`idle` release 后无新输入不可领取，会话回到 running 后立即可领取；公共会话已删除时不会被领取（epoch 与 attempts 不变）。`tests/brain_sandbox_provisioning_test.go` 改为统计 `DispatchWorker` 调用。
- DSH：`tests/capacity.test.ts` 复现评审中的并发准入场景（上限 2、空闲 A/B、并发准入 C/D 最终只保留 C/D）及预留释放；`tests/claim-loop.test.ts` 覆盖 401 启动失败、启动探测的临时错误重试、运行中 401 只报告一次并继续重试、准入失败按原因（`admission_failed`/`permanent`/`shutdown`）release 且不阻塞后续领取、容量为零时停止领取、准入中停机 release、临时错误退避恢复；`tests/claim-process.test.ts` 用独立进程覆盖错误或缺失 token 的启动失败、领取到 SSE 审批的完整回合，以及 SIGTERM 时忙碌会话以 `shutdown`、空闲会话以 `idle` 交还；`tests/oma-heartbeat.test.ts` 覆盖心跳与租约约束和领取配置。

`verify-be` 生成的配置写入 `code_session.brain_claim_token_file`，清理阶段与其他密钥一起删除；`tests/liveworker` 启动 Brain 时传入 `OMA_BRAIN_CLAIM_TOKEN`。真实 Brain、模型与 Docker 沙箱的 chat 场景未在本次改动中运行，仅在用户明确要求时执行。

`tests/ccrv2-inbound.test.ts` 偶发的 `CCRv2 session stopped` 未处理拒绝与领取逻辑无关，排查记录见 superduck-ai/open-managed-agents#457。

## 上线方式

已运行过 JetStream 方案的 NATS 服务器上会残留不再使用的 `OMA_BRAIN_TASKS` stream，可手工删除（`nats stream rm OMA_BRAIN_TASKS`）；迁移 83 的 Down 会删除领取列，符合仓库迁移惯例。

Brain 尚未部署，因此直接替换，不保留 `nats` / `claim` 双 transport：迁移 83 增加领取列，后端删除 `OMA_BRAIN_TASKS` stream 与 `PublishBrainTask`，DSH 删除 JetStream 消费与 NATS 依赖。部署时后端与 DSH 一起更新，并为两者配置同一个 fleet token。

## 已决定

- fleet token 全部署共用一个（2026-10-18）。
- `claim` transport 租约调整为 20 秒 TTL 加 10 秒宽限（2026-10-18），参数见“租约时长”。
- 领取失败耗尽后发布的公共错误使用 `unknown_error` 类型和固定文案，不暴露内部原因。
- 首次启动由 `worker_claim_requested_at` 驱动，不依赖公共 Session 状态；Brain 使用惰性沙箱，领取不需要等待沙箱准备完成。

## 待定问题

1. **Runner 多余的凭据签发**：brain 模式下 `CreateManagedAgentCodeSession` 仍会签发一次凭据并在首次领取时再轮换。是否跳过以省掉这次轮换，留待后续评估。
