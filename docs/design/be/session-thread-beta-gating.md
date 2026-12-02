# Session thread Beta access

与 `/v1/environments`、`/v1/memory_stores`、`/v1/vaults` 和 `/v1/files` 保持一致，`/{session_id}/threads` 路由组（列表、读取、归档、事件历史与事件流）接受省略 `anthropic-beta` 请求头和 `beta=true` 查询参数的调用，不再因缺少 Beta 头返回 `404 not_found_error`。

继续发送 `anthropic-beta: managed-agents-2026-04-01`（含逗号分隔或多值 header）或 `?beta=true` 的 SDK、CLI 与控制台客户端完全兼容；所有路由继续执行既有的工作区与资源级鉴权、授权和业务校验，不改变子线程状态机、模型执行、历史或归档语义。

```mermaid
flowchart TD
  A["/{session_id}/threads/*"] --> B["Resource authentication & authorization"]
  B --> C["Thread handler (list / retrieve / archive / events / stream)"]
```

单元测试 `TestSessionThreadRoutesAcceptRequestsWithoutManagedBeta` 覆盖全部 5 个线程路由在无 Beta 头、仅 `?beta=true`、其他 Beta 值以及标准 `managed-agents-2026-04-01` 头下均直接进入原有资源鉴权（未认证返回 401 而非 404）。
