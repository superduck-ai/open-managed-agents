# 沙箱成本

沙箱的实际成本由 e2b-router 计量和定价。OMA 每分钟把它同步到本地，会话详情和成本页都只读本地表。

合同以 `psdcloud-mono/e2b-router/api/billing.openapi.yaml` 为准，OMA 只用 `POST /billing/v1/cost:query`。

## 与运行时成本的区别

| | 运行时成本 | 沙箱成本 |
| --- | --- | --- |
| 含义 | 对外标价 | 基础设施实际支出 |
| 来源 | 会话 `running` 时长 × `runtime_cost.usd_per_hour` | e2b-router 按沙箱存活时间计量 |
| 币种 | USD | e2b-router 返回的币种 |
| 计入 `list_cost`、预算和总费用 | 是 | 否，只展示 |

两者覆盖同一批容器。不对外收取运行时费用时，把 `runtime_cost.usd_per_hour` 留空；填 `0` 会导致启动失败。

## 同步

```mermaid
flowchart LR
    Cron[River cron] --> Sync[sandboxcost.Syncer]
    Sync --> Router[RouterSource<br/>cost:query]
    Router --> Sync
    Sync --> Daily[(sandbox_cost_daily)]
    Daily --> Sessions[会话详情]
    Daily --> Report[成本页]
```

- **归属**：创建沙箱时在 metadata 写入 `session_uuid`。运维需在 e2b-router 把它声明为成本分摊标签，声明之后创建的沙箱才有数据。组织和工作区取自本地 `sessions`，本地不存在的会话和没有标签的金额被丢弃。
- **短窗口**：每个 `sync_interval`（默认 1 分钟）刷新 UTC 的昨天和今天。
- **全窗口**：距上次全窗口同步满 1 小时后，从上次全窗口同步时间往前 `late_days + 1` 天重读，用来接收迟到修正。停机恢复后因此会自动补齐，最多回补 365 天。
- **写入**：一个事务内锁定同步状态，删除窗口内 router 不再返回的行，只更新有变化的行。`as_of` 早于已写入快照的结果被忽略。
- **限流**：遇到 429 时按 `Retry-After` 等待并重试当前页，不从第一页重来。
- **失败**：任务不重试，下一个周期会重新读取。期间页面继续显示上次同步的金额。

金额的延迟约为一个 `sync_interval`。新沙箱还要等 e2b-router 采集到启动记录，再多一两分钟。

## 数据

- `sandbox_cost_daily`：会话 × UTC 日 × 币种一行，唯一键 `(session_uuid, usage_date, currency)`。
- `sandbox_cost_sync_state`：一行，由 migration 写入，记录 `last_as_of` 与 `last_full_sync_at`。

`provisional` 表示金额仍是估算。定稿后的金额在 `late_days` 内仍可能修正，这时 `provisional` 已经是 `false`。

## 接口

单会话响应的 `usage` 增加以下字段，会话列表不返回：

```json
"sandbox_cost": {"amount": "1.250000", "currency": "CNY", "provisional": true, "as_of": "2026-12-09T08:00:00Z"}
```

未启用、没有数据、出现多个币种或读取失败时省略该字段，不影响会话接口。它不写入 `sessions.usage`，也不进入 `session.usage` 事件。

`GET /api/organizations/{orgUuid}/sandbox_cost?starting_on=&ending_before=[&workspace_id=]`，区间最长 31 天，鉴权见[成本报表鉴权](../analytics-usage-cost.md#成本报表鉴权)：

```json
{
  "configured": true,
  "totals": [{"currency": "CNY", "amount": "3.100000", "provisional": true}],
  "daily": [{"date": "2026-12-08", "currency": "CNY", "amount": "3.100000", "provisional": true}]
}
```

不同币种不相加，各自成行。

## 前端

- 会话详情：有数据时在费用下方显示一行。
- 成本页：启用后显示合计与每日趋势。
- 金额写作币种代码加 6 位小数，估算值加 `≈` 前缀。

## 配置

```yaml
sandbox_cost:
  api_url: ""       # 留空即关闭
  api_key: ""
  late_days: 7      # 与 e2b-router usage.late_days 一致
  sync_interval: 1m # 1 到 30 的整分钟，且能整除 60
```

一个 e2b-router 租户只能对应一个 OMA 部署。关闭后，周期任务在下次启动时删除。
