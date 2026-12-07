package chainrelay_test

import (
	"bytes"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

type qaInterceptStore struct {
	store.ChainRelayStore
	onListByContainer func(ct string)
	onDelete          func(relayID string)
}

func (s *qaInterceptStore) ListByContainer(ct string) ([]*store.ChainRelayRecord, error) {
	recs, err := s.ChainRelayStore.ListByContainer(ct)
	if s.onListByContainer != nil {
		s.onListByContainer(ct)
	}
	return recs, err
}

func (s *qaInterceptStore) Delete(relayID string) error {
	if s.onDelete != nil {
		s.onDelete(relayID)
	}
	return s.ChainRelayStore.Delete(relayID)
}

// TestQA_RestoreAll_ExternalSocketPortConflictContinuesAndKeepsDBIntact verifies
// that when one persisted relay's bind_port is occupied externally on the OS at
// RestoreAll() time (after PreClaimPersistedPorts), RestoreAll() logs a warning,
// continues restoring healthy relays across containers, preserves the failed relay's
// DB record, and keeps its port protected.
func TestQA_RestoreAll_ExternalSocketPortConflictContinuesAndKeepsDBIntact(t *testing.T) {
	const ctA contracts.ContainerType = "qa-restore-a"
	const ctB contracts.ContainerType = "qa-restore-b"

	sm, fm, cm, mgr := newTestEnv(t, 28500, 28520)

	// Pick two free ports inside [28500, 28520].
	ln1, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("probe free port: %v", err)
	}
	_ = ln1.Close()

	// Use deterministic ports inside range.
	conflictPort := uint32(28505)
	okPort := uint32(28506)

	if err := sm.ChainRelayStore().Create(&store.ChainRelayRecord{
		RelayID:       "relay-ext-conflict",
		ContainerType: string(ctA),
		InboundTag:    "in-a",
		BindPort:      conflictPort,
		Network:       "tcp",
	}); err != nil {
		t.Fatalf("Create conflict relay: %v", err)
	}
	if err := sm.ChainRelayStore().Create(&store.ChainRelayRecord{
		RelayID:       "relay-healthy-b",
		ContainerType: string(ctB),
		InboundTag:    "in-b",
		BindPort:      okPort,
		Network:       "tcp",
		AuthToken:     "tok-healthy-b",
	}); err != nil {
		t.Fatalf("Create healthy relay: %v", err)
	}

	// PreClaimPersistedPorts claims both ports logically in PortAllocator.
	if err := mgr.PreClaimPersistedPorts(); err != nil {
		t.Fatalf("PreClaimPersistedPorts: %v", err)
	}

	// Simulate an external process grabbing conflictPort on the OS (both v4 and v6
	// so dual-stack AddRule fails EADDRINUSE on both halves!).
	extV4, err4 := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", conflictPort))
	if err4 != nil {
		t.Fatalf("occupy tcp4 conflictPort %d: %v", conflictPort, err4)
	}
	defer extV4.Close()
	if extV6, err6 := net.Listen("tcp6", fmt.Sprintf("[::]:%d", conflictPort)); err6 == nil {
		defer extV6.Close()
	}

	rcA := newRelayTestContainer(ctA)
	rcA.targets["in-a"] = &container.RelayTargetSpec{
		ContainerType: ctA,
		InboundTag:    "in-a",
		Protocol:      contracts.ProtocolVLess,
		TargetPort:    29811,
		Network:       "tcp",
	}
	rcB := newRelayTestContainer(ctB)
	rcB.targets["in-b"] = &container.RelayTargetSpec{
		ContainerType:  ctB,
		InboundTag:     "in-b",
		Protocol:       contracts.ProtocolHysteria2,
		TargetPort:     29812,
		Network:        "tcp",
		NeedsAuthToken: true,
	}
	cm.SetForTest(ctA, rcA)
	cm.SetForTest(ctB, rcB)

	// RestoreAll must NOT panic or return fatal error; it logs a warning and restores relay-healthy-b!
	var logBuf bytes.Buffer
	origLogger := log.Default()
	log.SetDefault(log.New(log.WithOutput(&logBuf)))
	defer log.SetDefault(origLogger)

	if err := mgr.RestoreAll(); err != nil {
		t.Fatalf("RestoreAll should warn and continue on per-relay conflict, got: %v", err)
	}
	if !strings.Contains(logBuf.String(), "restore chain relay AddRule failed") {
		t.Fatalf("expected RestoreAll to log conflict warning, got logs: %s", logBuf.String())
	}

	if rules := fm.GetRulesByUser(chainrelay.RelayUsername("relay-ext-conflict")); len(rules) != 0 {
		t.Fatalf("expected 0 active rules for conflict relay, got %+v", rules)
	}
	if rules := fm.GetRulesByUser(chainrelay.RelayUsername("relay-healthy-b")); len(rules) != 1 || rules[0].ListenPort != okPort {
		t.Fatalf("expected healthy relay restored on exact port %d, got %+v", okPort, rules)
	}
	// Failed relay's DB record MUST remain intact!
	if rec, err := sm.ChainRelayStore().Get("relay-ext-conflict"); err != nil || rec == nil || rec.BindPort != conflictPort {
		t.Fatalf("failed relay DB record was lost/altered: (%+v, %v)", rec, err)
	}
	// Failed relay's BindPort MUST stay re-claimed in portClaimer so other allocations cannot steal it!
	if err := fm.AllocateSpecificPort(conflictPort); err == nil {
		t.Fatalf("expected failed relay port %d to remain pre-claimed after conflict", conflictPort)
	}
}

// TestQA_RevokeVsRestoreAndValidateAuthToken_TOCTOU reproduces the TOCTOU races in
// pkg/proxy/chainrelay/manager.go where:
//  1. RestoreContainerRelays loads records before m.mu and can resurrect a concurrently
//     revoked relay (re-adding its ForwardRule and authToken after Revoke returned nil).
//  2. Revoke unlocks m.mu before m.store.Delete(relayID), allowing ValidateAuthToken's
//     lazy store sync to reload and cache an already-revoked token.
func TestQA_RevokeVsRestoreAndValidateAuthToken_TOCTOU(t *testing.T) {
	t.Run("Revoke concurrent with RestoreContainerRelays never resurrects revoked relay", func(t *testing.T) {
		const ct contracts.ContainerType = "qa-revoke-restore"
		sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "rr.db"), migrations.All)
		if err != nil {
			t.Fatalf("NewStoreManager: %v", err)
		}
		t.Cleanup(func() { _ = sm.Close() })

		fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{MinPort: 28530, MaxPort: 28540})
		if err != nil {
			t.Fatalf("fm: %v", err)
		}
		t.Cleanup(func() { _ = fm.Close() })

		cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
		rc := newRelayTestContainer(ct)
		rc.targets["in-1"] = &container.RelayTargetSpec{
			ContainerType:  ct,
			InboundTag:     "in-1",
			Protocol:       contracts.ProtocolHysteria2,
			TargetPort:     29821,
			Network:        "udp",
			NeedsAuthToken: true,
		}
		cm.SetForTest(ct, rc)

		var mgr *chainrelay.Manager
		var targetRelayID string
		var once sync.Once
		revokeDone := make(chan error, 1)

		istore := &qaInterceptStore{
			ChainRelayStore: sm.ChainRelayStore(),
			onListByContainer: func(gotCT string) {
				if targetRelayID == "" {
					return
				}
				once.Do(func() {
					go func() {
						revokeDone <- mgr.Revoke(targetRelayID)
					}()
					// Wait briefly so if ListByContainer ran unlocked, Revoke deletes
					// the relay before RestoreContainerRelays re-adds the ForwardRule.
					select {
					case err := <-revokeDone:
						revokeDone <- err
					case <-time.After(40 * time.Millisecond):
					}
				})
			},
		}
		mgr = chainrelay.NewManager(istore, fm, cm, fm)

		prov, err := mgr.Provision(chainrelay.ProvisionRequest{
			ContainerType: string(ct),
			InboundTag:    "in-1",
			Host:          "203.0.113.10",
		})
		if err != nil {
			t.Fatalf("Provision: %v", err)
		}
		// Simulate suspended state (rule removed, DB record intact) before RestoreContainerRelays.
		if err := mgr.SuspendContainerRelays(ct); err != nil {
			t.Fatalf("Suspend: %v", err)
		}
		targetRelayID = prov.RelayID

		if err := mgr.RestoreContainerRelays(ct); err != nil {
			t.Fatalf("RestoreContainerRelays: %v", err)
		}
		if err := <-revokeDone; err != nil {
			t.Fatalf("Revoke: %v", err)
		}

		if rules := fm.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID)); len(rules) != 0 {
			t.Fatalf("TOCTOU RESURRECTION: revoked relay %s has %d live ForwardRule(s) after Revoke", prov.RelayID, len(rules))
		}
		if _, ok := mgr.ValidateAuthToken(ct, "in-1", prov.Record.AuthToken); ok {
			t.Fatalf("TOCTOU RESURRECTION: revoked relay %s authToken still validates true", prov.RelayID)
		}
	})

	t.Run("Revoke concurrent with ValidateAuthToken lazy sync never caches revoked token", func(t *testing.T) {
		const ct contracts.ContainerType = "qa-revoke-auth"
		sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "ra.db"), migrations.All)
		if err != nil {
			t.Fatalf("NewStoreManager: %v", err)
		}
		t.Cleanup(func() { _ = sm.Close() })

		fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{MinPort: 28550, MaxPort: 28560})
		if err != nil {
			t.Fatalf("fm: %v", err)
		}
		t.Cleanup(func() { _ = fm.Close() })

		if err := sm.ChainRelayStore().Create(&store.ChainRelayRecord{
			RelayID:       "relay-auth-race",
			ContainerType: string(ct),
			InboundTag:    "hysteria-default",
			BindPort:      28551,
			Network:       "udp",
			AuthToken:     "tok-auth-race",
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}

		cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
		var mgr *chainrelay.Manager
		authSeenInWindow := make(chan bool, 1)

		istore := &qaInterceptStore{
			ChainRelayStore: sm.ChainRelayStore(),
			onDelete: func(relayID string) {
				// Before store.Delete completes, call ValidateAuthToken concurrently.
				// If Revoke already released m.mu before calling store.Delete,
				// ValidateAuthToken runs lazy sync from store (which still contains relayID!)
				// and caches the revoked token in m.authTokens.
				go func() {
					_, ok := mgr.ValidateAuthToken(ct, "hysteria-default", "tok-auth-race")
					authSeenInWindow <- ok
				}()
				select {
				case ok := <-authSeenInWindow:
					authSeenInWindow <- ok
				case <-time.After(40 * time.Millisecond):
				}
			},
		}
		// Fresh manager with syncedFromStore=false (like before PreClaimPersistedPorts or unit usage).
		mgr = chainrelay.NewManager(istore, fm, cm, fm)

		if err := mgr.Revoke("relay-auth-race"); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		_ = <-authSeenInWindow

		if _, ok := mgr.ValidateAuthToken(ct, "hysteria-default", "tok-auth-race"); ok {
			t.Fatal("TOCTOU: ValidateAuthToken returned true for revoked token after Revoke completed")
		}
	})
}

// TestQA_Manager_ConcurrencyStress exercises Provision, Revoke, ListByInbound,
// SuspendContainerRelays, RestoreContainerRelays, and ValidateAuthToken concurrently.
func TestQA_Manager_ConcurrencyStress(t *testing.T) {
	const ct contracts.ContainerType = "qa-stress"
	_, _, cm, mgr := newTestEnv(t, 28600, 28799)

	rc := newRelayTestContainer(ct)
	rc.targets["hy-in"] = &container.RelayTargetSpec{
		ContainerType:  ct,
		InboundTag:     "hy-in",
		Protocol:       contracts.ProtocolHysteria2,
		TargetPort:     29830,
		Network:        "udp",
		NeedsAuthToken: true,
	}
	cm.SetForTest(ct, rc)

	var tokensMu sync.Mutex
	var tokens []string

	const goroutines = 8
	const ops = 25
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		g := g
		go func() {
			defer wg.Done()
			for i := 0; i < ops; i++ {
				switch (g + i) % 5 {
				case 0:
					res, err := mgr.Provision(chainrelay.ProvisionRequest{
						ContainerType: string(ct),
						InboundTag:    "hy-in",
						Host:          "203.0.113.10",
					})
					if err == nil {
						tokensMu.Lock()
						tokens = append(tokens, res.Record.AuthToken)
						tokensMu.Unlock()
						_ = mgr.Revoke(res.RelayID)
					}
				case 1:
					_, _ = mgr.ListByInbound(ct, "hy-in")
				case 2:
					_ = mgr.SuspendContainerRelays(ct)
				case 3:
					_ = mgr.RestoreContainerRelays(ct)
				case 4:
					tokensMu.Lock()
					tok := "non-existent"
					if len(tokens) > 0 {
						tok = tokens[len(tokens)-1]
					}
					tokensMu.Unlock()
					_, _ = mgr.ValidateAuthToken(ct, "hy-in", tok)
				}
			}
		}()
	}
	wg.Wait()
}
