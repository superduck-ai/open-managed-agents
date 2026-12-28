# Create Agent 双模式配置编辑器

## 目标

Create Agent 独立页面同时提供结构化 `Rendered` 表单和 YAML/JSON `Raw` 编辑器。两种视图只编辑同一份 Draft，避免切换视图、切换格式或使用模板时出现字段丢失。

模型合同为 `model: string | {id, speed?, effort?}`。`effort` 接受 `low`、`medium`、`high`、`xhigh`、`max` 字符串或 `{type}` 对象，Draft 统一规范为 `{type}`；省略或 `null` 表示提供商默认，不写入字段。Agents API 继续接收内嵌的 `mcp_servers` 快照；可复用自定义 MCP 由独立的工作区资源提供候选。

## 状态流

```mermaid
flowchart LR
  Template["模板或 Describe 生成"] -->|整体替换| Draft["CreateAgentDraft"]
  Rendered["Rendered 表单"] -->|纯函数更新| Draft
  Draft -->|序列化| Raw["Raw YAML / JSON"]
  Raw -->|严格校验成功后原子替换| Draft
  Draft -->|校验通过| Create["POST /v1/agents"]
```

- Draft 是唯一合法配置来源；Rendered 不保存字段副本。
- 进入 Raw 时由 Draft 重新序列化。格式切换也从 Draft 生成，不做文本级 YAML/JSON 转换。
- Raw 输入无效时保留最后一份合法 Draft，禁止切回 Rendered、切换格式、创建，以及通过模板或 Describe 生成覆盖这段未保存文本；生成请求完成时也会重新检查 Raw 状态。
- Raw 合法时，模板选择与 Describe 生成成功会整体替换 Draft、清除错误并折叠 Starting point。
- 取消或离开创建页直接丢弃 Draft；生成请求会随组件卸载中止。
- Escape 不退出独立创建页。取消返回列表；创建成功直接进入新 Agent 的配置页，不先导航到列表页。

## 配置不变量

### Multiagent 与 Skills

- Multiagent 的 Rendered 表单仅显示 Subagents；Workflows 和 Advisor 隐藏。本期运行时只验收 DSH 子 Agent 委派，不新增其他模式的执行能力。
- Subagents 主复选框控制委派能力；开启后显示 `Can define its own agents` 和 `Saved agents it can use`。首次开启允许临时定义 Agent，已保存列表为空；临时 Agent 只用于任务，不创建可复用 Agent 资源。
- 表单写入 `multiagent.type = multiagent_20261001`，首次配置显式将 workflows、advisor 设为 disabled。已有新版配置中的隐藏字段保持原值，编辑 Subagents 不改写它们。旧 coordinator 配置继续回显，修改子 Agent 设置时转换为新版结构并保留原引用。
- `subagents.predefined_agents` 最多包含 20 个引用，self 计入上限；Agent 不得重复，选择后保存 `{type:"agent", id, version}` 固定版本。已选项从候选中隐藏，到达上限后隐藏添加入口；标签可移除，并可打开固定版本的详情侧栏。
- Rendered 不主动提供 self，但能够展示、保留和移除合法 Raw 中的 `{type:"self"}`。候选自身带 Multiagent 时显示不可用于此处的警告，由后端执行最终校验。
- 关闭后重新开启恢复刚才的设置；Raw、模板整体替换不会恢复之前的临时缓冲。关闭临时定义且已保存列表为空时显示提示，Draft schema 拒绝提交，直至添加 Agent 或恢复临时定义；Raw 可以显示这份待修复草稿。
- Agent 选择器开启 Subagents 后加载当前工作区前 100 个候选；输入后以 300ms 防抖按名称调用服务端搜索，符合完整 Agent ID 规则时直接精确读取，不受首屏候选数量限制。候选查询沿用全局关闭焦点自动刷新的配置，不因窗口重新获得焦点而刷新。
- Skills 最多 500 个；新增选择写入 `{type, skill_id, version:"latest"}`，切换其他 Skill 时保留既有条目原始的可选 `version` 字段。
- 新建 Skill 使用新标签页；原创建页保留 Draft，并在重新获得焦点时刷新候选项。

### MCP 与 Tools

- “添加 MCP 服务器”沿用 Popover，并提供 Directory 与“自定义 MCP”两个候选页签。自定义页签只列出当前工作区未删除的 MCP 配置目录项，不在 Agent 表单内编辑名称或 URL；“创建 MCP 服务器”会在新标签页打开 `/workspaces/{workspaceId}/mcp-servers/new`，原 Draft 保留，窗口重新获得焦点时刷新候选。
- 选择 Directory 或工作区 MCP 配置时，前端把当时的 `{name,type:"url",url}` 复制进 Agent Draft，并原子添加同名 `mcp_toolset`；Agent 不保存工作区 MCP 目录项 ID。删除 Agent Draft 中的 MCP 时原子删除 server 与 toolset。管理目录项后续修改或删除不会改写已有 Agent 版本，删除目录项也不检查 Agent 使用情况。
- Agent 名称与 URL 的 Draft 校验保持不变：名称 trim 后必填、最长 255 个字符、只允许字母、数字、下划线、连字符和句点、不得包含 `__`，并在当前 Agent 内大小写敏感唯一；URL trim 后必填、最长 2048 个字符，必须是不含内嵌凭据或 fragment 的 HTTP/HTTPS 绝对地址；每个 Agent 最多 20 个 MCP Server。
- 创建阶段只使用 Directory `tool_names`，不调用依赖已创建 Agent ID 的动态 catalog API；工作区自定义 MCP 不探测工具列表，只提供 Toolset 级权限。
- MCP 候选项优先加载 Directory 明确提供的 HTTP/HTTPS 图片 `icon_url`；若该字段是网页或图片加载失败，则依次尝试其同源 `/favicon.ico` 和基于该 Directory 公开主机名的公共 favicon 服务，仍不可用时回退到 Server 图标。自定义 MCP 不向图标组件提供 URL，因此前端不会探测 Agent 配置的 MCP 主机，也不会把自定义主机名发送给第三方。
- Directory 与工作区 MCP 查询相互独立；任一来源失败都不会阻止另一页签选择，并分别提供重试。
- 工作区候选与当前 Agent 已有 MCP 同名但 URL 不同时，不允许静默覆盖；候选保持不可添加并展示包含冲突名称的明确提示。
- 合法 Raw 或既有 Agent 中未出现在工作区资源列表里的历史 MCP 仍在 Rendered 中按 Agent 快照回显，可调整权限、保存或移除，不会被强制迁移或丢弃。
- Tunnel 在 Picker 中仍以一个 Tunnel 一个候选项展示。选择后在 MCP 工具卡中固定展示 Channel Combobox 和连接状态，
  Channel 下方以无独立边框的弱提示行展示解析后的 canonical MCP URL，再展示工具权限；不使用独立
  Channel Dialog，也不按实时 Channel 拆成多个 Picker 候选。
- Tunnel 恰好一个实时 Channel 时自动选择实际值；多于一个或没有实时 Channel 时生成不进入 Draft 的待确认卡片，
  Channel 初始为空并自动聚焦。`main` 在没有实时 Channel 时仅作为 placeholder/建议，不作为默认值。
- 待确认 Tunnel Channel 会阻止创建和切换 Raw；取消不修改 Draft，模板或 Describe 整体替换 Draft 时清除待确认状态。
  同一 Tunnel 可以配置多个不同 Channel，同一 Tunnel + Channel 不得重复。
- 已配置 Tunnel 的 Channel 使用本地编辑缓冲；Apply 或选择有效建议后，原子更新 `mcp_server` 的名称和 URL 以及
  `mcp_toolset.mcp_server_name`，保留权限与顺序，并在已连接时重新发现工具。
- 内置工具展示当前 9 项可选工具：`bash`、`read`、`write`、`edit`、`glob`、`grep`、`web_fetch`、`web_search`、`ask_user_question`。除 `ask_user_question` 默认关闭并要求用户主动开启外，其余工具默认 `always_allow`；这样纯 API 调用不会进入无人处理的 HITL 等待。Brain 的 `web_search` / `web_fetch` 请求在 oma-server 执行，外部 Claude Code 的 `WebFetch` 仍按客户端工具处理，不表示 Messages API 的模型服务端工具；Rendered 与 Raw 均支持内置 `web_search`；Web 工具域名策略和 Fetch 内容预算保留在配置中；新 MCP 默认 `always_ask`。旧的 `task`、`cron_*`、规划模式、worktree、`notebook_edit`、`schedule_wakeup`、`skill`、`task_output`、`task_stop`、`todo_write` 不再作为内置工具接受。
- 内置 Toolset 可以整体移除，并可通过“添加内置工具”恢复；恢复操作不会复制已存在的 Toolset。
- Toolset 级权限写入 `default_config` 并重置逐工具权限；Web 工具的域名策略和内容预算保留；内置工具集会额外保留一条与分组权限一致的 `ask_user_question` 显式配置，避免提交规范化把它静默改回 deny。逐工具权限与默认值一致时不保留冗余覆盖，但 `ask_user_question` 即使选 `always_allow` 也保留显式配置。
- `always_deny` 规范化为 `enabled:false`；`custom` 只是聚合展示状态，不写入 API。
- Rendered 不再提供新增 Custom Tool 的入口；Raw、模板或既有 Agent 中合法的 Custom Tool 仍可在 Rendered 中编辑和移除，并在视图往返时保留。
- Custom Tool 名称必须唯一且符合后端命名规则，描述与 JSON object `input_schema` 必须有效；Schema 输入框保留用户原始文本与光标，仅把合法 JSON 解析结果发布到 Draft。
- Raw codec 使用与 Agents API 一致的 Tool 判别联合：MCP Server 仅接受不含凭据或 fragment 的 HTTP/HTTPS `type:"url"` 地址，权限策略仅接受 `always_allow`/`always_ask`，Custom Tool 的 `input_schema.type` 必须为 `object`；内置 toolset 与同一 MCP Server 的 toolset 均不得重复。

## 数据与组件边界

- 页面入口负责模型映射、模型目录加载、创建提交和导航。
- Draft hook 负责 Rendered/Raw/格式状态及严格 codec。
- Rendered 各区块只调用 Draft 纯函数，不直接构造请求体。
- Models、Agents、Skills、Directory 查询经 feature API 适配；工作区 MCP 候选通过 Console API 加载。Models 通过 Anthropic `/v1` SDK client 加载，与 `/api` Console client 保持边界分离。
- 工具权限读语义复用 Agent 详情页模型，写语义集中在创建 Draft 模型中。
- 创建入口为 `/workspaces/{workspaceId}/agents/new`，也支持 `/agents/new`；旧的 `?create_agent=1` 入口规范化到工作区创建路径，静态 `new` 路由优先于 Agent 详情路由。列表点击创建、MCP/多智能体选择器中的新建 Agent 链接与直接刷新都进入同一页面。
- 创建页使用 shadcn Breadcrumb、Collapsible、Tabs、Input Group 和表单控件。顶部面包屑位于控制台内容左侧，主表单居中且最大宽度为 824px；General 区域采用 244px 说明列与自适应字段列，窄屏自动单列。
- Starting point 去除嵌套卡片外框，描述输入为紧凑文本框，生成按钮独立置于右下。模板网格在手机、平板、桌面分别为一、二、三列。
- 模板卡片保留现有圆角与选中底色，0.5px轮廓在内侧绘制；键盘焦点沿卡片同一圆角显示，不叠加外侧轮廓或选中投影，避免被折叠容器裁断。起点触发器同样采用0.5px内侧焦点。保留折叠高度过渡及150ms颜色反馈，并适配减少动态效果。
- 工具卡片在内侧绘制0.5px轮廓，配置分隔线及选择器标记同为0.5px。工具权限按卡片容器宽度布局：至少32rem时采用名称、说明、权限三列，更窄时将说明放在名称下方，权限组保持完整可见；不再用560px最小宽度强迫配置列横向滚动。权限按钮通过aria-pressed表达当前选中值，仍写入原有Draft权限策略。
- 起点摘要、Agent/Skill候选元数据与Tunnel标题不使用应用生成的中点分隔；用户名称、代码及系统提示中的标点保持原文。模板文字收敛至14px，通过字重和颜色区分标题与正文。
- 创建页的 Tools、Skills、Multiagent 默认折叠，按 Tools、Skills、Multiagent 顺序展示；折叠时显示配置摘要。Collapsible Content 使用 `keepMounted`，保留工具编辑缓冲和未确认的 Tunnel Channel，折叠不能绕过待确认校验。详情页编辑继续使用原来的展开式布局。
- Raw/Rendered 仍共用 Draft 与现有 CodeMirror；`Rendered / Raw` 切换器在 Rendered 模式下位于「系统提示词 (可选)」标签右侧以明确控件归属，在 Raw 模式下保留于「智能体配置」标题行右侧以便切回。底部取消与创建按钮栏配备顶部分割线及上方渐隐过渡，在页面滚动时保持可访问，创建失败保留 Draft，并显示完整错误。

## 验收

- YAML 与 JSON 可往返全部支持字段，包括 `model.effort` 的字符串与 `{type}` 两种写法；未知顶层字段和非法 effort 被拒绝。
- Rendered 可完成 General、Multiagent、Skills、内置工具与 Directory/工作区 MCP 选择；表单中不再出现自定义 MCP 名称或 URL 输入。既有 Custom Tool 与历史 MCP 可继续编辑权限、保存或移除。
- MCP 与 toolset 始终成对；Tunnel Channel 的待确认状态不会污染 Draft，Channel 迁移不会丢失权限；权限聚合和 deny 序列化与运行时一致。
- 模型、候选 Agent、Skills 和 Directory 加载失败都有可重试状态。
- 页面支持键盘导航、浅深主题和窄屏单列布局。

## 搜索选择器

Agent、技能与MCP搜索共用CreateDialogPickerList。Command的原生label使用当前搜索提示，名称通过aria-labelledby关联输入，不依赖无效的单独输入aria-label覆盖。Agent/技能无结果统一“未找到…”，同时适用于空列表和无匹配查询。保留多选继续打开、取消勾选及Escape返回触发器，MCP添加按其既有场景处理；不改底层菜单语义或请求协议。

MCP弹层受可用高度限制时，Tabs与目录正文必须允许收缩，标签栏不压缩；外层不再滚动，目录搜索框固定，只有选项列表使用共享4px细滚动条。自定义页保留复制配置的告知与管理入口，使用单独的细滚动正文，Command列表不再形成第二处限高滚动。短屏需验证目录末项、自定义管理入口和搜索/关闭仍可达。agent-mcp-picker-height-review-2026-10-26保存4组完整创建实页前后与两张滚动末尾观察，不执行添加或创建。

模型菜单只在显示名称与技术ID不同时增加第二行ID；相同内容只显示一次。搜索仍覆盖名称和ID，模型目录中缺失的当前选中值仍作为可选项保留。选择模型后关闭菜单并将焦点返回触发器。思考强度统一从 `GET /v1/models` 返回的 `oma_effort` 读取，不再额外请求 `/api/console/.../llm_model_capabilities` 做前端前缀裁剪拼接：当 `oma_effort` 为 `{"status":"supported","levels":[...]}` 时，菜单底部提供默认与对应档位子集；草稿中已有档位不在 `levels` 内时，不静默清空，而是在触发器与浮层中以明确冲突提示（如“不支持”）展示该档位，供用户改为受支持档位或默认。当 `oma_effort` 为 `{"status":"unknown"}` 时，菜单底部提供默认及全部 5 档（`low`、`medium`、`high`、`xhigh`、`max`）并附带未验证透传提示，切换到 `unknown` 模型时保留既有 `effort`。创建页模型列表请求失败时进入可重试错误态；当旧版服务端省略 `oma_effort`（或编辑页模型列表加载失败回退到当前已保存模型项）时，草稿保留已有 `effort` 不静默清除，有已保存档位时仍显示当前档位与默认，无已保存档位时不展示该控件。指针移入时在思考强度一侧展开档位，不改变模型菜单高度，移出后收起；水平一侧放不下时改到另一侧或留在视口内，垂直方向按视口高度与实测浮层高度向上钳制并限制最大高度支持纵向滚动，避免近底部边缘裁切末项。从思考强度按 Tab 进入档位，Shift+Tab 回到思考强度。按下档位即写入草稿，这次点击不关闭模型菜单。展开后的档位是单选组，方向键在档位之间移动。焦点在档位上时 Escape 关闭模型菜单。已选强度显示在触发器上。更换模型 ID 时保留 `speed`；切到 `supported` 模型时仅保留其 `levels` 包含的原档位，否则清除；切到 `unknown` 或省略 `oma_effort` 的模型时保留原档位。再次点选当前模型不改变已保存档位。清除强度且没有 `speed` 时模型回到字符串 ID。思考强度选项不进入模型搜索列表。

## 创建页说明层级

创建页不在标题下重复解释“模板或描述”两个已可见入口，也不在“通用”标题下解释定义与提示词字段。字段标签、必要约束、模板区别及功能专属说明继续保留；没有说明的分区不渲染空段落或额外间距。

### 2026-10-26 工具权限语义色恢复

工具权限的选中图标保留明确状态色：允许为Radix Green 11、询问为Amber 11、拒绝为Red 11；未选项仍使用中性色。分组权限标签和菜单图标沿用同一配方，自定义聚合状态保持中性。选中底色、轮廓、圆角、动效及aria-pressed保持现状，不通过整块鲜艳底色表达权限；颜色与勾选/手掌/禁止图标及可访问名称共同表达状态。分组标签在菜单展开时仍保留状态色。

此配方由创建和编辑共用的CreateDialogToolsEditor实现，适用于内置与MCP工具，不修改权限策略、默认值、序列化或提交行为。semantic-colors-review-2026-10-26保留真实创建页前后及实际组件隔离的明暗、桌面/窄屏对照，隔离样本允许/询问/拒绝均有覆盖；没有保存智能体或更改真实权限。


### Raw编辑器边界与焦点

CodeMirror禁用自带外侧焦点框，由原有14px圆角外框在编辑区聚焦时以ring语义色呈现四边0.5px边界，不改变内容底色。搜索面板按钮与输入采用4px圆角、0.5px边框及内侧0.5px键盘焦点；它们是独立控件，不与外层强行构成同心轮廓。诊断Tooltip使用8px圆角和0.5px边界，不保留第三方默认的粗红色侧边条。搜索和诊断标签最小12px，普通代码语法配色保持。


### 选择器状态一致性补充

模型、子Agent、技能及保险库等选项打开时以当前已选项作为初始键盘高亮；列表项仍保留独立勾选标记。CreateDialogPicker外部受控的服务端搜索与内部搜索遵循相同重置规则：关闭、单选完成和转到创建入口时清空临时查询；多选保持打开与当前查询。服务端分页、精确ID查询和Draft序列化不变。原生Raw搜索通过CodeMirror phrases接入中英标签，搜索复选框使用中性accent，不接管其键盘实现。
