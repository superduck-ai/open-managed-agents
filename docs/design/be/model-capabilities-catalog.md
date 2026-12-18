# 模型能力目录

## 背景

Provider 模型条目（`llm_providers.models[]`）经「获取模型列表」或「同步模型」加入时只有 ID。Brain 对缺失的 `context_window`、`max_output_tokens` 回退到平台默认 262144 / 32768，对缺失的 `input_modalities` 按纯文本处理。这会截断高输出模型（如 `glm-5.3` 只能输出 32768），也让视觉模型的图片附件变为文本占位。

模型能力目录按上游模型 ID 提供推荐值，在下发给 Brain 前补齐条目未配置的字段。

## 数据来源与优先级

```mermaid
flowchart LR
    Entry[Provider 模型条目] --> Resolve[RuntimeModels 补齐：容量成对、输入类型独立]
    File[llm_model_capabilities_file] --> Store[内存快照]
    Store --> Resolve
    Resolve --> Context[session_context.models]
    Context --> Brain[Brain 平台默认兜底]
    Store --> Console[GET llm_model_capabilities]
```

`context_window` 与 `max_output_tokens` 两个容量成对解析，`input_modalities` 独立解析。每组按以下顺序取值：

1. Provider 模型条目上已保存的值：用户在设置页填写或选择的值，以及 dev-init 等配置写入的值
2. 目录文件中该 ID 的条目
3. Brain 平台默认：262144 / 32768 / `["text"]`

Provider 条目上任一容量有值时，两个容量都不从目录补，缺的那个交给 Brain 平台默认，与引入目录前一致；两个容量都为空时才同时取目录的两个值，目录条目中缺省的容量同样落到平台默认。这样目录值不会与 Provider 上的单个容量拼成未经验证的组合。同一次解析内，同一 Provider 的同一上游模型的完整 ID 与裸 ID 复用同一份结果。「获取模型列表」与「同步模型」只处理模型 ID，不解析上游返回的容量或输入类型，因此上游不会写入或覆盖任何层级。

解析发生在 `llmproviders.Catalog.RuntimeModels` 以及 Cloud Harness Worker 的 `resolveModelConfigWithCapabilities`，按 Provider 条目的上游模型 ID（如 `glm-5.3`，不是 `glm/glm-5.3`）精确匹配，不做前缀或模糊匹配；日期后缀和网关别名需要显式列出。本地 worktree 初始化（`devinit`）在未显式配置 `llm_model_capabilities_file` 且存在仓库模板 `config/model-capabilities.example.json` 时自动将其接入生成配置。结果不回写数据库：目录或外部文件更新后，未单独配置的字段在下一轮 `session_context` 刷新或后续 Worker 回合中生效，已保存的值不受影响。Brain 侧的默认值逻辑不变。

`image_input` 图片预算属于平台保守策略，不进入目录。代码不内置目录数据，未配置 `llm_model_capabilities_file` 时目录为空：已有 Provider 连接的已保存值不变；升级后从内置模板新建的连接不再带能力数值，需挂载能力目录才能延续旧模板的容量与图片支持；部署方自定义模板中的旧能力字段需迁入目录文件。

## 文件格式与校验

目录由部署方上传到挂载目录（线上为 `/data/llmconfig/model-capabilities.json`），仓库中的 `config/model-capabilities.example.json` 是初始模板：

```json
{"version":1,"models":[{"id":"glm-5.3","context_window":1000000,"max_output_tokens":131072,"input_modalities":["text"]}]}
```

- 版本为 1，`models` 为数组，拒绝未知字段，文件不超过 1 MiB。
- ID 非空、无首尾空白、不超过 255 字符，且文件内唯一。
- 能力字段均可选，但 `max_output_tokens` 必须与 `context_window` 一起出现（可单独设置 `context_window`）；容量为正的 JavaScript 安全整数，`max_output_tokens` 必须小于 `context_window`；`input_modalities` 为 `text`/`image` 的非空不重复集合。`efforts` 是按 `messages`、`chat_completions`、`responses` 分列的对象，每一列都是 `low`、`medium`、`high`、`xhigh`、`max` 的非空不重复子集。对象至少要有一列。这些字段可以缺省，但不接受显式 `null`，也不接受旧的档位数组、空对象或未知后端键。
- 目录中的容量组合需满足 Brain 压缩预算（`context_window − max_output_tokens` 需留出足够预算），由目录维护者保证；输出上限占上下文比例过大的条目应省略 `max_output_tokens`。
- `efforts` 与容量独立解析。运行时按 Provider 的 `api_backend` 取出对应列，作为字符串数组交给 Brain，不要求 Provider 条目保存思考强度，也不回写数据库。某个后端没有这一列时，该路由不能设置思考强度，请求也不带该参数。不能用另一个后端的列表填上。

模板的容量和输入类型只收录能在厂商官方文档核实的数值。`efforts` 按接口收录：该档位在该接口返回 200 且响应里能看到思考，同时非法档位会被拒绝。某一档 400 只去掉该档。非法值也返回 200、整条接口失败、或 200 但没有看到思考的档位不写入。无法确认的字段不写，无法确认的条目不加入。单测校验模板始终合法。

## 加载与热更新

`modelcaps.Store` 由 `cmd/oma-server` 在打开数据库前创建，通过 `api.ServerDeps` 注入 code session 服务与控制台路由。

- 配置了 `llm_model_capabilities_file` 时启动阶段读取并校验，文件缺失或非法时服务启动失败；未配置时目录为空，不启动热加载。
- 运行中每 10 秒读取文件并比较 SHA-256，内容变化时校验并原子替换内存快照，记录 Info 日志。
- 读取或校验失败时保留上一份有效目录，记录 Warn 日志；同一错误连续出现只记录一次，恢复后重新计数。文件被删除按读取失败处理。
- 请求路径只读内存快照，不访问文件。

Kubernetes 中目录文件所在目录（线上为 `/data/llmconfig`）须整目录挂载 ConfigMap，不能使用 `subPath`，否则文件不会随 ConfigMap 更新。

## 控制台读取

`GET /api/console/organizations/{orgUuid}/llm_model_capabilities` 返回当前目录 `{"models":[...]}`，未配置时为空数组，要求组织可见，与供应商模板读取接口一致。目录没有编辑入口；用户覆盖只能在 Provider 编辑弹窗的模型参数区完成，前端用该接口展示占位符与输入类型推荐值，不把目录值写入 `models`。

## 与供应商模板的关系

内置 `model-provider-presets.json` 只保留供应商连接信息、模型 ID 与显示名称，能力数值只在本目录维护。部署方自定义模板中的 `context_window`、`max_output_tokens`、`input_modalities` 仍按原规则校验以兼容旧文件，但不再出现在模板读取响应中，也不会随模板创建写入 Provider 条目。

## 测试

- `internal/modelcaps`：校验失败场景（含能力字段显式 `null` 与缺少 `context_window` 的 `max_output_tokens`）、部分字段条目、模板文件有效性、未配置时为空、启动时文件缺失或非法、热加载更新、失败、热更为 `null` 与删除后保留上一份、查询结果相互独立。
- `internal/llmproviders`：`RuntimeModels` 对未收录模型不补值、未配置目录时只保留已保存值、已保存值优先、任一容量已保存时另一容量不取目录值、两个容量都为空时成对取目录值，以及输入类型独立补值。
- `internal/platformapi`：读取接口的组织可见性与目录内容。
- `internal/config`：内置模板不含能力字段，自定义模板的旧能力字段被接受、校验并丢弃。
