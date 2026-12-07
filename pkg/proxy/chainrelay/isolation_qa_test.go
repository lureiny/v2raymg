package chainrelay_test

import (
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/snell"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func startTCPEchoServer(t *testing.T) (uint32, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	port := uint32(lis.Addr().(*net.TCPAddr).Port)
	return port, func() {
		_ = lis.Close()
		<-done
	}
}

func sendAndReadEcho(t *testing.T, port uint32, payload string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))

	_, err = conn.Write([]byte(payload))
	require.NoError(t, err)
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		require.NoError(t, tcpConn.CloseWrite())
	}

	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, payload, string(got))
}

func TestQA_RelayTrafficAndSubscriptionIsolation_RealBytes(t *testing.T) {
	echoPort, stopEcho := startTCPEchoServer(t)
	t.Cleanup(stopEcho)

	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "isolation-qa.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 32100,
		MaxPort: 32160,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	um := usermanager.NewUserManager(fm, "exit-node")
	require.NoError(t, um.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "AliceSecretPassword!",
		Role:     "normal",
	}))
	aliceUser, err := um.GetUser("alice")
	require.NoError(t, err)

	sc, err := snell.NewSnellContainer(snell.SnellConfig{
		Listen:  "127.0.0.1",
		Port:    int(echoPort),
		PSK:     "isolation-snell-psk",
		Version: "v5",
	}, snell.WithUserManager(um))
	require.NoError(t, err)

	cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
	cm.SetForTest(contracts.ContainerSnell, sc)

	crm := chainrelay.NewManager(sm.ChainRelayStore(), fm, cm, fm)
	cm.SetRelayLifecycleHook(crm)

	col := usermanager.NewBandwidthStatsCollector(um)
	subMgr := subscription.NewManager(cm, um)

	// 1. Provision a real ChainRelay whose ForwardRule listens on prov.BindPort -> echoPort.
	prov, err := crm.Provision(chainrelay.ProvisionRequest{
		ContainerType:    string(contracts.ContainerSnell),
		InboundTag:       "snell-default",
		Host:             "203.0.113.77",
		Remark:           "internal-relay-exit",
		SourceNodeID:     "id-a",
		SourceNodeName:   "entry-a",
		SourceInboundTag: "chain-entry-1",
	})
	require.NoError(t, err)
	relayUser := chainrelay.RelayUsername(prov.RelayID)

	// 2. Push real TCP bytes strictly through the relay ForwardRule FIRST.
	const relayPayload = "chain-relay-real-tcp-bytes-isolation-check"
	sendAndReadEcho(t, prov.BindPort, relayPayload)

	var relayRec *forward.ForwardTrafficRecord
	require.Eventually(t, func() bool {
		for _, rec := range fm.GetAllTrafficRecords(false) {
			if rec.Username == relayUser {
				r := rec
				relayRec = &r
				return r.UplinkBytes >= int64(len(relayPayload)) && r.DownlinkBytes >= int64(len(relayPayload))
			}
		}
		return false
	}, 2*time.Second, 20*time.Millisecond, "ForwardManager must count real relay traffic bytes")
	require.NotNil(t, relayRec)

	// 3. Collect stats in UserManager: run StartTrafficStats/ForceTrafficStatsCollection
	// and verify ByUser and all totals stay empty while only relay traffic flowed.
	um.ForceTrafficStatsCollection()
	time.Sleep(50 * time.Millisecond)

	aggOnlyRelay := um.GetTrafficStats()
	assert.Empty(t, aggOnlyRelay.ByUser, "ByUser must remain empty when only relay traffic flowed")
	assert.Empty(t, aggOnlyRelay.ByInbound, "ByInbound must not include relay-only snell-default traffic")
	assert.Empty(t, aggOnlyRelay.ByContainer, "ByContainer must not include relay-only traffic")
	assert.Zero(t, aggOnlyRelay.Global.Total.TotalUplink)
	assert.Zero(t, aggOnlyRelay.Global.Total.TotalDownlink)
	assert.Empty(t, um.GetAllDeltaTraffic(false), "GetAllDeltaTraffic must never include __relay: users")

	drainedOnlyRelay := col.DrainStats()
	for _, st := range drainedOnlyRelay {
		assert.False(t, strings.HasPrefix(st.GetName(), "__relay:"), "DrainStats leaked relay user %+v", st)
		assert.Zero(t, st.GetUplink())
		assert.Zero(t, st.GetDownlink())
	}

	// 4. Add human user's ForwardRule on xray inbound and push real bytes alongside relay traffic.
	aliceRule, err := fm.AddRule(forward.ForwardRule{
		Username:      "alice",
		ContainerType: contracts.ContainerXray,
		InboundTag:    "vless-direct",
		Protocol:      contracts.ProtocolVLess,
		Network:       "tcp",
		TargetAddr:    fmt.Sprintf("127.0.0.1:%d", echoPort),
	})
	require.NoError(t, err)

	const alicePayload = "alice-direct-bytes-123"
	sendAndReadEcho(t, aliceRule.ListenPort, alicePayload)
	// Push another relay chunk concurrently with human user present.
	sendAndReadEcho(t, prov.BindPort, relayPayload)

	require.Eventually(t, func() bool {
		for _, rec := range fm.GetAllTrafficRecords(false) {
			if rec.Username == "alice" && rec.UplinkBytes >= int64(len(alicePayload)) && rec.DownlinkBytes >= int64(len(alicePayload)) {
				return true
			}
		}
		return false
	}, 2*time.Second, 20*time.Millisecond)

	// Trigger collection and wait until alice's record is guaranteed processed alongside the relay record.
	var aggWithUser usermanager.AggregatedStats
	require.Eventually(t, func() bool {
		um.ForceTrafficStatsCollection()
		aggWithUser = um.GetTrafficStats()
		st, ok := aggWithUser.ByUser["xray:vless-direct:alice"]
		return ok && st.TotalUplink == int64(len(alicePayload)) && st.TotalDownlink == int64(len(alicePayload))
	}, 2*time.Second, 20*time.Millisecond, "UserManager stats collector must collect alice's real bytes")

	for key, val := range aggWithUser.ByUser {
		assert.False(t, strings.Contains(key, "__relay:"), "ByUser key leaked relay: %s", key)
		assert.False(t, strings.HasPrefix(val.Username, "__relay:"), "ByUser entry leaked relay: %+v", val)
	}
	require.Contains(t, aggWithUser.ByUser, "xray:vless-direct:alice")
	aliceStats := aggWithUser.ByUser["xray:vless-direct:alice"]
	assert.Equal(t, int64(len(alicePayload)), aliceStats.TotalUplink)
	assert.Equal(t, int64(len(alicePayload)), aliceStats.TotalDownlink)

	// Global / container / inbound stats reflect ONLY human traffic, never doubled by relay traffic!
	assert.Equal(t, int64(len(alicePayload)), aggWithUser.Global.Total.TotalUplink)
	assert.Equal(t, int64(len(alicePayload)), aggWithUser.Global.Total.TotalDownlink)

	// Verify GetAllDeltaTraffic(false) + BandwidthStatsCollector.DrainStats only report alice, never __relay:.
	deltas := um.GetAllDeltaTraffic(false)
	require.Len(t, deltas, 1)
	assert.Equal(t, "alice", deltas[0].Username)
	for _, d := range deltas {
		assert.False(t, strings.HasPrefix(d.Username, "__relay:"))
	}

	drained := col.DrainStats()
	require.Len(t, drained, 1)
	assert.Equal(t, "alice", drained[0].GetName())
	assert.Equal(t, int64(len(alicePayload)), drained[0].GetUplink())
	assert.Equal(t, int64(len(alicePayload)), drained[0].GetDownlink())
	for _, st := range drained {
		assert.False(t, strings.HasPrefix(st.GetName(), "__relay:"))
	}

	// 5. Verify ListUsers / ListUsersWithPasswd never expose __relay:.
	for _, u := range um.ListUsers() {
		assert.False(t, strings.HasPrefix(u.Username, "__relay:"), "ListUsers exposed %s", u.Username)
	}
	for name := range um.ListUsersWithPasswd() {
		assert.False(t, strings.HasPrefix(name, "__relay:"), "ListUsersWithPasswd exposed %s", name)
	}

	// 6. Verify subscription output for alice never leaks relay ID, __relay:, or BindPort.
	specs, err := subMgr.GetSubscription(contracts.SubscriptionRequest{
		User: contracts.UserSpec{
			Username:  aliceUser.Username,
			AuthToken: aliceUser.AuthToken,
		},
		Host:     "edge.example.com",
		NodeName: "exit-node",
	})
	require.NoError(t, err)
	for _, sp := range specs {
		assert.NotContains(t, sp.URI, "__relay:")
		assert.NotContains(t, sp.URI, prov.RelayID)
		assert.NotContains(t, sp.URI, fmt.Sprintf(":%d", prov.BindPort))
		assert.NotEqual(t, prov.BindPort, sp.Port)
	}
}
