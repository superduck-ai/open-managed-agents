# E2B Sandbox 镜像合同

## 范围

本文定义 Open Managed Agents 的 Cloud Session 启动代码可以依赖的 E2B 镜像能力。镜像构建位于部署侧；本仓库的 Runner 只校验和消费合同，不通过配置猜测二进制位置，也不在 Sandbox 启动时下载安装运行依赖。

## 必需二进制与权限

镜像必须满足：

- `/opt/rclone/rclone-filestore` 存在、是 Linux 可执行文件，并支持 `multimount --config <path>`。
- Sandbox 具有 rclone-filestore 创建五个固定 FUSE mount、以及最多 8 个 `/mnt/memory/{slug}` 附加 mount 所需的设备、capability 和 mount namespace 权限。
- `/usr/local/bin/environment-manager` 与 `/opt/claude-code/bin/claude` 必须可执行；Manager 入口固定为前者，Claude 路径仍可通过 `environment_runner.claude_path` 配置。配置 `environment_runner.manager_artifact` 后，可以下发制品，或在声明目标版本时复用版本足够新的 Manager，见下文“Environment Manager 独立升级”。
- 配置 Manager 制品时，镜像必须提供 `sh`、`sha256sum`、`cut`、`chmod`、`mv`、`ln`、`mktemp`、`rm`、`rmdir`，并允许 Runner 写入和执行 `/opt/env-runner/`，以及修改 `/usr/local/bin/` 目录。
- `rclone-filestore multimount` 可以创建 `/mnt/user-data/outputs`、`/mnt/session/uploads`、`/mnt/transcripts`、`/mnt/user-data/tool_results` 和 `/root/.claude/skills` 的挂载点，并能在配置包含 memory store 时创建 `/mnt/memory/{slug}`；同时必须能写入 `/tmp`，且允许 Runner 在本地盘创建 `/mnt/memory`。
- Runner 必须能创建 `/mnt/session`，并将 `/mnt/session/outputs` 软链到 `/mnt/user-data/outputs`。标准输出路径若已存在，只接受目标一致的软链或空目录；其他内容停止启动并保留数据。
- 镜像和 Environment Manager 不能重新创建 `/root/.claude/skills` 软链，也不能依赖 `/mnt/skills` 或 `/workspace/skills` 解压目录。
- Environment Manager 启动命令以 root 执行，并依赖 `/bin/sh`、`cat`、`mktemp`、`chmod`、`mv`、`rm`、`mkdir` 维护 apt 的代理 CA 信任；安装了 apt 的镜像须提供非空的 `/etc/ssl/certs/ca-certificates.crt`，且 `/etc/apt/apt.conf.d` 不能是软链，并由 root 所有。这些条件不满足时只记录告警，不阻塞 Manager 启动。见 [《CCRv2 MITM 证书签发设计》](./ccrv2/mitm-certificate-issuance.md#沙箱内-apt-信任)。
- 配置 `environment_packages.apt.mirror_url` 时，Runner 在 `packages` 阶段以 root 执行改写脚本，镜像须提供 `/bin/sh`、`awk`、`mktemp`、`cp`、`cmp`、`mv`、`rm`，且 root 可写 `/etc/apt/sources.list` 与 `/etc/apt/sources.list.d/`；源文件为软链时跳过。失败只记录告警，不阻塞启动。见 [《Environment Package 安装》](./environment-package-provisioning.md#apt-源)。

`rclone-filestore` 路径固定为 `/opt/rclone/rclone-filestore`，不提供 `rclone_filestore_path` 配置。镜像若缺失该文件或没有执行权限，后台命令启动失败或 ready marker 在 `20s` 内不会出现；Runner 会把 Sandbox 标记为失败并 Kill，不会启动 Environment Manager。

## Claude Code 版本

Claude Code 随镜像发布，Environment 使用其绑定模板中的版本。Runner 检查 Manager 和 Claude 二进制可执行，并以 `--claude-agent-version current --claude-path <镜像内路径>` 启动 Environment Manager。

`current` 模式读取二进制的 `--version`，使用并记录实际版本；无法识别版本时初始化失败，不尝试下载安装。

升级 Claude Code 通过发布新镜像完成，构建时固定版本并校验产物。已有 Environment 继续使用绑定模板，不在会话启动时升级。

## Environment Manager 独立升级

真实制品回归使用 `chat public`，分别设置 `OMA_MANAGER_ARTIFACT_MODE=path` 和 `url`，并通过 `OMA_MANAGER_ARTIFACT_PATH` 指定已构建的 Linux 二进制。测试先验证校验失败会停止 Work 并清理 Sandbox，再使用正确制品完成公开会话启动、真实挂载和聊天回合。Manager 使用固定入口 `/usr/local/bin/environment-manager`。 设置 `OMA_MANAGER_ARTIFACT_VERSION` 为制品真实版本时，还会验证旧版本升级、相等/更高版本跳过上传、SHA 目录复用后切换软链，并检查选中二进制的校验和、镜像原文件未变化和真实聊天回合。执行入口与边界见 `.agents/skills/verify-be/features/public-start.md`。

Environment Manager 可以独立于镜像发布。部署在 `environment_runner.manager_artifact` 中配置一个 Linux 可执行制品，二选一：

- `path`：API 服务所在主机的本地文件，例如 environment-manager 发布流程产出的 `dist/environment-manager_linux_arm64`。Runner 每次启动前比较文件大小与修改时间，变化后重新读取并计算 SHA-256，因此原子替换（同目录写临时文件后 `mv`）即可让后续 Sandbox 使用新版本，无需重启服务。读取完成后再次检查大小与修改时间，读取期间被原地改写（如 `cp` 覆盖）则本次加载失败且不缓存，下一次启动重新读取。可选的 `sha256` 用于固定预期版本，不一致时拒绝启动。
- `url`：HTTP(S) 下载地址，必须同时提供 `sha256`。由 API 服务下载并校验，按进程缓存；下载不设总时长上限，连续 `60s` 未收到数据视为卡住并失败；更换版本时同时修改 `url`/`sha256` 并重启服务。Sandbox 不需要访问该地址。

可选的 `manager_artifact.version` 声明制品的完整语义版本，例如 `0.1.0` 或 `1.0.0-rc.2`。API 主机可能运行在 macOS 或使用不同 CPU 架构，因此不在 API 主机执行 Linux 制品来读取版本。未填写该字段时保持原行为，每次安装配置的制品。

填写 `version` 后，Runner 在上传前先对 Sandbox 中的 固定入口 `/usr/local/bin/environment-manager`执行 `--version`，单次探测最多 10 秒。识别 `environment-manager <version>` 和兼容名称 `environment-runner <version>`；以语义版本规则比较，正确处理数字段和预发布版本。已有版本大于或等于声明版本时，直接使用该路径，不上传或替换文件；此时不要求本地制品可读，也不等待制品加载。URL 的启动预加载仍按原生命周期执行。

已有二进制不存在、不可执行、探测失败、版本无法识别或版本较旧时继续原安装流程；调用上下文已取消时停止处理。加载并校验制品后，还会对其 SHA-256 安装路径执行相同版本探测，避免重复上传同一 Sandbox 中已安装的版本。需要安装时，除 SHA-256 校验外，还要求制品 `--version` 返回的版本字段与声明的 `version` 完全一致，确认成功后才原子激活；声明错误不会替换已有目标文件。

```yaml
environment_runner:
  manager_artifact:
    path: /srv/oma/environment-manager_linux_arm64
    version: "0.1.1"
```

Git 提交、构建时间和 SemVer build metadata 不决定版本大小。历史构建使用 `0.1.0`，此次配套 Rust 制品升为 `0.1.1`；之后不同提交构建出的同版本二进制仍会按本规则复用，发布需要升级的代码时必须递增包版本。要强制按制品内容替换或回滚，移除 `version`，继续使用原有 SHA-256 安装流程。版本复用刻意允许已有较新二进制与配置制品的 SHA-256 不同。

两种模式的制品都以 `<sha256>` 命名缓存在 API 主机临时目录（`os.TempDir()` 下的 `oma-environment-manager-*`）中，而不是常驻进程内存；上传时从该文件流式写入 Sandbox（E2B envd 支持时使用 octet-stream，不在内存中整体缓冲）。新版本生效后删除旧缓存文件，已打开该文件的上传不受影响。同一进程任意时刻最多一次加载在进行，`path` 模式的重新读取同样不在锁内执行，并发启动等待同一次结果。

`url` 模式的下载时机：

- 服务启动时 `Runner.Start` 立即在后台预加载，不阻塞启动；即使 `environment_runner.enabled=false`，处理按需创建 Sandbox 的实例也会预加载。
- 同一进程任意时刻最多一个下载在进行。第一次需要 Manager 的 Sandbox 若遇到预加载尚未完成，就等待同一次下载的结果，不重复发起请求；等待受该 Sandbox 启动上下文约束，等待方超时或取消不会中断下载本身。
- 下载成功后缓存为本地文件，后续新建与恢复直接复用。失败不缓存：记录 `environment manager artifact load failed` 告警，正在等待的 Sandbox 启动失败，下一次需要 Manager 时重新下载。
- 无论下载由预加载还是某次启动触发，都使用 Runner 生命周期上下文：服务关闭时取消下载，Runner 的停止函数等待下载 goroutine 退出。

```mermaid
sequenceDiagram
    participant S as Runner.Start
    participant A as managerArtifactSource
    participant U as Artifact URL
    participant W as Sandbox launch
    S->>A: Preload (background)
    A->>U: GET (single in-flight fetch)
    W->>A: Load
    alt cached
        A-->>W: artifact
    else fetch in flight
        A-->>W: wait for same fetch (bounded by launch ctx)
    else no cache and no fetch (previous failure)
        A->>U: GET again
    end
    U-->>A: stream to local cache file, verify sha256
    A-->>W: artifact or error (errors are not cached)
```

制品上限为 512 MiB，必须与 Sandbox 架构匹配。未配置时 Runner 行为不变，直接使用镜像内 `/usr/local/bin/environment-manager`。

```mermaid
flowchart TD
    W["work_metadata"] --> N{"Needs Manager? (Cloud Session or package provisioning)"}
    N -->|no| J
    N -->|yes| C{"manager_artifact configured?"}
    C -->|no| I["Use /usr/local/bin/environment-manager from image"]
    C -->|yes| V{"version declared and fixed entry version >= required?"}
    V -->|yes| U["Use selected Manager path"]
    V -->|no| L["Load cached artifact file on API host (sha256 verified)"]
    L --> T{"version declared and SHA install path version >= required?"}
    T -->|yes| K["Atomically switch /usr/local/bin/environment-manager symlink"]
    K -->|ok| U
    K -->|fail| F
    T -->|no| S["Stream via Files API to /opt/env-runner/<sha>/environment-manager.partial"]
    S --> A["One command: chmod 0755, sha256sum check, --version and declared version check, mv -f, switch symlink"]
    A -->|fail| F["Fail work and kill Sandbox"]
    A -->|ok| U
    L -->|fail| F
    I --> J["manager_install runs in parallel with packages (and filestore when no package provisioning)"]
    U --> J
    J --> R["package_provision then filestore (when provisioning) ... manager_start (provision-packages and task-run use the same path)"]
```

安装发生在 Runner 的 `manager_install` 阶段（仅在配置了制品时出现）。它在 `work_metadata` 之后与 `packages`（写入包源配置）并行执行；不需要现场安装软件包时 `filestore` 也加入同一组并行。并行组全部完成后才进入 `package_provision`，需要现场安装软件包时安装成功后才执行 `filestore`，最后启动 Manager，所以包安装的 `provision-packages` 与启动会话的 `task-run` 使用同一个 Manager，安装脚本也看不到会话挂载。`manager_install` 或 `filestore` 失败时取消同组其余阶段，并只清理一次 Sandbox；`packages` 写入失败仍只记录告警。新建 Session 与恢复（resume，Runner 为已有 Code Session 创建 replacement Sandbox 并以 `--session-mode resume-cached` 启动 Manager）共用这一入口，Brain 模式按需创建的 Sandbox 也一样；因此已有 Session 在下一次恢复时就会切换到当前配置的 Manager，旧镜像无需重新打包。

约束与失败语义：

- 未通过版本复用时，制品安装保持 fail-closed：读取、下载、校验、上传、`--version` 冒烟、声明版本核对或激活任一步失败都会以 `environment manager artifact install failed` 结束本次 Work 并终止 Sandbox，不静默回退到旧版本。
- 安装路径为 `/opt/env-runner/<sha256>/environment-manager`，按 SHA-256 区分。校验成功后通过同目录 `mv -f` 激活文件，再在入口目录创建临时软链并原子替换固定入口 `/usr/local/bin/environment-manager`。镜像原有的 `/opt/env-runner/environment-manager` 保留。不再提供入口路径配置；原入口是普通文件时也会替换为软链，目录入口会被拒绝。校验或软链切换失败时原入口不变，已经写入的 SHA 文件可留待重试。仅当声明 `version` 且版本探测满足条件时跳过上传；未声明时不做版本探测。
- E2B 暂停后自动恢复的 Sandbox 会恢复原进程内存，正在运行的 Manager 不会被替换；新版本在该 Session 下一次创建 replacement Sandbox 时生效。
- 安装日志记录 `sandbox_id`、`manager_sha256` 与大小；复用日志记录 `sandbox_id`、`manager_path`、`manager_version` 和 `required_manager_version`，不记录原始版本输出或制品 URL 中可能存在的查询参数。

## Runner 创建的临时状态

镜像不应预置以下运行时文件：

| 路径 | 所有者 | 生命周期 |
| --- | --- | --- |
| `/tmp/rclone-mount-config.json` | Runner/rclone | E2B Files API 写入，启动命令设为 `0600`，ready 后由就地命令删除（失败回退最多重试三次） |
| `/tmp/rclone-mounts/ready` | rclone-filestore | 配置中的全部 mount（五个固定盘 + N 个 memory）ready 后创建 |
| `/tmp/rclone-mounts/rc.sock` | rclone-filestore | 位于 `0700` 目录下的本地 Unix Domain Socket（`--rc --rc-addr unix:///tmp/rclone-mounts/rc.sock --rc-no-auth`），Brain 模式向 Manager 导出 `RCLONE_RC_SOCKET` |
| `/tmp/rclone-mounts/cache` | rclone-filestore | `RCLONE_CACHE_DIR` 本地 VFS 缓存目录，配合 `RCLONE_VFS_WRITE_BACK=200ms` |
| `/mnt/memory` | Runner | 有 memory store 时 `mkdir -p` 出的本地盘；不是 Filestore mount |
| `/mnt/memory/MEMORY.md` | Runner | rclone ready 后由 E2B Files API 写入；只在本 Session 有效 |
| `/etc/apt/oma-upstream-proxy/ca-bundle.crt` | Manager 启动命令 | MITM 开启时每次启动原子覆盖（系统 CA + 代理根，`0644`）；MITM 关闭时删除 |
| `/etc/apt/apt.conf.d/zz-oma-upstream-proxy-ca` | Manager 启动命令 | 与 bundle 成对：先写 bundle 后写 conf，先删 conf 后删 bundle |
| `/tmp/claude-code-sessions/<session>/apt-ca.log` | Manager 启动命令 | 仅在 apt 信任配置失败时写入原因与告警 |

Runner 每次创建新的 Sandbox，通过 E2B 后台进程 API 以 `RCLONE_CACHE_DIR=/tmp/rclone-mounts/cache`、`RCLONE_VFS_WRITE_BACK=200ms` 及 `--rc --rc-addr unix:///tmp/rclone-mounts/rc.sock --rc-no-auth` 启动 rclone，不在 Sandbox 中写 PID 或 exit marker。Runner 通过单条 shell 命令（`rcloneWaitAndCleanupCommand`，外层超时 `20s + 5s` 宽限）轮询 `/tmp/rclone-mounts/ready` 并在就绪后就地删除配置文件，不探测 rclone PID；仅在就地删除失败（退出码 `125`）时回退到最多三次删除重试与 Files API 校验。`/tmp/rclone-mounts/ready` 必须只表示配置里的全部 mount 均已可用（五个固定盘，加上 Session 快照中的 N 个 `/mnt/memory/{slug}`）；部分就绪不能创建 marker。父目录 `/mnt/memory` 不是第 N+1 条 rclone 挂载。Brain 模式下 Manager 启动命令导出 `RCLONE_RC_SOCKET=/tmp/rclone-mounts/rc.sock`；FAT 实测确认当前 `rclone-filestore v1.75.0-DEV` 在 `rc.sock` 暴露 `/core/version`，而 `POST /vfs/flush` 返回 `404`（当前 `RCLONE_VFS_WRITE_BACK=200ms` 已保障写后即时可见，外部 Manager RC flush 对齐归属 `environment-manager-rs` PR #20）。

## 固定文件系统视图

ready 后镜像内必须呈现：

```text
/mnt/user-data/outputs       # read-write
/mnt/session/outputs         # symlink to /mnt/user-data/outputs
/mnt/session/uploads         # readonly
/mnt/transcripts             # readonly
/mnt/user-data/tool_results  # readonly
/root/.claude/skills         # readonly virtual archive tree
/mnt/memory                  # local disk when N>0; not a FUSE mount
/mnt/memory/MEMORY.md        # session-local index written after ready
/mnt/memory/{slug}           # optional FUSE mount per attached store
```

File resource 不新增独立 FUSE mount，也不创建逐文件软链接。resource 写事务已经在当前 Session 的 `filesystem_id` 下插入借用 Files 对象的数据库 entry，rclone 只负责把 `/uploads` 权威 namespace 整体只读挂载到 `/mnt/session/uploads`。显式请求 `mount_path=/workspace/data.csv` 会映射为 Filestore 与公开响应中的 `/uploads/workspace/data.csv`；省略时使用 `/uploads/<file_id>`，Sandbox 中对应 `/mnt/session/uploads/<file_id>`，不使用原始文件名。镜像、Runner 和 Environment Manager 都不负责下载、复制、调和或投影单个 File resource，Runner 也不再把 `type=file` resource 转发给 Environment Manager。

同一 `filesystem_id` 的 namespace 在 mount 存活期间继续由数据库维护。运行中增删 File resource 不重建 FUSE mount；现有 Sandbox 在 `/uploads` 的 `1s` metadata cache 刷新后读取到新的 namespace 状态。

`/root/.claude/skills` 是 Filestore `/skills` 的直接 mount。`rclone-filestore multimount` 在内部对 destination 执行 `MkdirAll`，Runner 不再单独准备五个固定挂载目录；archive 解包视图由 Filestore 服务虚拟生成，镜像和 Environment Manager 不下载、不复制、不解压 skill zip。该 mount 与其他只读 mount 一样使用只读 Token、`readonly=true`、`uid=999`、`gid=1000`、目录权限 `0755` 和文件权限 `0644`。

有 memory store 时例外：Runner 在启动 rclone 前 `mkdir -p /mnt/memory`，把父目录留在本地盘上，再让 rclone 把每个 `{slug}` 挂到其子路径。`MEMORY.md` 不是 Filestore 对象。

## 启动顺序合同

```mermaid
flowchart TD
    R["Resolve trusted Session filesystem scope"] --> A["Create E2B Sandbox"]
    A --> P{"Brain fast path (no package provisioning)?"}
    P -->|yes| B1["Parallel: prepare outputs/memory + start rclone-filestore (RC) + shell wait & cleanup"]
    P -->|yes| B2["Parallel: start Environment Manager via stdin + wait ready wake"]
    B1 -->|"mount error / 20s timeout"| F["Cancel sibling, dispatch no tools, fail work & kill Sandbox"]
    B2 -->|"start / ready error"| F
    B1 --> BJ["Join: all mounts ready (5+N) & Manager ready"]
    B2 --> BJ
    BJ --> BR["Mark Sandbox running + tool_call_ready_at"]
    P -->|no| M{"Session has memory stores?"}
    M -->|yes| K["mkdir -p /mnt/memory"]
    M -->|no| O["Prepare standard outputs alias"]
    K --> O
    O -->|conflicting path| F
    O -->|ready| W["Write config"]
    W --> B["Start rclone-filestore (chmod 0600 + RC)"]
    B --> C{"Shell wait ready (5+N) & delete config?"}
    C -->|"error / 20s timeout"| F
    C -->|"yes"| MD{"N > 0?"}
    MD -->|yes| WMD["Write /mnt/memory/MEMORY.md + remount ro"]
    MD -->|no| G["Mark Sandbox running / heartbeat Work"]
    WMD --> G
    G --> I["Create local Code Session (if needed)"]
    I --> AP["Configure or clean apt CA trust (failure only warns)"]
    AP --> H["Start Environment Manager via stdin"]
    H --> J["Brain: wait ready & mark running + tool_call_ready_at; otherwise publish metadata"]
```

File resource 与 `/uploads` entry 的一致性由 resource 写事务负责，Runner 不在启动时修复 namespace。非 Brain 模式及需要现场安装软件包的串行场景下，Environment Manager 仍在 rclone ready 之后启动；Brain 模式无额外包安装需求时，Manager 与 filestore 并行启动（startup JSON 统一经 stdin 传入，不落盘），在全部挂载就绪且 Manager 首次领取就绪后汇合再将沙箱置为 `running` 并写入 `tool_call_ready_at`，确保任何工具调用在挂载完成前都不会被派发。挂载或 ready 失败时并行分支取消同组阶段、不派发任何工具调用并统一清理 Sandbox。shell 就地配置删除失败（退出码 `125`）时回退有限重试与 Files API 校验并记录脱敏告警，不会杀掉已经就绪的 Sandbox；outputs token 在协议层只允许写 `/outputs`。

## 镜像验收

仓库中的真实 E2E 固定使用
`ghcr.io/superduck-ai/managed-agent-sandbox:latest`，避免测试配置静默回退到不含
`rclone-filestore` 的通用 template。部署前仍应将通过验收的镜像 digest 固化到发布系统，
不能把可变的 `latest` 当作生产可复现性边界。

发布新的 E2B template 前至少验证：

1. `test -x /opt/rclone/rclone-filestore` 成功。
2. 用临时测试 filesystem 启动固定 multimount（含 0 或 N 个 `/memory/{slug}`），ready marker 在超时内出现。
3. `/mnt/session/outputs` 与 `/mnt/user-data/outputs` 可读写同一文件，经标准路径写入的文件可由 Session Files 列表发现并下载，另外四个固定 destination 拒绝写入；`/root/.claude/skills/<skill>/SKILL.md` 可由 Claude Code 直接发现。有 store 时 `/mnt/memory/{slug}` 按快照权限可写或只读，父目录 `/mnt/memory` 仍是本地盘。
4. 只通过 Files API 上传对象并给 Session 添加 File resource，不在测试侧直接写 Filestore；确认 resource 写入已创建 `/uploads/workspace/data.csv` 的数据库引用，启动后可通过 `/mnt/session/uploads/workspace/data.csv` 读取且写入失败。
5. 正常路径 ready 后 `/tmp/rclone-mount-config.json` 不存在；模拟删除失败时确认最多重试三次、记录脱敏告警且 Sandbox 继续运行。日志和进程命令行不包含 Filestore Token，outputs token 不能写入其他 source。
6. 镜像不得预置 `/root/.claude/skills` 软链；`rclone-filestore multimount` 负责创建 destination，Environment Manager 启动后不得创建软链或产生 `/workspace/skills` 解压副本。
7. 串行路径（非 Brain 模式或需要现场安装软件包）在 ready 等待失败或 `20s` 内未出现 marker 时不会启动 Environment Manager，并终止 Sandbox；Brain 并行快路径在挂载失败或超时时取消并行阶段、绝不推进 `running`（无任何工具调用派发），并终止清理 Sandbox。具体 shell 等待与就地删除合同见 [filestore.md](filestore.md)。
8. 有 memory store 时 ready 后存在 `/mnt/memory/MEMORY.md`；无 store 时不创建 `/mnt/memory`。Memory mount 或 `MEMORY.md` 写入失败与固定盘失败一样 fail-closed。跨 Session 寿命见 `tests/environments_memory_sandbox_e2e_test.go`。

Token 绑定当前 Sandbox 且不含墙钟有效期，长生命周期 Sandbox 无需续签；Sandbox 停止，或 Session 终止、归档、删除后服务端拒绝该 token。


## Git 资源准备

Git 资源 URL 必须以 `.git` 结尾（不接受 `.git/`），由 OMA 统一校验后原样下发。该规则也适用于已存储资源的运行时校验；旧资源需更新为以 `.git` 结尾的克隆地址，不自动补全。Environment Manager 复用既有 sources 编排，在启动 Claude 前准备 Git 工作树。OMA 下发 `git_info.ref` 和 `mount_path`，默认分支省略 ref，指定分支使用 `refs/heads/<name>`，提交仅接受完整的 40 或 64 位十六进制 SHA；Git 凭据由已有 OMA 代理注入，不进入启动参数。

Git 准备失败沿用既有初始化失败流程，不下发继续启动开关，不改写 Claude settings 或注入资源告警 hook。源码变更需构建匹配的 Manager artifact 才会进入新 Sandbox；可通过 `environment_runner.manager_artifact` 下发，无需更新运行镜像。

Memory 沙箱 E2E 在 Environment Manager 启动前从 Worker 事件队列记录初始化提示词；Worker 确认后的消息不再依赖旧的数据库 inbound-event 查询。
