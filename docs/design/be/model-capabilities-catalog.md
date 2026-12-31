# 模型能力目录

## 背景

上游模型列表可能只有 ID，也可能返回上下文窗口、最大输出 token 数和输入类型。如果缺少这些信息，高输出模型可能被截断，视觉模型也可能收不到图片。部署方可配置网关字段映射。网关缺项时，先查人工目录，再查 OpenRouter 缓存。

## 数据来源与优先级

| 阶段 | 取值规则 |
| --- | --- |
| 预览和新增 | 按手填值、已映射的网关字段、人工目录、OpenRouter 缓存的顺序逐项补缺。同一端点的完整容量对保留原值。跨来源补单项容量时要求输出小于窗口。 |
| 保存和同步 | 新模型保存可用能力。同步按 ID 追加新模型，并逐项补齐已有模型缺失的窗口、最大输出和输入类型。达到数量上限时仍可补齐，已有值保持不变。 |
| 运行时 | 优先使用已保存值。两个容量都缺失时才从目录成对读取，输入类型独立补齐。仍缺失时，Brain 默认使用 262144、32768 和文本输入。 |

人工目录按上游模型 ID 精确匹配，例如 `glm-5.3`。别名和日期后缀需单独列出。`RuntimeModels` 生成的完整引用和对应的唯一裸 ID 共享结果，若两者重名则完整引用优先。目录更新在下次 `session_context` 刷新时生效，不回写已保存值。

`image_input` 图片预算属于平台保守策略，不进入目录。未配置 `llm_model_capabilities_file` 时人工目录为空，仍可使用 OpenRouter 推荐。部署方可把模板中的旧能力字段迁入人工目录，固定推荐值。

## 从网关模型列表读取能力

服务启动时读取[可选配置](runtime-configuration.md) `optional.yaml`。每个网关配置一条规则，按协议、主机、端口和路径前缀匹配。预设与手填地址使用相同规则。匹配和请求都只移除一层标准后缀，例如 `/tenant/v1/v1/messages` 保留 `/tenant/v1` 前缀。

```yaml
llm_providers:
  model_list_capabilities:
    - base_url: https://gateway.example.com
      fields:
        context_window: context_window
        max_output_tokens: max_output_tokens
        input_modalities: input_modalities
```

字段路径相对于 `data[]` 的单个模型，可用点号访问嵌套字段，如 `limits.context`。容量分别读取正的安全整数，输入类型从数组中提取并去重 `text` 和 `image`。缺失、无效或未映射的字段按缺项处理。

网关声明的最大输出即使达到或超过窗口也原样保存。Brain 按原生压缩策略调整[自动输出预算](brain-runtime.md#默认输出预算)。

## OpenRouter 推荐值

价格仍按原周期拉取完整列表。能力查询复用该列表的模型 ID 索引和 `model-prices.json`，只在发现缺项时触发。查看推荐目录或刷新价格不会发起端点请求。

| 情况 | 行为 |
| --- | --- |
| 已保存值、网关和人工目录合起来能补齐 | 保留已有值，跳过端点查询。 |
| 只缺输入类型 | 从价格列表附带的 `architecture.input_modalities` 读取文本和图片，不查端点。 |
| 仍缺上下文或最大输出 | 预览、同步或新增模型时优先读缓存，后台仅查询命中的公开模型。运行时只在两个容量都未保存时按原规则取推荐容量对。 |
| 模型 ID 未命中或短名有歧义 | 不请求端点，不猜测其他版本。 |

按完整 ID 或唯一短名匹配，保留版本后缀。只向 OpenRouter 发送其公开列表中的完整 ID。每个可写实例在同一轮价格刷新期间对同一个完整 ID 最多查询一次。下一轮价格刷新后，只有再次遇到缺项才会重新查询。后台每批最多处理 64 个模型，同时最多发出 4 个请求，其余模型进入下一批。每批限时为 5 分钟与刷新间隔中的较小值。首次查询时如果还没有缓存，可以稍后再次获取或同步。后台不会回写 Provider。

端点接口为 `/models/{author}/{slug}/endpoints`。从同一端点取 `context_length` 和 `max_completion_tokens`，两者均须为正的安全整数。跳过状态为负的端点。优先取 `tag` 首段与作者相同的端点，其次选支持工具调用且近 30 分钟可用率至少为 90% 的端点。同类端点依次优先更大的窗口、更高的可用率和更小的输出上限。

价格列表附带的输入类型保存在 `sources.openrouter.inputs`，按需取得的容量保存在 `sources.openrouter.recommendations`。兼容旧快照中的输入类型。容量刷新不改动价格版本或拉取时间。查询失败时保留同一完整 ID 最近成功的容量，移出价格列表的模型随刷新移除。只读实例只重载快照。思考强度仍只由人工目录提供。

## 人工目录文件格式与校验

目录由部署方上传到挂载目录，仓库中的 `config/model-capabilities.example.json` 是初始模板：

```json
{"version":1,"models":[{"id":"glm-5.3","context_window":1000000,"max_output_tokens":131072,"input_modalities":["text"]}]}
```

- 版本为 1，`models` 为数组，拒绝未知字段，文件不超过 1 MiB。
- ID 非空、无首尾空白、不超过 255 字符，且文件内唯一。
- 能力字段均可选，但 `max_output_tokens` 必须与 `context_window` 一起出现（可单独设置 `context_window`）；容量为正的 JavaScript 安全整数，`max_output_tokens` 必须小于 `context_window`；`input_modalities` 为 `text`/`image` 的非空不重复集合。`efforts` 是按 `messages`、`chat_completions`、`responses` 分列的对象，每一列都是 `low`、`medium`、`high`、`xhigh`、`max` 的非空不重复子集。对象至少要有一列。这些字段可以缺省，但不接受显式 `null`，也不接受旧的档位数组、空对象或未知后端键。
- `efforts` 与容量独立解析，由 `llmproviders.ResolveModelEffort(upstreamModelID, backend, capabilities)` 统一判定。查找始终使用上游模型 ID 与 Provider `api_backend` 的精确字面匹配，不剥离 `-ptu`、日期或前缀，也不跨后端借用。不要求 Provider 条目保存思考强度，也不回写数据库。
  - 目录中存在对应 `(upstreamModelID, api_backend)` 的非空档位列表时，解析结果为 `supported` 与精确 `levels`：保存 Agent 或会话模型覆盖时仅允许该子集（越界返回 400 `invalid_request_error`，提示 `model.effort is not supported by this model (supported values: ...)`）；运行时将 `levels` 投影到 Brain `session_context.models[id].efforts`；`GET /v1/models` 与 `GET /v1/models/{model_id}` 在顶层扩展字段 `oma_effort` 中返回 `{"status":"supported","levels":[...]}`。
  - 模型未收录、对应后端未配置列、或目录未配置/`nil` 时，解析结果为 `unknown`（透传模式）：保存时允许全部 5 个合法枚举档位（`low`、`medium`、`high`、`xhigh`、`max`）以及省略/`null` 默认值；运行时向 Brain 投影完整的 5 档数组 `["low","medium","high","xhigh","max"]`（永不发 `[]` 或 `null`，保持与已部署 `validateModels` 滚动兼容）；`GET /v1/models` 与 `GET /v1/models/{model_id}` 返回 `oma_effort: {"status":"unknown"}`。控制台直接消费 `/v1/models` 的 `oma_effort`，不再二次请求 `/api/console/.../llm_model_capabilities` 做前端前缀裁剪拼接。

模板的容量和输入类型只收录能在厂商官方文档核实的数值。`efforts` 按接口收录：该档位在该接口返回 200 且响应里能看到思考，同时非法档位会被拒绝。某一档 400 只去掉该档。非法值也返回 200、整条接口失败、或 200 但没有看到思考的档位不写入。无法确认的字段不写，无法确认的条目不加入。单测校验模板始终合法。

## 加载与热更新

`modelcaps.Store` 由 `cmd/oma-server` 在打开数据库前创建，通过 `api.ServerDeps` 注入 code session 服务、agents/sessions/models handler 与控制台路由。

- 配置了 `llm_model_capabilities_file` 时启动阶段读取并校验，文件缺失或非法时服务启动失败；未配置时目录为空，不启动热加载。
- 运行中每 10 秒读取文件并比较 SHA-256，内容变化时校验并原子替换内存快照，记录 Info 日志。
- 读取或校验失败时保留上一份有效目录，记录 Warn 日志；同一错误连续出现只记录一次，恢复后重新计数。文件被删除按读取失败处理。
- 请求路径只读内存快照，不访问文件。

Kubernetes 中目录文件所在目录须整目录挂载 ConfigMap，不能使用 `subPath`，否则文件不会随 ConfigMap 更新。

## 控制台读取

`GET /api/console/organizations/{orgUuid}/llm_model_capabilities` 返回人工目录与 OpenRouter 缓存合并后的 `models`。两处均无记录时返回空数组，接口要求组织可见，与供应商模板读取接口一致。OpenRouter 条目只列完整模型 ID，不重复唯一短名别名。用户可在 Provider 编辑弹窗覆盖推荐值。

## 与供应商模板的关系

内置 `model-provider-presets.json` 只保留供应商连接信息、模型 ID 与显示名称，推荐值由能力目录维护。部署方自定义模板中的 `context_window`、`max_output_tokens`、`input_modalities` 仍按原规则校验以兼容旧文件，但不再出现在模板读取响应中，也不会随模板创建写入 Provider 条目。

## 测试

- `internal/modelcaps`：校验失败场景（含能力字段显式 `null` 与缺少 `context_window` 的 `max_output_tokens`）、部分字段条目、模板文件有效性、未配置时为空、启动时文件缺失或非法、热加载更新、失败、热更为 `null` 与删除后保留上一份、查询结果相互独立。
- `internal/llmproviders`：`ResolveModelEffort` 的精确匹配与 `supported`/`unknown` 解析（不剥离后缀、不跨后端借用、未配置/nil 返回 5 档透传）、`RuntimeModels` 对未收录模型不补容量/模态但始终输出合法非空 `efforts`、已保存值优先、任一容量已保存时另一容量不取目录值、两个容量都为空时成对取目录值，以及输入类型独立补值。
- `internal/agents` / `internal/sessions` / `internal/models` / `internal/codesessions`：`unknown` 模型放行 5 个合法 effort 枚举，`supported` 模型越界返回含 `supported values:` 的 400 错误；`/v1/models` 与 `/v1/models/{model_id}` 在保持 `capabilities: null` 的同时输出 `oma_effort`；`session_context.models` 向 Brain 输出非空 `efforts`。
- `internal/platformapi`：读取接口的组织可见性与目录内容。
- `internal/pricing`：按缺项查询、同轮请求去重、原厂优先、第三方筛选、版本与别名匹配、失败复用、只读重载以及价格与能力独立发布。
- `internal/config`：内置模板不含能力字段，自定义模板的旧能力字段被接受、校验并丢弃。

## 不变量与基准

| 属性测试 | 验证内容 |
| --- | --- |
| `FuzzRuntimeModelsAgreeWithLookup` | 索引与逐个查询一致。完整引用优先，裸 ID 必须唯一。 |
| `FuzzMergeDiscoveredModelsKeepsSavedValues` | 按首次出现顺序合并并限制数量。历史重复 ID 保留末条数据，反复同步结果不变。 |
| `FuzzModelListRulesMatchCanonicalEndpoint` | 等价地址命中同一规则，协议、主机和路径前缀不同的网关互相隔离。 |
| `FuzzMappedCapabilitiesAreSafeAndIndependent` | 无效字段不影响其他字段，未映射的网关在字段解析阶段只提供 ID，之后仍可查推荐值。 |
| `FuzzNewModelDefaultsPreserveSavedValues` | 补值保留已有条目和手填值，重复应用结果不变。 |

[Z3 模型](model-capabilities-invariants.smt2) 的三个预期结果依次为 `unsat`、`unsat`、`sat`。前两项验证补值规则与裸 ID 唯一性，最后一项给出压缩空间不足的反例，窗口 200000、输出 199999 时只剩 1 token。

```sh
uv run --no-project --with 'z3-solver==5.5.0.0' z3 -smt2 docs/design/be/model-capabilities-invariants.smt2
go test ./internal/llmproviders -run '^$' -bench '^BenchmarkRuntimeModels$' -benchmem
```
