# Singbox Container 设计与运维指南

## 1. 概述与适配模式

`singbox` 容器（实现位于 [pkg/proxy/containers/singbox/](file:///workspace/v2raymg/pkg/proxy/containers/singbox/container.go)，工厂在 [cmd/server.go](file:///workspace/v2raymg/cmd/server.go#L22) 注册，容器类型为 `"singbox"` 并支持 `"sing-box"` 别名归一化）为 `v2raymg` 引入基于官方 `SagerNet/sing-box`（实机验证版本 `v1.14.8`）的多入站与链式代理能力。

按 [container-design-principles.md](file:///workspace/v2raymg/docs/container-design-principles.md) 的规范与接口对照：

| Checklist 项 | 值 |
|---|---|
| 原则 1（外部进程） | 是 — 通过 `pkg/proxy/tools/process.Runner` 托管外部 `sing-box` 进程，不嵌入 `sing-box` Go 库 |
| 二进制来源 | GitHub Releases `SagerNet/sing-box`（自动下载支持 `linux/amd64`、`linux/arm64`，SHA-256 校验与原子替换回滚） |
| 原则 2（适配模式） | **Mode B 多入站容器契约**：对外支持多入站动态增删、`ChainCapable`（1:1 链式出站）、`InboundGroupUpdater`、`InboundMetaProvider`、`ChainRelayEndpointProvider`、`Restorable`、`StateProvider`、`Closable` 与 `PortDeclarator`。因 `sing-box` 原生缺少 `SIGHUP` 与运行时增删 listener API，入站/配置变更内部采用「pre-flight `sing-box check` → 原子 `0600` 配置写入 → 平滑重启与失败回滚」机制 |
| 原则 3（用户路径） | 完全对齐 — 每个 inbound 在 `sing-box` 侧仅写一把共享凭据（`users: [{"name": "default", ...}]` 或 SS 顶层 `password`），全部 per-user 端口隔离、限速、连接数限制与流量统计均走 `UserManager` + `ForwardManager` |
| 协议层差异 | 沿用 `contracts.Protocol` 与 `protocolparams.ProtocolParams`，支持 7 种入站协议与 10 种链式出站协议；对 `sing-box` 原生不支持的能力在校验/渲染阶段显式拒绝 |

---

## 2. 架构与文件结构

```text
客户端 ── 公网每用户独立端口 ──┐
                                │  ForwardManager (TCP / UDP Relay、限速、统计、groups 门控)
                                ▼
                         127.0.0.1:<inboundPort>
                                │
                                ▼
       sing-box 进程 (sing-box run -c <ConfigFilePath> -D <DataDir>)
         ├── direct 入站 ──▶ route.final = "direct"
         ├── shadow-tls SS 入站:
         │     shadowtls (<tag>, 127.0.0.1:<port>) ──detour──▶ shadowsocks (<tag>__ss, 无端口)
         └── chain 入站 (强制 127.0.0.1)
               └── route rule {"inbound":[...], "action":"route", "outbound":"__chain_out__:<tag>"}
                     └── render_singbox.go 渲染出站（含 shadowtls companion + detour）
```

### 核心文件

- [register.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/register.go) — `init()` 注册 `contracts.ContainerSingbox` 工厂并装配 `StoreMgr` / `UserManager` / `PortClaimer`
- [config.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/config.go) — `SingboxConfig` 解码校验及 `PortDeclarator`（`ManagementPorts() == nil`、`FixedInboundPorts() == nil`）
- [inbound.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/inbound.go) — `SingboxInbound` 模型、`Validate()` 协议不变量、`ToNative()`/`FromNative()`、非敏感 `Extra()`/`Config()`、Forward 端口生命周期与自有证书路径提取
- [adapter.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/adapter.go) — `protocolparams.Parse` → `FromProtocolParams` 适配、非环回监听告警、错误信息映射
- [config_builder.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/config_builder.go) — 确定性 `BuildConfig`（按 `Tag()` 排序生成 `sing-box v1.14+` JSON 配置）
- [process.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/process.go) — `ensureBinary`、pre-flight `sing-box check`、`0600` 原子写入、`WaitReady`、平滑重启回滚及崩溃自愈
- [container.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/container.go) — `SingboxContainer` 生命周期、并发锁序（`BaseContainer.opMu -> inboundsMu -> procMu -> lifecycleMu -> mu`）、`FastAddInbound`/`RemoveInboundConfig`/`Reload`/`Restore`、`SetInboundGroups`、引用计数证书清理、30s `reconcileDrift` 与幂等 `Close()`
- [subscription.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/subscription.go) — `GetUserSubscriptions` 覆盖全部 7 协议与 5 传输层并兼容 Clash / Surge / Qv2ray / Base64 订阅转换
- [chain_relay.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/chain_relay.go) — `ChainRelayEndpointProvider`（`ResolveRelayTarget` / `BuildRelayURI`）与 `chain_ref` 辅助函数
- [updater.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/updater.go) — `SagerNet/sing-box` GitHub Release 拉取、SHA-256 校验、安全 `.tar.gz` 解包、原子替换与重启失败自动回滚
- [render_singbox.go](file:///workspace/v2raymg/pkg/proxy/core/chain/render_singbox.go) — `RenderSingboxOutbounds` 渲染 10 种链式出站协议

---

## 3. 配置说明

### 3.1 `SingboxConfig` 字段与默认值

> 注：配置文件 `containers:` 段已标记为废弃（仅用于首次启动引导写入 SQLite `container_states`），推荐运行期通过 `PUT /api/containers/singbox`（或 `PUT /api/containers/sing-box`）动态启停。

```yaml
containers:
  containers:
    - type: singbox
      enabled: false
      config:
        binary_path: /usr/local/bin/sing-box
        config_file_path: /etc/v2raymg/sing-box.json   # 缺省时也接受 config_file 别名
        data_dir: /var/lib/v2raymg/sing-box
        release_tag: latest
        auto_download: true
        log_level: info
```

| 配置键 | 类型 | 默认值 | 说明 |
|---|---|---|---|
| `binary_path` | string | `/usr/local/bin/sing-box` | `sing-box` 可执行文件路径（非空） |
| `config_file_path` | string | `/etc/v2raymg/sing-box.json` | 渲染后的 JSON 配置文件路径；未传且传入非空 `config_file` 别名时回退使用 `config_file` |
| `data_dir` | string | `/var/lib/v2raymg/sing-box` | `sing-box -D` 工作目录，同时作为 `CertScratchDir()` 存放自动生成的自签/PEM 证书与临时校验文件 |
| `release_tag` | string | `latest` | `SagerNet/sing-box` GitHub Release tag（用于启动时 `auto_download` 及容器级 `Container.Update()` 默认目标；注：当前 HTTP `POST /api/update` 仅路由至 `xray`） |
| `auto_download` | bool | `true` | 启动时若 `binary_path` 不存在，是否自动从 GitHub Release 下载校验；设为 `false` 仅禁用启动自动下载，显式调用 `Container.Update()` 仍可用（`Updater` 始终初始化） |
| `log_level` | string | `info` | `sing-box` 日志级别（自动转小写），允许：`trace` \| `debug` \| `info` \| `warn` \| `warning` \| `error` \| `fatal` \| `panic` |

- **端口声明（`PortDeclarator`）**：`sing-box` 不开启独立管理/控制端口，`ManagementPorts()` 与 `FixedInboundPorts()` 均返回 `nil`；所有入站端口均通过进程级 `PortClaimer` 动态申请与释放。
- **运行期覆盖安全边界**：通过 `PUT /api/containers/singbox` 传入 `config` 时，`container.ValidateRuntimeConfigOverride` 会递归（不区分大小写）拒绝覆盖 `binary_path`、`config_file`、`config_file_path`、`data_dir`、`cert_file`、`key_file`；允许在启用前传入 `log_level`、`release_tag`、`auto_download` 等非路径参数。

### 3.2 生成配置结构（`sing-box v1.14+`）

`BuildConfig` 生成的 JSON 严格遵循 `sing-box v1.14+` Schema：

- `log`：`{"level": "<log_level>", "timestamp": true}`
- `dns`：`{"servers": [{"type": "local", "tag": "local"}]}`（不使用已在 v1.14 移除的 legacy DNS 格式）
- `inbounds`：按 `Tag()` 字典序确定性排列；不发射已在 v1.13 移除的 inbound 级 `sniff` / `domain_strategy` 字段；`Reality` TLS 块严格不携带 `certificate_path` / `key_path`
- `outbounds`：固定以 `{"type": "direct", "tag": "direct"}` 开头，后接各 `chain` 入站渲染的出站（`__chain_out__:<tag>`；`shadow-tls` 额外伴生 `__chain_out__:<tag>:shadowtls` 并以 `detour` 串联）
- `route`：`{"default_domain_resolver": "local", "final": "direct", "rules": [...]}`；每条 `chain` 入站对应一条 `{"inbound": [...], "action": "route", "outbound": "__chain_out__:<tag>"}`（`shadow-tls` 入站同时匹配主 `tag` 与内部 `<tag>__ss`）

---

## 4. 生命周期与关键机制

1. **启动流程（`Start`）**：
   - 启动 `singboxSession`、用户事件处理协程（`UserEventAdd`/`Update`/`Remove`/`Expire`）与 30s `reconcileDrift` 周期对账；
   - 从 SQLite `InboundStore` 加载持久化 `singbox` 入站记录（对 `chain` 记录再次校验 URI 并强制夹紧 `127.0.0.1`），先用 `BuildConfig` 校验渲染；
   - 若二进制不存在且 `auto_download: true`，在 `inboundsMu`/`procMu` 锁外调用 `Updater.EnsureInstalled`（仅持 `downloadMu`，避免与 `Update()` 的 `Updater.mu` 形成 AB-BA 死锁）；
   - 重新加锁并复核 `!c.isClosed()`（防止下载期间 `Close()` 后误拉起子进程），再执行 pre-flight `sing-box check -c <tmp> -D <dataDir>`（`0600` 临时文件）；
   - 原子写入 `config_file_path`（权限 `0600` + `fsync` + `rename`），拉起 `sing-box run -c <ConfigFilePath> -D <DataDir>`；
   - 执行 `WaitReady`（若存在 TCP 入站，环回拨测全部 TCP 监听端口直至就绪；若仅含 UDP 入站或 0 入站，执行 200ms 进程存活稳定性检测）；
   - 探测 `sing-box version` 缓存版本号，最后调用 `reconcileUsers()` 为有权限用户分配 `ForwardManager` 端口。
2. **运行时入站/配置变更（`FastAddInbound` / `RemoveInboundConfig` / `Reload`）**：
   - **Pre-flight 拦截与显式快照分离**：`applyConfigLocked` / `applyConfigRunningLocked` 显式接收 `(prevSnapshot, nextSnapshot)`；`addInboundLocked` 仅在配置校验与进程重启成功之后才写入 `c.inbounds[tag]`。任何运行时变更先构造全量新 JSON 并运行 `sing-box check -c <tmp> -D <dataDir>`；若校验失败直接报错返回，**运行中进程与磁盘配置不受任何影响**；
   - **原子替换与回滚**：`check` 通过后备份上一版配置，优雅停止旧进程，以 `0600` 原子写入新配置并启动新进程、`WaitReady`（针对 `nextSnapshot`）；若写入、启动或就绪探测任一步失败，自动写回上一版配置并重启旧进程（仅对 `prevSnapshot` 执行就绪探测，不会误拨失败新入站的端口）；
   - **资源事务清理**：`FastAddInbound` 写库或应用配置失败时自动删除刚写入的 store 记录并归还 `PortClaimer` 端口；`RemoveInboundConfig` 在运行中先对删后配置执行 pre-flight `sing-box check`，通过后再按「标记 `removed` → `ReleaseAllUserPorts` → 更新配置（若仍失败则恢复 `removed=false` 并在释放 `inboundsMu` 后立即调用 `reconcileUsersForInbound(tag)` 重建转发端口）→ 删除 store 记录 → 归还端口 → 引用计数清理 v2raymg 自有（`pem`/`self_signed`）证书/私钥文件（共享证书仅在最后一个引用入站删除后移除）」执行。
3. **幂等 `Restore(ctx)`**：
   - 从 `InboundStore` 重载当前有效记录，清理已失效/改口入站的残留 Forward 规则与端口；
   - 若进程正在运行且新渲染 JSON 字节与 `lastAppliedConfig` 完全一致，**直接跳过重启**（保持进程 PID 与现有连接不断）。
4. **免重启分组变更（`SetInboundGroups`）**：
   - 校验并归一化 `groups`（`contracts.NormalizeGroups`），在 `inboundsMu` 内原子更新内存并持久化至 `InboundStore`（写库失败立即回滚内存）；
   - 随后通过 `reconcileUsersForInbound(tag)` 在 `ForwardManager` 层即时增删用户转发端口；**全程不修改 `sing-box.json` 也不重启 `sing-box` 进程**。
5. **自愈与优雅关闭**：
   - `reconcileDrift()` 每 30s 对账用户权限与端口映射，并在 `BaseContainer.State() == Running` 但子进程意外退出时自动重新 `check` 并拉起 `sing-box`；
   - `Close()` 通过 `sync.Once` 幂等停止对账循环、session 与 `UserManager` 订阅，无协程泄漏。
6. **二进制升级（`Updater`）**：
   - `NewSingboxContainer` 始终初始化 `Updater`（不受 `auto_download: false` 影响）；内部拆分为 `mu`（`Update` 启停互斥）、`downloadMu`（下载/校验/解包互斥）与叶锁 `swapMu sync.RWMutex`（写锁保护 `SwapAtomic`/`Rollback`，`withBinaryRLock` 读锁保护 `check`/`run`/`version` 执行）；
   - 仅允许 `linux/amd64` 与 `linux/arm64`，按 `sing-box-<ver-without-v>-linux-<arch>.tar.gz` 匹配资产；
   - 校验 Release `digest`（`sha256:...`）或 `.sha256sum`；解包仅提取常规文件 `sing-box`（上限 256 MiB，拒绝绝对路径、`\`、`..` 及软/硬链接）；
   - 原子替换二进制后重启并执行 `WaitReady`，若就绪失败自动通过 `BinarySwapper.Rollback` 回滚旧二进制。

---

## 5. 能力支持矩阵

### 5.1 入站协议、传输层与安全模式（7 种协议）

| 协议 | 支持传输层（`transport`） | 安全模式（`security`） | 转发网络 | 关键参数与实现细节 |
|---|---|---|---|---|
| `vless` | `tcp`（默认）、`ws`、`grpc`、`httpupgrade`、`h2`（`http` 映射到 sing-box `"http"`） | `none`、`tls`、`reality` | TCP | 可选 `flow: "xtls-rprx-vision"`（仅限 `tcp` + `tls`/`reality`）；`decryption` 仅支持空或 `"none"` |
| `vmess` | `tcp`、`ws`、`grpc`、`httpupgrade`、`h2` | `none`、`tls`、`reality` | TCP | 入站 JSON 使用 camelCase `alterId` |
| `trojan` | `tcp`、`ws`、`grpc`、`httpupgrade`、`h2` | `tls`、`reality`（必填其一） | TCP | 不支持 `security=none` 与 `flow` |
| `shadowsocks` | `tcp`（原生） | `none` | TCP | 支持经典 AEAD（`none` / `aes-{128,192,256}-gcm` / `{x,}chacha20-ietf-poly1305`）与 `2022-blake3-{aes-128-gcm,aes-256-gcm,chacha20-poly1305}`；`!udp` 时设 `"network": "tcp"`。**原生支持 `plugin: "shadow-tls"`（v1/v2/v3）**：主监听为 `shadowtls`（`version` 默认 `3` 并开启 `strict_mode: true`；`plugin_host` 必填；v2/v3 必填 `plugin_password`），经 `detour` 转入内部无端口 `shadowsocks` 入站 `<tag>__ss`（显式绑定 `"listen": "127.0.0.1"` 与 `"network": "tcp"`，避免占用未预留环回或 UDP 端口） |
| `hysteria2` | QUIC 固定（不填或 `"quic"`） | `tls`（必填 `cert_file`+`key_file`，默认 ALPN `["h3"]`） | **UDP** | 可选 `obfs: "salamander"`（需 `obfs_password`）、`up`/`down`（换算为整数 `up_mbps`/`down_mbps` ≥ 1）、`ignore_client_bandwidth`、`masquerade`（`http(s)://...`、`file://...`/`file:...`、`proxy:http(s)://...`） |
| `tuic` | QUIC 固定（不填或 `"quic"`） | `tls`（必填 `cert_file`+`key_file`，默认 ALPN `["h3"]`） | **UDP** | 校验 `uuid` + `password`；服务端写入 `congestion_control`（默认 `"bbr"`，可选 `cubic`/`new_reno`）、`zero_rtt_handshake`、`heartbeat`；`udp_relay_mode`（`native`/`quic`）与 `disable_sni` 通过订阅透传客户端 |
| `anytls` | TCP 固定（不填或 `"tcp"`） | `tls`（必填 `cert_file`+`key_file`） | TCP | 服务端写入 `password` 与按行拆分的 `padding_scheme`（`[]string`）；`idle_session_check_interval_seconds` / `idle_session_timeout_seconds` / `min_idle_session` 与 `utls_fingerprint` 作为客户端订阅参数透传 |

> **TLS 与 Reality 校验约定**：
> - 所有启用 `security=tls` 的入站（`vless`、`vmess`、`trojan`、`hysteria2`、`tuic`、`anytls`）均强制要求提供 `cert_file` + `key_file`（匹配 `sing-box check` 校验），支持 `min_version`（`1.0`..`1.3`），显式拒绝 `reject_unknown_sni`；
> - `security=reality`（`vless`、`vmess`、`trojan`）支持 `max_time_diff`（渲染为 `reality.max_time_difference`）与**单个** `server_names` 条目（`len(reality_server_names) > 1` 与 `reality_min_client_ver` 均在 `Validate()` 显式拒绝，避免静默截断或丢弃）。

### 5.2 链式出站协议（`RenderSingboxOutbounds`，10 种协议）

所有 `chain` 入站强制绑定 `127.0.0.1`（创建与 `Restore` 均夹紧），由 [render_singbox.go](file:///workspace/v2raymg/pkg/proxy/core/chain/render_singbox.go) 将解析后的 `OutboundSpec` 渲染为 `sing-box` 出站，目标域名按原样保留以支持动态 DDNS：

| 出站协议 | 渲染行为与支持范围 |
|---|---|
| `vless` | `uuid`、`packet_encoding: "xudp"`、可选 `flow: "xtls-rprx-vision"`（仅 TCP + TLS/Reality）；支持 TLS / uTLS（15 种 sing-box 指纹）/ Reality（自动启用 uTLS 默认 `"chrome"`，`public_key` 归一为 RawURL Base64，校验偶数长度 <= 16 位 hex `short_id`）及 `tcp`/`ws`/`grpc`/`h2`(`"http"`)/`httpupgrade` |
| `vmess` | `uuid`、`security`（`auto`/`none`/`zero`/`aes-128-cfb`/`aes-128-gcm`/`chacha20-poly1305`）、snake_case `alter_id`、TLS/uTLS/Reality 及 `tcp`/`ws`/`grpc`/`h2`/`httpupgrade`（显式拒绝非 `none` `header_type`） |
| `trojan` | `password`、TLS（默认开启）/uTLS/Reality 及 `tcp`/`ws`/`grpc`/`h2`/`httpupgrade` |
| `shadowsocks` | `method`、`password`；`shadow-tls` 渲染 `[companionShadowTLS, primaryShadowsocks]`（`type: "shadowtls"`、`tls.enabled: true`、可选 uTLS 与 v1–v3 + `detour`）；`obfs-local`/`simple-obfs`/`obfs` 归一为内置 `plugin: "obfs-local"`（`obfs=http\|tls;obfs-host=...`）；`v2ray-plugin` 支持 `mode=websocket\|quic`（`quic` 强制 TLS）、`tls`、`host`、`path`、`insecure`、`mux` |
| `hysteria2` | `password`、`server_port` 或 `server_ports`（将单端口 `p` 与 `a-b` 归一为 `sing-box` 要求的 `"p:p"` / `"a:b"` 切片）；支持 `salamander` 与 `gecko` 混淆（均必填 `obfs_password`）及 `tls.certificate_public_key_sha256`（仅接受 32 字节 Base64 SPKI，支持剥离 `sha256/` 前缀） |
| `tuic` | 校验 `uuid` + `password`，支持 `congestion_control`（`cubic`/`new_reno`/`bbr`）、`udp_relay_mode`（`native`/`quic`）、`tls`（含 `disable_sni`） |
| `anytls` | `password`、`tls` + uTLS |
| `socks5` | 渲染为 `type: "socks"`、`version: "5"`，可选 `username` / `password` |
| `http` / `https` | 渲染为 `type: "http"`，可选 `username` / `password` 与 `tls` + uTLS |
| `snell` | `psk`，支持 `version: 4`（含 `obfs_mode: none\|http\|tls` 与 `obfs_host`）与 `version: 6`（不带 `obfs_mode`/`obfs_host`） |

### 5.3 订阅输出、统一 Detail 脱敏与集群 `ChainRelay`

- **订阅（`GetUserSubscriptions`）**：校验 `CanUserAccessInboundByUsername` 与 Forward 映射端口后，按 `🌿 <PROTO>_<Name>` 命名输出覆盖全 7 协议 / 5 传输层的标准 URI 与 `Extensions`（对 `"self_signed"` 证书或显式 `skip_cert_verify` 自动标记客户端跳过校验），直接兼容 Clash / Surge / Qv2ray / Base64 订阅转换。
- **集群内联动下游（`ChainRelayEndpointProvider`）**：全部 7 种 `direct` 入站均可作为 `chain_target` 的出口节点目标（`ResolveRelayTarget` + `BuildRelayURI`）；复用入站共享凭据（`NeedsAuthToken: false`），`hysteria2`/`tuic` 分配 UDP Relay 其余分配 TCP Relay，严格拒绝指向 `chain` 入站以防嵌套。
- **统一详情与 MCP 脱敏**：HTTP Admin `GET /api/inbound` 返回包含 `protocol_params` 的完整 `Detail` JSON（且不暴露 `chain_uri`/`chain_outbound_uri`）；MCP `get_inbound` 通过 `inbound.SanitizeDetailJSONForMCP` 对 `uuid`、`password`、`passwd`（含 `plugin_opts.passwd`）、`obfs_password`、`private_key`、`certificate_path`/`tls`/`ech` 密钥等全部敏感字段递归脱敏为 `"[REDACTED]"`。

---

## 6. `sing-box` 原生限制清单（已实机核验）

以下不支持项**仅源于 `sing-box` 内核原生限制**（基于 `sing-box v1.14.8` 实机 `schema` / `check` / `run` 验证与 [inbound.go](file:///workspace/v2raymg/pkg/proxy/containers/singbox/inbound.go)、[render_singbox.go](file:///workspace/v2raymg/pkg/proxy/core/chain/render_singbox.go) 实现核对），均在 `Validate()` 或 `RenderSingboxOutbounds()` 阶段直接返回明确错误，避免写入无效配置：

| 能力 / 特性 | 影响范围 | `sing-box` 原生限制原因 | 推荐替代方案 |
|---|---|---|---|
| **`xhttp` / `splithttp` 传输** | 入站与链式出站 | `sing-box` 传输层未实现 `xhttp` / `splithttp`（`sing-box check` 报错 `unknown transport type`） | 入站或链式出站需使用 `xhttp`/`splithttp` 时，改用 `xray` 或 `mihomo`（VLESS）容器 |
| **VMess 出站 `header_type`（TCP HTTP 伪装）** | 链式出站 | `sing-box` VMess 出站不支持 TCP header obfuscation（仅支持空值或 `"none"`） | 需使用 VMess TCP HTTP 伪装出站时，改用 `xray` 或 `mihomo` |
| **TLS `reject_unknown_sni`、Reality 多 `server_names` 与 `min_client_ver`** | 入站 | `sing-box` 入站 `InboundTLSOptions`/`InboundRealityOptions` 不提供 `reject_unknown_sni` 与 `min_client_ver`，且 `tls.server_name` 仅支持单字符串，因此入站校验显式拒绝这三项以避免静默截断/失效 | Reality 仅配置单个 `reality_server_names`；如需多 SNI 或 `reject_unknown_sni` / `min_client_ver`，请改用 `xray` / `mihomo` |
| **VLESS 非 `none` 后量子 `encryption`/`decryption` 与 legacy `xtls` 安全模式** | 入站与链式出站 | `sing-box` VLESS 入站无 `decryption` 字段、出站无 `encryption` 字段（`unknown field`），且已无 legacy `xtls` 安全模式 | 需要 ML-KEM 后量子 VLESS 加解密请改用 `xray`；`xtls` 请迁移至 `tls`/`reality` + `flow: "xtls-rprx-vision"` |
| **非 TCP+TLS/Reality 的 VLESS `flow`，以及 Trojan `flow`** | 入站与链式出站 | `sing-box` 仅在 VLESS over TCP + TLS/Reality 上接受 `flow: "xtls-rprx-vision"`，拒绝其他 flow 值或搭配 `ws`/`grpc`/`h2`/`httpupgrade`/明文；Trojan 入站与出站均不存在 `flow` 字段（`unknown field "flow"`） | VLESS 仅在 TCP+TLS/Reality 下使用 `xtls-rprx-vision`；Trojan 留空 `flow` |
| **Shadowsocks 入站 SIP003 插件（`obfs-local` / `simple-obfs` / `v2ray-plugin` / `kcptun`）** | 入站（以及出站不支持 `kcptun`） | `sing-box` 的 `shadowsocks` 入站没有 `plugin` 字段（`unknown field "plugin"`），故入站侧无法挂载外部 SIP003 插件。注意：**`shadow-tls`（v1–v3）在入站与出站均原生支持**（通过伴生 `shadowtls` + `detour`）；链式出站侧支持内置 `obfs-local`（兼容 `simple-obfs`/`obfs` 别名）与 `v2ray-plugin`，拒绝 `kcptun` 等未内置插件 | 入站需 `obfs` / `v2ray-plugin` 请改用 `mihomo` 容器；优先使用 `singbox` 原生支持的 `shadow-tls` |
| **Hysteria2 链式出站 hex / 证书哈希 `pinSHA256`** | 链式出站 | `sing-box` 的 `tls.certificate_public_key_sha256` 仅匹配 **32 字节 Base64 编码的 SPKI（SubjectPublicKeyInfo）SHA-256**（`render_singbox` 允许可选 `sha256/` 前缀并归一化为标准 Base64）；64 位 hex 或整张证书哈希虽在 Mihomo `fingerprint` 可用，但在 `sing-box` 运行期 TLS 握手必然失败，因此渲染阶段显式拒绝并提示 | 提供标准的 32 字节 Base64 SPKI `pinSHA256`，或改用 `mihomo` 容器作为链式入口 |
| **Snell 链式出站 v1–v3、v5 及 v6 混淆参数** | 链式出站 | `sing-box` 的 `snell` 出站**仅支持 `version: 4`（支持 `obfs_mode: none\|http\|tls` + `obfs_host`）与 `version: 6`（不支持 `obfs_mode`/`obfs_host`）**；`v1`、`v2`、`v3`、`v5`（含未指定版本回退为 `v5`）均被 `sing-box` 拒绝（`snell: unsupported version` / `missing version`） | 需串联 Snell v1–v3 或 v5 节点时（含 `chain_target` 指向 `snell` 容器默认 v5），请使用 `mihomo` 容器作为链式入口 |
| **无重启热更新监听配置（Listener Hot Reload）** | 入站增删 / `Reload` / 配置变更型 `Restore` | `sing-box` 不支持 `SIGHUP` 重载配置文件，也不提供运行时增删 listener 的控制 API，因此修改监听配置必须经 `sing-box check` 校验后平滑重启进程（有失败自动回滚保护）。注意：**`SetInboundGroups`（`PUT /api/inbounds/groups`）为真零重启**，仅更新 `ForwardManager` 规则而不触碰 `sing-box` 进程 | 需要频繁热增删入站且要求现有长连接零中断时，请选用 `xray` 或 `mihomo` 容器 |

---

## 7. 验证命令

```bash
# 包级单测（如工作区存在 tmp/singbox-bin/sing-box 会自动触发真实二进制 schema check 与生命周期测试）
go test ./pkg/proxy/containers/singbox/... ./pkg/proxy/core/chain/... -count=1

# 真实 sing-box 二进制集成与双跳/集群 E2E 测试
SINGBOX_BIN=/path/to/sing-box go test ./pkg/proxy/systemtest -tags=integration -run Singbox -v
```
