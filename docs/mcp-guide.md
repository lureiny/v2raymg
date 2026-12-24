# v2raymg 内嵌 MCP Server 使用与开发指南

v2raymg 在现有 HTTP 管理服务中内嵌了符合 **Model Context Protocol (MCP)** 的服务端点 **`/mcp`**，基于官方 Go SDK（`github.com/modelcontextprotocol/go-sdk`）实现，并与 HTTP 管理接口共享同一套执行函数与权限体系。

---

## 1. 架构特点与协议约定

- **单端口复用**：直接挂载在 `end_node.http_port` 的 **`/mcp`** 路径下，无需额外开放端口或单独部署进程。
- **Stateless Streamable HTTP**：采用无状态 Streamable HTTP（`Stateless: true`、`JSONResponse: true`），不在服务端内存中保留长生命周期会话，适合反向代理、服务重启和短连接 AI 客户端：
  - `POST /mcp`：处理标准 MCP JSON-RPC 2.0 请求（`initialize`、`tools/list`、`tools/call` 等）并返回 JSON 响应。
  - `GET /mcp`：无状态模式下按 MCP 规范返回 `405 Method Not Allowed`。
  - `DELETE /mcp`：无状态模式下按 MCP 规范返回 `204 No Content`。
- **同源执行（Single Source of Truth）**：全部 44 个业务接口均基于 `pkg/http/endpoint.go` 的 `Endpoint[Req, Resp]` 实现，HTTP 与 MCP 直接调用同一个 `Execute` 函数，鉴权、默认值、参数校验与多节点 gRPC 扇出行为完全一致。

---

## 2. 启用与配置

MCP 功能默认**关闭**，启用后默认处于**只读模式**。在节点配置文件的 `end_node` 段下添加 `mcp` 配置（参考 [config/config.example.yaml](../config/config.example.yaml)）：

```yaml
end_node:
  listen: 0.0.0.0
  # 建议仅监听本机或通过 HTTPS 反代对外暴露
  http_listen: 127.0.0.1
  http_port: 8080
  http_token: "your-admin-token"
  jwt_secret: "change-this-to-a-random-secret"

  mcp:
    enabled: true    # 是否挂载 /mcp（默认 false；关闭时请求 /mcp 返回 404）
    read_only: true  # 是否仅暴露只读工具（默认 true；设 false 开放全部写操作）
```

启动 `v2raymg server --conf config.yaml` 后，如果配置生效，日志会打印类似确认信息：

```text
level=INFO msg="mcp server registered" read_only=true admin_tools=12 user_tools=3
```

> **安全建议**：
> - 若 AI 客户端与 `v2raymg` 在同一台主机上，建议保持 `http_listen: 127.0.0.1`。
> - 若需远程接入，请务必通过 Nginx / Caddy 等反向代理提供 **HTTPS**，切勿在公网明文传输 `X-Token` 或 JWT。

---

## 3. 鉴权与权限隔离

`/mcp` 复用 HTTP 层的 `AuthMiddleware`，**未提供凭据、凭据错误、JWT 过期或已登出吊销一律返回 `401 Unauthorized`**：

| 鉴权方式 | HTTP Header | 映射角色 | 说明 |
|---|---|---|---|
| Admin 静态令牌 | `X-Token: <end_node.http_token>` | `admin` | 拥有管理员全部工具权限，但**没有用户名上下文**（`Caller.Username` 为空） |
| 用户 JWT | `Authorization: Bearer <jwt>` | `admin` 或 `normal` | 先通过 `POST /api/login` 获取；携带用户名上下文与角色 |

### 不同配置与角色下的工具可见范围

服务端按角色维护隔离的 `adminServer` 与 `userServer`，普通用户在 `tools/list` 中**完全看不到**管理员工具，执行层也会再次校验权限：

| `mcp.enabled` | `mcp.read_only` | Admin (`X-Token` / Admin JWT) | 普通用户 (`normal` JWT) |
|---|---|---|---|
| `false`（默认） | 任意 | `/mcp` 返回 `404` | `/mcp` 返回 `404` |
| `true` | `true`（默认） | **12 个**只读工具（关闭集群同步时为 **11 个**，不含 `get_node_groups`） | **3 个**只读工具：`get_node_status`、`list_users`、`get_profile` |
| `true` | `false` | **44 个**工具（12 只读 + 32 写；关闭集群同步时为 **42 个**；12 个高危写工具带 `DestructiveHint: true`） | **7 个**工具：3 只读 + `rotate_inbound_port`、`rotate_all_ports`、`change_password`、`reset_auth_token` |

> **注意**：`get_profile`、`change_password`、`reset_auth_token` 需要用户身份上下文。若使用 `X-Token`（无用户名）调用这三个工具，会返回 `isError: true`（`"JWT required"`）；管理员查看或维护他人账户请改用 `list_users`、`update_user`、`reset_user`、`rotate_inbound_port`（传 `username`）等工具。

---

## 4. 安全护栏与敏感字段脱敏

1. **只读优先默认值**：`end_node.mcp.enabled` 默认 `false`，`end_node.mcp.read_only` 默认 `true`，即使开启也不允许 AI 执行任何变更操作，需显式配置 `read_only: false` 才开放写工具。
2. **代理凭据脱敏（`MCPSanitize` 与后端脱敏摘要）**：
   - `list_users`、`get_profile` 与 `reset_auth_token` 返回前会在 MCP 适配层深拷贝响应，并将非空的 `auth_token` 统一替换为 `"[REDACTED]"`，避免代理明文密钥进入大模型上下文（原生 HTTP API 行为保持不变，仍返回明文）。
   - `get_inbound` 通过 `MCPSanitize`（`inbound.SanitizeDetailJSONForMCP`）深拷贝响应并对每个节点的 `Detail` / `[]Detail`（及旧版原生 JSON 对象）递归脱敏 `native` 与 `extensions` 中的凭据字段，将非空值替换为 `"[REDACTED]"`（键名归一化忽略下划线、短横线与大小写），覆盖：
     - 通用凭据与密钥：`password`、`passwd`、`psk`、`privateKey` / `private_key`、`realityPrivateKey` / `reality_private_key`、`mldsa65Seed` / `mldsa65_seed`、`reality_mldsa65_seed` / `realityMldsa65Seed`、`secretKey`、`echServerKeys`、`obfs_password` / `obfs-password`、`traffic_stats_secret`、`auth_token`、`chain_uri`、`chain_outbound_uri`、`uuid`；
     - 列表与上下文敏感字段：`clients[].id`、`users`（map/slice 条目）、`certificates[].key`（及含 `certificate`/`certificateFile` 字段的证书对象内 `key`）、`quicSettings.key`、`kcpSettings.seed`（及 `extensions.seed`）、`settings.accounts[].pass`（及含 `user`/`username` 与 `pass` 的账号对象内 `pass`）。
     - 原生 HTTP Admin `GET /api/inbound` 仍返回完整未脱敏的 `Detail`（且无论 HTTP 还是 MCP，服务端构建阶段均不会暴露原始 `chain_uri`/`chain_outbound_uri` 与 hysteria `traffic_stats_secret`）。
   - `list_inbounds`（及 `GET /api/inbounds`）对 `chain` 入站仅返回脱敏后的 `chain_protocol` 与 `chain_target`（`host:port`），绝不返回包含后端密钥/密码的原始 `chain_uri`；`list_outbounds` / `add_outbound` / `update_outbound` 同样绝不返回原始 `uri`。
   - **集群内联动（`chain_target` / Option A `ChainRelay`）零凭据暴露**：`fast_add_inbound` / `add_outbound` / `update_outbound` 指定 `chain_target` 时，自动签发的 `outbound_uri` 与 Hysteria relay `auth_token` 仅在集群加密 gRPC 平面内流转；MCP 响应与错误文本仅保留非敏感拓扑元数据 `chain_ref`（`exit_node_id`、`exit_node_name`、`exit_container`、`exit_inbound_tag`、`relay_id`）及 `tag`，错误消息亦经 `SanitizeChainURIError`（含 SIP002 `ss://` 与 `vmess://` 解码凭据）统一脱敏。
3. **高危注解（`ToolAnnotations`）**：
   - 所有 12 个只读工具标记 `ReadOnlyHint: true`。
   - 12 个破坏性/高影响写工具（`delete_user`、`reset_user`、`reset_user_traffic`、`reset_auth_token`、`rotate_all_ports`、`change_password`、`delete_inbound`、`delete_outbound`、`delete_routing_rule`、`delete_cert`、`set_container_enabled`、`update_node_binary`）标记 `DestructiveHint: true`，配合客户端提示人工确认。
4. **故意不暴露的 9 个 HTTP 路由**：
   - `POST /api/login`、`POST /api/logout`（凭据应由客户端 Header 注入，避免密码/登出进入对话历史）
   - `POST /api/authHysteria2`（Hysteria2 内核鉴权回调）
   - `GET /sub`（聚合订阅文本体量大且含明文节点凭据）
   - `POST /api/sub/once`、`GET /api/sub/once`、`DELETE /api/sub/once/:id`（单节点一次性订阅令牌管理保持 HTTP-only，保持 MCP 工具数为 44，避免向 MCP 暴露明文一次性订阅凭据）
   - `GET /help/*relativePath`（MCP `tools/list` 已内置 Schema 与描述）
   - `GET /api/metrics`（Prometheus 原文体量大，且仅接受 `X-Token`、不支持 JWT；MCP 应改用结构化 `get_node_status`）

---

## 5. 客户端接入指南

### 5.1 支持 Streamable HTTP 的 MCP 客户端通用配置

适用于支持远程 Streamable HTTP MCP 的客户端（如 Claude Code、Cursor、Codex 等）：

**管理员模式（`X-Token`）**：

```json
{
  "mcpServers": {
    "v2raymg": {
      "type": "http",
      "url": "https://panel.example.com/mcp",
      "headers": {
        "X-Token": "your-admin-http-token"
      }
    }
  }
}
```

**用户 JWT 模式（通过 `POST /api/login` 获取 `token`）**：

```json
{
  "mcpServers": {
    "v2raymg-user": {
      "type": "http",
      "url": "https://panel.example.com/mcp",
      "headers": {
        "Authorization": "Bearer <your-jwt-token>"
      }
    }
  }
}
```

### 5.2 反向代理配置提示（Nginx 示例）

如果通过 Nginx 对外发布管理接口，需要透传认证头和 `Accept` 头，并关闭代理缓冲：

```nginx
location /mcp {
    proxy_pass http://127.0.0.1:8080/mcp;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Token $http_x_token;
    proxy_set_header Authorization $http_authorization;
    proxy_buffering off;
}
```

### 5.3 使用 `curl` 快速验证

> Streamable HTTP 要求客户端请求携带 `Accept: application/json, text/event-stream`。

**1) 列出当前可用工具（`tools/list`）**：

```bash
curl -sS -X POST "http://127.0.0.1:8080/mcp" \
  -H "X-Token: your-admin-http-token" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "tools/list",
    "params": {}
  }' | jq .
```

**2) 调用只读工具查询全集群节点状态（`get_node_status`）**：

```bash
curl -sS -X POST "http://127.0.0.1:8080/mcp" \
  -H "X-Token: your-admin-http-token" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc": "2.0",
    "id": 2,
    "method": "tools/call",
    "params": {
      "name": "get_node_status",
      "arguments": {}
    }
  }' | jq .
```

**3) 写入模式（`read_only: false`）：串联集群内出口直连入站（`fast_add_inbound` + `chain_target`）与强制删除（`delete_inbound` + `force`）**：

```bash
# 创建 node-entry(mihomo) -> node-exit(xray direct inbound) 链式入口
curl -sS -X POST "http://127.0.0.1:8080/mcp" \
  -H "X-Token: your-admin-http-token" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc": "2.0",
    "id": 3,
    "method": "tools/call",
    "params": {
      "name": "fast_add_inbound",
      "arguments": {
        "target": "node-entry",
        "container": "mihomo",
        "protocol": "vless",
        "security": "reality",
        "chain_target": {
          "node": "node-exit",
          "container": "xray",
          "inbound": "direct-vless-exit"
        }
      }
    }
  }' | jq .

# 若需直接强制删除仍被上游引用的出口入站（不传 force 将报 409 冲突）
curl -sS -X POST "http://127.0.0.1:8080/mcp" \
  -H "X-Token: your-admin-http-token" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc": "2.0",
    "id": 4,
    "method": "tools/call",
    "params": {
      "name": "delete_inbound",
      "arguments": {
        "target": "node-exit",
        "container": "xray",
        "name": "direct-vless-exit",
        "force": true
      }
    }
  }' | jq .
```

---

## 6. 全量 MCP 工具参考（44 个）

### 通用调用约定

- **`target` 默认值差异（重要）**：
  - **只读工具**不传 `target` 时默认 `"all"`（扇出查询全部可用节点）；可传入指定节点名或 `node_id`。
  - **写操作工具**不传 `target` 时默认仅作用于**当前直连节点**（群组管理使用必填 `name`）；如需广播全集群，请显式传 `"target": "all"`。
- **返回与错误格式**：
  - 调用成功时，`result.content[0].text` 为序列化后的 JSON 字符串。
  - 任何校验失败、无节点可用、权限不足或业务错误，均会返回 MCP `isError: true`（包含兼容旧 HTTP 语义返回 `HTTP 200 + code=300/301/404` 的错误路径；端口轮换等非零返回码会保留完整 JSON 结构并标记 `isError: true`）。

### 6.1 只读工具（12 个，`read_only: true` 下可用）

| MCP 工具名 | 对应 HTTP 路由 | 权限 | 参数说明 | 功能与注意事项 |
|---|---|---|---|---|
| `get_node_status` | `GET /api/status` | `ScopeUser` | `target?`（默认 `"all"`） | 查询节点内存、CPU、网络收发/速率、TCP 连接数、Goroutine、版本与节点级带宽限速（`bandwidth_upload_bps`/`bandwidth_download_bps`） |
| `list_users` | `GET /api/user` | `ScopeUser` | `target?`（默认 `"all"`） | Admin 返回全量用户（含 `group`，`auth_token` 已脱敏为 `"[REDACTED]"`）；普通用户仅返回自身（`inbounds` 仅含通过统一分组校验——inbound `groups` 非空时覆盖 `node.groups`，为空时继承 `node.groups` 且集群空 `node.groups` 为 Fail-Closed——并分配端口的入站，无可用入站的节点会被省略，`auth_token` 已脱敏） |
| `get_profile` | `GET /api/profile` | `ScopeUser`（需 JWT） | `target?`（默认 `"all"`） | 返回当前登录用户的完整 profile 与已授权 inbound 端口（受 inbound `groups` 覆盖/继承 `node.groups` 过滤，集群模式严格要求 `user.group` 匹配且空 `node.groups` 为 Fail-Closed；若用户在某节点已无任何可用 inbound，响应中会省略该节点；`auth_token` 已脱敏） |
| `list_nodes` | `GET /api/node` | `ScopeAdmin` | 无 | 获取集群节点目录（含 `node_id`、`duplicate_name`、`groups`） |
| `list_containers` | `GET /api/containers` | `ScopeAdmin` | `target?`（默认 `"all"`）、`include_disabled?`（默认 `false`） | 获取目标节点已启用的 container 类型（`nodes`，始终仅含已启用项，如 `xray`/`mihomo`/`singbox`/`hysteria`/`snell`）及能力/状态详情（`details.<node>[]` 含 `type`、`supports_chain`、`enabled`、`state`、`version`、`source`；`include_disabled=true` 时包含已禁用/未加载容器） |
| `list_inbounds` | `GET /api/inbounds` | `ScopeAdmin` | `target?`（默认 `"all"`） | 列出全部 container 的全量 inbound 元数据（管理员视角不受用户分组过滤），含 `container`、`name`、`inbound_type`（`"direct"`\|`"chain"`）、`groups`、`remark`、`upload_bps`/`download_bps`、`outbound_tag?`（统一出站池绑定 tag）、`chain_ref?`（从绑定 outbound 实时丰富的出口拓扑与 `relay_id`）及链式脱敏摘要 `chain_protocol`、`chain_target`（不含原始 `chain_uri`） |
| `list_outbounds` | `GET /api/outbounds` | `ScopeAdmin` | `target?`（默认 `"all"`）、`container?`（`""`/`"all"`/`"xray"`/`"mihomo"`/`"singbox"`） | 列出目标节点上的独立 outbound 脱敏摘要（含 `tag`、`container`、`protocol`、`target`、`remark`、`chain_ref?`、`managed_by?`、`created_at`、`updated_at`，绝不含原始 `uri`） |
| `list_routing_rules` | `GET /api/routing/rules` | `ScopeAdmin` | `target?`（默认 `"all"`）、`container?`（`""`/`"all"`/`"xray"`/`"mihomo"`/`"singbox"`） | 列出目标节点上的服务端路由规则及运行期远程规则列表状态（`remote_hash`、`remote_updated_at`、`remote_entry_count`、`remote_last_error`） |
| `get_inbound` | `GET /api/inbound` | `ScopeAdmin` | `target?`（默认 `"all"`）、`src_tag?`、`container?`（`""` 或 `"all"` 查全部；支持 `"hysteria2"`→`"hysteria"`、`"sing-box"`→`"singbox"` 归一化） | 跨全部容器（`xray`/`mihomo`/`singbox`/`snell`/`hysteria` 等）获取统一 `Detail` / `[]Detail` 详细配置（含 `outbound_tag?`、`upload_bps?`、`download_bps?`、`chain_ref?`）；省略 `src_tag` 返回全量数组；传 `src_tag` + `container` 时校验归属并拒绝跨容器误匹配（兼容无 `"container"` 的旧版单对象与数组响应；混合集群部分节点失败含旧版 Code `901` 仅记日志并返回其余节点数据）；MCP 返回自动脱敏所有凭据为 `"[REDACTED]"` |
| `list_certs` | `GET /api/getCerts` | `ScopeAdmin` | `target?`（默认 `"all"`） | 列出目标节点上的 TLS 证书信息（返回 `map[node][]Cert`，含 `domain`、`key_file`、`cert_file`、`expire_time`） |
| `get_node_groups` | `GET /api/node/:name/groups` | `ScopeAdmin`（集群启用） | `name`（必填） | 获取指定节点所属 group 列表 |
| `get_node_bandwidth` | `GET /api/node/:name/bandwidth` | `ScopeAdmin` | `name`（必填，不支持 `"all"`） | 获取指定节点的聚合带宽上限（`upload_bps`/`download_bps`，字节/秒，`0` 表示不限制）；单机与集群均可用 |

### 6.2 写操作工具（32 个，需 `end_node.mcp.read_only: false`）

#### 用户与自助管理（12 个）

| MCP 工具名 | 对应 HTTP 路由 | 权限 | Destructive | 关键参数与说明 |
|---|---|---|---|---|
| `add_user` | `POST /api/user` | `ScopeAdmin` | 否 | `user`（必填）、`pwd?`、`ttl?`/`expire?`（`ttl` 优先）、`role?`、`group?`（用于 inbound `groups` 非空覆盖及 `node.groups` 默认继承权限判定；留空在集群模式下回填节点 `default_group` 默认 `"default"`，未配置则拒绝；单机模式可保持为空）、`upload_bps?`、`download_bps?`、`max_clients?`、`client_recycle_delay_sec?`、`client_drain_sec?`、`target?` |
| `update_user` | `PUT /api/user` | `ScopeAdmin` | 否 | `user`（必填），其余同 `add_user`；`group?` 省略或传 `""` 保持不变，不可传纯空白（会被拒绝），传非空值全量更新并即时重算各容器 Forward 端口分配/回收；配额字段 `0` 表示保持不变，`-1` 表示取消限制 |
| `delete_user` | `DELETE /api/user` | `ScopeAdmin` | **是** | `user`（必填）、`target?`；标记删除用户并回收端口规则 |
| `reset_user` | `POST /api/user/reset` | `ScopeAdmin` | **是** | `user`（必填）、`target?`；重置用户代理凭据并重建端口规则 |
| `reset_user_traffic` | `POST /api/user/reset-traffic` | `ScopeAdmin` | **是** | `user`（必填）、`target?`；清零用户累计持久化流量计数 |
| `reset_auth_token` | `POST /api/user/reset-token` | `ScopeUser`（需 JWT） | **是** | `target?`；轮换自身代理 `auth_token`（MCP 返回中 `auth_token` 同样脱敏为 `"[REDACTED]"`） |
| `set_user_role` | `PUT /api/user/:name/role` | `ScopeAdmin` | 否 | `name`（必填）、`role`（`"admin"` \| `"normal"`，必填）、`target?` |
| `set_user_bandwidth` | `PUT /api/user/:name/bandwidth` | `ScopeAdmin` | 否 | `name`（必填）、`upload_bps?`、`download_bps?`（至少传其一；显式传 `0` 取消限速，省略保持不变）、`target?` |
| `set_user_client_limit` | `PUT /api/user/:name/client-limit` | `ScopeAdmin` | 否 | `name`（必填）、`max_clients`（必填；`0` 取消限制）、`recycle_delay_sec?`、`drain_sec?`、`target?` |
| `rotate_inbound_port` | `POST /api/rotateInboundPort` | `ScopeUser` | 否 | `container`（必填）、`inbound`（必填）、`port?`（`0` 随机）、`username?`（`X-Token` 必填，普通 JWT 仅能操作自己）、`target?` |
| `rotate_all_ports` | `POST /api/rotateAllPorts` | `ScopeUser` | **是** | `username?`（`X-Token` 必填，普通 JWT 仅能操作自己）、`target?`；轮换用户全部 inbound 转发端口 |
| `change_password` | `PUT /api/profile/password` | `ScopeUser`（需 JWT） | **是** | `old_password`（必填）、`new_password`（必填）、`target?` |

#### Inbound 管理（5 个）

| MCP 工具名 | 对应 HTTP 路由 | 权限 | Destructive | 关键参数与说明 |
|---|---|---|---|---|
| `add_inbound` | `POST /api/inbound` | `ScopeAdmin` | 否 | `bound_raw_string`（必填，Base64 编码的 xray 原生 inbound JSON）、`container?`（仅 `"xray"`）、`target?` |
| `delete_inbound` | `DELETE /api/inbounds` | `ScopeAdmin` | **是** | `container`（必填：`xray`/`snell`/`hysteria`/`mihomo`/`singbox`，支持 `hysteria2`/`sing-box` 归一化）、`name`（必填，inbound tag）、`force?`（默认 `false`；出口入站被活跃上游链式入站/outbound 引用时需 `force=true` 否则报 409 冲突）、`delete_outbound?`（默认 `false`；对绑定了 `outbound_tag` 的链式入站默认保留出站及 exit relay，传 `true` 则在无其他入站引用时一并删除出站并级联吊销 relay，若仍被其他入站引用则原子返回 409 冲突）、`target?` |
| `set_inbound_groups` | `PUT /api/inbounds/groups` | `ScopeAdmin` | 否 | `container`（必填：`xray`/`snell`/`hysteria`/`mihomo`/`singbox`）、`name`（必填，inbound tag）、`groups?`（`[]string`，全量替换 inbound `groups`；非空时覆盖 `node.groups`，传 `[]` 或省略清空并继承 `node.groups`，集群模式下空 `node.groups` 为 Fail-Closed）、`target?`；免重启即时持久化并双向重算 Forward 端口分配/回收 |
| `set_inbound_bandwidth` | `PUT /api/inbounds/bandwidth` | `ScopeAdmin` | 否 | `container`（必填）、`name`（必填，inbound tag）、`upload_bps?`、`download_bps?`（至少传其一；显式传 `0` 取消限速，省略保持不变）、`target?` |
| `fast_add_inbound` | `POST /api/inbound/fast` | `ScopeAdmin` | 否 | 支持 `container`（`xray`/`mihomo`/`singbox`/`hysteria`/`snell`）、`protocol`（`vless`/`vmess`/`trojan`/`ss`/`shadowsocks`/`hysteria2`/`tuic`/`anytls`，后三者仅限 `mihomo` 与 `singbox`）、`transport`、`security`（`tls`/`reality`/`xtls`/`none`）、`port`、`domain`、`self_signed`、`tag`、`target`、`upload_bps?`/`download_bps?`（可选单入站聚合带宽限速，字节/秒，`0` 不限制）；链式与隔离字段：`inbound_type?`（`"direct"` 默认 \| `"chain"` 仅 `127.0.0.1` 本地链式入口，需 `ChainCapable` 容器如 `xray`/`mihomo`/`singbox`）、`chain_uri?`（一键兼容模式，自动创建 `managed_by="chain_inbound"` 出站并返回 `outbound_tag`）、`chain_target?`（集群内出口直连入站 `{node, container, inbound, host_override?}`，自动签发隔离 relay 并创建托管出站，返回 `tag`、`outbound_tag` 与 `chain_ref` 且绝不暴露 `outbound_uri`/`auth_token`）、`outbound_tag?`（绑定容器内已有命名出站，支持多入站复用，与 `chain_uri`/`chain_target` 三者互斥；缺失返回 404）、`groups?`（允许访问的用户组 `[]string`，非空覆盖 `node.groups`，空表示继承 `node.groups`）、`remark?`；以及各类 Reality / SS 插件 / Hysteria2 / TUIC / AnyTLS 便捷字段与 `extra_params` |

#### Outbound 管理（3 个）

| MCP 工具名 | 对应 HTTP 路由 | 权限 | Destructive | 关键参数与说明 |
|---|---|---|---|---|
| `add_outbound` | `POST /api/outbounds` | `ScopeAdmin` | 否 | `container`（必填：`xray`/`mihomo`/`singbox`；Mode A `hysteria`/`snell` 返回 `400`）、`tag`（必填，禁止 `__` 前缀与保留名）、`uri?`（与 `chain_target` 互斥）、`chain_target?`（`{node?, node_id?, container, inbound, host_override?}`；禁止与 `target="all"` 同用、禁止自环/嵌套）、`remark?`、`target?`（省略默认本节点；仅 `uri` 模式支持 `"all"`）；返回脱敏 `OutboundSummary`（不含原始 `uri`） |
| `update_outbound` | `PUT /api/outbounds/:tag` | `ScopeAdmin` | 否 | `tag`（必填路径参数）、`container`（必填）、`uri?`（与 `chain_target` 互斥）、`chain_target?`（禁止与 `target="all"` 同用）、`remark?`、`target?`；保留 `created_at` 与 `managed_by`；切换/移除 `chain_ref` 时释放锁后同步级联吊销旧 relay，失败回滚新 relay 与内核状态 |
| `delete_outbound` | `DELETE /api/outbounds/:tag` | `ScopeAdmin` | **是** | `tag`（必填路径参数）、`container`（必填）、`target?`（省略默认本节点，支持 `"all"`）；若仍被活跃入站或启用/禁用路由规则引用则返回 409 冲突；无引用时删除 outbound 并释放锁后同步 best-effort 级联吊销出口 relay |

#### Routing Rules 管理（4 个）

| MCP 工具名 | 对应 HTTP 路由 | 权限 | Destructive | 关键参数与说明 |
|---|---|---|---|---|
| `add_routing_rule` | `POST /api/routing/rules` | `ScopeAdmin` | 否 | `container`（必填：`xray`/`mihomo`/`singbox`）、`tag`（必填）、`outbound_tag`（必填：`direct`/`block`/已有 outbound）、`priority?`（省略默认 `100`，显式 `0` 保留）、`enabled?`（省略默认 `true`，显式 `false` 保留）、`inbounds?`（仅限 `direct` 入站）、`domain?`/`domain_suffix?`/`domain_keyword?`/`ip_cidr?`/`ports?`/`network?`/`remote_url?`/`remark?`、`target?` |
| `update_routing_rule` | `PUT /api/routing/rules/:tag` | `ScopeAdmin` | 否 | `tag`（必填路径参数），其余同 `add_routing_rule`；不存在返回 404 |
| `delete_routing_rule` | `DELETE /api/routing/rules/:tag` | `ScopeAdmin` | **是** | `tag`（必填路径参数）、`container`（必填）、`target?` |
| `refresh_routing_rules` | `POST /api/routing/rules/refresh` | `ScopeAdmin` | 否 | `target?`、`container?`、`tag?`；手动触发远程规则列表刷新并返回 `changed` |

#### 证书与集群节点控制（8 个）

| MCP 工具名 | 对应 HTTP 路由 | 权限 | Destructive | 关键参数与说明 |
|---|---|---|---|---|
| `apply_cert` | `POST /api/cert` | `ScopeAdmin` | 否 | `domain`（必填）、`target?`；申请 TLS 证书 |
| `transfer_cert` | `POST /api/cert/transfer` | `ScopeAdmin` | 否 | `domain`（必填）、`target?`；将本机已有证书传输到指定 peer 节点 |
| `delete_cert` | `DELETE /api/cert` | `ScopeAdmin` | **是** | `domain`（必填）、`target?`；删除 TLS 证书 |
| `set_container_enabled` | `PUT /api/containers/:type` | `ScopeAdmin` | **是** | `type`（必填，如 `xray`/`mihomo`/`singbox`/`hysteria`/`snell`，支持 `hysteria2`/`sing-box` 归一化）、`enabled`（必填 `bool`）、`config?`（仅 `enabled=true` 且容器当前未启用时支持；禁止传入 `binary_path`/`config_file`/`config_file_path`/`data_dir`/`cert_file`/`key_file`，并校验端口 `<=65535` 及非环回 `mihomo.external_controller` 必填 `secret`）、`target?`；动态启停容器并持久化到 SQLite `container_states`（配置文件 `containers:` 切换方式已废弃；禁用会停服并无损挂起用户转发端口而保留配置与 `PortMappings`；未完成集群注册或不支持该 RPC 的旧版节点将计入 `failed`） |
| `set_node_groups` | `PUT /api/node/:name/groups` | `ScopeAdmin`（集群启用） | 否 | `name`（必填）、`groups`（必填 `[]string`）；替换节点所属 groups，传 `[]` 保留空列表（集群模式 Fail-Closed，不自动回退 `["default"]`） |
| `set_node_bandwidth` | `PUT /api/node/:name/bandwidth` | `ScopeAdmin` | 否 | `name`（必填，节点名、`node_id` 或 `"all"`）、`upload_bps?`、`download_bps?`（至少传其一；显式传 `0` 取消限速，省略保持不变）；单机与集群均可用 |
| `set_ping_check` | `PUT /api/pingCheck` | `ScopeAdmin` | 否 | `enable_ping_check`（必填 `bool`）、`target?`；启停节点 Ping 探测 |
| `update_node_binary` | `POST /api/update` | `ScopeAdmin` | **是** | `version_tag?`（默认 `"latest"`）、`target?`；下载更新代理内核二进制并触发重启，高危操作 |

---

## 7. 开发者指南：新增接口一步接入 HTTP + MCP

后续新增 HTTP API 时，无需单独编写两套处理函数或维护重复的参数解析/校验，只需三步：

### 1) 定义请求结构体与 `Endpoint`

```go
type MyActionReq struct {
    // 路径参数：始终最后绑定，覆盖 body/query 同名字段
    Name string `json:"name" path:"name" jsonschema:"Target node or user name"`
    // 查询参数 + 默认值：HTTP 与 MCP 共享 default 语义
    Target string `json:"target,omitempty" query:"target" default:"all" jsonschema:"Target node name, node_id, or 'all'"`
    // 可选 JSON 字段务必加 omitempty，否则 jsonschema-go 会将其标为 required
    Limit *int `json:"limit,omitempty" jsonschema:"Optional limit value"`
}

func (s *HttpServer) myActionEndpoint() Endpoint[MyActionReq, map[string]any] {
    return Endpoint[MyActionReq, map[string]any]{
        Method:         http.MethodPost,
        Path:           "/example/:name",
        Scope:          ScopeAdmin,       // ScopePublic | ScopeUser | ScopeAdmin
        MCPName:        "run_my_action",  // 留空表示不暴露给 MCP
        MCPDescription: "Clear description of what this tool does for LLM callers",
        ReadOnly:       false,
        Destructive:    false,
        OptionalBody:   true,             // 允许 POST/PUT/DELETE 空 body
        MCPSanitize:    nil,              // 若返回含敏感字段，传入深拷贝脱敏函数
        Execute: func(ctx context.Context, caller Caller, req MyActionReq) (map[string]any, error) {
            if req.Name == "" {
                return nil, NewEndpointErr(http.StatusBadRequest, "name is required")
            }
            return map[string]any{"code": 0, "msg": "ok"}, nil
        },
    }
}
```

### 2) 在 `pkg/http/init.go` 注册一次

```go
registerEndpoint(s, adminGroup, s.myActionEndpoint())
```

这会自动完成：
1. 在 Gin 路由中绑定 HTTP handler（自动按 Method 绑定 JSON/Form Body、Query、`default` 与 Path，并保留 `/help/*` 支持）；
2. 自动加入 `s.mcpRegistrars`，在 `RegisterMCP(s)` 时生成带 JSON Schema 与 `ToolAnnotations` 的 MCP Tool。

> 如果仍有测试直接构造并调用旧的 `*Handler.handlerFunc`，可保留该结构体并委托给 `endpointHandlerFunc(handler.getHttpServer().myActionEndpoint())(c)`。

### 3) 遵循两项 CI 门禁测试

仓库已配置两条防漂移测试，新增路由后需同步更新并验证：
1. **HTTP 集成覆盖守卫**（`go test ./pkg/http -run TestRouteCoverage -v`）：在 `pkg/http/testdata/e2e_covered_routes.txt` 与 `pkg/proxy/systemtest/cluster_e2e_api_test.go` 添加对应路由覆盖用例。
2. **MCP 路由防漂移守卫**（`go test ./pkg/http -run TestMCP_RouteDriftGuard -v`）：所有注册到 Gin 的路由都必须经过 `registerEndpoint` 登记（或明确列入 `nonMCPAllowlist`），确保不会出现“加了 HTTP 接口却漏接 MCP”的情况。

---

## 8. 常见问题排查

- **请求 `/mcp` 返回 `404`**：检查配置文件 `end_node.mcp.enabled` 是否设为 `true` 并已重启服务。
- **请求 `/mcp` 返回 `401`**：检查 `X-Token` 是否与配置一致，或 `Authorization: Bearer <jwt>` 是否有效、未过期且未执行过 `/api/logout`。
- **`curl` 调用返回 `406 Not Acceptable`**：`StreamableHTTPHandler` 要求必须同时包含 `Accept: application/json, text/event-stream`。
- **调用 `get_profile` / `change_password` / `reset_auth_token` 返回 `JWT required`**：说明使用的是静态管理员 `X-Token`（无用户名上下文）；请改用通过 `POST /api/login` 签发的 `Bearer JWT`。
- **`tools/list` 看不到写工具**：检查 `end_node.mcp.read_only` 是否为 `false`，且使用的不是 `normal` 普通用户 JWT。
- **`tools/list` 看不到 `get_node_groups` / `set_node_groups`**：这两个工具仅在开启集群用户同步（`cluster_user.enabled: true`）时注册。
