# Environment 网页终端

环境详情页提供交互式终端，并区分两种模式以兼顾高频调试与线上验收：

- `live`（实时试运行）：基于基础模板启动临时沙箱，实时依次应用当前表单草稿或已保存配置中的软件源、运行时切换（mise）、软件包安装与 `init_script`，把每一步命令输出直接流式显示在终端中；即使某一步失败仍进入交互式 `bash -l` 方便排查，无需等待耗时的镜像与模板预构建。
- `template`（正式模板）：直接按会话规则使用当前已生效的正式预构建模板（或默认模板）启动沙箱并打开 `bash -l` PTY，用于验证最终发布形态。

终端只服务控制台，不属于 Claude 兼容 API。

## 配置

```yaml
environment_terminal:
  enabled: false
  idle_timeout: 10m
  detach_timeout: 5m
  max_duration: 1h
  max_per_user: 2
```

`enabled` 默认关闭。`idle_timeout`、`max_duration`、`max_per_user` 必须为正，`detach_timeout` 须为非负（默认 `5m`，设为 `0` 时断连立即销毁）。`max_per_user` 在单个 OMA 实例内计数，多实例部署时是每实例上限。

## 路由与鉴权

| 路由 | 说明 |
| --- | --- |
| `GET /api/console/organizations/{orgUuid}/workspaces/{workspaceId}/environments/options` | 返回 `prebuilds_enabled`、`terminal_enabled`、运行时/构建工具版本目录（含 `allow_custom_version`）以及资源默认规格与可调上限 |
| `GET /api/console/organizations/{orgUuid}/workspaces/{workspaceId}/environments/{environment_id}/terminal/session` | 查询当前用户在该环境是否存在活跃或断连保活中的调试沙箱 |
| `DELETE /api/console/organizations/{orgUuid}/workspaces/{workspaceId}/environments/{environment_id}/terminal/session` | 立即停止并销毁当前用户在该环境的活跃或保活调试沙箱 |
| `POST /api/console/organizations/{orgUuid}/workspaces/{workspaceId}/environments/{environment_id}/terminal/sessions` | 签发一次性短效终端会话票据（TTL 60s，支持 `mode: "template" \| "live"`、`fresh: true \| false` 及 `live` 模式的未保存 `config` 草稿） |
| `GET /api/console/organizations/{orgUuid}/workspaces/{workspaceId}/environments/{environment_id}/terminal?cols=&rows=&ticket=` | WebSocket 升级（未传 `ticket` 时默认以已保存配置的 `template` 模式启动） |

两条路由挂在 `consoleWorkspaceScope` 之下，复用控制台 cookie 会话与 workspace 资源权限。浏览器 WebSocket 不能携带 `X-CSRF-Token` 与 `X-Organization-UUID`，且 GET 不经过 CSRF 中间件，因此：

- Origin 只接受 `http`/`https`，按小写与默认端口归一化后，必须等于 `auth.console_url` 的 origin，或者其 host 等于请求 `Host` 且 scheme 与请求协议一致（TLS 或 `X-Forwarded-Proto` 可判定时）；否则 403。会话 cookie 为 `SameSite=Lax`，Origin 校验覆盖同站不同子域的情形。
- 前端在 URL 上携带当前 `organization_uuid`。对通过 Origin 校验的终端 WebSocket 握手（路径匹配且带 Upgrade 头），鉴权中间件把该查询参数视同 `X-Organization-UUID`，因此多组织用户与平台管理员都能打开其他组织的终端；其他请求的语义不变。

升级前只做鉴权与越权相关的拒绝：终端未启用（404）、Origin（403）、环境不存在（404）。可预期的业务拒绝在升级后以终端文本给出原因、发送 `exit -1` 并正常关闭：环境不是未归档的 cloud 环境、超过并发上限。每个 `(user, workspace, environment)` 严格只保留 1 个活跃终端：同一用户在同一环境重新发起连接或点「重新试运行」时，后端先取消旧会话并等待其 PTY 关闭与沙箱 `Kill` 完成后，再创建新沙箱，避免竞态双开或误触并发上限；跨不同环境仍受每用户并发上限 `max_per_user` 约束。名额在升级后占用，`serve` 返回（沙箱已删除）后释放。

## 协议

- 二进制帧：双向原始字节，客户端为键盘输入，服务端为 PTY 输出与错误/超时提示。
- 文本帧：JSON 控制消息。客户端 `{"type":"resize","cols":N,"rows":N}`；服务端 `{"type":"status","mode":"template|live","phase":"creating|configuring|installing|opening|ready","template":"...","template_source":"current|previous|default","sandbox_id":"..."}` 与 `{"type":"exit","code":N}`（PTY 退出时为其退出码，准备失败、空闲超时为 `-1`）。
- 服务端每 30 秒发送 ping；80 秒内未收到任何消息或 Pong 即视为断开（Pong 不重置空闲计时）。单条输入上限 64 KiB。
- 写入或 ping 失败立即结束会话并关闭连接；写循环结束后任何发送都不会阻塞。到期、空闲、输出超限、服务停机的提示与 `exit` 帧在写循环收尾前写出。
- 单个终端输出总量上限 16 MiB，超过后提示并结束（SDK 会在内存中累积 PTY 输出，见下文）。

## 生命周期

```mermaid
sequenceDiagram
    participant B as 浏览器 (xterm.js)
    participant O as OMA Terminals
    participant E as E2B / Cube
    B->>O: WebSocket 握手（cookie + Origin）
    O->>O: 鉴权、Origin、并发名额
    O->>B: {"type":"status","phase":"creating","template":...,"template_source":...}
    O->>E: Create(模板, envVars, timeout=max_duration, onTimeout=kill)
    O->>B: {"type":"status","phase":"configuring","sandbox_id":...}
    O->>E: 写入软件源（与会话相同）
    alt 默认模板且有 packages
        O->>B: {"type":"status","phase":"installing"}
        O->>E: 安装 environment-manager，provision-packages
    end
    O->>B: {"type":"status","phase":"opening"}
    O->>E: Pty.Create(bash -i -l, envs, cols, rows)
    O->>B: {"type":"status","phase":"ready"}
    loop 交互
        B->>O: 输入 / resize
        O->>E: SendInput / Resize
        E-->>O: PTY 输出
        O-->>B: 二进制帧
    end
    Note over O: PTY 退出 / 浏览器断开 / 空闲 / 最长时长
    O->>E: Kill(sandbox)
    O->>B: {"type":"exit"} 并关闭
```

- `template` 模式：模板选择、环境变量合并与软件源写入复用 Runner 的 `resolveEnvironmentSandbox` 与 `persistPackageSources`，与会话一致。模板来源为 `default` 且配置了软件包时，按会话方式补装软件包；补装依赖 environment-manager，只在这种情况下安装它。不启动 environment-manager，不挂载 filestore，不安装语言版本，不执行 `init_script`。
- `live` 模式：忽略已绑定预构建模板，从基础默认模板创建沙箱并注入草稿 `environment` 变量；按顺序流式执行 `persistPackageSources` → `runtimes`（mise 安装或复用既有内网源并写入 `/etc/profile.d/zz-oma-runtimes.sh`）→ `packages`（逐包管理器直接安装，复用与预构建一致的源配置）→ `init_script`（加载 `zz-oma-package-sources.sh` 与 `zz-oma-runtimes.sh` 后以 `bash -eo pipefail -c` 在 `/home/user` 运行）。每步标准输出与错误（将裸 `\n` 归一为 `\r\n`）实时推送到前端终端画布；任一步失败时输出红色错误提示并跳过后续安装步骤，但**保留沙箱并继续打开交互式 `bash -i -l` PTY**，方便用户在现场排查失败原因。
- 环境摘要输出：首次进入交互 shell 前（`live` 安装结束后以及 `template` 启动完成后，重连时跳过），并行探测并输出紧凑的 `Environment summary`（显式切换的运行时版本、可执行路径与 `*_HOME`/`VIRTUAL_ENV`、其余核心默认运行时版本、各包管理器已配数量以及环境变量**键名**——绝不打印变量值），便于用户直接核对环境而无需在 `init_script` 中手写探测命令。
- 会话票据：`POST .../terminal/sessions` 在内存中签发 60 秒有效的一次性随机票据（单实例最多缓存 256 个，写入前清理过期票据，不落库）；`config` 草稿经 `normalizeConfigForUpdate` 与 `validateTemplateSpecPolicy` 校验，`live` 模式不写数据库。WebSocket 握手消费票据时严格校验 `user`、`workspace` 与 `environment`，跨用户/环境或重复使用返回明确错误并关闭。
- 环境变量同时随 PTY 的 `Envs` 传入，不依赖提供方把 Sandbox `envVars` 继承给 PTY 进程（本地 e2b-local 实测不继承）。
- 准备阶段通过结构化 `status` 控制帧通知前端当前阶段、模板来源与沙箱 ID，准备失败时以红色文本输出原因、删除已创建的 Sandbox 并发送 `exit -1`。浏览器在准备期间断开会立即取消准备。
- 断连保活与确定性回收（防误关且防泄漏）：
  - 当终端已成功打开 PTY 且因浏览器断连（`disconnected` / `connection_lost`）关闭连接，且 `detach_timeout > 0`、剩余 `max_duration > 15s` 时，关闭旧 PTY 但将沙箱保留 `ttl = min(detach_timeout, remaining)`（依然占用该用户的 `(owner, workspace, env)` 唯一槽位与 `max_per_user` 名额），同时调用 provider `SetTimeout(ttl + 30s)` 缩短底座硬超时期限（即使进程崩溃也能在几分钟内被底座自动销毁，无需等满 1 小时）。
  - 在保活期内以同模式且 `fresh: false` 重连时直接 Reattach 并打开新 `bash -i -l` PTY（恢复 provider 剩余 `max_duration`，无需重装运行时与软件包，且总存活期严格不超过原 `expiresAt`）；若 `fresh: true` 或切换模式，先立即销毁旧保活沙箱再建新沙箱。
  - 以下路径不保活、**立即销毁**：用户显式 `exit` / `Ctrl-D`、显式调用 `DELETE .../terminal/session`、空闲超时（`idle`）、总时长到期（`expired`）、输出超限、准备阶段失败或中途断连、以及 `oma-server` 优雅停机（`Terminals.Shutdown()` 并发 `Kill` 全部保活沙箱）。
- 前端右侧面板拆分「收起面板（保持 WebSocket 与沙箱运行，页面内 0 延迟恢复并保留滚动输出；`Esc` 亦仅安全收起）」与「停止并销毁沙箱（调用 `DELETE .../terminal/session`）」，详情页头部在存在保活沙箱时显示带绿点的「回到终端」并在配置变化时提示可按新配置重新试运行。
- PTY 实现：SDK 的 `Pty` 在 `Disconnect()` 后不会结束 `Wait()`，并把全部输出拼接进 `CommandHandle`。SDK 把 envd 地址与访问令牌设为私有，OMA 无法自建低层流，因此不调用 `Disconnect()`：关闭时用 3 秒超时按 pid 发送 SIGKILL，envd 返回 End 事件后 `Wait()` 结束，随后删除沙箱；即使 envd 失联，沙箱删除或流超时（`max_duration`）也会让流以错误结束。`OpenPTY` 在调用方取消时立即返回，迟到的句柄随后关闭。
- Sandbox 的 E2B timeout 设为 `max_duration`，`lifecycle.onTimeout=kill`（会话 Sandbox 为 `pause`），即使 OMA 进程在会话中途退出，提供方也会在最长时长后删除。
- 终端 Sandbox 不写入 `environment_sandboxes`，带 metadata `oma_purpose=terminal`。`sandbox_lifecycle` 回收器只处理表中的记录，不会误删终端 Sandbox，也不负责回收它们。

## 日志

`environment terminal opened`、`environment terminal closed`（`reason`：`exited`、`disconnected`、`disconnected_during_preparation`、`connection_lost`、`idle`、`expired`、`output_limit`、`shutdown`、`relay_failed`，以及 `duration_ms`）、`environment terminal preparation failed`、`environment terminal sandbox kill failed`，均带 `environment_id`、`workspace_id`、`sandbox_id`。不记录终端输入输出。

## 前端

详情页标题栏右侧在操作菜单旁显示分段按钮（`ButtonGroup` + 下拉菜单），仅当 `terminal_enabled`、环境为 cloud 且未归档时出现：存在未保存改动或当前构建尚未就绪时主按钮为「试运行调试（`live`）」，构建已就绪且无未保存改动时主按钮为「终端（`template`）」，下拉菜单提供两种模式的简短说明并可随时显式切换；表单有未保存改动时，底部保存浮条另提供「试运行」按钮直接拉起 `live` 模式。点击后先调用 `POST .../terminal/sessions` 申请短效票据（`live` 模式携带当前表单草稿 `config`），再携带 `?ticket=` 建立 WebSocket 连接，在主内容区右侧打开非模态可拖拽工作区面板（复用 shadcn `Sheet` `side="right"` + 水平 `ResizablePanelGroup`，严格位于 Topbar 下方与左侧导航栏之外，不遮挡侧边栏与左移避让后的底部保存浮条，并拦截 `outside-press` 与活跃态的 `escape-key` 防止误关闭销毁沙箱），懒加载 `@xterm/xterm` 与 `@xterm/addon-fit`（独立 chunk）。顶栏采用与终端画布统一的深色 Radix 表面，主栏展示环境名、模式徽章（实时试运行 / 正式模板）、状态点（连接中 / 准备中 / 已就绪 / 已断开）及清屏、重新试运行 / 重连、展开/还原宽度与关闭操作，次栏按需展示模板来源徽章、基于已保存配置提示、回车提示与沙箱 ID 复制；`template` 模式准备阶段在面板内显示中文/英文步骤遮罩，`live` 模式仅在创建沙箱阶段显示遮罩，创建完成后立刻显露终端画布以实时呈现安装与初始化输出。从未连通即关闭或异常关闭时在终端写出原因；重连或重新试运行时先解绑旧 socket 回调并申请新票据；连接建立后补发一次 fit 与 resize，容器尺寸为 0 时不 fit。终端使用系统等宽字体，避免网页字体字宽与 xterm 测量不一致。开发服务器为终端路径单独配置 `ws: true` 且不改写 `Host` 的代理，生产环境的反向代理需对该路径放行 WebSocket 升级。

## 验证

- 单测：`go test ./internal/environments -run TestTerminal -race`，覆盖 Origin 归一化与 scheme、握手识别、每用户并发、升级后拒绝原因、准备失败输出与删除、空闲与最长时长提示及 `exit`、停机、输出上限、写循环失败后发送不阻塞、断开删除、准备中断开取消、输入/resize/退出码转发、模板与环境变量传递、15 次结束后 goroutine 不增长；`go test ./internal/runtime/e2bruntime -run TestPTY` 用真实 SDK `Pty` 对接假 envd，验证 `Close()` 后 `Wait()` 返回（旧的 `Disconnect()` 实现会超时失败）以及 `OpenPTY` 响应取消；`internal/api` 覆盖组织选择器只对终端握手生效与路由遥测；前端 `terminal.test.ts` 与 `form.test.tsx` 覆盖 URL、控制帧与按钮显示条件。
- 本地 e2b-local：默认模板补装 pip 包、`stty size` 跟随窗口、`exit` 后断开并删除 Sandbox；预构建模板（本地构建的 JDK 17 镜像）跳过补装，`JAVA_HOME`、`java`、`mvn` 为 17，环境变量可见。
- 未验证：线上 Cube 的 PTY、`onTimeout=kill` 与 Cube lifecycle-manager 的回收边界。
