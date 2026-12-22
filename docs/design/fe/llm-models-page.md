# LLM 模型页

## 页面模型

LLM 模型页是组织的统一模型目录。所有组织成员均可查看、使用全部模型，并创建自己的 Provider。

页面只请求 `GET /api/console/organizations/{orgUuid}/llm_providers`，缓存只按组织分区，不合并工作区列表。Provider 配置及其 `models` 是目录唯一数据源。Agent 选择器仍使用工作区安全上下文下的 `/v1/models`。

填写 Provider 的 Base URL 和 API Key 后，可在表单里点「获取模型列表」，请求 `POST .../llm_providers/preview_models`，用上游 `{base_url}/v1/models` 获取候选模型。确认选择后与表单内已有的非空模型 ID 合并、去重，不覆盖手工输入；上游返回空数组时只提示，不清空表单。编辑 Provider 时，读取接口不会返回旧 Key，编辑时可直接使用已保存的凭证获取可用模型。

保存提交表单中的模型 ID 和逐模型参数；点击页面顶部刷新仅只读重拉组织 Provider 目录，不会触发上游同步。需要同步上游模型时，可管理的 Provider 在行头「更多操作」菜单中提供显式「从上游同步」入口，二次确认后才请求 `POST .../llm_providers/{id}/models/sync`，把新发现的模型合并进该 Provider 的 `models` 并保留已有参数，随后重拉目录并按增量及 100 项上限反馈结果。不同 Provider 可以配置同名模型，同步不会跳过其他 Provider 已有的模型。模型 ID 可以为空：Provider 仍保留在目录中，`/v1/models` 返回空数组，页面显示明确的“尚未配置模型”状态并在可管理时提供直达模型目录 Tab 的「配置模型」入口。获取上游列表或同步失败时，用可关闭、数秒后自动消失的 toast 或确认弹窗错误区提示，不挡住目录和表单。

toast 由 App 根部唯一的共享 Toaster 承载，各功能页面只调用全局 `toast` API，不再重复挂载通知宿主。Toaster 通过 Portal 直接挂到 `body` 并统一显示在右下角，使通知脱离 `#root` 的隔离层叠上下文；抽屉/弹窗遮罩打开时，toast 仍位于遮罩和弹窗之上，不会被 backdrop blur 模糊。

```mermaid
flowchart LR
  Page[LLM models page] --> Providers[Console providers API]
  Providers --> Catalog[Single-column provider groups]
  Catalog --> Actions[Direct row edit / sync / delete or Read-only]
  Catalog --> List[Searchable copy-on-click model rows]
  Actions --> Sheet[Wide Sheet: Connection & key / Models tabs]
```

## 布局

- 取消左侧重复的 Provider 轨道，页面采用单列 Provider 分组卡片目录，顶部仅保留只读搜索框、只读刷新按钮与右上角「添加 Provider」入口。
- 每个 Provider 是一张独立圆角卡片（shadcn `Accordion multiple`），默认收起。组头展示名称、当与名称不同时的等宽 `slug`、状态点、以及由主机名、脱敏末 4 位密钥和创建者组成的精简单行元数据；右侧直接显示模型数量与操作区：
  - `can_manage` 为 true 时，行头直接显示「编辑」按钮和「更多操作」下拉菜单（含「从上游同步」与「删除」），操作控件放在折叠触发按钮之外；
  - `can_manage` 为 false 时，明确显示「只读」标签，避免用户混淆“无权限”与“未选中入口”。
- 展开状态仅保留在当前页面内，刷新目录或保存编辑后保留；不写入服务端配置。全局搜索仅作只读过滤，同时匹配完整引用 `{slug}/{model_id}`、模型显示名、Provider 名称与 `slug`；搜索时临时展开命中分组并显示「命中 X / Y」，清空搜索恢复之前的折叠偏好。
- 单个 Provider 展开后默认先展示前 10 条模型，超出时底部提供「展开其余 N 个 / 收起」切换，避免 50~100 模型大网关撑爆页面。
- 模型行采用紧凑整行点击即复制设计：左侧展示等宽完整模型 ID `{slug}/{model_id}` 与可选淡灰显示名，右侧展示轻量能力规格摘要与悬停浮现的复制提示；点击整行即可复制完整 ID 用于 Agent、Workbench 或 Messages API。

## 交互

- 列表的 `created_by` 为 `{account_uuid,name}` 或 null，`can_manage` 为后端必填布尔值。只有创建者或组织管理员可以编辑、同步、删除或使用已保存凭据预览模型。前端直接使用每条连接的 `can_manage`，不推断账号角色。创建者为空显示“历史 / 系统配置”，身份存在但名称缺失显示“用户不可用”，不得猜测用户名或邮箱。
- 全局搜索框保持纯只读，不再混入快捷添加模型入口，避免完整引用与裸模型 ID 排重不一致或误写组织配置。新增或管理模型统一在编辑抽屉的「模型目录」页签或组头「从上游同步」中完成。
- 创建 Provider 时先展示「Provider ID」，再展示「显示名称」。Provider ID 须手动填写，不随显示名称生成，提交前按 `^[a-z0-9][a-z0-9._-]{0,31}$` 本地校验；编辑时隐藏并保持原值，显示名称可独立修改。Provider ID 对应 API 的 `slug`，局部更新仍回传原值。
- 新增与编辑 Provider 使用右侧悬浮圆角宽抽屉（shadcn `Sheet`），保留主目录位置。过长的 Provider 名称与 ID 在标题区省略显示，悬停可查看完整值，并为关闭按钮保留空间：
  - 编辑已有 Provider 与「自定义模型 API」创建模式通过完整语义关联的 `Tabs` / `TabsContent`（`keepMounted`）提供「连接与密钥」与「模型目录 (N)」双页签并共用同一份草稿；离开「模型目录」页签时自动取消进行中或打开的候选选择。头部在草稿偏离当前模式基线时显示「未保存」指示。校验失败时自动切回出错页签并聚焦首个无效字段，或清空筛选并展开出错模型行（包括连续两次同一行失败）；
  - 编辑态下已保存的 API 密钥默认展示为只读脱敏预览（`•••••••••••• last4`）与「更换」按钮，点击「更换」后才切出带明文眼睛切换的密码输入框（可点取消恢复原密钥并清除密钥错误）；一旦修改规范化 Base URL 或 API 协议，立即清空为旧端点输入的手输密钥、收起明文并切出必填输入框提示需要重新提供新密钥，保存与获取模型路径统一校验；改回原端点后自动恢复已保存凭据语义；
  - 「模型目录」页签内支持按原始 ID 与显示名筛选已配置模型，筛选期间保留已展开的活动编辑行避免输入中断；每条模型默认折叠为单行紧凑摘要，点击展开编辑 ID、显示名与能力参数；点「添加模型」自动清空筛选并在顶部插入展开的新行。
- 同步确认与删除确认均使用独立 `AlertDialog`：处理中禁用取消并拒绝 Escape 关闭；请求失败后恢复取消并保留错误。同步成功立即使用响应更新当前组织 Query 缓存再后台重拉，避免同步后立即编辑被旧缓存覆盖；同时按组件当前挂载的组织作用域控制成功 toast，不向已切换的新组织弹出旧通知。同步成功区分「已有 100 项未新增」、「无新增上游模型」、「新增未满额」和「新增并触及 100 项上限」四种反馈，不承诺上游全量收录。
- 所有状态颜色统一使用设计系统的 Radix 语义色令牌（`--green-*`、`--amber-*` 等），不使用 Tailwind 内置色。
- Provider API 的稳定校验错误在前端映射为中英文文案，动态模型 ID 作为插值保留；未知或网络错误使用本地化的通用失败提示，不直接展示后端英文原文。
- 未填写 ID 且保持默认参数的空白模型行可以忽略。填写 context window、output tokens 或修改输入类型后，必须填写非空模型 ID；提交前显示本地化错误并保留草稿，不静默丢弃该行。
- 模型 ID 是可选配置；从 Provider 移除全部模型后，Provider 和加密 Key 仍保留，可通过编辑抽屉的获取列表、手动添加或组头同步恢复模型。
- 没有 Provider 时展示精简空状态：隐藏无意义的模型数 `0` 和顶部重复操作，只保留中央的「添加 Provider」入口。

## 不变边界

- Provider 的 `models[].id` 保存并编辑上游真实 ID；页面只在展示与复制时拼接 `{slug}/`，提交时不带前缀。
- 明文 Key 不进入前端存储；读取接口只展示 `api_key_last4`。
- 不新增独立 Model 表；启用集合是 Provider 上的 `models`。

## API backend

新建和编辑 Provider 时，可以在协议下拉框选择 Anthropic Messages、OpenAI Chat Completions 或 OpenAI Responses。
未指定协议时默认为 Messages。三个协议分别显示服务端追加的 `/v1/messages`、
`/v1/chat/completions`、`/v1/responses` 路径。
Base URL 仍填写 API 根地址，允许路径前缀，不重复填写 `/v1`。

创建、编辑和模型预览请求均携带 `api_backend`；模型同步由后端使用已保存的 backend。
模型增删等局部操作的完整 Provider 更新也必须保留该字段，避免将 Chat Completions 配置重置为 Messages。
组件测试覆盖三种协议的地址预览、模型发现、新建和编辑保存，以及已有 Responses 配置的保留。

通过组织 Provider API 创建或更新连接时，使用 `"api_backend": "responses"`。本地开发也可以在
`~/.oma-dev/model-providers.yaml` 的 `providers` 列表中配置，沿用 `config/model-providers.example.yaml` 的结构。初始化前请填入上游地址、API 密钥和模型 ID；密钥也可以改用 `api_key_env` 或 `api_key_file`。

```yaml
- name: OpenAI Responses
  slug: openai-responses
  api_backend: responses
  base_url: https://gateway.example.com
  api_key: "your-api-key"
  model_ids:
    - your-model-id
```

## 组织 LLM 配置

规范地址为 `/settings/llm`，直接展示组织全部 Provider，不再有范围切换。旧 `/settings/llm/organization`、`/settings/workspaces/{workspaceId}/llm`、`/workspaces/{workspaceId}/llm-models` 和 `/llm-models` 替换跳转到规范地址，保留查询及 hash；旧地址中的工作区仍可访问时先恢复对应上下文，不可访问或已不存在时直接进入组织目录。工作区切换不重新请求目录或清除草稿；组织切换重置草稿和选择。快速开始返回仍校验当前工作区的站内 `agent-quickstart` 地址及模式，切换工作区会取消尚未完成的自动返回检查。

Provider ID 对应 `slug`，在整个组织内唯一，包括从历史工作区配置迁移的连接；不同组织可以重名。显示名称不承担唯一性。创建时可从供应商预设填入 ID，创建前可编辑，创建后不可修改。模型引用统一为 `<provider-id>/<model-id>`，作用范围不再编码在新 Provider ID 中。

所有组织成员看到同一目录，运行时模型选择不按工作区过滤。连接管理要求创建者身份匹配或组织管理员。历史及系统连接的创建者为空，仅组织管理员可管理。密钥明文不返回浏览器。

CRUD 使用组织集合 `/api/console/organizations/{orgUuid}/llm_providers` 和 `/{providerId}`。发现、保存凭据预览和同步均针对指定连接。顶部刷新仅只读重拉完整组织目录，不触发上游同步；单个可管理连接通过行头菜单显式确认后调用 `.../models/sync`。空列表返回 `[]`，读取失败展示错误。快速开始 builder 同样只读取组织集合；完整引用按连接解析，裸 ID 只有在组织内唯一时才可解析。

已有组织连接保留 ID `organization` 及其模型引用。旧单数 `/llm_provider` API 仅操作这个历史连接，不选择或覆盖新增连接；`organization` 对新集合创建仍为保留 ID。迁移 00107 在组织内确定性重命名历史重复工作区 ID，并同步更新 Agent、版本、多 Agent 配置、Session/线程/部署快照、Code Session 恢复元数据及待处理 Batch 的模型引用；Provider UUID 与密钥绑定不变。组织迁移和回滚要求见后端模型代理设计。新增同名模型后，已有完整引用继续指向原连接。

添加 Provider 继续使用供应商目录和自定义 API 两个入口，不内置公司专用逻辑。删除组织连接的确认说明它会影响所有工作区通过此连接引用的模型，不影响其他连接。

## 统一模型配置

数据库、Console API 和前端使用同一结构：Provider 上有序的 `models` 数组，每条模型包含 `id`、可选 `name`、`context_window`、`max_output_tokens`、`input_modalities`。ID 本身即表示启用，不另外维护模型 ID 列表或参数映射。不单独建 Model 表。

```json
{"models":[{"id":"model-a"},{"id":"model-b","context_window":1000000,"max_output_tokens":128000,"input_modalities":["text","image"]}]}
```

`models` 是完整替换语义：空数组清空模型，删除一项同时删除其参数，省略某项参数恢复默认行为。ID 须唯一、非空且不超过 255 字符，最多 100 项。容量须为正的 JavaScript 安全整数；输入类型只允许 text/image，不得重复或为空。旧 `model_ids` 只保留在 HTTP/config 边界：响应从模型数组派生 ID，旧写请求按 ID 保留仍在列表中的参数。请求同时提供 `models` 与 `model_ids` 时拒绝，防止双写冲突。

历史迁移 00095：按原 ID 顺序将 `model_ids` 转为 `models`，保留当时的归属与空目录，再删除旧列。新列保留 JSON 数组类型约束，Down 同样恢复原 `model_ids` 数组约束。容量与输入类型不写入默认值。Down 可恢复模型 ID 与顺序，但旧结构无法保存新增的模型参数，回滚前应备份。Mapper 仅绑定和读取 `models` JSONB，生成代码不手工维护。

## 模型编辑与默认值

每行模型提供折叠参数区：并排的上下文窗口、最大输出 token 数，下方是文本/图片选项，至少保留一项。两个 token 字段支持十进制 K/M（256K=256000）。ID 修改时参数跟随该行。

未配置的字段按[模型能力目录](../be/model-capabilities-catalog.md)取推荐值：编辑弹窗打开时读取 `GET .../llm_model_capabilities`，按当前行的模型 ID 在本地查询，未保存的新行和修改后的 ID 同样跟随。两个容量成对解析：当前行两个容量都为空时，占位符显示目录值（未命中目录显示平台默认）；任一容量已填写时，另一个空字段的占位符显示平台默认，与运行时一致。默认占位符显示 262144 / 32768，只有能整除 1000000 或 1000 的数才缩写为 M 或 K，其余显示完整整数。占位符不写入草稿，也不随保存提交。

输入类型区分「未设置」与「已选择」。条目没有 `input_modalities` 时勾选框按目录推荐值或默认文本显示，保存时不提交该字段；用户改变勾选后变为已选择并随保存提交，此时显示「使用推荐值」，点击后恢复未设置。读取目录失败时按平台默认显示，不阻止编辑。

普通 Provider 未配置且目录未收录时使用 DeepSeek Harness 兜底：上下文 262144、输出能力 32768、输入 text。显式模型参数覆盖目录与兜底；调用方显式输出预算优先。`defaultMaxTokens` 只报告管理员显式配置的预算。模型发现只提供 ID，不解析上游返回的容量或图像能力。

Brain 的 `session_context.models` 为派生的模型路由索引，值包含同一模型记录和 Provider 的 `api_backend`；完整 ID 按连接解析，裸 ID 仅在组织内无歧义时可用。每轮请求前替换当前 Session 的整个索引，子线程沿用父 Session，避免同名模型串用参数。删除或清空参数后下一轮恢复默认行为。模型容量声明不会扩大上游实际能力。

## 获取模型与 Provider 身份

“获取模型列表”始终展示：新凭证使用 `preview_models`，已有凭证使用 `.../models/preview`。后端鉴权、解密，只查询上游；前端确认候选选择后按 ID 合并到草稿并保留已有参数，保存才提交，取消放弃。修改地址或协议后，无论获取模型还是直接保存均须填写对应新 Key。组头「从上游同步」则在二次确认后立即追加新 ID、保留已有模型记录及参数，并按增量和 100 项上限反馈结果。

创建时显示 Provider ID 与显示名称，ID 对应既有 `slug`，显示名称对应 `name`。创建必须填写组织内唯一的 ID，不从名称生成。编辑时隐藏 ID、保留原值，显示名称可独立修改，服务端继续拒绝变更 slug。既有模型引用不变。


### 编辑抽屉关闭

提供方编辑通过本地 `open` 状态驱动 `Sheet` 退出过渡，在 `onOpenChangeComplete` 回调后通知父页面清除编辑状态；保留原有 `focus-out` 保护。保存中禁用 Cancel 及 Close，拒绝 Escape / 遮罩关闭；失败保留草稿，取消后重开恢复原值。保存成功时先用返回结果原地更新当前组织缓存，待抽屉退出完成后再触发目录重拉，防止立即重开编辑读到旧快照。减少动态效果时取消过渡并正常完成关闭。

## 请求地址预览

Provider 表单在 Base URL 下用简短的“请求地址：”展示当前 URL 与协议路径的组合预览，避免说明句挤压实际路径。Messages 与 Chat Completions 的路径仍分别为 `/v1/messages` 和 `/v1/chat/completions`，输入允许基础地址、以 `/v1` 结尾的地址或完整 `/v1/messages`、`/v1/chat/completions`、`/v1/responses` 请求地址；预览、保存和模型发现去除这些标准后缀后再拼接目标路径，保留 `/anthropic` 等供应商前缀。空地址显示缺省符号。后端 URL 校验和 Endpoint 同样归一化，覆盖直接 API 写入及已有完整地址配置。DeepSeek 官方 `https://api.deepseek.com/anthropic` 是有效 Messages 基础地址；模型发现仅对该官方主机的 `/anthropic` 路径使用 `https://api.deepseek.com/models`，其他网关继续在保留前缀的地址下请求 `/v1/models`。窄屏检查短路径保持连续，长 URL 在表单宽度内换行。

## 供应商目录与添加入口

新增连接采用方案 A：`模型供应商` / `自定义模型 API` 两个入口。供应商选择从服务端目录读取，选择后填入 ID、显示名称、地址、协议和默认模型；通常只需填写 API 密钥。自定义设置展开后可调整连接与模型参数。编辑已有连接时直接展示已保存配置。

目录格式为版本 1 的 JSON：`{"version":1,"providers":[{"id":"gateway","name":"Gateway","api_backend":"chat_completions","base_url":"https://gateway.example.com","models":[]}]}`。目录供应商与已保存连接是不同对象；目录更新不修改已有连接。模板模型只提供 ID 与显示名称，能力数值由模型能力目录在运行时提供，自定义模板中的旧能力字段被接受但不下发。模型 `name` 是可选显示名称，路由、计费、复制和权限仍使用 ID。模型显示名称留空时显示模型 ID；编辑器可删除最后一行得到空列表，不提供模型行上下移动操作。供应商的 `order` 为非负安全整数，数值越小越靠前，未填写为 0，相同值保持文件中的先后顺序。内置供应商使用 10、20、30 等顺序值，公司网关可设为 0 排在最前。

“获取模型列表”仅请求上游列表，随后在当前抽屉的模型目录区域展开可搜索、多选的选择列表；抽屉标题和其余草稿始终保留，不叠加第二个弹窗。已配置模型标记为「已配置」并禁止重复勾选；「全选可见」与「清空可见」仅作用于当前搜索筛选出的可见未配置项，同时展示剩余 100 项配额上限。获取期间可收起供应商的「自定义设置」或离开模型页签，中止当前请求并保留草稿，迟到的结果不会重新打开候选列表。选择期间禁用保存与重复获取；取消和 Escape 收起候选列表，保留连接草稿、模型参数与展开状态，并恢复到获取模型按钮的焦点。修改连接配置或切换供应商时放弃当前候选，避免将旧连接的模型加入新配置。确认后按上游顺序追加缺少的 ID（不超过 100 项上限），保留已有同 ID 的名称和参数；取消候选列表不修改草稿。空响应不清除模型；新加入的模型不带能力字段，由模型能力目录提供推荐值。

供应商目录只读。控制台仅提供目录读取接口，不提供修改供应商默认模型的入口或写入 API。保存只影响当前组织的指定连接，发现和编辑的模型不会写回部署级供应商 JSON。未配置文件路径时使用内置目录。目录读取要求组织可见；目录没有凭据，也不应该放组织私有信息。

必填校验逐字段展示：Provider ID、API 地址和新增连接的 API 密钥缺失时，为对应输入框设置 `aria-invalid`、红色边框和关联的错误文字，聚焦第一个错误；隐藏字段出错时展开自定义设置。已有连接允许保留原密钥。供应商未选时错误显示在供应商选择器下。服务端错误保留在红色边框提示区。供应商模式下，API 密钥始终展示在折叠区域外。“自定义设置”采用共享 Collapsible：顶部细分隔线、左侧向右箭头（展开后向下），展开内容统一缩进，包含连接参数与模型目录。所有连接由当前组织共享，管理权限由创建者及组织管理员决定。折叠再展开保留草稿，隐藏必填字段校验失败时自动展开并聚焦。自定义 API 和编辑连接保持完整表单。


## Provider 表单默认值与文案

供应商未选时仅展示选择器占位，不添加重复操作说明。自定义 API 中，Provider ID 使用 `deepseek` 示例，模型 ID 使用 `kimi-k3` 占位。显示名称可选：输入框直接绑定名称草稿值，允许清空并重新输入，未填写时通过占位提示显示当前 Provider ID（编辑已有连接时同样保留已保存名称，清空后占位显示该连接 ID，不向输入框强行回填）。提交与 Console API 在名称为空或仅含空白时均使用最终 Provider ID，API 自动生成 ID 时也使用生成后的值。显示名称长度校验保留。

API 地址下仅保留实际请求地址预览，去除协议路径的说明段落；完整地址归一化和 DeepSeek 模型发现行为保持不变。中英文保持相同信息密度。

Responses 可用于 API 调用、Brain 会话以及 Agent Builder 的描述优化和构建对话。Builder 根据组织模型目录中的 `api_backend` 选择对应的组织代理。
