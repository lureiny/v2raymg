package singbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/routing"
	"github.com/lureiny/v2raymg/pkg/proxy/tools/process"
)

const (
	downloadTimeout     = 5 * time.Minute
	readinessTimeout    = 10 * time.Second
	checkConfigTimeout  = 10 * time.Second
	versionProbeTimeout = 5 * time.Second
	stabilityCheckDelay = 200 * time.Millisecond
)

func (c *SingboxContainer) ensureBinary(ctx context.Context) error {
	if _, err := os.Stat(c.cfg.BinaryPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("singbox: stat binary %s: %w", c.cfg.BinaryPath, err)
	}

	if !c.cfg.AutoDownload {
		return fmt.Errorf("singbox: binary not found at %s and auto_download is disabled", c.cfg.BinaryPath)
	}
	if c.updater == nil {
		return fmt.Errorf("singbox: binary not found at %s and no updater is configured", c.cfg.BinaryPath)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	log.Infof("singbox: binary not found at %s, auto-downloading release %q", c.cfg.BinaryPath, c.cfg.ReleaseTag)
	dlCtx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	if dlErr := c.updater.EnsureInstalled(dlCtx, c.cfg.ReleaseTag); dlErr != nil {
		return fmt.Errorf("singbox: auto-download failed: %w", dlErr)
	}
	log.Infof("singbox: auto-download complete, binary at %s", c.cfg.BinaryPath)
	return nil
}

func (c *SingboxContainer) checkConfigBytes(ctx context.Context, data []byte) error {
	if err := os.MkdirAll(c.cfg.DataDir, 0755); err != nil {
		return fmt.Errorf("singbox: create data dir: %w", err)
	}
	tmp, err := os.CreateTemp(c.cfg.DataDir, ".sing-box-check-*.json")
	if err != nil {
		return fmt.Errorf("singbox: create temp check config: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("singbox: chmod temp check config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("singbox: write temp check config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("singbox: close temp check config: %w", err)
	}

	var out []byte
	c.updater.withBinaryRLock(func() {
		cmd := exec.CommandContext(ctx, c.cfg.BinaryPath, "check", "-c", tmpPath, "-D", c.cfg.DataDir)
		out, err = cmd.CombinedOutput()
	})
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("singbox: sing-box check failed: %w: %s", err, msg)
		}
		return fmt.Errorf("singbox: sing-box check failed: %w", err)
	}
	return nil
}

func writeConfigAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("singbox: create config dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".sing-box-cfg-*.json.tmp")
	if err != nil {
		return fmt.Errorf("singbox: create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("singbox: chmod temp config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("singbox: write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("singbox: sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("singbox: close temp config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("singbox: rename config to %s: %w", path, err)
	}
	cleanup = false
	return nil
}

func (c *SingboxContainer) startRunner() (*process.Runner, error) {
	var (
		runner *process.Runner
		err    error
	)
	c.updater.withBinaryRLock(func() {
		runner, err = process.NewRunner(process.RunnerConfig{
			BinaryPath: c.cfg.BinaryPath,
			Args:       []string{"run", "-c", c.cfg.ConfigFilePath, "-D", c.cfg.DataDir},
			Stdout:     log.NewPrefixWriter(os.Stdout, string(contracts.ContainerSingbox)),
			Stderr:     log.NewPrefixWriter(os.Stderr, string(contracts.ContainerSingbox)),
		})
		if err != nil {
			err = fmt.Errorf("singbox: create runner: %w", err)
			return
		}
		if startErr := runner.Start(); startErr != nil {
			err = fmt.Errorf("singbox: start process: %w", startErr)
		}
	})
	if err != nil {
		return nil, err
	}
	return runner, nil
}

func (c *SingboxContainer) probeVersion(ctx context.Context) (string, error) {
	var (
		out []byte
		err error
	)
	c.updater.withBinaryRLock(func() {
		out, err = exec.CommandContext(ctx, c.cfg.BinaryPath, "version").Output()
	})
	if err != nil {
		return "", fmt.Errorf("singbox: probe version: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		trimmed = strings.TrimPrefix(trimmed, "sing-box version ")
		return strings.TrimSpace(trimmed), nil
	}
	return "", nil
}

func tcpReadyTargets(snapshot []*SingboxInbound) []string {
	targets := make([]string, 0)
	for _, inb := range snapshot {
		if inb == nil {
			continue
		}
		switch inb.Protocol() {
		case contracts.ProtocolHysteria2, contracts.ProtocolTUIC:
			continue
		}
		port := inb.Port()
		if port == 0 || port > 65535 {
			continue
		}
		host := strings.Trim(strings.TrimSpace(inb.ListenAddr()), "[]")
		switch host {
		case "", "0.0.0.0":
			host = "127.0.0.1"
		case "::":
			host = "::1"
		}
		targets = append(targets, net.JoinHostPort(host, strconv.FormatUint(uint64(port), 10)))
	}
	return targets
}

func waitProcessReady(ctx context.Context, runner *process.Runner, snapshot []*SingboxInbound) error {
	if runner == nil || !runner.IsRunning() {
		return fmt.Errorf("singbox: process is not running")
	}

	targets := tcpReadyTargets(snapshot)
	if len(targets) == 0 {
		deadline := time.Now().Add(stabilityCheckDelay)
		for {
			if !runner.IsRunning() {
				return fmt.Errorf("singbox: process exited during startup stability window")
			}
			rem := time.Until(deadline)
			if rem <= 0 {
				return nil
			}
			step := 25 * time.Millisecond
			if rem < step {
				step = rem
			}
			timer := time.NewTimer(step)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return fmt.Errorf("singbox: WaitReady canceled: %w", ctx.Err())
			case <-timer.C:
			}
		}
	}

	backoff := 25 * time.Millisecond
	const maxBackoff = 100 * time.Millisecond
	for {
		if !runner.IsRunning() {
			return fmt.Errorf("singbox: process exited before TCP listeners became ready")
		}
		var dialErr error
		allReady := true
		for _, target := range targets {
			conn, err := net.DialTimeout("tcp", target, 200*time.Millisecond)
			if err != nil {
				allReady = false
				dialErr = err
				break
			}
			_ = conn.Close()
		}
		if allReady {
			return nil
		}

		if ctx.Err() != nil {
			return fmt.Errorf("singbox: timed out waiting for TCP listeners (%v): %w", dialErr, ctx.Err())
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return fmt.Errorf("singbox: timed out waiting for TCP listeners (%v): %w", dialErr, ctx.Err())
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (c *SingboxContainer) isProcessRunning() bool {
	c.mu.RLock()
	r := c.runner
	c.mu.RUnlock()
	return r != nil && r.IsRunning()
}

func (c *SingboxContainer) getLastAppliedConfig() []byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.lastAppliedConfig)
}

// startProcess performs the initial sing-box start: loads persisted state,
// ensures binary exists outside procMu/inboundsMu, re-checks isClosed(), runs
// sing-box check, writes config, starts process, waits for readiness, and probes version.
func (c *SingboxContainer) startProcess(sessionCtx context.Context) error {
	var (
		loaded      *restoredInboundsState
		fetched     map[string]remoteRuleFetchResult
		preRendered []byte
		err         error
	)

	if c.storeMgr != nil {
		fetched, err = c.prefetchRemoteRoutingRules(sessionCtx, nil)
		if err != nil {
			return fmt.Errorf("singbox: prefetch remote routing rules: %w", err)
		}
	}

	c.inboundsMu.Lock()
	if c.storeMgr != nil {
		loaded, err = c.loadInboundsFromStoreLocked(fetched)
		if err != nil {
			c.inboundsMu.Unlock()
			return fmt.Errorf("singbox: load persisted inbounds: %w", err)
		}
		preRendered, err = BuildConfigFull(c.cfg, loaded.snapshot, loaded.outboundsSnapshot, loaded.resolvedRules)
	} else {
		preRendered, err = BuildConfigFull(c.cfg, c.snapshotInboundsLocked(), c.snapshotOutboundsLocked(), c.snapshotResolvedRulesLocked())
	}
	c.inboundsMu.Unlock()
	if err != nil {
		return fmt.Errorf("singbox: render initial config: %w", err)
	}
	_ = preRendered

	if err := c.ensureBinary(sessionCtx); err != nil {
		return err
	}

	var dropped []*SingboxInbound
	var dbTags map[string]struct{}
	var keptPorts map[uint32]struct{}

	var snapshot []*SingboxInbound
	var outboundsSnapshot []contracts.OutboundSpec
	var resolvedRules []routing.ResolvedRule

	for attempt := 0; ; attempt++ {
		c.inboundsMu.Lock()
		c.procMu.Lock()

		if c.isClosed() {
			c.procMu.Unlock()
			c.inboundsMu.Unlock()
			return fmt.Errorf("singbox: container is closed")
		}

		if c.storeMgr != nil {
			loaded, err = c.loadInboundsFromStoreLocked(fetched)
			if err != nil {
				c.procMu.Unlock()
				c.inboundsMu.Unlock()
				return fmt.Errorf("singbox: reload persisted inbounds: %w", err)
			}
			if len(loaded.missingRemoteURLs) > 0 && attempt < 2 {
				c.procMu.Unlock()
				c.inboundsMu.Unlock()
				extra, fetchErr := c.prefetchRemoteURLs(sessionCtx, loaded.missingRemoteURLs)
				if fetchErr != nil {
					return fmt.Errorf("singbox: prefetch remote routing rules: %w", fetchErr)
				}
				if fetched == nil {
					fetched = extra
				} else {
					for k, v := range extra {
						fetched[k] = v
					}
				}
				continue
			}
			snapshot = loaded.snapshot
			outboundsSnapshot = loaded.outboundsSnapshot
			resolvedRules = loaded.resolvedRules
			dropped = loaded.dropped
			dbTags = loaded.dbTags
			keptPorts = loaded.keptPorts
		} else {
			snapshot = c.snapshotInboundsLocked()
			outboundsSnapshot = c.snapshotOutboundsLocked()
			resolvedRules = c.snapshotResolvedRulesLocked()
		}
		break
	}

	renderedBytes, err := BuildConfigFull(c.cfg, snapshot, outboundsSnapshot, resolvedRules)
	if err != nil {
		c.procMu.Unlock()
		c.inboundsMu.Unlock()
		return fmt.Errorf("singbox: render config: %w", err)
	}

	checkCtx, checkCancel := context.WithTimeout(context.Background(), checkConfigTimeout)
	err = c.checkConfigBytes(checkCtx, renderedBytes)
	checkCancel()
	if err != nil {
		c.procMu.Unlock()
		c.inboundsMu.Unlock()
		return err
	}

	if err := writeConfigAtomic(c.cfg.ConfigFilePath, renderedBytes); err != nil {
		c.procMu.Unlock()
		c.inboundsMu.Unlock()
		return err
	}

	runner, err := c.startRunner()
	if err != nil {
		c.procMu.Unlock()
		c.inboundsMu.Unlock()
		return err
	}

	c.mu.Lock()
	c.runner = runner
	c.mu.Unlock()
	log.Infof("singbox: started (pid=%d)", runner.PID())

	readyCtx, readyCancel := context.WithTimeout(context.Background(), readinessTimeout)
	err = waitProcessReady(readyCtx, runner, snapshot)
	readyCancel()
	if err != nil {
		_ = runner.Stop()
		c.mu.Lock()
		c.runner = nil
		c.mu.Unlock()
		c.procMu.Unlock()
		c.inboundsMu.Unlock()
		return fmt.Errorf("singbox: readiness probe: %w", err)
	}

	c.mu.Lock()
	c.lastAppliedConfig = slices.Clone(renderedBytes)
	c.mu.Unlock()

	verCtx, verCancel := context.WithTimeout(context.Background(), versionProbeTimeout)
	ver, verErr := c.probeVersion(verCtx)
	verCancel()
	if verErr != nil {
		log.Warnf("singbox: version probe failed: %v", verErr)
	} else if ver != "" {
		c.mu.Lock()
		c.cachedVersion = ver
		c.mu.Unlock()
		log.Infof("singbox: ready (version=%s)", ver)
	}

	if loaded != nil {
		c.inbounds = loaded.nextInbounds
		c.outbounds = loaded.nextOutbounds
		c.routingRules = loaded.nextRoutingRules
		c.remoteResolved = loaded.nextRemoteResolved
	}

	c.procMu.Unlock()
	c.inboundsMu.Unlock()

	c.cleanupDroppedInbounds(dropped, dbTags, keptPorts)
	return nil
}

// applyConfigLocked validates and applies nextSnapshot when the sing-box process is running.
// prevSnapshot is the exact currently-live inbound slice used for rollback readiness checks
// if restarting onto nextSnapshot fails. When the process is NOT running yet, it still
// validates BuildConfig succeeds. Caller MUST hold c.inboundsMu.
func (c *SingboxContainer) applyConfigLocked(prevSnapshot, nextSnapshot []*SingboxInbound) error {
	return c.applyConfigWithOutboundsLocked(prevSnapshot, nextSnapshot, c.snapshotOutboundsLocked())
}

func (c *SingboxContainer) applyConfigWithOutboundsLocked(prevSnapshot, nextSnapshot []*SingboxInbound, nextOutbounds []contracts.OutboundSpec) error {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return fmt.Errorf("singbox: container is closed")
	}

	newData, err := BuildConfigFull(c.cfg, nextSnapshot, nextOutbounds, c.snapshotResolvedRulesLocked())
	if err != nil {
		return err
	}

	if !c.isProcessRunning() {
		return nil
	}
	return c.applyConfigRunningLocked(newData, prevSnapshot, nextSnapshot)
}

// applyConfigRunningLocked checks newData via sing-box check, backs up the previous
// config, writes newData atomically, restarts sing-box, and waits for readiness.
// On any failure after stopping the old process, restores the previous config and
// restarts the previous process using prevSnapshot. Caller MUST hold c.inboundsMu.
func (c *SingboxContainer) applyConfigRunningLocked(newData []byte, prevSnapshot, nextSnapshot []*SingboxInbound) error {
	c.procMu.Lock()
	defer c.procMu.Unlock()

	c.mu.RLock()
	oldRunner := c.runner
	c.mu.RUnlock()
	if oldRunner == nil || !oldRunner.IsRunning() {
		return nil
	}

	checkCtx, checkCancel := context.WithTimeout(context.Background(), checkConfigTimeout)
	checkErr := c.checkConfigBytes(checkCtx, newData)
	checkCancel()
	if checkErr != nil {
		return checkErr
	}

	prevData, readErr := os.ReadFile(c.cfg.ConfigFilePath)
	if readErr != nil || len(prevData) == 0 {
		prevData = c.getLastAppliedConfig()
	}

	if err := oldRunner.Stop(); err != nil {
		return fmt.Errorf("singbox: stop process before reload: %w", err)
	}
	c.mu.Lock()
	c.runner = nil
	c.mu.Unlock()

	rollback := func(cause error) error {
		if len(prevData) == 0 {
			return cause
		}
		if rbWriteErr := writeConfigAtomic(c.cfg.ConfigFilePath, prevData); rbWriteErr != nil {
			return errors.Join(cause, fmt.Errorf("restore previous config: %w", rbWriteErr))
		}
		rbRunner, rbStartErr := c.startRunner()
		if rbStartErr != nil {
			return errors.Join(cause, fmt.Errorf("restart previous process: %w", rbStartErr))
		}
		rbCtx, rbCancel := context.WithTimeout(context.Background(), readinessTimeout)
		rbReadyErr := waitProcessReady(rbCtx, rbRunner, prevSnapshot)
		rbCancel()
		if rbReadyErr != nil {
			_ = rbRunner.Stop()
			return errors.Join(cause, fmt.Errorf("previous process readiness after rollback: %w", rbReadyErr))
		}
		c.mu.Lock()
		c.runner = rbRunner
		c.lastAppliedConfig = slices.Clone(prevData)
		c.mu.Unlock()
		return cause
	}

	if err := writeConfigAtomic(c.cfg.ConfigFilePath, newData); err != nil {
		return rollback(err)
	}

	newRunner, err := c.startRunner()
	if err != nil {
		return rollback(err)
	}

	readyCtx, readyCancel := context.WithTimeout(context.Background(), readinessTimeout)
	readyErr := waitProcessReady(readyCtx, newRunner, nextSnapshot)
	readyCancel()
	if readyErr != nil {
		_ = newRunner.Stop()
		return rollback(fmt.Errorf("singbox: readiness probe after restart: %w", readyErr))
	}

	c.mu.Lock()
	c.runner = newRunner
	c.lastAppliedConfig = slices.Clone(newData)
	c.mu.Unlock()
	return nil
}

// stopProcess stops the running sing-box process gracefully.
func (c *SingboxContainer) stopProcess() error {
	c.procMu.Lock()
	defer c.procMu.Unlock()

	c.mu.RLock()
	runner := c.runner
	c.mu.RUnlock()
	if runner == nil {
		return nil
	}

	log.Infof("singbox: stopping process, pid=%d", runner.PID())
	if err := runner.Stop(); err != nil {
		return fmt.Errorf("singbox: stop process: %w", err)
	}

	c.mu.Lock()
	if c.runner == runner {
		c.runner = nil
	}
	c.mu.Unlock()

	log.Infof("singbox: stopped")
	return nil
}

func (c *SingboxContainer) restartDeadProcessIfNeeded() {
	if c.isClosed() || c.BaseContainer.State() != container.ContainerStateRunning {
		return
	}
	if c.isProcessRunning() {
		return
	}

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	c.procMu.Lock()
	defer c.procMu.Unlock()

	if c.isClosed() || c.BaseContainer.State() != container.ContainerStateRunning {
		return
	}
	c.mu.RLock()
	r := c.runner
	c.mu.RUnlock()
	if r != nil && r.IsRunning() {
		return
	}

	log.Warnf("singbox: child process is not running while container is Running; restarting")
	snapshot := c.snapshotInboundsLocked()
	data, err := BuildConfigFull(c.cfg, snapshot, c.snapshotOutboundsLocked(), c.snapshotResolvedRulesLocked())
	if err != nil {
		log.Warnf("singbox: reconcile restart render config failed: %v", err)
		return
	}

	checkCtx, checkCancel := context.WithTimeout(context.Background(), checkConfigTimeout)
	err = c.checkConfigBytes(checkCtx, data)
	checkCancel()
	if err != nil {
		log.Warnf("singbox: reconcile restart check config failed: %v", err)
		return
	}

	if err := writeConfigAtomic(c.cfg.ConfigFilePath, data); err != nil {
		log.Warnf("singbox: reconcile restart write config failed: %v", err)
		return
	}

	newRunner, err := c.startRunner()
	if err != nil {
		log.Warnf("singbox: reconcile restart start process failed: %v", err)
		return
	}

	readyCtx, readyCancel := context.WithTimeout(context.Background(), readinessTimeout)
	readyErr := waitProcessReady(readyCtx, newRunner, snapshot)
	readyCancel()
	if readyErr != nil {
		_ = newRunner.Stop()
		log.Warnf("singbox: reconcile restart readiness failed: %v", readyErr)
		return
	}

	c.mu.Lock()
	c.runner = newRunner
	c.lastAppliedConfig = slices.Clone(data)
	c.mu.Unlock()
}
