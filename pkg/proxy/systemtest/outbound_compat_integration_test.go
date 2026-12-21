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
	require.Len(t, obs, 1)
	require.Equal(t, "shared-tag", obs[0].Tag)
	require.Equal(t, "v2", obs[0].Remark)
	_, err = execCont.GetInboundConfig("shared-tag")
	require.NoError(t, err, "coexisting chain inbound must survive restart")

	// 5. Real xray api rmo removes standalone outbound without disturbing chain inbound.
	require.NoError(t, execCont.RemoveOutbound(ctx, "shared-tag"))
	require.Empty(t, execCont.ListOutbounds())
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
	require.Contains(t, proxies, "__chain_out__:shared-tag")
	require.Equal(t, "Socks5", proxies[chain.OutboundKernelTag("shared-tag")].Type)

	// 2. Update standalone outbound to snell v4 and verify live proxy type change.
	require.NoError(t, mc.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "shared-tag",
		URI:    "snell://snellsecret@203.0.113.12:443?version=4#snell-v4",
		Remark: "v2",
	}))
	proxies = queryMihomoProxiesAPI(t, apiAddr, secret)
	require.Equal(t, "Snell", proxies[chain.OutboundKernelTag("shared-tag")].Type)
	require.Contains(t, proxies, "__chain_out__:shared-tag")

	// 3. Cold Stop/Start recovery from SQLite outbounds table.
	require.NoError(t, mc.Stop())
	stopped = true
	require.NoError(t, mc.Start())
	stopped = false
	require.NoError(t, waitPort(apiAddr, 10*time.Second))

	proxies = queryMihomoProxiesAPI(t, apiAddr, secret)
	require.Equal(t, "Snell", proxies[chain.OutboundKernelTag("shared-tag")].Type)
	require.Contains(t, proxies, "__chain_out__:shared-tag")

	// 4. Remove standalone outbound; chain inbound remains live.
	require.NoError(t, mc.RemoveOutbound(ctx, "shared-tag"))
	proxies = queryMihomoProxiesAPI(t, apiAddr, secret)
	require.NotContains(t, proxies, chain.OutboundKernelTag("shared-tag"))
	require.Contains(t, proxies, "__chain_out__:shared-tag")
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
	require.Len(t, obs, 3)
	require.Equal(t, "ob-snell", obs[0].Tag)
	require.Equal(t, "ob-stls", obs[1].Tag)
	require.Equal(t, "shared-tag", obs[2].Tag)
	require.Equal(t, "v2", obs[2].Remark)

	// Verify generated sing-box JSON on disk contains all standalone outbounds and chain outbound.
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
		"__chain_out__:shared-tag",
		"__out__:shared-tag",
		"__out__:ob-stls",
		"__out__:ob-stls:shadowtls",
		"__out__:ob-snell",
	} {
		require.True(t, tags[want], "sing-box config missing outbound tag %q (got %v)", want, tags)
	}

	// 5. Remove standalone outbounds; coexisting chain inbound remains intact.
	require.NoError(t, rig.container.RemoveOutbound(ctx, "shared-tag"))
	require.NoError(t, rig.container.RemoveOutbound(ctx, "ob-stls"))
	require.NoError(t, rig.container.RemoveOutbound(ctx, "ob-snell"))
	require.True(t, rig.container.IsRunning())
	require.Empty(t, rig.container.ListOutbounds())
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
