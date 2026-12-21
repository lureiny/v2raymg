//go:build integration

package systemtest

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/mihomo"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/snell"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/xray"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

type crChainRefView struct {
	ExitNodeID     string `json:"exit_node_id"`
	ExitNodeName   string `json:"exit_node_name"`
	ExitContainer  string `json:"exit_container"`
	ExitInboundTag string `json:"exit_inbound_tag"`
	RelayID        string `json:"relay_id"`
}

type crInboundSummaryView struct {
	Container     string          `json:"container"`
	Name          string          `json:"name"`
	InboundType   string          `json:"inbound_type,omitempty"`
	Groups        []string        `json:"groups,omitempty"`
	Remark        string          `json:"remark,omitempty"`
	ChainProtocol string          `json:"chain_protocol,omitempty"`
	ChainTarget   string          `json:"chain_target,omitempty"`
	OutboundTag   string          `json:"outbound_tag,omitempty"`
	ChainRef      *crChainRefView `json:"chain_ref,omitempty"`
}

type crInboundDetailView struct {
	Container     string          `json:"container"`
	Name          string          `json:"name"`
	Port          int             `json:"port"`
	InboundType   string          `json:"inbound_type,omitempty"`
	Groups        []string        `json:"groups,omitempty"`
	Remark        string          `json:"remark,omitempty"`
	ChainProtocol string          `json:"chain_protocol,omitempty"`
	ChainTarget   string          `json:"chain_target,omitempty"`
	OutboundTag   string          `json:"outbound_tag,omitempty"`
	ChainRef      *crChainRefView `json:"chain_ref,omitempty"`
	Native        map[string]any  `json:"native,omitempty"`
	Extensions    map[string]any  `json:"extensions,omitempty"`
}

type crFastAddRespView struct {
	Code        int             `json:"code"`
	Msg         string          `json:"msg"`
	Tag         string          `json:"tag"`
	OutboundTag string          `json:"outbound_tag,omitempty"`
	ChainRef    *crChainRefView `json:"chain_ref,omitempty"`
	Results     []struct {
		Node        string          `json:"node"`
		Code        int             `json:"code"`
		Msg         string          `json:"msg"`
		Tag         string          `json:"tag"`
		OutboundTag string          `json:"outbound_tag,omitempty"`
		ChainRef    *crChainRefView `json:"chain_ref,omitempty"`
	} `json:"results,omitempty"`
}

type crRelayRow struct {
	RelayID          string
	ContainerType    string
	InboundTag       string
	BindPort         int
	Network          string
	AuthToken        string
	SourceNodeID     string
	SourceNodeName   string
	SourceInboundTag string
}

type crHTTPEcho struct {
	srv  *httptest.Server
	hits atomic.Int64
}

func crNewHTTPEchoServer(t *testing.T) *crHTTPEcho {
	t.Helper()
	e := &crHTTPEcho{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := e.hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "cr-echo:%s:%d", r.URL.Path, n)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *crHTTPEcho) URL(path string) string {
	return e.srv.URL + path
}

func (e *crHTTPEcho) Hits() int64 {
	return e.hits.Load()
}

func crStartCluster(t *testing.T) (*e2eCluster, string, string) {
	t.Helper()
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")
	tmpDir := t.TempDir()
	c := startE2ECluster(t, tmpDir, clusterOpts{
		HeartbeatIntervalSec:     1,
		XrayBin:                  xrayBin,
		MihomoBin:                mihomoBin,
		AllowLoopbackChainTarget: true,
	})
	return c, xrayBin, mihomoBin
}

func crAddClusterUser(t *testing.T, entry *e2eServer, username, password string, nodes ...*e2eServer) {
	t.Helper()
	code, body, err := entry.apiPost("/api/user", map[string]any{
		"target": "all",
		"user":   username,
		"pwd":    password,
		"role":   "normal",
		"ttl":    86400,
		"group":  "default",
	})
	requireOK(t, "POST /api/user", code, body, err)

	for _, n := range nodes {
		eventually(t, "user synced to "+n.name, 20*time.Second, func() bool {
			return userNames(t, n, n.name)[username]
		})
	}
}

func crFastAdd(t *testing.T, srv *e2eServer, payload map[string]any) (int, []byte, crFastAddRespView) {
	t.Helper()
	code, body, err := srv.apiPost("/api/inbound/fast", payload)
	if err != nil {
		t.Fatalf("POST /api/inbound/fast transport error: %v", err)
	}
	var parsed crFastAddRespView
	_ = json.Unmarshal(body, &parsed)
	return code, body, parsed
}

func crFastAddOK(t *testing.T, srv *e2eServer, payload map[string]any) ([]byte, crFastAddRespView) {
	t.Helper()
	code, body, parsed := crFastAdd(t, srv, payload)
	if code < 200 || code >= 300 || parsed.Code != 0 {
		t.Fatalf("POST /api/inbound/fast failed (status=%d): %s", code, string(body))
	}
	return body, parsed
}

func crDeleteInbound(t *testing.T, srv *e2eServer, targetNode, containerName, tag string, force bool) (int, []byte) {
	t.Helper()
	return crDeleteInboundWithOpts(t, srv, targetNode, containerName, tag, force, false)
}

func crDeleteInboundWithOpts(t *testing.T, srv *e2eServer, targetNode, containerName, tag string, force, deleteOutbound bool) (int, []byte) {
	t.Helper()
	payload := map[string]any{
		"target":    targetNode,
		"container": containerName,
		"name":      tag,
		"force":     force,
	}
	if deleteOutbound {
		payload["delete_outbound"] = true
	}
	code, body, err := srv.apiDelete("/api/inbounds", payload)
	if err != nil {
		t.Fatalf("DELETE /api/inbounds transport error: %v", err)
	}
	return code, body
}

func crDeleteOutbound(t *testing.T, srv *e2eServer, targetNode, containerName, tag string) (int, []byte) {
	t.Helper()
	q := url.Values{
		"target":    {targetNode},
		"container": {containerName},
	}
	code, body, err := srv.apiDelete("/api/outbounds/"+url.PathEscape(tag)+"?"+q.Encode(), nil)
	if err != nil {
		t.Fatalf("DELETE /api/outbounds/%s transport error: %v", tag, err)
	}
	return code, body
}

func crFetchInbounds(t *testing.T, srv *e2eServer, target string) (map[string][]crInboundSummaryView, []byte) {
	t.Helper()
	q := url.Values{}
	if target != "" {
		q.Set("target", target)
	}
	code, body, err := srv.apiGet("/api/inbounds", q)
	requireOK(t, "GET /api/inbounds", code, body, err)
	var out map[string][]crInboundSummaryView
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode GET /api/inbounds: %v (body=%s)", err, string(body))
	}
	return out, body
}

func crFetchInboundDetail(t *testing.T, srv *e2eServer, targetNode, containerName, tag string) (crInboundDetailView, []byte) {
	t.Helper()
	q := url.Values{}
	q.Set("target", targetNode)
	q.Set("src_tag", tag)
	if containerName != "" {
		q.Set("container", containerName)
	}
	code, body, err := srv.apiGet("/api/inbound", q)
	requireOK(t, "GET /api/inbound", code, body, err)
	var byNode map[string]string
	if err := json.Unmarshal(body, &byNode); err != nil {
		t.Fatalf("decode GET /api/inbound outer map: %v (body=%s)", err, string(body))
	}
	rawDetail, ok := byNode[targetNode]
	if !ok {
		t.Fatalf("GET /api/inbound missing node %q in %v", targetNode, byNode)
	}
	var detail crInboundDetailView
	if err := json.Unmarshal([]byte(rawDetail), &detail); err != nil {
		t.Fatalf("decode GET /api/inbound detail JSON: %v (raw=%s)", err, rawDetail)
	}
	return detail, body
}

func crWaitSubURIForRemark(t *testing.T, srv *e2eServer, username, password, remark string) string {
	t.Helper()
	var matched string
	eventually(t, fmt.Sprintf("%s /sub URI for remark %s", srv.name, remark), 20*time.Second, func() bool {
		lines, err := srv.getRawSub(username, password)
		if err != nil {
			return false
		}
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			u, err := url.Parse(trimmed)
			if err != nil {
				continue
			}
			frag := u.Fragment
			if unesc, err := url.PathUnescape(frag); err == nil {
				frag = unesc
			}
			if frag == remark || strings.HasSuffix(frag, "_"+remark) || strings.HasSuffix(frag, "-"+remark) || strings.HasSuffix(frag, " "+remark) {
				matched = trimmed
				return true
			}
		}
		return false
	})
	return matched
}

func crReadInboundSecretsSQLite(t *testing.T, dbPath, containerType, tag string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	defer db.Close()

	var nativeJSON string
	err = db.QueryRow(`SELECT native_json FROM inbounds WHERE tag = ? AND container_type = ?`, tag, containerType).Scan(&nativeJSON)
	if err != nil {
		t.Fatalf("query inbounds(%s, %s) on %s: %v", containerType, tag, dbPath, err)
	}

	var parsed any
	if err := json.Unmarshal([]byte(nativeJSON), &parsed); err != nil {
		t.Fatalf("decode native_json for %s: %v", tag, err)
	}

	secretKeys := map[string]bool{
		"id":       true,
		"uuid":     true,
		"password": true,
		"psk":      true,
		"secret":   true,
		"auth":     true,
	}
	seen := make(map[string]bool)
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch tv := v.(type) {
		case map[string]any:
			for k, val := range tv {
				if secretKeys[strings.ToLower(k)] {
					if s, ok := val.(string); ok && len(s) >= 8 && !seen[s] {
						seen[s] = true
						out = append(out, s)
					}
					continue
				}
				walk(val)
			}
		case []any:
			for _, elem := range tv {
				walk(elem)
			}
		}
	}
	walk(parsed)
	return out
}

func crProxyGet(t *testing.T, mixedPort int, targetURL string) (int, string, error) {
	t.Helper()
	client, err := httpClientViaSocks5(fmt.Sprintf("127.0.0.1:%d", mixedPort))
	if err != nil {
		return 0, "", err
	}
	client.Timeout = 10 * time.Second
	resp, err := client.Get(targetURL)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), nil
}

func crAssertProxyEchoWorks(t *testing.T, label, mihomoBin, subURI string, echo *crHTTPEcho) {
	t.Helper()
	proxyMap, err := uriToClashProxy(subURI)
	if err != nil {
		t.Fatalf("%s: uriToClashProxy(%q): %v", label, truncate(subURI, 120), err)
	}
	proxyMap["name"] = "proxy"
	dir := uniqueClientDir(t, t.TempDir(), label)
	mixedPort := spawnMihomoClient(t, dir, mihomoClientConfig{
		BinaryPath: mihomoBin,
		DataDir:    dir,
		Proxy:      proxyMap,
	})

	beforeHits := echo.Hits()
	var lastErr error
	var status int
	var body string
	eventually(t, label+" HTTP echo", 20*time.Second, func() bool {
		status, body, lastErr = crProxyGet(t, mixedPort, echo.URL("/"+label))
		return lastErr == nil && status == http.StatusOK && strings.Contains(body, "cr-echo:/"+label+":")
	})
	if lastErr != nil || status != http.StatusOK {
		t.Fatalf("%s: expected 200 echo, got status=%d body=%q err=%v", label, status, body, lastErr)
	}
	if echo.Hits() <= beforeHits {
		t.Fatalf("%s: echo server hit count did not increase (before=%d after=%d)", label, beforeHits, echo.Hits())
	}
}

func crAssertProxyEchoFails(t *testing.T, label, mihomoBin, subURI string, echo *crHTTPEcho) {
	t.Helper()
	proxyMap, err := uriToClashProxy(subURI)
	if err != nil {
		t.Fatalf("%s: uriToClashProxy(%q): %v", label, truncate(subURI, 120), err)
	}
	proxyMap["name"] = "proxy"
	dir := uniqueClientDir(t, t.TempDir(), label+"-fail")
	mixedPort := spawnMihomoClient(t, dir, mihomoClientConfig{
		BinaryPath: mihomoBin,
		DataDir:    dir,
		Proxy:      proxyMap,
	})

	client, err := httpClientViaSocks5(fmt.Sprintf("127.0.0.1:%d", mixedPort))
	if err != nil {
		t.Fatalf("%s: httpClientViaSocks5: %v", label, err)
	}
	client.Timeout = 3 * time.Second

	eventually(t, label+" proxy failure", 12*time.Second, func() bool {
		resp, err := client.Get(echo.URL("/" + label + "-fail"))
		if err != nil {
			return true
		}
		resp.Body.Close()
		return resp.StatusCode >= 500
	})
}

func crNodeDBPath(n *e2eServer) string {
	return filepath.Join(n.dir, "data.db")
}

func crReadChainRelaysSQLite(t *testing.T, dbPath string) []crRelayRow {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	defer db.Close()

	rows, err := db.Query(`SELECT relay_id, container_type, inbound_tag, bind_port, network, auth_token, source_node_id, source_node_name, source_inbound_tag FROM chain_relays ORDER BY created_at, relay_id`)
	if err != nil {
		t.Fatalf("query chain_relays on %s: %v", dbPath, err)
	}
	defer rows.Close()

	var out []crRelayRow
	for rows.Next() {
		var r crRelayRow
		if err := rows.Scan(&r.RelayID, &r.ContainerType, &r.InboundTag, &r.BindPort, &r.Network, &r.AuthToken, &r.SourceNodeID, &r.SourceNodeName, &r.SourceInboundTag); err != nil {
			t.Fatalf("scan chain_relays row: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate chain_relays rows: %v", err)
	}
	return out
}

func crFindRelaysForInbound(rows []crRelayRow, containerType, inboundTag string) []crRelayRow {
	var out []crRelayRow
	for _, r := range rows {
		if r.ContainerType == containerType && r.InboundTag == inboundTag {
			out = append(out, r)
		}
	}
	return out
}

func crIsUDPPortBound(port int) bool {
	pc, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err == nil {
		pc.Close()
		// Relay might bind on 0.0.0.0:<port>; double-check wildcard bind as well.
		pc2, err2 := net.ListenPacket("udp4", fmt.Sprintf("0.0.0.0:%d", port))
		if err2 == nil {
			pc2.Close()
			return false
		}
		return true
	}
	return true
}

func crAssertChainRefMatches(t *testing.T, label string, got *crChainRefView, exitID, exitName, exitContainer, exitInbound string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: expected non-nil chain_ref", label)
	}
	if got.ExitNodeID != exitID || got.ExitNodeName != exitName || got.ExitContainer != exitContainer || got.ExitInboundTag != exitInbound || strings.TrimSpace(got.RelayID) == "" {
		t.Fatalf("%s: unexpected chain_ref=%+v (want nodeID=%s nodeName=%s container=%s inbound=%s non-empty relay_id)",
			label, *got, exitID, exitName, exitContainer, exitInbound)
	}
}

func crAssertOptionANoRelayLeak(t *testing.T, label string, entry *e2eServer, nodes []*e2eServer, username, password string) {
	t.Helper()
	for _, n := range nodes {
		// 1. Admin /api/user
		code, body, err := entry.apiGet("/api/user", url.Values{"target": {n.name}})
		requireOK(t, label+" GET /api/user ("+n.name+")", code, body, err)
		if strings.Contains(string(body), "__relay:") {
			t.Fatalf("%s: __relay: leaked in GET /api/user for %s: %s", label, n.name, string(body))
		}

		// 2. Bandwidth / Prometheus /api/metrics
		code, body, err = n.apiGet("/api/metrics", nil)
		requireOK(t, label+" GET /api/metrics ("+n.name+")", code, body, err)
		if strings.Contains(string(body), "__relay:") {
			t.Fatalf("%s: __relay: leaked in GET /api/metrics for %s: %s", label, n.name, string(body))
		}

		// 3. Subscription /sub
		lines, err := n.getRawSub(username, password)
		if err != nil {
			t.Fatalf("%s: getRawSub(%s) err: %v", label, n.name, err)
		}
		joined := strings.Join(lines, "\n")
		if strings.Contains(joined, "__relay:") {
			t.Fatalf("%s: __relay: leaked in /sub on %s: %s", label, n.name, joined)
		}
	}

	// 4. User /api/profile
	jwt := loginBearer(t, entry, username, password)
	code, body, err := apiGetWithBearer(t, entry, "/api/profile", nil, jwt)
	requireOK(t, label+" GET /api/profile", code, body, err)
	if strings.Contains(string(body), "__relay:") {
		t.Fatalf("%s: __relay: leaked in GET /api/profile: %s", label, string(body))
	}
}

func crCallMCPToolRaw(t *testing.T, srv *e2eServer, toolName string, args map[string]any) (string, string) {
	t.Helper()
	client := &http.Client{Timeout: 15 * time.Second}

	postRPC := func(sessionID string, payload any) (string, int, []byte) {
		rawBody, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal MCP request: %v", err)
		}
		req, err := http.NewRequest(http.MethodPost, srv.baseURL+"/mcp", bytes.NewReader(rawBody))
		if err != nil {
			t.Fatalf("new MCP request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("X-Token", e2eHTTPToken)
		if sessionID != "" {
			req.Header.Set("Mcp-Session-Id", sessionID)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp %s error: %v", toolName, err)
		}
		defer resp.Body.Close()
		respBytes, _ := io.ReadAll(resp.Body)
		return resp.Header.Get("Mcp-Session-Id"), resp.StatusCode, respBytes
	}

	extractJSONPayload := func(raw []byte) []byte {
		trimmed := bytes.TrimSpace(raw)
		if bytes.HasPrefix(trimmed, []byte("{")) {
			return trimmed
		}
		// Parse SSE response line starting with "data:"
		for _, line := range strings.Split(string(trimmed), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "data:") {
				candidate := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if strings.HasPrefix(candidate, "{") {
					return []byte(candidate)
				}
			}
		}
		return trimmed
	}

	sessionID, initStatus, initRaw := postRPC("", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "cr-e2e",
				"version": "1.0.0",
			},
		},
	})
	if initStatus < 200 || initStatus >= 300 {
		t.Fatalf("POST /mcp initialize failed (status=%d): %s", initStatus, string(initRaw))
	}

	_, callStatus, callRaw := postRPC(sessionID, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	})
	if callStatus < 200 || callStatus >= 300 {
		t.Fatalf("POST /mcp tools/call %s failed (status=%d): %s", toolName, callStatus, string(callRaw))
	}

	var rpcResp struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error,omitempty"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	jsonBytes := extractJSONPayload(callRaw)
	if err := json.Unmarshal(jsonBytes, &rpcResp); err != nil {
		t.Fatalf("decode MCP response for %s: %v (raw=%s)", toolName, err, string(callRaw))
	}
	if rpcResp.Error != nil {
		t.Fatalf("MCP %s JSON-RPC error: %+v", toolName, *rpcResp.Error)
	}
	if rpcResp.Result.IsError {
		t.Fatalf("MCP %s returned isError=true: %s", toolName, string(callRaw))
	}
	if len(rpcResp.Result.Content) == 0 {
		t.Fatalf("MCP %s returned empty content: %s", toolName, string(callRaw))
	}
	return rpcResp.Result.Content[0].Text, string(callRaw)
}

func TestClusterE2E_ChainRelay_TwoHopTrafficAndLifecycle(t *testing.T) {
	c, _, mihomoBin := crStartCluster(t)
	nodeA := c.addEndNode(t)
	nodeB := c.addEndNode(t)
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	nodesView := nodeA.knownNodes(t)
	nodeBInfo, ok := nodesView[nodeB.name]
	if !ok || nodeBInfo.NodeID == "" {
		t.Fatalf("nodeB %q missing from knownNodes: %+v", nodeB.name, nodesView)
	}

	echo := crNewHTTPEchoServer(t)

	// Human user synced across cluster.
	const humanUser = "alice"
	const humanPass = "AliceE2E!2026"
	crAddClusterUser(t, nodeA, humanUser, humanPass, nodeA, nodeB)

	// ── Pair 1: Node A mihomo chain -> Node B xray direct (vless+tls self_signed) ──
	const p1ExitTag = "cr-p1-exit-xray"
	const p1ExitRemark = "rem-p1-exit-xray"
	crFastAddOK(t, nodeB, map[string]any{
		"target":           nodeB.name,
		"container":        "xray",
		"tag":              p1ExitTag,
		"remark":           p1ExitRemark,
		"protocol":         "vless",
		"transport":        "tcp",
		"security":         "tls",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "direct",
	})
	p1ExitSubURI := crWaitSubURIForRemark(t, nodeB, humanUser, humanPass, p1ExitRemark)
	crAssertProxyEchoWorks(t, "pair1-direct-human", mihomoBin, p1ExitSubURI, echo)

	const p1EntryTag = "cr-p1-entry-mihomo"
	const p1EntryRemark = "rem-p1-entry-1"
	_, p1AddResp := crFastAddOK(t, nodeA, map[string]any{
		"target":           nodeA.name,
		"container":        "mihomo",
		"tag":              p1EntryTag,
		"remark":           p1EntryRemark,
		"protocol":         "vless",
		"transport":        "tcp",
		"security":         "tls",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "xray",
			"inbound":   p1ExitTag,
		},
	})
	crAssertChainRefMatches(t, "pair1 fast-add", p1AddResp.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", p1ExitTag)
	p1EntrySubURI := crWaitSubURIForRemark(t, nodeA, humanUser, humanPass, p1EntryRemark)
	crAssertProxyEchoWorks(t, "pair1-2hop-mihomo-to-xray", mihomoBin, p1EntrySubURI, echo)

	// ── Pair 2: Node A xray chain -> Node B mihomo direct (ss tcp none, no insecure=1) ──
	const p2ExitTag = "cr-p2-exit-mihomo"
	const p2ExitRemark = "rem-p2-exit-mihomo"
	crFastAddOK(t, nodeB, map[string]any{
		"target":       nodeB.name,
		"container":    "mihomo",
		"tag":          p2ExitTag,
		"remark":       p2ExitRemark,
		"protocol":     "ss",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "direct",
	})
	const p2EntryTag = "cr-p2-entry-xray"
	const p2EntryRemark = "rem-p2-entry-xray"
	_, p2AddResp := crFastAddOK(t, nodeA, map[string]any{
		"target":       nodeA.name,
		"container":    "xray",
		"tag":          p2EntryTag,
		"remark":       p2EntryRemark,
		"protocol":     "vless",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "mihomo",
			"inbound":   p2ExitTag,
		},
	})
	crAssertChainRefMatches(t, "pair2 fast-add", p2AddResp.ChainRef, nodeBInfo.NodeID, nodeB.name, "mihomo", p2ExitTag)
	p2EntrySubURI := crWaitSubURIForRemark(t, nodeA, humanUser, humanPass, p2EntryRemark)
	crAssertProxyEchoWorks(t, "pair2-2hop-xray-to-mihomo", mihomoBin, p2EntrySubURI, echo)

	// ── Pair 3: Node A mihomo chain -> Node B mihomo UDP-native direct (hysteria2) ──
	const p3ExitTag = "cr-p3-exit-hy2"
	const p3ExitRemark = "rem-p3-exit-hy2"
	crFastAddOK(t, nodeB, map[string]any{
		"target":       nodeB.name,
		"container":    "mihomo",
		"tag":          p3ExitTag,
		"remark":       p3ExitRemark,
		"protocol":     "hysteria2",
		"security":     "tls",
		"self_signed":  true,
		"alpn":         "h3",
		"inbound_type": "direct",
	})
	const p3EntryTag = "cr-p3-entry-mihomo"
	const p3EntryRemark = "rem-p3-entry-mihomo"
	_, p3AddResp := crFastAddOK(t, nodeA, map[string]any{
		"target":       nodeA.name,
		"container":    "mihomo",
		"tag":          p3EntryTag,
		"remark":       p3EntryRemark,
		"protocol":     "ss",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "mihomo",
			"inbound":   p3ExitTag,
		},
	})
	crAssertChainRefMatches(t, "pair3 fast-add", p3AddResp.ChainRef, nodeBInfo.NodeID, nodeB.name, "mihomo", p3ExitTag)

	p3Relays := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "mihomo", p3ExitTag)
	if len(p3Relays) != 1 || p3Relays[0].Network != "udp" || p3Relays[0].BindPort <= 0 {
		t.Fatalf("pair3 expected 1 UDP relay for %s, got %+v", p3ExitTag, p3Relays)
	}
	eventually(t, "pair3 UDP relay port bound", 10*time.Second, func() bool {
		return crIsUDPPortBound(p3Relays[0].BindPort)
	})

	p3EntrySubURI := crWaitSubURIForRemark(t, nodeA, humanUser, humanPass, p3EntryRemark)
	crAssertProxyEchoWorks(t, "pair3-2hop-mihomo-to-hy2", mihomoBin, p3EntrySubURI, echo)

	// ── Option A & Multi-upstream Isolation ──
	crAssertOptionANoRelayLeak(t, "all-3-pairs", nodeA, []*e2eServer{nodeA, nodeB}, humanUser, humanPass)

	// Add second chain inbound pointing to the SAME Node B xray direct inbound (p1ExitTag).
	const p1Entry2Tag = "cr-p1-entry-mihomo-2"
	const p1Entry2Remark = "rem-p1-entry-2"
	_, p1Add2Resp := crFastAddOK(t, nodeA, map[string]any{
		"target":       nodeA.name,
		"container":    "mihomo",
		"tag":          p1Entry2Tag,
		"remark":       p1Entry2Remark,
		"protocol":     "ss",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "xray",
			"inbound":   p1ExitTag,
		},
	})
	crAssertChainRefMatches(t, "pair1-second-upstream fast-add", p1Add2Resp.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", p1ExitTag)
	if p1Add2Resp.ChainRef.RelayID == p1AddResp.ChainRef.RelayID {
		t.Fatalf("second upstream unexpectedly reused same relay_id %q", p1AddResp.ChainRef.RelayID)
	}

	p1Relays := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "xray", p1ExitTag)
	if len(p1Relays) != 2 {
		t.Fatalf("expected 2 isolated relays for %s, got %+v", p1ExitTag, p1Relays)
	}
	var relay1Port, relay2Port int
	for _, r := range p1Relays {
		switch r.RelayID {
		case p1AddResp.ChainRef.RelayID:
			relay1Port = r.BindPort
		case p1Add2Resp.ChainRef.RelayID:
			relay2Port = r.BindPort
		}
	}
	if relay1Port <= 0 || relay2Port <= 0 || relay1Port == relay2Port {
		t.Fatalf("expected distinct valid bind ports for multi-upstream relays, got r1=%d r2=%d", relay1Port, relay2Port)
	}

	p1Entry2SubURI := crWaitSubURIForRemark(t, nodeA, humanUser, humanPass, p1Entry2Remark)
	crAssertProxyEchoWorks(t, "pair1-upstream1-both-active", mihomoBin, p1EntrySubURI, echo)
	crAssertProxyEchoWorks(t, "pair1-upstream2-both-active", mihomoBin, p1Entry2SubURI, echo)

	// Delete first upstream with delete_outbound=true -> its outbound and relay close while second upstream AND Node B human direct still work.
	delCode, delBody := crDeleteInboundWithOpts(t, nodeA, nodeA.name, "mihomo", p1EntryTag, false, true)
	if delCode != http.StatusOK {
		t.Fatalf("DELETE first upstream (delete_outbound=true) failed (status=%d): %s", delCode, string(delBody))
	}
	if isPortOpen(fmt.Sprintf("127.0.0.1:%d", relay1Port)) {
		t.Fatalf("relay1 port %d remained open after deleting first upstream with delete_outbound=true", relay1Port)
	}
	if !isPortOpen(fmt.Sprintf("127.0.0.1:%d", relay2Port)) {
		t.Fatalf("relay2 port %d should remain open while second upstream is active", relay2Port)
	}
	crAssertProxyEchoWorks(t, "pair1-upstream2-after-u1-delete", mihomoBin, p1Entry2SubURI, echo)
	crAssertProxyEchoWorks(t, "pair1-direct-human-after-u1-delete", mihomoBin, p1ExitSubURI, echo)

	// ── Deletion Protection & Stage 2 Outbound Decoupling ──
	// Attempting to delete Node B direct inbound without force MUST return 409 Conflict naming upstream2.
	conflictCode, conflictBody := crDeleteInbound(t, nodeA, nodeB.name, "xray", p1ExitTag, false)
	if conflictCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict deleting protected exit inbound, got %d: %s", conflictCode, string(conflictBody))
	}
	if !strings.Contains(string(conflictBody), p1Entry2Tag) {
		t.Fatalf("expected 409 body to cite referencing upstream %q, got: %s", p1Entry2Tag, string(conflictBody))
	}
	crAssertProxyEchoWorks(t, "pair1-upstream2-after-409", mihomoBin, p1Entry2SubURI, echo)

	// Stage 2: Default DELETE (delete_outbound=false) deletes upstream2 inbound while KEEPING
	// its auto-created outbound and Node B exit relay alive!
	if p1Add2Resp.OutboundTag == "" {
		t.Fatalf("expected non-empty outbound_tag on pair1-second-upstream fast-add response: %+v", p1Add2Resp)
	}
	del2Code, del2Body := crDeleteInbound(t, nodeA, nodeA.name, "mihomo", p1Entry2Tag, false)
	if del2Code != http.StatusOK {
		t.Fatalf("DELETE second upstream (default delete_outbound=false) failed (status=%d): %s", del2Code, string(del2Body))
	}
	if !isPortOpen(fmt.Sprintf("127.0.0.1:%d", relay2Port)) {
		t.Fatalf("relay2 port %d closed on default delete_outbound=false; Stage 2 must keep outbound and exit relay alive", relay2Port)
	}
	if rem := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "xray", p1ExitTag); len(rem) != 1 {
		t.Fatalf("expected 1 remaining relay on %s after default inbound delete, got %+v", p1ExitTag, rem)
	}
	stillConflictCode, stillConflictBody := crDeleteInbound(t, nodeA, nodeB.name, "xray", p1ExitTag, false)
	if stillConflictCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict deleting exit inbound while detached outbound %q still holds relay, got %d: %s",
			p1Add2Resp.OutboundTag, stillConflictCode, string(stillConflictBody))
	}

	// Explicitly deleting the detached outbound synchronously revokes relay2; Node B direct remains live
	// and can now be deleted without force.
	delObCode, delObBody := crDeleteOutbound(t, nodeA, nodeA.name, "mihomo", p1Add2Resp.OutboundTag)
	if delObCode != http.StatusOK {
		t.Fatalf("DELETE detached outbound %q failed (status=%d): %s", p1Add2Resp.OutboundTag, delObCode, string(delObBody))
	}
	if isPortOpen(fmt.Sprintf("127.0.0.1:%d", relay2Port)) {
		t.Fatalf("relay2 port %d remained open after deleting detached outbound %q", relay2Port, p1Add2Resp.OutboundTag)
	}
	if rem := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "xray", p1ExitTag); len(rem) != 0 {
		t.Fatalf("expected 0 remaining relays on %s after outbound delete, got %+v", p1ExitTag, rem)
	}
	crAssertProxyEchoWorks(t, "pair1-direct-human-after-outbound-revoke", mihomoBin, p1ExitSubURI, echo)

	delExitCode, delExitBody := crDeleteInbound(t, nodeA, nodeB.name, "xray", p1ExitTag, false)
	if delExitCode != http.StatusOK {
		t.Fatalf("DELETE unreferenced Node B direct inbound without force failed (status=%d): %s", delExitCode, string(delExitBody))
	}

	// Re-create Node B exit + Node A chain inbound -> DELETE on Node B with force=true -> returns 200 and closes relay port!
	crFastAddOK(t, nodeB, map[string]any{
		"target":           nodeB.name,
		"container":        "xray",
		"tag":              p1ExitTag,
		"remark":           p1ExitRemark,
		"protocol":         "vless",
		"transport":        "tcp",
		"security":         "tls",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "direct",
	})
	const p1EntryForceTag = "cr-p1-entry-force"
	const p1EntryForceRemark = "rem-p1-entry-force"
	_, p1ForceResp := crFastAddOK(t, nodeA, map[string]any{
		"target":           nodeA.name,
		"container":        "mihomo",
		"tag":              p1EntryForceTag,
		"remark":           p1EntryForceRemark,
		"protocol":         "vless",
		"transport":        "tcp",
		"security":         "tls",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "xray",
			"inbound":   p1ExitTag,
		},
	})
	crAssertChainRefMatches(t, "pair1-recreate-force fast-add", p1ForceResp.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", p1ExitTag)
	p1ForceSubURI := crWaitSubURIForRemark(t, nodeA, humanUser, humanPass, p1EntryForceRemark)
	crAssertProxyEchoWorks(t, "pair1-recreated-before-force-delete", mihomoBin, p1ForceSubURI, echo)

	forceRelays := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "xray", p1ExitTag)
	if len(forceRelays) != 1 || !isPortOpen(fmt.Sprintf("127.0.0.1:%d", forceRelays[0].BindPort)) {
		t.Fatalf("expected 1 open relay for recreated %s before force delete, got %+v", p1ExitTag, forceRelays)
	}
	forceRelayPort := forceRelays[0].BindPort

	forceCode, forceBody := crDeleteInbound(t, nodeA, nodeB.name, "xray", p1ExitTag, true)
	if forceCode != http.StatusOK {
		t.Fatalf("DELETE recreated exit with force=true failed (status=%d): %s", forceCode, string(forceBody))
	}
	if isPortOpen(fmt.Sprintf("127.0.0.1:%d", forceRelayPort)) {
		t.Fatalf("relay port %d remained open after force delete of Node B exit inbound", forceRelayPort)
	}
	if rem := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "xray", p1ExitTag); len(rem) != 0 {
		t.Fatalf("expected 0 relays for %s after force delete, got %+v", p1ExitTag, rem)
	}
	crAssertProxyEchoFails(t, "pair1-after-force-delete", mihomoBin, p1ForceSubURI, echo)
}

func TestClusterE2E_ChainRelay_ValidationRollbackAndSecurity(t *testing.T) {
	c, _, _ := crStartCluster(t)
	nodeA := c.addEndNode(t)
	nodeB := c.addEndNode(t)
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	nodesView := nodeA.knownNodes(t)
	nodeBInfo := nodesView[nodeB.name]

	// Prepare direct & chain inbounds for validation checks.
	const exitXrayTag = "cr-val-exit-xray"
	crFastAddOK(t, nodeB, map[string]any{
		"target":           nodeB.name,
		"container":        "xray",
		"tag":              exitXrayTag,
		"protocol":         "vless",
		"transport":        "tcp",
		"security":         "tls",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "direct",
	})

	const exitHy2Tag = "cr-val-exit-hy2"
	crFastAddOK(t, nodeB, map[string]any{
		"target":       nodeB.name,
		"container":    "mihomo",
		"tag":          exitHy2Tag,
		"protocol":     "hysteria2",
		"security":     "tls",
		"self_signed":  true,
		"alpn":         "h3",
		"inbound_type": "direct",
	})

	const chainOnBTag = "cr-val-chain-on-b"
	crFastAddOK(t, nodeB, map[string]any{
		"target":           nodeB.name,
		"container":        "mihomo",
		"tag":              chainOnBTag,
		"protocol":         "vless",
		"transport":        "tcp",
		"security":         "tls",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "chain",
		"chain_uri":        "vless://11111111-1111-1111-1111-111111111111@127.0.0.1:4443?security=none#dummy",
	})

	const directOnATag = "cr-val-direct-on-a"
	crFastAddOK(t, nodeA, map[string]any{
		"target":       nodeA.name,
		"container":    "xray",
		"tag":          directOnATag,
		"protocol":     "ss",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "direct",
	})

	// 1. Nesting rejection: chain_target pointing to a chain inbound.
	nestCode, nestBody, _ := crFastAdd(t, nodeA, map[string]any{
		"target":       nodeA.name,
		"container":    "mihomo",
		"tag":          "cr-val-nested",
		"protocol":     "ss",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "mihomo",
			"inbound":   chainOnBTag,
		},
	})
	if nestCode < 400 {
		t.Fatalf("expected nesting rejection (4xx/5xx), got %d: %s", nestCode, string(nestBody))
	}
	lowerNest := strings.ToLower(string(nestBody))
	if !strings.Contains(lowerNest, "direct") && !strings.Contains(lowerNest, "nest") && !strings.Contains(lowerNest, "chain") {
		t.Fatalf("expected nesting error explaining direct-only constraint, got: %s", string(nestBody))
	}

	// 2. Self-loop rejection: chain_target.node pointing to Entry Node A.
	selfCode, selfBody, _ := crFastAdd(t, nodeA, map[string]any{
		"target":       nodeA.name,
		"container":    "mihomo",
		"tag":          "cr-val-selfloop",
		"protocol":     "ss",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "chain",
		"chain_target": map[string]any{
			"node":      nodeA.name,
			"container": "xray",
			"inbound":   directOnATag,
		},
	})
	if selfCode != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 on self-loop chain_target, got %d: %s", selfCode, string(selfBody))
	}

	// 3. Validation errors (all MUST return HTTP 400):
	validationCases := []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "chain_uri + chain_target",
			payload: map[string]any{
				"target":       nodeA.name,
				"container":    "mihomo",
				"tag":          "cr-val-both-uri-target",
				"protocol":     "ss",
				"transport":    "tcp",
				"security":     "none",
				"inbound_type": "chain",
				"chain_uri":    "vless://11111111-1111-1111-1111-111111111111@127.0.0.1:4443?security=none#x",
				"chain_target": map[string]any{
					"node":      nodeB.name,
					"container": "xray",
					"inbound":   exitXrayTag,
				},
			},
		},
		{
			name: "inbound_type direct + chain_target",
			payload: map[string]any{
				"target":       nodeA.name,
				"container":    "mihomo",
				"tag":          "cr-val-direct-with-target",
				"protocol":     "ss",
				"transport":    "tcp",
				"security":     "none",
				"inbound_type": "direct",
				"chain_target": map[string]any{
					"node":      nodeB.name,
					"container": "xray",
					"inbound":   exitXrayTag,
				},
			},
		},
		{
			name: "chain_target.node all",
			payload: map[string]any{
				"target":       nodeA.name,
				"container":    "mihomo",
				"tag":          "cr-val-target-all",
				"protocol":     "ss",
				"transport":    "tcp",
				"security":     "none",
				"inbound_type": "chain",
				"chain_target": map[string]any{
					"node":      "all",
					"container": "xray",
					"inbound":   exitXrayTag,
				},
			},
		},
	}
	for _, tc := range validationCases {
		code, body, _ := crFastAdd(t, nodeA, tc.payload)
		if code != http.StatusBadRequest {
			t.Fatalf("validation case %q expected HTTP 400, got %d: %s", tc.name, code, string(body))
		}
	}

	// 4. Automatic Step-2 rollback: xray entry on Node A targeting mihomo Hysteria2 on Node B.
	rbCode, rbBody, _ := crFastAdd(t, nodeA, map[string]any{
		"target":       nodeA.name,
		"container":    "xray",
		"tag":          "cr-val-rollback-xray",
		"protocol":     "vless",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "mihomo",
			"inbound":   exitHy2Tag,
		},
	})
	if rbCode < 400 {
		t.Fatalf("expected Step-2 xray failure against hysteria2 exit, got %d: %s", rbCode, string(rbBody))
	}
	if left := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "mihomo", exitHy2Tag); len(left) != 0 {
		t.Fatalf("Step-2 failure leaked orphaned relay(s) on Node B: %+v", left)
	}
	// Node B's direct Hysteria2 inbound MUST be immediately deletable without force=true!
	delHy2Code, delHy2Body := crDeleteInbound(t, nodeA, nodeB.name, "mihomo", exitHy2Tag, false)
	if delHy2Code != http.StatusOK {
		t.Fatalf("Node B direct inbound not clean after Step-2 rollback (delete without force gave %d): %s", delHy2Code, string(delHy2Body))
	}

	// 5. Secret Redaction & chain_ref accuracy across HTTP, MCP, and node logs.
	const secEntryTag = "cr-sec-entry-mihomo"
	fastRaw, fastResp := crFastAddOK(t, nodeA, map[string]any{
		"target":           nodeA.name,
		"container":        "mihomo",
		"tag":              secEntryTag,
		"protocol":         "vless",
		"transport":        "tcp",
		"security":         "tls",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "xray",
			"inbound":   exitXrayTag,
		},
	})
	if fastResp.Tag != secEntryTag {
		t.Fatalf("POST /api/inbound/fast returned tag=%q want=%q", fastResp.Tag, secEntryTag)
	}
	crAssertChainRefMatches(t, "sec fast-add", fastResp.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", exitXrayTag)

	// Extract Node B's real exit relay & exit inbound secrets from SQLite.
	secRelays := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "xray", exitXrayTag)
	if len(secRelays) != 1 || secRelays[0].BindPort <= 0 {
		t.Fatalf("expected 1 relay for %s on Node B, got %+v", exitXrayTag, secRelays)
	}
	if secRelays[0].RelayID != fastResp.ChainRef.RelayID {
		t.Fatalf("SQLite relay_id=%q != response relay_id=%q", secRelays[0].RelayID, fastResp.ChainRef.RelayID)
	}
	exitSecrets := crReadInboundSecretsSQLite(t, crNodeDBPath(nodeB), "xray", exitXrayTag)
	if len(exitSecrets) == 0 {
		t.Fatalf("expected non-empty exit credential(s) in Node B %s native_json", exitXrayTag)
	}
	if secRelays[0].AuthToken != "" {
		exitSecrets = append(exitSecrets, secRelays[0].AuthToken)
	}

	// GET /api/inbounds
	listMap, listRaw := crFetchInbounds(t, nodeA, nodeA.name)
	var foundInList *crInboundSummaryView
	for i := range listMap[nodeA.name] {
		if listMap[nodeA.name][i].Name == secEntryTag && listMap[nodeA.name][i].Container == "mihomo" {
			foundInList = &listMap[nodeA.name][i]
			break
		}
	}
	if foundInList == nil {
		t.Fatalf("GET /api/inbounds missing %s on %s", secEntryTag, nodeA.name)
	}
	crAssertChainRefMatches(t, "GET /api/inbounds", foundInList.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", exitXrayTag)
	if foundInList.ChainRef.RelayID != fastResp.ChainRef.RelayID {
		t.Fatalf("GET /api/inbounds relay_id=%q != %q", foundInList.ChainRef.RelayID, fastResp.ChainRef.RelayID)
	}
	if foundInList.ChainTarget != fmt.Sprintf("127.0.0.1:%d", secRelays[0].BindPort) {
		t.Fatalf("GET /api/inbounds chain_target=%q want 127.0.0.1:%d", foundInList.ChainTarget, secRelays[0].BindPort)
	}

	// GET /api/inbound
	detail, detailRaw := crFetchInboundDetail(t, nodeA, nodeA.name, "mihomo", secEntryTag)
	crAssertChainRefMatches(t, "GET /api/inbound", detail.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", exitXrayTag)
	if detail.ChainRef.RelayID != fastResp.ChainRef.RelayID {
		t.Fatalf("GET /api/inbound relay_id=%q != %q", detail.ChainRef.RelayID, fastResp.ChainRef.RelayID)
	}

	// MCP list_inbounds
	mcpListText, mcpListRaw := crCallMCPToolRaw(t, nodeA, "list_inbounds", map[string]any{
		"target": nodeA.name,
	})
	var mcpListMap map[string][]crInboundSummaryView
	if err := json.Unmarshal([]byte(mcpListText), &mcpListMap); err != nil {
		t.Fatalf("decode MCP list_inbounds JSON: %v (text=%s)", err, mcpListText)
	}
	var foundInMCPList *crInboundSummaryView
	for i := range mcpListMap[nodeA.name] {
		if mcpListMap[nodeA.name][i].Name == secEntryTag && mcpListMap[nodeA.name][i].Container == "mihomo" {
			foundInMCPList = &mcpListMap[nodeA.name][i]
			break
		}
	}
	if foundInMCPList == nil {
		t.Fatalf("MCP list_inbounds missing %s on %s", secEntryTag, nodeA.name)
	}
	crAssertChainRefMatches(t, "MCP list_inbounds", foundInMCPList.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", exitXrayTag)

	// MCP get_inbound
	mcpGetText, mcpGetRaw := crCallMCPToolRaw(t, nodeA, "get_inbound", map[string]any{
		"target":    nodeA.name,
		"src_tag":   secEntryTag,
		"container": "mihomo",
	})
	var mcpGetOuter map[string]string
	if err := json.Unmarshal([]byte(mcpGetText), &mcpGetOuter); err != nil {
		t.Fatalf("decode MCP get_inbound outer map: %v (text=%s)", err, mcpGetText)
	}
	var mcpDetail crInboundDetailView
	if err := json.Unmarshal([]byte(mcpGetOuter[nodeA.name]), &mcpDetail); err != nil {
		t.Fatalf("decode MCP get_inbound detail JSON: %v (raw=%s)", err, mcpGetOuter[nodeA.name])
	}
	crAssertChainRefMatches(t, "MCP get_inbound", mcpDetail.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", exitXrayTag)
	if mcpDetail.ChainRef.RelayID != fastResp.ChainRef.RelayID {
		t.Fatalf("MCP get_inbound relay_id=%q != %q", mcpDetail.ChainRef.RelayID, fastResp.ChainRef.RelayID)
	}

	// Assert ZERO leaked exit credentials / outbound_uri / auth_token in API/MCP responses and node logs.
	// Note: GET /api/inbound on Node A IS allowed to hold sanitized or internal? Prompt specifies:
	// "ZERO leaked exit credentials / outbound_uri / auth_token in responses OR node logs!"
	secretChecks := []struct {
		name    string
		content string
	}{
		{"POST /api/inbound/fast", string(fastRaw)},
		{"GET /api/inbounds", string(listRaw)},
		{"GET /api/inbound", string(detailRaw)},
		{"MCP list_inbounds", mcpListRaw},
		{"MCP get_inbound", mcpGetRaw},
		{"nodeA logs", nodeA.logs.String()},
		{"nodeB logs", nodeB.logs.String()},
	}
	for _, sc := range secretChecks {
		for _, secret := range exitSecrets {
			if strings.Contains(sc.content, secret) {
				t.Fatalf("SECRET LEAK: exit credential %q found in %s", secret, sc.name)
			}
		}
		if strings.Contains(sc.content, "outbound_uri") {
			t.Fatalf("SECRET LEAK: outbound_uri field/label found in %s", sc.name)
		}
		if strings.Contains(sc.content, "auth_token") {
			t.Fatalf("SECRET LEAK: auth_token field/label found in %s", sc.name)
		}
	}
}

func TestClusterE2E_ChainRelay_PersistenceAndRecovery(t *testing.T) {
	c, _, mihomoBin := crStartCluster(t)
	nodeA := c.addEndNode(t)
	nodeB := c.addEndNode(t)
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	nodesView := nodeA.knownNodes(t)
	nodeBInfo := nodesView[nodeB.name]
	echo := crNewHTTPEchoServer(t)

	const humanUser = "alice"
	const humanPass = "AlicePersist!2026"
	crAddClusterUser(t, nodeA, humanUser, humanPass, nodeA, nodeB)

	// Setup both directions so container toggle covers both xray and mihomo exits.
	const exitXrayTag = "cr-pers-exit-xray"
	crFastAddOK(t, nodeB, map[string]any{
		"target":           nodeB.name,
		"container":        "xray",
		"tag":              exitXrayTag,
		"protocol":         "vless",
		"transport":        "tcp",
		"security":         "tls",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "direct",
	})
	const entryMihomoTag = "cr-pers-entry-mihomo"
	const entryMihomoRemark = "rem-pers-entry-mihomo"
	_, addXrayResp := crFastAddOK(t, nodeA, map[string]any{
		"target":           nodeA.name,
		"container":        "mihomo",
		"tag":              entryMihomoTag,
		"remark":           entryMihomoRemark,
		"protocol":         "vless",
		"transport":        "tcp",
		"security":         "tls",
		"self_signed":      true,
		"skip_cert_verify": true,
		"inbound_type":     "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "xray",
			"inbound":   exitXrayTag,
		},
	})
	entryMihomoSubURI := crWaitSubURIForRemark(t, nodeA, humanUser, humanPass, entryMihomoRemark)

	const exitMihomoTag = "cr-pers-exit-mihomo"
	crFastAddOK(t, nodeB, map[string]any{
		"target":       nodeB.name,
		"container":    "mihomo",
		"tag":          exitMihomoTag,
		"protocol":     "ss",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "direct",
	})
	const entryXrayTag = "cr-pers-entry-xray"
	const entryXrayRemark = "rem-pers-entry-xray"
	_, addMihomoResp := crFastAddOK(t, nodeA, map[string]any{
		"target":       nodeA.name,
		"container":    "xray",
		"tag":          entryXrayTag,
		"remark":       entryXrayRemark,
		"protocol":     "vless",
		"transport":    "tcp",
		"security":     "none",
		"inbound_type": "chain",
		"chain_target": map[string]any{
			"node":      nodeB.name,
			"container": "mihomo",
			"inbound":   exitMihomoTag,
		},
	})
	entryXraySubURI := crWaitSubURIForRemark(t, nodeA, humanUser, humanPass, entryXrayRemark)

	xrayRelays := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "xray", exitXrayTag)
	mihomoRelays := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "mihomo", exitMihomoTag)
	if len(xrayRelays) != 1 || len(mihomoRelays) != 1 {
		t.Fatalf("expected 1 relay each, got xray=%+v mihomo=%+v", xrayRelays, mihomoRelays)
	}
	xrayRelayPort := xrayRelays[0].BindPort
	mihomoRelayPort := mihomoRelays[0].BindPort

	// Initial 2-hop traffic works on both pairs.
	crAssertProxyEchoWorks(t, "pers-init-mihomo-to-xray", mihomoBin, entryMihomoSubURI, echo)
	crAssertProxyEchoWorks(t, "pers-init-xray-to-mihomo", mihomoBin, entryXraySubURI, echo)

	// ── 1. Container toggle preservation on Node B (xray, then mihomo) WITHOUT touching Node A ──
	code, body, err := nodeA.apiPut("/api/containers/xray", map[string]any{
		"target":  nodeB.name,
		"enabled": false,
	})
	requireOK(t, "disable xray on Node B", code, body, err)
	eventually(t, "Node B xray relay stops on disable", 15*time.Second, func() bool {
		return !isPortOpen(fmt.Sprintf("127.0.0.1:%d", xrayRelayPort))
	})
	crAssertProxyEchoFails(t, "pers-xray-disabled", mihomoBin, entryMihomoSubURI, echo)
	// Sibling mihomo exit pair remains operational.
	crAssertProxyEchoWorks(t, "pers-mihomo-still-up-while-xray-disabled", mihomoBin, entryXraySubURI, echo)

	code, body, err = nodeA.apiPut("/api/containers/xray", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
	})
	requireOK(t, "enable xray on Node B", code, body, err)
	if err := waitPort(fmt.Sprintf("127.0.0.1:%d", xrayRelayPort), 20*time.Second); err != nil {
		t.Fatalf("Node B xray relay port %d did not restore after re-enable: %v", xrayRelayPort, err)
	}
	crAssertProxyEchoWorks(t, "pers-xray-restored-same-port", mihomoBin, entryMihomoSubURI, echo)

	code, body, err = nodeA.apiPut("/api/containers/mihomo", map[string]any{
		"target":  nodeB.name,
		"enabled": false,
	})
	requireOK(t, "disable mihomo on Node B", code, body, err)
	eventually(t, "Node B mihomo relay stops on disable", 15*time.Second, func() bool {
		return !isPortOpen(fmt.Sprintf("127.0.0.1:%d", mihomoRelayPort))
	})
	crAssertProxyEchoFails(t, "pers-mihomo-disabled", mihomoBin, entryXraySubURI, echo)

	code, body, err = nodeA.apiPut("/api/containers/mihomo", map[string]any{
		"target":  nodeB.name,
		"enabled": true,
	})
	requireOK(t, "enable mihomo on Node B", code, body, err)
	if err := waitPort(fmt.Sprintf("127.0.0.1:%d", mihomoRelayPort), 20*time.Second); err != nil {
		t.Fatalf("Node B mihomo relay port %d did not restore after re-enable: %v", mihomoRelayPort, err)
	}
	crAssertProxyEchoWorks(t, "pers-mihomo-restored-same-port", mihomoBin, entryXraySubURI, echo)

	// ── 2. Subprocess restart preservation on Node B (PreClaimPersistedPorts + RestoreAll) ──
	restartNodeSameConfig(t, c, nodeB)
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	if err := waitPort(fmt.Sprintf("127.0.0.1:%d", xrayRelayPort), 20*time.Second); err != nil {
		t.Fatalf("after Node B restart, xray relay port %d not restored: %v", xrayRelayPort, err)
	}
	if err := waitPort(fmt.Sprintf("127.0.0.1:%d", mihomoRelayPort), 20*time.Second); err != nil {
		t.Fatalf("after Node B restart, mihomo relay port %d not restored: %v", mihomoRelayPort, err)
	}
	xrayRelaysPostB := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "xray", exitXrayTag)
	mihomoRelaysPostB := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "mihomo", exitMihomoTag)
	if len(xrayRelaysPostB) != 1 || xrayRelaysPostB[0].BindPort != xrayRelayPort || xrayRelaysPostB[0].RelayID != addXrayResp.ChainRef.RelayID {
		t.Fatalf("after Node B restart, xray relay drifted: got %+v want port=%d id=%s", xrayRelaysPostB, xrayRelayPort, addXrayResp.ChainRef.RelayID)
	}
	if len(mihomoRelaysPostB) != 1 || mihomoRelaysPostB[0].BindPort != mihomoRelayPort || mihomoRelaysPostB[0].RelayID != addMihomoResp.ChainRef.RelayID {
		t.Fatalf("after Node B restart, mihomo relay drifted: got %+v want port=%d id=%s", mihomoRelaysPostB, mihomoRelayPort, addMihomoResp.ChainRef.RelayID)
	}
	crAssertProxyEchoWorks(t, "pers-nodeB-restart-mihomo-to-xray", mihomoBin, entryMihomoSubURI, echo)
	crAssertProxyEchoWorks(t, "pers-nodeB-restart-xray-to-mihomo", mihomoBin, entryXraySubURI, echo)

	// ── 3. Subprocess restart preservation on Entry Node A + post-restart cascade revoke ──
	restartNodeSameConfig(t, c, nodeA)
	c.waitConverged(t, 60*time.Second)
	c.waitFanoutReady(t, 60*time.Second)

	listPostA, _ := crFetchInbounds(t, nodeA, nodeA.name)
	var listEntryM, listEntryX *crInboundSummaryView
	for i := range listPostA[nodeA.name] {
		item := &listPostA[nodeA.name][i]
		if item.Name == entryMihomoTag && item.Container == "mihomo" {
			listEntryM = item
		}
		if item.Name == entryXrayTag && item.Container == "xray" {
			listEntryX = item
		}
	}
	if listEntryM == nil || listEntryX == nil {
		t.Fatalf("after Node A restart, GET /api/inbounds missing entries: %+v", listPostA[nodeA.name])
	}
	crAssertChainRefMatches(t, "post-NodeA-restart list mihomo", listEntryM.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", exitXrayTag)
	crAssertChainRefMatches(t, "post-NodeA-restart list xray", listEntryX.ChainRef, nodeBInfo.NodeID, nodeB.name, "mihomo", exitMihomoTag)

	detailM, _ := crFetchInboundDetail(t, nodeA, nodeA.name, "mihomo", entryMihomoTag)
	crAssertChainRefMatches(t, "post-NodeA-restart detail mihomo", detailM.ChainRef, nodeBInfo.NodeID, nodeB.name, "xray", exitXrayTag)
	detailX, _ := crFetchInboundDetail(t, nodeA, nodeA.name, "xray", entryXrayTag)
	crAssertChainRefMatches(t, "post-NodeA-restart detail xray", detailX.ChainRef, nodeBInfo.NodeID, nodeB.name, "mihomo", exitMihomoTag)

	crAssertProxyEchoWorks(t, "pers-nodeA-restart-mihomo-to-xray", mihomoBin, entryMihomoSubURI, echo)
	crAssertProxyEchoWorks(t, "pers-nodeA-restart-xray-to-mihomo", mihomoBin, entryXraySubURI, echo)

	// Subsequent DELETE on Node A with delete_outbound=true still cascades revoke to Node B.
	d1Code, d1Body := crDeleteInboundWithOpts(t, nodeA, nodeA.name, "mihomo", entryMihomoTag, false, true)
	if d1Code != http.StatusOK {
		t.Fatalf("post-restart DELETE mihomo entry (delete_outbound=true) failed (%d): %s", d1Code, string(d1Body))
	}
	if isPortOpen(fmt.Sprintf("127.0.0.1:%d", xrayRelayPort)) {
		t.Fatalf("xray relay port %d remained open after post-restart DELETE", xrayRelayPort)
	}

	d2Code, d2Body := crDeleteInboundWithOpts(t, nodeA, nodeA.name, "xray", entryXrayTag, false, true)
	if d2Code != http.StatusOK {
		t.Fatalf("post-restart DELETE xray entry (delete_outbound=true) failed (%d): %s", d2Code, string(d2Body))
	}
	if isPortOpen(fmt.Sprintf("127.0.0.1:%d", mihomoRelayPort)) {
		t.Fatalf("mihomo relay port %d remained open after post-restart DELETE", mihomoRelayPort)
	}
	if left := crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)); len(left) != 0 {
		t.Fatalf("expected 0 remaining relays on Node B after cascade revokes, got %+v", left)
	}
}

func TestClusterE2E_ChainRelay_SnellOutboundValidation(t *testing.T) {
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "snell-e2e.db")
	sm, err := store.NewStoreManager(dbPath, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   32000,
		MaxPort:   32999,
		UseRandom: true,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { fm.Close() })
	um := usermanager.NewUserManager(fm, "snell-e2e-node")

	// Local dummy snell TCP listener so SnellContainer port + WaitDirectInboundReady are backed by a live bound socket.
	snellListenLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen dummy snell tcp: %v", err)
	}
	t.Cleanup(func() { _ = snellListenLn.Close() })
	go func() {
		for {
			conn, err := snellListenLn.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	snellPort := snellListenLn.Addr().(*net.TCPAddr).Port

	snellC, err := snell.NewSnellContainer(snell.SnellConfig{
		BinaryPath:     "/unused/snell-server",
		ConfigFilePath: filepath.Join(tmpDir, "snell.conf"),
		Listen:         "127.0.0.1",
		Port:           snellPort,
		PSK:            "snell-v5-secret-psk-2026",
		Version:        "v5",
	}, snell.WithStoreMgr(sm), snell.WithUserManager(um))
	if err != nil {
		t.Fatalf("NewSnellContainer: %v", err)
	}
	reg := container.NewContainerMgr(sm, container.BuildOptions{})
	reg.SetForTest(contracts.ContainerSnell, snellC)

	relayMgr := chainrelay.NewManager(sm.ChainRelayStore(), fm, reg, fm)
	t.Cleanup(func() { _ = relayMgr.RevokeByInbound(contracts.ContainerSnell, "snell-default") })

	// 1. SnellContainer -> ChainRelayManager.Provision -> produces relay snell:// URI.
	provRes, err := relayMgr.Provision(chainrelay.ProvisionRequest{
		ContainerType:    "snell",
		InboundTag:       "snell-default",
		Host:             "127.0.0.1",
		SourceNodeID:     "node-a-id",
		SourceNodeName:   "node-a",
		SourceInboundTag: "entry-snell-relay",
	})
	if err != nil {
		t.Fatalf("ChainRelayManager.Provision(snell) failed: %v", err)
	}
	if !strings.HasPrefix(provRes.OutboundURI, "snell://") {
		t.Fatalf("expected snell:// relay URI, got %q", provRes.OutboundURI)
	}
	if !strings.Contains(provRes.OutboundURI, "version=5") {
		t.Fatalf("expected version=5 in provisioned snell URI, got %q", provRes.OutboundURI)
	}
	if !isPortOpen(fmt.Sprintf("127.0.0.1:%d", provRes.BindPort)) {
		t.Fatalf("expected provisioned snell relay bind port %d to be open", provRes.BindPort)
	}

	// 2. Real running MihomoContainer accepts and starts snell:// chain outbounds (both provisioned URI & explicit obfs URI).
	mihomoDataDir := filepath.Join(tmpDir, "mihomo-data")
	if err := os.MkdirAll(mihomoDataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mihomoCfgPath := filepath.Join(mihomoDataDir, "config.yaml")
	mihomoCtrlPort, err := freeTCPPort()
	if err != nil {
		t.Fatal(err)
	}
	mihomoC, err := mihomo.NewMihomoContainer(
		mihomo.MihomoConfig{
			BinaryPath:         mihomoBin,
			ConfigFilePath:     mihomoCfgPath,
			DataDir:            mihomoDataDir,
			ExternalController: fmt.Sprintf("127.0.0.1:%d", mihomoCtrlPort),
			AutoDownload:       false,
		},
		mihomo.WithStoreMgr(sm),
		mihomo.WithPortClaimer(fm),
		mihomo.WithUserManager(um),
	)
	if err != nil {
		t.Fatalf("NewMihomoContainer: %v", err)
	}
	if err := mihomoC.Start(); err != nil {
		t.Fatalf("MihomoContainer.Start: %v", err)
	}
	t.Cleanup(func() { _ = mihomoC.Stop() })

	// Add chain inbound using the ChainRelayManager-provisioned snell:// URI.
	inPort1, err := freeTCPPort()
	if err != nil {
		t.Fatal(err)
	}
	if err := mihomoC.FastAddInbound("entry-snell-provisioned", map[string]any{
		"protocol":     "vmess",
		"port":         inPort1,
		"uuid":         "22222222-2222-4222-8222-222222222222",
		"inbound_type": "chain",
		"chain_uri":    provRes.OutboundURI,
	}); err != nil {
		t.Fatalf("mihomo FastAddInbound with provisioned snell:// failed: %v", err)
	}
	if err := waitPort(fmt.Sprintf("127.0.0.1:%d", inPort1), 10*time.Second); err != nil {
		t.Fatalf("mihomo chain listener port %d did not open: %v", inPort1, err)
	}

	// Add second chain inbound with explicit snell v5 + obfs=http + obfs-host URI.
	inPort2, err := freeTCPPort()
	if err != nil {
		t.Fatal(err)
	}
	if err := mihomoC.FastAddInbound("entry-snell-obfs-http", map[string]any{
		"protocol":     "vmess",
		"port":         inPort2,
		"uuid":         "33333333-3333-4333-8333-333333333333",
		"inbound_type": "chain",
		"chain_uri":    "snell://another-psk-2026@127.0.0.1:24432?version=5&obfs=http&obfs-host=bing.com#SnellObfs",
	}); err != nil {
		t.Fatalf("mihomo FastAddInbound with snell+obfs failed: %v", err)
	}
	if err := waitPort(fmt.Sprintf("127.0.0.1:%d", inPort2), 10*time.Second); err != nil {
		t.Fatalf("mihomo snell+obfs chain listener port %d did not open: %v", inPort2, err)
	}

	// Validate persisted mihomo config directly with `mihomo -t`.
	cmd := exec.Command(mihomoBin, "-t", "-d", mihomoDataDir, "-f", mihomoCfgPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mihomo -t config validation failed: %v\noutput:\n%s", err, string(out))
	}

	// 3. Real Xray executor MUST reject snell:// and suggest mihomo.
	xrayDir := filepath.Join(tmpDir, "xray-data")
	if err := os.MkdirAll(xrayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	xrayCfgPath := filepath.Join(xrayDir, "config.json")
	xrayAPIPort, err := freeTCPPort()
	if err != nil {
		t.Fatal(err)
	}
	writeChainXrayInitConfig(t, xrayCfgPath, xrayAPIPort)
	xrayExec, err := xray.NewExecutor(xray.ExecutorConfig{
		BinaryPath:     xrayBin,
		ConfigFilePath: xrayCfgPath,
		GRPCAPIAddress: fmt.Sprintf("127.0.0.1:%d", xrayAPIPort),
		PortClaimer:    fm,
		StoreMgr:       sm,
		UserManager:    um,
	})
	if err != nil {
		t.Fatalf("xray.NewExecutor: %v", err)
	}
	if err := xrayExec.Start(); err != nil {
		t.Fatalf("xrayExec.Start: %v", err)
	}
	t.Cleanup(func() { _ = xrayExec.Stop() })

	xrayChainPort, err := freeTCPPort()
	if err != nil {
		t.Fatal(err)
	}
	xrayErr := xrayExec.FastAddInbound("entry-xray-snell-reject", map[string]any{
		"protocol":     "vless",
		"port":         xrayChainPort,
		"uuid":         "44444444-4444-4444-8444-444444444444",
		"inbound_type": "chain",
		"chain_uri":    provRes.OutboundURI,
	})
	if xrayErr == nil {
		t.Fatalf("expected xray FastAddInbound to reject snell:// outbound, but it succeeded")
	}
	if !strings.Contains(strings.ToLower(xrayErr.Error()), "mihomo") {
		t.Fatalf("expected xray rejection error to suggest mihomo, got: %v", xrayErr)
	}

	// 4. Revoke the snell relay and verify its relay port closes cleanly.
	if err := relayMgr.Revoke(provRes.RelayID); err != nil {
		t.Fatalf("ChainRelayManager.Revoke(snell): %v", err)
	}
	if isPortOpen(fmt.Sprintf("127.0.0.1:%d", provRes.BindPort)) {
		t.Fatalf("snell relay port %d remained open after revoke", provRes.BindPort)
	}
}
