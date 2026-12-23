# Cloud Harness Transcript 分级存储方案

状态为第一阶段、第二阶段（Prune）已实施，配置收敛为单一开关 `harness_transcript.enabled`（默认 `true`，开启即完整运行 Seal + Prune，`enabled: false` 为紧急熔断开关）。仅涉及 `harness_conversation_history`，不改变公开事件、SSE 和[现有私有事件归档](transcript-archive.md)。

**活跃工作集完整保留在 PostgreSQL。后台可提前封段上传 S3，但只删除已被 Compaction 覆盖且已解除执行依赖的历史行。**

## 存储分工

| 位置 | 保存内容 |
|---|---|
| Worker L1 / L2 | 可重建的模型工作集，沿用[现有缓存](cloud-harness-worker.md) |
| PostgreSQL | 线程状态、尚未删除的 Entry、每段一条的索引记录（Manifest） |
| S3 | 按线程和序号组织的不可变 Segment，每段包含完整 Entry 正文和恢复所需元数据 |

历史行已禁止原地修改。后台选定已提交的序号区间后即可读取，不引入 Freeze 阶段。追加和 Turn 结算事务不维护归档计数、不登记封段任务、不访问 S3。

## 只新增两个水位

沿用 `harness_thread_hierarchy` 的 `tail_seq`、`checkpoint_seq` 和 `compacted_through_seq`。每个线程新增两个序号水位，初始值均为 0，另存一个可空的时间摘要 `pruned_latest_message_at`。

| 字段 | 含义 | 推进时机 |
|---|---|---|
| `sealed_through_seq` | 已校验且已发布到 S3 的连续历史上限 | 与 Manifest 发布在同一事务提交 |
| `pruned_through_seq` | 已从 PG 删除的连续历史上限 | 与对应批次的行删除在同一事务提交 |

业务写入、Seal 和 Prune 各自只更新负责的列。数据库用 `CHECK` 强制以下约束。新增水位仅供归档、清理和历史查询使用，不进入 Worker 缓存对账协议。

- `0 ≤ pruned_through_seq ≤ sealed_through_seq ≤ tail_seq`
- `pruned_through_seq ≤ compacted_through_seq`。未发生 Compaction 的线程只封段，不删行。

未封段行数为 `tail_seq - sealed_through_seq`，已封段未清理行数为 `sealed_through_seq - pruned_through_seq`。

## 后台封段（Seal）

```mermaid
flowchart LR
    A[周期扫描] --> B[选定连续区间]
    B --> C[登记 pending]
    C --> D[压缩上传并回读校验]
    D --> E[发布 Manifest 并推进 sealed 水位]
    E --> F[独立清理任务复核安全边界]
    F --> G[删除 PG 行并推进 pruned 水位]
```

1. River 每 5 分钟按游标分页扫描，优先处理未封段积压达到 1,000 条的线程。其余有积压的线程轮转抽查，按实际字节数识别少量大消息。迁移 `00230` 通过两个在线部分索引与扩展表达式统计（`IS TRUE`）将扫描范围收敛到当前待处理线程，并由 `sweepWorker` 分批 `client.InsertMany`（每批 200 条）入队 River。
2. 从 `sealed_through_seq + 1` 开始，最多读到本次观察到的 `tail_seq`。每段目标为 1,000 条或 4 MiB 原始正文，先到为准。单条超目标可独占一段，超过编解码硬上限则停止并告警。新压缩边界、长期空闲或终态归档可触发不足阈值的小段。以上参数待压测校准。
3. 短事务复核起点和线程归属，登记唯一的 `pending` 区间。同一线程同时只允许一个待发布段。允许跨 Turn，也允许封存活跃 Turn 已提交的部分，后续追加不受区间限制。
4. 在事务外按序写入标准 JSONL，每行保留 `entry_seq`、`entry_id`、`entry_kind`、可空的 `turn_uuid`、`created_at` 和 `entry_data`。正文按 JSON 字符串转义，回读时逐字段核对，正文须逐字节一致。用 Zstd 压缩后上传至租户、会话、线程和段 UUID 对应的唯一路径。回读核对 SHA-256、长度、条数、身份和连续序号。
5. 短事务验证任务所有权、线程未被删除、段仍为 `pending` 且起点紧接已发布水位。将 Manifest 标记为 `attached` 并推进水位。只有已发布的段可以参与读取。

Manifest 记录归属、段 UUID、序号范围、条数、对象路径、`codec`、大小、摘要、状态、执行权令牌及到期时间、延迟删除时间。首版用 `jsonl+zstd.v1` 整段读取，无自定义 Footer、帧索引或 Range GET。以后先升级 Reader 兼容新旧格式，再启用新格式写入，无需重写旧段。常规正文随段保存，文件和媒体沿用现有机制。

**失败接管**。上传失败保留 PG 行。执行权过期后，重试任务原子更换令牌，先回读原对象，完整则直接校验发布。确认对象缺失或损坏时，将旧段置为 `deleting` 并设置 `delete_after` 宽限期（覆盖原过期 Worker 可能仍在途的迟到上传），释放区间，用新 UUID 重建。网络或权限错误不能视为缺失。旧令牌不得发布，接管无需等待对象 GC。“同一线程只允许一个待发布段”和“区间唯一（排除 `deleting`）”通过部分唯一索引实现。

## 安全删除（Prune）

清理上限为 `min(sealed_through_seq, compacted_through_seq, 执行安全上限)`。每批动态计算，仅删除连续前缀，不新增 Turn 结算水位。

- **保护活跃 Turn**。根据 `harness_thread_state.execution`、`execution_input_uuid` 和 `harness_turns` 判断。待执行、运行、等待选择、工具或子线程都算活跃。无活跃回合时上限为 `tail_seq`，否则取活跃回合起点与最早依赖中较早的序号减一。保留原始 Prompt，接受超长 Turn 暂缓清理。部分记录没有 `turn_uuid`，无法确认边界时跳过。
- **保护合法重试**。最新 Checkpoint 位于压缩边界之后。已被覆盖的旧 Checkpoint 和 Tool Prune 在重试依赖解除后可删除。仍有依赖时在首条受保护记录前截断。
- **保留消息时间**。删除事务按 `entry_seq` 取本批最后一条可见消息的 `created_at` 更新 `pruned_latest_message_at`，无可见消息则保留原值。判断可见消息时排除 `turn_discarded` 必须查整张 `harness_conversation_history` 表（沿用 `notDiscardedTurn`），不能只看当前批。丢弃回合后，若 [FindLatestVisibleMessageAt](../../../internal/db/harness_conversation_mapper.xml) 查不到剩余可见消息，用该摘要恢复 `latest_message_at`。
- **短事务复核**。观察期后在事务外回读校验覆盖段。每批最多 500 行，按租约路径先锁 `harness_thread_state` 再锁 `harness_thread_hierarchy`，复核执行状态、段覆盖、起点和行数。同事务删除并推进水位，遇锁冲突回滚重试。实施前核对无租约写入、中断、压缩和会话删除的锁顺序。

[迁移 00222](../../../internal/db/migrations/00222_harness_immutable_transcript_log.sql) 禁止逐行删除。新增迁移只为已验证区间开放受控清理入口，保留普通写入的不可变约束。

## 读取与会话删除

- **模型推理与恢复**沿用 L1/L2 和 PG，读取 `(compacted_through_seq, tail_seq]`。即使缓存全失效，Worker 也不查 Manifest、不读 S3 归档段。
- **导出与排障**使用 `REPEATABLE READ READ ONLY` 事务，固定 `sealed` 和 `tail`，取得覆盖 `[1, sealed]` 的已发布段引用，并读完 PG 的 `(sealed, tail]`，必要时暂存到磁盘。结束事务后按序读取并校验 S3 段，拼接 PG 尾部。缺失、损坏或重复均报错。
- **删除会话**时，[DeleteSession](../../../internal/db/sessions.go) 在同一事务中先删除线程数据（`harness_thread_hierarchy` 等），再将关联的 `pending`、`attached` 段置为 `deleting` 并设置 `delete_after`。Manifest 独立保留。Seal 的登记和发布都先 `FOR UPDATE` 锁 `harness_thread_hierarchy` 行并在行不存在时放弃，以此与删除互斥，无需锁 `sessions` 表。
- **对象回收**。导出和上传均设硬超时，删除宽限期覆盖最长在途操作。到期后 GC 删除对象及所有版本，确认成功后再删 Manifest，失败可重试。定期核对无引用对象，补偿迟到上传。

## 第一阶段实现取舍

- Dry Run 完全只读：遇到 `pending` 段只记录日志，不执行接管、放弃或发布。
- 候选扫描按 `thread_uuid` 游标分页（不暴露 bigint `id`），属于**概率性公平**：每轮以随机 UUID 为起点，单轮预算（5,000）用完即停，不保证单轮回绕覆盖全部线程。建议监控 `tail_seq > sealed_through_seq` 线程中最早的 `latest_message_at`（最老积压年龄），规模变大后再考虑持久化游标。每轮先单独扫描已过期的 `pending` 段并入队，不依赖普通候选条件。`ListSealCandidates` 仅返回 `(session_uuid, thread_uuid)`，避免在 `SELECT` 中重复执行 `idleSince` 关联子查询。
- Seal 先按 `octet_length(entry_data)` 规划区间再按精确范围加载正文；段编码关闭 HTML 转义，`entry_data` 为合法 JSON 时再次作为字符串嵌入的膨胀不超过 2 倍，多条目段用 `2×octet_length+512` 保守估算控制大小。**仅当单条原始正文超过 64 MiB 时在规划阶段拒绝**；估算超过 64 MiB 但原始正文未超过的单条独立成段，以实际编码大小判定，超限才返回 `ErrSegmentTooLarge` 并记录 `harness transcript segment exceeds codec limit after encoding`；任何情况下都先封完合法前缀。单条段处理时内存峰值约为该条正文的数倍（编码、压缩、回读校验）。`target_segment_raw_bytes` 是封段切分目标，不是候选触发阈值；第一阶段暂不做按字节触发候选和压缩边界触发小段。
- 空闲判定统一使用 `COALESCE(latest_message_at, 末条 Entry 的 created_at)`，SQL 候选与 Worker 判定一致，覆盖“首轮回合被丢弃、无可见消息”的线程。
- Owner TTL 只决定何时允许接管，执行权围栏是 Token 替换；已过期但未被接管的所有者仍可发布。
- 导出使用 `REPEATABLE READ READ ONLY` 快照，PG 尾部按约 4 MiB 正文分批读取（单条超大时单独一批）并流式写入临时文件，再顺序流式输出各 S3 段与尾部；输出过程持续检查取消，整体超时 30 分钟、单对象读取超时 2 分钟，均严格小于 1 小时删除宽限期；导出 CLI 为 `cmd/harness-transcript`，接受 `-session`、`-thread`、`-out` 并通过临时文件原子落盘。4 MiB 批预算不约束单条超大记录，导出内存峰值由最大单条决定（实测 35 MiB 单条约 3 倍分配）；导出为运维 CLI，暂不实现单条流式路径。
- 清理：以 `uuid` 定位和排序；`deleting` 段入队超过 24 小时仍未删除时重新入队并记录 Warn 日志；暂不做无引用对象巡检（以 Manifest 行驱动回收，`delete_after` 覆盖迟到上传）。
- 已知限制：会话删除后，若旧上传在对象 GC 完成之后才在 S3 落盘，会留下无 Manifest 引用的对象；不在 Attach 失败时直接删对象（新所有者可能已复用），后续以低频无引用对象对账补偿。
- 迁移 `00223` 回滚要求 `harness_transcript_segments` 表为空且无 `pruned_through_seq > 0` 的线程；水位 `CHECK` 约束在 `00223` 中以 `NOT VALID` 添加，由 `00224` 单独执行 `VALIDATE CONSTRAINT`，避免长锁阻塞热写。
- 迁移 `00230` 在 `harness_thread_hierarchy` 上在线创建两个部分索引和对应的扩展表达式统计（必须保留 `(...) IS TRUE`，避免 PostgreSQL 常量折叠导致扩展统计失效、优化器高估行数并退化为 `harness_thread_state` 全表扫描）：
  - `harness_thread_hierarchy_unsealed_idx (thread_uuid) WHERE (tail_seq > sealed_through_seq) IS TRUE`（搭配 `harness_thread_hierarchy_unsealed_stats`）：PostgreSQL 17 100 万线程隔离实测中，Buffer 访问量从 503,073 页降至 599 页（840×），半程耗时从 986.34 ms 降至 0.33 ms（3,000×）；`UpdateWatermarks` 单步边际非 HOT 代价约 5 µs（5,000 次独立事务实测 0.95 µs → 5.94 µs），不破坏热路径与归档解耦。
  - `harness_thread_hierarchy_unpruned_idx (thread_uuid) WHERE (pruned_through_seq < LEAST(sealed_through_seq, compacted_through_seq)) IS TRUE`（搭配 `harness_thread_hierarchy_unpruned_stats`）：不引用 `tail_seq`，普通消息追加 HOT 比例保持不变（实测 90.98% → 90.98%）；50 万线程 + 50 万历史行下估算 `264` vs 实际 `255`（消除仅加普通部分索引时 310× 高估触发的 `harness_thread_state` 全表 `Seq Scan`），耗时从 75.97 ms 降至 3.26 ms。
  - 若未来日活未封段线程达数十万/天、或 `pg_stat_user_tables` 实测 `harness_thread_hierarchy` 非 HOT 写导致 `autovacuum` 成为瓶颈，再考虑拆出独立 backlog 状态表。
- 超过编解码上限（64 MiB）的条目返回 `ErrSegmentTooLarge` 并通过 `river.JobCancel` 取消任务、记录错误日志供告警人工处理；sweep 仍会周期性重新选中该线程。
- 配置项位于 `harness_transcript`（默认 `enabled: true`，移除 `dry_run` 与 `prune_enabled` 过渡开关）：`target_segment_entries`（1000，1..10000）、`target_segment_raw_bytes`（4194304，1..16777216）、`idle_seal_after`（24h，> 0）、`owner_ttl`（10m，≥ 5m）、`max_segments_per_job`（20，1..100）。

## 第二阶段实现（Prune）

- **删除上限**：每次仅删除从 `pruned_through_seq + 1` 开始的连续前缀，且 `upper ≤ min(sealed_through_seq, compacted_through_seq)`，保证 Worker 冷加载 `(compacted, tail]`、最新 Checkpoint 与导出路径不受影响。
- **开关与候选预过滤**：`PruneThread` 与 `pruneWorker` 入口仅检查 `enabled`；Sweep 候选查询额外校验 `entry_seq = pruned_through_seq + 1` 的 `created_at < now - prune_min_age`，避免 7 天观察期内持续创建空任务。
- **空闲判定**：仅当 `harness_thread_state` 不存在、`execution_state IS NULL` 或 `execution_state IN ('completed', 'failed', 'interrupted')` 时允许清理，其它状态（含未来未知状态）一律保守跳过。
- **最小年龄与重放论证**：逐行检查 `created_at < now - prune_min_age`（默认 168h，最小 24h），遇首条不满足即截断，用于覆盖迟到的压缩重放与旧 Worker 请求（依赖 60s 租约和 epoch 围栏）。
- **按段窗口校验与推进**：单任务按段逐个执行“回读校验当前段重叠区间 → 立即分批删除并推进 `pruned_through_seq`”，并设每任务最多 20 段、64 MiB 原始字节预算（叠加 `prune_max_rows_per_job`）。即使大线程中途超时，已完成段的水位仍可保留并继续推进；缺失、损坏或不一致均记录错误日志并停止。
- **已清理范围查询语义**：`LoadHistoryUpTo` 与带显式 `upToOrder` 的 `LoadLatestCompactionSummaryUpTo` 在请求区间落入 `pruned_through_seq` 以内时返回 `ErrHistoryPruned`（不传 `upToOrder` 的最新 Checkpoint 查询与 Worker `LoadHistory` 不受影响）。`HasMessageID` / `HasEntryID` 语义限定为未清理历史及活跃工作集：活跃回合受空闲判定保护，且输入、工具结果、技能目录等消息 ID 均绑定回合/输入/工具唯一标识，终态后不会合法复用旧 ID。
- **锁顺序与冲突处理**：删除事务依次执行 `SET LOCAL lock_timeout = '200ms'`、`SET LOCAL oma.allow_history_prune = 'on'`、查本批可见消息时间、**先** `DELETE` 历史行、**再** `FOR UPDATE` 锁 `harness_thread_state` 复核空闲、**最后** `FOR UPDATE` 锁 `harness_thread_hierarchy` 复核水位与 `FOR SHARE` 检查段覆盖，推进 `pruned_through_seq`；与删除会话（先历史行再 state 再 hierarchy）和租约写入（先 state 再 hierarchy 再插新行）不形成锁环。遇 `ErrHarnessPruneBlocked` 或 `55P03`/`40P01`/`40001` 时记录 Warn 日志并正常结束，等待下一轮 sweep 重试。
- **`latest_message_at` 兜底**：删除前按全表 `notDiscardedTurn` 计算本批最后一条可见消息的 `created_at` 写入 `pruned_latest_message_at`（无则保留原值）；`discardUnvalidatedHarnessHistory` 在 `FindLatestVisibleMessageAt` 未找到可见消息时使用 `pruned_latest_message_at` 而非置空。
- **触发器守卫**：迁移 `00225` 扩展 `guard_harness_history_immutable()`，仅在 `oma.allow_history_prune = 'on'` 且 `OLD.entry_seq <= sealed_through_seq AND OLD.entry_seq <= compacted_through_seq` 时放行删除，其它情况维持原拒绝语义。
- **配置项**（无论开关是否开启均校验）：`prune_min_age`（默认 `168h`，≥ `24h`）、`prune_batch_rows`（默认 `500`，`1..500`）、`prune_max_rows_per_job`（默认 `50000`，`1..50000`）。

## 形式化验证

实际已实施协议使用 Quint 模型 [transcriptSegments.qnt](../../../specs/cloud-harness/transcriptSegments.qnt) 与场景集 [transcriptSegmentsScenarios.qnt](../../../specs/cloud-harness/transcriptSegmentsScenarios.qnt) 校验（与描述早期抽象设计的 [tieredTranscript.qnt](../../../specs/cloud-harness/tieredTranscript.qnt) 独立并存），已接入 [check-harness-model.sh](../../../scripts/check-harness-model.sh) 与 [协议模型清单](cloud-harness-protocol-model.md)。

### 验证命令

- 全部模型：`./scripts/check-harness-model.sh test` 与 `./scripts/check-harness-model.sh verify`
- 单独运行类型检查与 17 个场景测试：
  `cd specs/cloud-harness && npm exec --prefer-offline --yes --package=@informalsystems/quint@0.35.0 -- quint typecheck transcriptSegmentsScenarios.qnt && npm exec --prefer-offline --yes --package=@informalsystems/quint@0.35.0 -- quint test transcriptSegmentsScenarios.qnt --backend=typescript`
- 单独运行 TLC 穷举检查（`maxSeq = 3`、`maxSegs = 4`、`maxTurns = 2`、2 个 Worker，各项故障/导出/中止预算为 1；实测 7,617,080 不同状态、生成 675,998,753 状态、深度 42、15 核耗时 13min 22s，零错误且 `progress` 成立）：将 `Check.tla` 中 `EXTENDS harness` 替换为 `EXTENDS transcriptSegments` 后执行 `quint compile --target=tlaplus --apalache-version=0.62.4` 与 `tlc2.TLC -workers auto Check.tla`。
- ITF 轨迹一致性重放：见 [cloud-harness-trace-conformance.md](cloud-harness-trace-conformance.md#transcript-封段与清理重放) 与 [trace_conformance_postgres_test.go](../../../internal/harnesstranscript/trace_conformance_postgres_test.go)。使用 `just model-traces-transcript-segments` 重放 8 条固定轨迹（可通过 `HARNESS_TRACE_DIR` 追加随机 MBT 轨迹；实测 8 条固定 + 64 条随机共 72 条全部通过隔离 PostgreSQL 校验）。

### 模型动作与实现映射

| 模型动作 | 对应代码 |
|---|---|
| `register` / `upload` / `verifyUpload` / `attach` | [seal.go](../../../internal/harnesstranscript/seal.go) `uploadAndAttach`、`attachSegment` 与 [harness_transcript_segments.go](../../../internal/db/harness_transcript_segments.go) |
| `expire` / `takeOver` / `resume` | [seal.go](../../../internal/harnesstranscript/seal.go) `resumePending` 与 `TakeOverHarnessSegment`、`AbandonHarnessSegment` |
| `pruneBound` / `pruneVerify` / `pruneCommit` / `pruneAbort` | [prune.go](../../../internal/harnesstranscript/prune.go) 与 `PruneHarnessEntries` |
| `deleteSession` | [sessions.go](../../../internal/db/sessions.go) 与 `markSessionHarnessSegmentsDeleting` |
| `gc` | [cleanup/worker.go](../../../internal/cleanup/worker.go) 对象回收路径 |
| `exportSnapshot` / `exportReadTail` / `exportFinish` | [export.go](../../../internal/harnesstranscript/export.go) `ExportThread` 与 `LoadHarnessTranscriptSnapshot` |
| `discardTurn(fallback)` | [harness_conversation_runtime.go](../../../internal/db/harness_conversation_runtime.go) `discardUnvalidatedHarnessHistory` |

### 抽象边界与前提假设

- **抽象边界**：单线程模型、无真实时钟、`prune_min_age` 与迟到压缩重放未建模、验证通过后的 S3 静默损坏未建模、故障与导出次数有界；为控制状态空间，段离开 `pending` 时将 `token` 归零，`deleteSession` 归零不再读取的标量/集合字段（保留 `exporter` 与 `pruner` 以覆盖删除后的在途交互）。
- **前提假设**：`owner_ttl` 大于单次上传超时（避免仍在上传的旧所有者被提前接管）；对象删除宽限期 `delete_after` 大于最长在途上传或导出耗时（避免 GC 提前删除正在读取或写入的对象）。

### 关键结论

- **事务内空闲复核属于纵深防御**：`pruneBound` 已把待删上限固定在 `min(sealed, compacted)`，之后启动的新回合序号位于 `compacted` 之后，因此事务内复核空闲主要防范未来逻辑回归；真正的活跃回合越界需要绕过 `pruneBound` 的空闲检查才会触发（`pruneActiveTurnTest`）。
- **令牌与状态围栏有效**：过期接管后旧所有者持旧令牌尝试发布会被拒绝，不会推进水位或覆盖新所有者（`staleAttachRejectedTest`）。
- **`pruned_latest_message_at` 兜底必要**：历史行清理后若新回合被丢弃且 PG 中再无可见消息，缺少兜底会导致 `latest_message_at` 错误归零（`discardWithoutFallbackTest` / `discardWithFallbackTest`）。
- **导出必须使用单次原子快照**：若段清单与 PG 尾部不在同一 `REPEATABLE READ READ ONLY` 事务固定，并发封段加清理会造成导出区间缺行（`nonAtomicExportTest` / `atomicExportTest`）。

## 运行保障

- 限制后台并发、单次扫描和解压预算，S3 请求设超时并退避重试。归档积压不触发业务写入或调度限流。
- 后台按水位差统计积压，不实时维护多维字节计数。监控 River 队列积压、封段失败率、校验失败、恢复延迟和 PG 表及索引体积。超长 Turn 或 S3 故障期间 PG 仍可能增长，需配置容量告警。

## 运行与熔断

- **验证隔离与完整性**：逐条比对导出结果与 PG 原文，覆盖并发清理、跨段读取、多次压缩后旧 Checkpoint 可回收、长 Turn 结束后清理恢复、清理后丢弃新回合仍能恢复消息时间，以及输入、工具结果、系统提示、技能、时间和 MCP 注入 ID 跨压缩重试时的 `HasMessageID`、`AppendEntries` 与 `HasInvalidMessageID` 行为。
- **默认运行与熔断**：`harness_transcript.enabled` 默认为 `true`，直接运行 Seal + Prune；异常时通过配置 `harness_transcript.enabled: false` 紧急停用，按需从已校验的归档段恢复并核对缺失行。
