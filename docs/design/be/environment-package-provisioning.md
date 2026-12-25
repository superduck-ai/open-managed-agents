# Environment Package 安装

Cloud Environment 可以通过与 Claude 兼容的 `config.packages` 配置 `apt`、`cargo`、`gem`、`go`、`npm` 和 `pip` package。HTTP 边界负责校验 package 对象与 spec，将省略的列表规范化为 `[]`，并将编码后的 v1 manifest 限制在 1 MiB 以内。package 配置为空时，保持既有 Sandbox 启动与 runtime 发布流程不变。

对于非空 package 配置，如果环境尚未绑定已完成的预构建模板，Runner 创建 Sandbox、持久化 provider ID，然后执行：

```text
/usr/local/bin/environment-manager provision-packages --protocol v1 --stdin
```

JSON manifest 只通过 stdin 发送。命令结果必须是单个严格的 v1 JSON 值，且不得超过 16 KiB。仅当 status 与进程退出码一致时才继续启动；错误只暴露白名单内的 category、manager 和 stage，不包含 package spec 或原始 stdout/stderr。

Package 安装发生在 rclone 和 Environment Manager 启动之前；需要现场安装时，Runner 只把 Manager 安装与包源写入并行，`filestore` 等安装和 heartbeat 成功后才执行。安装失败时，Runner 停止 Work 并终止已创建的 Sandbox。安装成功后，Runner 检查 Work heartbeat；如果并发 stop 已经生效，则执行清理，不再启动 rclone 或 Manager。没有 package 的 Environment 保持原有顺序：创建 Code Session、启动 Manager，然后发布 runtime metadata。

安装命令使用独立的 `environment_runner.package_provision_timeout`，默认 2 分钟。E2B 命令超时与本地 context deadline 使用同一预算：前者约束 Sandbox 进程，后者保证网络或 Wait 调用不会无限阻塞。

Sandbox 镜像或自定义 E2B template 必须提供 `/usr/local/bin/environment-manager`，并实现 `provision-packages` v1 合同。持久化清理协调以及事务化 Session event 交接不在本功能范围内。

## 部署配置的软件源与内网例外

`config.yaml` 的 `environment_packages` 由部署管理员管理，不属于 Environment API 的可写字段。增量覆盖 npm、pip、go、cargo、gem、maven、composer、apt 声明过的源（uv、bun、bundler、Gradle 跟随已有字段，见下文）；未声明的管理器与字段继续使用镜像已有配置。空配置不改变安装行为，也不产生 CONNECT 私网例外。Environment API 的包列表只接收 package spec，拒绝 registry 字段、未知管理器和命令行选项。

```yaml
environment_packages:
  npm:
    # 可选，省略时保留镜像的默认 registry。
    # registry: "https://packages.example.internal/npm/"
    scoped_registries:
      "@example": "https://packages.example.internal/npm-private/"
      "@acme": "https://packages.example.internal/npm-acme/"
  pip:
    index_url: "https://packages.example.internal/pypi/simple/"
  go:
    proxy: "https://packages.example.internal/goproxy/"
  cargo:
    registries:
      example: "https://packages.example.internal/cargo/index/"
  gem:
    sources:
      - "https://packages.example.internal/rubygems/"
  maven:
    # Maven mirrorOf=*，同时作为 Gradle 的首个仓库。
    mirror_url: "https://packages.example.internal/maven-public/"
  composer:
    # 替换 packagist.org。
    repository_url: "https://packages.example.internal/composer/"
  apt:
    # 原样替换 Ubuntu 官方源的 URIs，必须以 / 结尾，须与沙箱架构匹配：
    # amd64 用 .../ubuntu/，arm64 用 .../ubuntu-ports/。
    mirror_url: "https://mirrors.tuna.tsinghua.edu.cn/ubuntu/"
```

所有 URL 仅允许 HTTPS 443，禁止 userinfo、query、fragment、`$`、反斜杠、空白与控制字符，包括路径中的编码形式。npm scope、Cargo registry 名与 hostname 在启动时校验。未知字段或未实现的管理器使启动失败。`apt.mirror_url` 还要求原始字符串以字面 `/` 结尾（`%2F` 结尾被拒绝），避免 apt 拼出 `.../ubuntudists/...`。原 `environment_packages.network.private_endpoints` 已移除，旧配置会明确报错，不提供 CIDR 配置项。

Go `proxy` 只接受单个 URL，拒绝未编码的 `,`、`|` 代理列表分隔符，不支持 `direct`、`off` 或额外源回退；URL 路径中的 `%2C`、`%7C` 保持原样。

| 管理器 | 预构建 | 启动安装 |
| --- | --- | --- |
| npm | `npm install --global [--registry=...] [--@scope:registry=...] -- pkgs`，独立 argv | 复制原 userconfig，追加声明的源；仅配置默认 registry 时设置 `NPM_CONFIG_REGISTRY` |
| pip | `env PIP_INDEX_URL=... pip install pkgs` | 安装进程的 `PIP_INDEX_URL`，保留原 pip.conf 与认证 |
| go | `env GOPROXY=... go install spec` | 安装进程的 `GOPROXY`；不改变 `GOSUMDB` |
| cargo | 临时 TOML，通过 `cargo --config file install pkgs` 叠加命名 registry 条目 | 临时 Cargo 包装命令传入相同 `--config`；保留 `CARGO_HOME`、原配置与 credentials |
| gem | 声明 sources 时使用 `gem install --clear-sources --source URL ... pkgs`，独立 argv | `GEMRC` 追加临时 sources 配置，替换源列表并保留原 .gemrc 的其他配置与认证 |

Cargo 不改变镜像的 `registry.default`，不自动查找私有源或回退。部署希望从命名私有源安装时，需在镜像原配置中选定该默认 registry；这里只补充该名称的 index URL。Cargo 原配置由其原生 `--config` 合并机制保留，包括同名 registry 的其他字段与认证。

临时目录由 `mktemp -d` 创建，npmrc、Cargo TOML、Cargo 包装命令与 gemrc 在同一安装进程中使用，通过 EXIT 和信号 trap 清理；成功、失败与信号退出均保留 Manager 的 stdin、stdout、stderr 和退出码合同。原 npm 配置依次读取非空的 `NPM_CONFIG_USERCONFIG`、`npm_config_userconfig`，仅在 `HOME` 非空时回退到 `$HOME/.npmrc`；均未指定时直接使用临时配置。安装命令中的 ENV 与临时配置仅作用于对应进程，不写 Dockerfile ENV，也不留下包装命令。

Maven、Gradle 与 Composer 没有 Environment API 的安装列表，只参与下面的运行期写入，不进入安装 prelude，也不加入 Environment API 的 `packages`。

同一份软件源还会写入 Sandbox 内各管理器的生效配置，使 Agent 在会话中自行执行的 `npm install`、`pip install`、`mvn`、`gradle`、`composer install` 等也走部署配置的源（例如私有制品仓库的代理源）。运行期写入以 Sandbox 模板默认用户（镜像为 root）在 login shell 中执行，`HOME` 为 `/root`，因此路径优先取镜像导出的 `MAVEN_ARGS`、`GRADLE_USER_HOME`、`COMPOSER_HOME`、`BUNDLE_USER_CONFIG`，`$HOME` 只作兜底：

| 管理器 | 配置字段 | 写入位置 | 方式 |
| --- | --- | --- | --- |
| npm | `npm.*` | 生效的 userconfig（`NPM_CONFIG_USERCONFIG`，否则 `npm config get userconfig`） | 追加带标记的块，后写的 `registry` 与 `@scope:registry` 覆盖镜像默认值 |
| yarn 1 / pnpm | `npm.*` | 不单独写入 | 读取同一 npm userconfig（含 scope），随 npm 生效；yarn 1 的 `yarn config get registry` 仍显示自身默认值，实际请求使用 npmrc 的 `registry` |
| bun | `npm.registry` | `/etc/profile.d/zz-oma-package-sources.sh` 与 `/etc/environment` | 导出 `BUN_CONFIG_REGISTRY`，覆盖镜像 profile 中的值；scope 不写入 |
| pip | `pip.index_url` | `PIP_CONFIG_FILE`，否则 `/etc/pip.conf` | 用 `configparser` 设置 `[global] index-url`，保留其他配置 |
| uv | `pip.index_url` | 同 bun | 导出 `UV_DEFAULT_INDEX` |
| go | `go.proxy` | 同 bun | 导出 `GOPROXY` |
| cargo | `cargo.registries` | `${CARGO_HOME:-$HOME/.cargo}/config.toml` | 追加带标记的 `[registries.<name>]` 块 |
| gem | `gem.sources` | `GEMRC` 的最后一项，否则 `~/.gemrc` | 替换 `:sources:` |
| bundler | `gem.sources[0]` | `${BUNDLE_USER_CONFIG:-$HOME/.bundle/config}` | 用 Ruby YAML 设置 `BUNDLE_MIRROR__HTTPS://RUBYGEMS__ORG/`，保留其他键 |
| Maven | `maven.mirror_url` | `MAVEN_ARGS` 中 `-s`/`--settings` 指定的文件，否则 `$HOME/.m2/settings.xml` | 用 python3 `xml.etree` 删除 `mirrorOf` 恰为 `*` 的 mirror 与 OMA 自己的 `oma-package-sources`，把 OMA mirror 插到 `<mirrors>` 第一位；保留命名空间前缀、注释、`<servers>` 等其他配置 |
| Gradle | `maven.mirror_url` | `${GRADLE_USER_HOME:-$HOME/.gradle}/init.d/oma-package-sources.gradle` | 整文件覆盖；在 `pluginManagement`、`dependencyResolutionManagement`、各项目 `buildscript` 与 `repositories` 中用 `addFirst` 把该仓库排在镜像 `init.gradle` 的 aliyun 仓库与项目自身仓库之前 |
| Composer | `composer.repository_url` | `${COMPOSER_HOME:-$HOME/.config/composer}/config.json` | 用 python3 `json` 设置 `repositories["packagist.org"]`，保留其他字段；`repositories` 为数组时提示并跳过 |
| APT | `apt.mirror_url` | `/etc/apt/sources.list`、`/etc/apt/sources.list.d/*.list` 与 `*.sources` 中的 Ubuntu 官方源 | 独立命令，用 awk 原样替换 URIs 并写入 `# oma-apt-mirror` 所有权标记，见下文“APT 源” |

Gradle 与 Maven 共用同一个 Maven 仓库 URL，不单设配置项。环境变量类覆盖（`GOPROXY`、`UV_DEFAULT_INDEX`、`BUN_CONFIG_REGISTRY`）写入同一个标记块：`zz-` 前缀的 profile 排在镜像 `oma-sandbox.sh` 之后；`/etc/environment` 的块追加在镜像原有行之后。root 运行时新建的文件与各级目录（如 `.gradle/init.d`、`.gemrc`）统一改为最近已存在祖先目录的属主，已有文件原地改写以保留属主。

写入脚本以标记块或整文件覆盖实现幂等，重复执行只替换 OMA 写入的部分。预构建在软件包安装之后、`init_script` 之前执行该脚本，因此初始化脚本同样使用这些源；配置了软件源时，`init_script` 层在脚本前加一行 `[ ! -f /etc/profile.d/zz-oma-package-sources.sh ] || . /etc/profile.d/zz-oma-package-sources.sh`，使非 login 的 `bash -eo pipefail -c` 也读到 `GOPROXY`、`UV_DEFAULT_INDEX`、`BUN_CONFIG_REGISTRY` 的覆盖值，其余执行方式不变。每次创建 Sandbox 时，Runner 都按当前部署配置在安装软件包前执行一次，包括使用已完成预构建模板的 Sandbox；失败只记录告警，不阻止 Session 启动，此时沿用镜像或模板中的旧值。写入脚本按 `set -eu` 执行，中途失败时前面的管理器可能已经写入，后面的没有写入。运行期以平台配置为准：模板内构建时写入的源只服务于构建与 `init_script`，修改 `environment_packages` 后新建的 Sandbox 立即使用新源，无需重新预构建；平台源只覆盖 OMA 写入的这些文件中的同名项，会话里设置的环境变量（如 `NPM_CONFIG_REGISTRY`、`PIP_INDEX_URL`）、项目级 `.npmrc` 以及指向其他文件的 `GEMRC` 仍优先于平台源。对仍在配置中的管理器，运行期配置文件与按当前配置计算的 `RegistryHosts()` 出站授权保持一致。该写入不会清除旧值：从 `environment_packages` 删除某个管理器的源或清空全部源后，新建的 Sandbox 仍保留模板或镜像中以前写入的值，此时运行期配置可能与 `RegistryHosts()` 不一致。已成功的模板不提供强制重建，需修改该环境的软件包触发新构建，或新建环境；基础镜像自带的源不会因重新构建而清除。恢复已暂停的 Sandbox 时也不会重新写入，沿用暂停前的值。缺少 `python3`（pip、Maven、Composer）或 `ruby`（gem、bundler）时跳过对应管理器并输出提示。部署 YAML 不包含认证；认证由镜像原配置或流水线私密配置提供。整份 `environment_packages` 计入预构建 provider key，源变更会改变标识；已完成模板仍按既有合同复用。

### APT 源

`apt.mirror_url` 原样替换 Sandbox 内 Ubuntu 官方源的 URIs，不按架构推导：Ubuntu 把 amd64/i386 放在 archive（`/ubuntu/`），arm64 等放在 ports（`/ubuntu-ports/`），部署按单一架构运行，由部署方填写与沙箱架构匹配的仓库（UAT/生产 amd64 填 `/ubuntu/`，本地 arm64 填 `/ubuntu-ports/`）。填错时 `apt-get update` 直接报 404，不会被静默跳过。预构建固定 `linux/amd64`，因此启用 Flow 预构建的部署应填 `/ubuntu/`。

改写范围为 `/etc/apt/sources.list`、`/etc/apt/sources.list.d/*.list`（单行格式）与 `/etc/apt/sources.list.d/*.sources`（deb822）。条目或 stanza 视为 Ubuntu 官方源，当且仅当：未声明 `Trusted: yes` / `[trusted=yes]`；Components 非空且全部属于 `main restricted universe multiverse`；并且满足其一：

- Signed-By 恰为 `/usr/share/keyrings/ubuntu-archive-keyring.gpg`；
- 未声明 Signed-By，且每个 URI（去掉 `http(s)://` 与末尾 `/`）精确属于 `archive.ubuntu.com/ubuntu`、`<cc>.archive.ubuntu.com/ubuntu`、`security.ubuntu.com/ubuntu`、`ports.ubuntu.com/ubuntu-ports`、`old-releases.ubuntu.com/ubuntu`，或沙箱镜像默认的 `mirrors.aliyun.com/ubuntu`、`mirrors.tuna.tsinghua.edu.cn/ubuntu-ports`。

其他 Signed-By（未知 keyring、指纹、内联密钥）、PPA、Docker 等第三方源不改。deb822 字段名大小写不敏感，续行拼接后再判定；匹配的 stanza 只把 `URIs`（含续行）替换为单行 `URIs: <mirror_url>`，`Signed-By` 等其他字段、注释与顺序保持不变，因此签名仍由 `ubuntu-archive-keyring` 校验。单行条目只替换 URI 字段，保留 `[options]`、suite 与 components。

首次改写的 stanza 首行、单行条目的上一行写入独立注释 `# oma-apt-mirror` 作为所有权标记。之后带标记的条目直接按当前 `mirror_url` 改写，不再推断身份，因此镜像 A（含非标准路径）可切换为镜像 B，模板内已写 A 的 Sandbox 在运行期配置为 B 时也会切换。标记逐条关联，同一文件中的第三方源不受影响。

脚本只用 POSIX sh、awk、`mktemp`、`cp`、`cmp`、`mv`；`mirror_url` 作为位置参数与环境变量传入 awk，不拼进 shell 或 awk 源码。每个文件先 `cp -p` 到同目录临时文件以保留权限与属主，awk 输出覆写临时文件，文件中没有需要改写的条目，或改写后内容不变时，删除临时文件、不动原文件（重复执行零变更；仅含第三方源的文件即使缺少末尾换行也不会被重写），否则 `mv -f` 原子替换；符号链接跳过并提示。

运行期改写是 `packages` 阶段里独立的一次 `RunCommand`，先于其他管理器的持久化脚本执行；脚本按 `sources.list`、`*.list`、`*.sources` 的顺序逐文件原子替换，遇到首个错误即以非零退出，平台记录 Warn `persist apt mirror failed`（含截断 stderr），不阻止 Session 启动，也不影响随后的其他管理器写入；此时已改写的文件保留新源，其余文件沿用镜像或模板中的源。命令成功但有 stderr（如跳过符号链接）时，平台记录 Warn `persist apt mirror reported warnings`（含截断 stderr）。`packages` 阶段整体完成后才执行 `provision-packages` 与 Manager 启动，所以新建 Session、Brain 模式按需创建与 `resume-cached` replacement Sandbox 中的现场 APT 安装都使用新源。恢复已暂停的 Sandbox 不重写；从配置中删除 `apt` 后，新 Sandbox 保留模板中已写入的值。

与 apt 代理 CA 信任的关系：CA 信任只写 `/etc/apt/apt.conf.d/zz-oma-upstream-proxy-ca` 与 `/etc/apt/oma-upstream-proxy/`，与源文件不重叠。CA 信任在 Manager 启动命令中执行，晚于 `provision-packages`；Sandbox 创建只注入 `ANTHROPIC_ENVIRONMENT_ID`/`ANTHROPIC_WORK_ID`，基线镜像也不设置 `HTTPS_PROXY`，因此默认镜像下 `provision-packages` 的 apt 不经过 MITM 代理，不需要该 CA。若自定义模板预先设置了 HTTPS 代理，启动期 APT 安装会遇到这一时序差，需由模板自行信任代理 CA。

发布顺序：配置加载器严格校验未知字段，旧二进制读到 `environment_packages.apt` 会拒绝启动。须先把所有实例升级到支持该字段的版本，再在共享配置中加入 `apt`。未配置 `apt` 时 `EnvironmentPackageConfig` 的 JSON（`apt,omitzero`）与旧版逐字节一致，纯二进制升级不改变预构建 provider key；加入 `apt` 后 provider key 变化，与其他管理器相同。

仍不支持、需由基础镜像或预构建节点管理的源：

- 非 Ubuntu 官方的 APT 源（PPA、Docker 等第三方仓库）；`apt.mirror_url` 只替换 Ubuntu 官方源，见上文“APT 源”。
- Gradle wrapper 发行包下载（项目 `gradle-wrapper.properties` 的 `distributionUrl`，镜像已预装 Gradle）。
- Maven 已有的非 `*` mirror（如 `external:*`、`*,!repo`）保持不动；OMA mirror 位于第一位，Maven 按声明顺序匹配通配 mirror，`*` 先命中。
- Gradle 项目使用 `RepositoriesMode.FAIL_ON_PROJECT_REPOS` 时，项目级仓库注入会失败；镜像自带 `init.gradle` 已有相同限制。
- Composer `repositories` 为数组形式的全局配置；bun 的 scoped registry；conda、NuGet、CocoaPods、Swift PM、Hex 等其他管理器。

所有管理器的 URL 抽取并规范化 host，经 `RegistryHosts()` 去重后，在 Environment 的 `allow_package_managers: true` 下纳入 Sandbox AllowOut 与 CONNECT host 策略；关闭时仍需显式 `allowed_hosts`。完成 Environment 授权后，只有配置过的精确 host、443 端口、RFC1918 / ULA / CGNAT 地址可获得自动私网例外。loopback、link-local、metadata 地址仍拒绝，包括 CGNAT 与 ULA 内的已知 metadata 地址。DNS 只解析一次，随后拨号已校验 IP。MCP proxy 与其他使用 `PublicAddress` 的服务不继承此例外。

```mermaid
flowchart TD
    Config["管理员 config.yaml"] --> Install["预构建 argv / ENV / 临时配置"]
    Config --> Catalog["八类源配置的 RegistryHosts"]
    Catalog --> Environment["Environment 域名授权"]
    Environment --> DNS["一次 DNS 解析"]
    DNS --> Address{"公网地址或配置 host + 443 + 合规私网 IP"}
    Address -->|允许| Dial["连接已校验 IP，保留 TLS 验证"]
    Address -->|拒绝| Forbidden["403"]
```

YAML 不能创建私有网络路由、DNS 或 VPN。预构建发生在 Aliyun Flow，流水线构建节点需要独立配置网络访问（包括 `apt.mirror_url` 的 host：`RegistryHosts()` 只作用于 Sandbox，不为 Flow 构建节点放行）；`environment_prebuilds.template.network` 影响模板创建，不能配置 Flow 构建容器。启动安装发生在 Sandbox relay 启动之前，也依赖 Sandbox 提供方的网络与 DNS；OMA CONNECT 例外不替代提供方的网络限制。只允许构建期访问内网时，应在构建节点配置访问并使用已完成模板，运行 Environment 保持有限网络且关闭内网域名授权。

该配置不会自动放行 tarball、重定向或依赖引用的其他域名。公开额外目标需配置 Environment `allowed_hosts`；私网目标还必须作为软件源 URL host 出现在源配置中。配置变更需重启服务；已运行的 Sandbox 网络列表需重新创建后更新。

## 软件包预构建

`Prebuild` 为单个环境提前安装软件包并生成可启动模板。开启 `environment_prebuilds` 后，创建环境或修改未归档环境的软件包会在保存环境的同一事务内插入 River 任务；每个环境独立构建。执行链路为 Aliyun Flow 构建镜像 → CubeSandbox 制作模板 → 绑定环境的 `resolved_template`。

Environment 的 `build_job_id` 直接引用 River 的 bigint 主键 `river_job.id`，不新增构建表。任务类型与队列均为 `environment_prebuild`。River args 保存 workspace、environment、服务商配置标识和 Dockerfile；output 保存远端任务引用及检查点。Dockerfile 在入队时固定基础镜像和软件包输入。

配置了 `apt.mirror_url` 时，Dockerfile 在 `FROM`/`USER`/`WORKDIR` 之后、所有安装之前追加一条改写 APT 源的 `RUN`（无论 APT 列表是否为空），因此 Flow 构建中的 `apt-get update`/`install`、持久化步骤与 `init_script` 都使用该镜像；该 `RUN` 文本随配置变化，其后的缓存层随之失效。改写失败只在构建日志输出 `warning: apt mirror was not applied`，按镜像默认源继续构建。APT 列表非空时，索引更新与软件包安装在同一条 `RUN` 中执行。启用镜像构建缓存后，输入不变时可复用该层，APT 包列表变化时同时重新更新索引和安装；列表为空时跳过 APT。包名通过独立的位置参数传给固定脚本，不拼接为 shell 代码。

环境行锁协调修改、重试、取消及检查点，所有远端请求在事务之外执行。查询校验任务类型、workspace 和 environment；检查点及绑定 SQL 校验当前 job ID，防止旧任务覆盖新配置、已删除或已归档的环境。检查点使用包含软删除行的行锁读取环境，`superseded` 判定（环境不存在、已删除、已归档、`build_job_id` 为空或不等于当前 job）与 `ResolvePrebuild` 的 SQL 条件保持一致；归档时仍在执行的构建因此按被取代处理并取消，状态接口返回 `cancelled`，模板交给下文的模板回收。取消请求在检查点写入时合并，避免并发 worker 丢失取消意图。

软件包更新或清空后，旧任务下次执行时取消；已提交的 Flow 构建会先请求远端取消，失败则保留构建引用并每 5 秒重试，接受取消后结束旧 River job。提交过程中发生更新也会先保存返回的构建引用，再执行取消。模板提交返回后，`persistSubmittedCheckpoint` 在 worker 上下文有效时按 5 秒间隔重试检查点写入；若上下文在写入或等待期间被取消（例如滚动发布的 `SIGTERM`），改用脱离取消的 5 秒宽限上下文，以 250ms 间隔重试，使中断的写入或短暂的数据库错误仍能在关闭窗口内把模板引用与账本行落库。远端状态为 `cancelled` 时合并为取消请求，账本行记为 `build_cancelled`。已经结束的构建不重复取消；当前 CubeSandbox 模板构建不支持取消，旧结果不会绑定到环境。

提交远端任务前先持久化提交标记。响应丢失时停止自动提交，避免重复创建；远端成功返回任务引用后，当前 worker 持有该引用并持续重试检查点写入，成功落库后才延后任务继续轮询。worker 在引用落库前退出时保留 `submitting` 标记，结果仍按不确定处理。查询进度失败时继续轮询。其他检查点写入失败时持续延后 River 任务，即使观察时间已经超限，也要等检查点可写后先保存不确定结果，再结束观察。超时、停用或服务商配置变化会停止观察，远端任务可能仍在执行；状态显示为 `unknown` 时提示显式重试可能重复运行远端任务。显式重试创建新 River job 和镜像 tag，使用当前配置，从镜像阶段完整重跑。

提交失败必须区分「服务商已明确拒绝」和「结果不可知」：4xx 响应在服务商执行任何远端工作之前就被拒绝，因此清除 `submitting` 标记、把 HTTP 状态写入 `message`，并以 `status_code` 记录结构化日志，状态显示为 `failed`，操作者据状态码直接定位凭据或端点配置错误，显式重试不会重复运行远端任务。传输丢失、未跟随的重定向、5xx 响应以及缺少构建引用只证明请求结果不可知，此时保留 `submitting` 标记并写入 `OutcomeUncertain` 与稳定文案，详细原因只进入结构化日志，不进入面向操作者的 `message`；检查点写入失败时任务继续延后，不会在结果落库前结束观察。

```mermaid
flowchart TD
    Guard["持久化 submitting=true"] --> Start["调用服务商 Start"]
    Start --> Ok{"返回构建引用"}
    Ok -->|是| Keep["持有引用并重试写入检查点"]
    Ok -->|否| Kind{"失败类型"}
    Kind -->|"4xx 明确拒绝"| Failed["清除 submitting<br/>message 写入 HTTP 状态<br/>日志记录 status_code"]
    Kind -->|"传输丢失 / 3xx / 5xx / 空引用"| Unknown["保留 submitting<br/>写入 OutcomeUncertain<br/>日志记录原因"]
    Failed --> FailedState["状态 failed：可直接显式重试"]
    Unknown --> UnknownState["状态 unknown：重试可能重复运行远端任务"]
```

模板绑定遵循以下规则：

- 构建规格由 `packages`、`init_script`、`resources` 组成，任何一项有实质变化都重新入队预构建；仅修改名称、描述、网络或环境变量时保留当前构建与模板。同一包管理器内只调换顺序不算变化，比较时按排序后的列表判断，保存的配置保持用户原样；增删条目或改动版本写法（如 `pkg==1.0`）仍视为变化。三项全部清空时不构建，解除绑定并恢复配置默认模板。
- 保存配置时，同一包管理器内不允许同一个包名出现多次（重复条目或不同版本都返回 400 `invalid_request_error`，错误文案给出包名），否则调换顺序会改变最终安装的版本。包名按包管理器解析：apt 截至 `=` 或 `/`（保留 `:arch`），pip 截至版本约束、extras、`;`、`@` 或空白并按 PEP 503 规范化（小写，`-_.` 连续段合并为 `-`），npm 截至版本前的 `@`（保留 `@scope/`），gem 截至 `:`，cargo 与 go 截至 `@`；含 `://` 的 URL 形式以整串比较（pip 的 `name @ url` 取 `name`）。校验只在写路径执行，存量配置中已有的重复条目在读取、构建和启动期安装时不报错。
- 不带 `config` 的更新不解析已存配置，也不协调预构建，因此名称、描述等字段仍可在旧配置中的软件包格式无效时更新。带 `config` 的更新必须产生有效的新配置；若旧软件包无法解析，则将其视为变化，允许有效配置修复旧数据并解除旧任务绑定。
- 已成功的模板继续复用，不因构建开关、基础镜像或服务商设置变化而重建。新建环境、修改构建规格及显式重试使用当前配置。
- `resolved_template` 表示新 Sandbox 使用的模板，`resolved_build_job_id` 记录产出该模板的 River job（为空表示不是预构建模板），`resolved_packages` 记录该模板安装的软件包，`build_job_id` 表示当前配置对应的最新构建。`resolved_packages` 只保存规范化后的 `packages` 对象（`type` 与六个包管理器列表齐全，没有软件包时各列表为空，保留用户顺序），为空表示来源未知。入队时把同一格式写入 River args 的 `packages`；构建成功时 `ResolvePrebuild` 在 `build_job_id` 仍等于该 job 的条件下，把模板、job ID 与 args 中的软件包原子写入，不读取环境当前配置。因此只有最新构建能切换模板，被取代的构建即使远端成功也不会写回。
- Runner 按模板来源选择模板，不再因模板未就绪拒绝创建 Sandbox：
  - `current`：`resolved_build_job_id == build_job_id`，使用当前配置的构建产物并跳过启动期安装。
  - `previous`：`resolved_build_job_id` 非空但不等于 `build_job_id`（重建进行中、失败、被取消或被取代），且 `resolved_packages` 与当前配置的 `packages` 相同（与 `sameBuildSpec` 相同的比较规则，忽略同一包管理器内的顺序）。使用上一次成功构建的模板并跳过启动期安装；`init_script` 与 `resources` 沿用旧模板中的内容。
  - `default`：从未成功构建（`template_fallback=not_built`）；或上一次成功模板的软件包与当前配置不同（`packages_changed`）；或 `resolved_packages` 为空（`packages_unknown`，例如部署窗口内由旧版本入队、新版本写回的构建）。使用配置默认模板（`e2b.template`，为空时 `DefaultE2BTemplate`），有 `packages` 时按当前完整清单启动期安装；`init_script` 与 `resources` 不生效。不在旧模板上补装新清单，因为旧模板里已安装的版本可能导致 apt 降级失败（exit 100），被删除的包也会残留。
- 修改构建规格时，预构建已启用且有成功模板，就保留模板、job ID 与 `resolved_packages`，直至新构建成功；入队时只有没有成功模板的环境才清空 `resolved_template`，使运行时跟随当前配置默认模板。预构建关闭或环境已归档时，规格变化解除绑定，回到配置默认模板。
- 迁移 `00166_environment_resolved_build_job.sql` 新增两列，并对已绑定模板的行（`build_job_id` 与 `resolved_template` 都非空）回填 `resolved_build_job_id = build_job_id`，以及按上述规范化格式从 `config->'packages'` 回填 `resolved_packages`（缺失或非数组的列表写成 `[]`）。这些行在迁移时处于当前构建状态，当前配置的软件包就是模板中的软件包。
- 滚动升级兼容集中在 `withLegacyResolution`：部署窗口内旧版本实例绑定构建时只写 `resolved_template`，留下 `build_job_id` 与 `resolved_template` 非空而 `resolved_build_job_id` 为空的行。新代码不会写出这种组合，因此把它视为当前构建，避免这些环境的会话退回默认模板；下一次协调写入时补齐 `resolved_build_job_id = build_job_id` 与 `resolved_packages`。
- 预构建状态接口：`ready` 只由环境行上的模板来源判断（`current`）。环境与 River job 分两次读取，若 job 已有模板而环境读取时尚未绑定，接口返回 `running` 且 `can_start=false`，下次轮询即为 `ready`。状态接口不返回新会话使用哪个模板。
- 没有关联任务的环境继续使用基础模板与启动期安装；保存包含 `config` 的更新时，按当前 E2B 配置刷新基础模板，手动开始预构建后才建立任务关联。
- 可观测性：Runner span 记录 `oma.environment.template_source`（`current`、`previous`、`default`），退回默认模板时另记 `oma.environment.template_fallback`；使用默认模板而配置了 `init_script` 或 `resources` 时记录 Warn 日志 `environment template spec not applied`，属性包含 `environment_id`、`workspace_id`、`work_id`、`session_id`、`template`、`template_source` 与 `template_fallback`。
- River 清理任务记录不影响成功模板，因此 `build_job_id` 不设外键；详情过期后不再返回 job ID、时间或日志。

### 模板规格：初始化脚本、资源与环境变量

Cloud Environment 的 `config` 在 `packages` 之外接受三个字段，构成模板规格（Template Spec）。`init_script` 与 `environment` 沿用 Claude 平台响应中已有的字段名，`resources` 是 OMA 扩展字段。

```json
{
  "type": "cloud",
  "packages": { "type": "packages", "npm": ["@example/demo-cli"] },
  "init_script": "make setup",
  "resources": { "cpu": 4000, "memory": 8192, "disk": 40 },
  "environment": { "MODE": "test" }
}
```

| 字段 | 生效位置 | 是否触发重建 | 当前构建未完成时 |
| --- | --- | --- | --- |
| `packages` | Dockerfile `RUN`，按 apt → cargo → gem → go → npm → pip | 是（同一包管理器内调换顺序除外） | 与上次成功模板相同则沿用；不同或从未成功时用默认模板并启动期安装 |
| `init_script` | 软件包之后追加 `RUN ["bash","-eo","pipefail","-c", script]`，以 root 在 `/home/user` 执行，脚本作为 JSON 数据传入；配置了软件源时先加载存在的 `zz-oma-package-sources.sh` | 是 | 沿用上次成功模板中的旧脚本产物；退回默认模板时不生效 |
| `resources` | CubeSandbox 模板的 `cpu`（毫核）、`memory`（MiB）、`writableLayerSize`（`disk` GiB） | 是 | 沿用上次成功模板的规格；退回默认模板时使用默认规格 |
| `environment` | 创建 Sandbox 时的 `envVars`，与平台注入变量同名时平台值优先 | 否 | 直接生效 |

校验在 HTTP 边界完成，Runner 与预构建解码时重复校验以防数据库被直接改写：

- `init_script` 修剪首尾空白，上限 64 KiB，拒绝 NUL 与带凭据的 URL。脚本会出现在 API 响应、构建日志和镜像层中，不得包含密钥。
- `environment` 最多 64 个变量、合计 64 KiB，变量名必须符合 `[A-Za-z_][A-Za-z0-9_]*`，不限制前缀；与平台注入变量同名时以平台值为准。
- `resources` 只接受 `cpu`、`memory`、`disk` 三个正整数，未知字段报错；每个维度不得超过 `environment_prebuilds.template.max_resources` 对应上限，上限为 `0` 表示该维度不可自定义。
- `init_script` 或 `resources` 非空时要求 `environment_prebuilds.enabled`，否则创建或更新返回 400。
- 更新时出现的字段整体替换；`null`、空字符串或空对象表示清除。未出现的字段保持原值。

重建判断比较软件包、`init_script` 与 `resources`；`environment` 不参与。只修改 `resources` 时，River args 不带 Dockerfile，`base_image` 记录基础镜像，任务直接进入模板阶段，跳过镜像构建。模板资源在入队时快照到 args 的 `template`，提交模板时不再读取当前全局配置；入队前的历史任务没有快照时回退到当前配置。

```mermaid
flowchart LR
    Spec["config: packages / init_script / resources"] --> Same{"与当前规格相同?"}
    Same -->|是| Keep["保留 build_job_id 与模板"]
    Same -->|否| NeedImage{"packages 或 init_script 非空?"}
    NeedImage -->|是| Image["镜像阶段：Dockerfile → 镜像"]
    NeedImage -->|否| Template["模板阶段：基础镜像 + 资源"]
    Image --> Template
    Template --> Bind["绑定 resolved_template、resolved_build_job_id 与 resolved_packages"]
```

```mermaid
stateDiagram-v2
    [*] --> Default: 新建或从未构建成功
    Default --> Current: 构建成功
    Current --> Previous: 修改构建规格
    Previous --> Current: 最新构建成功
    Previous --> Previous: 构建失败、取消、被取代或再次修改（packages 不变）
    Previous --> Default: packages 与旧模板不同（Runner 选择时）
    Default --> Default: 构建失败或再次修改
    Current --> Default: 清空构建规格或关闭预构建后修改
    Previous --> Default: 清空构建规格或关闭预构建后修改
```

### 预构建模板回收（Template GC）

每个 CubeSandbox 模板会在每台计算节点上缓存 4–8 GiB 的 rootfs。OMA 通过 `environment_prebuild_templates` 账本记录自己创建的每个预构建模板，并在模板不再被引用后经 E2B 兼容接口 `DELETE {e2b.api_url}/templates/{templateID}?sync=true` 回收。OMA 从不列举集群模板，也不直接操作 CubeMaster 或节点文件；无法从本地账本恢复的残留由运维脚本 `cubesandbox-ops/scripts/template-cleanup.py` 负责。

账本由迁移 `00187_environment_prebuild_templates.sql` 创建：`id` 只作内部主键，`uuid` 是稳定标识，租户与环境通过 `organization_uuid`、`workspace_uuid`、`environment_uuid` 引用，`build_job_id` 对应 River job，`template_id` 唯一。`api_url` 保存创建时规范化后的 `e2b.api_url`（`config.NormalizeEndpointURL`：小写 scheme/host、去掉默认端口时保留 IPv6 字面量的方括号、去掉末尾 `/`；模板构建请求与删除请求使用同一个规范化地址），迁移回填的历史行与滚动窗口内采纳的行为空字符串。`unreferenced_at` 记录模板失去引用的事实时间，保留期在扫描与认领时按当前配置计算；`next_attempt_at` 依状态分别表示重试退避、归档解绑围栏或 `deleting` 租约。迁移不创建外键，并对已有 `resolved_build_job_id` 非空的环境按模板去重回填（活动环境优先，归档或删除环境的模板直接进入 `pending_delete`）。

```mermaid
stateDiagram-v2
    [*] --> building: POST /templates 返回 templateID（检查点同事务登记）
    [*] --> active: 迁移回填或扫描采纳（活动环境）
    [*] --> pending_delete: 回填/采纳（归档或删除环境）或提交时已被取代
    building --> active: ResolvePrebuild 绑定（同事务释放旧模板）
    building --> pending_delete: 构建失败/取消/不确定/被取代/环境归档或删除/孤儿扫描
    active --> pending_delete: 重建取代/规格解除/归档/删除/活动孤儿扫描
    pending_delete --> active: 认领时发现活动环境仍引用
    pending_delete --> pending_delete: 归档解绑围栏或存活 Sandbox 延期（+5m）
    pending_delete --> deleting: 认领（attempt_count+1，租约 5m）
    pending_delete --> failed: 受保护或非 tpl- 模板
    deleting --> deleted: 2xx（deleted）或 404（absent）
    deleting --> pending_delete: 409/408/429/5xx/超时/401/403/3xx（退避）
    deleting --> failed: 400/405/501
    deleted --> [*]
    failed --> [*]
```

写入路径与账本转移在同一事务内完成，全局锁序为 `environments` → `river_job` → `environment_prebuild_templates`：

| 路径 | 事务位置 | 账本动作 |
| --- | --- | --- |
| 重建取代（路径 1） | `persistCheckpoint` 绑定时 | 新模板 `active`；本环境其他 `active`/`building` 行转 `superseded`；旧 `resolved_template`（`resolved_build_job_id` 非空且不同于新模板）缺行时补登 `api_url=''` 的 `pending_delete` |
| 规格清空或关闭预构建后修改（路径 2） | `updateEnvironment`（`UpdateEnvironmentTx` 之后） | 旧任务的 `building` 行转 `build_superseded`；旧 `resolved_template` 不再保留时转 `spec_unbound`，缺行同样补登 |
| 归档（路径 3） | `ArchiveEnvironment` 事务 | 本环境 `active`/`building` 行转 `environment_archived`；环境行本身不在此时修改 |
| 删除（路径 4） | `DeleteEnvironment` 事务 | 本环境 `active`/`building` 行转 `environment_deleted` |
| 模板阶段被取代或取消（路径 5） | 检查点、`updateEnvironment`、`StartOrRetryPrebuild` | 提交返回后即登记 `building`；被取代、取消时转 `pending_delete`；远端仍在构建时 DELETE 返回 409，按退避重试 |
| 失败或不确定（路径 6） | 检查点 | `GetStatus` 失败（`build_failed`）、观察停止（`build_uncertain`）、取消（`build_cancelled`） |

`MarkPendingDeleteForEnvironment` 的范围固定：给出 `buildJobID` 时只转移该 job 的 `building` 行；否则转移本环境除保留模板外的 `active`/`building` 行。所有 `ON CONFLICT (template_id)` 只在已有行处于 `building`/`active` 时更新，不覆盖 `deleting` 的租约与 `attempt_count`、不重置已有的 `unreferenced_at`、不复活 `deleted`/`failed`，并保留非空的 `api_url`。检查点在环境不存在时只记录 Error 并跳过账本写入，避免把数据问题变成无限延后的检查点。

River 周期任务 `environment_template_gc_sweep`（队列 `environment_template_gc`，`*/5 * * * *`，持久化调度）在 `enabled: true` 时执行：

1. 收敛扫描（`dry_run: false` 时写入，`dry_run: true` 只计数）：重新执行回填语句采纳旧版本实例或人工 SQL 写入的未登记模板；把不再被任何活动未归档环境引用的 `active` 行转为 `unbound_orphaned`；把所属环境已不再指向该 job 的 `building` 行转为 `build_orphaned`；超过 `max(environment_prebuilds.timeout, 1h)+15m` 的 `building` 行经 River API 确认 job 已结束且未绑定时同样转为孤儿。多行转移使用 `ORDER BY uuid LIMIT n FOR UPDATE SKIP LOCKED`。
2. 按 `COALESCE(next_attempt_at, unreferenced_at)` 取最多 `batch_size` 条到期行（`api_url` 属于当前端点、`adopted_api_urls`，以及在 `adopt_legacy_templates` 时的空字符串），一次 `InsertMany` 入队 `environment_template_delete`。
3. 可回收端点集合内存在失去引用超过 7 天的 `pending_delete` 行时记录 Warn `environment template gc aged backlog`（`aged_count`、`oldest_unreferenced_at`）。统计只覆盖本实例会删除的行：未开启 `adopt_legacy_templates` 时的回填行（`api_url=''`）与未加入 `adopted_api_urls` 的旧端点行不计入，避免按设计跳过的行每 5 分钟触发误报。可回收端点集合由规范化后的非空 `e2b.api_url`、规范化去重后的 `adopted_api_urls` 以及显式开启时的空字符串组成；集合为空（例如 `e2b.api_url` 为空）时扫描、统计与删除都不执行 SQL，删除任务直接跳过。

`dry_run: true` 按 UUID 分页扫描全部到期行，不修改数据库、不入队，仅在有候选时输出一条 Info `environment template gc candidates`（`candidate_count`、`legacy_candidate_count`、`untracked_env_count`、`orphaned_active_count`、`orphaned_building_count`、`skipped_legacy_count`、`skipped_other_endpoint_count`、`workspace_count`、`sample_template_ids`、`retention_period`）。`enabled: false` 时扫描与删除任务都直接返回。

删除任务的 `BeginTemplateReclamation` 在一个事务内完成认领：先无锁读取账本行，再在账本行所属 workspace 内按 `uuid` 顺序锁定所有者环境以及所有 `resolved_template` 等于该模板的环境，最后锁定账本行，并在锁下复核：

- 到期且可回收：`pending_delete` 需 `unreferenced_at <= now - retention_period` 且退避已过，`deleting` 需租约已过期；`api_url` 必须属于可回收端点集合。未到期（包括重复任务遇到未过期租约）直接跳过。
- 受保护模板转 `failed`：只接受 `tpl-` 前缀且仅含字母、数字和 `-` 的 ID，并排除 `managed-agent-sandbox` 与 `e2b.template`。
- 任何活动未归档环境仍引用时恢复 `active`。跨 workspace 的引用只做无范围的只读检查，命中时恢复 `active` 并记录 Error，不修改其他租户的环境。
- 本 workspace 的归档（未删除）环境仍引用时，同事务清空其 `resolved_template`、`resolved_build_job_id`、`resolved_packages` 与 `build_job_id`（不修改 `updated_at`），并把 `next_attempt_at` 设为 5 分钟后。之后归档环境的 `GET /prebuild` 返回 `idle`、`can_start=false`，再唤醒的会话回到默认模板与启动期安装。5 分钟围栏覆盖 Runner 读取环境到写入 `creating` Sandbox 行之间的窗口。
- 本地存活 Sandbox 防护：存在 `creating` 且 10 分钟内创建的 `environment_sandboxes` 行，或 `creating`/`running`/`stopping` 且关联未停止 `environment_work` 的行时延期 5 分钟。CubeSandbox v0.8.0 的 `isTemplateInUse` 会忽略 cubelet 列表失败、只检查健康节点、无健康节点时返回未使用，因此上游 409 只作为第二道防线。
- 通过全部检查后转 `deleting`（`attempt_count+1`，租约 5 分钟，并记录执行删除的 `api_url`），提交后才在事务外发送 DELETE（客户端超时 90s，不跟随重定向）。

结果按 `state = 'deleting' AND attempt_count = N` 条件写回，租约过期后被新 worker 接管的旧 worker 不会覆盖新结果：

| 响应 | 结果 | 账本 | 日志 |
| --- | --- | --- | --- |
| 2xx | `deleted` | `deleted`，`deleted_at` | Info `environment template reclaimed` |
| 404 | `absent` | `deleted`，`last_http_status=404` | Warn `environment template absent on provider`（经 SCP 时可能是归属不匹配，需排查） |
| 409 | `deferred_conflict` | `pending_delete`，`min(base·2^(n-1), max)` 退避，不丢弃 | Info；失去引用超过 7 天为 Warn |
| 408/429/5xx/传输失败/超时 | `deferred_transient` | 同上 | Warn；第 5 次起为 Error |
| 401/403/3xx | `deferred_auth` | `pending_delete`，固定 `retry_max_backoff` | Error |
| 400/405/501 | `failed` | `failed`，停止重试 | Error |

日志只包含固定的错误文案和 `organization_id`、`workspace_id`、`environment_id`、`template_id`、`template_row_id`、`attempt_count`、`http_status` 等属性，不记录响应体或凭据。

配置位于 `environment_prebuilds.template_gc`（见配置参考），独立于 `environment_prebuilds.enabled` 校验，便于关闭新构建后继续回收：`retention_period` 至少 `10m`，`retry_base_backoff` 为正，`retry_max_backoff` 不小于前者，`batch_size` 在 1–500，`adopted_api_urls` 必须是 HTTPS 且无凭据、query 与 fragment；启用时要求 `e2b.api_key` 与 HTTPS `e2b.api_url`。这些字段不进入 `prebuildProviderKey`，调整回收配置不会让进行中的构建失效。

上线顺序：

1. 确认 FAT/UAT/PRO `oma-config` 中 `e2b.api_url` 指向的端点（只读取该行）。若 e2b-router 同时登记 OMA 模板而 OMA 直连 CubeAPI，删除会在 e2b-router 留下 `ready` 脏记录，应先切到 e2b-router 或保持关闭；经 e2b-router 时需核实租户 `DELETE /templates/:id` 的 409、账本与配额语义，以及历史模板是否已归属 OMA 租户。
2. 执行迁移并滚动升级全部实例，不加 `template_gc`：新实例开始登记模板，不发送 DELETE。滚动窗口内旧实例绑定、归档或删除造成的偏差在开启回收后由收敛扫描修复；旧实例创建后又在窗口内放弃的模板不会进入账本，由运维脚本兜底。
3. 全部实例升级后开启 `enabled: true, dry_run: true`，观察候选日志，确认样本不含 `e2b.template` 与活动环境模板；确认本库属于当前端点后再设置 `adopt_legacy_templates: true`。
4. 设置 `dry_run: false` 并先用较小的 `batch_size`，观察 reclaimed、absent 与 deferred 日志和节点磁盘；`sandbox_lifecycle` 处于生效状态时空闲 Sandbox 会及时停止，不再触发本地防护。
5. 切换 `e2b.api_url` 时，先在原端点清空待回收模板；只有确认新端点已把旧模板归属到 OMA 租户后，才把旧地址加入 `adopted_api_urls`。
6. 紧急停止：设置 `enabled: false` 或 `dry_run: true` 并重启，`pending_delete` 与 `deleting` 行原样保留。

验证：`internal/config` 覆盖默认值、校验与 URL 规范化；`internal/db` 的 Mapper 单测覆盖全部语句与动态分支，`//go:build integration` 的 PostgreSQL 测试覆盖迁移 Up/Down 与回填去重、冲突保护、归档解绑与 `updated_at`、跨 workspace 引用、存活 Sandbox 防护、租约与尝试围栏、收敛扫描、索引可用性与并发锁序；`internal/environments` 单测覆盖 TLS 假服务上的 DELETE 合同、状态分类、退避、`tpl-` 白名单、日志字段与检查点转移；`tests/environment_template_gc_test.go` 通过真实 API、PostgreSQL、River 与 HTTPS 假 CubeSandbox 覆盖六条泄漏路径、各类响应、本地防护、dry-run、关闭、端点隔离与采纳、崩溃恢复和滚动窗口收敛。

### 配置与服务商合同

完整配置见 [`docs/configuration-reference.yaml`](../../configuration-reference.yaml) 的 `environment_prebuilds` 部分。`image.base_image` 支持 tag 或 digest，但必须显式写出 registry 主机名；构建产物固定写入同一镜像仓库，去掉基础镜像的 tag 和 digest，使用环境 UUID 与 River job ID 组成的新 tag。`image.flow` 保存流水线地址与 token。启用 `init_script` 时，`image.base_image` 必须包含 Bash，因为预构建直接使用 `bash -eo pipefail -c` 执行脚本。

`image.base_image` 的 registry 主机名判定与 Docker 的 `splitDockerDomain` 一致：首个路径段包含 `.` 或 `:`、等于 `localhost`（忽略大小写），或不是全小写时才是 registry 主机名。省略主机名的引用（如 `team/base:stable`）以及带协议的引用（如 `https://registry.example.com/team/base`）在配置校验阶段即被拒绝，因为 Docker 会把前者的首段当作默认 registry（docker.io）上的命名空间、直接拒绝后者，两者都会让预构建推送到运维从未配置的仓库，并在流水线的远端日志或 CubeSandbox 的拉取阶段以无法定位的形式失败。

Flow 运行请求的 `params` 为 JSON 字符串，其中 `envs` 仅包含 `DOCKERFILE_TEXT`、`IMAGE_REPO` 和 `IMAGE_TAG`。Dockerfile 内容使用 `base64:` 前缀加 Base64 编码传递。

配置按默认值、YAML 覆盖、输入整理、校验的顺序加载。默认值统一由 `defaultConfig()` 提供：`timeout` 为 `1h`，`template.disk_size` 为 `20G`；启用预构建时，超时必须为正数、磁盘大小不能为空、`image.base_image` 必须带显式 registry 主机名与仓库路径，显式无效值不回退为默认值。

CPU 单位为毫核，内存单位为 MiB；CPU/内存为 `0` 时由集群选择默认规格。`template.max_resources` 限制环境级 `resources`，默认全部为 `0`，即不开放自定义。网络 DNS 填写 IP，出站列表填写 CIDR；配置层只整理首尾空白，具体格式交由模板 API 处理，空列表不发送。`allow_internet` 和 `inject_egress_ca` 默认 `true`，显式 `false` 原样发送。

模板请求遵循 [CubeSandbox v0.7.0 API](https://github.com/TencentCloud/CubeSandbox/blob/v0.7.0/CubeAPI/src/models/mod.rs)，网络字段为 `dns`、`allowOut`、`denyOut`、`allowInternetAccess`、`with_cube_ca`。`exposedPorts` 与 `probePort` 分别来自 `environment_prebuilds.template.exposed_ports`（默认 `[3001, 49983]`）与 `template.probe_port`（默认 `49983`），代码不内置端口；`probePath` 为 `/health`。默认值覆盖 Sandbox MCP（`environment_runner.sandbox_mcp_port` 默认 `3001`）与 envd 健康检查端口；调整 MCP 端口时需同步修改 `exposed_ports`，否则 Runner 无法通过模板访问 Sandbox MCP。端口须在 1-65535 内，加载时去重并升序，`probe_port` 必须出现在 `exposed_ports` 中，否则启动校验失败。端口在提交模板时确定，此前已完成的模板不会补充端口，需要显式重试预构建才会生效。端点、流水线、输出仓库、模板资源、端口及网络设置计入服务商配置标识；凭据、运行时域名及已快照的基础镜像不参与标识。

私有仓库拉取凭据位于 `template.registry_auth.username` / `password`，必须同时设置或同时留空，仅通过 HTTPS 模板请求发给 CubeSandbox，不进入 River job、配置标识或日志。Flow 推送凭据由流水线私密变量管理。镜像引用使用 `registry/repository:tag`，不带协议。

### API 与控制台

已保存环境的详情页在配置表单下方展示工作队列，通过 `GET /v1/environments/{id}/work` 加载工作项 ID、状态、创建时间和更新时间，并提供加载提示、空状态及错误提示；归档环境仍可查看。新建环境页面仅显示配置表单。

API 沿用 `/v1/environments` 的鉴权，返回 `build` 对象。`beta` 查询参数和 `anthropic-beta` 请求头均可省略。`job_id` 全程使用十进制字符串，避免 JavaScript 大整数精度丢失。
开始或取消操作在读取环境后仍会于事务中重新加锁；如果环境在两次读取之间被删除，返回环境不存在的 404。

| 路由（相对于 `/v1/environments`） | 行为 |
| --- | --- |
| `GET /{id}/prebuild` | 当前状态、时间、`can_start`、`can_cancel` 和日志能力；有软件包但未关联任务时为 `idle`。 |
| `POST /{id}/prebuild` | 无请求体；活动任务和成功结果直接复用，失败、取消或无成功模板且详情过期时创建新任务，不提供强制重建。 |
| `GET /{id}/prebuild/logs?stage=image\|template&job_id=...&cursor=...` | 读取当前任务指定阶段的日志；过期、不匹配或尚未提交远端阶段的任务返回冲突。 |
| `POST /{id}/prebuild/cancel` | 请求体为字符串 `job_id`，仅取消当前任务；服务商不支持时明确返回不支持。 |

控制台在软件包之后依次提供「初始化脚本」「资源规格」「环境变量」三个区块，客户端校验与服务端规则一致；预安装状态在软件包、初始化脚本或资源任一非空时显示，三者任一未保存时显示「待保存」，环境变量变化不影响构建状态。控制台在软件包标题旁显示预安装状态，详情弹窗呈现两个阶段、状态、发起时间、耗时及可用操作。耗时包含排队与观察时间。操作遵从后端能力，归档环境不显示操作；软件包有未保存修改时显示「待保存」。软件包输入框每次添加一个包，通过「添加」按钮或 Enter 生成独立条目；空白输入或同时输入多个包时禁用按钮，输入法组词确认不提交；创建或保存环境时统一提交草稿。包名、输入框和日志禁用字体连字，确保版本符号逐字符显示。

状态缓存按组织、workspace、环境及已保存的软件包隔离，仅活动任务轮询。日志缓存另按 job ID 和阶段隔离，拼接分页后去除 ANSI 颜色控制码，以纯文本呈现且不入库。前端连续读取分页，追上输出后每 3 秒查询新增日志，直到服务商确认完整；构建结束不提前停读，暂时性下载失败保留已读内容并从失败游标重试。Flow 日志缩短导致游标失效时返回 409，控制台提示从头加载并重置该任务阶段的分页缓存；416 缺少长度或与游标不一致时，通过无 Range 下载确认是否发生截断，当前位置恰好位于末尾时继续正常轮询。自动跟随末尾，用户上滚时保留位置。Flow 已完成步骤读完后继续下一步。不支持日志的阶段显示失败原因或「此阶段不提供日志」。

### 验证

```bash
go test ./internal/config ./internal/environments ./internal/db -run 'Test(BuildHTTP|LoadEnvironmentPrebuild|Prebuild|EnvironmentMapper|BuildPackage|NormalizePackages|ValidatePackage|ProvisionPackages|PersistPackageSources)' -count=1
go test ./internal/runtime/e2bruntime -count=1
go test ./internal/environments -run TestRegistryProvisioningInstallsFromLocalRegistry -count=1 -v
```

示例统一使用 `@example/demo-cli` 和占位 registry。真实 npm 安装测试在进程内启动 HTTPS registry，通过只允许测试域名的本地 CONNECT 代理下载自生成软件包，保留 TLS 校验并检查原 userconfig 的认证配置。它覆盖未配置源时的 404、默认 registry 与 scoped registry 的成功安装，不访问外部 registry、私有 DNS 或部署网络。未安装 `npm` 或 `node` 时，该项测试显式跳过；其余配置与协议单测不需要这些工具。

CubeSandbox HTTP 测试验证模板请求与状态映射，`BuildHTTP` 测试验证服务商状态码被区分为明确拒绝或结果不可知。真实部署还需验证镜像推送、拉取、模板转换及 Session 回连；镜像与模板构建本身无需 Sandbox 回连 OMA，启动 Session 后的注册、心跳、消息与模型代理需要此连通性。

环境变量通过 E2B 创建参数 `envVars` 传入，提供方必须让后续命令进程继承这些变量。Brain 模式还将同一份解析后的变量传给 Environment Manager 的 `startup_context.environment_variables`，确保 Bash 工具能读取环境配置。发生重名时，管理器保留变量优先，其次是 Vault 占位符、平台注入变量和用户配置。验收应在实际 Sandbox command API 和 MCP Bash 中读取非敏感测试变量，并核对平台同名值优先；配置读回、容器配置或直接 `docker exec` 不能替代这条运行链路。本地兼容网关和测试镜像也必须满足该合同；不满足时记录为该运行组合的能力缺口，不据此保证真实云部署已经通过。`init_script` 与 `resources` 的成功路径需要真实镜像构建及模板服务，未配置时的 API 拒绝只验证失败语义。

### 环境列表筛选与归档详情

`GET /v1/environments` 支持可选 `search`（名称不区分大小写的字面子串或精确 external ID）与 `status=all|active|archived`。搜索输入在 HTTP 边界修剪一次；查询通过绑定参数保持 workspace 范围和原有游标排序，不把 `%` / `_` 解释为通配符。未传状态时保留原有 `include_archived` 语义；`active` 排除归档，`archived` 只返回归档，`all` 仍由 `include_archived` 决定是否包含归档。

控制台按搜索、状态和游标分别缓存，每次只请求一页（最多 50 项），不再下载全量列表进行本地筛选。切换或清空搜索、状态时同时清空选择并重置到第一页；筛选结果也支持前后翻页。归档详情显示 Archived 徽标与只读说明，配置和工作队列仍可查阅。

验收覆盖筛选 SQL 与参数绑定、真实 PostgreSQL/API 的搜索及归档分页、前端筛选往返的分页重置，以及归档详情提示。

迁移使用 `00068_environment_prebuilds.sql`，避免与 main 的会话输入迁移 00064 冲突。新增 `build_job_id` 时使用 `IF NOT EXISTS`，兼容在 PR 合并前已通过旧编号安装该列的开发数据库。
