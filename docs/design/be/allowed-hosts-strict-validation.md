# `allowed_hosts` 严格校验技术设计


## 1. 背景

修复前，Environment 的 `allowed_hosts` 同时保存 host 和 port，例如：

```json
{
  "networking": {
    "type": "limited",
    "allowed_hosts": ["api.example.com:8443"]
  }
}
```

OMA 会接受该配置，并把 `api.example.com:8443` 传给 E2B `AllowOut`。但 E2B `AllowOut` 只接受 bare host，最终导致 Sandbox 网络或工具调用链路异常。

实测结果：

| `allowed_hosts` | 结果 |
| --- | --- |
| `["example.com"]` | Bash `echo ok` 成功 |
| `["example.com:443"]` | 工具调用失败或结果未知 |
| `["8.8.8.8"]` | Bash `echo ok` 成功 |
| `["8.8.8.8:443"]` | 工具调用失败 |

## 2. 目标

- `allowed_hosts` 只接受 bare hostname、wildcard 和 bare IPv4；
- 拒绝 scheme、port、path 和 IPv6；
- 非法配置在 Environment 创建或更新时返回 `400`；
- E2B Provider 对最终 `AllowOut` 再做一次兜底校验；
- MCP URL 格式不变；
- 不静默剥离端口，不降级为 `unrestricted`。

非目标：

- 不新增端口级 Environment 策略；
- 不自动迁移历史配置；
- 不重新设计 MCP Tunnel/Proxy 的 URL 匹配流程；仅共享 matcher 改为 host-only；
- 本次不支持 IPv6。

## 3. 配置合同

| 输入 | 结果 |
| --- | --- |
| `api.example.com` | 允许 |
| `*.example.com` | 允许 |
| `192.0.2.1` | 允许 |
| `example.com:443` | 拒绝 |
| `192.0.2.1:443` | 拒绝 |
| `example.com/mcp` | 拒绝 |
| `https://example.com` | 拒绝 |
| `2606:4700:4700::1111` | 拒绝 |
| `[2606:4700:4700::1111]:443` | 拒绝 |

配置职责：

```text
allowed_hosts：只表达允许访问哪个 host
MCP URL：表达 MCP 的 scheme、host、port 和 path
E2B AllowOut：只接收 host
```

## 4. 总体改动

本次改动分三层：

| 层级 | 改动 |
| --- | --- |
| 配置解析 | `allowedHost` 删除 port，parser 直接拒绝 port |
| 策略匹配 | host matcher 从 `match(host, port)` 改为 `match(host)` |
| E2B 边界 | 对最终合并后的 `AllowOut` 再次校验 bare host |

总体流程：

```mermaid
flowchart TD
    A["Environment allowed_hosts"] --> B["严格 parser"]
    B -->|非法| C["400 或 fail closed"]
    B -->|合法| D["保存 bare host"]
    D --> E["Policy / MCP / OAuth 按 host 校验"]
    D --> F["E2B AllowOut 最终复验"]
    F -->|非法| C
    F -->|合法| G["创建 Sandbox"]
```

## 5. 代码改动

### 5.1 数据模型和 parser

文件：`internal/networkpolicy/hosts.go`

修改前：

```go
type allowedHost struct {
    host     string
    port     string
    wildcard bool
}
```

修改后：

```go
type allowedHost struct {
    host     string
    wildcard bool
}
```

parser 现在直接拒绝：

- URL scheme；
- port；
- path；
- IPv6 和 IPv4-mapped IPv6；
- 空值、首尾空格和非法 hostname。

### 5.2 host matcher

文件：`internal/networkpolicy/hosts.go`

修改前：

```go
func (m hostMatcher) match(host string, port string) bool
```

修改后：

```go
func (m hostMatcher) match(host string) bool
```

`AllowsHost()` 仍保留 `port` 参数以兼容现有调用方，但端口不再参与 allowlist 匹配。

### 5.3 Policy、MCP 和 OAuth

这些调用方统一改为 host-only：

```go
// 修改前
matcher.match(host, port)

// 修改后
matcher.match(host)
```

涉及：

- `internal/networkpolicy/policy.go`
- `internal/networkpolicy/session_mcp.go`
- 共享 `AllowsHost()` 的 OAuth、Credential 和 Web 工具校验

### 5.4 E2B Provider 兜底校验

文件：`internal/runtime/e2bruntime/runtime.go`

在生成 `SandboxNetworkOpts` 前，对最终合并后的 host 再校验一次：

```go
hosts = collections.UniqueTrimmedStrings(hosts)
for _, host := range hosts {
    if err := networkpolicy.ValidateBareHostPattern(host); err != nil {
        return nil, false, fmt.Errorf("invalid E2B AllowOut host: %w", err)
    }
}
return &e2b.SandboxNetworkOpts{AllowOut: hosts}, false, nil
```

最终 host 来源包括：

- Environment `allowed_hosts`；
- package manager host；
- MCP host。

任何来源出现非法格式都会 fail closed。

## 6. MCP 代码改动

MCP 生产代码只修改了：

```text
internal/networkpolicy/session_mcp.go
```

### 6.1 修改前

```go
port := target.Port()
if port == "" {
    port = "443"
    if strings.EqualFold(target.Scheme, "http") {
        port = "80"
    }
}
if !matcher.match(host, port) {
    return fmt.Errorf("agent MCP server host %q is not allowed by environment networking", host)
}
```

流程图：

```mermaid
flowchart TD
    A["MCP URL"] --> B["url.Parse"]
    B --> C["获取 hostname"]
    B --> D["获取 port"]
    D --> E{"URL 带 port?"}
    E -->|是| F["使用 URL port"]
    E -->|否| G["https=443 / http=80"]
    H["allowed_hosts<br/>host + port"] --> I["旧 parser"]
    C --> J["match(host, port)"]
    F --> J
    G --> J
    I --> J
    J --> K["通过或拒绝"]
```

### 6.2 修改后

```go
if !matcher.match(host) {
    return fmt.Errorf("agent MCP server host %q is not allowed by environment networking", host)
}
```

流程图：

```mermaid
flowchart TD
    A["MCP URL"] --> B["url.Parse"]
    B --> C["获取 hostname"]
    D["allowed_hosts<br/>host"] --> E["新 parser"]
    C --> F["match(host)"]
    E --> F
    F --> G["通过或拒绝"]
```

### 6.3 MCP URL 边界

MCP URL 本身不变，例如：

```text
https://api.example.com:8443/mcp
```

- `8443` 和 `/mcp` 仍由 MCP URL 表达；
- OMA 只从 URL 提取 `api.example.com` 放入 E2B `AllowOut`；
- 完整 URL 仍会传给 Sandbox 内的 MCP 客户端使用。

## 7. 端口语义变化

这次修改确实改变了端口维度的校验行为：

| 场景 | 修改前 | 修改后 |
| --- | --- | --- |
| allowed_hosts | `api.example.com:8443` | `api.example.com` |
| MCP URL 使用 8443 | host + port 匹配通过 | host 匹配通过 |
| MCP URL 改用 9443 | port 不匹配，失败 | host 仍匹配，通过 |

因此：

- `allowed_hosts` 现在只提供 host 级限制；
- 不再提供 MCP 端口级限制；
- 如果业务要求只允许特定端口，需要单独设计端口策略或使用 MCP Tunnel/Proxy 的完整 URL 校验；
- 修改前 MCP 校验也没有校验 path，只校验 host 和 port。

## 8. 兼容性与迁移

修改前：

```json
{
  "networking": {
    "type": "limited",
    "allowed_hosts": ["api.example.com:8443"]
  }
}
```

修改后：

```json
{
  "networking": {
    "type": "limited",
    "allowed_hosts": ["api.example.com"]
  },
  "mcp_servers": [
    {
      "type": "url",
      "name": "example",
      "url": "https://api.example.com:8443/mcp"
    }
  ]
}
```

结论：

- `allowed_hosts` 需要迁移；
- MCP URL 不需要修改；
- 历史 `host:port` 配置会 fail closed。

## 9. 测试

### 9.1 单元测试

| 测试文件 | 覆盖 |
| --- | --- |
| `internal/networkpolicy/hosts_test.go` | host-only parser、wildcard、IPv4、端口和 IPv6 拒绝 |
| `internal/networkpolicy/config_test.go` | 非法配置解析失败 |
| `internal/networkpolicy/policy_test.go` | Policy host-only 匹配 |
| `internal/networkpolicy/session_mcp_test.go` | MCP host-only 校验和自定义端口 |
| `internal/runtime/e2bruntime/runtime_test.go` | E2B `AllowOut` 边界校验 |
| `internal/environments/networking_validation_test.go` | API 层拒绝 port 和 IPv6 |

### 9.2 已执行检查

| 检查 | 结果 |
| --- | --- |
| `just test` | 通过 |
| `just lint` | 0 issues |
| `git diff --check` | 通过 |
| OpenAPI JSON 解析 | 通过 |

### 9.3 部署后 E2E

| 场景 | 预期 |
| --- | --- |
| `allowed_hosts=["example.com:443"]` | 返回 `400` |
| `allowed_hosts=["example.com"]` | 创建成功 |
| bare host 下执行 Bash `echo ok` | 成功 |
| MCP URL 带自定义端口 | MCP host 校验通过，URL 保持不变 |
| 检查 E2B `AllowOut` | 只包含 bare host |
| 历史 `host:port` 配置创建 Session | fail closed |

## 10. 风险

| 风险 | 缓解 |
| --- | --- |
| 历史 `host:port` 配置被拒绝 | 发布前扫描并迁移 |
| MCP 端口限制丢失 | 明确 host-only 语义；需要端口限制时另行设计 |
| 用户误把 MCP URL 写入 `allowed_hosts` | API 拒绝并给出迁移示例 |
| IPv6 语义被误解 | 文档明确本次不支持 |

## 附录：核心改动文件

| 文件 | 改动 |
| --- | --- |
| `internal/networkpolicy/hosts.go` | 删除 port 模型，严格 parser，host-only matcher |
| `internal/networkpolicy/policy.go` | Policy 改为 host-only |
| `internal/networkpolicy/session_mcp.go` | MCP 校验改为 host-only |
| `internal/runtime/e2bruntime/runtime.go` | 最终 `AllowOut` 兜底校验 |
| `docs/zh/environments.mdx` | 更新中文配置说明 |
| `docs/en/environments.mdx` | 更新英文配置说明 |
| `openapi/oma.zh.json` | 更新中文 OpenAPI 描述 |
| `openapi/oma.en.json` | 更新英文 OpenAPI 描述 |
