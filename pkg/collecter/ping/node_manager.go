package ping

import (
	"sync"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
)

// NodeManager manages ping nodes from multiple sources.
type NodeManager interface {
	// LoadFromSources loads nodes from all configured sources.
	LoadFromSources(sources []appconfig.PingNodeSource) error
	// ListByUsage returns nodes that support the given usage type.
	ListByUsage(usage string) []*PingNodeInfo
	// ListAll returns all loaded nodes.
	ListAll() []*PingNodeInfo
	// OnChange registers a callback for node changes (reload).
	OnChange(callback func())
	// Stop stops all reload goroutines.
	Stop()
}

// nodeManagerImpl implements NodeManager.
type nodeManagerImpl struct {
	mu          sync.RWMutex
	gen         uint64
	nodes       map[string]*PingNodeInfo // key: host
	sourceNodes [][]*PingNodeInfo        // per-source snapshots in source order
	stopFuncs   []func()
	callbacks   []func()
}

// NewNodeManager creates a new NodeManager.
func NewNodeManager() NodeManager {
	return &nodeManagerImpl{
		nodes: make(map[string]*PingNodeInfo),
	}
}

// LoadFromSources loads nodes from all configured sources.
func (nm *nodeManagerImpl) LoadFromSources(sources []appconfig.PingNodeSource) error {
	// Extract and stop any prior reloaders outside nm.mu so an in-flight
	// reload callback calling nm.updateSourceNodes cannot deadlock against wg.Wait.
	for {
		nm.mu.Lock()
		oldStops := nm.stopFuncs
		nm.stopFuncs = nil
		if len(oldStops) == 0 {
			break
		}
		nm.mu.Unlock()
		for _, stop := range oldStops {
			stop()
		}
	}
	defer nm.mu.Unlock()

	nm.gen++
	expectedGen := nm.gen

	// Clear existing nodes and allocate per-source slots.
	nm.nodes = make(map[string]*PingNodeInfo)
	nm.sourceNodes = make([][]*PingNodeInfo, len(sources))

	for idx, src := range sources {
		var loader NodeLoader

		switch src.Type {
		case "file":
			if src.Source == "" {
				log.Warn("file loader has empty source, skipping")
				continue
			}
			loader = NewFileLoader(src.Source)
		case "remote":
			if src.Source == "" {
				log.Warn("remote loader has empty source, skipping")
				continue
			}
			loader = NewRemoteLoader(src.Source)
			// Setup reload (defaulting update_interval == 0 to 300s per config docs)
			intervalSec := src.EffectiveUpdateInterval()
			if intervalSec > 0 {
				if rl, ok := loader.(ReloadableLoader); ok {
					sourceIdx := idx
					stop := rl.StartReload(time.Duration(intervalSec)*time.Second, func(nodes []*PingNodeInfo) {
						// Only notify (which triggers cleanupStaleResults) when the
						// node set actually changed; a no-op reload otherwise wiped
						// and rebuilt every node's 100-sample ring buffer each tick.
						if nm.updateSourceNodes(expectedGen, sourceIdx, nodes) {
							nm.notifyChange()
						}
					})
					nm.stopFuncs = append(nm.stopFuncs, stop)
				}
			}
		default:
			log.Warn("unknown node source type", "type", src.Type)
			continue
		}

		nodes, err := loader.Load()
		if err != nil {
			log.Error("load ping nodes failed", "loader", loader.Name(), "err", err)
			continue
		}

		log.Info("loaded ping nodes", "loader", loader.Name(), "count", len(nodes))
		nm.sourceNodes[idx] = nodes

		// Merge nodes (later sources override earlier ones by host)
		for _, node := range nodes {
			if node != nil {
				nm.nodes[node.Host] = node
			}
		}
	}

	// Log statistics by usage type
	nm.logStatsLocked()

	return nil
}

// updateNodes replaces source 0 nodes (kept for single-source callers/tests).
func (nm *nodeManagerImpl) updateNodes(newNodes []*PingNodeInfo) bool {
	nm.mu.Lock()
	gen := nm.gen
	if len(nm.sourceNodes) == 0 {
		nm.sourceNodes = [][]*PingNodeInfo{nil}
	}
	nm.mu.Unlock()
	return nm.updateSourceNodes(gen, 0, newNodes)
}

// updateSourceNodes replaces the nodes snapshot for sourceIdx and rebuilds the
// merged host map across all sources (later sources override earlier ones).
// Reports whether the set of hosts actually changed (add or remove).
func (nm *nodeManagerImpl) updateSourceNodes(expectedGen uint64, sourceIdx int, newNodes []*PingNodeInfo) bool {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	if expectedGen != nm.gen || sourceIdx < 0 || sourceIdx >= len(nm.sourceNodes) {
		return false
	}

	oldHosts := make(map[string]struct{}, len(nm.nodes))
	for host := range nm.nodes {
		oldHosts[host] = struct{}{}
	}

	nm.sourceNodes[sourceIdx] = newNodes
	merged := make(map[string]*PingNodeInfo)
	for _, srcNodes := range nm.sourceNodes {
		for _, node := range srcNodes {
			if node != nil {
				merged[node.Host] = node
			}
		}
	}

	changed := len(oldHosts) != len(merged)
	if !changed {
		for host := range merged {
			if _, existed := oldHosts[host]; !existed {
				changed = true
				break
			}
		}
	}

	nm.nodes = merged

	// Log updated statistics
	nm.logStatsLocked()
	return changed
}

// logStatsLocked logs statistics about loaded nodes by usage type (caller must hold lock).
// For nodes with no explicit usage, they are counted under every known type.
func (nm *nodeManagerImpl) logStatsLocked() {
	// Collect all distinct usage values that appear across nodes.
	knownUsages := make(map[string]struct{})
	for _, node := range nm.nodes {
		if len(node.Usage) == 0 {
			// Default: all — we'll fill these in after discovering all types.
			continue
		}
		for _, u := range node.Usage {
			knownUsages[u] = struct{}{}
		}
	}
	// Ensure the built-in types always appear in the summary even if no node
	// explicitly declares them.
	for _, builtin := range []string{"icmp", "tcp"} {
		knownUsages[builtin] = struct{}{}
	}

	// Count per usage type.
	countByUsage := make(map[string]int, len(knownUsages))
	for u := range knownUsages {
		countByUsage[u] = 0
	}
	for _, node := range nm.nodes {
		for u := range knownUsages {
			if hasUsage(node, u) {
				countByUsage[u]++
			}
		}
	}

	// Build a stable key=value list for the structured log.
	args := []any{"total", len(nm.nodes)}
	for _, u := range []string{"icmp", "tcp"} {
		args = append(args, u, countByUsage[u])
	}
	// Append any extra usage types beyond the two built-ins.
	for u, cnt := range countByUsage {
		if u == "icmp" || u == "tcp" {
			continue
		}
		args = append(args, u, cnt)
	}

	log.Info("ping nodes summary", args...)
}

// hasUsage checks if a node supports the given usage.
func hasUsage(node *PingNodeInfo, usage string) bool {
	if len(node.Usage) == 0 {
		return true // Default: all usages
	}
	for _, u := range node.Usage {
		if u == usage {
			return true
		}
	}
	return false
}

// notifyChange calls all registered callbacks.
func (nm *nodeManagerImpl) notifyChange() {
	nm.mu.RLock()
	callbacks := append([]func(){}, nm.callbacks...)
	nm.mu.RUnlock()

	for _, cb := range callbacks {
		cb()
	}
}

// ListByUsage returns nodes that support the given usage type.
func (nm *nodeManagerImpl) ListByUsage(usage string) []*PingNodeInfo {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	var result []*PingNodeInfo
	for _, node := range nm.nodes {
		if hasUsage(node, usage) {
			result = append(result, node)
		}
	}
	return result
}

// ListAll returns all loaded nodes.
func (nm *nodeManagerImpl) ListAll() []*PingNodeInfo {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	result := make([]*PingNodeInfo, 0, len(nm.nodes))
	for _, node := range nm.nodes {
		result = append(result, node)
	}
	return result
}

// OnChange registers a callback for node changes.
func (nm *nodeManagerImpl) OnChange(callback func()) {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	nm.callbacks = append(nm.callbacks, callback)
}

// Stop stops all reload goroutines.
func (nm *nodeManagerImpl) Stop() {
	nm.mu.Lock()
	stopFuncs := nm.stopFuncs
	nm.stopFuncs = nil
	nm.mu.Unlock()

	for _, stop := range stopFuncs {
		stop()
	}
}
