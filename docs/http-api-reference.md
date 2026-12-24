# v2raymg HTTP API Reference

> 更新时间: 2026-12-24 (v13 - 三层聚合带宽限速：user -> inbound -> node，Migration v25 `bandwidth_limits`、新增 `/api/node/:name/bandwidth` 与 `/api/inbounds/bandwidth`、扩展 `fast_add_inbound`/`inbounds`/`inbound`/`status`)
> 基于 `pkg/http/init.go`、`pkg/http/metric_handler.go`、`pkg/http/mcp.go` 及全部 Handler 源码生成

## 技术栈

- **框架**: Gin
- **认证**: JWT Bearer Token + X-Token（向后兼容）
- **架构**: 去中心化对等集群模式（Peer-to-Peer End Node），HTTP Handler → RPC Client → Node gRPC Server
- **AI 接入**: 内嵌 Stateless Streamable HTTP MCP Server（`/mcp`），与 HTTP 接口共享统一 `Endpoint[Req, Resp]` 执行抽象

---

## 认证机制

### 1. JWT Bearer Token（推荐）

通过 `/api/login` 获取 JWT，后续请求在 Header 中携带：

```http
Authorization: Bearer <jwt-token>
```

JWT 中包含 `username` 和 `role`（`admin` 或 `normal`），决定接口权限。

### 2. X-Token（管理员直通）

使用配置文件中的 `end_node.http_token`（v2.10+ 留空时自动生成并持久化到 `local_secrets`，仅在首次生成时打印日志），通过 `X-Token` Header 鉴权：

```http
X-Token: <admin-token>
```

X-Token 持有者自动被视为 admin 角色，但 **没有用户上下文**（无 username）。

### 3. 权限等级

| 等级 | 说明 |
|------|------|
| Public | 无需认证 |
| User | 任何已认证用户（JWT 或 X-Token） |
| Admin | admin 角色 JWT 或 X-Token |

---

## target 参数说明

大部分接口支持 `target` 参数，用于指定操作的目标节点（同时接受节点 `name` 或 `node_id`，当集群中存在重名节点 `duplicate_name: true` 时建议传入 `node_id`）：

| 值 | 行为 |
|----|------|
| 空/不传 | **写操作**（增删改、重置、轮换等）默认当前节点；**跨节点读操作**（`GET /api/user`、`GET /api/profile`、`GET /api/inbound`、`GET /api/inbounds`、`GET /api/outbounds`、`GET /api/routing/rules`、`GET /api/containers`、`GET /api/getCerts`、`GET /api/status`、`GET /api/metrics`、`GET /sub`）默认 `"all"` |
| `all` | 所有可用节点 |
| 节点名 / `node_id` | 指定节点 |

---

## API 端点一览

| Method | Path | 权限 | 功能 |
|--------|------|------|------|
| **认证** |
| POST | `/api/login` | Public | 用户登录，获取 JWT |
| POST | `/api/logout` | User | 注销当前 JWT |
| **用户管理** |
| GET | `/api/user` | User | 获取用户列表（admin 看全部，普通用户看自己） |
| GET | `/api/profile` | User | 获取当前用户完整资料 |
| POST | `/api/user` | Admin | 添加用户 |
| PUT | `/api/user` | Admin | 更新用户 |
| DELETE | `/api/user` | Admin | 删除用户 |
| POST | `/api/user/reset` | Admin | 重置用户代理密钥 |
| POST | `/api/user/reset-traffic` | Admin | 重置用户累计持久化流量（节点自治） |
| POST | `/api/user/reset-token` | User | 重置用户 auth token |
| PUT | `/api/user/:name/role` | Admin | 设置用户角色 |
| PUT | `/api/user/:name/bandwidth` | Admin | 设置用户带宽限制 |
| PUT | `/api/user/:name/client-limit` | Admin | 设置用户连接数限制 |
| PUT | `/api/profile/password` | User | 修改密码 |
| POST | `/api/rotateInboundPort` | User | 指定 inbound 端口轮换 |
| POST | `/api/rotateAllPorts` | User | 全部端口轮换 |
| **Inbound 管理** |
| GET | `/api/inbound` | Admin | 获取 inbound 详细配置（跨容器统一 `Detail` 格式，含 `outbound_tag`、`chain_ref`、`upload_bps`/`download_bps`，支持按 `container`/`src_tag` 过滤） |
| POST | `/api/inbound` | Admin | 添加 inbound（raw JSON） |
| POST | `/api/inbound/fast` | Admin | 快速添加 inbound（支持 `direct` / `chain` / 集群内 `chain_target` / 绑定已有 `outbound_tag`、inbound `groups` 与可选 `upload_bps`/`download_bps`，链式创建返回 `outbound_tag`） |
| GET | `/api/inbounds` | Admin | 列出所有 inbound（跨容器，含类型、`groups`、`outbound_tag`、`chain_ref`、`upload_bps`/`download_bps` 与脱敏链式摘要） |
| PUT | `/api/inbounds/groups` | Admin | 动态更新 inbound 允许的用户组（`groups`），免重启生效 |
| PUT | `/api/inbounds/bandwidth` | Admin | 动态设置或移除单 inbound 聚合带宽限速（`upload_bps`/`download_bps`） |
| DELETE | `/api/inbounds` | Admin | 删除 inbound（按容器+名称；支持 `force`、`delete_outbound`、`409 Conflict` 引用保护；默认保留绑定 outbound 及 relay） |
| **Outbound 管理** |
| GET | `/api/outbounds` | Admin | 列出所有 outbound（脱敏摘要，不含原始 `uri`，含 `managed_by`） |
| POST | `/api/outbounds` | Admin | 添加独立 outbound（支持外部 `uri` 或集群内 `chain_target`） |
| PUT | `/api/outbounds/:tag` | Admin | 更新 outbound（支持外部 `uri` 或集群内 `chain_target`，自动级联吊销旧 relay） |
| DELETE | `/api/outbounds/:tag` | Admin | 删除 outbound（仍被活跃入站或启用/禁用路由规则引用时返回 `409 Conflict`；否则删除并级联吊销出口 relay） |
| **路由规则管理** |
| GET | `/api/routing/rules` | Admin | 列出服务端路由规则（含运行期远程规则列表状态） |
| POST | `/api/routing/rules` | Admin | 添加服务端路由规则（`enabled` 默认 `true`，`priority` 默认 `100`） |
| PUT | `/api/routing/rules/:tag` | Admin | 更新服务端路由规则（`enabled` 默认 `true`，`priority` 默认 `100`） |
| DELETE | `/api/routing/rules/:tag` | Admin | 删除服务端路由规则 |
| POST | `/api/routing/rules/refresh` | Admin | 手动刷新远程路由规则列表（支持按 `container`/`tag` 过滤） |
| **证书管理** |
| GET | `/api/getCerts` | Admin | 列出证书 |
| POST | `/api/cert` | Admin | 申请证书 |
| POST | `/api/cert/transfer` | Admin | 传输证书到其他节点 |
| DELETE | `/api/cert` | Admin | 删除证书 |
| **节点 & 集群** |
| GET | `/api/node` | Admin | 获取集群所有节点 |
| GET | `/api/containers` | Admin | 获取节点 container 列表、运行状态及 `supports_chain` 能力（支持 `include_disabled`） |
| PUT | `/api/containers/:type` | Admin | 动态启用/禁用指定 container（持久化至 SQLite `container_states`） |
| GET | `/api/status` | User | 获取节点状态指标（含 `bandwidth_upload_bps`/`bandwidth_download_bps`） |
| PUT | `/api/pingCheck` | Admin | 启用/禁用 ping 检测 |
| GET | `/api/node/:name/groups` | Admin | 获取节点分组（需启用集群同步） |
| PUT | `/api/node/:name/groups` | Admin | 设置节点分组（需启用集群同步） |
| GET | `/api/node/:name/bandwidth` | Admin | 获取单节点聚合带宽限速（单机与集群均注册；不支持 `"all"`） |
| PUT | `/api/node/:name/bandwidth` | Admin | 设置或移除节点聚合带宽限速（支持 `"all"`；单机与集群均注册） |
| **订阅** |
| GET | `/sub` | Public | 获取代理订阅 |
| POST | `/api/sub/once` | User (仅 JWT / 单节点本地) | 为当前用户创建一次性订阅令牌（`ott_...`） |
| GET | `/api/sub/once` | User (仅 JWT / 单节点本地) | 列出当前用户有效的一次性订阅令牌元数据 |
| DELETE | `/api/sub/once/:id` | User (仅 JWT / 单节点本地) | 吊销当前用户指定的一次性订阅令牌 |
| **其他** |
| POST | `/api/update` | Admin | 更新代理二进制版本 |
| POST | `/api/authHysteria2` | Public | Hysteria2 认证回调（含统一分组校验及 `ChainRelay` 专属令牌认证） |
| GET | `/api/metrics` | Admin (仅 X-Token) | Prometheus 监控指标（需开启 `enable_prometheus`；不支持 JWT） |
| GET | `/help/*relativePath` | Public | API 帮助信息 |
| POST/GET/DELETE | `/mcp` | User/Admin | 内嵌无状态 MCP Server（需开启 `end_node.mcp.enabled`） |

---

## 接口详细说明

### 认证

#### POST /api/login - 用户登录

**Request:**
```json
{
  "username": "用户名",
  "password": "密码"
}
```
支持 JSON body 或 form data。

**Response (200):**
```json
{
  "token": "jwt-token-string",
  "expire": 1704067200,
  "role": "normal|admin",
  "username": "用户名"
}
```

**Error:**
- `400` "username and password are required"
- `401` "invalid username or password"

---

#### POST /api/logout - 注销 JWT

将当前 JWT 加入黑名单。仅支持 JWT Bearer 认证，X-Token 不支持。

**Request:** 无 body

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

**Error:**
- `401` "JWT required for /logout"

---

### 用户管理

#### GET /api/user - 获取用户列表

**Query:** `?target=节点名`（省略或为空时默认 `"all"`，支持节点名或 `node_id`）

**Response (200) - Admin 视图:**
```json
{
  "节点名": [
    {
      "name": "user1",
      "auth_token": "token",
      "expire_time": 1704067200,
      "downlink": 12345678,
      "uplink": 87654321,
      "role": "normal",
      "upload_bps": 1000000,
      "download_bps": 500000,
      "max_clients": 5,
      "client_recycle_delay_sec": 60,
      "client_drain_sec": 2,
      "group": "default"
    }
  ]
}
```

**Response (200) - 普通用户视图:**
```json
{
  "节点名": [
    {
      "name": "user1",
      "auth_token": "token",
      "expire_time": 1704067200,
      "downlink": 12345678,
      "uplink": 87654321,
      "role": "normal",
      "traffic_limit": 10737418240,
      "traffic_used_uplink": 1000000,
      "traffic_used_downlink": 2000000,
      "inbounds": [
        {"node": "node1", "tag": "vless-tcp", "container": "xray", "port": 443}
      ]
    }
  ]
}
```

**统一 `group` 访问控制校验说明:**
- **覆盖与继承规则**：当入站 `groups` **非空**时，覆盖节点 `groups` 默认配置（只要用户有效且 `user.group ∈ inbound.groups` 即可访问，即使 `user.group` 不在 `node.groups` 中）；当入站 `groups` **为空（`[]`）**时，继承节点 `groups` 默认可见性。
- **集群模式严格校验与 Fail-Closed**：集群模式下若用户 `group` 为空/纯空白始终直接拒绝（Fail-Closed）并输出警告日志；当入站继承节点 `groups` 时，节点 `groups` 为空同样严格 Fail-Closed（必须非空且 `user.group ∈ node.groups`）。单机模式下空 `inbound.groups` 对活跃用户放行，非空时要求 `user.group` 非空且包含在 `inbound.groups` 中。
- 普通用户视图（需 JWT 认证；`X-Token` 为 admin 角色，返回 Admin 视图）中 `inbounds` 仅返回通过上述访问控制校验并已分配 Forward 端口的入站；若用户在某个节点上没有任何可用入站，响应中会省略该节点；管理员控制面可通过 `GET /api/inbounds` 查看全量入站。

---

#### GET /api/profile - 获取当前用户资料

**Query:** `?target=节点名`（省略或为空时默认 `"all"`）

需要 JWT 认证（使用 `X-Token` 请求无用户上下文，返回 `401 "JWT required"`）。所有角色返回完整资料（含 `inbounds`、流量详情），格式同上面的普通用户视图；其中 `inbounds` 同样受统一分组规则过滤（非空入站 `groups` 覆盖节点 `groups`，空入站 `groups` 继承节点 `groups`；集群模式下空 `user.group` 与空 `node.groups` 均 Fail-Closed），若用户在某个节点上已无任何可用入站，响应 map 中会直接省略该节点（全部节点均无入站时返回 `{}`）。

---

#### POST /api/user - 添加用户

**Request:**
```json
{
  "target": "节点名",
  "user": "用户名",
  "pwd": "密码",
  "expire": 1704067200,
  "ttl": 86400,
  "role": "normal|admin",
  "group": "分组名",
  "upload_bps": 1000000,
  "download_bps": 500000,
  "max_clients": 5,
  "client_recycle_delay_sec": 60,
  "client_drain_sec": 2
}
```
- `expire` 和 `ttl` 可选，`ttl` 优先
- `group`（可选）：用户分组，用于入站 `groups`（非空时覆盖）及节点 `groups`（入站未设 `groups` 时继承）权限判定；集群模式下留空回填节点配置的 `default_group`（默认 `"default"`），若未配置 `default_group` 且留空则报错拒绝；单机模式下允许为空（仅可访问未限组入站）
- 其他字段均可选

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### PUT /api/user - 更新用户

**Request:**
```json
{
  "target": "节点名",
  "user": "用户名",
  "pwd": "新密码",
  "expire": 1704067200,
  "ttl": 86400,
  "role": "normal|admin",
  "group": "分组名",
  "upload_bps": 1000000,
  "download_bps": 500000,
  "max_clients": 5,
  "client_recycle_delay_sec": 60,
  "client_drain_sec": 2
}
```
- `group`：用户分组（**完全省略或传 `""`** 保持不变；**不可传纯空白**如 `"   "`；传非空值全量更新并即时重算各容器 Forward 端口分配/回收）
- 配额字段（`upload_bps` / `download_bps` / `max_clients` / `client_recycle_delay_sec` / `client_drain_sec`）：`0` 表示保持不变，`-1` 表示取消限制

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### DELETE /api/user - 删除用户

**Request:**
```json
{
  "target": "节点名",
  "user": "用户名"
}
```

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### POST /api/user/reset - 重置用户代理密钥

**Request:**
```json
{
  "target": "节点名",
  "user": "用户名"
}
```

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### POST /api/user/reset-traffic - 重置用户累计流量

清零指定用户在目标节点上的持久化累计流量计数器（`traffic_total_uplink` / `traffic_total_downlink`）。

- **节点自治**：每个目标节点各自清零本地累计值；集群同步不会把流量字段从对端写回本地，所以调用方需要对每个目标节点分别下发（通过 `target`）才能实现全集群重置。
- **精准 drain**：重置时会把 forward 层 counter 锚定进 statsCollector 的 prev 基准，下一轮采集从 0 开始，不会把重置前未采集的流量回灌到新周期。
- 重置前的累计值没有保留快照；如需历史请在外部统计系统（Prometheus / 业务方）侧保留。

**Request:**
```json
{
  "target": "节点名",
  "user": "用户名"
}
```

字段：
- `user`：必填，用户名；为空返回 `400`。
- `target`：可选，语义见 [target 参数说明](#target-参数说明)。

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

**错误码：**
- `400`：`user` 为空或请求体无效。
- `500`：任一目标节点执行失败（本次请求在首个失败处短路，之前已成功重置的节点**不会回滚**；需要逐节点重置以获得 per-node 粒度的成功/失败反馈）。

---

#### POST /api/user/reset-token - 重置 Auth Token

仅支持 JWT 认证。重置调用者自己的 auth token。

**Request:** 无 body

**Response (200):**
```json
{
  "code": 0,
  "msg": "ok",
  "auth_token": "new-token"
}
```

---

#### PUT /api/user/:name/role - 设置用户角色

**Path:** `:name` - 用户名

**Request:**
```json
{
  "role": "admin|normal",
  "target": "节点名"
}
```

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

**Error:**
- `400` "role must be 'admin' or 'normal'"

---

#### PUT /api/user/:name/bandwidth - 设置带宽限制

**Path:** `:name` - 用户名

**Request:**
```json
{
  "upload_bps": 1000000,
  "download_bps": 500000,
  "target": "节点名"
}
```
- 至少设置一个方向
- `0` = 不限制

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### PUT /api/user/:name/client-limit - 设置连接数限制

**Path:** `:name` - 用户名

**Request:**
```json
{
  "max_clients": 3,
  "recycle_delay_sec": 60,
  "drain_sec": 2,
  "target": "节点名"
}
```
- `max_clients` 必填，`0` = 不限制
- 其他字段可选

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### PUT /api/profile/password - 修改密码

仅支持 JWT 认证。

**Request:**
```json
{
  "old_password": "旧密码",
  "new_password": "新密码"
}
```

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

**Error:**
- `400` "old_password and new_password are required"
- `403` "old password is incorrect"

---

#### POST /api/rotateInboundPort - 指定 Inbound 端口轮换

更换指定 container+inbound 的前置转发端口（make-before-break，无中断）。通过 RPC 调用目标节点执行。

**Request:**
```json
{
  "target": "目标节点名（可选，默认本机）",
  "username": "用户名（可选）",
  "container": "xray",
  "inbound": "inbound-tag",
  "port": 0
}
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `target` | string | 否 | 目标节点名，空则默认本机 |
| `username` | string | 视认证方式 | 见下方认证规则 |
| `container` | string | **是** | 容器类型，如 `"xray"`、`"mihomo"`、`"singbox"`、`"hysteria"`、`"snell"` |
| `inbound` | string | **是** | inbound tag |
| `port` | uint32 | 否 | `0` = 随机分配，`>0` = 指定端口 |

**认证规则：**
- **X-Token**：`username` 必填（break-glass admin，无用户上下文）
- **admin JWT**：`username` 可选，不填默认操作自身
- **普通用户 JWT**：只能操作自己的 inbound，指定他人 → `403`

**Response (200):**
```json
{"code": 0, "port": 12345, "msg": "ok"}
```

**业务错误 (HTTP 200, code=300):**
```json
{"code": 300, "port": 0, "msg": "错误描述"}
```
用户不存在、inbound 不存在、forward rule 缺失等业务错误通过 `code=300` 返回，HTTP 状态码仍为 200。

**Error:**
- `400` "container and inbound are required"
- `400` "username required for X-Token requests"
- `403` "only admin can rotate another user's inbound port"
- `502` "no available node"

---

#### POST /api/rotateAllPorts - 全部端口轮换

重置用户所有 inbound 的前置转发端口（逐条 make-before-break，无中断）。通过 RPC 调用目标节点执行。

**Request:**
```json
{
  "target": "目标节点名（可选，默认本机）",
  "username": "用户名（可选）"
}
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `target` | string | 否 | 目标节点名，空则默认本机 |
| `username` | string | 视认证方式 | 见下方认证规则 |

**认证规则：**
- **X-Token**：`username` 必填
- **admin JWT**：`username` 可选，不填默认操作自身
- **普通用户 JWT**：只能操作自己的端口，指定他人 → `403`

**Response (200):**
```json
{
  "code": 0,
  "ports": {"xray:vless-tcp": 23456, "xray:trojan-tls": 34567},
  "msg": "ok"
}
```

**部分成功 (HTTP 200, code=301):**
```json
{
  "code": 301,
  "ports": {"xray:vless-tcp": 23456},
  "msg": "首个失败的错误描述"
}
```
多个 inbound 中部分轮换成功、部分失败时返回 `code=301`，`ports` 包含已成功轮换的 inbound 映射，`msg` 包含首个失败的错误信息。

**全部失败 (HTTP 200, code=300):**
```json
{"code": 300, "msg": "错误描述"}
```
所有 inbound 均轮换失败（如用户不存在、无 forward rule 等），`ports` 为空。

**Error:**
- `400` "username required for X-Token requests"
- `403` "only admin can rotate another user's ports"
- `502` "no available node"

---

### Inbound 管理

#### GET /api/inbound - 获取 Inbound 详细配置

跨全容器（`xray`、`mihomo`、`singbox`、`snell`、`hysteria` 及未来通过 `ContainerMgr` 注册的新容器）查询单个或全部 inbound 的统一结构化详情（`inbound.Detail`）。

**Query:** `?target=节点名&src_tag=inbound-tag&container=all`

| 参数 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名、`node_id` 或 `"all"`（默认 `"all"`） |
| `src_tag` | string | 否 | 可选 inbound tag；省略或留空返回该节点所有匹配 inbound 的 JSON 数组（`[]Detail`）；传入具体 tag 时返回单个 `Detail` JSON 对象 |
| `container` | string | 否 | 可选容器过滤（如 `xray`、`mihomo`、`singbox`、`snell`、`hysteria` 等）；省略、留空或传 `"all"`（不区分大小写）表示不过滤、查询全部容器；通过 `NormalizeContainerType` 归一化（如 `"hysteria2"` 自动映射为 `"hysteria"`、`"sing-box"` 自动映射为 `"singbox"`，无硬编码白名单）。同时指定 `src_tag` 与 `container` 时，若该 inbound 实际属于其他容器，对应节点将报错拒绝（全部目标节点均不匹配时返回 HTTP `500`） |

**Response (200):**
```json
{
  "node1": "{\"container\":\"mihomo\",\"tag\":\"chain-home-sh\",\"protocol\":\"shadowsocks\",\"port\":10001,\"listen_addr\":\"127.0.0.1\",\"transport\":\"tcp\",\"security\":\"none\",\"inbound_type\":\"chain\",\"groups\":[\"home-sh\"],\"remark\":\"SH-Home\",\"chain_protocol\":\"hysteria2\",\"chain_target\":\"sh-home.ddns.example:28443\",\"extensions\":{...},\"native\":{...}}"
}
```
> 注：每个节点的值为序列化的 JSON 字符串（指定 `src_tag` 时为单个 `Detail` 对象，未指定 `src_tag` 时为按 `(container, tag)` 升序排列的 `[]Detail` 数组，无匹配条目时为 `"[]"`）。
> - **旧版兼容与滚动升级**：为兼容 v2.10.2 之前的旧版节点，缺少 `"container"` 字段的单对象或数组元素均视为 `"xray"`。混合集群升级期间，若省略 `src_tag` 扇出请求到尚未升级至 `68465dc` 的旧节点并收到 RPC Code `901`（`inbound with tag() is not exist`），已升级节点仍正常通过 `200` 返回且仅记录失败节点错误日志；若目标全部为旧版节点则返回 `500`。
> - **CLI 对应命令**：交互式 CLI 中可使用 `GetInbound -target <node|all> -src_tag <tag> -container <type>`。

**`Detail` 字段说明:**

| 字段 | 类型 | 说明 |
|------|------|------|
| `container` | string | 所属容器类型（如 `xray`、`mihomo`、`singbox`、`snell`、`hysteria`） |
| `tag` | string | inbound tag（唯一标识） |
| `protocol` | string | 代理协议（`vless`/`vmess`/`trojan`/`shadowsocks`/`snell`/`hysteria2`/`tuic`/`anytls` 等） |
| `port` | uint32 | 容器监听端口 |
| `listen_addr` | string | 容器实际监听地址（通常为 `127.0.0.1`） |
| `transport` | string | 传输层协议（如 `tcp`/`ws`/`grpc`/`xhttp`/`quic`，为空时省略） |
| `security` | string | 安全模式（`none`/`tls`/`reality`，为空时省略） |
| `inbound_type` | string | `"direct"` 或 `"chain"` |
| `groups` | []string | 允许使用该 inbound 的用户组（为空时省略，表示继承 `node.groups`） |
| `remark` | string | 展示备注（为空时省略） |
| `outbound_tag` | string | 仅绑定统一 outbound 池的 `chain` 入站返回；指向目标容器内 `outbounds` 表的出站 tag（`chain_protocol`/`chain_target`/`chain_ref` 由该出站实时丰富） |
| `upload_bps` | int64 | 可选；该 inbound 聚合上行带宽限速（字节/秒；未设置/为 `0` 时省略） |
| `download_bps` | int64 | 可选；该 inbound 聚合下行带宽限速（字节/秒；未设置/为 `0` 时省略） |
| `chain_protocol` | string | 仅 `chain` 入站返回，后端出站协议摘要（统一从绑定 outbound 解析） |
| `chain_target` | string | 仅 `chain` 入站返回，脱敏后的 `host:port` 目标地址（统一从绑定 outbound 解析） |
| `chain_ref` | object | 仅关联集群内 relay 的链式入站返回（所有权已迁移至对应 outbound）：`exit_node_id`、`exit_node_name`、`exit_container`、`exit_inbound_tag`、`relay_id` |
| `extensions` | object | 容器扩展参数深拷贝（已强制剥离 `chain_uri`/`chain_outbound_uri`） |
| `native` | object | 容器原生 JSON 配置快照 |

> **安全边界**：HTTP Admin `GET /api/inbound` 保持原样返回 `Detail` JSON（`native` 中保留节点原始密钥/UUID/私钥等便于管理员排障，但**绝不**暴露原始 `chain_uri`/`chain_outbound_uri` 或 hysteria `traffic_stats_secret`）；通过 MCP 调用 `get_inbound` 时，适配器会自动通过 `MCPSanitize`（`inbound.SanitizeDetailJSONForMCP`）对所有凭据字段脱敏为 `"[REDACTED]"`。

---

#### POST /api/inbound - 添加 Inbound（raw JSON）

**Request:**
```json
{
  "target": "节点名",
  "bound_raw_string": "base64编码的inbound配置JSON",
  "container": "xray"
}
```

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### POST /api/inbound/fast - 快速添加 Inbound

**Request:**
```json
{
  "target": "节点名",
  "tag": "inbound-tag",
  "protocol": "vless",
  "transport": "tcp",
  "domain": "example.com",
  "port": 443,
  "security": "tls",
  "self_signed": false,
  "container": "xray",
  "inbound_type": "direct",
  "chain_uri": "",
  "chain_target": null,
  "outbound_tag": "",
  "groups": [],
  "remark": "",
  "flow": "",
  "skip_cert_verify": false,
  "reality_target": "www.example.com:443",
  "reality_server_names": ["www.example.com"],
  "reality_short_ids": ["0123456789abcdef"],
  "ws_path": "/ws",
  "grpc_service_name": "grpc",
  "http_path": "/",
  "http_host": "example.com",
  "httpupgrade_path": "/",
  "httpupgrade_host": "example.com",
  "xhttp_path": "/xhttp",
  "xhttp_mode": "auto",
  "xhttp_host": "example.com",
  "alpn": "h2,http/1.1",
  "sniffing_enabled": true,
  "extra_params": {
    "tls_min_version": "1.3",
    "tls_reject_unknown_sni": "true"
  }
}
```

**基本字段:**

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名或 `node_id`，空则为本节点 |
| `tag` | string | 否 | inbound 唯一标识，空则自动生成；需匹配 `^[a-zA-Z0-9._-]{1,64}$`，禁止以保留前缀 `__` 开头，并在全容器与持久化存储间全局查重 |
| `protocol` | string | 否 | 入站协议类型，默认 `vless`；支持 `vless` \| `vmess` \| `trojan` \| `ss`/`shadowsocks` \| `hysteria2` \| `tuic` \| `anytls`（后三者仅限 `container: "mihomo"` 或 `"singbox"`） |
| `transport` | string | 否 | 传输层协议，默认 `tcp`（也可用 `stream` 字段，向后兼容；`hysteria2`/`tuic`/`anytls` 留空） |
| `domain` | string | 否 | TLS 证书域名；为空时自动使用自签证书 |
| `port` | int | 否 | 监听端口，0 则随机分配 |
| `security` | string | 否 | 安全类型，默认 `tls`；支持 `tls` \| `reality` \| `xtls` \| `none` |
| `self_signed` | bool | 否 | 是否使用自签证书（仅 TLS） |
| `container` | string | 否 | 容器类型，默认 `xray`；支持 `xray` \| `mihomo` \| `singbox` \| `hysteria` \| `snell`（支持 `"sing-box"` → `"singbox"`、`"hysteria2"` → `"hysteria"` 归一化） |

**链式代理与分组控制字段（Chain Proxy & Inbound Groups）:**

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `inbound_type` | string | 否 | `"direct"`（默认）或 `"chain"`（绑定统一出站池的链式入口）。省略 `inbound_type` 但传入非空 `chain_uri`、`chain_target` 或 `outbound_tag` 时自动归一为 `"chain"` |
| `chain_uri` | string | 条件必填 | 上游代理 URI（一键兼容模式）：`inbound_type="chain"` 时自动在统一 `outbounds` 表中创建 `managed_by="chain_inbound"` 的出站并返回 `outbound_tag`；与 `chain_target`、`outbound_tag` 三选一且互斥，`"direct"` 时禁止传入（违反均返回 `400`）。支持 `vless://`、`vmess://`、`trojan://`、`ss://`、`snell://`、`hysteria2://`/`hy2://`、`tuic://`、`anytls://`、`socks5://`、`http://`/`https://`（受目标容器能力约束） |
| `chain_target` | object | 条件必填 | 集群内出口节点直连入站联动目标 `{ "node", "container", "inbound", "host_override?" }`（Option A 自动在出口节点分配隔离 relay，并在入口统一 `outbounds` 表创建 `managed_by="chain_inbound"` 出站绑定到新入站，返回 `outbound_tag` 与 `chain_ref`）；与 `chain_uri`、`outbound_tag` 互斥，禁止 `"all"`、禁止自环（入口与出口同一节点）、禁止链式嵌套（目标必须为 `direct` 入站） |
| `outbound_tag` | string | 条件必填 | 目标容器内已存在的命名出站 tag（允许多个 `chain` 入站共享复用同一 outbound，包括独立出站与迁移后的托管出站）；与 `chain_uri`、`chain_target` 三选一且互斥，`"direct"` 时禁止传入；需匹配 `ValidateOutboundTag`，不存在返回 `404` |
| `groups` | []string | 否 | 允许访问的用户分组数组（需匹配 `^[a-zA-Z0-9._-]{1,64}$`）。非空时覆盖 `node.groups`（仅要求 `user.group` 在该列表内即可访问）；为空（`[]`）时继承 `node.groups`（集群模式下空 `node.groups` 为 Fail-Closed） |
| `remark` | string | 否 | 可选展示备注；`chain` 入站省略时自动取 `chain_uri` 的 `#fragment`（使用 `outbound_tag` 时取目标出站的 `remark`/URI fragment；使用 `chain_target` 时默认为 `<exit_node>-<exit_inbound>`），仍为空时回退为 `tag` |
| `upload_bps` | int64 | 否 | 可选单 inbound 聚合上行带宽限速（字节/秒，`0` = 不限制；负数返回 `400`） |
| `download_bps` | int64 | 否 | 可选单 inbound 聚合下行带宽限速（字节/秒，`0` = 不限制；负数返回 `400`） |

**`chain_target` 子字段说明（集群内节点联动下游）:**

| 子字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `node` | string | **是** | 出口节点名称或 `node_id`；禁止 `"all"`，存在重名节点时必须传 `node_id`（匹配多个节点返回 `400`），且不能与入口节点相同（自环返回 `400`） |
| `container` | string | **是** | 出口节点容器：`xray` \| `mihomo` \| `singbox` \| `snell` \| `hysteria`（经 `NormalizeContainerType` 归一化，`hysteria2` → `hysteria`，`sing-box` → `singbox`） |
| `inbound` | string | **是** | 出口节点目标 `direct` 入站 tag（如 `xray`/`mihomo` 自建直连入站，或 Mode A 固定 tag `snell-default` / `hysteria-default`）；禁止指向 `chain` 入站（嵌套返回 `400`） |
| `host_override` | string | 否 | 覆盖写入入口节点 `outbound_uri` 的出口连接主机/域名（例如反代/中转入口域名；省略时按出口节点 `proxy_host` → `s.Host` 顺序回退） |

> **CLI 对应命令**：交互式 CLI 中可使用 `FastAddInbound ... -outbound_tag <tag>` 绑定已有出站，或 `-chain_node <node|id> -chain_container <type> -chain_inbound <tag> [-chain_host_override <host>]` 创建集群联动出站与入站（`-chain_uri`、`-outbound_tag` 与 `-chain_*` 互斥；`-inbound_type` 与 `-stream` 默认留空由服务端按链式/协议自动识别，支持 `-self_signed` 或 `-cert_file <path> -key_file <path>` 及 `-extra_params '<compact-json>'`）。

**集群内联动创建示例（入口节点 `node-entry` `mihomo` → 出口节点 `node-exit` `xray` 直连入站）:**
```json
{
  "target": "node-entry",
  "container": "mihomo",
  "protocol": "vless",
  "transport": "tcp",
  "security": "reality",
  "chain_target": {
    "node": "node-exit",
    "container": "xray",
    "inbound": "direct-vless-exit",
    "host_override": "exit.example.com"
  },
  "groups": ["vip-route"]
}
```

**Response (200):**
- 普通 `direct` 请求：`{"code": 0, "msg": "ok"}`
- `chain_uri`（一键兼容）或 `outbound_tag` 单节点请求（非空时返回实际绑定的 `outbound_tag`）：
```json
{
  "code": 0,
  "msg": "ok",
  "outbound_tag": "chain-my-entry"
}
```
- `chain_target` 单入口节点请求（同步返回自动创建并绑定的 `outbound_tag`）：
```json
{
  "code": 0,
  "msg": "ok",
  "tag": "chain-vless-a1b2c3",
  "outbound_tag": "chain-chain-vless-a1b2c3",
  "chain_ref": {
    "exit_node_id": "550e8400-e29b-41d4-a716-446655440000",
    "exit_node_name": "node-exit",
    "exit_container": "xray",
    "exit_inbound_tag": "direct-vless-exit",
    "relay_id": "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
  }
}
```
- `chain_target` 多入口节点请求：`{"code": 0, "msg": "ok", "results": {"<node>": {"tag": "...", "outbound_tag": "...", "chain_ref": {...}}}}`
- **Option A 凭据隔离与无污染**：出口节点容器内不新增任何用户或修改现有直连入站，`chain_relays` 专属 Forward 端口（内部用户名 `__relay:<relay_id>`）不进入 `users`、`/sub`、用户流量统计或 `/api/metrics`；`xray` / `mihomo` / `singbox` / `snell` 复用入站既有共享凭据，`hysteria`（Mode A）额外签发每条 relay 独立的 `auth_token`。`outbound_uri` 与 `auth_token` **绝不**出现在 HTTP/MCP 响应、日志或错误消息中；若入口创建失败会同步执行 `RevokeChainRelay` 回滚（5s 超时保护）。出口容器禁用/重启用及节点进程重启会自动保留原 `bind_port` 恢复 relay。

**Error（`POST /api/inbound/fast`）:**
- `400`：参数不合法，含 `chain_uri`/`chain_target`/`outbound_tag` 互斥冲突、`direct` 入站传 `chain_uri`/`chain_target`/`outbound_tag`、`outbound_tag` 格式非法或容器不支持、 `chain_target.node` 为空/`"all"`/重名歧义、自环、目标容器/入站不存在或 `disabled`、试图嵌套 `chain` 入站、不支持作为下游的协议（如 `xray` 下游仅支持 `vless`/`vmess`/`trojan`/`shadowsocks`/`socks5`/`http`），或非法 `tag`/`groups`
- `404`：指定 `outbound_tag` 在目标容器中不存在
- `502`：入口或出口节点未就绪/未注册集群（`"no available node"` / `"no available exit node"` / gRPC 传输超时或不可达）
- `500`：入口节点创建失败（已触发出口 relay 自动回滚；错误信息经 `SanitizeChainURIError` 脱敏，含 SIP002 `ss://` 与 `vmess://` base64 解码密钥）

**链式代理关键约束与安全策略:**
- **统一 Outbound 池与启动幂等迁移（Stage 2, Migration v23）**：所有 `chain` 入站统一通过 `inbounds.outbound_tag` 引用 `outbounds` 表记录，支持多个链式入站复用同一命名出站（含 `PUT /api/outbounds/:tag` 原地热更新上游并保持所有入站引用不变）；**`ChainRelay` 生命周期所有权已从入站迁至 outbound**。服务启动时会自动幂等迁移历史遗留链式入站：将其 `chain_outbound_uri` / `chain_ref_json` 转存为 `managed_by="chain_inbound"` 的 `outbounds` 记录，回填 `inbounds.outbound_tag` 并清空旧列（`chain_outbound_uri`、`chain_ref_json`）。
- **容器能力矩阵**（可通过 `GET /api/containers` 的 `details[].supports_chain` 查询）：
  - `mihomo`（`supports_chain: true`）：支持 `vless`、`vmess`、`trojan`、`ss`、`snell`（v1..v5，`obfs`/`obfs-host`）、`hysteria2`/`hy2`、`tuic`、`anytls`、`socks5`、`http`/`https` 后端出站；入站同时支持 `vless`/`vmess`/`trojan`/`ss`/`hysteria2`/`tuic`/`anytls`。
  - `singbox`（`supports_chain: true`）：入站支持 `vless`/`vmess`/`trojan`/`ss`（plain 及原生 `shadow-tls` v1–v3 伴生入站）/`hysteria2`/`tuic`/`anytls`（传输支持 `tcp`/`ws`/`grpc`/`httpupgrade`/`h2`，不支持 `xhttp`/`splithttp`；所有 TLS 入站强制 `cert_file`+`key_file`，Reality 仅支持单个 `server_names`，拒绝 `reject_unknown_sni` 与 `reality_min_client_ver`）；链式出站支持 `vless`、`vmess`（拒绝非 `none` `header_type`）、`trojan`（不支持 `flow`）、`ss`（含 `shadow-tls` 伴生出站+`detour` 及内置 `obfs-local`/`v2ray-plugin`）、`hysteria2`/`hy2`（支持 `salamander`/`gecko` 混淆；`pinSHA256` 仅支持 32 字节 Base64 SPKI，拒绝 hex/证书哈希 pin）、`tuic`、`anytls`、`socks5`、`http`/`https`、`snell`（**仅支持 v4 含 `obfs_mode`/`obfs_host` 与 v6**；v1–v3 与 v5 需改用 `mihomo`）。详见 [singbox-container.md](singbox-container.md)。
  - `xray`（`supports_chain: true`）：支持 `vless`、`vmess`、`trojan`、`ss`（不支持外部 SIP003 plugin）、`socks5`、`http`/`https` 后端出站；**不支持** `snell`/`hysteria2`/`tuic`/`anytls` 出站；且因 Xray 26.2.6+ 移除了 `allowInsecure`、`network: "http"`（`h2`）、`security: "xtls"` 及 legacy XTLS flow，含此类参数的 `chain_uri` 会被直接拒绝，请改用 `mihomo` 容器（或将传输改为 `xhttp`）。
  - `hysteria` / `snell`（`supports_chain: false`）：不支持创建 `chain` 入站作为入口，但完整支持 `groups`、`PUT /api/inbounds/groups`，且均可作为 `chain_target` 的集群内出口直连下游（搭配 `mihomo` 或 `singbox` 作为入口）。
- **Loopback 收口与 Fail-Closed**：`FastAddInbound` 默认监听地址为 `127.0.0.1`；`inbound_type="chain"` 时**强制锁定 `listen` 与 `listen_addr` 均为 `127.0.0.1`**（若 `extra_params` 传入其他监听地址将直接拒绝），用户流量统一经 Forward 层复用既有用户级限速与流量统计。后端断连时严格 Fail-Closed，绝不回落直连。
- **后端地址准入策略（方案 A）**：无条件拦截未指定地址（`0.0.0.0/8`、`::`）、非标准/尾部点号数值 IPv4（如 `127.1`、`2130706433`、`0x7f000001`、`127.0.0.1.`）、多播/广播、链路本地/云元数据段（`169.254.0.0/16`、`fe80::/10`）以及本机管理端口和已分配端口；默认放行公网、Tailscale（`100.64.0.0/10`）、RFC1918 与 IPv6 ULA（`fc00::/7`）；默认拒绝 loopback（`127.0.0.0/8`、`::1`、`localhost`），仅在节点配置显式开启 `end_node.allow_loopback_chain_target: true` 时放行（开启后仍硬拦截管理端口与已分配端口）；域名按原样保留以支持动态 DDNS（Xray 26+ 出站设 `targetStrategy: "AsIs"`）。

**Reality 字段:**

| 字段 | 类型 | 条件 | 说明 |
|------|------|------|------|
| `reality_target` | string | security=reality | 伪装目标，如 `www.example.com:443` |
| `reality_server_names` | []string | 否 | 允许的 SNI 列表，默认取域名 |
| `reality_short_ids` | []string | 否 | short ID 列表，默认自动生成 |

> Reality 密钥对由服务端自动生成，公钥可通过获取 inbound 配置接口查询。

**传输层便捷字段（按需填写）:**

| 字段 | 类型 | 对应传输 | 说明 |
|------|------|----------|------|
| `ws_path` | string | ws | WebSocket 路径，默认 `/ws` |
| `grpc_service_name` | string | grpc | gRPC 服务名，默认 `grpc` |
| `http_path` | string | h2 | HTTP/2 路径，默认 `/` |
| `http_host` | string | h2 | HTTP/2 host，逗号分隔，默认取 `domain` |
| `httpupgrade_path` | string | httpupgrade | HTTPUpgrade 路径，默认 `/` |
| `httpupgrade_host` | string | httpupgrade | HTTPUpgrade Host 头，默认取 `domain` |
| `xhttp_path` | string | xhttp/splithttp | XHTTP 路径，默认 `/` |
| `xhttp_mode` | string | xhttp/splithttp | XHTTP 模式：`auto`/`packet-up`/`stream-one`/`stream-up` |
| `xhttp_host` | string | xhttp/splithttp | XHTTP host，逗号分隔 |
| `alpn` | string | tls | ALPN 协商列表，逗号分隔，如 `h2,http/1.1` |
| `flow` | string | vless | VLESS flow，如 `xtls-rprx-vision`（常配合 Reality 使用） |
| `sniffing_enabled` | bool | 全部 | 启用流量嗅探 |
| `skip_cert_verify` | bool | 全部 | 订阅侧覆盖参数，为 `true` 时客户端配置统一输出 `skip-cert-verify` |

**extra_params（高级参数透传）:**

通过 `extra_params` map 可传递任意参数到 Executor，无需修改 API 定义：

| key | 类型 | 说明 |
|-----|------|------|
| `tls_min_version` | string | TLS 最低版本，如 `1.3` |
| `tls_reject_unknown_sni` | "true"/"false" | 拒绝未知 SNI（`singbox` 不支持） |
| `ocsp_stapling` | string(int) | OCSP 装订间隔秒数 |
| `sniffing_dest_override` | string | 嗅探目标覆盖，逗号分隔，如 `http,tls,quic` |
| `sniffing_route_only` | "true"/"false" | 仅路由不替换目标 |
| `uuid` | string | VLESS/VMess UUID（默认自动生成） |
| `flow` | string | VLESS flow，如 `xtls-rprx-vision` |
| `method` / `cipher` | string | Shadowsocks 入站加密方式（全容器仅支持 SS-2022：`2022-blake3-aes-128-gcm` / `2022-blake3-aes-256-gcm` / `2022-blake3-chacha20-poly1305`，默认 `2022-blake3-aes-256-gcm`；`password` 须为对应 16B/32B 标准 base64 密钥，留空自动生成；传统 AEAD 加密方式仅允许用于外部 `chain_uri` 出站） |
| `password` | string | Trojan/Shadowsocks 密码 |
| `udp` | "true"/"false" | Shadowsocks UDP 开关，默认 `true` |
| `utls_fingerprint` | string | Reality 客户端 fingerprint，如 `chrome` |
| `skip_cert_verify` | "true"/"false" | 订阅侧跳过证书校验提示 |
| `cert_file` / `certificateFile` | string | TLS 证书文件路径（需与 `key_file`/`keyFile` 成对提供；提供后跳过 ACME 申请） |
| `key_file` / `keyFile` | string | TLS 私钥文件路径（需与 `cert_file`/`certificateFile` 成对提供） |
| `certificate` / `key` | string | 内联 PEM 证书与私钥内容（成对提供时跳过 ACME 申请） |

**Shadowsocks 插件便捷字段**（`mihomo` / `singbox` container 接入）:

| 字段 | 类型 | 说明 |
|------|------|------|
| `plugin` | string | `obfs` / `v2ray-plugin` / `shadow-tls` |
| `plugin_mode` | string | obfs: `http`/`tls`；v2ray-plugin: `websocket`/`quic` |
| `plugin_host` | string | obfs/v2ray-plugin/shadow-tls 的目标 host |
| `plugin_path` | string | v2ray-plugin path |
| `plugin_tls` | bool | v2ray-plugin TLS 开关 |
| `plugin_password` | string | shadow-tls 密码 |
| `plugin_version` | string | shadow-tls 版本（`mihomo`：`2`/`3`；`singbox`：`1`/`2`/`3`，默认 `3`） |

> - `mihomo`：`shadow-tls` 不会下发到 mihomo SS listener，服务端跑 plain SS，shadow-tls 信息写入订阅 Extensions；`obfs` / `v2ray-plugin` 原生支持。
> - `singbox`：原生支持 `shadow-tls`（v1–v3 伴生 `shadowtls` 入站 + `detour` 到无端口 `shadowsocks` 入站 `tag__ss`，`plugin_host` 必填且 v2/v3 必填 `plugin_password`）；因 `sing-box` `shadowsocks` inbound 无 `plugin` 字段，入站侧拒绝 `obfs`/`obfs-local`/`simple-obfs`/`v2ray-plugin`/`kcptun`。

**Hysteria2 便捷字段**（`mihomo` / `singbox` container 接入）:

| 字段 | 类型 | 说明 |
|------|------|------|
| `obfs` | string | 当前仅支持 `salamander`；空值代表不开 obfs |
| `obfs_password` | string | obfs=salamander 时必填 |
| `up` | string | 上行带宽宣告，如 `50 Mbps`（`mihomo` 原样字符串；`singbox` 换算为整数 `up_mbps` ≥ 1） |
| `down` | string | 下行带宽宣告，如 `100 Mbps`（`singbox` 换算为整数 `down_mbps` ≥ 1） |
| `masquerade` | string | 服务端伪装，URL（`http(s)://...`）/ `file:/path`（或 `file://...`）/ `proxy:http(s)://...`；**仅服务端**,不下发到客户端配置 |
| `ignore_client_bandwidth` | bool | 服务端忽略客户端宣告的 up/down,使用 BBR 拥塞控制；可与 up/down 共存 |

> Hysteria2 是 QUIC over UDP；`mihomo` 与 `singbox` 容器创建 hy2 inbound 时 forward 层均自动使用 UDP 转发规则（其它除 `tuic` 外的协议保持 TCP 默认）。证书与 vless/vmess/trojan 共用 `cert_file`/`key_file`/`certificate`/`key`/`domain`/`self_signed` 来源（`mihomo` 映射为 `certificate`/`private-key`，`singbox` 映射为 `certificate_path`/`key_path`）。
>
> Hysteria2 的标准 `hysteria2://` URI 仅携带 `obfs`/`obfs-password`/`sni`/`insecure`/`pinSHA256`；`up`/`down`/`masquerade` 不在 URI 标准中,通过订阅 Extensions 透传到客户端 Clash 配置。

**TUIC 便捷字段**（`mihomo` / `singbox` container 接入）:

| 字段 | 类型 | 说明 |
|------|------|------|
| `congestion_controller` | string | 拥塞控制算法：`bbr` \| `cubic` \| `new_reno` |
| `udp_relay_mode` | string | UDP 中继模式：`native` \| `quic`（服务端透传订阅，`singbox`/`mihomo` listener 由客户端控制） |
| `zero_rtt_handshake` | bool | 开启 0-RTT 握手（`singbox` 同时写入服务端 `zero_rtt_handshake` 与客户端 `reduce-rtt`；`mihomo` 仅客户端 hint） |
| `heartbeat_interval` | string | 心跳间隔，如 `"10s"` 或纯毫秒数（`singbox` 写入服务端 `heartbeat` 并透传订阅；`mihomo` 仅客户端 hint） |
| `disable_sni` | bool | 客户端侧提示参数，关闭 SNI |

**AnyTLS 便捷字段**（`mihomo` / `singbox` container 接入）:

| 字段 | 类型 | 说明 |
|------|------|------|
| `padding_scheme` | string | 服务端内联 padding scheme 文本（仅服务端；`singbox` 按行拆分为 `[]string`） |
| `idle_session_check_interval_seconds` | int | 客户端侧空闲会话检测间隔秒数（`0` 使用运行时默认值） |
| `idle_session_timeout_seconds` | int | 客户端侧空闲会话超时秒数（`0` 使用运行时默认值） |
| `min_idle_session` | int | 客户端侧最小空闲会话数（`0` 使用运行时默认值） |

**Protocol:** `vless` | `vmess` | `trojan` | `ss` / `shadowsocks` | `hysteria2` | `tuic` | `anytls`

**Transport:** `tcp` | `ws` | `h2`（`http` 自动 normalize 为 `h2`）| `grpc` | `httpupgrade` | `xhttp` | `splithttp`（Hysteria2 / TUIC 是 QUIC 固定，AnyTLS 是 TCP 原生，三者无需填写 transport 字段）

> 注意:`mihomo` 与 `singbox` container 的 FastAdd 支持范围按各自内核能力收窄。HTTP 层接受的 transport 是跨 container 的全集,具体组合以表格为准。

**支持的协议组合:**

| 协议 | 传输 | 安全 | 备注 |
|------|------|------|------|
| VLESS(mihomo) | tcp, ws, grpc, xhttp/splithttp | none, tls, reality | |
| VMess(mihomo) | tcp, ws, grpc | none, tls, reality | |
| Trojan(mihomo) | tcp, ws, grpc | tls, reality | TLS 必填 cert；reality 必填 server_names + short_ids |
| Shadowsocks(mihomo) | tcp | none | 默认 cipher `2022-blake3-aes-256-gcm`；可选 obfs / v2ray-plugin / shadow-tls 插件 |
| Hysteria2(mihomo) | QUIC(固定,不接受 transport 字段) | tls(reality / none 拒绝) | 必填 cert；可选 obfs=salamander、up/down 带宽宣告、ignore_client_bandwidth、masquerade(server-only) |
| TUIC(mihomo) | QUIC(固定,不接受 transport 字段) | tls | 必填 cert；Forward 层走 UDP；可选 `congestion_controller` / `udp_relay_mode` 及客户端侧 hints |
| AnyTLS(mihomo) | TCP(原生,无需 transport 字段) | tls | 必填 cert；可选 `padding_scheme`(server-only) 及客户端侧空闲会话参数 |
| VLESS(singbox) | tcp, ws, grpc, httpupgrade, h2 | none, tls, reality | TLS 必填 `cert_file`+`key_file`；Reality 仅单 `server_names`；不支持 `xhttp`/`splithttp`、非 `none` `decryption`、`xtls`、`reject_unknown_sni`/`reality_min_client_ver`；`flow=xtls-rprx-vision` 仅限 `tcp`+`tls`/`reality` |
| VMess(singbox) | tcp, ws, grpc, httpupgrade, h2 | none, tls, reality | TLS 必填 `cert_file`+`key_file`；Reality 仅单 `server_names`；不支持 `xhttp`/`splithttp`、`xtls`、`reject_unknown_sni`/`reality_min_client_ver` |
| Trojan(singbox) | tcp, ws, grpc, httpupgrade, h2 | tls, reality | 需 `tls`（必填 `cert_file`+`key_file`）或 `reality`（单 `server_names`）；不支持 `xhttp`/`splithttp`、`flow`、`reject_unknown_sni`/`reality_min_client_ver` |
| Shadowsocks(singbox) | tcp | none | 支持 AEAD 与 `2022-blake3-*`；原生支持 `shadow-tls`（v1–v3 伴生入站，内部 `<tag>__ss` 仅绑 `127.0.0.1` TCP），拒绝其他 SIP003 入站插件 |
| Hysteria2(singbox) | QUIC(固定,不接受 transport 字段) | tls(reality / none 拒绝) | 必填 cert；Forward 层走 UDP；支持 `obfs=salamander`、整数 Mbps `up`/`down`、`ignore_client_bandwidth`、`masquerade` |
| TUIC(singbox) | QUIC(固定,不接受 transport 字段) | tls | 必填 cert；Forward 层走 UDP；支持 `congestion_controller`/`zero_rtt_handshake`/`heartbeat_interval` 及客户端侧 hints |
| AnyTLS(singbox) | TCP(原生,无需 transport 字段) | tls | 必填 cert；支持多行 `padding_scheme` 及客户端侧空闲会话参数 |
| Xray | 见 xray 协议矩阵 | 见 xray 协议矩阵 | `inbound_type="chain"` 时仅支持 `vless`/`vmess`/`trojan`/`ss`(无外部插件)/`socks5`/`http` 出站 |

Trojan+TLS 需要提供证书来源(`cert_file/key_file`、`certificate/key`、`domain` 或 `self_signed`)；Trojan+Reality 使用 `reality-config`，不需要也不会由 `FillDefaults` 强制补 TLS 证书。

**示例 - VLESS+XHTTP+Reality:**
```json
{
  "tag": "vless-xhttp-reality",
  "protocol": "vless",
  "transport": "xhttp",
  "security": "reality",
  "reality_target": "www.example.com:443",
  "reality_server_names": ["www.example.com"],
  "xhttp_path": "/xhttp",
  "sniffing_enabled": true
}
```

**示例 - 链式代理（mihomo + VLESS Reality 入口 → Hysteria2 家宽出口 + 分组隔离）:**
```json
{
  "target": "node1",
  "container": "mihomo",
  "tag": "chain-home-sh",
  "protocol": "vless",
  "transport": "tcp",
  "security": "reality",
  "reality_target": "www.microsoft.com:443",
  "reality_server_names": ["www.microsoft.com"],
  "flow": "xtls-rprx-vision",
  "inbound_type": "chain",
  "chain_uri": "hy2://user:pass@sh-home.ddns.example:28443?sni=bing.com&insecure=1&mport=20000-40000#SH-Home",
  "groups": ["home-sh", "internal-vip"]
}
```

**示例 - 链式代理（xray + VLESS Reality 入口 → SOCKS5/VLESS 出口）:**
```json
{
  "target": "node1",
  "container": "xray",
  "tag": "chain-office-socks",
  "protocol": "vless",
  "transport": "tcp",
  "security": "reality",
  "reality_target": "www.microsoft.com:443",
  "reality_server_names": ["www.microsoft.com"],
  "flow": "xtls-rprx-vision",
  "inbound_type": "chain",
  "chain_uri": "socks5://proxyuser:proxypass@100.64.0.12:1080#Office-Exit",
  "groups": ["office"]
}
```

**示例 - VLESS+HTTPUpgrade+TLS（自签）:**
```json
{
  "tag": "vless-httpupgrade",
  "protocol": "vless",
  "transport": "httpupgrade",
  "security": "tls",
  "self_signed": true,
  "httpupgrade_path": "/upgrade",
  "alpn": "http/1.1"
}
```

**示例 - Hysteria2 + 自签 TLS + salamander obfs + 带宽宣告（mihomo container）:**
```json
{
  "tag": "hy2-bundled",
  "protocol": "hysteria2",
  "container": "mihomo",
  "port": 443,
  "self_signed": true,
  "obfs": "salamander",
  "obfs_password": "shh-secret",
  "up": "50 Mbps",
  "down": "100 Mbps",
  "masquerade": "https://www.microsoft.com"
}
```
> Hysteria2 不接受 `transport` 字段（QUIC 固定）；`security` 默认 tls，显式 `reality`/`none` 会被拒绝。

**示例 - Trojan+gRPC+Reality:**
```json
{
  "tag": "trojan-grpc-reality",
  "protocol": "trojan",
  "transport": "grpc",
  "security": "reality",
  "grpc_service_name": "TrojanTunnel",
  "reality_target": "www.microsoft.com:443",
  "reality_server_names": ["www.microsoft.com"],
  "reality_short_ids": ["aabbccddeeff0011"],
  "extra_params": {
    "password": "optional-password",
    "utls_fingerprint": "chrome"
  }
}
```

**示例 - Shadowsocks（mihomo，默认 SIP022 cipher）:**
```json
{
  "tag": "ss-2022",
  "protocol": "shadowsocks",
  "container": "mihomo",
  "port": 8388
}
```
> 不传 `extra_params.cipher` / `extra_params.password` 时，`FillDefaults` 会自动设置 `2022-blake3-aes-256-gcm` cipher 并生成对应的 base64(32 bytes) 密码。

**示例 - Shadowsocks+obfs:**
```json
{
  "tag": "ss-obfs",
  "protocol": "shadowsocks",
  "container": "mihomo",
  "port": 8389,
  "plugin": "obfs",
  "plugin_mode": "http",
  "plugin_host": "cdn.example.com",
  "extra_params": {
    "cipher": "2022-blake3-aes-256-gcm",
    "password": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
  }
}
```

**示例 - Shadowsocks+shadow-tls（仅订阅，server 跑 plain SS）:**
```json
{
  "tag": "ss-stls",
  "protocol": "shadowsocks",
  "container": "mihomo",
  "port": 8390,
  "plugin": "shadow-tls",
  "plugin_host": "www.microsoft.com",
  "plugin_password": "stls-pw",
  "plugin_version": "3",
  "extra_params": {
    "cipher": "2022-blake3-aes-256-gcm",
    "password": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
  }
}
```

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### GET /api/inbounds - 列出所有 Inbound

跨容器（`xray`、`snell`、`hysteria`、`mihomo`、`singbox`）列出全量 inbound 元数据（管理员控制面不受用户分组过滤）。

**Query:** `?target=节点名`（省略或为空时默认 `"all"`，支持节点名或 `node_id`）

**Response (200):**
```json
{
  "node1": [
    {
      "container": "mihomo",
      "name": "chain-home-sh",
      "inbound_type": "chain",
      "groups": ["home-sh", "internal-vip"],
      "remark": "SH-Home",
      "chain_protocol": "hysteria2",
      "chain_target": "sh-home.ddns.example:28443"
    },
    {
      "container": "mihomo",
      "name": "chain-vless-a1b2c3",
      "inbound_type": "chain",
      "remark": "node-exit-direct-vless-exit",
      "chain_protocol": "vless",
      "chain_target": "exit.example.com:31245",
      "chain_ref": {
        "exit_node_id": "550e8400-e29b-41d4-a716-446655440000",
        "exit_node_name": "node-exit",
        "exit_container": "xray",
        "exit_inbound_tag": "direct-vless-exit",
        "relay_id": "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
      }
    },
    {
      "container": "xray",
      "name": "vless-tcp",
      "inbound_type": "direct"
    }
  ]
}
```
> 注：若存在节点但均无返回条目，返回 `[]`。

**字段说明:**

| 字段 | 类型 | 说明 |
|------|------|------|
| `container` | string | 所属容器类型：`xray` \| `snell` \| `hysteria` \| `mihomo` \| `singbox` |
| `name` | string | inbound tag（唯一标识） |
| `inbound_type` | string | `"direct"` 或 `"chain"` |
| `groups` | []string | 允许访问的用户组（为空或未设置时省略，表示继承 `node.groups`） |
| `remark` | string | 展示备注（非空时返回） |
| `outbound_tag` | string | 仅绑定统一 outbound 池的 `chain` 入站返回 |
| `upload_bps` | int64 | 该 inbound 聚合上行带宽限速（字节/秒；未设置/为 `0` 时在 JSON 中省略，与 `GET /api/inbound` 一致；`GET /api/status` 与 `GET /api/node/:name/bandwidth` 始终输出 `0`） |
| `download_bps` | int64 | 该 inbound 聚合下行带宽限速（字节/秒；未设置/为 `0` 时在 JSON 中省略，与 `GET /api/inbound` 一致；`GET /api/status` 与 `GET /api/node/:name/bandwidth` 始终输出 `0`） |
| `chain_protocol` | string | 仅 `chain` 入站返回，后端出站协议摘要（如 `hysteria2`、`snell`、`socks5`，从绑定 outbound 实时解析） |
| `chain_target` | string | 仅 `chain` 入站返回，脱敏后的 `host:port` 目标地址（从绑定 outbound 实时解析） |
| `chain_ref` | object | 仅关联集群内 relay 的链式入站返回（从绑定 outbound 实时解析），包含 `exit_node_id`、`exit_node_name`、`exit_container`、`exit_inbound_tag`、`relay_id` |

> **安全脱敏**：`GET /api/inbounds`（及对应 MCP 工具 `list_inbounds`）绝不返回包含密码、UUID、私钥等凭据的原始 `chain_uri`，仅返回脱敏后的 `chain_protocol` 与 `chain_target`。

---

#### PUT /api/inbounds/groups - 动态更新 Inbound 允许的用户分组

支持跨节点、跨全部 5 个容器（`xray` / `snell` / `hysteria` / `mihomo` / `singbox`）在运行期原子替换指定 inbound 的 `groups`，**不重启代理进程**、不断开仍合法用户的现有连接，并立即持久化到 SQLite 与双向重算 Forward 端口分配/回收。

**Request:**
```json
{
  "target": "node1",
  "container": "mihomo",
  "name": "chain-home-sh",
  "groups": ["home-sh", "internal-vip"]
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名、`node_id` 或 `"all"`（省略时默认本节点） |
| `container` | string | **是** | 所属容器：`xray` \| `snell` \| `hysteria` \| `mihomo` \| `singbox`（经 `NormalizeContainerType` 去空白、小写化并支持 `hysteria2` → `hysteria`、`sing-box` → `singbox`） |
| `name` | string | **是** | inbound tag/名称 |
| `groups` | []string | 否 | 新的入站允许用户组数组（全量替换；非空时覆盖 `node.groups`，传入 `[]` 或省略则清空并继承 `node.groups`，集群模式下空 `node.groups` 为 Fail-Closed）。组名需匹配 `^[a-zA-Z0-9._-]{1,64}$` |

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

**Error:**
- `400` `"container is required"` / `"name is required"` / `"invalid groups: ..."`
- `500` 节点执行失败（如目标容器不存在、指定 inbound tag 不存在或不支持分组更新）
- `502` `"no available node"`

---

#### PUT /api/inbounds/bandwidth - 设置 Inbound 聚合带宽限速

动态设置或移除指定 inbound（含绑定到该出口 inbound 的 `ChainRelay` 流量）的聚合上下行带宽上限，持久化于 SQLite `bandwidth_limits`（Migration v25），无需重启代理容器。单机与集群模式下均无条件注册。

**Request:**
```json
{
  "target": "node1",
  "container": "mihomo",
  "name": "chain-home-sh",
  "upload_bps": 10485760,
  "download_bps": 0
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名、`node_id` 或 `"all"`（省略时默认本节点） |
| `container` | string | **是** | 所属容器（经 `NormalizeContainerType` 归一化） |
| `name` | string | **是** | inbound tag/名称 |
| `upload_bps` | *int64 | 否 | 上行限速（字节/秒）。`upload_bps` 与 `download_bps` 至少提供其一；省略保持不变，`0` 移除限速（映射为 proto `-1`），`>0` 设定限速，负数返回 `400` |
| `download_bps` | *int64 | 否 | 下行限速（字节/秒），语义同 `upload_bps` |

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

**Error:**
- `400` `"container is required"` / `"name is required"` / `"at least one of upload_bps or download_bps required"` / `"upload_bps must be >= 0"` / `"download_bps must be >= 0"`
- `500` 节点执行失败
- `502` `"no available node"`
> **CLI 对应命令**：`SetInboundBandwidth -target <node|all> -container <type> -name <tag> -upload_bps <-1|0|N> -download_bps <-1|0|N>`。

---

#### DELETE /api/inbounds - 删除 Inbound（按容器+名称）

删除指定 inbound；若为绑定了统一 `outbound_tag` 的 `chain` 入站，会仅拆除该入站自身与其路由规则：**默认（`delete_outbound: false`）保留关联 outbound 及其 `ChainRelay`（不级联吊销）**；显式传入 `delete_outbound: true` 时会先原子预检是否仍有其他活跃入站引用该 outbound（若有则返回 `409 Conflict`，且既不删除入站也不删除出站），仅在无其他引用时一并删除该 outbound 并在释放锁后同步 best-effort 级联吊销其 `ChainRelay`。对于尚未绑定 `outbound_tag` 的遗留 `chain_ref` 入站，仍保持删除时级联吊销旧行为。

**Request:**
```json
{
  "target": "节点名",
  "container": "xray|snell|hysteria|mihomo|singbox",
  "name": "inbound-tag",
  "force": false,
  "delete_outbound": false
}
```
- `container` 和 `name` 必填（`container` 经 `NormalizeContainerType` 归一化，支持 `hysteria2` → `hysteria`、`sing-box` → `singbox`，**空串直接拒绝，绝不默认映射到 `xray`**）。
- `delete_outbound`（可选，默认 `false`）：仅对绑定了 `outbound_tag` 的链式入站生效；为 `false` 时保留绑定 outbound 及其 exit relay；为 `true` 时在无其他活跃入站引用该 outbound 的前提下一并删除 outbound 并级联吊销 exit relay。
- **下游引用冲突保护（409 Conflict）**：若目标出口入站正被活跃上游 `chain` 入站或 outbound 引用，默认（`force: false`）返回 `409`（RPC Code `602`）列出引用来源 `source_node:source_tag`（或 `source_node:outbound:<tag>`）；显式传入 `force: true` 可强制删除并吊销本节点关联的 chain relay 规则。若指定 `delete_outbound: true` 但目标入站绑定的 outbound 仍被其他活跃入站引用，同样原子返回 `409`（RPC Code `602`），入站与出站均不会被删除。
- **Mode A 容器特殊语义（`snell` / `hysteria`）**：删除 `snell-default` / `hysteria-default` 不会停止容器进程，而是持久化 `inboundEnabled=false`（Fail-Closed）并拆除所有活跃用户的转发规则；该禁用状态跨进程重启及容器禁用/重新启用周期均保持 Fail-Closed，直至显式重建启用。

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

**Error & 语义说明:**
- `400`：`"container is required"` / `"name is required"`
- `409 Conflict`：
  1. 目标直连入站正被活跃上游链式入站/outbound 引用且未传 `force: true`（RPC Code `602`）；
  2. 传入 `delete_outbound: true` 但绑定的 outbound 仍被其他活跃入站引用（RPC Code `602`，原子拒绝、不删除任何资源）。
- `500`：目标容器或入站不存在等执行失败
- `502`：`"no available node"`
- 注：删除上游 outbound（或带 `delete_outbound: true` 删除唯一引用的上游 `chain` 入站）仅吊销下游对应 `ChainRelay`，**保持出口节点原有直连入站与直连用户继续可用**；出口节点暂时离线时仍返回 `200` 并记录警告日志（不阻断上游本地删除）。
- **CLI 对应命令**：`DeleteInboundByName -target <node|all> -container <type> -tag <tag> [-force] [-delete_outbound]`。

---

### Outbound 管理

独立命名出站（Standalone Outbound）按 `(container, tag)` 唯一标识并持久化于 SQLite `outbounds` 表（Migration v22），在容器配置内部统一使用保留前缀 `__out__:<tag>` 与内建出站及链式入站 `__chain_out__:<tag>` 隔离。当前支持实现 `container.OutboundManager` 的 3 个 Mode B 容器：`xray`、`mihomo`、`singbox`（Mode A 容器 `hysteria`、`snell` 不支持，调用返回 `400`）。

**通用规则与安全脱敏:**
- **`tag` 校验**：必须匹配 `^[a-zA-Z0-9._-]{1,64}$`，禁止以保留前缀 `__` 开头，禁止使用（不区分大小写）保留名：`direct`、`block`、`reject`、`api`、`proxy`、`pass`、`compatible`、`global`。
- **URI 与 `AddressPolicy` 校验**：外部 `uri` 必须通过目标容器的 `ValidateChainURI` 及后端地址准入策略（详见 `POST /api/inbound/fast` 的 `AddressPolicy` 说明）。
- **`chain_target` 规则**：结构体 `{ "node"?, "node_id"?, "container", "inbound", "host_override"? }` 与 `uri` 严格互斥；使用 `chain_target` 时禁止 `target="all"`（返回 `400`）、禁止入口与出口自环、禁止指向非 `direct` 入站、重名节点必须传 `node_id` 消歧；入口创建/更新失败会同步执行 `RevokeChainRelay`（5s 超时保护）回滚新 relay。
- **零凭据暴露**：`OutboundSummary` 与 gRPC `OutboundInfo` **绝不包含**原始 `uri` 或 relay `auth_token`；仅返回脱敏后的 `protocol` 与 `target`（`host:port`），错误消息与日志均经 `SanitizeChainURIError` / `chain.RedactURI` 脱敏。

**`OutboundSummary` 字段说明:**

| 字段 | 类型 | 说明 |
|------|------|------|
| `tag` | string | outbound 唯一标识（容器内唯一） |
| `container` | string | 所属容器：`xray` \| `mihomo` \| `singbox` |
| `protocol` | string | 脱敏摘要提取的出站协议（如 `socks5`、`vless`、`hysteria2`、`snell`） |
| `target` | string | 脱敏后的 `host:port` 目标地址 |
| `remark` | string | 可选展示备注 |
| `chain_ref` | object | 可选；使用 `chain_target` 创建时返回 `{exit_node_id, exit_node_name, exit_container, exit_inbound_tag, relay_id}` |
| `managed_by` | string | 可选；`""` 表示独立管理，`"chain_inbound"` 表示由链式入站创建/迁移的托管出站（同样支持通过 `/api/outbounds` 查看与更新；若仍被活跃入站引用则禁止删除） |
| `created_at` | int64 | 创建时间（Unix 秒；`PUT` 更新时保留） |
| `updated_at` | int64 | 最近更新时间（Unix 秒） |

---

#### GET /api/outbounds - 列出独立 Outbound

**Query:** `?target=节点名&container=all`

| 参数 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名、`node_id` 或 `"all"`（省略或为空时默认 `"all"`） |
| `container` | string | 否 | 可选容器过滤：`""` / `"all"`（查询全部实现 `OutboundManager` 的容器）、`"xray"`、`"mihomo"`、`"singbox"` |

**Response (200):**
```json
{
  "nodes": {
    "node1": [
      {
        "tag": "office-exit",
        "container": "mihomo",
        "protocol": "socks5",
        "target": "100.64.0.12:1080",
        "remark": "office",
        "created_at": 1766320000,
        "updated_at": 1766320000
      },
      {
        "tag": "relay-exit",
        "container": "xray",
        "protocol": "vless",
        "target": "exit.example.com:31245",
        "chain_ref": {
          "exit_node_id": "550e8400-e29b-41d4-a716-446655440000",
          "exit_node_name": "node-exit",
          "exit_container": "xray",
          "exit_inbound_tag": "direct-vless-exit",
          "relay_id": "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
        },
        "created_at": 1766320100,
        "updated_at": 1766320100
      }
    ]
  },
  "failed": {
    "node2": "connection timeout"
  }
}
```
> 绝不返回原始 `uri`。
> **CLI 对应命令**：`ListOutbounds -target <node|all> [-container <xray|mihomo|singbox|all>]`。

**Error:**
- `400`：显式指定了不存在或不支持 `OutboundManager` 的 `container`
- `502`：`"no available node"`
- `500`：全部目标节点查询失败或内部错误

---

#### POST /api/outbounds - 添加独立 Outbound

**Request（外部 URI 示例）:**
```json
{
  "target": "node1",
  "container": "mihomo",
  "tag": "office-exit",
  "uri": "socks5://user:pass@100.64.0.12:1080#office",
  "remark": "office"
}
```

**Request（集群内 `chain_target` 示例）:**
```json
{
  "target": "node-entry",
  "container": "xray",
  "tag": "relay-exit",
  "chain_target": {
    "node": "node-exit",
    "node_id": "",
    "container": "xray",
    "inbound": "direct-vless-exit",
    "host_override": "exit.example.com"
  },
  "remark": "via node-exit"
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名或 `node_id`（省略时默认本节点；传入 `chain_target` 时禁止 `"all"`，否则返回 `400`） |
| `container` | string | **是** | `xray` \| `mihomo` \| `singbox`（支持别名归一化） |
| `tag` | string | **是** | outbound tag（须通过 `ValidateOutboundTag` 校验） |
| `uri` | string | 条件必填 | 上游代理 URI（与 `chain_target` 严格互斥） |
| `chain_target` | object | 条件必填 | `{node?, node_id?, container, inbound, host_override?}`（与 `uri` 严格互斥；不可与 `target="all"` 同用） |
| `remark` | string | 否 | 可选展示备注 |

**Response (200) - 单节点:**
```json
{
  "code": 0,
  "msg": "ok",
  "outbound": {
    "tag": "office-exit",
    "container": "mihomo",
    "protocol": "socks5",
    "target": "100.64.0.12:1080",
    "remark": "office",
    "created_at": 1766320000,
    "updated_at": 1766320000
  }
}
```

**Response (200) - 多节点（仅 `uri` + `target="all"`）:**
```json
{
  "code": 0,
  "msg": "ok",
  "results": {
    "node1": {
      "tag": "office-exit",
      "container": "mihomo",
      "protocol": "socks5",
      "target": "100.64.0.12:1080",
      "remark": "office",
      "created_at": 1766320000,
      "updated_at": 1766320000
    }
  },
  "failed": {
    "node2": "outbound already exists"
  }
}
```
> **CLI 对应命令**：`AddOutbound -target <node|all> -container <type> -tag <tag> (-uri <uri> | -chain_node <node> [-chain_node_id <id>] -chain_container <type> -chain_inbound <tag> [-chain_host_override <host>]) [-remark <text>]`。

**Error:**
- `400`：缺少必填字段、非法 `tag`、`uri` 与 `chain_target` 同时传入或均缺失、`target="all"` 与 `chain_target` 同用、容器不支持 `OutboundManager`、非法 URI 或被 `AddressPolicy` 拦截、出口节点/入站无效或自环/嵌套
- `409`：同容器下 `tag` 已存在（`ErrOutboundExists`）
- `502`：`"no available node"`（或出口节点不可用）
- `500`：全部目标节点失败、持久化或内核应用失败（已触发回滚与脱敏）

---

#### PUT /api/outbounds/:tag - 更新独立 Outbound

原地更新指定 `(container, tag)` 的 outbound（保留 `created_at` 与 `managed_by`）。若原记录关联了 `chain_ref.relay_id` 且新 `relay_id` 不同（例如切换为外部 `uri` 或切换出口），RPC 服务端会在释放锁之后同步 best-effort 级联吊销旧 relay；若更新失败，则会回滚新签发的 relay。

**Path:** `:tag` - outbound tag（调用方需使用 URL path escaping，如 `url.PathEscape(tag)`）

**Request:**
```json
{
  "target": "node1",
  "container": "mihomo",
  "uri": "socks5://user:pass@100.64.0.13:1080#office-v2",
  "remark": "office-v2"
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名或 `node_id`（省略时默认本节点；传入 `chain_target` 时禁止 `"all"`） |
| `container` | string | **是** | `xray` \| `mihomo` \| `singbox` |
| `uri` | string | 条件必填 | 新上游代理 URI（与 `chain_target` 互斥） |
| `chain_target` | object | 条件必填 | 新集群内联动目标 `{node?, node_id?, container, inbound, host_override?}`（与 `uri` 互斥；不可与 `target="all"` 同用） |
| `remark` | string | 否 | 可选展示备注 |

**Response (200) - 单节点:**
```json
{
  "code": 0,
  "msg": "ok",
  "outbound": {
    "tag": "office-exit",
    "container": "mihomo",
    "protocol": "socks5",
    "target": "100.64.0.13:1080",
    "remark": "office-v2",
    "created_at": 1766320000,
    "updated_at": 1766320500
  }
}
```

**Response (200) - 多节点（仅 `uri` + `target="all"`）:**
```json
{
  "code": 0,
  "msg": "ok",
  "results": {
    "node1": { "tag": "office-exit", "container": "mihomo", "protocol": "socks5", "target": "100.64.0.13:1080", "remark": "office-v2", "created_at": 1766320000, "updated_at": 1766320500 }
  },
  "failed": {}
}
```
> **CLI 对应命令**：`UpdateOutbound -target <node|all> -container <type> -tag <tag> (-uri <uri> | -chain_node <node> [-chain_node_id <id>] -chain_container <type> -chain_inbound <tag> [-chain_host_override <host>]) [-remark <text>]`。

**Error:**
- `400`：参数非法、互斥违规、`target="all"` + `chain_target`、容器不支持或 `AddressPolicy` 拦截
- `404`：目标 `(container, tag)` 不存在（`ErrOutboundNotFound`）
- `502`：`"no available node"`
- `500`：全部目标节点失败或运行时/存储更新失败（已触发内核与新 relay 回滚）

---

#### DELETE /api/outbounds/:tag - 删除 Outbound

删除指定 `(container, tag)` 的 outbound。删除前会在 `inboundOpMu` + `WithContainer` 下同时校验实时容器元数据与 `InboundStore.ListByOutbound`；若仍被任何活跃入站引用则返回 `409 Conflict`（RPC Code `602`）列出引用入站 tag，拒绝删除（需先删除引用入站，或对唯一引用的链式入站传入 `delete_outbound: true`）。确认无引用并成功删除后，若该 outbound 关联了 `chain_ref.relay_id`，会在释放锁之后同步 best-effort 级联吊销出口节点上的对应 relay（出口节点暂时离线时仅记录警告，不阻断本地删除）。

**Path:** `:tag` - outbound tag（需 `url.PathEscape(tag)`）

**Query / JSON Body:**
```json
{
  "target": "node1",
  "container": "mihomo"
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名、`node_id` 或 `"all"`（省略时默认本节点） |
| `container` | string | **是** | `xray` \| `mihomo` \| `singbox` |

**Response (200) - 单节点:**
```json
{"code": 0, "msg": "ok"}
```

**Response (200) - 多节点（`target="all"`）:**
```json
{
  "code": 0,
  "msg": "ok",
  "failed": {
    "node2": "outbound not found"
  }
}
```
> **CLI 对应命令**：`DeleteOutbound -target <node|all> -container <type> -tag <tag>`。

**Error:**
- `400`：缺少 `container`/`tag`、非法 `tag` 或容器不支持 `OutboundManager`
- `404`：目标 `(container, tag)` 不存在（`ErrOutboundNotFound`）
- `409`：目标 outbound 仍被一个或多个活跃入站或路由规则（启用或禁用）引用（RPC Code `602`，需先删除引用入站/路由规则）
- `502`：`"no available node"`
- `500`：全部目标节点删除失败或内部错误

---

### Routing Rules 管理

服务端路由规则按 `(container, tag)` 唯一标识并持久化于 SQLite `routing_rules` 表（Migration v24），支持实现 `container.RoutingRuleManager` 的 3 个 Mode B 容器：`xray`、`mihomo`、`singbox`（Mode A 容器 `hysteria`、`snell` 不支持，返回 `400`）。

**通用规则:**
- **`tag` 校验**：匹配 `^[a-zA-Z0-9._-]{1,64}$`，禁止保留前缀 `__`。
- **目标（`outbound_tag`）**：支持 `"direct"`、`"block"` 或目标容器内已存在的命名 outbound（缺失返回 `404`）。
- **入站范围（`inbounds`）**：仅允许绑定 `direct` 入站；引用 `chain` 入站返回 `400`。
- **至少一个匹配条件**：`domain`、`domain_suffix`、`domain_keyword`、`ip_cidr`、`ports`、`network`、`remote_url` 至少提供其一。
- **默认值与零值语义**：`POST`/`PUT` 中 `enabled` 为 `*bool`（省略默认 `true`，显式 `false` 保留），`priority` 为 `*int32`（省略默认 `100`，显式 `0` 保留）。
- **远程规则列表（`remote_url`）**：仅允许 `http://`/`https://`，数据库仅持久化 URL（不存储明文规则体）；拉取复用 `subscription` SSRF 防护与 4 MiB / 50,000 条限制，原子写入 `<db_dir>/routing_cache`（`0600`）作为失败回退，并每 24h 自动按 SHA-256 差量刷新。
- **引用保护**：启用或禁用的路由规则引用某命名 outbound 时，`DELETE /api/outbounds/:tag` 与 `DELETE /api/inbounds`（`delete_outbound=true`）均原子返回 `409 Conflict`。

#### GET /api/routing/rules - 列出服务端路由规则

**Query:** `?target=all&container=all`（`target` 默认 `"all"`，`container` 可选 `""`/`"all"`/`"xray"`/`"mihomo"`/`"singbox"`）

**Response (200):**
```json
{
  "nodes": {
    "node1": [
      {
        "tag": "streaming",
        "container": "xray",
        "priority": 100,
        "enabled": true,
        "outbound_tag": "hk-exit",
        "domain_suffix": ["example.com"],
        "remote_url": "https://example.com/rules.txt",
        "remote_hash": "sha256:...",
        "remote_updated_at": 1766320000,
        "remote_entry_count": 42,
        "created_at": 1766320000,
        "updated_at": 1766320000
      }
    ]
  },
  "failed": {}
}
```
> **CLI 对应命令**：`ListRoutingRules -target <node|all> [-container <xray|mihomo|singbox|all>]`。

#### POST /api/routing/rules - 添加服务端路由规则

**Request:**
```json
{
  "target": "node1",
  "container": "xray",
  "tag": "streaming",
  "priority": 100,
  "enabled": true,
  "outbound_tag": "hk-exit",
  "inbounds": ["vless-direct"],
  "domain": ["exact.example.com"],
  "domain_suffix": ["example.com"],
  "domain_keyword": ["stream"],
  "ip_cidr": ["203.0.113.0/24"],
  "ports": ["443", "8000-8080"],
  "network": "tcp",
  "remote_url": "https://example.com/rules.txt",
  "remark": "route streaming via HK"
}
```
> 单节点返回 `{"code":0,"msg":"ok","rule":{...}}`；多节点（`target="all"`）返回 `{"code":0,"msg":"ok","results":{...},"failed":{...}}`。
> **错误码**：`400` 参数非法 / Mode A 不支持 / 引用 `chain` 入站；`404` 命名 `outbound_tag` 不存在；`409` 同容器下 `tag` 已存在；`502` 无可用节点；`500` 内部错误。
> **CLI 对应命令**：`AddRoutingRule -target <node|all> -container <type> -tag <tag> -outbound_tag <target> [-priority 100] [-enabled true|false] ...`。

#### PUT /api/routing/rules/:tag - 更新服务端路由规则

Path `:tag` 覆盖 body 中的 `tag`；请求字段、默认值、返回结构与错误码同 `POST /api/routing/rules`（规则不存在返回 `404`）。
> **CLI 对应命令**：`UpdateRoutingRule -target <node|all> -container <type> -tag <tag> -outbound_tag <target> ...`。

#### DELETE /api/routing/rules/:tag - 删除服务端路由规则

支持 query `?target=<node>&container=<type>`（允许空 body）或 JSON body。
> **CLI 对应命令**：`DeleteRoutingRule -target <node|all> -container <type> -tag <tag>`。

#### POST /api/routing/rules/refresh - 手动刷新远程路由规则

可选 body：`{"target":"","container":"","tag":""}`（允许空 body；`target` 默认本节点，`container` 默认全部支持路由的容器，`tag` 为空时刷新全部远程规则）。
> 单节点返回 `{"code":0,"msg":"ok","changed":true}`；多节点返回 `{"code":0,"msg":"ok","results":{"node1":true},"failed":{}}`。
> **CLI 对应命令**：`RefreshRoutingRules [-target <node|all>] [-container <type>] [-tag <tag>]`。

---

### 证书管理

#### GET /api/getCerts - 列出证书

**Query:** `?target=节点名`（省略或为空时默认 `"all"`）

**Response (200):**
```json
{
  "节点名": [
    {
      "domain": "domain1.com",
      "key_file": "/path/to/domain1.com.key",
      "cert_file": "/path/to/domain1.com.crt",
      "expire_time": "2027-01-01T00:00:00Z"
    }
  ]
}
```
> 每个节点返回 `Cert` 对象数组，字段为 `domain`、`key_file`、`cert_file`、`expire_time`（RFC3339 格式）。

---

#### POST /api/cert - 申请证书

**Request:**
```json
{
  "target": "节点名",
  "domain": "example.com"
}
```

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### POST /api/cert/transfer - 传输证书

将本地证书传输到目标节点（不含本节点）。

**Request:**
```json
{
  "target": "目标节点名",
  "domain": "example.com"
}
```

**Response (200):**
传输结果 JSON（包含各节点状态）

**Error:**
- `404`：本机未找到对应域名证书
- `500`：全部目标节点传输失败（不再静默返回 `200 {}`）或读取本地证书失败
- `502`：`"no available node"`（排除本机后无可用目标节点）

---

#### DELETE /api/cert - 删除证书

删除指定域名的证书文件（.crt, .key, .json, .meta.json）。

**Request:**
```json
{
  "target": "节点名",
  "domain": "example.com"
}
```
- `domain` 必填

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

### 节点 & 集群

#### GET /api/node - 获取集群节点列表

**Response (200):**
```json
[
  {
    "name": "node1",
    "host": "192.168.1.1",
    "port": 62789,
    "node_id": "7f3a1c2e-...",
    "duplicate_name": false,
    "groups": ["default", "hk"]
  }
]
```

- `node_id`（2.8 新增）是节点的真实身份：首次启动随机生成并持久化在该节点本地 DB，**不可配置**。
  它跨改名、换 host、换端口保持不变，集群目录就是按它索引的。为空表示该节点尚未与我们完成过
  一次交互（例如刚从配置读入的 `static_nodes` 种子），或对端版本低于 2.8。
- `duplicate_name`（2.8 新增）为 true 表示另有条目使用了同一个 `name`。目录改为按身份索引后，
  重名节点不再互相拒绝注册而是共存，因此 `?target=<name>` 在这种情况下是有歧义的 ——
  所有接受 `target` 的接口都同时接受 `node_id`，可用它精确指定。
- `cluster_name` 字段已于 2026-07 随 cluster name 一并移除。

---

#### GET /api/containers - 获取节点 Container 列表与状态详情

**Query:** `?target=节点名&include_disabled=false`

| 参数 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名、`node_id` 或 `"all"`（省略或为空时默认 `"all"`） |
| `include_disabled` | bool | 否 | 是否在 `details` 中包含已禁用或已注册但未加载的 container（默认 `false`） |

通过 gRPC 并发查询目标节点的 container 列表、运行状态与链式出站支持能力。`nodes.<node>` **始终仅返回当前已启用**的 container 类型字符串列表（保持向后兼容），完整状态与禁用项通过 `details.<node>[]` 返回。

**Response (200):**
```json
{
  "nodes": {
    "node1": ["xray", "mihomo", "hysteria"],
    "node2": ["xray"]
  },
  "failed": {
    "node3": "connection timeout"
  },
  "details": {
    "node1": [
      {"type": "xray", "supports_chain": true, "enabled": true, "state": "running", "version": "26.2.6", "source": "config"},
      {"type": "mihomo", "supports_chain": true, "enabled": true, "state": "running", "version": "v1.19.18", "source": "runtime"},
      {"type": "hysteria", "supports_chain": false, "enabled": true, "state": "running", "version": "v2.7.1", "source": "config"}
    ],
    "node2": [
      {"type": "xray", "supports_chain": true, "enabled": true, "state": "running", "version": "26.2.6", "source": "config"},
      {"type": "mihomo", "supports_chain": true, "enabled": false, "state": "disabled", "source": "runtime"}
    ]
  }
}
```
- `details[].supports_chain`（bool）：标识该容器是否实现 `ChainCapable` 接口、可作为 `POST /api/inbound/fast` 中 `inbound_type="chain"` 的宿主容器（对不支持或未返回能力明细的旧版节点，`details` 可能省略对应条目）。
- `details[].enabled`（bool）：当前是否启用。
- `details[].state`（string，可选）：运行态（如 `"running"`、`"starting"`、`"stopped"`、`"disabled"`；其中 `hysteria` 异步等待证书时呈 `"starting"`，终态启动失败会回落为 `"stopped"` 并释放已建 UDP 转发规则）。
- `details[].version`（string，可选）：已加载容器二进制版本。
- `details[].source`（string，可选）：当前生效状态来源（`"config"` / `"runtime"` / `"default"`）。
- **CLI 对应命令**：交互式 CLI 中可使用 `ListContainers -target <node|all> [-include_disabled]`。

---

#### PUT /api/containers/:type - 动态启用或禁用 Container

> **配置废弃提示**：在节点配置文件 `containers:` 段中配置或开关容器已标记废弃，仅保留用于首次升级引导迁移（写入 SQLite `container_states`）。持久化后 SQLite `container_states` 在重启时优先于配置文件；推荐统一通过本接口动态管理容器启停。

**Path:** `:type` - 容器类型（如 `xray`、`mihomo`、`singbox`、`hysteria`、`hysteria2`、`snell` 等；`hysteria2` 自动归一化为 `hysteria`，`sing-box` 自动归一化为 `singbox`）

**Request（禁用示例）:**
```json
{
  "target": "节点名",
  "enabled": false
}
```

**Request（启用并携带安全配置覆盖示例）:**
```json
{
  "target": "节点名",
  "enabled": true,
  "config": {
    "port": 16161
  }
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `target` | string | 否 | 目标节点名、`node_id` 或 `"all"`（省略时默认本节点） |
| `enabled` | bool | **是** | `true` 启用并启动容器；`false` 停用并挂起转发（缺失或为 `null` 返回 `400`） |
| `config` | object | 否 | 可选容器配置覆盖（仅允许在 `enabled: true` 且容器当前未启用时传入；`enabled: false` 时传入非空 `config` 返回 `400`，空 `{}` 等同未传）。安全与校验限制：<br>1. 递归禁止（不区分大小写）设置受限路径/文件键 `binary_path`、`config_file`、`config_file_path`、`data_dir`、`cert_file`、`key_file`，命中将由节点拒绝（Code `601`）；<br>2. 端口字段（`port`/`grpc_port`/`traffic_stats_port`）必须为整数且不超过 `65535`（`hysteria` 额外拒绝 `< 0`，仅 `0` 保留默认）；<br>3. `mihomo` 若将 `external_controller` 绑定到非环回地址，必须同时提供非空 `secret` |

**行为说明:**
- **禁用（`enabled: false`）**：先将禁用状态持久化至 SQLite `container_states`（Fail-Closed），再停止容器进程、通过无损挂起摘除该容器下活跃用户的 Forward 规则并释放内存 `BindPorts`（**保留持久化 inbound 与用户 `PortMappings`**），同时回收容器后台订阅/goroutine。
- **启用（`enabled: true`）**：校验 `config` 不含受限键并保留预声明管理端口与固定/持久化入站端口不冲突后实例化、启动并恢复全部持久化 inbound，用户自动取回禁用前相同的 Forward 端口。对已启用容器再次调用 `enabled: true`（不带 `config`）幂等返回当前状态且不重启。
- **CLI 对应命令**：交互式 CLI 中可使用 `SetContainerEnabled -target <node> -container <type> -enabled <true|false> [-config '{"port":16161}']`。

**Response (200):**
```json
{
  "nodes": {
    "node1": {
      "type": "mihomo",
      "supports_chain": true,
      "enabled": false,
      "state": "disabled",
      "source": "runtime"
    }
  },
  "failed": {}
}
```
> **集群部分失败与滚动升级说明**：多节点请求中若部分节点失败（含尚未完成集群双向注册的节点记为 `"node not registered with cluster yet"`，或尚未升级至 `9908e2e` 的旧节点返回 gRPC `Unimplemented`），仍返回 `200` 并在 `nodes` / `failed` 中分别返回；若全部目标节点失败（含全部未注册或全部旧版本不支持）则返回 `500`（不会静默返回 `200 {"nodes":{},"failed":{}}`）；无可用节点返回 `502`。

**Error:**
- `400` `"container type is required"` / `"enabled is required"` / `"config is only supported when enabled is true"`
- `500` 全部目标节点执行失败（如未知容器、端口冲突、传入受限键或非法配置、启用中传 `config`、或目标节点尚未完成集群注册）
- `502` `"no available node"`

---

#### GET /api/status - 获取节点状态

**Query:** `?target=节点名`（省略或为空时默认 `"all"`）

**Response (200):**
```json
{
  "nodes": [
    {
      "node_name": "node1",
      "cluster_user_enabled": true,
      "mem_total": 8589934592,
      "mem_used": 2147483648,
      "mem_available": 6442450944,
      "num_goroutine": 150,
      "cpu_percent": 25.5,
      "net_rx_bytes": 1000000000,
      "net_tx_bytes": 2000000000,
      "tcp_connections": 1500,
      "net_rx_speed": 10485760.0,
      "net_tx_speed": 20971520.0,
      "version": "v1.0.0",
      "bandwidth_upload_bps": 50000000,
      "bandwidth_download_bps": 100000000
    }
  ],
  "failed": {
    "node2": "connection timeout"
  }
}
```

---

#### PUT /api/pingCheck - 设置 Ping 检测

> 支持运行期动态启停 ICMP/TCP Ping 探测（节点启动时默认开启，由 `end_node.ping.enable_icmp_ping` / `end_node.ping.enable_tcp_ping` 控制；设为 `false` 停止探测时会清空已缓存的 Ping 指标）。

**Request:**
```json
{
  "target": "节点名",
  "enable_ping_check": true
}
```

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### GET /api/node/:name/groups - 获取节点分组

> 仅在启用集群同步时可用

**Path:** `:name` - 节点名

**Response (200):**
```json
{
  "groups": ["default", "hk", "sg"]
}
```

---

#### PUT /api/node/:name/groups - 设置节点分组

> 仅在启用集群同步时可用

**Path:** `:name` - 节点名

**Request:**
```json
{
  "groups": ["default", "hk", "sg"]
}
```
- 传入 `[]` 会保留空分组列表（集群模式下该节点对继承 `node.groups` 的入站严格 Fail-Closed，不会自动回退为 `["default"]`）。

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### GET /api/node/:name/bandwidth - 获取节点聚合带宽限速

> 单机与集群模式均无条件注册。为避免与 `/api/node/:name/groups` 的 Gin radix 树冲突，路径必须包含 `:name`。

**Path:** `:name` - 目标节点名或 `node_id`（**不支持 `"all"`**；查询全部节点请使用 `GET /api/status?target=all`）

**Response (200):**
```json
{
  "upload_bps": 50000000,
  "download_bps": 100000000
}
```
> `0` 表示不限制。

**Error:**
- `400` `:name` 为空、为 `"all"`，或重名节点匹配多个条目（需改传 `node_id`）
- `500` 节点 RPC 调用失败
- `502` `"no available node"`
> **CLI 对应命令**：`GetNodeBandwidth -name <node|node_id>`。

---

#### PUT /api/node/:name/bandwidth - 设置节点聚合带宽限速

> 单机与集群模式均无条件注册。节点级限速同时约束普通用户与 `ChainRelay` 经 forward 层转发的聚合流量。

**Path:** `:name` - 目标节点名、`node_id` 或 `"all"`

**Request:**
```json
{
  "upload_bps": 50000000,
  "download_bps": 0
}
```
- `upload_bps` 与 `download_bps` 至少提供其一；省略保持不变，`0` 移除限速（映射为 proto `-1`），`>0` 设定限速，负数返回 `400`。

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

**Error:**
- `400` `:name` 为空、两字段均省略，或任一字段 `< 0`
- `500` 节点 RPC 调用失败
- `502` `"no available node"`
> **CLI 对应命令**：`SetNodeBandwidth -name <node|node_id|all> -upload_bps <-1|0|N> -download_bps <-1|0|N>`。

---

### 订阅

#### GET /sub - 获取代理订阅

**Query 参数:**

| 参数 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `user` | string | 是* | 用户名 |
| `pwd` | string | 是* | 密码 |
| `token` | string | 是* | 普通用户 `auth_token` 或节点本地一次性 `ott_...` 令牌（与 `user`+`pwd` 二选一；`ott_...` 仅在创建节点有效，采用 **burn-on-auth**，鉴权命中即原子作废，无论后续订阅生成是否成功） |
| `target` | string | 否 | 节点名，默认 all |
| `exclude_protocols` | string | 否 | 排除协议，逗号分隔 |
| `use_sni` | bool | 否 | 使用 SNI，默认 true（传 `false`/`0`/`no` 时剥离非 Reality 节点的 SNI） |
| `fake` | bool | 否 | 返回假数据，默认 false |
| `client` | string | 否 | 客户端格式：clash/surge/qv2ray（覆盖 User-Agent） |
| `ext_sub` | []string | 否 | 外部订阅链接（最多 10 个），拉取后与集群订阅合并 |
| `template_url` | string | 否 | 仅 Clash 格式生效；直接 GET HTTP(S) Clash YAML 模板（不做 `%s` / `FakeSub` 替换），剥离顶层 `dns` 与 `proxy-providers`（SSRF 防护、15s 超时、8MB 上限）。显式传入时，拉取/解析失败或 YAML 同时缺少 `proxies`、`proxy-groups`、`rules` 直接返回 HTTP `500`（不静默回退）；省略时回退到节点配置 `subscription.clash_template_urls`（为空或全部不可达时降级为内置极简 `Manual` 模板） |
| `proxy_group` | []string | 否 | Clash 自定义代理组，格式 `name:type:proxies[:inject_into_groups]`（详见下文 Clash / mihomo 定制规则，可重复传多个） |
| `rule_provider` | []string | 否 | Clash 规则提供者 |
| `rule` | []string | 否 | Clash 自定义规则，支持 3 段 `type,value,policy`、4 段 `type,value,policy,no-resolve` 及 2 段终结规则 `MATCH,policy`（可重复传多个） |
| `proxy_groups_url` | string | 否 | 外部 Clash 代理组配置 URL（远程拉取后合并；每行格式同 `proxy_group`，忽略空行、`#` 注释行及无法解析的行） |
| `rule_providers_url` | string | 否 | 外部 Clash 规则提供者配置 URL |
| `rules_url` | string | 否 | 外部 Clash 规则配置 URL |
| `sub_userinfo` | bool | 否 | 是否返回 `Subscription-Userinfo` 响应头；省略时回退到节点配置 `subscription.enable_userinfo_header`（默认 `true`） |
| `sub_userinfo_format` | string | 否 | 自定义 `Subscription-Userinfo` 内容的 schema（`${var}` 占位符）；省略时回退到节点配置 `subscription.userinfo_header_format`，再为空时使用内置默认 |

**Response:** 根据 User-Agent 或 `client` 参数自动转换格式：
- Clash → YAML 配置
- Surge → Surge 配置
- 其他 → base64 编码 URI 列表

**Clash / mihomo 定制规则（`proxy_group` / `proxy_groups_url` / 模板组）:**

> 面向 **mihomo (Clash.Meta)** 客户端（不兼容旧版 Clash core），自定义 `proxy_group` 改为输出原生 `include-all: true` + `filter`，而不再由服务端展开具体节点名列表。

- **参数格式**：`proxy_group=name:type:proxies[:inject_into_groups]`（可重复传多个；`proxy_groups_url` 每行使用相同格式，忽略空行、`#` 注释行及无法解析的行）。
- **`proxies` 字段语义**（按逗号分隔并去除空白）：
  - `all` 或空值（如 `Manual:select:`、`Manual:select::Proxy`）→ 输出 `include-all: true`（不设置 `filter`）。
  - 内置策略（`DIRECT` / `REJECT` / `PASS` / `COMPATIBLE`）及已定义代理组名（模板已有组或本次请求的其他自定义组，不含当前组自身）→ 输出到 `proxies: [...]`（去重）。
  - 正则 token → 输出 `include-all: true` 与 `filter: "<pattern1>|<pattern2>"`（去重；可与静态 `proxies` 混用；若同时出现 `all`，则不输出 `filter`）。
- **测速字段默认值**：`select` 省略空的 `url` / `interval`；`url-test` / `fallback` / `load-balance` 默认 `url: https://cp.cloudflare.com/generate_204`、`interval: 300`。
- **覆盖与引用拓扑保留**：
  - 覆盖模板中已存在的组且**未**指定 `inject_into_groups` 时，仅原地替换该组定义，保留模板原有引用拓扑不变。
  - 显式传入 `inject_into_groups`（逗号分隔）时，先清理其他组中的旧引用，再仅注入到指定的目标组（若指定目标均不存在或均为本次自定义组，则回退注入到所有其他非自定义且非动态的组）。
  - 新增模板中不存在的组且未指定 `inject_into_groups` 时，注入到所有其他非自定义且非动态的组（同一次请求新增的自定义组之间不会互相注入）。
- **模板动态组保护**：模板中已使用 `include-all`、`include-all-proxies`、`include-all-providers` 或 `use` 的代理组会被完整保留（含 `filter`、`exclude-filter`、`tolerance`、`strategy` 等扩展字段）：不会回填节点列表、不会在自动补齐 `Manual` 组时被注入 `Manual`、在未指定或未命中 `inject_into_groups` 的默认新组自动注入时也会被跳过（仅显式在 `inject_into_groups` 中点名该组时仍会按请求注入），且清理旧引用时对不含 `proxies` 键的动态组保持原样（不会写入 `proxies: []`）。
- **示例**：
  - `Manual:select::Proxy` → `include-all: true`（无 `filter`，无 `url`/`interval`），注入 `Proxy`
  - `HK:url-test:HK,TW,DIRECT` → `proxies: [DIRECT]`、`include-all: true`、`filter: "HK|TW"`，带默认 `url`/`interval`
  - `Auto:url-test:all` → 覆盖模板已有 `Auto` 且保留原引用拓扑

**Response Header `Subscription-Userinfo`:**

当 `sub_userinfo=true`（或省略 + 节点配置开启）时，响应附带按 schema 渲染后的 `Subscription-Userinfo` header。

**Schema 解析顺序（优先级递减）:**
1. 请求 `?sub_userinfo_format=...` query 参数
2. 节点配置 `subscription.userinfo_header_format`
3. 内置默认：`upload=${upload}; download=${download}; total=${total}; expire=${expire}`（流量值为原始字节数，匹配 Clash / sing-box 等主流客户端解析约定）

> `expire` 与 `total` 都使用 `-1` 作为 "无值 / 无限制" 哨兵：`expire <= 0` 或 `total <= 0` 都渲染为 `-1`，其余渲染原值。`expire` 如需可读形式请使用 `${expire_string}`；`total` 的单位变体（`total_kb` 等）保留计算值，不应用哨兵。
>
> **Clash 客户端特例**：当 User-Agent 或 `client=` 参数匹配 `clash`（不区分大小写,子串匹配,覆盖 Clash/ClashX/Clash.Meta/mihomo 等）时，渲染后的 header 中若包含标准键名 `total=-1` 或 `expire=-1` 的分号分隔段，会被整段移除（即客户端看到的是"无该字段"，而非 `=-1`）。仅作用于字面键名 `total` / `expire`；自定义 schema 中使用其他键名（例如 `quota=${total}`）的段不会被剥离。

**数据来源:**
- `upload` / `download`：跨 `target` 指定的所有节点聚合的累计上下行字节数（拉取失败的节点在该值中被忽略，仅记日志）。
- `total` / `expire`：仅来自访问节点本地的 `TrafficLimit` / `ExpiryTime`。因为当前项目没有全局流量统计与配额一致性层，不同节点对同一用户的配额可能不一致，访问节点的快照仅供参考。

**支持的内置变量:**

| 分类 | 变量 | 说明 |
|------|------|------|
| 流量 | `upload`, `download`, `total` | 原始字节数（整数）；`total <= 0`（如用户无配额）渲染为 `-1`，符合 Clash / sing-box "无限流量" 约定。`upload` / `download` 即使为 0 也照常输出 |
| 流量 | `upload_kb`, `download_kb`, `total_kb` | 字节 / 1024，最多 2 位小数（去尾 0） |
| 流量 | `upload_mb`, `download_mb`, `total_mb` | 字节 / 1024²，最多 2 位小数（去尾 0） |
| 流量 | `upload_gb`, `download_gb`, `total_gb` | 字节 / 1024³，最多 2 位小数（去尾 0） |
| 流量 | `upload_auto`, `download_auto`, `total_auto` | 自动选单位并带后缀：`<1KB` 用整数 `B`，`<1MB` 用 `KB`，`<1GB` 用 `MB`，`≥1GB` 用 `GB`（同样最多 2 位小数去尾 0） |
| 时间 | `expire` | 过期 Unix 秒；无过期（或任何 `<=0` 值）= `-1` |
| 时间 | `expire_string` | 本地时区可读时间 `YYYY-MM-DD hh:mm:ss`；无过期 = `never` |
| 标识 | `username` | 当前用户名 |

未知变量替换为空字符串，并在服务端日志 `WARN` 一次。

**示例:**

```
GET /sub?user=alice&pwd=...&sub_userinfo_format=upload=${upload_auto}; expire=${expire_string}
```

响应可能附带：

```
Subscription-Userinfo: upload=1.53 GB; expire=2026-09-15 14:32:22
```

`sub_userinfo` 取值规则：

| 输入 | 行为 |
|------|------|
| 省略 / 空字符串 | 回退到节点配置 `subscription.enable_userinfo_header` |
| `true` / `1` | 强制返回 header |
| `false` / `0` | 强制不返回 header |
| 其他 | 回退到节点配置（不报错） |

**统一分组访问控制与多 Inbound 节点命名:**
- 仅通过统一分组校验（集群模式下 `user.group` 必须非空且有效；入站 `groups` 非空时覆盖 `node.groups`，为空时继承 `node.groups` 且空 `node.groups` 严格 Fail-Closed）且正常启用/分配端口的 inbound 会出现在订阅中（对 `chain` 入站返回其前置入口节点）。
- **统一显示名称规则**：无论 Clash、Surge、Qv2ray 还是通用 Base64 订阅（Shadowrocket / v2rayN / Hiddify 等），集群节点统一显示为 `🌿 <PROTO>_<Name>`（协议全大写：`VLESS` / `VMESS` / `TROJAN` / `SS` / `SNELL` / `HYSTERIA2` / `TUIC` / `ANYTLS`）；其中 `chain` 入站的 `<Name>` 直接使用显式 `remark` 或 `chain_uri` 后端代理名（均为空回退 `tag`），不拼接前置节点名；直连入站为 `<NodeName>-<remark>` 或 `<NodeName>`；通过 `ext_sub` 导入的外部订阅保留原节点名。
- **全局同名去重**：所有格式统一参与去重，唯一名称保持原样，发生重名时全部重复项按 `_01`、`_02`、`_03` 编号（如 `🌿 VLESS_HK_01`、`🌿 VLESS_HK_02`）。

---

#### POST /api/sub/once - 创建一次性订阅令牌

为当前登录用户签发一枚 **单节点本地**、**SQLite 持久化** 的一次性订阅令牌（`ott_...`）。

- **鉴权与隔离（仅 JWT / Self-Only）**：仅接受 `Authorization: Bearer <jwt>`（使用 `X-Token` 返回 `401`）；即便管理员 JWT 也**只能**为自身创建令牌。请求体或 query 中的任何 `username` / `target` 字段都会被忽略。
- **单节点本地语义**：令牌仅写入当前处理请求节点的本地 SQLite（仅保存 SHA-256 哈希 `token_hash` 与前缀 `token_prefix`，明文仅在本次响应返回一次，且绝不记录日志），**不会**同步或广播到集群其他节点；在节点 A 创建的令牌只能用于节点 A 的 `GET /sub?token=ott_...`。
- **配额与过期清理**：每个用户在当前节点最多保留 **20** 个活跃（未使用且未过期）令牌；创建前会先清理该用户已过期的历史记录，仍满 20 个时返回 `400`。
- **一次性语义（Burn-on-Auth）**：通过 `GET /sub?token=ott_...` 认证时令牌会被原子消费并立即永久作废，即使后续订阅生成失败（如 `template_url` 拉取报错返回 `500`）或用户已删除/过期（返回 `invalid user`）也不会恢复。

**Request (可选 JSON body):**
```json
{
  "ttl": 86400
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `ttl` | int64 | 否 | 有效期（秒）。空 body、省略或 `null` 默认 `86400`（24 小时）；显式传 `0` 表示永不过期直至被消费；`< 0` 返回 `400` |

**Response (200):**
```json
{
  "code": 0,
  "msg": "ok",
  "id": "550e8400-e29b-41d4-a716-446655440000",
  "token": "ott_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
  "sub_path": "/sub?token=ott_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
  "expires_at": 1704153600
}
```
- `expires_at`：过期 Unix 秒；当请求显式传 `"ttl": 0` 时为 `0`（永不过期）。

**Error:**
- `400`：JSON 格式错误、`ttl < 0`、`ttl` 时间戳溢出，或该用户活跃令牌已达上限（20 个）
- `401`：缺失/无效 JWT，或使用 `X-Token` 请求（`"JWT required"`）
- `403`：当前用户正在删除中或已过期
- `404`：当前节点本地未找到该用户
- `500`：节点未配置一次性订阅存储或内部错误

---

#### GET /api/sub/once - 列出当前用户有效的一次性订阅令牌

仅支持 JWT 认证（`X-Token` 返回 `401`），仅查询当前调用者在**本节点**本地 SQLite 中未消费且未过期的一次性订阅令牌元数据。即使管理员 JWT 也只能查看自己的令牌，任何 `username` / `target` 参数均会被忽略。

**Request:** 无 body

**Response (200):**
```json
{
  "code": 0,
  "msg": "ok",
  "tokens": [
    {
      "id": "550e8400-e29b-41d4-a716-446655440000",
      "token_prefix": "ott_xxxxxxxx",
      "created_at": 1704067200,
      "expires_at": 1704153600
    }
  ]
}
```
- 无活跃令牌时返回 `"tokens": []`（不会返回 `null`）。
- 出于安全考虑，响应**绝不**包含明文 `token` 或 `token_hash`。
- `expires_at` 为 `0` 表示永不过期直至被消费；列表按创建时间倒序排列。

**Error:**
- `401`：缺失/无效 JWT，或使用 `X-Token` 请求（`"JWT required"`）
- `500`：节点未配置一次性订阅存储或内部错误

---

#### DELETE /api/sub/once/:id - 吊销一次性订阅令牌

仅支持 JWT 认证（`X-Token` 返回 `401`），仅能吊销当前调用者在**本节点**创建的未消费一次性订阅令牌。即使管理员 JWT 也无法吊销其他用户的令牌（返回 `404`）；任何 `username` / `target` 参数均会被忽略。

**Path:** `:id` - 创建时返回的令牌 `id`

**Request:** 无 body

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

**Error:**
- `400`：`:id` 为空
- `401`：缺失/无效 JWT，或使用 `X-Token` 请求（`"JWT required"`）
- `404`：令牌不存在、已被消费/吊销，或属于其他用户
- `500`：节点未配置一次性订阅存储或内部错误

---

### 其他

#### POST /api/update - 更新代理版本

**Request:**
```json
{
  "target": "节点名",
  "version_tag": "latest"
}
```
- `version_tag` 默认 `"latest"`

**Response (200):**
```json
{"code": 0, "msg": "ok"}
```

---

#### POST /api/authHysteria2 - Hysteria2 认证回调

供 Hysteria2 服务端调用的认证接口。

**Request:**
```json
{
  "addr": "客户端IP",
  "auth": "密码（明文或base64）",
  "tx": 0
}
```

**Response:**
- 人类用户或活跃 `ChainRelay` 专属 `auth_token` 校验通过:
  - 人类用户: `200 {"ok": true, "id": "<username>"}`
  - 集群链式 `ChainRelay`: `200 {"ok": true, "id": "__relay:<relay_id>"}`（常量时间比对；若对应 relay 已通过上游级联吊销或 `force` 删除撤销，立即失效并返回 `403`）
- 失败: `403 {"ok": false}`

> **统一门控与 Fail-Closed**：当节点已装配 `ContainerMgr` 时，鉴权会先强制检查 `hysteria` 容器已启用且实现 `InboundMetaProvider`、`hysteria-default`（或活跃入站）未被禁用，随后以入站 `groups` 校验人类用户的统一 `group` 访问控制（`groups` 非空时覆盖 `node.groups`，为空时继承 `node.groups`；即使 `ContainerMgr` 未装配且用户层实现 `InboundAccessChecker`，仍会按 `nil` 强制校验 `node.groups`，集群模式下空 `user.group` 与空 `node.groups` 均 Fail-Closed）；若常规用户未命中则再核验 `ChainRelay` 专属令牌。任一 Fail-Closed 条件不满足（如 `hysteria` 容器禁用或 `hysteria-default` 被删除禁用）均直接返回 `403 {"ok": false}`，即使携带有已持久化的 relay `auth_token` 也不放行。

---

#### GET /api/metrics - Prometheus 监控指标

仅在配置启用 `enable_prometheus: true` 时注册，返回 Prometheus 文本格式指标（聚合流量、ping 检测与节点系统指标）。

**Query:** `?target=节点名`（可选；不填或为空默认聚合所有可用节点 `"all"`）

**认证:** **仅支持管理员静态令牌 `X-Token: <end_node.http_token>`**（不走 `AuthMiddleware`，**不支持 `Authorization: Bearer <jwt>`**，仅携带 JWT 会被拒绝并返回 `401`；v2.10 起移除了空 token 绕过，启动日志会在首次自动生成 `http_token` 时打印一次）。

**Error:**
- `401`：缺失或无效 `X-Token`（含仅携带 Bearer JWT）
- `502`：`"no available node"`（无可用目标节点）

---

#### GET /help - API 帮助

- `/help` - 返回所有接口帮助
- `/help/<path>` - 返回指定接口帮助

---

#### POST / GET / DELETE /mcp - 内嵌无状态 MCP Server

在现有 `end_node.http_port` 上挂载符合 Model Context Protocol 的 Stateless Streamable HTTP 端点 `/mcp`，基于统一 `Endpoint[Req, Resp]` 抽象与 HTTP API 共享执行逻辑、参数校验、鉴权中间件与多节点 gRPC 扇出。

- **启用开关**：配置项 `end_node.mcp.enabled`（默认 `false`，关闭时 `/mcp` 返回 `404`）；`end_node.mcp.read_only`（默认 `true`，仅暴露只读工具；设 `false` 后开放写工具，高危写工具标记 `DestructiveHint: true`）。
- **请求方法**：`POST /mcp` 处理 JSON-RPC 2.0（`initialize`、`tools/list`、`tools/call`）；无状态模式下 `GET /mcp` 返回 `405`，`DELETE /mcp` 返回 `204`。
- **鉴权与隔离**：复用 `AuthMiddleware`（`X-Token` 或 `Authorization: Bearer <jwt>`），按角色物理隔离 `adminServer`（全开 44 个工具 / 只读 12 个）与 `userServer`（全开 7 个工具 / 只读 3 个）。
- **凭证脱敏**：MCP 响应对 `auth_token` 统一替换为 `"[REDACTED]"`，`get_inbound` 通过 `MCPSanitize`（`inbound.SanitizeDetailJSONForMCP`）自动将 `native`/`extensions` 中的 `password`/`passwd`/`psk`/`privateKey`/`private_key`/`reality_private_key`/`mldsa65Seed`/`reality_mldsa65_seed`/`secretKey`/`echServerKeys`/`obfs_password`/`obfs-password`/`traffic_stats_secret`/`auth_token`/`chain_uri`/`chain_outbound_uri`/`uuid`/`clients[].id`/`users`/`certificates[].key`/`quicSettings.key`/`kcpSettings.seed`/`extensions.seed`/`settings.accounts[].pass` 等凭据脱敏为 `"[REDACTED]"`（HTTP Admin `GET /api/inbound` 保持原样，且两者均不暴露原始 `chain_uri` 或 hysteria `traffic_stats_secret`）；`list_inbounds` 对 `chain` 入站仅返回 `chain_protocol` 与 `chain_target`；`list_outbounds` / `add_outbound` / `update_outbound` 仅返回脱敏摘要（绝不含原始 `uri`）。使用 `chain_target` 时，`fast_add_inbound` / `list_inbounds` / `get_inbound` / `add_outbound` / `update_outbound` / `list_outbounds` 均保留非敏感拓扑字段 `chain_ref`，且 `outbound_uri` 与 relay `auth_token` 绝不进入 MCP 响应或错误文本。详见 [mcp-guide.md](mcp-guide.md)。

---

## 统一响应格式

所有 API 接口（`/sub`、`/help`、`/api/metrics` 和 `/mcp` 除外）统一使用 JSON 响应。

### 成功响应

```json
{"code": 0, "msg": "ok"}
```

部分接口在成功时返回额外数据字段（如 `auth_token`、`port`、`ports` 等），但始终包含 `code: 0`。

### 错误响应

```json
{"code": <http_status>, "msg": "<错误描述>"}
```

### HTTP 状态码语义

| 状态码 | 含义 | 场景 |
|--------|------|------|
| `200` | 成功 | 操作完成 |
| `400` | 请求参数错误 | 缺少必填字段、格式不正确、参数校验失败（如非法 `inbound_type`/`chain_uri`/`groups`） |
| `401` | 未认证 | 未提供 Token、Token 无效或需 JWT 身份上下文 |
| `403` | 权限不足 | 非 Admin 访问管理接口、密码错误 |
| `404` | 资源不存在 | 证书、outbound 不存在、MCP 未启用（`/mcp`）等 |
| `409` | 资源冲突 | 尝试删除仍被活跃上游链式入站/outbound 引用的出口入站（未传 `force: true`）、尝试删除仍被活跃入站或启用/禁用路由规则引用的 outbound、带 `delete_outbound: true` 删除仍被引用的入站，或添加已存在的 outbound / 路由规则 `tag` |
| `500` | 服务端错误 | RPC 调用失败、内部处理出错 |
| `502` | 节点不可用 | 目标节点无法连接或不存在 |

### 多节点错误

当操作涉及多节点时，错误信息中包含各节点的失败详情：

```json
{"code": 500, "msg": "node: node1 > err: xxx|node: node2 > err: yyy"}
```

---

## 代码位置参考

| 模块 | 文件 |
|------|------|
| Handler 注册 | `pkg/http/init.go`, `pkg/http/http_server.go` |
| 统一 Endpoint 与 MCP | `pkg/http/endpoint.go`, `pkg/http/mcp.go` |
| 认证中间件 | `pkg/http/auth/` |
| 登录/登出 | `pkg/http/login_handler.go`, `pkg/http/logout_handler.go` |
| 用户 CRUD 与资料 | `pkg/http/user_handler.go`, `pkg/http/change_password_handler.go` |
| 用户设置 | `pkg/http/set_user_role_handler.go`, `pkg/http/set_user_bandwidth_handler.go`, `pkg/http/set_user_client_limit_handler.go` |
| 端口轮换 | `pkg/http/rotate_inbound_port.go`, `pkg/http/rotate_all_ports.go` |
| Inbound 与分组隔离 | `pkg/http/bound_handler.go`, `pkg/http/inbound_list_handler.go`, `pkg/http/fastAddInbound_handler.go` |
| 独立 Outbound 管理 | `pkg/http/outbound_handler.go` |
| 服务端路由规则管理 | `pkg/http/routing_handler.go`, `pkg/proxy/core/routing/` |
| 链式 URI 解析与准入 | `pkg/proxy/core/chain/`, `pkg/proxy/chainrelay/` |
| 证书 | `pkg/http/cert_handler.go`, `pkg/http/get_certs_handler.go`, `pkg/http/tranfer_cert_handler.go`, `pkg/http/delete_cert_handler.go` |
| 节点 | `pkg/http/node_handler.go`, `pkg/http/node_groups_handler.go`, `pkg/http/node_containers_handler.go`, `pkg/http/bandwidth_handler.go` |
| 状态/开关/指标/升级 | `pkg/http/status_handler.go`, `pkg/http/check_server_handler.go`, `pkg/http/metric_handler.go`, `pkg/http/update_handler.go` |
| 订阅与 Hysteria2 认证 | `pkg/http/sub_handler.go`, `pkg/http/sub_userinfo_format.go`, `pkg/http/one_time_sub_handler.go`, `pkg/http/auth_hysteria.go` |
| 帮助 | `pkg/http/help_handler.go` |
| RPC Client / Server | `pkg/rpc/client/end_node_rpc.go`, `pkg/rpc/server/end_node_inbound.go`, `pkg/rpc/server/end_node_outbound.go`, `pkg/rpc/server/end_node_routing.go`, `pkg/rpc/server/end_node_containers.go`, `pkg/rpc/server/end_node_chain_relay.go` |
| Proto 定义 | `pkg/rpc/proto/rpc_server.proto` |
