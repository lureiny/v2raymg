package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lureiny/go-prompt"
	"github.com/lureiny/v2raymg/cmd/cli/client"
)

func InitPromptAndRegister() *prompt.Prompt {
	updateLocalNodeList()
	updateLocalUserList()
	updateLocalInboundList()
	m := prompt.NewPrompt(
		prompt.WithPromptPrefixOption(">>> "),
		prompt.WithSuggestNum(4),
		prompt.WithHelpMsg(),
		prompt.WithDefaultHandlerCallback(handlerCallback),
	)

	// --- Node ---
	m.RegisterHandler(listNode, "ListNode")

	m.RegisterHandler(getNodeBandwidth, "GetNodeBandwidth",
		prompt.WithSuggests([]prompt.Suggest{
			{Text: "name", Description: "target node name or node_id (not 'all')", Default: ""},
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(setNodeBandwidth, "SetNodeBandwidth",
		prompt.WithSuggests([]prompt.Suggest{
			{Text: "name", Description: "target node name, node_id, or 'all'", Default: ""},
			{Text: "upload_bps", Description: "node upload limit bytes/sec (0=unlimited, -1=skip)", Default: int64(-1)},
			{Text: "download_bps", Description: "node download limit bytes/sec (0=unlimited, -1=skip)", Default: int64(-1)},
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Cert ---
	m.RegisterHandler(listCert, "ListCert",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(applyCert, "ApplyCert",
		prompt.WithSuggests([]prompt.Suggest{
			targetSuggest,
			domainSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Inbound ---
	m.RegisterHandler(fastAddInboundCLI, "FastAddInbound",
		prompt.WithSuggests(fastAddInboundSuggestsWithBandwidth),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(addInbound, "AddInbound",
		prompt.WithSuggests([]prompt.Suggest{
			targetSuggest,
			boundRawStringSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(getInbound, "GetInbound",
		prompt.WithSuggests([]prompt.Suggest{
			targetSuggest,
			srcTagSuggest,
			getSuggestWithTemplate(
				containerSuggest,
				WihtDefault(""),
				WihtDescription("optional container filter: xray / snell / hysteria / mihomo / singbox / all (empty = all)"),
			),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(listInbounds, "ListInbounds",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(deleteInboundByName, "DeleteInboundByName",
		prompt.WithSuggests([]prompt.Suggest{
			targetSuggest,
			containerSuggest,
			tagSuggest,
			forceSuggest,
			deleteOutboundSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(setInboundGroups, "SetInboundGroups",
		prompt.WithSuggests([]prompt.Suggest{
			targetSuggest,
			containerSuggest,
			inboundNameSuggest,
			getSuggestWithTemplate(inboundGroupsSuggest, WihtDescription("comma-separated allowed user groups (non-empty overrides node.groups; empty inherits node.groups, fail-closed if node.groups empty in cluster)")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(setInboundBandwidth, "SetInboundBandwidth",
		prompt.WithSuggests([]prompt.Suggest{
			targetSuggest,
			containerSuggest,
			inboundNameSuggest,
			{Text: "upload_bps", Description: "inbound upload limit bytes/sec (0=unlimited, -1=skip)", Default: int64(-1)},
			{Text: "download_bps", Description: "inbound download limit bytes/sec (0=unlimited, -1=skip)", Default: int64(-1)},
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Outbound ---
	m.RegisterHandler(listOutbounds, "ListOutbounds",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
			getSuggestWithTemplate(
				containerSuggest,
				WihtDefault(""),
				WihtDescription("optional container filter: xray / mihomo / singbox / all (empty = all)"),
			),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(addOutbound, "AddOutbound",
		prompt.WithSuggests(outboundUpsertSuggests),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(updateOutbound, "UpdateOutbound",
		prompt.WithSuggests(outboundUpsertSuggests),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(deleteOutbound, "DeleteOutbound",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			getSuggestWithTemplate(
				containerSuggest,
				WihtDefault(""),
				WihtDescription("container type: xray / mihomo / singbox (required)"),
			),
			getSuggestWithTemplate(
				tagSuggest,
				WihtDefault(""),
				WihtDescription("outbound tag (required)"),
			),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Routing Rules ---
	m.RegisterHandler(listRoutingRules, "ListRoutingRules",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
			getSuggestWithTemplate(
				containerSuggest,
				WihtDefault(""),
				WihtDescription("optional container filter: xray / mihomo / singbox / all (empty = all)"),
			),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(addRoutingRule, "AddRoutingRule",
		prompt.WithSuggests(routingRuleUpsertSuggests),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(updateRoutingRule, "UpdateRoutingRule",
		prompt.WithSuggests(routingRuleUpsertSuggests),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(deleteRoutingRule, "DeleteRoutingRule",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			getSuggestWithTemplate(
				containerSuggest,
				WihtDefault(""),
				WihtDescription("container type: xray / mihomo / singbox (required)"),
			),
			getSuggestWithTemplate(
				tagSuggest,
				WihtDefault(""),
				WihtDescription("routing rule tag (required)"),
			),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(refreshRoutingRules, "RefreshRoutingRules",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			getSuggestWithTemplate(
				containerSuggest,
				WihtDefault(""),
				WihtDescription("optional container filter: xray / mihomo / singbox / all (empty = all)"),
			),
			getSuggestWithTemplate(
				tagSuggest,
				WihtDefault(""),
				WihtDescription("optional single routing rule tag to refresh"),
			),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Container ---
	m.RegisterHandler(listContainers, "ListContainers",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
			includeDisabledSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(setContainerEnabled, "SetContainerEnabled",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			getSuggestWithTemplate(
				containerSuggest,
				WihtDefault(""),
				WihtDescription("container type: xray / snell / hysteria / mihomo / singbox (required)"),
			),
			enabledSuggest,
			configJSONSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- User ---
	m.RegisterHandler(listUser, "ListUser",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(listAllUsers, "ListAllUsers",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(addUser, "AddUser",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			userNameSuggest,
			passwordSuggest,
			expireSuggest,
			ttlSuggest,
			{Text: "role", Description: "role: admin or normal", Default: ""},
			{Text: "group", Description: "user group for node and inbound visibility", Default: ""},
			{Text: "upload_bps", Description: "upload limit bytes/sec (0=unlimited)", Default: int64(0)},
			{Text: "download_bps", Description: "download limit bytes/sec (0=unlimited)", Default: int64(0)},
			{Text: "max_clients", Description: "max client IPs (0=unlimited)", Default: int(0)},
			{Text: "recycle_delay_sec", Description: "client recycle delay sec", Default: int(0)},
			{Text: "drain_sec", Description: "client drain sec", Default: int(0)},
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(updateUser, "UpdateUser",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			userNameSuggest,
			passwordSuggest,
			expireSuggest,
			ttlSuggest,
			{Text: "role", Description: "role: admin or normal (empty=no change)", Default: ""},
			{Text: "upload_bps", Description: "upload limit bytes/sec (0=no change)", Default: int64(0)},
			{Text: "download_bps", Description: "download limit bytes/sec (0=no change)", Default: int64(0)},
			{Text: "max_clients", Description: "max client IPs (0=no change)", Default: int(0)},
			{Text: "recycle_delay_sec", Description: "client recycle delay sec (0=no change)", Default: int(0)},
			{Text: "drain_sec", Description: "client drain sec (0=no change)", Default: int(0)},
			{Text: "group", Description: "user group for node and inbound visibility (empty=no change)", Default: ""},
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(deleteUser, "DeleteUsers",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			userNamesSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(resetUser, "ResetUser",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			userNameSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Stats & Misc ---
	m.RegisterHandler(updateProxy, "UpdateProxy",
		prompt.WithSuggests([]prompt.Suggest{
			targetSuggest,
			versionTagSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(setPingCheck, "SetPingCheck",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			enablePingCheckSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Port rotation (JWT auth via AuthMiddleware) ---
	m.RegisterHandler(rotateInboundPort, "RotateInboundPort",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			containerSuggest,
			{Text: "inbound", Description: "inbound tag", Default: ""},
			{Text: "port", Description: "new listen port (0 = auto)", Default: int(0)},
			getSuggestWithTemplate(userNameSuggest, WihtDefault("")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(rotateAllPorts, "RotateAllPorts",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			getSuggestWithTemplate(userNameSuggest, WihtDefault("")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- User role management (admin only) ---
	m.RegisterHandler(setUserRole, "SetUserRole",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			userNameSuggest,
			{Text: "role", Description: "role: admin or normal", Default: "normal"},
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Bandwidth / client limit management (admin only) ---
	m.RegisterHandler(setUserBandwidth, "SetUserBandwidth",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			userNameSuggest,
			{Text: "upload_bps", Description: "upload limit bytes/sec (0=unlimited, -1=skip)", Default: int64(-1)},
			{Text: "download_bps", Description: "download limit bytes/sec (0=unlimited, -1=skip)", Default: int64(-1)},
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	m.RegisterHandler(setUserClientLimit, "SetUserClientLimit",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			userNameSuggest,
			{Text: "max_clients", Description: "max unique client IPs (0=unlimited)", Default: int(0)},
			{Text: "recycle_delay_sec", Description: "idle slot recycle delay (-1=no change)", Default: int(-1)},
			{Text: "drain_sec", Description: "drain timeout after EOF (-1=no change)", Default: int(-1)},
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Status ---
	m.RegisterHandler(getStatus, "GetStatus",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Cert transfer ---
	m.RegisterHandler(transferCert, "TransferCert",
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			domainSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)

	// --- Session lifecycle (JWT only) ---
	m.RegisterHandler(changePassword, "ChangePassword",
		prompt.WithSuggests([]prompt.Suggest{
			oldPasswordSuggest,
			newPasswordSuggest,
		}),
	)
	m.RegisterHandler(logout, "Logout")
	m.RegisterHandler(profile, "Profile")

	return m
}

func handlerCallback(results []reflect.Value) {
	if len(results) == 0 {
		return
	}
	if results[0].Type().Implements(reflect.TypeOf((*error)(nil)).Elem()) {
		if !results[0].IsNil() {
			fmt.Printf("operation failed, err: %v\n", results[0])
			return
		}
	}
}

// ---- Node ----

func listNode() error {
	var err error = nil
	nodeMutex.Lock()
	defer nodeMutex.Unlock()
	localNodeList, err = client.ListNode(getHost(), getAuthToken())
	if err != nil {
		return err
	}
	for _, node := range localNodeList {
		fmt.Printf("%v\n", node)
	}
	return nil
}

// ---- Cert ----

func listCert(target string) error {
	certList, err := client.ListCert(getHost(), getAuthToken(), target)
	if err != nil {
		return err
	}
	for nodeName, certs := range certList {
		fmt.Printf("node[%s]:\n", nodeName)
		for _, cert := range certs {
			fmt.Printf("%v\n", cert)
		}
	}
	return nil
}

func applyCert(target, domain string) error {
	result, err := client.ApplyCert(getHost(), getAuthToken(), target, domain)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// ---- Inbound ----

var fastAddInboundSuggests = []prompt.Suggest{
	targetSuggest,
	tagSuggest,
	protocolSuggest,
	streamSuggest,
	domainSuggest,
	containerSuggest,
	securitySuggest,
	realityTargetSuggest,
	realityServerNamesSuggest,
	realityShortIDsSuggest,
	isXtlsSuggest,
	portSuggest,
	// Generic
	skipCertVerifySuggest,
	selfSignedSuggest,
	sniffingEnabledSuggest,
	// Shadowsocks plugin
	pluginSuggest,
	pluginModeSuggest,
	pluginHostSuggest,
	pluginPathSuggest,
	pluginPasswordSuggest,
	pluginVersionSuggest,
	pluginTLSSuggest,
	// Hysteria2
	obfsSuggest,
	obfsPasswordSuggest,
	upSuggest,
	downSuggest,
	masqueradeSuggest,
	ignoreClientBandwidthSuggest,
	// TUIC
	congestionControllerSuggest,
	udpRelayModeSuggest,
	zeroRTTHandshakeSuggest,
	heartbeatIntervalSuggest,
	disableSNISuggest,
	// AnyTLS
	paddingSchemeSuggest,
	idleSessionCheckIntervalSecondsSuggest,
	idleSessionTimeoutSecondsSuggest,
	minIdleSessionSuggest,
	// Chain & inbound group isolation
	inboundTypeSuggest,
	chainURISuggest,
	outboundTagSuggest,
	inboundGroupsSuggest,
	remarkSuggest,
	chainNodeSuggest,
	chainContainerSuggest,
	chainInboundSuggest,
	chainHostOverrideSuggest,
	// Explicit cert & extra params
	certFileSuggest,
	keyFileSuggest,
	extraParamsSuggest,
}

var fastAddInboundSuggestsWithBandwidth = append(
	append([]prompt.Suggest(nil), fastAddInboundSuggests...),
	prompt.Suggest{Text: "upload_bps", Description: "optional inbound upload limit bytes/sec (0=unlimited)", Default: int64(0)},
	prompt.Suggest{Text: "download_bps", Description: "optional inbound download limit bytes/sec (0=unlimited)", Default: int64(0)},
)

func fastAddInbound(
	target, tag, protocol, stream, domain, container, security,
	realityTarget, realityServerNames, realityShortIDs string,
	isXtls bool, port int,
	// Generic
	skipCertVerify, selfSigned, sniffingEnabled bool,
	// Shadowsocks plugin
	plugin, pluginMode, pluginHost, pluginPath, pluginPassword, pluginVersion string,
	pluginTLS bool,
	// Hysteria2
	obfs, obfsPassword, up, down, masquerade string,
	ignoreClientBandwidth bool,
	// TUIC
	congestionController, udpRelayMode string,
	zeroRTTHandshake bool,
	heartbeatInterval string,
	disableSNI bool,
	// AnyTLS
	paddingScheme string,
	idleSessionCheckIntervalSeconds, idleSessionTimeoutSeconds, minIdleSession int,
	// Chain & inbound group isolation
	inboundType, chainURI, outboundTag, inboundGroups, remark,
	chainNode, chainContainer, chainInbound, chainHostOverride,
	// Explicit cert & extra params
	certFile, keyFile, extraParamsJSON string,
) error {
	return fastAddInboundCLI(
		target, tag, protocol, stream, domain, container, security,
		realityTarget, realityServerNames, realityShortIDs,
		isXtls, port,
		skipCertVerify, selfSigned, sniffingEnabled,
		plugin, pluginMode, pluginHost, pluginPath, pluginPassword, pluginVersion,
		pluginTLS,
		obfs, obfsPassword, up, down, masquerade,
		ignoreClientBandwidth,
		congestionController, udpRelayMode,
		zeroRTTHandshake,
		heartbeatInterval,
		disableSNI,
		paddingScheme,
		idleSessionCheckIntervalSeconds, idleSessionTimeoutSeconds, minIdleSession,
		inboundType, chainURI, outboundTag, inboundGroups, remark,
		chainNode, chainContainer, chainInbound, chainHostOverride,
		certFile, keyFile, extraParamsJSON,
		0, 0,
	)
}

func fastAddInboundCLI(
	target, tag, protocol, stream, domain, container, security,
	realityTarget, realityServerNames, realityShortIDs string,
	isXtls bool, port int,
	// Generic
	skipCertVerify, selfSigned, sniffingEnabled bool,
	// Shadowsocks plugin
	plugin, pluginMode, pluginHost, pluginPath, pluginPassword, pluginVersion string,
	pluginTLS bool,
	// Hysteria2
	obfs, obfsPassword, up, down, masquerade string,
	ignoreClientBandwidth bool,
	// TUIC
	congestionController, udpRelayMode string,
	zeroRTTHandshake bool,
	heartbeatInterval string,
	disableSNI bool,
	// AnyTLS
	paddingScheme string,
	idleSessionCheckIntervalSeconds, idleSessionTimeoutSeconds, minIdleSession int,
	// Chain & inbound group isolation
	inboundType, chainURI, outboundTag, inboundGroups, remark,
	chainNode, chainContainer, chainInbound, chainHostOverride,
	// Explicit cert & extra params
	certFile, keyFile, extraParamsJSON string,
	// Per-inbound aggregate bandwidth limits
	uploadBps, downloadBps int64,
) error {
	if uploadBps < 0 || downloadBps < 0 {
		return fmt.Errorf("upload_bps and download_bps must be >= 0")
	}
	hasChainTarget := strings.TrimSpace(chainNode) != "" ||
		strings.TrimSpace(chainContainer) != "" ||
		strings.TrimSpace(chainInbound) != "" ||
		strings.TrimSpace(chainHostOverride) != ""
	trimmedChainURI := strings.TrimSpace(chainURI)
	trimmedOutboundTag := strings.TrimSpace(outboundTag)
	chainSourceCount := 0
	if trimmedChainURI != "" {
		chainSourceCount++
	}
	if trimmedOutboundTag != "" {
		chainSourceCount++
	}
	if hasChainTarget {
		chainSourceCount++
	}
	if chainSourceCount > 1 {
		return fmt.Errorf("chain_uri, outbound_tag, and -chain_node/-chain_container/-chain_inbound/-chain_host_override are mutually exclusive")
	}
	var chainTarget *client.ChainTargetSpec
	if hasChainTarget {
		chainTarget = &client.ChainTargetSpec{
			Node:         strings.TrimSpace(chainNode),
			Container:    strings.TrimSpace(chainContainer),
			Inbound:      strings.TrimSpace(chainInbound),
			HostOverride: strings.TrimSpace(chainHostOverride),
		}
	}

	extraParams, err := parseExtraParamsJSON(extraParamsJSON)
	if err != nil {
		return err
	}
	cf := strings.TrimSpace(certFile)
	kf := strings.TrimSpace(keyFile)
	if (cf != "") != (kf != "") {
		return fmt.Errorf("cert_file and key_file must both be provided")
	}
	if cf != "" && kf != "" {
		if extraParams == nil {
			extraParams = make(map[string]string, 2)
		}
		if _, exists := extraParams["cert_file"]; !exists {
			extraParams["cert_file"] = cf
		}
		if _, exists := extraParams["key_file"]; !exists {
			extraParams["key_file"] = kf
		}
	}

	hasExplicitCert := hasFastAddExplicitCert(cf, kf, extraParams)
	isSelfSigned := selfSigned || isTruthyFlag(extraParams["self_signed"])
	secLower := strings.ToLower(strings.TrimSpace(security))
	protoLower := strings.ToLower(strings.TrimSpace(protocol))
	needsTLS := secLower == "tls" || secLower == "xtls" ||
		(secLower == "" && !isXtls && protoLower != "shadowsocks" && protoLower != "ss" && protoLower != "socks5" && protoLower != "http" && protoLower != "snell")

	node := getNode(target)
	if domain == "" && needsTLS && !isSelfSigned && !hasExplicitCert && node != nil {
		if host := strings.TrimSpace(node.GetHost()); host != "" && net.ParseIP(host) == nil {
			domain = host
		}
	}
	isChain := strings.EqualFold(strings.TrimSpace(inboundType), "chain") || trimmedChainURI != "" || trimmedOutboundTag != "" || hasChainTarget
	if tag == "" && !isChain {
		protoPrefix := protoLower
		if protoPrefix == "" {
			protoPrefix = "vless"
		}
		h := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
		tag = fmt.Sprintf("%s-%s", protoPrefix, hex.EncodeToString(h[:])[:8])
	}
	if port == 0 {
		rand.Seed(time.Now().UnixNano())
		port = 10000 + rand.Intn(40000)
	}

	// Parse comma-separated Reality params & groups
	serverNames := parseCSVStrings(realityServerNames)
	shortIDs := parseCSVStrings(realityShortIDs)
	parsedGroups := parseCSVStrings(inboundGroups)

	result, err := client.FastAddInbound(getHost(), getAuthToken(), &client.FastAddInboundRequest{
		Target:                          target,
		Tag:                             tag,
		Protocol:                        protocol,
		Stream:                          stream,
		Domain:                          domain,
		IsXtls:                          isXtls,
		Port:                            port,
		Container:                       container,
		Security:                        security,
		RealityTarget:                   realityTarget,
		RealityServerNames:              serverNames,
		RealityShortIDs:                 shortIDs,
		SkipCertVerify:                  skipCertVerify,
		SelfSigned:                      selfSigned,
		SniffingEnabled:                 sniffingEnabled,
		CertFile:                        cf,
		KeyFile:                         kf,
		ExtraParams:                     extraParams,
		Plugin:                          plugin,
		PluginMode:                      pluginMode,
		PluginHost:                      pluginHost,
		PluginPath:                      pluginPath,
		PluginPassword:                  pluginPassword,
		PluginVersion:                   pluginVersion,
		PluginTLS:                       pluginTLS,
		Obfs:                            obfs,
		ObfsPassword:                    obfsPassword,
		Up:                              up,
		Down:                            down,
		Masquerade:                      masquerade,
		IgnoreClientBandwidth:           ignoreClientBandwidth,
		CongestionController:            congestionController,
		UDPRelayMode:                    udpRelayMode,
		ZeroRTTHandshake:                zeroRTTHandshake,
		HeartbeatInterval:               heartbeatInterval,
		DisableSNI:                      disableSNI,
		PaddingScheme:                   paddingScheme,
		IdleSessionCheckIntervalSeconds: idleSessionCheckIntervalSeconds,
		IdleSessionTimeoutSeconds:       idleSessionTimeoutSeconds,
		MinIdleSession:                  minIdleSession,
		InboundType:                     inboundType,
		ChainURI:                        trimmedChainURI,
		ChainTarget:                     chainTarget,
		OutboundTag:                     trimmedOutboundTag,
		Groups:                          parsedGroups,
		Remark:                          remark,
		UploadBps:                       uploadBps,
		DownloadBps:                     downloadBps,
	})
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func parseExtraParamsJSON(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var rawMap map[string]any
	if err := json.Unmarshal([]byte(trimmed), &rawMap); err != nil {
		return nil, fmt.Errorf("invalid extra_params JSON: %w", err)
	}
	if rawMap == nil {
		return nil, fmt.Errorf("extra_params must be a JSON object")
	}
	out := make(map[string]string, len(rawMap))
	for k, v := range rawMap {
		if v == nil {
			return nil, fmt.Errorf("extra_params[%q] cannot be null", k)
		}
		switch tv := v.(type) {
		case string:
			out[k] = tv
		default:
			out[k] = fmt.Sprintf("%v", tv)
		}
	}
	return out, nil
}

func hasFastAddExplicitCert(certFile, keyFile string, extra map[string]string) bool {
	if certFile != "" || keyFile != "" {
		return true
	}
	for _, k := range []string{"cert_file", "certificateFile", "key_file", "keyFile", "certificate", "key"} {
		if strings.TrimSpace(extra[k]) != "" {
			return true
		}
	}
	return false
}

func isTruthyFlag(v string) bool {
	trimmed := strings.TrimSpace(v)
	return strings.EqualFold(trimmed, "true") || trimmed == "1"
}

func addInbound(target, boundRawString string) error {
	result, err := client.AddInBound(getHost(), getAuthToken(), target, boundRawString)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func getInbound(target, srcTag, container string) error {
	result, err := client.GetInBound(getHost(), getAuthToken(), target, srcTag, container)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func listInbounds(target string) error {
	result, err := client.ListInboundsStructured(getHost(), getAuthToken(), target)
	if err != nil {
		return err
	}
	for node, inbounds := range result {
		fmt.Printf("%s :\n", node)
		for _, inb := range inbounds {
			line := fmt.Sprintf("  [%s] %s", inb.GetContainer(), inb.GetName())
			if it := inb.GetInboundType(); it != "" {
				line += fmt.Sprintf(" type=%s", it)
			}
			if inb.GetOutboundTag() != "" {
				line += fmt.Sprintf(" outbound=%s", inb.GetOutboundTag())
			}
			if inb.GetChainProtocol() != "" || inb.GetChainTarget() != "" {
				line += fmt.Sprintf(" chain=%s://%s", inb.GetChainProtocol(), inb.GetChainTarget())
			}
			if len(inb.GetGroups()) > 0 {
				line += fmt.Sprintf(" groups=%v", inb.GetGroups())
			}
			if inb.GetUploadBps() > 0 || inb.GetDownloadBps() > 0 {
				line += fmt.Sprintf(" bandwidth=up:%d/down:%d", inb.GetUploadBps(), inb.GetDownloadBps())
			}
			if inb.GetRemark() != "" {
				line += fmt.Sprintf(" remark=%q", inb.GetRemark())
			}
			if ref := inb.GetChainRef(); ref != nil {
				line += fmt.Sprintf(" chain_ref=%s:%s/%s(%s)", ref.GetExitNodeName(), ref.GetExitContainer(), ref.GetExitInboundTag(), ref.GetRelayId())
			}
			fmt.Println(line)
		}
	}
	return nil
}

func deleteInboundByName(target, containerType, name string, force, deleteOutbound bool) error {
	result, err := client.DeleteInboundByName(getHost(), getAuthToken(), target, containerType, name, force, deleteOutbound)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func setInboundGroups(target, containerType, name, inboundGroups string) error {
	groups := parseCSVStrings(inboundGroups)
	if groups == nil {
		groups = []string{}
	}
	result, err := client.SetInboundGroups(getHost(), getAuthToken(), target, containerType, name, groups)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func getNodeBandwidth(name string) error {
	result, err := client.GetNodeBandwidth(getHost(), getAuthToken(), name)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func setNodeBandwidth(name string, uploadBps, downloadBps int64) error {
	if uploadBps < -1 || downloadBps < -1 {
		return fmt.Errorf("bandwidth values must be >= 0 (set limit) or -1 (skip)")
	}
	var up, down *int64
	if uploadBps >= 0 {
		up = &uploadBps
	}
	if downloadBps >= 0 {
		down = &downloadBps
	}
	if up == nil && down == nil {
		return fmt.Errorf("at least one of upload_bps or download_bps must be specified (>= 0)")
	}
	result, err := client.SetNodeBandwidth(getHost(), getAuthToken(), name, up, down)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func setInboundBandwidth(target, containerType, name string, uploadBps, downloadBps int64) error {
	if uploadBps < -1 || downloadBps < -1 {
		return fmt.Errorf("bandwidth values must be >= 0 (set limit) or -1 (skip)")
	}
	var up, down *int64
	if uploadBps >= 0 {
		up = &uploadBps
	}
	if downloadBps >= 0 {
		down = &downloadBps
	}
	if up == nil && down == nil {
		return fmt.Errorf("at least one of upload_bps or download_bps must be specified (>= 0)")
	}
	result, err := client.SetInboundBandwidth(getHost(), getAuthToken(), target, containerType, name, up, down)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func parseCSVStrings(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ---- Outbound ----

var outboundUpsertSuggests = []prompt.Suggest{
	getSuggestWithTemplate(targetSuggest, WihtDefault("")),
	getSuggestWithTemplate(
		containerSuggest,
		WihtDefault(""),
		WihtDescription("container type: xray / mihomo / singbox (required)"),
	),
	getSuggestWithTemplate(
		tagSuggest,
		WihtDefault(""),
		WihtDescription("outbound tag (required)"),
	),
	outboundURISuggest,
	getSuggestWithTemplate(remarkSuggest, WihtDefault(""), WihtDescription("optional outbound remark")),
	chainNodeSuggest,
	chainNodeIDSuggest,
	chainContainerSuggest,
	chainInboundSuggest,
	chainHostOverrideSuggest,
}

func buildOutboundRequest(
	target, container, tag, uri, remark,
	chainNode, chainNodeID, chainContainer, chainInbound, chainHostOverride string,
) (*client.OutboundRequest, error) {
	ct := strings.TrimSpace(container)
	if ct == "" {
		return nil, fmt.Errorf("container is required")
	}
	trimmedTag := strings.TrimSpace(tag)
	if trimmedTag == "" {
		return nil, fmt.Errorf("tag is required")
	}
	trimmedURI := strings.TrimSpace(uri)
	trimmedNode := strings.TrimSpace(chainNode)
	trimmedNodeID := strings.TrimSpace(chainNodeID)
	trimmedChainContainer := strings.TrimSpace(chainContainer)
	trimmedChainInbound := strings.TrimSpace(chainInbound)
	trimmedHostOverride := strings.TrimSpace(chainHostOverride)
	hasChainTarget := trimmedNode != "" ||
		trimmedNodeID != "" ||
		trimmedChainContainer != "" ||
		trimmedChainInbound != "" ||
		trimmedHostOverride != ""
	if trimmedURI != "" && hasChainTarget {
		return nil, fmt.Errorf("uri and -chain_node/-chain_node_id/-chain_container/-chain_inbound/-chain_host_override are mutually exclusive")
	}
	if trimmedURI == "" && !hasChainTarget {
		return nil, fmt.Errorf("either uri or chain_target (-chain_node/-chain_node_id/-chain_container/-chain_inbound) is required")
	}
	var chainTarget *client.ChainTargetPayload
	if hasChainTarget {
		chainTarget = &client.ChainTargetPayload{
			Node:         trimmedNode,
			NodeID:       trimmedNodeID,
			Container:    trimmedChainContainer,
			Inbound:      trimmedChainInbound,
			HostOverride: trimmedHostOverride,
		}
	}
	return &client.OutboundRequest{
		Target:      strings.TrimSpace(target),
		Container:   ct,
		Tag:         trimmedTag,
		URI:         trimmedURI,
		ChainTarget: chainTarget,
		Remark:      strings.TrimSpace(remark),
	}, nil
}

func listOutbounds(target, container string) error {
	result, err := client.ListOutbounds(getHost(), getAuthToken(), target, container)
	if err != nil {
		return err
	}

	var data struct {
		Nodes map[string][]struct {
			Tag       string `json:"tag"`
			Container string `json:"container"`
			Protocol  string `json:"protocol"`
			Target    string `json:"target"`
			Remark    string `json:"remark"`
			ManagedBy string `json:"managed_by"`
			ChainRef  *struct {
				ExitNodeID     string `json:"exit_node_id"`
				ExitNodeName   string `json:"exit_node_name"`
				ExitContainer  string `json:"exit_container"`
				ExitInboundTag string `json:"exit_inbound_tag"`
				RelayID        string `json:"relay_id"`
			} `json:"chain_ref"`
			CreatedAt int64 `json:"created_at"`
			UpdatedAt int64 `json:"updated_at"`
		} `json:"nodes"`
		Failed map[string]string `json:"failed"`
	}
	if err := json.Unmarshal([]byte(result), &data); err != nil || (data.Nodes == nil && data.Failed == nil) {
		fmt.Println(result)
		return nil
	}

	nodeNames := make([]string, 0, len(data.Nodes))
	for name := range data.Nodes {
		nodeNames = append(nodeNames, name)
	}
	sort.Strings(nodeNames)

	for _, node := range nodeNames {
		fmt.Printf("=== %s ===\n", node)
		for _, ob := range data.Nodes[node] {
			line := fmt.Sprintf("  [%s] %s protocol=%s target=%s", ob.Container, ob.Tag, ob.Protocol, ob.Target)
			if ob.Remark != "" {
				line += fmt.Sprintf(" remark=%q", ob.Remark)
			}
			if ob.ManagedBy != "" {
				line += fmt.Sprintf(" managed_by=%s", ob.ManagedBy)
			}
			if ob.ChainRef != nil {
				exitNode := ob.ChainRef.ExitNodeName
				if exitNode == "" {
					exitNode = ob.ChainRef.ExitNodeID
				}
				line += fmt.Sprintf(" chain_ref=%s:%s/%s(%s)", exitNode, ob.ChainRef.ExitContainer, ob.ChainRef.ExitInboundTag, ob.ChainRef.RelayID)
			}
			fmt.Println(line)
		}
	}

	if len(data.Failed) > 0 {
		failedNames := make([]string, 0, len(data.Failed))
		for name := range data.Failed {
			failedNames = append(failedNames, name)
		}
		sort.Strings(failedNames)
		fmt.Println("=== Failed Nodes ===")
		for _, name := range failedNames {
			fmt.Printf("  %s: %s\n", name, data.Failed[name])
		}
	}
	return nil
}

func addOutbound(
	target, container, tag, uri, remark,
	chainNode, chainNodeID, chainContainer, chainInbound, chainHostOverride string,
) error {
	req, err := buildOutboundRequest(target, container, tag, uri, remark, chainNode, chainNodeID, chainContainer, chainInbound, chainHostOverride)
	if err != nil {
		return err
	}
	result, err := client.AddOutbound(getHost(), getAuthToken(), req)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func updateOutbound(
	target, container, tag, uri, remark,
	chainNode, chainNodeID, chainContainer, chainInbound, chainHostOverride string,
) error {
	req, err := buildOutboundRequest(target, container, tag, uri, remark, chainNode, chainNodeID, chainContainer, chainInbound, chainHostOverride)
	if err != nil {
		return err
	}
	result, err := client.UpdateOutbound(getHost(), getAuthToken(), req)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func deleteOutbound(target, container, tag string) error {
	ct := strings.TrimSpace(container)
	if ct == "" {
		return fmt.Errorf("container is required")
	}
	trimmedTag := strings.TrimSpace(tag)
	if trimmedTag == "" {
		return fmt.Errorf("tag is required")
	}
	result, err := client.DeleteOutbound(getHost(), getAuthToken(), target, ct, trimmedTag)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// ---- Routing Rules ----

var routingRuleUpsertSuggests = []prompt.Suggest{
	getSuggestWithTemplate(targetSuggest, WihtDefault("")),
	getSuggestWithTemplate(
		containerSuggest,
		WihtDefault(""),
		WihtDescription("container type: xray / mihomo / singbox (required)"),
	),
	getSuggestWithTemplate(
		tagSuggest,
		WihtDefault(""),
		WihtDescription("routing rule tag (required)"),
	),
	getSuggestWithTemplate(
		outboundTagSuggest,
		WihtDefault(""),
		WihtDescription("routing target: direct / block / existing named outbound tag (required)"),
	),
	routingPrioritySuggest,
	getSuggestWithTemplate(
		enabledSuggest,
		WihtDefault(""),
		WihtDescription("enable rule: true | false (default true)"),
	),
	routingInboundsSuggest,
	routingDomainSuggest,
	routingDomainSuffixSuggest,
	routingDomainKeywordSuggest,
	routingIPCIDRSuggest,
	routingPortsSuggest,
	routingNetworkSuggest,
	routingRemoteURLSuggest,
	getSuggestWithTemplate(remarkSuggest, WihtDefault(""), WihtDescription("optional routing rule remark")),
}

func buildRoutingRuleRequest(
	target, container, tag, outboundTag string,
	priority int,
	enabledRaw, inbounds, domain, domainSuffix, domainKeyword, ipCIDR, ports, network, remoteURL, remark string,
) (*client.RoutingRuleRequest, error) {
	ct := strings.TrimSpace(container)
	if ct == "" {
		return nil, fmt.Errorf("container is required")
	}
	trimmedTag := strings.TrimSpace(tag)
	if trimmedTag == "" {
		return nil, fmt.Errorf("tag is required")
	}
	trimmedOutbound := strings.TrimSpace(outboundTag)
	if trimmedOutbound == "" {
		return nil, fmt.Errorf("outbound_tag is required")
	}
	enabled := true
	if trimmedEnabled := strings.TrimSpace(enabledRaw); trimmedEnabled != "" {
		parsed, err := strconv.ParseBool(trimmedEnabled)
		if err != nil {
			return nil, fmt.Errorf("invalid enabled value %q: must be true or false", enabledRaw)
		}
		enabled = parsed
	}
	prio := int32(priority)
	return &client.RoutingRuleRequest{
		Target:        strings.TrimSpace(target),
		Container:     ct,
		Tag:           trimmedTag,
		Priority:      &prio,
		Enabled:       &enabled,
		OutboundTag:   trimmedOutbound,
		Inbounds:      parseCSVStrings(inbounds),
		Domain:        parseCSVStrings(domain),
		DomainSuffix:  parseCSVStrings(domainSuffix),
		DomainKeyword: parseCSVStrings(domainKeyword),
		IPCIDR:        parseCSVStrings(ipCIDR),
		Ports:         parseCSVStrings(ports),
		Network:       strings.TrimSpace(network),
		RemoteURL:     strings.TrimSpace(remoteURL),
		Remark:        strings.TrimSpace(remark),
	}, nil
}

func listRoutingRules(target, container string) error {
	result, err := client.ListRoutingRules(getHost(), getAuthToken(), target, container)
	if err != nil {
		return err
	}

	var data struct {
		Nodes map[string][]struct {
			Tag              string   `json:"tag"`
			Container        string   `json:"container"`
			Priority         int32    `json:"priority"`
			Enabled          bool     `json:"enabled"`
			OutboundTag      string   `json:"outbound_tag"`
			Inbounds         []string `json:"inbounds"`
			Network          string   `json:"network"`
			RemoteURL        string   `json:"remote_url"`
			RemoteEntryCount int32    `json:"remote_entry_count"`
			RemoteLastError  string   `json:"remote_last_error"`
			Remark           string   `json:"remark"`
		} `json:"nodes"`
		Failed map[string]string `json:"failed"`
	}
	if err := json.Unmarshal([]byte(result), &data); err != nil || (data.Nodes == nil && data.Failed == nil) {
		fmt.Println(result)
		return nil
	}

	nodeNames := make([]string, 0, len(data.Nodes))
	for name := range data.Nodes {
		nodeNames = append(nodeNames, name)
	}
	sort.Strings(nodeNames)

	for _, node := range nodeNames {
		fmt.Printf("=== %s ===\n", node)
		for _, r := range data.Nodes[node] {
			line := fmt.Sprintf("  [%s] %s priority=%d enabled=%t target=%s", r.Container, r.Tag, r.Priority, r.Enabled, r.OutboundTag)
			if len(r.Inbounds) > 0 {
				line += fmt.Sprintf(" inbounds=%v", r.Inbounds)
			}
			if r.Network != "" {
				line += fmt.Sprintf(" network=%s", r.Network)
			}
			if r.RemoteURL != "" {
				line += fmt.Sprintf(" remote=%s entries=%d", r.RemoteURL, r.RemoteEntryCount)
			}
			if r.RemoteLastError != "" {
				line += fmt.Sprintf(" remote_err=%q", r.RemoteLastError)
			}
			if r.Remark != "" {
				line += fmt.Sprintf(" remark=%q", r.Remark)
			}
			fmt.Println(line)
		}
	}

	if len(data.Failed) > 0 {
		failedNames := make([]string, 0, len(data.Failed))
		for name := range data.Failed {
			failedNames = append(failedNames, name)
		}
		sort.Strings(failedNames)
		fmt.Println("=== Failed Nodes ===")
		for _, name := range failedNames {
			fmt.Printf("  %s: %s\n", name, data.Failed[name])
		}
	}
	return nil
}

func addRoutingRule(
	target, container, tag, outboundTag string,
	priority int,
	enabledRaw, inbounds, domain, domainSuffix, domainKeyword, ipCIDR, ports, network, remoteURL, remark string,
) error {
	req, err := buildRoutingRuleRequest(target, container, tag, outboundTag, priority, enabledRaw, inbounds, domain, domainSuffix, domainKeyword, ipCIDR, ports, network, remoteURL, remark)
	if err != nil {
		return err
	}
	result, err := client.AddRoutingRule(getHost(), getAuthToken(), req)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func updateRoutingRule(
	target, container, tag, outboundTag string,
	priority int,
	enabledRaw, inbounds, domain, domainSuffix, domainKeyword, ipCIDR, ports, network, remoteURL, remark string,
) error {
	req, err := buildRoutingRuleRequest(target, container, tag, outboundTag, priority, enabledRaw, inbounds, domain, domainSuffix, domainKeyword, ipCIDR, ports, network, remoteURL, remark)
	if err != nil {
		return err
	}
	result, err := client.UpdateRoutingRule(getHost(), getAuthToken(), req)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func deleteRoutingRule(target, container, tag string) error {
	ct := strings.TrimSpace(container)
	if ct == "" {
		return fmt.Errorf("container is required")
	}
	trimmedTag := strings.TrimSpace(tag)
	if trimmedTag == "" {
		return fmt.Errorf("tag is required")
	}
	result, err := client.DeleteRoutingRule(getHost(), getAuthToken(), target, ct, trimmedTag)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func refreshRoutingRules(target, container, tag string) error {
	result, err := client.RefreshRoutingRules(getHost(), getAuthToken(), target, container, tag)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// ---- Container ----

func listContainers(target string, includeDisabled bool) error {
	result, err := client.ListContainers(getHost(), getAuthToken(), target, includeDisabled)
	if err != nil {
		return err
	}

	var data struct {
		Nodes   map[string][]string `json:"nodes"`
		Failed  map[string]string   `json:"failed"`
		Details map[string][]struct {
			Type          string `json:"type"`
			SupportsChain bool   `json:"supports_chain"`
			Enabled       bool   `json:"enabled"`
			State         string `json:"state"`
			Version       string `json:"version"`
			Source        string `json:"source"`
		} `json:"details"`
	}
	if err := json.Unmarshal([]byte(result), &data); err != nil || (data.Nodes == nil && data.Details == nil && data.Failed == nil) {
		fmt.Println(result)
		return nil
	}

	nodeNames := make([]string, 0, len(data.Nodes))
	seen := make(map[string]bool, len(data.Nodes))
	for name := range data.Nodes {
		nodeNames = append(nodeNames, name)
		seen[name] = true
	}
	for name := range data.Details {
		if !seen[name] {
			nodeNames = append(nodeNames, name)
			seen[name] = true
		}
	}
	sort.Strings(nodeNames)

	for _, node := range nodeNames {
		fmt.Printf("=== %s ===\n", node)
		if details := data.Details[node]; len(details) > 0 {
			for _, d := range details {
				line := fmt.Sprintf("  %-10s enabled=%-5t supports_chain=%-5t", d.Type, d.Enabled, d.SupportsChain)
				if d.State != "" {
					line += fmt.Sprintf(" state=%s", d.State)
				}
				if d.Version != "" {
					line += fmt.Sprintf(" version=%s", d.Version)
				}
				if d.Source != "" {
					line += fmt.Sprintf(" source=%s", d.Source)
				}
				fmt.Println(line)
			}
			continue
		}
		fmt.Printf("  containers=%v\n", data.Nodes[node])
	}

	if len(data.Failed) > 0 {
		failedNames := make([]string, 0, len(data.Failed))
		for name := range data.Failed {
			failedNames = append(failedNames, name)
		}
		sort.Strings(failedNames)
		fmt.Println("=== Failed Nodes ===")
		for _, name := range failedNames {
			fmt.Printf("  %s: %s\n", name, data.Failed[name])
		}
	}
	return nil
}

func setContainerEnabled(target, containerType, enabledRaw, configJSON string) error {
	ct := strings.TrimSpace(containerType)
	if ct == "" {
		return fmt.Errorf("container type is required")
	}

	enabledStr := strings.TrimSpace(enabledRaw)
	if enabledStr == "" {
		return fmt.Errorf("enabled is required (true or false)")
	}
	enabled, err := strconv.ParseBool(enabledStr)
	if err != nil {
		return fmt.Errorf("invalid enabled value %q: must be true or false", enabledRaw)
	}

	var cfg map[string]any
	if trimmedCfg := strings.TrimSpace(configJSON); trimmedCfg != "" {
		if err := json.Unmarshal([]byte(trimmedCfg), &cfg); err != nil {
			return fmt.Errorf("invalid config JSON: %w", err)
		}
		if cfg == nil {
			return fmt.Errorf("config must be a JSON object")
		}
		if !enabled && len(cfg) > 0 {
			return fmt.Errorf("config is only supported when enabled is true")
		}
	}

	result, err := client.SetContainerEnabled(getHost(), getAuthToken(), target, ct, enabled, cfg)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// ---- User ----

func addUser(target, userName, password string, expire, ttl int,
	role, group string, uploadBps, downloadBps int64, maxClients, recycleDelaySec, drainSec int) error {
	result, err := client.AddUser(getHost(), getAuthToken(), target, userName, password, expire, ttl,
		role, group, uploadBps, downloadBps, maxClients, recycleDelaySec, drainSec)
	if err != nil {
		return err
	}
	fmt.Printf("add user[%v] with result: %v\n", userName, result)
	return nil
}

func updateUser(target, userName, password string, expire, ttl int,
	role string, uploadBps, downloadBps int64, maxClients, recycleDelaySec, drainSec int, group string) error {
	result, err := client.UpdateUser(getHost(), getAuthToken(), target, userName, password, expire, ttl,
		role, uploadBps, downloadBps, maxClients, recycleDelaySec, drainSec, group)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func deleteUser(target, userNames string) error {
	users := strings.Split(userNames, ",")
	for _, user := range users {
		result, err := client.DeleteUser(getHost(), getAuthToken(), target, user)
		if err != nil {
			fmt.Printf("delete user[%s] fail > %v\n", user, err)
		} else {
			fmt.Printf("delete user[%s] succ: %v\n", user, result)
		}
	}
	return nil
}

func resetUser(target, userName string) error {
	result, err := client.ResetUser(getHost(), getAuthToken(), target, userName)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func listUser(target string) error {
	result, err := client.ListUser(getHost(), getAuthToken(), target)
	if err != nil {
		return err
	}
	userMutex.Lock()
	defer userMutex.Unlock()
	for node, users := range result {
		localUserList[node] = users
		fmt.Printf("=== %s ===\n", node)
		for _, u := range users {
			expireStr := "never"
			if u.GetExpireTime() > 0 {
				expireStr = time.Unix(u.GetExpireTime(), 0).Format("2006-01-02 15:04:05")
			}
			fmt.Printf("  %-16s role=%-8s group=%-10s expire=%s\n", u.GetName(), u.GetRole(), u.GetGroup(), expireStr)
			fmt.Printf("    auth_token=%s\n", u.GetAuthToken())
			fmt.Printf("    traffic   up=%-12d down=%-12d\n", u.GetUplink(), u.GetDownlink())
			fmt.Printf("    bandwidth upload_bps=%-10d download_bps=%-10d\n", u.GetUploadBps(), u.GetDownloadBps())
			fmt.Printf("    clients   max=%-4d recycle_delay=%ds drain=%ds\n",
				u.GetMaxClients(), u.GetClientRecycleDelaySec(), u.GetClientDrainSec())
		}
	}
	return nil
}

func listAllUsers(target string) error {
	result, err := client.ListAllUsers(getHost(), getAuthToken(), target)
	if err != nil {
		return err
	}
	for node, users := range result {
		fmt.Printf("=== %s ===\n", node)
		for _, u := range users {
			expireStr := "never"
			if u.GetExpireTime() > 0 {
				expireStr = time.Unix(u.GetExpireTime(), 0).Format("2006-01-02 15:04:05")
			}
			fmt.Printf("  %-16s role=%-8s group=%-10s expire=%s\n", u.GetName(), u.GetRole(), u.GetGroup(), expireStr)
			fmt.Printf("    auth_token=%s\n", u.GetAuthToken())
			fmt.Printf("    traffic   up=%-12d down=%-12d\n", u.GetUplink(), u.GetDownlink())
			fmt.Printf("    bandwidth upload_bps=%-10d download_bps=%-10d\n", u.GetUploadBps(), u.GetDownloadBps())
			fmt.Printf("    clients   max=%-4d recycle_delay=%ds drain=%ds\n",
				u.GetMaxClients(), u.GetClientRecycleDelaySec(), u.GetClientDrainSec())
		}
	}
	return nil
}

// ---- Stats & Misc ----

func updateProxy(target, versionTag string) error {
	result, err := client.UpdateProxy(getHost(), getAuthToken(), target, versionTag)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func setPingCheck(target string, enable bool) error {
	result, err := client.SetPingCheck(getHost(), getAuthToken(), target, enable)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// ---- Port rotation (JWT auth via AuthMiddleware) ----
// username is optional: empty = operate on own account (normal JWT); non-empty = admin targeting another user.

func rotateInboundPort(target, container, inbound string, port int, username string) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("port must be between 0 and 65535")
	}
	result, err := client.RotateInboundPort(getHost(), getAuthToken(), target, username, container, inbound, port)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func rotateAllPorts(target, username string) error {
	result, err := client.RotateAllPorts(getHost(), getAuthToken(), target, username)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// ---- User role management (admin only) ----

func setUserRole(target, username, role string) error {
	result, err := client.SetUserRole(getHost(), getAuthToken(), target, username, role)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// ---- Bandwidth / client limit management (admin only) ----

func setUserBandwidth(target, username string, uploadBps, downloadBps int64) error {
	if uploadBps < -1 || downloadBps < -1 {
		return fmt.Errorf("bandwidth values must be >= 0 (set limit) or -1 (skip)")
	}
	var up, down *int64
	if uploadBps >= 0 {
		up = &uploadBps
	}
	if downloadBps >= 0 {
		down = &downloadBps
	}
	if up == nil && down == nil {
		return fmt.Errorf("at least one of upload_bps or download_bps must be specified (>= 0)")
	}
	result, err := client.SetUserBandwidth(getHost(), getAuthToken(), target, username, up, down)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func setUserClientLimit(target, username string, maxClients, recycleDelaySec, drainSec int) error {
	if maxClients < 0 {
		return fmt.Errorf("max_clients must be >= 0")
	}
	if recycleDelaySec < -1 || drainSec < -1 {
		return fmt.Errorf("recycle_delay_sec and drain_sec must be >= 0 or -1 (no change)")
	}
	var recycle, drain *int
	if recycleDelaySec >= 0 {
		recycle = &recycleDelaySec
	}
	if drainSec >= 0 {
		drain = &drainSec
	}
	result, err := client.SetUserClientLimit(getHost(), getAuthToken(), target, username, maxClients, recycle, drain)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// ---- Cert transfer ----

func transferCert(target, domain string) error {
	result, err := client.TransferCert(getHost(), getAuthToken(), target, domain)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// ---- Session lifecycle (JWT only) ----

// changePassword changes the authenticated user's own password.
func changePassword(oldPassword, newPassword string) error {
	result, err := client.ChangePassword(getHost(), getAuthToken(), oldPassword, newPassword)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

// logout revokes the current JWT token and clears the local JWT cache.
// Requires JWT auth; X-Token is not accepted by the server.
func logout() error {
	token := getAuthToken()
	result, err := client.Logout(getHost(), token)
	if err != nil {
		return err
	}
	// Invalidate the cached JWT so subsequent commands trigger a fresh login.
	ClearJWTCache()
	fmt.Println(result)
	return nil
}

type profileInbound struct {
	Node      string `json:"node"`
	Tag       string `json:"tag"`
	Container string `json:"container"`
	Port      int32  `json:"port"`
}

type profileEntry struct {
	Name                string           `json:"name"`
	ExpireTime          int64            `json:"expire_time"`
	Downlink            int64            `json:"downlink"`
	Uplink              int64            `json:"uplink"`
	Role                string           `json:"role"`
	AuthToken           string           `json:"auth_token"`
	TrafficLimit        int64            `json:"traffic_limit"`
	TrafficUsedUplink   int64            `json:"traffic_used_uplink"`
	TrafficUsedDownlink int64            `json:"traffic_used_downlink"`
	Inbounds            []profileInbound `json:"inbounds"`
}

// profile prints the current user's profile information from GET /api/profile.
// Requires JWT auth; X-Token is not accepted by the server.
func profile() error {
	result, err := client.Profile(getHost(), getAuthToken())
	if err != nil {
		return err
	}
	var data map[string][]profileEntry
	if err := json.Unmarshal([]byte(result), &data); err != nil || len(data) == 0 {
		fmt.Println(result)
		return nil
	}
	nodeNames := make([]string, 0, len(data))
	for nodeName := range data {
		nodeNames = append(nodeNames, nodeName)
	}
	sort.Strings(nodeNames)
	for _, nodeName := range nodeNames {
		fmt.Printf("=== %s ===\n", nodeName)
		for _, e := range data[nodeName] {
			expireStr := "never"
			if e.ExpireTime > 0 {
				expireStr = time.Unix(e.ExpireTime, 0).Format("2006-01-02 15:04:05")
			}
			fmt.Printf("  %-16s role=%-8s expire=%s\n", e.Name, e.Role, expireStr)
			fmt.Printf("    auth_token=%s\n", e.AuthToken)
			fmt.Printf("    traffic   up=%s down=%s limit=%s\n",
				formatBytes(nonNegUint64(e.Uplink)),
				formatBytes(nonNegUint64(e.Downlink)),
				formatTrafficLimit(e.TrafficLimit))
			for _, ib := range e.Inbounds {
				fmt.Printf("    inbound   [%s] %s port=%d\n", ib.Container, ib.Tag, ib.Port)
			}
		}
	}
	return nil
}

func nonNegUint64(v int64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}

func formatTrafficLimit(limit int64) string {
	if limit <= 0 {
		return "unlimited"
	}
	return formatBytes(uint64(limit))
}

func formatBandwidthLimit(bps int64) string {
	if bps <= 0 {
		return "unlimited"
	}
	return formatBytes(uint64(bps)) + "/s"
}

// ---- Status ----

func getStatus(target string) error {
	result, err := client.GetStatus(getHost(), getAuthToken(), target)
	if err != nil {
		return err
	}

	var data struct {
		Nodes []struct {
			NodeName             string  `json:"node_name"`
			ClusterUserEnabled   bool    `json:"cluster_user_enabled"`
			MemTotal             uint64  `json:"mem_total"`
			MemUsed              uint64  `json:"mem_used"`
			MemAvailable         uint64  `json:"mem_available"`
			NumGoroutine         int32   `json:"num_goroutine"`
			CpuPercent           float64 `json:"cpu_percent"`
			NetRxBytes           uint64  `json:"net_rx_bytes"`
			NetTxBytes           uint64  `json:"net_tx_bytes"`
			TcpConnections       int32   `json:"tcp_connections"`
			NetRxSpeed           float64 `json:"net_rx_speed"`
			NetTxSpeed           float64 `json:"net_tx_speed"`
			BandwidthUploadBps   int64   `json:"bandwidth_upload_bps"`
			BandwidthDownloadBps int64   `json:"bandwidth_download_bps"`
		} `json:"nodes"`
		Failed map[string]string `json:"failed"`
	}

	if err := json.Unmarshal([]byte(result), &data); err != nil {
		// fallback: print raw
		fmt.Println(result)
		return nil
	}

	for i, n := range data.Nodes {
		if i > 0 {
			fmt.Println()
		}
		fmt.Printf("=== %s ===\n", n.NodeName)
		fmt.Printf("  %-22s %s\n", "Cluster User:", formatBool(n.ClusterUserEnabled))
		fmt.Printf("  %-22s %.1f%%\n", "CPU:", n.CpuPercent)
		fmt.Printf("  %-22s %s / %s (available %s)\n", "Memory:",
			formatBytes(n.MemUsed), formatBytes(n.MemTotal), formatBytes(n.MemAvailable))
		fmt.Printf("  %-22s %d\n", "Goroutines:", n.NumGoroutine)
		fmt.Printf("  %-22s RX %s / TX %s\n", "Network:",
			formatBytes(n.NetRxBytes), formatBytes(n.NetTxBytes))
		fmt.Printf("  %-22s RX %s/s / TX %s/s\n", "Network Speed:",
			formatSpeed(n.NetRxSpeed), formatSpeed(n.NetTxSpeed))
		fmt.Printf("  %-22s Up %s / Down %s\n", "Bandwidth Limit:",
			formatBandwidthLimit(n.BandwidthUploadBps), formatBandwidthLimit(n.BandwidthDownloadBps))
		fmt.Printf("  %-22s %d\n", "TCP Connections:", n.TcpConnections)
	}

	if len(data.Failed) > 0 {
		fmt.Println()
		fmt.Println("=== Failed Nodes ===")
		for name, msg := range data.Failed {
			fmt.Printf("  %s: %s\n", name, msg)
		}
	}

	return nil
}

func formatBytes(b uint64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
	)
	switch {
	case b >= GB:
		return fmt.Sprintf("%.1f GB", float64(b)/float64(GB))
	case b >= MB:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(MB))
	case b >= KB:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(KB))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func formatSpeed(bytesPerSec float64) string {
	if bytesPerSec < 0 {
		return "N/A"
	}
	return formatBytes(uint64(bytesPerSec))
}

func formatBool(v bool) string {
	if v {
		return "enabled"
	}
	return "disabled"
}
