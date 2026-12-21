package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/app/proxyman"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFastAddInbound_PathA_OutboundTagValidationAndBinding(t *testing.T) {
	ctx := context.Background()

	t.Run("validation rejects invalid combinations without side effects", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
			Tag:    "shared-exit",
			URI:    testOutboundVLESSURI1,
			Remark: "SharedExit",
		}))
		h.clearEvents()

		// Mutual exclusion: chain_uri + outbound_tag.
		err := exec.FastAddInbound("bad-both", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"chain_uri":    testChainVLESSURI,
			"outbound_tag": "shared-exit",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mutually exclusive")

		// direct + outbound_tag rejected.
		err = exec.FastAddInbound("bad-direct", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"inbound_type": "direct",
			"outbound_tag": "shared-exit",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "direct")

		// chain + neither chain_uri nor outbound_tag rejected.
		err = exec.FastAddInbound("bad-empty", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"inbound_type": "chain",
		})
		require.Error(t, err)

		// Invalid outbound_tag format rejected.
		err = exec.FastAddInbound("bad-tag", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"outbound_tag": "__bad",
		})
		require.Error(t, err)

		// Missing outbound_tag wraps ErrOutboundNotFound.
		err = exec.FastAddInbound("missing-ob", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"outbound_tag": "nonexistent",
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, contracts.ErrOutboundNotFound)

		// Loopback enforcement for Path A (listen and listen_addr).
		err = exec.FastAddInbound("bad-listen", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"outbound_tag": "shared-exit",
			"listen":       "0.0.0.0",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "127.0.0.1")

		err = exec.FastAddInbound("bad-listen-addr", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"outbound_tag": "shared-exit",
			"listen_addr":  "0.0.0.0",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "127.0.0.1")

		assert.Empty(t, h.snapshotEvents())
	})

	t.Run("empty inbound_type with outbound_tag infers chain, sets metadata and sniffing routeOnly", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		ref := &contracts.ChainRef{ExitNodeID: "exit-1", ExitInboundTag: "ex-in"}
		require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
			Tag:      "exit-a",
			URI:      testOutboundVLESSURI1,
			Remark:   "ExitA",
			ChainRef: ref,
		}))
		h.clearEvents()

		require.NoError(t, exec.FastAddInbound("ch-a", map[string]any{
			"protocol":         "vmess",
			"security":         "none",
			"port":             36701,
			"outbound_tag":     "exit-a",
			"sniffing_enabled": true,
		}))

		// Path A must NOT call ado/rmo on the existing outbound.
		assert.Equal(t, []string{
			"cli:rmrules:__chain_rule__:ch-a",
			"cli:adrules:__chain_rule__:ch-a:ch-a->__out__:exit-a",
			"grpc:AddInbound:ch-a",
		}, h.snapshotEvents())

		xi := mustXrayInbound(t, exec, "ch-a")
		assert.Equal(t, contracts.InboundTypeChain, xi.GetInboundType())
		assert.Equal(t, "exit-a", xi.GetOutboundTag())
		assert.Equal(t, "ExitA", xi.GetRemark())
		assert.Equal(t, "127.0.0.1", xi.ListenAddr())
		assert.Equal(t, "exit-a", xi.Extra()["outbound_tag"])

		var native map[string]any
		require.NoError(t, json.Unmarshal(xi.nativeJSON, &native))
		sniffing, ok := native["sniffing"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, true, sniffing["enabled"])
		assert.Equal(t, true, sniffing["routeOnly"])

		// Persisted inbound record stores outbound_tag and clears chain_outbound_uri/chain_ref_json.
		rec, err := h.storeMgr.InboundStore().Get("ch-a")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "chain", rec.InboundType)
		assert.Equal(t, "exit-a", rec.OutboundTag)
		assert.Empty(t, rec.ChainOutboundURI)
		assert.Empty(t, rec.ChainRefJSON)

		// Dynamic GetInboundMeta enriches URI and ChainRef from live outbound store.
		meta, ok := exec.GetInboundMeta("ch-a")
		require.True(t, ok)
		assert.Equal(t, "exit-a", meta.OutboundTag)
		assert.Equal(t, testOutboundVLESSURI1, meta.ChainOutboundURI)
		require.NotNil(t, meta.ChainRef)
		assert.Equal(t, "exit-1", meta.ChainRef.ExitNodeID)

		// SetMeta/GetMeta round-trip preserves OutboundTag.
		xi.SetMeta(contracts.InboundMeta{
			InboundType: contracts.InboundTypeChain,
			OutboundTag: "  exit-a  ",
			Remark:      "Renamed",
			Groups:      []string{"vip"},
		})
		assert.Equal(t, "exit-a", xi.GetOutboundTag())
		assert.Equal(t, "Renamed", xi.GetRemark())
		assert.Equal(t, []string{"vip"}, xi.GetGroups())
		assert.Equal(t, "exit-a", xi.GetMeta().OutboundTag)
	})
}

func TestChainUnification_SharedOutboundUpdateAndSubscriptions(t *testing.T) {
	ctx := context.Background()
	h := newChainTestHarness(t, true)
	exec := newRunningTestExecutor(t, h)

	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pass123",
		Role:     "user",
		Group:    "vip",
	}))

	// Start with empty remark and URI fragment so both inbounds keep Remark == "".
	baseURI := "vless://11111111-1111-4111-8111-111111111111@out1.example.com:443?security=tls&type=tcp"
	hotURI := "vless://22222222-2222-4222-8222-222222222222@out2.example.com:8443?security=tls&type=tcp#HotExit"
	hotURI2 := "vless://33333333-3333-4333-8333-333333333333@out3.example.com:8443?security=tls&type=tcp#SecondExit"

	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:      "shared-exit",
		URI:      baseURI,
		ChainRef: &contracts.ChainRef{ExitNodeID: "node-1", ExitInboundTag: "ex-1"},
	}))

	require.NoError(t, exec.FastAddInbound("ch-share-1", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36711,
		"outbound_tag": "shared-exit",
		"groups":       []string{"vip"},
	}))
	require.NoError(t, exec.FastAddInbound("ch-share-2", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36712,
		"outbound_tag": "shared-exit",
		"groups":       []string{"vip"},
	}))
	exec.reconcileUsers()

	// Initial subscription falls back to inbound tag because outbound remark and URI fragment are empty.
	subs, err := exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "alice"},
		Host:     "edge.example.com",
		NodeName: "edge-node",
	})
	require.NoError(t, err)
	require.Len(t, subs, 2)
	assert.Equal(t, "ch-share-1", subs[0].NodeName)
	assert.Equal(t, "ch-share-2", subs[1].NodeName)

	// Hot-swap the shared outbound: GetInboundMeta and subscription node names update dynamically.
	h.clearEvents()
	require.NoError(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:      "shared-exit",
		URI:      hotURI,
		ChainRef: &contracts.ChainRef{ExitNodeID: "node-2", ExitInboundTag: "ex-2"},
	}))
	assert.Equal(t, []string{
		"cli:rmo:__out__:shared-exit",
		"cli:ado:__out__:shared-exit",
	}, h.snapshotEvents())

	for _, tag := range []string{"ch-share-1", "ch-share-2"} {
		meta, ok := exec.GetInboundMeta(tag)
		require.True(t, ok)
		assert.Equal(t, hotURI, meta.ChainOutboundURI)
		require.NotNil(t, meta.ChainRef)
		assert.Equal(t, "node-2", meta.ChainRef.ExitNodeID)
	}

	subs, err = exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "alice"},
		Host:     "edge.example.com",
		NodeName: "edge-node",
	})
	require.NoError(t, err)
	require.Len(t, subs, 2)
	assert.Equal(t, "HotExit", subs[0].NodeName)
	assert.Equal(t, "HotExit", subs[1].NodeName)

	// A second UpdateOutbound switches subscription node name again (also verifies generateSubscriptionSpec).
	require.NoError(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag: "shared-exit",
		URI: hotURI2,
	}))
	spec1, err := generateSubscriptionSpec(mustXrayInbound(t, exec, "ch-share-1"), contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "alice"},
		Host:     "edge.example.com",
		NodeName: "edge-node",
	}, h.userMgr, 0, []uint32{40001})
	require.NoError(t, err)
	assert.Equal(t, "SecondExit", spec1.NodeName)

	// Removing the 1st chain inbound keeps the shared outbound and 2nd chain inbound intact.
	h.clearEvents()
	require.NoError(t, exec.RemoveInboundConfig("ch-share-1"))
	assert.Equal(t, []string{
		"grpc:RemoveInbound:ch-share-1",
		"cli:rmrules:__chain_rule__:ch-share-1",
	}, h.snapshotEvents())

	_, ok := exec.GetOutbound("shared-exit")
	assert.True(t, ok)
	_, err = exec.GetInboundConfig("ch-share-2")
	require.NoError(t, err)
	h.mu.Lock()
	_, hasOut := h.cliOutbounds["__out__:shared-exit"]
	ruleTarget, hasRule := h.cliRules["__chain_rule__:ch-share-2"]
	h.mu.Unlock()
	assert.True(t, hasOut)
	assert.True(t, hasRule)
	assert.Equal(t, "__out__:shared-exit", ruleTarget)

	// Fresh Restore with shared outbound replays ado:__out__:shared-exit ONCE.
	h.mu.Lock()
	h.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
	h.cliOutbounds = make(map[string]json.RawMessage)
	h.cliRules = make(map[string]string)
	h.events = nil
	h.mu.Unlock()
	h.fm.ReleasePort(36712)

	// Re-add ch-share-1 directly to DB to test 2 shared inbounds on Restore.
	rec2, err := h.storeMgr.InboundStore().Get("ch-share-2")
	require.NoError(t, err)
	var native1 map[string]any
	require.NoError(t, json.Unmarshal(rec2.NativeJSON, &native1))
	native1["tag"] = "ch-share-1"
	native1["port"] = "36711"
	rec1Bytes, err := json.Marshal(native1)
	require.NoError(t, err)
	require.NoError(t, h.storeMgr.InboundStore().Save(&store.InboundRecord{
		Tag:           "ch-share-1",
		ContainerType: string(contracts.ContainerXray),
		InboundType:   "chain",
		OutboundTag:   "shared-exit",
		NativeJSON:    rec1Bytes,
		Groups:        []string{"vip"},
	}))

	exec2 := h.newExecutor(t, "", "")
	require.NoError(t, exec2.Restore(ctx))
	assert.Equal(t, []string{
		"cli:ado:__out__:shared-exit",
		"cli:rmrules:__chain_rule__:ch-share-1",
		"cli:adrules:__chain_rule__:ch-share-1:ch-share-1->__out__:shared-exit",
		"grpc:AddInbound:ch-share-1",
		"cli:rmrules:__chain_rule__:ch-share-2",
		"cli:adrules:__chain_rule__:ch-share-2:ch-share-2->__out__:shared-exit",
		"grpc:AddInbound:ch-share-2",
	}, h.snapshotEvents())
}

func TestFastAddInbound_PathB_CollisionAndOutboundStoreRollback(t *testing.T) {
	ctx := context.Background()

	t.Run("tag collision derives -2 without touching existing outbound", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)

		// Pre-create standalone outbound "chain-dup" that collides with DeriveChainOutboundTag("dup").
		require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
			Tag:    "chain-dup",
			URI:    testOutboundVLESSURI1,
			Remark: "StandaloneExisting",
		}))
		h.clearEvents()

		require.NoError(t, exec.FastAddInbound("dup", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36720,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		}))

		assert.Equal(t, []string{
			"cli:rmrules:__chain_rule__:dup",
			"cli:rmo:__out__:chain-dup-2",
			"cli:ado:__out__:chain-dup-2",
			"cli:adrules:__chain_rule__:dup:dup->__out__:chain-dup-2",
			"grpc:AddInbound:dup",
		}, h.snapshotEvents())

		existing, ok := exec.GetOutbound("chain-dup")
		require.True(t, ok)
		assert.Equal(t, testOutboundVLESSURI1, existing.URI)
		assert.Equal(t, contracts.OutboundManagedByStandalone, existing.ManagedBy)

		derived, ok := exec.GetOutbound("chain-dup-2")
		require.True(t, ok)
		assert.Equal(t, testChainVLESSURI, derived.URI)
		assert.Equal(t, contracts.OutboundManagedByChainInbound, derived.ManagedBy)

		rec, err := h.storeMgr.InboundStore().Get("dup")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "chain-dup-2", rec.OutboundTag)
		assert.Empty(t, rec.ChainOutboundURI)
		assert.Empty(t, rec.ChainRefJSON)
	})

	t.Run("OutboundStore save failure rolls back Xray outbound and leaves no orphan", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		_, err := h.storeMgr.DB().DB().Exec(`
			CREATE TRIGGER fail_ob_insert_pathb BEFORE INSERT ON outbounds
			BEGIN SELECT RAISE(ABORT, 'ob disk full'); END;
		`)
		require.NoError(t, err)

		err = exec.FastAddInbound("ch-ob-dbfail", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36721,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		})
		require.Error(t, err)
		assert.Equal(t, []string{
			"cli:rmrules:__chain_rule__:ch-ob-dbfail",
			"cli:rmo:__out__:chain-ch-ob-dbfail",
			"cli:ado:__out__:chain-ch-ob-dbfail",
			"cli:rmo:__out__:chain-ch-ob-dbfail",
		}, h.snapshotEvents())
		_, ok := exec.GetOutbound("chain-ch-ob-dbfail")
		assert.False(t, ok)
		assertNoInbound(t, exec, "ch-ob-dbfail")
	})
}

func TestFastAddInbound_PathA_RollbacksNeverDeleteOutbound(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		port     int
		setup    func(t *testing.T, h *chainTestHarness)
		wantEvs  []string
		wantRule bool
	}{
		{
			name: "AddRule failure",
			port: 36731,
			setup: func(t *testing.T, h *chainTestHarness) {
				h.mu.Lock()
				h.failCLI = func(subcmd string, args []string, stdin []byte) error {
					if subcmd == "adrules" {
						return errors.New("adrules boom")
					}
					return nil
				}
				h.mu.Unlock()
			},
			wantEvs: []string{
				"cli:rmrules:__chain_rule__:pa-rb",
			},
		},
		{
			name: "AddInbound failure removes rule and keeps outbound",
			port: 36732,
			setup: func(t *testing.T, h *chainTestHarness) {
				h.mu.Lock()
				h.failAddInbErr = errors.New("grpc add failed")
				h.mu.Unlock()
			},
			wantEvs: []string{
				"cli:rmrules:__chain_rule__:pa-rb",
				"cli:adrules:__chain_rule__:pa-rb:pa-rb->__out__:keep-me",
				"cli:rmrules:__chain_rule__:pa-rb",
			},
		},
		{
			name: "AddInbound failure fail-closed keeps rule and outbound",
			port: 36733,
			setup: func(t *testing.T, h *chainTestHarness) {
				h.mu.Lock()
				h.failAddInbErr = errors.New("timeout after add")
				h.addInbErrKeepLive = true
				h.failRemoveInbErr = errors.New("remove refused")
				h.mu.Unlock()
			},
			wantEvs: []string{
				"cli:rmrules:__chain_rule__:pa-rb",
				"cli:adrules:__chain_rule__:pa-rb:pa-rb->__out__:keep-me",
				"grpc:RemoveInbound:pa-rb",
			},
			wantRule: true,
		},
		{
			name: "InboundStore save failure removes inbound and rule, keeps outbound",
			port: 36734,
			setup: func(t *testing.T, h *chainTestHarness) {
				_, err := h.storeMgr.DB().DB().Exec(`
					CREATE TRIGGER fail_inb_insert_pa BEFORE INSERT ON inbounds
					BEGIN SELECT RAISE(ABORT, 'disk full'); END;
				`)
				require.NoError(t, err)
			},
			wantEvs: []string{
				"cli:rmrules:__chain_rule__:pa-rb",
				"cli:adrules:__chain_rule__:pa-rb:pa-rb->__out__:keep-me",
				"grpc:AddInbound:pa-rb",
				"grpc:RemoveInbound:pa-rb",
				"cli:rmrules:__chain_rule__:pa-rb",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newChainTestHarness(t, false)
			exec := newRunningTestExecutor(t, h)
			require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
				Tag: "keep-me",
				URI: testOutboundVLESSURI1,
			}))
			h.clearEvents()
			tc.setup(t, h)

			err := exec.FastAddInbound("pa-rb", map[string]any{
				"protocol":     "vmess",
				"security":     "none",
				"port":         tc.port,
				"outbound_tag": "keep-me",
			})
			require.Error(t, err)
			assert.Equal(t, tc.wantEvs, h.snapshotEvents())

			// Pre-existing outbound must remain untouched in memory, DB, and live Xray.
			ob, ok := exec.GetOutbound("keep-me")
			require.True(t, ok)
			assert.Equal(t, testOutboundVLESSURI1, ob.URI)
			obRec, dbErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "keep-me")
			require.NoError(t, dbErr)
			require.NotNil(t, obRec)
			h.mu.Lock()
			_, liveOut := h.cliOutbounds["__out__:keep-me"]
			_, liveRule := h.cliRules["__chain_rule__:pa-rb"]
			h.mu.Unlock()
			assert.True(t, liveOut)
			assert.Equal(t, tc.wantRule, liveRule)
		})
	}
}

func TestRestore_MigratesLegacyAndSkipsMissingOutboundFailClosed(t *testing.T) {
	ctx := context.Background()
	h := newChainTestHarness(t, true)

	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pass123",
		Role:     "user",
		Group:    "vip",
	}))

	// Insert a raw legacy chain inbound row (outbound_tag='', chain_outbound_uri populated).
	legacyNative := `{"tag":"leg-1","listen":"127.0.0.1","port":"36741","protocol":"vmess","settings":{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"default"}]}}`
	_, err := h.storeMgr.DB().DB().Exec(`
		INSERT INTO inbounds (tag, container_type, cert_source, cert_domain, native_json, inbound_type, access_tags, chain_outbound_uri, remark, chain_ref_json, outbound_tag)
		VALUES ('leg-1', 'xray', 'none', '', ?, 'chain', '["vip"]', ?, 'LegacyRem', '{"exit_node_id":"legacy-n"}', '')
	`, legacyNative, testChainVLESSURI)
	require.NoError(t, err)

	// Insert a Stage 2 chain inbound referencing an outbound that does NOT exist.
	orphanNative := `{"tag":"orphan-ch","listen":"127.0.0.1","port":"36742","protocol":"vmess","settings":{"clients":[{"id":"22222222-2222-4222-8222-222222222222","email":"default"}]}}`
	require.NoError(t, h.storeMgr.InboundStore().Save(&store.InboundRecord{
		Tag:           "orphan-ch",
		ContainerType: string(contracts.ContainerXray),
		InboundType:   "chain",
		OutboundTag:   "missing-ob",
		NativeJSON:    []byte(orphanNative),
		Groups:        []string{"vip"},
	}))

	exec := h.newExecutor(t, "", "")
	// Pre-populate stale in-memory entry for orphan-ch to confirm Restore evicts it.
	exec.inboundsMu.Lock()
	exec.inbounds["orphan-ch"] = &XrayInbound{
		tag:         "orphan-ch",
		port:        36742,
		inboundType: contracts.InboundTypeChain,
		outboundTag: "missing-ob",
		userMgr:     h.userMgr,
	}
	exec.inboundsMu.Unlock()

	require.NoError(t, exec.Restore(ctx))

	// Legacy record was migrated in DB and replayed via __out__:chain-leg-1.
	assert.Equal(t, []string{
		"cli:ado:__out__:chain-leg-1",
		"cli:rmrules:__chain_rule__:leg-1",
		"cli:adrules:__chain_rule__:leg-1:leg-1->__out__:chain-leg-1",
		"grpc:AddInbound:leg-1",
	}, h.snapshotEvents())

	legRec, err := h.storeMgr.InboundStore().Get("leg-1")
	require.NoError(t, err)
	require.NotNil(t, legRec)
	assert.Equal(t, "chain-leg-1", legRec.OutboundTag)
	assert.Empty(t, legRec.ChainOutboundURI)
	assert.Empty(t, legRec.ChainRefJSON)

	legOb, err := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "chain-leg-1")
	require.NoError(t, err)
	require.NotNil(t, legOb)
	assert.Equal(t, testChainVLESSURI, legOb.URI)
	assert.Equal(t, contracts.OutboundManagedByChainInbound, legOb.ManagedBy)

	// Orphan chain inbound was skipped Fail-Closed and evicted from memory (never added to Xray).
	assertNoInbound(t, exec, "orphan-ch")
	h.mu.Lock()
	_, liveOrphan := h.grpcInbounds["orphan-ch"]
	_, liveLeg := h.grpcInbounds["leg-1"]
	h.mu.Unlock()
	assert.False(t, liveOrphan)
	assert.True(t, liveLeg)
}

func TestConcurrency_OutboundsReadWriteAndMetaUnderRace(t *testing.T) {
	ctx := context.Background()
	h := newChainTestHarness(t, true)
	exec := newRunningTestExecutor(t, h)

	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pass123",
		Role:     "user",
		Group:    "vip",
	}))
	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "race-ob",
		URI: testOutboundVLESSURI1,
	}))
	require.NoError(t, exec.FastAddInbound("race-in", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36750,
		"outbound_tag": "race-ob",
		"groups":       []string{"vip"},
	}))
	exec.reconcileUsers()

	var wg sync.WaitGroup
	stopCh := make(chan struct{})

	// Concurrent readers (must never block on inboundOpMu or race with writers).
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
					_, _ = exec.GetOutbound("race-ob")
					_ = exec.ListOutbounds()
					_, _ = exec.GetInboundMeta("race-in")
					_, _ = exec.GetUserSubscriptions(contracts.SubscriptionRequest{
						User:     contracts.UserSpec{Username: "alice"},
						Host:     "edge.example.com",
						NodeName: "edge",
					})
				}
			}
		}()
	}

	// Concurrent writers mutating race-ob and adding/removing extra outbounds.
	for i := 0; i < 20; i++ {
		uri := fmt.Sprintf("vless://11111111-1111-4111-8111-111111111111@h%d.example.com:443?security=tls&type=tcp#%s",
			i, url.PathEscape(fmt.Sprintf("Node%d", i)))
		require.NoError(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{
			Tag:      "race-ob",
			URI:      uri,
			ChainRef: &contracts.ChainRef{ExitNodeID: fmt.Sprintf("n-%d", i)},
		}))
		tmpTag := fmt.Sprintf("tmp-%d", i)
		require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
			Tag: tmpTag,
			URI: testOutboundVLESSURI2,
		}))
		require.NoError(t, exec.RemoveOutbound(ctx, tmpTag))
	}

	close(stopCh)
	wg.Wait()
}
