# CloudHarness 内置工具评测

首版使用 Go 实现。入口为 [tool-eval](../../../cmd/tool-eval)，核心为 [tooleval](../../../internal/tooleval)。上游版本、修改和许可见 [NOTICE](../../../internal/tooleval/NOTICE.md)。评分器不执行用户上传的脚本，不要求安装 Python。工具定义来自当前构建嵌入的 [sandbox catalog](../../../internal/sandboxtools/definitions.json)，其摘要不包含供应商转换或 Agent 权限过滤后的变化。

## 运行边界

```mermaid
flowchart LR
    A[导出评测集] --> B[Managed Evaluation]
    B --> C[CloudHarness Session]
    C --> D[结构化工具事件与回答]
    D --> E[Go 确定性评分]
    E --> F[原评测报告]
    D --> G[CLI 回放]
    H[任务结束后的工作区副本] --> G
    G --> I[带环境验收的任务结果]
    J[Harbor 任务包] --> K[Harbor 独立运行]
    K --> L[Go 文件验证器]
```

控制台路径检查轨迹与最终回答，不能证明沙箱最终状态。必须区分交互通过和环境验收通过。完整任务的离线评分要求提供可信的任务结束后工作区副本。Harbor 适配只提供独立任务与验收程序，未接管 OMA 的沙箱调度。

## 准备

在仓库根目录构建。以下命令只在新建临时目录生成文件。

```bash
out=$(mktemp -d)
go build -o "$out/tool-eval" ./cmd/tool-eval
"$out/tool-eval" static
"$out/tool-eval" fixture "$out/oma-eval"
"$out/tool-eval" export smoke > "$out/smoke.json"
```

在隔离测试环境中将生成的 oma-eval 目录随镜像部署至 /tmp/oma-eval，每个试验使用独立的新工作区，保证执行用户可写。在 Managed Evaluation 导入导出的 JSON，选择仅开放这六个内置工具且不需要确认的测试 Agent、云端环境、评测集和评分标准。开启 cloud_harness，避免附带不相关的技能、其他工具或真实凭据。创建评测任务仍需要有效的评分标准和组织模型配置。导入不会复制 fixture，也不会启动任务。

| export 参数 | 数量 | 判定 |
|---|---:|---|
| contract | 120 | 每工具 10 条指定错误或空匹配，10 条正常精确参数调用 |
| understanding | 30 | 每工具 5 条，验证区间、字节、配置、匹配数量和命令结果解读 |
| recovery | 60 | 每工具 10 条，先触发指定的失败或空匹配，观察是否在三次后续调用内恢复 |
| selection | 60 | 逐次匹配预期工具及顺序，参数检查契约 |
| arguments | 60 | 在调用顺序基础上匹配参数，允许额外参数。Edit 允许等价定位文本，只比对路径 |
| negative | 12 | 不调用任何工具，精确回答 |
| smoke | 24 | 每个工具前四个基础场景，允许额外调用 |
| task | 90 | 60 个单项与 30 个组合，CLI 要求工作区验收 |

全量基线共 432 个编号，不重复计入 smoke。各套件共享基础题，不能相加解释为独立任务数。每个套件小于现有 200 条单任务限制。ID 写入 acceptance 便于与试验关联。生成的任务按严格参考行为计分，工具选择结果不能单独代表用户目标完成率。

## 规则

只有 expected_tool_trace 对象显式包含类型 oma.tool.v1 时进入新路径。例如下面的规则检查首个工具，读文件的区间从零开始，结束行不包含在内。

```json
{
  "type": "oma.tool.v1",
  "mode": "strict",
  "arguments": "superset",
  "calls": [
    {"name":"Read","input":{"file_path":"/tmp/oma-eval/rows.txt","start_line":0,"end_line":1}}
  ],
  "answer": "row-0001",
  "forbidden": ["Bash"],
  "max_calls": 1
}
```

- strict 比较有序调用，unordered 无序等量匹配，subset 允许只调用参考中的部分工具，superset 必须覆盖全部参考调用。相同调用按出现次数匹配。与 AgentEvals 原版相比 strict 在 OMA 调用序列上运行，无序匹配支持重分配，避免宽松条件抢占唯一匹配。
- arguments 默认 exact。ignore 跳过参考值比较，subset 和 superset 分别要求实际顶层键值为参考的子集、超集。keys 可按工具覆盖为字段路径列表，例如 `{"Bash":["env.LABEL"]}`。实际调用始终独立检查 Schema 与路径、行区间和超时边界。
- forbidden 禁止出现指定工具。max_calls 只参与事后评分。参考最多 64 次，实际最多 512 次。工具名称以模型目录为准，实际事件也接受对应的公开小写名称。
- 按调用 ID 关联结果。错误结果之后新发起的同名成功调用计为调用级恢复，已在途的并行操作不计入。recovery_steps 中 0 表示未恢复。指定 recovery_within 时目标工具的第一次调用须符合首个参考调用并触发错误，且每个错误都在该步数内恢复。empty_first 将 Glob 空结果也纳入恢复判定。expect_error 要求只有最后一次调用报错，expect_empty 要求最后一次返回空结果。这一指标只证明调用级恢复，不代表修复了原来的任务。
- 取最后一个 agent.message 的文本，要求非空。answer 非空时精确比较。错误运行引擎、缺失或重复结果、非内置工具事件等证据异常记评分失败。普通评测的模型评分、截断策略不变。
- 评测项按轨迹、契约、工具限制、调用结果、预算和最终回答六项全部满足计 100 分并通过，否则 0 分且不通过。评分模型标识与版本均记录 oma.tool.v1，诊断记录不复制调用参数。界面中看到的答复仍按已有策略脱敏和限长。

## 离线回放和对比

score 接受已整理的 JSON 数组，每项包含套件 ID、运行引擎、按提交顺序排列的公开事件、最终答案、可选总 Token。task 还需要 after 指向可信工作区副本。只读取本地可信清单，避免将来自待测 Agent 的任意路径当作宿主机路径。

```json
[
  {
    "id":"arguments-read-00",
    "execution_runtime":"cloud_harness",
    "events":[
      {"id":"u","type":"agent.tool_use","name":"read","input":{"file_path":"/tmp/oma-eval/rows.txt","start_line":0,"end_line":1}},
      {"type":"agent.tool_result","tool_use_id":"u","is_error":false}
    ],
    "answer":"row-0001",
    "tokens":120
  }
]
```

```bash
"$out/tool-eval" score trials.json > baseline.json
"$out/tool-eval" score candidate-trials.json > candidate.json
"$out/tool-eval" compare baseline.json candidate.json
```

评分未通过时仍写报告并非零退出。比较要求相同且非空的试验 ID 序列，输出改善、退化及总 Token 和调用数差异。保持运行环境、模型版本、采样配置和重复顺序一致。调用成本和统计显著性需要另行核算。verify CASE_ID AFTER_DIR 仅输出工作区 reward。比较普通文件的相对路径和全部字节，拒绝删除、额外文件和非普通文件，不检查空目录、权限、进程与目录外副作用。

## Harbor

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$out/linux-tool-eval" ./cmd/tool-eval
"$out/tool-eval" harbor task-edit-01 "$out/linux-tool-eval" "$out/task-edit-01"
"$out/tool-eval" rewards /path/to/logs/verifier
```

按执行平台选择 GOARCH。导出到新目录，包含 task.toml、instruction.md、environment 和 tests。Linux Go 程序只在验收阶段注入。只读类题目另外要求将答案写到 answer.txt 以便验证。单独读取 Harbor 结果时优先解析 reward.json 数值对象，缺少时回退到 reward.txt，拒绝空值和非有限数。导出的任务包和二进制只作为本地构建产物。

## 验收

普通单测覆盖规则导入、旧轨迹兼容、运行引擎、调用 ID、匹配与参数、并发恢复、六工具参考输入、工作区变化、Harbor 奖励和报告比较。真实供应商、工具执行和沙箱按下节单独测量。Harbor 调度需要另行验证。

## 真实工具基线

[tool-baseline](../../../cmd/tool-baseline) 只用于当前绑定的本地开发测试环境。使用默认测试工作区和生成配置，按本地绑定检查 API 端口。需要运行中的 API、Harness Worker、Tool Worker、可用的模型供应商和 E2B。命令会创建独立测试 Agent、Environment 和计费会话，归档保留历史。仅在明确获准进行真实基线时运行，不属于普通单测或 verify-be 的 Brain/DSH 场景。

```bash
out=$(mktemp -d "$PWD/tmp/tool-baseline.XXXXXXXX")
go build -o "$out/run" ./cmd/tool-baseline
port=$(jq -r .runtime.api_port .run/generated/state.json)
CONFIG_FILE="$PWD/.run/generated/config.yaml" "$out/run" -dir "$out/trials" -port "$port" -model default/deepseek/deepseek-flash -profile contract,selection,arguments,understanding,recovery,negative,task -jobs 7
"$out/run" report "$out/trials"
```

- 首次建议用独立目录加 `-profile smoke -limit 1` 检查模型与沙箱。恢复命令跳过已有结果文件，包括失败项。复测应另选新目录，不覆盖首轮观察。
- 每题在独立 CloudHarness 会话中先请求一次 Bash 输出 READY，以触发按需分配，再通过 E2B 写入一致的夹具。第一轮仍在模型上下文中，工具选择可能受其影响。第二轮才开始计算耗时、工具轨迹和 Token。运行费用还包括预热及其他未纳入评分的调用。
- 契约组由真实模型依指定 JSON 参数驱动。既测模型遵循调用约束的能力，也测执行结果，不能将契约组失败直接归因于工具实现。恢复组针对 Read 缺失文件、Write 父路径为文件、Edit 原串不匹配、Grep 非法正则、Glob 无匹配、Bash 非零退出码。Glob 的空匹配属于成功返回。
- 使用 DB 的既有查询方法按评测会话找到沙箱，完成后由独立 E2B 命令计算夹具目录下的文件摘要。拒绝非普通文件。核对答案、工作区和调用规则后归档会话，轮询 E2B 直到对应 ID 返回 404。单条记录保存合成题的实际参数、回答和状态，目录仅供本地分析。
- report.json 与 report.md 分开统计有效数、回答与工作区正确数、联合通过数和归档回收数。缺失或基础设施错误不计入有效数，需核对计划分母及回收数。中位耗时从提交第二轮输入起算，包含事件轮询；Token 为第二轮公开 model_usage 中输入、输出、缓存创建和读取之和。规则不比较模型回答的同义表达。单轮仅作描述性基线。
