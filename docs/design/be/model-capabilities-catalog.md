# 模型能力目录

## 背景

Provider 模型条目（`llm_providers.models[]`）从上游加入时必须有 ID，能力值可能缺失。Brain 对缺失的 `context_window`、`max_output_tokens` 回退到平台默认 262144 / 32768，对缺失的 `input_modalities` 按纯文本处理。这会截断高输出模型（如 `glm-5.3` 只能输出 32768），也让视觉模型的图片附件变为文本占位。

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

Provider 条目上任一容量有值时，两个容量都不从目录补，缺的那个交给 Brain 平台默认，与引入目录前一致；两个容量都为空时才同时取目录的两个值，目录条目中缺省的容量同样落到平台默认。这样目录值不会与 Provider 上的单个容量拼成未经验证的组合。同一次解析内，同一 Provider 的同一上游模型的完整 ID 与裸 ID 复用同一份结果。模型发现返回模型 ID 和可用的能力值。创建 Provider、修改模型目录或同步时，服务端为新加入的模型保存目录里已有的推荐值。手填字段优先，缺少的容量只有与另一项兼容时才采用推荐值。已有模型不回填，无法匹配推荐值时在运行时使用平台默认。

解析发生在 `llmproviders.Catalog.RuntimeModels`，按 Provider 条目的上游模型 ID（如 `glm-5.3`，不是 `glm/glm-5.3`）精确匹配，不做前缀或模糊匹配；日期后缀和网关别名需要显式列出。结果不回写数据库：目录或外部文件更新后，未单独配置的字段在下一轮 `session_context` 刷新时生效，已保存的值不受影响。Brain 会按原生压缩策略限制自动生成预算，模型声明的上限和手填值仍保存在目录中。

`image_input` 图片预算属于平台保守策略，不进入目录。代码不内置目录数据，未配置 `llm_model_capabilities_file` 时目录为空：已有 Provider 连接的已保存值不变；升级后从内置模板新建的连接不再带能力数值，需挂载能力目录才能延续旧模板的容量与图片支持；部署方自定义模板中的旧能力字段需迁入目录文件。

## 从网关模型列表读取能力

在现有 `optional.yaml` 中，按网关的基础地址配置字段映射。匹配使用协议、主机、端口和网关路径前缀。配置和请求各自从原始地址去掉末尾斜杠，再去掉一层 `/v1` 或完整协议请求后缀。匹配规则和构造模型列表请求共用同一个路径前缀。例如 `/tenant/v1/v1` 保留 `/tenant/v1` 前缀。使用供应商预设或手填同一地址都能命中。服务启动时读取配置。

```yaml
llm_providers:
  model_list_capabilities:
    - base_url: https://gateway.example.com
      fields:
        context_window: context_window
        max_output_tokens: max_output_tokens
        input_modalities: input_modalities
    - base_url: https://gateway.example.net
      fields:
        context_window: context_window
        max_output_tokens: max_output_tokens
        input_modalities: input_modalities
```

字段路径相对于 `data[]` 中的单个模型，支持字段名和点分路径，例如 `limits.context`。上下文窗口和最大输出分别读取正的安全整数。即使最大输出等于或大于上下文窗口，也原样保存两项声明值。Brain 根据原生压缩策略调整[自动输出预算](brain-runtime.md#默认输出预算)，不会回写声明值。输入类型从数组里取 `text` 和 `image`。缺失、空值和无效值按缺项处理。网关返回的有效值优先，缺项沿用人工目录推荐值。未匹配规则的网关继续使用目录推荐。

在控制台选中发现的模型时，能力值进入可编辑表单，并随选中的模型保存。服务端同步也会为新加入的模型保存能力值；已存在的模型保留其保存值。

## 文件格式与校验

目录由部署方上传到挂载目录，仓库中的 `config/model-capabilities.example.json` 是初始模板：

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

Kubernetes 中目录文件所在目录须整目录挂载 ConfigMap，不能使用 `subPath`，否则文件不会随 ConfigMap 更新。

## 控制台读取

`GET /api/console/organizations/{orgUuid}/llm_model_capabilities` 返回人工目录 `models`。`models` 未配置时为空数组，接口要求组织可见，与供应商模板读取接口一致。用户可在 Provider 编辑弹窗的模型参数区覆盖推荐值。前端展示推荐值并提交用户填写的值，后端在新增模型时保存缺少的推荐值。

## 与供应商模板的关系

内置 `model-provider-presets.json` 只保留供应商连接信息、模型 ID 与显示名称，能力数值只在本目录维护。部署方自定义模板中的 `context_window`、`max_output_tokens`、`input_modalities` 仍按原规则校验以兼容旧文件，但不再出现在模板读取响应中，也不会随模板创建写入 Provider 条目。

## 测试

- `internal/modelcaps`：校验失败场景（含能力字段显式 `null` 与缺少 `context_window` 的 `max_output_tokens`）、部分字段条目、模板文件有效性、未配置时为空、启动时文件缺失或非法、热加载更新、失败、热更为 `null` 与删除后保留上一份、查询结果相互独立。
- `internal/llmproviders`：`RuntimeModels` 对未收录模型不补值、未配置目录时只保留已保存值、已保存值优先、任一容量已保存时另一容量不取目录值、两个容量都为空时成对取目录值，以及输入类型独立补值。
- `internal/platformapi`：读取接口的组织可见性与目录内容。
- `internal/config`：内置模板不含能力字段，自定义模板的旧能力字段被接受、校验并丢弃。


## 不变量验证

| 范围 | 不变量与验证 |
| --- | --- |
| 运行时目录 | 带 Provider 的完整引用优先。裸 ID 只在唯一匹配时加入索引。设某裸 ID 已处理的不同 Provider 数量为 `n`，索引状态只需记录 `min(n, 2)`，下一条记录仍保持这个关系。空目录是归纳起点。用 Z3 验证归纳步，用 `FuzzRuntimeModelsAgreeWithLookup` 对照逐个查找，覆盖跨 Provider 重名和带斜杠的模型 ID。反例是两个 Provider 各有模型 `x` 和 `p/x` 时，即使裸 ID `p/x` 唯一，也会被 Provider `p` 的完整引用 `p/x` 盖过。 |
| 模型同步 | 依次处理已保存模型和上游模型。对任意已处理前缀，结果顺序等于非空 ID 首次出现的顺序，长度最多为配置上限。初始结果为空，遇到非空、未出现的 ID 且未到上限时才追加，因此该不变量在每步成立。历史数据中同一 ID 有多条保存记录时，位置取第一条，数据取最后一条，保留此前的合并语义。上游不得替换已保存值，重复同步保持结果。由 `FuzzMergeDiscoveredModelsKeepsSavedValues` 检查。 |
| 网关映射 | 配置和请求的等价地址命中同一规则。协议、主机或路径前缀不同的地址独立。旧实现中配置写 `/tenant/v1`、请求用 `/tenant` 会漏匹配。地址规范化和重复规则由 `FuzzModelListRulesMatchCanonicalEndpoint` 检查。索引在匹配时只查一次相同的规范地址。容量和输入类型分别解析，字段无效时不阻断其他字段。输入类型在每步只追加尚未出现的受支持类型，因此输出是上游的受支持类型按首次出现顺序排列，由 `FuzzMappedCapabilitiesAreSafeAndIndependent` 检查。 |
| 保存推荐 | 保留已有条目、手填值和网关返回的容量。仅在从人工目录补齐容量时要求补齐后的输出小于窗口。再次补齐不改变结果。Z3 检查容量和幂等性质，`FuzzNewModelDefaultsPreserveSavedValues` 将其与 Go 实现对照并覆盖输入类型。 |
| 压缩预算 | 网关声明的能力和 Brain 的有效运行预算独立。反例中，网关返回 `W=200000, O=199999`，满足 `O < W`，但只剩 1 token。Brain 复用原生压缩校验选择有效的自动预算。 |

[Z3 模型](model-capabilities-invariants.smt2) 可执行复核。前两项预期为 `unsat`，表示模型中的反例约束无解，最后一项预期为 `sat`，并打印容量反例。该模型验证表中给出的性质，不替代 Go 实现、HTTP 行为和前端保存测试。

```sh
uv run --no-project --with 'z3-solver==5.5.0.0' z3 -smt2 docs/design/be/model-capabilities-invariants.smt2
```


### 运行时目录基准

`BenchmarkRuntimeModels` 衡量从内存 Provider 列表生成完整引用和裸 ID 的目录，包含结果校验。运行 `go test ./internal/llmproviders -run '^$' -bench '^BenchmarkRuntimeModels$' -benchmem` 可复测本地目录构造。
