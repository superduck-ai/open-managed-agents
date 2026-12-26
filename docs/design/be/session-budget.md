# 会话预算与请求计费

会话和部署可以在创建时设置 USD 预算，金额使用整数字符串表示美分。部署创建的会话继承预算；会话预算修改必须高于累计费用，移除后不能重新添加。带预算的最终 Agent 快照中的 `model.id`（兼容字符串 `model`）必须引用已配置价格的模型，缺价时返回 400 `invalid_request_error`（携带稳定错误码 `error.code = "model_not_budgetable"`）；metadata 和工具配置中的同名字段不参与校验。

模型费用由模型代理完成每次请求时生成预算费用，写入 `span.model_request_end.billing`；不再从 Worker 的回合汇总结果合成计费事件，避免重复计费。预算查询优先读取主分支的 `model_usage` 协议，同时兼容旧事件的 `usage`；外置事件摘要保留计量字段。计费入口只接收固定的四项整数 Token 计数，不解析 Worker 汇总格式。输入、输出、缓存读写分别按请求开始时固定的文件目录价格快照计算，使用十进制有理数汇总。上游响应中的 `server_tool_use.web_search_requests` 保留到 `model_usage`。成功的 `web_search` 工具调用另按写入时的 `agent.tool_result.tool_price` 计算工具费用；没有 `tool_price` 的旧调用仍按每 1000 次 5 元、1 美元 = 7.2 元计算。会话 `list_cost` 对外按 CMA 契约以整数美分字符串输出（由精确美元之和四舍五入到最近美分），同时单独写出保留 6 位小数的 `model_cost_usd`、`tool_cost_usd` 与 `runtime_cost_usd`。运行费用在离开 `running` 时按 `runtime_cost.usd_per_hour` 冻住，不再用每小时 0.08 美元折算活跃时长。`usage.active_seconds` 由 `sessions` 上的引用计数积分标量（`activity_union_micros` / `activity_active_threads` / `activity_last_at`）以 $O(1)$ 计算，`stats.active_seconds` 由 `activity_sum_micros` 计算；持久化 `sessions.usage` JSONB 不再写入 `active_seconds`，公开响应与 `session.usage` 快照统一通过 `sessioncontract` 渲染器输出完整契约字段并与 `session_active_milliseconds` 共存。预算上限仍是整数美分，判断时拿精确的 6 位小数已用美元金额和上限比较。未初始化 usage 的线程 GET 保留 null，与 List 和 SDK presence 一致。

`ModelRequestCents` 在任一非零用量缺少对应单价时保持未知，不把缺价写成 0，分析账本仍据此把请求标为未定价。会话预算使用 `BudgetRequestCents`：模型已有输入和输出单价时，非零缓存读取若缺少读取单价，按输入单价计入 `list_cost`；非零缓存写入若缺少对应单价，优先沿用已有的 5 分钟写入价（Anthropic 目录把通用写入价挪到 5 分钟后会留下空的通用写入价），否则按输入单价计入。因此这类请求不会从预算汇总中消失，达到上限后仍停止新的模型请求。思考输出、图像输出等仍无法区分的类别继续保持未知，不按普通单价猜测。

事件持久化后汇总费用，达到预算时，在同一数据库事务内锁定会话、核对预算仍与计量时一致，记录 `budget_reached_at` 并追加 `session.usage` 和带 `budget_reached` 原因的空闲事件。写入失败会整体回滚并向上返回错误，允许事件桥重试；已提交的触顶转换不重复生成事件。提交后同时发布 SSE 并将生成事件交给 Webhook 队列。单会话与单线程读取在汇总费用失败时返回错误，不再以缓存费用伪装最新结果。输入边界仅接受工具结算和中断事件。此机制为请求完成后的检查，不保证当前请求费用不超过预算。在 Cloud Harness 中，当 `span.model_request_end` 派发可执行工具（`TurnActionRunTool`）时，预算暂停（`session.thread_status_idle` → `session.usage` → 带 `stop_reason=budget_reached` 的 `session.status_idle`）推迟到该批在途工具全部结算（`BatchReady`）后、下一轮模型请求开始前执行，避免 `agent.tool_result` 晚于 `session.status_idle(budget_reached)` 落地。

迁移 `00096_session_budget.sql` 添加预算字段；`00097_usage_records.sql`、`00098_llm_model_prices.sql`、`00099_model_price_catalog.sql` 添加计费表。当前标价改读文件，旧价格目录表及数据保留到滚动发布和回滚窗口结束。四个迁移均位于 main 的 `00095_unified_llm_models.sql` 之后，避免已升级 main 的数据库因缺失较低编号迁移而启动失败。预算字段参与 `session.updated`、会话 SQL 更新和部署执行配置的变化检测，确保仅修改预算时不会被无变化保护跳过；会话用量与统计沿用主分支的活动时间投影，预算列与投影列一起扫描。

## 数据库升级与旧分支开发库

从 main 升级可直接执行正常启动迁移，不需要允许乱序迁移或修改 Goose 历史。`TestBudgetMigrationsUpgradeFromMainPostgres` 在隔离 PostgreSQL schema 中分别准备版本 95、99 和当前 main 版本 167 的基线，再调用生产迁移入口两次，验证各自缺少的迁移仅执行一次并升级至版本 170、预算字段与历史计费表齐全、旧目录数据仍可读取、原会话保留，以及主分支的 Worker Claims、Provider Backend 和 Provider Slug、组织级 Provider 和统一 `models` 字段仍然存在。

曾运行本 PR 旧版本的开发数据库不属于这条升级路径：旧预算与计费迁移曾使用 77–79，价格目录曾使用 80、83 或 84，随后又占用过与 main 冲突的 87–90。Goose 只记录版本号，不识别文件改名；这类库可能重复建表，也可能因旧编号占用了主分支版本而跳过线程指标、活动投影、文件实例或 Provider Slug 等迁移。仅为建表增加 `IF NOT EXISTS` 不能修复迁移历史。

若开发库已按旧版 PR 执行 147–149，也要先备份并核对 Goose 历史，再升级到当前版本。当前 main 的 147–149 属于飞书渠道迁移，PR 的费用账本和 Responses 迁移位于 169–170。

对于可丢弃的分支测试库，应停止使用该库的服务，确认数据库地址并按需备份，然后创建一个全新的独立测试数据库，将测试配置指向新库，再执行正常迁移和种子初始化。验证通过后再决定是否删除旧库；不要重置共享或生产数据库。需要保留数据的旧分支库应先备份，在副本中逐项核对实际表结构和 Goose 历史，制定专门的数据迁移方案；不能直接删除或批量改写 `goose_db_version`。本 PR 不自动改写这类库的历史。

升级回归使用 `TEST_MIGRATION_DATABASE_URL` 指向隔离 PostgreSQL，测试结束后自动清理 schema；价格快照、测试数据、数据库备份及日志只保存在本地，不纳入 Git。

验证包括计费计算、代理请求计费映射、预算输入与事件限制单测，以及隔离依赖环境中的 Go 测试和聊天 roundtrip。真实云沙箱和真实模型凭据的验证需单独执行，脚本上游不能替代该验收。

## 控制台预算状态与国际化

预算界面提供中文和英文词条，金额使用当前语言的 USD 格式，动态金额通过 ICU 参数插值。后端预算错误在界面边界转换为本地化文案，API 错误合同保持不变。

会话详情收到模型结束、用量、空闲或预算更新事件时，重新读取会话的权威预算和累计费用；发送消息被预算门禁拒绝时也触发刷新。已确认触顶时统一显示可调整或移除预算的警告，并禁止继续发送普通消息，不再同时显示原始协议错误。该同步不从局部或分页事件列表自行推算累计费用，预算修改仍以服务端响应为准。

编辑原本没有预算或已移除预算的会话时，不显示预算输入，避免提交服务端不支持的新增预算请求。

运行中的会话也可以调整已有预算。替换预算时，写入事务持有会话行锁，按已提交的计量事件核对新上限。若上限不高于累计费用，本次修改和对应的 `session.updated` 一起回滚。模型请求完成后，服务端重新读取当前预算，再判断是否触顶。

回归测试覆盖半分舍入边界、搜索用量透传与数据库聚合、触顶写入失败回滚及重试、重复触顶和预算已变更时的隔离，以及会话预算字段的创建/编辑限制。

## 预算门禁与恢复

新的模型请求必须先持久化 `span.model_request_start`。写入处在 Session 行锁内检查 `budget_reached_at`，触顶时返回明确预算错误；模型代理在调用上游前返回 400，并设置 `X-Should-Retry: false`。已经保存的开始事件可幂等重投，已开始请求的结束事件和工具结算不受此门禁影响。

提高或移除预算后，输入接纳以当前 `budget_reached_at` 为准，旧线程 idle 事件中的 `budget_reached` 不再单独阻止消息。前端同样使用重新读取的预算与累计费用判断是否触顶，保留工具待确认状态的限制。

DSH Brain 的 Messages、Chat Completions 和 Responses 共用模型代理。Brain 刷新会话上下文时读取预算和标价，由模型代理统一执行预算检查。模型请求在转发前被 OMA 的预算门禁拒绝时，Brain 保留当前步骤和已序列化的请求。等待期间，Brain 持当前 Worker 凭据，通过 `HEAD /v2/sessions/{code_session_id}/budget` 查询状态。提高或移除预算后，它重新提交同一请求，由后端在 Session 行锁内再次检查预算。预算查询遇到临时连接失败时，Brain 继续等待。当因预算暂停的线程重新开始模型请求时，服务端在同一事务中恢复该线程的运行状态并写入请求开始事件，即使其他线程已使会话进入运行状态。工具结果和用户输入保留在原回合中。

等待可以取消，期间占用一个 Brain 执行槽位。若 Brain 在等待时退出，未完成的输入沿用现有的中断恢复逻辑。滚动升级时先更新所有 API 副本，再更新 Brain。沙箱内独立运行的 Claude Code Worker 沿用自身的错误处理。

Cloud Harness 触顶时不再发送会话级 cancel 取消活跃回合，而是按 CMA 顺序写入 `session.thread_status_idle(budget_reached)`、`session.usage` 和 `session.status_idle(budget_reached)`。已返回的工具调用正常完成并写入历史，下一次模型请求在 `span.model_request_start` 处被预算门禁拒绝（`ErrSessionBudgetReached`）时，`harnessworker` 通过 `ParkHarnessBudget` 将 `harness_thread_state` 置为 `waiting_budget` 并释放模型租约与消费槽位（不消耗失败重试次数）。若原投递在挂起后重投，Worker 识别 `waiting_budget` 并确认该投递，不使用空租约执行任务。提高或移除预算时，`UpdateSession` 在同一数据库事务内清除 `budget_reached_at` 并将该会话下所有 `waiting_budget` 线程唤醒为 `pending` + `wake_pending=true`（分配新的 `resume_input_uuid` 与 `resume_input_kind=budget_resumed`），随后触发 `TriggerHarnessWake` 与 `TriggerHarnessTurnDispatch`；Worker 领取同一回合与任务继续发起下一次模型请求，并在写入 `span.model_request_start` 时自动恢复 `session.status_running` 与 `session.thread_status_running`，无需用户重发输入。

挂起事务拿到会话锁后重新检查预算。若提高或移除预算已先提交，回合直接回到 `pending`，保留原输入标识，由 Worker 重投原消息。两条路径都在同一事务内校验未过期的当前租约、退还本次领取增加的 1 次尝试并撤销模型租约。过期或已换代的请求返回 `ErrWorkerEpochMismatch`，不能退还新 Worker 的尝试次数。见[重放测试](cloud-harness-trace-conformance.md#p3-预算与回合重放)。

回归覆盖供应商限定模型的价格与预算校验、同名模型的供应商隔离、触顶后新请求拒绝及迟到结算、提高和移除预算后的消息接纳，以及详情页旧 idle 事件下的发送恢复。

`chat.brain-budget` 在启动后端前写入独立的只读标价快照，为 `default` Provider 提供 Narrows 测试标价。预算恢复用例使用固定价格，不依赖外部标价服务。

## 主分支模型目录与分析费用

计费读取当前组织全部 Provider，使用统一的 `Models` 条目提取模型 ID。限定模型优先并保留 Provider 身份；裸模型名只在组织内唯一时解析，多个 Provider 同名时拒绝，不按添加顺序选择。选定 Provider 的模型缺价不会回退到其他 Provider。分析筛选项使用同一组织模型目录，费用与预算仍归属发起请求的工作区。

`span.model_request_end.billing` 继续用于预算兜底；分析账本从事件保存的 `_model_price` 和实际用量独立执行严格计价，缺少任一非零用量对应的单价时保持未定价。旧事件没有价格快照时仅保留已记录的历史费用，不查询当前价格回填。大事件外置摘要保留模型 ID、价格快照、错误标记、用量和预算费用，避免账本丢失模型身份或价格来源。计量 JSON 解析失败会返回错误，使事件与账本事务回滚，不能静默保存为已结算行。

回归覆盖版本 95、99 和 167 到 170 的正常升级与重复启动、组织模型与工作区优先级、跨组织价格隔离，以及缓存缺价、免费、已知单价下预算和分析账本的不同语义。

Brain 从 `session_context.billing` 读取共享会话预算和当前模型价格；`narrows` 与兼容 slug `default` 读取 Narrows 源，工作区其他 slug 使用 OpenRouter 参考价。固定 slug 为 `organization` 的组织 Provider，仅在 BaseURL 主机名精确等于 `narrows-gateway.test.seewo.com` 时兼容使用 Narrows；其余组织 Provider 使用 OpenRouter。Narrows 缺价不跨来源回退。有预算且缺价的请求在上游调用前拒绝，预算触顶仍由开始事件事务做最终门禁。协议和文件部署说明见 [标价文件缓存](model-price-file-cache.md)。

预算触顶后，状态写入事务忽略迟到的会话／主线程 running、rescheduling 和非 budget_reached 的 idle，避免 Worker 报告覆盖公开暂停原因。子线程状态、在途请求结算以及终止／删除仍允许写入。提高或移除预算清除触顶标记后，普通运行与结束状态恢复接收。

### 供应商实际费用

`response_costs` 支持 Messages、Chat Completions 和 Responses，流式与非流式均适用。普通 API 调用及 Brain 会话代理共用实际费用优先的结算规则，写入用量账本并累计会话预算。

部署在可选运行配置文件的 `pricing.response_costs` 下按供应商 slug 配置币种、汇率和 `protocols`。每种协议显式配置 `non_streaming`、`streaming`，各自包含相对于原始响应或 SSE data 的 `amount_pointer`；流式可通过 `event_pointer` 和 `events` 筛选事件。未配置的协议或模式不提取实际费用。供应商扩展字段、费用载体位置与筛选条件完全由私有配置决定；标准协议代码只负责用量和终态判断。旧顶层 `amount_pointer` / `stream_event` 仅兼容 Messages，不能与 protocols 混用。

服务默认读取主配置所在目录的 `optional/optional.yaml`。鲸云新建独立 ConfigMap `oma-optional-config`，在其 `data` 下添加 `optional.yaml`，并将 ConfigMap 挂载到 `/etc/open-managed-agents/optional/`。`oma-config` 无需添加路径。其他部署可通过 `optional_config_file` 覆盖默认位置。升级时若主配置中已有 `pricing.response_costs`，将规则移到可选文件，原位保留标价快照和刷新设置。文件在 HTTP 服务组装时读取一次，更新后需重建 Pod。默认文件缺失时按标价估算；显式文件缺失、文件不可读或无效时记录警告并继续启动。后续可在同一文件中添加有独立默认行为的可选配置。

非流式从完整响应读取。Messages 流式从最终 `message_stop` 读取；Chat Completions 从 `choices: []` 的用量尾块读取，包括 `include_usage` 省略、true、false；Responses 从 `response.completed`、`response.incomplete` 或 `response.failed` 的 `response` 对象读取。这些是部署配置示例对应的位置；Responses 流式的路径必须包含 `/response` 前缀，代码不自动补充。失败响应若携带有效金额仍记账，incomplete 不视作成功完成，重复终态不重复结算。金额必须为非负十进制字符串，最多 12 位小数；明确的零费用有效。缺失、非法或未收到最终事件时使用请求开始时固定的标价估算，不把缺失视为零。费用从可信上游响应提取，不采纳客户端提交的费用。

普通 API 和非 Harness 会话代理共用解析和精确有理数换算。实际费用优先于标价计算，按现有合同四舍五入至美元美分；`usage_records.provider_cost` 保留原币小数金额、币种、汇率和换算后的美分，避免丢失小额请求原值。无实际费用时该字段为空。会话结束事件的 `billing.list_cost` 使用换算值，`billing.source` 为 `provider`，现有预算累计、触顶暂停和预算调整恢复因此使用同一金额。原值保存在事件 `_provider_cost` 中并写入账本；事件超过内联阈值转存对象存储时，数据库摘要也保留该字段，使账本和预算使用相同金额。请求仍只结算一次，实际费用不与标价估算相加。

模型标价继续用于请求前的预算可用性校验和 Brain 价格上下文；配置响应费用不能绕过缺价门禁。当前按请求取整的预算精度不变，低于半美分的实际费用可能折算为零美分，原币金额可用于后续对账；此变更不引入跨请求小数累加。

### Cloud Harness 计量与预算恢复

新 Cloud Harness 请求按启动时冻结的价格和实际观察到的累计 token 计费，供应商金额不进入计费事件。历史请求保留原有计费语义。缺少用量时不推算消耗。详见 [Token 用量账本](cloud-harness-llm-ledger.md)。

上一笔结束事件可能已提交，而触顶事件尚未写入。Cloud Harness 在会话行锁内、启动模型前读取模型与工具费用增量汇总，加上已记录的运行费用。基数缺失或失效时由原始事件重建。达到上限时拒绝启动，事件发布层重新检查触顶。带工具调用的模型结束也执行检查。已在途的调用仍可能导致超额。

Cloud Harness 的模型、工具、控制和线程事件写入沿用同一 Yourbatis 事务中的运行费率快照。Harness Worker 与 Tool Worker 从共享价格目录构造计费器；模型请求入口检查预算触顶和缺价，历史 `billing.list_cost_micro_cents` 按 micro-cents 精度转换为美元后参与汇总。

已持久化但尚未结算的[请求用量](cloud-harness-llm-ledger.md#结算状态)在旧租约失效后可以恢复。启动和短重试在会话锁内同时查询已计费用和[待结算费用汇总](cloud-harness-llm-ledger.md#待结算费用的增量汇总)。多笔待处理用量均可定价且全额加上已计费用仍严格低于预算时，可以先准入，后台继续补记。否则每批最多补记 4 笔可恢复用量，批满时提交并重新取得会话锁、检查预算和租约。补记恰好触顶时只提交结算，拒绝新发送。正常在途请求仍可完成。

### 软预算验证

[softBudget](../../../specs/cloud-harness/softBudget.qnt) 按每次应用层模型尝试检查准入，包括复用同一个 StartID 的短重试。启动以预算检查和准入的原子决策为准。已准入的请求可以超额完成，不预留额度。模型不要求数据库提交和网络发送同时发生。

| 目标 | 检查方式 |
| --- | --- |
| 达到上限后禁止新启动 | `noStartAfterCap` 记录准入时已提交的费用，要求严格小于上限，即使触顶标记还没写入 |
| 在途请求可完成，按用量结算 | `exactSettlement` 对照各次返回的 Token 与累计用量、费用，验证失败结算、超额完成和重复回放。弱公平下最终完成或拒绝新请求，另一个在途请求也必须完成 |
| 重试和换代必须重新检查 | `freshAdmission` 对照实际启动数与经过检查的启动数，运行时检查租约代次。旧 Worker 不能再发起尝试 |

[Worker 的 OnStart](../../../internal/harnessworker/direct_runtime.go) 在每次复用同一请求前调用 [CheckHarnessModelRetry](../../../internal/db/cloud_harness_turns.go)。事务先锁会话，读取预算与已提交费用，再锁线程并按数据库当前时间复查模型和执行租约、两处 epoch、活跃 Code Session、回合身份、运行状态和已有启动记录。预算触顶和失租同时发生时拒绝旧 Worker 写回。复查不续租、不重复发布开始事件、不改变冻结单价。通过后释放事务锁，再向上游发送。

若仍持有租约但预算触顶，Worker 用前一次响应的事实关闭原请求。`HarnessModelRetryBlocked` 仅落结束事件和用量，不触发回合失败或普通重试。发布层复核预算，Worker 沿用 `ParkHarnessBudget` 挂起或在并发提额后重新投递。若租约过期或复查出错，当前尝试停止，不发起上游调用。准入失败不参加模型错误退避。

预算拒绝与挂起分两步执行。挂起时持有会话锁，重新锁定线程，在锁等待结束后按数据库当前时间验证模型与执行租约、活跃 Code Session 和 epoch。只有仍持有租约的 Worker 可以退还尝试次数并转入等待或重新排队。失租时直接请求重投，禁止继续调用普通释放逻辑。参见[软预算轨迹重放](cloud-harness-trace-conformance.md#p4-软预算与-worker-换代)。

**修复前的反例**保留在 `legacyStep`。TLC 检查 `noStartAfterCap` 得到以下路径。

1. A 在累计费用为 0 时获准启动，B 已在途。
2. B 结算 4 个 Token，单价为 2，累计费用恰好达到上限 8。
3. A 收到可短重试且没有用量的错误。
4. A 复用原许可再次发起请求，启动时已花费 8。

[确定性场景](../../../specs/cloud-harness/softBudgetScenarios.qnt)的 `cachedInlineTest` 还覆盖 B 在短重试等待期间才结算的次序。默认 `step` 验证每次尝试都重新检查的协议，`just model-check` 保留反例，`just model-verify` 穷举目标协议。[Worker 回归](../../../internal/harnessworker/llm_retry_integration_test.go)用本地 HTTP 端点核对实际发送次数。[PostgreSQL 回归](../../../internal/db/harness_metering_postgres_test.go)覆盖触顶标记迟到、过期 epoch、等待锁期间失租、关闭原请求和预算挂起。

在仓库根目录复现修复前的路径，预期命令返回非零并报告 `noStartAfterCap` 违反。将 `legacyStep` 换成 `step` 可对照修复后的规则。

```sh
npm exec --prefer-offline --yes --package=@informalsystems/quint@0.35.0 -- quint run specs/cloud-harness/softBudget.qnt --step=legacyStep --invariant=noStartAfterCap --backend=typescript --seed=42 --max-samples=500 --max-steps=12
```

模型限定一个已在途的并发请求、一个最多发送两次的请求、两个 Worker 代次和固定额度。失败已返回用量时先结算再延迟重试。崩溃前无可恢复用量时标记 unknown，不虚构 Token，也无法证明丢失的用量已结算。提额、唤醒和价格变化分别由 budget、budgetHarness 和 ledger 模型覆盖。
