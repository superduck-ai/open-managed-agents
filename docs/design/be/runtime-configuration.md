# 运行时配置边界

Open Managed Agents 的进程级配置在启动时由 `internal/config` 解析为强类型 `Config`。业务配置只由代码默认值和 YAML 构成；应用不读取 `.env`，也不允许业务环境变量覆盖 YAML。

## 加载与依赖方向

```mermaid
flowchart LR
    defaults["代码默认值"] --> loader["config.Load"]
    yaml["config/config.yaml"] --> loader
    loader --> paths["路径展开与标准化"]
    paths --> validation["跨字段校验"]
    validation --> resolved["Resolved Config"]
    resolved --> infrastructure["Database / Redis / NATS / Object Storage"]
    resolved --> workers["Batch / EnvironmentRunner / Webhook"]
    resolved --> runtime["E2B / CodeSession"]
    resolved --> compatibility["Bootstrap"]
```

加载优先级固定为：

```text
可选字段的代码默认值 < config/config.yaml
```

未设置 `CONFIG_FILE` 时，`config.Load` 从当前目录向上查找 `config/config.yaml`，最多查找到 `go.mod` 所在目录。设置 `CONFIG_FILE` 后以指定文件作为主配置；未找到主配置文件、路径不存在、不是普通文件或内容无效时都拒绝启动。

HTTP 服务默认读取主配置目录下的 `optional/optional.yaml`。可用 `optional_config_file` 覆盖路径，相对路径从主配置目录解析。可选配置独立于主配置，支持[供应商实际费用](session-budget.md#供应商实际费用)和[网关模型能力映射](./model-capabilities-catalog.md#从网关模型列表读取能力)。

默认文件缺失时使用默认行为。显式文件缺失、读取失败、YAML 语法或顶层结构错误时，服务记录警告并忽略整个文件。`pricing.response_costs` 和 `llm_providers.model_list_capabilities` 分段校验，配置段无效时仅停用该段并记录警告。

`env`、`server.addr`、`database.url`、`redis.url`、`nats.url`、`storage.type` 以及 S3 endpoint、bucket、region 和静态凭证属于部署必填项，不提供代码默认值。Batch、Webhook、Environment Runner、NATS 连接/排空超时和容量限制等运行策略继续使用稳定代码默认值，因此正常启动无需在最小 YAML 中逐项配置。

`nats.worker_event_stream` 支持以下可选字段。省略整个块或任一字段均使用对应默认值；显式零值只允许用于 `max_age`。

| 字段 | 默认值 | 校验 |
| --- | --- | --- |
| `max_bytes` | 268435456（`1 << 28`，256 MiB） | 正数字节数 |
| `max_age` | `0s`（不自动过期） | `0s` 或至少 `100ms` |
| `replicas` | 3 | 1–5，且 NATS 集群有足够节点 |
| `consumer_inactive_threshold` | `5m` | 正数；task/reply durable consumer 无有效 pull 活动后的回收阈值。待 ACK 和退避可能延迟回收。 |
| `max_msg_size` | 1048576（1 MiB） | 正数，int32 字节数 |

启动时通过 `CreateOrUpdateStream` 应用 Stream 配置。修改配置后需要重启服务，使服务加载新值。所有 API 实例必须使用一致的值。

服务启动时不扫描或更新已有 consumer。task/reply consumer 只在创建或订阅时设置 `consumer_inactive_threshold`。升级时按以下步骤操作：

1. 在所有 API 实例中设置相同的 `consumer_inactive_threshold`，然后重启服务。
2. 已有 consumer 在下次订阅时更新阈值。没有再次订阅的 consumer 保留原配置，重启不会使新阈值生效。
3. 对不再使用的旧 consumer，确认没有活跃 Worker 后，通过 NATS 管理工具更新其 `InactiveThreshold` 或删除该 consumer。删除 consumer 不会同步删除未 ACK 消息。

发布前按 `max_msg_size` 校验最终 envelope。Stream 名称、subjects、WorkQueue retention、DiscardNew 和 FileStorage 保持固定。去重窗口默认 24 小时；非零 `max_age` 小于 24 小时时，去重窗口同步缩短至 `max_age`，满足 JetStream 的限制。100ms 下限来自 JetStream 去重窗口的最小值。设置非零 `max_age` 会让 NATS 自动删除到期消息，包括未 ACK 的消息，不再保证这些消息保留到应用的 30 天逻辑过期清理。

Session SSE fanout 固定使用 Core NATS，不再提供 Redis Pub/Sub 实现或故障回退。Redis 仍用于平台登录会话等运行时协调能力；详见 [NATS 消息基础设施](nats-messaging-foundation.md)。

本地 `scripts/restart-server.sh` 在清理监听端口前要求存在 `config/config.yaml`，并显式将该路径作为 `CONFIG_FILE` 传给服务。这样脚本不会在缺少配置时按 `PORT=38080` 清理端口、却启动一个没有有效配置的进程。

YAML 使用严格字段解析，未知字段、显式 `null`、类型错误和多文档输入均视为配置错误。加载器只把 YAML 字节解析成一次节点树：先按私有 YAML 输入类型检查节点树，再从同一棵树解码并与代码默认值合并，最后处理路径和跨字段校验。

`auth.smtp` 与同级的 `auth.feishu` 均可选，配置一种即启用一种，同时配置则并行发送验证码与邀请通知，不需要 type 或备用策略。两者都省略时服务不发送通知并接受任意非空验证码，同时记录安全警告。需要真实认证的部署至少完整配置一种；部分配置会拒绝启动。`auth.feishu` 只包含 `app_id` 和 `app_secret`，App ID 在加载边界修剪首尾空白，App Secret 保留 YAML 原值。SMTP 配置在加载边界修剪 `addr` 和 `username` 的首尾空白；`addr` 必须同时包含非空 host 和 port，`username` 必须是邮箱地址。密码保持 YAML 原值，不做静默修剪。

需要区分“未配置”和“显式配置为 `false` 或空列表”的字段，在私有 YAML 输入类型中使用 `optional[T]`。输入模型解析完成后再转换为不含指针和 Optional 的运行时 `Config`。这样 presence 是字段类型的一部分，不依赖字符串路径集合；新增派生默认值时必须显式建模，并由 YAML 输入与运行时配置字段合同测试防止两种类型发生字段漂移。

## 配置与运行时依赖分离

`config.Config` 只表示可以由 YAML 加载、校验和复现的数据，不持有 logger、数据库连接、对象存储 client 或其他进程内对象。`*slog.Logger` 属于运行时依赖：可执行程序通过 `internal/logging` 创建根 logger 后，通过 `api.ServerDeps` 和组件构造函数显式注入。HTTP Server 组装层从根 logger 派生带稳定 `component` 字段的子 logger，各 handler、service、enqueuer 和 worker 保存并使用自己的 logger；数据库入口同样接收 `component=database` logger，并交给持久化 runtime 持有。构造边界通过 `logging.LoggerOrDefault` 统一兼容 nil，组件内部不再读取全局默认 logger。HTTP access middleware 同样使用归一化后的 `component=http` logger 并始终安装；nil 只表示回落到 `slog.Default()`，不用于隐式关闭 access log。

稳定依赖按生命周期归属组件，而不是在每次调用中机械透传。例如 webhook 入队由 `webhooks.Enqueuer` 持有数据库、Webhook 配置和 `component=webhooks` logger，sessions、deployments 与 vaults 只依赖其入队能力；Workbench 路由组持有数据库、Vault service 和 logger，并按请求组织读取 Provider；delivery、batch、object cleanup 和 filestore cleanup 的数据库、对象存储、配置、循环状态与 logger 则由各自 Worker 持有。Worker 的 `RunOnce` 类方法只接收 `context.Context`、worker ID、当前时间等单次执行数据，测试也通过构造 Worker 调用这些方法，不再重复传入稳定依赖。叶子 helper 不接受 logger，应该返回结果或 error，由拥有请求或任务上下文的组件记录。数据库连接和静态组件 logger 不放入请求 context；request context 只承载取消信号、deadline、认证 principal、request ID、trace 等请求域数据。

```mermaid
flowchart LR
    yaml["YAML"] --> config["config.Load → Config"]
    main["main 组装层"] --> rootLogger["根 slog.Logger"]
    config --> serverDeps["api.ServerDeps"]
    rootLogger --> componentLoggers["component 子 logger"]
    componentLoggers --> serverDeps
    componentLoggers --> database["db.Open / persistence runtime"]
    serverDeps --> handlers["Handlers / Services"]
    database --> handlers
    serverDeps --> enqueuer["Webhook Enqueuer"]
    enqueuer --> handlers
    config --> workers["Workers"]
    componentLoggers --> workers
```

该边界让配置比较、序列化和测试保持确定性，也让日志级别、输出 handler 与公共字段由进程入口统一控制。进程入口使用的 console handler 始终输出不含 ANSI 控制字符的纯文本，终端、文件、管道和日志采集器采用相同格式。领域代码不能通过把 logger 塞进 `Config` 来绕过依赖声明，也不能自行创建另一套全局 handler。

Docker Compose 同样只挂载一份完整 YAML，不再通过 `.env` 插值业务字段，也不做 YAML merge。本地 Compose 从受跟踪的无密钥模板 `deploy/docker-compose/oma-server.yaml` 初始化 gitignored 的 `deploy/docker-compose/oma-server.local.yaml`，并只读挂载后者；密码、API key 和私钥路径只能写入本地文件。生产环境应由容器平台或 Secret Manager 将受权限保护的完整 YAML 只读挂载到同一目标路径。

## 从 `.env` 迁移

从旧版环境变量配置切换到 YAML 是 breaking change。新版本不会读取 `.env`，也不会在 YAML 缺失时回退到业务环境变量；部署升级前必须先准备完整配置文件。建议从 `config/config.example.yaml` 复制最小配置，再根据下表迁移实际覆盖值：

| 旧环境变量                                                          | YAML 字段                                                                  | 迁移说明                                                                          |
| ------------------------------------------------------------------- | -------------------------------------------------------------------------- | --------------------------------------------------------------------------------- |
| `APP_ENV`                                                           | `env`                                                                      | `development` 改为 `dev`，`production` 改为 `prod`                                |
| `ADDR`                                                              | `server.addr`                                                              | 保留原监听地址                                                                    |
| `DATABASE_URL` / `DB_AUTO_MIGRATE`                                  | `database.url` / `database.auto_migrate`                                   | `auto_migrate` 未配置时按 `env` 派生                                              |
| `REDIS_URL`                                                         | `redis.url`                                                                | 直接迁移                                                                          |
| `S3_ENDPOINT` / `S3_BUCKET` / `S3_REGION`                           | `storage.s3.endpoint` / `bucket` / `region`                                | 同时设置 `storage.type: s3`                                                       |
| `S3_ACCESS_KEY_ID` / `S3_SECRET_ACCESS_KEY` / `S3_FORCE_PATH_STYLE` | `storage.s3.access_key_id` / `secret_access_key` / `force_path_style`      | `force_path_style` 省略时默认 `true`                                              |
| `MAX_FILE_BYTES` / `WORKSPACE_STORAGE_LIMIT_BYTES`                  | `storage.max_file_bytes` / `storage.workspace_limit_bytes`                 | 迁移非默认容量限制                                                                |
| `ANTHROPIC_UPSTREAM_BASE_URL` / `ANTHROPIC_UPSTREAM_API_KEY`        | 无                                                                         | 已删除；启动后在控制台按组织配置 Provider                                  |
| `BATCH_*`                                                           | `batch.*`                                                                  | 后缀转为小写 snake case，例如 `BATCH_UPSTREAM_TIMEOUT` → `batch.upstream_timeout` |
| `E2B_*`                                                             | `e2b.*`                                                                    | 后缀保持小写 snake case；包括连接、debug、template 和 timeout 字段                |
| `ENVIRONMENT_RUNNER_ENABLED` / `ENVIRONMENT_RUNNER_CONCURRENCY`     | `environment_runner.enabled` / `concurrency`                               | 仅在覆盖代码默认值时配置                                                          |
| `ENVIRONMENT_MANAGER_PATH` | 无 | Manager 入口固定为 `/usr/local/bin/environment-manager`，已移除路径配置 |
| `CLAUDE_PATH` | `environment_runner.claude_path` | 路径可使用 YAML 路径展开语法 |
| `CLAUDE_AGENT_VERSION` | 无 | 已删除；Claude Code 版本由 Environment 镜像决定 |
| `CODE_SESSION_SANDBOX_API_BASE_URL`                                 | `code_session.sandbox_api_base_url`                                        | 必须是 sandbox 实际可达地址，不从监听地址推导                                     |
| `CODE_SESSION_JWT_SIGNING_KEY_FILE`                                 | `code_session.jwt_signing_private_key_file`                                | 字段改名；生产环境必须指向稳定只读私钥                                            |
| `CODE_SESSION_UPSTREAM_PROXY_*`                                     | `code_session.upstream_proxy_*`                                            | 迁移 MITM、CA 私钥路径和 SSRF 诊断开关                                            |
| `WEBHOOK_ENDPOINT_URL` / `ANTHROPIC_WEBHOOK_SIGNING_KEY` | 已移除 | 服务端只支持数据库订阅；接收方 SDK 的同名验签环境变量不受影响 |
| `WEBHOOK_EVENT_TYPES` | 已移除 | 事件选择由 workspace 订阅的 enabled_events 管理 |
| 其他 `WEBHOOK_*`                                                    | `webhook.*`                                                                | 后缀转为小写 snake case                                                           |

`POSTGRES_ADMIN_URL`、`PUBLIC_BASE_URL` 和 `CODE_SESSION_API_BASE_URL` 没有 YAML 对应字段。数据库和角色应在部署前准备好；首次启动回退只使用 `database.url` 派生的 maintenance 连接。客户端响应 URL 根据请求地址及受信任反向代理设置的 `X-Forwarded-*` header 构造；sandbox 回调则显式使用 `code_session.sandbox_api_base_url`。

`environment_runner.claude_agent_version` 已删除，升级前须从部署 YAML 中移除；保留该字段会触发未知字段错误，阻止服务启动。

升级步骤：

1. 保留旧 `.env` 的安全备份，不要提交到 Git。
2. 复制 `config/config.example.yaml`，迁移实际覆盖值，并将运行配置权限限制为部署用户可读。
3. 使用 `CONFIG_FILE=/absolute/path/config.yaml go run ./cmd/oma-server` 或等价部署命令验证新版本，再切换流量。
4. 验证完成后从部署系统移除旧业务环境变量，避免形成两份看似有效的配置来源。

需要回滚时，停止新版本，重新部署仍支持 `.env` 的旧二进制或镜像，并恢复升级前的环境变量与启动方式。仅删除 YAML 不能让当前版本回退到 `.env`。

## 示例与完整参考

`config/config.example.yaml` 只包含正常本地开发最常修改的连接、监听和凭证字段，并且可以直接复制为 `config/config.yaml`。其中 `tunnel.public_base_url` 显式对齐默认的本地监听 origin，使 Console 生成的 canonical Tunnel URL 也能被 Managed Agent Runtime Gateway 精确识别；修改 `server.addr` 或本地访问入口时应同步调整。具有稳定代码默认值的 Batch、Webhook、Environment Runner、Bootstrap、容量限制和高级 Code Session 开关不进入最小示例，避免把“支持配置”误解为“启动必须配置”。

`docs/configuration-reference.yaml` 是独立的完整字段参考，列出 `Config` 接受的全部 YAML 字段及安全示例值；它用于查找按需覆盖项，不建议整份复制为部署配置。配置合同测试承担两个方向的防漂移：最小示例必须能经过严格解码和完整校验，且只能包含约定的常用字段；完整参考的字段路径必须与 Go `Config` 的 `yaml` 标签精确一致。

## 路径合同

以下 YAML 字段属于本地路径：

- `environment_runner.manager_artifact.path`
- `environment_runner.claude_path`
- `code_session.jwt_signing_private_key_file`
- `code_session.upstream_proxy_ca_key_file`
- `optional_config_file`

这些字段支持 `${VAR}`、`$VAR` 和 `~/` 展开。引用不存在的路径展开变量会拒绝启动，避免把错误路径静默解析为空。相对路径（包括代码默认路径）以必需的 YAML 文件所在目录为基准。

`/opt/rclone/rclone-filestore` 不在上表中，因为它属于 E2B 镜像内的固定绝对路径，不支持路径展开或部署覆盖。

## 派生默认值

部分默认值依赖其他字段，因此只在 YAML 未显式设置对应字段时派生：

- `database.auto_migrate`：`env` 为 `prod` 时默认关闭，`dev` 时默认开启。
- `bootstrap.seed_api_keys`：未配置时根据 Bootstrap ID 和默认开发 Key 生成一个默认 seed key；显式空列表表示不 seed API key。

`webhook.worker_enabled` 固定默认开启，显式 false 关闭当前实例的投递。

Webhook 全局投递已移除：`webhook.endpoint_url`、`webhook.signing_key`、`webhook.event_types` 均属于未知字段，即便留空也会被严格校验拒绝。升级前停止旧版生产者与 Worker，删除三个字段，再启动新版；依赖旧地址的部署应提前创建 workspace 订阅。本次删除无需数据库迁移，既有订阅和密钥继续有效。保留 Worker 开关、超时、最大尝试次数、持续失败窗口及 allow_insecure 配置。

SDK 测试不再有生产配置或专用默认身份。旧配置与测试的迁移方式见 [SDK 契约测试与真实资源生命周期](sdk-contract-testing.md)。

`code_session.sandbox_api_base_url` 不从 `server.addr` 或其他字段推导。空值会保持为空；需要 sandbox 回调 code-session ingress 时，部署配置必须显式提供 sandbox 可访问的地址。非空值必须是绝对 HTTP(S) URL；生产环境必须使用 HTTPS。Docker Compose 使用 `env: dev`，因此可显式使用 `http://host.docker.internal:38080`。

Observability 使用独立的进程级 YAML 配置：`observability.enabled` 控制 DSH 原生 Session 事件采集、OTLP logs 转发与 Trajectory 查询；`observability.backend` 仅支持 `openobserve`；`observability.content_capture_enabled` 默认 true，关闭时在上报边界替换正文和参数。`observability.otlp` 控制请求体上限和转发超时。OpenObserve 的 `ingestion`、`query` 分别保存写入与查询凭据，默认 logs stream 为 `oma_dsh`，已删除 `traces_stream`。Brain 使用 `OMA_API_URL` 回连 OMA，不依赖 sandbox URL。OpenObserve 凭据只存在于服务端。详见 [DSH 可观测性](ccrv2/dsh-observability.md)。

OpenObserve 是可选运行依赖。可观测性配置不完整时由 HTTP 服务组装层记录 warning 并禁用该组件，不作为整个平台配置加载失败；配置完整但存储不可达时仅上报和查询降级，启动与 readiness 不依赖其健康。本地 dev-init 新模板默认启用独立实例。

这是一次 breaking 迁移：OpenObserve 平铺 ingestion 凭据已删除，改为嵌套的 `observability.openobserve.ingestion.{username,password}` 与 `observability.openobserve.query.{username,password,timeout}`。升级前必须改写 YAML；严格解析不会接受旧平铺键，也不提供兼容层。旧 `code_session.otlp_file_log_enabled`、`code_session.otlp_log_root` 和 `code_session.otlp_log_body_preview_bytes` 也已随本地文件日志功能一起删除。

该地址同时供 MCP Runtime Gateway 使用。Docker Compose 的进程监听端口为容器内 `8080`、宿主机发布端口为
`38080`，因此其部署 YAML 显式使用 `http://host.docker.internal:38080`，不能使用容器监听端口代替。

`tunnel.public_base_url` 是另一个方向的地址：它必须是 MCP 客户端可访问的稳定 public origin，生产使用
HTTPS。它用于生成 canonical Tunnel MCP URL 和 RFC 9728 metadata URL，也用于 OMA 在 Runtime Gateway
内识别“这个 Agent Snapshot URL 属于本进程 Tunnel”。它不能用 `server.addr` 推导，也不能用只在 sandbox
内部可见的 `code_session.sandbox_api_base_url` 代替。

Cloud Session 的固定 Filestore 挂载也使用 `code_session.sandbox_api_base_url` 作为 rclone `service_url`，因此启用 Environment Runner 时该地址必须同时能从 E2B Sandbox 访问 Filestore HTTP 路由。Runner 通过单条 Sandbox shell 命令等待 `/tmp/rclone-mounts/ready`（最长 `20s` 加 `5s` 宽限）并在就绪后就地删除配置文件，仅在就地删除返回退出码 `125` 时回退到有限删除重试与 E2B Files API 校验（详见 [Filestore 设计](filestore.md)）；这些等待与重试参数属于运行时合同，不提供 YAML 配置。

`rclone-filestore` 的路径不是配置项。E2B 镜像合同固定要求可执行文件位于 `/opt/rclone/rclone-filestore`；缺失或不可执行会使该次 Sandbox 启动失败。五个 source、destination、cache、权限、ready/config/state 路径同样属于版本化运行时合同，不能通过租户数据、Session resource 或 YAML 改写。第五个 source 固定为 Filestore `/skills`，以只读方式直接挂载到 `/root/.claude/skills`；destination 由 `rclone-filestore multimount` 内部创建，Runner 不执行独立准备命令。

默认 Docker Compose 是显式的本地开发配置：`env: dev`、`database.auto_migrate: true`，并省略 `code_session.jwt_signing_private_key_file`。Code Session 与 Filestore 各自使用 oma-server 进程级临时 Ed25519 密钥，服务重启会轮换信任并使此前签发的两类 JWT 失效。独立运行的 `cmd/filestore-token` 不会生成另一把临时密钥；手动签发必须为 CLI 与服务配置同一个持久化私钥文件，否则服务无法验证另一个进程签出的 token。生产环境中，两个签发器可读取同一份稳定的只读 Ed25519 私钥，但使用不同的 claims 与验证入口，不会互相代用。生产部署必须使用 `env: prod`、稳定的只读私钥路径并关闭自动迁移；缺少 JWT 私钥时启动边界会拒绝生产配置。

## 领域配置

| 配置类型                  | YAML 节点            | 职责                                                                                     |
| ------------------------- | -------------------- | ---------------------------------------------------------------------------------------- |
| `Config.Env`              | `env`                | 运行模式，只接受 `dev` 或 `prod`                                                         |
| `ServerConfig`            | `server`             | HTTP 监听地址                                                                            |
| `DatabaseConfig`          | `database`           | PostgreSQL 运行连接和自动迁移开关                                                        |
| `RedisConfig`             | `redis`              | 平台会话 Redis 连接                                                                      |
| `NATSConfig`              | `nats`               | 必需的 NATS JetStream 连接和生命周期超时                                                 |
| `TunnelConfig`            | `tunnel`             | Tunnel public origin、hostname alias、Broker TTL、队列与 payload 上限                    |
| `StorageConfig`           | `storage`            | 对象存储类型选择和文件容量限制                                                           |
| `S3Config`                | `storage.s3`         | S3 兼容对象存储连接、bucket 和寻址方式                                                   |
| `BatchConfig`             | `batch`              | Message Batch 限制、worker、lease 和清理策略                                             |
| `SandboxLifecycleConfig`  | `sandbox_lifecycle`  | 长期 idle 回收开关、dry-run 与超时，见 [沙箱生命周期](sandbox-lifecycle.md)              |
| `E2BConfig`               | `e2b`                | E2B provider 连接、模板和超时                                                            |
| `EnvironmentRunnerConfig` | `environment_runner` | Environment runner 并发及 Claude 运行命令                                                |
| `CodeSessionConfig`       | `code_session`       | Code session ingress、sandbox 回调 URL、JWT 和上游代理安全配置                           |
| `ObservabilityConfig`     | `observability`      | DSH 原生事件、OpenObserve ingestion/query 连接与 OTLP logs ingress |
| `TelemetryConfig` | `telemetry` | 服务端 OTel 导出，见[服务端业务可观测性](server-observability.md) |
| `WebhookConfig`           | `webhook`            | Webhook 投递 worker 开关、超时、重试、失败窗口和地址策略                                           |
| `TelemetryExportConfig`   | `telemetry_export`   | OTel 导出投递 worker 开关、并发、超时、重试、失败窗口和开发用地址策略；队列为 `nats.telemetry_export_stream` |
| `BootstrapConfig`         | `bootstrap`          | 本地默认身份和需要 seed 的 API keys                                                      |

### PostgreSQL 连接池默认值与全局超时

`cmd/oma-server` 通过 `db.OpenServer` 拆分为 3 个职责隔离的 `pgxpool`（Yourbatis `database/sql` 包装层通过 `stdlib.OpenDBFromPool` 将 `MaxIdleConns` 固定为 `0` 并复用对应池；River 通过 `database.RiverSQLDB()` + `database.RiverDB()` 使用独立后台池，并通过 `database.ListenerPool()` 永久 `Hijack()` 一条专用 `LISTEN` 连接，见[沙箱生命周期](./sandbox-lifecycle.md#L166-L174)）；CLI 与维护入口保持单池配置：

| 入口 / 池 | 适用路径 | 默认 `max_conns` | 默认 `min_conns` | 默认 `statement_timeout` | 默认 `lock_timeout` | 默认 `idle_in_transaction_session_timeout` |
| --- | --- | --- | --- | --- | --- | --- |
| `db.OpenServer` API 池 | `cmd/oma-server` 在线 HTTP API 与调用方事务 | `48` | `4` | `30s` | `5s` | `30s` |
| `db.OpenServer` River 池 (`RiverSQLDB` / `RiverDB`) | River 队列账务、后台 Worker 业务查询与周期清理 | `16` | `2` | `60s` | `5s` | `30s` |
| `db.OpenServer` Listener 池 (`ListenerPool`) | River `LISTEN/NOTIFY`（含 `1` 条永久 `Hijack()` 连接） | `2` | `0` | 强制 `0`（禁用） | `5s` | `30s` |
| `db.Open` / `db.OpenExisting` | `cmd/migrate`、`cmd/platform-admin`、`cmd/transcript-archive`、`cmd/vault-migrate`、`cmd/dev-init` 等短生命周期 CLI | `4` | `0` | `30s` | `5s` | `30s` |
| `db.Migrate` 临时迁移池 | Goose 迁移与 `CREATE INDEX CONCURRENTLY` | 固定 `1` | 固定 `0` | 固定 `0`（禁用） | `5s` | 固定 `0` |
| `db.EnsureDatabase` maintenance 池 | 首次启动缺库回退建库/建角色 | 固定 `1` | 固定 `0` | 无注入 | 无注入 | 无注入 |

- **配置优先级与校验**：
  - API 池按 `database.url` 中的 `pool_max_conns` / `pool_min_conns` > YAML `database.{max_conns,min_conns}` > 默认值（`48`/`4`）解析；River 池与 Listener 池忽略 DSN 的 `pool_*` 边界，仅受 `database.{river_max_conns,river_min_conns,listener_max_conns}` 与默认值控制。`database.min_conns` 和 `database.river_min_conns` 使用可选字段，显式配置 `0` 时关闭对应池预热而非回退默认值。
  - 超时按 DSN 显式参数（或 `options` 中的 `-c key=` / `--key=`）> YAML `database.{statement_timeout,lock_timeout,idle_in_transaction_session_timeout}` > 上表默认值生效；其中 `database.statement_timeout` 仅覆盖 API 池（River 池固定默认 `60s` 除非 DSN 显式覆盖），Listener 池始终强制 `statement_timeout=0` 以避免长连 `LISTEN` 被中断，`db.Migrate` 始终强制 `statement_timeout=0, lock_timeout=5s, idle_in_transaction_session_timeout=0` 以允许并发建索引同时阻止长时间表锁阻塞线上流量。
  - 启动边界拒绝负数池上限/下限、`min_conns > max_conns`、负数超时及小于 `1ms` 的正超时（防止被截断为 PostgreSQL `0` 导致限流静默失效）。
- **多实例连接预算**：单个满载 `oma-server` 实例最多占用 `48 (API) + 16 (River) + 2 (Listener) + 1 (Hijack LISTEN) = 67` 条连接（迁移期另临时占用 `1` 条）。默认 `postgres:17` 的 `max_connections=100`（97 可用槽位）仅能满足单实例加短生命周期 CLI；部署 2 个及以上饱和实例（例如 2 实例峰值 `134` 连接）必须相应调高 PostgreSQL `max_connections`（或按实例数调低 `database.max_conns` / `database.river_max_conns`），并始终预留迁移与运维余量。River 总队列并发（含邀请投递共 `14`）受限于 `DefaultRiverMaxConns=16`，保留 2 条连接给 River 心跳与完成回写。若部署 PgBouncer，`LISTEN` 必须直连 PostgreSQL 或使用 session pooling（不能使用 transaction pooling），详见[沙箱生命周期](./sandbox-lifecycle.md#L166-L174)。
- **空闲连接与关闭语义**：`pgxpool` 默认 `pool_min_idle_conns=0`，连接健康检查周期 `30s`、最长存活 `30m`、空闲回收 `5m`。进程退出时必须先停止 River（释放被 `Hijack()` 的监听连接），再调用 `DB.Close()` 依次关闭 Yourbatis 包装层、`riverSQLDB` 以及 `listenerPool` / `riverPool` / `pool` 三个底层连接池；仅关闭连接池不会关闭被 `Hijack()` 的监听连接。

### S3 兼容对象存储

`internal/storage` 使用 AWS SDK for Go v2 连接 S3 兼容服务。`storage.Client` 只读取 `storage.s3` 中显式配置的 endpoint、region 和静态 access key/secret，不启用 AWS 默认凭据链或 AWS 服务发现；配置中的 `bucket` 是应用默认 bucket，而不是固定在 client 上的连接属性。调用方通过 `Client.ForBucket(name)` 派生共享底层连接的轻量 `ObjectStore`，因此同一 endpoint、region 和凭证可以访问多个 bucket。无 scheme 的 endpoint 按 HTTP 处理；自定义 endpoint 通过 SDK 的 `BaseEndpoint` 注入，endpoint path 不参与对象路径。endpoint 不接受 URL userinfo，凭据必须通过独立的 access key/secret 配置项提供。`force_path_style` 直接控制 path-style 寻址，默认本地 MinIO 保持开启。

客户端把可选请求 checksum 计算和响应校验限制为 `WhenRequired`，避免依赖部分 S3 兼容服务不支持的 AWS 扩展。HTTP transport 保留 SDK 的连接和 TLS 默认值，并把服务端响应头等待限制为 30 秒；它不设置覆盖整个请求/响应 body 的 client timeout，因此不会因对象较大而中断正常流式传输，完整操作生命周期仍由调用方 context 控制。

上传统一经过 transfer manager：16 MiB 起使用 multipart、分片大小 16 MiB，并支持 batch worker 使用的未知长度 `io.Pipe`。单上传并发固定为 1 是有意的背压与内存边界：每次上传只保留一个在途分片；如需提高吞吐，应先针对目标 S3 服务、网络和 batch 并发做基准测试。失败的 multipart 会在独立的短超时上下文中执行 abort。

启动时对默认 `storage.ObjectStore` 先用 `HeadBucket` 检查；其他 bucket 的对象存储可在对应使用边界显式调用 `Ensure`。有 HTTP 状态时只有 404 才触发创建，没有 HTTP 状态的 SDK 错误则识别 `NotFound` 或 `NoSuchBucket`。HTTP 403、5xx 和网络错误保持失败关闭。多个实例并发建桶时，`CreateBucket` 的 HTTP 409，或没有 HTTP 状态时的 `BucketAlreadyExists` / `BucketAlreadyOwnedByYou`，不会直接视为成功，而是再次执行 `HeadBucket`，只有当前凭证确实可访问时才继续启动。`GetObject` 响应缺少 `Content-Length` 时，内部对象大小为 `-1`；平台预览不发送错误的零值 `Content-Length`，而是按未知长度流式返回。

新增进程级配置时，应放入拥有该行为的领域配置并定义严格的 YAML 字段。资源 handler 可以依赖根配置，但不得把数据库行、HTTP DTO 或 organization/workspace 业务配置塞入进程配置。需要动态更新、租户 scope、权限或审计的配置应继续通过 API 和数据库管理。

根 `Config` 只在 `main` 和 `internal/api` 等组装边界用于分发依赖。`internal/runtime/e2bruntime` 的 provider 只接收 `E2BConfig`，`internal/webhooks` 的 handler、enqueue 和 worker 只接收 `WebhookConfig`；调用方必须在进入领域包前显式传入 `cfg.E2B` 或 `cfg.Webhook`。E2B SDK 的 `ConnectionOpts` 映射由 `e2bruntime.ConnectionOptsFromConfig` 唯一维护，避免生产与 E2E 调用遗漏同一配置字段。

## 兼容与安全合同

- `CONFIG_FILE` 只选择 YAML 文件；业务环境变量不参与配置合并。
- LLM Provider 是数据库中的组织业务数据，不属于 `config.Config`。进程 YAML 不再包含 `anthropic_upstream`。
- Provider 可以有多个，每个包含不可变 slug、base URL、Vault 信封加密 Key 和上游模型 ID 列表；对外模型 ID 为 `{slug}/{upstream_model_id}`，转发前替换回上游 ID，不做别名或默认回退（见 [messages-proxy](messages-proxy.md)）。
- Environment Runner 直接使用 Agent Snapshot 保存的完整模型 ID。`environment-manager` v0 仍把该值投射为 Claude Code 所需的 `ANTHROPIC_MODEL`、`ANTHROPIC_DEFAULT_OPUS_MODEL`、`ANTHROPIC_DEFAULT_SONNET_MODEL` 和 `ANTHROPIC_DEFAULT_HAIKU_MODEL`；Provider Key 不进入 sandbox。
- 数据库配置不接受独立的管理员 URL 或管理员凭证；启动回退只能使用 `database.url` 派生的 maintenance DB 连接和当前系统用户候选。
- Provider API Key 只以数据库密文存在，Webhook signing key 等进程秘密只存在于服务端配置边界；二者都不得进入 sandbox payload 或日志。
- JWT 和 CCR MITM 私钥继续通过只读文件路径配置；路径校验仍在相应的 code-session 启动边界执行。
- `config/config.yaml`、`config/secrets/` 和 `deploy/docker-compose/oma-server.local.yaml` 中的真实秘密已加入 `.gitignore`；仓库提交的 `config/config.example.yaml`、`deploy/docker-compose/oma-server.yaml` 和 `docs/configuration-reference.yaml` 只使用无真实凭证的示例值。
- `BootstrapConfig` 只承载本地初始化数据，不能演变为租户级业务配置。

## 验收

S3 兼容性测试是显式启用的真实服务测试，覆盖重复建桶、小对象、超过 16 MiB 的已知长度 multipart、未知长度 `io.Pipe` multipart、下载和删除。至少设置 endpoint；其余变量默认使用本地 MinIO 配置：

```bash
OMA_S3_INTEGRATION_ENDPOINT=http://127.0.0.1:9000 \
OMA_S3_INTEGRATION_BUCKET=claude-files \
OMA_S3_INTEGRATION_REGION=us-east-1 \
OMA_S3_INTEGRATION_ACCESS_KEY_ID=minioadmin \
OMA_S3_INTEGRATION_SECRET_ACCESS_KEY=minioadmin \
  go test -tags=integration ./internal/storage -run '^TestS3CompatibleIntegration$' -count=1 -v
```

发布前应使用实际部署的 S3-compatible 产品版本或镜像运行同一组测试；测试对象会清理，但测试创建的 bucket 默认保留。需要验证真实建桶并自动清理时，应使用以 `oma-storage-test-` 开头的唯一临时 bucket，并设置 `OMA_S3_INTEGRATION_DELETE_BUCKET=1`；测试会在对象删除后删除该 bucket，并拒绝删除不符合临时命名约束的 bucket。

修改 Go 配置类型、加载器或调用方后，至少运行：

```bash
go test ./... -count=1
just lint
just dead-code
just duplicates
just complexity
```

供应商模板目录由可选的 `llm_provider_presets_file` 独立 JSON 提供，属于部署共享默认值；它不包含凭据，也不会覆盖数据库中的 Provider 实例。未配置时使用内置目录。控制台只读此目录，不提供默认模型回写接口；发现和编辑的模型仅保存到当前组织的 Provider 实例。显式配置的目录文件无需写权限；具体格式与部署要求见配置文档。
