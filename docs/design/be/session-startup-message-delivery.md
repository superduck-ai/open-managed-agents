# Session 启动期消息投递

## 目标与边界

Environment Runner 读取 Session 上下文后，到 Code Session 可供 worker 使用前，仍可能收到新的公开
事件。启动交接必须让这些事件进入 activation 历史或 active realtime 路径。

`session_events` 是启动历史事实源。Code Session 入站不再写 PostgreSQL 表或 outbox；JetStream
PubAck 后才拥有待处理消息。`code_sessions.status` 保留为 activation、鉴权和恢复 fence。

```mermaid
sequenceDiagram
    participant Client
    participant Send as Send transaction
    participant Session as sessions row
    participant History as session_events
    participant Activation as activation
    participant CS as code_sessions
    participant S3 as Object storage
    participant JS as JetStream

    Activation->>Session: 短事务锁定 Session / Code Session
    Activation->>History: 读取历史快照后 COMMIT
    Activation->>S3: 锁外准备 initialize / 历史大对象
    alt Send 先获得 Session 锁
        Send->>History: 写入公开事件并 COMMIT
        Activation->>Session: 获得锁
        Activation->>History: 重读历史，发现变化则释放锁并重新准备
    else Activation 先获得 Session 锁
        Activation->>History: 重读并确认快照未变
        Send->>Session: 等待 activation 提交
    end
    Activation->>JS: initialize + 可转发历史，逐条等待 PubAck
    Activation->>CS: initializing → active
    Activation->>Activation: COMMIT
    Send->>JS: active realtime 直接发布并等待 PubAck
```

## 创建时的初始事件

`POST /v1/sessions` 接受可选 `initial_events` 数组，CMA 契约来源为
https://platform.claude.com/docs/en/managed-agents/sessions#seed-the-session-with-initial-events 。
省略或空数组创建 idle Session，不启动模型工作。非空数组最多 50 条，只接受 `user.message` 和
`user.define_outcome`，后者最多一条且必须包含 rubric。内容校验复用 Send Events；整个列表最多
100 个来源为 file 的 document 块。创建请求上限为 32 MiB，超限返回 413，其他 Session 端点仍保留原预算。

先完成整批校验和大 payload 准备，再用同一个 Yourbatis 事务创建 Session、主 Thread、Filestore、
资源、Environment Work，写入 running 状态事实和全部初始事件。按数组顺序分配并持久化事件 ID，
outcome evaluations 随 Session 一起保存。事件写入失败会回滚整个创建；预上传对象沿用 payload GC。
创建响应从事务内最终状态构造，非空列表直接返回 running，不向外暴露中间 idle 状态。

提交后发布公开事件和 Webhook。Runner 的 activation 从已提交历史中读取初始事件，沿用下面的
启动交接和稳定 ID 机制，不在创建后另发一次 Send Events 请求，避免半完成 Session 和重复投递。
初始事件不在创建响应中回显，调用方通过事件历史读取。Scheduled Deployment 的 initial_events
独立保留其允许 system.message 的契约。

## Activation 事务

activation 先用短 Yourbatis 事务锁定 Session 与 `initializing` Code Session，读取完整
`session_events` 快照后立即提交并释放行锁。随后在事务外准备 initialize 与可转发历史（提交 cleanup jobs、
上传大对象），并在**不持有任何 PostgreSQL 行锁与连接**的情况下按历史顺序向 JetStream Publish、等待每条
消息获得 PubAck。全部 Publish 成功后，再进入短 Yourbatis 事务按相同顺序（`sessions -> code_sessions`）
重新加锁并核对 metadata 和历史快照：若快照改变，退出事务并重新准备与发布（旧前缀依赖稳定 `Nats-Msg-Id`
去重）；若快照未变，则更新 `status=active` 并提交。整个流程含快照重试最多 1 分钟。这里不等待 worker 消费或 ACK。

由于 JetStream PubAck 等待完全移出 PostgreSQL 事务，网络抖动不会阻塞 Session 或 Code Session 行锁；
若激活提交阶段因并发终止/删除返回 `ErrNotFound`/`ErrInvalidState`，服务端先通过无条件 `GetCodeSession`
确认记录已不存在或状态为 `terminated`（绝不误清空已激活的竞争胜者），再调用 `PurgeWorkerEvents` 清理残留
subject。若中途 PubAck 失败或最终 PG 提交失败，Code Session 仍为 `initializing`，worker 鉴权不能进入消费路径。

initialize 的 ID、request ID 以及每条历史消息的 `Nats-Msg-Id` 都由稳定输入派生。activation 重试在
24 小时 duplicate window 内不会制造第二条消息；窗口外仍依赖 worker 对稳定 `event_id` 幂等。

## 初次启动的传输故障恢复

初次创建 Code Session 时，activation 的 JetStream 发布失败会撤销未完成的 Code Session，但原 Session 输入仍保留在 session_events。Environment Runner 将这类明确的 worker event transport unavailable 视为可重试启动失败，复用原 Environment Work 的五秒延迟重试；下一次启动从原会话历史重建入站，不重新提交公开输入。会话终止、归档、删除或 Work 已停止时不重新排队。永久配置错误沿用既有失败处理；已有 active Code Session 的恢复重试保持原规则。

该重试只覆盖 Environment Work 的启动失败，不新增 PostgreSQL 入站队列、待发布表或后台 publisher，不改变下文 active realtime 发布失败由调用方按原请求标识重试的合同。

## Realtime cutover

Send Events 与 activation 都锁定同一条 Session：

- Send 先提交，activation 的历史读取包含该事件；当时看到 initializing 的 realtime 路径不发布；
- activation 先持锁，Send 等其提交，随后看到 active 并直接发布；
- active 发布额外锁定 Code Session 行，和终止、清理操作串行，获得 PubAck 后才返回成功。

普通 realtime Publish 失败返回 503。系统没有待发布表或后台 publisher，公开输入调用方可使用
[稳定请求标识](session-input-idempotency.md)重试并取回原事件ID，内部传输继续沿用这些稳定事件ID。
多个 active 请求的发布会被 Code Session 行锁串行，但获得锁的顺序不承诺与并发
`session_events` 的提交顺序一致；consumer 只保证按 JetStream 已接受的顺序逐条处理。

归档唯一主 Thread 若同时产生 `session.status_terminated`，必须在同一事务内终止对应的
Code Session，提交后清理 Worker 事件。只终止子 Thread 时不能终止整个 Session 的 Worker。

## 验收

- Runner prepare 后、activation 前接受的消息进入启动历史；
- initialize 是该 Code Session 的首类启动消息，历史按查询顺序发布；
- 任一 PubAck 失败时 Code Session 不 active；
- 模糊 PubAck 后重试使用同一 message ID；
- PG 包装层仅允许一条连接时，大对象发布与 activation 仍能成功；
- 上传期间新增历史会触发快照重试，并出现在最终启动队列；
- activation 提交后到达的事件只走 realtime 直接发布；
- realtime PubAck 失败向调用方返回 503，不存在后台补发；
- 不查询 PostgreSQL backlog，也不维护 PG 入站 sequence。
