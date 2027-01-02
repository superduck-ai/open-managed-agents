# 开发质量门禁

## 目标

仓库使用统一、可复现的本地提交门禁和 CI 门禁，使本地开发与 Pull Request CI 对格式、文件卫生和 Go 静态分析保持相同判断。

## Amp Orb 环境

- `.agents/setup` 准备可复用的 Orb 快照：按根模块与 lint 工具模块中较高的 Go 版本安装工具链，固定 Bun `1.4.4`（支持 Brain 的 v2 lockfile）和 just `1.59.0`，缺少 uv 时安装 `0.11.19`。工具安装到 `/usr/local/bin` 可访问的位置，非交互 login shell 与受管服务无需额外激活开发 shell。
- setup 使用两个 Bun frozen lockfile，下载两个 Go module 的依赖，准备仓库固定的 pre-commit 环境，调用已有 `scripts/generate-go.sh --cached`，并预热应用与 golangci-lint 的 Go 编译缓存。每一步输出耗时；重复执行复用包管理器和生成器已有缓存，不另建依赖指纹。
- 未配置 `core.hooksPath` 时安装仓库 hook；已有自定义 hook 路径时保留它，只准备 pre-commit 环境，并提示提交前显式执行 `./scripts/pre-commit.sh run`。不要为安装 pre-commit 清除 Orb 的身份或其他自定义 hooks。
- `.agents/resume` 仅检查工具可用性，不安装依赖、不执行测试、不启动服务。缺少工具时明确提示重新运行 setup。
- setup 不运行 `just dev-init`，不创建或复制用户凭证，不初始化数据库或开发租户。默认 Go 单测使用进程内依赖，无需 PostgreSQL、Redis、NATS 或 MinIO daemon。完整运行环境仍按开发指南显式初始化；真实集成与 verify-be 的授权和隔离要求不变。
- 精确匹配的项目快照可跳过 setup；过期快照重跑 setup 并复用已安装依赖。生命周期脚本需要进入项目默认分支后，才对后续新 Orb 生效。`.amp/portals/*` 为本地生成文件，不纳入版本控制。

## Pre-commit 门禁

- `.pre-commit-config.yaml` 固定通用 hook 版本，并排除由上游流程生成的 quickstart 请求文件。
- 通用 hook 检查尾随空白、文件结尾、合并冲突标记、YAML/JSON 语法、私钥、大文件和混合换行符。
- 暂存 Go 文件先由 `gofmt` 格式化，再对其所属 package 执行仓库 `.golangci.yml` 规则；独立的 `unused` 门禁随后分析全部 Go package 和测试，阻止不可达的包级声明进入提交。jscpd 再对 Go 和 TypeScript/TSX 生产代码执行独立的复制代码预算。
- 暂存前端代码、配置、样式和 Markdown 由 `web` 中固定版本的 Prettier 格式化，并遵循 `web/.prettierignore`。
- 官方 `check-added-large-files` hook 使用 `--enforce-all`，因此新增和修改的文件都执行统一的 1 MiB 上限。由服务嵌入的 `internal/platformapi/directory_servers.json` 保存为紧凑 JSON，避免为生成数据引入长期阈值例外。
- `just hooks-install` 为当前 Git clone 安装 hook，同一 clone 下的 worktree 共用该 hook。若机器尚未安装 `pre-commit`，`scripts/pre-commit.sh` 会通过 `uv` 安装固定版本 `4.6.0`；`just hooks-run` 可对全部跟踪文件复跑门禁。

## 配置与执行

- yourbatis 根据 `internal/db/*.xml` 生成的 `*.sqlmap.gen.go` 不提交；`scripts/generate-go.sh` 是统一生成入口。无参数调用会先删除 `internal/db` 下已有的 `*.sqlmap.gen.go`，再执行 `go generate ./internal/db`，避免已删除 Mapper 留下的 ignored 生成文件继续参与编译。Go lint、死代码、复杂度、测试、CI 和 Docker 构建继续使用该全量入口。
- 开发重启使用 `scripts/generate-go.sh --cached`，由重启脚本调用一次；`just server` 和 `just restart-server` 不再另设生成前置步骤。检查通过后才停止旧服务，因此生成失败时旧服务继续运行。其他 Go 业务代码的编译仍由 `go run ./cmd/oma-server` 完成。
- `cmd/generate-go` 只依赖 Go 标准库。缓存输入包含 DB 包非测试、非 Mapper 生成的 Go 源码和 XML、DB 与生成器的本地传递依赖源码、模块文件、workspace 配置、生成入口源码及稳定的 Go 构建环境。通过 `go list -deps -e -json` 发现依赖；无法解析时全量生成且不保存缓存。摘要包含路径和内容，能识别新增、删除和保留原修改时间的修改。
- 缓存同时保存 `internal/db` 下全部 `*.sqlmap.gen.go` 的路径与内容摘要。产物缺失、修改或出现多余文件时缓存失效，先清空全部旧产物再全量生成。缓存保存在当前 worktree 的 ignored 路径 `tmp/go-generation/cache.json`，不跨 worktree 共享。成功的全量生成也可以建立缓存。
- 两种模式均通过操作系统文件锁串行执行；生成子进程继承锁，即使父进程被强制终止，也不会在旧生成进程退出前允许另一个任务生成。进程退出后锁自动释放。开始重建前删除旧缓存；仅生成成功且前后输入摘要一致时原子保存新缓存。收到中断或终止信号时停止生成子进程组。生成失败、中断、依赖解析失败或生成期间输入变化都不会留下有效缓存。使用 `GOFLAGS` 指定 `-overlay` 或 `-modfile` 时保守地禁用缓存，继续全量生成。
- `.golangci.yml` 是常规 Go lint 规则来源；复杂度和死代码等需要不同扫描范围的专项门禁使用独立的固定配置。
- `just lint` 在本地对所有 Go package（包括测试）运行相同配置。
- `.golangci-dead-code.yml` 单独启用 golangci-lint 的 `unused` 分析器并覆盖测试代码；`just dead-code` 通过 `scripts/go-dead-code.sh` 枚举当前 Go module 的仓库 package，避免本地前端依赖中的第三方 Go 示例污染结果。
- `.github/workflows/lint.yml` 在 Pull Request 和 `main` 分支推送时运行固定版本的 `golangci-lint`。
- `.github/workflows/dead-code.yml` 在 Go 代码或死代码配置变化时运行固定版本的 `unused` 分析，pre-commit 使用相同脚本阻止不可达函数、方法、变量、常量和类型进入提交。
- `.jscpd.json` 与 `web/.jscpd.json` 固定 strict token 检测规则：复制块至少 12 行且至少 70 token；Go 生产代码上限为 3.75%，TypeScript/TSX 生产代码上限为 1.1%。两个应用分别执行，避免合并百分比掩盖单侧增长；测试、suite 和生成文件不计入生产预算。
- `.github/workflows/duplicate-code.yml` 和 pre-commit 都调用 `scripts/check-duplicates.sh`。本地通过 `just duplicates` 运行同一门禁，超限时输出 clone 文件与行号供重构定位。
- `.github/workflows/large-files.yml` 在每个 Pull Request 和 `main` 分支推送时通过固定版本的 `uv` 和 `pre-commit` 对全部受跟踪文件运行同一个官方 hook，确保本地与 CI 共用一套实现和阈值。
- 门禁启用 `govet`、`ineffassign`，以及覆盖时间计算、日志参数、切片初始化、序列化标签、nil 错误、变量重赋值、数据库 rows/资源关闭和 tracing span 的专项分析器，同时用 `gofmt` 检查格式。

规则变更应先在本地通过 `just lint`、`just dead-code` 和 `just duplicates`，再提交配置与必要的代码修复；不要通过全局排除、提高重复率预算、`nolint`、伪造引用或跳过标记隐藏既有问题。

## Go 测试分层

默认 `just test` 在生成 Mapper 后执行 `go test ./... -count=1`，只运行普通单测。单测允许进程内 fake、miniredis、嵌入式 NATS 与临时本地 HTTP/TCP 端点，不读取部署配置连接真实依赖。测试代码需要真实 PostgreSQL、Redis、S3 或外部 SDK/CLI 时使用 `integration` build tag，包括 `tests/` 下的 API、数据库和生命周期回归。同文件混有纯逻辑测试时拆分文件，保持默认单测覆盖不变。

| 命令 | 执行范围 |
| --- | --- |
| `just test` | 默认 Go 单测 |
| `just test ./internal/tunnels -run '^TestRequestBindingRespectsCallerTimeout$'` | 定向普通单测 |
| `CONFIG_FILE=/path/to/test-config.yaml just test-integration` | 普通单测和集成回归，使用隔离依赖 |
| `CONFIG_FILE=/path/to/test-config.yaml just test-integration ./tests -run '^TestFilesAPI$'` | 定向 API 集成回归 |

`integration` 标签将集成测试加入对应 package，因此集成命令也运行包内单测。省略标签时，即使环境配置了真实依赖，也不会编译或执行集成测试。`e2e` 和 `e2b_integration` 继续显式启用既有场景；`tests/` 的共享 fixture 同时供这些构建使用。verify-be 子测试显式传递 `-tags=integration`，保持原场景和完整 suite 的覆盖，不将默认单测结果冒充集成验收。

常规 lint、死代码检查与 package 枚举启用 `integration` 标签，保留对集成源码的静态检查。复杂度与重复代码仍按既有生产代码范围分析。`scripts/tests/go-packages_test.sh` 同时守卫仅含集成测试的 package 不会从门禁枚举中消失。CI 的测试分层脚本使用 runner 默认提供的 `grep` 检查 package 和文件列表，不依赖额外安装 ripgrep。CI 的普通单测入口不配置真实依赖，也不启用集成标签。仓库历史验收记录中拆分之前的 `just test` 仍表示当时的全量入口，不改写历史结果。

修改 schema 或 handler 后默认运行普通单测，不再自动触发整个集成包。需要定向集成验证时显式选择最小范围，整域或全量回归按用户指定范围单独触发。缺少依赖、skip 或未执行不能报告为集成通过；`just test-integration` 与 verify-be 的授权要求分别遵循 `AGENTS.md`。

## Herdr 辅助审查

`herdr/review.py` 在当前 Herdr tab 中启动 grok 和 cckimi 并行审查，再将两份终端记录交给独立的 Codex agent。Codex 合并发现、核实代码依据并决定是否修复，修复结果仍受本文件的质量门禁约束。默认范围为当前工作区相对 HEAD 的全部未提交改动，也可显式指定范围。

review 阶段只允许读取代码，终端记录不完整时允许另写临时报告。脚本比较 review 前后的工作区内容摘要，发生变化时停止后续修复。该检查不提供文件系统隔离。审批、失败或超时均中断编排，不代答审批、不自动重投任务，保留 pane 和 `tmp/herdr-review/<run_id>/` 下的记录供检查。终端记录缺少报告首尾标记时，Grok 通过指定 session 的 `export` 恢复，cckimi 按 Herdr 恢复流程写出完整临时报告；无法取得完整报告时停止修复。Grok 的 `agent_prompt_stalled` 仅在已处于 idle/done 且 session 导出含完整最终报告时接受，原错误仍保留。`finished` 表示回合结束且结论文件存在，具体修复和检查结果以 `conclusion.md` 为准。

该编排不自动提交或推送，也不授权 `verify-be`。脚本逻辑通过 `python3 -m unittest discover -s herdr -p 'test_*.py'` 验证；运行入口、依赖和现场处理见 `herdr/README.md`。

## 验收

- `.github/workflows/web-ci.yml` 在 PR 与 `main` 推送时执行 `web/` 的 i18n 校验、TypeScript 构建（`bun run build`）、bundle 检查（`bun run lint:bundle`）和 4 分片并行 Bun 测试；`scripts/verify-bun-test-junit.py` 解析 JUnit XML，强制零跳过、零失败且每个分片至少执行规定数量用例。
- `.github/workflows/unit-tests.yml` 将默认 Go 单测分 2 路并行执行并开启 `-race`。
- `.github/workflows/e2e-memory-sandbox.yml` 默认在隔离的本地 `e2b-local` + PostgreSQL 17 + MinIO 环境中执行 `TestMemorySandboxCrossSessionLifetime`，通过 `scripts/verify-go-test-json.py` 解析 `go test -json` 事件流，强制目标测试记录 `pass` 且跳过数为 0；`workflow_dispatch` 选择 `hosted` 模式时缺少配置 secret 直接失败，不再以 `t.Skip` 返回假绿。
- `.github/workflows/pg-integration-tests.yml` 按包和分片并行执行带 `integration` 标签的 PostgreSQL 17 集成测试（`cmd/vault-migrate`、`internal/{api,channels,db,devinit,environments,platformadmin,platformauth}` 与 `tests/`），每个分片使用独立 tmpfs PostgreSQL 17 实例与按包隔离的数据库，通过 `scripts/select-integration-tests.py`、`scripts/run-pg-integration.sh` 与 `scripts/verify-go-test-json.py` 强制零跳过与实际执行数校验。
- `python3 -m unittest -v scripts/tests/verify_ci_gates_test.py` 验证 Go `-json` 与 Bun JUnit 门禁解析器的正负样本（跳过、空匹配、先败后过、非零退出码均拒绝）。

生成缓存的验收使用 `go test ./cmd/generate-go -count=1`，覆盖失败、中断、并发、输入和产物变化、删除 Mapper、强制重建、无关代码修改及重启脚本。两个 Just 入口另用 `just --dry-run server` 和 `just --dry-run restart-server` 确认只调用一次重启脚本；Go 单测不依赖 Just。DB 实际生成后执行 `go test ./internal/db -count=1`，确认生成代码可编译且 Mapper 测试通过。

```bash
just hooks-install
just hooks-run
just large-files
just lint
just dead-code
just duplicates
just test
```
