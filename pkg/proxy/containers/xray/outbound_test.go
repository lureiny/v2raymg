package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testOutboundVLESSURI1 = "vless://11111111-1111-4111-8111-111111111111@out1.example.com:443?security=tls&type=ws&path=%2Fws#Out1"
	testOutboundVLESSURI2 = "vless://22222222-2222-4222-8222-222222222222@out2.example.com:8443?security=tls&type=tcp#Out2"
	testOutboundSecret    = "super-secret-token-xyz-98765"
)

func newRunningTestExecutor(t *testing.T, h *chainTestHarness) *Executor {
	t.Helper()
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "fake-xray")
	script := "#!/bin/sh\ntrap 'exit 0' TERM INT\nwhile true; do sleep 1; done\n"
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0755))
	cfgPath := filepath.Join(binDir, "config.json")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`{"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService","RoutingService"]},"inbounds":[],"outbounds":[{"tag":"direct","protocol":"freedom"}]}`), 0644))

	exec := h.newExecutor(t, binPath, cfgPath)
	require.NoError(t, exec.Runner.Start())
	t.Cleanup(func() {
		_ = exec.Runner.Stop()
	})
	require.True(t, exec.IsRunning())
	return exec
}

func TestExecutor_OutboundManager_Interface(t *testing.T) {
	var om container.OutboundManager = (*Executor)(nil)
	assert.Nil(t, om)

	// Zero-value Executor initializes lazily without panic.
	var zero Executor
	assert.Empty(t, zero.ListOutbounds())
	_, ok := zero.GetOutbound("missing")
	assert.False(t, ok)
	assert.ErrorIs(t, zero.RemoveOutbound(context.Background(), "missing"), contracts.ErrOutboundNotFound)
	assert.ErrorIs(t, zero.UpdateOutbound(context.Background(), contracts.OutboundSpec{
		Tag: "alpha",
		URI: testOutboundVLESSURI1,
	}), contracts.ErrOutboundNotFound)
	require.NoError(t, zero.AddOutbound(context.Background(), contracts.OutboundSpec{
		Tag: "alpha",
		URI: testOutboundVLESSURI1,
	}))
	got, ok := zero.GetOutbound("alpha")
	require.True(t, ok)
	assert.Equal(t, contracts.ContainerXray, got.ContainerType)
}

func TestExecutor_OutboundCRUD_WhileRunning(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := newRunningTestExecutor(t, h)
	ctx := context.Background()

	// Seed a record with explicit CreatedAt and ManagedBy to verify Update preserves them.
	require.NoError(t, h.storeMgr.OutboundStore().Save(&store.OutboundRecord{
		ContainerType: string(contracts.ContainerXray),
		Tag:           "alpha",
		URI:           testOutboundVLESSURI1,
		Remark:        "Initial",
		ChainRefJSON:  `{"exit_node_id":"node-a","exit_inbound_tag":"in-1"}`,
		ManagedBy:     "chain_inbound",
		CreatedAt:     1700000100,
		UpdatedAt:     1700000100,
	}))
	require.NoError(t, exec.Restore(ctx))
	h.clearEvents()

	// Add two more outbounds to check ordering and deep clone.
	origRef := &contracts.ChainRef{ExitNodeID: "node-z", ExitInboundTag: "in-z"}
	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:      "zeta",
		URI:      testOutboundVLESSURI1,
		Remark:   "Zeta",
		ChainRef: origRef,
	}))
	// Mutating caller's ChainRef must not affect stored state.
	origRef.ExitNodeID = "mutated-caller"

	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "beta",
		URI:    testOutboundVLESSURI2,
		Remark: "Beta",
	}))

	// Verify ado payload uses __out__:<tag>.
	assert.Equal(t, []string{
		"cli:ado:__out__:zeta",
		"cli:ado:__out__:beta",
	}, h.snapshotEvents())

	h.mu.Lock()
	var adoMeta struct {
		Tag string `json:"tag"`
	}
	require.NoError(t, json.Unmarshal(h.cliOutbounds["__out__:zeta"], &adoMeta))
	h.mu.Unlock()
	assert.Equal(t, "__out__:zeta", adoMeta.Tag)

	// Verify GetOutbound deep-clones ChainRef.
	gotZeta, ok := exec.GetOutbound("zeta")
	require.True(t, ok)
	assert.Equal(t, contracts.ContainerXray, gotZeta.ContainerType)
	assert.Equal(t, "Zeta", gotZeta.Remark)
	require.NotNil(t, gotZeta.ChainRef)
	assert.Equal(t, "node-z", gotZeta.ChainRef.ExitNodeID)
	assert.Greater(t, gotZeta.CreatedAt, int64(0))
	assert.Equal(t, gotZeta.CreatedAt, gotZeta.UpdatedAt)
	gotZeta.ChainRef.ExitNodeID = "mutated-reader"
	gotZeta2, _ := exec.GetOutbound("zeta")
	assert.Equal(t, "node-z", gotZeta2.ChainRef.ExitNodeID)

	// ListOutbounds sorted ascending by Tag.
	list := exec.ListOutbounds()
	require.Len(t, list, 3)
	assert.Equal(t, []string{"alpha", "beta", "zeta"}, []string{list[0].Tag, list[1].Tag, list[2].Tag})
	list[2].ChainRef.ExitNodeID = "mutated-list"
	gotZeta3, _ := exec.GetOutbound("zeta")
	assert.Equal(t, "node-z", gotZeta3.ChainRef.ExitNodeID)

	// Update alpha: must run rmo before ado and preserve CreatedAt and ManagedBy.
	h.clearEvents()
	require.NoError(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:       "alpha",
		URI:       testOutboundVLESSURI2,
		Remark:    "Updated",
		ChainRef:  &contracts.ChainRef{ExitNodeID: "node-b", ExitInboundTag: "in-2"},
		ManagedBy: "should-be-ignored",
		CreatedAt: 999,
	}))
	assert.Equal(t, []string{
		"cli:rmo:__out__:alpha",
		"cli:ado:__out__:alpha",
	}, h.snapshotEvents())

	gotAlpha, ok := exec.GetOutbound("alpha")
	require.True(t, ok)
	assert.Equal(t, contracts.ContainerXray, gotAlpha.ContainerType)
	assert.Equal(t, testOutboundVLESSURI2, gotAlpha.URI)
	assert.Equal(t, "Updated", gotAlpha.Remark)
	assert.Equal(t, "chain_inbound", gotAlpha.ManagedBy)
	assert.Equal(t, int64(1700000100), gotAlpha.CreatedAt)
	assert.GreaterOrEqual(t, gotAlpha.UpdatedAt, int64(1700000100))
	require.NotNil(t, gotAlpha.ChainRef)
	assert.Equal(t, "node-b", gotAlpha.ChainRef.ExitNodeID)

	recAlpha, err := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "alpha")
	require.NoError(t, err)
	require.NotNil(t, recAlpha)
	assert.Equal(t, testOutboundVLESSURI2, recAlpha.URI)
	assert.Equal(t, "chain_inbound", recAlpha.ManagedBy)
	assert.Equal(t, int64(1700000100), recAlpha.CreatedAt)

	// Remove alpha.
	h.clearEvents()
	require.NoError(t, exec.RemoveOutbound(ctx, "alpha"))
	assert.Equal(t, []string{"cli:rmo:__out__:alpha"}, h.snapshotEvents())
	_, ok = exec.GetOutbound("alpha")
	assert.False(t, ok)
	recAlpha, err = h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "alpha")
	require.NoError(t, err)
	assert.Nil(t, recAlpha)

	// Remove beta tolerates live Xray not-found error.
	h.mu.Lock()
	h.failCLI = func(subcmd string, args []string, stdin []byte) error {
		if subcmd == "rmo" {
			return errors.New("handler not found: __out__:beta")
		}
		return nil
	}
	h.mu.Unlock()
	require.NoError(t, exec.RemoveOutbound(ctx, "beta"))
	_, ok = exec.GetOutbound("beta")
	assert.False(t, ok)

	// Remove zeta fails on non-not-found error and preserves DB + memory.
	h.mu.Lock()
	h.failCLI = func(subcmd string, args []string, stdin []byte) error {
		if subcmd == "rmo" {
			return errors.New("rpc error: code = Unavailable")
		}
		return nil
	}
	h.mu.Unlock()
	err = exec.RemoveOutbound(ctx, "zeta")
	require.Error(t, err)
	_, ok = exec.GetOutbound("zeta")
	assert.True(t, ok)
	recZeta, dbErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "zeta")
	require.NoError(t, dbErr)
	require.NotNil(t, recZeta)
}

func TestExecutor_OutboundCRUD_WhileStopped(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")
	ctx := context.Background()
	require.False(t, exec.IsRunning())

	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "offline",
		URI:    testOutboundVLESSURI1,
		Remark: "Offline",
	}))
	require.NoError(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "offline",
		URI:    testOutboundVLESSURI2,
		Remark: "Offline2",
	}))
	assert.Empty(t, h.snapshotEvents())

	rec, err := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "offline")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, testOutboundVLESSURI2, rec.URI)

	require.NoError(t, exec.RemoveOutbound(ctx, "offline"))
	assert.Empty(t, h.snapshotEvents())
	rec, err = h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "offline")
	require.NoError(t, err)
	assert.Nil(t, rec)
}

func TestExecutor_OutboundValidationAndErrors(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := newRunningTestExecutor(t, h)
	ctx := context.Background()

	invalidTags := []string{
		"",
		"__out__:x",
		"__internal",
		"direct",
		"BLOCK",
		"api",
		"bad tag",
		strings.Repeat("a", 65),
	}
	for _, tag := range invalidTags {
		err := exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: tag, URI: testOutboundVLESSURI1})
		assert.Error(t, err, "expected invalid tag %q rejected on Add", tag)
		err = exec.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: tag, URI: testOutboundVLESSURI1})
		assert.Error(t, err, "expected invalid tag %q rejected on Update", tag)
	}

	invalidURIs := []string{
		"",
		"hy2://" + testOutboundSecret + "@hy2.example.com:443#HY2",
		"tuic://11111111-1111-4111-8111-111111111111:" + testOutboundSecret + "@tuic.example.com:443#TUIC",
		"vless://" + testOutboundSecret + "@hk.example.com:443?security=tls&insecure=1#Insec",
		"ss://YWVzLTI1Ni1nY206" + testOutboundSecret + "@ss.example.com:8388?plugin=obfs-local%3Bobfs%3Dhttp#Plugin",
		"not-a-uri://" + testOutboundSecret,
	}
	for _, uri := range invalidURIs {
		err := exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "baduri", URI: uri})
		require.Error(t, err, "expected URI rejected: %s", chain.RedactURI(uri))
		assert.NotContains(t, err.Error(), testOutboundSecret, "error leaked raw secret for %s", chain.RedactURI(uri))
	}
	assert.Empty(t, h.snapshotEvents())

	// Missing tag on Update / Remove.
	assert.ErrorIs(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "missing", URI: testOutboundVLESSURI1}), contracts.ErrOutboundNotFound)
	assert.ErrorIs(t, exec.RemoveOutbound(ctx, "missing"), contracts.ErrOutboundNotFound)

	// Duplicate tag on Add.
	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "dup", URI: testOutboundVLESSURI1}))
	h.clearEvents()
	err := exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "dup", URI: testOutboundVLESSURI2})
	assert.ErrorIs(t, err, contracts.ErrOutboundExists)
	assert.Empty(t, h.snapshotEvents())
}

func TestExecutor_OutboundRollback(t *testing.T) {
	ctx := context.Background()

	t.Run("AddOutbound does not persist or cache on ado error and redacts URI", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		secretURI := "trojan://" + testOutboundSecret + "@out-secret.example.com:443?security=tls#Secret"
		h.mu.Lock()
		h.failCLI = func(subcmd string, args []string, stdin []byte) error {
			if subcmd == "ado" {
				return errors.New("rpc error: code = Unavailable")
			}
			return nil
		}
		h.mu.Unlock()

		err := exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "ado-fail", URI: secretURI})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testOutboundSecret)
		_, ok := exec.GetOutbound("ado-fail")
		assert.False(t, ok)
		rec, dbErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "ado-fail")
		require.NoError(t, dbErr)
		assert.Nil(t, rec)
	})

	t.Run("AddOutbound rolls back live Xray on DB save error", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		_, err := h.storeMgr.DB().DB().Exec(`
			CREATE TRIGGER fail_ob_insert BEFORE INSERT ON outbounds
			BEGIN SELECT RAISE(ABORT, 'injected insert failure'); END;
		`)
		require.NoError(t, err)

		err = exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "rb-add", URI: testOutboundVLESSURI1})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "persist xray outbound")
		assert.Equal(t, []string{
			"cli:ado:__out__:rb-add",
			"cli:rmo:__out__:rb-add",
		}, h.snapshotEvents())
		_, ok := exec.GetOutbound("rb-add")
		assert.False(t, ok)
	})

	t.Run("UpdateOutbound aborts when rmo fails with non-not-found error", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "rb-upd0", URI: testOutboundVLESSURI1}))
		h.clearEvents()

		h.mu.Lock()
		h.failCLI = func(subcmd string, args []string, stdin []byte) error {
			if subcmd == "rmo" {
				return errors.New("rpc error: code = Unavailable")
			}
			return nil
		}
		h.mu.Unlock()

		err := exec.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "rb-upd0", URI: testOutboundVLESSURI2})
		require.Error(t, err)
		assert.Empty(t, h.snapshotEvents())
		got, ok := exec.GetOutbound("rb-upd0")
		require.True(t, ok)
		assert.Equal(t, testOutboundVLESSURI1, got.URI)
	})

	t.Run("UpdateOutbound continues when rmo reports not found", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "rb-upd-nf", URI: testOutboundVLESSURI1}))
		h.clearEvents()

		h.mu.Lock()
		h.failCLI = func(subcmd string, args []string, stdin []byte) error {
			if subcmd == "rmo" {
				return errors.New("outbound not found")
			}
			return nil
		}
		h.mu.Unlock()

		require.NoError(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "rb-upd-nf", URI: testOutboundVLESSURI2}))
		assert.Equal(t, []string{"cli:ado:__out__:rb-upd-nf"}, h.snapshotEvents())
		got, _ := exec.GetOutbound("rb-upd-nf")
		assert.Equal(t, testOutboundVLESSURI2, got.URI)
	})

	t.Run("UpdateOutbound rolls back with old rendered URI on ado failure", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "rb-upd", URI: testOutboundVLESSURI1}))
		h.clearEvents()

		var adoAttempts int
		var mu sync.Mutex
		h.mu.Lock()
		h.failCLI = func(subcmd string, args []string, stdin []byte) error {
			if subcmd == "ado" {
				mu.Lock()
				adoAttempts++
				attempt := adoAttempts
				mu.Unlock()
				if attempt == 1 {
					return errors.New("bad outbound config")
				}
			}
			return nil
		}
		h.mu.Unlock()

		err := exec.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "rb-upd", URI: testOutboundVLESSURI2})
		require.Error(t, err)
		assert.Equal(t, []string{
			"cli:rmo:__out__:rb-upd",
			"cli:ado:__out__:rb-upd",
		}, h.snapshotEvents())
		// Live mock outbound must be restored to old host (out1.example.com).
		h.mu.Lock()
		liveJSON := string(h.cliOutbounds["__out__:rb-upd"])
		h.mu.Unlock()
		assert.Contains(t, liveJSON, "out1.example.com")
		got, _ := exec.GetOutbound("rb-upd")
		assert.Equal(t, testOutboundVLESSURI1, got.URI)
		rec, dbErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "rb-upd")
		require.NoError(t, dbErr)
		assert.Equal(t, testOutboundVLESSURI1, rec.URI)
	})

	t.Run("UpdateOutbound rolls back live Xray on DB save error", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "rb-upd-db", URI: testOutboundVLESSURI1}))
		h.clearEvents()

		_, err := h.storeMgr.DB().DB().Exec(`
			CREATE TRIGGER fail_ob_update BEFORE UPDATE ON outbounds
			BEGIN SELECT RAISE(ABORT, 'injected update failure'); END;
		`)
		require.NoError(t, err)

		err = exec.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "rb-upd-db", URI: testOutboundVLESSURI2})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "persist updated xray outbound")
		assert.Equal(t, []string{
			"cli:rmo:__out__:rb-upd-db",
			"cli:ado:__out__:rb-upd-db",
			"cli:rmo:__out__:rb-upd-db",
			"cli:ado:__out__:rb-upd-db",
		}, h.snapshotEvents())
		h.mu.Lock()
		liveJSON := string(h.cliOutbounds["__out__:rb-upd-db"])
		h.mu.Unlock()
		assert.Contains(t, liveJSON, "out1.example.com")
		got, _ := exec.GetOutbound("rb-upd-db")
		assert.Equal(t, testOutboundVLESSURI1, got.URI)
	})

	t.Run("UpdateOutbound repairs unrenderable old URI without permanent lock", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		exec.setOutboundSafe(contracts.OutboundSpec{
			Tag:           "corrupt",
			ContainerType: contracts.ContainerXray,
			URI:           "hy2://" + testOutboundSecret + "@broken.example.com:443",
			CreatedAt:     123,
			ManagedBy:     "chain_inbound",
		})

		require.NoError(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{
			Tag: "corrupt",
			URI: testOutboundVLESSURI2,
		}))
		got, ok := exec.GetOutbound("corrupt")
		require.True(t, ok)
		assert.Equal(t, testOutboundVLESSURI2, got.URI)
		assert.Equal(t, int64(123), got.CreatedAt)
		assert.Equal(t, "chain_inbound", got.ManagedBy)
	})

	t.Run("RemoveOutbound rolls back live Xray on DB delete error", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := newRunningTestExecutor(t, h)
		require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "rb-del", URI: testOutboundVLESSURI1}))
		h.clearEvents()

		_, err := h.storeMgr.DB().DB().Exec(`
			CREATE TRIGGER fail_ob_delete BEFORE DELETE ON outbounds
			BEGIN SELECT RAISE(ABORT, 'injected delete failure'); END;
		`)
		require.NoError(t, err)

		err = exec.RemoveOutbound(ctx, "rb-del")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "delete persisted xray outbound")
		assert.Equal(t, []string{
			"cli:rmo:__out__:rb-del",
			"cli:ado:__out__:rb-del",
		}, h.snapshotEvents())
		h.mu.Lock()
		liveJSON := string(h.cliOutbounds["__out__:rb-del"])
		h.mu.Unlock()
		assert.Contains(t, liveJSON, "out1.example.com")
		_, ok := exec.GetOutbound("rb-del")
		assert.True(t, ok)
	})
}

func TestExecutor_OutboundRestoreAndStart(t *testing.T) {
	ctx := context.Background()

	t.Run("Restore replays sorted xray outbounds, isolates containers, skips corrupt records", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		require.NoError(t, h.storeMgr.OutboundStore().Save(&store.OutboundRecord{
			ContainerType: string(contracts.ContainerXray),
			Tag:           "z-out",
			URI:           testOutboundVLESSURI2,
			Remark:        "Z",
			ChainRefJSON:  `{"exit_node_id":"n1","exit_inbound_tag":"i1"}`,
		}))
		require.NoError(t, h.storeMgr.OutboundStore().Save(&store.OutboundRecord{
			ContainerType: string(contracts.ContainerXray),
			Tag:           "a-out",
			URI:           testOutboundVLESSURI1,
			Remark:        "A",
		}))
		require.NoError(t, h.storeMgr.OutboundStore().Save(&store.OutboundRecord{
			ContainerType: string(contracts.ContainerXray),
			Tag:           "bad-out",
			URI:           "hy2://" + testOutboundSecret + "@bad.example.com:443",
		}))
		require.NoError(t, h.storeMgr.OutboundStore().Save(&store.OutboundRecord{
			ContainerType: string(contracts.ContainerXray),
			Tag:           "__bad",
			URI:           testOutboundVLESSURI1,
		}))
		require.NoError(t, h.storeMgr.OutboundStore().Save(&store.OutboundRecord{
			ContainerType: string(contracts.ContainerSingbox),
			Tag:           "sb-only",
			URI:           testOutboundVLESSURI1,
		}))

		exec := h.newExecutor(t, "", "")
		require.NoError(t, exec.Restore(ctx))
		assert.Equal(t, []string{
			"cli:ado:__out__:a-out",
			"cli:ado:__out__:z-out",
		}, h.snapshotEvents())

		list := exec.ListOutbounds()
		require.Len(t, list, 2)
		assert.Equal(t, "a-out", list[0].Tag)
		assert.Equal(t, "z-out", list[1].Tag)
		require.NotNil(t, list[1].ChainRef)
		assert.Equal(t, "n1", list[1].ChainRef.ExitNodeID)

		// Hot Restore converges existing tag via ado -> rmo -> ado.
		h.clearEvents()
		var firstAdoSeen bool
		h.mu.Lock()
		h.failCLI = func(subcmd string, args []string, stdin []byte) error {
			if subcmd == "ado" && strings.Contains(string(stdin), `"__out__:a-out"`) && !firstAdoSeen {
				firstAdoSeen = true
				return errors.New("existing tag found: __out__:a-out")
			}
			return nil
		}
		h.mu.Unlock()

		require.NoError(t, exec.Restore(ctx))
		assert.Equal(t, []string{
			"cli:rmo:__out__:a-out",
			"cli:ado:__out__:a-out",
			"cli:ado:__out__:z-out",
		}, h.snapshotEvents())

		// Dropping z-out from DB causes Restore to remove it from live Xray and memory.
		h.mu.Lock()
		h.failCLI = nil
		h.mu.Unlock()
		require.NoError(t, h.storeMgr.OutboundStore().Delete(string(contracts.ContainerXray), "z-out"))
		h.clearEvents()
		require.NoError(t, exec.Restore(ctx))
		assert.Equal(t, []string{
			"cli:ado:__out__:a-out",
			"cli:rmo:__out__:z-out",
		}, h.snapshotEvents())
		_, ok := exec.GetOutbound("z-out")
		assert.False(t, ok)
		_, ok = exec.GetOutbound("a-out")
		assert.True(t, ok)
	})

	t.Run("Restore reports transient ado failure without removing persisted outbound", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		require.NoError(t, h.storeMgr.OutboundStore().Save(&store.OutboundRecord{
			ContainerType: string(contracts.ContainerXray),
			Tag:           "a-out",
			URI:           testOutboundVLESSURI1,
		}))
		require.NoError(t, h.storeMgr.OutboundStore().Save(&store.OutboundRecord{
			ContainerType: string(contracts.ContainerXray),
			Tag:           "b-out",
			URI:           testOutboundVLESSURI2,
		}))

		exec := h.newExecutor(t, "", "")
		h.mu.Lock()
		h.failCLI = func(subcmd string, args []string, stdin []byte) error {
			if subcmd == "ado" && strings.Contains(string(stdin), `"__out__:a-out"`) {
				return fmt.Errorf("rpc error: code = Unavailable")
			}
			return nil
		}
		h.mu.Unlock()

		err := exec.Restore(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "a-out")
		assert.Equal(t, []string{"cli:ado:__out__:b-out"}, h.snapshotEvents())
		_, ok := exec.GetOutbound("b-out")
		assert.True(t, ok)
	})

	t.Run("Direct Start replays persisted outbounds", func(t *testing.T) {
		h := newChainTestHarness(t, true)
		require.NoError(t, h.storeMgr.OutboundStore().Save(&store.OutboundRecord{
			ContainerType: string(contracts.ContainerXray),
			Tag:           "boot-out",
			URI:           testOutboundVLESSURI1,
			Remark:        "Boot",
		}))

		binDir := t.TempDir()
		binPath := filepath.Join(binDir, "fake-xray")
		script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"Xray 25.0.0\"; exit 0; fi\ntrap 'exit 0' TERM INT\nwhile true; do sleep 1; done\n"
		require.NoError(t, os.WriteFile(binPath, []byte(script), 0755))
		cfgPath := filepath.Join(binDir, "config.json")
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService","RoutingService"]},"inbounds":[],"outbounds":[{"tag":"direct","protocol":"freedom"}]}`), 0644))

		// Use an unused port for gRPC so killProcessOnPort in startInternal cannot hit our harness listener.
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		unusedAddr := ln.Addr().String()
		_ = ln.Close()

		exec, err := NewExecutor(ExecutorConfig{
			BinaryPath:        binPath,
			ConfigFilePath:    cfgPath,
			ContainerType:     container.ContainerXray,
			GRPCAPIAddress:    unusedAddr,
			StoreMgr:          h.storeMgr,
			UserManager:       h.userMgr,
			ReconcileInterval: 0,
		})
		require.NoError(t, err)
		exec.routingRunner = h.cliRunner()
		t.Cleanup(func() {
			_ = exec.Stop()
			exec.Close()
		})

		require.NoError(t, exec.Start())
		assert.Equal(t, []string{"cli:ado:__out__:boot-out"}, h.snapshotEvents())
		got, ok := exec.GetOutbound("boot-out")
		require.True(t, ok)
		assert.Equal(t, "Boot", got.Remark)
	})
}

func TestExecutor_OutboundNoInterferenceWithChainInbounds(t *testing.T) {
	h := newChainTestHarness(t, true)
	exec := newRunningTestExecutor(t, h)
	ctx := context.Background()

	require.NoError(t, exec.FastAddInbound("ch1", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36555,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
	}))
	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "ch1",
		URI:    testOutboundVLESSURI1,
		Remark: "Standalone",
	}))
	h.clearEvents()

	require.NoError(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "ch1",
		URI:    testOutboundVLESSURI2,
		Remark: "Standalone2",
	}))
	assert.Equal(t, []string{
		"cli:rmo:__out__:ch1",
		"cli:ado:__out__:ch1",
	}, h.snapshotEvents())

	h.mu.Lock()
	_, hasChainOut := h.cliOutbounds["__out__:chain-ch1"]
	_, hasChainRule := h.cliRules["__chain_rule__:ch1"]
	_, hasStandalone := h.cliOutbounds["__out__:ch1"]
	h.mu.Unlock()
	assert.True(t, hasChainOut)
	assert.True(t, hasChainRule)
	assert.True(t, hasStandalone)

	// Remove standalone outbound; chain inbound and its auto-derived chain-ch1 outbound remain intact.
	h.clearEvents()
	require.NoError(t, exec.RemoveOutbound(ctx, "ch1"))
	assert.Equal(t, []string{"cli:rmo:__out__:ch1"}, h.snapshotEvents())
	_, err := exec.GetInboundConfig("ch1")
	require.NoError(t, err)
	h.mu.Lock()
	_, hasChainOut = h.cliOutbounds["__out__:chain-ch1"]
	_, hasChainRule = h.cliRules["__chain_rule__:ch1"]
	h.mu.Unlock()
	assert.True(t, hasChainOut)
	assert.True(t, hasChainRule)

	// Re-add standalone outbound and remove chain inbound; both standalone and chain-ch1 outbounds remain intact.
	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "ch1",
		URI: testOutboundVLESSURI1,
	}))
	h.clearEvents()
	require.NoError(t, exec.RemoveInboundConfig("ch1"))
	h.mu.Lock()
	_, hasChainOut = h.cliOutbounds["__out__:chain-ch1"]
	_, hasChainRule = h.cliRules["__chain_rule__:ch1"]
	_, hasStandalone = h.cliOutbounds["__out__:ch1"]
	h.mu.Unlock()
	assert.True(t, hasChainOut)
	assert.False(t, hasChainRule)
	assert.True(t, hasStandalone)
	_, ok := exec.GetOutbound("ch1")
	assert.True(t, ok)
	_, ok = exec.GetOutbound("chain-ch1")
	assert.True(t, ok)
}

type captureLog struct {
	mu      sync.Mutex
	entries []string
}

func (c *captureLog) record(level, msg string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, fmt.Sprintf("%s %s %v", level, msg, args))
}

func (c *captureLog) Debug(msg string, args ...any) { c.record("DEBUG", msg, args...) }
func (c *captureLog) Info(msg string, args ...any)  { c.record("INFO", msg, args...) }
func (c *captureLog) Warn(msg string, args ...any)  { c.record("WARN", msg, args...) }
func (c *captureLog) Error(msg string, args ...any) { c.record("ERROR", msg, args...) }
func (c *captureLog) Debugf(format string, args ...any) {
	c.record("DEBUG", fmt.Sprintf(format, args...))
}
func (c *captureLog) Infof(format string, args ...any) {
	c.record("INFO", fmt.Sprintf(format, args...))
}
func (c *captureLog) Warnf(format string, args ...any) {
	c.record("WARN", fmt.Sprintf(format, args...))
}
func (c *captureLog) Errorf(format string, args ...any) {
	c.record("ERROR", fmt.Sprintf(format, args...))
}
func (c *captureLog) With(args ...any) log.Logger { return c }

func (c *captureLog) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.entries, "\n")
}

func TestExecutor_OutboundCLIErrorRedaction(t *testing.T) {
	ctx := context.Background()
	const (
		secretUUID   = "99999999-8888-4777-6666-555555555555"
		secretPBK    = "reality-public-key-secret-value"
		secretSID    = "abcd1234ef"
		secretPasswd = "trojan-secret-password-777"
	)
	realityURI := fmt.Sprintf("vless://%s@reality.example.com:443?security=reality&sni=example.com&pbk=%s&sid=%s&type=tcp#R",
		secretUUID, secretPBK, secretSID)
	trojanURI := fmt.Sprintf("trojan://%s@trojan.example.com:443?security=tls#T", secretPasswd)

	// Direct unit check covering SIP003 plugin password/passwd (shadow-tls).
	const pluginPass = "shadowtls-plugin-pass-987"
	const pluginPasswd = "shadowtls-plugin-passwd-654"
	shadowURI := "ss://YWVzLTI1Ni1nY206dG9rZW4@ss.example.com:443?plugin=shadow-tls%3Bpassword%3D" + pluginPass + "%3Bpasswd%3D" + pluginPasswd + "#ST"
	sanitized := sanitizeOutboundErrorString("sing-box error: "+shadowURI+" password="+pluginPass+" passwd="+pluginPasswd, shadowURI)
	assert.NotContains(t, sanitized, pluginPass)
	assert.NotContains(t, sanitized, pluginPasswd)
	assert.Contains(t, sanitized, "[REDACTED]")

	capLog := &captureLog{}
	prevLog := log.Default()
	log.SetDefault(capLog)
	t.Cleanup(func() { log.SetDefault(prevLog) })

	// AddOutbound: ado error echoes raw URI + UUID + pbk + sid.
	h := newChainTestHarness(t, false)
	exec := newRunningTestExecutor(t, h)
	h.mu.Lock()
	h.failCLI = func(subcmd string, args []string, stdin []byte) error {
		if subcmd == "ado" {
			return fmt.Errorf("echo uri=%s uuid=%s pbk=%s sid=%s", realityURI, secretUUID, secretPBK, secretSID)
		}
		return nil
	}
	h.mu.Unlock()
	err := exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "sec-add", URI: realityURI})
	require.Error(t, err)
	for _, s := range []string{realityURI, secretUUID, secretPBK, secretSID} {
		assert.NotContains(t, err.Error(), s)
	}

	// UpdateOutbound: ado error and rollback ado error both echo secrets.
	h.mu.Lock()
	h.failCLI = nil
	h.mu.Unlock()
	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{Tag: "sec-upd", URI: realityURI}))
	h.mu.Lock()
	h.failCLI = func(subcmd string, args []string, stdin []byte) error {
		if subcmd == "ado" {
			return fmt.Errorf("echo new=%s old=%s pass=%s uuid=%s pbk=%s sid=%s",
				trojanURI, realityURI, secretPasswd, secretUUID, secretPBK, secretSID)
		}
		return nil
	}
	h.mu.Unlock()
	err = exec.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "sec-upd", URI: trojanURI})
	require.Error(t, err)
	for _, s := range []string{trojanURI, realityURI, secretPasswd, secretUUID, secretPBK, secretSID} {
		assert.NotContains(t, err.Error(), s)
	}

	// Restore: ado error echoes secrets into both returned error and logs.
	h.mu.Lock()
	h.failCLI = func(subcmd string, args []string, stdin []byte) error {
		if subcmd == "ado" {
			return fmt.Errorf("echo restore=%s uuid=%s pbk=%s sid=%s", realityURI, secretUUID, secretPBK, secretSID)
		}
		return nil
	}
	h.mu.Unlock()
	err = exec.Restore(ctx)
	require.Error(t, err)
	for _, s := range []string{realityURI, secretUUID, secretPBK, secretSID, secretPasswd, trojanURI} {
		assert.NotContains(t, err.Error(), s)
		assert.NotContains(t, capLog.String(), s)
	}
}

func TestExecutor_OutboundStart_InMemoryWithoutStore(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "fake-xray")
	script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"Xray 25.0.0\"; exit 0; fi\ntrap 'exit 0' TERM INT\nwhile true; do sleep 1; done\n"
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0755))
	cfgPath := filepath.Join(binDir, "config.json")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`{"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService","RoutingService"]},"inbounds":[],"outbounds":[{"tag":"direct","protocol":"freedom"}]}`), 0644))

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	unusedAddr := ln.Addr().String()
	_ = ln.Close()

	um := usermanager.NewUserManager(nil, "mem-node")
	exec, err := NewExecutor(ExecutorConfig{
		BinaryPath:        binPath,
		ConfigFilePath:    cfgPath,
		ContainerType:     container.ContainerXray,
		GRPCAPIAddress:    unusedAddr,
		UserManager:       um,
		ReconcileInterval: 0,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = exec.Stop()
		exec.Close()
	})

	h := newChainTestHarness(t, false)
	exec.routingRunner = h.cliRunner()

	// Add in-memory outbounds while stopped (storeMgr is nil).
	require.NoError(t, exec.AddOutbound(context.Background(), contracts.OutboundSpec{Tag: "mem-z", URI: testOutboundVLESSURI2}))
	require.NoError(t, exec.AddOutbound(context.Background(), contracts.OutboundSpec{Tag: "mem-a", URI: testOutboundVLESSURI1}))
	assert.Empty(t, h.snapshotEvents())

	require.NoError(t, exec.Start())
	assert.Equal(t, []string{
		"cli:ado:__out__:mem-a",
		"cli:ado:__out__:mem-z",
	}, h.snapshotEvents())
}

func TestExecutor_OutboundTrimInputs(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := newRunningTestExecutor(t, h)
	ctx := context.Background()

	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "  trim-1  ",
		URI:    "  " + testOutboundVLESSURI1 + "  ",
		Remark: "  My Remark  ",
	}))
	got, ok := exec.GetOutbound("  trim-1 ")
	require.True(t, ok)
	assert.Equal(t, "trim-1", got.Tag)
	assert.Equal(t, testOutboundVLESSURI1, got.URI)
	assert.Equal(t, "My Remark", got.Remark)

	require.NoError(t, exec.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "\ttrim-1\n",
		URI:    " " + testOutboundVLESSURI2 + " ",
		Remark: "  New Remark ",
	}))
	got, ok = exec.GetOutbound("trim-1")
	require.True(t, ok)
	assert.Equal(t, testOutboundVLESSURI2, got.URI)
	assert.Equal(t, "New Remark", got.Remark)

	require.NoError(t, exec.RemoveOutbound(ctx, " trim-1 "))
	_, ok = exec.GetOutbound("trim-1")
	assert.False(t, ok)
}
