//go:build integration

package systemtest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lureiny/v2raymg/pkg/proxy/containers/mihomo"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/xray"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func queryMihomoProxiesAPI(t *testing.T, apiAddr, secret string) map[string]struct {
	Type string `json:"type"`
} {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+apiAddr+"/proxies", nil)
	require.NoError(t, err)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "GET /proxies body=%s", string(body))

	var payload struct {
		Proxies map[string]struct {
			Type string `json:"type"`
		} `json:"proxies"`
	}
	require.NoError(t, json.Unmarshal(body, &payload))
	return payload.Proxies
}

func TestOutboundCompat_RealXray(t *testing.T) {
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	tmpDir := t.TempDir()
	ctx := context.Background()

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   31000,
		MaxPort:   31199,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	sm, err := store.NewStoreManager(filepath.Join(tmpDir, "xray-ob.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "xray-ob-compat")
	require.NoError(t, err)

	grpcPort, err := freeTCPPort()
	require.NoError(t, err)
	cfgPath := filepath.Join(tmpDir, "xray.json")
	writeChainXrayInitConfig(t, cfgPath, grpcPort)

	execCont, err := xray.NewExecutor(xray.ExecutorConfig{
		BinaryPath:        xrayBin,
		ConfigFilePath:    cfgPath,
		GRPCAPIAddress:    fmt.Sprintf("127.0.0.1:%d", grpcPort),
		PortClaimer:       fm,
		StoreMgr:          sm,
		UserManager:       um,
		ReconcileInterval: 30 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, execCont.Start())
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = execCont.Stop()
		}
	})
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", grpcPort), 10*time.Second))

	// Coexisting chain inbound with the exact same base tag "shared-tag".
	chainPort, err := freeTCPPort()
	require.NoError(t, err)
	require.NoError(t, execCont.FastAddInbound("shared-tag", map[string]any{
		"protocol":     "shadowsocks",
		"method":       "2022-blake3-aes-256-gcm",
		"password":     randBase64Key(32),
		"port":         chainPort,
		"listen":       "127.0.0.1",
		"inbound_type": string(contracts.InboundTypeChain),
		"chain_uri":    "socks5://203.0.113.10:1080#chain",
	}))

	// 1. Real xray api ado for unreferenced standalone outbound __out__:shared-tag.
	require.NoError(t, execCont.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "shared-tag",
		URI:    "socks5://203.0.113.11:1080#ob-v1",
		Remark: "v1",
	}))
	got, ok := execCont.GetOutbound("shared-tag")
	require.True(t, ok)
	require.Equal(t, "v1", got.Remark)

	// 2. Real xray api rmo -> ado hot-swap.
	require.NoError(t, execCont.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "shared-tag",
		URI:    "socks5://user:secretpw@203.0.113.12:2080#ob-v2",
		Remark: "v2",
	}))
	got, ok = execCont.GetOutbound("shared-tag")
	require.True(t, ok)
	require.Equal(t, "v2", got.Remark)
	require.Equal(t, "socks5://user:secretpw@203.0.113.12:2080#ob-v2", got.URI)

	// 3. Hot Restore convergence (rmo -> ado on existing live tag).
	require.NoError(t, execCont.Restore(ctx))

	// 4. Cold restart recovery from SQLite outbounds table.
	require.NoError(t, execCont.Stop())
	stopped = true
	require.NoError(t, execCont.Start())
	stopped = false
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", grpcPort), 10*time.Second))

	obs := execCont.ListOutbounds()
	require.Len(t, obs, 2)
	require.Equal(t, "chain-shared-tag", obs[0].Tag)
	require.Equal(t, contracts.OutboundManagedByChainInbound, obs[0].ManagedBy)
	require.Equal(t, "shared-tag", obs[1].Tag)
	require.Equal(t, "v2", obs[1].Remark)
	require.Empty(t, obs[1].ManagedBy)
	_, err = execCont.GetInboundConfig("shared-tag")
	require.NoError(t, err, "coexisting chain inbound must survive restart")

	// 5. Real xray api rmo removes standalone outbound without disturbing chain inbound or its auto-created outbound.
	require.NoError(t, execCont.RemoveOutbound(ctx, "shared-tag"))
	obs = execCont.ListOutbounds()
	require.Len(t, obs, 1)
	require.Equal(t, "chain-shared-tag", obs[0].Tag)
	_, err = execCont.GetInboundConfig("shared-tag")
	require.NoError(t, err, "coexisting chain inbound must remain intact after removing standalone outbound")
}

func TestOutboundCompat_RealMihomo(t *testing.T) {
	mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")
	tmpDir := t.TempDir()
	ctx := context.Background()

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   31200,
		MaxPort:   31399,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	sm, err := store.NewStoreManager(filepath.Join(tmpDir, "mihomo-ob.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "mihomo-ob-compat")
	require.NoError(t, err)

	apiPort, err := freeTCPPort()
	require.NoError(t, err)
	apiAddr := fmt.Sprintf("127.0.0.1:%d", apiPort)
	dataDir := filepath.Join(tmpDir, "mihomo-data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))

	const secret = "mihomo-compat-secret"
	mc, err := mihomo.NewMihomoContainer(mihomo.MihomoConfig{
		BinaryPath:         mihomoBin,
		ConfigFilePath:     filepath.Join(tmpDir, "mihomo.yaml"),
		DataDir:            dataDir,
		ExternalController: apiAddr,
		Secret:             secret,
		ReleaseTag:         "Prerelease-Alpha",
		AutoDownload:       false,
	}, mihomo.WithStoreMgr(sm), mihomo.WithPortClaimer(fm), mihomo.WithUserManager(um))
	require.NoError(t, err)
	require.NoError(t, mc.Start())
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = mc.Stop()
		}
		mc.Close()
	})
	require.NoError(t, waitPort(apiAddr, 10*time.Second))

	// Coexisting chain inbound with the exact same base tag "shared-tag".
	chainPort, err := freeTCPPort()
	require.NoError(t, err)
	require.NoError(t, mc.FastAddInbound("shared-tag", map[string]any{
		"protocol":     "shadowsocks",
		"cipher":       "2022-blake3-aes-256-gcm",
		"password":     randBase64Key(32),
		"port":         chainPort,
		"listen":       "127.0.0.1",
		"inbound_type": string(contracts.InboundTypeChain),
		"chain_uri":    "socks5://203.0.113.10:1080#chain",
	}))

	// 1. Add standalone outbound via real PUT /configs.
	require.NoError(t, mc.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "shared-tag",
		URI:    "socks5://203.0.113.11:1080#ob-v1",
		Remark: "v1",
	}))
	proxies := queryMihomoProxiesAPI(t, apiAddr, secret)
	require.Contains(t, proxies, chain.OutboundKernelTag("shared-tag"))
	require.Contains(t, proxies, chain.OutboundKernelTag("chain-shared-tag"))
	require.NotContains(t, proxies, "__chain_out__:shared-tag")
	require.Equal(t, "Socks5", proxies[chain.OutboundKernelTag("shared-tag")].Type)

	// 2. Update standalone outbound to snell v4 and verify live proxy type change.
	require.NoError(t, mc.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "shared-tag",
		URI:    "snell://snellsecret@203.0.113.12:443?version=4#snell-v4",
		Remark: "v2",
	}))
	proxies = queryMihomoProxiesAPI(t, apiAddr, secret)
	require.Equal(t, "Snell", proxies[chain.OutboundKernelTag("shared-tag")].Type)
	require.Contains(t, proxies, chain.OutboundKernelTag("chain-shared-tag"))
	require.NotContains(t, proxies, "__chain_out__:shared-tag")

	// 3. Cold Stop/Start recovery from SQLite outbounds table.
	require.NoError(t, mc.Stop())
	stopped = true
	require.NoError(t, mc.Start())
	stopped = false
	require.NoError(t, waitPort(apiAddr, 10*time.Second))

	proxies = queryMihomoProxiesAPI(t, apiAddr, secret)
	require.Equal(t, "Snell", proxies[chain.OutboundKernelTag("shared-tag")].Type)
	require.Contains(t, proxies, chain.OutboundKernelTag("chain-shared-tag"))
	require.NotContains(t, proxies, "__chain_out__:shared-tag")

	// 4. Remove standalone outbound; chain inbound and its auto-created outbound remain live.
	require.NoError(t, mc.RemoveOutbound(ctx, "shared-tag"))
	proxies = queryMihomoProxiesAPI(t, apiAddr, secret)
	require.NotContains(t, proxies, chain.OutboundKernelTag("shared-tag"))
	require.Contains(t, proxies, chain.OutboundKernelTag("chain-shared-tag"))
	require.NotContains(t, proxies, "__chain_out__:shared-tag")
}

func TestOutboundCompat_RealSingbox(t *testing.T) {
	singboxBin := requireSingboxBin(t)
	tmpDir := t.TempDir()
	ctx := context.Background()

	rig := startSingboxContainer(t, tmpDir, singboxBin, singboxRigOpts{
		FwdMinPort: 31400,
		FwdMaxPort: 31599,
	})

	// Coexisting chain inbound with the exact same base tag "shared-tag".
	chainPort, err := freeTCPPort()
	require.NoError(t, err)
	require.NoError(t, rig.container.FastAddInbound("shared-tag", map[string]any{
		protocolparams.KeyProtocol:   "ss",
		protocolparams.KeyPort:       chainPort,
		protocolparams.KeyListenAddr: "127.0.0.1",
		protocolparams.KeyCipher:     "2022-blake3-aes-256-gcm",
		protocolparams.KeyPassword:   mustRandomBase64Key(t, 32),
		"inbound_type":               string(contracts.InboundTypeChain),
		"chain_uri":                  "socks5://203.0.113.10:1080#chain",
	}))

	// 1. Standalone socks5 outbound sharing base tag "shared-tag" (real sing-box check + restart).
	require.NoError(t, rig.container.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "shared-tag",
		URI:    "socks5://203.0.113.11:1080#ob-v1",
		Remark: "v1",
	}))
	require.True(t, rig.container.IsRunning())

	// 2. Standalone shadow-tls SS outbound (verifies real sing-box check accepts [__out__:ob-stls:shadowtls, __out__:ob-stls]).
	ssPass := base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:stls-pass-secret"))
	stlsURI := fmt.Sprintf("ss://%s@203.0.113.13:443/?plugin=shadow-tls%%3Bversion%%3D3%%3Bhost%%3Dexample.com%%3Bpassword%%3Dstls-outer-pw#stls", ssPass)
	require.NoError(t, rig.container.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "ob-stls",
		URI:    stlsURI,
		Remark: "shadow-tls-ob",
	}))
	require.True(t, rig.container.IsRunning())

	// 3. Standalone snell v4 outbound.
	require.NoError(t, rig.container.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "ob-snell",
		URI:    "snell://snellsecret@203.0.113.14:443?version=4#snell-v4",
		Remark: "snell-ob",
	}))
	require.True(t, rig.container.IsRunning())

	// 4. Update standalone outbound and verify Restore + cold Stop/Start recovery.
	require.NoError(t, rig.container.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "shared-tag",
		URI:    "socks5://user:pw@203.0.113.15:2080#ob-v2",
		Remark: "v2",
	}))
	require.True(t, rig.container.IsRunning())

	require.NoError(t, rig.container.Restore(ctx))
	require.True(t, rig.container.IsRunning())

	require.NoError(t, rig.container.Stop())
	require.NoError(t, rig.container.Start())
	require.True(t, rig.container.IsRunning())

	obs := rig.container.ListOutbounds()
	require.Len(t, obs, 4)
	require.Equal(t, "chain-shared-tag", obs[0].Tag)
	require.Equal(t, contracts.OutboundManagedByChainInbound, obs[0].ManagedBy)
	require.Equal(t, "ob-snell", obs[1].Tag)
	require.Equal(t, "ob-stls", obs[2].Tag)
	require.Equal(t, "shared-tag", obs[3].Tag)
	require.Equal(t, "v2", obs[3].Remark)

	// Verify generated sing-box JSON on disk contains all standalone outbounds and unified chain outbound.
	cfgBytes, err := os.ReadFile(filepath.Join(tmpDir, "singbox-config.json"))
	require.NoError(t, err)
	var sbCfg struct {
		Outbounds []map[string]any `json:"outbounds"`
	}
	require.NoError(t, json.Unmarshal(cfgBytes, &sbCfg))
	tags := make(map[string]bool, len(sbCfg.Outbounds))
	for _, ob := range sbCfg.Outbounds {
		tag, _ := ob["tag"].(string)
		tags[tag] = true
	}
	for _, want := range []string{
		"direct",
		"__out__:chain-shared-tag",
		"__out__:shared-tag",
		"__out__:ob-stls",
		"__out__:ob-stls:shadowtls",
		"__out__:ob-snell",
	} {
		require.True(t, tags[want], "sing-box config missing outbound tag %q (got %v)", want, tags)
	}
	require.False(t, tags["__chain_out__:shared-tag"], "sing-box config must not emit duplicate __chain_out__ tag (got %v)", tags)

	// 5. Remove standalone outbounds; coexisting chain inbound and its auto-created outbound remain intact.
	require.NoError(t, rig.container.RemoveOutbound(ctx, "shared-tag"))
	require.NoError(t, rig.container.RemoveOutbound(ctx, "ob-stls"))
	require.NoError(t, rig.container.RemoveOutbound(ctx, "ob-snell"))
	require.True(t, rig.container.IsRunning())
	obs = rig.container.ListOutbounds()
	require.Len(t, obs, 1)
	require.Equal(t, "chain-shared-tag", obs[0].Tag)
	_, err = rig.container.GetInboundConfig("shared-tag")
	require.NoError(t, err, "coexisting singbox chain inbound must remain intact")
}

func TestOutboundCompat_DynamicContainerDisableReenable(t *testing.T) {
	mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")
	tmpDir := t.TempDir()
	ctx := context.Background()

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   31600,
		MaxPort:   31799,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	sm, err := store.NewStoreManager(filepath.Join(tmpDir, "dyn-ob.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "dyn-ob-compat")
	require.NoError(t, err)

	apiPort, err := freeTCPPort()
	require.NoError(t, err)
	apiAddr := fmt.Sprintf("127.0.0.1:%d", apiPort)
	dataDir := filepath.Join(tmpDir, "mihomo-data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))

	cm := container.NewContainerMgr(sm, container.BuildOptions{
		UserManager: um,
		PortClaimer: fm,
	})
	require.NoError(t, cm.LoadFromConfig(container.ContainerMgrConfig{
		Containers: []container.ContainerEntry{
			{
				Type:    contracts.ContainerMihomo,
				Enabled: true,
				Config: map[string]any{
					"binary_path":         mihomoBin,
					"config_file_path":    filepath.Join(tmpDir, "mihomo.yaml"),
					"data_dir":            dataDir,
					"external_controller": apiAddr,
					"secret":              "dyn-ob-secret",
					"release_tag":         "Prerelease-Alpha",
					"auto_download":       false,
				},
			},
		},
	}))
	require.NoError(t, cm.StartAll(ctx))
	t.Cleanup(func() { _ = cm.StopAll() })
	require.NoError(t, waitPort(apiAddr, 10*time.Second))

	c, ok := cm.Get(contracts.ContainerMihomo)
	require.True(t, ok)
	om, ok := c.(container.OutboundManager)
	require.True(t, ok)

	require.NoError(t, om.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "dyn-ob-1",
		URI:    "socks5://203.0.113.21:1080#ob1",
		Remark: "first",
	}))
	require.NoError(t, om.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "dyn-ob-2",
		URI:    "snell://dynsecret@203.0.113.22:443?version=4#ob2",
		Remark: "second",
	}))

	proxies := queryMihomoProxiesAPI(t, apiAddr, "dyn-ob-secret")
	require.Contains(t, proxies, "__out__:dyn-ob-1")
	require.Contains(t, proxies, "__out__:dyn-ob-2")

	// Disable container: SQLite outbounds must remain intact.
	_, err = cm.DisableContainer(ctx, string(contracts.ContainerMihomo))
	require.NoError(t, err)
	recs, err := sm.OutboundStore().ListByContainer(string(contracts.ContainerMihomo))
	require.NoError(t, err)
	require.Len(t, recs, 2)

	// Re-enable container: both outbounds must restore into memory and live mihomo API.
	_, err = cm.EnableContainer(ctx, string(contracts.ContainerMihomo), nil)
	require.NoError(t, err)
	require.NoError(t, waitPort(apiAddr, 10*time.Second))

	c2, ok := cm.Get(contracts.ContainerMihomo)
	require.True(t, ok)
	om2, ok := c2.(container.OutboundManager)
	require.True(t, ok)
	obs := om2.ListOutbounds()
	require.Len(t, obs, 2)
	require.Equal(t, "dyn-ob-1", obs[0].Tag)
	require.Equal(t, "dyn-ob-2", obs[1].Tag)

	proxies = queryMihomoProxiesAPI(t, apiAddr, "dyn-ob-secret")
	require.Contains(t, proxies, "__out__:dyn-ob-1")
	require.Contains(t, proxies, "__out__:dyn-ob-2")
}

func TestOutboundCompat_V22ToV23UpgradeAndBoot(t *testing.T) {
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	mihomoBin := optionalEnvBin(t, "MIHOMO_BIN")
	if mihomoBin == "" {
		if info, err := os.Stat(defaultMihomoChainBin); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			mihomoBin = defaultMihomoChainBin
		}
	}
	singboxBin := optionalEnvBin(t, "SINGBOX_BIN")

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "v22-upgrade.db")
	ctx := context.Background()

	// Allocate distinct listener ports for the 3 legacy chain inbounds.
	xrayPort, err := freeTCPPort()
	require.NoError(t, err)
	mihomoPort, err := freeTCPPort()
	require.NoError(t, err)
	singboxPort, err := freeTCPPort()
	require.NoError(t, err)

	xrayKey := randBase64Key(32)
	mihomoKey := randBase64Key(32)
	singboxKey := mustRandomBase64Key(t, 32)

	xrayNative := fmt.Sprintf(`{"tag":"legacy-xray-chain","listen":"127.0.0.1","port":%d,"protocol":"shadowsocks","settings":{"method":"2022-blake3-aes-256-gcm","password":%q,"network":"tcp,udp"}}`, xrayPort, xrayKey)
	mihomoNative := fmt.Sprintf(`{"tag":"legacy-mihomo-chain","protocol":"shadowsocks","port":%d,"listen_addr":"127.0.0.1","shared_cred":{"password":%q,"cipher":"2022-blake3-aes-256-gcm"}}`, mihomoPort, mihomoKey)
	singboxNative := fmt.Sprintf(`{"tag":"legacy-singbox-chain","protocol":"shadowsocks","port":%d,"listen_addr":"127.0.0.1","protocol_params":{"tag":"legacy-singbox-chain","protocol":"shadowsocks","port":%d,"listen_addr":"127.0.0.1","ss":{"cipher":"2022-blake3-aes-256-gcm","password":%q}}}`, singboxPort, singboxPort, singboxKey)

	const (
		xrayRefJSON    = `{"exit_node_id":"exit-b","exit_node_name":"node-b","exit_container":"xray","exit_inbound_tag":"ex-x","relay_id":"rel-x"}`
		mihomoRefJSON  = `{"exit_node_id":"exit-b","exit_node_name":"node-b","exit_container":"mihomo","exit_inbound_tag":"ex-m","relay_id":"rel-m"}`
		singboxRefJSON = `{"exit_node_id":"exit-b","exit_node_name":"node-b","exit_container":"singbox","exit_inbound_tag":"ex-s","relay_id":"rel-s"}`
	)

	// 1. Seed a genuine v22 SQLite DB (migrated to v22 only — no inbounds.outbound_tag column yet).
	rawDB, err := store.Open(dbPath)
	require.NoError(t, err)
	require.NoError(t, store.Migrate(rawDB, migrations.All[:22]))
	_, err = rawDB.DB().Exec(`
		INSERT INTO inbounds (
			tag, container_type, cert_source, cert_domain, native_json,
			inbound_type, access_tags, chain_outbound_uri, remark, chain_ref_json
		) VALUES
			('legacy-xray-chain', 'xray', 'none', '', ?, 'chain', '["vip"]', 'socks5://xuser:xpass@203.0.113.41:1080#XrayFrag', 'Legacy Xray', ?),
			('legacy-mihomo-chain', 'mihomo', 'none', '', ?, 'chain', '["vip"]', 'socks5://muser:mpass@203.0.113.42:1080#MihomoFrag', '', ?),
			('legacy-singbox-chain', 'singbox', 'none', '', ?, 'chain', '["vip"]', 'socks5://suser:spass@203.0.113.43:1080#SingboxFrag', 'Legacy Singbox', ?)
	`, xrayNative, xrayRefJSON, mihomoNative, mihomoRefJSON, singboxNative, singboxRefJSON)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	// 2. Open with Stage 2 StoreManager (runs v23 migration + MigrateLegacyChainInbounds).
	sm, err := store.NewStoreManager(dbPath, migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	// 3. Assert lossless migration & cleared legacy inbound columns.
	for _, tc := range []struct {
		tag        string
		ct         string
		wantObTag  string
		wantURI    string
		wantRemark string
		wantRef    string
	}{
		{"legacy-xray-chain", "xray", "chain-legacy-xray-chain", "socks5://xuser:xpass@203.0.113.41:1080#XrayFrag", "Legacy Xray", xrayRefJSON},
		{"legacy-mihomo-chain", "mihomo", "chain-legacy-mihomo-chain", "socks5://muser:mpass@203.0.113.42:1080#MihomoFrag", "MihomoFrag", mihomoRefJSON},
		{"legacy-singbox-chain", "singbox", "chain-legacy-singbox-chain", "socks5://suser:spass@203.0.113.43:1080#SingboxFrag", "Legacy Singbox", singboxRefJSON},
	} {
		inbRec, err := sm.InboundStore().Get(tc.tag)
		require.NoError(t, err)
		require.NotNil(t, inbRec)
		require.Equal(t, tc.wantObTag, inbRec.OutboundTag, "inbound %s outbound_tag", tc.tag)
		require.Empty(t, inbRec.ChainOutboundURI, "inbound %s chain_outbound_uri must be cleared", tc.tag)
		require.Empty(t, inbRec.ChainRefJSON, "inbound %s chain_ref_json must be cleared", tc.tag)

		obRec, err := sm.OutboundStore().Get(tc.ct, tc.wantObTag)
		require.NoError(t, err)
		require.NotNil(t, obRec, "outbound (%s, %s) missing after upgrade", tc.ct, tc.wantObTag)
		require.Equal(t, contracts.OutboundManagedByChainInbound, obRec.ManagedBy)
		require.Equal(t, tc.wantURI, obRec.URI)
		require.Equal(t, tc.wantRemark, obRec.Remark)
		require.Equal(t, tc.wantRef, obRec.ChainRefJSON)
	}

	// Idempotent re-run must migrate 0 rows.
	migratedAgain, err := sm.MigrateLegacyChainInbounds()
	require.NoError(t, err)
	require.Equal(t, 0, migratedAgain)

	// 4. Boot real binaries against the upgraded store and verify clean restore.
	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   31800,
		MaxPort:   31999,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "v22-v23-upgrade")
	require.NoError(t, err)

	// 4a. Real xray.
	t.Run("xray", func(t *testing.T) {
		grpcPort, err := freeTCPPort()
		require.NoError(t, err)
		cfgPath := filepath.Join(tmpDir, "xray-upgrade.json")
		writeChainXrayInitConfig(t, cfgPath, grpcPort)
		execCont, err := xray.NewExecutor(xray.ExecutorConfig{
			BinaryPath:        xrayBin,
			ConfigFilePath:    cfgPath,
			GRPCAPIAddress:    fmt.Sprintf("127.0.0.1:%d", grpcPort),
			PortClaimer:       fm,
			StoreMgr:          sm,
			UserManager:       um,
			ReconcileInterval: 30 * time.Second,
		})
		require.NoError(t, err)
		require.NoError(t, execCont.Start())
		t.Cleanup(func() { _ = execCont.Stop() })
		require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", grpcPort), 10*time.Second))
		require.NoError(t, execCont.Restore(ctx))

		ob, ok := execCont.GetOutbound("chain-legacy-xray-chain")
		require.True(t, ok, "xray missing migrated outbound")
		require.Equal(t, contracts.OutboundManagedByChainInbound, ob.ManagedBy)
		require.Equal(t, "socks5://xuser:xpass@203.0.113.41:1080#XrayFrag", ob.URI)
		require.NotNil(t, ob.ChainRef)
		require.Equal(t, "rel-x", ob.ChainRef.RelayID)

		meta, ok := execCont.GetInboundMeta("legacy-xray-chain")
		require.True(t, ok, "xray missing restored legacy chain inbound")
		require.Equal(t, "chain-legacy-xray-chain", meta.OutboundTag)
		require.Equal(t, "socks5://xuser:xpass@203.0.113.41:1080#XrayFrag", meta.ChainOutboundURI)
		require.NotNil(t, meta.ChainRef)
		require.Equal(t, "rel-x", meta.ChainRef.RelayID)
	})

	// 4b. Real mihomo (if binary present).
	t.Run("mihomo", func(t *testing.T) {
		if mihomoBin == "" {
			t.Skip("mihomo binary not available")
		}
		apiPort, err := freeTCPPort()
		require.NoError(t, err)
		apiAddr := fmt.Sprintf("127.0.0.1:%d", apiPort)
		dataDir := filepath.Join(tmpDir, "mihomo-upgrade-data")
		require.NoError(t, os.MkdirAll(dataDir, 0o755))
		const secret = "mihomo-upgrade-secret"
		mc, err := mihomo.NewMihomoContainer(mihomo.MihomoConfig{
			BinaryPath:         mihomoBin,
			ConfigFilePath:     filepath.Join(tmpDir, "mihomo-upgrade.yaml"),
			DataDir:            dataDir,
			ExternalController: apiAddr,
			Secret:             secret,
			ReleaseTag:         "Prerelease-Alpha",
			AutoDownload:       false,
		}, mihomo.WithStoreMgr(sm), mihomo.WithPortClaimer(fm), mihomo.WithUserManager(um))
		require.NoError(t, err)
		require.NoError(t, mc.Start())
		t.Cleanup(func() {
			_ = mc.Stop()
			mc.Close()
		})
		require.NoError(t, waitPort(apiAddr, 10*time.Second))

		proxies := queryMihomoProxiesAPI(t, apiAddr, secret)
		require.Contains(t, proxies, "__out__:chain-legacy-mihomo-chain")
		require.NotContains(t, proxies, "__chain_out__:legacy-mihomo-chain")

		ob, ok := mc.GetOutbound("chain-legacy-mihomo-chain")
		require.True(t, ok, "mihomo missing migrated outbound")
		require.Equal(t, contracts.OutboundManagedByChainInbound, ob.ManagedBy)
		require.Equal(t, "MihomoFrag", ob.Remark)
		require.NotNil(t, ob.ChainRef)
		require.Equal(t, "rel-m", ob.ChainRef.RelayID)

		meta, ok := mc.GetInboundMeta("legacy-mihomo-chain")
		require.True(t, ok, "mihomo missing restored legacy chain inbound")
		require.Equal(t, "chain-legacy-mihomo-chain", meta.OutboundTag)
		require.Equal(t, "socks5://muser:mpass@203.0.113.42:1080#MihomoFrag", meta.ChainOutboundURI)
		require.NotNil(t, meta.ChainRef)
		require.Equal(t, "rel-m", meta.ChainRef.RelayID)
	})

	// 4c. Real sing-box (if SINGBOX_BIN set).
	t.Run("singbox", func(t *testing.T) {
		if singboxBin == "" {
			t.Skip("SINGBOX_BIN not set")
		}
		sbDir := filepath.Join(tmpDir, "singbox-upgrade")
		require.NoError(t, os.MkdirAll(sbDir, 0o755))
		rig := startSingboxContainer(t, sbDir, singboxBin, singboxRigOpts{
			StoreDSN:   dbPath,
			FwdMinPort: 32000,
			FwdMaxPort: 32099,
		})
		require.True(t, rig.container.IsRunning())

		ob, ok := rig.container.GetOutbound("chain-legacy-singbox-chain")
		require.True(t, ok, "singbox missing migrated outbound")
		require.Equal(t, contracts.OutboundManagedByChainInbound, ob.ManagedBy)
		require.NotNil(t, ob.ChainRef)
		require.Equal(t, "rel-s", ob.ChainRef.RelayID)

		meta, ok := rig.container.GetInboundMeta("legacy-singbox-chain")
		require.True(t, ok, "singbox missing restored legacy chain inbound")
		require.Equal(t, "chain-legacy-singbox-chain", meta.OutboundTag)
		require.Equal(t, "socks5://suser:spass@203.0.113.43:1080#SingboxFrag", meta.ChainOutboundURI)
		require.NotNil(t, meta.ChainRef)
		require.Equal(t, "rel-s", meta.ChainRef.RelayID)

		cfgBytes, err := os.ReadFile(filepath.Join(sbDir, "singbox-config.json"))
		require.NoError(t, err)
		var sbCfg struct {
			Outbounds []map[string]any `json:"outbounds"`
			Route     struct {
				Rules []map[string]any `json:"rules"`
			} `json:"route"`
		}
		require.NoError(t, json.Unmarshal(cfgBytes, &sbCfg))
		tags := make(map[string]bool, len(sbCfg.Outbounds))
		for _, o := range sbCfg.Outbounds {
			tag, _ := o["tag"].(string)
			tags[tag] = true
		}
		require.True(t, tags["__out__:chain-legacy-singbox-chain"], "singbox config missing migrated outbound tag: %v", tags)
		require.False(t, tags["__chain_out__:legacy-singbox-chain"], "singbox config must not emit duplicate legacy __chain_out__ tag: %v", tags)
		_ = ctx
	})
}

func TestOutboundCompat_SharedOutboundLifecycle(t *testing.T) {
	t.Run("xray", func(t *testing.T) {
		xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
		singboxBin := optionalEnvBin(t, "SINGBOX_BIN")
		tmpDir := t.TempDir()
		ctx := context.Background()

		echo := newChainEchoServer(t)
		backendA := newChainAuthSocks5Server(t, "ua", "pa")
		backendB := newChainAuthSocks5Server(t, "ub", "pb")
		uriA := fmt.Sprintf("socks5://ua:pa@127.0.0.1:%d#BackendA", backendA.Port())
		uriB := fmt.Sprintf("socks5://ub:pb@127.0.0.1:%d#BackendB", backendB.Port())

		fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{MinPort: 32100, MaxPort: 32199, UseRandom: true})
		require.NoError(t, err)
		t.Cleanup(func() { _ = fm.Close() })
		sm, err := store.NewStoreManager(filepath.Join(tmpDir, "xray-shared.db"), migrations.All)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sm.Close() })
		um, err := usermanager.NewUserManagerWithStore(fm, sm, "xray-shared-ob")
		require.NoError(t, err)

		grpcPort, err := freeTCPPort()
		require.NoError(t, err)
		cfgPath := filepath.Join(tmpDir, "xray.json")
		writeChainXrayInitConfig(t, cfgPath, grpcPort)

		execCont, err := xray.NewExecutor(xray.ExecutorConfig{
			BinaryPath:        xrayBin,
			ConfigFilePath:    cfgPath,
			GRPCAPIAddress:    fmt.Sprintf("127.0.0.1:%d", grpcPort),
			PortClaimer:       fm,
			StoreMgr:          sm,
			UserManager:       um,
			ReconcileInterval: 30 * time.Second,
		})
		require.NoError(t, err)
		require.NoError(t, execCont.Start())
		t.Cleanup(func() { _ = execCont.Stop() })
		require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", grpcPort), 10*time.Second))

		require.NoError(t, execCont.AddOutbound(ctx, contracts.OutboundSpec{Tag: "shared-ob", URI: uriA, Remark: "backend-a"}))

		p1, err := freeTCPPort()
		require.NoError(t, err)
		p2, err := freeTCPPort()
		require.NoError(t, err)
		k1 := randBase64Key(32)
		k2 := randBase64Key(32)
		require.NoError(t, execCont.FastAddInbound("shared-in-1", map[string]any{
			"protocol":     "shadowsocks",
			"method":       "2022-blake3-aes-256-gcm",
			"password":     k1,
			"port":         p1,
			"listen":       "127.0.0.1",
			"inbound_type": string(contracts.InboundTypeChain),
			"outbound_tag": "shared-ob",
		}))
		require.NoError(t, execCont.FastAddInbound("shared-in-2", map[string]any{
			"protocol":     "shadowsocks",
			"method":       "2022-blake3-aes-256-gcm",
			"password":     k2,
			"port":         p2,
			"listen":       "127.0.0.1",
			"inbound_type": string(contracts.InboundTypeChain),
			"outbound_tag": "shared-ob",
		}))

		for _, tag := range []string{"shared-in-1", "shared-in-2"} {
			meta, ok := execCont.GetInboundMeta(tag)
			require.True(t, ok)
			require.Equal(t, "shared-ob", meta.OutboundTag)
			require.Equal(t, uriA, meta.ChainOutboundURI)
		}

		var c1Addr, c2Addr string
		if singboxBin != "" {
			c1Port, stopC1 := spawnSingboxClient(t, "xray-shared-1", singboxBin, []map[string]any{{
				"type": "shadowsocks", "tag": "proxy", "server": "127.0.0.1", "server_port": p1,
				"method": "2022-blake3-aes-256-gcm", "password": k1,
			}})
			defer stopC1()
			c2Port, stopC2 := spawnSingboxClient(t, "xray-shared-2", singboxBin, []map[string]any{{
				"type": "shadowsocks", "tag": "proxy", "server": "127.0.0.1", "server_port": p2,
				"method": "2022-blake3-aes-256-gcm", "password": k2,
			}})
			defer stopC2()
			c1Addr = fmt.Sprintf("127.0.0.1:%d", c1Port)
			c2Addr = fmt.Sprintf("127.0.0.1:%d", c2Port)

			dA := backendA.DialCount()
			got, err := sendEchoViaSocks5(c1Addr, "127.0.0.1", echo.Port(), "xray-in1-a")
			require.NoError(t, err)
			require.Equal(t, "xray-in1-a", got)
			got, err = sendEchoViaSocks5(c2Addr, "127.0.0.1", echo.Port(), "xray-in2-a")
			require.NoError(t, err)
			require.Equal(t, "xray-in2-a", got)
			require.GreaterOrEqual(t, backendA.DialCount()-dA, 2)
		}

		// Live UpdateOutbound swaps both shared inbounds to backendB.
		require.NoError(t, execCont.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "shared-ob", URI: uriB, Remark: "backend-b"}))
		for _, tag := range []string{"shared-in-1", "shared-in-2"} {
			meta, ok := execCont.GetInboundMeta(tag)
			require.True(t, ok)
			require.Equal(t, uriB, meta.ChainOutboundURI)
		}

		// Remove 1st inbound: shared outbound AND 2nd inbound remain alive and route to backendB.
		require.NoError(t, execCont.RemoveInboundConfig("shared-in-1"))
		_, ok := execCont.GetOutbound("shared-ob")
		require.True(t, ok, "shared outbound must survive removing 1st inbound")
		meta2, ok := execCont.GetInboundMeta("shared-in-2")
		require.True(t, ok)
		require.Equal(t, "shared-ob", meta2.OutboundTag)
		require.Equal(t, uriB, meta2.ChainOutboundURI)

		if c2Addr != "" {
			dB := backendB.DialCount()
			dA := backendA.DialCount()
			got, err := sendEchoViaSocks5(c2Addr, "127.0.0.1", echo.Port(), "xray-in2-b-after-rm1")
			require.NoError(t, err)
			require.Equal(t, "xray-in2-b-after-rm1", got)
			require.Greater(t, backendB.DialCount(), dB)
			require.Equal(t, dA, backendA.DialCount())
		}

		require.NoError(t, execCont.RemoveInboundConfig("shared-in-2"))
		_, ok = execCont.GetOutbound("shared-ob")
		require.True(t, ok, "container RemoveInboundConfig must preserve shared outbound")
		require.NoError(t, execCont.RemoveOutbound(ctx, "shared-ob"))
		require.Empty(t, execCont.ListOutbounds())
	})

	t.Run("mihomo", func(t *testing.T) {
		mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")
		singboxBin := optionalEnvBin(t, "SINGBOX_BIN")
		tmpDir := t.TempDir()
		ctx := context.Background()

		echo := newChainEchoServer(t)
		backendA := newChainAuthSocks5Server(t, "ua", "pa")
		backendB := newChainAuthSocks5Server(t, "ub", "pb")
		uriA := fmt.Sprintf("socks5://ua:pa@127.0.0.1:%d#BackendA", backendA.Port())
		uriB := fmt.Sprintf("socks5://ub:pb@127.0.0.1:%d#BackendB", backendB.Port())

		fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{MinPort: 32200, MaxPort: 32299, UseRandom: true})
		require.NoError(t, err)
		t.Cleanup(func() { _ = fm.Close() })
		sm, err := store.NewStoreManager(filepath.Join(tmpDir, "mihomo-shared.db"), migrations.All)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sm.Close() })
		um, err := usermanager.NewUserManagerWithStore(fm, sm, "mihomo-shared-ob")
		require.NoError(t, err)

		apiPort, err := freeTCPPort()
		require.NoError(t, err)
		apiAddr := fmt.Sprintf("127.0.0.1:%d", apiPort)
		dataDir := filepath.Join(tmpDir, "mihomo-data")
		require.NoError(t, os.MkdirAll(dataDir, 0o755))
		const secret = "mihomo-shared-secret"
		mc, err := mihomo.NewMihomoContainer(mihomo.MihomoConfig{
			BinaryPath:         mihomoBin,
			ConfigFilePath:     filepath.Join(tmpDir, "mihomo.yaml"),
			DataDir:            dataDir,
			ExternalController: apiAddr,
			Secret:             secret,
			ReleaseTag:         "Prerelease-Alpha",
			AutoDownload:       false,
		}, mihomo.WithStoreMgr(sm), mihomo.WithPortClaimer(fm), mihomo.WithUserManager(um))
		require.NoError(t, err)
		require.NoError(t, mc.Start())
		t.Cleanup(func() {
			_ = mc.Stop()
			mc.Close()
		})
		require.NoError(t, waitPort(apiAddr, 10*time.Second))

		require.NoError(t, mc.AddOutbound(ctx, contracts.OutboundSpec{Tag: "shared-ob", URI: uriA, Remark: "backend-a"}))

		p1, err := freeTCPPort()
		require.NoError(t, err)
		p2, err := freeTCPPort()
		require.NoError(t, err)
		k1 := randBase64Key(32)
		k2 := randBase64Key(32)
		require.NoError(t, mc.FastAddInbound("shared-in-1", map[string]any{
			"protocol":     "shadowsocks",
			"cipher":       "2022-blake3-aes-256-gcm",
			"password":     k1,
			"port":         p1,
			"listen":       "127.0.0.1",
			"inbound_type": string(contracts.InboundTypeChain),
			"outbound_tag": "shared-ob",
		}))
		require.NoError(t, mc.FastAddInbound("shared-in-2", map[string]any{
			"protocol":     "shadowsocks",
			"cipher":       "2022-blake3-aes-256-gcm",
			"password":     k2,
			"port":         p2,
			"listen":       "127.0.0.1",
			"inbound_type": string(contracts.InboundTypeChain),
			"outbound_tag": "shared-ob",
		}))

		proxies := queryMihomoProxiesAPI(t, apiAddr, secret)
		require.Contains(t, proxies, "__out__:shared-ob")
		require.NotContains(t, proxies, "__chain_out__:shared-in-1")
		require.NotContains(t, proxies, "__chain_out__:shared-in-2")

		var c1Addr, c2Addr string
		if singboxBin != "" {
			c1Port, stopC1 := spawnSingboxClient(t, "mihomo-shared-1", singboxBin, []map[string]any{{
				"type": "shadowsocks", "tag": "proxy", "server": "127.0.0.1", "server_port": p1,
				"method": "2022-blake3-aes-256-gcm", "password": k1,
			}})
			defer stopC1()
			c2Port, stopC2 := spawnSingboxClient(t, "mihomo-shared-2", singboxBin, []map[string]any{{
				"type": "shadowsocks", "tag": "proxy", "server": "127.0.0.1", "server_port": p2,
				"method": "2022-blake3-aes-256-gcm", "password": k2,
			}})
			defer stopC2()
			c1Addr = fmt.Sprintf("127.0.0.1:%d", c1Port)
			c2Addr = fmt.Sprintf("127.0.0.1:%d", c2Port)

			dA := backendA.DialCount()
			got, err := sendEchoViaSocks5(c1Addr, "127.0.0.1", echo.Port(), "mihomo-in1-a")
			require.NoError(t, err)
			require.Equal(t, "mihomo-in1-a", got)
			got, err = sendEchoViaSocks5(c2Addr, "127.0.0.1", echo.Port(), "mihomo-in2-a")
			require.NoError(t, err)
			require.Equal(t, "mihomo-in2-a", got)
			require.GreaterOrEqual(t, backendA.DialCount()-dA, 2)
		}

		// Live UpdateOutbound swaps both shared inbounds to backendB.
		require.NoError(t, mc.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "shared-ob", URI: uriB, Remark: "backend-b"}))
		for _, tag := range []string{"shared-in-1", "shared-in-2"} {
			meta, ok := mc.GetInboundMeta(tag)
			require.True(t, ok)
			require.Equal(t, uriB, meta.ChainOutboundURI)
		}

		// Remove 1st inbound: shared outbound AND 2nd inbound remain alive and route to backendB.
		require.NoError(t, mc.RemoveInboundConfig("shared-in-1"))
		proxies = queryMihomoProxiesAPI(t, apiAddr, secret)
		require.Contains(t, proxies, "__out__:shared-ob")
		if c2Addr != "" {
			dB := backendB.DialCount()
			dA := backendA.DialCount()
			got, err := sendEchoViaSocks5(c2Addr, "127.0.0.1", echo.Port(), "mihomo-in2-b-after-rm1")
			require.NoError(t, err)
			require.Equal(t, "mihomo-in2-b-after-rm1", got)
			require.Greater(t, backendB.DialCount(), dB)
			require.Equal(t, dA, backendA.DialCount())
		}

		require.NoError(t, mc.RemoveInboundConfig("shared-in-2"))
		_, ok := mc.GetOutbound("shared-ob")
		require.True(t, ok, "mihomo RemoveInboundConfig must preserve shared outbound")
		require.NoError(t, mc.RemoveOutbound(ctx, "shared-ob"))
		require.Empty(t, mc.ListOutbounds())
	})

	t.Run("singbox", func(t *testing.T) {
		singboxBin := requireSingboxBin(t)
		tmpDir := t.TempDir()
		ctx := context.Background()

		echo := newChainEchoServer(t)
		backendA := newChainAuthSocks5Server(t, "ua", "pa")
		backendB := newChainAuthSocks5Server(t, "ub", "pb")
		uriA := fmt.Sprintf("socks5://ua:pa@127.0.0.1:%d#BackendA", backendA.Port())
		uriB := fmt.Sprintf("socks5://ub:pb@127.0.0.1:%d#BackendB", backendB.Port())

		rig := startSingboxContainer(t, tmpDir, singboxBin, singboxRigOpts{
			FwdMinPort: 32300,
			FwdMaxPort: 32399,
		})

		require.NoError(t, rig.container.AddOutbound(ctx, contracts.OutboundSpec{Tag: "shared-ob", URI: uriA, Remark: "backend-a"}))

		p1, err := freeTCPPort()
		require.NoError(t, err)
		p2, err := freeTCPPort()
		require.NoError(t, err)
		k1 := mustRandomBase64Key(t, 32)
		k2 := mustRandomBase64Key(t, 32)
		require.NoError(t, rig.container.FastAddInbound("shared-in-1", map[string]any{
			protocolparams.KeyProtocol:   "ss",
			protocolparams.KeyPort:       p1,
			protocolparams.KeyListenAddr: "127.0.0.1",
			protocolparams.KeyCipher:     "2022-blake3-aes-256-gcm",
			protocolparams.KeyPassword:   k1,
			"inbound_type":               string(contracts.InboundTypeChain),
			"outbound_tag":               "shared-ob",
		}))
		require.NoError(t, rig.container.FastAddInbound("shared-in-2", map[string]any{
			protocolparams.KeyProtocol:   "ss",
			protocolparams.KeyPort:       p2,
			protocolparams.KeyListenAddr: "127.0.0.1",
			protocolparams.KeyCipher:     "2022-blake3-aes-256-gcm",
			protocolparams.KeyPassword:   k2,
			"inbound_type":               string(contracts.InboundTypeChain),
			"outbound_tag":               "shared-ob",
		}))
		require.True(t, rig.container.IsRunning())

		c1Port, stopC1 := spawnSingboxClient(t, "sb-shared-1", singboxBin, []map[string]any{{
			"type": "shadowsocks", "tag": "proxy", "server": "127.0.0.1", "server_port": p1,
			"method": "2022-blake3-aes-256-gcm", "password": k1,
		}})
		defer stopC1()
		c2Port, stopC2 := spawnSingboxClient(t, "sb-shared-2", singboxBin, []map[string]any{{
			"type": "shadowsocks", "tag": "proxy", "server": "127.0.0.1", "server_port": p2,
			"method": "2022-blake3-aes-256-gcm", "password": k2,
		}})
		defer stopC2()
		c1Addr := fmt.Sprintf("127.0.0.1:%d", c1Port)
		c2Addr := fmt.Sprintf("127.0.0.1:%d", c2Port)

		dA := backendA.DialCount()
		got, err := sendEchoViaSocks5(c1Addr, "127.0.0.1", echo.Port(), "sb-in1-a")
		require.NoError(t, err)
		require.Equal(t, "sb-in1-a", got)
		got, err = sendEchoViaSocks5(c2Addr, "127.0.0.1", echo.Port(), "sb-in2-a")
		require.NoError(t, err)
		require.Equal(t, "sb-in2-a", got)
		require.GreaterOrEqual(t, backendA.DialCount()-dA, 2)

		// Live UpdateOutbound swaps both shared inbounds to backendB.
		require.NoError(t, rig.container.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "shared-ob", URI: uriB, Remark: "backend-b"}))
		require.True(t, rig.container.IsRunning())
		for _, tag := range []string{"shared-in-1", "shared-in-2"} {
			meta, ok := rig.container.GetInboundMeta(tag)
			require.True(t, ok)
			require.Equal(t, uriB, meta.ChainOutboundURI)
		}

		// Remove 1st inbound: shared outbound AND 2nd inbound remain alive and route to backendB.
		require.NoError(t, rig.container.RemoveInboundConfig("shared-in-1"))
		require.True(t, rig.container.IsRunning())
		_, ok := rig.container.GetOutbound("shared-ob")
		require.True(t, ok, "singbox shared outbound must survive removing 1st inbound")

		dB := backendB.DialCount()
		dA = backendA.DialCount()
		got, err = sendEchoViaSocks5(c2Addr, "127.0.0.1", echo.Port(), "sb-in2-b-after-rm1")
		require.NoError(t, err)
		require.Equal(t, "sb-in2-b-after-rm1", got)
		require.Greater(t, backendB.DialCount(), dB)
		require.Equal(t, dA, backendA.DialCount())

		require.NoError(t, rig.container.RemoveInboundConfig("shared-in-2"))
		_, ok = rig.container.GetOutbound("shared-ob")
		require.True(t, ok, "singbox RemoveInboundConfig must preserve shared outbound")
		require.NoError(t, rig.container.RemoveOutbound(ctx, "shared-ob"))
		require.Empty(t, rig.container.ListOutbounds())
	})
}
