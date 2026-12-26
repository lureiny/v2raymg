# PROJECT_GUIDE.md — v2raymg 共享项目指南

> 本文件是 Claude 与 Codex 共享的项目事实来源。长期有效的项目背景、架构约束、构建测试入口都放在这里；Claude/Codex 专属工作方式分别放在 `CLAUDE.md` 和 `AGENTS.md`。

## 项目概述

v2raymg 是一个 Go 语言编写的**多节点代理管理服务**,底层支持 xray/hysteria/snell/mihomo/singbox 等代理内核。集群是**去中心的对等结构**(2026-07 移除了 center node):

- **End Node** — 唯一的节点角色。运行代理容器(xray/hysteria/snell/mihomo/singbox),对外暴露 HTTP 管理 API,节点之间用 gRPC 互相注册、同步用户与节点目录
- **发现** — 靠 `end_node.cluster.static_nodes` 播种 + 节点间目录传播,并把动态发现的节点持久化到本地 DB 以抗重启

核心能力:用户/inbound CRUD、订阅生成与多格式转换、证书自动签发(ACME)、端口转发与流量统计、节点集群、配置热更新、自动升级二进制。

## 重要历史:重构已完成并合入主干

> **注意**:老文档(`PROJECT.md`/`STATUS.md`/`TASKS.md`/`DECISIONS.md`)里频繁出现的 `pkg/proxyrefactor/` **已经不存在了**。那轮重构在 `f3ebd40 refactor!: complete rewrite` 之后整体迁移为当前的主干 `pkg/proxy/`,旧 `proxy/manager` 模块已被替换。读到这些老文档时请以当前代码为准。

当前 `pkg/proxy/` 继承了原重构的分层设计:`core/contracts` 领域模型 + `core/container` 容器抽象 + `containers/{xray,hysteria,snell,mihomo,singbox}` 具体实现 + `forward/` 端口转发 + `usermanager/` 用户管理。

## 仓库结构

```
cmd/                       # CLI 命令(server / cli / 版本等)
  server.go                # 端节点入口(main → cmd.Execute,注册 xray/hysteria/snell/mihomo/singbox 容器工厂)
  cli/                     # 交互式管理 CLI(cobra + go-prompt)
main.go                    # 程序入口
pkg/
  proxy/                   # 代理核心(原 proxyrefactor,现为主干)
    core/
      chain/               # 链式代理后端 URI 解析/安全策略(Plan A)/脱敏与 mihomo/xray/singbox(render_singbox.go) 出站渲染(含 snell://)
      contracts/           # 领域模型(InboundSpec/InboundType/InboundMeta/ChainRef/UserSpec/ContainerModel/Protocol/NormalizeContainerType,含 "sing-box"→"singbox" 别名)
      container/           # Container 抽象(Manager/Registry/Factory + ChainCapable/ChainRelayEndpointProvider/RelayLifecycleHook/InboundGroupUpdater/InboundMetaProvider + GetInboundDetail/ListInboundDetails)
      inbound/             # Inbound 抽象(Inbound/TransportSecurityProvider/Detail/BuildDetail/SanitizeDetailJSONForMCP)
      subscription/        # 订阅核心(codec + converter:clash/surge/qv2ray)
    chainrelay/            # 集群内直连入站作为链式下游(Option A): 隔离 relay 生命周期管理/端口预占与重启恢复
    containers/
      xray/                # xray 实现(模式 B: exec + grpc + adapter + profilegen + updater)
      hysteria/            # hysteria 实现(模式 A)
      snell/               # snell 实现(模式 A)
      mihomo/              # mihomo 实现(模式 B + 共享凭据 listener + 1:1 链式出站)
      singbox/             # singbox 实现(模式 B 多入站 + pre-flight sing-box check + 原子配置写入与重启/回滚 + 1:1 链式出站)
    forward/               # TCP/UDP 转发层(relay + port_allocator + traffic + ratelimit + clientlimit)
    usermanager/           # 用户管理(CRUD + 带宽统计 + 端口轮转 + sync 一致性)
    systemtest/            # 系统测试(xray/mihomo/singbox 协议矩阵 / e2e / 降级链)
    appconfig/             # 应用配置加载与全局实例
    errors/                # 统一错误码 + ProxyError
    tools/                 # 通用工具(process/binary_swapper/checksum/downloader/github_release_client)
  rpc/                     # 集群 gRPC
    proto/                 # rpc_server.proto + 生成的 pb
    server/                # end node server + 各业务 RPC handler（含 end_node_containers.go、end_node_chain_relay.go）
    client/                # end_node rpc client
  http/                    # HTTP API(gin)与各路 handler(user/inbound/cert/sub/bound/node/rotate...)
  cluster/                 # 节点管理、发现、cluster_manager
  store/                   # SQLite 持久化(user/inbound/node_groups/cluster_nodes/container_states/chain_relays + migrations)
  xrayapi/                 # xray 特定 API 封装(grpc/hotreload/hotupdate/internalproto/reality/types)
  certmgmt/                # 证书管理(domain + lego 封装 + service)
  collecter/               # 节点信息/ping 采集
  common/                  # 常量与 rpc 辅助
  log/                     # slog 封装
  buildinfo/               # 构建信息注入点
config/                    # 示例配置(config.example.yaml)
docs/                      # 设计文档与 code review 产物(见下)
wiki/knowledge/            # LLM-first 知识库
scripts/                   # proto 生成、ping 测试等脚本
data/, bin/, tmp/          # 运行时数据 / 构建输出 / 临时
Makefile                   # build / build-full (full_dns tag) / proto
```

## 核心设计决策(仍然有效)

1. **exec 管理外部进程** — 不嵌入 xray-core/sing-box Go 库,统一通过 `pkg/proxy/tools/process` 启停外部二进制
2. **InboundSpec 封装层** — 上层只用 `core/contracts` 领域模型,不允许跨层使用 xray 原生配置类型;provider-specific 字段走 `Extensions map[string]any`
3. **Container 抽象低耦合** — `core/container` 不耦合任何业务;加一个代理内核只需新增 `containers/<name>/` 子目录实现
4. **转发层统一收口** — forward 规则创建/释放必须走 `usermanager`(`GetBindPort`/`ReleaseBindPort`),inbound/container 内部**禁止**直接调用 `forwardManager.AddRule` 创建业务规则
5. **流量统计只信 forward 层** — 不依赖 `container.QueryStats`,统计全部源自 relay 中间计数
6. **端口分配只有一个权威(2.9)** — 进程里**只有一个** `PortAllocator`,用户侧 forward 端口与各容器的 inbound 后端端口共用同一张分配表。任何组件、任何路径要绑端口,都必须先过它
   - **注入,不用单例**。`forward.NewDefaultForwardManager` 在 `cmd/server.go` 只 new 一次,经 `container.BuildOptions.PortClaimer` 注入给容器,再经 `NewUserManagerWithStore` 注入给 usermanager。**原先的 `forward.GlobalForwardManager()` 懒加载单例已删除** —— 它生产零调用者,只被自己的测试吊着命,而留着的风险是有人为了"拿全局 allocator"去调它,从而得到**第二个** allocator:两张 `allocated` 表各说各话,比没有权威更糟,因为它看起来有权威
   - **`BuildOptions.PortClaimer` 是窄接口**(`AllocatePort` / `AllocateSpecificPort` / `ReleasePort`),不是整个 `ForwardManager`。这样容器包不必为三个方法 import `pkg/proxy/forward`,守住第 3 条的低耦合
   - **抽签范围 ≠ 记账范围**。`forward.min_port/max_port` 只约束 `Allocate()` 的随机抽签;`AllocateSpecific()` 接受 `[1024,65535]` 内任何未占用端口。混为一谈会让范围外的存量端口失去保护,也会让收窄抽签范围变成破坏性变更(存量 `PortMappings` 恢复失败 → 回落自动分配 → 用户端口静默漂移)
   - **显式端口绝不静默替换**。运维或持久化记录指定的端口,冲突就报错;只有"没人选"(port=0)才抽签。与 forward 侧"pinned ListenPort 不重试"同一条原则。**不要**在任何地方给端口加兜底常量 —— `NewDefaultInbound` 原先的 `port==0 → 10000` 正是线上 `bind: address already in use` 的根因
   - **启动预扫必须早于所有容器**(`cmd/server.go` 第 2b 步)。容器 Start 会经 `reconcileUsersForInbound → GetBindPort` 分配用户 forward 端口,而后启动容器的 inbound 端口是持久化的 pinned 值,撞上无解。放在容器内部只能保证单容器内有序,真实事故是跨容器的
   - **管理端口进 `Reserved`**(rpc_port / http_port / xray grpc_port / hysteria traffic_stats_port / mihomo external_controller),由 `reservedManagementPorts` 自动加入。其中 **xray 的 62789 不能漏**:`killProcessOnPort` 会 SIGKILL 任何持有该端口的进程,只挡 `pid<=1`,不查名字也不排除自己 —— forward relay 一旦拿到它,启动 xray 就等于自杀
   - **`config.example.yaml` 的 key 必须带下划线**。2.8.x 之前写的是 `minport`/`maxport`/`userandom`,与 struct tag 不匹配被 yaml 静默丢弃,运维改端口范围从来没生效过
   - **转发监听默认双栈** — 转发规则未指定时默认同时监听 IPv4(`0.0.0.0`)+ IPv6(`[::]`,`tcp6/udp6` 即 `IPV6_V6ONLY`)。全局默认由 `forward.listen_stack`(`dual`/`ipv4`/`ipv6`,默认 `dual`)控制;单规则可用 `ForwardRule.ListenAddr`(具体 IP 字面量,IPv6 自动加方括号)或 `ForwardRule.ListenStack` 覆盖。双栈下**两半都是 best-effort**:纯 IPv4 主机跳过 `[::]`、纯 IPv6 主机跳过 `0.0.0.0`,只要有一个协议族能绑就照常启动,两个都绑不上才失败(见 `pkg/proxy/forward/listen.go` + `relay_multi.go`)
   - **管理面可以与集群面分开监听** — gRPC 绑 `end_node.listen`(对端必须连得上,通常 `0.0.0.0`);HTTP 管理 API 绑 `end_node.http_listen`,**留空则继承 `listen`**(`EndNodeConfig.ResolveHTTPListen`;两者都空才回退 `127.0.0.1`,因为绑空 host 等于绑所有网卡)
     - 用途:集群里通常只让**一个**节点对外提供管理 API。配法是**对外那台留空或写 `0.0.0.0`,其余每台显式写 `127.0.0.1`** —— 隐藏必须显式,留空不隐藏
     - 因为默认是继承,**"忘记配"的方向是暴露而不是隐藏**。所以启动时区分两种可达:因继承 `listen` 而对外可达 → **WARN**(没人显式选择过这个暴露);显式配置的对外可达 → INFO。仅本机 → INFO
     - **历史(2.9.1)**:`config.go` 与 `config.example.yaml` 一直写着"留空回退到 listen",而代码自 `f3ebd40` 起实际是 `127.0.0.1`,分歧跨越六个版本没人发现 —— 因为解析逻辑是 `cmd/server.go` 里的内联默认值且零测试。2.9.1 按文档语义统一为继承 `listen`,**这是行为变更**:升级前 `listen: 0.0.0.0` 且未配 `http_listen` 的节点,管理 API 从仅本机变为对外可达,必须在升级前给这些节点补 `http_listen: 127.0.0.1`。解析已收敛为带表驱动测试的函数,不要再改回内联
   - **广播地址 ≠ 监听地址** — 对端要拨的地址由 `EndNodeConfig.ResolveAdvertise()` 决定:配了 `end_node.reverse_proxy.grpc_addr` 就广播反代的 `(scheme, host, port)`,否则等价于 `grpc://{proxy_host}:{rpc_port}`(与 2.9 逐字节一致)。**本节点的 gRPC server 永远是明文 h2c**,`grpcs://` 描述的是反代终止的 TLS,不是本进程说 TLS
     - **传输方式必须被声明,不能被探测**。客户端"先试 TLS、失败回退明文"是典型降级面:攻击者一个 RST 就能把你打回明文。所以 scheme 写在配置里、`Node.tls` 走线上,`grpc.Dial` 只按标志选 credentials,没有任何回退
     - **`Node.tls` 不折入 `ComputeNodesSum`**(与 `node_id` 同理)。但 host/port 折入 —— 换成反代地址是**真实的成员变更**,应该触发一次重新同步
     - **`static_nodes` 支持 URL 标量**(`"grpcs://host:443"`)与原 mapping 形式共存。种子必须能表达协议,否则无法 bootstrap 到反代后面的节点
     - **新增 proto 字段必须过 `cluster.CopyIdentity`**。目录有六个逐字段重建点(`nodeFromClaim` / `AdoptIdentity` / `RefreshName` / `MarkDirty` 降级 / `LoadStaticNode` / `loadPersistedNodes`),漏一处就是该路径静默丢字段;gossip 路径存的是收到的指针所以免费随行,这种不对称最容易漏。`TestCopyIdentity_CoversEveryProtoField` 用反射兜底,加字段不处理会直接失败
     - **端口守卫是"是不是端口",不是"是不是 >1000"**。`IsComplete` / `StaticNode.IsValide` 原先要求 `Port > 1000`,会把 443(grpcs 默认端口)判为不完整而丢弃。本地 bind 的 `isAddrValid` 保持自己的下限,那是另一个问题
   - **`http_token` 留空时自动生成并落库**(`local_secrets` 表,migration 17),照 `node_id` 的模式而不是 `jwt_secret`:jwt 每次重启换只是让人重新登录,而 token 每次变会废掉运维的 CLI 配置。**只在生成那一次打印明文**,后续启动只说"已从存储读取"
     - 它是**纯本机**凭据,从不跨节点比较(跨节点用的是 `cluster.token`),所以每台自己生成一个是对的
7. **持久化走 SQLite** — user/inbound/node_groups 全部落 SQLite,DB 操作通过 `pkg/store/manager` 的 `Provider` + `Tx` 抽象
8. **集群通信走 gRPC,无 center node** — 节点间协议定义在 `pkg/rpc/proto/rpc_server.proto`;默认加密已切到 GCM(老 CBC 回退已移除)
   - **center node 已于 2026-07 彻底移除**。它唯一的作用是发现,而 `static_nodes` 覆盖了同样的能力且更好:静态节点带 `isLocal`、**永不被 60s 超时回收**,注册又是双向的(种子立刻通过 `RegisterNode` 认识加入者,不必等自己下一跳)。同时 center 是集群面**唯一一条默认明文的链路**,还携带集群主密钥。旧配置里的 `node_type: center` / `center_node` / `center_node_host` / `center_token` 一律忽略并在启动时逐条 WARN
   - **cluster name 也一并移除** —— token 才是唯一的成员边界。`recvHeartBeatTime` 只在 `AuthAndTouch`(校验 token)和 `RegisterNode` 推进,`reportHeartBeatTime` 要求我方注册被接受,所以 `IsCompleteRegister()` 为真 ⟹ 双向 token 认证已过 ⟹ 同集群。名字是冗余的第二因子,只会因笔误误拒合法节点。`Node.cluster_name` 在 proto 里保留为 `reserved 3`
   - **`static_nodes` 是唯一的入网途径**,为空且开了 RPC 时启动会 WARN。单机部署合法,所以只警告不报错
   - **节点目录按 `node_id` 索引,不按名字(2.8)** —— `node_id` 是首次启动随机生成、持久化在本地
     DB 的 UUID(`local_node_identity` 单行表),节点自维护,**没有任何配置项**(复制配置开第二个节点
     必须产生新身份;克隆 data 目录才会克隆身份,那是明确不支持的操作)。name / host / port 全部降为
     **可变属性** —— 改配置重启只是同一条目的原地更新,不再是"陌生人跟自己的旧条目抢位置"
     - **改地址必须整体替换条目,绝不能就地改 `Host`**。两个理由:身份字段发布后是只读契约
       (`ComputeNodesSum` 和 gRPC 序列化都无锁读同一个 `*proto.Node`),而且 `grpc.Dial` 在拨号时
       就把地址钉死,就地改完流量照旧打旧地址。替换时必须显式 `Close()` 旧连接
     - **注册一律接受,不因身份/地址不符而拒绝**。拒绝在结构上无解:该撤回旧声明的那个实例已经不存在了。
       "感知顶替"改由告警承担(`node address changed` / `node identity replaced` / `absorbed stale entries`
       / `two live nodes claim the same address`)。只保留两条拒绝:对端声称**我们的** `node_id`(拷贝了
       data 目录)、对端声称**我们的** name
     - **`node_id` 唯一的盲区是"删库但不改配置"** —— 同名同址换了身份。堵法是每个响应都带上
       **应答方身份**(`RegisterNodeRsp` / `HeartBeatRsp` 的 `responder_node_id`),调用方发现地址被别的
       身份接管就立刻**置脏(tombstone)**旧 id
     - **置脏期内拒绝一切 gossip 更新,但不拒绝该节点自己的直接注册**,且**不立即回收**
       (`DirtyNodeTTL = 3×NodeTimeOut = 180s`)。立即回收没用:各节点发现时间不同,没察觉的对端会
       立刻把脏数据 gossip 回来,add-only 合并还会给它盖上全新 `CreateTime` 无限续命
     - **`ComputeNodesSum` 不折入 `node_id`** —— 折了会让 2.7 与 2.8 对同一成员集算出不同摘要,
       混部集群永久不收敛。同理**心跳线上的 `nodesMap` 仍以 name 为 key**:2.7 的合并逻辑拿 wire key
       去自己的 name 索引里查,换成 id 会每轮 miss 并把每个条目覆写成无 token 的副本
     - 未知身份的条目(static 种子 / 迁移过来的旧行 / 2.7 对端)用 `addr:host:port` 占位键暂存,
       首次交互后升级为真 id。**空 `node_id` 是常态,不是错误**
     - 名字不再保证唯一。`?target=` 同时接受 name 与 `node_id`,`/api/node` 用 `duplicate_name` 标记歧义
     - **`static_nodes[].name` 是可选的、纯装饰性的** —— 种子就是一个"要去拨的地址",
       只有 host+port 是承重的。种子先按 `addr:host:port` 占位存,对端在第一次应答里
       报出真实名字后由它覆盖。写错或不写都无所谓
     - **自我识别靠"问出来",不靠猜名字**。`StaticNode.IsValide` 里那条按名字过滤本机的
       判断已删除:它只能抓到"名字恰好跟自己一模一样"那一种拼法,换个别名或不写名字就漏。
       现在由 `assertResponder` 比对**应答方 node_id 与本机 id**,命中即丢弃该种子并 WARN。
       这条不是锦上添花 —— 漏过去的自引用种子会被 `AdoptIdentity` 装上本机自己的身份,
       而心跳轮只跳过 `isSelf` 条目,于是节点会**永远给自己发心跳**
     - **名字漂移在每次应答里收敛**。改名只会通过"该节点自己重新注册"传播到它 DB 里记得的
       对端;仅靠 gossip 学到它、从未与它握过手的节点会一直留着旧标签,导致 `?target=<name>`
       在一部分节点生效、另一部分不生效。`assertResponder` 现在在 id 相同但名字不同时原地
       刷新(同址同身份 = 同一进程,会话原样保留,目录键是 id 也不变),且**只在真的不同时**
       才替换条目 —— 每轮心跳都替换会白白搅动目录和摘要
   - **动态发现的节点会持久化到 DB**(`cluster_nodes` 表)。语义:内存 = 配置 static node + DB 动态节点;static **不入库**;只有 `IsCompleteRegister()` 才写;内存回收即删库,两者严格一致,无独立 TTL。写入靠 `filter()` ticker 里的周期对账(只写差异,稳态零写),不用事件钩子
     - **加载时只设 `CreateTime`,绝不碰心跳时间戳** —— `IsCompleteRegister()` 不校验任何 token,改心跳时间戳会让刚加载的节点被误判为已认证并混进广告集合被广播出去
     - 删除判据是"内存中完全不存在",**不是**"失去 IsCompleteRegister" —— 后者会误删还在被重试的活节点
     - 恢复性:宕机节点自己不跑 GC,它的 DB 是冻结的,所以带着旧列表回来主动注册即可被对端重新接纳。只要不是全体永久失联最终必然收敛,且真死的节点会被彻底清掉
   - **end↔end 心跳的节点目录走摘要增量同步** — 心跳不再每轮回带全量 `nodesMap`。两端各带 `nodes_sum`,稳态只比摘要;不一致时客户端同一轮立刻再发一次心跳带上全量,服务端合并后回带自己的全量,一次往返双向收敛
     - **广告集合 S(X) 只有一个定义点** `cluster.Cluster.GetAdvertisedNodes()`(过滤 `IsCompleteRegister()`,**包含节点自身**),摘要/响应回带/推送 payload 三处必须都从它取
     - **摘要必须排序后折叠**(`cluster.ComputeNodesSum`,只折 name/host/port,不折任何运行期状态)。不排序会让已收敛的两端算出不同摘要,变成永久假性不一致
     - 请求里的 `nodes_sum` 只用于识别旧节点,不参与分歧判定;杀手开关 `end_node.cluster.node_sum_sync`(默认 true)
9. **单元测试必须补全** — 每个可测模块对应 `*_test.go`;系统测试在 `pkg/proxy/systemtest/`(部分需 `-tags=integration` + 真实 xray 二进制)
10. **新增 HTTP 接口 / 集群行为必须补集群集成测试(强制,CI 卡)** — 落点是
    `pkg/proxy/systemtest/cluster_e2e_api_test.go`(3 个真实 end node 进程,真 gRPC,全程走 HTTP API)。
    - 加了路由却没补用例 → `pkg/http/route_coverage_test.go`(**无 build tag,默认 CI 就跑**)直接失败,
      报错里会写清楚要改哪两个文件
    - 只把路由加进 `pkg/http/testdata/e2e_covered_routes.txt` 却没真调用 → 集群套件的 `route_coverage` 子测试失败
    - 两侧对咬,所以既不能漏测、也不能靠改清单蒙混过关
    - **为什么必须是集成测试**:进程内直调 RPC handler 会绕过加密 codec、`checkReplay`、`dest_method` 绑定,
      集群面的真实故障(如补齐轮被判成重放)在单测里永远看不见
    - 断言分层:纯集群/用户面用 `requireOK`(必须 200);成功依赖 CI 给不了的环境(ACME、release tag、
      运行中的代理内核)用 `requireRouted`(只拒绝「gin 没路由到」和「handler 崩了」)
    - 跨节点接口断言**另外两个节点确实生效**,不能只断言 200 —— 扇出只打到本节点也会返回 200
11. **每次发版必须写 `CHANGELOG.md`** — 格式 `## <日期> — <版本> <主题>`,最新在最上面。
    v2.6.0–v2.8.1 曾漏记(2026-07-28 从 tag message 回填)。分工:**CHANGELOG 只写"改了什么、
    升级要注意什么"**,完整的设计取舍和 why 留在 annotated tag message 里
    (`git tag -a` 写长文,`git tag -l --format='%(contents)' <tag>` 可读回)。
    两边都不写只写 commit message 的话,运维升级前无处可查。
12. **服务端链式代理(Chained Proxy)与统一分组访问控制(Migration 18)** — 详见 `docs/chain-proxy-design.md`:
    - **协议解析、安全准入与脱敏收口在 `pkg/proxy/core/chain`**:补齐 `pkg/proxy/core/subscription/codec/{socks5,http}.go` 及家宽 URI 兼容(含 VMess `httpupgrade`/`alpn`、Hy2 `pinSHA256` 剥离可选 `sha256:` 前缀)后,由 `chain` 包统一负责 `ParseAndValidate`/`ValidateSpec`、`RenderMihomoProxy`/`RenderXrayOutbound`/`RenderSingboxOutbounds` 与 `RedactURI`/`SummarizeURI`(同时剥离 `*url.Error` 与缺失 `@` 的畸形含密 URI 凭据)。域名按原样保留(Xray 26+ 出站设 `targetStrategy: "AsIs"`,替代已忽略的顶层 `domainStrategy`),不在添加时解析固化 DNS,以支持动态 DDNS 后端;`RenderXrayOutbound` 全部 6 个协议(`vless`/`vmess`/`trojan`/`shadowsocks`/`socks`/`http`)统一输出 Xray 26+ 扁平 `settings`(移除旧版 `vnext`/`servers`,兼容 Xray 26.2.6+ 且适配 Xray 26.12.22+);因 Xray 26.2.6 已移除 `allowInsecure`、`network: "http"`(`h2`) 与 `security: "xtls"`,Xray 链式渲染与校验直接拒绝这三类配置并引导改用 `mihomo`(或 `xhttp`)。
    - **后端地址准入策略(方案 A + `allow_loopback_chain_target`)**:`chain.AddressPolicy` 无条件拦截 `0.0.0.0/8`、未指定地址、非标准/尾部点号数值 IPv4 字面量(`127.1`/`2130706433`/`0177.0.0.1`/`0x7f000001`/`127.0.0.1.`)、多播/广播、链路本地/云元数据段(`169.254.0.0/16`、`fe80::/10`),以及命中本机地址/`LocalHosts` 上 `reservedManagementPorts`、`DefaultForwardManager.IsPortAllocated`(含已声明容器端口、Forward 端口与自定义管理预留端口)或活跃容器入站端口的 URI;默认放行公网、Tailscale(`100.64.0.0/10`)、RFC1918 与 IPv6 ULA(`fc00::/7`);默认拒绝 loopback(`127.0.0.0/8`、`::1`、`localhost`),除非显式配置 `end_node.allow_loopback_chain_target: true`(开启后仍拦截本机管理端口与已分配端口)。
    - **可选容器能力接口(`pkg/proxy/core/container/interface.go`)**:通过窄接口 `ChainCapable`(`SupportsChainOutbound`/`ValidateChainURI`)、`InboundGroupUpdater`(`SetInboundGroups`)、`InboundMetaProvider`(`GetInboundMeta`) 扩展能力而不破坏 `Container` 契约。模式 B(`xray`/`mihomo`/`singbox`,在 `cmd/server.go` 注册全部工厂)支持链式出站;模式 A(`hysteria`/`snell`)`SupportsChainOutbound() == false`。
    - **新建 1:1 不可变绑定 + 全局 tag 防覆盖**:仅允许通过 `POST /api/inbound/fast` 在**全新 inbound** 上设置 `inbound_type="chain"` 与 `chain_uri`(空 `inbound_type` + 非空 `chain_uri` 归一为 `"chain"`),禁止原地修改已有 inbound 的类型或后端 URI。`tag` 必须匹配 `^[a-zA-Z0-9._-]{1,64}$`、禁止 `__` 前缀,并在 `ContainerMgr` 全部已注册容器及 `InboundStore` 间全局查重(仅对同一容器下处于禁用态 `"enabled": false` 的模式 A 记录允许以 `direct` 重新启用),防止 SQLite `INSERT OR REPLACE` 跨容器静默覆盖。
    - **Loopback 收口与 Fail-Closed 零直连泄漏**:`FastAddInbound` 默认监听地址收紧为 `127.0.0.1`,且 `inbound_type="chain"` 强制锁定 `listen` 与 `listen_addr` 均为 `127.0.0.1`(重放 `Restore` 亦夹紧)。`mihomo` 切为 `Mode: "rule"` + `IPv6: true` + `proxies[]` + `listener.proxy` + 顶部 `"IN-NAME,<tag>,<proxy>"` 双重锁死,`Restore` 保留同 tag 同端口 `addedUsers` 快照以确保撤销用户被回收;`xray` 启用 `RoutingService`,通过 `inboundOpMu` 串行化入站生命周期并发操作,经 `stdin:` 管道按 `ado` → `adrules -append` → `AddInbound` 顺序注入(失败逆序回滚,`Restore`/`Restart`/升级重启等待 gRPC 就绪后重放并剔除失效残留,启用嗅探时强制 `routeOnly: true`);`singbox` 通过 `BuildConfig` 为 `chain` 入站生成 `__chain_out__:<tag>` 出站与 `{"inbound": [...], "action": "route", "outbound": "__chain_out__:<tag>"}` 路由规则(含 `shadow-tls` 伴生 `shadowtls` + `tag__ss` 双入站),经 pre-flight `sing-box check` 校验与 `0600` 原子写入后重启进程(失败自动恢复旧配置并重启旧进程,`Restore` 配置未变更时跳过重启)。后端断连、持久化 `groups`(DB `access_tags` 列)损坏或 `hysteria-default` 禁用(`AuthHysteria2` 403)时均严格 Fail-Closed。
    - **持久化扩展(SQLite Migration 18)**:`inbounds` 表包含 `inbound_type`(`'direct'`)、`access_tags`(`'[]'`,映射为代码层 `Groups`)、`chain_outbound_uri`、`remark` 及 `chain_relays` 关联(历史遗留列 `users.inbound_tags` 保留但应用层已废弃不再读写)。只读查询(`GET /api/inbounds`/MCP `list_inbounds`)仅返回脱敏后的 `chain_protocol` 与 `chain_target`,绝不回显原始 `chain_uri`。
    - **统一 `user.group` 访问控制与 Fail-Closed 不变量**:
      - 用户仅凭单一 `UserSpec.Group`（API 字段 `"group"`）统一参与入站与节点默认分组判定，不再存在独立 `inbound_tags`。
      - **覆盖与继承语义（`InboundMeta.Groups` vs `local_node_groups`）**：当 inbound `groups` **非空**时，覆盖 `node.groups`（只要用户有效且 `user.Group ∈ inbound.Groups` 即可访问，即使 `user.Group` 不在 `node.groups` 中）；当 inbound `groups` **为空（`[]`）**时，继承 `node.groups` 默认可见性。
      - **集群模式严格校验与空 `node.groups` Fail-Closed**：集群模式下，`user.Group` 为空/纯空白直接拒绝（Fail-Closed）并输出 `log.Warn` 日志；当入站继承 `node.groups`（`inbound.Groups` 为空）时，若 `local_node_groups` 为空同样 **Fail-Closed**（不放行任何用户），非空时要求 `user.Group ∈ local_node_groups`。单机模式下 `inbound.Groups` 为空则对活跃用户放行，非空时要求 `user.Group` 非空且存在于 `inbound.Groups`（否则拒绝访问并记录 `log.Debug`）。
      - `UserManager.CanUserAccessInbound` / `CanUserAccessInboundByUsername` 恒定按「未删除/未过期 → `inbound.Groups` 非空覆盖或为空继承 `node.groups`」顺序判定，同时约束数据面（5 容器全量遍历 `ListAllUsers()` + 逐 inbound `CanUserAccessInbound` 分配/回收 Forward 端口，以及 `AuthHysteria2` 本地鉴权）与用户侧视图（`/sub`、`GetProfile`/`/api/profile`、普通用户 `GET /api/user`），管理员控制面始终返回全量 inbound。
      - **`UserEventAdd` 与配置不变量**:5 个容器(`xray`/`mihomo`/`singbox`/`hysteria`/`snell`)在 `UserEventAdd` 与 `UserEventUpdate` 分支均执行 `CanUserAccessInbound`,避免跨组或无权限用户先泄漏 Forward 端口再等对账回收;`AddUser` 在配置了非空 `defaultGroup` 时留空自动回填该默认值，集群模式解析结果仍为空则拒绝（单机模式可保持为空）；`SetUserGroup` 拒绝空/空白 group；`BackfillClusterFields` 对空/空白 `Group` 的活跃用户按单调递增版本号回填 `defaultGroup`；集群摘要 `pkg/proxy/usermanager/sync/hash.go` 仅对稳定主字段计算摘要。
      - **启动顺序与本地接线不变量(`cmd/server.go`)**:`initClusterSync` 必须在调用 `userMgr.EnableClusterSync` **之前**将 `DefaultGroup` 播种进空 `local_node_groups` 并随后 `BackfillClusterFields()`,否则 `cachedNodeGroups` 为空导致首启节点默认可见性 Fail-Closed;同时 `httpServer` 显式调用 `httpServer.SetContainerMgr(containerMgr)`,确保本地 `AuthHysteria2` 门控能读取 `hysteria-default` 的 `groups` 覆盖配置（即使 `ContainerMgr` 未装配，`UserManager` 仍通过 `CanUserAccessInboundByUsername(name, nil)` 强制执行 `node.groups` 默认可见性）。
      - **UDP 轮转与端口回收不变量(`pkg/proxy/usermanager/usermanager.go`)**:`RotateUserPortForInbound` 重建 `tmpRule` 与 `finalRule` 时必须保留 `Network`、`ListenStack`、`UDPSessionIdleSec`(防止 `hy2`/`tuic` 端口轮转后退化为纯 TCP 断流);`ReleaseInboundPorts` 同步清理对应 `BindPorts` 与 `PortMappings`,防止后端端口复用命中旧映射。
    - **运行期免重启改组与订阅防重名**:`PUT /api/inbounds/groups`(MCP `set_inbound_groups` / gRPC `SetInboundGroups`)支持跨节点、跨全 5 容器(`xray`/`mihomo`/`singbox`/`hysteria`/`snell`)在锁内原子更新内存与 SQLite(写库失败回滚内存),不重启代理进程且不断开仍合法用户的连接,并立即触发双向 `reconcileUsersForInbound`。链式入站订阅显示名直接使用 `remark` 或 `chain_uri` 后端代理名(不拼前置节点名,均为空回退 `tag`),直连入站为 `<NodeName>` 或 `<NodeName>-<remark>`;所有客户端格式(`Clash`/`Surge`/`Qv2ray`/`Common` Base64)统一输出 `🌿 <PROTO>_<Name>`(协议全大写,外部订阅 `ext_sub` 保留原名),发生重名时对全部重复项按 `_01`/`_02`/`_03` 去重。
13. **全容器统一 Inbound 详情查询与 MCP 凭据脱敏(`GET /api/inbound` / `get_inbound`)**:
    - **多态聚合查询**:`EndNodeServer.GetInbound` 不再硬编码 `xray`,统一通过 `ContainerMgr.GetInboundDetail(tag, "", chain.SummarizeURI)`(指定 `tag` 时按升序 `Types()` 跨容器查找并传播 `ToNative()` 错误)与 `ContainerMgr.ListInboundDetails("", chain.SummarizeURI)`(空 `tag` 时按 `(container, tag)` 确定性排序输出非 nil `[]*inbound.Detail`)返回统一 `inbound.Detail` JSON。
    - **无白名单容器归一化与过滤**:`contracts.NormalizeContainerType` 仅做空白裁剪、小写及 `"hysteria2"` → `"hysteria"`、`"sing-box"` → `"singbox"` 别名映射,保留任意未来容器名(零硬编码白名单)。HTTP/MCP `GET /api/inbound` 将 `container=""` 或 `"all"` 视为无过滤(查询全部容器);非空过滤时,指定 `src_tag` 若命中其他容器则将该节点记入 `failedList`(全部失败返回 500 / MCP `IsError: true`),未指定 `src_tag` 则按 `container` 过滤数组(无匹配返回 `"[]"`),单对象与数组元素均将缺少 `"container"` 字段的旧版条目视为 `"xray"`;多节点部分失败时先记录 `OpType=getInbound` 错误日志再返回成功节点 `map[string]string`。
    - **HTTP 原样 vs MCP 脱敏**:`inbound.BuildDetail` 对扩展字段深拷贝并无条件剥离 `chain_uri`/`chain_outbound_uri`(hysteria `ToNative()` 亦不输出 `traffic_stats_secret`),HTTP Admin `GET /api/inbound` 原样返回 `Detail` 便于排障;MCP `get_inbound` 通过 `MCPSanitize` 调用 `inbound.SanitizeDetailJSONForMCP` 深拷贝并递归脱敏 `password`/`passwd`/`psk`/`privateKey`/`private_key`/`reality_private_key`/`mldsa65Seed`/`reality_mldsa65_seed`/`secretKey`/`echServerKeys`/`obfs_password`/`obfs-password`/`traffic_stats_secret`/`auth_token`/`chain_uri`/`chain_outbound_uri`/`uuid`/`clients[].id`/`users` 及上下文敏感凭据(`certificates[].key`/`quicSettings.key`/`kcpSettings.seed`/`extensions.seed`/`settings.accounts[].pass`)的非空值为 `"[REDACTED]"`。
14. **动态容器启停、SQLite 权威状态与边界/并发安全(Migration 19)**:
    - **SQLite 持久化与升级引导**:新增 `container_states` 表(Migration 19)与 `store.ContainerStateStore`(`SQLiteContainerStateStore`)。`ContainerMgr.LoadFromConfig` 在 SQLite 无记录时以配置文件 `containers.containers` 的 `enabled` 与规范化 `config_json` 完成引导播种;允许集群节点以 0 个启用容器启动(`appconfig.Validate` 放行)。运行期通过 `PUT /api/containers/:type`(RPC `pkg/rpc/server/end_node_containers.go`:`SetContainerEnabled` / MCP `set_container_enabled`)与 `GET /api/containers?include_disabled=true`(RPC `GetContainers`)动态启停容器并持久化到 `container_states`。
    - **SQLite 优先与配置文件废弃**:SQLite 已有对应容器行且与配置文件存在差异时,以 SQLite 为准并打印仅含顶层 `diff_keys`(不含配置明文值)的 `WARN`(`"container state in SQLite differs from config; SQLite takes precedence"`);`ContainerEntry.Enabled`/`ContainerMgrConfig` 与 `config.example.yaml` `containers:` 已标记废弃,启动时 `appconfig.WarnRuntimeConfig` 会打印废弃告警。
    - **无损挂起、并发串行与配置安全校验**:
      - `ContainerMgr.DisableContainer` 按 Fail-Closed 顺序先写库禁用,再停止实例、调用 `UserManager.SuspendContainerForwards` 摘除对应容器活跃 forward 规则并释放内存 `BindPorts`(保留 `PortMappings` 与持久化 inbound),并调用可选 `Closable.Close()` 回收订阅与 goroutine;`AuthHysteria2` 在 `hysteria` 未加载或 `hysteria-default` 禁用(`DELETE /api/inbounds` 置 `inboundEnabled=false`)时严格 Fail-Closed 返回 `403`(跨容器禁用/重启循环保持不变)。
      - `ContainerMgr.EnableContainer` 与 `ContainerMgr.WithContainer` 共用 per-container `opMu`;RPC `FastAddInbound`/`DeleteInboundByName`/`SetInboundGroups`(`pkg/rpc/server/end_node_inbound.go`)在 `inboundOpMu` 下通过 `WithContainer` 串行化容器查找与变更,消除并发 `DisableContainer` 竞态,并通过 `contracts.NormalizeContainerType` 统一别名映射(`getContainerByType` 保留 `""` → `xray`,`DeleteInboundByName` 仍拒绝空容器)。
      - `ValidateRuntimeConfigOverride` 在 `ContainerMgr.EnableContainer` 与 RPC `SetContainerEnabled`(Code `601`)双重拦截受限路径/可执行文件覆盖键(`binary_path`、`config_file`、`config_file_path`、`data_dir`、`cert_file`、`key_file`,递归不区分大小写);`SetContainerEnabled` 在 `enabled=false` 时将 `"{}"` 视为空配置放行、拒绝非法 JSON 与非空对象(Code `601`)。
      - HTTP `PUT /api/containers/:type` 对未完成集群注册(`!RegisteredRemote()`)的目标节点记入 `failed[name] = "node not registered with cluster yet"`(全部失败返回 `500` 而非空 `200`);`GET /api/containers` 对省略 `enabled`/`state` 的旧版对端回退在 `include_disabled=true/false` 下保持一致。
      - `ContainerMgr.EnableContainer` 结合 `PortDeclarator`/`PortReserver`(`DefaultForwardManager.ReservePort`)与 `cmd/port_claim.go` 启动预扫保护默认/自定义管理端口及固定/持久化入站端口不被转发层抢占,启动就绪并回放持久化 inbound 后无缝恢复用户原 forward 端口。
15. **集群内节点直连入站联动作为链式下游(ChainRelay, Option A, Migration 20)**:
    - **核心架构(Option A — 转发层隔离端口 + 差异化凭据模型)**:出口节点容器内不新增任何用户或修改现有直连入站结构,由 `pkg/proxy/chainrelay.Manager` 通过容器接口 `ChainRelayEndpointProvider` 读取真实本地端点(`xray` 原生 vless/vmess/trojan/ss、`mihomo` 与 `singbox` 全部 7 种支持协议、Mode A `snell`/`hysteria` 固定单入口),分配独立 `Forward` 端口并插入专属隔离规则(`Username: "__relay:<relay_id>"`)。其中 `xray`/`mihomo`/`singbox`/`snell` 复用原直连入站共享凭据并由独立 Forward 端口边界管控通断;`hysteria`(Mode A)额外签发每条 relay 独立的 UUID `auth_token`,并通过 `HttpServer.SetChainRelayAuth` → `AuthHysteria2` 在现有 Fail-Closed 门控与常规用户遍历之后以常量时间核验 `ValidateAuthToken`(命中返回 `{"ok": true, "id": "__relay:" + relayID}`)。`userMgr.statsCollector` 跳过 `__relay:` 记录,确保不污染人类用户订阅、`/api/user` 列表或流量指标。
    - **持久化、锁序与启动顺序不变量(Migration 20 + `cmd/server.go`)**:新增 `chain_relays` 表与 `inbounds.chain_ref_json` 列。锁序严格固定为 `inboundOpMu → ContainerMgr.opMu[ct] (WithContainer) → chainrelay.Manager.mu → ForwardManager.mu / SQLite`(`m.mu` 绝不跨 `WithContainer`/`ResolveRelayTarget`/`BuildRelayURI` 持有,所有 `Revoke`/恢复检查在 `m.mu` 内原子同步)。启动阶段(`cmd/server.go`)必须在 `containerMgr.LoadFromConfig` **之前**调用 `chainRelayMgr.PreClaimPersistedPorts()` 预占已持久化 relay 绑定的 `bind_port`,随后注入 `containerMgr.SetRelayLifecycleHook` / `rpcServer.SetChainRelayManager` / `httpServer.SetChainRelayAuth`,并在 `containerMgr.StartAll(ctx)` 完成后调用 `chainRelayMgr.RestoreAll()` 按原端口恢复活跃 relay。
    - **gRPC 与编排契约(不新增 HTTP 路由 / MCP 工具)**:
      - 新增 gRPC `ProvisionChainRelay` / `RevokeChainRelay`,并在 `FastAddInboundReq.chain_ref=19`、`InboundInfo.chain_ref=8`、`DeleteInboundByNameReq.force=4` 扩展拓扑元数据与引用保护。
      - `POST /api/inbound/fast`(MCP `fast_add_inbound` / CLI `-chain_node`/`-chain_container`/`-chain_inbound`/`-chain_host_override`)通过 `chain_target` 编排:禁止 `node="all"`、重名节点歧义(需传 `node_id`)、入口/出口自环、链式嵌套(目标入站必须为 `direct`),支持 `snell://` 下游连入 `mihomo` 与 `singbox`(其中 `singbox` 出站支持 Snell v4/v6,v1–v3 与 v5 需改用 `mihomo`;`xray` 拒收 `snell://`),目标容器或入站处于 `disabled` 时返回 HTTP `400`,未指定 `tag` 时按 `chain-<proto>-<6hex>` 生成,入口创建失败同步执行 `RevokeChainRelay` 回滚(5s 超时保护)。
      - **删除保护与级联回收(`DeleteInboundByName` / `DELETE /api/inbounds`)**:在 `inboundOpMu` 持有 `WithContainer(ct)` 回调内原子执行 `chainRelayMgr.ListByInbound` + 删除 + 强删 `RevokeByInbound`,未传 `force=true` 被引用时返回 Code `602` / HTTP `409 Conflict`;删除带有 `chain_ref.relay_id` 的上游 `chain` 入站时,在释放锁**之后**同步执行 best-effort `RevokeChainRelay` 级联吊销(出口节点离线时仅记 `WARN` 不阻断本地删除)。
    - **凭据安全不变量**:`outbound_uri` 与 relay `auth_token` **绝不**出现在 HTTP/MCP 响应、日志或返回错误信息中;`client.SanitizeChainURIError`(配合 `chain.ParseURI` 解码 SIP002 `ss://` 与 `vmess://` base64 凭据)在 RPC client / RPC server / HTTP 三层统一脱敏。
16. **触发 CI / Release 后必须追踪结果（强制）** — 凡是执行会触发 GitHub Actions 的操作（如推送 `master`、推送 `v*` tag 或手动触发 workflow），完成后必须主动追踪对应的 CI / `build` workflow 运行直到结束并向用户汇报结果（含 Release 产物校验）；若失败，须立即拉取失败日志定位根因，不得推送完即结束。
17. **独立命名 Outbound 管理（Stage 1, Migration 22）**:
    - **领域模型、持久化与内核标签隔离**:新增 `contracts.OutboundSpec`(`URI` 标记 `json:"-"` 防泄漏)、`ValidateOutboundTag`(复用 `validateToken`,拒绝 `__` 前缀及不区分大小写保留名 `direct`/`block`/`reject`/`api`/`proxy`/`pass`/`compatible`/`global`)、哨兵错误 `ErrOutboundExists`/`ErrOutboundNotFound`/`ErrOutboundNotSupported`;新增 SQLite Migration v22 `outbounds` 表(主键 `(container_type, tag)` + `idx_outbounds_container`)及 `store.OutboundStore`/`SQLiteOutboundStore`(`manager.OutboundStore()`);独立出站统一使用内核前缀 `chain.OutboundKernelTagPrefix = "__out__:"` 与链式入站 `__chain_out__:` 隔离。
    - **3 容器 `OutboundManager` 能力实现**:在 `pkg/proxy/core/container/interface.go` 新增可选接口 `OutboundManager`,由 3 个 Mode B 容器(`xray`、`mihomo`、`singbox`)实现 CRUD + 启动/热重载 `Restore` 回放与失败回滚(含 `singbox` `shadow-tls` 多出站渲染);Mode A 容器(`hysteria`、`snell`)不支持并返回 HTTP `400`。
    - **RPC / HTTP / MCP / CLI 全栈接入**:proto 新增 `AddOutbound`/`UpdateOutbound`/`DeleteOutbound`/`ListOutbounds`(`OutboundInfo` 不含原始 `uri`);RPC 服务端遵守 `inboundOpMu → WithContainer` 锁序,更新/删除变更 `chain_ref` 时在释放锁后同步 best-effort 级联吊销旧 relay;HTTP 管理端新增 `GET/POST /api/outbounds`、`PUT/DELETE /api/outbounds/:tag`(对应 MCP 工具 `list_outbounds`/`add_outbound`/`update_outbound`/`delete_outbound`,总计 32 → 36 个工具),支持外部 `uri` 与集群内 `chain_target`(互斥,禁止 `target="all"` + `chain_target`,创建/更新失败同步回滚新 relay 且错误经 `SanitizeChainURIError` 脱敏);CLI 新增 `ListOutbounds`/`AddOutbound`/`UpdateOutbound`/`DeleteOutbound` 及参数补全。
18. **链式入站与统一 Outbound 池融合（Stage 2, Migration 23）**:
    - **存储与领域模型**:新增 SQLite Migration v23 `inbounds.outbound_tag` 列及 `InboundStore.ListByOutbound(containerType, outboundTag)`;`contracts` 新增 `OutboundManagedByStandalone`/`OutboundManagedByChainInbound`、`DeriveChainOutboundTag` 与 `InboundMeta.OutboundTag`(`inbound.Detail.OutboundTag` 同步透出);proto 扩展 `InboundInfo.outbound_tag=9`、`FastAddInboundReq.outbound_tag=20`、`FastAddInboundRsp.outbound_tag=3`、`DeleteInboundByNameReq.delete_outbound=5`。
    - **启动幂等迁移与 ChainRelay 所有权转移**:启动时自动将历史遗留链式入站幂等迁移至 `outbounds` 表(`managed_by="chain_inbound"`),回填 `inbounds.outbound_tag` 并清空旧列 `inbounds.chain_outbound_uri` 与 `chain_ref_json`;`ChainRelay` 生命周期所有权由入站迁移至 outbound,`GetInboundMeta` / `ListInbound` / `GetInbound` 的 `chain_protocol`、`chain_target`、`chain_ref` 由绑定 outbound 实时丰富。
    - **API / RPC / CLI 统一契约与引用保护**:
      - `POST /api/inbound/fast`(MCP `fast_add_inbound` / CLI `-outbound_tag`)强制 `chain_uri`、`chain_target`、`outbound_tag` 三者互斥;传入 `outbound_tag` 时校验存在性(缺失返回 `404`)、Mode A 容器拒绝(`400`)与 loopback `127.0.0.1` 约束,允许多个链式入站复用同一 outbound;一键 `chain_uri`/`chain_target` 模式自动创建托管 outbound 并返回 `outbound_tag`(普通直连响应结构不变)。
      - `DELETE /api/inbounds`(CLI `-delete_outbound`)对绑定 `outbound_tag` 的链式入站**默认保留** outbound 及其 exit relay(`delete_outbound=false`);显式传 `delete_outbound=true` 时在 `inboundOpMu → WithContainer` 下先原子预检实时容器元数据与 `InboundStore.ListByOutbound`(fail-closed),若仍有其他活跃入站引用则返回 RPC Code `602` / HTTP `409 Conflict` 且不删除任何资源;无其他引用时一并删除 outbound 并在释放锁后级联吊销其 relay(遗留无 `outbound_tag` 的旧 `chain_ref` 入站仍保持删除时级联吊销)。
      - `DELETE /api/outbounds/:tag` 在删除前同样执行实时容器 + `InboundStore.ListByOutbound` 引用检查(fail-closed),若仍被活跃入站引用则返回 Code `602` / HTTP `409 Conflict`。
19. **服务端路由规则（Stage 3, Migration v24）**:
    - **存储与结构化匹配器**:新增 SQLite Migration v24 `routing_rules` 表（主键 `(container_type, tag)` + `idx_routing_rules_container`/`idx_routing_rules_outbound`）及 `store.RoutingRuleStore`（`manager.RoutingRuleStore()`）与 `manager.RoutingCacheDir()`（`<db_dir>/routing_cache`）;`contracts.RoutingRuleSpec` 定义优先级、启停、目标（`direct`/`block`/已有命名 outbound）、`inbounds`（仅限 `direct` 入站）及结构化匹配条件（`domain`/`domain_suffix`/`domain_keyword`/`ip_cidr`/`ports`/`network`/`remote_url`），由 `ValidateAndNormalizeRoutingRule` 统一规范化与去重排序。
    - **SSRF 防护远程规则与自动刷新**:`remote_url` 在 SQLite 中**仅存 URL**（不存明文规则体）;拉取复用 `subscription` SSRF 防护（4 MiB / 50,000 条限制，plain-text 与 Clash/YAML `payload:` 解析，原子 `0600` 本地缓存回退）。`cmd/server.go` 在 `containerMgr.StartAll(ctx)` 后启动 `containerMgr.StartRoutingRefreshLoop(ctx, 24*time.Hour)` 按 SHA-256 差量自动刷新，并提供手动刷新接口 `POST /api/routing/rules/refresh`。
    - **跨容器渲染不变量**:`container.RoutingRuleManager` 为可选能力接口（仅 Mode B `xray`/`mihomo`/`singbox` 实现，Mode A 返回 `601`/`400`）;链式入站隔离规则始终置顶于自定义规则之上，并统一启用 route-only 域名嗅探（xray `__api__` 置顶与 `:domain`/`:ip` 拆分、mihomo `AND`/`OR` 与 `IP-CIDR(...,no-resolve)` + `BuildMihomoSnifferConfig`、singbox sniff 位于链式规则之后与自定义规则之前）。
    - **RPC / HTTP / MCP / CLI 全栈与引用保护**:proto 新增 5 个 `EndNodeAccess` RPC（`AddRoutingRule`/`UpdateRoutingRule`/`DeleteRoutingRule`/`ListRoutingRules`/`RefreshRoutingRules`）;HTTP 新增 `GET/POST /api/routing/rules`、`PUT/DELETE /api/routing/rules/:tag`、`POST /api/routing/rules/refresh`（MCP 工具增至 41 个:11 只读 + 30 写，12 破坏性; `enabled` 默认 `true`、`priority` 默认 `100` 且保留显式 `false`/`0`）;CLI 新增对应 5 个命令及补全。`DeleteOutbound` 与 `DeleteInboundByName(delete_outbound=true)` 同时检查实时容器与 `RoutingRuleStore.ListByOutbound`（含**启用与禁用**规则，fail-closed），有引用时在删除任何资源前原子返回 Code `602` / HTTP `409 Conflict`。
20. **集群用户 `users_sum` 心跳差量同步**:
    - **Wire 契约与摘要计算**:proto 新增 `HeartBeatReq.users_sum=6` / `HeartBeatRsp.users_sum=8`（0 用户时仍填充 32 字节 `SHA256("")`；线协议空字节仅代表 `<= v2.18.0` 旧节点或 `cluster_user.enabled=false`）。`usync.ComputeUsersSum` 复制输入切片后按 `(Username, UpdatedAtUs, OriginNode, Hash)` 排序，使用 4 字节 BE 长度前缀计算 SHA-256（包含 tombstone，不修改入参）。
    - **单快照不变量与开关策略**:`UserManager.ListDigestsAndSum` / `UsersSum` 在单次 `m.mu.RLock()` 内经 `listDigestsLocked()` 获取摘要快照并在释放锁后计算哈希。`cluster_user.enabled=true` 时始终启用，无新增配置开关。
    - **独立对账、退避与安全约束**:`reconcileUsersWithPeer` 与 `sendUserDigestsReconcile` 独立于节点目录同步运行（保留 `NodesSum`、省略 `Nodes` 避免触发多余 `NodesMap`）；reconcile 心跳与 `UpsertClusterUsers` 均使用全新 `NewNodeAuthInfo` nonce；退避阈值 `usersReconcileStreakLimit=3` / `usersReconcileBackoffRounds=6`（`usersSumMismatchRounds` 与 `nodesSumMismatchRounds` 互不干扰）；本地 `len(userDigests)==0` 时跳过空 reconcile 且不递增退避计数；reconcile 请求失败不清空 `outToken`。
    - **乐观探测与旧版自动回退**:客户端每轮快照一次 `(userDigests, usersSum)`，默认仅发送 `users_sum` 探测；收到空 `users_sum` 时在 `cluster.Node.peerLegacyUserSync`（`mu` 保护并在 `handOffRuntimeTo` 中与 `usersSumMismatchRounds` 一并迁移）标记旧节点、清零退避计数并做一次摘要补发（若有本地用户），后续心跳直发 `user_digests`（1 RTT），直到对端重新返回非空 `users_sum` 自动切回乐观模式。回归见 `pkg/rpc/server/end_node_users_sync_test.go` 与 `TestClusterE2E_UserSumSyncSettles`。
21. **三层聚合带宽限速（User -> Inbound -> Node, Migration v25）**:
    - **转发层组合限速与零容器改动**:在 `pkg/proxy/forward/` 引入 `ScopeBandwidthController`（管理 node 级与 `(container, inbound)` 级共享令牌桶）及 `CompositeLimiter`（按 `user -> inbound -> node` 顺序串联限速），在转发层统一生效而无需修改任何代理容器实现；`ChainRelay` 隔离流量（`__relay:<relay_id>`）无人类用户桶，仅受 `inbound -> node` 两层聚合限速约束。
    - **持久化与 RPC 契约**:新增 SQLite Migration v25 `bandwidth_limits` 表与 `store.BandwidthLimitStore`（持久化 node 与 inbound 级别上下行字节/秒限速）；proto 新增 `GetNodeBandwidth` / `SetNodeBandwidth` / `SetInboundBandwidth`（`Set*` 哨兵约定：`0`=保持不变、`-1`=取消限制、`>0`=设定限速），并扩展 `FastAddInboundReq.{upload_bps,download_bps}`、`InboundInfo.{upload_bps,download_bps}`、`NodeStatus.{bandwidth_upload_bps,bandwidth_download_bps}` 及 `inbound.Detail.{UploadBps,DownloadBps}`。
    - **HTTP / MCP / CLI 契约与路由约束**:新增 `GET /api/node/:name/bandwidth`（MCP `get_node_bandwidth`，禁止 `"all"`，重名歧义返回 `400` 引导改传 `node_id`）、`PUT /api/node/:name/bandwidth`（MCP `set_node_bandwidth`，支持 `"all"`）及 `PUT /api/inbounds/bandwidth`（MCP `set_inbound_bandwidth`）。为避免与已有 `/api/node/:name/groups` 的 Gin radix 树冲突，节点带宽路由必须使用 `/api/node/:name/bandwidth`（绝不使用 `/api/node/bandwidth`）；全部 3 条路由在 `adminGroup` 下无条件注册（不依赖 `clusterEnabled`，确保单机部署同样可配置）。MCP 管理员工具由 41 增至 44 个（12 只读 + 32 写，12 破坏性；关闭集群同步时为 42 个）。CLI 新增 `GetNodeBandwidth` / `SetNodeBandwidth` / `SetInboundBandwidth`、支持 `FastAddInbound -upload_bps/-download_bps` 并在 `ListInbounds` / `GetStatus` 中展示限速。
22. **TCP 转发单连接生命周期与超时回收不变量（`pkg/proxy/forward/relay_tcp.go`）**:
    - **半关闭回收与 `max_clients` / `remoteIP` 解耦**:`TCPRelay` 不再依赖 `ClientLimiter` 的 `drainEnd[remoteIP]` 共享定时器；每条连接独立维护基于 `atomic.Int64` 的 `lastProgressNano` 与单次 `time.Timer`，无论 `max_clients` 是否启用（含 `ChainRelay` `__relay:<id>`）均执行半关闭超时回收（若启用 `max_clients` 且 `SingleDirectionDrainSec` 更短则取较短值）。同 IP 下其他活跃连接不会给卡死连接续命。
    - **写入进度跟踪与滚动写超时**:进度仅在实际 `Write()` 返回 `n > 0` 时更新（替代原先在阻塞 `Write()` 前更新的 `Read()` 钩子）；`progressWriter` 按 `writeTimeout/5` 节流刷新 `SetWriteDeadline`，并在方向退出时清除写超时，避免对端停收/零窗口导致 `CLOSE-WAIT` 或 `ESTABLISHED` 连接永久阻塞并积压内核 `tcp_mem`。
    - **Linux `TCP_USER_TIMEOUT` 与 KeepAlive 联动**:通过 `sockopt_linux.go`（`const linuxTCPUserTimeout = 18`，不引入额外直接依赖）与 `net.KeepAliveConfig` 在 `dial` 和双端连接上协同配置（默认 `30s` 对应 `Idle=15s, Interval=5s, Count=3`，满足 `Idle + Interval*Count == TCP_USER_TIMEOUT`，避免单次探测丢包误杀健康空闲连接）；非 Linux 平台 no-op。
    - **仅在超时/停滞强杀时设置 `SO_LINGER(0)`**:正常双向 EOF 与 `r.ctx.Done()` 保持优雅 `Close()`；写超时/`ETIMEDOUT`/半关闭空闲超时强杀时调用 `SetLinger(0)` 立即发送 `RST` 并释放内核 Send-Q 缓冲（避免孤儿 socket 长期占用 `tcp_mem`）。三个可选配置项：`forward.tcp_half_close_timeout_sec`、`forward.tcp_write_timeout_sec`、`forward.tcp_user_timeout_sec`（默认均 `30s`，`0` 取默认，校验拒绝负数）。

> **新增 container 必读** — `docs/container-design-principles.md` 把上述 #1/#3/#4/#5 落成三条可操作的 container 开发原则,并给出"底层是否支持多 inbound / 是否有运行时 API"的适配模式矩阵(A/B/C)。接入新代理内核前必须读完并在设计文档里声明模式。

## 技术栈

- **Go 1.24**(`go.mod` 声明 `go 1.24.0`, toolchain `go1.24.4`) — 旧文档写的 1.18 已过时
- Web:`gin-gonic/gin`
- CLI:`spf13/cobra` + `lureiny/go-prompt`
- gRPC:`google.golang.org/grpc`
- 证书:`go-acme/lego/v4`(支持多 DNS provider,full_dns build tag 开启完整 provider 集)
- DB:`modernc.org/sqlite`(纯 Go,无 CGO)
- 指标:`prometheus/client_golang` + `node_exporter`
- 测试:`stretchr/testify` + `agiledragon/gomonkey/v2`(monkey patch,用于 mock 难以抽象的外部依赖)
- UUID:`google/uuid`

**不依赖 xray-core / v2ray-core / sing-box 的 Go 库** — xray gRPC proto 通过 `scripts/sync-xray-proto.sh` + `scripts/gen-xray-proto.sh` 同步到 `pkg/xrayapi/internalproto/` 里单独生成。

## 当前工作焦点

**全仓分层 code review 已完成,待处理**(见 `docs/review-2026-07-10/`,入口 `99-summary.md`):

- 2026-07-10 对 `pkg/`+`cmd/` 全量做了**自底向上 7 层递进 review**(L0 基础→L1 契约/持久→L2 核心域→L3 容器→L4 集群/RPC→L5 HTTP/CLI→L6 测试),finder→对抗性 verifier 两级流程,L1/L2 另跑了独立第二轮。全程 Fable 5。
- **规模**:保留 475 条(447 confirmed / 28 uncertain,剔除 refuted 7 条),其中 **P0 2 条 / P1 57 条 / P2 181 / P3 235**。
- **最终状态(2026-07-13,对抗性逐条审计 + 用户逐条决策后):2 P0 全修;57 条 P1 全部闭合或经用户明确接受 —— 分支 `fix/p0-concurrency`(30 commit,本地未 push)**。跑了 59 条逐条对抗审计(auditor→skeptic,默认判 unfixed)推翻此前"全清零"表述,查出 7 条残留,现已全部处置:**5 修**(#56 UserEvent 快照 `a598ed9`;#53 mihomo 删共享 PEM survivor-scan `f924a3c`;#46 ReqToMultiEndNodeServer -race 测试 `694f4dd`;**#2 跨方法剪接→方案 B `dest_method` 方法绑定 `3999e19`**;**#31 明文 center 通道→专用 `center_token` AES 信封 `2ae108d`**),**2 接受**(#21 续期已修+残留 sub-ms 窗口;#54 sub-converter 半可信保持现状)。#2/#31 是破坏性升级(center+全 end 同升,配 `center_token`)。详见 memory `project_review_status.md` 与 `99-summary.md` §4。**以下为历史记录(2026-07-13 早):**
- **2 P0 全修 + P1 46/52 已修 —— 分支 `fix/p0-concurrency`,14 `fix(` commit(2026-07-13 按 finding 逐条核对修正)**。每簇走 scout→design→红队对抗验证 + "修前必炸/修后必绿" 的 -race 回归。commit:P0-1 NodeManager `38a6620`、P0-2 hysteria `f4445c9`、A1 集群节点并发 `7a5ffbe`、A2 容器状态机+snell `13e5c25`、B2 SSRF/模板注入 `e0e0170`、B3 xray security=none `c425504`、C 转发数据面 `a2c3c08`、D 证书原子性 `571a7dd`、E 集群同步一致性 `ddffbe7`、F 进程收尸/二进制交换 `77106f6`、G 启动静默失败 `3851c81`、H 探测采集 `a93f985`、**B1 集群 RPC 加密/鉴权 `61adb83`**、**usermanager 计费并发子簇 `0835f7a`**。
  - **usermanager 计费并发子簇(`0835f7a`,补修最大并发簇被 E 漏掉的 3 条)**:`:2239` GetStats 共享 map 并发崩溃(**P0 级 fatal**)→ `drainDeltas` 单锁快照+重置 + `GetStats` 深拷贝;`:2237` 两段锁丢流量 → 快照+重置原子化;`:2233` 零测试 → 新增 `stats_concurrency_test.go`(修前 -race 必炸/修后绿)。另修 `GetUserDeltaTraffic` per-user 同类两段锁。**残留 latent P2**:`collect()` 锁外读 records/锁内应用 delta,两并发 collect 乱序 → counter-reset 启发式 over-count;生产中 collect 仅单 collectLoop 驱动,唯一并发入口 `ForceCollect` 仅测试调用,当前不可达。
  - ✅ **原 backlog(6-7 条)已全部处理(2026-07-13,用户指示"把 backlog 里的全部修复")**:VLESS subscription_chain 测试(P1,`24ed`级 test commit)、clash 外部依赖降级到内置最小模板(P1)、CI -race 扩到全部 campaign 并发包(P2,逐包核实 race-clean)、HC run() 假 Running→读侧 override 反映真实进程(P2)、drainEnd slot 删除处清理(P3)、rpc/client 加测试(P2)、rotate 测试 t.Cleanup 关 FM(P2/P3)。各带 fail-before/pass-after 或 race-clean 核实,逐条见 `99-summary.md` §4。**剩余唯一 latent 项**:usermanager `collect()` 并发 over-count(生产不可达,`ForceCollect` 仅测试调用,latent P2)。**结论:所有生产可触发的 P0/P1 correctness + 原 backlog 全部清零**。
  - **P1-B1(方案 A,一步到位破坏性升级)**:HKDF KDF + 消息类型 AAD + NodeAuthInfo 加 ts/nonce/dest 防重放 + center 改 app 层多 token 鉴权(拓扑=多 cluster 共 center)。**部署硬要求**:全集群+center 同时升级、配强 token(≥16)、center 的 `cluster_tokens` 列全所有 cluster、时钟偏移 >30s 会被隔离(NTP 依赖扩面)、token 静态无轮换。详见 `docs/review-2026-07-10/B1-rpc-crypto-DECISION-NEEDED.md`。
  - **各簇明确划出的残留/未修项**(见对应 commit message):Node 字段外的 gRPC 连接泄漏与 CenterNodeServer 鉴权(→B1)、hysteria run() 假 Running、BaseContainer Starting 态 Stop 窗口、snell reconcileStopCh 跨代 race、drainEnd map 慢泄漏、Clash 模板 rule-providers 仍信任第三方、xray 已落库坏 inbound 需运维重建、SetPingCheck 运行期重启路径缺失。多为 P2 级或需更大结构改动,后续处理。
- **最大主题**:并发/数据竞争(~18 条,集群节点状态 / 事件 channel / 容器状态机三处缺同步),且 **CI 未开 `-race`、systemtest 矩阵未在 CI 跑**(L6),故这些长期在盲区。
- **处理规则(用户明确要求,仍然有效)**:
  1. 先描述清楚问题本质和修改方案,等用户确认才能动手
  2. review agent 对涉及第三方协议/规范的问题误报率较高,不确定时必须明确标注(本轮 `protocolRelated`/uncertain 已标)
  3. 按 P0 → P1 → P2 → P3 优先级顺序处理;P1 建议按 `99-summary.md` §4 的主题成簇修
- **旧 review**:2026-04-09 的 `pkg/proxy/` 全量 review(124 条,见 `docs/review-2026-04-09.md` 与用户级 memory `project_review_status.md`)已被本轮覆盖并核对遗留状态(见 `docs/review-2026-07-10/10-legacy-status.md`)。
- 延后事项:`Inbound 用户追踪架构统一`(见 `docs/inbound-user-tracker-refactor.md`),P0/P1 清空后再评估

**近期主题**(git log 可查):集群用户同步、reset traffic/auth token API、node containers RPC、hysteria UDP 转发、订阅协议统一转换层、FastAdd 对齐最新 xray、cluster 心跳与 RPC 加固;mihomo 协议扩展(Phase 0-5 完成 vless/vmess+/trojan+/ss+/hysteria2,Phase 6-7 待开工 tuic/anytls)。

**证书自动续期接线(2026-06)**:此前 `certmgmt` 的 `StartAutoRenew` 实现完整但**全仓无人调用**,证书过期从不自动更新。已修复:
- `cmd/server.go` 启动时拉起 `certMgr.StartAutoRenew(ctx, 0)`(随服务生命周期 ctx 启停);巡检间隔硬编码 1 分钟(本地判断,不可配)。
- 新增配置项 `cert_mgmt.renew_before_hours`(单位**小时**,默认 24h,优先于旧的 `renew_before_days`);service 与 lego 两层用同一续期窗口优先级。
- **零重启热重载**:续期就地覆盖 `certificates/<domain>.crt|.key`,xray(~1h ticker)/mihomo(fswatch,需 ≥v1.19.18)/hysteria(每握手比 mtime)各核自行从文件热重载,certmgmt **不**主动重启 container。详见 `docs/certmgmt-design.md` §6.4。
- 顺带修两个邻近 bug:`config.example.yaml` 的 `cert_mgmt` key 大小写不匹配(snake_case 未对上、被 yaml 静默丢弃)、`rpc_adapter.AddCertificates` 导入证书路径分叉(副本被 SaveCert 忽略)。

## 知识库(wiki)

项目内维护了 LLM-first 知识库 `wiki/knowledge/`。回答**"是什么 / 怎么工作 / 为什么"**类问题时,应当在相关时**先查 wiki 再读代码**。

- 已登记概念(`wiki/knowledge/_manifest.json`):
  - `port-management` — 端口管理与流量统计(端口池、转发规则、`GetBindPort`/`ReleaseBindPort` 入口、累计/增量流量等)
- Claude 或 Codex 的专属 wiki 工具使用方式写在各自入口文件中,不要写入本共享文件。

## 构建与测试

```bash
# 常规构建(精简 DNS provider,默认)
make build

# 完整 DNS provider
make build-full

# 生成 proto
make proto

# 全量测试(含 race)
go test ./... -race -count=1

# 系统测试(降级版,无外网/无 xray 可跑)
go test ./pkg/proxy/systemtest -run TestDegradedLocalSocks5ProxyChain -v

# 系统测试(真实 xray,需 XRAY_BIN 环境变量)
XRAY_BIN=/path/to/xray go test ./pkg/proxy/systemtest -tags=integration -v

# 系统测试(真实 sing-box,需 SINGBOX_BIN 环境变量)
SINGBOX_BIN=/path/to/sing-box go test ./pkg/proxy/systemtest -tags=integration -run Singbox -v

# 集群回归套件(3 个真实 end node 进程,全接口;CI 的 cluster-e2e job 跑的就是这条)
# 不需要外网/代理二进制,约 1 分钟
go test ./pkg/proxy/systemtest -tags=integration -run TestClusterE2E -v -timeout 20m

# 路由覆盖守卫(无 tag,默认 CI 就跑;新增路由没补集成用例会红)
go test ./pkg/http -run TestRouteCoverage -v

# MCP 路由防漂移守卫(校验所有 HTTP 路由均经 registerEndpoint 接入或列入显式非 MCP 白名单)
go test ./pkg/http -run TestMCP_RouteDriftGuard -v
```

`pkg/proxy/systemtest/README.md` 里仍写的是 `./pkg/proxyrefactor/...`,是历史残留,实际路径应当是 `./pkg/proxy/...`。

## 参考文件(当前有效的)

- `README.md` — 项目对外说明 + HTTP API 列表(权威)
- `CHANGELOG.md` — 逐版本变更
- `Makefile` — 构建入口
- `config/config.example.yaml` — 配置模板(包含 log/store/forward/cert_mgmt/subscription/containers 等完整段落)
- `docs/`
  - `container-design-principles.md` — **Container 开发三原则 + 适配模式矩阵(新增内核必读)**
  - `review-2026-07-10/` — **当前权威 review**：全仓分层 7 层 review 全量结果（入口 `99-summary.md`）
  - `review-2026-04-09.md` — 上一轮 `pkg/proxy/` review 全量清单（已被 2026-07-10 覆盖，遗留状态见 `review-2026-07-10/10-legacy-status.md`）
  - `xray-container-architecture.md` / `xray-container-flow.md` — xray container 设计
  - `snell-container-design.md` — snell container 设计
  - `mihomo-container-design.md` — mihomo container 设计(模式 B + 共享凭据 listener)
  - `singbox-container.md` — singbox container 设计与运维指南(模式 B 多入站 + pre-flight `sing-box check`/原子写入/重启回滚与原生限制)
  - `cluster-user-*` — 集群用户体系各阶段设计
  - `inbound-user-tracker-refactor.md` — 延后的用户追踪架构统一方案
  - `http-api-reference.md` — HTTP API 参考
  - `mcp-guide.md` — 内嵌 MCP Server（`/mcp`）使用与开发指南（配置、鉴权/脱敏、44 工具参考与 `Endpoint[Req, Resp]` 扩展方式）
  - `chain-proxy-design.md` — **服务端链式代理（Chained Proxy）与统一分组访问控制设计方案**（`pkg/proxy/core/chain`、Migration 18、统一 `user.group` 访问控制与运行期改组）
  - `certmgmt-design.md` — 证书管理设计
  - `user-placement-controller-design.md` / `user-sync-design.md` — 多节点用户编排
  - `heartbeat-optimization-design.md` — **集群心跳流量优化(有序聚合 hash + 不一致才拉全量,兼容旧版)设计稿,待评审**
- `wiki/knowledge/` — LLM 友好知识库(优先于代码查阅)

## 过时/历史文档(仅做背景参考)

以下文档基本是 2026-02 阶段重构期间留下的,内容指向已不存在的 `pkg/proxyrefactor/`,**不再反映当前代码结构**,改动这些文件时需先甄别:

- `PROJECT.md` — 仅对重构阶段的目标描述
- `STATUS.md` — 停在 `T-032` / 2026-02-22
- `TASKS.md` — 重构阶段 T-001 ~ T-032 任务清单,全部 DONE 或取消
- `DECISIONS.md` — D-001 ~ D-011 架构决策;核心思想仍有效,但文件路径全指向旧目录

如需更新项目状态/决策,建议**改写或废弃**这些文件,不要继续在上面累加新内容。
