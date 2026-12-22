# 模型能力目录

## 背景

上游模型列表可能只有 ID，也可能返回上下文窗口、最大输出 token 数和输入类型。如果缺少这些信息，高输出模型可能被截断，视觉模型也可能收不到图片。部署方可配置网关字段映射，并用人工目录补齐缺项。

## 数据来源与优先级

| 阶段 | 取值规则 |
| --- | --- |
| 预览和新增 | 手填值优先，其次是已映射的网关字段，最后用人工目录补缺。用目录补齐容量时，若两项都有值，最大输出必须小于窗口。 |
| 保存和同步 | 新模型保存可用能力。同步按 ID 追加新模型，并逐项补齐已有模型缺失的窗口、最大输出和输入类型。达到数量上限时仍可补齐，已有值保持不变。 |
| 运行时 | 优先使用已保存值。两个容量都缺失时才从目录成对读取，输入类型独立补齐。仍缺失时，Brain 默认使用 262144、32768 和文本输入。 |

目录按上游模型 ID 精确匹配，例如 `glm-5.3`。别名和日期后缀需单独列出。`RuntimeModels` 生成的完整引用和对应的唯一裸 ID 共享结果，若两者重名则完整引用优先。目录更新在下次 `session_context` 刷新时生效，不回写已保存值。

`image_input` 图片预算属于平台保守策略，不进入目录。代码不内置目录数据，未配置 `llm_model_capabilities_file` 时目录为空：已有 Provider 连接的已保存值不变；升级后从内置模板新建的连接不再带能力数值，需挂载能力目录才能延续旧模板的容量与图片支持；部署方自定义模板中的旧能力字段需迁入目录文件。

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

## 文件格式与校验

目录由部署方上传到挂载目录，仓库中的 `config/model-capabilities.example.json` 是初始模板：

```json
{"version":1,"models":[{"id":"glm-5.3","context_window":1000000,"max_output_tokens":131072,"input_modalities":["text"]}]}
```

- 版本为 1，`models` 为数组，拒绝未知字段，文件不超过 1 MiB。
- ID 非空、无首尾空白、不超过 255 字符，且文件内唯一。
- 能力字段均可选，但 `max_output_tokens` 必须与 `context_window` 一起出现（可单独设置 `context_window`）；容量为正的 JavaScript 安全整数，`max_output_tokens` 必须小于 `context_window`；`input_modalities` 为 `text`/`image` 的非空不重复集合。`efforts` 是按 `messages`、`chat_completions`、`responses` 分列的对象，每一列都是 `low`、`medium`、`high`、`xhigh`、`max` 的非空不重复子集。对象至少要有一列。这些字段可以缺省，但不接受显式 `null`，也不接受旧的档位数组、空对象或未知后端键。
- `efforts` 与容量独立解析。运行时按 Provider 的 `api_backend` 取出对应列，作为字符串数组交给 Brain，不要求 Provider 条目保存思考强度，也不回写数据库。某个后端没有这一列时，该路由不能设置思考强度，请求也不带该参数。不能用另一个后端的列表填上。

模板的容量和输入类型只收录能在厂商官方文档核实的数值。`efforts` 按接口收录：该档位在该接口返回 200 且响应里能看到思考，同时非法档位会被拒绝。某一档 400 只去掉该档。非法值也返回 200、整条接口失败、或 200 但没有看到思考的档位不写入。无法确认的字段不写，无法确认的条目不加入。单测校验模板始终合法。

## 加载与热更新

`modelcaps.Store` 由 `cmd/oma-server` 在打开数据库前创建，通过 `api.ServerDeps` 注入 code session 服务与控制台路由。

- 配置了 `llm_model_capabilities_file` 时启动阶段读取并校验，文件缺失或非法时服务启动失败；未配置时目录为空，不启动热加载。
- 运行中每 10 秒读取文件并比较 SHA-256，内容变化时校验并原子替换内存快照，记录 Info 日志。
- 读取或校验失败时保留上一份有效目录，记录 Warn 日志；同一错误连续出现只记录一次，恢复后重新计数。文件被删除按读取失败处理。
- 请求路径只读内存快照，不访问文件。

Kubernetes 中目录文件所在目录须整目录挂载 ConfigMap，不能使用 `subPath`，否则文件不会随 ConfigMap 更新。

## 控制台读取

`GET /api/console/organizations/{orgUuid}/llm_model_capabilities` 返回人工目录 `models`。`models` 未配置时为空数组，接口要求组织可见，与供应商模板读取接口一致。用户可在 Provider 编辑弹窗覆盖推荐值。

## 与供应商模板的关系

内置 `model-provider-presets.json` 只保留供应商连接信息、模型 ID 与显示名称，推荐值由能力目录维护。部署方自定义模板中的 `context_window`、`max_output_tokens`、`input_modalities` 仍按原规则校验以兼容旧文件，但不再出现在模板读取响应中，也不会随模板创建写入 Provider 条目。

## 测试

- `internal/modelcaps`：校验失败场景（含能力字段显式 `null` 与缺少 `context_window` 的 `max_output_tokens`）、部分字段条目、模板文件有效性、未配置时为空、启动时文件缺失或非法、热加载更新、失败、热更为 `null` 与删除后保留上一份、查询结果相互独立。
- `internal/llmproviders`：`RuntimeModels` 对未收录模型不补值、未配置目录时只保留已保存值、已保存值优先、任一容量已保存时另一容量不取目录值、两个容量都为空时成对取目录值，以及输入类型独立补值。
- `internal/platformapi`：读取接口的组织可见性与目录内容。
- `internal/config`：内置模板不含能力字段，自定义模板的旧能力字段被接受、校验并丢弃。

## 不变量与基准

| 属性测试 | 验证内容 |
| --- | --- |
| `FuzzRuntimeModelsAgreeWithLookup` | 索引与逐个查询一致。完整引用优先，裸 ID 必须唯一。 |
| `FuzzMergeDiscoveredModelsKeepsSavedValues` | 按首次出现顺序合并并限制数量。历史重复 ID 保留末条数据，反复同步结果不变。 |
| `FuzzModelListRulesMatchCanonicalEndpoint` | 等价地址命中同一规则，协议、主机和路径前缀不同的网关互相隔离。 |
| `FuzzMappedCapabilitiesAreSafeAndIndependent` | 无效字段不影响其他字段，未映射的网关只返回 ID。 |
| `FuzzNewModelDefaultsPreserveSavedValues` | 补值保留已有条目和手填值，重复应用结果不变。 |

[Z3 模型](model-capabilities-invariants.smt2) 的三个预期结果依次为 `unsat`、`unsat`、`sat`。前两项验证补值规则与裸 ID 唯一性，最后一项给出压缩空间不足的反例，窗口 200000、输出 199999 时只剩 1 token。

```sh
uv run --no-project --with 'z3-solver==5.5.0.0' z3 -smt2 docs/design/be/model-capabilities-invariants.smt2
go test ./internal/llmproviders -run '^$' -bench '^BenchmarkRuntimeModels$' -benchmem
```
