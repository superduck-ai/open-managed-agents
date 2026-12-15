# 会话预算与请求计费

会话和部署可以在创建时设置 USD 预算，金额使用整数字符串表示美分。部署创建的会话继承预算；会话预算修改必须高于累计费用，移除后不能重新添加。带预算的最终 Agent 快照中的 `model.id`（兼容字符串 `model`）必须引用已配置价格的模型；metadata 和工具配置中的同名字段不参与校验。

模型费用由模型代理完成每次请求时生成预算费用，写入 `span.model_request_end.billing`；不再从 Worker 的回合汇总结果合成计费事件，避免重复计费。预算查询优先读取主分支的 `model_usage` 协议，同时兼容旧事件的 `usage`；外置事件摘要保留计量字段。计费入口只接收固定的四项整数 Token 计数，不解析 Worker 汇总格式。输入、输出、缓存读写分别按请求开始时固定的价格目录快照计算，使用十进制有理数计算精确的 micro-cents（1 美分 = `1_000_000` micro-cents）并写入 `billing.list_cost_micro_cents`（同时保留整美分 `billing.list_cost` 兼容历史读路径），跨请求累加、预算触顶判断和提高预算下限校验均基于精确 micro-cents 汇总，仅在对外序列化 `usage.list_cost.amount` 时按半分向上舍入到整美分，避免低单价模型多次小请求每次舍入为 0 绕过预算上限，也保证展示舍入值与精确触顶判断分离。上游流式和非流式响应中的 `server_tool_use.web_search_requests` 保留到 `model_usage`，由费用聚合计入搜索费用。活跃时间与 Token/请求费用分别聚合：`usage.active_seconds` 使用自有线程 running/idle 状态区间的并集，Session 包含 primary 与全部 child，单线程按自己的区间计算；`stats.active_seconds` 保留各线程区间之和。单会话和单线程 GET 刷新用量时使用同一活动时长函数，不用并发模型请求时长之和覆盖公开活动时长。未初始化 usage 的线程 GET 保留 null，与 List 和 SDK presence 一致，不把空聚合伪装为真实零值。

`ModelRequestCents` 在任一非零用量缺少对应单价时保持未知，不把缺价写成 0，分析账本仍据此把请求标为未定价。会话预算使用 `BudgetRequestCents`：模型已有输入和输出单价时，非零缓存读取若缺少读取单价，按输入单价计入 `list_cost`；非零缓存写入若缺少对应单价，优先沿用已有的 5 分钟写入价（Anthropic 目录把通用写入价挪到 5 分钟后会留下空的通用写入价），否则按输入单价计入。因此这类请求不会从预算汇总中消失，达到上限后仍停止新的模型请求。思考输出、图像输出等仍无法区分的类别继续保持未知，不按普通单价猜测。

事件持久化后汇总费用，达到预算时，在同一数据库事务内锁定会话、核对预算仍与计量时一致，记录 `budget_reached_at` 并追加 `session.usage` 和带 `budget_reached` 原因的空闲事件。写入失败会整体回滚并向上返回错误，允许事件桥重试；已提交的触顶转换不重复生成事件。提交后同时发布 SSE 并将生成事件交给 Webhook 队列。单会话与单线程读取在汇总费用失败时返回错误，不再以缓存费用伪装最新结果。输入边界仅接受工具结算和中断事件。此机制为请求完成后的检查，不保证当前请求费用不超过预算。

迁移 `00096_session_budget.sql` 添加预算字段；`00097_usage_records.sql`、`00098_llm_model_prices.sql`、`00099_model_price_catalog.sql` 添加计费表。四个迁移均位于 main 的 `00095_unified_llm_models.sql` 之后，避免已升级 main 的数据库因缺失较低编号迁移而启动失败。预算字段参与 `session.updated`、会话 SQL 更新和部署执行配置的变化检测，确保仅修改预算时不会被无变化保护跳过；会话用量与统计沿用主分支的活动时间投影，预算列与投影列一起扫描。

## 数据库升级与旧分支开发库

从 main 升级可直接执行正常启动迁移，不需要允许乱序迁移或修改 Goose 历史。`TestBudgetMigrationsUpgradeFromMainPostgres` 在隔离 PostgreSQL schema 中执行不含本 PR 四个迁移的 main 历史至版本 95，再调用生产迁移入口两次，验证四个新迁移仅执行一次、预算字段与计费表齐全、原会话保留，以及主分支的 Worker Claims、Provider Backend 和 Provider Slug、组织级 Provider 和统一 `models` 字段仍然存在。

曾运行本 PR 旧版本的开发数据库不属于这条升级路径：旧预算与计费迁移曾使用 77–79，价格目录曾使用 80、83 或 84，随后又占用过与 main 冲突的 87–90。Goose 只记录版本号，不识别文件改名；这类库可能重复建表，也可能因旧编号占用了主分支版本而跳过线程指标、活动投影、文件实例或 Provider Slug 等迁移。仅为建表增加 `IF NOT EXISTS` 不能修复迁移历史。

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

DSH Brain 的 Messages 和 Chat Completions 共用模型代理。只有模型请求在转发前被 OMA 的预算门禁拒绝时，Brain 才保留当前步骤和已序列化的请求。等待期间，Brain 持当前 Worker 凭据，通过 `HEAD /v2/sessions/{code_session_id}/budget` 查询状态。提高或移除预算后，它重新提交同一请求，由后端在 Session 行锁内再次检查预算。预算查询遇到临时连接失败时，Brain 继续等待。当因预算暂停的线程重新开始模型请求时，服务端在同一事务中恢复该线程的运行状态并写入请求开始事件，即使其他线程已使会话进入运行状态。工具结果和用户输入保留在原回合中。

等待可以取消，期间占用一个 Brain 执行槽位。若 Brain 在等待时退出，未完成的输入沿用现有的中断恢复逻辑。滚动升级时先更新所有 API 副本，再更新 Brain。沙箱内独立运行的 Claude Code Worker 沿用自身的错误处理。

Cloud Harness 触顶时不再发送会话级 cancel 取消活跃回合，而是按 CMA 顺序写入 `session.thread_status_idle(budget_reached)`、`session.usage` 和 `session.status_idle(budget_reached)`。已返回的工具调用正常完成并写入历史，下一次模型请求在 `span.model_request_start` 处被预算门禁拒绝（`ErrSessionBudgetReached`）时，`harnessworker` 通过 `ParkHarnessBudget` 将 `harness_thread_state` 置为 `waiting_budget` 并释放模型租约与消费槽位（不消耗失败重试次数）。提高或移除预算时，`UpdateSession` 在同一数据库事务内清除 `budget_reached_at` 并将该会话下所有 `waiting_budget` 线程唤醒为 `pending` + `wake_pending=true`（分配新的 `resume_input_uuid` 与 `resume_input_kind=budget_resumed`），随后触发 `TriggerHarnessWake` 与 `TriggerHarnessTurnDispatch`；Worker 领取同一回合与任务继续发起下一次模型请求，并在写入 `span.model_request_start` 时自动恢复 `session.status_running` 与 `session.thread_status_running`，无需用户重发输入。

回归覆盖供应商限定模型的价格与预算校验、同名模型的供应商隔离、触顶后新请求拒绝及迟到结算、提高和移除预算后的消息接纳，以及详情页旧 idle 事件下的发送恢复。

## 主分支模型目录与分析费用

计费读取当前组织全部 Provider，使用统一的 `Models` 条目提取模型 ID。限定模型优先并保留 Provider 身份；裸模型名只在组织内唯一时解析，多个 Provider 同名时拒绝，不按添加顺序选择。选定 Provider 的模型缺价不会回退到其他 Provider。分析筛选项使用同一组织模型目录，费用与预算仍归属发起请求的工作区。

`span.model_request_end.billing` 继续用于预算兜底；分析账本从事件保存的 `_model_price` 和实际用量独立执行严格计价，缺少任一非零用量对应的单价时保持未定价。旧事件没有价格快照时仅保留已记录的历史费用，不查询当前价格回填。大事件外置摘要保留模型 ID、价格快照、错误标记、用量和预算费用，避免账本丢失模型身份或价格来源。计量 JSON 解析失败会返回错误，使事件与账本事务回滚，不能静默保存为已结算行。

回归覆盖 main 版本 95 到 99 的正常升级与重复启动、组织模型与工作区优先级、跨组织价格隔离，以及缓存缺价、免费、已知单价下预算和分析账本的不同语义。
