// Package collecter provides metric collection utilities for v2raymg nodes.
package collecter

import (
	"fmt"
	"log/slog"
	"sync"

	"github.com/alecthomas/kingpin/v2"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"
	prometCollector "github.com/prometheus/node_exporter/collector"
)

// NodeCollector gathers system-level Prometheus metrics via node_exporter.
type NodeCollector struct {
	register *prometheus.Registry
}

var (
	defaultNodeCollector *NodeCollector
	nodeCollectorOnce    sync.Once
	kingpinInitOnce      sync.Once
)

// NewNodeCollector creates a new NodeCollector backed by prometheus node_exporter.
func NewNodeCollector() *NodeCollector {
	// node_exporter registers its collector.* flags and path defaults with kingpin,
	// which only populates default flag values when Parse is called. Parse an empty
	// slice once so defaults apply without reading os.Args or conflicting with cobra.
	kingpinInitOnce.Do(func() {
		if _, err := kingpin.CommandLine.Parse([]string{}); err != nil {
			log.Warn("init node_exporter kingpin defaults failed", "err", err)
		}
	})
	nc, err := prometCollector.NewNodeCollector(slog.Default())
	if err != nil {
		panic(fmt.Sprintf("init node collector fail, err: %v", err))
	}
	reg := prometheus.NewRegistry()
	reg.Register(nc)
	return &NodeCollector{register: reg}
}

// Collect gathers and returns all metric families.
func (nc *NodeCollector) Collect() ([]*io_prometheus_client.MetricFamily, error) {
	return nc.register.Gather()
}

// DefaultNodeCollector returns the package-level singleton NodeCollector.
func DefaultNodeCollector() *NodeCollector {
	nodeCollectorOnce.Do(func() {
		defaultNodeCollector = NewNodeCollector()
	})
	return defaultNodeCollector
}
