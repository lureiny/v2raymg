package server

import (
	"context"
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockPingCollector struct {
	mu      sync.Mutex
	calls   []string
	results []*proto.PingResult
}

func (m *mockPingCollector) GetPingResults() []*proto.PingResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*proto.PingResult(nil), m.results...)
}

func (m *mockPingCollector) StartPing() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "start")
}

func (m *mockPingCollector) StopPing() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "stop")
}

func (m *mockPingCollector) snapshotCalls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.calls...)
}

func TestEndNodeServer_SetPingCheck(t *testing.T) {
	t.Run("true_calls_StartPing", func(t *testing.T) {
		col := &mockPingCollector{}
		s := &EndNodeServer{pingCollector: col}

		rsp, err := s.SetPingCheck(context.Background(), &proto.SetPingCheckReq{EnablePingCheck: true})
		require.NoError(t, err)
		require.NotNil(t, rsp)
		assert.Equal(t, int32(0), rsp.Code)
		assert.Equal(t, []string{"start"}, col.snapshotCalls())
	})

	t.Run("false_calls_StopPing", func(t *testing.T) {
		col := &mockPingCollector{}
		s := &EndNodeServer{pingCollector: col}

		rsp, err := s.SetPingCheck(context.Background(), &proto.SetPingCheckReq{EnablePingCheck: false})
		require.NoError(t, err)
		require.NotNil(t, rsp)
		assert.Equal(t, int32(0), rsp.Code)
		assert.Equal(t, []string{"stop"}, col.snapshotCalls())
	})

	t.Run("repeated_toggle_sequences", func(t *testing.T) {
		col := &mockPingCollector{}
		s := &EndNodeServer{pingCollector: col}

		sequence := []bool{true, true, false, false, true, false}
		want := []string{"start", "start", "stop", "stop", "start", "stop"}

		for _, enable := range sequence {
			rsp, err := s.SetPingCheck(context.Background(), &proto.SetPingCheckReq{EnablePingCheck: enable})
			require.NoError(t, err)
			require.NotNil(t, rsp)
			assert.Equal(t, int32(0), rsp.Code)
		}
		assert.Equal(t, want, col.snapshotCalls())
	})

	t.Run("nil_ping_collector_does_not_panic", func(t *testing.T) {
		s := &EndNodeServer{}

		require.NotPanics(t, func() {
			rsp, err := s.SetPingCheck(context.Background(), &proto.SetPingCheckReq{EnablePingCheck: true})
			require.NoError(t, err)
			require.NotNil(t, rsp)
			assert.Equal(t, int32(0), rsp.Code)

			rsp, err = s.SetPingCheck(context.Background(), &proto.SetPingCheckReq{EnablePingCheck: false})
			require.NoError(t, err)
			require.NotNil(t, rsp)
			assert.Equal(t, int32(0), rsp.Code)
		})
	})
}

func TestEndNodeServer_GetPingMetric(t *testing.T) {
	t.Run("returns_collector_results", func(t *testing.T) {
		wantResults := []*proto.PingResult{
			{Geo: "HK", Isp: "BGP", PingIp: "1.1.1.1", PingChecker: "tcp_ping", AvgDelay: 12.5, Loss: 0},
		}
		col := &mockPingCollector{results: wantResults}
		s := &EndNodeServer{pingCollector: col}
		s.cfg.ProxyHost = "node.example.com"
		s.cfg.Name = "node-1"

		rsp, err := s.GetPingMetric(context.Background(), &proto.GetPingMetricReq{})
		require.NoError(t, err)
		require.NotNil(t, rsp)
		assert.Equal(t, int32(0), rsp.Code)
		require.NotNil(t, rsp.Metric)
		assert.Equal(t, "node.example.com", rsp.Metric.Host)
		assert.Equal(t, "node-1", rsp.Metric.Source)
		assert.Equal(t, wantResults, rsp.Metric.Results)
	})

	t.Run("nil_ping_collector_returns_empty_results", func(t *testing.T) {
		s := &EndNodeServer{}
		rsp, err := s.GetPingMetric(context.Background(), &proto.GetPingMetricReq{})
		require.NoError(t, err)
		require.NotNil(t, rsp)
		assert.Equal(t, int32(0), rsp.Code)
		require.NotNil(t, rsp.Metric)
		assert.Empty(t, rsp.Metric.Results)
	})
}
