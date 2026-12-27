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

Environment 的 `build_job_id` 直接引用 River 的 bigint 主键 `river_job.id`，不新增构建表。任务类型与队列均为 `environment_prebuild`。River args 保存 workspace、environment、服务商配置标识和 Dockerfile；output 保存远端任务引用及检查点。Dockerfile 在入队时固定基础镜像和软件包输入。普通的创建、配置修改与重试不写 nonce，未变化的前置层（如 `mise install`、APT、大型 pip 层）可以复用构建缓存。只有显式「重新构建」在 `FROM` 之后写入每个任务唯一的 `ARG OMA_PREBUILD_NONCE=<随机值>`：BuildKit 把 ARG 作为后续 `RUN` 的环境，值不同即令其后的所有层失效，`@latest`、`mise install java@temurin-17` 这类浮动版本因此重新解析。

配置了 `apt.mirror_url` 时，Dockerfile 在 `FROM`/`USER`/`WORKDIR` 之后、所有安装之前追加一条改写 APT 源的 `RUN`（无论 APT 列表是否为空），因此 Flow 构建中的 `apt-get update`/`install`、持久化步骤与 `init_script` 都使用该镜像；该 `RUN` 文本随配置变化，其后的缓存层随之失效。改写失败只在构建日志输出 `warning: apt mirror was not applied`，按镜像默认源继续构建。APT 列表非空时，索引更新与软件包安装在同一条 `RUN` 中执行。启用镜像构建缓存后，输入不变时可复用该层，APT 包列表变化时同时重新更新索引和安装；列表为空时跳过 APT。包名通过独立的位置参数传给固定脚本，不拼接为 shell 代码。

环境行锁协调修改、重试、取消及检查点，所有远端请求在事务之外执行。查询校验任务类型、workspace 和 environment；检查点及绑定 SQL 校验当前 job ID，防止旧任务覆盖新配置或已删除的环境。取消请求在检查点写入时合并，避免并发 worker 丢失取消意图。

软件包更新或清空后，旧任务下次执行时取消；已提交的 Flow 构建会先请求远端取消，失败则保留构建引用并每 5 秒重试，接受取消后结束旧 River job。提交过程中发生更新也会先保存返回的构建引用，再执行取消。已经结束的构建不重复取消；当前 CubeSandbox 模板构建不支持取消，旧结果不会绑定到环境。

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

- 构建规格由 `packages`、`init_script`、`resources`、`runtimes` 组成，任何一项有实质变化都重新入队预构建；仅修改名称、描述、网络或环境变量时保留当前构建与模板。同一包管理器内只调换顺序不算变化，比较时按排序后的列表判断，保存的配置保持用户原样；增删条目或改动版本写法（如 `pkg==1.0`）仍视为变化。四项全部清空时不构建，解除绑定并恢复配置默认模板。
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
- 预构建状态接口：`ready` 只由环境行上的模板来源判断（`current`），同时返回 `active_template_source`（`current`、`previous`、`default`），以便控制台在重建进行中或失败时提示当前是否仍在使用上一次成功构建的模板。环境与 River job 分两次读取，若 job 已有模板而环境读取时尚未绑定，接口返回 `running` 且 `can_start=false`，下次轮询即为 `ready`。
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
| `runtimes` | 软件包之前用 mise 安装所选语言版本，并写出 `zz-oma-runtimes.sh` 与镜像 `ENV`，见「语言版本」 | 是 | 沿用上次成功模板中的旧版本；退回默认模板时为镜像默认版本，启动期不安装 |

校验在 HTTP 边界完成，Runner 与预构建解码时重复校验以防数据库被直接改写：

- `init_script` 修剪首尾空白，上限 64 KiB，拒绝 NUL 与带凭据的 URL。脚本会出现在 API 响应、构建日志和镜像层中，不得包含密钥。
- `environment` 最多 64 个变量、合计 64 KiB，变量名必须符合 `[A-Za-z_][A-Za-z0-9_]*`，不限制前缀；与平台注入变量同名时以平台值为准。
- `resources` 只接受 `cpu`、`memory`、`disk` 三个正整数，未知字段报错；每个维度不得超过 `environment_prebuilds.template.max_resources` 对应上限，上限为 `0` 表示该维度不可自定义。
- `init_script`、`resources` 或 `runtimes` 非空时要求 `environment_prebuilds.enabled`，否则创建或更新返回 400。
- `runtimes` 是 `语言 → 版本名` 的对象，语言与版本必须在代码内置的版本目录中；`self_hosted` 环境设置非空 `runtimes` 返回 400，`null` 允许。
- 更新时出现的字段整体替换；`null`、空字符串或空对象表示清除。未出现的字段保持原值。

重建判断比较软件包、`init_script`、`resources` 与 `runtimes`；`environment` 不参与。只修改 `resources` 时，River args 不带 Dockerfile，`base_image` 记录基础镜像，任务直接进入模板阶段，跳过镜像构建。模板资源在入队时快照到 args 的 `template`，提交模板时不再读取当前全局配置；入队前的历史任务没有快照时回退到当前配置。

### 运行时与构建工具版本

`config.runtimes` 是 OMA 扩展字段，例如 `{"java": "17", "maven": "3.8"}`。未设置时响应中不出现，Claude 环境 API 的标准客户端看到的内容不变。版本目录写在 `internal/environments/runtime_catalog.go`，包含镜像内置的所有主流语言与构建工具（附 `label`、`category`、`default_version` 及可切换版本列表）：

| 名称 | 分类 | 镜像默认版本 | 可切换版本 | mise 规格 | 附加环境变量 / 处理 |
| --- | --- | --- | --- | --- | --- |
| `java` | `language` | `25.0.3+9` | `8`、`11`、`17`、`21` | `java@temurin-<版本>` | `JAVA_HOME` |
| `python` | `language` | `3.13.14` | `3.10`、`3.11`、`3.12` | `python@<版本>` | 创建 `/opt/oma-runtimes/python-venv` 并导出 `VIRTUAL_ENV` |
| `node` | `language` | `24.18.0` | `18`、`20`、`22` | `node@<版本>` | `PATH` |
| `go` | `language` | `1.26.5` | `1.22`、`1.23`、`1.24`、`1.25` | `go@<版本>` | `GOROOT` |
| `rust` | `language` | `1.97.0` | `1.80`、`1.85`、`1.88`、`1.90` | `rust@<版本>` | `PATH` |
| `bun` | `language` | `1.3.14` | `1.1`、`1.2` | `bun@<版本>` | `PATH` |
| `ruby` / `php` / `gcc` | `language` | `3.4.10` / `8.5.8` / `14.2.0` | 只读展示（不可切换） | — | 写入 `config.runtimes` 返回 400 |
| `maven` | `tool` | `3.9.11` | `3.6`、`3.8` | `maven@<版本>` | `MAVEN_HOME` |
| `gradle` | `tool` | `9.2.1` | `7`、`8` | `gradle@<版本>` | `GRADLE_HOME` |
| `pnpm` | `tool` | `10.12.1` | `8`、`9` | `pnpm@<版本>` | `PATH` |

镜像内置默认版本对应「不设置」。目录通过控制台专用只读接口 `GET /api/console/organizations/{orgUuid}/workspaces/{workspaceId}/environments/options` 返回给前端（同时返回 `prebuilds_enabled` 与 `terminal_enabled`，以及每个可切换项的 `allow_custom_version`），不进入 `/v1` 兼容命名空间。预设版本只到主/次版本（补丁版本在构建或试运行时解析）；`python`、`node`、`go`、`rust`、`bun`、`maven`、`gradle`、`pnpm` 额外开放严格数字格式自定义版本号（`^[0-9]+(\.[0-9]+){0,2}$`，上限 24 字符，例如 `20.18.1`、`3.11.9`、`3.8.6`），`java` 保持预设列表以匹配内网 APT 的 `openjdk-{8,11,17,21}-jdk-headless`。配置了 `maven.mirror_url` 时，预设 `3.6`/`3.8` 映射为 `3.6.3`/`3.8.9`，任意三段精确版本（如 `3.8.6`）也直接从该 Maven 源下载并校验 `.sha1`。

正式会话中的版本变更通过预构建模板生效；构建完成前会话按「模板绑定」规则继续使用旧模板中的旧版本，退回默认模板时使用镜像默认版本。控制台网页终端的「实时试运行（`live`）」模式会复用同一套安装脚本在临时沙箱中实时通过 mise 切换运行时，用于高频调试而不等待预构建；正式模板模式（`template`）与会话保持一致，不运行 mise。

生成的 Dockerfile 在软件包之前追加（若工具解压后无 `bin/` 子目录，则将工具根目录直接链接为 `/opt/oma-runtimes/<名称>/bin` 以兼容 pnpm 等扁平目录结构；切换 Python 时额外用新版本重建 `/opt/oma-runtimes/python-venv` 并覆盖镜像 `oma-sandbox.sh` 设置的 `VIRTUAL_ENV`）：

```dockerfile
RUN ["env","MISE_YES=1","MISE_URL_REPLACEMENTS={...}","sh","-c","<安装脚本>","oma-runtimes","java=java@temurin-17"]
RUN ["sh","-c","printf '%s' \"$1\" > /etc/profile.d/zz-oma-runtimes.sh && chmod 0644 ...","oma-runtimes","export JAVA_HOME=/opt/oma-runtimes/java\nexport PATH=\"/opt/oma-runtimes/java/bin:$PATH\"\n"]
ENV JAVA_HOME=/opt/oma-runtimes/java PATH=/opt/oma-runtimes/java/bin:$PATH
```

- 安装脚本先检查 `command -v mise`，基础镜像缺少 mise 时输出 `base image is missing mise; upgrade managed-agent-sandbox` 并失败；构建失败不影响会话继续使用旧模板。
- `mise install` 装入基础镜像设置的 `MISE_DATA_DIR=/opt/mise`，再把 `mise where` 的结果链接到稳定路径 `/opt/oma-runtimes/<语言>`，最后 `mise cache clear` 并对数据目录 `chmod -R a+rX`，`user`、`claude` 均可读。
- `/etc/profile.d/zz-oma-runtimes.sh` 排在镜像的 `oma-sandbox.sh`（无条件导出 `JAVA_HOME=/opt/java/current`）与 `zz-oma-package-sources.sh` 之后，登录 shell（E2B 命令均为 `bash -l -c`）最终使用所选版本，PATH 中所选 `bin` 位于最前。`ENV` 覆盖后续 `packages`、`init_script` 的非登录 `RUN` 与不经登录 shell 的进程。镜像 profile 无需修改。
- 运行时安装包镜像统一收口在既有 `environment_packages` 各生态块下，不对外暴露底层 `mise` 细节，所有 URL 复用同一 HTTPS 443 校验、`RegistryHosts()` 放行与预构建 provider key：
  - **直接复用已有包源**：配置了 `apt.mirror_url` 时，Java 直接通过 APT 安装 `openjdk-<版本>-jdk-headless` 并软链至 `/opt/oma-runtimes/java`（预构建中 APT 源改写 `RUN` 排在运行时安装之前，实时试运行中 `persistPackageSources` 亦先于运行时安装）；配置了 `maven.mirror_url` 时，Maven 直接从 `<maven.mirror_url>/org/apache/maven/apache-maven/<版本>/apache-maven-<版本>-bin.tar.gz` 下载并校验 `.sha1`；配置了 `npm.registry` 时，`pnpm` 直接通过 `npm install --prefix /opt/oma-runtimes/pnpm` 走该 npm 源安装。
  - **按生态补充二进制镜像字段**（仅注入运行时安装步骤的环境变量，不写入镜像或会话）：
    - `npm.node_mirror_url`（Node.js：`https://nodejs.org/dist/`）与 `npm.bun_mirror_url`（Bun）
    - `pip.python_mirror_url`（Python `python-build-standalone`，同时关闭 GitHub attestation 校验）
    - `go.download_mirror_url`（Go：`MISE_GO_DOWNLOAD_MIRROR` 与 `https://dl.google.com/go/`）
    - `cargo.rust_mirror_url`（Rust：`RUSTUP_DIST_SERVER`、`RUSTUP_UPDATE_ROOT` 与 `https://static.rust-lang.org/`）
    - `maven.gradle_mirror_url`（Gradle 发行包：`services.gradle.org/distributions/` 与 `gradle/gradle-distributions` 发布归档）

已在本地 arm64 镜像实测（mise `2026.12.5`，JDK 17 公网安装约 36 秒）：`bash -l` 与非登录 shell、登录 shell 的子进程、`sudo -u user|claude bash -l`、`init_script` 中的 `java`、`mvn -v`、`gradle --version` 均为 17；未设置时仍为镜像默认 25。`ENV PATH=...:$PATH` 在 Cube 模板启动后是否保留留待真实验证。

```mermaid
flowchart LR
    Spec["config: packages / init_script / resources / runtimes"] --> Same{"与当前规格相同?"}
    Same -->|是| Keep["保留 build_job_id 与模板"]
    Same -->|否| NeedImage{"packages、init_script 或 runtimes 非空?"}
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
创建或更新环境时默认沿用原有自动入队预构建行为；请求头携带 `X-OMA-Auto-Prebuild: false` 时只保存配置而不自动触发预构建：构建规格变化后清空 `build_job_id`（状态回到 `idle`），若原本已绑定成功模板且未清空构建规格，则保留 `resolved_template`、`resolved_build_job_id` 与 `resolved_packages`（状态栏显示「待构建」及「使用上次构建」），供用户在调试稳定后点击「立即构建」进入低频正式构建。
开始或取消操作在读取环境后仍会于事务中重新加锁；如果环境在两次读取之间被删除，返回环境不存在的 404。

| 路由（相对于 `/v1/environments`） | 行为 |
| --- | --- |
| `GET /{id}/prebuild` | 当前状态、`active_template_source`、时间、`can_start`、`can_rebuild`、`can_cancel` 和日志能力；有构建规格但未关联任务时为 `idle`。 |
| `POST /{id}/prebuild` | 无请求体；活动任务和成功结果直接复用，失败、取消或无成功模板且详情过期时创建新任务。 |
| `POST /{id}/prebuild/rebuild` | 无请求体；当前任务不活动时（`ready`、`failed`、`cancelled`、`unknown`）以当前配置创建新任务，Dockerfile 带新的 nonce；有活动任务时返回 409，但任务已写回模板且环境来源为 `current`（River 尚未标记完成的窗口期）时视为已完成，允许重新构建，`can_rebuild` 同理。已有成功模板时保留模板、`resolved_build_job_id` 与 `resolved_packages`，新模板就绪前会话继续使用当前模板（来源变为 `previous`）。 |
| `GET /{id}/prebuild/logs?stage=image\|template&job_id=...&cursor=...` | 读取当前任务指定阶段的日志；过期、不匹配或尚未提交远端阶段的任务返回冲突。 |
| `POST /{id}/prebuild/cancel` | 请求体为字符串 `job_id`，仅取消当前任务；服务商不支持时明确返回不支持。 |

控制台在基本信息之后按「构建配置 → 运行时配置」分组排列：先依次提供「运行时」（仅将已覆写的语言/构建工具显示为版本下拉框并附一键恢复默认按钮，提供可按名称或别名如 `mvn` 搜索的「切换运行时」选择器，下方紧凑展示镜像内置默认版本，支持点击可切换项展开，Ruby/PHP/GCC 以只读标签展示；预构建未启用且环境没有已存版本时隐藏）、「软件包」、「初始化脚本」、「资源规格」，再提供「网络访问」与「环境变量」。保存配置与触发正式预构建解耦：编辑或创建时若涉及构建规格变化且启用了预构建，操作栏同时提供「仅保存 / 仅创建」（携带 `X-OMA-Auto-Prebuild: false`）与「保存并构建 / 创建并构建」，已保存环境编辑浮条另提供「试运行」按钮直接拉起实时调试终端。客户端校验与服务端规则一致；环境构建状态条统一位于详情页头部下方（不在软件包标题旁重复显示），在软件包、初始化脚本、资源或运行时任一非空时出现，任一未保存时显示「待保存」，保存但未构建且仍沿用旧模板时显示「待构建」，环境变量与网络变化不影响构建状态；直接提供「查看日志」与「重新构建 / 重试 / 取消 / 立即构建」操作，失败、待构建或构建中若仍绑定旧模板则显示「使用上次构建」。详情弹窗顶部以横向双步骤展示镜像与模板阶段、状态、发起时间、耗时及可用操作；构建就绪且模板阶段无日志时默认打开有日志的「构建镜像」阶段；失败或待确认时，失败原因始终显示在当前阶段日志之上，阶段选择在状态变化时自动切到失败阶段。耗时包含排队与观察时间。操作遵从后端能力，归档环境不显示操作。软件包输入框每次添加一个包，通过「添加」按钮或 Enter 生成独立条目；空白输入或同时输入多个包时禁用按钮，输入法组词确认不提交；创建或保存环境时统一提交草稿。包名、输入框和日志禁用字体连字，确保版本符号逐字符显示。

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
