# 服务端链式代理（Chained Proxy）与统一分组访问控制设计方案

## 1. 背景、目标与整体架构

当前 `v2raymg` 各代理容器（`xray`、`mihomo`、`singbox`、`hysteria`、`snell`）管理的 Inbound 均在本节点直接出站（`DIRECT` / `freedom`）。当后端存在**非网络优化线路**（如各地家庭宽带、动态公网 IPv4/IPv6 DDNS、软路由或住宅落地代理）时，客户端本地配置前置代理链不够灵活、难以跨设备统一维护且容易暴露后端凭据。

本方案在不破坏现有直连 Inbound 与核心架构原则（见 [PROJECT_GUIDE.md](file:///workspace/v2raymg/PROJECT_GUIDE.md#L65-L93) 与 [container-design-principles.md](file:///workspace/v2raymg/docs/container-design-principles.md#L10-L138)）的前提下，从**代理协议编排**与**多维资源隔离**两个视角构建服务端链式代理体系。

```mermaid
flowchart LR
    Client["授权客户端"] -->|"公网每用户独立端口"| Fwd["Forward 转发层 (TCP/UDP Relay)"]
    Unauth["未授权用户"] -.->|"用户侧隐藏 + 数据面 0 端口分配"| Block["无监听端口 / 零暴露"]

    subgraph Node["v2raymg 前置优化节点"]
        Fwd -->|"1. 统一 Group 访问控制\n2. 流量统计 + 用户级限速"| Loopback["容器本地监听 (127.0.0.1:inboundPort)"]
        Loopback -->|"inbound_type = direct"| DirectOut["默认直连 Outbound\n(DIRECT / freedom)"]
        Loopback -->|"inbound_type = chain\n1:1 专属绑定"| ChainOut["动态链式 Outbound\n(__chain_out__:tag)"]
    end

    DirectOut --> Origin1["常规目标网站"]
    ChainOut -->|"解析后端 URI 拨号\n(保留 DDNS 域名 + 原始目标域名)"| HomeProxy["后端非优化代理\n(各地家宽 / 软路由 / 落地机)"]
    HomeProxy -->|"家宽原生 IP + 当地 ISP DNS"| Origin2["目标业务 / 地区限定服务"]
```

> [!IMPORTANT]
> **四大架构铁律（Invariants）**
> 1. **全新 Inbound 1:1 不可变绑定**：链式代理仅允许在**创建全新 Inbound** 时绑定唯一后端 Outbound（`inbound_type="chain"`），严禁挂载到任何存量 Inbound，创建后类型与后端拓扑不可原地篡改。
> 2. **统一 `user.group` 访问控制与覆盖/继承求值顺序**：Node 默认分组（`local_node_groups`）与 Inbound 分组（`Inbound.Groups`）统一复用用户单一属性 `User.Group`（API `"group"`）。**Inbound `groups` 非空时覆盖 `node.groups`**（`user.group ∈ inbound.groups` 即放行，即使不在 `node.groups` 中）；**为空（`[]`）时继承 `node.groups`**。集群模式下空 `User.Group` 严格 Fail-Closed 并打印 `log.Warn` 日志，且空 `node.groups` 对继承它的入站同样严格 Fail-Closed；该策略同时作用于**用户侧视图（`/sub`、`/api/profile`）**与**数据面（Forward 端口分配）**（管理员控制面始终返回全量 Inbound 以便管理）。
> 3. **零直连泄漏（Zero IP-Leak / Fail-Closed）**：新增链式 Inbound 严格遵循 **“先建 Outbound 与路由规则 $\rightarrow$ 再开 Inbound 监听 $\rightarrow$ 最后开 Forward 端口”**；后端家宽断连时严格报错中断，**绝不回退**前置机本地 `DIRECT` 暴露机房 IP。
> 4. **公网唯一入口收口**：容器侧后端监听强制绑定 `127.0.0.1`，所有外部流量 100% 经过 Forward 层完成用户端口隔离、精准计费与带宽保护。

---

## 2. 需求 1 设计：Inbound 类型化、新建唯一约束与 Container 能力矩阵

### 2.1 领域模型与持久化 Schema 扩展（SQLite Migration 18）

当前 `inbounds` 表（[migrations.go](file:///workspace/v2raymg/pkg/store/migrations/migrations.go#L33-L42)、[inbound_store.go](file:///workspace/v2raymg/pkg/store/inbound_store.go#L9-L15)）仅存储 `tag`、`container_type`、`cert_source`、`cert_domain`、`native_json`，无法表达 Inbound 类型、分组访问控制（`groups`）与链式出站配置。新增 **Migration Version 18**：

```sql
-- Historical DDL (Migration Version 18): chain proxy inbound metadata & legacy tags columns
-- Note: 应用层已移除 users.inbound_tags 读写；inbounds.access_tags 列复用存储 InboundRecord.Groups（无需破坏性迁移）。
ALTER TABLE users ADD COLUMN inbound_tags TEXT NOT NULL DEFAULT '[]';
ALTER TABLE inbounds ADD COLUMN inbound_type TEXT NOT NULL DEFAULT 'direct';
ALTER TABLE inbounds ADD COLUMN access_tags TEXT NOT NULL DEFAULT '[]';
ALTER TABLE inbounds ADD COLUMN chain_outbound_uri TEXT NOT NULL DEFAULT '';
ALTER TABLE inbounds ADD COLUMN remark TEXT NOT NULL DEFAULT '';
```

同步扩展领域与存储结构：
- **类型枚举**（定义于 [inbound.go](file:///workspace/v2raymg/pkg/proxy/core/contracts/inbound.go)）：
  - `InboundTypeDirect = "direct"`（默认，兼容全部历史存量记录）
  - `InboundTypeChain = "chain"`（1:1 专属链式出站）
- **`store.InboundRecord`**（[inbound_store.go](file:///workspace/v2raymg/pkg/store/inbound_store.go#L9-L15)）：包含 `InboundType string`、`Groups []string`（映射 DB `access_tags` 列）、`ChainOutboundURI string`、`Remark string`。
- **消除多容器持久化分叉**：
  - `xray`：在 `XrayInbound`（[exec_runner.go](file:///workspace/v2raymg/pkg/proxy/containers/xray/exec_runner.go#L1281-L1331)）持有上述元数据，并修复 `AddInboundNative`（[exec_runner.go](file:///workspace/v2raymg/pkg/proxy/containers/xray/exec_runner.go#L790-L800)）硬编码默认 `InboundRecord` 覆盖元数据的问题。
  - `mihomo`：在 `MihomoContainer.persistInbound` 与 `restoreAndPushInbounds`（[container.go](file:///workspace/v2raymg/pkg/proxy/containers/mihomo/container.go#L717-L731)、[L820-L845](file:///workspace/v2raymg/pkg/proxy/containers/mihomo/container.go#L820-L845)）持久化并恢复 `InboundType`、`Groups`、`ChainOutboundURI`、`Remark`。
  - `singbox`：在 `SingboxInbound`（[inbound.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/inbound.go#L46-L63)）持有 `InboundType`、`Groups`、`ChainOutboundURI`、`Remark`、`ChainRef`，并在 `SingboxContainer.persistInbound` 与 `loadInboundsFromStoreLocked`（[container.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/container.go#L785-L920)）持久化并恢复（含 `127.0.0.1` 夹紧）。

### 2.2 强制“仅限全新 Inbound 绑定”与前置校验流水线

> [!WARNING]
> **查缺补漏：跨容器同名 `tag` 静默覆盖风险**
> SQLite `inbounds` 表以 `tag TEXT PRIMARY KEY` 为全局主键，且 `SQLiteInboundStore.Save` 使用 `INSERT OR REPLACE`（[inbound_store.go](file:///workspace/v2raymg/pkg/store/inbound_store.go#L45)），`ForwardManager.RemoveRulesByInbound(tag)` 也按全局 `tag` 清理转发规则。若仅在单个容器的 `c.inbounds[tag]` 内查重，在 `mihomo` 新建与 `xray` 同名的链式 Inbound 会直接抹掉 `xray` 的持久化记录！

因此，在 [end_node_inbound.go](file:///workspace/v2raymg/pkg/rpc/server/end_node_inbound.go#L165-L310) `EndNodeServer.FastAddInbound` **最顶部**（早于 `ObtainNewCert` ACME 申请与 `params.FillDefaults` 磁盘自签证书生成，防止校验失败遗留孤儿证书文件）执行严格前置校验：

1. **Tag 自动补全与字符白名单校验**：
   - 若请求省略 `tag`，服务端自动生成 `<protocol>[-chain]-<8位随机hex>`（补齐 [fastAddInbound_handler.go](file:///workspace/v2raymg/pkg/http/fastAddInbound_handler.go#L32) 文档承诺但未实现的自动命名）；
   - 强制校验 `tag` 匹配 `^[a-zA-Z0-9._-]{1,64}$` 且**不以保留前缀 `__` 开头**（杜绝 Mihomo `IN-NAME,<tag>,<proxy>` 规则逗号注入与 `ForwardRule.RuleKey()` 冒号分隔符歧义）。
2. **跨容器 + InboundStore 全局唯一性拦截**：
   - 遍历 `s.containerMgr.Types()` 所有已注册容器及 `InboundStore`，只要 `tag` 已存在立即拒绝（`ErrInboundAlreadyExists`），**从根源封死挂载到已有 Inbound 或覆盖存量 Inbound 的任何路径**。
   - 原生 `POST /api/inbound`（`AddInbound`）固定仅允许 `direct` 类型，同样接入全局 `tag` 查重。
   - 不提供修改已有 Inbound `inbound_type` 或 `chain_uri` 的 API；如需更换家宽 URI，先 `DELETE /api/inbounds` 原子销毁再新建。
3. **参数自洽校验**：
   - `inbound_type == ""` 时：传入非空 `chain_uri` 自动归一为 `"chain"`，否则为 `"direct"`；
   - `inbound_type == "chain"` 但 `chain_uri == ""` $\rightarrow$ `400 Bad Request`；
   - `inbound_type == "direct"` 但 `chain_uri != ""` $\rightarrow$ `400 Bad Request`。

### 2.3 Container 链式代理二级能力检查（`ChainCapable`）

在 [interface.go](file:///workspace/v2raymg/pkg/proxy/core/container/interface.go) 新增可选能力接口，兼顾“容器级是否支持链式路由”与“容器内核是否支持目标后端协议”：

```go
// ChainCapable 由支持动态链式出站的 Container 实现（遵循开闭原则，不污染模式 A 容器）。
type ChainCapable interface {
    SupportsChainOutbound() bool
    ValidateChainURI(rawURI string) error
}
```

| Container | 适配模式 | `SupportsChainOutbound` | 支持的前置 Inbound 协议 | 支持拨号的后端 `chain_uri` 协议 | 架构依据与边界说明 |
| :--- | :---: | :---: | :--- | :--- | :--- |
| **`mihomo`** | 模式 B | **支持（主力推荐）** | `vless`, `vmess`, `trojan`, `ss`, `hysteria2`, `tuic`, `anytls` | `vless`(加密 `none`), `vmess`, `trojan`, `ss`(含 `obfs`/`v2ray-plugin`/`shadow-tls`), `hy2`/`hysteria2`(含 `user:pass` 与 `mport`), `tuic`(v5), `anytls`, `socks5`, `http(s)` | REST `PUT /configs?force=false` 原生支持 `proxies[]` + `listener.proxy` 1:1 绑定且热更不断流；**不支持** `httpupgrade`/`xhttp` 出站及 Xray 专属 VLESS `mlkem768` 加密（由 `ValidateChainURI` 拦截并提示改用 `xray`） |
| **`singbox`** | 模式 B | **支持** | `vless`, `vmess`, `trojan`, `ss`（plain 及原生 `shadow-tls` v1–v3 伴生入站）, `hysteria2`, `tuic`, `anytls` | `vless`(加密 `none`, 支持 `tcp`/`ws`/`grpc`/`httpupgrade`/`h2`), `vmess`(不支持非 `none` `header_type`), `trojan`(不支持 `flow`), `ss`(含 `shadow-tls` 伴生出站+`detour` 及内置 `obfs-local`/`v2ray-plugin`), `hy2`/`hysteria2`(支持 `mport`、`salamander`/`gecko` 混淆；`pinSHA256` 仅支持 32 字节 Base64 SPKI), `tuic`(v5), `anytls`, `socks5`, `http(s)`, `snell`(仅 v4 含 `obfs_mode`/`obfs_host` 与 v6) | 通过 `BuildConfig` 锁定 `chain` 监听 `127.0.0.1` 并生成 `__chain_out__:<tag>` 出站与 `action: "route"` 规则，经 pre-flight `sing-box check` + `0600` 原子写入后平滑重启（失败自动回滚）；受 `sing-box` 原生限制，**不支持** `xhttp`/`splithttp`、VMess 非 `none` `header_type`、非 `none` VLESS `encryption`/`decryption`、`xtls`、Trojan `flow`、SS 入站其他 SIP003 插件、Snell v1–v3/v5 出站与 hex/证书哈希 `pinSHA256`（详见 [singbox-container.md](file:///workspace/v2raymg/docs/singbox-container.md)） |
| **`xray`** | 模式 B | **支持** | `vless`, `vmess`, `trojan`, `ss` | `vless`(含 `httpupgrade`/`xhttp`/`reality`/`encryption`), `vmess`, `trojan`, `ss`(纯协议及 2022，不含外部 SIP003 插件进程), `socks5`, `http(s)` | 通过 `HandlerService` + `RoutingService` 动态增删 Outbound 与 `inboundTag -> outboundTag` 规则；**不支持** `hy2`/`tuic`/`anytls` 出站（由 `ValidateChainURI` 拦截并提示改用 `mihomo`） |
| **`hysteria`** | 模式 A | **不支持** | 固定 `hysteria-default` | — | 单进程单固定占位 Inbound，无法按新建 Inbound 挂载独立上游（需用 Hy2 做前置入口时请指定 `container="mihomo"`） |
| **`snell`** | 模式 A | **不支持** | 固定 `snell-default` | — | 单进程单固定 Inbound，且官方闭源 `snell-server` 二进制无上游代理出站能力 |

同步扩展 `GET /api/containers` 与 `GET /api/inbounds` 返回容器 `supports_chain` 布尔值与 Inbound 的 `inbound_type` / `groups` / 脱敏后端摘要，便于管理员和 MCP 工具在创建前发现能力。

---

## 3. 需求 2 设计：统一 `user.group` 的访问控制（Inbound 覆盖 / Node 继承）

### 3.1 统一分组过滤模型

管理员只需维护用户唯一的 `UserSpec.Group`（API 字段 `"group"`），同时控制节点默认可见性与节点内 Inbound 粒度授权（**inbound `groups` 非空时覆盖 `node.groups`，为空时继承 `node.groups`**）：

| 判定场景 | 资源侧定义 | 用户侧定义 | 求值逻辑 | 缺省与 Fail-Closed 语义 |
| :--- | :--- | :--- | :--- | :--- |
| **Inbound `groups` 非空（覆盖）** | Inbound `Groups`（`[]string`，JSON/Proto `"groups"`，DB 列 `access_tags`） | `UserSpec.Group`（JSON/Proto `"group"`） | 忽略 `node.groups`；集群模式下要求 `Group != ""`（否则 `log.Warn` 拒绝），单机模式下 `Group == ""` 同样拒绝并记 `log.Debug`，均需满足 `Group ∈ Inbound.Groups` | **显式覆盖 `node.groups`**；即使 `user.group` 不在 `node.groups` 中（甚至 `node.groups` 为空），只要匹配 `Inbound.Groups` 即可访问 |
| **Inbound `groups` 为空（继承 `node.groups`）** | 节点 `local_node_groups`（`[]string`，API `/api/node/:name/groups`） | `UserSpec.Group`（同一 `"group"` 属性） | 单机模式恒通过；集群模式下要求 `Group != ""`（空/纯空白直接拒绝并记 `log.Warn`）且 `len(local_node_groups) > 0` 且 `Group ∈ local_node_groups` | **集群模式空 `user.group` 与空 `node.groups` 均 Fail-Closed**（绝不放行） |

**示例验证**：设某节点 `groups = ["vip", "basic"]`，其上有一条直连 Inbound `A`（`groups = []`）、一条家宽链式 Inbound `B`（`groups = ["vip"]`）与一条专属覆写 Inbound `C`（`groups = ["special"]`）：
- 用户 Alice（`group = "basic"`）：匹配 `node.groups` $\rightarrow$ 可见并使用直连 `A`；因 `"basic" ∉ ["vip"]` 且 `"basic" ∉ ["special"]` $\rightarrow$ **不可见且无端口访问 `B` 与 `C`**。
- 用户 Eve（`group = "special"`）：虽不在 `node.groups` 中导致继承节点组的 `A` 与限制为 `["vip"]` 的 `B` 均不可访问，但 `C` 的 `groups = ["special"]` 覆盖 `node.groups` $\rightarrow$ **可使用 `C`，且 `A`/`B` 对 Eve 不可见**。
- 用户 Bob（`group = "other"`）：既不在 `node.groups` 也不在 `B`/`C` 的 `groups` 内 $\rightarrow$ **在该节点上 `A`、`B`、`C` 均不可用**。
- 用户 Invalid（`group = ""`）：在集群模式下直接被 Fail-Closed 拦截并记录 `log.Warn` 日志 $\rightarrow$ **完全无权访问任何节点/Inbound**。

### 3.2 权威判定逻辑与存量漏洞前置修复

```mermaid
flowchart TD
    Start(["判定用户 U 能否访问本节点 Inbound I"]) --> CheckState{"U 未删除且未过期?"}
    CheckState -- "否" --> Deny["拒绝访问\n(不发订阅 + 回收/不分配 Forward 端口)"]
    CheckState -- "是" --> CheckClusterEmpty{"集群模式且 user.group 为空?"}
    CheckClusterEmpty -- "是 (记 Warn)" --> Deny
    CheckClusterEmpty -- "否" --> HasGroup{"len(I.Groups) > 0 ?\n(Inbound 显式限组)"}
    HasGroup -- "是 (覆盖 node.groups)" --> MatchInbound{"user.group 非空且\nuser.group ∈ I.Groups ?"}
    MatchInbound -- "否" --> Deny
    MatchInbound -- "是" --> Allow["允许访问\n(输出订阅 + 分配/保留 Forward 端口)"]
    HasGroup -- "否 (继承 node.groups)" --> ModeCheck{"单机模式?\n或 (node.groups 非空且 user.group ∈ node.groups)?"}
    ModeCheck -- "否 (集群空 node.groups Fail-Closed)" --> Deny
    ModeCheck -- "是" --> Allow
```

> [!CAUTION]
> **必须同步修复的存量并发/权限漏洞**
> 1. **新节点首次启动 `node.groups` 为空问题**：在 [server.go](file:///workspace/v2raymg/cmd/server.go#L288-L295) 中，必须先向空 `ngStore` 播种 `DefaultGroup`，再调用 `userMgr.EnableClusterSync(...)` 并执行 `BackfillClusterFields()`（同时将空/空白 `Group` 的活跃用户按单调递增版本号回填为配置的 `defaultGroup`），避免首启节点默认可见性 Fail-Closed 拦截默认用户。
> 2. **`UserSpec.Clone()` 并发安全性**：`UserEvent` 跨协程投递依赖深拷贝 `Clone()`（[user.go](file:///workspace/v2raymg/pkg/proxy/core/contracts/user.go)）。
> 3. **全容器全量遍历与 `UserEventAdd` 逐入站鉴权**：`xray`/`mihomo`/`singbox`/`hysteria`/`snell` 在对账与 `UserEventAdd`/`UserEventUpdate` 统一通过 `ListAllUsers()` + 逐 Inbound `CanUserAccessInbound` 判定，既保证未授权用户从创建/同步一刻起即零入口，也确保仅通过 Inbound `groups` 覆盖授权的用户不被节点级列表提前过滤。

在 [usermanager.go](file:///workspace/v2raymg/pkg/proxy/usermanager/usermanager.go) 统一收口两个线程安全入口：
- `CanUserAccessInbound(user *contracts.User, inboundGroups []string) bool`
- `CanUserAccessInboundByUsername(username string, inboundGroups []string) bool`（在 `m.mu.RLock()` 内直接读取 `m.users[username]` 完整实时记录，解决 [end_node_user.go](file:///workspace/v2raymg/pkg/rpc/server/end_node_user.go) `GetSub` 构造 `SubscriptionRequest` 时仅填 `{Username, AuthToken}` 的问题）。

### 3.3 数据面（Forward 端口池）+ 用户侧 / 管理员控制面全链路执行矩阵

为什么不能只在 `/sub` 订阅接口隐藏链式 Inbound？因为在 `v2raymg` 共享凭据架构下（所有用户在同一 Inbound 共享底层 UUID/密码，靠 Forward 端口区分用户），**若数据面仍为未授权用户分配了 Forward 端口，攻击者一旦获知公网端口号或同节点其他用户的节点配置即可直接连入耗尽家宽带宽；且 `U` 个普通用户 $\times$ `M` 条私密家宽 Inbound 会白白消耗 `U×M` 个公网端口与监听协程**。

因此，统一分组访问控制在全栈 6 个切面同步闭环：

1. **Forward 端口分配与动态回收（覆盖 `xray` / `mihomo` / `singbox` / `hysteria` / `snell` 全部 5 容器）**：
   - `FastAddInbound` 先将含 `Groups` 的 Inbound 持久化并写入容器内存，再执行 `reconcileUsersForInbound(tag)`：仅对 `CanUserAccessInbound == true` 的用户调用 `AddUser`（`GetBindPort`），未授权用户 **0 端口占用、0 Relay 协程**。
   - **运行期免重建动态修改 `groups`（`SetInboundGroups`）**：在可选能力接口 `InboundGroupUpdater`（[interface.go](file:///workspace/v2raymg/pkg/proxy/core/container/interface.go)）提供 `SetInboundGroups(tag string, groups []string) error`（5 个容器统一实现，直连与链式 Inbound 通用），在锁内原子更新内存与 SQLite `inbounds.access_tags`（DB 写入失败回滚内存），**全程不重启、不重载底层代理进程，既有合法用户的长连接零中断**；随后立即调用**双向对账**的 `reconcileUsersForInbound(tag)`（遍历 `listAddedUsers()` 对不再满足 `CanUserAccessInbound` 的失权用户立即 `RemoveUser` 回收端口并断开 Relay）。
   - 容器 `handleUserEvent(Add/Update)` 与 30s `reconcileUsers` 对每个 `(user, inbound)` 对执行二次校验：**原先不可见变为可见 $\rightarrow$ 立即 `AddUser` 分配端口；原先可见因切换 `group` 变为不可见 $\rightarrow$ 立即 `RemoveUser` 销毁 Forward 规则并释放公网端口**。
   - `UserManager.SetNodeGroups`（[usermanager.go](file:///workspace/v2raymg/pkg/proxy/usermanager/usermanager.go#L267-L281)）更新节点分组后主动触发一次事件广播，消除最长 30s 的对账延迟窗口。
2. **清理旧 Inbound 端口残留（修复 `ReleaseInboundPorts` 越权撞口隐患）**：
   - 移除规则时同步清理 `dstPort` 对应的 `BindPorts` 与 `PortMappings` 项。
3. **订阅生成（`GET /sub`）**：
   - [manager.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/manager.go) 仅检查用户存在且未删除/未过期（不做节点级预过滤），各容器 `GetUserSubscriptions` 逐 Inbound 判 `CanUserAccessInboundByUsername`；
   - [end_node_user.go](file:///workspace/v2raymg/pkg/rpc/server/end_node_user.go)：当节点因权限过滤返回 0 条 URI 时，返回 `Code = 0, Uris = nil` 而非 `Code = 300` 错误，避免 `/sub?target=all` 聚合跨节点订阅时狂刷错误日志。
4. **管理员控制面与用户侧查询（`GET /api/inbounds`、`GET /api/profile`、`GET /api/user`）**：
   - **管理员控制面**（`GET /api/inbounds`、`GET /api/inbound`、MCP `list_inbounds`、CLI）**始终完整返回全部 Inbound**（包括带 `groups` 的链式/私密 Inbound，后端 `chain_uri` 仅返回脱敏摘要），不受用户分组过滤；
   - **用户侧查询**（`GET /api/profile`、普通用户 `GET /api/user`）正常返回用户基本信息，但 `inbounds` 端口列表仅含该用户通过 `CanUserAccessInbound`（按 Inbound `groups` 覆盖或 `node.groups` 继承判定；缺少 `InboundMeta` / `ContainerMgr` 时按 `nil` 执行 `node.groups` 校验）且拥有活跃 Forward 规则的 Inbound；管理员视图 `GET /api/user` 输出 `group`。
5. **端口轮转（`POST /api/rotateInboundPort`、`POST /api/rotateAllPorts`）**：
   - 未授权用户在私密 Inbound 上无 ForwardRule，调用轮转返回与不存在标签一致的 `no forward rule found`（无存在性探测侧信道）；
   - `RotateUserPortForInbound` 完整拷贝 `Network`、`ListenStack`、`UDPSessionIdleSec`，防止 `mihomo` 的 `hy2`/`tuic` UDP 链式入口轮转端口后退化为 TCP 断流。
6. **集群用户同步与原子创建**：
   - `AddUserRequest` 直接携带初始 `Role`、`Group` 原子落库并发一次 `UserEventAdd`；[copy_user_between_nodes_handler.go](file:///workspace/v2raymg/pkg/http/copy_user_between_nodes_handler.go) 通过 `userToProtoUser` 与 `AddUsers` 透明透传 `group`；
   - `proto.User`（[rpc_server.proto](file:///workspace/v2raymg/pkg/rpc/proto/rpc_server.proto)）将历史 `inbound_tags`/`update_inbound_tags` 字段 `16, 17` 标记为 `reserved`；
   - 集群摘要 [hash.go](file:///workspace/v2raymg/pkg/proxy/usermanager/sync/hash.go) 同步用户稳定主字段与 `Group`。

---

## 4. 需求 3 设计：后端代理 URI 解析与双内核动态 Outbound 编排

### 4.1 独立 `pkg/proxy/core/chain` 解析/渲染层与家宽 `codec` 补齐

仓库 [pkg/proxy/core/subscription/codec/](file:///workspace/v2raymg/pkg/proxy/core/subscription/codec/node.go) 已有 7 种协议解码器，但在**真实家庭宽带/软路由导出 URI** 场景下存在若干缺口，且容器层不应反向依赖客户端订阅模板包 `subscription/converter`。因此设计如下分层：

1. **扩展与加固 `pkg/proxy/core/subscription/codec/`**：
   - **新增 `socks5.go`**：支持 `socks5://`、`socks://`、`socks5h://`，同时兼容标准明文 `socks5://user:pass@host:port` 与 v2rayN `socks://BASE64(user:pass)@[ipv6]:port` 格式（家宽光猫/软路由最常见轻量落地协议）。
   - **新增 `http.go`**：支持 `http://`、`https://` 代理 URI（含 Basic Auth、`?sni=`、`?insecure=1`）。
   - **补齐存量解码器 5 处家宽高频缺口**：
     - [vmess.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/codec/vmess.go#L139)：兼容 v2rayN 导出的数字/字符串 `"allowInsecure": 1|"1"|true`（家宽无 80/443 公网端口普遍用自签 TLS，支持 `mihomo` 出站）、`"scy"` 加密方式、`"alpn"` 以及 `net=httpupgrade` 的 `path`/`host`；
     - [hysteria2.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/codec/hysteria2.go#L90-L92)：完整保留 `hy2://user:pass@host:port` 中的 `:pass`（原实现只取 `Username()` 截断了 userpass 认证），并解析家宽防运营商 UDP QoS 最常用的端口跳跃参数 `?mport=20000-50000` 与 `?pinSHA256=`（渲染 `mihomo` `fingerprint` 时自动剥离可选大小写无关的 `sha256:` 前缀）；
     - [shadowsocks.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/codec/shadowsocks.go#L73-L93)：兼容 OpenWrt PassWall/SSRPlus 导出的整串 Base64 `ss://BASE64(method:pass@host:port)#tag`，完整保留 `shadow-tls` 插件密码与版本；
     - [vless.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/codec/vless.go#L162-L172) / [trojan.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/codec/trojan.go#L149-L155)：补齐 `type=httpupgrade` / `type=h2` 的 `path`、`host` 及 VLESS `encryption` 参数。
2. **新建 `pkg/proxy/core/chain/` 包**：
   - `ParseAndValidate(rawURI string, policy AddressPolicy) (*OutboundSpec, error)`：调用 `codec.Decode` 产出协议无关的 `OutboundSpec`，执行端口范围、防自环及 SSRF 安全策略校验（含 `0.0.0.0/8` 及非标准/尾部点号 IPv4 字面量拦截），并提取 URI `#fragment` 作为默认 `Remark`；
   - `RenderMihomoProxy(proxyName string, spec *OutboundSpec) (map[string]any, error)`：渲染 `mihomo` `proxies[]` 字典；
   - `RenderXrayOutbound(outboundTag string, spec *OutboundSpec) ([]byte, error)`：渲染 `xray` 原生 Outbound JSON（使用 Xray 26+ 真实生效字段 `"targetStrategy": "AsIs"`；由于 Xray 26.2.6 已移除 `allowInsecure`、`network: "http"` (`h2`) 与 `security: "xtls"`，渲染阶段直接明确拒绝并提示改用 `mihomo` 或 `xhttp`）；
   - `RenderSingboxOutbounds(tag string, spec *OutboundSpec) ([]map[string]any, error)`（[render_singbox.go](file:///workspace/v2raymg/pkg/proxy/core/chain/render_singbox.go)）：渲染 `sing-box v1.14+` 出站对象切片（常规协议为 1 个元素；`shadowsocks` + `shadow-tls` 渲染为 `[companionShadowTLS, primaryShadowsocks]` 并通过 `detour` 串联；Hysteria2 支持 `salamander` 与 `gecko` 混淆），严格校验并拒绝 `sing-box` 原生不支持的 `xhttp`/`splithttp`、VMess 非 `none` `header_type`、`xtls`、非 `none` VLESS `encryption`、Trojan `flow`、Snell v1–v3/v5（及未指定版本）与 Hy2 hex/证书哈希 `pinSHA256`（仅接受 32 字节 Base64 SPKI）；
   - `RedactURI(rawURI string) string`：统一剥离所有协议（含 `vmess://` 整串 JSON、`socks://` Base64 userinfo 以及缺失 `@` 的畸形含密协议 URI）的密钥信息供日志、错误返回与查询脱敏使用（解析报错同时剥离 `*url.Error` 中的原始 URL）。

### 4.2 `mihomo` 容器动态 Outbound 编排（已实机验证）

当前 `mihomo` 使用 `Mode: "global"` + 空 `Proxies` + `Rules: ["MATCH,DIRECT"]`（[container.go](file:///workspace/v2raymg/pkg/proxy/containers/mihomo/container.go#L785-L798)）。改造极度内聚：

1. **基础配置调整**（[process.go](file:///workspace/v2raymg/pkg/proxy/containers/mihomo/process.go#L23-L34) & [container.go](file:///workspace/v2raymg/pkg/proxy/containers/mihomo/container.go#L785-L798)）：
   - `IPv6: true`（确保后端为纯公网 IPv6 DDNS 家宽时正常解析 AAAA 并拨号）；
   - `Mode: "rule"`，兜底规则保持末尾 `"MATCH,DIRECT"`（所有存量 `direct` Inbound 无 `proxy` 字段且不命中链式规则，行为 100% 不变）。
2. **1:1 专属绑定生成**（[config_builder.go](file:///workspace/v2raymg/pkg/proxy/containers/mihomo/config_builder.go#L22-L41) & [profilegen.go](file:///workspace/v2raymg/pkg/proxy/containers/mihomo/profilegen.go#L25-L45)）：
   - 对每个 `inbound_type == "chain"` 的 Inbound，生成唯一出站名 `proxyName := "__chain_out__:" + inb.Tag()`；
   - `RenderMihomoProxy` 生成节点字典追加至 `base.Proxies`；
   - **双重路由锁死**：① 在该 listener map 上直接设置 `"proxy": proxyName`（命中 `mihomo` `BaseOption.SpecialProxy`，$O(1)$ 直派绕过规则表遍历）；② 在 `base.Rules` 顶部插入 `"IN-NAME," + inb.Tag() + "," + proxyName` 双保险。
3. **热更与自愈**：复用现有 `rc.PutConfigs(ctx, data, false)` 推送全量 YAML + 30s `reconcileDrift()` 自动对账。经 `Mihomo Meta v1.19.32` 实机测试验证：热增删链式 Inbound 对存量直连与链式长连接 **0 断连**，目标域名原样封装送至后端 **0 本地 DNS 泄漏**，后端断连时 **严格 Fail-Closed 绝不回退 DIRECT**。

### 4.3 `xray` 容器动态 Outbound 编排（已实机验证）

遵循 [PROJECT_GUIDE.md](file:///workspace/v2raymg/PROJECT_GUIDE.md#L67) 核心决策 #1（**不嵌入 `xray-core` Go 库**），无需手写数千行各协议 Outbound 的 Protobuf `TypedMessage` 构造器，直接通过 `exec.CommandContext` + **`cmd.Stdin` 内存管道**调用同二进制 `xray api` 子命令与本地 gRPC `62789` 通信（**零 `/tmp` 明文临时文件落地**）：

```mermaid
sequenceDiagram
    participant API as EndNodeServer
    participant Store as SQLite InboundStore
    participant Exec as Xray Executor
    participant Xray as Xray Process (gRPC :62789)
    participant UM as UserManager / Forward

    API->>Exec: FastAddInbound(tag, type="chain", chain_uri, groups)
    Exec->>Exec: ClaimInboundPort(127.0.0.1:port) + RenderXrayOutbound
    Exec->>Xray: 0. 幂等清理残留 rmrules / rmo (忽略不存在)
    Exec->>Xray: 1. xray api ado stdin: {"outbounds":[...]}
    Exec->>Xray: 2. xray api adrules -append stdin: {"routing":{"rules":[...]}}
    Note over Exec,Xray: 若步骤 2 失败 -> 立即 rmo 回滚 Outbound
    Exec->>Xray: 3. gRPC HandlerService.AddInbound (127.0.0.1:port)
    Note over Exec,Xray: 若步骤 3 失败 -> 立即 rmrules + rmo 逆序回滚
    Exec->>Store: 4. Save(InboundRecord 含 inbound_type, groups[DB: access_tags], chain_uri)
    Exec->>UM: 5. reconcileUsersForInbound (仅向通过 CanUserAccessInbound 校验的用户开公网端口)
```

> [!TIP]
> **Xray 26.2.6 实机验证关键避坑点**
> - **顶层 JSON 包裹要求**：`xray api ado ... stdin:` 与 `xray api adrules -append ... stdin:` 内部解析顶层 `conf.Config`，**不能传裸对象**（裸传规则会触发 Xray CLI `nil pointer` 崩溃）。必须分别包裹为 `{"outbounds": [<outboundObj>]}` 与 `{"routing": {"rules": [{"type": "field", "ruleTag": "__chain_rule__:<tag>", "inboundTag": ["<tag>"], "outboundTag": "__chain_out__:<tag>"}]}}`。
> - **`EnsureConfig` 自动补齐与路由顺序检查**：[config_renderer.go](file:///workspace/v2raymg/pkg/proxy/containers/xray/config_renderer.go#L156-L161) `api.services` 新增 `"RoutingService"`；[exec_runner.go](file:///workspace/v2raymg/pkg/proxy/containers/xray/exec_runner.go#L283-L293) `EnsureConfig()` 启动时对存量配置文件自动检查补齐 `"RoutingService"`，并校验 `routing.rules` 末尾不存在无条件全匹配直连规则（防止 `-append` 被提前截获导致直连泄漏）。
> - **Sniffing 防篡改**：链式 Inbound 若开启 `sniffing`，强制设置 `"routeOnly": true`，防止前置机嗅探将目标域名改写为前置机视角解析出的 IP。
> - **删除与重启重放闭环**：`RemoveInboundConfig` 按 `ReleaseAllUserPorts` $\rightarrow$ `Store.Delete` $\rightarrow$ `RemoveInbound` $\rightarrow$ `rmrules` $\rightarrow$ `rmo` 严格逆序清理；修复 `Executor.Restart()` 与 [updater.go](file:///workspace/v2raymg/pkg/proxy/containers/xray/updater.go#L183-L195) 升级重启后自动调用 `Restore()` 按正序重放所有链式 Outbound、路由规则与 Inbound。

### 4.4 `singbox` 容器动态 Outbound 编排

`singbox` 容器（[pkg/proxy/containers/singbox/](file:///workspace/v2raymg/pkg/proxy/containers/singbox/container.go)）同样遵循“外部进程优先 + 共享凭据走 Forward 层”，针对 `sing-box` 无运行时增删 listener API / `SIGHUP` 的特性，采用确定性全量 JSON 构建 + pre-flight 校验 + 原子替换重启回滚模型：

1. **1:1 链式配置构建**（[config_builder.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/config_builder.go)）：
   - 按 `Tag()` 排序所有入站以保证配置字节确定性；`inbound_type == "chain"` 强制锁定 `listen: "127.0.0.1"`（`Restore` 重放亦夹紧）且校验 `chain_outbound_uri` 非空并可解析渲染（Fail-Closed）；
   - 通过 `chain.RenderSingboxOutbounds("__chain_out__:" + inb.Tag(), spec)` 渲染出站（含 `vless` 默认 `"packet_encoding": "xudp"`、`hy2` `server_ports` 冒号区间归一化、以及 `shadow-tls` 伴生 `shadowtls` 出站 + `detour`）；
   - 在 `route.rules` 中追加 `{"inbound": routeInboundTags, "action": "route", "outbound": "__chain_out__:" + inb.Tag()}`（当入口为 `shadow-tls` SS 时同时包含入口 `tag` 与内部仅绑 `127.0.0.1` TCP 的无端口入站 `tag__ss`），`route.final` 为 `"direct"`、`route.default_domain_resolver` 为 `"local"`（DNS server `{"type": "local", "tag": "local"}`）。
2. **Pre-flight 校验与原子重启回滚**（[process.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/process.go)）：
   - 任何运行时配置变更先执行 `sing-box check -c <tmp> -D <dataDir>`，失败立即返回错误并保持当前运行中进程与磁盘配置纹丝不动；
   - `applyConfigRunningLocked` 显式区分 `(prevSnapshot, nextSnapshot)`，校验通过后备份上一版配置、停旧进程、以 `0600` 权限原子写入 `sing-box.json`、拉起新进程并针对 `nextSnapshot` 执行 `WaitReady`（TCP 监听环回拨测或 200ms 稳定性检查）；任一步失败自动恢复上一版配置并重启旧进程（仅对 `prevSnapshot` 执行就绪探测）。
3. **幂等 `Restore` 与免重启 `SetInboundGroups`**：
   - `Restore` 重新加载持久化记录后若新旧配置字节完全一致（`lastAppliedConfig`），跳过重启；
   - `SetInboundGroups` 仅更新内存与 SQLite 并触发 `ForwardManager` 双向对账，不重写 `sing-box.json` 也不重启 `sing-box`。
   - 完整支持范围与 `sing-box` 原生限制表见 [singbox-container.md](file:///workspace/v2raymg/docs/singbox-container.md)。

---

## 5. 查缺补漏：代理工程与资源隔离 8 大深水区风险对策

### 漏洞 1：容器 Inbound 默认监听 `0.0.0.0` 导致绕过 Forward 层与访问控制
- **现状隐患**：`mihomo` 旧路径已绑 `127.0.0.1`（新 `ProtocolParams` 路径仍允许自定义 `listen`），但 `xray` `FastAddInbound`（[exec_runner.go](file:///workspace/v2raymg/pkg/proxy/containers/xray/exec_runner.go#L1900) 等多处）默认监听 `"0.0.0.0"`！由于同 Inbound 所有用户共享一把 UUID/密码，一旦后端端口暴露在公网网卡，任何扫到该端口的人都可绕过分组访问控制、绕过流量统计直接盗刷家宽流量。
- **修复方案**：将 `FastAddInbound` 默认监听地址统一收紧为 `"127.0.0.1"`（同步更新 [fast_add_inbound_test.go](file:///workspace/v2raymg/pkg/proxy/containers/xray/fast_add_inbound_test.go#L162) 单测），并对所有 `inbound_type == "chain"` 的请求**硬性锁定 `127.0.0.1`**（传入其他地址直接拒绝）。

### 漏洞 2：自环死锁风暴、管理端口 SSRF 与家宽 DDNS / 组网地址策略（已确认方案 A）
- **现状隐患**：若管理员误将 `chain_uri` 指向本节点自身的公网转发端口、容器端口或管理端口（`62789`、`9090`、`http_port`、`rpc_port`），要么瞬间形成无限代理死循环耗尽全节点 FD，要么引发通过代理探测本地管理 API 的 SSRF；反之，若直接照搬 [ssrf.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/ssrf.go#L44-L89) 一刀切封禁所有非公网 IP，则会误杀通过 **Tailscale（`100.64.0.0/10`）/ WireGuard（RFC1918）** 内网打洞接入前置机的无公网 IP 家宽。
- **定稿策略（方案 A）**：
  1. **无条件硬拦截**：未指定及 `0.0.0.0/8` 地址（`0.0.0.0/8`、`::`）、非标准/尾部点号数值 IPv4 字面量（如 `127.1`、`2130706433`、`0177.0.0.1`、`0x7f000001`、`127.0.0.1.`）、多播、云元数据与链路本地段（`169.254.0.0/16`、`fe80::/10`）、以及目标指向本机 IP / Loopback / `ProxyHost` 且端口命中 `reservedManagementPorts` 或 `DefaultForwardManager.IsPortAllocated`（覆盖已分配 Forward 端口、已声明容器端口及自定义管理预留端口）的 URI；
  2. **默认放行公网与内网组网段**：默认允许公网 IP/域名 + Tailscale CGNAT（`100.64.0.0/10`）+ RFC1918 私网段（`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`）+ IPv6 ULA（`fc00::/7`）；
  3. **Loopback 默认拦截 + 配置开关**：默认拒绝 `127.0.0.0/8` 与 `::1`，在 `end_node` 配置新增 `allow_loopback_chain_target: false`（默认 `false`，供本机 `frps` 端口映射场景按需显式开启，开启后仍硬拦截本机管理端口与 `PortAllocator` 自管端口）；
  4. **动态 DDNS 域名保鲜**：`chain_uri` 若为 DDNS 域名，在 `mihomo`、`xray`（`"targetStrategy": "AsIs"`）与 `singbox`（目标域名原样写入出站 `server`）中均原样保留域名，绝不在添加时解析固化为静态 IP，确保家宽 PPPoE 重拨换 IP 后自动随 DNS TTL 恢复。

### 漏洞 3：限速与并发控制边界（已确认：复用现有用户级限速）
- **定稿边界**：首期不引入单 Inbound 独立限速桶，直接 100% 复用现有 Forward 层的用户级带宽限速（`upload_bps` / `download_bps` $\rightarrow$ `DefaultForwardManager.userBandwidth[username]`，见 [forward_manager.go](file:///workspace/v2raymg/pkg/proxy/forward/forward_manager.go#L103)）与用户级最大客户端限制（`max_clients` $\rightarrow$ `userClientLimiters[username]`）。
- **实现注意点**：在 `FastAddInbound` 与 Forward 规则创建路径中**不暴露也不误填** `ForwardRule` 上未独立成桶的 `UploadBytesPerSec` / `DownloadBytesPerSec` 规则级字段，避免与现有用户级共享令牌桶产生覆盖串扰，保持 Forward 数据面零改动、高稳定。

### 漏洞 4：多 Inbound / 链式节点在客户端订阅中的重名覆盖与报错
- **现状隐患**：当前 [exec_runner.go](file:///workspace/v2raymg/pkg/proxy/containers/xray/exec_runner.go#L1612-L1626) 与 [subscription.go](file:///workspace/v2raymg/pkg/proxy/containers/mihomo/subscription.go#L106-L109) 生成订阅时全部使用节点 `NodeName`（忽略 `inbound.Tag()`），且 `/sub` RPC 只传 URI 字符串导致下游 [uri_convert.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/uri_convert.go#L139-L157) 反解后 `InboundTag` 为空。当同一前置机挂载“上海电信家宽”、“北京联通家宽”等多个同协议链式 Inbound 时，Clash（[clash.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/converter/clash.go#L769)）与 Surge（[surge.go](file:///workspace/v2raymg/pkg/proxy/core/subscription/converter/surge.go#L249)）会产出完全同名的节点直接报错拒绝加载！
- **修复方案**：
  1. 支持创建时指定 `remark`（未传且为 `chain` 时自动取 `chain_uri` 的 `#fragment`，仍为空则回退 `inbound.Tag()`）；
  2. 链式 Inbound 的订阅基础 `NodeName` 直接采用 `remark` / 后端代理名（均为空回退 `inbound.Tag()`），不再拼接前置节点名；直连有备注时仍输出 `<NodeName>-<remark>`；
  3. 全部客户端格式（`Clash`、`Surge`、`Qv2ray`、`Common`/Base64）统一输出 `🌿 <PROTO>_<Name>`（`ext_sub` 保留原名），发生重名时对全部重复项按 `_01`、`_02` 去重。

### 漏洞 5：UDP / QUIC 跨链式承载兼容性与 MTU 分片陷阱
- **协议组合指引**：
  - **后端为 TCP 类代理（VLESS / VMess / Trojan / SS / AnyTLS）**：`mihomo`、`xray` 与 `singbox` 均支持 UDP-over-TCP（UoT / XUDP；`singbox` VLESS 出站设 `"packet_encoding": "xudp"`），客户端 DNS/游戏/QUIC UDP 流量可正常封装穿透；
  - **后端为裸 `http(s)://` 代理**：HTTP CONNECT **仅支持 TCP**，不支持 UDP 转发（文档与日志明确提示）；
  - **双层 QUIC 套娃预警**：若前置入口选 `hy2`/`tuic` 且后端家宽也是 `hy2`/`tuic`，虽 `mihomo` 支持拨号，但双层加密叠加会使内层 QUIC 负载超过外层 ~1200B MTU 阈值导致握手超时或吞吐骤降。**最佳实践**：前置机入口优先使用 `vless+reality/tls` 或 `anytls`（TCP），后端家宽按线路质量选 `hy2`（带 `mport` 防 QoS）或 `vless`/`ss`/`socks5`。

### 漏洞 6：后端 URI 凭据全链路脱敏（日志 / HTTP / MCP）
- `chain_outbound_uri` 含家宽密码/UUID，仅存储在本地 SQLite `inbounds` 表供 `Restore` 重放；
- 日志统一调用 `chain.RedactURI`；`GET /api/inbounds` 与对应 MCP 工具 `list_inbounds` 仅输出 `inbound_type`、`groups`、`remark`、`chain_protocol` 与脱敏后的 `chain_target`（`host:port`），**绝不在任何只读 API 或 MCP 响应中回显原始 `chain_uri`**。

### 漏洞 7：流量计费口径清晰化
- 严格遵守 [PROJECT_GUIDE.md](file:///workspace/v2raymg/PROJECT_GUIDE.md#L69) 决策 #5：流量统计 100% 取自 Forward 层 `TrafficCounter`（键为 `{container}:{inboundTag}:{username}`）。链式 Inbound 上产生的流量天然计入对应授权用户的累计与增量统计，且在 `GetBandwidthStats` 中可按 `inboundTag` 单独观测每条家宽线路的实时上下行负载，无需改动计费采集器。

### 漏洞 8：仓库三大 CI 架构守卫 100% 对齐
- 新增/扩展 HTTP 接口一律走 `Endpoint[Req, Resp]` + `registerEndpoint` 自动暴露为 MCP Tool（通过 `TestMCP_RouteDriftGuard`）；
- 新增路由同步登记 [e2e_covered_routes.txt](file:///workspace/v2raymg/pkg/http/testdata/e2e_covered_routes.txt) 并在 [cluster_e2e_api_test.go](file:///workspace/v2raymg/pkg/proxy/systemtest/cluster_e2e_api_test.go) 补充 3 节点真集群跨节点断言（通过 `TestRouteCoverage`）；
- 新增 gRPC 方法同步登记 [end_node_server.go](file:///workspace/v2raymg/pkg/rpc/server/end_node_server.go#L96-L136) `methodRspMap`，并更新 [PROJECT_GUIDE.md](file:///workspace/v2raymg/PROJECT_GUIDE.md) 与 `cmd/cli/`。

---

## 6. 接口契约与分阶段实施路线

### 6.1 核心 API 契约（向后兼容 + 自动同步 MCP）

1. **`POST /api/inbound/fast`（MCP: `fast_add_inbound`）扩展字段**：
   ```json
   {
     "target": "hk-front-01",
     "container": "mihomo",
     "tag": "chain-sh-telecom",
     "remark": "上海电信家宽",
     "protocol": "vless",
     "security": "reality",
     "reality_target": "www.microsoft.com:443",
     "inbound_type": "chain",
     "chain_uri": "hy2://user:pass@sh-home.ddns.example:28443?sni=bing.com&insecure=1&mport=20000-40000#SH-Home",
     "groups": ["home-sh", "internal-vip"]
   }
   ```
   - 不传 `inbound_type`、`chain_uri`、`groups` 时，行为与现有直连公开 Inbound 100% 一致。
2. **`PUT /api/inbounds/groups`（新增，MCP: `set_inbound_groups`，gRPC: `SetInboundGroups`）**：
   ```json
   {
     "target": "hk-front-01",
     "container": "mihomo",
     "name": "chain-sh-telecom",
     "groups": ["home-sh"]
   }
   ```
   - 支持跨节点（`target`）对任意容器（`xray` / `mihomo` / `singbox` / `hysteria` / `snell`）下的已有 Inbound 动态更新允许的用户组；
   - 传 `"groups": []` 即清空覆盖，继承 `node.groups` 默认可见性（集群模式下空 `node.groups` 严格 Fail-Closed）；
   - 不触碰代理内核、不断开仍然合法的长连接，即时持久化并执行双向 `reconcileUsersForInbound(name)` 回收失权用户端口 / 分配新授权用户端口。
3. **`POST /api/user` & `PUT /api/user` & `GET /api/user`（MCP: `add_user` / `update_user` / `list_users`）**：
   - 使用统一 `"group"` 字段参与入站/节点分组访问控制（非空 inbound `groups` 覆盖 `node.groups`，空 inbound `groups` 继承 `node.groups`；`PUT /api/user` 省略或传 `""` 保持原样）。
4. **`GET /api/inbounds` & `GET /api/containers`（MCP: `list_inbounds` / `list_containers`）增强返回**：
   - `GET /api/inbounds` 每个条目返回 `container`、`name`、`inbound_type`（`"direct"`/`"chain"`）、`groups`、`remark`、以及链式专有的脱敏 `chain_protocol` 与 `chain_target`；
   - `GET /api/containers` 每个容器增加 `supports_chain` 能力标识。

### 6.2 4 阶段落地实施计划

| 阶段 | 核心交付内容 | 验证门禁 |
| :--- | :--- | :--- |
| **Phase 1：存储迁移、存量加固与统一分组控制** | SQLite Migration 18；修复 `server.go` 首启分组顺序、`UserSpec.Clone()`、`ReleaseInboundPorts` 残留、`RotateUserPortForInbound` UDP 退化、`xray` 默认 `127.0.0.1`；落地 `CanUserAccessInbound`（含集群模式空 `user.group` / 空 `node.groups` Fail-Closed + `log.Warn`）、集群同步 Hash、4 容器数据面+控制面过滤、`PUT /api/inbounds/groups` 动态改组与订阅防重名 | `usermanager`、`store`、`http`、`containers/*` 单元测试全绿 |
| **Phase 2：`codec` 补齐与 `chain` 解析/防环/渲染包** | 新增 `codec/{socks5,http}.go` 并修复 5 处家宽解码缺口；实现 `pkg/proxy/core/chain`（方案 A 防自环/组网地址校验、`RenderMihomoProxy`、`RenderXrayOutbound`、`RedactURI`） | 覆盖各协议 URI 矩阵、Tailscale/RFC1918/Loopback 准入、IPv6/DDNS 与脱敏表驱动单测 |
| **Phase 3：`mihomo` & `xray` 动态链式出站** | `ChainCapable` 接口与跨容器全局 `tag` 前置查重；`mihomo`（`rule` 模式 + `IPv6` + `listener.proxy`）与 `xray`（`RoutingService` + `stdin:` 零泄漏时序 + `Restore`/`Restart` 重放） | 容器生命周期、失败回滚、进程重启恢复单测 |
| **Phase 4：真双跳系统测试与 3 节点集群 E2E** | 编写前置容器 $\rightarrow$ 模拟家宽后端 $\rightarrow$ Echo Server 真双跳连通性、远端 DNS 零泄漏、后端宕机 Fail-Closed 测试；补齐 `TestClusterE2E`（含 `PUT /api/inbounds/groups` 跨节点验证）、`TestRouteCoverage`、`TestMCP_RouteDriftGuard`、`cmd/cli` 与 `PROJECT_GUIDE.md` | 全量测试 + 真双跳集成测试 + 3 节点集群 E2E 全绿 |

---

## 7. 已确认的设计决策记录

1. **后端 `chain_uri` 地址准入策略（方案 A）**：无条件硬拦截本机管理端口/已分配代理端口自环与云元数据段（`169.254.0.0/16`）；默认放行公网地址 + Tailscale（`100.64.0.0/10`）+ WireGuard/内网（RFC1918、`fc00::/7`）；默认拦截 `127.0.0.0/8` / `::1`，提供 `end_node.allow_loopback_chain_target` 开关按需放行本机 `frps` 映射端口。
2. **Inbound 允许用户分组支持运行期动态修改**：`inbound_type` 与 `chain_uri` 仅新建时锁定不可变；提供 `PUT /api/inbounds/groups`（及 MCP `set_inbound_groups` / gRPC `SetInboundGroups`）支持跨节点、跨全部 4 容器免重启动态修改 `groups`，即时持久化并双向重算 Forward 端口分配与回收。
3. **限速策略保持精简**：首期不引入 Inbound 级共享限速桶，完全复用现有用户级带宽限速（`upload_bps` / `download_bps`）与客户端数限制（`max_clients`）。
