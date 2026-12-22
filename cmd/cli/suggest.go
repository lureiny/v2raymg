package cli

import (
	"strings"

	"github.com/lureiny/go-prompt"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

// suggest

var (
	targetSuggest = prompt.Suggest{
		Text:        "target",
		Description: "node name",
		Default:     "",
	}

	enablePingCheckSuggest = prompt.Suggest{
		Text:        "enable_ping_check",
		Description: "enable ping check",
		Default:     false,
	}

	tagSuggest = prompt.Suggest{
		Text:        "tag",
		Description: "inbound tag",
		Default:     "",
	}

	protocolSuggest = prompt.Suggest{
		Text:        "protocol",
		Description: "vless, vmess, trojan, ss, hysteria2, tuic, anytls",
		Default:     "trojan",
	}

	streamSuggest = prompt.Suggest{
		Text:        "stream",
		Description: "transport layer protocol (default: tcp; leave empty for hysteria2/tuic/anytls)",
		Default:     "",
	}

	domainSuggest = prompt.Suggest{
		Text:        "domain",
		Description: "domain name",
		Default:     "",
	}

	isXtlsSuggest = prompt.Suggest{
		Text:        "is_xtls",
		Description: "is xtls (deprecated: use security field instead)",
		Default:     false,
	}

	securitySuggest = prompt.Suggest{
		Text:        "security",
		Description: "security type: tls (default for TLS protocols), xtls, reality, none",
		Default:     "",
	}

	realityTargetSuggest = prompt.Suggest{
		Text:        "reality_target",
		Description: "reality target server, e.g. www.example.com:443 (required when security=reality)",
		Default:     "",
	}

	realityServerNamesSuggest = prompt.Suggest{
		Text:        "reality_server_names",
		Description: "allowed SNI list for reality, comma-separated, e.g. www.example.com,example.com",
		Default:     "",
	}

	realityShortIDsSuggest = prompt.Suggest{
		Text:        "reality_short_ids",
		Description: "short ID list for reality, comma-separated hex strings",
		Default:     "",
	}

	containerSuggest = prompt.Suggest{
		Text:        "container",
		Description: "container type: xray (default) / mihomo / singbox / snell / hysteria",
		Default:     "xray",
	}

	portSuggest = prompt.Suggest{
		Text:        "port",
		Description: "inbound port, if port == 0, will generate a random port in 10000-50000",
		Default:     int(0),
	}

	// Generic TLS / sniffing
	skipCertVerifySuggest = prompt.Suggest{
		Text:        "skip_cert_verify",
		Description: "override skip-cert-verify on client subscription (TLS protocols)",
		Default:     false,
	}
	selfSignedSuggest = prompt.Suggest{
		Text:        "self_signed",
		Description: "use self-signed certificate (TLS only)",
		Default:     false,
	}
	sniffingEnabledSuggest = prompt.Suggest{
		Text:        "sniffing_enabled",
		Description: "enable traffic sniffing (xray only)",
		Default:     false,
	}
	certFileSuggest = prompt.Suggest{
		Text:        "cert_file",
		Description: "TLS certificate file path on target node",
		Default:     "",
	}
	keyFileSuggest = prompt.Suggest{
		Text:        "key_file",
		Description: "TLS private key file path on target node",
		Default:     "",
	}
	extraParamsSuggest = prompt.Suggest{
		Text:        "extra_params",
		Description: "optional compact JSON object of extra_params (e.g. {\"password\":\"...\"})",
		Default:     "",
	}

	// Shadowsocks plugin
	pluginSuggest = prompt.Suggest{
		Text:        "plugin",
		Description: "SS plugin: obfs | v2ray-plugin | shadow-tls",
		Default:     "",
	}
	pluginModeSuggest = prompt.Suggest{
		Text:        "plugin_mode",
		Description: "obfs: http|tls; v2ray-plugin: websocket|quic",
		Default:     "",
	}
	pluginHostSuggest = prompt.Suggest{
		Text:        "plugin_host",
		Description: "obfs/shadow-tls target host",
		Default:     "",
	}
	pluginPathSuggest = prompt.Suggest{
		Text:        "plugin_path",
		Description: "v2ray-plugin path",
		Default:     "",
	}
	pluginPasswordSuggest = prompt.Suggest{
		Text:        "plugin_password",
		Description: "shadow-tls password",
		Default:     "",
	}
	pluginVersionSuggest = prompt.Suggest{
		Text:        "plugin_version",
		Description: "shadow-tls version: 2 or 3",
		Default:     "",
	}
	pluginTLSSuggest = prompt.Suggest{
		Text:        "plugin_tls",
		Description: "v2ray-plugin TLS flag",
		Default:     false,
	}

	// Hysteria2
	obfsSuggest = prompt.Suggest{
		Text:        "obfs",
		Description: "hy2 obfs type: salamander",
		Default:     "",
	}
	obfsPasswordSuggest = prompt.Suggest{
		Text:        "obfs_password",
		Description: "hy2 obfs password (required when obfs is set)",
		Default:     "",
	}
	upSuggest = prompt.Suggest{
		Text:        "up",
		Description: "hy2 upload bandwidth, e.g. 50 Mbps",
		Default:     "",
	}
	downSuggest = prompt.Suggest{
		Text:        "down",
		Description: "hy2 download bandwidth, e.g. 100 Mbps",
		Default:     "",
	}
	masqueradeSuggest = prompt.Suggest{
		Text:        "masquerade",
		Description: "hy2 server-side masquerade URL/proxy/file",
		Default:     "",
	}
	ignoreClientBandwidthSuggest = prompt.Suggest{
		Text:        "ignore_client_bandwidth",
		Description: "hy2: ignore client bandwidth advertisement",
		Default:     false,
	}

	// TUIC
	congestionControllerSuggest = prompt.Suggest{
		Text:        "congestion_controller",
		Description: "TUIC congestion controller: bbr | cubic | new_reno",
		Default:     "",
	}
	udpRelayModeSuggest = prompt.Suggest{
		Text:        "udp_relay_mode",
		Description: "TUIC UDP relay mode: native | quic",
		Default:     "",
	}
	zeroRTTHandshakeSuggest = prompt.Suggest{
		Text:        "zero_rtt_handshake",
		Description: "TUIC client 0-RTT handshake (maps to reduce-rtt)",
		Default:     false,
	}
	heartbeatIntervalSuggest = prompt.Suggest{
		Text:        "heartbeat_interval",
		Description: "TUIC client heartbeat interval, e.g. 10s",
		Default:     "",
	}
	disableSNISuggest = prompt.Suggest{
		Text:        "disable_sni",
		Description: "TUIC client disable SNI",
		Default:     false,
	}

	// AnyTLS
	paddingSchemeSuggest = prompt.Suggest{
		Text:        "padding_scheme",
		Description: "AnyTLS server padding scheme inline text (empty = runtime default)",
		Default:     "",
	}
	idleSessionCheckIntervalSecondsSuggest = prompt.Suggest{
		Text:        "idle_session_check_interval_seconds",
		Description: "AnyTLS client idle check interval (seconds, 0 = default)",
		Default:     int(0),
	}
	idleSessionTimeoutSecondsSuggest = prompt.Suggest{
		Text:        "idle_session_timeout_seconds",
		Description: "AnyTLS client idle session timeout (seconds, 0 = default)",
		Default:     int(0),
	}
	minIdleSessionSuggest = prompt.Suggest{
		Text:        "min_idle_session",
		Description: "AnyTLS client minimum idle sessions (0 = default)",
		Default:     int(0),
	}

	userNameSuggest = prompt.Suggest{
		Text:        "user",
		Description: "user name",
		Default:     "",
	}

	userNamesSuggest = prompt.Suggest{
		Text:        "users",
		Description: "users name, eg: user1,user2,...,userN",
		Default:     "",
	}

	passwordSuggest = prompt.Suggest{
		Text:        "password",
		Description: "user password",
		Default:     "",
	}

	oldPasswordSuggest = prompt.Suggest{
		Text:        "old_password",
		Description: "current password",
		Default:     "",
	}

	newPasswordSuggest = prompt.Suggest{
		Text:        "new_password",
		Description: "new password",
		Default:     "",
	}

	expireSuggest = prompt.Suggest{
		Text:        "expire",
		Description: "user expire time, timestamp, 0 no expire",
		Default:     int(0),
	}

	ttlSuggest = prompt.Suggest{
		Text:        "ttl",
		Description: "use to clac user expire time, user expire time = ttl + current time",
		Default:     int(0),
	}

	srcTagSuggest = prompt.Suggest{
		Text:        "src_tag",
		Description: "src inbound tag",
		Default:     "",
	}

	dstTagSuggest = prompt.Suggest{
		Text:        "dst_tag",
		Description: "dst inbound tag",
		Default:     "",
	}

	boundRawStringSuggest = prompt.Suggest{
		Text:        "bound_raw_string",
		Description: "base64-encoded inbound config json",
		Default:     "",
	}

	versionTagSuggest = prompt.Suggest{
		Text:        "version_tag",
		Description: "proxy version tag, default latest",
		Default:     "latest",
	}

	inboundNameSuggest = prompt.Suggest{
		Text:        "name",
		Description: "inbound name (tag within the container)",
		Default:     "",
	}

	inboundTypeSuggest = prompt.Suggest{
		Text:        "inbound_type",
		Description: "inbound mode: direct (default) or chain",
		Default:     "",
	}

	chainURISuggest = prompt.Suggest{
		Text:        "chain_uri",
		Description: "upstream proxy URI for chain inbound (e.g. socks5://user:pass@host:port#remark; mutually exclusive with -outbound_tag and -chain_*)",
		Default:     "",
	}

	outboundTagSuggest = prompt.Suggest{
		Text:        "outbound_tag",
		Description: "existing named outbound tag for chain inbound (mutually exclusive with -chain_uri and -chain_*)",
		Default:     "",
	}

	chainNodeSuggest = prompt.Suggest{
		Text:        "chain_node",
		Description: "exit cluster node name or node_id for cluster-internal chain target",
		Default:     "",
	}

	chainNodeIDSuggest = prompt.Suggest{
		Text:        "chain_node_id",
		Description: "exit cluster node_id for cluster-internal chain target (preferred when node names collide)",
		Default:     "",
	}

	outboundURISuggest = prompt.Suggest{
		Text:        "uri",
		Description: "upstream proxy URI for standalone outbound (mutually exclusive with -chain_*)",
		Default:     "",
	}

	chainContainerSuggest = prompt.Suggest{
		Text:        "chain_container",
		Description: "exit container type (xray / mihomo / singbox / snell / hysteria) for chain target",
		Default:     "",
	}

	chainInboundSuggest = prompt.Suggest{
		Text:        "chain_inbound",
		Description: "target direct inbound tag on the exit node for chain target",
		Default:     "",
	}

	chainHostOverrideSuggest = prompt.Suggest{
		Text:        "chain_host_override",
		Description: "optional advertised host override for the cluster-internal chain relay URI",
		Default:     "",
	}

	forceSuggest = prompt.Suggest{
		Text:        "force",
		Description: "force deletion even if active chain inbounds or outbounds reference this exit inbound",
		Default:     false,
	}

	deleteOutboundSuggest = prompt.Suggest{
		Text:        "delete_outbound",
		Description: "also delete the chain inbound's bound outbound and revoke its exit relay (fails with 409 if shared)",
		Default:     false,
	}

	inboundGroupsSuggest = prompt.Suggest{
		Text:        "groups",
		Description: "comma-separated allowed user groups (non-empty overrides node.groups; empty inherits node.groups, fail-closed if node.groups empty in cluster)",
		Default:     "",
	}

	remarkSuggest = prompt.Suggest{
		Text:        "remark",
		Description: "optional inbound remark",
		Default:     "",
	}

	includeDisabledSuggest = prompt.Suggest{
		Text:        "include_disabled",
		Description: "include disabled and registered-but-unloaded containers",
		Default:     false,
	}

	enabledSuggest = prompt.Suggest{
		Text:        "enabled",
		Description: "enable or disable container: true | false (required)",
		Default:     "",
	}

	configJSONSuggest = prompt.Suggest{
		Text:        "config",
		Description: "optional container config override as compact JSON object (only when enabled=true)",
		Default:     "",
	}

	routingPrioritySuggest = prompt.Suggest{
		Text:        "priority",
		Description: "rule evaluation priority (lower runs first, default 100)",
		Default:     int(100),
	}

	routingInboundsSuggest = prompt.Suggest{
		Text:        "inbounds",
		Description: "optional comma-separated direct inbound tags this rule applies to",
		Default:     "",
	}

	routingDomainSuggest = prompt.Suggest{
		Text:        "domain",
		Description: "optional comma-separated exact domains",
		Default:     "",
	}

	routingDomainSuffixSuggest = prompt.Suggest{
		Text:        "domain_suffix",
		Description: "optional comma-separated domain suffixes",
		Default:     "",
	}

	routingDomainKeywordSuggest = prompt.Suggest{
		Text:        "domain_keyword",
		Description: "optional comma-separated domain keywords",
		Default:     "",
	}

	routingIPCIDRSuggest = prompt.Suggest{
		Text:        "ip_cidr",
		Description: "optional comma-separated IP or CIDR entries",
		Default:     "",
	}

	routingPortsSuggest = prompt.Suggest{
		Text:        "ports",
		Description: "optional comma-separated destination ports or ranges (e.g. 443,8000-8080)",
		Default:     "",
	}

	routingNetworkSuggest = prompt.Suggest{
		Text:        "network",
		Description: "optional network filter: tcp | udp (empty = both)",
		Default:     "",
	}

	routingRemoteURLSuggest = prompt.Suggest{
		Text:        "remote_url",
		Description: "optional http/https URL to plain-text or Clash/YAML rule list",
		Default:     "",
	}
)

type SetSuggestOption func(*prompt.Suggest)

func getSuggestWithTemplate(suggestTemplate prompt.Suggest, opts ...SetSuggestOption) prompt.Suggest {
	newSuggest := prompt.Suggest{
		Text: suggestTemplate.Text,
	}
	for _, opt := range opts {
		opt(&newSuggest)
	}
	return newSuggest
}

func WihtDefault(d interface{}) SetSuggestOption {
	return func(s *prompt.Suggest) {
		s.Default = d
	}
}

func WihtDescription(description string) SetSuggestOption {
	return func(s *prompt.Suggest) {
		s.Description = description
	}
}

func GetSuggest(h *prompt.HandlerInfo, input string) ([]prompt.Suggest, error) {
	suggests, err := prompt.DefaultGetHandlerSuggests(h, input)
	if err != nil || len(suggests) != 0 {
		return suggests, err
	}
	splitedInput := strings.Split(input, " ")
	// filter extra spaces
	inputs := []string{}
	for _, s := range splitedInput {
		if len(s) > 0 {
			inputs = append(inputs, s)
		}
	}

	isInputLast := len(input) == 0 || input[len(input)-1] != ' '
	if len(input) == 0 || !isInputLast {
		inputs = append(inputs, "")
	}
	notInputHandler := len(inputs) > 1
	isInputParamValue := notInputHandler &&
		(prompt.IsBoolSuggest(h.Suggests, inputs[len(inputs)-1], h.SuggestPrefix) ||
			prompt.IsInputNotBoolValue(inputs, h.SuggestPrefix, h.Suggests))
	if isInputParamValue {
		lastFlag := inputs[len(inputs)-2]
		currentInput := inputs[len(inputs)-1]

		if isInputNodeName(lastFlag, h.SuggestPrefix) {
			return getNodeSuggest(currentInput, lastFlag != h.SuggestPrefix+chainNodeSuggest.Text)
		}

		if isInputUserName(lastFlag, h.SuggestPrefix, inputs[0]) {
			return getUserSuggest(getTargetParam(input), currentInput)
		}

		if isInputContainerName(lastFlag, h.SuggestPrefix) {
			return getContainerSuggest(currentInput)
		}

		if isInputInboundName(lastFlag, h.SuggestPrefix, inputs[0]) {
			if lastFlag == h.SuggestPrefix+chainInboundSuggest.Text {
				return getInboundNameSuggest(getChainNodeTarget(input), getParamValue(input, chainContainerSuggest.Text), currentInput)
			}
			return getInboundNameSuggest(getTargetParam(input), getContainerParam(input), currentInput)
		}

		if isInputEnabledFlag(lastFlag, h.SuggestPrefix) {
			return getBoolStringSuggest(currentInput)
		}
	}

	return []prompt.Suggest{}, nil
}

func isInputNodeName(lastFlag, suggestPrefix string) bool {
	return lastFlag == suggestPrefix+targetSuggest.Text ||
		lastFlag == suggestPrefix+chainNodeSuggest.Text
}

func isInputUserName(lastFlag, suggestPrefix, handlerName string) bool {
	return (lastFlag == suggestPrefix+userNameSuggest.Text ||
		lastFlag == suggestPrefix+userNamesSuggest.Text) &&
		handlerName != "AddUser"
}

func isInputContainerName(lastFlag, suggestPrefix string) bool {
	return lastFlag == suggestPrefix+containerSuggest.Text ||
		lastFlag == suggestPrefix+chainContainerSuggest.Text
}

func isInputEnabledFlag(lastFlag, suggestPrefix string) bool {
	return lastFlag == suggestPrefix+enabledSuggest.Text
}

func isInputInboundName(lastFlag, suggestPrefix, handlerName string) bool {
	if lastFlag == suggestPrefix+tagSuggest.Text {
		switch handlerName {
		case "AddOutbound", "UpdateOutbound", "DeleteOutbound",
			"AddRoutingRule", "UpdateRoutingRule", "DeleteRoutingRule", "RefreshRoutingRules":
			return false
		}
	}
	return lastFlag == suggestPrefix+tagSuggest.Text ||
		lastFlag == suggestPrefix+srcTagSuggest.Text ||
		lastFlag == suggestPrefix+dstTagSuggest.Text ||
		lastFlag == suggestPrefix+inboundNameSuggest.Text ||
		lastFlag == suggestPrefix+chainInboundSuggest.Text
}

// getChainNodeTarget resolves the exit node name for -chain_inbound autocomplete,
// preferring a matching -chain_node_id in localNodeList before falling back to -chain_node.
func getChainNodeTarget(input string) string {
	if nodeID := getParamValue(input, chainNodeIDSuggest.Text); nodeID != "" {
		if name := resolveNodeNameByID(nodeID); name != "" {
			return name
		}
	}
	return getParamValue(input, chainNodeSuggest.Text)
}

func resolveNodeNameByID(nodeID string) string {
	nodeMutex.Lock()
	defer nodeMutex.Unlock()
	for _, node := range localNodeList {
		if node != nil && node.GetNodeId() == nodeID {
			return node.GetName()
		}
	}
	return ""
}

// getTargetParam extracts the value of -target from the current input line.
func getTargetParam(input string) string {
	return getParamValue(input, targetSuggest.Text)
}

// getContainerParam extracts the value of -container from the current input line.
func getContainerParam(input string) string {
	return getParamValue(input, containerSuggest.Text)
}

// getParamValue extracts the value of a named flag (e.g. "-target") from the input line.
func getParamValue(input, paramName string) string {
	splitedInput := strings.Split(input, " ")
	inputs := []string{}
	for _, s := range splitedInput {
		if len(s) > 0 {
			inputs = append(inputs, s)
		}
	}
	flag := "-" + paramName
	for index, i := range inputs {
		if i == flag && index != len(inputs)-1 {
			return inputs[index+1]
		}
	}
	return ""
}

func getUserSuggest(node, currentInput string) ([]prompt.Suggest, error) {
	userMutex.Lock()
	defer userMutex.Unlock()
	suggests := []prompt.Suggest{}

	if users, ok := localUserList[node]; !ok {
		userMap := map[string]bool{}
		for _, userList := range localUserList {
			for _, u := range userList {
				userMap[u.GetName()] = true
			}
		}
		for u := range userMap {
			if prompt.IsMatch(currentInput, u) {
				suggests = append(suggests, prompt.Suggest{
					Text:        u,
					SuggestType: prompt.SuggestOfHandler,
				})
			}
		}
	} else {
		for _, u := range users {
			if prompt.IsMatch(currentInput, u.GetName()) {
				suggests = append(suggests, prompt.Suggest{
					Text:        u.Name,
					SuggestType: prompt.SuggestOfHandler,
				})
			}
		}
	}
	return suggests, nil
}

func getNodeSuggest(input string, includeAll bool) ([]prompt.Suggest, error) {
	nodeMutex.Lock()
	defer nodeMutex.Unlock()
	results := []prompt.Suggest{}
	if includeAll {
		results = append(results, prompt.Suggest{
			Text:        "all",
			SuggestType: prompt.SuggestOfHandler,
		})
	}
	for _, node := range localNodeList {
		if prompt.IsMatch(input, node.GetName()) {
			results = append(results, prompt.Suggest{
				Text:        node.GetName(),
				SuggestType: prompt.SuggestOfHandler,
			})
		}
	}
	return results, nil
}

// knownContainers lists all supported container types for inbound autocomplete.
// Keep in sync with contracts.ContainerType constants in
// pkg/proxy/core/contracts/protocol.go.
var knownContainers = []string{"xray", "snell", "hysteria", "mihomo", "singbox"}

// getContainerSuggest returns fixed container type suggestions.
func getContainerSuggest(currentInput string) ([]prompt.Suggest, error) {
	results := []prompt.Suggest{}
	for _, ct := range knownContainers {
		if prompt.IsMatch(currentInput, ct) {
			results = append(results, prompt.Suggest{
				Text:        ct,
				SuggestType: prompt.SuggestOfHandler,
			})
		}
	}
	return results, nil
}

func getBoolStringSuggest(currentInput string) ([]prompt.Suggest, error) {
	results := []prompt.Suggest{}
	for _, v := range []string{"true", "false"} {
		if prompt.IsMatch(currentInput, v) {
			results = append(results, prompt.Suggest{
				Text:        v,
				SuggestType: prompt.SuggestOfHandler,
			})
		}
	}
	return results, nil
}

// getInboundNameSuggest returns inbound name suggestions.
// If target is set, only inbounds from that node are considered.
// If container is set, only inbounds of that container type are considered.
// Results are deduplicated by name.
func getInboundNameSuggest(target, container, currentInput string) ([]prompt.Suggest, error) {
	inboundMutex.Lock()
	defer inboundMutex.Unlock()

	seen := map[string]bool{}
	results := []prompt.Suggest{}

	addInbound := func(inb *proto.InboundInfo) {
		if container != "" && inb.GetContainer() != container {
			return
		}
		name := inb.GetName()
		if seen[name] {
			return
		}
		if prompt.IsMatch(currentInput, name) {
			seen[name] = true
			results = append(results, prompt.Suggest{
				Text:        name,
				Description: inb.GetContainer(),
				SuggestType: prompt.SuggestOfHandler,
			})
		}
	}

	if target != "" {
		// specific node
		for _, inb := range localInboundList[target] {
			addInbound(inb)
		}
	} else {
		// all nodes
		for _, inbounds := range localInboundList {
			for _, inb := range inbounds {
				addInbound(inb)
			}
		}
	}

	return results, nil
}
