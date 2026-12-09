package collecter

import (
	"strings"
	"testing"
)

func TestDefaultNodeCollector_CollectsNodeExporterMetrics(t *testing.T) {
	mfs, err := DefaultNodeCollector().Collect()
	if err != nil {
		t.Fatalf("DefaultNodeCollector().Collect() failed: %v", err)
	}
	if len(mfs) == 0 {
		t.Fatal("DefaultNodeCollector().Collect() returned 0 metric families; kingpin defaults may not be initialized")
	}

	var hasScrapeSuccess, hasSystemMetric bool
	for _, mf := range mfs {
		name := mf.GetName()
		if name == "node_scrape_collector_success" && len(mf.GetMetric()) > 0 {
			hasScrapeSuccess = true
		}
		if strings.HasPrefix(name, "node_") && !strings.HasPrefix(name, "node_scrape_") && len(mf.GetMetric()) > 0 {
			hasSystemMetric = true
		}
	}

	if !hasScrapeSuccess {
		t.Fatal("expected node_scrape_collector_success metric family with samples")
	}
	if !hasSystemMetric {
		t.Fatal("expected at least one non-scrape node_* system metric family from node_exporter")
	}
}
