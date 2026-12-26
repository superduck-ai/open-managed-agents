# Cloud Harness 会话历史写入方案

方案基于 `416349f2b`。目标是让同一个业务动作生成的公开事件和模型消息语义一致，同时保留各自的顺序、可见范围和恢复方式。取消从第三份日志删除重建两套历史的要求。六个阶段沿用现有表和 API，计量规则保持不变。

## 数据归属

| 数据 | 权威来源 | 读取与恢复 |
|---|---|---|
| 用户可见的消息、状态和投递 | `session_events` | 沿用 Events API 分页、线程可见性和 SSE 回放 |
| 模型实际收到的消息、工具结果和压缩记录 | `harness_conversation_history` 与已归档的线程段 | 按线程和 entry_seq 读取，用 FoldSurface 恢复工作集 |
| 输入处理、工具审批、租约和执行进度 | 现有输入、工具与 Turn 状态 | Worker 按状态及租约继续执行 |
| 模型尝试、用量证据和修正 | [现有计量账本](cloud-harness-llm-ledger.md) | 按请求核对用量，沿用现有汇总规则 |

允许两份历史保存相同文本，用已有输入、消息或工具调用身份关联。每份历史保存其消费方所需的内容，读取时不依赖另一份正文。大附件沿用已有对象引用和权限检查。压缩只改变模型工作集，公开历史保持原样。

## 消息身份和来源

CloudHarness 对照 DeepSeek Harness v4 的 `MessageRoleMap`、`MessageSourceMap` 和会话事件目录。数据库按事件类型保存消息，JSONL 缓存沿用同一消息编解码器。表中的 `entry_id` 在同一线程内标识一条持久化记录，`entry_seq` 负责排序和范围读取。数据库仅以 `entry_id` 保存当前记录的身份，磁盘缓存仅以外层 `id` 保存同一值。解码时从外层组装 `SequencedEntry.ID`。载荷顶层禁止 `id`，即使与外层一致也拒绝。工具调用块的 `call.id` 和操作目标的 `message_id` 属于关联字段。未知且显式可忽略的扩展消息保留原始载荷，同样不得携带顶层 ID。

| DSH 消息或操作 | CloudHarness 身份与来源 |
|---|---|
| `system/message`、`developer/message`、`request/header` | 首次请求写入 `system-prompt`，内容变化时追加新消息。每次压缩后（包括保留区仍存在旧请求头的连续压缩和步内压缩），只要最新 `checkpoint_seq` 之后尚未写入新的 `request/header`，下一步模型提交就会强制以 `compaction` 原因重写请求头，并在能定位上一个系统节点时以 `reset=true` 单点替换该节点。已有工具集合发生增删时写入 `tool-registry`，先列 `tool-addition` 再列 `tool-removal`，有新增时 `headerSeq` 指向同一批次中在前的请求头。请求头的 `header.tools` 保存 `name`、`description` 和 `parameters`，CloudHarness 在其外保留 `systemText`、`systemHeadSeq` 和 `digest` 供恢复。Worker 仍从请求头恢复完整系统提示和工具，避免重复注入。 |
| `user/message` | 真人输入使用输入事件 UUID 和 `source.kind=user`。子代理委派使用委派工具 UUID 和 `agent-message` 来源，`form=relay`，`senderSessionId` 指向发出委派的主会话 UUID。时间、运行时、技能、MCP、压缩指令与续跑消息保留生产者分配的身份和来源。图片、文档属于所属消息的内容块。 |
| `assistant/message`、`tool/call` | 普通回复和中断前缀从该次模型请求的完整模型名取得 `source.kind=model`、`provider` 和 `model`。模型名保留供应商前缀。助手消息包含工具调用时，在同一提交事务中紧随其后按批内次序追加独立的 `tool/call` 日志事件（ID 为 `<assistant message_id>:tool_call:<call_id>`，记录 `turn`、`step`、`callId`、`name`、`arguments`，不进入模型工作集）。工具表的 `message_id` 指向发起调用的助手消息，`call_index` 保留批内次序，`call.id` 保留模型给出的调用 ID。 |
| `tool/result` | 结果有独立的 `<tool UUID>:result` 消息 ID。成功、失败和媒体结果均从 `toolCallId` 派生 `source.kind=tool` 和 `source.callId`，解码校验两处调用 ID 一致；若对应助手消息后存在匹配的 `tool/call` 事件，写入 `sourceEventSeqs: [<tool/call entry_seq>]`（旧历史缺省 `tool/call` 时省略以保持兼容）。公开工具事件 ID 沿用 Events API 合同。 |
| `compaction/start`、`compaction/summary`、`user/message`、`compaction/end` | 压缩成功后在同一事务追加整组事件。摘要计量记录与替换消息相邻，后者使用 `source.kind=compact-checkpoint`、`source.compactionId` 和外层 ID `compaction:<compaction_id>:checkpoint`。 |
| `compaction/prune`、`tool/result` | 每个目标写一对相邻事件。后者保留原工具结果的 `turn`、`step`、原始消息引用、调用 ID、失败状态、附件，以及生产者提供的可选 `error` 与 `meta`。按原位置回放，保留原消息身份。 |
| `image/offload` | 按原始 `entry_seq`、`message_id` 和消息内图片索引定位。图片加载只补齐模型请求中的媒体数据，保留原消息 ID、来源、附件引用和历史正文。 |
| CloudHarness 的 `turn_discarded` | 按 Turn UUID 排除该轮消息及其可见身份，控制记录不产生模型消息。 |

恢复后的 `MessageIDs`、消息、逻辑序号和时间按相同下标排列，经过内存命中、磁盘恢复和部分压缩仍保留对应关系。持久化只接受当前格式，拒绝缺少消息来源、旧的 `compaction-checkpoint` 名称、缺少压缩身份、缺少目标身份、仅保存裁剪参数的记录。模型回复须携带有序块和完整模型来源，工具结果的来源必须与调用身份一致。读取时不推断缺失字段。L2 JSONL 使用 v7，旧缓存失效后从数据库重建。数据库旧记录不迁移，也不自动删除。

[编解码测试](../../../internal/cloudharness/ext/persistence/persistence_test.go)覆盖旧格式拒绝、来源冲突和中断前缀。[PostgreSQL 测试](../../../internal/db/harness_conversation_postgres_test.go)中的 `TestHarnessTranscriptEntryIdentityPostgres` 检查消息、裁剪、图片卸载和检查点的实际载荷以及折叠后的身份。[工作集测试](../../../internal/cloudharness/surface_test.go)覆盖摘要、工具裁剪、图片卸载和丢弃轮次的组合。[Worker 图片测试](../../../internal/harnessworker/image_offload_s3_test.go)使用内存对象存储检查引用、延迟加载与缓存命中。

## 写入边界

基线的 [recordHarnessEventsTx](../../../internal/db/cloud_harness_turns.go) 已经能原子提交两份历史。第一阶段解决的是上游可以分别传入公开文本和模型正文，导致同一回复出现两种内容的问题。

沿用[现有 Worker 时序](cloud-harness-worker.md)。同一阶段的写入共享一个 Yourbatis 事务。跨阶段通过稳定身份和状态机衔接，不跨模型调用持锁，也不要求每条公开事件都有对应的模型消息。

| 提交阶段 | 同一事务内的动作 |
|---|---|
| T1 接纳 | 保存 pending 的 user.message 并登记内部输入，此时没有模型历史 |
| T2 普通主线程开始推理 | 确认输入的 processed_at 并写入请求开始事件。确认只说明已消费 |
| T3 普通步骤成功 | 追加本轮实际输入、注入内容和助手消息，写入允许公开的回复、请求结束事件和回合状态 |
| 并行工具 | 单个结果按调用身份结算，待整批就绪才按调用顺序进入模型历史 |
| 用户中断 | 主线程和子线程共用前缀校验与结算，取消请求和保存有效前缀在同一事务内完成 |
| 子代理委派 | 绑定父工具和子线程，登记子 Turn，并生成父发、子收两份事件 |
| 子代理回传 | 结算子 Turn，保存父工具结果和公开事件，按父批次状态决定是否唤醒 |
| 摘要压缩 | 在同一事务写入检查点和通知。单独的工具剪枝沿用先保存、后通知的流程 |

### 普通助手文本

在 `internal/codesessions` 内用[纯函数](../../../internal/codesessions/harness_assistant.go)从一次步骤结果派生公开内容和模型消息。预览位置决定公开分块顺序，公开文本只取 text 字段，thinking 只公开事件身份和类型。Worker 上报有序 `AssistantBlocks` 和实际捕获的增量。持久化按 `entry_kind` 选择严格 DTO，并由 `cloudharness.ValidateMessage` / `cloudharness.ValidateEntryPayload` 统一在编解码边界校验块类型匹配与必填字段（所有 `UserMessage` 必须显式携带非空且非 `plugin` 的生产者 `source.kind`，真人输入使用 `source.kind = "user"`，系统合成消息如摘要、压缩续跑与上下文注入均使用各自生产者来源，非空 `source.form` 须属于受控 `ContextForm` 集合；未知非关键消息仍通过 `ignorable: true` 保留）。带结构化模型块时核对有序正文，兼容 Worker 将多块用换行合并的表示。主线程和子线程的普通回复正文冲突时，先按 `invalid_response` 提交请求结束事件，保留已有预览引用，再向 Worker 返回 `ErrProtocol`，避免其按成功路径继续。冲突正文不进入最终回复或模型历史。提交失败时优先返回实际写入错误。隐藏输出仍可提交模型消息。

服务层准备附件、对象和协议载荷。纯映射不访问 DB、时钟或随机数。持久化层在锁内校验租约和状态、分配线程版本和 entry_seq，沿用原有事务及锁顺序。已提交事件在提交后通知，实时预览沿用现有协议。

### 第二阶段 · 流式中断前缀

用户中断时保留能同时写入模型历史和公开历史的回复前缀。沿用[控制请求和超时降级](cloud-harness-worker.md)，不引入跨进程确认协议。成功发布指服务端预览发布调用成功，不能据此证明浏览器已收到或渲染。

```mermaid
flowchart TD
    A[Worker 锁内冻结预览] --> B{请求已开始且尚未结束}
    B -->|否| C[不追加前缀或重复关闭请求]
    B -->|是| D{快照与当前运行实例匹配}
    D -->|否| E[按无前缀取消]
    D -->|是| F[一次派生模型消息与公开字段]
    F --> G{前缀有效且可恢复输入}
    G -->|否| E
    G -->|是| H[追加输入和 interrupted 助手消息]
    H --> I[按预览 ID 写入公开事件]
    I --> J[写入 cancelled 请求结束事件]
    E --> J
```

- [Worker](../../../internal/harnessworker/model_stream.go) 在同一把锁内推送增量、更新每块的已发布字节数并冻结快照。文本按首个非空增量排序。预览发布失败后，后续文本仍可参与正常完成，中断快照只截取成功发布的前缀。冻结后拒绝迟到增量。
- [中断事务](../../../internal/db/harness_interrupt.go) 按 Code Session、Turn 和 Worker epoch 查找对应请求。仅在运行中的模型阶段接纳 Turn UUID、线程 UUID 和 epoch 完整匹配的快照。工具执行和压缩不接纳前缀。过期或缺少归属的快照不会阻止取消。
- [纯映射](../../../internal/cloudharness/interrupt_prefix.go) 以结构化 Blocks 为准。仅在没有块时兼容旧 Text。忽略空白块和工具块，保留有效正文的首尾空白和流式顺序。有效索引范围为 0 至 4095。相同索引和内容去重，索引越界或同一索引内容冲突时放弃整份前缀，不回退到旧文本。
- 模型侧保存带 interrupted 标记的文本和私有推理块。公开侧只接收文本和推理块索引，复用正常预览的稳定身份。已有 thinking 只引用一次，不重复写入。只有推理时不生成空消息。无前缀时沿用原取消事件的预览清理引用。
- 缺少线程历史，或主线程首次输入对应的已领取 Turn 缺失、正文为空、仍待还原或文档尚未准备时，双方均不追加前缀。输入读取、解析或写入出错时回滚事务。中断不触发外部对象读取，工具清理与线程唤醒沿用原规则。

### 第三阶段 · 工具调用与并行结果

一条助手消息发出的调用构成一批。公开事件按实际提交顺序可见，下一轮推理和模型历史按原调用位置读取。一次调用失败也算已有结果，空字符串是有效输出，只有未写入结果的工具仍需等待。

```mermaid
sequenceDiagram
    participant W as Worker
    participant S as 结算服务
    participant P as PostgreSQL
    W->>S: 助手消息与调用 A、B
    S->>P: 校验调用并在同一事务登记助手消息、工具和可见事件
    S->>P: B 先完成，提交 B 的结果与公开事件
    S->>P: B 重投，沿用已提交结果
    S->>P: A 完成，提交 A 的结果与公开事件并推进批次
    W->>P: 按所属助手消息读取批次
    P-->>W: 按 call_index 返回 A、B
    W->>S: 下一步模型完成
    S->>P: 按相同顺序追加工具结果与助手回复
```

1. **接纳调用**。[步骤派生](../../../internal/codesessions/harness_assistant.go)核对结构化助手块与待执行列表的数量、顺序、调用 ID、名称和参数原串。两者来自同一次 Worker 提交，参数不做 JSON 重排。含工具的可见文本按块直接拼接。冲突时关闭请求为 `invalid_response`，不派发工具，也不发布冲突的调用。无结构化块时从已校验列表构造模型调用。审批、工具隐藏与授权沿用原规则。
2. **结算单项**。同步工具、沙箱和 MCP 回调、策略拒绝、沙箱准备失败共用[工具结果快照](../../../internal/codesessions/harness_tool_outcome.go)。调用方只提交一次结果。公开事件与模型结果共用文本、失败标志和媒体来源，存储时允许将图片替换为附件引用。普通工具使用 `tool_use_id`，MCP 使用 `mcp_tool_use_id`，内部 Skill 不发公开结果。中断和子代理报告保留专属文案。
3. **核对异步归属**。沙箱回调匹配工具、执行记录、Code Session 和尝试次数。MCP 回调匹配工具、Code Session、会话、线程及执行回合。过期结果不结算，子线程 MCP 无法解析公开线程身份时重试，不回退到主线程。原有事务锁内复查状态，结果首次写入与公开事件、批次推进原子提交。重复结果不覆盖正文，必要时复用已有唤醒。
4. **按批恢复**。[批次校验](../../../internal/cloudharness/tool_batch.go)要求定位工具在批内，工具 UUID 和调用 ID 各自唯一，调用位置从零连续，所有成员属于同一助手消息。批次成员由原始事务登记的工具行确定，不引入独立清单。Worker 和历史写入共用[结果转换](../../../internal/db/harness_tool_batch.go)，保留失败状态、空输出、换行和图片元数据。未完成的批次可以推进可执行的后续工具，但不能交给模型。整批进入压缩时先追加结果。正常推理时在下一步结算写入历史。中断时先补齐未完成工具的中断结果。

### 上下文压缩与模型历史恢复

迁移 `00231` 与 `00232` 更新 PostgreSQL 事件类型约束与检查点索引。用户和工具的普通消息与替换事件共用类型。针对这两类事件，写入事务同时设置 `is_replacement`，检查点查询仅匹配替换型 `user/message`。SQL 不解析正文，以允许文本含 JSON 转义的空字符。事件名写入 `entry_kind`，新事件按 DeepSeek 的字段名编码，`surfaceOp` 和 `sourceEventSeqs` 放在 `entry_data`。外层 `entry_id` 仍为唯一记录身份。`message_id` 引用被替换的工具结果，`compacted_through_seq` 保留 CloudHarness 的逻辑覆盖边界。

- 追加消息使用 `surfaceOp="append"`。`user/message` 的 `role`、`source`、`content` 直接位于载荷顶层，其余四类事件使用 `turn`、`step` 和 `message`。图片通过 `attachment.attachmentId` 指向私有附件。文档、文件来源等额外输入信息按需保留在 `input`，独立文本按需保留在 `inputText`。
- 助手正文按原顺序保存 `reasoning`、`text` 和 `tool-call`。工具参数为字符串，私有回放信息进入 `source.replayState`。模型适配器按内容块收集文本、推理和工具参数增量，`stream` 保留起始毫秒和相邻增量间隔。无可用增量时写空数组。已报告的计量进入 `usage`，中断前缀带 `interrupted=true`。
- 摘要覆盖水位与计量范围分开计算。按恢复后的工作集遍历，排除请求头、未知占位和受保护的首个系统节点，计入覆盖区间内的系统与工具变化消息。已有检查点和裁剪结果使用替换后的事件序号。没有有效目标时拒绝写入。
- 单独裁剪按目标依次写入 `compaction/prune → tool/result`。计量事件保存 `shadowedRange`、按工作集顺序排列的 `shadowedSeqs` 和启发式估算 `shadowedTokenCount`。替换事件通过 `surfaceOp.op=replace` 和 `sourceEventSeqs` 指向同一目标，回放直接使用持久化的内容。预算和标记仅在写入时生效。
- 摘要事务依次写入 `compaction/start → 保留区的裁剪事件对（可选） → compaction/summary → user/message → compaction/end`。开始和结束表示已提交的压缩边界。失败事务整组回滚。摘要记录包含原始摘要块、计量字段、模型路由、生成上限和可用的用量及模型输出。直接提供摘要的非模型写入使用 `local/provided-summary`。只有私有历史保留模型输出。
- 检查点的 `sourceEventSeqs` 依次包含开始事件、摘要事件和被替换的工作集事件。后续压缩引用上一检查点或工具替换事件的物理序号。工作集的逻辑序号仍取原位置。`checkpoint_seq` 指向替换消息，`tail_seq` 继续推进到结束事件。恢复时拒绝残缺事件组、来源冲突与错误的替换范围。

[独立压缩任务](../../../internal/harnessworker/compaction.go)处理整个已读工作集。[步内压缩](../../../internal/harnessworker/compaction_extensions.go)只覆盖一个前缀，保留后面的消息。两条路径都使用[同一份通知字段](../../../internal/managedagentsevents/compaction.go)，只公开事件 ID、类型和可选的压缩前 token 数。线程路由与处理时间按既有事件通道传递。摘要、裁剪目标和内部序号只进入模型侧。

```mermaid
flowchart TD
    A[按线程读取工作集和序号] --> B{压缩范围}
    B -->|独立任务| C[携带读取时的 tail_seq]
    B -->|步内前缀| D[由最后一条被覆盖消息定位 entry_seq]
    C --> E{锁内尾序号是否相同}
    E -->|否| F[拒绝提交，重新读取后再压缩]
    E -->|是| G[同事务提交检查点、水位和公开通知]
    D --> G
    G --> H{提交已确认}
    H -->|否| I[停止本次推理，不使用未确认摘要]
    H -->|是| J[恢复摘要和保留区消息]
```

- **独立任务**。内部完成帧的 `compacted_through_seq` 取自模型实际读取的 `TailSeq`。缺少边界、空白摘要或意外工具调用都不能完成压缩。[提交事务](../../../internal/db/harness_compaction.go)检查租约、任务与线程尾序号。读取后若有新增记录，整笔提交失败，避免将未读内容纳入摘要。该字段由同进程 Worker 和服务共同传递，无需迁移历史行。
- **单检查点跳过**。自动压力压缩选定安全范围后，如果其中只有一条来源为 compact-checkpoint 的消息，就在调用摘要模型和读取失败冷却记录之前跳过。此时保留已完成的剪枝或前一轮有效压缩，不生成额外摘要或失败记录。范围包含新消息时仍可压缩，手动压缩和上下文溢出恢复保持原行为。
- **步内前缀**。只接受从索引零开始、终点落在已持久化消息上的摘要。保留区工具剪枝随检查点提交。响应丢失时按线程和压缩 ID 核对检查点正文、覆盖序号、事件组和裁剪后的实际结果。失租或明确状态冲突时直接失败。无法确认时，[压缩引擎](../../../internal/cloudharness/ext/compaction/basic/engine.go)阻止步前继续或溢出重试。确认后才移动序号映射。例如原序号为 `[1,3,6,8,13]`，覆盖到 6 后变为 `[6,8,13]`，其中 6 代表摘要。同一步再次覆盖到索引 1 时，覆盖边界为 8。
- **恢复**。[数据库直读](../../../internal/db/harness_conversation_history.go)和[分层缓存](../../../internal/cloudharness/ext/persistence/tiered/cache.go)共用 [RestoreSurface](../../../internal/cloudharness/surface.go)。当前工作集必须完整覆盖 `(compacted_through_seq, tail_seq]`，折叠后的检查点位置、覆盖边界和尾序号必须与水位一致。缓存不一致时回源，权威记录仍不一致则返回错误。历史区间查询仍允许读取指定前缀。恢复按最新检查点生成一条摘要，再应用丢弃回合、图片卸载和工具剪枝规则。检查点自身的位置可以晚于保留消息。
- **摘要格式**。[摘要恢复](../../../internal/cloudharness/ext/compaction/checkpoint.go)保留完整封装文本及已保存的压缩 ID，不再为仅带摘要标签的旧文本提供特殊还原路径。普通摘要沿用原有英文前缀，正文中提到开始标签不会改变消息来源。未存储的来源字段不做推断。

### 多线程投递与子代理结果回传

主线程用 `subagent` 创建子线程，或用 `send_message` 继续同一会话下的空闲子线程。每次委派拥有独立的工具 UUID。复用子线程时只延续该线程的历史，新任务有自己的 Turn 和消息身份。父线程不会将上下文复制给子线程。

```mermaid
sequenceDiagram
    participant P as 父线程
    participant D as PostgreSQL
    participant Q as 直接投递或 JetStream
    participant C as 子线程
    P->>D: 绑定委派工具，登记子 Turn，写父发和子收事件
    D-->>P: 事务提交
    P->>Q: 投递子 Turn 引用
    Q->>C: 通知领取
    C->>D: 领取租约，核对父 Turn、子线程和委派工具
    D-->>C: 返回已登记的委派正文
    C->>D: 结算子 Turn、报告与父工具结果
    alt 批内还有未结算工具
        D-->>P: 保留批次进度，不提前恢复推理
    else 批次完成
        D-->>P: 按当前父任务状态原地推进或登记唤醒
        P->>D: 按调用顺序读取整批结果
    end
```

1. **投递和恢复**。[委派事务](../../../internal/db/harness_subagents.go)清除正文中的 NUL，保留换行和首尾空白，拒绝空串或超过 512 KiB 的正文。首次推理、重投、压缩续跑以及中断前缀写入以 `harness_turns.input_message` 为来源。[投递信封](../../../internal/harnessworker/input.go)沿用 v5 的 `load_from_db=true`。旧信封仍可解码，[Worker](../../../internal/harnessworker/text.go)使用领取时核对过的输入，忽略旧信封里的正文。缺少对应的已领取 Turn 或身份冲突时失败，不从公开事件猜测输入。子 Turn 结束后删除队列行，已提交的模型历史继续独立保存。
2. **两份公开消息**。[线程消息派生](../../../internal/managedagentsevents/thread_messages.go)从同一段文字生成方向相反的两条消息。委派时主线程发送，回传时主线程接收。主线程事件始终使用原 ID，子线程事件使用稳定的副本 ID，`original_event_id` 指向主线程事件。创建事件只在新建线程时写入。
3. **回传和唤醒**。结算先按父会话、父线程与父 Turn 定位委派工具，核对子线程的父级和工具行的 `subagent_thread_uuid`。已结算工具不能再次写入。子线程状态、公开事件、父工具结果和批次推进共用原事务。多个子线程可以乱序结束，父模型仍按第三阶段的批次规则读取结果。投递通知丢失时沿用现有队列和唤醒恢复机制。

[子代理报告](../../../internal/sessioncontract/subagent.go)统一产生报告原文、模型结果、公开工具结果、失败标志和停止原因。线程状态与工具执行是否成功分别表达。

| 结果 | 线程消息与停止原因 | 父模型结果和公开工具结果 |
|---|---|---|
| 正常或达到输出上限 | 传递原报告，`end_turn` | 均为成功。附子线程 ID，按 UTF-8 边界限制为 64 KiB，保留截断及输出上限提示 |
| 步骤被拒绝 | 传递拒绝原因，`end_turn` | 均为失败，公开 `is_error=true` |
| 重试耗尽 | 传递失败说明，`retries_exhausted` | 均为失败 |
| 中断 | 不生成报告消息，`interrupted` | 均为失败。模型区分尚未派发和已派发但结果未知，公开侧沿用中断提示 |

### 第六阶段 · 一致性收尾

- 助手步骤保留 Worker 的预览分块与模型块两种表示。凡进入普通步骤派生且携带结构化模型块的回复，都校验正文，无工具时按换行连接，有工具时按流顺序直接拼接。缺少模型块时从已有消息与调用构造模型内容。压缩摘要走独立提交路径。
- 正常工具结算、中断和子代理回传共用[工具结果构造函数](../../../internal/managedagentsevents/tool_result.go)。普通工具只写 `tool_use_id`，MCP 只写 `mcp_tool_use_id`。调用方保留原有事件 ID、线程归属、处理时间和公开文案，子代理回传仍使用委派工具派生的结果 ID。
- 主线程首次输入使用 `harness_turns.input_message`。投递方只在 `queued` 阶段尝试写回还原的纯文本或准备过的文档。普通内联文本无额外写入。
- 两处写回共用[事件内联规则](../../../internal/storage/inline.go)。以完整 Turn 消息序列化后的字节数为准，超过 32 KiB 或 JSON 字符串解码后含 U+0000（含键名与元数据）时跳过写回，保留原记录及已有对象引用。字面量 `\u0000` 可以内联。序列化、对象读取、租约校验及数据库写入错误仍向上返回。
- 带块的投递只发送唤醒标记。Worker 读取 Turn 后在事务外还原正文，按事件身份和块位置复用已准备的文档，必要时重新准备，再规范化图片。还原过输入、准备了文档或图片块变化时，只有可内联的结果才在当前模型租约下写回 `claimed` 行。跳过写回时使用内存中的准备结果继续推理。准备输入不确认消费，也不追加历史。
- 中断事务只读取已领取 Turn 的输入，不从 `session_events` 猜测正文，也不读取对象存储。保留外置引用的输入和滚动升级期间尚未还原的旧输入可正常取消，但不保留该次前缀。工具续跑、子线程委派和压缩续跑仍使用各自的输入来源。

### 身份关联

| 对象 | 现有身份与用途 |
|---|---|
| 普通用户输入 | Turn 的 InputEventUUID 关联公开事件 UUID，也是普通用户消息的 Entry ID |
| 助手回复 | StartID 标识请求，CodeSessionID 与 StartID 派生公开回复 ID，预览和最终回复共用。模型消息 ID 由线程 UUID 和加锁后的下一版本生成 |
| 工具 | tool.UUID 标识内部实例，call.ID 对应模型调用，MessageID 与 CallIndex 标识所属消息和位置。模型结果与 Worker 共用 `<tool_uuid>:result`，公开结果 ID 由 Code Session 和该值派生 |
| 委派 | 父工具 UUID 同时作为子 Turn UUID、委派工具 UUID 和首次模型输入 ID。子线程 UUID 决定历史归属，父 Turn UUID 决定回传范围 |
| 压缩 | 独立任务使用 task UUID，步内摘要使用 compaction ID。公开事件沿用各自已有的确定性 ID 派生方式 |

上述关联不引入新表或全局幂等键。重试沿用现有作用域、租约及去重规则。

## 故障与恢复

同一阶段的写入失败时整笔回滚。已接纳但未消费的输入保留待处理状态。提交后断线重试沿用原身份去重，通知丢失可从公开历史续读。模型缓存丢失时按[线程封段与清理规则](cloud-harness-transcript-storage.md)恢复，Prune 仍默认关闭。冷段缺失或损坏时报告错误，禁止用公开消息猜测模型输入。

任一权威历史误删后，恢复依赖数据库备份和相应对象。两份历史不能互相完整还原，也不保证重放所有内部操作。若需要额外审计，先明确具体动作和保留字段。

## 第一阶段实施与验收

第一阶段覆盖单线程普通文本回复。后续阶段扩展到中断、工具、压缩恢复和多线程，并统一输入恢复与工具结果的公开字段。暂存版本 `97fd9595` 仅参考类型、白名单和黄金样本。排除间接投递引用、JSON 反向差分、command_fields、model_digest 和全局 SessionFact。

1. [派生与提交测试](../../../internal/codesessions/harness_assistant_test.go)和已有预览单测先覆盖正文冲突、空回复、预览后失败，再覆盖预览顺序、分块、私有推理、隐藏输出和请求结束事件的身份。
2. 集成验收另行检查 T1 至 T3 间故障、过期租约、重复投递及事务回滚，并核对分页、SSE 续读和重启后的上下文。单测只验证提交前的派生与交付合同。

## 第二阶段验收

- [Worker 快照测试](../../../internal/harnessworker/interrupt_prefix_test.go)覆盖空增量乱序、帧发送失败、预览中止与正常回复的独立性。[控制通道测试](../../../internal/harnessworker/control_test.go)覆盖取消后迟到增量。
- [领域测试](../../../internal/cloudharness/interrupt_prefix_test.go)覆盖块去重、冲突、顺序、空白和工具过滤。[事件测试](../../../internal/db/harness_interrupt_prefix_test.go)核对请求边界、预览归属、公开脱敏、thinking 去重与结束事件引用。
- 隔离 PostgreSQL 验收使用 `just test-integration ./internal/db -run '^TestHarnessInterrupt(Prefix|SubagentResumesParent|ClampsStaleTimestampAfterModelStart)Postgres$' -v`。核对无开始事件和旧 epoch 不产生单侧前缀，有效前缀的公开分块与模型正文一致。真实跨实例 SSE 和重连另验。

## 第三阶段验收

- [步骤与结果测试](../../../internal/codesessions/harness_tool_consistency_test.go)覆盖调用缺项、错序、参数冲突、过期回调、Skill 隐藏和两种工具结果协议。[历史测试](../../../internal/db/harness_tool_batch_test.go)穷举三个工具的六种排列，[Worker 测试](../../../internal/harnessworker/tool_test.go)核对缺失结果、重复身份、位置空洞和媒体引用。
- 隔离 PostgreSQL 验收使用 `just test-integration ./internal/db -run '^Test(SettleWaitingHarnessToolTransitionsAndIdempotency|SettleWaitingHarnessToolMultiToolAndSubagentAndCompaction|MixedToolEventDuringPendingWake)Postgres$' -v`。检查并行乱序、重投不覆盖失败结果、整批就绪后恢复及混合工具唤醒。真实队列交付、沙箱和 MCP 执行另验。

## 第四阶段验收

- [压缩引擎测试](../../../internal/cloudharness/ext/compaction/basic/basic_test.go)验证未确认的摘要不能交给后续步骤。[Worker 测试](../../../internal/harnessworker/compaction_confirmation_test.go)覆盖失租、确认失败、响应丢失、剪枝冲突及连续压缩。[事件测试](../../../internal/codesessions/harness_model_result_test.go)核对线程和压缩 ID，检查公开字段不含摘要。
- [恢复测试](../../../internal/db/harness_restore_test.go)覆盖错误水位和检查点身份。[缓存测试](../../../internal/harnessworker/history_cache_test.go)比较冷加载、内存命中、重启后磁盘加载的消息和序号。
- 隔离 PostgreSQL 验收使用 `just test-integration ./internal/db -run '^TestHarness(CompactionAfterFinalText|CompactionAfterToolBatchAndContinue|SubagentCompactionPreservesReport|StepSummaryAtomic|StepSummaryIdempotentReplay|CompactionQueueConcurrent)Postgres$' -v`。检查过期边界回滚、工具续跑、子线程报告、重投及并发。归档对象恢复与跨实例交付另验。

## 第五阶段验收

- [归属和回传单测](../../../internal/db/harness_delegation_test.go)覆盖错误会话、兄弟线程、错误父 Turn、重复结果、双向消息关联及各类失败。[Worker 输入测试](../../../internal/harnessworker/delegation_test.go)验证首次投递、旧信封、恢复和压缩续跑。[进程内 JetStream 测试](../../../internal/harnessworker/input_test.go)核对子线程主题与引用投递。
- 隔离 PostgreSQL 验收使用 `just test-integration ./internal/db -run '^TestHarness(SubagentDelegatesAndResumes|ParallelSubagentsFanInAndIndependentLeases|SubagentStartsWithIsolatedHistory|SubagentAdvancesToNextToolInBatch|SubagentInterruptByTool|InterruptSubagentResumesParent|SubagentCompactionPreservesReport)Postgres$' -v`。核对实际事务回滚、并行租约、父批次唤醒、续聊与中断。跨实例投递、断线重连及真实沙箱另验。

## 第六阶段验收

- 单测覆盖主线程和子线程冲突拒绝、缺失输入、工具结果字段互斥、空文本、处理时间与线程归属，以及更新语句的组织、线程、Turn、状态和敏感参数绑定。
- 隔离 PostgreSQL 验收使用 `just test-integration -p 1 ./internal/harnessworker ./internal/db -run '^TestHarness(ExternalTurnInterrupt|PreparedTurnInput|InterruptPrefix)Postgres$' -v`，检查超大文本、含 NUL 的文本和文档经进程内 JetStream 投递、Worker 读取后中断，以及未还原输入、过期租约、迟到投递和附件引用。对象存储使用内存替身。真实对象存储还原与跨实例中断另验。
