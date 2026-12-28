# Edit Agent 双模式配置编辑器

## 目标

Edit Agent 与 Create Agent 使用同一套 `Rendered` 配置区块和 `Raw` YAML/JSON 编辑器。Draft 从详情页当前选中的版本初始化；保存调用现有 Agents 更新接口并创建下一版本，不新增后端路由或数据迁移。

## 状态流

```mermaid
flowchart LR
  Selected["详情页选中的 Agent 版本"] --> Draft["AgentEditDraft"]
  Draft --> Compatible{"Rendered 可安全表达？"}
  Compatible -->|是| Rendered["Rendered 表单"]
  Compatible -->|否| Raw["Raw YAML / JSON"]
  Rendered -->|字段更新| Draft
  Draft -->|序列化| Raw
  Raw -->|宽松 Edit schema 校验成功| Draft
  Draft -->|有语义变化且校验通过| Update["POST /v1/agents/{id}?beta=true"]
```

- 支持的标准配置默认进入 `Rendered`；合法但含未知旧字段、未知工具类型、重复 toolset 或无法安全映射的数据默认进入 `Raw`，并禁用 `Rendered`，避免静默丢字段。
- Rendered 和 Raw 共享同一份 Edit Draft。进入 Raw 或切换 YAML/JSON 时均从 Draft 重新序列化，不做文本级转换。
- Raw 语法或顶层 schema 无效时不污染最后合法 Draft，并阻止切换格式、切回 Rendered及保存。
- Rendered 允许表单处于临时无效状态，错误在底部操作区展示；修正前禁止保存，不会自动切换到 Raw。
- 未产生语义变化时禁用“保存新版本”，避免创建无意义版本。

## 保存与并发

- 请求固定携带打开弹窗时最新 Agent 的 `version`，由后端执行乐观并发检查；从历史配置创建新版本时，历史版本只作为 Draft 来源，不作为并发基线。
- `409`、`400` 或网络失败时保留当前 Draft 和弹窗状态，用户可以复制、继续修改或重试。
- 保存成功后关闭弹窗、回到 Agent Config 最新版本，并沿用详情页现有刷新与成功提示。
- 归档 Agent 继续保持只读，不开放编辑入口。

## 字段与组件复用

- General、Multiagent、Skills、Tools 复用 Create Agent 的 `AgentConfigRenderedEditor`，因此搜索、多选、版本固定、MCP Directory/工作区候选页签、权限聚合和 Custom Tool 校验保持一致。
- 编辑既有模型 ID 时保留 `model.speed` 与 `model.effort`；思考强度与创建页使用同一控件，直接消费 `GET /v1/models` 返回的 `oma_effort`（不再额外请求 `/api/console/.../llm_model_capabilities`），按下档位即写入草稿，保存按既有脏检查变为可用。Tab 可进入档位，Escape 关闭模型菜单；窄屏或近底部边缘时档位层留在视口内并支持纵向滚动。`supported` 模型列出受支持子集，已保存档位越界时以冲突提示保留展示供用户改为受支持档位或默认；`unknown` 模型展示全部 5 档与未验证透传提示，切换至 `unknown` 模型时保留原档位；旧版服务端省略 `oma_effort` 或模型请求失败时同样不静默清除已有 `effort`。再次点选当前模型不改变已保存档位；换到不含原档位的 `supported` 模型时清除 `effort`。已有 `self`、固定 Agent 版本和固定 Skill 版本会展示并保留。详情页在模型名称旁展示已设置的思考强度。
- MCP Server 与对应 `mcp_toolset` 的添加和删除继续保持原子更新；新增自定义 MCP 只能从当前工作区未删除的 MCP 配置目录中选择，选择时把名称与 URL 复制到新 Agent 版本，不保存目录项 ID。
- 既有 Agent 中不属于当前工作区 MCP 配置目录的历史配置仍可在 Rendered 中回显、保存和移除；管理目录项修改或删除不回写已有 Agent 版本。
- Rendered 不提供新增 Custom Tool 的入口，但继续允许编辑和移除已有 Custom Tool，Raw 往返不丢失其定义。
- Tunnel 也复用 Create 的内联 Channel 配置：多/零
  实时 Channel 的待确认卡片阻止 Save 和切换 Raw；已配置 Channel 只在 Apply 或选择有效建议后原子迁移 server/toolset
  引用，保留既有权限和其他字段，并对已连接 Tunnel 重新发现工具。
- 内置工具回显当前 9 项可选工具，与创建页和 Agent API 合同一致；未显式配置时 `ask_user_question` 默认关闭，用户可以主动开启。Brain 的 `web_search` / `web_fetch` 在 oma-server 执行，外部 Claude Code 的 `WebFetch` 仍按客户端工具处理，不启用 Messages API 的模型服务端同名工具。Rendered 与 Raw 均支持内置 `web_search`；Web 工具域名策略和 Fetch 内容预算保留在配置中。

## 布局与验收

- Edit 与 Create 共用 `880px` 最大宽度、近全高滚动区、`220px + 控件列` 的桌面布局和固定底栏；窄屏回退单列。
- 组件测试覆盖默认 Rendered、Raw YAML/JSON、无改动禁用保存、并发失败保留 Draft、固定引用与模型修饰项保留、
  Tunnel Channel 待确认阻断与原子迁移，以及旧配置回退 Raw。
- 纯函数测试覆盖 Rendered 兼容性判断，避免未来扩展 schema 时误将不可表达的配置带入表单。


## 详情与编辑的视觉约定

- 详情页采用12px元数据、14px正文与区块标题、24px页面标题，以字重和留白建立层级。长标题和描述可换行，窄屏操作区另起一行。
- 详情和快速查看共用AgentToolsSection，按工具卡实际容器宽度切换列布局，32rem以下说明另起一行，权限标签右对齐；不按浏览器宽度强迫窄侧栏使用三列。
- 工具卡保留原有圆角，以0.5px内侧轮廓避免裁切；局部结构边界和中性键盘焦点均为0.5px。箭头保留220ms ease-out、颜色150ms，减少动态效果时取消过渡。
- 关联会话表格保留可读列宽，名称列显式保留200px，横向滚动只发生在表格容器中，不让固定列挤出零宽度名称列。
- Raw模式由外层提供唯一“Agent配置”标题，共享原始编辑器只提供格式选择、复制和代码编辑；Create与Edit同时适用。
- 本批真实样本覆盖配置、工具、版本菜单、关联会话、部署空状态、编辑Rendered/Raw和快速查看的桌面明暗及390px浅色。没有保存、刷新MCP目录或运行资源；非空技能/部署、错误/权限、英文和原生缩放仍待验收。
