package container

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/store"
)

type spyRelayLifecycleHook struct {
	mu         sync.Mutex
	calls      []string
	suspendErr error
	restoreErr error
	onSuspend  func(ct contracts.ContainerType)
	onRestore  func(ct contracts.ContainerType)
}

func (h *spyRelayLifecycleHook) SuspendContainerRelays(ct contracts.ContainerType) error {
	h.mu.Lock()
	h.calls = append(h.calls, "suspend:"+string(ct))
	fn := h.onSuspend
	err := h.suspendErr
	h.mu.Unlock()
	if fn != nil {
		fn(ct)
	}
	return err
}

func (h *spyRelayLifecycleHook) RestoreContainerRelays(ct contracts.ContainerType) error {
	h.mu.Lock()
	h.calls = append(h.calls, "restore:"+string(ct))
	fn := h.onRestore
	err := h.restoreErr
	h.mu.Unlock()
	if fn != nil {
		fn(ct)
	}
	return err
}

func (h *spyRelayLifecycleHook) Calls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

type spyDirectRelayLifecycleHook struct {
	spyRelayLifecycleHook
	directContainers []Container
}

func (h *spyDirectRelayLifecycleHook) RestoreContainerRelaysWithContainer(ct contracts.ContainerType, c Container) error {
	h.mu.Lock()
	h.calls = append(h.calls, "restore_with_container:"+string(ct))
	h.directContainers = append(h.directContainers, c)
	err := h.restoreErr
	h.mu.Unlock()
	return err
}

func TestContainerMgr_RelayLifecycleHook_EnableDisableAndRollback(t *testing.T) {
	// Nil receiver must not panic.
	var nilMgr *ContainerMgr
	nilMgr.SetRelayLifecycleHook(&spyRelayLifecycleHook{})

	const ct contracts.ContainerType = "relay-hook-ct"
	var order []string
	var orderMu sync.Mutex
	record := func(step string) {
		orderMu.Lock()
		defer orderMu.Unlock()
		order = append(order, step)
	}

	var inst *dynTestContainer
	fac := &dynTestFactory{
		newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
			inst = newDynTestContainer(ct, cfg)
			inst.onRestore = func(_ context.Context) error {
				record("container_restore")
				return nil
			}
			inst.onStop = func() error {
				record("container_stop")
				return nil
			}
			return inst, nil
		},
	}
	defer registerMgrFactory(ct, fac)()

	sm := openDynTestStore(t)
	mgr := NewContainerMgr(sm, BuildOptions{}) // intentionally nil UserManager to verify no UserManager dependency

	hook := &spyRelayLifecycleHook{
		onRestore: func(gotCT contracts.ContainerType) {
			record("hook_restore:" + string(gotCT))
			// Verify RestoreContainerRelays runs BEFORE stateStore.Upsert commits enabled=true.
			rec, err := sm.ContainerStateStore().Get(string(gotCT))
			if err != nil {
				t.Errorf("stateStore.Get inside hook: %v", err)
			}
			if rec != nil && rec.Enabled {
				t.Errorf("expected container_states not yet committed as enabled when RestoreContainerRelays runs")
			}
		},
		onSuspend: func(gotCT contracts.ContainerType) {
			record("hook_suspend:" + string(gotCT))
		},
	}
	mgr.SetRelayLifecycleHook(hook)

	if _, err := mgr.EnableContainer(context.Background(), string(ct), nil); err != nil {
		t.Fatalf("EnableContainer: %v", err)
	}
	wantEnableOrder := []string{"container_restore", "hook_restore:" + string(ct)}
	if !reflect.DeepEqual(order, wantEnableOrder) {
		t.Fatalf("enable order = %v, want %v", order, wantEnableOrder)
	}

	// DisableContainer must invoke SuspendContainerRelays after inst.Stop() even when UserManager is nil.
	order = nil
	if _, err := mgr.DisableContainer(context.Background(), string(ct)); err != nil {
		t.Fatalf("DisableContainer: %v", err)
	}
	wantDisableOrder := []string{"container_stop", "hook_suspend:" + string(ct)}
	if !reflect.DeepEqual(order, wantDisableOrder) {
		t.Fatalf("disable order = %v, want %v", order, wantDisableOrder)
	}

	// Errors from hook must only warn and not break EnableContainer / DisableContainer.
	hook.restoreErr = errors.New("restore relay boom")
	hook.suspendErr = errors.New("suspend relay boom")
	if _, err := mgr.EnableContainer(context.Background(), string(ct), nil); err != nil {
		t.Fatalf("EnableContainer should ignore non-fatal hook error: %v", err)
	}
	if _, err := mgr.DisableContainer(context.Background(), string(ct)); err != nil {
		t.Fatalf("DisableContainer should ignore non-fatal hook error: %v", err)
	}

	// Verify rollbackInstance(true) invokes SuspendContainerRelays when stateStore.Upsert fails.
	hook.restoreErr = nil
	hook.suspendErr = nil
	hookCallsBefore := len(hook.Calls())
	mgr.SetStateStoreForTest(&failingStateStore{
		inner:     sm.ContainerStateStore(),
		upsertErr: errors.New("upsert boom"),
	})
	if _, err := mgr.EnableContainer(context.Background(), string(ct), nil); err == nil {
		t.Fatal("expected EnableContainer error on Upsert failure")
	}
	afterCalls := hook.Calls()[hookCallsBefore:]
	wantRollbackCalls := []string{"restore:" + string(ct), "suspend:" + string(ct)}
	if !reflect.DeepEqual(afterCalls, wantRollbackCalls) {
		t.Fatalf("rollback hook calls = %v, want %v", afterCalls, wantRollbackCalls)
	}
}

func TestContainerMgr_RelayLifecycleHook_DirectContainerInterfaceAndDisableWhenNotLoaded(t *testing.T) {
	const ct contracts.ContainerType = "relay-hook-direct"
	var created *dynTestContainer
	fac := &dynTestFactory{
		newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
			created = newDynTestContainer(ct, cfg)
			return created, nil
		},
	}
	defer registerMgrFactory(ct, fac)()

	sm := openDynTestStore(t)
	_ = sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: string(ct),
		Enabled:       false,
		ConfigJSON:    "{}",
	})

	mgr := NewContainerMgr(sm, BuildOptions{})
	directHook := &spyDirectRelayLifecycleHook{}
	mgr.SetRelayLifecycleHook(directHook)

	if _, err := mgr.EnableContainer(context.Background(), string(ct), nil); err != nil {
		t.Fatalf("EnableContainer: %v", err)
	}
	if len(directHook.directContainers) != 1 || directHook.directContainers[0] != created {
		t.Fatalf("expected direct container hook to receive live instance, got %+v", directHook.directContainers)
	}
	if got := directHook.Calls(); !reflect.DeepEqual(got, []string{"restore_with_container:" + string(ct)}) {
		t.Fatalf("calls = %v", got)
	}

	if _, err := mgr.DisableContainer(context.Background(), string(ct)); err != nil {
		t.Fatalf("DisableContainer: %v", err)
	}
	// Calling DisableContainer again when instance is not loaded still calls SuspendContainerRelays idempotently.
	if _, err := mgr.DisableContainer(context.Background(), string(ct)); err != nil {
		t.Fatalf("second DisableContainer: %v", err)
	}
	want := []string{
		"restore_with_container:" + string(ct),
		"suspend:" + string(ct),
		"suspend:" + string(ct),
	}
	if got := directHook.Calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
}
