# 多 worktree 开发环境与初始化方案

状态：已实现。初始化 CLI 位于 `cmd/dev-init`（`just dev-init` / `just slot-info`），
核心逻辑在 `internal/devinit`。本文描述当前行为、恢复约定与验收边界。

开发者操作步骤见[本地开发环境使用指南](../development-guide.md)，包括首次初始化、Brain 模式配置和 Herdr 日常重启。

## 目标

每个 worktree 绑定一个固定的本地开发环境，隔离任务领取、数据库迁移、消息、对象存储、登录状态和监听端口。通过一条命令初始化开发账号、组织、两个 workspace、四个 API key，以及从文件读取的 model providers。

每个环境使用独立 Compose 栈，包含 PostgreSQL（`max_connections=200`，适配 3 个 `oma-server` 副本默认每实例 `database.max_conns=20` 及多个本地 worker）、Redis、三节点 NATS、MinIO、e2b-local 和 Caddy 本地负载均衡器。共享 Docker daemon，但网络和卷按项目隔离。外部服务账号的额度和账号级资源仍然共享。

## 命令与日常使用

仓库跟踪 `.codex/environments/environment.toml`，将 Codex 本地环境的 setup
配置为 `just dev-init`，cleanup 配置为 `just dev-recycle --yes`。使用该本地环境
创建新 worktree 时自动初始化，归档并清理 worktree 时先回收开发环境。
回收失败时保留 worktree 和环境登记，修复后重试；手动通过 Git 创建或删除
worktree 时仍需显式执行对应命令。`.codex/` 下的其他本地文件继续忽略。

本环境配置统一使用 `.run/`，镜像前缀、LLM provider 配置和凭证常驻本机 `~/.oma-dev/`，
各 worktree 的初始化文件显式引用同一份 provider 定义。`config/` 中的配置文件
仅作为模板，开发初始化与重启不再读取旧的 `config/config.yaml`。
开发模板将 `code_session.upstream_proxy_disable_ssrf_protection` 设为 `true`；首次初始化复制该值，已有 `.run/config.yaml` 不会被覆盖。

```text
.run/
  config.yaml
  dev-init.yaml
  secrets/
  env.json
  generated/
    config.yaml
    config.server-1.yaml
    config.server-2.yaml
    config.server-3.yaml
    caddy/
      Caddyfile
    state.json
    credentials.json
    stack.env
    e2b-local.yaml
    secrets/
```

`just dev-init` 通过 `scripts/dev-init.sh` 统一准备 hook、依赖与 Go 生成文件，
默认读取 `.run/dev-init.yaml`，也允许显式指定初始化文件。默认入口在输入缺失时
自动生成本环境配置、JWT 和 CA 私钥与 Vault KEK；配置默认启用 Brain，
新建初始化文件的 `model_providers_file` 指向 `~/.oma-dev/model-providers.yaml`
的绝对路径。共享文件缺失时从模板创建，用户首次填写模型和凭证后重跑同一命令。
已有配置、共享文件与密钥不覆盖；已绑定环境缺少输入时拒绝重新生成密钥。

首次生成的本地 `.run/config.yaml` 设置 `code_session.upstream_proxy_disable_ssrf_protection: true`，允许 Clash/TUN 将公网域名解析为 `198.18.0.0/15` Fake-IP 时使用沙箱代理。该设置仅属于 dev-init 的本地配置准备，放开代理拨号层的私网地址过滤，仍保留租户鉴权和 Environment 网络策略。通用配置模板与生产默认继续启用 SSRF 防护。已有 `.run/config.yaml` 不自动覆盖，使用 Fake-IP 的现有环境需显式设置该项并重启后端。

共享文件采用同目录临时文件与不可覆盖的硬链接发布，多个 worktree 同时准备时
只保留第一个完整文件。本环境准备与初始化分别使用文件锁防止重复写入。
配置准备只针对默认初始化文件，自定义初始化文件保留显式准备输入的行为。

`fixed_secrets_dir` 和 `model_providers_file` 支持相对于初始化文件目录的路径；
本环境固定密钥放在 `.run/secrets/`，生成密钥副本和 Brain token 放在
`.run/generated/secrets/`。基础配置中的相对路径以 `.run/config.yaml` 的目录解析。
共享 provider 凭证直接写在 `~/.oma-dev/model-providers.yaml` 的 `api_key` 字段中，
该文件权限为 `0600`；准备入口不再创建共享 `secrets/` 目录。共享定义更新后，各环境需分别执行
`just dev-init --update`，日常重启不会同步数据库中的 provider。

```mermaid
flowchart LR
    Base[.run/config.yaml] --> Generate[生成运行配置]
    Init[.run/dev-init.yaml] --> Generate
    Inputs[.run/secrets] --> Init
    Shared[~/.oma-dev/model-providers.yaml 与凭证] --> Init
    State[.run/generated/state.json] --> Generate
    Generate --> Runtime[.run/generated/config.yaml]
    Runtime --> Services[后端 Brain Web]
```

清理环境仅删除 `.run/env.json` 和 `.run/generated/`，保留人工配置与
`.run/secrets/`。这样清理后可以直接重新初始化，不需要重新填写 provider 凭证。
旧布局不自动覆盖迁移，升级时需停止服务并保留环境身份、凭证与输入配置，
再调整路径；操作步骤见开发指南的旧布局迁移部分。

入口如下：

```bash
just dev-init
just slot-info

just restart-server
just restart-web
just restart-brain
```

在 Herdr 终端内执行 `just restart`，可在同一个终端窗口中重启三个服务。
`scripts/restart-dev.sh` 每次在当前 Herdr workspace 中按服务名称和 worktree
工作目录查找旧服务分屏，确认是本环境服务后发送 Ctrl+C，等待最多 30 秒返回
shell，全部停止后关闭这些旧分屏。未知程序和其他 worktree 的分屏不会被中断
或关闭。从服务分屏自身执行会被拒绝，应在独立控制分屏执行。

随后新建 `OMA services` 标签页。绑定环境将左侧拆分为 `oma-server-1`、`oma-server-2`、`oma-server-3` 三个独立后端分屏（挂在本环境 Compose Caddy 负载均衡器后，统一对外暴露同一个 `http://oma-<name>-api.localhost` 域名），执行服务和 Web 位于右侧上下分屏；未绑定环境左侧保持单个 `oma-server` 分屏。
Harness 模式会在左侧最下方分屏下增加 `harness-status` 分屏。
每个新分屏最多等待 30 秒进入空闲 shell；初始化期间出现临时前台进程只等待，
不发送中断，也不提前写入启动命令。`oma-server-1` 先编译一次二进制、分配 3 个实例端口、刷新 Caddy 负载均衡配置并完成数据库迁移与监听，随后 `oma-server-2`、`oma-server-3` 复用已编译二进制依次就绪；在任一后端分屏按 Ctrl+C 可模拟单节点故障转移，执行 `just restart-server <1|2|3>` 可单独重启对应实例。脚本等待全部后端监听成功后，读取生效的
`environment_runner.cloud_harness` 配置。开启时将右上执行分屏拆分为 `oma-harness-1`、`oma-harness-2`、`oma-harness-3` 三个分屏，分别调用 `just restart-harness <1|2|3>`（其中 `2`、`3` 传入 `--reuse-build` 复用首次编译产物，并为每个副本写入 `.run/generated/ctl/worker-<1|2|3>.json` 运行态文件）启动常驻 Worker；否则调用 `just restart-brain` 并使用 `oma-brain` 分屏。
Harness 启动器在绑定环境中读取生成配置和当前 portless API alias。它通过临时文件原子构建一次，启动一个常驻
Worker 进程，并在进程退出后重新启动。Worker 连接数据库并绑定 JetStream consumer 后输出就绪日志。
Worker 边拉取边执行，不同 Session 的投递可以在同一进程中并行处理，多个 Worker 分屏可同时竞争领取任务。
脚本等执行服务就绪后启动 Web，每次使用唯一就绪标记。状态分屏在 Web 就绪后启动，
每秒查询全部 Worker 执行分屏，展示每个 Worker 当前进行中的 agent loop 数量及总活跃 loop 数。同一投递的模型和工具
阶段计为一个 loop。等待新投递或已挂起等待外部结果的输入不计入。进程信息不可用或日志无法对应
当前 Worker 时显示 `—`。面板按处理循环记录最近一条结束输入的阶段、结果和耗时，并单独显示
上一个 Worker 进程的退出状态与存活时长。
启动器停止或执行分屏消失时，监视进程退出。再次执行 `just restart` 时，状态分屏随本
worktree 的旧分屏一起关闭。

启动全部成功后才切换到服务标签页；失败时控制分屏显示服务名、panel ID、
失败阶段及该分屏最近 30 行输出，停止后续启动并保留新分屏。脚本回归入口为
`bash scripts/tests/restart-dev_test.sh`，通过模拟 Herdr 验证等待、替换、拒绝误关、
任务阶段、交错执行的 agent loop 计数、退出记录及失败诊断。

三个服务就绪后，脚本汇总输出当前环境的 Web 与 API 完整 HTTP URL。
交互终端使用 OSC 8 超链接，重定向输出或 `TERM=dumb` 时使用纯文本 URL。

每个服务的启动等待默认最多 180 秒，可通过 `HERDR_DEV_START_TIMEOUT_MS` 调整。
超时或命令失败时停止后续启动，保留分屏供排查；已经启动的服务继续运行。
脚本依赖 Herdr、just 和 Bun，必须在 Herdr 内运行。退出或 detach Herdr 客户端
不等于停止服务；在对应分屏按 Ctrl+C 停止服务。

| 命令                       | 职责                                               |
| -------------------------- | -------------------------------------------------- |
| `dev-init [FILE]`          | 默认使用 `.run/dev-init.yaml`，初始化配置、依赖资源、固定密钥和开发数据 |
| `dev-init [FILE] --update` | 显式更新已登记资源的可修改配置                     |
| `slot-info`                | 显示环境名称、访问地址、资源名称和初始化状态       |
| `pg`                       | 用 `psql` 连接当前 worktree 的应用数据库          |
| `restart-server [1\|2\|3]` | 使用当前环境配置启动全部 3 个后端副本或指定单副本，并挂入 Caddy LB |
| `restart-harness [1\|2\|3]` | 使用当前环境配置启动全部 3 个 Harness Worker 副本或指定单副本 |
| `restart-web`              | 使用当前环境的前端端口和后端代理目标               |
| `restart-brain`            | 使用当前环境的 API 地址和 Brain claim token        |
| `dev-ctl ...`              | 进程外控制面：查询多副本状态，按副本或 `session_id` 注入 `kill`/`stop`/`start`/`restart` 及沙箱控制 |

日常重启只读取已准备好的配置，不同步开发数据、不轮换密钥，也不覆盖页面修改。未启用环境初始化的 worktree 保留现有运行方式。

`just pg` 读取工作树的 `.run/generated/config.yaml`，未绑定时读取 `.run/config.yaml`。连接默认使用 `public` schema，配置里的 `search_path` 或连接 `options` 可以指定应用使用的其他 schema。额外参数原样交给 `psql`，例如 `just pg -c '\dt'`。只有这个命令需要本机安装 `psql`。

## 环境名称与归属

环境名称从 worktree 路径派生，保存在 `.run/env.json`，绑定后保持稳定。
主 checkout 使用仓库目录名，linked worktree 使用区分该 checkout 的父目录名。
同 clone 内重名由注册表追加后缀。资源身份同时包含独立的 env_id。

- 重复初始化复用同一身份，未完成登记也不会重新分配名字或 env_id。
- 目录移动后用当前真实路径刷新本地绑定和公共 Git 目录中的注册表。
- 旧路径仍存在时拒绝把同一绑定迁移到另一路径，避免复制绑定后接管活跃环境。
- 跨 clone 同名会触发 Docker 资源身份冲突，不能自动复用或删除对方资源。
- 初始化失败保留绑定和恢复状态；三个启动入口拒绝未完成环境。
- `just dev-teardown --yes` 回收本环境；`--orphans --yes` 回收路径已不存在的环境。

## 资源与地址隔离

以名字 `feature-x` 为例：

| 项目 | 配置 |
| --- | --- |
| Compose 项目 | `oma-feature-x` |
| 后端 LB 入口地址 | Caddy host 网络监听 `api_port`，记录在 `state.json` `runtime.api_port` |
| 后端实例监听地址 | 3 个 loopback 动态端口，记录在 `state.json` `runtime.api_server_ports` |
| 前端监听地址 | loopback 动态端口，记录在 `state.json` `runtime.web_port` |
| 后端稳定地址 | `http://oma-feature-x-api.localhost`（portless 转发至 Caddy LB） |
| 前端稳定地址 | `http://oma-feature-x-web.localhost` |
| Vite `VITE_API_PROXY_TARGET` | runtime API 端口存在时直连 `http://127.0.0.1:<api_port>`（Caddy LB），避免 portless 二次代理回环 |
| DSH `OMA_API_URL` | portless 发现的后端名字地址 |
| PostgreSQL、Redis、NATS、MinIO、Caddy | 本环境 Compose 栈中的独立实例与卷 |
| 数据库和 bucket | 沿用基底配置名称，各栈内部独立 |
| Brain claim token、客户端 API key | 本环境独立随机生成 |

```mermaid
flowchart LR
    Client["浏览器 / SDK / Brain / Harness"] -->|"http://oma-feature-x-api.localhost"| Portless["portless (:80)"]
    Browser["浏览器"] -->|"http://oma-feature-x-web.localhost"| Portless
    Portless --> Vite["Vite (:web_port)"]
    Portless --> Caddy["Caddy LB (:api_port)"]
    Vite -->|"直连 127.0.0.1:api_port"| Caddy
    Sandbox["E2B Sandbox"] -->|"host.docker.internal:api_port"| Caddy
    Caddy -->|"round_robin + flush_interval -1"| S1["oma-server-1 (:p1)"]
    Caddy -->|"round_robin + flush_interval -1"| S2["oma-server-2 (:p2)"]
    Caddy -->|"round_robin + flush_interval -1"| S3["oma-server-3 (:p3)"]
```

运行端口由初始化和重启入口探测，不从编号计算。初始化重跑保留已有 API/web
端口；重启先停当前 worktree 旧实例，再探测新端口。基础设施端口以已运行且
归属正确的容器发布信息为准，健康栈复用，异常栈由 Compose 协调恢复。

独立数据库隔离 DSH、Runner、River 后台任务和 goose 迁移版本。任务领取 SQL
不增加环境标签，也不引入 worker pool。

## 前端、后端与 DSH 地址一致性

三个启动入口消费同一份已解析环境配置，不能分别推导端口。

```mermaid
flowchart TD
    Binding[当前 worktree 环境绑定] --> Config[统一解析的环境配置]
    Config --> Server[后端监听地址]
    Config --> Web[前端端口与 Vite 代理目标]
    Config --> Brain[DSH API 地址与 claim token]
    Config --> Resources[数据库 Redis bucket NATS]
```

启用环境隔离后：

- 只停止已记录且属于当前 worktree 的实例，再探测新端口；记录中的端口被其他 worktree 或进程占用时保留对方进程，继续探测空闲端口并更新 runtime 与 alias，不因旧端口记录失效而中断重启。
- 重启脚本只停止确认属于当前 worktree 的服务；无法确认旧监听进程归属时保留该进程，并继续探测空闲端口。
- 临时 `PORT`、`API_PORT`、`OMA_API_URL` 等值与绑定配置冲突时，报错，不静默选择其中一个。
- DSH 显式接收当前环境的 API 地址和 claim token，避免 `.env` 中的默认地址覆盖它们。
- 如果配置了 diagnostics 固定监听端口，也需要单独检查冲突。
- 重启后端保留先完成 Go 代码生成、再停止旧服务的顺序。

未启用环境隔离时保留现有脚本语义，包括前端遇到其他 checkout 占用端口时顺延。

浏览器通过 `oma-<name>-web.localhost` 访问，隔离各环境 Cookie。portless 使用纯 HTTP；首次需要 `sudo portless proxy start --no-tls`。未安装 portless 的绑定环境拒绝启动。

前端继续通过现有相对路径和 Vite 代理访问后端，不改变 `/api`、`/v1`、`/auth`、`/oauth`、`/web-api` 的 API 语义。

`tunnel.public_base_url` 可以使用生成的本地地址，但远端 sandbox 或容器需要访问时，必须显式配置其可达地址。不能对所有运行模式强制使用 `127.0.0.1`。

## 本机镜像前缀

`~/.oma-dev/images.yaml` 是所有 worktree 共用的本机镜像配置，权限为 `0600`。默认入口从 `config/images.example.yaml` 补齐缺失文件，已有内容不覆盖，包括已经准备好 `.run/` 的环境。

```yaml
prefix: ghcr.io/superduck-ai
```

`prefix` 是 registry 与可选 namespace，不包含协议、凭据、镜像名或 tag。首尾空白及末尾 `/` 在读取边界规范化，空值或文件缺失时使用公开默认前缀。非法输入、未知字段、符号链接和多份 YAML 文档会被拒绝。

Compose 的 init-envd 与 e2b-local 使用生成的 `stack.env` 中的 `OMA_E2B_LOCAL_IMAGE=<prefix>/e2b-local:latest`。默认沙箱模板使用 `<prefix>/managed-agent-sandbox:latest`。空模板、`managed-agent-sandbox`、旧的 `oma/managed-agent-sandbox:latest` 与公开默认镜像会按本机前缀解析；显式自定义模板保持原值。PostgreSQL、Redis、NATS、MinIO 等基础设施镜像不受这个应用镜像前缀影响。

私有镜像地址只写入本机 `images.yaml`、忽略的 `.run/generated/` 及对应数据库资源，不进入源码、测试或文档。前缀变更后执行 `just dev-init --update`：既有默认模板会迁移到新配置，生成状态记录上次管理的默认模板引用，只有数据库值仍与该引用一致或仍为已知旧默认模板时才更新；页面设置的自定义模板保留。镜像需要预先构建或拉取；初始化不自动推送镜像。复用健康栈时也检查生成的 stack.env，镜像引用变更会重建当前环境的网关；失败时恢复原网关配置与 stack.env，允许重试。

普通单测覆盖公开默认值、私有前缀映射、自定义模板保留、输入校验、配置权限与重复准备，以及只变更镜像引用时的网关刷新与失败重试。

## 本机 Web Search 共享配置

`~/.oma-dev/web-search.yaml` 是所有 worktree 共用的本机 Web Search 配置，权限为 `0600`。默认入口从 `config/web-search.example.yaml` 补齐缺失文件，已有内容不覆盖，包括已经准备好 `.run/` 的环境。

```yaml
search_provider: deepseek
providers:
  deepseek:
    api_key: "your-deepseek-api-key"
```

文件缺失或保持模板空值（`search_provider: ""`、`providers: {}`）时不启用搜索厂商。非法输入、未知字段、`null` 值、符号链接、多份 YAML 文档或不符合 `webtools.Load` 约束的厂商/密钥配置会被拒绝。

`dev-init` 与 `set-runtime` 加载基础配置时合并共享配置：如果当前 worktree 的 `.run/config.yaml` 未显式设置 `web_tools`，则使用 `~/.oma-dev/web-search.yaml` 并写入 `.run/generated/config.yaml`（及多副本 `config.server-*.yaml`）；`.run/config.yaml` 显式配置了 `web_tools` 时优先保留本 worktree 的覆盖值，且共享密钥不回写进 `.run/config.yaml`。修改 `~/.oma-dev/web-search.yaml` 后执行 `just restart-server`（或 `just dev-init`）即可刷新生成配置并生效。

## 本地沙箱配置

绑定环境的生成配置统一连接本环境 e2b-local，并启用 `e2b.local_port_lookup`。`e2b.local_service_host` 固定为 `127.0.0.1`，使后端通过宿主机回环地址访问 Docker 发布端口，不依赖网关返回的虚拟机或局域网 IP。当 `e2b.local_port_lookup` 启用时，`E2BProvider.Create` 在返回句柄前会从宿主机侧短暂轮询沙箱 `envd` 的 `/health`（上限 5 秒，对瞬时 `ECONNREFUSED` / 传输建连错误指数退避重试，失败或超期时 best-effort 清理刚创建的容器），以屏蔽 e2b-local 在虚拟机内探测健康后 macOS 宿主机端口转发尚未完全就绪导致的首次直连失败。当 `.run/config.yaml` 未显式设置 `e2b.sandbox_timeout` 时，生成配置默认写入 `120s`（显式值保留），避免本地 Docker 并发创建耗时偏长时沙箱刚创建即触发云端 30s 过期休眠。空 `e2b.api_key` 使用符合 SDK `e2b_` 加十六进制格式要求的本地占位值 `e2b_0000000000000000000000000000000000000000`，用于通过 SDK 创建请求前的凭据校验；显式 API key 保留。空模板或云端默认模板 `managed-agent-sandbox` 映射为本机镜像前缀下的 `managed-agent-sandbox:latest`，自定义镜像引用保留。初始化前应构建或拉取该镜像。

`code_session.sandbox_api_base_url` 生成为 `http://host.docker.internal:<当前 API 端口>`，每次重启后随动态端口更新。该地址用于本地容器回调宿主机 OMA，需要 Docker 提供 host.docker.internal 解析。

生成 e2b-local 配置时读取沙箱镜像的 Docker architecture，选择对应的 `envd-linux-amd64` 或 `envd-linux-arm64`，并绑定本环境命名卷 `oma-<name>-envdbin`，同时默认设置 `max_concurrent_creates: 4` 与 `max_concurrent_deletes: 4` 限制单环境并发容器创建/销毁对共享 Docker daemon 的争用。镜像不存在或架构不支持时初始化报错。init-envd 将缺失或版本不一致的 envd 文件同步写入 `oma-<name>-envdbin` 命名卷，沙箱容器直接从该卷以只读方式挂载 `/opt/envd`。当 `.run/config.yaml` 配置了 `environment_runner.manager_artifact.path` 时，生成配置额外为 e2b-local 添加 `docker.extra_mounts` 将命名卷 `oma-<name>-managerbin` 只读挂载到沙箱 `/opt/env-runner-ro`，并在栈启动或配置刷新时将本地制品按 `/<sha256>/environment-manager` 原子写入该卷；Runner 在本地模式下优先验证版本并原子切换软链，缺失或版本不匹配时仍回退到原有的 Files API 上传路径。本地 Caddy 反向代理在 `reverse_proxy` 中禁用上游空闲连接复用（`transport http { keepalive off }`），避免容器内 Caddy 跨宿主机回环复用连接与 `oma-server` 的空闲超时发生竞态导致瞬时 `502 unexpected EOF`。复用健康栈时仍重新生成配置，配置变化则重建本环境的 e2b-local 并等待健康状态（Caddy 配置变更通过 reload 或重建生效）。

已有 workspace 的默认环境可能仍保存旧的 `managed-agent-sandbox` 模板。运行 `just dev-init --update` 会在 Yourbatis 事务中锁定已登记的默认环境，将仍使用已知默认模板且没有 build job 的 E2B 环境更新为当前本地模板。普通重复初始化和自定义模板保持原值。

普通单测覆盖生成配置中的凭据、模板、端口解析开关和回调地址，以及 envd 架构替换；生成凭据通过真实 SDK 创建入口请求进程内 HTTP 服务，防止仅检查非空却遗漏 SDK key 格式限制。真实沙箱创建与回调需要单独进行集成验收。

## 初始化后的开发数据

每个 workspace 初始化一个名为 `default` 的云端执行环境，使用当前 E2B 模板、空软件包列表与 `networking.type: unrestricted`，允许不受限的外网访问。环境 UUID 和 external ID 在创建前写入恢复状态；失败重试复用相同身份。已有 worktree 再运行 `just dev-init` 也会补齐该环境。重复初始化不覆盖页面修改，已登记环境被删除或归档时报错，不静默恢复。

```text
组织：OMA Local
├── model providers
└── 用户：test@oma.ai，组织管理员
    ├── default，默认 workspace
    │   ├── default-key-1
    │   └── default-key-2
    └── secondary，普通 workspace
        ├── secondary-key-1
        └── secondary-key-2
```

- `test@oma.ai` 可以访问两个 workspace，并作为四个 API key 的创建人。
- 普通 workspace 建立对应成员关系；默认 workspace 遵循现有权限规则。
- 新环境只有上述测试账号和四个初始化 API key，不额外创建 `admin@example.local` 或第五个默认 key。
- 登录继续沿用现有邮箱验证码流程，不增加密码登录或新的鉴权绕过。
- 已有数据库不自动删除历史账号、workspace 或 key；无法安全复用时报告冲突。显式 `--update` 检测到已登记组织缺失时，将旧 state 和 credentials 以 0600 权限备份至生成 secrets 目录的 `update-recovery.json`，先按配置用户邮箱与组织名查找恢复候选。唯一候选必须拥有 admin 用户，复用该组织、用户和名称及默认标记一致的 workspace，只补齐缺失 workspace；多个候选或非 admin 候选时报错，不创建更多同名组织。无候选时才分配新组织和用户。API key、environment 和 provider 重新登记并轮换本地 API key；环境绑定、基础设施端口、固定密钥与 Brain token 保留，仅显式 `--update` 允许上述候选复用，不删除数据库残留资源。新的 pending 身份在写库前持久化，失败后重跑沿用该身份。

开发身份事务支持已存在的组织与用户，按组织范围和 external ID/UUID 验证 workspace，拒绝身份冲突及归档记录，并原子补齐缺失 workspace。回归包括缺失 workspace 的补齐与重复执行、恢复候选歧义和非管理员拒绝。

当前基础 seed 会创建并更新默认用户和资源。启用开发初始化模式后，必须调整其调用关系，使其与文件初始化使用一致的数据来源，防止后续重启把测试用户改回原默认账号。未启用此模式时保留原行为。

## 初始化文件

开发数据通过一个入口文件描述，provider 定义引用独立文件，便于各 worktree 共用。

`dev-init.yaml` 示例：

```yaml
version: 1

fixed_secrets_dir: ./secrets

organization:
  name: OMA Local

user:
  email: test@oma.ai
  name: Local Test
  role: admin

workspaces:
  - ref: default
    name: default
    is_default: true
    api_keys:
      - ref: key-1
        name: default-key-1
      - ref: key-2
        name: default-key-2

  - ref: secondary
    name: secondary
    is_default: false
    api_keys:
      - ref: key-1
        name: secondary-key-1
      - ref: key-2
        name: secondary-key-2

model_providers_file: /home/you/.oma-dev/model-providers.yaml
```

调试独立的本地沙箱提供方时，可在 `dev-init.yaml` 显式填写 `local_e2b_api_url`，例如 `http://127.0.0.1:43268`。生成配置和标准重启会把 E2B 的 `api_url`、`sandbox_url` 同时指向该地址，保留本地端口查询协议以及其他服务的端口。独立提供方由使用者启动和维护，开发环境仍保留原 Compose 基础设施。未设置时继续使用本环境 Compose 的 E2B 端口；地址在初始化文件入口校验，不接受凭据、查询参数或片段。

`ref` 是初始化配置内的稳定引用，与显示名称分开。API key 的引用在所属 workspace 内唯一。数据库资源继续使用 UUID 和现有 external ID 机制，引用与实际 ID 的映射保存在环境状态中。

组织初始化不假设现有数据库具备组织 external ID 字段，也不按名称自动接管无归属记录。新环境创建后登记组织 UUID；已有默认组织只能经过明确的归属校验后复用。

所有相对文件路径按声明它的配置文件目录解析。严格校验未知字段、重复引用、缺失密钥、默认 workspace 数量以及资源归属。

第一版开发配置要求一个测试用户、一个组织、两个 workspace，并且每个 workspace 声明两个 API key。

## Model provider 文件

`model-providers.yaml` 示例：

```yaml
version: 1

providers:
  - name: primary
    slug: primary
    api_backend: messages
    base_url: https://api.anthropic.com
    api_key: "填写服务商提供的 API key"
    model_ids:
      - your-model-id

  - name: compatible
    slug: compatible
    api_backend: chat_completions
    base_url: https://provider.example
    api_key: "填写服务商提供的 API key"
    model_ids:
      - another-model-id
```

- 支持现有 `messages` 和 `chat_completions` backend。
- 默认开发配置直接使用 `api_key`。解析器仍支持 `api_key_env` 和 `api_key_file`，三者必须三选一。
- 每个文件定义在组织中创建一条 provider，两个 workspace 使用同一组织模型目录。新连接的 `created_by_account_uuid` 为 NULL，表示系统创建。
- 文件中的 `slug` 是新建记录的候选值，省略时使用 `default`。分配时检查整个组织，冲突时依次尝试 `-2`、`-3` 等后缀，并将结果限制在 32 字符内。模型引用使用数据库中的实际 slug。
- 重跑优先按状态登记的 external ID 查找，保留实际 slug，不重分配或改写模型引用。旧状态没有 `input_slug` 时，首次重跑沿用数据库身份和迁移后的 slug，并登记当前文件的候选值；之后修改该值会报错，包括 `--update`。已登记记录删除后报错，不按同名连接替换。
- 创建已提交但 provider 阶段状态尚未保存时，仅按组织内唯一的名称恢复身份；同名多条记录时报错，避免接管错误连接。已有登记不受同名显示名称影响。
- `--update` 继续更新原记录的地址、协议、模型列表与密钥，保留 UUID、external ID、slug 和密钥绑定；未指定时拒绝覆盖差异。
- 旧状态中的多个 workspace 登记按每条 external ID 继续管理，同一文件定义的全部登记在 `--update` 时一起更新。重新保存的 provider 状态只包含名称、external ID 和 input_slug。历史密钥绑定随原记录保留。
- provider 密钥经现有 secrets 服务加密后写入当前环境数据库。
- 模型列表以文件为准，初始化时不自动访问上游同步模型。
- Provider 输入支持二选一的 `model_ids` 和 `models`，不能同时提供。`models` 为带 `id` 的对象列表，可配置 `name`、`context_window`、`max_output_tokens`、`input_modalities` 和 `image_input`。嵌套字段继续严格校验，未知字段、null、重复模型、非法能力或容量会在资源协调前拒绝。能力校验与 Console 使用同一实现。
- `model_ids` 更新保留仍存在模型的已有元数据；显式 `models` 是该模型列表及其元数据的完整声明，省略的可选能力使用默认语义。元数据单独变化也必须指定 `--update`，重复应用保持幂等，不改变 Provider 身份。部署输入应写全需要固定的容量和图片限制。

模型能力声明示例，替代同一 Provider 下的 `model_ids`：

```yaml
models:
  - id: deepseek-flash
    input_modalities: [text, image]
    context_window: 262144
    max_output_tokens: 32768
    image_input:
      max_images: 20
      max_long_edge: 2048
```
- 保留现有 URL 校验和模型数量限制；不同 provider 可使用相同上游模型 ID，通过 `<slug>/<model_id>` 区分。
- 显式 `slug` 遵守现有格式校验且在文件内唯一。
- 文件中的 provider 名称作为所属组织内的初始化引用；修改名称视为新增，旧记录不自动删除。
- 密钥是否一致不能通过 last4 判断，应通过现有 secrets 服务解密后在内存比较。

现有 HTTP handler 中的校验和密钥封装应整理到共享业务层，由页面操作和初始化共同调用，避免维护两套业务规则。

## 固定 JWT 与上游代理 CA 密钥

MITM 默认开启。`just dev-init` 首次生成 `.run/config.yaml` 时显式写入 `code_session.upstream_proxy_mitm_enabled: true` 并绑定 `.run/secrets/upstream-proxy-ca-key.pem`，生成配置沿用该开关并指向 `.run/generated/secrets/` 中的稳定私钥副本。已有人工配置不会覆盖；显式 `false` 保持关闭，省略开关的旧配置升级后默认开启，因此必须保留有效 CA 私钥。SSRF 防护仍默认开启，不随 MITM 默认值变化。此前在透传模式启动的存活沙箱持有临时 CA，切换到稳定 CA 后应刷新其公开 CA bundle，或重启 Manager 重新下载公开 CA，避免出现证书不受信任。

默认 `just dev-init` 在首次缺少输入时准备 `.run/secrets/` 中的 JWT 与 CA 私钥；已有文件不覆盖。需要复用固定私钥时，首次初始化前将原有 `upstream-proxy-ca-key.pem` 和 `code-session-jwt-ed25519.pem` 放到该目录，或通过自定义初始化文件的 `fixed_secrets_dir` 指定来源。已绑定环境缺少输入时要求恢复原文件，不生成替代密钥。

初始化时按 `fixed_secrets_dir` 读取并复制到当前 worktree：

```text
.run/generated/secrets/upstream-proxy-ca-key.pem
.run/generated/secrets/code-session-jwt-ed25519.pem
```

处理规则：

- 复制阶段要求来源为常规文件，不输出文件内容；默认准备入口生成对应格式的私钥。
- 目标不存在时原子复制，目录权限 `0700`，文件权限 `0600`。
- 来源与目标内容相同则跳过；不同则报告冲突，不覆盖。
- 来源缺失时报错，不自动生成替代密钥。
- 来源与目标为同一文件时只校验，不进行自复制。
- 目标文件不纳入 Git，也不提交开发者机器上的私有配置。
- 生成的服务配置使用目标文件的绝对路径。

这两个密钥允许跨环境共用。Brain claim token 和四个 workspace API key 仍按环境独立生成。

## 幂等、更新与凭据保存

| 情况                           | 处理                               |
| ------------------------------ | ---------------------------------- |
| 已登记资源缺失且可确认安全补齐 | 创建并登记                         |
| 已有资源与配置一致             | 跳过                               |
| 已登记资源的可修改配置不同     | 报告差异，使用 `--update` 显式更新 |
| 未登记资源发生名称或身份冲突   | 报错，不自动接管                   |
| 文件移除某项资源               | 保留数据库资源                     |
| API key 已撤销或过期           | 报告状态，不自动恢复               |
| 已登记用户或 workspace 被删除  | 普通初始化报告冲突；`--update` 在组织缺失时检查并复用唯一候选 |
| 重复或并发初始化               | 加锁，避免创建副本                 |

`--update` 保留资源 UUID 和 external ID，只更新已登记资源的可修改配置。身份冲突继续报错，不自动迁移组织归属、不删除资源。组织缺失时，显式 `--update` 按上述恢复流程轮换客户端 API key，并在终端提示。

四个客户端 API key 和 Brain claim token 使用安全随机值，不从邮箱或环境名称推导。数据库中的客户端 API key 沿用哈希存储。

拟保存以下本地文件：

```text
.run/
  env.json

.run/generated/
  config.yaml
  state.json
  credentials.json
  secrets/
```

- `env.json` 保存名称、环境标识、绑定路径和初始化文件位置。
- `state.json` 保存资源引用、实际 ID、初始化阶段和可恢复状态。
- `credentials.json` 保存客户端 API key 明文、对应 key ID 和 workspace 信息。
- `secrets/` 保存当前环境独立的 Brain claim token 等生成密钥。
- 私有目录权限 `0700`，配置、状态和凭据文件权限 `0600`，全部忽略提交。
- `slot-info` 只显示路径和脱敏信息，不输出密码、token 或私钥。

本地文件与数据库无法共享事务。初始化先原子保存待提交的随机密钥，再写入数据库，提交后标记完成。中断重试复用相同密钥，通过实际资源状态恢复，不重复创建 key。

客户端 key 的明文文件丢失后不能从数据库哈希还原。初始化应报告问题并提供显式轮换入口，不能静默产生新 key。资源映射丢失时也不能仅按名称重建归属。

## 初始化流程与实现边界

```mermaid
flowchart TD
    Input[读取并校验全部初始化文件] --> Lock[锁定环境并检查绑定与归属]
    Lock --> Prepare[校验并复制固定密钥 保存待提交随机密钥]
    Prepare --> Infra[确保独立 Compose 栈与 bucket 可用]
    Infra --> Migration[执行迁移并初始化 secrets 服务]
    Migration --> Identity[创建组织 用户 workspace 和成员关系]
    Identity --> Keys[创建四个客户端 API key]
    Keys --> Environments[按 workspace 初始化无限制网络的 default 环境]
    Environments --> Providers[按组织初始化 model providers]
    Providers --> Complete[保存映射与完成状态 输出地址和凭据路径]
```

使用小型 Go CLI 负责配置解析、初始化和状态查询，Shell 脚本只作为入口及进程管理层。不额外要求安装 `yq`、`psql` 或 `mc`。

组织、用户、workspace、成员关系和 API key 的关联数据库写入保持事务一致。provider 按组织输入定义逐个写入，旧状态的多条登记分别恢复，沿用组织内 slug 唯一约束。整个初始化跨数据库、文件和对象存储，采用可恢复阶段，不宣称全局事务。

API key 创建必须同时维护 Console 展示记录和实际鉴权记录，复用现有业务语义。不能只插入鉴权表导致页面不可见，或只插入展示表导致 key 无法使用。

所有应用运行时 SQL 使用 Yourbatis。数据库创建和迁移仅在现有启动期维护例外范围内使用原生接口。修改 Mapper 前阅读 `docs/design/be/yourbatis-guidelines.md`，需要 schema 变更时新增 goose migration。

生成的服务配置以当前 worktree 的基底配置为来源。所有现有路径字段先按基底配置目录解析，再写为绝对路径，避免配置移动到 `.run/generated/` 后导致 Vault KEK、manager 等路径失效。原有 Vault 主密钥配置保持可用，不隐式轮换。

初始化失败保留已创建资源和恢复状态，不自动删除数据库或 bucket。重试从实际完成阶段继续；正式启动只接受初始化完成的环境。

## 消息隔离

每个环境使用独立 NATS 集群和持久卷，消息名称保持现有固定值，不新增 namespace 配置或修改业务消息组件。

## 文档与交付范围

实现范围包括：

- Go 初始化 CLI、状态查询和恢复逻辑。
- 环境配置、初始化文件和 provider 文件的命名 schema。
- server、web、DSH 重启脚本及 `just` 入口。
- 基础 seed 与开发初始化的兼容处理。
- 私有文件忽略规则和权限处理。
- 配置参考、DSH README、重启说明及相关后端设计文档。

配置模型变更同步更新严格 YAML 输入模型、运行时配置映射和配置合同测试。仓库中的示例不得包含真实密钥。

## 验收标准

先覆盖失败场景，再覆盖成功场景：

- 配置非法、密钥缺失、资源归属冲突、端口冲突及依赖服务不可用时明确失败。
- 固定私钥内容不一致时不覆盖；来源与目标相同时可重复执行。
- 不同 provider 的同名模型可同时初始化；重复 slug 或修改已创建的 slug 时明确失败。
- 中断和并发初始化不产生重复用户、workspace 或 API key。
- 凭据或资源映射丢失时不静默换 key、不误接管其他资源。
- 新环境创建 `test@oma.ai`、一个组织、两个 workspace，每个 workspace 两个 key。
- 重复初始化不改变资源 ID 和密钥；重启不把测试账号改回原默认账号。
- 四个 key 在 Console 可见，并正确鉴权到各自 workspace。
- 两个 workspace 都能使用文件配置的 providers。
- 两套环境同时运行时，Runner、DSH、后台任务和 NATS 消息不会跨环境处理。
- 两套独立 NATS 集群中的扫描和清理互不影响。
- 两边登录互不覆盖，重启 A 不停止 B 的服务。
- 配置移动后所有相对路径仍正确，前端代理及远端可达地址符合各自配置。
- 未启用开发环境初始化时保持现有行为兼容。

实现后按实际改动执行仓库要求的代码生成、静态检查和单测，包括 Go 的 lint、dead-code、duplicates、complexity，以及前端改动对应的格式、命名、构建和测试检查。

真实双环境集成验收按用户授权范围执行。不得自动运行 `verify-be`；未执行的真实服务、Worker、远端 sandbox 或性能场景需在交付时明确列出。

## 9. 实现说明与初稿差异

实现保留本文全部目标与验收语义，以下细节以代码为准：

- 实现位置：`cmd/dev-init`（CLI 入口）、`internal/devinit`（spec 解析、布局派生、
  注册表、本地状态、固定密钥、编排、配置生成）、`internal/db/dev_init.go` 与
  admin mapper 扩展（组织/用户写入、成员关系、指定明文 key 的双表 API key 插入）。
- 身份是 worktree 的名字：`.run/env.json` 绑定文件随 worktree 走，名字取
  "区分该 checkout 的目录"的 slug——linked worktree 取父目录名（如 codex
  的 `6abc`、手动的 `feature-login`），主 checkout 取仓库 basename
  （`open-managed-agents`）。对外路由与 compose 项目即 `oma-<名字>-api/web`
  与 `oma-<名字>`。名字在绑定时钉死，目录改名后 re-init 通过 env_id 匹配
  刷新注册表路径、名字与栈不变；同 clone 内重名由注册表加后缀（-0000）。
  跨 clone 同名环境在 Docker 资源归属校验时报错，不允许自动复用、重建
  或删除另一 env_id 的资源。整数 slot、
  env_id 短码后缀与 Redis 逻辑 DB 分配都已删除。
- 回收语义：注册表条目只记录名字、env_id、worktree 路径与初始化文件。
  worktree 删除后条目成为孤儿（路径不存在）——孤儿的名字保留不自动复用
  （栈未删，复用会失败）；`just dev-teardown --orphans --yes` 对孤儿的
  compose 项目执行 `down -v`（连数据卷删除）并移除注册表条目，之后新环境
  完整复用名字。本 worktree 环境的显式回收用 `just dev-teardown --yes`
  （不带 --yes 只列出将删除的资源）。
- 端口是运行时状态：初始化与每次重启动态探测空闲 loopback 端口（Caddy LB
  40000+、后端三副本 40300+、前端 61000+，栈 pg 45432+/redis 46379+/nats 44222+/minio 49000+/
  e2b 43099+ 扫描段），写入 `state.json` 的 `runtime`（`api_port` 为 Caddy LB 入口端口，`api_server_ports` 为 3 个 `oma-server` 实例端口），重启脚本据此停止
  上一个实例再探测新端口，`dev-init set-runtime --api-port/--api-server-ports/--web-port`
  重新生成服务配置与 Caddyfile；没有对外端口算术。
- 基础设施是每环境一个 compose 栈：`deploy/docker-compose/dev-env.yaml`
  定义 postgres/redis/nats（**三节点集群**，与共享拓扑一致）/minio/
  e2b-local/caddy，以
  `docker compose -p oma-<name> --env-file .run/generated/stack.env up -d`
  启动。compose 项目名自带 volume/网络前缀隔离，栈内资源用固定名（库
  `claude_api`、bucket `claude-files`、NATS 默认名）；NATS
  三个客户端端口按环境探测发布，监控端口只在 compose 网络内用于
  健康检查；stream replicas 保持默认 3。e2b-local 与 caddy 均使用 host 网络（要求 Linux Docker Engine 或
  OrbStack，与共享拓扑同一约束）：e2b-local 按环境参数化 `server.addr` 端口与
  `container_name_prefix`；caddy 挂载 `.run/generated/caddy/Caddyfile`（使用容器内 Unix socket 管理端避免抢占宿主机 `:2019`、`auto_https off`、`flush_interval -1` 实时转发 SSE、保留 `Host` 头并启用被动故障摘除重试），将 `api_port` 流量轮询分发至 3 个宿主机 `oma-server` 实例。`set-runtime` 复用健康栈并在 Caddyfile 变更时优先 `caddy reload` 热更新（失败回退重建容器），否则 `compose
up -d` 协调重建；teardown 用 `compose down -v` 连数据卷删除；孤儿清理
  按 compose 项目名执行，不依赖原 worktree。未绑定 worktree 继续使用根目录
  共享 compose 拓扑。
- 对外访问使用 portless（`--no-tls`，纯 HTTP）按名字路由：重启入口把
  `oma-<name>-api` / `oma-<name>-web` 注册为静态 alias 指向当前端口，浏览器
  与服务间统一使用 `http://oma-<name>-{api,web}.localhost`（80 端口；未迁移
  到 80 前由 `portless get` 发现实际地址）。未安装 portless 时绑定环境拒绝
  启动；sandbox 面（tunnel.public_base_url）与直接访问仍用裸端口。重启脚本
  自动启动 proxy（80 端口首次需要 sudo）、注册 alias；DSH `OMA_API_URL` 使用名字。Vite 在有 runtime API 端口时直连后端 loopback，缺少该端口时才回退到名字。
- 归属登记：同一 Git clone 的名字与 env_id 登记在 Git common dir 的
  `oma-devinit-registry.json`，使用 flock 互斥。创建后立即保存 `.run/env.json`，
  在固定密钥复制和任何基础设施操作前确定环境身份。同一路径的未完成登记在
  重试时复用；目录移动后以当前真实路径和初始化文件位置刷新绑定与注册表。
- Compose 归属：容器、卷和默认网络都包含 `oma.devinit.env_id` 标签。
  每次复用、协调或回收前检查项目下全部现存资源；标签缺失或 env_id 不符均
  拒绝操作。项目级机器本地锁串行化同名环境的检查与操作，防止不同 clone
  同时通过空资源检查。旧的无身份标签资源不会自动接管或删除。
- 初始化阶段：`pending-secrets → infra → migrated → identity → keys →
providers → complete`，每阶段先落盘 `state.json` 再进入下一阶段；重试按
  实际数据库状态对齐，不产生重复用户、workspace 或 API key。
- 固定密钥：按 `fixed_secrets_dir` 原子复制到 `.run/generated/secrets/`
  （目录 0700、文件 0600）；内容一致跳过、不一致报错、同源同文件仅校验。
- 生成的服务配置：`.run/generated/config.yaml` 与 `.run/generated/config.server-{1..3}.yaml` 从基底 `.run/config.yaml`
  派生，路径字段一律写绝对路径；外部回调地址（`code_session.sandbox_api_base_url`、`tunnel.public_base_url`）统一指向 Caddy LB 的 `api_port`，各实例 `server.addr` 分别绑定各自 `api_server_ports`；多副本未显式指定 `database.max_conns` 时默认写入 `20`，实例 2、3 设置 `database.auto_migrate: false`（若配置了 `diagnostics_addr` 或 `session_ports.internal_*` 也按实例隔离端口）；`code_session` 三个密钥文件指向复制后的固定密钥与
  Brain claim token。重启入口只消费该配置，不做端口推导。
- seed 兼容：生成的配置覆写组织、默认 workspace 和用户信息，并显式设置
  `bootstrap.seed_api_keys: []`。四个客户端 key 都由初始化创建，普通启动
  不再 upsert key，因此不会恢复被撤销的 key，也不会改写 Console 展示状态。
- `--update` 目前支持 workspace 重命名与 provider 的 base_url/backend/
  model_ids/密钥更新；组织重命名和用户 email/name 变更报错而不隐式修改。
- 普通 workspace 成员角色实现为 `workspace_admin`；默认 workspace 沿用
  组织管理员继承规则，不额外写成员行。
- `auth.console_url` 校验放宽为：生产环境必须 HTTPS，`env: dev` 允许
  HTTP，使 `http://sN.localhost:<port>` 可用于本地邀请链接。

## 初始化恢复与审查修复

- 数据库写入前保存组织 UUID、用户 external ID、workspace UUID/external ID
  以及每把 API key 的 external ID。`identity_pending` 和 key 的 `pending`
  标记区分尚未完成的写入与已经登记后被删除的资源，禁止自动恢复已删除记录。
- 组织、用户、两个 workspace 及普通 workspace 成员在同一个 Yourbatis 事务
  中创建。事务提交后中断时，重试校验已预留身份，复用已经创建的整组记录。
- API key 明文与预留 external ID 在写入前落盘。每把 key 的 Console 与鉴权
  记录保持事务一致；某把 key 已提交、阶段状态未保存时，按同一 external ID
  找回记录并补齐其余 key，不能生成新身份后重复插入同一 key_hash。
- 运行中的 API/web 端口在基础设施复用和重复初始化时保持原值，只在第一次
  尚无端口记录时探测。端口更换只由重启入口停止旧实例后执行，保留旧实例
  的定位能力。
- 配置生成先解析基底文件路径，最后写入环境专属 claim token、JWT 和 CA
  路径，避免被基底配置重新覆盖。
- 孤儿回收不依赖已删除 worktree 的 stack.env，也不使用调用方环境的端口
  配置；先校验目标 Docker 项目归属，再删除栈和卷，成功后移除对应路由及登记。

回归测试覆盖失败重试、目录迁移、跨环境资源拒绝、运行端口保留、密钥路径、
以及真实 PostgreSQL 上的身份事务回滚、部分 key 已提交
后的恢复和撤销状态在 seed 后的保持。真实服务的双环境验收仍须单独执行。


初始化单测通过真实 loopback 监听验证端口避让；状态往返核对完整身份映射、运行端口及四把客户端 key，并验证缺失 claim token 文件能从已保存凭据恢复且不轮换密钥。`TestReservedIdentitiesSurviveStateReload` 只覆盖文件重载，数据库部分提交恢复由 `TestAPIKeyRecoveryPostgreSQL` 覆盖。

## worktree 删除前的环境清理

`just dev-recycle --yes [--worktree /absolute/path]` 调用 Go 开发工具的 `recycle` 子命令，默认清理当前 worktree 的开发环境，也允许从同一 clone 的其他 checkout 指定目标。启动包装器先补齐 Go 生成文件，再运行清理程序。worktree 目录及其 Git 登记由外部流程负责删除，本命令不执行 `git worktree remove`。该流程不依赖 Herdr 客户端。

```mermaid
flowchart TD
    A[确认 --yes 与目标属于同一 Git 仓库] --> B[校验绑定、注册表路径和 Docker env_id 标签]
    B --> C[核对服务命令、cwd 和已登记监听端口]
    C --> D[SIGTERM 并等待三个服务退出]
    D --> E[启用全部 profile 执行 Compose down --volumes --remove-orphans]
    E --> R{容器、卷和网络均已移除}
    R -->|是| F[移除 portless alias、环境登记和生成状态]
    R -->|否或检查失败| X[报错并保留登记供重试]
    F --> G[返回成功并保留 worktree]
    G --> H[外部流程决定是否删除 worktree]
```

目标必须是同一 clone 登记的 checkout，允许主 checkout、锁定、有修改或未跟踪文件的 worktree。清理不读取或修改源码的 Git 状态。绑定文件和注册表必须同时指向目标路径且 env_id 一致，Docker 资源继续使用既有所有权标签校验。未绑定目标只有在注册表也没有该路径时才跳过 Compose 清理。

服务识别结合已登记 API/Web 端口与 `ps` 命令，再用 `lsof` 核对 cwd，只接受目标根目录、`web/` 和 `oma-brain-dsh/`。命令匹配同时发现没有监听端口的 Brain、Harness 启动器与 Worker、Go 启动器与 Vite。发送信号前再次核对命令与 cwd，避免停止其他 worktree 的进程。等待上限为 30 秒，不自动升级 SIGKILL。停止失败时不清理 Compose。不得并发运行初始化、重启与回收。

服务退出后复用 `dev-teardown` 的资源清理逻辑，启用全部 Compose profile。Compose 清理失败、有残留资源或无法检查残留时保留 alias、绑定、注册表和生成状态，允许重试；确认资源全部移除后删除绑定与 `.run/generated/`，保留 `.run/config.yaml`、`.run/dev-init.yaml`、`.run/secrets/`、源码和共享 LLM 配置。命令退出码为 0 后，外部流程再执行 worktree 删除。重复执行已经清理的目标会跳过 Compose。

普通单测使用隔离的临时 Git clone/worktree 与模拟 Docker，覆盖确认参数、跨仓库拒绝、身份不符、Compose 失败保留状态、停止服务后删除数据卷、清理后保留目录与私钥、重复清理，以及主 checkout、脏文件和锁定 worktree 的保留；进程测试校验命令/cwd 归属。测试不清理开发者的实际环境。

真实 PostgreSQL 初始化恢复测试按仓库集成测试约定运行：`TEST_MIGRATION_DATABASE_URL=... go test -tags=integration ./internal/db ./internal/devinit -run 'TestDevIdentityPostgreSQL|TestAPIKeyRecoveryPostgreSQL' -count=1`。默认 `just test` 不依赖真实数据库。

审查补充的恢复与重启约束：凭证文件丢失时，只要组织或客户端 key 身份已预留，即使 phase 因重跑回退到 infra/migrated，也必须拒绝生成新明文 key。回收前同时验证 registry 和 binding 的 worktree 路径；Stat 权限或 I/O 错误不作为孤儿依据。初始化 YAML 只接受一个文档。Compose up 失败与健康检查失败均进入有上限的重新探测重试。

后端绑定环境在停止旧实例前完成二进制构建；`start-locked` 使用机器本地 flock，从端口探测、配置写入、alias 注册一直保护到 lsof 确认该后端 PID 实际监听。通过继承的 FD 3 通知锁持有者释放锁，随后继续等待前台服务退出。不同 worktree 可以并行编译，但端口分配与开始监听串行执行。Herdr panel 与后台监听进程的归属均以 Git worktree 顶层目录精确匹配，嵌套 linked worktree 不作为当前仓库处理。Brain token 读取失败或为空时在启动前报错。

Provider 回归通过 `TestAPIKeyRecoveryPostgreSQL` 在隔离 PostgreSQL 上验证双 workspace 共享的组织目录、旧多条登记全部保留、部分创建已提交后的重试、状态重载、旧状态及迁移后 slug 保留、显式更新与模型引用解析，以及同名歧义和已登记记录删除时的拒绝。`TestNextProviderSlug` 覆盖候选分配和长度边界。

## 本地 OpenObserve

`.run/dev-init.yaml` 的 `local_openobserve: true` 为本环境启用独立 OpenObserve，新建本地初始化模板默认 true，已有显式设置保留。首次启用前拉取固定镜像 `public.ecr.aws/zinclabs/openobserve:v1.1.2`。`dev-init` 与三个 restart 入口的 `set-runtime` 会启动同一 Compose 项目的 `observability` profile，检查 `/healthz`，并把 Docker 分配的 loopback 端口写入 `state.json.runtime.openobserve_port`。

该服务使用独立 `openobservedata` volume，限制 2 CPU、1GiB 内存，不发布到非 loopback 地址。`.run/secrets/openobserve.json` 保存自动生成的强密码，重启复用；`.run/generated/openobserve.env` 为 Compose 提供启动凭据。两者权限为 0600。丢失凭据时不要通过生成新密码尝试覆盖已有数据卷，需恢复原文件或显式回收环境。

生成配置开启 `observability.enabled`，后端为 OpenObserve，organization 为 `default`，logs stream 为 `oma_dsh`，使用动态地址。只覆盖当前环境的生成配置，人工 `.run/config.yaml` 不变；本地开发 ingestion/query 使用同一实例的本地管理员凭据，生产部署应分别配置最小权限账号。OpenObserve 凭据不下发 Brain、浏览器或沙箱。

关闭开关停止自动启用，不主动销毁已有数据。`dev-recycle` 与 `dev-teardown` 统一执行 Compose `--profile '*' down --volumes --remove-orphans`，启用全部 profile 后连同 OpenObserve 容器和 volume 一起回收，不依赖当前开关。未启用的 profile 中仍有定义的服务不属于 orphan，不能仅依赖 `--remove-orphans` 清理。

Compose 返回成功后，在同一栈锁内按项目标签重新列出全部容器（含已停止）、卷和网络。仍有资源或无法完成检查时，回收失败并保留 alias、注册表、绑定和生成状态，供修复后重试；只有确认资源全部移除后才删除这些登记。该检查同样适用于孤儿环境回收。私有输入和密钥仍按既有规则保留。

若旧版本漏清理的 profile 资源与新绑定 UUID 冲突，保持归属拒绝，不自动接管或改写 UUID。恢复时应先核对残留资源的旧 UUID、worktree 路径和 Compose 项目，显式清理确认属于旧环境的资源，再使用当前绑定重试回收。

普通单测使用模拟 Docker 覆盖全部 profile 参数、容器/卷/网络单独或同时残留、资源列表失败、Compose 报告项目不存在但仍有资源，以及失败保留状态后重试成功。该测试不删除真实开发环境资源。

同一次初始化流程中，组织缺失恢复完成身份预留及 state/credentials 持久化后，后续身份准备阶段复用该结果，不重复写入这两个文件。失败的准备不会标记完成，允许重试。此状态只存在于本次运行，不跨进程缓存。

## 面向外部验证的进程外故障注入控制面（`dev-ctl`）

外部黑盒验收套件（如 `oma-verify`）不读取 OMA 内部数据库或源码，也不依赖挂在被测 `oma-server` 上的管理 HTTP 路由（避免杀死后端后控制面不可达或污染生产 API 边界），统一通过本地进程外 CLI `just dev-ctl ...`（底层为 `cmd/dev-init ctl`，支持 `--worktree /absolute/path` 与 `--json` 纯 JSON 输出，不暴露任何密钥）操作指定绑定环境。

```mermaid
flowchart TD
    V["oma-verify / 外部验证器"] -->|"just dev-ctl ... --worktree PATH --json"| CTL["dev-init ctl\n(校验 env.json + 注册表归属)"]
    CTL -->|"ps + lsof cwd 校验 + /readyz"| SRV["oma-server 1..3\n(kill / stop / start / restart)"]
    CTL -->|"worker-1..3.json + Herdr pane"| WRK["oma-harness-worker 1..3 / oma-brain\n(按副本或 --session 定位)"]
    CTL -->|"强制 e2b-envd-<env>-* 前缀 + E2B DELETE"| SBX["Sandbox 容器\n(list / kill / pause / unpause)"]
    CTL -->|"docker compose -p oma-<env>"| INF["基础设施组件\n(caddy / e2b-local / nats / redis / minio / postgres)"]
```

### 控制原语与多副本语义

| 命令 | 定位参数 | 核心行为与边界 |
| --- | --- | --- |
| `dev-ctl status` | `[--worktree PATH] [--json]` | 汇总 LB 健康状态、3 个 `oma-server` 副本（PID、端口、Herdr pane、`/readyz`）、3 个 `oma-harness-worker`（或 `oma-brain`）副本（PID、launcher PID、活跃 `active_loops` / `active_mcp_calls` / `active_sessions`）及本环境沙箱容器（关联 `session_id` / `work_id`） |
| `dev-ctl server <kill\|stop\|start\|restart>` | `1\|2\|3\|all`、`--instance`、`--port`、`--pid`、`--all` | `kill` 默认 `SIGKILL`（支持 `--signal TERM`），仅终止目标副本并保留 Caddy LB 在线以验证其余副本无感接管；`stop` 发送 `SIGTERM` 优雅排空；`start`/`restart` 支持 `--reuse-build` 并轮询目标副本 `/readyz` 与 LB 健康就绪 |
| `dev-ctl worker <kill\|stop\|start\|restart>` | `1\|2\|3\|all`、`--instance`、`--session <sesn_id>`、`--pid`、`--all` | `kill`（别名 `crash`）先终止对应副本的 `restart-harness.sh` 守护进程以阻止 `trap TERM` 优雅排空或 `while` 循环自动重拉，再立即对 Worker 进程发送 `SIGKILL`，使该副本保持 `stopped` 直至显式 `start`/`restart`；`--session` 通过原子状态文件 `.run/generated/ctl/worker-<1..3>.json`（兜底读取 Herdr 分屏日志）精准定位当前持有该会话模型回合或异步 MCP 调用的副本 |
| `dev-ctl sandbox <list\|kill\|pause\|unpause>` | `<sbx_id>\|all`、`--sandbox`、`--session <sesn_id>`、`--all` | 严格限制容器名前缀为 `e2b-envd-<env_name>-`；`kill` 默认同步调用本环境 `e2b-local` `DELETE /sandboxes/{id}` 并执行 `docker rm -f`（触发后端 `ErrSandboxNotFound` 重建路径），传入 `--container-only` 时仅对容器执行 `docker kill` 以模拟容器异常退出；`pause`/`unpause` 模拟沙箱挂起与恢复 |
| `dev-ctl infra <stop\|start\|restart\|kill> <service>` | `caddy`、`e2b-local`、`nats`、`nats-2`、`nats-3`、`redis`、`minio`、`postgres` | 仅作用于 `docker compose -p oma-<env_name>` 栈内的白名单基础设施容器 |

### Herdr 分屏与无头守护兼容

`start` 与 `restart` 优先检测目标 worktree 在 Herdr 中是否已有对应的空闲服务分屏（如 `oma-server-2`、`oma-harness-2`）：若分屏存在且处于空闲 shell，则直接在该分屏内拉起服务以保持终端视图一致；若分屏不存在或处于非 Herdr 无头环境，则通过 `Setsid` 脱离终端后台运行并将日志写入 `.run/generated/ctl/<service>.log`。所有信号发送前均二次校验目标 PID 的可执行命令与 `lsof` 工作目录归属，拒绝触碰其他 worktree 的进程与容器。
