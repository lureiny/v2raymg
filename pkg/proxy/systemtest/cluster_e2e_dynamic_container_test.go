//go:build integration

package systemtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"

	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
)

type dynContainerDetail struct {
	Type          string `json:"type"`
	SupportsChain bool   `json:"supports_chain"`
	Enabled       bool   `json:"enabled"`
	State         string `json:"state"`
	Version       string `json:"version"`
	Source        string `json:"source"`
}

type dynContainersListResp struct {
	Nodes   map[string][]string             `json:"nodes"`
	Failed  map[string]string               `json:"failed"`
	Details map[string][]dynContainerDetail `json:"details"`
}

type dynSetContainerResp struct {
	Nodes  map[string]dynContainerDetail `json:"nodes"`
	Failed map[string]string             `json:"failed"`
}

func readSQLiteContainerStates(t *testing.T, dbPath string) map[string]bool {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?mode=ro&_busy_timeout=5000")
	require.NoError(t, err)
	defer db.Close()

	rows, err := db.Query(`SELECT container_type, enabled FROM container_states`)
	require.NoError(t, err)
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var ct string
		var enabled int
		require.NoError(t, rows.Scan(&ct, &enabled))
		out[ct] = enabled != 0
	}
	require.NoError(t, rows.Err())
	return out
}

func restartNodeSameConfig(t *testing.T, c *e2eCluster, s *e2eServer) {
	t.Helper()
	s.shutdown()

	logs := &syncBuffer{}
	cmd := exec.Command(c.bin, "server", "--conf", s.cfgPath)
	cmd.Stdout = logs
	cmd.Stderr = logs
	require.NoError(t, cmd.Start())

	s.cmd = cmd
	s.logs = logs
	s.stopped = false
	t.Cleanup(func() {
		s.shutdown()
		if t.Failed() {
			t.Logf("%s logs after restart:\n%s", s.name, truncate(logs.String(), 8000))
		}
	})

	if err := s.waitReady(60 * time.Second); err != nil {
		t.Fatalf("%s did not come back with same config: %v\nlogs:\n%s", s.name, err, truncate(logs.String(), 6000))
	}
}

func findSubEntryByPort(uris []string, port int) (string, bool) {
	for _, u := range uris {
		node, err := codec.Decode(u)
		if err != nil {
			continue
		}
		if ss, ok := node.(*codec.ShadowsocksNode); ok && int(ss.Port) == port {
			return u, true
		}
	}
	return "", false
}

func findDetail(list []dynContainerDetail, containerType string) (dynContainerDetail, bool) {
	for _, d := range list {
		if d.Type == containerType {
			return d, true
		}
	}
	return dynContainerDetail{}, false
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func TestClusterE2E_DynamicContainerLifecycle(t *testing.T) {
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")
	tmpDir := t.TempDir()

	echoSrv := newChainEchoServer(t)

	c := startE2ECluster(t, tmpDir, clusterOpts{
		HeartbeatIntervalSec: 1,
		XrayBin:              xrayBin,
		MihomoBin:            mihomoBin,
	})
	for i := 0; i < 3; i++ {
		c.addEndNode(t)
	}
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	nodeA, nodeB, nodeC := c.ends[0], c.ends[1], c.ends[2]

	// -------------------------------------------------------------------------
	// 1. Upgrade bootstrap: config.yaml (xray: true, mihomo: true) seeded SQLite container_states.
	// -------------------------------------------------------------------------
	for _, node := range c.ends {
		states := readSQLiteContainerStates(t, filepath.Join(node.dir, "data.db"))
		require.True(t, states["xray"], "%s SQLite container_states should seed xray=true", node.name)
		require.True(t, states["mihomo"], "%s SQLite container_states should seed mihomo=true", node.name)
	}

	// -------------------------------------------------------------------------
	// 2. Create user + mihomo inbound + xray inbound on Node B; verify /sub & TCP forward ports.
	// -------------------------------------------------------------------------
	const (
		dynUser = "e2e-dyn-user"
		dynPass = "e2e-dyn-pass-12345"
	)
	code, body, err := nodeA.apiPost("/api/user", map[string]any{
		"target": "all",
		"user":   dynUser,
		"pwd":    dynPass,
		"role":   "normal",
		"ttl":    86400,
	})
	requireOK(t, "POST /api/user", code, body, err)
	t.Cleanup(func() {
		_, _, _ = nodeA.apiDelete("/api/user", map[string]any{"target": "all", "user": dynUser})
	})

	for _, s := range c.ends {
		s := s
		eventually(t, fmt.Sprintf("%s sees user %s", s.name, dynUser), 20*time.Second, func() bool {
			return userNames(t, s, s.name)[dynUser]
		})
	}

	const (
		mihomoTag = "dyn-mihomo-ss"
		xrayTag   = "dyn-xray-ss"
	)
	code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
		"target":       nodeB.name,
		"tag":          mihomoTag,
		"container":    "mihomo",
		"protocol":     "ss",
		"method":       "2022-blake3-aes-256-gcm",
		"inbound_type": "direct",
		"remark":       "DynMihomoB",
	})
	requireOK(t, "POST /api/inbound/fast mihomo on nodeB", code, body, err)

	code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
		"target":       nodeB.name,
		"tag":          xrayTag,
		"container":    "xray",
		"protocol":     "ss",
		"method":       "2022-blake3-aes-256-gcm",
		"inbound_type": "direct",
		"remark":       "DynXrayB",
	})
	requireOK(t, "POST /api/inbound/fast xray on nodeB", code, body, err)

	userJWT := loginBearer(t, nodeA, dynUser, dynPass)

	var mihomoPortBefore, xrayPortBefore int
	eventually(t, "nodeB mihomo & xray forward ports allocated and listening", 25*time.Second, func() bool {
		prof := fetchProfileInbounds(t, nodeA, userJWT)
		bInbs := prof[nodeB.name]
		mp := bInbs[mihomoTag].Port
		xp := bInbs[xrayTag].Port
		if mp > 0 && xp > 0 &&
			isPortOpen(fmt.Sprintf("127.0.0.1:%d", mp)) &&
			isPortOpen(fmt.Sprintf("127.0.0.1:%d", xp)) {
			mihomoPortBefore = mp
			xrayPortBefore = xp
			return true
		}
		return false
	})

	var mihomoSubURI, xraySubURI string
	eventually(t, "user /sub contains both nodeB mihomo & xray entries", 20*time.Second, func() bool {
		uris, subErr := nodeA.getRawSub(dynUser, dynPass)
		if subErr != nil {
			return false
		}
		mu, mOK := findSubEntryByPort(uris, mihomoPortBefore)
		xu, xOK := findSubEntryByPort(uris, xrayPortBefore)
		if mOK && xOK {
			mihomoSubURI = mu
			xraySubURI = xu
			return true
		}
		return false
	})

	// Verify real proxy echo on both nodeB mihomo & xray before disabling.
	mihomoClient := spawnMihomoSSClient(t, uniqueClientDir(t, tmpDir, "dyn-mihomo-before"), mihomoBin, mihomoSubURI)
	gotEcho, err := sendEchoViaSocks5(mihomoClient, "127.0.0.1", echoSrv.Port(), "before-disable-mihomo\n")
	require.NoError(t, err)
	require.Equal(t, "before-disable-mihomo\n", gotEcho)

	xrayClient := spawnXraySSClient(t, uniqueClientDir(t, tmpDir, "dyn-xray-before"), xrayBin, xraySubURI)
	gotEcho, err = sendEchoViaSocks5(xrayClient, "127.0.0.1", echoSrv.Port(), "before-disable-xray\n")
	require.NoError(t, err)
	require.Equal(t, "before-disable-xray\n", gotEcho)

	// -------------------------------------------------------------------------
	// 3. Disable mihomo on Node B from Node A -> verify lossless suspend + xray untouched.
	// -------------------------------------------------------------------------
	code, body, err = nodeA.apiPut("/api/containers/mihomo", map[string]any{
		"target":  nodeB.name,
		"enabled": false,
	})
	requireOK(t, "PUT /api/containers/mihomo disable nodeB", code, body, err)

	var disableResp dynSetContainerResp
	require.NoError(t, json.Unmarshal(body, &disableResp))
	require.Empty(t, disableResp.Failed)
	require.False(t, disableResp.Nodes[nodeB.name].Enabled)
	require.Equal(t, "disabled", disableResp.Nodes[nodeB.name].State)
	require.Equal(t, "runtime", disableResp.Nodes[nodeB.name].Source)

	// GET /api/containers?target=all drops mihomo from nodeB only.
	code, body, err = nodeA.apiGet("/api/containers", url.Values{"target": {"all"}})
	requireOK(t, "GET /api/containers after disable", code, body, err)
	var activeList dynContainersListResp
	require.NoError(t, json.Unmarshal(body, &activeList))
	require.False(t, containsString(activeList.Nodes[nodeB.name], "mihomo"))
	require.True(t, containsString(activeList.Nodes[nodeB.name], "xray"))
	require.True(t, containsString(activeList.Nodes[nodeA.name], "mihomo"))
	require.True(t, containsString(activeList.Nodes[nodeC.name], "mihomo"))

	// GET /api/containers?include_disabled=true&target=all shows mihomo disabled on nodeB.
	code, body, err = nodeA.apiGet("/api/containers", url.Values{
		"target":           {"all"},
		"include_disabled": {"true"},
	})
	requireOK(t, "GET /api/containers?include_disabled=true after disable", code, body, err)
	var fullList dynContainersListResp
	require.NoError(t, json.Unmarshal(body, &fullList))
	require.False(t, containsString(fullList.Nodes[nodeB.name], "mihomo"))
	miDetail, ok := findDetail(fullList.Details[nodeB.name], "mihomo")
	require.True(t, ok, "details[%s] missing mihomo", nodeB.name)
	require.False(t, miDetail.Enabled)
	require.Equal(t, "disabled", miDetail.State)
	require.Equal(t, "runtime", miDetail.Source)

	// Node B's mihomo forward port stops accepting TCP connections and /sub drops it,
	// while Node B's xray forward port and data plane stay reachable uninterrupted.
	eventually(t, "nodeB mihomo forward port closes", 15*time.Second, func() bool {
		return !isPortOpen(fmt.Sprintf("127.0.0.1:%d", mihomoPortBefore))
	})
	eventually(t, "user /sub drops nodeB mihomo while keeping nodeB xray", 20*time.Second, func() bool {
		uris, subErr := nodeA.getRawSub(dynUser, dynPass)
		if subErr != nil {
			return false
		}
		_, hasM := findSubEntryByPort(uris, mihomoPortBefore)
		_, hasX := findSubEntryByPort(uris, xrayPortBefore)
		return !hasM && hasX
	})
	require.True(t, isPortOpen(fmt.Sprintf("127.0.0.1:%d", xrayPortBefore)), "nodeB xray forward port must remain open")
	gotEcho, err = sendEchoViaSocks5(xrayClient, "127.0.0.1", echoSrv.Port(), "during-mihomo-disable-xray\n")
	require.NoError(t, err)
	require.Equal(t, "during-mihomo-disable-xray\n", gotEcho)

	// -------------------------------------------------------------------------
	// 4. Re-enable mihomo on Node B -> exact same forward port & inbound restored!
	// -------------------------------------------------------------------------
	code, body, err = nodeA.apiPut("/api/containers/mihomo", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
	})
	requireOK(t, "PUT /api/containers/mihomo enable nodeB", code, body, err)

	var enableResp dynSetContainerResp
	require.NoError(t, json.Unmarshal(body, &enableResp))
	require.Empty(t, enableResp.Failed)
	require.True(t, enableResp.Nodes[nodeB.name].Enabled)
	require.Equal(t, "running", enableResp.Nodes[nodeB.name].State)

	// Persisted mihomo inbound is restored intact in GET /api/inbounds.
	inbMap := fetchAdminInbounds(t, nodeA, nodeB.name, nil)
	require.Contains(t, inbMap[nodeB.name], mihomoTag)
	require.Equal(t, "mihomo", inbMap[nodeB.name][mihomoTag].Container)

	// User gets the EXACT SAME forward port (PortMappings preserved!) and /sub recovers cleanly.
	eventually(t, "nodeB mihomo forward port restored at exact same port", 25*time.Second, func() bool {
		prof := fetchProfileInbounds(t, nodeA, userJWT)
		mp := prof[nodeB.name][mihomoTag].Port
		return mp == mihomoPortBefore && isPortOpen(fmt.Sprintf("127.0.0.1:%d", mihomoPortBefore))
	})
	var recoveredMihomoURI string
	eventually(t, "user /sub recovers nodeB mihomo entry on exact same port", 20*time.Second, func() bool {
		uris, subErr := nodeA.getRawSub(dynUser, dynPass)
		if subErr != nil {
			return false
		}
		mu, mOK := findSubEntryByPort(uris, mihomoPortBefore)
		_, xOK := findSubEntryByPort(uris, xrayPortBefore)
		if mOK && xOK {
			recoveredMihomoURI = mu
			return true
		}
		return false
	})
	mihomoRecoveredClient := spawnMihomoSSClient(t, uniqueClientDir(t, tmpDir, "dyn-mihomo-recovered"), mihomoBin, recoveredMihomoURI)
	gotEcho, err = sendEchoViaSocks5(mihomoRecoveredClient, "127.0.0.1", echoSrv.Port(), "after-enable-mihomo\n")
	require.NoError(t, err)
	require.Equal(t, "after-enable-mihomo\n", gotEcho)

	// -------------------------------------------------------------------------
	// 5. Process restart precedence & deprecation warning.
	// -------------------------------------------------------------------------
	code, body, err = nodeA.apiPut("/api/containers/mihomo", map[string]any{
		"target":  nodeB.name,
		"enabled": false,
	})
	requireOK(t, "PUT /api/containers/mihomo disable before restart", code, body, err)

	// Confirm Node B's original config.yaml still says mihomo enabled: true!
	rawCfg, err := os.ReadFile(nodeB.cfgPath)
	require.NoError(t, err)
	var cfgDoc struct {
		Containers struct {
			Containers []struct {
				Type    string `yaml:"type"`
				Enabled bool   `yaml:"enabled"`
			} `yaml:"containers"`
		} `yaml:"containers"`
	}
	require.NoError(t, yaml.Unmarshal(rawCfg, &cfgDoc))
	foundMihomoEnabledTrue := false
	for _, entry := range cfgDoc.Containers.Containers {
		if entry.Type == "mihomo" && entry.Enabled {
			foundMihomoEnabledTrue = true
		}
	}
	require.True(t, foundMihomoEnabledTrue, "original nodeB config.yaml must still have mihomo enabled: true")

	restartNodeSameConfig(t, c, nodeB)
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	// SQLite wins: mihomo stays disabled on Node B after restart with original config.yaml.
	code, body, err = nodeA.apiGet("/api/containers", url.Values{
		"target":           {"all"},
		"include_disabled": {"true"},
	})
	requireOK(t, "GET /api/containers after nodeB restart", code, body, err)
	var postRestartList dynContainersListResp
	require.NoError(t, json.Unmarshal(body, &postRestartList))
	require.False(t, containsString(postRestartList.Nodes[nodeB.name], "mihomo"))
	require.True(t, containsString(postRestartList.Nodes[nodeB.name], "xray"))
	miPost, ok := findDetail(postRestartList.Details[nodeB.name], "mihomo")
	require.True(t, ok)
	require.False(t, miPost.Enabled)
	require.Equal(t, "disabled", miPost.State)

	// Verify Node B logs show BOTH SQLite-vs-config divergence warning AND deprecation warning.
	nodeBLogs := nodeB.logs.String()
	require.Contains(t, nodeBLogs, "container state in SQLite differs from config; SQLite takes precedence")
	require.Contains(t, nodeBLogs, "configuring or toggling containers in the config file is deprecated")

	// Verify xray on Node B still works after restart.
	eventually(t, "nodeB xray port works after restart", 20*time.Second, func() bool {
		return isPortOpen(fmt.Sprintf("127.0.0.1:%d", xrayPortBefore))
	})
	gotEcho, err = sendEchoViaSocks5(xrayClient, "127.0.0.1", echoSrv.Port(), "after-nodeb-restart-xray\n")
	require.NoError(t, err)
	require.Equal(t, "after-nodeb-restart-xray\n", gotEcho)

	// -------------------------------------------------------------------------
	// 6. MCP list_containers(include_disabled=true) + set_container_enabled round-trip.
	// -------------------------------------------------------------------------
	c.restartWithConfigEdit(t, nodeA, "enable mcp read_write", func(endNode map[string]any) {
		endNode["mcp"] = map[string]any{
			"enabled":   true,
			"read_only": false,
		}
	})
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	ctx := context.Background()
	adminSess := connectE2EMCPClient(t, nodeA.baseURL, map[string]string{"X-Token": nodeA.token})

	res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_containers",
		Arguments: map[string]any{"target": "all", "include_disabled": true},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, "list_containers returned IsError: %s", extractE2EMCPText(t, res))
	var mcpListBefore dynContainersListResp
	require.NoError(t, json.Unmarshal([]byte(extractE2EMCPText(t, res)), &mcpListBefore))
	require.False(t, containsString(mcpListBefore.Nodes[nodeB.name], "mihomo"))
	miBefore, ok := findDetail(mcpListBefore.Details[nodeB.name], "mihomo")
	require.True(t, ok)
	require.False(t, miBefore.Enabled)
	require.Equal(t, "disabled", miBefore.State)

	// Enable mihomo on nodeB via MCP set_container_enabled.
	res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name: "set_container_enabled",
		Arguments: map[string]any{
			"type":    "mihomo",
			"target":  nodeB.name,
			"enabled": true,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, "set_container_enabled(true) returned IsError: %s", extractE2EMCPText(t, res))
	var mcpEnableResp dynSetContainerResp
	require.NoError(t, json.Unmarshal([]byte(extractE2EMCPText(t, res)), &mcpEnableResp))
	require.True(t, mcpEnableResp.Nodes[nodeB.name].Enabled)
	require.Equal(t, "running", mcpEnableResp.Nodes[nodeB.name].State)

	eventually(t, "nodeB mihomo forward port recovers via MCP enable", 25*time.Second, func() bool {
		return isPortOpen(fmt.Sprintf("127.0.0.1:%d", mihomoPortBefore))
	})

	// Disable mihomo on nodeB via MCP set_container_enabled and verify via list_containers.
	res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name: "set_container_enabled",
		Arguments: map[string]any{
			"type":    "mihomo",
			"target":  nodeB.name,
			"enabled": false,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, "set_container_enabled(false) returned IsError: %s", extractE2EMCPText(t, res))

	res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_containers",
		Arguments: map[string]any{"target": nodeB.name, "include_disabled": true},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	var mcpListAfter dynContainersListResp
	require.NoError(t, json.Unmarshal([]byte(extractE2EMCPText(t, res)), &mcpListAfter))
	require.False(t, containsString(mcpListAfter.Nodes[nodeB.name], "mihomo"))
	miAfter, ok := findDetail(mcpListAfter.Details[nodeB.name], "mihomo")
	require.True(t, ok)
	require.False(t, miAfter.Enabled)
	require.Equal(t, "disabled", miAfter.State)

	// -------------------------------------------------------------------------
	// 7. Reject restricted runtime config overrides while allowing safe override.
	// -------------------------------------------------------------------------
	for _, restricted := range []map[string]any{
		{"binary_path": "/tmp/evil"},
		{"config_file_path": "/tmp/evil.yaml"},
		{"data_dir": "/tmp/evil-data"},
	} {
		badCode, badBody, badErr := nodeA.apiPut("/api/containers/mihomo", map[string]any{
			"target":  nodeB.name,
			"enabled": true,
			"config":  restricted,
		})
		require.NoError(t, badErr)
		require.NotEqual(t, http.StatusOK, badCode, "restricted config %v must fail; body=%s", restricted, string(badBody))
		require.Contains(t, string(badBody), "not allowed")
	}

	// Safe mihomo runtime config override (new external_controller port + secret) succeeds.
	safeMihomoAPIPort, err := freeTCPPort()
	require.NoError(t, err)
	code, body, err = nodeA.apiPut("/api/containers/mihomo", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
		"config": map[string]any{
			"external_controller": fmt.Sprintf("127.0.0.1:%d", safeMihomoAPIPort),
			"secret":              "e2e-safe-runtime-secret",
		},
	})
	requireOK(t, "PUT /api/containers/mihomo safe config override", code, body, err)

	var safeEnableResp dynSetContainerResp
	require.NoError(t, json.Unmarshal(body, &safeEnableResp))
	require.True(t, safeEnableResp.Nodes[nodeB.name].Enabled)
	require.Equal(t, "running", safeEnableResp.Nodes[nodeB.name].State)
	require.NotEmpty(t, safeEnableResp.Nodes[nodeB.name].Version)

	eventually(t, "mihomo listening on overridden external_controller port", 15*time.Second, func() bool {
		return isPortOpen(fmt.Sprintf("127.0.0.1:%d", safeMihomoAPIPort)) &&
			isPortOpen(fmt.Sprintf("127.0.0.1:%d", mihomoPortBefore))
	})
	var safeMihomoURI string
	eventually(t, "user /sub recovers mihomo after safe config override", 20*time.Second, func() bool {
		uris, subErr := nodeA.getRawSub(dynUser, dynPass)
		if subErr != nil {
			return false
		}
		mu, mOK := findSubEntryByPort(uris, mihomoPortBefore)
		if mOK {
			safeMihomoURI = mu
			return true
		}
		return false
	})
	mihomoSafeClient := spawnMihomoSSClient(t, uniqueClientDir(t, tmpDir, "dyn-mihomo-safe-cfg"), mihomoBin, safeMihomoURI)
	gotEcho, err = sendEchoViaSocks5(mihomoSafeClient, "127.0.0.1", echoSrv.Port(), "after-safe-mihomo-override\n")
	require.NoError(t, err)
	require.Equal(t, "after-safe-mihomo-override\n", gotEcho)

	// -------------------------------------------------------------------------
	// 8. Xray dynamic disable -> GET /api/containers -> re-enable -> Version & proxy work.
	// -------------------------------------------------------------------------
	code, body, err = nodeA.apiPut("/api/containers/xray", map[string]any{
		"target":  nodeB.name,
		"enabled": false,
	})
	requireOK(t, "PUT /api/containers/xray disable nodeB", code, body, err)
	var xrayDisResp dynSetContainerResp
	require.NoError(t, json.Unmarshal(body, &xrayDisResp))
	require.False(t, xrayDisResp.Nodes[nodeB.name].Enabled)
	require.Equal(t, "disabled", xrayDisResp.Nodes[nodeB.name].State)

	// Verify GET /api/containers (default vs include_disabled=true) reflects xray disabled on nodeB.
	code, body, err = nodeA.apiGet("/api/containers", url.Values{"target": {"all"}})
	requireOK(t, "GET /api/containers after xray disable", code, body, err)
	var activeAfterXrayDis dynContainersListResp
	require.NoError(t, json.Unmarshal(body, &activeAfterXrayDis))
	require.False(t, containsString(activeAfterXrayDis.Nodes[nodeB.name], "xray"))
	require.True(t, containsString(activeAfterXrayDis.Nodes[nodeB.name], "mihomo"))
	require.True(t, containsString(activeAfterXrayDis.Nodes[nodeA.name], "xray"))

	code, body, err = nodeA.apiGet("/api/containers", url.Values{
		"target":           {nodeB.name},
		"include_disabled": {"true"},
	})
	requireOK(t, "GET /api/containers?include_disabled=true after xray disable", code, body, err)
	var fullAfterXrayDis dynContainersListResp
	require.NoError(t, json.Unmarshal(body, &fullAfterXrayDis))
	require.False(t, containsString(fullAfterXrayDis.Nodes[nodeB.name], "xray"))
	xrayDisDetail, ok := findDetail(fullAfterXrayDis.Details[nodeB.name], "xray")
	require.True(t, ok, "details[%s] missing disabled xray", nodeB.name)
	require.False(t, xrayDisDetail.Enabled)
	require.Equal(t, "disabled", xrayDisDetail.State)

	eventually(t, "nodeB xray forward port closes after disable", 15*time.Second, func() bool {
		return !isPortOpen(fmt.Sprintf("127.0.0.1:%d", xrayPortBefore))
	})
	eventually(t, "user /sub drops nodeB xray while keeping mihomo", 20*time.Second, func() bool {
		uris, subErr := nodeA.getRawSub(dynUser, dynPass)
		if subErr != nil {
			return false
		}
		_, hasM := findSubEntryByPort(uris, mihomoPortBefore)
		_, hasX := findSubEntryByPort(uris, xrayPortBefore)
		return hasM && !hasX
	})

	// Restricted config override on disabled xray must also be rejected.
	badXCode, badXBody, badXErr := nodeA.apiPut("/api/containers/xray", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
		"config":  map[string]any{"config_file": "/tmp/evil-xray.json"},
	})
	require.NoError(t, badXErr)
	require.NotEqual(t, http.StatusOK, badXCode, "restricted xray config_file must fail; body=%s", string(badXBody))
	require.Contains(t, string(badXBody), "not allowed")

	// Re-enable xray on nodeB and verify non-empty Version and restored inbound/proxy.
	code, body, err = nodeA.apiPut("/api/containers/xray", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
	})
	requireOK(t, "PUT /api/containers/xray enable nodeB", code, body, err)
	var xrayEnResp dynSetContainerResp
	require.NoError(t, json.Unmarshal(body, &xrayEnResp))
	require.True(t, xrayEnResp.Nodes[nodeB.name].Enabled)
	require.Equal(t, "running", xrayEnResp.Nodes[nodeB.name].State)
	require.NotEmpty(t, xrayEnResp.Nodes[nodeB.name].Version, "re-enabled xray Version must be non-empty")

	code, body, err = nodeA.apiGet("/api/containers", url.Values{"target": {nodeB.name}})
	requireOK(t, "GET /api/containers after xray re-enable", code, body, err)
	var afterXrayEn dynContainersListResp
	require.NoError(t, json.Unmarshal(body, &afterXrayEn))
	require.True(t, containsString(afterXrayEn.Nodes[nodeB.name], "xray"))
	xrayEnDetail, ok := findDetail(afterXrayEn.Details[nodeB.name], "xray")
	require.True(t, ok)
	require.True(t, xrayEnDetail.Enabled)
	require.NotEmpty(t, xrayEnDetail.Version)

	inbAfterXrayEn := fetchAdminInbounds(t, nodeA, nodeB.name, nil)
	require.Contains(t, inbAfterXrayEn[nodeB.name], xrayTag)
	require.Equal(t, "xray", inbAfterXrayEn[nodeB.name][xrayTag].Container)

	eventually(t, "nodeB xray forward port restored at exact same port", 25*time.Second, func() bool {
		prof := fetchProfileInbounds(t, nodeA, userJWT)
		xp := prof[nodeB.name][xrayTag].Port
		return xp == xrayPortBefore && isPortOpen(fmt.Sprintf("127.0.0.1:%d", xrayPortBefore))
	})
	var recoveredXrayURI string
	eventually(t, "user /sub recovers nodeB xray entry", 20*time.Second, func() bool {
		uris, subErr := nodeA.getRawSub(dynUser, dynPass)
		if subErr != nil {
			return false
		}
		xu, xOK := findSubEntryByPort(uris, xrayPortBefore)
		if xOK {
			recoveredXrayURI = xu
			return true
		}
		return false
	})
	xrayRecoveredClient := spawnXraySSClient(t, uniqueClientDir(t, tmpDir, "dyn-xray-recovered"), xrayBin, recoveredXrayURI)
	gotEcho, err = sendEchoViaSocks5(xrayRecoveredClient, "127.0.0.1", echoSrv.Port(), "after-enable-xray\n")
	require.NoError(t, err)
	require.Equal(t, "after-enable-xray\n", gotEcho)
}

func TestClusterE2E_DynamicContainer_ModeAAndConfigSafety(t *testing.T) {
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")
	tmpDir := t.TempDir()

	hystBin := createStubContainerBin(t, tmpDir, "stub-hysteria")
	snellBin := createStubContainerBin(t, tmpDir, "stub-snell")

	c := startE2ECluster(t, tmpDir, clusterOpts{
		HeartbeatIntervalSec: 1,
		XrayBin:              xrayBin,
		MihomoBin:            mihomoBin,
		HystBin:              hystBin,
		SnellBin:             snellBin,
	})
	for i := 0; i < 3; i++ {
		c.addEndNode(t)
	}
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	nodeA, nodeB := c.ends[0], c.ends[1]

	const (
		modeAUser = "e2e-modea-user"
		modeAPass = "e2e-modea-pass-12345"
	)
	code, body, err := nodeA.apiPost("/api/user", map[string]any{
		"target": nodeA.name,
		"user":   modeAUser,
		"pwd":    modeAPass,
		"role":   "normal",
		"ttl":    86400,
	})
	requireOK(t, "POST /api/user modea", code, body, err)
	t.Cleanup(func() {
		_, _, _ = nodeA.apiDelete("/api/user", map[string]any{"target": nodeA.name, "user": modeAUser})
	})
	for _, s := range c.ends {
		s := s
		eventually(t, fmt.Sprintf("%s sees user %s", s.name, modeAUser), 20*time.Second, func() bool {
			return userNames(t, s, s.name)[modeAUser]
		})
	}

	code, body, err = nodeB.apiGet("/api/user", url.Values{"target": {nodeB.name}})
	requireOK(t, "GET /api/user on nodeB for auth_token", code, body, err)
	var usersMap map[string][]struct {
		Name      string `json:"name"`
		AuthToken string `json:"auth_token"`
	}
	require.NoError(t, json.Unmarshal(body, &usersMap))
	var modeAAuthToken string
	for _, u := range usersMap[nodeB.name] {
		if u.Name == modeAUser {
			modeAAuthToken = u.AuthToken
			break
		}
	}
	require.NotEmpty(t, modeAAuthToken, "modeAUser auth_token must be populated on nodeB")

	assertAuthHysteria2 := func(wantStatus int, wantOK bool) {
		t.Helper()
		st, respBody, reqErr := nodeB.apiPost("/api/authHysteria2", map[string]any{
			"addr": "127.0.0.1:12345",
			"auth": modeAAuthToken,
			"tx":   0,
		})
		require.NoError(t, reqErr)
		require.Equal(t, wantStatus, st, "POST /api/authHysteria2 body=%s", string(respBody))
		var parsed struct {
			OK bool   `json:"ok"`
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(respBody, &parsed))
		require.Equal(t, wantOK, parsed.OK)
		if wantOK {
			require.Equal(t, modeAUser, parsed.ID)
		}
	}

	// 1. Live AuthHysteria2 succeeds when hysteria container and hysteria-default inbound are enabled.
	assertAuthHysteria2(http.StatusOK, true)

	// 2. Disable hysteria container -> live AuthHysteria2 returns 403 -> re-enable -> returns 200.
	code, body, err = nodeA.apiPut("/api/containers/hysteria", map[string]any{
		"target":  nodeB.name,
		"enabled": false,
	})
	requireOK(t, "PUT /api/containers/hysteria disable", code, body, err)
	assertAuthHysteria2(http.StatusForbidden, false)

	code, body, err = nodeA.apiGet("/api/containers", url.Values{
		"target":           {nodeB.name},
		"include_disabled": {"true"},
	})
	requireOK(t, "GET /api/containers after hysteria disable", code, body, err)
	var hyDisList dynContainersListResp
	require.NoError(t, json.Unmarshal(body, &hyDisList))
	require.False(t, containsString(hyDisList.Nodes[nodeB.name], "hysteria"))
	hyDetail, ok := findDetail(hyDisList.Details[nodeB.name], "hysteria")
	require.True(t, ok)
	require.False(t, hyDetail.Enabled)
	require.Equal(t, "disabled", hyDetail.State)

	code, body, err = nodeA.apiPut("/api/containers/hysteria", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
	})
	requireOK(t, "PUT /api/containers/hysteria re-enable", code, body, err)
	assertAuthHysteria2(http.StatusOK, true)

	// 3. Snell disable -> reject binary_path -> safe port override succeeds.
	code, body, err = nodeA.apiPut("/api/containers/snell", map[string]any{
		"target":  nodeB.name,
		"enabled": false,
	})
	requireOK(t, "PUT /api/containers/snell disable", code, body, err)

	badCode, badBody, badErr := nodeA.apiPut("/api/containers/snell", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
		"config":  map[string]any{"binary_path": "/tmp/evil"},
	})
	require.NoError(t, badErr)
	require.NotEqual(t, http.StatusOK, badCode, "restricted binary_path on snell must fail; body=%s", string(badBody))
	require.Contains(t, string(badBody), "not allowed")

	newSnellPort, err := freeTCPPort()
	require.NoError(t, err)
	code, body, err = nodeA.apiPut("/api/containers/snell", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
		"config":  map[string]any{"port": newSnellPort},
	})
	requireOK(t, "PUT /api/containers/snell safe port override", code, body, err)

	code, body, err = nodeA.apiGet("/api/inbound", url.Values{
		"target":    {nodeB.name},
		"src_tag":   {"snell-default"},
		"container": {"snell"},
	})
	requireOK(t, "GET /api/inbound snell-default after port override", code, body, err)
	var snellDetailMap map[string]string
	require.NoError(t, json.Unmarshal(body, &snellDetailMap))
	var snellDetail struct {
		Port int `json:"port"`
	}
	require.NoError(t, json.Unmarshal([]byte(snellDetailMap[nodeB.name]), &snellDetail))
	require.Equal(t, newSnellPort, snellDetail.Port)

	// 4. DELETE /api/inbounds (inboundEnabled=false) stays fail-closed across container disable/re-enable.
	for _, tc := range []struct {
		container string
		tag       string
	}{
		{"hysteria", "hysteria-default"},
		{"snell", "snell-default"},
	} {
		delCode, delBody, delErr := nodeA.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeB.name,
			"container": tc.container,
			"name":      tc.tag,
		})
		requireOK(t, "DELETE /api/inbounds "+tc.tag, delCode, delBody, delErr)
	}
	inbAfterDel := fetchAdminInbounds(t, nodeA, nodeB.name, nil)
	require.NotContains(t, inbAfterDel[nodeB.name], "hysteria-default")
	require.NotContains(t, inbAfterDel[nodeB.name], "snell-default")
	assertAuthHysteria2(http.StatusForbidden, false)

	// Cycle container disable -> re-enable for both hysteria and snell.
	for _, ct := range []string{"hysteria", "snell"} {
		c1, b1, e1 := nodeA.apiPut("/api/containers/"+ct, map[string]any{
			"target":  nodeB.name,
			"enabled": false,
		})
		requireOK(t, "disable "+ct+" after inbound delete", c1, b1, e1)

		c2, b2, e2 := nodeA.apiPut("/api/containers/"+ct, map[string]any{
			"target":  nodeB.name,
			"enabled": true,
		})
		requireOK(t, "re-enable "+ct+" after inbound delete", c2, b2, e2)
	}

	// Both Mode A inbounds must remain disabled (fail-closed) and AuthHysteria2 must stay 403.
	inbAfterCycle := fetchAdminInbounds(t, nodeA, nodeB.name, nil)
	require.NotContains(t, inbAfterCycle[nodeB.name], "hysteria-default", "deleted hysteria-default must stay fail-closed after container disable/re-enable")
	require.NotContains(t, inbAfterCycle[nodeB.name], "snell-default", "deleted snell-default must stay fail-closed after container disable/re-enable")
	assertAuthHysteria2(http.StatusForbidden, false)

	// Re-enabling hysteria-default via FastAddInbound restores AuthHysteria2 -> 200.
	code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
		"target":       nodeB.name,
		"tag":          "hysteria-default",
		"container":    "hysteria",
		"protocol":     "hysteria2",
		"inbound_type": "direct",
	})
	requireOK(t, "POST /api/inbound/fast re-enable hysteria-default", code, body, err)
	assertAuthHysteria2(http.StatusOK, true)
	require.True(t, strings.Contains(string(body), "ok"))
}
