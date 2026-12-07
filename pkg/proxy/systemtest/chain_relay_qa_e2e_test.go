//go:build integration

package systemtest

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/mihomo"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/snell"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func TestClusterE2E_ChainRelay_QASupplement(t *testing.T) {
	t.Run("snell v4 provision mihomo -t and suspend/restore bind_port preservation", func(t *testing.T) {
		mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")

		tmpDir := t.TempDir()
		sm, err := store.NewStoreManager(filepath.Join(tmpDir, "snell-v4.db"), migrations.All)
		if err != nil {
			t.Fatalf("NewStoreManager: %v", err)
		}
		t.Cleanup(func() { _ = sm.Close() })

		fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
			MinPort:   33000,
			MaxPort:   33999,
			UseRandom: true,
		})
		if err != nil {
			t.Fatalf("NewDefaultForwardManager: %v", err)
		}
		t.Cleanup(func() { _ = fm.Close() })

		snellListenLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen dummy snell v4: %v", err)
		}
		t.Cleanup(func() { _ = snellListenLn.Close() })
		snellPort := snellListenLn.Addr().(*net.TCPAddr).Port

		sc, err := snell.NewSnellContainer(snell.SnellConfig{
			BinaryPath:     "/unused/snell-server",
			ConfigFilePath: filepath.Join(tmpDir, "snell.conf"),
			Listen:         "127.0.0.1",
			Port:           snellPort,
			PSK:            "qa-snell-v4-psk-secret",
			Version:        "4",
		}, snell.WithStoreMgr(sm))
		if err != nil {
			t.Fatalf("NewSnellContainer(v4): %v", err)
		}

		cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
		cm.SetForTest(contracts.ContainerSnell, sc)
		crm := chainrelay.NewManager(sm.ChainRelayStore(), fm, cm, fm)
		cm.SetRelayLifecycleHook(crm)
		t.Cleanup(func() { _ = crm.RevokeByInbound(contracts.ContainerSnell, "snell-default") })

		provRes, err := crm.Provision(chainrelay.ProvisionRequest{
			ContainerType:    "snell",
			InboundTag:       "snell-default",
			Host:             "127.0.0.1",
			SourceNodeID:     "entry-id",
			SourceNodeName:   "entry-a",
			SourceInboundTag: "qa-snell-v4-chain",
		})
		if err != nil {
			t.Fatalf("Provision(snell v4): %v", err)
		}
		if !strings.Contains(provRes.OutboundURI, "version=4") {
			t.Fatalf("expected version=4 in URI, got %q", provRes.OutboundURI)
		}
		if !isPortOpen(fmt.Sprintf("127.0.0.1:%d", provRes.BindPort)) {
			t.Fatalf("expected relay bind_port %d open", provRes.BindPort)
		}

		// Mihomo renders snell v4 chain outbound cleanly and passes `mihomo -t`.
		mihomoDir := filepath.Join(tmpDir, "mihomo")
		if err := os.MkdirAll(mihomoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		mihomoCfg := filepath.Join(mihomoDir, "config.yaml")
		ctrlPort, err := freeTCPPort()
		if err != nil {
			t.Fatal(err)
		}
		um := usermanager.NewUserManager(fm, "qa-snell-v4-node")
		mc, err := mihomo.NewMihomoContainer(
			mihomo.MihomoConfig{
				BinaryPath:         mihomoBin,
				ConfigFilePath:     mihomoCfg,
				DataDir:            mihomoDir,
				ExternalController: fmt.Sprintf("127.0.0.1:%d", ctrlPort),
				AutoDownload:       false,
			},
			mihomo.WithStoreMgr(sm),
			mihomo.WithPortClaimer(fm),
			mihomo.WithUserManager(um),
		)
		if err != nil {
			t.Fatalf("NewMihomoContainer: %v", err)
		}
		if err := mc.Start(); err != nil {
			t.Fatalf("MihomoContainer.Start: %v", err)
		}
		t.Cleanup(func() { _ = mc.Stop() })

		entryPort, err := freeTCPPort()
		if err != nil {
			t.Fatal(err)
		}
		if err := mc.FastAddInbound("qa-entry-snell-v4", map[string]any{
			"protocol":     "vmess",
			"port":         entryPort,
			"uuid":         "55555555-5555-4555-8555-555555555555",
			"inbound_type": "chain",
			"chain_uri":    provRes.OutboundURI,
		}); err != nil {
			t.Fatalf("mihomo FastAddInbound(snell v4): %v", err)
		}
		if out, err := exec.Command(mihomoBin, "-t", "-d", mihomoDir, "-f", mihomoCfg).CombinedOutput(); err != nil {
			t.Fatalf("mihomo -t failed for snell v4 config: %v\n%s", err, string(out))
		}

		// SuspendContainerRelays + RestoreContainerRelays preserves exact BindPort.
		if err := crm.SuspendContainerRelays(contracts.ContainerSnell); err != nil {
			t.Fatalf("SuspendContainerRelays: %v", err)
		}
		if isPortOpen(fmt.Sprintf("127.0.0.1:%d", provRes.BindPort)) {
			t.Fatalf("relay port %d stayed open during suspend", provRes.BindPort)
		}
		if err := crm.RestoreContainerRelays(contracts.ContainerSnell); err != nil {
			t.Fatalf("RestoreContainerRelays: %v", err)
		}
		if !isPortOpen(fmt.Sprintf("127.0.0.1:%d", provRes.BindPort)) {
			t.Fatalf("relay port %d did not reopen on restore", provRes.BindPort)
		}

		if err := crm.Revoke(provRes.RelayID); err != nil {
			t.Fatalf("Revoke(snell v4): %v", err)
		}
		if isPortOpen(fmt.Sprintf("127.0.0.1:%d", provRes.BindPort)) {
			t.Fatalf("relay port %d stayed open after revoke", provRes.BindPort)
		}
	})

	t.Run("cluster node_id disambiguation target=all normalization and offline exit cascade delete", func(t *testing.T) {
		c, _, _ := crStartCluster(t)
		nodeA := c.addEndNode(t)
		nodeB := c.addEndNode(t)
		c.waitConverged(t, 60*time.Second)
		c.waitFanoutReady(t, 60*time.Second)

		nodesView := nodeA.knownNodes(t)
		nodeBInfo := nodesView[nodeB.name]
		if nodeBInfo.NodeID == "" {
			t.Fatalf("expected non-empty node_id for %s", nodeB.name)
		}

		const exitTag = "qa-exit-xray"
		crFastAddOK(t, nodeB, map[string]any{
			"target":           nodeB.name,
			"container":        "xray",
			"tag":              exitTag,
			"protocol":         "vless",
			"transport":        "tcp",
			"security":         "tls",
			"self_signed":      true,
			"skip_cert_verify": true,
			"inbound_type":     "direct",
		})

		// target: "all" with chain_target must return 400 (self-loop) and create zero relays.
		allCode, allBody, _ := crFastAdd(t, nodeA, map[string]any{
			"target":       "all",
			"container":    "mihomo",
			"tag":          "qa-target-all-reject",
			"protocol":     "vless",
			"inbound_type": "chain",
			"chain_target": map[string]any{
				"node":      nodeBInfo.NodeID,
				"container": "xray",
				"inbound":   exitTag,
			},
		})
		if allCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for target=all + chain_target, got %d: %s", allCode, string(allBody))
		}
		if left := crFindRelaysForInbound(crReadChainRelaysSQLite(t, crNodeDBPath(nodeB)), "xray", exitTag); len(left) != 0 {
			t.Fatalf("target=all leaked relay on nodeB: %+v", left)
		}

		// Mixed-case padded container names + explicit node_id disambiguation succeed.
		_, fastResp := crFastAddOK(t, nodeA, map[string]any{
			"target":           nodeA.name,
			"container":        " MIHOMO ",
			"tag":              "qa-norm-entry",
			"protocol":         "vless",
			"transport":        "tcp",
			"security":         "tls",
			"self_signed":      true,
			"skip_cert_verify": true,
			"inbound_type":     "chain",
			"chain_target": map[string]any{
				"node":      nodeBInfo.NodeID,
				"container": " XRAY ",
				"inbound":   exitTag,
			},
		})
		if fastResp.ChainRef == nil || fastResp.ChainRef.ExitContainer != "xray" || fastResp.ChainRef.ExitNodeID != nodeBInfo.NodeID {
			t.Fatalf("unexpected chain_ref after normalization/node_id: %+v", fastResp.ChainRef)
		}

		// DELETE /api/inbounds with padded uppercase container hits 409 protection.
		del409Code, del409Body := crDeleteInbound(t, nodeA, nodeB.name, " XRAY ", exitTag, false)
		if del409Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict with padded uppercase container, got %d: %s", del409Code, string(del409Body))
		}

		// Kill exit node completely -> upstream DELETE /api/inbounds on entry node MUST still return 200 promptly!
		nodeB.shutdown()

		delStart := time.Now()
		delCode, delBody := crDeleteInbound(t, nodeA, nodeA.name, " MIHOMO ", "qa-norm-entry", false)
		elapsed := time.Since(delStart)
		if delCode != http.StatusOK {
			t.Fatalf("upstream DELETE /api/inbounds with dead exit node failed (%d): %s", delCode, string(delBody))
		}
		if elapsed > 12*time.Second {
			t.Fatalf("upstream DELETE /api/inbounds with dead exit node took too long: %v", elapsed)
		}

		listMap, _ := crFetchInbounds(t, nodeA, nodeA.name)
		for _, ib := range listMap[nodeA.name] {
			if ib.Name == "qa-norm-entry" {
				t.Fatalf("expected qa-norm-entry removed on nodeA after delete, still present: %+v", ib)
			}
		}
	})
}
