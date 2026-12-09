//go:build integration

package systemtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
)

func TestChainProxy_Singbox_RealTwoHop(t *testing.T) {
	singboxBin := requireSingboxBin(t)
	tmpDir := t.TempDir()

	rig := startSingboxContainer(t, tmpDir, singboxBin, singboxRigOpts{
		EnableClusterSync: true,
		InitialNodeGroups: []string{"vip"},
		FwdMinPort:        22200,
		FwdMaxPort:        22499,
	})

	echoSrv := newChainEchoServer(t)
	const (
		socksUser = "sb-chain-auth-user"
		socksPass = "sb-chain-auth-pass-123"
	)
	socksBackend := newChainAuthSocks5Server(t, socksUser, socksPass)

	addSingboxUserWithGroup(t, rig, "vip-alice", "alice-pass-1234", "vip")
	addSingboxUserWithGroup(t, rig, "free-bob", "bob-pass-1234", "free")

	certPath, keyPath, _, _, err := writeTempCert(tmpDir)
	require.NoError(t, err)

	// 1. Direct inbound on the same SingboxContainer (no chain_uri).
	directPort, err := freeTCPPort()
	require.NoError(t, err)
	directPass := mustRandomBase64Key(t, 32)
	directParams := map[string]any{
		protocolparams.KeyProtocol:   "ss",
		protocolparams.KeyPort:       directPort,
		protocolparams.KeyListenAddr: "127.0.0.1",
		protocolparams.KeyCipher:     "2022-blake3-aes-256-gcm",
		protocolparams.KeyPassword:   directPass,
		"groups":                     []string{"vip"},
		"remark":                     "SBDirectHop",
	}
	require.NoError(t, params.FillDefaults(directParams, "ss", nil, rig.container.CertScratchDir()))
	require.NoError(t, rig.container.FastAddInbound("sb-direct", directParams))

	// 2. Chain inbound on the SAME SingboxContainer targeting authenticated socksBackend.
	chainPort, err := freeTCPPort()
	require.NoError(t, err)
	chainUUID := mustRandomUUID(t)
	chainURI := fmt.Sprintf("socks5://%s:%s@127.0.0.1:%d", socksUser, socksPass, socksBackend.Port())
	chainParams := map[string]any{
		protocolparams.KeyProtocol:   "vless",
		protocolparams.KeyPort:       chainPort,
		protocolparams.KeyListenAddr: "127.0.0.1",
		protocolparams.KeyUUID:       chainUUID,
		protocolparams.KeyTransport:  "ws",
		protocolparams.KeyWSPath:     "/sb-chain-ws",
		protocolparams.KeySecurity:   "tls",
		protocolparams.KeySNI:        "localhost",
		protocolparams.KeyCertFile:   certPath,
		protocolparams.KeyKeyFile:    keyPath,
		"inbound_type":               "chain",
		"chain_uri":                  chainURI,
		"groups":                     []string{"vip"},
		"remark":                     "SBTwoHopChain",
	}
	require.NoError(t, params.FillDefaults(chainParams, "vless", nil, rig.container.CertScratchDir()))
	require.NoError(t, rig.container.FastAddInbound("sb-chain", chainParams))

	// Verify metadata reflects direct vs chain accurately.
	directMeta, ok := rig.container.GetInboundMeta("sb-direct")
	require.True(t, ok)
	require.Equal(t, contracts.InboundTypeDirect, directMeta.InboundType)

	chainMeta, ok := rig.container.GetInboundMeta("sb-chain")
	require.True(t, ok)
	require.Equal(t, contracts.InboundTypeChain, chainMeta.InboundType)

	aliceDirectFwd := waitSingboxInboundForwardPort(t, rig, "sb-direct", "vip-alice", true)
	aliceChainFwd := waitSingboxInboundForwardPort(t, rig, "sb-chain", "vip-alice", true)
	_, bobHasChain := getSingboxInboundForwardPort(rig, "sb-chain", "free-bob")
	require.False(t, bobHasChain, "free-bob must not receive forward port when chain groups=[vip]")

	// Spawn client sing-box instances for vip-alice against direct & chain forward ports.
	directClientPort, stopDirectClient := spawnSingboxClient(t, "twohop-direct", singboxBin, []map[string]any{{
		"type":        "shadowsocks",
		"tag":         "proxy",
		"server":      "127.0.0.1",
		"server_port": aliceDirectFwd,
		"method":      "2022-blake3-aes-256-gcm",
		"password":    directPass,
	}})
	defer stopDirectClient()

	chainClientPort, stopChainClient := spawnSingboxClient(t, "twohop-chain", singboxBin, []map[string]any{{
		"type":        "vless",
		"tag":         "proxy",
		"server":      "127.0.0.1",
		"server_port": aliceChainFwd,
		"uuid":        chainUUID,
		"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true},
		"transport":   map[string]any{"type": "ws", "path": "/sb-chain-ws"},
	}})
	defer stopChainClient()

	directSocksAddr := fmt.Sprintf("127.0.0.1:%d", directClientPort)
	chainSocksAddr := fmt.Sprintf("127.0.0.1:%d", chainClientPort)

	// Verify chain traffic passes through authenticated upstream exit (socksBackend -> echoSrv).
	dialsBeforeChain := socksBackend.DialCount()
	authBeforeChain := socksBackend.AuthSuccess()
	echoBeforeChain := echoSrv.Hits()
	gotChainEcho, err := sendEchoViaSocks5(chainSocksAddr, "127.0.0.1", echoSrv.Port(), "two-hop-chain-payload")
	require.NoError(t, err)
	require.Equal(t, "two-hop-chain-payload", gotChainEcho)
	require.Greater(t, socksBackend.DialCount(), dialsBeforeChain, "chain inbound must route via upstream SOCKS5 exit")
	require.Greater(t, socksBackend.AuthSuccess(), authBeforeChain, "chain outbound must authenticate with upstream SOCKS5")
	require.Greater(t, echoSrv.Hits(), echoBeforeChain, "chain traffic must reach echo server")

	// Verify remote DNS (no local DNS leak): domain target reaches upstream SOCKS5 as ATYP=0x03.
	sendRemoteDNSProbeViaSocks5(chainSocksAddr, "sb-remote-only.invalid", echoSrv.Port())
	eventually(t, "upstream SOCKS5 records domain probe ATYP=0x03", 5*time.Second, func() bool {
		return socksBackend.HasDomainRecord("sb-remote-only.invalid", echoSrv.Port())
	})

	// Verify direct inbound bypasses socksBackend (DialCount unchanged, echo succeeds).
	dialsBeforeDirect := socksBackend.DialCount()
	echoBeforeDirect := echoSrv.Hits()
	gotDirectEcho, err := sendEchoViaSocks5(directSocksAddr, "127.0.0.1", echoSrv.Port(), "direct-hop-payload")
	require.NoError(t, err)
	require.Equal(t, "direct-hop-payload", gotDirectEcho)
	require.Greater(t, echoSrv.Hits(), echoBeforeDirect, "direct traffic must reach echo server")
	require.Equal(t, dialsBeforeDirect, socksBackend.DialCount(), "direct inbound must NOT touch upstream socksBackend")

	// Verify SetInboundGroups on chain inbound without restarting sing-box PID.
	pidBeforeGroups := readSingboxPID(t, rig.container)
	require.NoError(t, rig.container.SetInboundGroups("sb-chain", []string{"vip", "free"}))
	require.Equal(t, pidBeforeGroups, readSingboxPID(t, rig.container), "SetInboundGroups must keep sing-box PID unchanged")

	bobChainFwd := waitSingboxInboundForwardPort(t, rig, "sb-chain", "free-bob", true)
	bobClientPort, stopBobClient := spawnSingboxClient(t, "twohop-bob-chain", singboxBin, []map[string]any{{
		"type":        "vless",
		"tag":         "proxy",
		"server":      "127.0.0.1",
		"server_port": bobChainFwd,
		"uuid":        chainUUID,
		"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true},
		"transport":   map[string]any{"type": "ws", "path": "/sb-chain-ws"},
	}})
	defer stopBobClient()
	bobSocksAddr := fmt.Sprintf("127.0.0.1:%d", bobClientPort)
	bobEcho, err := sendEchoViaSocks5(bobSocksAddr, "127.0.0.1", echoSrv.Port(), "bob-chain-granted")
	require.NoError(t, err)
	require.Equal(t, "bob-chain-granted", bobEcho)

	require.NoError(t, rig.container.SetInboundGroups("sb-chain", []string{"vip"}))
	require.Equal(t, pidBeforeGroups, readSingboxPID(t, rig.container), "revoking free group must preserve sing-box PID")
	eventually(t, "free-bob chain forward port closed after revoke", 5*time.Second, func() bool {
		_, stillHas := getSingboxInboundForwardPort(rig, "sb-chain", "free-bob")
		return !stillHas && !isPortOpen(fmt.Sprintf("127.0.0.1:%d", bobChainFwd))
	})
	_, bobRevokedErr := sendEchoViaSocks5(bobSocksAddr, "127.0.0.1", echoSrv.Port(), "bob-chain-revoked")
	require.Error(t, bobRevokedErr, "revoked user must fail on chain inbound")

	// Stop upstream exit proxy and prove fail-closed: chain traffic MUST fail and NEVER fall back to direct!
	require.NoError(t, socksBackend.Close())
	hitsBeforeClosedExit := echoSrv.Hits()
	_, failClosedErr := sendEchoViaSocks5(chainSocksAddr, "127.0.0.1", echoSrv.Port(), "fail-closed-must-not-direct")
	require.Error(t, failClosedErr, "chain traffic must fail when upstream exit proxy is down")
	require.Equal(t, hitsBeforeClosedExit, echoSrv.Hits(), "chain traffic must NEVER fall back to direct when upstream exit stops")

	// Direct inbound still operates normally while upstream exit is stopped.
	gotDirectAfterExitStop, err := sendEchoViaSocks5(directSocksAddr, "127.0.0.1", echoSrv.Port(), "direct-still-ok")
	require.NoError(t, err)
	require.Equal(t, "direct-still-ok", gotDirectAfterExitStop)
}

func TestClusterE2E_Singbox_FullLifecycle(t *testing.T) {
	singboxBin := requireSingboxBin(t)
	xrayBin := optionalEnvBin(t, "XRAY_BIN")
	mihomoBin := optionalEnvBin(t, "MIHOMO_BIN")
	tmpDir := t.TempDir()

	c := startE2ECluster(t, tmpDir, clusterOpts{
		HeartbeatIntervalSec:     1,
		XrayBin:                  xrayBin,
		MihomoBin:                mihomoBin,
		AllowLoopbackChainTarget: true,
	})

	// nodeA and nodeB start with singbox pre-configured disabled (SINGBOX_BIN wired in YAML template).
	nodeA := addSingboxEndNode(t, c, singboxBin, false)
	nodeB := addSingboxEndNode(t, c, singboxBin, false)
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	nodesView := nodeA.knownNodes(t)
	nodeAInfo := nodesView[nodeA.name]
	nodeBInfo := nodesView[nodeB.name]
	require.NotEmpty(t, nodeAInfo.NodeID)
	require.NotEmpty(t, nodeBInfo.NodeID)

	// 1. Verify singbox appears disabled initially via GET /api/containers?include_disabled=true.
	code, body, err := nodeA.apiGet("/api/containers", url.Values{
		"target":           {nodeB.name},
		"include_disabled": {"true"},
	})
	requireOK(t, "GET /api/containers?include_disabled=true", code, body, err)
	var listResp dynContainersListResp
	require.NoError(t, json.Unmarshal(body, &listResp))
	sbInitialDetail, found := findDetail(listResp.Details[nodeB.name], "singbox")
	require.True(t, found, "nodeB container list must include disabled singbox")
	require.False(t, sbInitialDetail.Enabled, "singbox should start disabled on nodeB")
	require.Equal(t, "disabled", sbInitialDetail.State)
	require.False(t, readSQLiteContainerStates(t, filepath.Join(nodeB.dir, "data.db"))["singbox"])

	// 2. Dynamically enable singbox on nodeB via PUT /api/containers/singbox.
	// Note: this repo implements dynamic enable/disable via PUT /api/containers/:type
	// (no /api/node/containers/{enable,disable} route exists in pkg/http/init.go).
	code, body, err = nodeA.apiPut("/api/containers/singbox", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
	})
	requireOK(t, "PUT /api/containers/singbox enable", code, body, err)
	var enableResp dynSetContainerResp
	require.NoError(t, json.Unmarshal(body, &enableResp))
	require.Empty(t, enableResp.Failed)
	require.True(t, enableResp.Nodes[nodeB.name].Enabled)
	require.True(t, enableResp.Nodes[nodeB.name].SupportsChain)
	require.Equal(t, "running", enableResp.Nodes[nodeB.name].State)
	require.NotEmpty(t, enableResp.Nodes[nodeB.name].Version)
	require.True(t, readSQLiteContainerStates(t, filepath.Join(nodeB.dir, "data.db"))["singbox"])

	const (
		sbUser = "sb-cluster-user"
		sbPass = "sb-cluster-pass-123"
	)
	crAddClusterUser(t, nodeA, sbUser, sbPass, nodeA, nodeB)
	crEcho := crNewHTTPEchoServer(t)

	assertSubTraffic := func(t *testing.T, label, subURI string) {
		t.Helper()
		spec, parseErr := chain.ParseURI(subURI)
		require.NoError(t, parseErr, "%s ParseURI(%q)", label, truncate(subURI, 120))
		outbounds, renderErr := chain.RenderSingboxOutbounds("proxy", spec)
		require.NoError(t, renderErr, "%s RenderSingboxOutbounds", label)

		clientSocksPort, stopClient := spawnSingboxClient(t, label, singboxBin, outbounds)
		defer stopClient()

		client, cErr := httpClientViaSocks5(fmt.Sprintf("127.0.0.1:%d", clientSocksPort))
		require.NoError(t, cErr)
		client.Timeout = 10 * time.Second

		hitsBefore := crEcho.Hits()
		var lastStatus int
		var lastBody string
		var lastErr error
		eventually(t, label+" HTTP echo through cluster", 15*time.Second, func() bool {
			resp, gErr := client.Get(crEcho.URL("/" + label))
			if gErr != nil {
				lastErr = gErr
				return false
			}
			defer resp.Body.Close()
			buf := make([]byte, 512)
			n, _ := resp.Body.Read(buf)
			lastStatus = resp.StatusCode
			lastBody = string(buf[:n])
			return lastStatus == http.StatusOK && strings.Contains(lastBody, "cr-echo:/"+label+":")
		})
		require.Equal(t, http.StatusOK, lastStatus, "%s failed: status=%d body=%q err=%v", label, lastStatus, lastBody, lastErr)
		require.Greater(t, crEcho.Hits(), hitsBefore)
	}

	// 3. FastAddInbound on nodeB singbox: direct (trojan+TLS) & external chain_uri (vless+ws -> socksBackend).
	const (
		sbDirectTag    = "sb-e2e-direct"
		sbDirectRemark = "SBE2EDirect"
		sbExtChainTag  = "sb-e2e-ext-chain"
		sbExtRemark    = "SBE2EExtChain"
	)
	crFastAddOK(t, nodeA, map[string]any{
		"target":           nodeB.name,
		"tag":              sbDirectTag,
		"container":        "singbox",
		"protocol":         "trojan",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "direct",
		"groups":           []string{"default"},
		"remark":           sbDirectRemark,
	})
	t.Cleanup(func() { _, _ = crDeleteInbound(t, nodeA, nodeB.name, "singbox", sbDirectTag, true) })

	directSubURI := crWaitSubURIForRemark(t, nodeA, sbUser, sbPass, sbDirectRemark)
	assertSubTraffic(t, "singbox-cluster-direct", directSubURI)

	extSocks := newChainAuthSocks5Server(t, "extuser", "extpass-cluster-secret")
	crFastAddOK(t, nodeA, map[string]any{
		"target":           nodeB.name,
		"tag":              sbExtChainTag,
		"container":        "singbox",
		"protocol":         "vless",
		"transport":        "ws",
		"ws_path":          "/sb-ext-chain",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "chain",
		"chain_uri":        fmt.Sprintf("socks5://extuser:extpass-cluster-secret@127.0.0.1:%d", extSocks.Port()),
		"groups":           []string{"default"},
		"remark":           sbExtRemark,
	})
	t.Cleanup(func() { _, _ = crDeleteInbound(t, nodeA, nodeB.name, "singbox", sbExtChainTag, true) })

	extChainSubURI := crWaitSubURIForRemark(t, nodeA, sbUser, sbPass, sbExtRemark)
	extDialsBefore := extSocks.DialCount()
	assertSubTraffic(t, "singbox-cluster-ext-chain", extChainSubURI)
	require.Greater(t, extSocks.DialCount(), extDialsBefore, "external chain_uri must traverse upstream SOCKS5 backend")

	// 4. Verify HTTP GET /api/inbound returns unredacted native credentials while MCP get_inbound redacts them.
	for _, tc := range []struct {
		tag string
	}{
		{tag: sbDirectTag},
		{tag: sbExtChainTag},
	} {
		secrets := crReadInboundSecretsSQLite(t, crNodeDBPath(nodeB), "singbox", tc.tag)
		require.NotEmpty(t, secrets, "SQLite native_json for %s should contain credentials", tc.tag)

		q := url.Values{
			"target":    {nodeB.name},
			"src_tag":   {tc.tag},
			"container": {"singbox"},
		}
		httpCode, httpBody, httpErr := nodeA.apiGet("/api/inbound", q)
		requireOK(t, "GET /api/inbound", httpCode, httpBody, httpErr)
		var byNode map[string]string
		require.NoError(t, json.Unmarshal(httpBody, &byNode))
		rawDetailJSON := byNode[nodeB.name]
		var detail inbound.Detail
		require.NoError(t, json.Unmarshal([]byte(rawDetailJSON), &detail))
		require.Equal(t, contracts.ContainerSingbox, detail.Container)
		require.Equal(t, tc.tag, detail.Tag)
		require.NotEmpty(t, detail.Native)
		for _, sec := range secrets {
			require.Contains(t, string(httpBody), sec, "HTTP GET /api/inbound must return unredacted secret for %s", tc.tag)
		}

		mcpText, mcpRaw := crCallMCPToolRaw(t, nodeA, "get_inbound", map[string]any{
			"target":    nodeB.name,
			"src_tag":   tc.tag,
			"container": "singbox",
		})
		for _, sec := range secrets {
			require.NotContains(t, mcpText, sec, "MCP get_inbound text must redact secret for %s", tc.tag)
			require.NotContains(t, mcpRaw, sec, "MCP get_inbound raw payload must redact secret for %s", tc.tag)
		}
		require.Contains(t, mcpText, "[REDACTED]", "MCP get_inbound should include [REDACTED] markers for %s", tc.tag)
		// Cross-check SanitizeDetailJSONForMCP against the unredacted detail JSON.
		sanitized := inbound.SanitizeDetailJSONForMCP(rawDetailJSON)
		for _, sec := range secrets {
			require.NotContains(t, sanitized, sec, "SanitizeDetailJSONForMCP must redact secret for %s", tc.tag)
		}
		require.Contains(t, sanitized, "[REDACTED]")
	}

	// 5. Verify PUT /api/inbounds/groups updates /sub visibility cleanly.
	code, body, err = nodeA.apiPut("/api/inbounds/groups", map[string]any{
		"target":    nodeB.name,
		"container": "singbox",
		"name":      sbDirectTag,
		"groups":    []string{"vip-only"},
	})
	requireOK(t, "PUT /api/inbounds/groups restrict", code, body, err)

	eventually(t, "SBE2EDirect disappears from default user /sub", 15*time.Second, func() bool {
		uris, subErr := nodeA.getRawSub(sbUser, sbPass)
		if subErr != nil {
			return false
		}
		for _, u := range uris {
			if strings.Contains(u, sbDirectRemark) {
				return false
			}
		}
		return true
	})

	code, body, err = nodeA.apiPut("/api/inbounds/groups", map[string]any{
		"target":    nodeB.name,
		"container": "singbox",
		"name":      sbDirectTag,
		"groups":    []string{"default"},
	})
	requireOK(t, "PUT /api/inbounds/groups restore default", code, body, err)
	directSubURI = crWaitSubURIForRemark(t, nodeA, sbUser, sbPass, sbDirectRemark)
	assertSubTraffic(t, "singbox-cluster-after-group-restore", directSubURI)

	// 6. Cross-container cluster chain_target tests:
	//    (a) singbox ENTRY -> xray EXIT (if XRAY_BIN set)
	//    (b) xray / mihomo ENTRY -> singbox EXIT (skip if neither XRAY_BIN nor MIHOMO_BIN set)
	t.Run("singbox_entry_to_xray_exit", func(t *testing.T) {
		if xrayBin == "" {
			t.Skip("XRAY_BIN not set")
		}
		const (
			xrayExitTag = "xray-exit-for-sb"
			sbEntryTag  = "sb-entry-to-xray"
			sbEntryRmk  = "SBToXray"
		)
		crFastAddOK(t, nodeA, map[string]any{
			"target":       nodeA.name,
			"tag":          xrayExitTag,
			"container":    "xray",
			"protocol":     "vless",
			"transport":    "ws",
			"ws_path":      "/xray-exit-ws",
			"security":     "none",
			"inbound_type": "direct",
			"groups":       []string{"default"},
			"remark":       "XrayExitForSB",
		})
		defer func() { _, _ = crDeleteInbound(t, nodeA, nodeA.name, "xray", xrayExitTag, true) }()

		_, fastResp := crFastAddOK(t, nodeA, map[string]any{
			"target":           nodeB.name,
			"tag":              sbEntryTag,
			"container":        "singbox",
			"protocol":         "vless",
			"transport":        "ws",
			"ws_path":          "/sb-to-xray",
			"self_signed":      true,
			"skip_cert_verify": true,
			"inbound_type":     "chain",
			"chain_target": map[string]any{
				"node":      nodeA.name,
				"container": "xray",
				"inbound":   xrayExitTag,
			},
			"groups": []string{"default"},
			"remark": sbEntryRmk,
		})
		defer func() { _, _ = crDeleteInbound(t, nodeA, nodeB.name, "singbox", sbEntryTag, true) }()

		crAssertChainRefMatches(t, "sb->xray ChainRef", fastResp.ChainRef, nodeAInfo.NodeID, nodeA.name, "xray", xrayExitTag)

		relays := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeA)), "xray", xrayExitTag)
		require.NotEmpty(t, relays, "nodeA should provision chain relay for xray exit inbound")

		subURI := crWaitSubURIForRemark(t, nodeA, sbUser, sbPass, sbEntryRmk)
		assertSubTraffic(t, "sb-entry-to-xray-exit", subURI)
	})

	t.Run("cluster_entry_to_singbox_exit", func(t *testing.T) {
		if xrayBin == "" && mihomoBin == "" {
			t.Skip("neither XRAY_BIN nor MIHOMO_BIN is set")
		}
		const sbExitTag = "sb-exit-ss-for-cluster"
		crFastAddOK(t, nodeA, map[string]any{
			"target":       nodeB.name,
			"tag":          sbExitTag,
			"container":    "singbox",
			"protocol":     "ss",
			"inbound_type": "direct",
			"extra_params": map[string]string{
				"cipher": "2022-blake3-aes-256-gcm",
			},
			"groups": []string{"default"},
			"remark": "SBExitSS",
		})
		defer func() { _, _ = crDeleteInbound(t, nodeA, nodeB.name, "singbox", sbExitTag, true) }()

		if xrayBin != "" {
			const (
				xrayEntryTag = "xray-entry-to-sb"
				xrayEntryRmk = "XrayToSB"
			)
			_, fastResp := crFastAddOK(t, nodeA, map[string]any{
				"target":       nodeA.name,
				"tag":          xrayEntryTag,
				"container":    "xray",
				"protocol":     "vless",
				"transport":    "ws",
				"ws_path":      "/xray-to-sb",
				"security":     "none",
				"inbound_type": "chain",
				"chain_target": map[string]any{
					"node":      nodeB.name,
					"container": "singbox",
					"inbound":   sbExitTag,
				},
				"groups": []string{"default"},
				"remark": xrayEntryRmk,
			})
			crAssertChainRefMatches(t, "xray->sb ChainRef", fastResp.ChainRef, nodeBInfo.NodeID, nodeB.name, "singbox", sbExitTag)
			relays := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "singbox", sbExitTag)
			require.NotEmpty(t, relays, "nodeB should provision chain relay for singbox exit inbound")

			subURI := crWaitSubURIForRemark(t, nodeA, sbUser, sbPass, xrayEntryRmk)
			assertSubTraffic(t, "xray-entry-to-sb-exit", subURI)
			_, _ = crDeleteInbound(t, nodeA, nodeA.name, "xray", xrayEntryTag, true)
		}

		if mihomoBin != "" {
			const (
				mihomoEntryTag = "mihomo-entry-to-sb"
				mihomoEntryRmk = "MihomoToSB"
			)
			_, fastResp := crFastAddOK(t, nodeA, map[string]any{
				"target":           nodeA.name,
				"tag":              mihomoEntryTag,
				"container":        "mihomo",
				"protocol":         "trojan",
				"self_signed":      true,
				"skip_cert_verify": true,
				"inbound_type":     "chain",
				"chain_target": map[string]any{
					"node":      nodeB.name,
					"container": "singbox",
					"inbound":   sbExitTag,
				},
				"groups": []string{"default"},
				"remark": mihomoEntryRmk,
			})
			crAssertChainRefMatches(t, "mihomo->sb ChainRef", fastResp.ChainRef, nodeBInfo.NodeID, nodeB.name, "singbox", sbExitTag)

			subURI := crWaitSubURIForRemark(t, nodeA, sbUser, sbPass, mihomoEntryRmk)
			assertSubTraffic(t, "mihomo-entry-to-sb-exit", subURI)
			_, _ = crDeleteInbound(t, nodeA, nodeA.name, "mihomo", mihomoEntryTag, true)
		}
	})

	// 7. Dynamically disable singbox on nodeB via PUT /api/containers/singbox.
	code, body, err = nodeA.apiPut("/api/containers/singbox", map[string]any{
		"target":  nodeB.name,
		"enabled": false,
	})
	requireOK(t, "PUT /api/containers/singbox disable", code, body, err)

	var disableResp dynSetContainerResp
	require.NoError(t, json.Unmarshal(body, &disableResp))
	require.Empty(t, disableResp.Failed)
	require.False(t, disableResp.Nodes[nodeB.name].Enabled)
	require.Equal(t, "disabled", disableResp.Nodes[nodeB.name].State)
	require.False(t, readSQLiteContainerStates(t, filepath.Join(nodeB.dir, "data.db"))["singbox"])

	// Verify GET /api/containers?include_disabled=true confirms singbox is disabled and /sub drops singbox URIs.
	code, body, err = nodeA.apiGet("/api/containers", url.Values{
		"target":           {nodeB.name},
		"include_disabled": {"true"},
	})
	requireOK(t, "GET /api/containers after disable", code, body, err)
	var afterDisableList dynContainersListResp
	require.NoError(t, json.Unmarshal(body, &afterDisableList))
	sbDisabledDetail, foundAfter := findDetail(afterDisableList.Details[nodeB.name], "singbox")
	require.True(t, foundAfter)
	require.False(t, sbDisabledDetail.Enabled)
	require.Equal(t, "disabled", sbDisabledDetail.State)

	eventually(t, "nodeB singbox entries removed from user /sub after disable", 15*time.Second, func() bool {
		uris, subErr := nodeA.getRawSub(sbUser, sbPass)
		if subErr != nil {
			return false
		}
		for _, u := range uris {
			if strings.Contains(u, sbDirectRemark) || strings.Contains(u, sbExtRemark) {
				return false
			}
		}
		return true
	})
}
