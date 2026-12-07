package snell_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/snell"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQA_SnellModeA_ProvisionRoundTripSuspendRestoreAndRevoke(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cfgVersion  string
		wantVersion int
		minPort     uint32
		maxPort     uint32
	}{
		{name: "v5", cfgVersion: "v5.0.1", wantVersion: 5, minPort: 32000, maxPort: 32020},
		{name: "v4", cfgVersion: "v4", wantVersion: 4, minPort: 32030, maxPort: 32050},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "snell-qa.db"), migrations.All)
			require.NoError(t, err)
			t.Cleanup(func() { _ = sm.Close() })

			fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
				MinPort: tc.minPort,
				MaxPort: tc.maxPort,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = fm.Close() })

			const psk = "snell-qa-secret-psk-99"
			sc, err := snell.NewSnellContainer(snell.SnellConfig{
				Listen:  "127.0.0.1",
				Port:    32990,
				PSK:     psk,
				Version: tc.cfgVersion,
			})
			require.NoError(t, err)

			cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
			cm.SetForTest(contracts.ContainerSnell, sc)

			crm := chainrelay.NewManager(sm.ChainRelayStore(), fm, cm, fm)
			cm.SetRelayLifecycleHook(crm)

			// 1. Provision Snell Mode A relay.
			prov, err := crm.Provision(chainrelay.ProvisionRequest{
				ContainerType:    string(contracts.ContainerSnell),
				InboundTag:       "snell-default",
				Host:             "203.0.113.55",
				Remark:           fmt.Sprintf("snell-%s-exit", tc.name),
				SourceNodeID:     "id-a",
				SourceNodeName:   "entry-a",
				SourceInboundTag: "chain-snell-1",
			})
			require.NoError(t, err)
			assert.Equal(t, contracts.ProtocolSnell, prov.Protocol)
			assert.Equal(t, "tcp", prov.Network)
			require.NotNil(t, prov.Record)
			assert.Empty(t, prov.Record.AuthToken, "snell uses static PSK, not per-relay auth token")
			assert.True(t, strings.HasPrefix(prov.OutboundURI, "snell://"))

			// 2. Round-trip chain.ParseURI -> RenderMihomoProxy + RenderXrayOutbound rejection.
			spec, err := chain.ParseURI(prov.OutboundURI)
			require.NoError(t, err)
			assert.Equal(t, contracts.ProtocolSnell, spec.Protocol)
			assert.Equal(t, "203.0.113.55", spec.Host)
			assert.Equal(t, prov.BindPort, spec.Port)
			assert.Equal(t, psk, spec.Password)
			assert.Equal(t, tc.wantVersion, spec.SnellVersion)

			mihomoProxy, err := chain.RenderMihomoProxy("qa-snell-relay", spec)
			require.NoError(t, err)
			assert.Equal(t, "snell", mihomoProxy["type"])
			assert.Equal(t, "203.0.113.55", mihomoProxy["server"])
			assert.Equal(t, int(prov.BindPort), mihomoProxy["port"])
			assert.Equal(t, psk, mihomoProxy["psk"])
			assert.Equal(t, tc.wantVersion, mihomoProxy["version"])

			_, xrayErr := chain.RenderXrayOutbound("qa-snell-relay", spec)
			require.Error(t, xrayErr)
			assert.Contains(t, strings.ToLower(xrayErr.Error()), "mihomo")

			// Verify Snell rule targets configured TargetPort.
			rules := fm.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID))
			require.Len(t, rules, 1)
			assert.Equal(t, prov.BindPort, rules[0].ListenPort)
			assert.Equal(t, "127.0.0.1:32990", rules[0].TargetAddr)

			// 3. SuspendContainerRelays removes ForwardRule while preserving pre-claimed BindPort.
			require.NoError(t, crm.SuspendContainerRelays(contracts.ContainerSnell))
			assert.Empty(t, fm.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID)))

			// Allocate another specific port on the claimed port must fail while suspended.
			assert.Error(t, fm.AllocateSpecificPort(prov.BindPort))

			// 4. RestoreContainerRelays brings back the rule on the exact original BindPort.
			require.NoError(t, crm.RestoreContainerRelays(contracts.ContainerSnell))
			restoredRules := fm.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID))
			require.Len(t, restoredRules, 1)
			assert.Equal(t, prov.BindPort, restoredRules[0].ListenPort)
			assert.Equal(t, "127.0.0.1:32990", restoredRules[0].TargetAddr)

			// 5. Revoke tears down rule, deletes DB row, and releases BindPort back.
			require.NoError(t, crm.Revoke(prov.RelayID))
			assert.Empty(t, fm.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID)))
			rec, err := sm.ChainRelayStore().Get(prov.RelayID)
			require.NoError(t, err)
			assert.Nil(t, rec)
			require.NoError(t, fm.AllocateSpecificPort(prov.BindPort))
			fm.ReleasePort(prov.BindPort)
		})
	}
}
