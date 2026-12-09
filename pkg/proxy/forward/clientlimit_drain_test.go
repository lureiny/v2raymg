package forward

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func drainEndLen(l *remoteIPClientLimiter) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.drainEnd)
}

// TestClientLimiter_DrainEndBounded_CancelPath verifies the drainEnd map does
// not grow one stale entry per unique client IP. Each IP seeds a drain deadline
// and then has its slot removed via the CancelAcquire (pending->0) path; with
// the eviction the map must return to empty. Before the fix the entries were
// never deleted (ClearDrain had no callers), so drainEnd grew unbounded.
func TestClientLimiter_DrainEndBounded_CancelPath(t *testing.T) {
	l := newRemoteIPClientLimiter(ClientLimitConfig{
		MaxClients:              50,
		RecycleDelaySec:         60,
		SingleDirectionDrainSec: 2,
	})
	const n = 300
	for i := 0; i < n; i++ {
		ip := fmt.Sprintf("172.16.%d.%d", i/256, i%256)
		if !l.Acquire(ip) {
			t.Fatalf("Acquire(%s) rejected", ip)
		}
		l.OnSingleDirectionEnd(ip) // seed drainEnd[ip]
		l.CancelAcquire(ip)        // pending 0, active 0 -> slot removed + drain cleared
	}
	if got := drainEndLen(l); got != 0 {
		t.Fatalf("drainEnd leaked %d entries via the CancelAcquire path (want 0)", got)
	}
}

// TestClientLimiter_DrainEndBounded_RecyclePath covers the other slot-removal
// site: the real-time recycle timer in Release. With RecycleDelaySec=0 the
// timers fire promptly; drainEnd must drain to empty as slots are recycled.
func TestClientLimiter_DrainEndBounded_RecyclePath(t *testing.T) {
	const n = 300
	// RecycleDelaySec must be >= 1: newRemoteIPClientLimiter clamps <=0 to 60s,
	// which would push the recycle timers past the poll window.
	l := newRemoteIPClientLimiter(ClientLimitConfig{
		MaxClients:              n + 100, // headroom so async recycling never blocks Acquire
		RecycleDelaySec:         1,
		SingleDirectionDrainSec: 2,
	})
	for i := 0; i < n; i++ {
		ip := fmt.Sprintf("10.20.%d.%d", i/256, i%256)
		if !l.Acquire(ip) {
			t.Fatalf("Acquire(%s) rejected", ip)
		}
		l.ConfirmAcquire(ip)       // pending -> active
		l.OnSingleDirectionEnd(ip) // seed drainEnd[ip]
		l.Release(ip)              // active 0 -> recycle timer (delay 0) removes slot + drain
	}
	// Recycle timers fire ~1s after each Release; poll until the map drains.
	deadline := time.Now().Add(5 * time.Second)
	for drainEndLen(l) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := drainEndLen(l); got != 0 {
		t.Fatalf("drainEnd leaked %d entries via the Release recycle path (want 0)", got)
	}
}

func TestClientLimiter_SetConfig_DefaultBackfill(t *testing.T) {
	l := newRemoteIPClientLimiter(ClientLimitConfig{
		MaxClients:              1,
		RecycleDelaySec:         30,
		SingleDirectionDrainSec: 5,
	})

	// Update with <= 0 recycle/drain values; SetConfig must backfill defaults (60 / 2).
	l.SetConfig(ClientLimitConfig{
		MaxClients:              2,
		RecycleDelaySec:         0,
		SingleDirectionDrainSec: 0,
	})
	l.mu.Lock()
	cfg := l.config
	l.mu.Unlock()
	if cfg.MaxClients != 2 || cfg.RecycleDelaySec != 60 || cfg.SingleDirectionDrainSec != 2 {
		t.Fatalf("after zero SetConfig = %+v, want MaxClients=2 RecycleDelaySec=60 SingleDirectionDrainSec=2", cfg)
	}

	// Negative values must also backfill defaults.
	l.SetConfig(ClientLimitConfig{
		MaxClients:              3,
		RecycleDelaySec:         -10,
		SingleDirectionDrainSec: -3,
	})
	l.mu.Lock()
	cfg = l.config
	l.mu.Unlock()
	if cfg.MaxClients != 3 || cfg.RecycleDelaySec != 60 || cfg.SingleDirectionDrainSec != 2 {
		t.Fatalf("after negative SetConfig = %+v, want MaxClients=3 RecycleDelaySec=60 SingleDirectionDrainSec=2", cfg)
	}

	// With MaxClients > 0 and backfilled SingleDirectionDrainSec=2, OnSingleDirectionEnd
	// must NOT produce an already-expired deadline.
	l.OnSingleDirectionEnd("192.0.2.1")
	if l.IsDrainExpired("192.0.2.1") {
		t.Fatal("drain must not be immediately expired after SetConfig backfill")
	}
}

func TestClientLimiter_Release_SkipsRecycleWhenPendingConns(t *testing.T) {
	l := newRemoteIPClientLimiter(ClientLimitConfig{
		MaxClients:              1,
		RecycleDelaySec:         1,
		SingleDirectionDrainSec: 2,
	})

	if !l.Acquire("10.0.0.1") {
		t.Fatal("first Acquire should succeed")
	}
	l.ConfirmAcquire("10.0.0.1")

	// Second connection from same IP starts dialing (pendingConns = 1).
	if !l.Acquire("10.0.0.1") {
		t.Fatal("second Acquire from same IP should succeed")
	}

	// First connection closes while second is still pending dial.
	l.Release("10.0.0.1")

	l.mu.Lock()
	slot := l.slots["10.0.0.1"]
	hasTimer := slot != nil && slot.recycleTimer != nil
	isRecycling := slot != nil && atomic.LoadInt32(&slot.recycling) == 1
	l.mu.Unlock()

	if hasTimer || isRecycling {
		t.Fatalf("Release must NOT start recycle timer while pendingConns > 0 (hasTimer=%v recycling=%v)", hasTimer, isRecycling)
	}

	// A different IP must still be rejected while the pending connection holds the slot.
	if l.Acquire("10.0.0.2") {
		t.Fatal("second IP must be rejected while first IP still has pendingConns > 0")
	}

	// When the pending dial fails, CancelAcquire cleans up the slot immediately.
	l.CancelAcquire("10.0.0.1")
	if !l.Acquire("10.0.0.2") {
		t.Fatal("second IP should succeed after CancelAcquire removed the empty slot")
	}
	l.CancelAcquire("10.0.0.2")
}

func TestClientLimiter_CancelAcquire_StopsTimerAndStaleCallbackSafe(t *testing.T) {
	t.Run("CancelAcquire stops active recycleTimer cleanly", func(t *testing.T) {
		l := newRemoteIPClientLimiter(ClientLimitConfig{
			MaxClients:              2,
			RecycleDelaySec:         60,
			SingleDirectionDrainSec: 2,
		})
		if !l.Acquire("10.1.0.1") {
			t.Fatal("Acquire failed")
		}
		l.ConfirmAcquire("10.1.0.1")
		l.Release("10.1.0.1")

		// Simulate a race/caller where CancelAcquire runs on an idle slot with a timer.
		l.mu.Lock()
		slot := l.slots["10.1.0.1"]
		if slot == nil || slot.recycleTimer == nil {
			l.mu.Unlock()
			t.Fatal("expected active recycleTimer after Release")
		}
		slot.pendingConns.Add(1)
		l.mu.Unlock()

		l.CancelAcquire("10.1.0.1")

		l.mu.Lock()
		_, stillExists := l.slots["10.1.0.1"]
		timerCleared := slot.recycleTimer == nil
		l.mu.Unlock()
		if stillExists {
			t.Fatal("expected slot to be deleted by CancelAcquire")
		}
		if !timerCleared {
			t.Fatal("expected CancelAcquire to stop and clear recycleTimer")
		}
	})

	t.Run("stale timer does not delete replaced slot pointer", func(t *testing.T) {
		l := newRemoteIPClientLimiter(ClientLimitConfig{
			MaxClients:              2,
			RecycleDelaySec:         1,
			SingleDirectionDrainSec: 2,
		})
		if !l.Acquire("10.1.1.1") {
			t.Fatal("Acquire failed")
		}
		l.ConfirmAcquire("10.1.1.1")
		l.Release("10.1.1.1")

		// Hold l.mu past the 1s timer so the timer callback fires and blocks on l.mu.
		l.mu.Lock()
		time.Sleep(1150 * time.Millisecond)
		// Replace map entry with a brand new idle slot pointer while the old timer is blocked.
		replacement := &clientSlot{}
		l.slots["10.1.1.1"] = replacement
		l.mu.Unlock()

		// Let the stale timer callback acquire l.mu and finish.
		time.Sleep(30 * time.Millisecond)

		l.mu.Lock()
		got := l.slots["10.1.1.1"]
		l.mu.Unlock()
		if got != replacement {
			t.Fatalf("stale recycle timer deleted replacement slot: got %p, want %p", got, replacement)
		}
	})

	t.Run("stale timer does not delete same slot from newer generation", func(t *testing.T) {
		l := newRemoteIPClientLimiter(ClientLimitConfig{
			MaxClients:              2,
			RecycleDelaySec:         1,
			SingleDirectionDrainSec: 2,
		})
		if !l.Acquire("10.1.2.1") {
			t.Fatal("Acquire failed")
		}
		l.ConfirmAcquire("10.1.2.1")
		l.Release("10.1.2.1")

		// Hold l.mu past the 1s timer so the first timer callback fires and blocks on l.mu.
		l.mu.Lock()
		time.Sleep(1150 * time.Millisecond)
		// Advance generation on the same slot (simulating re-acquire + re-release).
		slot := l.slots["10.1.2.1"]
		slot.recycleGen++
		l.mu.Unlock()

		time.Sleep(30 * time.Millisecond)

		l.mu.Lock()
		got := l.slots["10.1.2.1"]
		l.mu.Unlock()
		if got != slot {
			t.Fatalf("stale recycle timer deleted slot belonging to newer generation: got %p, want %p", got, slot)
		}
	})
}
