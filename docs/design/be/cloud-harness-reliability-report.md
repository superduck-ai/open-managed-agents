# Cloud Harness 可靠性评估报告、上线风险评估与 CI 门禁方案（V3.77）

- **适用范围**：Open Managed Agents Cloud Harness（`oma-server`、`oma-harness-worker`、`oma-tool-worker`、`internal/codesessions`、`internal/harnessworker`、`internal/harnesssupervisor`、`internal/cloudharness`）
- **基线基准规范**：[Cloud Harness 可靠性基准](cloud-harness-reliability-benchmark.md)
- **验收工具链**：[cmd/harness-bench](../../../cmd/harness-bench)、[cmd/harness-load](../../../cmd/harness-load)、[Justfile](../../../Justfile)、[cloud-harness-reliability.yml](../../../.github/workflows/cloud-harness-reliability.yml)

---

## 1. 执行摘要与上线结论

**综合评审结论：Conditional Go（有条件灰度上线）**

基于 2026-12-16 至 2026-12-18 在隔离 Docker Compose 全栈集群（3 节点 JetStream HA、PostgreSQL 17、Redis 8、MinIO、真实进程与真实 E2B 容器/真实 LLM 上游）执行的全部可靠性、故障注入、压缩、计费与调度压测验证，Cloud Harness 核心控制面与数据面已达到首版生产灰度准入标准：

- **核心状态机与故障恢复通过全部验证**：V1 全部 8 类故障窗口在 `release` 规模下完成 **10,000 / 10,000 任务、100 并发/分片、300 / 300 独立确认故障**，零状态违例、零重复提交、零残留容器（`cleanup_ok = true`）。
- **基础设施、资源压力与跨依赖故障全部双连通过**：JetStream 多数派丢失与 `1s` Sweeper 解耦（`V3.63.1`）、JetStream 64 MiB 容量打满拒绝与积压恢复（`V3.64`）、PG 17 同步主从强杀升主（`V3.65`）、API Server 双实例宕机切换与 SSE 断线续传（`V3.67`）、Linux cgroup v2 Worker 真实 `OOMKilled` 接管（`V3.68`）、全链路传输层抖动/丢包/半开连接/震荡（`V3.69`）、60 轮多压缩跨 Worker/L1/L2 恢复（`V3.71`）、真实 E2B 容器工具副作用与 `docker rm -f` 重建（`V3.72`）、真实供应商异常/延迟重投/计费与预算门禁（`V3.73`）以及 8 RPS 下 6 波×2 组合混沌（`V3.74`）均在真实全栈中连续多轮通过。
- **性能与调度防退化基线已固化**：`just schedule-gate` 固化了 Quint 模型回归、JetStream `>1,000 in-flight` / `256 Worker` 扇出扩展性测试及 `cmd/harness-load` 双档压测基线（`baselines.json`）。

### 放行前提与明确延后项（Conditions & Deferrals）

1. **必须先于广泛 GA 的前提条件**：
   - `V3.75`（24～72 小时长稳）当前暂缓：首批灰度前需在 Staging 开启连续 ≥24h 长稳观测，重点监控 Worker RSS、L2 磁盘缓存大小、PostgreSQL 连接数与 JetStream 字节趋势。
   - `V3.70`（多租户隔离与热点会话公平性）当前暂缓：灰度期须启用租户 Allowlist、每组织并发上限与 Stream 字节水位告警（`OMA_HARNESS_TURNS` 64 MiB 阈值预警）。
   - `V3.72` 配置对齐：生产配置必须确认 `environment_runner.agent_mode: brain` 与匹配的 `manager_artifact`（`>= 0.1.1`）或等价内置 Sandbox 镜像，避免容器工具端点缺失。
2. **明确范围外 / 后续版本补齐**：
   - `V3.66`（新旧版本 Worker 混合部署与回滚）：开发阶段无已上线旧版 Worker，首次发布后、第二个生产版本迭代前必须补齐混合部署灰度验证。
   - `V3.25`（Webhook 投递持久化）：当前 Webhook 为尽力投递，精确持久投递契约保留独立设计评审，见 [Webhook 投递提案](cloud-harness-webhook-delivery-proposal.md)。

---

## 2. 全量验收证据总览表

| 里程碑 / 档位 | 验证命令 | 连续通过情况 | 核心观测指标（全部实测） | 归档报告 |
|---|---|---|---|---|
| **V3.63 + V3.63.1**<br/>JetStream 丢失多数派 & Sweeper 解耦 | `just harness-bench run --profile infra-load --strategy quorum --rps 6 --seed 42` | 首通 `1` 轮 + 修复后连续 `3` 轮 | `273e93a7` / `af89b8da` / `d3e5e318`：每轮 `420/420`、`epoch 1→2` 唯一提交、`Killed→Pending` 稳定 **29.170s / 29.563s / 29.169s** | `tmp/harness-bench/v363/report.md` |
| **V3.64**<br/>JetStream 64MiB 打满与积压恢复 | `just harness-bench run --profile infra-load --strategy jetstream-full --rps 6 --seed 42` | 连续 `2` 轮 | `cc571702` / `b12f8685`：触发 `10077 (maximum bytes exceeded)`、PG 兜底 134/133 条、Purge 后 **2.997–3.038s** 收敛、`420/420` | `tmp/harness-bench/v364/report.md` |
| **V3.65**<br/>PostgreSQL 17 同步主从切换 | `just harness-bench run --profile infra-load --strategy pg-failover --rps 6 --seed 42` | 连续 `2` 轮 | `dbf088b7` / `ffcc21c1`：时间线 `1→2`、断开 `26/29` 连接、升主 `2.21–2.30s`、故障窗 `8.88–8.99s`、`360/360` 全部通过 | `tmp/harness-bench/v365/report.md` |
| **V3.67**<br/>API Server 宕机切换与 SSE 续传 | `just harness-bench run --profile api-failover --rps 6 --seed 42` | 连续 `2` 轮 | `da756630` / `2496275b`：Peer Outbox 接管 `2.55–2.78s`、跨实例 SSE 拼接 `18/18` 一致、`270/270` 零遗漏 | `tmp/harness-bench/v367/report.md` |
| **V3.68**<br/>Linux cgroup Worker OOM 压力 | `just harness-bench run --profile oom --rps 6 --seed 42` | 连续 `2` 轮 | `dea39a71` / `8c6fd8fe`：`OOMKilled=true, ExitCode=137`、Victim `epoch=2` 接管（`28.3–29.5s`）、`270/270 + 6/6` | `tmp/harness-bench/v368/report.md` |
| **V3.69**<br/>网络抖动、丢包与半开连接 | `just harness-bench run --profile net-chaos --rps 6 --seed 42` | 连续 `2` 轮 | `6c7e911d` / `fee7bf80`：抖动写 `6,682/6,990`、断连 `78/83`、半开 `166/175` 完成、4 轮震荡、`270/270 + 6/6` | `tmp/harness-bench/v369/report.md` |
| **V3.71**<br/>60 轮超长会话、多次压缩与跨 Worker | `go run ./cmd/harness-bench run --profile long-compaction --rps 6 --seed 42` | 连续 `2` 轮 | `ee182c04` / `fb01ecf8`：`60` 轮 / `16` 次压缩（15 主动 + 1 被动 400）、提交前/后骤死 `dup=0`、`L1/L2 sync +1`、`360/360` | `tmp/harness-bench/v371/report.md` |
| **V3.72**<br/>真实 E2B Sandbox 生命周期与副作用 | `go run ./cmd/harness-bench run --profile real-sandbox --seed 42` | 连续 `2` 轮 | `f8c3c34d` / `b47bb67a`：容器复用/归档销毁、Worker 强杀 `8.2–8.3s` 接管 `side_effects=1`、容器强杀 `~74.8s` 检出并重建、`Orphans=0` | `tmp/harness-bench/v372/report.md` |
| **V3.73**<br/>模型供应商异常、重试、计费与预算 | `go run ./cmd/harness-bench run --profile provider-chaos --seed 42` | 连续 `2` 轮 | `cc529dbc` / `2c28e4ad`：`429->500->200` 内联、`6s` `NackWithDelay`、pre-delta EOF `$0.011700`、401 零计费、软预算 `$1→$200`、真实 DeepSeek 代理注错通过 | `tmp/harness-bench/v373/report.md` |
| **V3.74**<br/>持续并发负载下 6 波组合混沌 | `go run ./cmd/harness-bench run --profile chaos-load --rps 8 --seed 42` | 连续 `2` 轮 | `64d1a95d` / `2c285486`：`6/6` 波 `12` 次故障组合、`Load=480/480 (missed=0)`、`Multi=8/8`、Canary 正常、KV Cache `100%` | `tmp/harness-bench/v374/report.md` |
| **standard 校准**<br/>V1 全窗口基线校准 | `go run ./cmd/harness-bench run --profile standard --seed 42 --timing prod-timing` | `1` 轮 | `0097485e`：`200/200` 通过、`16` 次确认故障、耗时 `6m52.569s`、KV Cache `97.1% (200/206)` | `tmp/harness-bench/v376/standard_calibration_report.md` |
| **V3.76 Release**<br/>10,000 任务、100 并发/分片、300 故障 | `go run ./cmd/harness-bench run --profile release --seed 42 --timing prod-timing --shards 10` | `1` 轮（10 并行隔离分片） | `bff8413c`：**10,000/10,000 通过**、**300/300 确认故障**、10/10 分片 `cleanup_ok=true`、总耗时 `17m58.834s`、KV Cache `20,397` 请求（`violations=0`） | `tmp/harness-bench/v376/report.md` |
| **调度容量门禁**<br/>`cmd/harness-load` & Quint 模型检查 | `just schedule-gate` & `cmd/harness-load -profile full` | 全量通过并基线化 | `quick steady` `1601/s`（80.6%）、`quick roll` `1527/s`、`full steady` `727/s`（89.7%）、`full roll` `715/s`，无槽位越界或饥饿 | [baselines.json](../../../cmd/harness-load/baselines.json) |

---

## 3. 不变量覆盖与生产时钟恢复 SLO 基线

### 3.1 核心不变量（`INV-01`–`INV-12`）与故障窗口映射

| 不变量 | 覆盖场景与验证入口 | 关键校验断言 | 状态 |
|---|---|---|---|
| **INV-01**（输入唯一对账与幂等） | `smoke` / `standard` / `release` / `accepted` / `chaos-load` / `api-failover` | 同 `Idempotency-Key` 双重提交回执一致、故障窗重试 `missed = 0` | 已验证 |
| **INV-02**（单租约单 Epoch 推进） | `release` (`F03–F05`) / `during-handoff` / `after-lease` / Quint | 并发重投遇 `model_lease_held` 拒绝，绝不并发提交 | 已验证 |
| **INV-03**（线程顺序与无未来泄漏） | `smoke` / `standard` / `release`（3 轮队列）/ `long-compaction` | 模拟器校验每轮上下文严格按提交顺序推进 | 已验证 |
| **INV-04**（Epoch 栅栏与旧写拒绝） | `after-lease` / `oom` / `real-sandbox` / `model-regressions` | 新 Epoch 领取后旧 Worker 提交被 PostgreSQL fencing 拒绝 | 已验证 |
| **INV-05**（逻辑输出恰好一次） | `release` (`300` 故障) / `response-loss` / `settlement` / `provider-chaos` | 允许模型多次尝试及 `400 in` 前期计量结算，最终消息恰好 1 条 | 已验证 |
| **INV-06**（上下文与压缩状态一致） | `compaction` / `compact-chain` / `long-compaction` (`V3.71`) | `L1/L2 compaction_sync` 拒绝回退陈旧摘要，`summary_up_to` 连续 | 已验证 |
| **INV-07**（SSE 与持久历史一致） | `F05` / `sse-recovery` / `api-failover` (`V3.67`) / `V3.71` | `Last-Event-ID` 跨实例续传无预览泄漏、Session 与 Thread 历史完全一致 | 已验证 |
| **INV-08**（限时收敛至预期终态） | 全 Profile 显式截止窗口 + `provider-chaos` 401/预算暂停门禁 | 无永久悬挂会话，预算恢复后可续跑、不可重试错误快速终态 | 已验证 |
| **INV-09**（结算后零残留可续跑） | 所有运行结束后 `drain()` 观察 `2×AckWait` + 后置金丝雀 | `OMA_HARNESS_TURNS` 与工具队列归零，零活跃租约 | 已验证 |
| **INV-10**（中断与完成竞态不复活） | `v2` (`F11`, `F11-completed`) / `sandbox-cancel` / `model-traces-queue-cancel` | 按 PG 持久化先后顺序仲裁，取消先赢不复活，完成先赢不回滚 | 已验证 |
| **INV-11**（审批门禁与子任务汇合） | `v2` (`F08`, `F08-deny`, `F10`) / `v3` (`F13`) | 拒绝后零副作用；多工具并行与子任务唤醒仅汇合一次 | 已验证 |
| **INV-12**（工具副作用幂等与未知暴露） | `v2` (`F09`, `F09-idempotent`) / `tool-loss` / `V3.72` (`real-sandbox`) | 幂等工具副作用严格 `= 1`，真实容器强杀按租约检出并重建 | 已验证 |

> **证据边界说明**：`F06`（模型末帧附近断连）仅在发送侧作近似屏障覆盖；高置信度提交窗口依赖 `F04`（提交前崩溃）+ `F07`（已提交未 ACK 崩溃）联合封闭验证。

### 3.2 生产时钟（`prod-timing`）恢复延迟 SLO 基线

来自 `V3.76`（10,000 任务 / 300 确认故障）及专项混沌实验的实测基线：

| 故障场景 | 样本来源 | P50 | P95 | P99 | Max | 主要耗时决定因素 |
|---|---|---:|---:|---:|---:|---|
| Server 发布前崩溃 (`F01`) | V3.76 (`n=38`) | 3.25 s | 4.94 s | 7.46 s | 7.46 s | API Outbox 维护扫表间隔 |
| `published_at` 写前崩溃 (`F02`) | V3.76 (`n=38`) | 1.58 s | 3.29 s | 3.63 s | 3.63 s | NATS Core/JetStream 投递收敛 |
| 已提交丢 ACK (`F07`) | V3.76 (`n=38`) | 14.96 s | 15.07 s | 15.23 s | 15.23 s | JetStream `AckWait = 15s` |
| 冻结后租约期恢复 (`during-handoff`) | V3.76 (`n=36`) | 16.30 s | 17.86 s | 21.24 s | 21.24 s | `AckWait = 15s` + 接续确认 |
| Worker Claim/流中断 (`F03–F05`, `after-lease`) | V3.76 (`n=150`) | 31.8–32.7 s | 33.0–37.4 s | 33.9–39.9 s | 39.93 s | PG Turn Lease `30s` + Sweeper |
| JetStream 多数派短暂丢失恢复 | V3.63.1 (`n=3`) | 29.17 s | — | — | 29.56 s | 1s 独立 Sweeper 解耦稳定回收 |
| PG 17 主从切换 (`pg-failover`) | V3.65 (`n=2`) | 21.38 s | — | — | 21.45 s | 4s 断连 + 2.3s 升主 + 重连排空 |
| API Server 双实例故障接管 | V3.67 (`n=2`) | 2.67 s | — | — | 2.78 s | 对等实例 Outbox 扫表接管 |
| 真实 Sandbox 宿主 Worker 强杀 | V3.72 (`n=2`) | 8.28 s | — | — | 8.33 s | Tool/Worker 租约切换与校验 |
| 真实 Sandbox 容器强制销毁重建 | V3.72 (`n=2`) | 74.77 s | — | — | 74.79 s | `sandboxToolCallRunLease + Grace` (~60s+) |

---

## 4. 上线风险评估、检查清单与回滚策略

### 4.1 上线风险登记册（Risk Register）

| 风险 ID | 风险描述 | 关联编号 | 等级 | 缓解措施与放行约束 |
|---|---|---|---|---|
| **R1** | 未执行 24～72 小时持续长稳测试，存在慢速内存/句柄/L2 磁盘/Stream 碎片泄漏风险 | V3.75 | **High** | 灰度前在 Staging 运行 ≥24h 长稳观测；线上配置 Worker `GOMEMLIMIT` 告警与每小时 RSS/L2 字节斜率监控，超出基线（~460 MiB / 1000 任务）触发自动摘流诊断 |
| **R2** | 未实现多租户队列隔离，单热点租户突发流量可能挤占 Worker 槽位或打满 64 MiB `OMA_HARNESS_TURNS` Stream | V3.70 | **Medium** | 首期灰度启用租户 Allowlist 与单组织并发速率限制；为 `OMA_HARNESS_TURNS` 设置 `60%`（~38 MiB）预警、`80%`（~51 MiB）紧急告警，并配合 PG Outbox 兜底监控 |
| **R3** | 跳过混合版本升级与回滚验证，首版之后若直接滚动升级可能出现消息格式或契约不兼容 | V3.66 | **Medium** | 首个生产版本允许单版本冷/热上线；第二个版本合并前必须强制补齐新旧 Worker 共存及回滚验证项 |
| **R4** | Webhook 投递仍为尽力模式，进程重启窗可能丢通知 | V3.25 | **Medium** | 在 API 发布说明与 SLA 中明确 Webhook 尽力语义，后续按独立持久化 Outbox 提案实施修复 |
| **R5** | Sandbox 镜像若未内置支持 `/v1/code/sandbox/tool-calls` 的 `environment-manager` 或配置漏设 `agent_mode=brain`，工具调用会卡死超时 | V3.72 | **Medium** | 上线配置检查强制校验 `environment_runner.agent_mode: brain` 及 `manager_artifact >= 0.1.1`（或等效打包镜像），并在部署健康检查验证首个 Sandbox 预热 |
| **R6** | 模型在输出可见文本 delta 后发生网络断连，为防重复输出已故意禁止自动重试 | V3.73 | **Low-Medium** | 属 `internal/cloudharness/ext/llm/retry/retry.go` 既定契约（pre-delta 失败可跨 Epoch 自动重试结算；post-delta 交由客户端展示已交付前缀并由用户继续提问） |
| **R7** | `F06` 末帧接收侧精确探针与早期暂缓项（`V3.11`/`V3.54`/`V3.62`/WAL 锁优化）未在本次覆盖 | V3.11–V3.62 / F06 | **Low** | 已由 `F04` + `F07` 联合覆盖核心提交屏障，WAL 等待与吞吐在 `cmd/harness-load` 基线内满足当前灰度目标 |

### 4.2 灰度发布节奏与触发回滚红线

1. **阶段推进**：`Internal 内部租户（7 天）` → `5% 生产租户 Allowlist（≥72 小时）` → `25% 放量（叠加 ≥24h Staging/线上趋势核对）` → `100% GA`。
2. **立即暂停放量 / 回滚红线**：
   - 出现任何一条已确认 `DUPLICATE_REPLY`、`EPOCH_FENCE_VIOLATION` 或持久化与公开历史分歧；
   - `OMA_HARNESS_TURNS` 出现非预期 `maximum bytes exceeded` 且 Outbox/Sweeper 无法在 60 秒内消化；
   - 单个 Worker RSS 在无新增并发前提下连续 6 小时单调上升且接近容器内存上限 `75%`；
   - Turn 恢复 P99 超出基线 2 倍以上并持续超过 10 分钟。

---

## 5. 四层 CI 门禁方案

将可靠性防退化拆分为四级渐进门禁，兼顾 PR 反馈速度与混沌/规模覆盖：

```mermaid
flowchart LR
    T0["Tier 0 · PR 快速检查 (<10m)<br/>unit-tests + lint + dead-code + complexity + duplicates + large-files"] --> T1["Tier 1 · PR Cloud Harness 核心门禁 (<15m)<br/>just schedule-gate (Quint + JetStream规模 + harness-load quick) + smoke + v2"]
    T1 --> T2["Tier 2 · Nightly 混沌与基础设施矩阵 (~35m并行)<br/>standard + quorum + jetstream-full + pg-failover + api-failover + oom + net-chaos + long-compaction + provider-chaos + chaos-load + harness-load full"]
    T2 --> T3["Tier 3 · Pre-Release 发版验收 (~20m @ 10 Shards)<br/>standard 校准 + release (10,000 任务 / 100 并发 / 300 故障)"]
```

### 5.1 分级门禁矩阵与硬性阈值

| 门禁层级 | 触发时机 | 执行命令 / Workflow | 通过红线（硬性断言） |
|---|---|---|---|
| **Tier 0: PR 基础质量门禁** | 所有 PR | [unit-tests.yml](../../../.github/workflows/unit-tests.yml) / [lint.yml](../../../.github/workflows/lint.yml) / [complexity.yml](../../../.github/workflows/complexity.yml) / [dead-code.yml](../../../.github/workflows/dead-code.yml) / [duplicate-code.yml](../../../.github/workflows/duplicate-code.yml) | 全量单测通过、Go `cyclop <= 30`、零不可达声明、Go 重复率 `<= 3.75%` |
| **Tier 1: PR Harness 核心门禁** | 涉及 `cloudharness`/`harnessworker`/`codesessions`/`cmd/harness-*` 的 PR | `just harness-gate-pr` & `cloud-harness-reliability.yml` (`schedule-gate`, `pr-harness-smoke`) | `TestQuintCounterexample*` 通过；`harness-load quick` 满足 [baselines.json](../../../cmd/harness-load/baselines.json)（`over_slot == 0`, `short_global_wait_p99 <= 1000..1200ms`, `repeat_interruptions == 0`）；`smoke`（`12/12, 1 hit`）与 `v2`（`12/12, 12 hits`）满足 `status == "passed"`、`cleanup_ok == true`、`breakpoint_limit_violations == 0` |
| **Tier 2: Nightly 混沌矩阵** | 每日 `19:00 UTC` / 手动触发 | `just harness-gate-nightly` & `cloud-harness-reliability.yml` (`nightly-chaos-matrix`, `nightly-load-full`) | `standard`（`200/200, 16 hits`）、`quorum` / `jetstream-full` / `pg-failover` / `api-failover` / `oom` / `net-chaos` / `long-compaction` / `provider-chaos` / `chaos-load` 全矩阵 `status == "passed"` 且 `cleanup_ok == true`；`harness-load full` 满足 `turn_at_cap >= 100`、`utilization >= 70..75%`、`repeat_interruptions <= 12` |
| **Tier 3: Pre-Release 发版门禁** | 发版前手动 / Tag Gate | `just harness-gate-release`（默认 `--shards 10`，大核 Runner） | `standard` 校准通过后，`release` 必须满足 `planned == 10000`、`passed == 10000`、`hits == 300`、全部分片 `cleanup_ok == true`、`breakpoint_limit_violations == 0` 且零容器残留 |

### 5.2 本地与 CI 复现命令速查

- **PR 门禁**：`just harness-gate-pr`
- **夜间完整矩阵**：`just harness-gate-nightly`
- **发版 10,000 任务验收**：`just harness-gate-release`（可通过 `just harness-gate-release 8` 调整隔离分片数）
- **残留环境清理**：`just harness-bench gc`
