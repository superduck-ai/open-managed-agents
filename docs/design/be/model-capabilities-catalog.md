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
3. 鲸云网关使用 OpenRouter 快照推荐的容量对和输入类型
4. Brain 平台默认：262144 / 32768 / `["text"]`

Provider 条目上任一容量有值时，两个容量都不从目录补，缺的那个交给 Brain 平台默认，与引入目录前一致；两个容量都为空时才同时取目录的两个值，目录条目中缺省的容量同样落到平台默认。这样目录值不会与 Provider 上的单个容量拼成未经验证的组合。同一次解析内，同一 Provider 的同一上游模型的完整 ID 与裸 ID 复用同一份结果。模型发现返回模型 ID 和可用的能力值。创建 Provider、修改模型目录或同步时，服务端为新加入的模型保存目录里已有的推荐值。手填字段优先，缺少的容量只有与另一项兼容时才采用推荐值。已有模型不回填，无法匹配推荐值时在运行时使用平台默认。

解析发生在 `llmproviders.Catalog.RuntimeModels`，按 Provider 条目的上游模型 ID（如 `glm-5.3`，不是 `glm/glm-5.3`）精确匹配，不做前缀或模糊匹配；日期后缀和网关别名需要显式列出。结果不回写数据库：目录或外部文件更新后，未单独配置的字段在下一轮 `session_context` 刷新时生效，已保存的值不受影响。Brain 会按原生压缩策略限制自动生成预算，模型声明的上限和手填值仍保存在目录中。

`image_input` 图片预算属于平台保守策略，不进入目录。代码不内置目录数据，未配置 `llm_model_capabilities_file` 时目录为空：已有 Provider 连接的已保存值不变；升级后从内置模板新建的连接不再带能力数值，需挂载能力目录才能延续旧模板的容量与图片支持；部署方自定义模板中的旧能力字段需迁入目录文件。

## 从网关模型列表读取能力

在现有 `oma-optional-config` 的 `data.optional.yaml` 中，按网关的基础地址配置字段映射。匹配使用协议、主机、端口和网关路径前缀。配置与请求先按同一规则去掉末尾斜杠、`/v1` 或完整协议请求后缀，保留网关路径前缀。使用供应商预设或手填同一地址都能命中。服务启动时读取配置。

```yaml
llm_providers:
  model_list_capabilities:
    - base_url: https://narrows.seewo.com
      fields:
        context_window: context_window
        max_output_tokens: max_output_tokens
        input_modalities: input_modalities
    - base_url: https://narrows-gateway.test.seewo.com
      fields:
        context_window: context_window
        max_output_tokens: max_output_tokens
        input_modalities: input_modalities
```

字段路径相对于 `data[]` 中的单个模型，支持字段名和点分路径，例如 `limits.context`。容量读取正的安全整数，输入类型从数组里取 `text` 和 `image`。缺失、空值和无效值按缺项处理。网关返回的有效值优先，缺项沿用人工目录和适用的 OpenRouter 推荐值。未匹配规则的网关继续使用目录推荐。

在控制台选中发现的模型时，能力值进入可编辑表单，并随选中的模型保存。服务端同步也会为新加入的模型保存能力值；已存在的模型保留其保存值。

## 鲸云容量兜底

自动容量只作用于 HTTPS 主机名精确为 `narrows-gateway.test.seewo.com` 的 Provider。后台复用现有鲸云和 OpenRouter 价格目录。鲸云模型 ID 必须命中 OpenRouter 的完整 ID 或唯一短名，保留版本后缀，歧义或缺失时交给平台默认值。请求路径只读现有内存快照。推荐值在添加模型时写入 Provider 条目，不需要新增配置文件。

后台先选同版本原厂端点，使用端点 `tag` 的供应商标识与 OpenRouter 模型作者比对。缺少可用的原厂容量时，第三方端点需支持工具调用且最近可用率至少为 90%。在同类端点里优先选择上下文更大、可用率更高的端点。同等条件下优先选择预留更多输入空间的一组容量。使用所选端点的完整输出上限，并跳过无法为 Brain 留出 65536 token 压缩预留的组合。一次读取失败保留该模型同版本最近一次成功的容量。

输入类型独立读取同一 OpenRouter 模型 ID 的 `architecture.input_modalities`，取其中的 `text` 与 `image`。控制台和 Brain 共用快照中的推荐值，Provider 条目和人工目录中的显式输入类型依次优先。端点无法提供容量时仍可使用模型列表中的输入类型。

## 文件格式与校验

目录由部署方上传到挂载目录（线上为 `/data/llmconfig/model-capabilities.json`），仓库中的 `config/model-capabilities.example.json` 是初始模板：

```json
{"version":1,"models":[{"id":"glm-5.3","context_window":1000000,"max_output_tokens":131072,"input_modalities":["text"]}]}
```

- 版本为 1，`models` 为数组，拒绝未知字段，文件不超过 1 MiB。
- ID 非空、无首尾空白、不超过 255 字符，且文件内唯一。
- 三个能力字段均可选，但 `max_output_tokens` 必须与 `context_window` 一起出现（可单独设置 `context_window`）；容量为正的 JavaScript 安全整数，`max_output_tokens` 必须小于 `context_window`；`input_modalities` 为 `text`/`image` 的非空不重复集合；三个能力字段可以缺省，但不接受显式 `null`。
- 目录中的容量组合需满足 Brain 压缩预算（`context_window − max_output_tokens` 需留出足够预算），由目录维护者保证；输出上限占上下文比例过大的条目应省略 `max_output_tokens`。

模板只收录能在厂商官方文档核实的数值；无法确认的字段不写，无法确认的条目不加入。单测校验模板始终合法。

## 加载与热更新

`modelcaps.Store` 由 `cmd/oma-server` 在打开数据库前创建，通过 `api.ServerDeps` 注入 code session 服务与控制台路由。

- 配置了 `llm_model_capabilities_file` 时启动阶段读取并校验，文件缺失或非法时服务启动失败；未配置时目录为空，不启动热加载。
- 运行中每 10 秒读取文件并比较 SHA-256，内容变化时校验并原子替换内存快照，记录 Info 日志。
- 读取或校验失败时保留上一份有效目录，记录 Warn 日志；同一错误连续出现只记录一次，恢复后重新计数。文件被删除按读取失败处理。
- 请求路径只读内存快照，不访问文件。

Kubernetes 中目录文件所在目录（线上为 `/data/llmconfig`）须整目录挂载 ConfigMap，不能使用 `subPath`，否则文件不会随 ConfigMap 更新。

## 控制台读取

`GET /api/console/organizations/{orgUuid}/llm_model_capabilities` 返回人工目录 `models` 和可选的 `models_by_host`。后者按 HTTPS 主机名提供鲸云模型的推荐值，其中已应用人工目录的优先级。`models` 未配置时为空数组，接口要求组织可见，与供应商模板读取接口一致。用户可在 Provider 编辑弹窗的模型参数区覆盖推荐值。前端展示推荐值并提交用户填写的值，后端在新增模型时保存缺少的推荐值。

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
| 保存推荐 | 已有条目和新条目的手填字段保留。有效的部分容量经补齐仍有效，且再次补齐不改变结果。Z3 检查容量和幂等性质，`FuzzNewModelDefaultsPreserveSavedValues` 将其与 Go 实现对照并覆盖输入类型。 |
| OpenRouter 端点与缓存 | 只用同一合格端点的两个容量值。按原厂、上下文、可用率和剩余输入空间组成的字典序选出最大项。每次遍历后保留已检查的合格前缀里的最大项，完全平局保留第一次出现的端点。缓存只复用当前精确匹配版本的安全容量。发布先构造新索引，再原子替换快照；已发布索引只读，旧读者仍看到先前的索引。对应 `FuzzCapacityEndpointSelectsBestEligiblePair` 和 `FuzzNarrowsSnapshotRejectsStaleOrUnsafeCapacity`。65,536 token 预留只适用于 OpenRouter 端点筛选。反例中，网关可返回 `W=200000, O=199999`，满足 `O < W`，但只剩 1 token。 |

[Z3 模型](model-capabilities-invariants.smt2) 可执行复核。前三项预期为 `unsat`，表示模型中的反例约束无解，最后一项预期为 `sat`，并打印容量反例。该模型验证表中给出的性质，不替代 Go 实现、HTTP 行为和前端保存测试。

```sh
uv run --no-project --with 'z3-solver==5.5.0.0' z3 -smt2 docs/design/be/model-capabilities-invariants.smt2
```


### 运行时目录基准

`BenchmarkRuntimeModels` 衡量从内存 Provider 列表生成完整引用和裸 ID 的目录，包含模型名称查询结果校验。下表在 Apple M5 上用同一测试数据交替运行改动前后各五次，记录中位数和范围。

| Provider × 模型数 | 改动前 | 改动后 | 中位数提速 |
| --- | ---: | ---: | ---: |
| 1 × 72 | 71.7 µs（70.1–163.8） | 9.60 µs（8.67–11.8） | 7.5 倍 |
| 10 × 100 | 4.29 ms（4.16–5.12） | 0.129 ms（0.127–0.157） | 33 倍 |
| 40 × 100 | 59.2 ms（54.4–60.4） | 0.587 ms（0.569–0.720） | 101 倍 |

逐个查找会重复构造 ID 列表和扫描 Provider，新实现随模型数线性建索引。该基准只衡量本地目录构造，不包含数据库、网关网络请求或模型调用耗时。
