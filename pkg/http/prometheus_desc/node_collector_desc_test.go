package prometheusdesc

import (
	"testing"

	"github.com/lureiny/v2raymg/pkg/collecter"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/prometheus/client_golang/prometheus"
	pb "google.golang.org/protobuf/proto"
)

func TestNodeMetricDesc_MultiNodeGatherAndInvalidPayloads(t *testing.T) {
	mfs, err := collecter.DefaultNodeCollector().Collect()
	if err != nil {
		t.Fatalf("DefaultNodeCollector().Collect() failed: %v", err)
	}
	if len(mfs) == 0 {
		t.Fatal("expected non-empty MetricFamily slice from DefaultNodeCollector")
	}

	serialized := make([][]byte, 0, len(mfs))
	for _, mf := range mfs {
		data, err := pb.Marshal(mf)
		if err != nil {
			t.Fatalf("marshal MetricFamily %q: %v", mf.GetName(), err)
		}
		serialized = append(serialized, data)
	}

	desc := NewNodeMetricDesc()
	desc.nodeMetrics = []*proto.NodeMetrics{
		nil,
		{
			Host:              "10.0.0.1",
			Source:            "node-a",
			SerializedMetrics: append(append([][]byte(nil), serialized...), []byte("not-a-valid-protobuf")),
		},
		{
			Host:              "10.0.0.2",
			Source:            "node-b",
			SerializedMetrics: serialized,
		},
	}

	reg := prometheus.NewRegistry()
	if err := reg.Register(desc); err != nil {
		t.Fatalf("register nodeMetricDesc: %v", err)
	}

	gathered, err := reg.Gather()
	if err != nil {
		t.Fatalf("reg.Gather() failed on multi-node node_exporter metrics: %v", err)
	}
	if len(gathered) == 0 {
		t.Fatal("reg.Gather() returned 0 metric families")
	}

	hasNodeMetricWithHostAndSource := func(wantSource, wantHost string) bool {
		for _, mf := range gathered {
			for _, m := range mf.GetMetric() {
				var gotHost, gotSource string
				for _, lp := range m.GetLabel() {
					switch lp.GetName() {
					case "host":
						gotHost = lp.GetValue()
					case "source":
						gotSource = lp.GetValue()
					}
				}
				if gotSource == wantSource && gotHost == wantHost {
					return true
				}
			}
		}
		return false
	}

	if !hasNodeMetricWithHostAndSource("node-a", "10.0.0.1") {
		t.Fatal("missing gathered node metrics labeled with source=node-a, host=10.0.0.1")
	}
	if !hasNodeMetricWithHostAndSource("node-b", "10.0.0.2") {
		t.Fatal("missing gathered node metrics labeled with source=node-b, host=10.0.0.2")
	}

	// Ensure Gather() stays idempotent across repeated scrapes (slice non-aliasing).
	gathered2, err := reg.Gather()
	if err != nil || len(gathered2) == 0 {
		t.Fatalf("second reg.Gather() failed: len=%d err=%v", len(gathered2), err)
	}
}
