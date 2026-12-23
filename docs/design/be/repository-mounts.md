# Session Git 仓库挂载

## 目标与边界

Session 绑定多个 Git 仓库时，Environment Manager（EM）逐个浅克隆，启动时间随仓库数线性增长。开启 `environment_runner.repository_mounts` 后，Runner 改为在 Sandbox 内挂载仓库：内容由节点上的 `gitcasd` 缓存，按需读取。

该功能默认关闭。挂载失败的仓库由 EM 按原流程克隆，不影响 Session 启动。Self-hosted Environment 不挂载仓库。

## 组成

```mermaid
flowchart LR
  subgraph Sandbox
    M["rclone-filestore multimount<br/>（独立进程，只挂 Git 仓库）"]
    EM[Environment Manager]
  end
  R[Runner] -- "签发租约、启动、等待就绪" --> M
  R -- "sources" --> EM
  M -- "vsock + 租约" --> C[节点 gitcasd]
  C -- "未命中 / 每次挂载 + 租约" --> E["/internal/v1/git-egress"]
  E -- "注入仓库凭证" --> G[Git 主机]
```

Git 挂载与 Filestore 使用两个独立进程，一方异常退出不影响另一方。

## 租约

租约沿用 Filestore token 的合同：绑定一个 Sandbox、不带到期时间，Sandbox 运行期间不续签。签名密钥与 code-session 共用 `code_session.jwt_signing_private_key_file`，但 issuer（`oma`）和 audience（`gitcas`）独立，两类凭证不能互相代用。

| claim | 含义 |
| --- | --- |
| `sub` | Session external ID |
| `sbx` | Provider Sandbox ID；`gitcasd` 要求它与 vsock 对端一致 |
| `sandbox_uuid` | `environment_sandboxes.uuid` |
| `org_uuid` / `workspace_uuid` | 租户范围 |
| `res` | Session Resource external ID |
| `url` / `repo` | 仓库 URL 及 `GitRepositoryKey` 归一化结果 |

租约不含仓库凭证。它通过启动脚本的 stdin 进入进程环境，不出现在命令行，也不写入文件。

租约没有到期时间，因此轮换签名密钥时，`gitcasd` 必须保留旧公钥，直到旧密钥签发的 Sandbox 全部结束。

## 回源入口

`gitcasd` 只调用两个操作，入口没有推送能力：

- `GET /internal/v1/git-egress/advertise`
- `POST /internal/v1/git-egress/upload-pack`

目标仓库只取自租约，请求中的路径与参数不参与选择。每次请求依次执行：

1. 验证租约签名、issuer、audience（签发时间容许 30 秒时钟偏差），以及 `url` 与 `repo` 一致。
2. 回查数据库：Sandbox 处于 `creating` 或 `running`，属于该 Session；Session 未归档、未删除、未终止；Environment 未删除。
3. 按 Environment 与 Agent 的网络策略检查仓库主机。
4. 确认 Session Resource 仍存在且 URL 未变，解密凭证并注入。匿名仓库不带凭证。
5. 解析目标地址时执行与 upstream proxy 相同的内网地址限制，然后转发。

不跟随重定向，也不向 `gitcasd` 返回上游的响应正文或除 `Content-Type` 外的响应头。

| 情况 | 状态码 |
| --- | --- |
| 租约无效 | 401 |
| Sandbox、Session 或 Resource 已失效，网络策略拒绝，上游返回 401/403 | 403 |
| 上游返回 404 | 404 |
| 上游限流 | 429 |
| 数据库不可用、上游其他错误或重定向 | 503 |

## 吊销语义

吊销依赖第 2 至第 4 步的实时回查，不依赖租约到期。停止 Sandbox、终止 Session 或移除 Resource 后，新的挂载与节点未缓存内容的读取立即被拒绝。

`gitcasd` 从节点缓存返回内容时不回查 OMA。因此仍存活的 Sandbox 可以继续读取它已挂载 commit 在节点上的缓存内容，这与它已经克隆过该仓库的效果相同。OMA 短暂不可用时，这些读取也不受影响。

## 启动流程

```mermaid
sequenceDiagram
  participant R as Runner
  participant S as Sandbox
  participant EM as Environment Manager
  R->>S: 准备可写目录，返回命令用户的 uid/gid
  R->>S: 启动 multimount（stdin 传租约与配置）
  R->>S: 等待就绪文件，最长 wait
  S-->>R: 每个仓库的 mounted / failed
  alt 全部失败、进程退出或超时
    R->>S: 停止进程并卸载
  end
  R->>EM: sources
  EM->>S: 复用已挂载仓库，克隆其余仓库
```

- 与 Filestore 挂载、软件包准备并行执行。
- OverlayFS 的可写层不能放在 overlay 根文件系统上。`/var/lib/oma/repositories` 位于 overlay 时，Runner 在其上挂载稀疏文件承载的 ext4，大小取当时的可用空间。
- 仓库属主取自 Sandbox 命令用户，避免 Git 报告 dubious ownership。
- SHA-256 commit 不支持挂载，直接克隆。
- 清理同时卸载上述 ext4 并删除稀疏文件。清理失败时目标目录可能仍被占用，本次启动按失败处理。

`sources` 始终包含全部仓库，因为 EM 还用它确定工作目录和提交签名范围。EM 以 `resume-cached` 模式复用已有 `.git` 的目录，并执行 `git checkout --force <ref>`。已挂载仓库的分支 ref 使用短名，因为 `refs/heads/<name>` 会让 HEAD 进入 detached 状态。持久化的 Session 配置保持不变。

## 已知限制

- 挂载时使用 `fallback: fail`。Sandbox 内的 upstream proxy 随 EM 启动，挂载进程无法使用它直连。`gitcasd` 长时间不可用时，未缓存内容的读取最终返回 I/O 错误。
- 挂载进程异常退出后不会自动恢复。

## 启用条件

1. 每个 Sandbox 节点运行 `gitcasd`，信任签名密钥对应的公钥，并能访问 OMA 的回源入口。
2. Sandbox 镜像内的 `rclone-filestore` 支持 `git_gitcas`、`lease_env` 和不带到期时间的租约。不支持时进程立即退出，仓库回退为克隆。
3. 公网入口与 Sandbox 出网策略都不转发 `/internal/*`。租约存在于 Sandbox 内的进程环境，Sandbox 用户可以读到；回源入口目前只校验租约，不校验调用方是否为节点。
4. 多租户生产环境启用前，`gitcasd` 到 OMA 的请求需要增加节点凭证。
5. `code_session.upstream_proxy_mitm_enabled` 与 `code_session.jwt_signing_private_key_file` 已配置。

## 测试

- 单元测试覆盖租约校验、回源拒绝与错误映射、凭证注入、挂载失败回退、`sources` 改写和 Sandbox 脚本语法。
- `TestGitLeaseScopePostgres*` 需要 `integration` 标签和 `TEST_MIGRATION_DATABASE_URL`，验证各类吊销条件与租户隔离。
