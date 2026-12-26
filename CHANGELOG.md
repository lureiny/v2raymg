# CHANGELOG.md

> 从 v2.6.0 起,发布条目以 `## <日期> — <版本> <主题>` 开头。完整的设计取舍写在
> 对应的 annotated tag message 里(`git tag -l --format='%(contents)' v2.9.0`),
> 这里只留"改了什么、升级要注意什么"。

## 2026-12-26 — v2.19.2 修复链式代理 TCP 半关闭与写入停滞连接未及时回收导致 `tcp_mem` 耗尽

本次补丁版本修复了高并发链式代理（及普通 TCP 端口转发）在客户端停止接收/确认数据或单向关闭（`CLOSE-WAIT` / `FIN-WAIT-2`）后，TCP 连接长时间无法释放、缓冲内存持续占用并触发 Linux `tcp_mem` 内存压力与整机接收窗口骤降的问题。

### Highlights

- **单连接独立半关闭与写停滞回收，彻底解耦 `max_clients` 与 `remoteIP`**（`pkg/proxy/forward/relay_tcp.go`、`clientlimit.go`）：
  - `TCPRelay` 不再把半关闭超时挂在 `max_clients > 0` 或按 IP 共享的 `ClientLimiter.drainEnd[remoteIP]` 上：每条连接独立维护原子写入进度时间戳与单次 `time.Timer`（默认 `30s`），无论是否配置 `max_clients`（含出口节点 `ChainRelay` `__relay:<id>` 规则）均生效，同 IP 下其他健康连接的活动不再为卡死连接续命；当启用 `max_clients` 且 `client_drain_sec` 更短时仍按更短值收紧单连接半关闭窗口。
  - 进度改为在实际 `Write()` 成功写入字节（`n > 0`）后刷新，避免在阻塞 `Write()` 前被 `Read()` 误刷新；引入节流滚动 `SetWriteDeadline`（默认 `30s`）并在单方向返回非 `EOF` 错误时立即双端中止，解决 `CLOSE-WAIT` 与 `ESTABLISHED` 满 Send-Q 死锁。
- **Linux `TCP_USER_TIMEOUT` 与联动 KeepAlive + 超时 `SO_LINGER(0)` 立即释放缓冲**（`pkg/proxy/forward/sockopt_linux.go`、`sockopt_other.go`、`relay_tcp.go`）：
  - 在接受与拨号的 TCP socket 上配置 Linux `TCP_USER_TIMEOUT`（默认 `30s`）及配对 `net.KeepAliveConfig`（默认 `Idle=15s, Interval=5s, Count=3`，满足 `Idle + Interval*Count == TCP_USER_TIMEOUT`，既防止单次 KeepAlive 丢包误杀健康长连接，又让未确认数据/零窗口停滞与孤儿 socket 在 ~30s 内结束，不再悬挂 ~15 分钟）。
  - 仅在超时/停滞强杀时设置 `SO_LINGER(0)` 发送 `RST`，立即丢弃卡死的 Send-Q 内核缓冲并触发上游代理容器（Mihomo/Xray/Singbox）同步释放对应连接；正常双向 `EOF` 与服务停机仍保持优雅 `Close()`。
- **新增可选超时配置与真实双跳 Mihomo 回归验证**（`pkg/proxy/forward/port_allocator.go`、`forward_manager.go`、`pkg/proxy/appconfig/loader.go`、`config/config.example.yaml`、`pkg/proxy/forward/relay_tcp_timeout_test.go`、`sockopt_linux_test.go`、`pkg/proxy/systemtest/mihomo_chain_tcp_leak_integration_test.go`）：
  - 新增 `forward.tcp_half_close_timeout_sec`、`forward.tcp_write_timeout_sec`、`forward.tcp_user_timeout_sec`（默认均 `30s`，`0` 取默认，校验拒绝负数）。
  - 已在真实双跳 `Mihomo v1.19.32` SS2022 链路上完成改前/改后 `/proc/net/tcp` 对比实证：改前 8 条卡死连接在 `v2raymg(A)`/`Mihomo(A)`/`v2raymg(B)`/`Mihomo(B)` 全部冻结在 `CLOSE_WAIT=8`/`FIN_WAIT2=8` 并积压 >200 MiB 队列；改后全部 4 个进程均在 ~2.5s 内清零（`CLOSE_WAIT=0`/`FIN_WAIT2=0`/`tx_queue=0B`/`rx_queue=0B`），同 IP 健康连接全程不受影响。

### ⚠️ 升级注意

- **零配置升级与向后兼容**：无需修改现有 `config.yaml`，不涉及数据库迁移或 proto/API 变更；所有默认超时均为 `30s`，长空闲健康连接（如 SSH/gRPC/WebSocket）由 TCP KeepAlive 维持不会被误断。
- **部署建议**：链式代理场景下建议入口节点与出口节点同步升级至 `v2.19.2`，以保证两侧 `v2raymg` 转发层均具备独立超时回收与 `TCP_USER_TIMEOUT` 保护。

## 2026-12-26 — v2.19.1 适配 Xray 26.12.22+ 扁平 Outbound Settings 格式

本次补丁版本修复了在 Xray `26.12.22+` 上创建链式 outbound（如 Shadowsocks / SS2022 等协议）因旧版 `settings.servers` / `settings.vnext` 被移除而报 `PRX-CNT-007` 失败的问题，并将全部 6 个 Xray outbound 协议及系统测试夹具统一迁移为扁平 `settings` 格式。

### Highlights

- **全协议迁移至 Xray 26+ 扁平 Outbound `settings`**（`pkg/proxy/core/chain/render_xray.go`、`PROJECT_GUIDE.md`）：
  - `RenderXrayOutbound` 的全部 6 个协议（`vless`、`vmess`、`trojan`、`shadowsocks`、`socks`、`http`）统一移除已废弃的 `settings.vnext` 与 `settings.servers` 嵌套数组，直接输出扁平 `settings` 字段。
  - `vmess` 不再输出已移除的 `alterId`；`socks` / `http` 在用户名与密码均为空时省略 `user` / `pass`。
  - 无需版本分支或降级重试：Xray `26.2.6` 已原生接受全部 6 个协议的扁平 `settings`。
- **单元测试与系统测试夹具同步适配**（`pkg/proxy/core/chain/render_xray_test.go`、`pkg/proxy/systemtest/`）：
  - 单元测试强制断言 `settings` 不含 `vnext`/`servers` 并校验精确扁平字段，新增 `shadowsocks` AEAD / SS2022（128/256）及无认证 `socks5` 省略凭据断言。
  - `chain_binary_matrix_integration_test.go` 新增 `shadowsocks-2022-256`（32B base64 key）校验并将 4 条 `rawInvalid` 用例改写为扁平 `settings`（避免 Xray `26.12.22+` 提前拦截旧版 `vnext` 而掩盖目标报错）；同步扁平化其余 4 个 `systemtest` 测试文件中的 Xray 客户端 outbound 夹具（`chain_proxy_integration_test.go`、`mihomo_protocol_matrix_test.go`、`mihomo_restore_test.go`、`xray_fastadd_connectivity_test.go`）。
  - 已在真实 Xray `26.2.6` 与 `26.12.22` 二进制上完成矩阵校验、`xray api ado`（8/8）及 SS2022 128/256 实测转发验证。

### ⚠️ 升级注意

- **无配置或数据库迁移**：无需修改 `config.yaml`，不涉及 SQLite schema 变更。
- **Xray 版本兼容性**：同时兼容 Xray `26.2.6` 与 `26.12.22+`；不再兼容仍要求 `settings.vnext` / `settings.servers` 的 Xray `< 26.x` 旧版本。

## 2026-12-24 — v2.19.0 Node 级与 Inbound 级带宽限速及三层组合限速

本次版本在现有用户级带宽限速基础上，新增 **Node 级（整节点聚合）** 与 **Inbound 级（单入站聚合）** 动态带宽限速，在 `forward` 转发层实现 `User → Inbound → Node` 三层叠加组合限速（5 个代理容器零代码改动、链式出口中继 `ChainRelay` 自动受控），同时修复了高并发共享令牌桶下的微碎片分片问题并补齐了全链路与真实内核组合限速测试矩阵。

### Highlights

- **三层组合限速数据面与 `waitForTokens` 微碎片修复**（`pkg/proxy/forward/ratelimit.go`、`manager.go`、`forward_manager.go`）：
  - 新增 `CompositeLimiter`（按 `user → inbound → node` 从窄到宽串接稳定令牌桶引用，支持热更新免断连、全不限速原子快路径、TCP clamp/短读全桶退还，以及 UDP `WaitN` 10ms 超时部分失败逆序退还，确保低速维度丢包不泄漏宽维度配额）。
  - 新增窄接口 `ScopeBandwidthController` 并在 `DefaultForwardManager` 中落地 Node 级与 Inbound 级限速（上下行独立、按归一化 `<container>:<tag>` 索引）；`ChainRelay`（`__relay:<id>`）自动受 Node 级和对应出口 Inbound 级限速约束，不受人类用户级限速影响。
  - 修复 `TokenBucketLimiter.waitForTokens` 在共享桶饱和时退化发放 `1–64 B` 微碎片的问题：改为最小分片配额 `minGrant`（`rate >= 2048 B/s` 钳位在 `256–4096 B`）+ 预约欠账（reservation/debt）公平排队模型，并完善 `SetRate` 欠账清理/钳位与 UDP `reserveTokens` 欠账退避，彻底解决高并发共享限速桶下 Xray 26.2.6 SS2022 偶发 `bad header` / `cipher: message authentication failed` 故障。
- **独立 SQLite 持久化与启动恢复（Migration v25）**（`pkg/store/migrations/migrations.go`、`pkg/store/bandwidth_limit_store.go`、`cmd/server.go`）：
  - 新增独立表 `bandwidth_limits`（主键 `(scope, target_key)`，`0/0` 自动清理行），避免侵入 `inbounds` 表被容器 `INSERT OR REPLACE` 覆盖；服务端启动时在加载/启动容器及恢复 `ChainRelay` 之前预热全部持久化限速；禁用/重新启用容器保留入站限速，删除入站（`DELETE /api/inbounds`）联动清理对应记录。
- **全栈控制面（Proto / RPC / HTTP / MCP / CLI / 文档）**（`pkg/rpc/proto/rpc_server.proto`、`pkg/rpc/client/`、`pkg/rpc/server/end_node_bandwidth.go`、`pkg/http/bandwidth_handler.go`、`cmd/cli/`、`docs/`）：
  - 新增 3 个向后兼容 RPC（`GetNodeBandwidth`、`SetNodeBandwidth`、`SetInboundBandwidth`）及对应 HTTP / MCP / CLI 接口：`GET/PUT /api/node/:name/bandwidth`（`get_node_bandwidth` / `set_node_bandwidth`，支持节点名、`node_id`，`PUT` 支持 `"all"` 扇出）、`PUT /api/inbounds/bandwidth`（`set_inbound_bandwidth`），均无条件注册于 Admin 路由（单机与集群模式均可使用，MCP 管理端工具 `41 → 44`：12 只读 + 32 写）。
  - `POST /api/inbound/fast`（MCP `fast_add_inbound` / CLI `FastAddInbound`）支持可选初始 `upload_bps` / `download_bps`（持久化或应用失败自动回滚入站及新建托管 outbound）；`GET /api/inbounds`、`GET /api/inbound` 与 `GET /api/status` 同步回显限速字段。
- **完整组合测试矩阵**（`pkg/proxy/forward/composite_ratelimit_test.go`、`pkg/store/bandwidth_limit_store_test.go`、`pkg/rpc/server/end_node_bandwidth_test.go`、`pkg/http/bandwidth_endpoints_test.go`、`pkg/proxy/systemtest/cluster_e2e_api_test.go`、`pkg/proxy/systemtest/bandwidth_limit_integration_test.go`）：
  - 覆盖 TCP S1–S9 与 UDP U1–U3 多维度组合/热更新/洪泛退还/`ChainRelay` 测试、饱和最小分片回归测试、3 节点集群全路由 E2E，以及真实 Xray / Mihomo / ChainRelay 内核端到端三层组合吞吐实测。

### ⚠️ 升级注意

- **自动数据库迁移（Migration v25）与零新增配置**：首次启动自动创建 `bandwidth_limits` 表；无需修改 `config.yaml`，默认所有节点与入站均不限速（`0`）。
- **向后兼容 `<= v2.18.1`**：Node 与 Inbound 限速为节点本地属性，不改动集群心跳同步；proto3 新增字段与 3 个 RPC 完全向后兼容（向未升级旧节点调用新限速接口返回 gRPC `Unimplemented`，查询 `/api/status` 与 `/api/inbounds` 自动回退显示 `0`）。
- **API 响应与 MCP 变更**：MCP 管理端工具总数由 `41` 增至 `44`（关闭集群模式时由 `39` 增至 `42`）；`GET /api/inbounds` 与 `GET /api/inbound` 中 `upload_bps` / `download_bps` 为 `0` 时在 JSON 中省略（`omitempty`），`GET /api/status` 与 `GET /api/node/:name/bandwidth` 始终显式输出 `0`。

## 2026-12-22 — v2.18.1 集群心跳 `users_sum` 摘要差量同步与历史集成测试适配

本次小版本为集群节点间心跳引入 `users_sum`（32 字节 SHA-256 摘要）差量同步机制，使稳态下的用户同步心跳流量从 `O(N × U)` 降至 `O(N)`，并对 `<= v2.18.0` 旧节点保持全自动向后兼容与零停机滚动升级/回滚能力；同时修复并适配了一批历史 `xray` / `mihomo` / 集群集成测试。

### Highlights

- **集群心跳 `users_sum` 摘要差量同步与旧版自动兼容**（`pkg/rpc/proto/rpc_server.proto`、`pkg/proxy/usermanager/sync/users_sum.go`、`pkg/proxy/usermanager/usermanager.go`、`pkg/cluster/node.go`、`pkg/rpc/server/end_node_cluster.go`、`pkg/rpc/server/end_node_server.go`、`docs/user-sync-design.md`）：
  - 在 proto3 中新增可选字段 `HeartBeatReq.users_sum = 6` 与 `HeartBeatRsp.users_sum = 8`（32 字节规范化排序 SHA-256 摘要，由 `ComputeUsersSum` 与单锁快照 `ListDigestsAndSum` / `UsersSum` 生成）。
  - 稳态下心跳仅携带 32 字节 `users_sum`，两端摘要一致时跳过全量 `user_digests` 传输与比对；仅当摘要不一致时在同轮发起独立的 `reconcileUsersWithPeer` 携带完整 `user_digests` 收敛，并配备与节点同步解耦的 3 轮即时重试 / 每 6 轮退避机制与独立 `NewNodeAuthInfo` 防重放 nonce。
  - **自动兼容 `<= v2.18.0` 旧节点**：首次心跳乐观探测 `users_sum`，若对端返回空 `rsp.users_sum` 则自动标记 `peerLegacyUserSync` 并在当轮立即补发兼容 `user_digests`（第 1 轮即收敛），后续保持 1-RTT 兼容发送；待对端升级返回非空 `users_sum` 后自动切回纯 32 字节稳态模式（节点回滚降级亦可自动切换）。
- **新增测试与历史集成测试适配**（`pkg/proxy/usermanager/sync/users_sum_test.go`、`pkg/proxy/usermanager/users_sum_test.go`、`pkg/cluster/node_users_sum_test.go`、`pkg/rpc/server/end_node_users_sync_test.go`、`pkg/proxy/systemtest/`）：
  - 补齐 20 项 `users_sum` 单元、真实 gRPC 滚动升级/降级/防重放以及 3 节点集群 E2E 测试（`TestClusterE2E_UserSumSyncSettles`）。
  - 适配历史 `systemtest` 集成测试：`mihomo` 协议矩阵共享自签证书改用 `cert_source: "file"` 并移除已废弃的无证书纯 TCP Trojan 探测；`xray` 动态入站测试补齐 `UserManager` 与 `freeTCPPort()`；`xray` 连通性与 Reality E2E 测试遵循 `XRAY_BIN`、迁移至 Xray 26+ `pinnedPeerCertSha256` 并将 Reality 测试目标切换为 `www.apple.com`；集群链式/动态容器 E2E 的 `POST/DELETE /api/user` 改为定向单节点消除 1s 心跳与 bcrypt 竞态。

### ⚠️ 升级注意

- **零配置、无迁移、完全向后兼容 `<= v2.18.0`**：无需修改配置文件或执行数据库迁移，支持集群逐节点零停机滚动升级与随时降级回滚。
- **混部与收益说明**：滚动升级期间，新-旧节点对自动维持原有 `user_digests` 同步不中断，新-新节点对立即启用 32 字节 `users_sum` 稳态心跳；全集群升级完成后生效全部省流收益。

## 2026-12-22 — v2.18.0 独立 Outbound 池、链式入站收口与服务端路由规则

本次版本分三阶段落地了跨三大 Mode B 容器（`xray` / `mihomo` / `singbox`）的独立出站池、链式入站统一收口与服务端自定义路由规则体系，并修复全局默认日志器的并发竞态。

### Highlights

- **Stage 1：独立 Outbound 管理与全链路脱敏（Migration v22）**（`pkg/store/outbound_store.go`、`pkg/proxy/core/contracts/outbound.go`、`pkg/proxy/containers/{xray,mihomo,singbox}/outbound.go`、`pkg/rpc/server/end_node_outbound.go`、`pkg/http/outbound_handler.go`、`cmd/cli/`）：新增 `outbounds` 表（按 `(container_type, tag)` 隔离、仅允许 `xray`/`mihomo`/`singbox`，运行时内部名称统一前缀 `__out__:<tag>`），支持手动 URI 代理出站、`direct` 出口（可绑定出口 IP/网卡）与集群节点间自动创建/撤销 `ChainRelay`；新增 4 个 Admin HTTP/MCP/CLI 接口（`GET/POST /api/outbounds`、`GET/DELETE /api/outbounds/:tag`，MCP 工具 `32 → 36`），所有错误日志/响应/列表展示严格脱敏凭据。
- **Stage 2：链式入站统一收口至 Outbound 池（Migration v23）**（`pkg/store/migrations/migrations.go`、`pkg/store/chain_migration.go`、`pkg/rpc/server/end_node_inbound.go`、`pkg/http/fastAddInbound_handler.go`、`pkg/http/deleteInbound_handler.go`）：`inbounds` 表新增 `outbound_tag` 字段与索引；启动时事务幂等迁移历史 `chain` 入站至 `outbounds`（`managed_by="chain_inbound"`，归一化 `container_type` 别名并清空旧 `chain_outbound_uri`/`chain_ref_json`）；`POST /api/inbound/fast` 支持 `outbound_tag` 复用已有出站，同时保留原一键创建链式入站参数；`ChainRelay` 生命周期收口归属 Outbound；`DELETE /api/inbounds` 新增 `delete_outbound`（默认 `false`）并对存在引用的出站删除返回 HTTP `409 Conflict`（Code `602`）。
- **Stage 3：服务端路由规则与远程规则集（Migration v24）**（`pkg/proxy/core/routing/`、`pkg/store/routing_rule_store.go`、`pkg/proxy/containers/{xray,mihomo,singbox}/routing_rules.go`、`pkg/rpc/server/end_node_routing.go`、`pkg/http/routing_handler.go`、`cmd/server.go`、`cmd/cli/`）：新增 `routing_rules` 表（数据库仅存 `remote_url`，规则正文落本地 `0600` 磁盘缓存），支持按优先级匹配 `domains`/`ip_cidrs`/`ports`/`networks`/`inbound_tags` 与远程纯文本 / Clash YAML `payload:` 规则集（复用 SSRF 防护、`4 MiB` / `50,000` 条上限、离线缓存兜底、24h 哈希差量自动刷新与手动刷新）；链式入站规则始终置顶于自定义路由之前；启用域名规则时按需自动开启仅路由域名嗅探（不改写目标地址/不污染 DB 入站配置）；新增 5 个 Admin HTTP/MCP/CLI 接口（`GET/POST /api/routing/rules`、`PUT/DELETE /api/routing/rules/:tag`、`POST /api/routing/rules/refresh`，MCP 工具 `36 → 41`）；`DELETE /api/outbounds/:tag` 与 `DELETE /api/inbounds(delete_outbound=true)` 同步校验路由规则引用（含已禁用规则）。
- **并发日志修复与完整验证**（`pkg/log/logger.go`、`pkg/proxy/systemtest/routing_rules_integration_test.go`、`cluster_e2e_api_test.go`、`docs/http-api-reference.md`、`docs/mcp-guide.md`、`README.md`）：使用 `atomic.Pointer` 修复 `pkg/log` 全局默认日志器读写竞态；补全三核心（Xray / Mihomo / Sing-box）真实内核数据面集成测试、全量 `-race` 测试与 3 节点集群全接口 E2E 测试。

### ⚠️ 升级注意

- **自动数据库迁移（v22 → v24）与历史链式入站无损收口**：首次启动自动建表 `outbounds` / `routing_rules` 并为 `inbounds` 增加 `outbound_tag`，同时以事务幂等方式将旧 `chain` 入站迁移至 `outbounds`（`managed_by="chain_inbound"`），保留原有代理连通性与凭据。
- **行为变更（`DELETE /api/inbounds` 链式入站出站生命周期）**：删除 `chain` 入站时 `delete_outbound` 默认变为 `false`（仅删入站，保留所绑定的出站及出口节点 `ChainRelay` 以支持多入站/路由复用）；如需一并级联删除出站并撤销出口 `ChainRelay`，请显式传入 `delete_outbound=true` 或随后调用 `DELETE /api/outbounds/:tag`。
- **出站引用保护（`409 Conflict`）**：`DELETE /api/outbounds/:tag` 与 `DELETE /api/inbounds?delete_outbound=true` 若检测到该出站仍被任何入站或任何路由规则（包括 `enabled=false` 的规则）引用，将原子拒绝并返回 HTTP `409`（RPC Code `602`）。
- **远程规则集安全与 MCP 工具数**：`remote_url` 仅允许公网 `http(s)` 地址（拦截环回/私网/元数据 IP 及超限跳转）；MCP 管理端工具总数由 `32` 增至 `41`。

## 2026-12-20 — v2.17.0 单节点一次性订阅 Token

本次版本新增严格单节点本地、仅本人 JWT 自助管理、持久化至本地 SQLite 的一次性订阅 token 能力，完全复用 `GET /sub?token=ott_...` 且认证即刻核销（burn-on-auth）。

### Highlights

- **SQLite 持久化与并发防双花（Migration v21）**（`pkg/store/migrations/migrations.go`、`pkg/store/one_time_sub_token_store.go`、`pkg/store/manager.go`）：新增 `one_time_sub_tokens` 表与 `idx_one_time_sub_tokens_user` 索引，仅存 SHA-256 `token_hash` 与前缀摘要（不落明文）；通过 `mu` + `WithTx` 原子执行 `Create` / `Consume` / `DeleteByID`，单用户活跃上限 20 条并在创建时自动清理已过期记录，纯本地存储不参与集群同步。
- **JWT-only 本人自助管理接口（HTTP-only，不暴露至 MCP）**（`pkg/http/one_time_sub_handler.go`、`pkg/http/init.go`、`cmd/server.go`）：新增 `POST /api/sub/once`（可选 `{"ttl": 86400}`，默认 24h，`0` 永不过期，返回 `id` / `token` / `sub_path` / `expires_at`）、`GET /api/sub/once`（列出本人未消费且未过期元数据，不含明文/hash）与 `DELETE /api/sub/once/:id`（仅可撤销本人记录，他人/不存在统一 `404`）；一律拒绝 `X-Token`（`401`），忽略 `username` / `target`，管理员 JWT 也仅能管理自身 token。
- **`GET /sub` 透明集成与认证即核销**（`pkg/http/sub_handler.go`）：仅对 `ott_` 前缀走本地 SQLite 原子 `Consume`（常规 `auth_token` 零额外 DB 查询）；认证通过即永久销毁，无论后续用户状态校验或订阅生成是否失败，并同步补齐 Store / HTTP 并发持久化测试、3 节点集群单节点隔离 E2E 与文档（`docs/http-api-reference.md`、`docs/mcp-guide.md`、`README.md`）。

### ⚠️ 升级注意

- 升级自动执行 SQLite migration v21 创建 `one_time_sub_tokens` 表；一次性 token 仅在签发节点本地生效，不跨节点同步，且与 `reset-token` / 改密码保持独立生命周期（用户被删除或过期时消费将被拒绝并核销）。

## 2026-12-20 — v2.16.0 Clash 直连模板 `template_url`、mihomo 原生过滤与分组拓扑保留

本次版本为 `/sub` Clash 订阅新增直连模板参数 `template_url`，将自定义 `proxy_group` 升级为 mihomo 原生 `include-all` / `filter` 输出，覆盖模板已有分组时默认保留引用拓扑，并补齐真实 `mihomo -t` 内核校验与多项文档/测试修复。

### Highlights

- **Clash 订阅支持直连模板 `template_url`**（`pkg/http/sub_handler.go`、`pkg/proxy/core/subscription/converter.go`、`converter/clash.go`）：`GET /sub` 新增可选参数 `?template_url=<http(s) URL>`，经 `SafeHTTPClient`（SSRF 防护、15s 超时、8MB 上限）直接拉取原始 Clash YAML（不替换 `%s` / `FakeSub`、不跑噪声清洗，允许模板省略顶层 `proxies:` 键并剥离 `dns` / `proxy-providers`）；显式传入 `template_url` 失败时直接返回 HTTP `500` fail-fast，省略时维持原有 `subscription.clash_template_urls` 与内置极简 `Manual` 兜底。
- **自定义 `proxy_group` 升级为 mihomo 原生 `include-all` + `filter` 并保护动态组**（`pkg/proxy/core/subscription/converter/clash.go`）：`buildCustomProxyGroup` 将正则过滤转为 `include-all: true` + `filter`（`all` / 空值仅输出 `include-all: true`，内置策略与其他已定义组保留在去重 `proxies`，规避与分组同名正则触发自环，`select` 省略空 `url` / `interval`）；`ensureTemplateGroups`、`appendGroupNameToAllOtherGroups`、`removeGroupNameFromAllGroups` 与 `resolveInjectTargets` 改为保留模板 mihomo 扩展字段（`tolerance` / `strategy` / `lazy` / `icon` / `exclude-filter` 等），不对 `include-all*` / `use` 动态组灌满节点或默认自动注入分组。
- **覆盖模板已有分组默认保留引用拓扑**（`pkg/proxy/core/subscription/converter/clash.go`）：`applyCustomGroupMembership` 在合并前快照模板原有分组集合，覆盖已有分组且未传第 4 段 `inject_into` 时原地替换定义而不增删其他分组对它的引用；显式指定 `inject_into` 时按目标重注；新增全新分组未传 `inject_into` 时仍默认注入到所有非自定义且非动态组。
- **测试与文档完善**（`pkg/proxy/core/subscription/converter/clash_template_url_test.go`、`clash_patch_test.go`、`pkg/http/sub_handler_d5_test.go`、`pkg/proxy/systemtest/mihomo_sub_template_integration_test.go`、`pkg/proxy/core/container/dynamic_lifecycle_test.go`、`pkg/store/cluster_nodes_store_test.go`、`docs/http-api-reference.md`、`docs/mcp-guide.md`）：新增真实 `mihomo -t` 集成校验、`template_url` + `proxy_groups_url` + `rules_url` / SSRF / 非 Clash E2E 测试及 ACL4SSR 风格中文/emoji 模板单测；修复 `dynamic_lifecycle_test.go` 随机转发池与固定/管理端口重叠导致的偶发 CI flake；补齐 HTTP/MCP 文档漂移与 migration 17 回滚单测。

### ⚠️ 升级注意

- **mihomo / Clash.Meta 兼容要求**：`GET /sub` 的 `proxy_group` / `proxy_groups_url` 现直接输出 mihomo 原生 `include-all: true` 与 `filter` 字段（不再在服务端展开为静态节点名列表），面向 mihomo（Clash.Meta）内核客户端，不再兼容已停更的旧版 Clash 原版内核。
- **`template_url` 失败语义**：显式传入 `?template_url=` 且拉取或 YAML 解析失败时会直接返回 HTTP `500`，不会静默降级到默认模板。

## 2026-12-10 — v2.15.1 修复 Hysteria 启动失败清理竞态并为 Release 增加 CI 门控

本次补丁版本修复了全量 `-race` CI 检出的 `HysteriaContainer` 启动终态失败清理时序竞态，并重构 GitHub Actions 发布流水线，确保 `v*` Tag Release 必须先通过完整 CI 后才打包发布。

### Highlights

- **修复 Hysteria 启动终态失败清理时序竞态**（`pkg/proxy/containers/hysteria/process.go`、`container.go`）：仅在 `runner.Start()` 成功后再发布 `hc.runner`，防止失败进程触发假 `exited=true`；新增 `startFailedCleaned` 标志并通过 `reconcileMu` 串行化 `releaseAllForwardRules()`（快照时即清空 `addedUsers`），确保 `State()` 与 `waitHysteriaReady()` 严格在端口释放与用户追踪清理完毕后才切换至 `ContainerStateStopped`。
- **Release 流水线增加 CI 前置门控**（`.github/workflows/ci.yml`、`build.yml`）：为 `ci.yml` 开放 `workflow_call` 复用入口，并在 `build.yml` 中前置 `ci` job 与 `needs: ci` 依赖，确保所有单元测试、`-tags full_dns`、全包 `-race` 及 3 节点集群 E2E 全部通过后才构建并创建 GitHub Release。

## 2026-12-09 — v2.15.0 全量深度审查修复、订阅 Spec 透传与遗留接口清理

本次版本完成了全仓库深度审阅后的 9 项分批修复与清理，覆盖控制面 RPC/HTTP/MCP/CLI、优雅退出与存储事务、数据面转发与用户同步、五大容器生命周期与安全边界、订阅 `SubscriptionSpec` 全链路透传、遗留接口/配置退场及 CI 加固。

### Highlights

- **RPC / HTTP / CLI 与遗留接口清理**：修复 `GetCerts` panic（补全 `GetCertsRsp.msg = 3`）与 `ReqResetAuthToken` 吞错；彻底移除已废弃的 `POST /api/copyUserBetweenNodes` 与 Gateway Mode（`PUT /api/gateway`、MCP `set_gateway`、`only_gateway`，MCP 管理端工具收敛为 32 个，同时保留 proto 线协议定义与 `authRemoteNode` 判空保护确保滚动升级不 panic）；`ReqToMultiEndNodeServer` 将未完成注册节点记入 `failedList`，`transferCert` 全败返回 HTTP 500；保留空 `node.groups = []` Fail-Closed；`/api/metrics` 按请求隔离 `prometheus.Registry`；HTTP/RPC 支持 IPv6 `net.JoinHostPort` 监听；修复 CLI `Profile`（`/api/profile`）、`FastAddInbound` 默认值及 `~/.v2raymg-tools.yaml` `0600` 权限；RPC `FastAddInbound` 在 `self_signed`/显式证书/PEM 时跳过 ACME 申请；MCP `rotate_*` 非零 code 标记 `isError: true` 并对齐 `/help` 与文档。
- **启动、配置、证书、Ping 与存储加固**：实现有序优雅停机（停 HTTP/RPC → 停容器 → 同步末次流量采集 → 关 `forwardMgr`/`storeMgr`）；移除 3 个未生效冗余 YAML 配置键（`subscription.remote_urls`、`cluster_user.sync_interval_sec`、`cluster_user.bootstrap_from_local`）；调整 `config.example.yaml` 默认端口避开冲突（Hysteria `9443`、Mihomo 控制器 `19090`）；ACME 自动续期增加按域名指数退避（5m→6h），`WithDNSCredentials` 改用 `defer` + `Unsetenv`；修复 `ping` 多源 map / IPv6 / 标准差 / 嵌套锁；`store.WithTx` 在 panic 时自动回滚事务。
- **转发数据面、用户管理与集群协议**：修复 `clientlimit` 默认值回填与 `MaxClients <= 0` 半关闭误断、`TokenBucketLimiter.WaitN` 超时退还令牌、`multiRelay` 单栈 `EADDRINUSE` 换端口重试、`chainrelay` 撤销清理 `DropUser`；修复 `UserManager` 默认 1m 采集周期、锁外 bcrypt、`SyncUpsertUser` 确定性收敛、`user.Clone()` 防数据竞争、`SuspendContainerForwards` 跳过 `__relay:`、`DrainStats` 保留已删除用户末周期流量及 `SwapAtomic` 跨挂载点 `EXDEV` 兜底；修复集群 `checkReplay` 改名处理、`ResolveRegistration` `Tls` 变更检测、`AuthAndTouch`/`IsCompleteRegister` 令牌完整性校验与 `AdoptIdentity` 旧连接回收。
- **五大容器安全边界与生命周期**：修复 `server_name` 路径穿越与 Hysteria2 `?mport=` 绕过 `AddressPolicy`；所有容器（Xray / Mihomo / Sing-box）SS 入站统一强制 SS-2022（`2022-blake3-*`），同时在外部 `chain_uri` 出站保留传统 AEAD 兼容；修复 Xray Fail-Closed `Restore`/`FastAddInbound`/`RemoveInboundConfig`、真探活 `WaitForAPIReady`、`cert_source=pem` 恢复以及提前失败临时证书与共享 PEM 安全清理；修复 Hysteria 版本持久化与临时证书清理、Mihomo/Sing-box 锁序/回滚重启/`AnyTLS` `PinSHA256`、`xhttp_host`、`parseTLS` SNI 回退及 Snell `0600` 配置、存活探测与 `obfs` 版本门控。
- **订阅 `SubscriptionSpec` 透传、转换器与 CI**：向后兼容新增 `proto.GetSubRsp.specs_json = 5`（保留旧节点 `uris` 回退）透传完整 `Extensions`（VMess+Reality、Hy2、TUIC、AnyTLS）；修复 Clash `obfs`/`h2`/规则解析/模板降级校验、Surge Reality/`shadow-tls`/Hy2/Snell `obfs` 与名称清洗、Xray/Snell IPv6 与 RFC 3986 userinfo 编码、`ssrf.go` 封禁 `0.0.0.0/8` 与 `ctx` 透传；加固 `.github/workflows/ci.yml`（`go vet ./...`、`full_dns` 与全包 `-race`）与 `scripts/*.sh`，移除 3 个已被替代的 `//go:build ignore` 系统测试并补强集群 `/sub` E2E 断言。

### ⚠️ 升级注意

- **移除废弃接口与配置键**：已彻底删除 `POST /api/copyUserBetweenNodes` 与 `PUT /api/gateway` / `only_gateway`（MCP 管理端工具变为 `32` 个）；旧 `config.yaml` 中若残留 `only_gateway`、`subscription.remote_urls`、`cluster_user.sync_interval_sec` 或 `cluster_user.bootstrap_from_local`，YAML 解析会自动忽略未知键，不影响平稳启动，集群用户同步周期请使用 `end_node.cluster.heartbeat_interval_sec`。
- **SS-2022 与空分组 Fail-Closed**：容器新建 Shadowsocks 入站现统一强制使用 `2022-blake3-*`（传统 AEAD 仅允许用于外部 `chain_uri` 出站）；`node.groups = []` 现严格保持 Fail-Closed，不再回填 `["default"]`。
- **滚动升级兼容**：`GetSubRsp.specs_json` 对未升级的旧节点自动回退 `uris` 解析，且保留 `SetGatewayModel` protobuf 线协议号与服务端鉴权空响应保护。

## 2026-12-09 — v2.14.3 修复 `node_exporter` 默认无指标并调整 `/api/metrics` 抓取超时为 3s

本次小版本修复了自 `v2.0` 重构以来 `node_exporter` 系统指标默认采集为空的问题，同时将 `/api/metrics` 跨节点抓取 RPC 超时从 `1s` 放宽至 `3s`，并加固了多节点系统指标汇聚时的反序列化与切片安全。

### Highlights

- **修复 `node_exporter` 默认收集器未激活**（`pkg/collecter/node_collector.go`、`go.mod`）：在 `NewNodeCollector()` 中通过 `kingpinInitOnce` 调用一次 `kingpin.CommandLine.Parse([]string{})`，以触发 `node_exporter` 各内置 collector 开关与路径/排除规则默认值生效，同时避免读取 `os.Args` 或与 Cobra / `go test` CLI 参数冲突；将 `github.com/alecthomas/kingpin/v2` 提升为 `go.mod` 直接依赖。
- **放宽 `/api/metrics` 抓取超时至 `3s`**（`pkg/http/metric_handler.go`）：将跨节点拉取 `v2raymg_traffic`、`ping_*` 与 `node_*` 指标的 RPC 上下文超时从 `1s` 调整为 `metricsScrapeTimeout = 3 * time.Second`，降低跨区域多节点返回全量 `node_exporter` 指标时的超时截断风险。
- **多节点系统指标汇聚防 panic 加固**（`pkg/http/prometheus_desc/common.go`、`node_collector_desc.go`）：`GenerateLabel` 分配独立切片并跳过 `nil` 标签；`nodeMetricDesc.Collect` 过滤 `nil` 节点与 `pb.Unmarshal` 失败载荷，并使用非 panic 的 `prometheus.NewConstMetric` 容错。
- **新增单元测试**（`pkg/collecter/node_collector_test.go`、`pkg/http/prometheus_desc/node_collector_desc_test.go`）：验证 `DefaultNodeCollector().Collect()` 可实际采出 `node_*` 系统指标，并覆盖多节点序列化/反序列化与畸形载荷下的 `prometheus.Registry.Gather()`。

### ⚠️ 升级注意
- **监控指标变化**：开启 `end_node.enable_prometheus: true` 后，`/api/metrics` 现会恢复输出节点级 `node_*`（CPU、内存、磁盘、网卡、`node_scrape_collector_*` 等）系统指标；若外网多节点数量较多，可按需留意单次抓取耗时仍在 `3s` 超时窗口内。

## 2026-12-09 — v2.14.2 `/api/profile` 过滤无入站节点

本次小版本优化 `GET /api/profile`（及共用的普通用户视图 `GET /api/user` 与 MCP `get_profile`）的节点返回策略：若某个节点上已不存在当前用户的任何可用 inbound，响应结果中直接省略该节点，避免客户端消费无效空节点条目，同时保留底层 `EndNodeServer.GetProfile` RPC 对 `/sub` 跨节点累计流量统计的支持。

### Highlights

- **HTTP / MCP Profile 过滤无入站节点**（`pkg/http/user_handler.go`）：`execUserProfile` 在拼装按节点分组的返回 map 时，增加 `len(rsp.GetInbounds()) == 0` 跳过逻辑（全部目标节点均无可用 inbound 时返回 `{}`）；共用该逻辑的 `GET /api/profile`、普通用户视角 `GET /api/user` 及 MCP `get_profile` 均自动生效。
- **保留底层 RPC 与订阅聚合语义**：`EndNodeServer.GetProfile` RPC 行为保持不变，确保 `SubHandler` 的 `Subscription-Userinfo` 响应头仍可跨全部节点累加历史上传/下载流量。
- **测试与文档**（`pkg/http/mcp_users_endpoints_test.go`、`docs/http-api-reference.md`、`docs/mcp-guide.md`）：更新测试夹具并新增 `TestProfile_OmitsNodesWithoutInbounds`，覆盖多节点过滤、指定空节点 `?target=` 与全空场景，并同步更新 HTTP API / MCP 文档说明。

### ⚠️ 升级注意
- **响应条目变化**：升级后若用户在某节点上没有任何可用入站（例如入站已删除或不再匹配用户所属 `group`），`GET /api/profile`、普通用户 `GET /api/user` 与 MCP `get_profile` 返回的 JSON map 中将不再包含该节点 key；调用方按节点 key 遍历时无需再兼容 `inbounds: null` 的空节点条目。

## 2026-12-08 — v2.14.1 默认开启网络质量探测并支持运行期动态启停

本次小版本移除外层总开关 `end_node.enable_ping_check`，使网络质量探测（ICMP / TCP Ping）在默认配置下开箱即用，同时将 `PUT /api/pingCheck` 真正打通为可重复使用的运行期动态启停能力，并修复了高频启停与配置重载时的并发竞态及死锁风险。

### Highlights

#### 1. 默认开启 Ping 探测并移除外层总开关（`pkg/proxy/appconfig/`、`cmd/server.go`、`config/`）
- **配置收敛**：从 `EndNodeConfig`、示例配置 `config/config.example.yaml` 与 `cmd/server.go` 中移除冗余外层开关 `end_node.enable_ping_check`；`defaultAppConfig()` 将 `end_node.ping.enable_icmp_ping` 与 `end_node.ping.enable_tcp_ping` 均默认设为 `true`（测试配置 `config/test-endnode.yaml` 显式设为 `false`）
- **旧配置兼容与迁移提示**：`WarnRemovedConfig` 对配置文件中残留的 `end_node.enable_ping_check` 输出废弃告警，宽松 YAML 解析继续忽略该键而不阻塞启动；legacy v1 配置迁移将 `server.ping_check` 映射至 `end_node.ping.enable_tcp_ping`、`server.icmp_ping_check` 映射至 `end_node.ping.enable_icmp_ping`

#### 2. 运行期动态 `StartPing` / `StopPing` 与并发安全加固（`pkg/collecter/`、`pkg/rpc/server/`、`docs/http-api-reference.md`）
- **真动态启停闭环**：`PingCollector` 新增 `StartPing()` 与 `IsRunning()` 并扩展 `pkg/rpc/server.PingCollector` 接口；`EndNodeServer.SetPingCheck`（覆盖 HTTP `PUT /api/pingCheck`、MCP `set_ping_check`、CLI 与 gRPC `SetPingCheck`）在收到 `true` 时调用 `StartPing()`、收到 `false` 时调用 `StopPing()`，并移除旧有错误覆写 `s.cfg.Ping.EnableICMPPing` 的副作用。若节点以双探测均禁用启动，后续 `StartPing()` 会同时启用 ICMP 与 TCP 探测；若初始启用了单探测，则继续沿用既有配置
- **停机清理与并发隔离**：
  - `PingCollector.StopPing()` 通过 `lifecycleMu` 串行化启停，按序停止所有 checker 与 `NodeManager` reloader，待消费者协程通过 `consumerWg.Wait()` 退出后再清空 `pingResultMap` 缓存指标
  - `IcmpPingChecker` 与 `TcpPingChecker` 引入 `stateMu` + `reconcileWg`，`TcpPingChecker` 改用 `net.Dialer.DialContext` 随取消立即退出且丢弃取消后样本（避免写入虚假丢包）
  - `NodeManager.Stop()` / `LoadFromSources()` 在 `nm.mu` 锁外停止 reloader，避免与重载回调 `updateNodes` 发生 AB-BA 死锁；`RemoteLoader.StartReload()` 支持 `loadWithContext` 取消在途 HTTP 请求；同步补齐 `ping_h_test.go`、`ping_collector_h_test.go` 与 `end_node_metric_test.go` 并发/单测覆盖

### ⚠️ 升级注意
- **默认探测行为变化**：升级后未显式配置 `end_node.ping.enable_icmp_ping: false` 与 `end_node.ping.enable_tcp_ping: false` 的节点在配置了 `node_sources` 时将默认开启 ICMP/TCP 探测；若原有配置仅设置了 `end_node.enable_ping_check: false`，升级后会打印废弃告警且不会阻止探测开启，请改为在 `end_node.ping` 下显式关闭或通过 `PUT /api/pingCheck` 动态停止
- **遗留 v1 配置映射**：旧版 `server.ping_check` 与 `server.icmp_ping_check` 现分别独立映射到 `end_node.ping.enable_tcp_ping` 与 `end_node.ping.enable_icmp_ping`
- **API / Proto / 数据库完全兼容**：HTTP `PUT /api/pingCheck`（请求字段 `enable_ping_check`）、MCP、CLI、gRPC `SetPingCheck` 接口结构及 SQLite 表结构保持不变，可原地平滑升级；调用 `PUT /api/pingCheck` 设为 `false` 停止探测时会清空当前节点已缓存的 Ping 指标

## 2026-12-08 — v2.14.0 新增 Mode B Sing-box 容器

本次版本基于官方 `SagerNet/sing-box`（实机验证 `v1.14.8`）新增 **Mode B 多入站容器 `singbox`**（支持 `"sing-box"` 别名归一化），完整支持 7 种入站协议族、10 种链式出站、集群内联动下游 `chain_target`、免重启分组控制与二进制自更新，并与既有容器和数据库保持 100% 向后兼容。

### Highlights

#### 1. Mode B `singbox` 容器实现（`pkg/proxy/containers/singbox/` + `cmd/server.go`）
- **7 种入站协议与安全/传输矩阵**：支持 `vless`、`vmess`、`trojan`、`shadowsocks`（含原生 companion `shadowtls` v1–v3 + `detour` 转至 `127.0.0.1` TCP 无端口 `<tag>__ss`）、`hysteria2`（UDP 转发）、`tuic`（UDP 转发）与 `anytls`；支持 `tcp` / `ws` / `grpc` / `httpupgrade` / `h2` 传输层，TLS（强制 `cert_file`+`key_file`、支持 `min_version` `1.0`..`1.3`）与 Reality（单 SNI、`max_time_difference`）。
- **配置生成与平滑重启回滚**：确定性生成 `sing-box v1.14.8` JSON（新版 `dns` + `route.default_domain_resolver: "local"`、去除 v1.13 移除的 inbound `sniff`、`vmess` camelCase `alterId`）；运行时增删入站先通过 `sing-box check -c <tmp> -D <dataDir>` pre-flight 校验，再以 `0600` 原子写入并平滑重启（`WaitReady` 探活失败自动回滚上一版配置与旧进程），失败增删同步回滚 SQLite、`PortClaimer` 与引用计数自有证书。
- **免重启分组控制与幂等恢复**：`SetInboundGroups`（`PUT /api/inbounds/groups`）仅更新内存、`InboundStore` 与 `ForwardManager`，**不重启 `sing-box` 进程**；`Restore` 在渲染配置无变化时跳过重启；支持 `ChainRelayEndpointProvider`（全 7 种直连入站可作集群 `chain_target` 出口）；`Updater` 支持 `linux/amd64` 与 `linux/arm64` GitHub Release `digest` SHA-256 校验、安全 `.tar.gz` 解包与原子替换回滚。

#### 2. 链式出站渲染与最小框架衔接
- **10 种链式出站**（`pkg/proxy/core/chain/render_singbox.go`）：实现 `RenderSingboxOutbounds`，支持 `vless`、`vmess`、`trojan`、`shadowsocks`（含 companion `shadowtls` + `detour`、内置 `obfs-local`/`v2ray-plugin`）、`hysteria2`（`salamander` / `gecko` 混淆与 Base64 SPKI `certificate_public_key_sha256`）、`tuic`、`anytls`、`socks5`、`http`/`https` 与 `snell`（v4/v6）；`chain` 入站强制绑定 `127.0.0.1` 并生成 fail-closed 路由规则。
- **共享层与 API 脱敏**（`contracts`、`protocolparams`、`mihomo`、`http`、`cli`、`detail.go`）：注册 `ContainerSingbox` 与 `"sing-box"` 归一化；将原共享 `protocolparams` 中 `mihomo` 专属的 `httpupgrade`/`h2` 拒绝下沉至 `mihomo/inbound.go`，释放 `singbox` 原生支持；移除 `fastAddInbound_handler.go` 对 `chain_target.container` 的 4 容器硬编码白名单；补充 `passwd`（含 `plugin_opts.passwd`）及 `certificate_path`/`tls`/`ech` 密钥的 MCP 脱敏。
- **全链路验证**：覆盖 Go 单元测试、实机 `sing-box check` 校验，以及 `SINGBOX_BIN`（搭配 `XRAY_BIN` / `MIHOMO_BIN`）真实 13 组协议矩阵、双跳 Fail-Closed 链式代理与跨容器双向 `chain_target` 集群 E2E 测试。

### ⚠️ 升级注意 / 原生限制说明
- **完全向后兼容**：无需迁移 SQLite 表结构，原有 `xray` / `mihomo` / `snell` / `hysteria` 行为与既有 HTTP/MCP/RPC/CLI 接口结构保持不变。
- **`sing-box` 内核原生限制（校验/渲染期明确拒绝）**：不支持 `xhttp`/`splithttp` 传输、VLESS 非 `none` 后量子 `encryption`/`decryption` 与 legacy `xtls`、非 TCP+TLS/Reality 的 VLESS `flow`、Trojan `flow`、VMess 出站非 `none` `header_type`、TLS `reject_unknown_sni`、Reality 多 `server_names` 与 `min_client_ver`、Shadowsocks 入站 SIP003 插件（`obfs-local`/`v2ray-plugin`/`kcptun`；`shadow-tls` 已原生支持）、Hysteria2 非 32 字节 Base64 SPKI `pinSHA256`、Snell 出站 v1–v3/v5/v6 混淆，以及无重启热增删 listener（`SetInboundGroups` 改组仍为零重启）。详情见 `docs/singbox-container.md`。

## 2026-12-08 — v2.13.1 Inbound 覆盖 Node 分组、集群空节点分组严格 Fail-Closed 与内部 `Group` 命名统一

本次版本在不改动任何外部 HTTP / MCP / CLI / gRPC 接口结构的前提下，将同节点的分组权限判定从“Node 组 ∩ Inbound 组”调整为更灵活的 **Inbound `groups` 覆盖 Node 默认分组** 模型，并彻底关闭集群模式下空 `node.groups` 的 fail-open 遗留分支，同时将领域模型命名统一为 `Group`。

### Highlights

#### 1. Inbound `groups` 覆盖 Node 默认分组（零接口变更）
- **核心求值逻辑收口**（`pkg/proxy/usermanager/usermanager.go`）：
  - **非空 `inbound.groups`**：直接以 `inbound.groups` 判定 `user.group ∈ inbound.groups`（覆盖节点默认分组），管理员可将单条 Inbound 单独开放给某分组用户而无需把该组加到 `node.groups`，也不会放开同节点其他 Inbound
  - **空 `inbound.groups`（`[]`）**：继承 `node.groups` 默认可见性（单机模式放行活跃用户，集群模式要求 `user.group ∈ node.groups`）
- **移除全栈节点级提前短路，收敛至 per-inbound 门控**：
  - `xray` / `mihomo` / `hysteria` / `snell` 四容器对账与 `XrayInbound.ListUsers()` 改用 `ListAllUsers()` 枚举活跃用户，并逐入站执行 `CanUserAccessInbound`（修复 `XrayInbound.ListUsers()` 潜在旧端口映射残留）
  - `GetSubscription`（`subscription/manager.go`）、`GetProfile`（`end_node_user.go`）、`AuthHysteria2`（含 `ContainerMgr == nil` 节点组兜底）与 `ListUsersWithPasswd()` 统一交由 per-inbound 规则判定，保证通过 `inbound.groups` 覆盖授权的用户可正常获取订阅、Profile、鉴权并隔离同节点其他入站
  - `BandwidthStatsCollector.DrainStats`（`bandwidth_stats_collector.go`）枚举活跃用户以完整采集覆盖访问用户的增量流量，同时抑制无关用户的 0 流量噪点；`copyUserBetweenNodes` 改用 `GetUsersReq{IncludeAll: true}` 避免遗漏覆盖访问用户或空 `node.groups` 节点上的活跃用户

#### 2. 集群模式空 `node.groups` 严格 Fail-Closed
- **关闭遗留空节点组 fail-open**：集群同步模式下，`isUserVisibleLocked` 与 `canUserAccessInboundLocked` 在 `len(cachedNodeGroups) == 0` 时严格返回 `false`（不再对未单独配组的 Inbound 放行全部用户），`makeGroupSet` 同步裁剪空白并过滤空项；若 `inbound.groups` 非空且命中 `user.group` 仍可独立覆盖放行

#### 3. 内部 `Group` 命名统一（兼容存量 SQLite）
- 将 `contracts.UserSpec.TargetGroup`（`json:"target_group,omitempty"`）与 `AddUserRequest.TargetGroup` 统一重命名为 **`Group`**（`json:"group,omitempty"`），同步更新 `sync/hash.go`、`user_store.go`、`rpc/server`、文档及 HTTP/MCP/CLI 描述文本
- **向后兼容零迁移**：保留 SQLite 既有列名 `users.target_group` 与 `inbounds.access_tags`，`pkg/store/migrations/` 无任何表结构变更

### ⚠️ 升级注意
- **外部 API 完全兼容**：HTTP / MCP / CLI / Proto 请求与响应结构保持不变，仅语义上使非空 `inbound.groups` 优先覆盖 `node.groups`
- **集群节点配置检查**：由于集群模式下空 `node.groups` 现已严格 Fail-Closed，若某节点上存在未配置 `groups`（`[]`）的入站，需确认节点 `local_node_groups` 已配置有效分组（默认会在首次启动时自动播种 `default_group`）；如节点刻意不放开默认组、仅暴露指定 `groups` 的入站，则保持 `node.groups=[]` 并为目标入站显式设置 `groups` 即可

## 2026-12-07 — v2.13.0 统一 `user.group` 两级访问控制与 L1 空分组 Fail-Closed

本次版本加固 Layer 1 空分组 Fail-Closed 不变量并重构两级访问控制模型：统一使用 `UserSpec.TargetGroup`（API `"group"`）同时参与 Node 级（L1）与 Inbound 级（L2）访问判定，彻底移除独立的 `user.inbound_tags`，并将 Inbound 的 `access_tags` 全链路重命名为 `groups`。

### Highlights

#### 1. Layer 1 空 `user.group` Fail-Closed 与写路径加固
- **L1 空分组严格拦截**：集群同步模式下，`UserManager.isUserVisibleLocked` 在 `strings.TrimSpace(user.TargetGroup) == ""` 时不再 fail-open，改为拒绝可见（`return false`）并输出 `log.Warn` 日志（同时规范了 `nil` 用户判定）
- **创建 / 更新 / 启动回填防御**：`EnableClusterSync`、`AddUser`、`SetUserGroup` 统一对 `group` / `defaultGroup` 做空白裁剪并拒绝空/空白分组（集群模式 `AddUser` 留空会回填配置的 `defaultGroup`，若解析后仍为空则拒绝；单机模式可保持为空）；`BackfillClusterFields` 在节点启动时为空/空白 `TargetGroup` 的活跃用户按单调递增 `UpdatedAtUs` 与重算 `Hash` 自动回填 `defaultGroup`（避免时钟超前记录被旧副本覆盖）

#### 2. 统一 `user.group` 两级访问控制（移除 `user.inbound_tags`，Inbound `access_tags` → `groups`）
- **两级统一求值语义**：用户使用某个 Inbound 须同时满足「活跃且未过期」→ **L1（Node 级：`user.group` 非空且存在于 `local_node_groups`）** → **L2（Inbound 级：`inbound.groups` 为空时继承 L1，非空时要求非空 `user.group` 存在于 `inbound.groups`）**，单机模式下无组用户访问受限 Inbound 拒绝访问并记录 `log.Debug`（避免周期性对账产生 `WARN` 刷屏）
- **全链路统一清理与重命名**：
  - 从 `contracts.User`、`pkg/proxy/usermanager/sync/hash.go`、`user_store.go` 读写、HTTP/MCP（`add_user` / `update_user` / `GET /api/user`）、CLI 与 gRPC 中彻底移除 `user.inbound_tags`（`rpc_server.proto` 将 `User` 字段 `16, 17` 标记 `reserved`）
  - Inbound 的 `access_tags` across `contracts.InboundMeta`、`ContainerMgr`、4 容器（`xray`/`mihomo`/`snell`/`hysteria`）、订阅与 `AuthHysteria2`、gRPC（`InboundInfo.groups=4`、`FastAddInboundReq.groups=17`、`SetInboundGroupsReq` + `rpc SetInboundGroups`）、HTTP（`PUT /api/inbounds/groups`、`POST /api/inbound/fast` `groups`）、MCP（`set_inbound_groups`、`fast_add_inbound` `groups`）与 CLI（`SetInboundGroups`）统一重命名为 `groups`

### ⚠️ 升级注意
- **破坏性接口变更（HTTP / MCP / CLI / gRPC）**：
  - `PUT /api/inbounds/tags` 已替换为 **`PUT /api/inbounds/groups`**（请求字段 `"groups"`），MCP 工具 `set_inbound_tags` 已替换为 **`set_inbound_groups`**，gRPC `SetInboundAccessTags` 已替换为 **`SetInboundGroups`**，CLI `SetInboundAccessTags` / `setInboundTags` 已替换为 **`SetInboundGroups`**
  - `POST /api/inbound/fast` 与 `fast_add_inbound`、`GET /api/inbounds` 的字段 `"access_tags"` 已重命名为 **`"groups"`**
  - `POST /api/user`、`PUT /api/user`、`GET /api/user` 与 MCP `add_user` / `update_user` / `list_users` 不再接受或返回 `"inbound_tags"`
- **SQLite 向后兼容**：保留既有 `inbounds.access_tags` 列（映射为 `InboundRecord.Groups`）与历史 `users.inbound_tags` 列（`NOT NULL DEFAULT '[]'`，应用层不再读写），现有数据库无需手工迁移即可平滑升级；集群内既有空 `TargetGroup` 的活跃用户在启动 `BackfillClusterFields()` 后会自动回填为节点 `default_group`

## 2026-12-07 — v2.12.0 集群内直连入站链式下游（ChainRelay Option A）与 Snell 出站支持

本次版本新增集群内节点 `direct` 入站快速联动接入链式代理下游（Option A `ChainRelay`，SQLite Migration 20）与 `snell://` 出站支持，全程复用现有 HTTP / MCP / CLI 接口且零新增 HTTP 路由或 MCP 工具，同时补齐并发锁序与凭据脱敏加固。

### Highlights

#### 1. 集群内节点直连入站联动作为链式下游（Option A `ChainRelay`，Migration 20）
- **隔离转发模型，不影响出口直连用户**：创建链式入站指向集群内出口节点时，不再改动或复制出口节点的 `direct` 入站，也不往 `users` 表写入伪造用户；出口节点通过 `ChainRelayEndpointProvider` + `pkg/proxy/chainrelay.Manager` 分配专属 `Forward` 端口并插入 `__relay:<relay_id>` 隔离规则（`xray`/`mihomo`/`snell` 复用直连入站既有共享凭据并靠独立端口边界控流，`hysteria` Mode A 额外签发每条 relay 独立的 `auth_token` 并在 `POST /api/authHysteria2` Fail-Closed 门控后按常量时间校验）
- **无污染与重启保持**：`userMgr.statsCollector` 自动过滤 `__relay:` 内部规则，不进入 `/api/user`、`/sub` 或用户流量指标；`cmd/server.go` 启动阶段在 `LoadFromConfig` 前调用 `PreClaimPersistedPorts`、容器启动后 `RestoreAll`，且容器禁用/启用与进程重启均自动保留原 `bind_port` 恢复 relay
- **gRPC 与 SQLite 持久化**：Migration 20 新增 `chain_relays` 表与 `inbounds.chain_ref_json` 列；`pkg/rpc/proto/rpc_server.proto` 新增 `ProvisionChainRelay` / `RevokeChainRelay` 与 `ChainRef`（`FastAddInboundReq.chain_ref=19`、`InboundInfo.chain_ref=8`、`DeleteInboundByNameReq.force=4`）

#### 2. 复用现有 HTTP / MCP / CLI 接口与引用/级联保护
- **`POST /api/inbound/fast` / MCP `fast_add_inbound` / CLI `FastAddInbound`**：新增可选 `chain_target: {node, container, inbound, host_override?}`（CLI 参数 `-chain_node` / `-chain_container` / `-chain_inbound` / `-chain_host_override`），与 `chain_uri` 互斥；禁止 `node="all"`、禁止重名歧义（需传 `node_id`）、禁止自环、禁止链式嵌套（出口必须为 `direct` 入站）；禁用态容器或入站返回 HTTP `400`；入口节点创建失败时同步执行 `RevokeChainRelay` 回滚（5s 超时）
- **`DELETE /api/inbounds` / MCP `delete_inbound` / CLI `DeleteInboundByName`**：新增可选 `force` 参数（CLI `-force`）。若出口 `direct` 入站正被活跃上游引用且 `force=false`，返回 HTTP `409 Conflict`（RPC Code `602`）并列出引用来源；删除上游 `chain` 入站时在释放本地锁后同步执行 best-effort 级联吊销（出口节点离线不阻塞本地删除，且保留出口原 `direct` 入站和直连用户不受影响）
- **`GET /api/inbounds` & `GET /api/inbound`**：暴露非敏感拓扑字段 `chain_ref`（`exit_node_id`、`exit_node_name`、`exit_container`、`exit_inbound_tag`、`relay_id`）

#### 3. Snell 下游出站支持
- `pkg/proxy/core/chain` 扩展 `SnellVersion` 与 `ObfsHost` 字段并完整解析 `snell://`（v1..v5，默认 5，`obfs`/`obfs-host`）
- `mihomo` 新增 `type: snell` 出站渲染（含 `obfs-opts`）；`xray` 显式拒绝 `snell://` 出站并提示改用 `mihomo` 容器

#### 4. 并发与安全加固
- **严格锁序防 TOCTOU**：全链路遵循 `inboundOpMu -> ContainerMgr.opMu[ct] -> chainrelay.Manager.mu -> ForwardManager.mu / SQLite`，将 `DeleteInboundByName` 引用检查与强制撤销放入 `WithContainer` 回调并同步 `Revoke`/`RestoreContainerRelays`/`ValidateAuthToken` 状态，防止竞态遗留孤立规则或复活已吊销 relay
- **凭据全程不落地 HTTP/MCP/日志**：`outbound_uri` 与 `auth_token` 仅在加密 gRPC 平面内流转；`SanitizeChainURIError` 新增 `chain.ParseURI` 解码脱敏（覆盖 SIP002 `ss://` 密码与 `vmess://` base64 UUID）

### ⚠️ 升级注意
- **数据库迁移与兼容性（Migration 20）**：升级后自动创建 `chain_relays` 表与 `inbounds.chain_ref_json` 列，兼容既有入站与用户数据
- **混合集群滚动升级**：向尚未升级至 `v2.12.0` 的节点发起 `chain_target` 联动将因对端缺少 `ProvisionChainRelay` RPC 而失败；使用集群内链式下游需确保入口与出口节点均升级至 `v2.12.0+`
- **出口入站删除保护变更**：`DELETE /api/inbounds` 删除仍被活跃链式入站引用的出口入站时默认返回 HTTP `409 Conflict`；自动化脚本如需强制删除请传入 `force: true`（或先删除上游 `chain` 入站）

## 2026-12-07 — v2.11.0 动态容器启停、全容器统一 Inbound Detail 抽象与安全加固

本次版本新增运行期动态容器启停与 SQLite 状态持久化（Migration 19）、全容器统一的 `inbound.Detail` 查询抽象与 MCP 深度脱敏，并完成并发安全、端口管理、CLI 对齐及 API 文档的全面加固与测试验证。

### Highlights

#### 1. 动态容器启停与 SQLite 状态持久化（Migration 19）
- **运行期热启停接口**：新增 HTTP `PUT /api/containers/:type`（gRPC `SetContainerEnabled` / MCP `set_container_enabled`，标记 `DestructiveHint: true`）及 `GET /api/containers?include_disabled=true`（返回 `enabled`、`state`、`version`、`source` 与 `supports_chain`），支持集群扇出控制且保留 `nodes.<node>` 仅返回已启用容器列表的向后兼容约定；尚未完成集群双向注册的目标节点计入 `failed`（全部失败返回 `500`）
- **无损禁用与恢复**：禁用容器时先写入 SQLite `container_states`（Fail-Closed），再停止容器进程、通过 `UserManager.SuspendContainerForwards` 摘除活跃 Forward 规则并阻塞恢复期间新建转发，但完整保留持久化 inbound 与用户 `PortMappings`；重新启用时恢复原监听与端口映射
- **升级引导与状态优先级**：首次从旧版升级时自动将 `config.yaml` 中 `containers:` 配置引导写入 SQLite `container_states`；后续启动以 SQLite 状态为准（差异日志仅记录 `diff_keys` 不泄密）；配置文件开关容器方式现已标记为废弃，保留仅作升级迁移用途
- **Mode A 与 `AuthHysteria2` 加固**：修复启动固定端口预占与配置覆盖优先级，确保禁用态 `snell`/`hysteria` 可随时动态启用且显式 `config` 覆盖生效；`AuthHysteria2` 对禁用容器、缺失 `InboundMetaProvider` 实现及 `hysteria-default` 禁用态一律 Fail-Closed 返回 `403`

#### 2. 全容器统一 `inbound.Detail` 抽象与 MCP 脱敏加固
- **全容器 `GET /api/inbound` 统一细节**：打通 `xray`、`mihomo`、`snell` 与 `hysteria`（含 `Mode A` 默认入站）的 `Detail` 抽象，省略 `src_tag` 时返回按 `(container, tag)` 排序的 `[]Detail` 数组，支持 `container` 归一化过滤（含 `hysteria2` → `hysteria`）；对缺少 `"container"` 字段的旧版单对象与数组响应保持兼容，仅管理员 HTTP `GET /api/inbound` 返回完整排障细节且两层共享屏蔽 `chain_uri`/`chain_outbound_uri` 与 `traffic_stats_secret`
- **MCP 全量凭据脱敏**：`SanitizeDetailJSONForMCP` 在大小写与分隔符无关规则下覆盖 `certificates[].key`、`mldsa65Seed`、`reality_mldsa65_seed`、`reality_private_key`、`settings.accounts[].pass`、`quicSettings.key`、`kcpSettings.seed`、`secretKey`、`echServerKeys` 与 `private-key` 等敏感字段，统一脱敏为 `"[REDACTED]"`

#### 3. 安全护栏、并发生命周期与 CLI / 文档完善
- **运行时路径拦截与参数校验**：新增 `ValidateRuntimeConfigOverride` 在 `ContainerMgr` 与 RPC 层递归禁止通过 `PUT /api/containers/:type` 覆盖 `binary_path`、`config_file`、`config_file_path`、`data_dir`、`cert_file`、`key_file`；严格校验四容器端口（`<=65535`，`hysteria` 拒绝 `<0`、`mihomo` 非环回 `external_controller` 必填 `secret`），`hysteria` 配置文件收紧为 `0600` 权限，Binary 下载器增加 `5m` HTTP 超时
- **并发与生命周期修复**：`ContainerMgr` 新增分容器 `WithContainer` 序列化、`StartAll`/`RestoreAll`/`StopAll` 短持锁快照、管理端口与旧 Mode A 固定端口失败回滚以及重复/别名容器条目校验；统一 `Xray Executor` 与 `BaseContainer` 状态机；`Mihomo` 与 `Hysteria` 启动失败时同步清理事件协程、后台任务与残留 UDP 转发规则
- **CLI 与文档对齐**：`cmd/cli/` 新增 `ListContainers`、`SetContainerEnabled` 及 `GetInbound -container` 参数与自动补全；同步更新 `README.md`、`docs/http-api-reference.md`（v8）与 `docs/mcp-guide.md`

### ⚠️ 升级注意
- **数据库迁移与兼容性（Migration 19）**：本次新增 `container_states` 表，向后兼容旧版索引；首次从旧版本升级启动时会自动将 `config.yaml` 中 `containers:` 段迁移入库，之后动态开关应通过 `PUT /api/containers/:type` / MCP / CLI 操作，重启优先以 SQLite `container_states` 为准
- **滚动升级行为**：向未升级至 `v2.11.0` 的旧版节点调用 `PUT /api/containers/:type` 时，旧节点返回 gRPC `Unimplemented` 并记入 `failed`（混合集群返回 `200`、全部旧节点返回 `500`）；向未升级至 `68465dc` 的旧节点省略 `src_tag` 查询 `GET /api/inbound` 遇到 Code `901` 时，混合集群仍返回已升级节点结果并记失败日志
- **运行时配置安全边界**：通过 `PUT /api/containers/:type` / `set_container_enabled` 传 `config` 时不再允许覆盖 `binary_path`/`config_file`/`config_file_path`/`data_dir`/`cert_file`/`key_file`（返回 `500` / Code `601`）；如需修改宿主机路径请编辑本地配置文件并重启节点

## 2026-11-27 — v2.10.1 订阅显示命名统一、全局 `_01` 去重与链式代理 API 文档完善

本次小版本统一了多客户端订阅节点的显示命名与全局去重规则，使链式入站直接展示后端代理名称，并补齐了链式代理及两层 Tag 相关的 HTTP API 与内置 `/help` 文档。

### Highlights
- **全客户端统一命名**：`Clash`、`Surge`、`Qv2ray` 与 `Common`（Base64，覆盖 Shadowrocket / v2rayN 等）统一将集群节点显示名格式收敛为 `🌿 <PROTO>_<Name>`，协议前缀全大写（`VLESS` / `VMESS` / `TROJAN` / `SS` / `SNELL` / `HYSTERIA2` / `TUIC` / `ANYTLS` / `SOCKS5` / `HTTP`）；外部订阅（`ext_sub`）保留原名不加前缀
- **链式入站展示后端代理名**：链式入站（`inbound_type="chain"`）不再拼接前置节点名 `<NodeName>-`，显示名按 `meta.Remark` → `chain_uri` 后端代理名（`#fragment` / VMess `ps`）→ `tag` 优先级解析；直连入站保持 `<NodeName>` 或 `<NodeName>-<remark>`
- **全局重名从 `_01` 起去重**：跨集群节点与外部订阅统一全局查重，存在同名时**所有**重复项（含首个）统一追加 `_01`、`_02`、`_03` 后缀，并跳过已被其他唯一条目占用的候选名；同步补齐 URI `#fragment` RFC 3986 编码、无损 VMess/URI 改名与 Surge 控制字符清洗
- **API 文档与 `/help` 补齐**：更新 `docs/http-api-reference.md` 至 v5 并同步 `/help/user`、`/help/inbound` 等静态帮助文本，完整覆盖链式入站（`inbound_type` / `chain_uri` / `remark` / `access_tags`）、`PUT /api/inbounds/tags` 与用户 `inbound_tags` 字段

### ⚠️ 升级注意
- **无 proto、配置与数据库 Schema 变更**（仍为 Migration 18），可直接从 `v2.10.0` 原地平滑升级或回滚
- 若外部客户端策略组或正则规则依赖旧版订阅节点名（如原先无 `🌿 <PROTO>_` 前缀、旧 `_2`/`_3` 去重后缀，或链式入站带 `<NodeName>-` 前缀），升级后请同步调整匹配规则

## 2026-11-26 — v2.10.0 服务端链式代理 + 两层 Tag 隔离 + 内嵌 MCP + 反代 grpcs:// 与泄漏修复

本次版本合入四组主要能力与稳定性修复：服务端链式代理（Chained Proxy）与两层 Tag 物理隔离、内嵌无状态 MCP Server（`/mcp`）、反代感知广播地址（`grpcs://`）与 `http_token` 自动生成，以及多项内存 / Goroutine 泄漏修复。

### Highlights

#### 1. 服务端链式代理（Chained Proxy）与两层 Tag 物理隔离（Migration 18）
- **1:1 链式入站（`inbound_type="chain"`）**：`POST /api/inbound/fast` 支持在新建 inbound 时绑定 `chain_uri`（支持 `socks5`/`http`/`ss`/`vmess`/`vless`/`trojan`/`hy2`/`tuic` 及家宽 URI 兼容）与可选 `remark`、`access_tags`；禁止原地篡改已有 inbound 的类型或后端 URI，并在全容器与持久化层做全局 tag 防覆盖校验
- **Loopback 收口与 Fail-Closed 零直连泄漏**：`FastAddInbound` 默认监听地址收紧为 `127.0.0.1`，chain 入站强制锁定 `listen` / `listen_addr` 为 `127.0.0.1`；`mihomo` 采用 `Mode: "rule"` + `IPv6: true` + `listener.proxy` + 顶部 `IN-NAME` 规则双重锁定，`xray` 启用 `RoutingService` 并按 `ado` → `adrules -append` → `AddInbound` 顺序注入（失败逆序回滚，重启等待 gRPC 就绪后重放），后端断连时严格 Fail-Closed，不回落直连
- **后端地址安全准入（方案 A）**：`pkg/proxy/core/chain` 统一拦截未指定地址、非标准/尾部点号数值 IPv4、多播/广播、链路本地/云元数据段（`169.254.0.0/16`、`fe80::/10`）及本机管理/已分配端口；默认拒绝 loopback，显式配置 `end_node.allow_loopback_chain_target: true` 后可放行（仍拦截管理/已分配端口）；域名原样保留以支持 DDNS（Xray 出站设 `targetStrategy: "AsIs"`）
- **两层 Tag 命名空间物理隔离**：Layer 1（Node 层 `local_node_groups` ↔ `UserSpec.TargetGroup`）与 Layer 2（Inbound 层 `InboundMeta.AccessTags` ↔ `UserSpec.InboundTags`）物理隔离、允许同名重用且绝不交叉穿透，同时约束数据面（4 容器 Forward 端口分配与本地 `AuthHysteria2`）与用户视图（`/sub`、`/api/profile`、普通用户 `GET /api/user`）
- **运行期免重启改签与脱敏查询**：新增 `PUT /api/inbounds/tags`（gRPC `SetInboundAccessTags` / MCP `set_inbound_tags`）跨节点原子更新 `access_tags` 并即时对账，不重启代理进程；`GET /api/inbounds`（及 MCP `list_inbounds`）仅返回脱敏后的 `chain_protocol` 与 `chain_target`，绝不回显原始 `chain_uri`；多 inbound 订阅输出 `<NodeName>-<remark|tag>` 并在 Clash/Surge 转换时自动去重

#### 2. 内嵌无状态 MCP Server（`/mcp`）
- 在现有 `end_node.http_port` 上挂载 Stateless Streamable HTTP MCP 端点 `/mcp`（基于官方 Go SDK），通过统一 `Endpoint[Req, Resp]` 抽象与 HTTP API 共享执行函数、参数校验、鉴权中间件与多节点 gRPC 扇出（详见 `docs/mcp-guide.md`）
- 新增 `end_node.mcp.enabled`（默认 `false`，关闭时返回 404）与 `end_node.mcp.read_only`（默认 `true`）；全开放时向 Admin 暴露 33 个工具（9 只读 + 24 写，9 个高危写工具标记 `DestructiveHint: true`）、向普通用户暴露 7 个工具，物理隔离 `adminServer` 与 `userServer`
- MCP 响应层对 `auth_token` 统一脱敏为 `"[REDACTED]"`，且新增路由/MCP 漂移守卫测试防止新接口遗漏

#### 3. 内存 / Goroutine 泄漏与热点分配修复
- **Ping 采集器有界化**：关闭 `pro-bing` 的 `RecordRtts`/`RecordTTLs` 并限定每轮 `Count` 与 `Timeout`，以原子索引与 `WaitGroup` 收口生命周期；新增 `end_node.enable_ping_check`（默认 `false`），双探测均关闭时短路 `PingCollector` 并在停服时停止
- **Xray 生命周期与退出清理**：`xray.Executor` 以 `lifecycleMu` 串行化启动/停止，启动失败回滚事件订阅与对账循环，新增幂等 `Close()` 退订 `UserManager` 事件
- **JWT 黑名单与状态采集**：`tokenBlacklist` 记录过期时间并支持懒清理与周期扫除；`GetStatus` 行数统计改用 `sync.Pool` 复用 32 KB 缓冲流式读取，消除每秒高频大块内存分配

#### 4. 反代感知的广播地址（`grpcs://`）+ `http_token` 自动生成（Migration 17）
- 新增 `end_node.reverse_proxy.grpc_addr`，形如 `grpcs://cluster.example.com:443`。留空 = 广播 `grpc://{proxy_host}:{rpc_port}`，**与 v2.9 逐字节一致**。缺 scheme 按 `grpc://`，缺端口按 grpc→80 / grpcs→443（比照 http/https）；本节点 gRPC server 仍为明文 h2c，TLS 由反代终止
- `proto.Node` 新增 `bool tls = 6`。**传输方式被声明，不被探测** —— 没有任何 TLS 失败回退明文的降级逻辑
- `static_nodes` 支持 URL 标量（`"grpcs://node2.example.com:443"`），与原 `{host, port}` mapping 共存
- **`end_node.http_token` 留空时自动生成**，存进数据库（`local_secrets`，migration 17），重启保持不变，**只在生成那一次把明文打进日志**。它是纯本机凭据，从不跨节点比较
- 顺带修一个**既有鉴权绕过**：`getAuthHandlerFunc` 原无空值守卫，`http_token` 为空时不带 `X-Token` 的请求 `"" == ""` 直接通过 —— `/api/metrics` 此前无鉴权；现空 token 一律拒绝
- 顺带修 `IsComplete` / `StaticNode.IsValide` 的 `Port > 1000`（防止 443 被丢弃）以及拨号地址拼接改用 `net.JoinHostPort`（修复 IPv6 字面量）

### ⚠️ 升级注意

**不配 `reverse_proxy` / `mcp` / `chain` 入站时默认行为与 v2.9 兼容**，proto / 配置 / 静态节点写法全部向后兼容。

**数据库迁移与回滚（Migration 17 & 18）**：Migration 17 与 18 仅包含 `ADD COLUMN ... DEFAULT ...` 与新建 `local_secrets` 表，迁移器对 `Version <= maxVersion` 是跳过而非报错（只有版本**断档**才报错），因此 **v2.9 二进制可以直接打开 v2.10 的库**（已实测）。但需注意：若在 v2.10 中已经创建了 `inbound_type="chain"` 的入站或配置了 `access_tags`/`inbound_tags`，回滚到 v2.9 后老二进制会忽略这些新增列（chain 入站将失去链式出站隔离语义、Layer 2 tag 门控不再执行），请在回滚前先清理相关 chain 入站或确认影响范围。

**唯一会因默认行为收紧而受影响的场景**：`enable_prometheus: true` **且** `http_token` 留空**且**抓取端不带 `X-Token` 的组合。此前 `getAuthHandlerFunc` 没有空值守卫，空 token 时 `"" == ""` 让 `/api/metrics` 事实上无鉴权；现在 token 会被自动生成、空 token 也一律拒绝，这个端点开始要求认证。升级前请给抓取端配上 token（启动日志会打印一次），或显式设置 `http_token`。其余 `/api/*` 路由不受影响（主鉴权中间件原本就有 `xtoken != ""` 守卫，JWT 登录不受影响）。

**其他配置与内核注意**：
- **Xray 26.2.6+ 链式出站限制**：Xray 26.2.6 已移除 `allowInsecure`、`network: "http"`（`h2`）与 `security: "xtls"`，在 Xray 容器上添加含这三类参数的 `chain_uri` 会被直接拒绝，请改用 `mihomo` 容器（或将传输改为 `xhttp`）。
- **`end_node.enable_ping_check` 默认 `false`**：如依赖节点间 ICMP/TCP ping 指标，请在配置中显式设为 `true`（或通过 `SetPingCheck` RPC 开启）。
- **`FastAddInbound` 默认监听地址收紧为 `127.0.0.1`**：如需直连监听公网接口请显式传入 `listen_addr`（`chain` 入站强制锁定 `127.0.0.1`）。
- **启用 `grpcs://` 必须按顺序走**：
  ```
  1. 全集群升到 v2.10(不配 reverse_proxy)  → 行为与 v2.9 一致,零风险
  2. 逐台配 grpc:// 反代(无 TLS)           → 老节点也能拨通,仍然兼容
  3. 全部升完后才改成 grpcs://              → 此时已无老节点
  ```
  老节点不认识线上的 `tls` 标志，只会用明文拨 —— 所以第 3 步之前开 grpcs 会让老节点连不上该节点。配了 `grpcs://` 时启动会打 WARN 提醒这个前置条件。
- **已知后果**：CLI 的 `--domain` 缺省取 `node.GetHost()`，配了反代后该值变成集群面地址，不再适合当证书域名。配了反代就显式传 `--domain`。根因是 `proxy_host` 一个字段扛了三重身份（广播拨号 / 订阅链接 / ping 目标），拆分留作后续。

## 2026-07-28 — v2.9.1 管理 API 监听地址与 gRPC 解耦

`end_node.http_listen` 一直存在,但它留空时的行为与文档相反:`config.go` 和
`config.example.yaml` 都写着"回退到 listen",而代码自 `f3ebd40`(2026-03 重写)起
实际用 `127.0.0.1`。分歧跨越六个版本没被发现 —— 解析是 `cmd/server.go` 里一行内联
默认值,零测试。本次按文档语义统一:**留空继承 `listen`**。

### Highlights

- 解析收敛为 `EndNodeConfig.ResolveHTTPListen()`,带 9 个 case 的表驱动测试。
  `http_listen` 与 `listen` 都为空时回退 `127.0.0.1`(绑空 host 等于绑所有网卡)
- 新增 `HTTPListenIsInherited()`,把"继承来的暴露"与"显式配置的暴露"区分开
- 启动日志三态:**因继承而对外可达 → WARN**(没人显式选择过)、显式对外可达 → INFO、
  仅本机 → INFO。不用逐台翻配置就能从日志确认集群的暴露面
- `config.example.yaml` / `PROJECT_GUIDE.md` 改为描述真实语义,并写清集群配法

### ⚠️ 升级注意(行为变更)

**升级前必须检查**:`end_node.listen` 为 `0.0.0.0`(或任何非 loopback 地址)且**未配置**
`end_node.http_listen` 的节点,升级后管理 API 会从**仅本机变为对外可达**。

处理方式:给所有不该对外提供管理 API 的节点显式加上

```yaml
end_node:
  http_listen: 127.0.0.1
```

隐藏必须显式 —— 留空的方向是暴露。升级后这些节点的启动日志会打 WARN 点名该问题,
但请在升级前就配好,不要依赖事后看日志。

## 2026-07-28 — v2.9.0 端口分配只剩一个权威

线上 mihomo 报 `listen udp 127.0.0.1:10000: bind: address already in use`。10000
不是运气不好,是硬编码的:`NewDefaultInbound` 把 `port=0` 换成 10000,所有不显式传
端口的 inbound 都落在同一个地址,第一个绑上、其余静默失败(mihomo 接受配置、只在
自己日志里报绑定错误,v2raymg 照样落库并广告该 listener)。

### Highlights

- **进程内只剩一个 `PortAllocator`**。用户侧 forward 端口与四个容器的 inbound
  后端端口共用同一张分配表。此前有三个互不知情的决策者:forward 的分配器、xray 私有的
  `generateRandomPort(4000,5000)`(1001 个取值、不查可用性、不与自己的 inbound 去重)、
  以及 `port==0 → 10000` 的兜底常量
- **抽签范围 ≠ 记账范围**。`min_port/max_port` 只约束 `Allocate()` 的随机抽签;
  `AllocateSpecific()` 接受记账范围内任意端口。此前用抽签范围校验显式端口,导致范围外的
  端口永远登记不进来(于是无人阻止 `Allocate()` 再发一次),也让收窄抽签范围变成破坏性变更
- **显式端口绝不静默替换**。运维或持久化记录指定的端口要么拿到、要么报 `ErrPortInUse`,
  与 forward 侧对 pinned `ListenPort` 的既有规则一致。只有 `port=0` 才抽签
- **启动预扫**(`cmd/server.go` 第 2b 步):持久化 inbound 端口在任何容器构造之前认领。
  放进容器只能保证单容器内有序,而生产上的撞车是跨容器的
- **管理端口进 `Reserved`**(rpc / http / xray gRPC API / hysteria traffic-stats /
  mihomo external-controller)。xray 的 62789 不能漏 —— `killProcessOnPort` 会 SIGKILL
  任何持有该端口的进程,只挡 `pid > 1`,不看进程名也不排除自己
- 删除 `forward.GlobalForwardManager` 死单例,改经 `container.BuildOptions.PortClaimer`
  窄接口注入;删除 xray 中定义了却从未赋值/读取的 `ExecutorConfig.PortAllocator`
- 修正 `config.example.yaml` / `config/test-endnode.yaml` 的 `minport`/`maxport`/
  `userandom` 拼写 —— 与 yaml tag 不匹配、一直被静默丢弃,**从来没有人配置的端口范围真正生效过**

### 升级注意

- **无 proto / DB schema / 集群协议变更**,混部与滚动升级不受影响,现有配置文件不用改
- 存量库里两条 inbound 撞同一端口(很常见:两个 `port=0` 都被改写成 10000)时,启动会打
  ERROR 点名双方,**但不阻止启动**,行为与升级前一致 —— 只是从静默变成可见
- 新建 xray inbound 的自动端口从 `[4000,5000]` 改为共享抽签范围;存量 inbound 恢复原端口
  不受影响。注意 xray inbound 绑 `0.0.0.0`,与 mihomo/hysteria/snell 绑 loopback 不同
- `FastAddInbound` 显式指定已占用端口时现在返回 `ErrPortInUse`,而非报告成功后绑不上
- forward 端口恰好等于某 inbound 端口的用户会被重新分配一次,需重拉订阅。这类部署升级前
  本来就是坏的(两者抢同一端口),等于把静默故障换成一次可见变更

## 2026-07-28 — v2.8.1 种子只剩地址,名字一律从线上学

`static_nodes[].name` 从配置结构里彻底移除。种子只回答"往哪儿拨";目录自 v2.8.0 起按节点
自己的持久化身份索引,运维写在地址旁的标签从来不是任何东西的证据。

### Highlights

- YAML 解码是宽松模式,老配置里残留的 `name:` 被静默丢弃,**升级零改动**
- 自我识别从"猜名字"换成"问出来":`assertResponder` 比对应答方 `node_id` 与本机 id。
  原先按名字过滤只能抓到"名字恰好一模一样"那一种拼法,漏掉的自引用种子会被装上本机身份,
  导致节点**永远给自己发心跳**
- 名字漂移改为每次应答都收敛(id 相同、名字不同则原地刷新),不再只在首次注册时传播

### 升级注意

与 v2.8.0 完全兼容,可混合部署、可滚动升级。无 proto / schema / API 变更。种子在完成
首次交互前 `/api/node` 里 `name` 为空(默认心跳 10s,最多空 10s)。

## 2026-07-27 — v2.8.0 节点身份改由持久化 UUID 决定

节点目录从按 name 索引改为按 `node_id` 索引 —— 首次启动随机生成、持久化在本地 DB
(`local_node_identity` 单行表)的 UUID,节点自维护,**没有任何配置项**。name / host / port
全部降为可变属性。

### Highlights

- 改地址是同一条目的原地替换,不再是"陌生人跟自己的旧条目抢位置"。换址后集群收敛从
  ~80s(或旧地址仍可达时永不收敛)降到 ~5.5s
- **注册一律接受**,不因身份/地址不符而拒绝 —— 该撤回旧声明的实例已经不存在了,拒绝在结构上
  无解。"感知顶替"改由告警承担
- "删库但不改配置"的盲区靠**应答方身份**堵住:每个响应带 `responder_node_id`,调用方发现
  地址被别的身份接管就立刻置脏旧 id;置脏期拒绝 gossip 更新但不拒绝该节点自己的直接注册,
  且不立即回收(`DirtyNodeTTL = 3×NodeTimeOut = 180s`)
- migration 16:新增 `local_node_identity` / `cluster_seeds`,`cluster_nodes` 改以
  `node_id` 为主键

### 升级注意

`ComputeNodesSum` 不折入 `node_id`、心跳线上的 `nodesMap` 仍以 name 为 key —— 与 v2.7
保持 wire 兼容,**无需全集群同批升级**。proto 字段全部 additive。

## 2026-07-26 — v2.7.0 移除 center node 与 cluster name

`static_nodes` 是唯一的入网途径,动态发现的节点持久化到 `cluster_nodes` 表以抗重启。

### Highlights

- **center node 彻底移除**:它唯一的作用是发现,而 `static_nodes` 覆盖同样的能力且更好
  (带 `isLocal`、永不被 60s 超时回收、注册双向)。同时 center 是集群面唯一一条默认明文的
  链路,还携带集群主密钥
- **cluster name 一并移除** —— token 才是唯一的成员边界,名字是只会误拒合法节点的冗余第二因子
- 旧配置里的 `node_type: center` / `center_node` / `center_token` 一律忽略并在启动时逐条 WARN

### 升级注意

破坏性变更(`feat(cluster)!`):需全集群升级。`Node.cluster_name` 在 proto 里保留为 `reserved 3`。

## 2026-07-26 — v2.6.0 心跳目录摘要增量同步 + 转发层双栈

### Highlights

- 心跳不再每轮回带全量 `nodesMap`:两端各带 `nodes_sum`,稳态只比摘要;不一致时一次往返双向收敛。
  杀手开关 `end_node.cluster.node_sum_sync`(默认 true)
- 摘要必须排序后折叠(`cluster.ComputeNodesSum`,只折 name/host/port,不折运行期状态)——
  不排序会让已收敛的两端算出不同摘要,变成永久假性不一致
- 转发监听默认双栈(IPv4 + IPv6),由 `forward.listen_stack` 控制;单规则可用
  `ForwardRule.ListenAddr` / `ListenStack` 覆盖。双栈下两半都是 best-effort
- `forward.AddRule` 在 bind 撞上 EADDRINUSE 时改到另一个端口重试(仅限自动分配的端口;
  pinned 端口绝不静默替换)
- 新增 1-center + 3-end 集群回归套件,CI 强制

## 2026-04-25 — Mihomo Protocol Expansion Phase 6 (TUIC)

Adds TUIC v5 support to the mihomo container's structured `ProtocolParams`
path. TUIC is the second QUIC/UDP protocol after Hysteria2 — it reuses
the same forward-layer UDP rule and `waitUDPListener` test pattern, so
Phase 6 lands as a focused per-protocol addition rather than another
infrastructure expansion. v4 (token-based) is intentionally unsupported;
v2raymg targets v5 (uuid+password) for per-user attribution.

### Highlights

- New `parseTUIC`: required `uuid`+`password`, **strict
  `uuid.Parse` validation** (mihomo Alpha silently zeros invalid uuids
  via `FromStringOrNil`, which would collapse all users onto a single
  zero-uuid key), Transport forced nil (QUIC fixed), Security forced
  TLS (reality / none rejected). `congestion_controller` whitelist
  `bbr|cubic|new_reno`; `udp_relay_mode` whitelist `native|quic`.
- `MihomoInbound.AddUser` now picks UDP for TUIC via the same
  `forwardNetworkForProtocol` hook hy2 introduced.
- `fillTuicListener` emits `users: { <uuid>: <password> }` (v5 single-user;
  v4 `token:` is mutually exclusive and never written),
  `certificate`/`private-key`, `alpn: [h3]` default, plus
  **explicit `congestion-controller: bbr` default**. Mihomo's
  parse-time bbr default lives in `listener/parse.go:116` and runs only
  through `parse.ParseListener`; emit the value explicitly so the
  listener's wire-level behaviour is obvious from the yaml.
- `ClashProxy` gains five TUIC client-only fields:
  `congestion-controller`, `udp-relay-mode`, `reduce-rtt`,
  `heartbeat-interval`, `disable-sni`. Note **`reduce-rtt`** (not
  `zero-rtt-handshake`) — that's the actual mihomo client tag name;
  `TestConvertTuic_ReduceRTT` locks a yaml-marshal assertion against
  the wrong key name.
- `convertTuic` reads from Extensions and converts
  `heartbeat_interval` to integer milliseconds, accepting **both Go
  duration strings ("10s")** and **raw ms ints ("10000")** so an
  operator copying mihomo's literal default doesn't silently land on 0.
- New codec `tuic.go` (dae-spec v5 only): query keys use underscores
  (`congestion_control`, `udp_relay_mode`, `disable_sni`) per
  mihomo's URI parser; v4 token form (userinfo without colon)
  rejected loudly; `allow_insecure=1` honoured on Decode but never
  Encoded (mihomo strips it; the clash path conveys
  `skip-cert-verify` directly through `ClashProxy`).
- HTTP handler gains five TUIC convenience fields:
  `congestion_controller`, `udp_relay_mode`, `zero_rtt_handshake`,
  `heartbeat_interval`, `disable_sni`.

### Tests

- 50+ new unit tests across `params_tuic_test.go`, `tuic_test.go`
  (codec round-trip incl. IPv6 host, v4 rejection),
  `profilegen_tuic_test.go` (golden yaml + listener-only / client-only
  field separation), `subscription_tuic_test.go`, and
  `clash_protocol_test.go` (incl. `disable_sni` end-to-end,
  `heartbeat_interval` numeric/duration/negative).
- Sentinel tests in five mihomo `*_test.go` files migrated from
  TUIC → AnyTLS (anytls is the new "unsupported" sentinel until
  Phase 7).
- Integration test `pkg/proxy/systemtest/mihomo_tuic_matrix_test.go`:
  three matrix cases (tls baseline / tls+bbr+reduce-rtt / tls+cubic)
  plus a cross-cutting subscription-chain case walking
  `GetUserSubscriptions → ConvertTuicForTest → spawnMihomoClient`.
  UDP listener readiness reuses Phase 5's `waitUDPListener`.
- `go test ./... -race -count=1` — 36 packages green.

### Docs

- README `Supported Proxy Kernels` table updated to include TUIC under
  the mihomo row.
- Wiki `wiki/knowledge/mihomo-container/{index,details,edge-cases}.md`
  refreshed with TUIC schema facts and Phase 6 status.

## 2026-04-25 — Mihomo Protocol Expansion Phase 5 (Hysteria2)

Adds Hysteria2 to the mihomo container's structured `ProtocolParams`
path — the first QUIC/UDP protocol to land on this container, completing
Phase 5 of the protocol expansion plan. Hysteria2 in mihomo has no
legacy SharedCred path; the older single-inbound `hysteria` container is
unchanged and stays in service for legacy deployments.

### Highlights

- New `parseHysteria2`: required `password`, Transport forced nil
  (QUIC fixed), Security forced TLS, `obfs ∈ {"", "salamander"}` with
  `obfs_password` mandatory under salamander, `up`/`down` and
  `ignore_client_bandwidth` allowed to coexist.
- `MihomoInbound.AddUser` now picks the forward-layer transport per
  protocol (`hy2 → udp`, others remain TCP); Phase 6 TUIC reuses the
  same hook.
- `fillHysteria2Listener` emits mihomo's exact yaml schema:
  `users: { default: <password> }`, `certificate`/`private-key`,
  `alpn: [h3]` default, plus optional obfs/up/down/ignore-client-bandwidth/masquerade.
- `ClashProxy` gains `Up`/`Down`; `convertHysteria2` reads them from
  Extensions. **Masquerade is server-only** and intentionally NOT
  propagated to client config (mihomo's outbound schema lacks it);
  `TestConvertHysteria2_DropsMasquerade` locks this with a
  `yaml.Marshal` + `strings.Contains` reverse assertion.
- Hysteria2 URI standard only carries 5 query keys; Up/Down/Masquerade
  travel via `SubscriptionSpec.Extensions`, not the URI, preserving
  third-party client compatibility.
- HTTP handler gains six hy2 convenience fields:
  `Obfs`, `ObfsPassword`, `Up`, `Down`, `Masquerade`, `IgnoreClientBandwidth`.

### Tests

- 33 new unit tests across `params_hysteria2_test.go`,
  `profilegen_hy2_test.go`, `subscription_hy2_test.go`,
  `clash_protocol_test.go`, and `TestValidateHysteria2_ErrorPaths`
  (9 cases + baseline).
- Regression test for the legacy hysteria container at
  `pkg/proxy/containers/hysteria/container_fastadd_test.go`.
- Integration test `pkg/proxy/systemtest/mihomo_hy2_matrix_test.go`:
  three matrix cases plus a cross-cutting subscription-chain case
  walking `GetUserSubscriptions → ConvertHysteria2ForTest →
  spawnMihomoClient`. New `waitUDPListener` helper polls UDP dial
  (50ms × ≤60 iterations) instead of a fixed sleep.
- `go test ./... -race -count=1` — 36 packages green.

### Docs

- `docs/mihomo-container-implementation-plan.md` adds "协议扩展 Phase 5"
  with upstream schema research and verification commands.
- `docs/http-api-reference.md` adds Hysteria2 row to the protocol
  matrix and a worked example.
- `wiki/knowledge/mihomo-container/{index,details,edge-cases,.meta.yaml}`
  refreshed with hy2 schema facts and 5 new FAQ entries.

## 2026-04-24 — FastAddInbound Params Normalisation + Mihomo certmgr Integration

Unifies the "caller picks a protocol + port, the system fills the rest" UX
across every container by introducing a single container-agnostic
normalisation layer between the RPC FastAddInbound handler and the
container's own FastAddInbound. The layer handles protocol-level defaults
(credentials + TLS cert sourcing) so individual adapters no longer have
to each reinvent the "generate if absent" logic — and so that mihomo
(which used to reject empty credentials at the adapter) now accepts the
same CLI default path that xray has always handled.

### `pkg/proxy/core/params/defaults.go` (new)

- `FillDefaults(params, protocol, certMgr, scratchDir) error` — two jobs:
  1. **Credential fill** — missing vmess uuid / trojan password / ss
     password+cipher are generated on the spot. Matches xray's
     long-standing behaviour.
  2. **Cert source normalisation** for TLS-required protocols (currently
     trojan). Accepts four equivalent inputs:
       - `cert_file` + `key_file` (paths)
       - `certificate` + `key` (PEM content; materialised to scratchDir)
       - `domain` (looked up via CertManager)
       - `self_signed: true` (generated + materialised)
     On success, `params["cert_file"]` and `params["key_file"]` hold
     absolute paths every downstream adapter can consume directly.
     `params["cert_source"]` records provenance so the container layer
     knows whether v2raymg owns the files (and must clean them up).
  3. **Trojan TLS enforcement** — a trojan request with no cert source
     returns a clear error before the container ever sees it.
- 20 unit tests cover every protocol × every source path + error modes.

### RPC layer

- `pkg/rpc/server/end_node_inbound.go::FastAddInbound` now calls
  `FillDefaults` after the `extra_params` merge but before handing
  `params` to `c.FastAddInbound`. A small adapter bridges
  `pkg/rpc/server.CertManager` to `params.CertManager`.

### Mihomo container changes (all backward-compatible)

- `process.Runner.RunnerConfig.Env []string` — new field; the child
  process's env is `os.Environ() + Env` when non-nil.
- `MihomoContainer.CertScratchDir() string` — returns DataDir. The RPC
  handler type-asserts this interface to decide where to materialise
  cert files so they satisfy mihomo's SAFE_PATHS rule.
- `MihomoContainer.WithSafePathRoots(roots ...string)` — adds directories
  to the `SAFE_PATHS` env var set at mihomo process startup. The
  mihomo factory wires `certmgmt.Manager.Path()` in automatically via
  `BuildOptions.CertManager`, so certmgr-issued cert paths (outside
  DataDir) get accepted by mihomo's path safety check.
- `pkg/certmgmt/service.Manager.Path() string` — new getter exposing
  the storage root so the mihomo container can whitelist it.
- `MihomoSharedCred.CertSource` — new JSON field ("", file, pem,
  domain, self_signed). `RemoveInboundConfig` now deletes cert+key
  files when source is pem/self_signed (material v2raymg wrote); it
  leaves file/domain sources untouched (caller- or certmgr-managed).
- `mihomoFactory.New` now also wires `BuildOptions.UserManager` via
  `WithUserManager`. Previously unwired — production mihomo user
  events did not flow through ContainerMgr-built containers. Unit
  tests bypassed the factory so this was hidden; production tripped
  over it once the container actually loaded from config.

### E2E

- `TestMihomoE2E_FillDefaults_TrojanSelfSigned` (integration) — drives
  trojan through the FillDefaults self_signed source, verifies:
  cert lands under DataDir, mihomo boots the listener, chain reaches
  the configured target, RemoveInboundConfig deletes cert+key files.
  Shares rig with `TestMihomoE2E_RealInternet`.

### CLI

- `cmd/cli/suggest.go::containerSuggest` description expanded to
  `xray (default) / snell / hysteria / mihomo`. No other CLI changes:
  the v2raymg HTTP API's `extra_params` stays the escape hatch for
  uncommon fields; CLI wiring for it is left as a future task.

### Migration

No config changes. Existing deployments keep working — callers that
hand-crafted full `params` with all credentials + cert paths continue
to pass through unchanged. The new behaviour only kicks in when a
field is absent.

## 2026-04-24 — Mihomo Container Stage 11+: Real E2E System Test

End-to-end system test that runs mihomo as BOTH the v2raymg-managed server
and the SOCKS5 client, proving the full production chain
(`curl → mihomo-client → forward port → mihomo-server → google.com`) and
three disruption scenarios that prove the chain really goes through the
server.

### New integration test: `TestMihomoE2E_RealInternet`

File: `pkg/proxy/systemtest/mihomo_e2e_test.go`. Three protocol subtests
(vmess / trojan / shadowsocks), each running a five-step sequence:

1. **positive_baseline** — HTTP GET https://www.google.com (or
   `MIHOMO_E2E_TARGET` override) via SOCKS5 → mihomo-client → forward port
   → mihomo-server → DIRECT → target. Must return < 500.
2. **negative_stop_server** — `container.Stop()`; same GET must fail.
3. **recover_restart_server** — `container.Start()`; GET must succeed
   AGAIN and the user's forward port must be the same (PortMappings
   invariant).
4. **negative_change_credential** — `RemoveInboundConfig` +
   `FastAddInbound` on the same tag+port with fresh credentials;
   PortMappings keeps the forward port stable, so the only changed
   variable is the listener's uuid/password/cipher. Client still armed
   with old credentials → handshake fails.
5. **negative_remove_user** — `RemoveUser`; forward rule is torn down;
   same GET must fail.

Run:
```bash
# MIHOMO_BIN optional (Updater downloads Alpha if unset)
# XRAY_BIN is NOT required for this test
go test -tags=integration ./pkg/proxy/systemtest -run TestMihomoE2E_RealInternet -v
```

### Trojan TLS certificate support (P2-9 resolved)

The E2E test surfaced P2-9 as CERTAIN (not UNCERTAIN as the stage 6+7
review left it): mihomo Alpha rejects trojan listeners at boot time with
`disallow using Trojan without both certificates/reality/ss config`. And
once a cert is attached, mihomo enforces a SAFE_PATHS rule — the cert file
MUST live under mihomo's DataDir (`-d` argument).

FastAddInbound now supports optional `cert_file` / `key_file` trojan
params:

- `pkg/proxy/containers/mihomo/inbound.go::MihomoSharedCred` adds
  `CertFile` / `KeyFile` fields with `omitempty` JSON tags (store format
  stays compatible with vmess/ss records). `Validate` enforces the pair
  rule: both set or both empty.
- `pkg/proxy/containers/mihomo/adapter.go::extractSharedCred` reads
  `cert_file` / `key_file` when present, ignoring them when absent (non-
  trojan callers and legacy unit-test fixtures are unaffected).
- `pkg/proxy/containers/mihomo/profilegen.go::BuildListener` emits the
  mihomo yaml fields `certificate` / `private-key` when the pair is set.
- `pkg/proxy/systemtest/mihomo_helpers_test.go::mihomoTestRig` exposes
  `dataDir` so integration tests can write cert files under mihomo's home
  directory (SAFE_PATHS).

## 2026-04-23 — Mihomo Container Stage 10

### Stage 10a: Post-Start Liveness Probe (A2-3, P1)

Closes the gap where `pkg/proxy/containers/mihomo/updater.go::Update` reported
`Restarted=true` if the new binary forked+execed successfully but then crashed
on startup (GOAMD64 mismatch, missing dynamic deps, config parse error). The
old binary was already swapped; there was no auto-rollback path.

- `ProcessController` interface adds `WaitReady(ctx context.Context) error`.
  `MihomoContainer.WaitReady` probes `GET /version` via its internal REST
  client, returning `ctx.Err()` on timeout. A nil `restClient` (container
  never Started through its own hooks) returns an error so the Updater
  triggers rollback instead of silently passing.
- `UpdaterConfig` adds `ReadinessTimeout time.Duration` (default 10s, matches
  `process.go::readinessTimeout`). `Update` also falls back to 10s when the
  config was built without `NewUpdater` (mirrors the existing
  `RestartPolicy` "" → Always normalisation).
- `Update` Step 7 now: `Stop(if running) → Start → WaitReady(bounded) →
  failure: Stop + Rollback + ErrUpdateFailed{Stage:"restart"}`. A failure in
  the WaitReady cleanup Stop is joined into the returned cause via
  `errors.Join`, so `errors.Is(err, readinessCause)` and `errors.Is(err,
  stopCause)` both succeed.

### Stage 10b: Functional Integration Tests

New `pkg/proxy/systemtest/` integration tests targeting a real mihomo binary
(MVP D4 scope — vmess / trojan / shadowsocks). Scale testing skipped per
user decision; R1 (listener count blow-up) already neutralised by the
shared-credential model (listener count = inbound count, decoupled from
user count).

- `mihomo_helpers_test.go`: `ensureMihomoBin` (MIHOMO_BIN > Updater download
  of Alpha), `startMihomoContainer` (real ForwardManager + UserManager +
  SQLite store), `addMihomoUserAndWaitForPort` / `removeMihomoUserAndWaitForPortRelease`
  (real AddUser/RemoveUser through the user-event pipeline).
- `mihomo_protocol_matrix_test.go`: `TestMihomoProtocolMatrix` — table-driven
  over vmess / trojan / shadowsocks. Uses xray as the protocol client
  (D8: zero new dependencies; pattern mirrors xray_fastadd_connectivity).
  Each subtest runs a positive handshake through the SOCKS5→proxy chain,
  then confirms RemoveUser actually tears down the forward rule (negative
  control).
- `mihomo_restore_test.go`: `TestMihomoRestore_RecoversInboundAndUser` —
  Stop + Start round-trip with PortMappings stability assertion and fresh
  handshake through the restored chain.
- `pkg/proxy/systemtest/README.md` cleaned of 5 residual `./pkg/proxyrefactor/...`
  paths + new "Mihomo (stage 10b)" section.
- `helpers_test.go::noopForwardManager`: added missing `DropUser` /
  `AllocatePort` / `ReleasePort` methods (pre-existing bug; interface
  incomplete since stage 5 forward-manager extension).

Run: `XRAY_BIN=... MIHOMO_BIN=... go test ./pkg/proxy/systemtest -tags=integration -run TestMihomo -v`

## 2026-04-23 — Mihomo Container Stage 8-9

### Stage 9: Updater + auto-download — **BREAKING**

- **`MihomoConfig.Version` → `MihomoConfig.ReleaseTag`**(字段重命名)。旧 yaml key `version` 不再识别。运维升级时 config 里 `mihomo.version: ...` 必须改为 `mihomo.release_tag: ...`。
- **默认值改变**:`release_tag` 默认从 `"Prerelease-Alpha"` 改为 `"latest"`。`"latest"` 走 GitHub `/releases/latest`,只返回最新 non-prerelease(stable v1.19.x);**不会** 返 Alpha pre-release。想继续跑 Alpha 的部署必须显式设 `release_tag: Prerelease-Alpha`。
- 新增 `MihomoConfig.AutoDownload bool`,默认 `true`。false 时 binary 缺失直接报错、`Update()` 返 `ErrNotSupported`。
- 新增 `pkg/proxy/containers/mihomo/updater.go`:`Update(ctx, req)` 热替换(fetch → pick asset → download → verify → gunzip → swap → restart),按 `RestartPolicy` 决定重启;SHA256 当 release 发 `checksums.txt`(目前仅 Alpha)就校验,否则 warn + 跳过;失败路径 rollback,rollback 本身也失败时通过 `errors.Join` 合并返回。
- `pkg/proxy/tools/VerifyChecksum` 从 `strings.Contains + ==` 宽松比对改为 TrimSpace + ToLower 后严格相等,避免短/畸形 expected 被假过(安全 primitives 不得松匹配)。
- 删除 `downloader.go::downloadMihomo` wrapper(updater 已取代)。

### Stage 8: HTTP API 对齐 mihomo

- `pkg/rpc/server/end_node_inbound.go::getContainerByType` 由硬编 switch 改为"别名规范化 + ContainerMgr.Get 多态",mihomo 及未来新 container 自动工作。
- `pkg/rpc/server/end_node_inbound.go::ListInbound` 硬编 3-container slice 改为 `containerMgr.Types()` 迭代。
- 相关 HTTP help / design doc 同步补 mihomo。

## 2026-02-22 — T-032 目录重组与引用迁移（container 体系）
- 目录重组：
  - `core/container`：抽象接口与基础类型
  - `containers/xray`：xray 具体实现
  - `tools`：通用下载/校验/替换工具
- 引用迁移：xray 侧改为本地 native 类型，移除 provider 路径依赖
- 回归：`go test ./pkg/proxyrefactor/... -count=1` 通过
- QA 结论：PASS_WITH_RISK（Update 失败路径完整性需后续继续强化）

## 2026-02-22 — T-031 Domain 解耦第一阶段
- 新增 domain 禁止项清单与自动 gate
- 新增 InboundSpecV2（Mode/Entry/TargetRef/PolicyRef/Meta）
- 新增 TargetRef 解析契约与错误判定
- mapper 契约补齐 To/From 方向与 warnings 语义
- QA 结论：PASS_WITH_RISK（逆向语义完善留待后续阶段）

## 2026-02-21 — T-030 注释增强与并发回归闭环
- 补充/完善注释（不改变业务意图）：
  - `container/interface.go`：`Update(...)` 对外契约与参数语义
  - `container/updater.go`：更新主流程、异常分支、回滚意图
  - `container/exec_runner.go`：`Start/Stop` 生命周期与并发约束
  - `forward/forward_manager.go`：锁模型、规则生命周期、失败回滚语义
  - `forward/relay.go`：转发数据路径、优雅关闭语义
- 回归中发现 `ExecRunner.Stop` 与后台 `Wait` 协同存在阻塞风险，修复为：
  - 引入 `done` 信号通道，避免并发重复 `Wait` 导致卡住
  - `Stop` 先取消上下文，再等待进程退出；超时后兜底 `Kill`
- 验证：`go test ./pkg/proxyrefactor/... -count=1` 全量通过

## 2026-02-21 — T-028 Start 自动拉取 xray 二进制
- `ExecRunnerConfig` 增加：
  - `AutoUpdateOnStart`（xray 默认 true，可关闭）
  - `AutoUpdateTag`（默认 latest）
- `Start()` 流程增强：
  - 检测 binary 存在且可执行
  - xray 且缺失时自动触发 `Update(latest, RestartNever)`
  - update 成功后继续 start
  - update 失败返回明确阶段错误（`binary auto-update failed: ...`）
- 仅 xray 生效；v2ray/hysteria 保持原行为
- `runUpdate(...)` 支持“首次安装”路径（binary 不存在时直接 install，不走 swap）
- 新增测试 `exec_runner_autoupdate_test.go` 覆盖：
  - binary 存在不触发 update
  - binary 缺失触发 update 并启动成功
  - update 失败 -> start 失败
  - auto-update disabled -> 缺失直接失败
  - 非 xray 不触发 auto-update

## 2026-02-21 — Phase S 简单系统测试（T-027）
- 新增 `pkg/proxyrefactor/systemtest/xray_socks5_system_test.go`（integration）
  - 流程：启动 xray container -> socks5 inbound -> `http://example.com` 访问验证
  - 运行条件：`XRAY_BIN` 可用 + `-tags=integration`
- 新增 `pkg/proxyrefactor/systemtest/degraded_socks5_chain_test.go`
  - 本地最小 SOCKS5 server + 本地 origin 服务
  - 在受限环境可执行，验证 proxy chain 基础链路
- 新增 `pkg/proxyrefactor/systemtest/README.md`
  - 给出真实/降级两套执行命令
  - 明确成功/失败判据

## 2026-02-21 — Phase U QA 残留风险修复（T-026）
- `updater.go` 可测试性改造：
  - 接口化依赖：ReleaseClient / AssetDownloader / BinarySwapper / ProcessController
  - 抽离 `runUpdate(...)` 纯编排函数，ExecRunner.Update 仅注入默认依赖
- `github_release_client.go` 新增 `BaseURL`，支持 `httptest.Server`
- `updater_test.go` 重构为表驱动 mock 测试，覆盖 FAIL 场景：
  - 下载失败
  - checksum fail
  - swap fail
  - restart fail -> rollback
  - rollback fail
  - restart policy 分支（never / if_was_running / always）
  - FromVersion/ToVersion 断言
  - running/non-running 调用序列断言（Stop 是否触发）
- `github_release_client_test.go` 增加 BaseURL 路径断言

## 2026-02-20 — Phase U Container Update 接口
- container/interface.go: Container 新增 Update(ctx, req)
- update_types.go: UpdateRequest/UpdateResult/RestartPolicy/Updater
- github_release_client.go: tag 标准化 + GitHub Release 拉取 + asset 选择
- downloader.go: 下载到本地文件
- checksum.go: sha256 计算/解析/校验
- swapper.go: 原子替换 + 回滚
- updater.go: ExecRunner.Update 主流程（拉取→下载→校验→替换→回滚→重启策略）
- 新增测试: update_types_test / github_release_client_test / checksum_test / swapper_test / updater_test

## 2026-02-20 — D-008 Container option 注入 ForwardManager
- 新增 global.go: GlobalForwardManager 进程级单例 + SetGlobalConfig + ResetGlobalForwardManager
- 重写 integration.go: NewContainer(id, ...ContainerOption) 取代旧 NewForwardAwareContainer
  - WithForwardManager(fm) option 显式注入
  - 缺省回退到全局单例
  - InboundForwarder 自动继承 container 的 FM，不再需要单独注入
- 新增 global_test.go: 3 用例（单例/重置/功能性）
- 重写 integration_test.go: 11 用例，新增覆盖：
  - 显式注入 option / 默认全局单例 / 双 container 共享全局 / inbound 继承 container 实例

## 2026-02-20 — Phase 6 端口转发层
- T-014: ForwardRule 模型 + ForwardManager 接口
- T-015: PortAllocator（范围端口池 + 分配/回收/冲突检测 + 并发安全）
- T-016: TCP Relay（双向转发 + 优雅关闭 + 连接数限制 + 流量计数钩子）
- T-017: TrafficCounter + TrafficRegistry（atomic 计数 + 按 rule 聚合 + snapshot/reset）
- T-018: TokenBucketLimiter（令牌桶 + LimitedReader/LimitedWriter + 突发支持）
- T-019: DefaultForwardManager（全局组装 + CRUD + 生命周期管理）
- T-020: InboundForwarder + ForwardAwareContainer（集成接口 + 端到端测试）

## 2026-02-20 — 项目收尾（Phase 1-3 xray）
- Ryan 决定取消 Phase 3(v2ray) / Phase 4 / Phase 5
- 已完成交付：Phase 1 + Phase 2 + Phase 3(xray)

## 2026-02-20 — 项目启动
- 创建项目文件 (PROJECT.md, DECISIONS.md, STATUS.md, TASKS.md)
- Phase 1: domain 领域模型 + 统一错误码 + 核心接口
- Phase 2: ExecRunner + ConfigWriter
- Phase 3(xray): InboundAdapter + ConfigRenderer
