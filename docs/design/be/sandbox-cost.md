# 沙箱成本

2026-12-09，2026-12-16 更新数据源边界与迟到修正。沙箱（CubeSandbox，经 e2b-router 接入）的基础设施成本由外部数据源计量和定价，OMA 只读取。当前唯一的数据源是 e2b-router 的租户费用 API，合同以 `psdcloud-mono/e2b-router/api/billing.openapi.yaml` 为准，适配器只用到其中两个接口：

| 接口 | 用途 |
| --- | --- |
| `POST /billing/v1/sandboxes/cost:batchGet` | 会话详情实时读取该会话沙箱的累计金额 |
| `POST /billing/v1/cost:query` | 定时把按日、按 `session_uuid` 标签分组的金额镜像到本地 |

## 数据源契约

OMA 对任何沙箱成本数据源的要求如下，e2b-router 适配器负责把 router 的协议翻译成这些语义：

- **可归属**：实时费用按 provider 沙箱外部 ID（`environment_sandboxes.provider_sandbox_id`）返回，OMA 在本地把沙箱归属到会话并求和；数据源不需要认识 OMA 会话。日费用必须能按会话归属，e2b-router 通过运维声明的 `session_uuid` 成本分摊标签实现。
- **延迟与 provisional**：数值可能是估算（仍在运行或当日未定稿）。`provisional` 只表达“当前值是不是估算”。
- **迟到修正窗口**：即使远端已定稿，迟到记录仍可能在一段时间内修正金额。数据源给出“何时之后不再变化”（实时）与“需要回读多久”（日费用），这与 `provisional` 是两个独立维度，不能互推。
- **原币种**：金额按数据源返回的币种保存与展示，不做汇率换算，不同币种不相加。
- **缺失 ≠ 0**：数据源明确找不到的沙箱不当作 0。会话仍对已找到的沙箱求和，但整体标为 `provisional`；所有沙箱都找不到时省略字段。每次加载只记一条 Warn 汇总（`sessions`、`missing` 计数），不逐沙箱打日志。

## 能力与包边界

`internal/sandboxcost` 用 OMA 领域词汇定义两个独立能力，数据源按自己能提供的数据实现其中之一或全部：

| 能力 | 签名 | 职责 |
| --- | --- | --- |
| `CurrentCostSource` | `CurrentCosts(ctx, externalIDs) (CurrentCosts, error)` | 按沙箱外部 ID 返回当前观测值：`Amount`、`Currency`、`Provisional`、`AsOf`、`StableAfter`（零值表示仍会变化），以及明确找不到的 `Missing` |
| `DailyCostSource` | `CorrectionWindow() time.Duration`；`DailyCosts(ctx, TimeWindow) (DailyCosts, error)` | 返回窗口内的会话×UTC 日费用与整体 `AsOf`；`CorrectionWindow` 告诉同步器需要回读多久 |

限流用 `sandboxcost.RateLimitedError{RetryAfter}` 表达，同步 worker 据此 `JobSnooze`。

```mermaid
flowchart LR
    Main[cmd/oma-server<br/>newSandboxCost] --> Adapter[internal/e2bbilling<br/>Source]
    Main --> App[internal/sandboxcost<br/>SessionCosts / Syncer]
    Adapter -->|实现 CurrentCostSource / DailyCostSource<br/>返回 RateLimitedError| App
    App --> DB[internal/db]
    Sessions[internal/sessions] --> App
```

- `internal/e2bbilling` 独占 router 细节：HTTP 客户端与 `X-API-Key`、batchGet 100 个一批、`cost:query` 的 DAILY/UTC/`TAG session_uuid`/`cost` 查询与翻页、单页超时、`tag:session_uuid` 为 null 或非 UUID 的行过滤、429 映射、响应 DTO（不导出）、由 `late_days` 推出的修正窗口。
- `internal/sandboxcost` 保留缓存、singleflight、超时降级、会话归属与求和、缺失处理、River 同步调度与写库；它不导入 `e2bbilling`（`go list -deps ./internal/sandboxcost` 不含该包）。
- 组装层按 `sandbox_cost.source` 构造适配器，同一个 `e2bbilling.Source` 同时注入两个能力。

## 口径

- 沙箱成本是独立分项。它不计入 `usage.list_cost`、会话预算、成本页"总费用"，也不与 `runtime_cost` 相加。
- 金额按 e2b-router 返回的原币种保存和展示（通常是 CNY），不做汇率换算。不同币种永远不相加。
- 只处理功能启用后新建的沙箱：创建时带 `session_uuid` 标签的沙箱才进入镜像；会话层只查询 `environment_sandboxes.created_at >= enabled_since` 的沙箱。没有标签的沙箱直接忽略，不按 `provider_sandbox_id` 反查。
- 暂停费用由 e2b-router 定价（计划为 0），OMA 只展示合计。
- 模板预构建产生的构建费用不在范围内。

### 与会话运行费用的区别

| | 会话运行费用 `runtime_cost` | 沙箱成本 `sandbox_cost` |
| --- | --- | --- |
| 来源 | OMA 自己按会话 `running` 时长 × `runtime_cost.usd_per_hour` 计算 | e2b-router 按沙箱生命周期计量并定价 |
| 时长口径 | 只计会话 `running` | 沙箱存活（运行、暂停）的全部时间 |
| 币种 | USD | e2b-router 返回的币种 |
| 是否计入总费用、预算 | 计入成本页总费用；预算触顶时计入 | 都不计入 |
| 定稿 | 一段 `running` 结束时冻进 `usage.runtime_cost_usd` | 远端定稿后仍可能在 `usage.late_days` 内修正，OMA 在窗口内继续重读 |

运行费用是对外标价；沙箱成本是基础设施实际成本，两者用途不同，不能互相替代。

## 打标签

`internal/runtime/e2bruntime` 的 `Resolve` 在沙箱 metadata 中写入 `organization_uuid` 与 `session_uuid`（来自 `environment_work.session_uuid`），保留 `environment_id`、`workspace_id`、`work_id`。运维需在 e2b-router 把 `session_uuid`（及需要时 `organization_uuid`）声明为租户的成本分摊标签；声明之后创建的沙箱才带值。OMA 创建沙箱的唯一路径是 `environments.Runner` 调用 `provider.Create`，每个 work 都绑定会话。

## 配置

```yaml
sandbox_cost:
  source: none               # 空或 none 关闭；e2b_router 启用
  e2b_router:
    api_url: ""              # e2b-router 地址
    api_key: ""              # 租户 API key（请求头 X-API-Key）
    late_days: 7             # 与 router usage.late_days 对齐
  sync_interval: 15m         # 整分钟且能整除 60，River cron */N
  request_timeout: 800ms     # 会话详情与列表实时读取超时
  sync_request_timeout: 30s  # 日费用来源单次远端请求超时（e2b_router 为 cost:query 单页）
  cache_ttl: 30s             # 会话层进程内缓存
```

- 用单一 `source` 取代原来的 `enabled`：只有一个真实来源，`source` 同时表达“是否启用”和“用哪个适配器”，避免 `enabled: true` 却未指定来源这类矛盾组合。功能与 00174 尚未发布，配置加载拒绝未知字段，旧的 `enabled` 会在启动时报错而不是被静默忽略。不提供 `estimate`，也不建 provider 注册表。
- `e2b_router` 是独立的作用域配置块，不再读取 `e2b.api_url/api_key`。与运行时是否使用同一组值属于部署配置，代码不做隐式复用。`source: e2b_router` 时 `api_url`、`api_key` 必须非空，`late_days` 不能为负。
- 关闭时会话响应、成本页和后台任务的行为与未接入前一致：会话 `usage` 不出现 `sandbox_cost`，`/sandbox_cost` 返回 `configured: false`，已存在的周期任务在启动时删除。

## 数据模型

`00174_sandbox_cost.sql`，无外键，跨表引用使用 UUID：

```mermaid
erDiagram
    sandbox_cost_daily {
        bigint id
        uuid uuid
        uuid organization_uuid
        uuid workspace_uuid
        uuid session_uuid
        date usage_date
        text currency
        numeric amount
        boolean provisional
        timestamptz synced_at
    }
    sandbox_cost_sync_state {
        bigint id
        uuid uuid
        text name
        timestamptz enabled_since
        timestamptz last_synced_at
        timestamptz last_as_of
    }
    environment_sandboxes {
        numeric cost_amount
        text cost_currency
        timestamptz cost_as_of
        timestamptz cost_stable_after
    }
```

- `sandbox_cost_daily` 唯一键 `(session_uuid, usage_date, currency)`。
- `sandbox_cost_sync_state` 只有一行（`name = 'cost_query'`），`enabled_since` 在首次启用时写入且之后不变。
- 这两张表是 e2b-router 数据的本地镜像与同步游标，不是 Anthropic 兼容的 API 资源，没有对外 ID，因此不带 `external_id`。
- `environment_sandboxes.cost_*` 是会话层的本地观测缓存：`cost_amount/cost_currency/cost_as_of` 为最近一次观测，`cost_stable_after` 为冻结时刻。只有数据源给出非零 `StableAfter`（e2b-router 返回 `final = true`）的观测才写入。

### 迟到修正与冻结时刻

e2b-router 的 `final = true` 不是永久定稿：迟到记录、估算被真实记录替换、沙箱被认领，都会在 `usage.late_days`（默认 7 天）内修正已定稿日的金额，`batchGet` 立即反映修正。因此：

- 适配器把 `final` 解释为 `StableAfter = 首次观测时刻 + (late_days + 1) 天`，非 final 时为零值。
- 写库语句 `cost_stable_after = COALESCE(cost_stable_after, 新值)`：冻结时刻锚定在**首次** final 观测，窗口内的重读只更新金额与 `cost_as_of`，不会让窗口无限顺延；条件 `cost_stable_after IS NULL OR cost_stable_after > 新观测的 as_of` 保证冻结后不再改写。
- 读取时 `now >= cost_stable_after` 的沙箱直接使用本地值，不再请求；窗口内的沙箱照常进入 batchGet。

为什么锚定首次观测而不是 router 的实际定稿日：router 的修正窗口从“最后一天用量定稿”起算（次日 02:00 Asia/Shanghai 定稿），batchGet 响应没有给出这一天，OMA 只知道自己第一次看到 `final = true` 的时刻。该时刻一定不早于远端定稿时刻，再多加 1 天覆盖定稿时差，所以 OMA 的冻结只会比 router 实际窗口晚、不会早：代价是窗口末尾多几次重读，换来不会在修正期内过早冻结而漏掉修正。

## 会话层实时费用

`GET /v1/sessions/{id}` 等单会话读取（`responseFromSession` 的 `refreshUsage` 分支）和 `GET /v1/sessions` 列表都在 `usage` 中加入扩展字段：

```json
"sandbox_cost": {"amount": "1.250000", "currency": "CNY", "provisional": true, "as_of": "2026-12-09T08:00:00Z"}
```

这个字段只在响应里出现，不写入 `sessions.usage`，也不进入 `session.usage` 事件快照。列表行继续输出存储的 `usage` 投影，只在拿到金额的行上追加 `sandbox_cost`；其他字段的形状和含义不变。

```mermaid
sequenceDiagram
    participant API as sessions handler
    participant Cache as SessionCosts 缓存
    participant DB as PostgreSQL
    participant Src as CurrentCostSource（e2b-router 适配器）

    API->>Cache: SessionCost(session)
    alt TTL 内命中
        Cache-->>API: 缓存值
    else 未命中或过期（singleflight 合并）
        Cache->>DB: 会话沙箱（created_at >= enabled_since）
        Note over Cache: now >= cost_stable_after 的沙箱直接用本地值
        Cache->>Src: CurrentCosts(其余沙箱)（request_timeout）
        Src-->>Cache: 观测值、Missing
        Cache->>DB: StableAfter 非零的观测写入 environment_sandboxes.cost_*
        Cache-->>API: 按币种求和
    end
    Note over Cache,API: 任一步失败或超时：返回最近一次已知值，没有则省略字段
```

- 整次加载（含数据库读取）受 `request_timeout` 约束，并脱离请求取消，结果对同一会话的并发请求共享。
- `provisional` 为任一观测是估算或有沙箱缺失；`as_of` 取各观测与本地冻结值 `cost_as_of` 的最大值。
- 一个会话的沙箱出现多种币种时省略字段并记 Warn，因为这个字段只能表达一个 `{amount, currency}`。
- 缓存最多 10000 个会话，满时先清过期项，仍满则清掉一半。
- 会话接口绝不因沙箱成本报错。

### 列表批量读取

`GET /v1/sessions` 在组装完一页响应后调用一次 `SessionCosts(sessions)`：

- 先按会话查缓存，TTL 内命中的直接使用；其余会话一起加载，整次加载只受一个 `request_timeout`（默认 800ms）约束，列表最多因此多等这一段。
- 按 `(organization_uuid, workspace_uuid)` 分组，每组一条 SQL 读出整页会话的沙箱（`w.session_uuid IN (...)`）。
- 已过冻结时刻的本地金额直接使用，不调用数据源。其余沙箱合在一次 `CurrentCosts` 里（e2b-router 适配器按 100 个分批 batchGet）。
- 数据源失败或超时时，只有已冻结沙箱的会话仍正常输出并写入缓存；需要远端金额的会话回落到过期缓存，没有则省略字段。数据库失败时整页回落到缓存。
- 远端返回 final 时写回 `environment_sandboxes`；冻结时刻之前仍会被重读并更新。
- 单会话读取复用同一条加载路径（一页只有一个会话），并继续用 singleflight 合并并发请求。

## 全局镜像同步

River durable periodic job `sandbox_cost_sync`（队列 `sandbox_cost`，1 个 worker，UTC cron）。River 的 durable periodic 由 leader 插入，多实例下每个周期只有一个任务；写入事务对同步状态行加 `FOR UPDATE`，即使出现重叠也会串行化。

```mermaid
flowchart LR
    Cron[River cron */N] --> Job[sandbox_cost_sync]
    Job --> Window["窗口起点 = max(now - CorrectionWindow, enabled_since 当天) 的 UTC 零点"]
    Window --> Query["DailyCostSource.DailyCosts<br/>（适配器：cost:query DAILY / UTC / TAG session_uuid，翻页，过滤无效标签）"]
    Query --> Filter["同一会话日同币种相加"]
    Filter --> Tx
    subgraph Tx[一个事务]
        Lock[锁同步状态行] --> Clamp[起点再次夹到 enabled_since 当天]
        Clamp --> Delete[删除窗口内全部日行]
        Delete --> Insert["按 session_uuid 关联本地 sessions 插入<br/>归属取本地会话的组织与工作区"]
        Insert --> State[更新 last_synced_at / last_as_of]
    end
```

- 窗口长度由数据源的 `CorrectionWindow()` 决定：e2b-router 为 `late_days + 1` 天（默认 8 天）到当前时刻；首次运行从启用当天开始。`enabled_since` 之前的日期一律不写也不删。
- 窗口内整体替换，远端不再返回的会话日被删除。窗口之外的行不再改动，最后一次同步的金额和 `provisional` 即为最终值。
- 组织与工作区只来自本地 `sessions`；远端标签里的 `organization_uuid` 不用于归属。本地找不到的会话行被丢弃并计入日志的 `dropped_rows`。
- 一个 e2b-router 租户（API key）对应一个 OMA 部署，镜像是部署级数据，所以窗口删除不按组织过滤；读取接口始终按组织过滤。
- 429 `rate_limited`：适配器返回 `RateLimitedError`，worker `JobSnooze(Retry-After)`。503 `billing_unavailable`、超时、网络错误：返回错误由 River 重试，不写库。单个任务超时 10 分钟。

## 分析接口

`GET /api/organizations/{orgUuid}/sandbox_cost?starting_on=YYYY-MM-DD&ending_before=YYYY-MM-DD[&workspace_id=][&group_by=workspace|session]`

- 鉴权与 `/runtime_cost` 相同：组织可见；不带 `workspace_id` 时只允许组织管理员（403）。
- 区间上限与 `/runtime_cost` 相同（31 天），覆盖成本页的最近 7/30 天、本月至今和历史月份。
- `group_by` 默认 `workspace`；`session` 的标签是会话标题，空时用会话 ID。
- 未启用：`{"configured": false, "synced_at": null, "totals": [], "daily": [], "groups": []}`。
- 启用：

```json
{
  "configured": true,
  "synced_at": "2026-12-09T08:15:00Z",
  "totals": [{"currency": "CNY", "amount": "12.300000"}],
  "daily": [{"date": "2026-12-08", "currency": "CNY", "amount": "3.100000", "provisional": true,
             "groups": [{"id": "wrkspc_...", "label": "Default", "currency": "CNY", "amount": "3.100000"}]}],
  "groups": [{"id": "wrkspc_...", "label": "Default", "currency": "CNY", "amount": "12.300000"}]
}
```

多币种各自成行。

## 前端

- 成本页在运行费用趋势之后新增"沙箱成本"卡片（按币种列出合计，含未定稿日期时标注"预估"）与"每日沙箱成本"趋势（每个币种一组柱）。不改总费用卡片的计算。未启用显示"未配置"，请求失败（例如非管理员无 `workspace_id`）时不显示卡片。
- 会话检查器在成本区下方单独显示 `usage.sandbox_cost`，未定稿时带"预估"标记；字段缺失时不显示。
- 会话列表在"费用"后新增"沙箱成本"列，按返回币种显示 6 位小数，未定稿时金额前加"≈"并以"预估"作为悬停说明，字段缺失时显示"—"。"费用"表头提示说明它只含模型和工具调用的公开定价、沙箱成本单独一列。

## 运维提示

沙箱成本上线后，`runtime_cost` 按会话 `running` 时长估算的运行费用与 e2b-router 计出的沙箱成本覆盖同一批容器。若不希望成本页总费用和预算继续计入这份估算，可去掉 `runtime_cost.usd_per_hour`（留空）。这只是配置调整，不需要改代码：留空后不再写入新的 `runtime_cost_usd`，成本页的运行费用卡片显示"未配置"，已冻进 `usage.runtime_cost_usd` 的历史金额不会重算。配置校验要求单价为正数，填 `0` 会导致启动失败，不要用 `0`。

## 后续（第二阶段，本次不实现）

当前只允许一个活动数据源，下列工作等第二个真实数据源出现时再做：

- **多来源 schema**：日事实增加 `source`（必要时 quality/basis）与逐事实 `as_of`，唯一键包含 `source`；`enabled_since`（功能追踪边界）与拉取游标、`last_as_of` 拆开，按 source 保存同步状态；明确来源切换时历史窗口的重建或切换规则，不默认把不同来源的行相加。
- **推送型摄取**：推送或事件型来源通过幂等的 `IngestDailyCosts(source, []SessionDayCost)` 入口按 source/会话/日/币种写入，不注册 River 拉取任务，也不实现 `DailyCostSource`。
- **未归属金额可见性**：同步时本地找不到的会话行目前只计入 `dropped_rows`；需要区分“已归属/未归属/归属未知”，让运营能看到未归属金额。
- **provisional 与可修正两维度拆分**：日表目前只有 `provisional`，回读窗口外的行即视为最终值；如需在接口上区分“估算”和“仍在修正期”，在日事实上分别记录。
- 不做 `estimate` 数据源：OMA 没有 pause/resume 区间和价格历史，生命周期 × 费率只是粗上界，不能与实际账单共用字段。

## 验收

单测（先失败后成功）：

- `internal/e2bbilling`：401/404/429（`Retry-After`，映射为 `RateLimitedError`）/503/非 JSON 错误、非法响应、超时；batchGet 超过 100 个 ID 分批；日志不含 API key；`Source` 的修正窗口、final → `StableAfter`、非 final 零值、`not_found` → `Missing`、日查询请求体、翻页、null/非法标签与无 cost 行过滤。
- `internal/sandboxcost`：同步状态未初始化、无沙箱、远端失败、数据库失败、超时降级为旧值、多币种省略；求和、TTL 缓存、并发合并；final 后窗口内被修正能读到新值且冻结时刻不变、窗口外复用本地值不再请求、缺失不当 0 并标 provisional、全部缺失省略；列表整页一次查库一次远端调用、远端超时只保留已冻结金额且不拖慢、远端失败回落过期缓存、数据库失败整页省略、冻结金额不调用远端；同步的 snooze、其他错误重试、非法金额不写库、关闭时不调用远端、同会话日相加、窗口起点随 `CorrectionWindow` 变化。
- `internal/db`：Mapper 生成 SQL 与参数（含 `RecordCostObservation` 的 `COALESCE` 与冻结条件）、查询校验、窗口夹取、聚合不跨币种相加。
- `internal/platformapi`：403、400、500、未启用、成功形状。
- `internal/sessions`：未启用不改 `usage`、省略、成功形状、持久化投影不含 `sandbox_cost`；列表整页一次读取、只给有金额的行追加字段且保留其他 `usage` 字段。
- `internal/config`、`internal/runtime/e2bruntime`：`source` 取值、`e2b_router` 必填项、`late_days` 默认值与校验、metadata 标签。

真实 PostgreSQL（`integration` tag，`TEST_DATABASE_URL` 指向独立库，隔离 schema 内跑全部 migration）：窗口替换、删除远端消失的会话日、`enabled_since` 夹取、本地不存在的会话被丢弃、工作区过滤、会话沙箱查询的工作区隔离、多会话一次查询与 `created_at` 过滤、观测写入后窗口内修正更新金额且冻结时刻不变、冻结后不再改写。
