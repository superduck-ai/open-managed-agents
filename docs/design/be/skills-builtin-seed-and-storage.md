# Builtin Skills Seed And Storage

## 背景

Skills 资源现在分成两类：

- `source: "anthropic"`：全局只读 builtin skill，由管理员导入到数据库 catalog，并把 `.skill` archive 存在对象存储。
- `source: "custom"`：workspace 自定义 skill，继续使用现有 `skills` / `skill_versions` 表和对象存储。

项目公共技能维护在仓库根目录 `skills/`，包括源码、`catalog.json`、嵌入入口和上游来源说明。服务启动时在数据库迁移与对象存储就绪后通过 `skills.SyncBundledSkills` 自动加载，默认提供 `xlsx`、`pptx`、`pdf` 和 `docx` 四个技能。源码随程序嵌入，运行时不依赖本地源码目录或独立离线 seed CLI。清单移除技能不自动删除已有数据库记录或历史版本；需要停止目录展示时由超管下架。

项目预置记录使用 `builtin_skills.bundled=true`，`bundled_version` 保存项目当前底本版本；超管可在管理后台上传覆盖、换图标、切换默认版本和上下架，技能本身不可删除。初次注册上架，重启保留图标、上下架与上传覆盖，相同包不增加版本。项目更新时推进底本；当前使用底本的技能同步切换，上传覆盖继续生效。恢复预置时切回最新底本，保留历史版本和对象。手动上传的系统技能可由超管软删除，删除不回收历史包；权限与修订边界见 [系统 Skill 管理](system-skills-administration.md)。

## 数据模型

新增 migration `internal/db/migrations/00010_builtin_skills.sql`，创建：

- `builtin_skills`
  - `id bigint generated always as identity`
  - `uuid uuid default gen_random_uuid()`
  - `external_id text`，例如 `xlsx`
  - `display_title text`
  - `latest_version text`
  - `created_at` / `updated_at` / `deleted_at`
- `builtin_skill_versions`
  - `id bigint generated always as identity`
  - `uuid uuid default gen_random_uuid()`
  - `external_id text`
  - `skill_id bigint`
  - `skill_external_id text`
  - `version text`
  - `name text`
  - `description text`
  - `directory text`
  - `s3_bucket text`
  - `s3_key text`
  - `size_bytes bigint`
  - `sha256 text`
  - `created_at` / `deleted_at`

表之间不使用 PostgreSQL foreign key，符合项目 schema 规则；完整性由 seed 事务和 API 查询边界保证。

```mermaid
flowchart LR
  A["Embedded skills/ catalog"] --> B["SyncBundledSkills / Admin Import"]
  B --> C["Validate archive"]
  C --> D["Upload archive to S3-compatible storage"]
  C --> E["Parse SKILL.md metadata"]
  D --> F["builtin_skill_versions"]
  E --> F
  F --> G["builtin_skills.latest_version"]
  G --> H["/v1/skills & Console catalog"]
```

## 内置技能同步

已移除独立的 `cmd/seed-builtin-skills` 离线工具与 `SeedBuiltinSkills` 双链路，项目预置技能与后台上传统一维护 `builtin_skills` / `builtin_skill_versions` 表：

- 启动时通过 `SyncBundledSkills` 扫描嵌入目录 `catalog.json`，打包为 `bundled-{sha[:32]}` 版本并上传至对象存储 `builtin-skills/bundled/{skill_id}/{sha256}.zip`；
- 已存在且被管理员上传覆盖（`latest_version != bundled_version`）的预置技能保留覆盖版本与管理员选择的图标/上下架状态；
- 已移除离线 `--prune` 入口，历史已使用过的版本包仍保留在对象存储中供运行中会话快照读取。

## API 行为

`/v1/skills` 组合两个来源：

- `source=anthropic`：只查询 builtin 表。
- `source=custom`：只查询 workspace 表。
- 未指定 `source`：返回 builtin catalog 和当前 workspace custom skills 的合并页。

未指定 `source` 的合并分页按逻辑序列 `builtin catalog -> workspace custom skills` 处理，`next_page` cursor 覆盖这个合并序列的 offset。即使当前页刚好在 builtin 尾部结束，只要后面仍存在 custom skill，旧版响应必须返回 `has_more=true`，两套契约均须返回下一页 cursor，避免 custom 资源被隐藏。

`/v1/skills` 列表路径使用 60 秒 TTL 的进程内只读缓存保存已上架且存在默认版本的 `builtin_skills` 目录，避免每次列表请求重复查询内置技能总数与分页；平台管理写接口提交成功后在当前实例立即失效缓存，并通过失效代次阻止并发冷加载回写过期快照，多实例场景下存在最长 60 秒的列表最终一致性窗口。Builtin retrieve、versions 和 content/download 仍直接从 DB metadata 定位 S3-compatible archive；服务不再读取 `assets` 目录。

## 正式 Skills 与旧版兼容

`/v1/skills` 默认使用正式契约，不要求 Skills beta header 或 `beta=true`。只有显式包含
`skills-2025-10-02` 的 `anthropic-beta` 才选择旧契约；多个 header 值和逗号分隔的组合均可使用。
`managed-agents-2026-04-01` 不选择旧 Skills 契约，Agent/Session 等资源原有的 header 检查保持不变。

| 项目 | 正式契约 | 显式旧 Skills header |
| --- | --- | --- |
| 显示名称 | `display_name`，最多 255 字符，省略时取 Skill name，允许重名 | `display_title`，最多 64 字符，workspace 内检查重名 |
| 最新版本 | `latest_version_id`，具体版本 ID | `latest_version`，时间戳字符串 |
| 来源 | `source.type` 为 `custom` 或 `anthropic_example` | `source` 为 `custom` 或 `anthropic` |
| 版本响应 | `id`、`created_at`、`description`、`name`、`skill_id`、`type` | 额外保留 `directory` 和 `version` |
| 分页 | `data`、`next_page`；limit 1–1000 | 保留 `has_more` 和旧 limit 行为 |
| 版本排序 | 新到旧 | 旧到新 |
| 删除 Skill | 软删除 Skill 及全部版本 | 存在版本时返回 400 |
| 删除最后一个版本 | 返回 400 | 允许，留下无版本 Skill |
| 上传布局 | 根目录 SKILL.md 或与 name 一致的单层包目录 | 保留旧版单包目录布局 |

两套接口共享已有 `skills`、`skill_versions` 和 archive，不增加表。新版本生成 `skver_` ID；既有
版本 ID 保持可用，`skill_version_` 前缀可作为相同后缀 `skver_` ID 的输入别名。`versions/latest`
直接返回最新版本。执行端和 Agent 版本固定继续通过同一个 DB 查询解析 ID 或既有版本值。
正式版不返回旧版 `directory`、`version`；路径和下载归档仍统一带 Skill name 顶层目录。
正式版后续上传不得更改 name。正式 API、Console、超管导入/下载与运行时挂载统一为 30 MiB，仅旧版 `skills-2025-10-02` API 保留 8 MiB 上限。

迁移 `00081_skills_display_names.sql` 把 active display title 唯一索引改为普通查询索引，保留现有
非空列。创建事务使用 workspace 锁，旧版在锁内检查重名；正式版在同一锁下允许创建独立同名
Skill。版本删除和新增沿用 Skill 行锁，最后版本保护和删除操作位于同一事务中。
回滚该迁移要求先处理正式版产生的重名数据，不能静默删除或重命名已有 Skill。

旧版删除完全部版本后，正式 retrieve 返回 400，正式列表不包含该 Skill；可继续上传新版本或直接
删除 Skill。分页游标带契约标记，不允许跨新旧契约使用。删除自定义 Skill 时，事务内先检查当前工作区未删除且未归档 Agent 的最新版本（含自身 `skills`，以及 coordinator 的 `agents` 和 CMA 已启用的 `subagents/workflows.predefined_agents` 固定引用的子 Agent 版本中的技能）是否引用该 Skill；若存在活跃引用则返回 `409 Conflict` 阻止删除，未被当前活跃 Agent 引用的历史版本或已归档 Agent 不拦截。拦截提示列出受影响 Agent 的名称与 ID；用户需从这些 Agent 移除技能，或移除子 Agent 引用、切换到不使用该技能的子 Agent 版本后再删除。软删除不立即删除 archive，以保证已经
启动的 Session 仍能读取钉住版本。

契约来源：[官方迁移说明](https://platform.claude.com/docs/en/build-with-claude/skills-guide#migrate-from-skills-2025-10-02)。

Builtin 写操作保持只读：

- create version
- delete skill
- delete version

以上对 builtin 都返回 read-only error。Custom skill 的 create/update/delete 继续走现有 workspace 表和对象存储。

## 测试

后端覆盖：

- seed 成功导入、幂等重跑、同版本不同 sha 冲突。
- seed archive 失败场景：缺 `SKILL.md`、多顶层目录、路径穿越。
- `--prune` 软删除。
- API 从 DB + S3-compatible storage 返回 builtin list/retrieve/version/content。
- builtin update/delete 只读。
- 新旧字段、显示名称重名规则、版本 ID/别名、latest、两种版本顺序及跨契约游标拒绝。
- 两套删除语义、无版本 Skill 的正式列表过滤和 archive 保留。
- 正式根目录上传、slug 校验与旧版目录上传兼容。
- custom 单 `.zip` / `.skill` archive 与目录 multipart 上传。

## 超管管理入口

系统技能的在线导入、版本发布、默认切换与上下架见 [系统 Skill 管理](system-skills-administration.md)。工作区目录仅展示已上架且有已发布默认版本的技能；历史已发布引用保留。seed CLI 继续用于额外的运维导入，不由页面自动触发；项目预置技能由服务启动流程加载。
