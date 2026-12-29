# Session 会话 Viewer 设计

## 目标

Session 详情页同时承担继续对话和检查运行上下文两个职责。页面以 Claude Platform 新版 Session Viewer 作为主从布局、信息密度和事件交互基准，同时保留 OMA 的业务语义、API 合同、shadcn/new-york 组件与明暗主题令牌。

本页面不再使用旧版 `Events / Resources / Agent / Environment / Credentials` 页面级页签。主界面固定由左侧会话转录和右侧 Session Inspector 组成，用户无需离开对话即可查看上下文。

Sessions 列表点击「创建会话」并提交成功后，直接进入刚创建的 Session 详情：`/workspaces/{workspaceId}/sessions/{sessionId}?interactive=true`，聚焦消息输入框。Session 列表创建和编辑、Agent 列表/快速查看/详情发起对话统一经 `ManagedEntityDialog` 分发到 `SessionCreateDialog`，由同一组件管理表单状态、校验与引用加载。弹窗使用 Session 专属 shadcn Dialog，桌面宽度 640px，以单列依次展示 Title、Agent、Environment、Vault 和 Resources；Header/Footer 固定，字段区在窄屏或内容增多时独立滚动。Footer 以留白衔接字段区，不添加横贯弹窗的分隔线；Session 创建弹窗内输入框/选择器统一为 40px、高度与圆角一致，采用 popover 背景和轻量焦点环，禁用态使用 muted 令牌。适配样式仅作用于 `.session-create-dialog`，不覆盖其他功能弹窗。Title 最长 500 字符，Agent/Environment 字段提供管理入口；从 Agent 发起时使用只读引用，凭据库统一采用添加按钮、搜索弹层和可移除标签，集合变化后重置授权确认；引用资源加载失败可重试。提交期间禁用字段、取消和关闭，in-flight ref 阻止同帧重复提交；创建 payload 合同不变。创建失败时留在列表和对话框里显示错误；编辑已有 Session 仍停在列表。不改变列表分页或侧边栏折叠。

创建会话和部署表单共用的环境、凭据库、记忆存储引用选项，在表单挂载以及返回浏览器标签页时重新读取，即使缓存仍在全局 15 秒新鲜期内也刷新。这样从管理入口在其他标签页创建资源后，返回原表单即可选择新资源；后台刷新保留当前表单草稿和已选值。回归用例覆盖跨标签页返回以及缓存仍新鲜时重新打开表单。

## 创建、快速查看与标识符

- 2026-10-13 提供的 `session.har` 中，`2nzfpvkf-rq47.js` 的 `ClippedId` 使用 CSS 裁剪，`CopyableId` 的点击和键盘处理始终向剪贴板传入原始 ID，并通过 Tooltip 与勾选反馈复制结果。`4264g0ol0a34b.js` 使用 `RowEndQuickview` / `SessionSlideOverContent` 展示侧边预览；新建成功后导航到带 `interactive=true` 的 Session 页面。HAR 仅用于核对这些交互，不提交原文件或其中的请求、凭据和账户数据。
- OMA 使用 shadcn Button + Tooltip 实现 `ResourceIdButton`。面包屑、无标题 Session 的标题、摘要中的 Agent/Environment/Vault 和 Inspector 的 Session ID 都可直接复制完整原始值。文本以 CSS 裁剪而非把字符串改成含省略号的 ID；Inspector 和快速查看标题支持完整 ID 换行。点击或 Enter/空格复制，Tooltip 显示完整值，成功后显示勾选与 toast；失败不显示成功状态，传统剪贴板降级路径始终清理临时元素。
- Session 列表使用独立的 TanStack Table + shadcn Table，以 `ID / Name / Status / Agent / Cost / Tokens in-out / Created` 排列，行高 44px、表头 36px，采用细分隔线与 hover 反馈。Agent 优先展示快照或已加载 Agent 列表中的名称和版本，未知时使用真实 ID。ID/Name 链接打开完整会话，行内非交互区域打开快速查看。Cost 保留现有计算，并提示公开定价口径；未知用量和费用保持 `—`。加载使用同尺寸 Skeleton；无会话、无匹配结果和请求失败分别提供创建、重置筛选和重试入口。
- 搜索框移除重复的 ID 前缀；输入完整 `sesn_*` ID 且当前页没有该条目时，防抖 300ms 后按 Workspace 调用 retrieve，在原列表位置显示找到的会话，查询期间展示 Skeleton，找不到或失败时展示错误和重试。按 ID 获取的结果独立于列表分页，查询期间隐藏分页；清除搜索恢复原列表页和筛选。Created/Agent/Deployment/Status 继续使用现有筛选参数和状态预设。
- 列表行尾提供可见的「快速查看」按钮，菜单也提供「快速查看」和「进入对话」。预览使用 shadcn Sheet，读取当前 Workspace 下的 Session 元数据和最新 20 条事件，按后端返回顺序反向展示为正序，不导航、不重置列表筛选、选择或分页。提供加载、错误、空活动与刷新状态；关闭时中止事件请求并忽略迟到结果。切换 Workspace 时关闭预览，禁止将旧预览带入新作用域。
- 快速查看的「对话预览」复用 Session 转录模型的 `platformTranscriptFiltering`，在最新 20 条事件范围内展示消息正文、可展开的灰色思考和工具名称/路径/命令摘要；消息使用现有 Markdown 组件。用量、正常模型请求和线程状态等内部事件不逐条展示，执行错误仍可见。消息间使用留白，不添加逐条分隔线，Header/Footer 也不增加横线。窗口内只有内部事件时明确提示进入完整会话查看历史，与从未有活动的空状态区分；这不是完整轮次加载或 Claude 的轮次切换功能。
- 预览中可复制完整 ID、打开关联 Agent/Environment/Deployment，或进入完整对话。预览只展示近期活动，不在 Sheet 中发送消息或建立 SSE；完整历史、流式转录与审批仍由 Session Viewer 承担。已归档、terminated 或 deleted Session 的按钮使用「查看会话」。
- 可接收消息的空会话显示 shadcn Empty「开始对话」状态，「输入消息」聚焦该 Viewer 的 Composer。归档或终止会话保留只读空状态；发送、停止与工具审批的 API 合同不变。

行点击使用 `Element` 判断交互目标，覆盖 SVG 图标；来自菜单 Portal、实际不属于当前行 DOM 子树的点击不打开预览，避免菜单操作与快速查看同时执行。完整 ID 搜索缓存按 Workspace 和 Session ID 隔离。编辑和归档成功后，取消该 ID 未完成的查询并使用 mutation 返回的完整 Session 同步缓存；归档结果显示已归档状态和只读操作。删除成功后将该 ID 的缓存结果设为 `null`，即刻移除旧行；mutation 失败保留原结果。分页列表仍按原有逻辑刷新，不依赖刷新分页来更新 ID 查询。

验收覆盖完整 ID DOM/复制与失败反馈、列表预览不导航、SVG 和菜单操作不误开预览、跨页 ID 查找及编辑/归档/删除后的缓存同步、空结果重置、单次创建与提交期间关闭保护、标题长度限制和创建后进入交互页面，以及 Chromium 中的键盘复制、Escape 关闭与焦点恢复、明暗主题和 390px 窄屏布局。浏览器界面检查使用隔离的 API fixtures，不代表真实沙箱或模型调用的端到端验收。

## 页面结构

标题区将全站统一的 `font-sans` 标题、状态徽章以及 Agent、Environment、Vault、耗时、费用和更新时间等轻量文本元信息（`24px` 紧凑行高、`12px` 字号、图标与间距对齐，不使用中点分隔，不使用连续描边 Badge）放在同一摘要行展示；标题优先截断以保持单行，必要时支持隐藏滚动条的横向滚动。操作菜单位于第一行实用工具栏右侧。摘要下方依次是转录搜索、线程时间轴和 Viewer；主栏固定展示转录，不提供事件类型筛选或 Debug 视图切换。

Session 画布占满 `SidebarInset` 的全部剩余宽度，不设置页面级 `max-width`，Shell 也不再额外占用横向 padding，避免超宽屏出现与 Viewer 无关的对称空白。Breadcrumb、标题摘要和筛选工具条共用由 Session 画布容器宽度驱动的响应式内部内容轨：窄屏 `16px`、中等宽度 `24px`、桌面 `32px`；Claude 的 Minimap 例外地固定使用 `32px` 外层 gutter。Viewer 与它们共享同一画布边界但不额外添加左右边框。Transcript 正文、Action Card 和 Composer 继续由各自的 `720px` 内容轨限制阅读宽度；Inspector 继续使用独立宽度规则。顶部 Header 分成两层：Breadcrumb 与 Actions 共用第一条 utility row（容器小于 `768px` 时 Actions 才移至 Breadcrumb 下方）；第二层为单行标题、状态与摘要元信息行。`1280px` 后显示 Created/Tokens，`1536px` 后继续显示 Environment/Resources/Vaults 等完整摘要项。标题与状态以及元信息芯片保持同一行排列；空间受限时标题优先截断且不折行。操作按钮保持独立，不得覆盖标题或元信息。

转录工具条保持单行，桌面高度约 `44px`。左侧只保留 Search，搜索框由 Viewer 容器宽度响应：容器小于 `640px` 时为 `176px`，达到 `640px` 后固定为 `224px`；右侧 Copy/Inspector 操作固定可见，单一搜索控件不创建横向滚动轨道。`Copy all` 始终复制当前 Lane 的完整转录，不受搜索结果过滤影响。原始事件浏览统一放在 Inspector 的 Events 页签；主 Transcript 不展示 `All events`、事件类型或 Debug 控件。Inspector Events 无条件挂载共享 Base UI Combobox 触发器：初始显示 `All events` 且 popup 关闭，点击后提供搜索、`Transcript events` 和 wire event types 多选；没有 wire event type 时也不禁用入口。Minimap 内部使用 Claude 的 `8px` 顶部、约 `28px` 主/活动 Lane、`20px` 非活动 Lane、`6px` Lane 间距和 `4px` 底部节奏；多 Lane 布局始终预留一个展开子 Lane 的高度，切换活动 Lane 只能改变内部行高分配，不得改变 viewport 高度或向下挤压 Viewer。viewport 用 `-3px` inline margin 配合 `3px` padding 保护 tick outline，并在多 Lane 纵向滚动时使用 `16px` 底部渐隐。初次加载事件时先显示同尺寸的 shadcn Skeleton，加载完成后原位替换 Minimap；没有可展示事件时不保留空白轨道。`1×` 时只允许纵向滚动并隐藏横向 overflow，轨道使用默认光标；放大后才启用双向滚动，并以 grab/grabbing 光标提示可按住鼠标水平平移。拖动只改变 Minimap viewport 的 `scrollLeft`，不触发事件 seek；位移小于 `4px` 的 pointer 手势仍按点击事件处理。触控板/滚轮横向滚动与鼠标拖动必须共存，两种状态都隐藏原生 scrollbar。Minimap 支持 `1×–4×`、每步 `0.25×` 的缩放；内容足够高时可在 `100px` 最小高度与 `min(内容高度, 60vh)` 最大高度之间纵向调整，默认不超过 `280px`，键盘 ArrowUp/ArrowDown 每次调整 `16px`。所有 Lane 共用同一条时间映射，同一时间发生的跨 Lane 事件必须横向对齐；该几何映射不得改变后端事件数组或转录展示顺序。短事件绘制宽度至少为 `3px`。多 Lane 左侧使用可淡出的 sticky Lane 名称；sent/received 可以可靠配对时使用两端事件位置绘制贝塞尔连接线，尚未收到对应事件时只在已知目标 Lane 上绘制临时连接，目标 Lane 缺失时不猜测。连续至少 `30s` 的 idle 区间使用约 `11px` 固定宽度参与共享时间映射，并以 Lane 背景 window 表达，不再渲染斜纹 idle tick；长时间空闲不得挤压下一轮 turn 的可见宽度。时间线支持 Left/`k`、Right/`j`、Home、End 定位。Minimap hover 详情通过 `document.body` portal 使用 fixed 定位，避免被 viewport 的纵向 overflow 裁剪。进行中的 model bracket 从 `span.model_request_start` 起标记为 open tick，并按当前时间每 `250ms` 增长；时间轴至少保留 `10s` 的可视时间域。open tick 使用约 `2s` 周期的轻量透明度脉冲，并在 `prefers-reduced-motion: reduce` 下禁用。收到 `span.model_request_end` 后使用精确 inference duration，若结束 span 尚未进入 SSE 缓存，则先用紧邻的 idle/status 边界冻结临时时长，历史事件补齐后不得产生宽度跳变。

Viewer 包含两个区域：

1. **转录区**：按 speaker turn 和 model iteration 展示 User/Agent 消息、Thinking 摘要、紧凑工具调用行、线程 lane、minimap、消息输入框和待处理 Action Card。
2. **Session Inspector**：默认打开，提供 `Session / Events / Tools / Resources / Threads / Traces` 六个页签以及关闭按钮。Inspector 关闭后，转录区占满可用宽度，并在工具栏显示重新打开入口。

全局控制台侧边栏不属于 Viewer。进入 Session 时必须保持用户原有展开状态，不得因路由切换自动收起、展开或改成临时抽屉。

## 转录与对齐

- 每个实时会话详情页保留一条主 SSE。查看子线程时，只为当前选中的子线程增加一条 SSE，包括 idle 子线程。切换时先关闭旧子流，返回主线程后只保留主流。已终止或已归档的线程只读历史。连接数与子智能体数量无关，避免长连接占满浏览器的同源连接，阻塞下载和暂停请求。
- 未选中的可见子线程通过历史接口更新，最多同时读取两个线程。首次加载完整历史，后续从上次最后一页的起始游标重读，按事件 ID 更新并继续翻页。运行时每 5 秒刷新。进入 idle 时同步一次，15 秒后复查，之后每 60 秒刷新。归档或终止后只做最后同步。切换线程保留已完成的历史，供时间线、事件列表和审批共用。
- 主流和选中的子流先建立 SSE 订阅，再从第一页扫完事件历史。扫描期间继续接收实时帧。SSE 正常结束、报错、建连超时或流空闲超时后清理未完成预览，退避重连并重新扫全量历史。流已结束时取消尚未完成的本次历史请求，下一次订阅重新扫描；中断的扫描不能留下可用于跳页的游标或“历史已完整”标记。手动刷新实时 Session 也重新订阅并扫描历史。永久停流的子 Thread 结束加载状态。历史与 SSE 按 JSON 事件 ID 合并，重复事件只展示一次；持久事件与对应的 `event_start`、`event_delta` 帧都展示同一个 `id:`，但 `id:` 不用作 `Last-Event-ID` 回放游标。Thinking 与文本是两组独立的事件 ID。
- 同 ID 的最终 `agent.message` / `agent.thinking` 通过 SSE 或历史同步到达时，结束对应的实时流式预览（清理未完成流式占位与 in-flight 预览状态），但继续在当前标签页保留有上限的增量帧记录供 Inspector Events 的 `Deltas` 调试视图查看（超限时保留首帧、有界中间帧与终帧并记录省略数）；`agent.message` 由最终正文接管展示，`agent.thinking` 只保留状态摘要。已完成的事件不再接受迟到的预览开始。`span.model_request_end.event_ids` 仅清理所列 ID 的未完成预览及其临时帧。不同 ID 的 Worker echo 属于 #393，前端不猜测它与预览的对应关系。
- Transcript 内容列、待处理 Action Card 和消息输入框共享最大 `720px` 的居中内容轨道。
- 三者在窄容器中使用相同的 `16px` 水平留白；滚动条采用覆盖式自动隐藏样式，不允许通过 Composer 或 Action Card 的伪滚动容器预留 gutter。左右边界必须逐像素一致。
- 转录先按未过滤的事件流建立 speaker turn，再按 model request bracket 建立 iteration，最后应用搜索；搜索不得把原本由 User、idle、outcome、status 或 speaker 变化分开的 turn 重新合并。
- 前端缓存、Transcript、Inspector Events 和 minimap 以历史 `data[]` 顺序为准；扫描期间实时帧即时展示，后续历史分页到达时按历史顺序对账，仍未出现在历史中的实时事件留在末尾。不得按时间、speaker 或事件类型再次排序。同 ID 更新在原位置替换，不同 ID 的消息即使内容相同也各自保留；流式预览被正式消息替换时也必须保留预览原位置，即使 `status_idle` 先到也不能先删除预览再把正式消息追加到 turn 之后。Idle 去重和 Tool Batch 折叠只删除或压缩事件，并将聚合项放在第一条被折叠事件的位置，不能移动其他事件。`status_idle` 到达后保留短暂 grace period，再强制同步历史并清理仍未完成的流式预览；Idle 可以结束 UI 的生成状态，但不能提前销毁等待后续 Agent/message end 事件补齐的 model bracket。
- 对话使用仓库共享的 shadcn `Message` / `Bubble` 结构：User turn 是 OMA 明确保留的右对齐风格，桌面最大占内容轨 `80%`，窄屏放宽到 `92%`；Agent turn 按 Claude 逻辑占满 720px 内容轨，不再额外收窄到 `90%/94%`。
- User 使用 `session-speaker-user/10` 角色色背景和 `0.5px session-border` 的轻量 panel bubble，圆角 `10px`、水平内边距 `11px`、垂直内边距 `6px`；Bubble 高度由正文自然决定，不设置会在单行正文下方制造额外空白的固定最小高度。Agent 名称和时间在连续 turn 中只展示一次；每个 Agent iteration 使用 `10px` 圆角、`0.5px` 语义边框、`10px 4px` 内边距和 `5px` 间距，Agent text、Thinking 和 Tool Call 在 panel 内保持 `6px 2px` 行内节奏。idle、outcome 和 status 等系统边界保持全宽，不伪装成对话气泡。
- Agent 标签使用 `session-speaker-agent` 主题变量，User 标签使用 `session-speaker-user`；两个变量必须同时定义浅色和深色值，不使用 chart token 或硬编码颜色冒充领域语义。
- Agent 消息在流式增量到达时和完成后共用 `react-markdown` 与 `remark-gfm` 渲染 CommonMark/GFM；每次增量更新当前 Markdown，结束时由最终事件内容接管，不从纯文本切换渲染方式。支持标题、有序/无序/嵌套列表、引用、任务列表、删除线、表格、代码、链接和 Markdown 图片。原始 HTML 不解析；URL 只允许 HTTP(S)、邮件、页内锚点与站内根路径；代码块复用现有 Highlight.js 渲染。单条正文按生产 JS 的 UTF-16 `length/slice` 语义最多渲染前 `50,000` 个字符，超限时显示原始总字符数；普通 Markdown 与 fenced code 在流式和完成态均使用同一上限。
- Agent 正文与 Thinking 摘要都复用 shadcn `Bubble/BubbleContent`；iteration 内使用无额外卡片层级的 `ghost` variant，正文保持 Markdown 语义，Thinking 使用紧凑的 ghost Button。Thinking 保留单行斜体摘要 `Thought for {duration}` 或 `Thinking…`。新 thinking 块在开始时发布无正文状态，不传 thinking 内容 delta，结束由原 model request bracket 收敛；相同 ID 的 Worker 预览、回传与重试保持同一条记录。改动前存储的带正文 thinking 在读取时由后端隐藏正文，前端仍保留折叠和 Markdown 展示能力，正文在明暗主题下均使用灰色 muted-foreground，包括 Markdown 子元素。无正文或 redacted thinking 仅显示摘要，不展示签名或加密数据。
- Agent turn 挂载时只要仍是 open 状态，就播放一次 `180ms ease-out` 入场；首次加载和切换 Lane 后重新挂载的 open turn 也会播放，已经闭合的 turn 直接显示最终状态。`prefers-reduced-motion: reduce` 下不播放位移或缩放。
- 工具调用保持 `24–28px` 的单行结构，展示工具名、截断输入摘要、执行状态和耗时；点击后在 Inspector 的 Events 页签查看原始事件。
- Transcript 耗时统一优先使用对应语义的明确上报值（包括 `0`），仅在缺失时使用时间差计算。Thinking 优先使用事件上报耗时，缺失时使用请求开始至 Thinking 事件的时间差，与 `Thought for {duration}` 摘要共用取值；Agent 正文优先使用上报的模型请求耗时，其次使用事件上报耗时，均缺失时使用模型请求总时间差。没有模型请求记录的独立 Agent 消息仍在标题行展示已知耗时。事件执行耗时在解析时拒绝负数及非有限值，保留有效的零值。工具优先使用有效的结果事件上报耗时，其次使用有效的调用事件上报耗时，均缺失或无效时根据确认（若有）或调用事件至结果事件的 `processed_at` 时间差计算，不含确认前的等待时间。Inspector 工具调用表格与详情也区分明确的零值和未知值。并行工具分组展示已知执行耗时的最大值。缺失耗时保留为未知并隐藏标签，明确上报的 `0` 仍显示为零；进行中的模型内容不显示伪造的零耗时。耗时悬浮提示与可见数字使用同一数值。
- Markdown 的交互链接不能嵌套在事件选择按钮中；正文链接保持自身语义，事件选择使用独立可访问控件。
- 原始事件审计统一位于 Inspector Events，固定使用 `Event / Preview / Time` 三列，并对事件 namespace 做轻量着色。前端按线程作用域处理流式生命周期；已收到最终消息或 `span.model_request_end.event_ids` 包含该 ID 时，忽略迟到的 `event_start`，后续无占位的 delta 也不再创建消息，避免失败请求在结束后重新显示执行中；其他线程和新请求的预览仍正常接收。前端由 `event_start` 生成的未完成流式占位（`is_streaming: true` 且无 `processed_at`）只参与 Transcript 实时渲染，不列为独立审计事件；正式消息到达后按服务端事件展示，避免占位与正式消息同时出现为两条 `agent.message`。实际未处理的输入事件仍显示本地化的 Queued 状态。缺少有效 `processed_at` 时相对时间显示 `now`，绝对时间留空；不得用事件数组下标冒充毫秒时间戳，否则会被格式化为 1970 纪元时间。

## 滚动与高度

- Session Detail 是 Console Shell 内的 viewport workspace。`SidebarInset`、内容 wrapper、Session Detail、Viewer 和分栏均使用连续的 `flex/min-h-0/overflow-hidden` 高度链，不依赖 `xl:` 才生效的 `calc(100vh - ...)`。
- 常规双栏状态只有两个主要纵向 scrollport：Transcript 的 shadcn MessageScroller viewport，以及当前 Inspector panel 的 Base UI ScrollArea viewport。
- Composer、Action Card、Viewer、ResizablePanel 和 Inspector 外壳不得声明纵向滚动；textarea 只有超过 `160px` 后才局部滚动。
- Transcript 内容本身不追加底部 spacer；底部呼吸区只由 MessageScroller 内容列统一提供，避免短回复与 Composer 之间重复叠加空白。
- Events 页签可将列表和详情划分为两个独立 scrollport，但详情内部的 `pre/code` 不得再创建第三层纵向滚动。
- Inspector tabs、lane tabs 和 minimap 的横向滚动条默认隐藏；活动 Inspector 标签必须自动滚入可见范围，不使用 scroll-timeline 或自定义属性维护渐隐动画。

## Inspector

Inspector 的默认宽度为 `480px`，最小宽度为 `360px`，最大不超过容器宽度的 `70%`。容器达到 `1056px` 时使用可拖拽双栏，拖动宽度保留在当前 Viewer 实例中；小于阈值时 Inspector 覆盖 Viewer 内容，关闭后恢复原转录滚动位置。所有 Inspector 页签必须约束自身最小宽度和横向溢出，长事件预览不能反向撑宽控制台主区。

Inspector 采用紧凑悬浮圆角卡片形态：承载槽上、右、下仅保留 `6px` 同心微留白以尽量占满界面（左侧与拖拽槽紧贴，窄屏覆盖保留四周 `6px` 留白）；双栏分界不渲染通高割裂线或带框按钮，仅在卡片左侧保留极简的 `3px × 24px` 微型圆角短条作为拖拽把手，悬停与拖拽时轻微延展至 `4px × 36px` / `44px` 并适度提亮，兼具小巧视觉占用与明确拖拽反馈。卡片自身使用 `rounded-xl`、细边框、轻量 `var(--shadow-raised)` 阴影和 `200ms` 弹性弹出动效（`prefers-reduced-motion: reduce` 下关闭）。Inspector 头部外框使用 `36px` 高度（`px-1.5`），tab 控件保留 `32px` 高度；内容摘要使用紧凑 `5.5rem` 标签列宽以释放完整 ID 展示空间。外壳始终使用 panel surface 和 `overflow-hidden`；普通页签各自只使用一个 Base UI ScrollArea。Tab list 可以在极窄宽度下横向移动，隐藏原生 scrollbar，并将活动 tab 自动滚入视图。每个 tab 使用带 `inspector` query 的真实链接：普通点击只切换 Base UI tab，modifier click 保留浏览器新窗口/新标签行为，刷新后恢复合法页签。关闭 Inspector 时，若焦点原本位于 Inspector 内，则转移到重新打开入口；从该入口打开后焦点转移到关闭按钮。Inspector header 只保留页签和关闭按钮，不提供额外的 Full height/More 状态。

检查器的受控字体、语义颜色、结构边界与键盘焦点遵循[前端设计规范](../design-system.md)，保留原有圆角与必要动效。工具统计与图表提示按当前语言显示，不使用中点分隔；耗时指标使用“工具总耗时 / 执行耗时 / 等待确认”表达时长。结果环与图例使用相同的成功、警告、失败令牌。状态标签提升至可读尺寸，运行/停止中的图标保留旋转，并在减少动态效果时静止。

事件筛选菜单使用 Combobox 的函数子项渲染已过滤集合，由 Base UI 管理搜索、选中标记、键盘、清除与关闭。搜索匹配 wire type 与本地化的“转录事件”名称；输入搜索仅缩小菜单选项，选择后才按已有交集语义筛选事件。多选后保留菜单，清除选择恢复原事件列表；无匹配时仅显示无结果状态。不得在传入 `items` 后继续手动映射未过滤的完整列表。

工具列表有记录时保留可读列宽，由共享 Table 内部横向滚动；空表格不强制数据列最小宽度。调用状态列为完整标签保留空间，线程状态列可容纳中文重新调度状态。成本与上下文 SVG 根据实际容器宽度更新绘图区，刻度文字不再通过固定桌面 viewBox 缩小；窄区域减少中间时间刻度。图表网格使用规范细线，数据线及选中事件联动保持原有语义。

六个页签的职责如下：

1. **Session**：ID、状态、创建/更新时间、Agent、Environment、Vault、Deployment 和 Cost。关联实体名称可导航到 OMA 对应详情页；metadata 请求失败时继续用原始 ID 提供同一链接，不能降级成不可点击文本或数量。
2. **Events**：按后端返回顺序排列原始事件，直接使用 `Event / Preview / Time` 粘性表头、`192px` 事件列和 `24px` 紧凑行。FilterCombobox 的 `Transcript events` 与 wire type 使用交集语义；筛选只隐藏行，不重新排序，也不清除仍存在但暂时不可见的已选 detail。Time 列只展示时间，不影响顺序；持久事件的 `processed_at` 非空；尚未完成的实时预览可以没有处理时间，不回退到 `created_at`。选择事件后使用 Claude 的纵向 list/detail split：列表至少保留 `120px`，详情默认 `360px` 并可拖动；为满足 OMA 已确认的交互要求，详情在首次出现或切换事件时播放 `180ms ease-out` 的 `translateY(8px) + opacity` 上浮动画，并以顶部 hairline 和轻量向上阴影表达层级；它仍是 Inspector 内的普通分栏，不改成 drawer 或脱离滚动模型的 overlay。`prefers-reduced-motion` 下禁用动画。Agent message/thinking 详情默认展示 Raw JSON；当前浏览器标签页实时捕获到增量帧时可切换 Deltas 紧凑表格，历史事件不伪造增量，也不维护字符缺失/重复比对算法。详情由唯一的 viewport 统一滚动。
3. **Tools**：展示 Name、Permission、Calls、Failed、p50，并提供工具搜索和 `All threads / Current agent / Current thread` Scope；`Current agent` 只按 Lane 的既有 `group` 归属筛选，不按名称猜测。配置工具按 Built-in、Custom 和 MCP Server 分组，未出现在当前 Agent 配置中的实际调用单列为 `Called, not configured`；只有主 Agent 配置可用时才展示其 `Configured on`。默认 detail 是带 `64×64` CSS conic-gradient 结果环的 Overview；Failed 非零时同时展示失败率，Failed/Denied 为零时使用国际化 `none`，Completed 始终保留数字。选择工具后展示调用表，调用行与转录的选择和悬浮状态联动，清除选择后回到 Overview。调用表仅在存在审批时展示 Waited，仅在当前 Scope 跨多个线程时展示 Thread。p50 仅统计已完成或失败的调用，优先使用有效的执行耗时（包括明确的 `0`），缺失或无效时才使用确认（若有）或调用至结果事件的时间差，与调用表保持一致。Total time in tools、Execution time 和 Waiting for approval 对同一线程内重叠的调用区间做并集合并，不重复累计同一 Tool Batch 中的并行墙钟时间；不同线程分别累计。
4. **Resources**：提供常驻资源筛选，按 Path/Size 展示 Session 挂载资源（File 用挂载路径与文件元数据；Memory Store 用快照 `name`/`memory_store_id`，Size 为 `—`）。可通过 `+ Resource → File` 挂载已有文件；Memory Store 在创建 Session/Deployment 表单中挂载，Inspector 只读展示。当前产品不展示 GitHub Repository 入口。
5. **Threads**：展示有真实数据来源的 Thread、Status、Context；在后端提供线程级费用前不展示 Cost 占位列。detail 始终绑定 active thread，不提供本地关闭态。detail 显示 Agent、Model、Effort 和 `140px`、step-after area 的 Context usage 图；图上 model-request point hover 与 Transcript/Events 使用同一个 event ID 联动。单时间点只显示一个 X 轴标签，短会话显示秒，避免重复时间标签叠加。
6. **Trajectory**：一个 OMA Session 只有一条轨迹，跟随会话页当前泳道 `activeLane`：主线程泳道（lane 0）显示该 Session 的 code session，子 agent 泳道显示对应线程（历史 `sthr_*` 或 DSH 标准 UUID），切换泳道、线程 tab 跳转或 minimap 选择时同步切换；不再出现轨迹列表、返回按钮或 `cse_*`。从 OpenObserve 查询 DSH 原生 Session v4 事件，直接使用 Harness 的 ConversationNodeAssembler 和 TrajectoryView 渲染。主线程存在多个 code session 时以“运行”选择器按时间切换，默认最新一段；首次返回的分段会被固定，后续轮询不会因新分段出现而跳段。详情按 seq 增量刷新，只追加服务端已通过连续性和冲突校验的事件；连续三次请求失败后暂停自动查询，保留已加载内容并允许手动重试。缺少工作区时展示占位，查询错误使用不含存储产品名的提示。实现边界和验收见 [DSH 可观测性](../../be/ccrv2/dsh-observability.md)。

事件详情标题栏按“事件类型与标题”和“ID、相对时间与关闭操作”两组组织，空间不足时自然换行；为标题保留可读宽度，常见事件类型不做多余截断，长类型通过原有提示提供全值。复制按钮的可访问名称包含完整事件ID并按当前语言显示，视觉摘要不改变复制值。标题栏、消息时间及状态标签遵循规范最小字号，中点分隔改由间距组织。Raw/Deltas 在中文显示为“原始数据 / 增量帧”，缺少当前标签页实时帧时继续禁用增量视图，并以本地化提示说明；不从历史伪造帧。event_start 的预览只展示内部原始事件类型，不重复起始前缀。

工具输入、结果、错误和批量调用详情保留既有圆角、原始内容及Highlight.js渲染，长代码行自然换行；结果ID和小节标题允许按宽度换行，不撑宽页面。主详情ScrollArea继续拥有滚动，内部代码不增加第三层滚动。思考区保留展开/收起和箭头旋转；时间线保留现有宽度/透明度过渡与open请求反馈，仅在减少动态效果时简化。迷你时间线的焦点、选中轮廓与结构分隔采用规范细线，提示内按类型、耗时和相对时间分组。线程标签条由用户主动滚动时仍平滑移动，减少动态效果时立即定位。

Events、Tools、Threads 共用 list 最小 `120px`、detail 默认 `360px` 的纵向 split。拖拽条使用 `7px` 命中带和居中的 `0.5px` hairline，并在 hover、键盘焦点和拖动时显示语义强调色。用户调整后的 detail 高度按页签在当前 Session Viewer 生命周期内分别记忆；不写入浏览器存储，也不跨 Session 恢复。三者关闭语义不同：Events 清除 event 选择；Tools 清除 tool 选择并回到 Overview；Threads 始终绑定 active thread。只有由消息/事件选择触发的 Events detail 播放上述轻量上浮动画；分栏尺寸、滚动所有权和关闭语义保持不变。

## 数据来源

| 区域          | 数据来源                                            | 说明                                                                                                         |
| ------------- | --------------------------------------------------- | ------------------------------------------------------------------------------------------------------------ |
| 标题摘要      | Session retrieve + events                           | 状态、引用、用量、时间与实时状态                                                                             |
| 转录与 Events | Session/Thread events + SSE                         | 保留现有缓存、补帧、lane 和实时状态机                                                                        |
| Session       | Session retrieve + Agent/Environment/Vault retrieve | 只读取关联实体名称和固定版本信息                                                                             |
| Tools         | 原始事件 + Agent retrieve                           | 聚合配置工具、权限、调用、失败和耗时                                                                         |
| Resources     | Session retrieve + File metadata                    | 挂载关系来自 Session；File 名称/大小/下载权限按 `file_id` 获取；Memory Store 用快照 `name`/`memory_store_id` |
| Threads       | Session threads + thread events + Agent retrieve    | 聚合线程状态、模型用量和 context 阶梯点                                                                      |

主会话的转录末尾显示「输出文件」卡片，文件名、类型和大小来自 Files API；可预览类型点击卡片主体打开预览、右侧图标下载，其余类型整个卡片可点击下载，显示下载状态，并通过共享下载 hook 处理错误。输出区使用圆角容器、柔和底色、淡色轮廓和内边距与消息正文区分，内部下载卡片使用背景色形成层次，适配明暗主题。卡片位于消息滚动容器内，位于输入框上方；关闭 Inspector 后仍可见，窄屏自动变为单列。没有可下载输出时不渲染空占位。输出属于整个 Session，子线程和消息搜索视图不展示该汇总，避免把 Session 文件误认为某个子线程的产物或搜索命中。

输出文件预览完全在前端完成，不新增后端接口：打开预览时复用 Files download 取回 Blob，在右侧 Sheet 中渲染，头部保留下载按钮。渲染方式只按文件扩展名决定，不使用沙箱上报的 `mime_type`；超过上限或不支持的类型（含 PPTX、XLS）保持直接下载。预览状态由 `SessionOutputFiles` 的上下文持有，整个 Session 同时只有一个预览，列表刷新不会关闭已打开的预览；消息正文中指向可预览输出文件的链接同样打开预览，其余文件链接保持下载。预览面板不使用遮罩，对话保持可读，默认宽度沿用共享 Sheet（约为视口的 46%），头部提供放大/还原切换、下载，以及文本类内容的复制；卡片图标按类型区分，可预览卡片悬停或聚焦时显示预览图标。关闭预览会取消尚未完成的内容请求。

| 类型       | 扩展名                                                  | 渲染                                                                           | 上限                 |
| ---------- | ------------------------------------------------------- | ------------------------------------------------------------------------------ | -------------------- |
| 代码与文本 | `py`、`js`、`ts`、`json`、`yaml`、`sh`、`txt`、`log` 等 | 复用转录的 `SyntaxCodeBlock`                                                   | 1 MB                 |
| Markdown   | `md`、`markdown`                                        | 复用 `MarkdownTranscriptContent`                                               | 1 MB                 |
| 表格       | `csv`、`tsv`、`xlsx`                                    | 共享 `Table`；XLSX 多 sheet 用 `Tabs`；每张表最多 1000 行、50 列并提示总行列数 | CSV 1 MB、XLSX 10 MB |
| Word       | `docx`                                                  | `mammoth` 转 HTML 后以对象 URL 载入 `sandbox=""` 的 iframe                     | 10 MB                |
| HTML       | `html`、`htm`                                           | 以对象 URL 载入 `sandbox="allow-scripts"` 的 iframe                            | 5 MB                 |
| PDF        | `pdf`                                                   | Blob 类型强制为 `application/pdf` 后由 iframe 加载对象 URL                     | 20 MB                |
| 图片       | `png`、`jpg`、`jpeg`、`gif`、`webp`、`svg`              | `<img>` 加载对象 URL，Blob 类型按扩展名强制                                    | 20 MB                |

Agent 生成的 HTML 与 DOCX 转换结果属于不可信内容，只在不带 `allow-same-origin` 的沙箱 iframe 中渲染，文档为不透明源，无法读取控制台的 Cookie、存储或 DOM；iframe 与图片均设置 `referrerpolicy="no-referrer"`，且内容来自 `blob:` URL，预览文档读不到控制台页面地址，子资源请求也不携带它；`sessionKey` 为 `SameSite=Lax`，沙箱内发往控制台的请求不携带登录态。浏览器不在沙箱 iframe 中渲染 PDF，因此 PDF 依靠强制 Blob 类型保证只被当作 PDF 解析。`mammoth` 与 `read-excel-file` 通过动态 `import()` 按需加载。PDF 由浏览器内置查看器承载，没有 HTML sandbox，其中的链接、表单等交互取决于浏览器查看器自身的限制。图片无法解码时显示加载失败提示并保留下载入口。已知限制：焦点进入 HTML 预览的 iframe 后，按键不会传到控制台页面，Esc 无法关闭面板，需使用关闭按钮或点击遮罩；CSV 行列上限只裁剪展示结果，解析仍是全量；DOCX 与 XLSX 在主线程解压解析，只限制压缩后的文件大小，未限制解压后体积；HTML 以对象 URL 加载，相对路径的 CSS、脚本和图片无法解析，仅自包含或引用外部 CDN 的单文件 HTML 可正常显示。

输出列表直接调用 `GET /v1/files?scope_id={session_id}&beta=true`，同时携带 Files 与 `managed-agents-2026-04-01` beta 请求头，读取完整分页并只显示 `downloadable=true` 的文件；按 file ID 去重。Session `resources[]` 的输出摘要存在数量上限，因此卡片不依赖资源摘要是否包含某个输出文件。Files 列表和文件元数据缓存按 workspace/session 或 workspace/file ID/资源版本隔离；作用域切换取消旧请求，列表结果也会填充 Inspector 使用的元数据缓存。分页游标缺失或重复会终止读取并展示可重试错误。

运行中每 3 秒刷新输出列表；会话转入空闲后的 30 秒收尾窗口采用指数退避（`1.5s -> 4s -> 8s -> 15s`）而非持续高频轮询；已终止（`terminated`/`deleted`）或已归档会话停止后台轮询。状态改变（含 idle）、工具结果、资源变更和手动刷新时及时同步；页面不可见（`document.hidden`）时暂停轮询，切回前台后为活跃会话触发一次作用域内的补拉刷新。列表刷新失败时保留已加载的卡片，展示错误与重试入口；下载失败提示错误并恢复下载动作。

```mermaid
flowchart LR
  Events[Session 状态 / 工具结果] --> Refresh[刷新资源与输出列表]
  Refresh --> Files[Files API: scope_id = sessionId]
  Files --> Cache[作用域查询缓存]
  Cache --> Chat[主会话末尾文件卡片]
  Cache --> Metadata[Inspector 文件元数据缓存]
  Chat --> Download[共享文件下载 hook]
  Sidebar[Inspector 下载按钮] --> Download
  Download --> Content[Files SDK: file content]
```

进入 Resources 页签时重新请求 Session retrieve，以获取后端最新挂载关系；再次点击已激活的 Resources 页签也会刷新。资源缓存按 workspace/session 隔离，切换作用域后旧响应不得更新新页面。运行中的会话每 3 秒刷新资源，空闲收尾窗口沿用 `1.5s -> 4s -> 8s -> 15s` 退避，Resources 可见的非终止/非归档空闲会话每 10 秒刷新；已终止或已归档会话停止定时轮询，后台页签暂停所有轮询并在恢复可见时由 TanStack Query 补拉。状态切换（含运行结束）和工具结果事件立即触发刷新；当 `budget_reached` 停机事件到达而共享 Session 读取早于该事件发起时，预算同步会在其完成后再发起一次新鲜读取以应用最新消费与预算状态。资源查询只订阅 `resources[]`，资源深度相等时保留当前 Session 对象；`usage`、`updated_at` 等非资源字段变化不会通过资源轮询更新 Session 状态。文件元数据按 workspace/file ID/资源更新时间缓存，各文件独立更新，避免一个慢请求阻塞整个列表。打开 File 表单时按需读取 Files list，提交后调用 Session resources add，并再次刷新 Session。Memory Store 资源直接使用 Session 快照里的 `name` 和 `memory_store_id`，不额外请求 Memory Store retrieve。资源表格下载按钮以 Files metadata 的 `downloadable` 为准：未加载或不可下载时禁用。生成的输出文件通过 SDK 的 Files download（`GET /v1/files/{file_id}/content?beta=true`）下载，并保留文件名、workspace/org 范围和 cookie 鉴权；失败展示错误，不生成空文件。Files 页面复用相同下载 helper。

## 输入框内的上下文圆环与模型名

主对话在输入框内、附件按钮左侧放一个圆环。悬停 350 ms、点击或键盘激活时，Popover 在整个输入框上方展示预计下一次请求的上下文用量。Escape 或点击外部关闭。圆环使用非提交按钮，打开明细时保留草稿。

输入框正下方居中显示只读模型名。优先读主线程最近一次模型请求开始或结束事件中的模型，尚无请求记录时使用会话 Agent 快照中的模型。兼容字符串和含 `id` 的对象，缺失时不占位。子线程隐藏主线程圆环和模型名。

上下文圆环与侧栏累计用量使用不同的数据来源。会话成本的计算规则见[会话成本](../../be/session-cost.md)。

- 圆环读取 [Brain 原生计量快照](../../be/brain-runtime.md)，按组织、工作区、会话和状态隔离查询。进入主线程或状态变化时刷新，运行期间仅在前台（`!document.hidden`）每 5 秒刷新；后台页签暂停轮询并在恢复可见时按当前会话作用域触发一次补拉；空闲/已终止会话不持续轮询。同一会话刷新时保留圆环和已打开的浮层，切换组织、工作区或会话时不复用上一份快照。缺少快照或读取失败时隐藏圆环，仍可显示模型名。前端不扫描历史内容来估算分项，也不查询供应商或模型能力目录。
- 浮层展示占用率、预计已用量和窗口容量。占用率上限为 100%，非零且不足 1% 时显示 `<1%`，超过 99% 且未满时显示 `>99%`。
- 已用部分按系统提示词、工具定义、对话消息的相对大小分段，浅色底表示空余。总量和分项分别用 `~` 标记估算。两者口径不同，分项保留原值，不按总量折算或补差。
- 右侧「会话」的「用量」比较最近的 `session.usage` 事件和 Session 详情，选取累计 Token 较大的整份快照，相同时优先使用事件。避免上轮空闲事件覆盖本轮刷新后的累计用量，不叠加历史快照。累计 Token 包含全部输入和输出。公开快照沿用 `cache_creation` 时长分项。侧栏只在已加载请求的输入、输出和缓存读取三项累计数都与快照一致时，用请求写入量补齐未按时长分类的写入。每次请求取 `model_usage.cache_creation_input_tokens`，缺失时取两个时长分项之和。兼容已有显式总量的快照，直接采用其总量。缓存命中率为缓存读取除以全部输入，无输入时省略。没有费用曲线时也能查看累计用量。

验收覆盖主线程与子线程切换、缺少或无法刷新快照、原生分项与总量不相等、状态刷新、缓存写入去重、中英文、浅色和深色主题及 320 px 窄屏。检查打开弹层不会发送消息或丢失草稿。

## 对话与审批行为

- `Enter` 发送，`Shift+Enter` 换行；输入法合成中和键盘长按不得触发发送。
- Composer 使用 shadcn InputGroup 和语义化 form：空状态高 `56px`、圆角 `22px`、单行起步并按内容增长至 `160px`；Send 是 submit，Stop 是普通 button。输入框使用柔和的语义底色区分区域，移除常驻描边和聚焦投影，仅在聚焦时显示低对比度的 `1px` 焦点环。附件标签使用无描边的浅底色和 `8px` 圆角，文件图标与移除按钮弱化为次级文字色；浅色、深色和窄屏保持同样的轻量层级。
- 通过附件按钮选择多个本地文件，可移除待发送附件，也允许仅附件发送。发送时依次上传到 Files API，受支持图片以 image/file_id 内容块发送；普通文件再调用 Session resources add 挂载到 `/attachments/{随机 ID}/{文件名}`；每个文件路径独立，同名文件不会相互覆盖。上传名与挂载名统一替换控制字符（Unicode Cc）、路径分隔符和上传接口禁止的文件名字符，空名及点路径使用 `file`；保留原始附件标签、文件内容、类型和修改时间。未挂载附件重试时重新计算合法挂载路径，也可修复已有上传 metadata 的非法路径，继续复用 file ID。普通文件的消息文本附带 `/mnt/session/uploads/attachments/{随机 ID}/{文件名}`，让 Agent 通过工具读取文件；图片作为独立内容块直接进入视觉请求。挂载成功后刷新资源及 Files 选择缓存。上传、挂载或发送失败时保留文本与附件；重试复用已成功上传的 file ID 和已完成的挂载，避免重复操作。切换 workspace/session 后清空当前输入状态。
- 无文本且无附件、发送中、已归档、已终止或已删除的 Session 不能发送；只有 idle 或初始 queued Session 可提交新消息。运行期间保留输入框草稿，但 Send 和 Enter 不发请求；草稿只在当前页面内存中，刷新后丢失。本次不增加客户端待发队列或自动重发。
- running、queued 或 rescheduled Session 显示停止按钮，并通过既有 `user.interrupt` 合同停止。
- `user.interrupt` 是控制事件，在用户消息命名空间分类之前归为状态，不生成 User 气泡或原始 JSON 正文。对话中的中断提示在请求未处理或本轮尚未回到 idle 时显示「正在停止」，已处理且观察到同一执行范围的 idle 后显示中性的方形图标、「已停止」与「已由用户停止」。停止请求成功仅表示已提交中断，Composer 保持停止按钮禁用，直到服务端确认 Session 不再运行；请求失败恢复重试，草稿不清空。
- 模型请求取消与执行失败分开：以 `model_request_start_id` 关联请求，用同一轮、同一线程中已处理的 `user.interrupt` 确认 `cancelled`，转录展示「已中断」，不显示红色错误标记。全局中断覆盖当前各线程，指定线程中断只影响该线程。完整 Session 事件来自主线程和子线程缓存的分段合并；按事件时间排序并计算中断请求集合后，将同一只读集合传给各 lane，不能在 lane 局部数组中重新判定全局停止，也不向子 lane 复制全局停止展示行；未处理的停止请求、没有匹配请求、仅有 `end_turn`、其他线程或下一轮的中断不能消除错误。真实 `session.error` 和非取消的模型失败继续展示；模型失败不再标为「模型请求完成」。展示状态独立于原始事件，Debug/复制 JSON 保留 `is_error` 与 `error` 字段。
- 工具结果严格识别 Claude 的两种明确中断文案与 `is_error=true`，展示中性的「已中断」而非失败。普通错误仍为失败；权限拒绝为「已拒绝」，审批尚未处理时继续等待，普通工具显示「等待审批」，自定义工具显示「等待结果」。普通自定义工具的等待卡片仅提示等待结果，不提供错误的审批按钮；AskUserQuestion 继续使用问卷。转录、工具详情、Inspector 表格复用状态 Badge；Inspector 将中断计入独立结果类别，不计入失败或进行中，并保留其执行耗时。
- 普通消息 `processed_at` 为空时显示「排队中」，保留消息正文。`requires_action` 通过工具行与 Action Card 表达待处理操作，`budget_reached` 显示「已达到预算」及对应状态行，不伪装成执行错误；这两种 idle 状态禁止发送普通消息并保留草稿，恢复 running 后清除旧的 idle 原因。重排队、运行、完成与终止均使用独立中英文状态。正常 `end_turn` 仍作为 idle 边界，不额外制造停止事件。
- 2026-10-14 提供的 `session.har` 包含 Claude 控制台脚本：`1eg5tx4iwbzta.js` 将 interrupt 操作映射为 `{type:"user.interrupt"}`，`0uh2z7eexsgkn.js` 的 `getEventContent` 对该类型返回 null，并通过 `isInterruptedResult` 识别两种明确的工具中断结果。这份 HAR 没有实际停止请求或本地 Session 的错误事件，不能据此确认截图中执行失败的后端原因；原 HAR 与解出的脚本不纳入仓库。
- Claude 官方 [事件与流式处理](https://platform.claude.com/docs/en/managed-agents/events-and-streaming) 明确区分中断排队、已处理与回到 idle，且 `end_turn` 同时表示自然结束与中断；[线程文档](https://platform.claude.com/docs/en/managed-agents/session-threads) 描述工具中断结果与线程作用域。HAR 的文案目录分别包含 Stopped、Failed、Denied、Needs approval；没有停止后的详情页，不能据此声称此处文案、图标或位置与 Claude 界面逐项一致。本实现复用可核实的状态语义和项目自身的 shadcn 组件。

```mermaid
stateDiagram-v2
  [*] --> Running
  Running --> Stopping: 提交 user.interrupt
  Stopping --> Stopped: interrupt 已处理且本轮回到 idle
  Stopped --> Idle: 等待下一条消息
  Running --> AwaitingAction: requires_action
  Running --> BudgetPaused: budget_reached
  AwaitingAction --> Running: 工具审批或结果已处理
  BudgetPaused --> Running: 服务端确认预算恢复
  Idle --> Running: 新一轮消息
```

- 已处理的 `user.interrupt` 关闭当前执行指示；随后落盘的部分消息仍通过显式 `model_request_start_id` 关联原请求。对已确认中断的请求，思考和部分正文使用同一模型请求分组。模型结束先于部分正文到达时，在本次只读构建内保留已结束请求的关联和结束元数据；迟到正文凭显式请求引用回到原分组，并保持已结束状态及用量、耗时，不重新开启执行指示。对话把停止提示放在该执行范围的收尾内容之后、下一条已处理用户消息／新请求／running／rescheduled 之前；idle 先于模型结束到达时也允许收尾事件归位。当前 lane 已有停止提示时，匹配的模型取消行不再重复展示；子 lane 没有全局停止展示行时继续保留其中的模型中断状态。原始事件数组、Debug、Inspector 与时间线的时间戳及顺序不变；真实错误继续保留。工具行和单条／批量详情的同一生命周期只显示一个状态标识。
- 验收使用 `sessionExecutionState.test.ts`、Session Transcript/Composer/Inspector 及详情页测试覆盖跨轮、跨线程、pending 中断；详情页测试通过分开的 Session/Thread 历史接口加载事件并切换实际 lane，验证全局／指定线程停止、pending 停止、非取消错误和停止后的新请求，避免仅使用扁平数组的误绿。另覆盖无 trailing idle 的停止括号关闭、工具状态去重、取消与真实失败、工具各终态和预算暂停。浏览器模拟 API 事件，点击实际 Stop 按钮，检查浅色／深色／窄屏、停止后继续发送和各状态展示；截图与脚本放在仓库外，不提交 Git。
- 工具审批暂停不额外生成转录中的「等待操作」状态行；待处理状态由对应工具行的「等待审批」／「等待结果」和 Action Card 表达，避免审批已允许、拒绝或执行完成后留下历史等待提示。Debug 保留原始 `session.status_idle` 事件，预算暂停等其他状态行不受影响。提供的 `session.har` 中，前端 `getEventContent` 对 `session.status_idle` 返回 null，`isTurnEnd` 明确排除 `requires_action`；据此对齐审批暂停不作为独立对话正文的处理。HAR 与提取脚本仅用于本地检查，不纳入仓库。
- 最新 `session.status_idle.stop_reason` 为 `requires_action` 时，在转录与输入框之间展示 Action Card。普通工具审批发送 `user.tool_confirmation`，AskUserQuestion 答案发送 `user.custom_tool_result`；等待期间禁用普通消息输入框。
- 主线程可汇总待处理工具；切换子线程后，Action Card 仅展示该线程的待处理工具，不能显示其他线程的审批入口。主线程仍有待处理操作时，子线程的普通消息输入保持禁用；切回主线程后保留原审批入口。普通自定义工具处于等待外部结果状态，只展示等待提示，不提供 Approve/Deny；收到成功或失败的 `user.custom_tool_result` 后按后续运行与 idle 事件恢复会话。AskUserQuestion 继续使用专用问卷。
- 用户离开列表底部后停止自动跟随并显示“回到最新事件”；位于底部时继续跟随流式正文增长。发送新消息成功后重新跟随底部，即使随后重连补入更早的历史事件，也应保持最新回复可见；主动上滚阅读历史时不强制拉回底部。
- Session 最终状态以 SSE/后端响应为准；前端临时状态只用于交互反馈。

## 非目标

- 不重写事件归一化、thread lane 或 minimap 算法。
- 复用现有 Session resources add 挂载文件；不新增后端 API，也不开放关联实体编辑。
- 不伪造 Thread cost、等待时长或后端未返回的统计数据。
- 不展示 credential secret，也不恢复旧版关联实体完整配置卡片。

## 附件与资源验收

- Inspector Events 的 Raw JSON 直接使用完整事件，每条原始事件对应一条 Debug 详情，不经过 Transcript 的文本、Thinking、工具内容块拆分。图片、文档和混合内容必须原样保留，复制按钮与详情显示同一完整内容。`SessionTracePanel.test.tsx` 覆盖用户图片/文档和 Agent 混合内容的原始详情；浏览器验收使用真实 history 样本复现修复前的图片块丢失，并确认修复后 Raw JSON 保留 `image.source.file_id`。
- 事件缓存不能把 `processed_at` 当作内容版本号。同 ID、同处理时间的完整事件内容发生变化时，history 与 SSE 合并都在原位置替换整条记录，包括图片块、元数据的补齐和删除；不逐字段拼接旧内容。未处理事件或流式占位不能覆盖已处理记录。结构相同的重复事件保留原缓存引用，JSON 对象字段顺序不影响比较。`api.test.ts` 覆盖缓存替换、重复内容、正式记录保护及主/子线程 history 刷新补回图片。
- Composer 上传附件后，按 Files 返回的 `mime_type` 将 PNG、JPEG、WebP、GIF 作为 `image.source = {type: "file", file_id}` 与用户文本一起发送。图片不添加 Session resource，也不把沙箱路径加入消息；仅图片消息省略文本块。服务端沿用消息图片物化、投递和 Brain attachment 链路。普通文件继续挂载并把运行时路径加入文本，混合附件同时包含路径文本和图片块。发送失败时保留已上传 metadata，重试不重复上传图片。
- 图片回归覆盖四种 MIME、无沙箱挂载、发送失败重用上传结果、仅图片与图片/普通文件混合发送。
- `SessionMessageComposer.test.tsx` 覆盖上传/挂载/发送失败后的恢复、多附件、同名文件隔离、仅附件发送、移除附件和重复提交保护。
- `sessionAttachments.test.ts` 覆盖 C0/C1/DEL 控制字符、空名与点路径、上传名和挂载名一致、原始附件与内容保留，以及已有上传 metadata 的非法挂载路径恢复；资源刷新测试验证非资源字段变化保留 Session 对象、资源内容变化仍能同步。
- `useSessionResourceRefresh.test.tsx` 覆盖运行期发现输出文件、idle 时立即刷新、刷新失败保留旧列表、重试和 workspace 切换的旧响应隔离。
- `SessionInspector.test.tsx` 覆盖慢元数据请求不会阻塞其他文件的下载入口，以及上传文件不可下载。
- `file-download.test.ts` 覆盖 Files beta、workspace/org、cookie、文件名和鉴权失败处理；浏览器验收检查文件选择、资源刷新和实际下载事件。
- 模拟浏览器流程覆盖上传失败后保留草稿、重试、两个同名文件独立挂载、资源自动刷新、输出文件下载及 390px 窄屏无横向溢出；下载文件名与内容逐字节校验通过。

## Claude HAR 参考与聊天输出验收

用户提供的 `platform.claude.com.har` 中，`0hb36q-3rvz8d.js` 与 `1vfc34t0k8rxd.js` 包含 `useListSessionFiles`、`sessionFilesQueryKey` 和 `useDownloadFileForWorkspace`：通过 `scope_id` 查询文件、按组织/工作区/会话缓存、传入 abort signal，并使用 Files SDK 下载 Blob、保留文件名和延后回收对象 URL。本实现参考这些数据流与交互行为，使用项目自身的 shadcn 组件和语义令牌。HAR 未包含完整的聊天末尾文件卡片组件，不能据此声称与 Claude 的该组件逐像素一致；HAR、原始 JS 和请求凭据不纳入仓库。

- `api.test.ts` 覆盖带 session scope 的全分页请求、beta/workspace/cookie/abort signal，以及循环游标终止。
- `sessionFilePreviewModel.test.ts` 覆盖预览类型判定、大小上限、分隔文本解析、行列截断和 Blob 类型强制；`SessionOutputFiles.test.tsx` 另覆盖不支持类型保持下载、预览加载失败、表格预览与关闭、HTML 沙箱与 referrer 属性、关闭时取消请求、列表刷新保留预览。
- `SessionOutputFiles.test.tsx` 覆盖上传文件排除、输出 ID 去重、无输出占位、错误重试与旧卡片保留、作用域切换取消、运行期与 idle 刷新、下载失败恢复及重复点击保护。
- `SessionDetailPage.scroll.test.tsx` 覆盖文件卡片独立位于所属回复下方、关闭 Inspector 后可下载，以及搜索/子线程作用域切换。
- 对 React Query 轮询与组件验证，先通过 `bun test --preload ./src/test/setup.ts ...` 初始化 DOM，避免 Query Core 在其他纯工具测试先加载时被缓存为 server mode。

### 按回复展示输出文件

聊天区不再在事件列表末尾追加 Session 文件合集。Session 文件查询仍按 workspace/session 缓存、分页、轮询与取消；文件查询失败的重试提示放在消息列表前面，已加载的卡片继续保留。

- 以用户消息划分轮次，将文件 `created_at` 落在本轮起点与下一轮起点之间的输出文件放在本轮最后一条 Agent 消息下，以独立文件框展示，保持间距，不嵌入消息正文或 iteration 的边框内；消息明确引用已有文件的 Markdown 路径链接或代码路径时，该回复也可再次展示该文件。
- 本轮存在流式消息、未结束的模型请求或正在运行/等待批准的工具时，不展示本轮文件。Session 仍在运行或存在 pending model request 时，最新轮次也不展示文件；历史已结束轮次保持展示。
- 文件列表和资源路径使用相同的刷新窗口：运行时每 3 秒刷新，运行结束转入空闲后的 30 秒收尾窗口采用上述指数退避（`1.5s -> 4s -> 8s -> 15s`），捕获晚于 idle 事件入库的文件。刚结束的 Session 在重新打开页面时也启用该窗口；旧的空闲 Session、已终止或已归档 Session 不持续轮询，非终止/非归档空闲会话打开资源检查器时保留原有 10 秒刷新，后台页签暂停轮询。窗口定时器在切换 Session/Workspace、归档和卸载时清理。资源页签不是发现输出文件的必要条件。
- 文件按 `created_at` 降序，默认展示最新两个；超过两个时使用共享 shadcn Collapsible 展开全部或收起。搜索结果和子线程不投影 Session 主线程的文件合集。
- 卡片显示文件名、真实 `resources.mount_path`、类型和大小。路径缺失时不从 basename 猜测，避免不同目录的同名文件误关联。
- Markdown 文件链接按完整路径匹配当前 Session 的可下载文件，支持百分号编码、`sandbox:` 和 `/mnt/user-data/outputs/` 到公开 `/outputs/` 的别名；命中后通过 Files API 下载并保留文件名，继续发送 workspace/beta/cookie 上下文。普通网站链接保持原行为。

现有 Files API 没有 message/turn 归属字段，以上时间区间归属是控制台推断，不是服务端持久化关系；删除或覆盖文件后不能通过该投影还原历史版本。Session resources 的输出投影存在数量上限，超出投影的文件仍按时间展示，但没有真实路径时不提供正文路径映射。后续如需永久、精确的消息附件及版本快照，需要服务端显式的消息与文件版本关系。

`SessionTranscriptView.test.tsx` 验证两轮之间文件留存、流式时隐藏以及结束后归位；`SessionOutputFiles.test.tsx` 验证最新优先与展开/收起；`sessionOutputModel.test.ts` 和 `SessionTranscriptContent.test.tsx` 验证同名路径隔离、编码路径、别名及正文链接下载。

### 短视口与浏览器缩放

当视口高度不超过600px时，会话工作区外壳允许纵向滚动，内部保留640px的最小布局高度，避免页头、时间线及检查器挤压消息输入区。正常高度继续保持事件区独立滚动。验收应使用Chrome原生100%和200%缩放，核对输入框及发送按钮完整可达，不能仅用DPR或窄视口替代。

## 会话列表列宽与页头

会话列表保留 ID、名称、状态、智能体、费用、输入 / 输出 Token、创建时间、更新时间和行操作。各列采用紧凑间距（数值与时间列 `px-2.5`，名称 `max-w-[200px]`、智能体 `max-w-[160px]`）以确保 1440px 桌面视口完整展示 9 列及行操作按钮，保留完整 ID 复制和资源链接，长文本在单元格内截断；更窄视口由表格自身横向滚动，不使整个页面横向溢出。页头只保留会话标题、创建入口及搜索筛选与排序控件，不重复解释页面用途。

控制台会话列表请求独立的控制台接口 `GET /api/console/organizations/{orgUuid}/workspaces/{workspaceId}/sessions`（公开 `GET /v1/sessions` 保持与 CMA 一致、仅按 `created_at` 排序），默认按 `updated_at DESC` 排序，并通过工具栏的「排序」下拉在「更新时间（`updated_at`）」与「创建时间（`created_at`）」之间切换。切换排序、筛选或组织/工作区作用域时重置分页并使在途删除/归档回填请求失效，避免旧游标覆盖新排序状态；在非首页执行刷新或标题轮询时，若当前页因会话更新时间前移而返回空结果，列表自动回到第 1 页重新加载，避免误展示空列表占位。快速查看同时展示创建时间与更新时间。

## 快速查看页头

会话快速查看页头保留会话标题和完整 ID，重复说明“无需离开列表”的内容仅供辅助技术读取，不占用可见页头空间。关闭、退出过渡及焦点恢复仍由现有 Sheet 生命周期控制。

## 快速查看与详情的状态文案一致性

快速查看的顶部状态复用 `buildSessionDetailSummary`，将最近已加载事件中的执行结果与接口状态一并呈现，保持与完整详情页相同的判断；归档状态继续优先显示。预览中的执行状态复用 `sessionExecutionStateLabel`，例如 `retries_exhausted` 对应“失败”，不再仅按底层 `session.status_idle` 显示“Idle”。共享事件标签按当前语言呈现，未知事件类型仍保留原类型；服务端错误、工具名称和用户内容不作机器翻译。

本轮实页核对保留原有配色、圆角、布局和动效，修改前后截图在独立目录 `session-preview-review-2026-10-26/`。覆盖桌面深色两组对照、桌面浅色和390px浅/深色补充样本；窄屏面板宽390px、页面宽390px，Escape关闭后焦点返回快速查看入口。此处不代表其他会话状态或所有检查器页签均已完成验收。

## Git资源授权弹窗的视觉与退出

已有Git仓库资源的授权入口保持原有接口与权限规则；归档会话禁用编辑，资源列表保留仓库、挂载路径和checkout信息。授权弹窗标题与操作固定，仓库地址最多两行并以title保留完整目标，避免长地址占满短屏；错误在正文内完整换行、滚动并在失败后获得焦点。密码字段保留遮蔽，首次焦点到字段，关闭后回到该仓库的打开按钮。

提交中禁用字段、保存、取消与关闭，并拒绝Escape；失败保留输入与目标，允许显式重试。成功立即更新原有本地状态并关闭，取消/成功都保留目标与输入完成Base UI退场，退出完成后才清空；没有定时器或接口延迟。空输入继续表示清除授权，接口路径和payload不变。session-git-review-2026-10-26使用实际完整SessionInspector及冻结前后Git组件，网络为隔离响应；不代表真实授权变更或后端验收。

## 资源添加和输出失败的视觉状态

Inspector单次仅添加一个文件时，复用SessionFileResourcesField的plain展示：不重复资源标题、说明和外层卡片，不显示移除唯一字段的入口；集合编辑继续使用默认cards展示及原有移除能力。选文件、挂载路径校验与后端payload不变。提交中由非滚动fieldset禁用字段，禁止重复提交、取消、关闭和Escape；失败错误留在正文内换行滚动并获焦点，标题与操作固定，关闭回到Resource菜单按钮。

资源筛选无匹配显示“没有匹配的资源”，区别于真正未挂载；没有文件/记忆行时不显示空表头，Git资源继续独立展示。输出文件刷新失败时保留已有卡片，长错误必须受会话正文宽度约束，重试仅重新读取列表。输出展开高度沿用220ms，箭头200ms；减少动态效果关闭二者。共享Combobox尾部按钮区域不使用会撑出输入框的负外边距，保留原视觉对齐与搜索行为。

session-resource-states-review-2026-10-26记录15组实际组件隔离前后和2张恢复/成功观察，覆盖空资源、筛选、Git-only、添加表单和输出列表。文件/挂载均为本地内存样本，不代表真实写入或下载验收。

## 线程、工具和事件详情的内容约束

Inspector详情正文和ScrollArea内容均受面板宽度约束，长事件JSON与事实值可断词完整换行；工具表格仍允许局部横向滚动。线程名称、Agent名称保留完整title，版本标记不压缩；模型、部署及配置来源等元信息最多两行并提供完整提示，避免连续标识符占满短屏。工具为空与筛选无匹配使用不同文案，工具和事件无数据时隐藏空表头。

上下文用量图仅有一个数据点时直接显示标记，不能依赖悬停才能看见已有用量；继续使用真实事件时间，不补造时间跨度。多点路径、悬停联动和事件选择合同保持。session-inspector-details-review-2026-10-26记录15组隔离样本；单点补充修复后4组线程截图已重采，事件JSON已滚动到末尾，整页仍待联合验收。

Inspector内嵌Traces时，外层ScrollArea内容宽度约束在面板内，不能由稠密表格的最小宽度撑开。筛选、时间范围和刷新在面板内换行，表格保留局部横向滚动；节点详情继续复用共享TraceDetailView与SpanDetailPanel，不创建独立版本。session-traces-joined-review-2026-10-26记录8组完整Inspector隔离对比及节点/末列观察；状态搜索、Escape焦点恢复、详情关闭与返回列表已复核。样本仅使用模拟GET，不证明真实链路采集或后端验收。

### 窄屏默认面板

Session 工作区首次进入窄屏或从双栏缩至单栏时，自动收起 Inspector，优先展示对话和输入区。窄屏内仍可通过工具栏或事件选择显式打开 Inspector；在同一窄屏区间调整宽度不打断该操作。切换布局保留对话 DOM、草稿和滚动状态，恢复宽屏不自动重新打开已收起的 Inspector。
