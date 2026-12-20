package http

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/http/auth"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
	_ "github.com/lureiny/v2raymg/pkg/proxy/core/subscription/converter" // register converters
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

type SubHandler struct{ HttpHandlerImp }

func (handler *SubHandler) parseParam(c *gin.Context) map[string]string {
	parasMap := map[string]string{}
	parasMap["user"] = c.Query("user")
	parasMap["pwd"] = c.Query("pwd")
	parasMap["token"] = c.Query("token")
	parasMap["excludeProtocols"] = c.DefaultQuery("exclude_protocols", "")
	parasMap["target"] = getTargetFromQuery(c)
	parasMap["client"] = c.Query("client")
	parasMap["useSNI"] = c.DefaultQuery("use_sni", "true")
	parasMap["fake"] = c.DefaultQuery("fake", "false")
	parasMap["proxy_groups_url"] = c.Query("proxy_groups_url")
	parasMap["rule_providers_url"] = c.Query("rule_providers_url")
	parasMap["rules_url"] = c.Query("rules_url")
	parasMap["template_url"] = strings.TrimSpace(c.Query("template_url"))
	// sub_userinfo controls whether the Subscription-Userinfo header is sent.
	// Empty string (the default) means "use the node config" — see handlerFunc.
	parasMap["sub_userinfo"] = c.Query("sub_userinfo")
	// sub_userinfo_format overrides the header schema for one request. Empty
	// falls back to the node config; node config empty falls back to the
	// built-in DefaultSubUserInfoFormat.
	parasMap["sub_userinfo_format"] = c.Query("sub_userinfo_format")
	return parasMap
}

func (handler *SubHandler) handlerFunc(c *gin.Context) {
	parasMap := handler.parseParam(c)
	if parasMap["fake"] == "true" {
		c.String(200, subscription.GenerateFakeSSSub())
		return
	}
	userAgent := c.GetHeader("User-Agent")
	clientName := strings.TrimSpace(parasMap["client"])
	formatHint := userAgent
	if clientName != "" {
		formatHint = clientName
	}

	excludeProtocols := splitAndFilter(parasMap["excludeProtocols"])

	// 解析新参数
	proxyGroups := c.QueryArray("proxy_group")
	ruleProviders := c.QueryArray("rule_provider")
	rules := c.QueryArray("rule")
	extSubs := c.QueryArray("ext_sub")

	// Authentication: resolve credentials to username at the HTTP layer.
	// RPC GetSub only receives username — no auth logic downstream.
	token := parasMap["token"]
	var username string
	// localUser is the access-node copy of the user. Used later to fill
	// total/expire in the Subscription-Userinfo header (see below).
	var localUser *contracts.User
	authMethod := "password"

	s := handler.getHttpServer()
	ul := s.userLister
	if token != "" {
		if strings.HasPrefix(token, OneTimeSubTokenPrefix) {
			// Node-local single-use token: atomically consume before any downstream
			// lookup or subscription generation so retries/failures cannot reuse it.
			st := s.oneTimeSubTokenStore
			if st == nil {
				log.Error("sub: one-time token store not configured", "token", maskToken(token), "target", parasMap["target"])
				c.String(200, "invalid user")
				return
			}
			consumedUsername, ok, err := st.Consume(hashOneTimeSubToken(token), time.Now().Unix())
			if err != nil {
				log.Error("sub: consume one-time token failed", "token", maskToken(token), "err", err, "target", parasMap["target"])
				c.String(200, "invalid user")
				return
			}
			if !ok {
				log.Error("sub: invalid or expired one-time token", "token", maskToken(token), "target", parasMap["target"])
				c.String(200, "invalid user")
				return
			}
			// Token is permanently burned from this point on regardless of downstream errors.
			if ul == nil {
				log.Error("sub: user lister unavailable after one-time token consume", "user", consumedUsername, "token", maskToken(token))
				c.String(200, "invalid user")
				return
			}
			user, err := ul.GetUser(consumedUsername)
			if err != nil || user == nil || user.IsDeleting() || user.IsExpired() {
				log.Error("sub: user unavailable after one-time token consume", "user", consumedUsername, "token", maskToken(token), "err", err)
				c.String(200, "invalid user")
				return
			}
			username = user.Username
			localUser = user
			authMethod = "one_time_token"
		} else {
			// Token auth: token uniquely identifies a user.
			type tokenFinder interface {
				FindUserByToken(token string) *contracts.User
			}
			finder, ok := ul.(tokenFinder)
			if !ok {
				log.Error("sub: server does not support token lookup")
				c.String(200, "invalid user")
				return
			}
			user := finder.FindUserByToken(token)
			if user == nil {
				log.Error("sub: invalid token", "token", maskToken(token), "target", parasMap["target"])
				c.String(200, "invalid user")
				return
			}
			username = user.Username
			localUser = user
			authMethod = "token"
		}
	} else {
		// User+pwd auth: verify password locally.
		name, pwd := parasMap["user"], parasMap["pwd"]
		if name == "" || pwd == "" {
			log.Error("sub: missing credentials", "user", name, "target", parasMap["target"])
			c.String(200, "invalid user")
			return
		}
		user, err := ul.GetUser(name)
		if err != nil {
			log.Error("sub: user not found", "user", name)
			c.String(200, "invalid user")
			return
		}
		if !auth.VerifyLoginPassword(user.LoginPassword, pwd) {
			log.Error("sub: invalid password", "user", name)
			c.String(200, "invalid user")
			return
		}
		username = name
		localUser = user
	}

	// Audit which credential resolved to which user. Emitted at debug level so
	// it is off by default and can be switched on only while diagnosing (e.g.
	// "the old token still works" reports). Tokens are proxy credentials, so
	// only a masked prefix is logged — enough to tell an old (reset) token apart
	// from the current one.
	log.Debug("[SubHandler] sub request authenticated",
		"user", username, "auth", authMethod, "token", maskToken(token),
		"target", parasMap["target"], "node", s.Name)

	nodes := handler.getHttpServer().GetTargetNodes(parasMap["target"])
	if nodes == nil {
		c.String(200, "no avaliable node")
		return
	}

	useSNI := parseUseSNI(parasMap["useSNI"])
	getSubReq := &proto.GetSubReq{
		ExcludeProtocols: excludeProtocols,
		UseSni:           useSNI,
		UserAgent:        formatHint,
		User:             &proto.User{Name: username},
	}

	rpcClient := client.NewEndNodeClient(nodes, handler.getHttpServer().GetLocalNode())
	succList, failedList, _ := rpcClient.ReqToMultiEndNodeServer(c.Request.Context(),
		client.GetSubReqType,
		getSubReq,
		handler.getHttpServer().GetClusterToken(),
	)

	if len(failedList) != 0 {
		log.Error("get sub failed", "err", joinFailedList(failedList),
			"user", parasMap["user"], "target", parasMap["target"])
	}

	// Each node returns *proto.GetSubRsp (with lossless SpecsJson + legacy Uris
	// fallback) or legacy []string in unit-test mocks.
	succNodes := []string{}
	for node := range succList {
		succNodes = append(succNodes, node)
	}
	sort.Strings(succNodes)

	var allSpecs []contracts.SubscriptionSpec
	for _, n := range succNodes {
		switch v := succList[n].(type) {
		case *proto.GetSubRsp:
			if specsJSON := v.GetSpecsJson(); len(specsJSON) > 0 {
				nodeSpecs := make([]contracts.SubscriptionSpec, 0, len(specsJSON))
				for i, raw := range specsJSON {
					var spec contracts.SubscriptionSpec
					if err := json.Unmarshal(raw, &spec); err != nil {
						log.Warn("[SubHandler] failed to unmarshal spec JSON",
							"node", n, "index", i, "err", err)
						continue
					}
					nodeSpecs = append(nodeSpecs, spec)
				}
				if len(nodeSpecs) == 0 && len(v.GetUris()) > 0 {
					nodeSpecs = subscription.URIsToSpecs(v.GetUris())
				}
				log.Info("[SubHandler] node specs", "node", n, "count", len(nodeSpecs))
				allSpecs = append(allSpecs, nodeSpecs...)
			} else {
				uris := v.GetUris()
				// Log only the count, never the URIs themselves: node share-links
				// embed UUIDs / passwords / SS PSKs in cleartext.
				log.Info("[SubHandler] node URIs", "node", n, "count", len(uris))
				allSpecs = append(allSpecs, subscription.URIsToSpecs(uris)...)
			}
		case []string:
			// Legacy / mock compatibility.
			log.Info("[SubHandler] node URIs", "node", n, "count", len(v))
			allSpecs = append(allSpecs, subscription.URIsToSpecs(v)...)
		case string:
			log.Warn("[SubHandler] node returned string (expected *proto.GetSubRsp or []string)", "node", n)
		default:
			log.Warn("[SubHandler] node returned unexpected type", "node", n, "type", fmt.Sprintf("%T", v))
		}
	}
	if !useSNI {
		for i := range allSpecs {
			allSpecs[i] = stripSpecSNI(allSpecs[i])
		}
	}
	log.Info("[SubHandler] total specs from cluster", "count", len(allSpecs))

	// 拉取外部扩展订阅（在 HTTP handler 层处理，不下沉到 RPC）
	var extURIs []string
	if len(extSubs) > 0 {
		var truncated bool
		extURIs, truncated = subscription.FetchAndMergeExtSubsWithContext(c.Request.Context(), extSubs)
		if truncated {
			log.Warn("ext_sub count exceeds limit, truncated", "count", len(extSubs), "max", subscription.MaxExtSubs)
		}
		log.Info("[SubHandler] total specs after merge", "count", len(allSpecs)+len(extURIs))
	}

	// 构建 ConvertOptions（仅 Clash 格式需要）
	var opts *subscription.ConvertOptions
	if isClashClient(formatHint) {
		opts = subscription.BuildConvertOptionsWithContext(
			c.Request.Context(),
			proxyGroups,
			ruleProviders,
			rules,
			parasMap["proxy_groups_url"],
			parasMap["rule_providers_url"],
			parasMap["rules_url"],
		)
		opts.TemplateURL = parasMap["template_url"]
	}

	result, err := subscription.ConvertSpecsWithExternalAndOptionsWithContext(c.Request.Context(), strings.ToLower(formatHint), allSpecs, extURIs, opts)
	if err != nil {
		log.Error("convert sub uri failed", "err", err)
		c.String(500, err.Error())
		return
	}

	// Subscription-Userinfo header (RFC-style: upload/download/total/expire).
	// Per-request override via ?sub_userinfo=true|false; empty falls back to the
	// node config (subscription.enable_userinfo_header). The extra GetProfile
	// fan-out only runs when the header is actually going to be sent.
	if shouldEmitSubUserInfo(parasMap["sub_userinfo"], handler.getHttpServer().enableSubUserInfoHeader) {
		format := resolveSubUserInfoFormat(parasMap["sub_userinfo_format"], handler.getHttpServer().subUserInfoHeaderFormat)
		handler.writeSubUserInfoHeader(c, username, localUser, nodes, format, isClashClient(formatHint))
	}

	c.String(200, result)
}

// writeSubUserInfoHeader populates the Subscription-Userinfo response header.
//
// upload/download are summed across all `nodes` via a parallel GetProfile RPC
// — this is the only field set we can meaningfully aggregate, since per-user
// traffic counters live on each end node.
//
// total (TrafficLimit) and expire (ExpiryTime) are read from the access node's
// local user record only. We deliberately do NOT aggregate these across nodes:
// the project has no global traffic-accounting layer today, so each node
// independently holds its own copy of a user's limits. Cluster sync only
// propagates user identity/credentials, not enforcement state. The access
// node's view is therefore one valid snapshot, but it may diverge from what
// other nodes record for the same user (e.g. if limits were updated on one
// node and have not yet been mirrored elsewhere) — the value reported here
// may not match the user's actual cluster-wide quota. Treat it as advisory.
func (handler *SubHandler) writeSubUserInfoHeader(c *gin.Context, username string, localUser *contracts.User, nodes []*cluster.Node, format string, clashClient bool) {
	var upload, download int64
	if len(nodes) > 0 {
		rpcClient := client.NewEndNodeClient(nodes, handler.getHttpServer().GetLocalNode())
		profileSucc, profileFailed, _ := rpcClient.ReqToMultiEndNodeServer(
			c.Request.Context(),
			client.GetProfileReqType,
			&proto.GetProfileReq{Username: username},
			handler.getHttpServer().GetClusterToken(),
		)
		if len(profileFailed) != 0 {
			log.Warn("sub: get profile partially failed; userinfo upload/download may be undercounted",
				"err", joinFailedList(profileFailed), "user", username)
		}
		for n, v := range profileSucc {
			rsp, ok := v.(*proto.GetProfileRsp)
			if !ok {
				log.Warn("sub: unexpected GetProfile response type", "node", n, "type", fmt.Sprintf("%T", v))
				continue
			}
			upload += rsp.GetUplink()
			download += rsp.GetDownlink()
		}
	}

	var (
		total      int64
		expireUnix int64
		expiryTime time.Time
	)
	if localUser != nil {
		total = localUser.TrafficLimit
		expiryTime = localUser.ExpiryTime
		if !expiryTime.IsZero() {
			expireUnix = expiryTime.Unix()
		}
	}

	vars := buildSubUserInfoVarMap(subUserInfoVars{
		Username:   username,
		Upload:     upload,
		Download:   download,
		Total:      total,
		ExpireUnix: expireUnix,
		ExpiryTime: expiryTime,
	})
	header := renderSubUserInfoFormat(format, vars)
	// Clash-family clients prefer the standardized `total` / `expire` fields
	// to be absent when unset, rather than carrying the `-1` sentinel that
	// other clients tolerate. Only the conventional field names are stripped;
	// custom keys in user-defined schemas are left intact.
	if clashClient {
		header = stripClashEmptyFields(header, total <= 0, expireUnix <= 0)
	}
	c.Header("Subscription-Userinfo", header)
}

// shouldEmitSubUserInfo decides whether to emit the Subscription-Userinfo
// header for a request.
//
// queryVal is the raw ?sub_userinfo= query value. Empty (the user did not
// specify it) means defer to the node config (configDefault). Otherwise
// "true"/"1" → enabled, "false"/"0" → disabled. Anything else falls back
// to configDefault — we do not surface a parse error to the client.
func shouldEmitSubUserInfo(queryVal string, configDefault bool) bool {
	switch strings.ToLower(strings.TrimSpace(queryVal)) {
	case "":
		return configDefault
	case "true", "1":
		return true
	case "false", "0":
		return false
	default:
		return configDefault
	}
}

func parseUseSNI(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "false", "0", "no":
		return false
	default:
		return true
	}
}

func stripSpecSNI(spec contracts.SubscriptionSpec) contracts.SubscriptionSpec {
	if spec.Extensions != nil {
		if sec, _ := spec.Extensions["security"].(string); strings.EqualFold(sec, "reality") {
			return spec
		}
		cloned := make(map[string]any, len(spec.Extensions))
		for k, v := range spec.Extensions {
			if k == "server_name" {
				continue
			}
			cloned[k] = v
		}
		spec.Extensions = cloned
	}
	if spec.URI != "" {
		if node, err := codec.Decode(spec.URI); err == nil {
			switch n := node.(type) {
			case *codec.VLessNode:
				if !strings.EqualFold(n.Security, "reality") && n.SNI != "" {
					n.SNI = ""
					spec.URI = n.Encode()
				}
			case *codec.VMessNode:
				if !strings.EqualFold(n.Security, "reality") && n.SNI != "" {
					n.SNI = ""
					spec.URI = n.Encode()
				}
			case *codec.TrojanNode:
				if !strings.EqualFold(n.Security, "reality") && n.SNI != "" {
					n.SNI = ""
					spec.URI = n.Encode()
				}
			case *codec.Hysteria2Node:
				if n.SNI != "" {
					n.SNI = ""
					spec.URI = n.Encode()
				}
			case *codec.TuicNode:
				if n.SNI != "" {
					n.SNI = ""
					spec.URI = n.Encode()
				}
			case *codec.AnyTLSNode:
				if n.SNI != "" {
					n.SNI = ""
					spec.URI = n.Encode()
				}
			case *codec.HTTPNode:
				if n.SNI != "" {
					n.SNI = ""
					spec.URI = n.Encode()
				}
			}
		}
	}
	return spec
}

// maskToken returns a log-safe form of an auth token: a short prefix that lets
// operators correlate requests (and tell a reset token apart from the current
// one) without writing the full credential to logs. Empty in → empty out.
func maskToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 8 {
		return "****"
	}
	return token[:8] + "..."
}

func (handler *SubHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *SubHandler) getRelativePath() string { return "/sub" }

func (handler *SubHandler) help() string {
	return `/sub
	获取订阅
	基础参数:
	  /sub?target={target}&user={user}&pwd={pwd}&exclude_protocols={exclude_protocols}&use_sni={use_sni}&fake={fake}
	  /sub?target={target}&token={token}
	  - token 支持用户常规 auth_token, 也支持通过 POST /api/sub/once 创建的单节点一次性令牌 (ott_..., 鉴权成功即刻销毁, 仅在签发节点有效)

	Subscription-Userinfo 响应头:
	  sub_userinfo=true|false (可选)
	  - 控制是否返回 Subscription-Userinfo
	  - 未指定时回退到节点配置 subscription.enable_userinfo_header (默认 true)
	  - upload/download 从 target 指定的所有节点聚合, total/expire 仅来自访问节点

	  sub_userinfo_format=<schema> (可选)
	  - 自定义 header 的内容,使用 ${var} 占位符,未知变量替换为空串
	  - 未指定时回退到节点配置 subscription.userinfo_header_format
	  - 节点配置也为空时使用内置默认:
	      upload=${upload}; download=${download}; total=${total}; expire=${expire}
	  - 支持的变量:
	      流量类:    upload, upload_kb, upload_mb, upload_gb, upload_auto
	                 download, download_kb, download_mb, download_gb, download_auto
	                 total,    total_kb,    total_mb,    total_gb,    total_auto
	                 (total <= 0 时, ${total} 渲染为 -1 表示 "无限制";
	                  单位变体不应用此哨兵)
	      时间类:    expire (unix; 无过期或非正值统一为 -1)
	                 expire_string (本地时区 "YYYY-MM-DD hh:mm:ss"; 无过期为 "never")
	      标识类:    username
	  - 进制 1024;_kb/_mb/_gb/_auto 数值最多 2 位小数,去尾 0;_auto 自动选单位 (<1KB 整数 B)
	  - Clash 客户端特例: 当 User-Agent / client 命中 "clash" 时, 渲染结果中标准字段
	    "total=-1" / "expire=-1" 整段会被剥离 (自定义键名不受影响)

	扩展订阅:
	  ext_sub=URL
	  - 可重复传多个（最多 10 个，超出部分会被截断）
	  - handler 拉取链接内容后解码（base64 或明文，按换行分割）
	  - 解码后的 URI 与集群订阅合并，统一转换输出
	  - 单个链接拉取失败不影响其他结果
	  - 示例: ext_sub=https://example.com/sub1&ext_sub=https://example.com/sub2

	客户端格式:
	  client=clash|surge|qv2ray (可选)
	  - client 有值时优先于 User-Agent
	  - client 未指定或为空时，回退到 User-Agent

	Clash/Mihomo 自定义配置:
	  template_url=URL (可选)
	  - 直接 GET 拉取原始 Clash/mihomo YAML 模板（不做 %s 替换，不注入 FakeSub，不做噪声清理）
	  - 必须为合法 YAML mapping，且至少包含 proxies、proxy-groups、rules 之一；自动剥离 dns 与 proxy-providers
	  - 显式传入 template_url 时为 fail-fast：拉取、解析或校验失败直接返回 500 + 错误文本，不会回退到 clash_template_urls 或内置极简模板
	  - 未传 template_url 时：依次尝试配置的 subscription.clash_template_urls，全部失败或未配置则回退到内置极简模板

	  处理流程:
	  1. 拉取模板（template_url 直连模板，或 clash_template_urls / 内置极简模板）
	  2. 注入当前用户的 proxies（直连模板允许省略顶层 proxies: 键）
	  3. 按模板语义补齐/填充静态空 group（mihomo-safe）
	  4. 再对用户传入的 proxy_group / rule_provider / rule 做 patch

	模板补齐逻辑:
	  - 仅回填静态空 proxy-group（proxies 为空且不含 include-all / include-all-proxies / include-all-providers / use）
	  - 非空组与 mihomo 动态组保持原样，完整保留 tolerance / strategy / lazy / icon / filter / exclude-filter 等扩展字段
	  - 静态空 Manual 填充为 [all proxies, DIRECT]；其他静态空组填充为 [all proxies]
	  - 若模板没有 Manual，则自动生成 Manual -> [all proxies, DIRECT]，并仅追加到其他非动态 proxy-group 中

	proxy_group 参数:
	  proxy_group=name:type:proxies[:inject_into_groups]
	  - 可重复传多个 proxy_group
	  - inject_into_groups 可选，支持逗号分隔多个目标 group
	  - 覆盖模板中已存在的 group 且未指定 inject_into_groups 时，保持模板原有引用拓扑不变（不移除旧引用、不向无关 group 注入）
	  - 显式指定 inject_into_groups 时，会先清理该 group 在其他含 proxies 字段 group 中的旧引用（不含 proxies 字段的动态组保持原样），再仅注入到指定目标（若指定目标均不存在或均为自定义组，则回退注入到所有其他非自定义、非动态 group）
	  - 新增模板中不存在的 group 且未指定 inject_into_groups 时，默认添加到所有其他非自定义、非动态 group（跳过 include-all / include-all-proxies / include-all-providers / use 动态组）
	  - 同一次请求新增的多个自定义 group 不会互相添加，避免循环依赖

	proxy_group 中 proxies 字段的取值规则（输出 mihomo 原生 include-all / filter）:
	  - all                -> 输出 include-all: true（覆盖同组中的正则 filter）
	  - DIRECT/REJECT/PASS/COMPATIBLE -> 写入 proxies 静态引用
	  - 其他已存在 group 名（不含当前组自身） -> 写入 proxies 静态引用
	  - 其他字符串（正则）    -> 输出 include-all: true 与 filter: <patterns joined by |>
	  - 空值                -> 等价于 all（输出 include-all: true）
	  - url / interval 仅在非空 / >0 时输出（select 组不再输出空 url 或 interval: 0）

	proxy_group 示例:
	  - Manual:select:all,DIRECT
	  - Manual:select::Proxy,Streaming     # 空 proxies 等价于 all
	  - HK:select:HK|TW|SG:Proxy
	  - Fallback:fallback:US,JP:Proxy,Streaming

	rule_provider 参数:
	  rule_provider=name:type:behavior:url
	  - 可重复传多个
	  - 示例: reject:http:domain:https://example.com/reject.yaml

	rule 参数:
	  rule=type,value,policy[,no-resolve] (或终结规则 rule=MATCH,policy)
	  - 可重复传多个
	  - 新增规则会优先插到模板原有 rules 前面
	  - policy 必须是已存在的 proxy-group 或内置策略，否则返回 5xx
	  - 示例:
	      rule=DOMAIN-SUFFIX,google.com,Manual
	      rule=IP-CIDR,192.168.0.0/16,DIRECT,no-resolve
	      rule=RULE-SET,reject,REJECT
	      rule=MATCH,DIRECT

	远程配置片段:
	  proxy_groups_url=URL
	  rule_providers_url=URL
	  rules_url=URL`
}
