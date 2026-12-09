package ping

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	probing "github.com/prometheus-community/pro-bing"
)

// TestBasePingChecker_StopSetsNotRunning covers finding #4: Stop must set
// isRunning to false (it wrongly stored true, making SetPingCheck a one-way
// switch and IsRunning permanently true).
func TestBasePingChecker_StopSetsNotRunning(t *testing.T) {
	bpc := newBasePingChecker()
	bpc.isRunning.Store(true)

	bpc.Stop()

	if bpc.IsRunning() {
		t.Fatal("IsRunning must be false after Stop")
	}
	if bpc.ctx.Err() == nil {
		t.Fatal("context must be cancelled after Stop")
	}
}

// TestIsTimedOut covers finding #1: the loss/timeout comparison must honor the
// configured timeout rather than the package-global pingTimeout.
func TestIsTimedOut(t *testing.T) {
	now := time.Now()
	if !isTimedOut(now.Add(-2*time.Second), now, time.Second) {
		t.Error("a 2s-old packet must be timed out at a 1s timeout")
	}
	if isTimedOut(now.Add(-500*time.Millisecond), now, time.Second) {
		t.Error("a 500ms-old packet must NOT be timed out at a 1s timeout")
	}
	// A larger configured timeout must keep a 2s-old packet alive.
	if isTimedOut(now.Add(-2*time.Second), now, 3*time.Second) {
		t.Error("a 2s-old packet must NOT be timed out at a 3s timeout")
	}
}

// TestNewPingerInfo_StoresConfiguredDurations verifies the configured
// interval/timeout are carried into pingerInfo (they were stored but the loop
// ignored them; this guards the plumbing the loop now reads).
func TestNewPingerInfo_StoresConfiguredDurations(t *testing.T) {
	pi := newPingerInfo(&PingNodeInfo{Host: "1.2.3.4"}, "icmp_ping", 10*time.Second, 3*time.Second)
	if pi.interval != 10*time.Second || pi.timeout != 3*time.Second {
		t.Fatalf("expected interval=10s timeout=3s, got interval=%v timeout=%v", pi.interval, pi.timeout)
	}
}

// TestRunPinger_CapturesError covers finding #3: a pinger Run failure (e.g. no
// CAP_NET_RAW) must be surfaced (logged + marked failed), not swallowed. The run
// seam lets us test this without opening a raw ICMP socket.
func TestRunPinger_CapturesError(t *testing.T) {
	pi := &pingerInfo{
		nodeInfo: &PingNodeInfo{Host: "1.2.3.4", Geo: "cn", ISP: "ct"},
		run:      func() error { return errors.New("operation not permitted") },
	}
	pi.runPinger()
	if !pi.failed.Load() {
		t.Fatal("a Run() error must mark the pinger failed (not be silently swallowed)")
	}
}

func TestRunPinger_NoErrorNotFailed(t *testing.T) {
	pi := &pingerInfo{
		nodeInfo: &PingNodeInfo{Host: "1.2.3.4"},
		run:      func() error { return nil },
	}
	pi.runPinger()
	if pi.failed.Load() {
		t.Fatal("a clean Run() must not mark the pinger failed")
	}
}

func TestNewPinger_DisablesHistoryRecording(t *testing.T) {
	p, err := newPinger("127.0.0.1")
	if err != nil {
		t.Fatalf("newPinger failed: %v", err)
	}
	if p.RecordRtts {
		t.Fatal("newPinger must disable RecordRtts to prevent unbounded slice growth")
	}
	if p.RecordTTLs {
		t.Fatal("newPinger must disable RecordTTLs to prevent unbounded slice growth")
	}
}

func TestConfigurePinger_BoundsCycleAndTimeout(t *testing.T) {
	p, err := newPinger("127.0.0.1")
	if err != nil {
		t.Fatalf("newPinger failed: %v", err)
	}
	p.RecordRtts = true
	p.RecordTTLs = true

	pi := newPingerInfo(&PingNodeInfo{Geo: "us", ISP: "att", Host: "127.0.0.1"}, "icmp_ping", 2*time.Second, 500*time.Millisecond)
	pi.maxPingsPerCycle = 10
	pi.ctx = context.Background()

	sendCh := make(chan *PingPacketInfo, 1)
	recvCh := make(chan *PingPacketInfo, 1)
	pi.configurePinger(p, sendCh, recvCh)

	if p.RecordRtts || p.RecordTTLs {
		t.Fatal("configurePinger must force RecordRtts=false and RecordTTLs=false")
	}
	if p.Count != 10 {
		t.Fatalf("expected Count=10, got %d", p.Count)
	}
	if p.Interval != 2*time.Second {
		t.Fatalf("expected Interval=2s, got %v", p.Interval)
	}
	wantTimeout := 10*2*time.Second + 500*time.Millisecond + time.Second
	if p.Timeout != wantTimeout {
		t.Fatalf("expected Timeout=%v, got %v", wantTimeout, p.Timeout)
	}
}

func TestPingerInfo_StopDoesNotDeadlockWhenCallbacksFire(t *testing.T) {
	ipc := NewIcmpPingChecker()
	defer ipc.Stop()

	// Fill resultChan completely so pingLoop hits send backpressure.
	for len(ipc.resultChan) < cap(ipc.resultChan) {
		ipc.resultChan <- NewPingResult("us", "att", "127.0.0.1", ipc.Name())
	}

	var curPinger *probing.Pinger
	started := make(chan struct{})

	pi := newPingerInfo(&PingNodeInfo{Geo: "us", ISP: "att", Host: "127.0.0.1"}, ipc.Name(), time.Millisecond, 50*time.Millisecond)
	pi.newPingerFn = func(host string) (*probing.Pinger, error) {
		p, err := newPinger(host)
		if err == nil {
			curPinger = p
		}
		return p, err
	}
	pi.run = func() error {
		close(started)
		for i := 0; ; i++ {
			select {
			case <-pi.ctx.Done():
				return nil
			default:
			}
			if curPinger.OnSend != nil {
				curPinger.OnSend(&probing.Packet{Seq: i})
			}
			if curPinger.OnRecv != nil {
				curPinger.OnRecv(&probing.Packet{Seq: i, Rtt: time.Millisecond})
			}
		}
	}

	if err := pi.start(ipc); err != nil {
		t.Fatalf("start failed: %v", err)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mock pinger run to start")
	}

	// Give callbacks a brief moment to saturate sendCh/recvCh and resultChan.
	time.Sleep(20 * time.Millisecond)

	stopped := make(chan struct{})
	go func() {
		pi.stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("pi.stop deadlocked while callbacks and resultChan were backpressured")
	}
}

func TestPingerInfo_RotatesPingerAcrossCycles(t *testing.T) {
	ipc := NewIcmpPingChecker()
	defer ipc.Stop()

	var createCount atomic.Int32
	var runCount atomic.Int32
	rotated := make(chan struct{})

	pi := newPingerInfo(&PingNodeInfo{Geo: "jp", ISP: "ntt", Host: "127.0.0.1"}, ipc.Name(), time.Millisecond, 50*time.Millisecond)
	pi.maxPingsPerCycle = 2
	pi.newPingerFn = func(host string) (*probing.Pinger, error) {
		createCount.Add(1)
		return newPinger(host)
	}
	pi.run = func() error {
		if runCount.Add(1) >= 2 {
			select {
			case <-rotated:
			default:
				close(rotated)
			}
			<-pi.ctx.Done()
		}
		return nil
	}

	if err := pi.start(ipc); err != nil {
		t.Fatalf("start failed: %v", err)
	}

	select {
	case <-rotated:
	case <-time.After(2 * time.Second):
		pi.stop()
		t.Fatalf("expected pinger rotation across cycles, got create=%d run=%d", createCount.Load(), runCount.Load())
	}

	pi.stop()
	if got := createCount.Load(); got < 2 {
		t.Fatalf("expected at least 2 pinger creations across cycles, got %d", got)
	}
}

func TestPingerInfo_FailedRunDoesNotRetryOrLeak(t *testing.T) {
	ipc := NewIcmpPingChecker()
	defer ipc.Stop()

	var createCount atomic.Int32
	var runCount atomic.Int32
	done := make(chan struct{})

	pi := newPingerInfo(&PingNodeInfo{Geo: "us", ISP: "cogent", Host: "127.0.0.1"}, ipc.Name(), time.Millisecond, 50*time.Millisecond)
	pi.newPingerFn = func(host string) (*probing.Pinger, error) {
		createCount.Add(1)
		return newPinger(host)
	}
	pi.run = func() error {
		runCount.Add(1)
		close(done)
		return errors.New("operation not permitted")
	}

	if err := pi.start(ipc); err != nil {
		t.Fatalf("start failed: %v", err)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for failed run")
	}

	pi.wg.Wait()
	if !pi.failed.Load() {
		t.Fatal("expected pingerInfo.failed to be true")
	}
	if runCount.Load() != 1 || createCount.Load() != 1 {
		t.Fatalf("expected single failed attempt without retry, got run=%d create=%d", runCount.Load(), createCount.Load())
	}
	pi.stop()
}

func TestTcpPingerInfo_StopDoesNotDeadlockOnFullResultChan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pi := &tcpPingerInfo{
		nodeInfo: &PingNodeInfo{Geo: "us", ISP: "att", Host: "127.0.0.1", Port: 1},
		interval: time.Millisecond,
		ctx:      ctx,
	}

	// Unbuffered channel with no receiver forces immediate send backpressure.
	ch := make(chan *PingResult)
	pi.wg.Add(1)
	go pi.pingLoop(ch)

	time.Sleep(20 * time.Millisecond)
	cancel()

	stopped := make(chan struct{})
	go func() {
		pi.wg.Wait()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("tcpPingerInfo.pingLoop deadlocked on full result channel during cancel")
	}
}

func TestTcpPingChecker_StartStopAndImmediateSample(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	yamlPath := filepath.Join(t.TempDir(), "nodes.yaml")
	yamlBody := fmt.Sprintf("nodes:\n  - host: 127.0.0.1\n    port: %d\n    geo: us\n    isp: att\n    usage:\n      - tcp\n", port)
	if err := os.WriteFile(yamlPath, []byte(yamlBody), 0600); err != nil {
		t.Fatalf("write yaml failed: %v", err)
	}

	nm := NewNodeManager()
	defer nm.Stop()
	if err := nm.LoadFromSources([]appconfig.PingNodeSource{{Type: "file", Source: yamlPath}}); err != nil {
		t.Fatalf("LoadFromSources failed: %v", err)
	}

	tpc := NewTcpPingChecker()
	tpc.Init(WithNodeManager(nm), WithTCPPingInterval(10), WithTCPPingTimeout(1))

	tpc.Start()
	tpc.Start() // idempotent
	if !tpc.IsRunning() {
		t.Fatal("expected TcpPingChecker to be running after Start")
	}

	// Immediate startup probe must emit without waiting for the 10s interval.
	select {
	case res := <-tpc.GetChan():
		if res.PingChecker != "tcp_ping" {
			t.Fatalf("unexpected PingChecker %q", res.PingChecker)
		}
		if res.GetLatestDelay() < 0 {
			t.Fatalf("expected non-loss TCP sample, got delay=%v", res.GetLatestDelay())
		}
	case <-time.After(2 * time.Second):
		tpc.Stop()
		t.Fatal("timed out waiting for immediate TCP ping sample")
	}

	stopped := make(chan struct{})
	go func() {
		tpc.Stop()
		tpc.Stop() // idempotent
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("TcpPingChecker.Stop timed out")
	}

	if tpc.IsRunning() {
		t.Fatal("expected IsRunning false after Stop")
	}
	if tpc.GetContext().Err() == nil {
		t.Fatal("expected context cancelled after Stop")
	}

	// Start after Stop must remain stopped.
	tpc.Start()
	if tpc.IsRunning() {
		t.Fatal("expected Start after Stop to remain stopped")
	}
}

func TestTcpPingChecker_StopUnstartedSafe(t *testing.T) {
	tpc := NewTcpPingChecker()
	tpc.Stop()
	tpc.Stop()

	if tpc.IsRunning() {
		t.Fatal("unstarted TcpPingChecker must not be running after Stop")
	}
	if tpc.GetContext().Err() == nil {
		t.Fatal("expected context cancelled after Stop")
	}

	tpc.Start()
	if tpc.IsRunning() {
		t.Fatal("Start after Stop on never-started TcpPingChecker must be a no-op")
	}
}

func TestTcpPingerInfo_DialContextCancellationAbortsPromptly(t *testing.T) {
	// 1. Cancelled parent context must immediately abort DialContext without emitting loss samples.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer ln.Close()

	parentCtx, parentCancel := context.WithCancel(context.Background())
	parentCancel()

	ch := make(chan *PingResult, 4)
	pi := newTcpPingerInfo(&PingNodeInfo{
		Geo:  "us",
		ISP:  "att",
		Host: "127.0.0.1",
		Port: int32(ln.Addr().(*net.TCPAddr).Port),
	}, "tcp_ping", 10*time.Second, 5*time.Second)

	if err := pi.start(parentCtx, ch); err != nil {
		t.Fatalf("start failed: %v", err)
	}
	pi.stop()

	if len(ch) != 0 {
		t.Fatalf("expected 0 samples when cancelled before probe, got %d", len(ch))
	}

	// 2. Cancelling an in-flight dial with a long timeout must return promptly via DialContext.
	slowCtx, slowCancel := context.WithCancel(context.Background())
	defer slowCancel()

	piSlow := newTcpPingerInfo(&PingNodeInfo{
		Geo:  "us",
		ISP:  "att",
		Host: "192.0.2.1", // TEST-NET-1
		Port: 81,
	}, "tcp_ping", 10*time.Second, 30*time.Second)

	if err := piSlow.start(slowCtx, ch); err != nil {
		t.Fatalf("start failed: %v", err)
	}
	time.Sleep(20 * time.Millisecond)

	stopped := make(chan struct{})
	go func() {
		piSlow.stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("tcpPingerInfo.stop did not abort 30s dial promptly via DialContext")
	}
}

func TestIcmpPingChecker_StopIdempotentAndWaitsForReconcile(t *testing.T) {
	// Never-started Stop idempotency.
	unstarted := NewIcmpPingChecker()
	unstarted.Stop()
	unstarted.Stop()
	if unstarted.IsRunning() {
		t.Fatal("unstarted IcmpPingChecker must not be running after Stop")
	}
	if unstarted.GetContext().Err() == nil {
		t.Fatal("expected context cancelled after Stop")
	}
	unstarted.Start()
	if unstarted.IsRunning() {
		t.Fatal("Start after Stop must remain stopped")
	}

	// Started Stop waits for reconcile goroutine to finish and is idempotent.
	ipc := NewIcmpPingChecker()
	inReconcile := make(chan struct{})
	releaseReconcile := make(chan struct{})
	var reconcileDone atomic.Bool
	var once sync.Once

	ipc.Init(WithGetNodeFunc(func() []*PingNodeInfo {
		once.Do(func() {
			close(inReconcile)
			<-releaseReconcile
			reconcileDone.Store(true)
		})
		return nil
	}))

	ipc.Start()
	ipc.Start() // idempotent
	if !ipc.IsRunning() {
		t.Fatal("expected IcmpPingChecker to be running after Start")
	}

	select {
	case <-inReconcile:
	case <-time.After(2 * time.Second):
		close(releaseReconcile)
		ipc.Stop()
		t.Fatal("timed out waiting for initial reconcile pass")
	}

	stopReturned := make(chan struct{})
	go func() {
		ipc.Stop()
		close(stopReturned)
	}()

	select {
	case <-stopReturned:
		close(releaseReconcile)
		t.Fatal("Stop returned before active reconcile pass finished")
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseReconcile)

	select {
	case <-stopReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for IcmpPingChecker.Stop")
	}

	if !reconcileDone.Load() {
		t.Fatal("expected reconcile pass to have completed before Stop returned")
	}
	ipc.Stop() // repeated Stop must be safe
	if ipc.IsRunning() {
		t.Fatal("expected IsRunning false after Stop")
	}
}

func TestRemoteLoader_StartReloadCancelsInFlightRequest(t *testing.T) {
	inFlight := make(chan struct{})
	var reqCount atomic.Int32
	var cbCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reqCount.Add(1) == 1 {
			close(inFlight)
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte("nodes: []\n"))
	}))
	defer srv.Close()

	loader := NewRemoteLoader(srv.URL)
	stop := loader.StartReload(10*time.Millisecond, func([]*PingNodeInfo) {
		cbCount.Add(1)
	})
	// Duplicate StartReload while running must return a no-op stop func.
	dupStop := loader.StartReload(10*time.Millisecond, nil)
	dupStop()

	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		stop()
		t.Fatal("timed out waiting for reload tick HTTP request")
	}

	stopped := make(chan struct{})
	go func() {
		stop()
		stop() // idempotent
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("RemoteLoader stop hung during in-flight HTTP reload")
	}

	if cbCount.Load() != 0 {
		t.Fatalf("expected cancelled reload not to invoke onChange, got %d calls", cbCount.Load())
	}
}

func TestNodeManager_StopDuringConcurrentReloadCallbackNoDeadlock(t *testing.T) {
	var reqCount atomic.Int32
	cbEntered := make(chan struct{})
	cbRelease := make(chan struct{})
	var cbOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		if n == 1 {
			_, _ = w.Write([]byte("nodes:\n  - host: 1.1.1.1\n    port: 80\n    geo: us\n    isp: cf\n"))
			return
		}
		_, _ = w.Write([]byte("nodes:\n  - host: 2.2.2.2\n    port: 443\n    geo: jp\n    isp: ntt\n"))
	}))
	defer srv.Close()

	nm := NewNodeManager().(*nodeManagerImpl)
	nm.OnChange(func() {
		cbOnce.Do(func() {
			close(cbEntered)
			<-cbRelease
		})
		// Must not deadlock with Stop() (Stop releases nm.mu before calling stopFuncs).
		_ = nm.ListAll()
	})

	// Initial load via LoadFromSources, then attach a fast-ticking RemoteLoader to exercise
	// Stop() racing with reload callback -> nm.updateNodes() -> nm.notifyChange().
	if err := nm.LoadFromSources([]appconfig.PingNodeSource{{Type: "remote", Source: srv.URL}}); err != nil {
		t.Fatalf("LoadFromSources failed: %v", err)
	}

	rl := NewRemoteLoader(srv.URL)
	stopReload := rl.StartReload(10*time.Millisecond, func(nodes []*PingNodeInfo) {
		if nm.updateNodes(nodes) {
			nm.notifyChange()
		}
	})
	nm.mu.Lock()
	nm.stopFuncs = append(nm.stopFuncs, stopReload)
	nm.mu.Unlock()

	select {
	case <-cbEntered:
	case <-time.After(2 * time.Second):
		close(cbRelease)
		nm.Stop()
		t.Fatal("timed out waiting for reload callback")
	}

	stopDone := make(chan struct{})
	go func() {
		nm.Stop()
		close(stopDone)
	}()

	// Give Stop() a moment to enter wg.Wait() while callback is active, then release callback.
	time.Sleep(20 * time.Millisecond)
	close(cbRelease)

	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("NodeManager.Stop deadlocked with concurrent reload callback")
	}

	// LoadFromSources must also cleanly stop prior reloaders without deadlocking.
	if err := nm.LoadFromSources([]appconfig.PingNodeSource{{Type: "remote", Source: srv.URL, UpdateInterval: 1}}); err != nil {
		t.Fatalf("second LoadFromSources failed: %v", err)
	}
	if err := nm.LoadFromSources([]appconfig.PingNodeSource{{Type: "remote", Source: srv.URL}}); err != nil {
		t.Fatalf("third LoadFromSources failed: %v", err)
	}
	nm.Stop()
}

func TestNodeManager_MultiSourceReloadPreservesOtherSources(t *testing.T) {
	yamlPath := filepath.Join(t.TempDir(), "file_nodes.yaml")
	yamlBody := "nodes:\n  - host: 10.0.0.1\n    port: 80\n    geo: file\n    isp: f1\n  - host: 10.0.0.2\n    port: 80\n    geo: file\n    isp: f2\n"
	if err := os.WriteFile(yamlPath, []byte(yamlBody), 0600); err != nil {
		t.Fatalf("write file yaml: %v", err)
	}

	var reloadMu sync.Mutex
	remoteBody := "nodes:\n  - host: 10.0.0.2\n    port: 443\n    geo: remote\n    isp: r_override\n  - host: 10.0.0.3\n    port: 443\n    geo: remote\n    isp: r3\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reloadMu.Lock()
		body := remoteBody
		reloadMu.Unlock()
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	nm := NewNodeManager().(*nodeManagerImpl)
	defer nm.Stop()

	sources := []appconfig.PingNodeSource{
		{Type: "file", Source: yamlPath},
		{Type: "remote", Source: srv.URL, UpdateInterval: 300},
	}
	if err := nm.LoadFromSources(sources); err != nil {
		t.Fatalf("LoadFromSources: %v", err)
	}

	got := map[string]*PingNodeInfo{}
	for _, n := range nm.ListAll() {
		got[n.Host] = n
	}
	if len(got) != 3 || got["10.0.0.1"].Geo != "file" || got["10.0.0.2"].Geo != "remote" || got["10.0.0.3"].Geo != "remote" {
		t.Fatalf("unexpected initial merged nodes: %+v", got)
	}

	// Remote source reloads: drops 10.0.0.2 and 10.0.0.3, adds 10.0.0.4.
	// File source 10.0.0.1 and 10.0.0.2 MUST remain (10.0.0.2 reverts to file entry).
	newRemote := []*PingNodeInfo{
		{Host: "10.0.0.4", Port: 8443, Geo: "remote", ISP: "r4", Usage: []string{"tcp"}},
	}
	if !nm.updateSourceNodes(nm.gen, 1, newRemote) {
		t.Fatal("expected updateSourceNodes to report changed=true")
	}

	got = map[string]*PingNodeInfo{}
	for _, n := range nm.ListAll() {
		got[n.Host] = n
	}
	if _, ok := got["10.0.0.3"]; ok {
		t.Fatal("removed remote host 10.0.0.3 should have been deleted")
	}
	if got["10.0.0.1"] == nil || got["10.0.0.1"].Geo != "file" {
		t.Fatalf("file source host 10.0.0.1 should be preserved, got %+v", got["10.0.0.1"])
	}
	if got["10.0.0.2"] == nil || got["10.0.0.2"].Geo != "file" {
		t.Fatalf("file source host 10.0.0.2 should be preserved after remote drops override, got %+v", got["10.0.0.2"])
	}
	if got["10.0.0.4"] == nil || got["10.0.0.4"].Geo != "remote" {
		t.Fatalf("new remote host 10.0.0.4 should be present, got %+v", got["10.0.0.4"])
	}
}

func TestNodeManager_RemoteDefaultUpdateInterval(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("nodes:\n  - host: 1.1.1.1\n    port: 80\n"))
	}))
	defer srv.Close()

	nm := NewNodeManager().(*nodeManagerImpl)
	defer nm.Stop()

	// UpdateInterval == 0 must default to 300s and register a reloader.
	if err := nm.LoadFromSources([]appconfig.PingNodeSource{{Type: "remote", Source: srv.URL, UpdateInterval: 0}}); err != nil {
		t.Fatalf("LoadFromSources: %v", err)
	}
	nm.mu.RLock()
	stopCount := len(nm.stopFuncs)
	nm.mu.RUnlock()
	if stopCount != 1 {
		t.Fatalf("expected 1 reloader started for UpdateInterval=0 (default 300s), got %d", stopCount)
	}
}

func TestPingResult_StatsAndNoDeadlock(t *testing.T) {
	// 1. 100% loss must yield MinDelay == 0 (never math.MaxFloat64 / +Inf).
	lossOnly := NewPingResult("cn", "ct", "1.2.3.4", "icmp_ping")
	lossOnly.Update(-2)
	lossOnly.Update(-2)
	if gotMin := lossOnly.GetMin(); gotMin != 0 {
		t.Fatalf("100%% loss GetMin = %v, want 0", gotMin)
	}
	protoLoss := lossOnly.ConvertToProtoPingResult()
	if protoLoss.MinDelay != 0 || math.IsInf(float64(protoLoss.MinDelay), 0) {
		t.Fatalf("100%% loss proto MinDelay = %v, want 0", protoLoss.MinDelay)
	}
	if protoLoss.Loss != 100 {
		t.Fatalf("100%% loss proto Loss = %v, want 100", protoLoss.Loss)
	}

	// 2. StDev must be sqrt(variance), not raw variance.
	// Samples [10, 20, 30] -> mean=20, variance=(100+0+100)/3=66.666..., stdev=sqrt(200/3)≈8.1649658.
	r := NewPingResult("us", "att", "1.2.3.4:80", "tcp_ping")
	r.Update(10)
	r.Update(20)
	r.Update(30)
	wantStDev := math.Sqrt(200.0 / 3.0)
	if got := r.GetStDev(); math.Abs(got-wantStDev) > 1e-6 {
		t.Fatalf("GetStDev = %v, want %v (sqrt of variance)", got, wantStDev)
	}
	protoOK := r.ConvertToProtoPingResult()
	if math.Abs(float64(protoOK.StDevDelay)-wantStDev) > 1e-4 {
		t.Fatalf("proto StDevDelay = %v, want %v", protoOK.StDevDelay, wantStDev)
	}
	if protoOK.MinDelay != 10 || protoOK.MaxDelay != 30 || protoOK.AvgDelay != 20 {
		t.Fatalf("unexpected proto summary: min=%v max=%v avg=%v", protoOK.MinDelay, protoOK.MaxDelay, protoOK.AvgDelay)
	}

	// 3. Concurrent Update + ConvertToProtoPingResult must not deadlock (single RLock).
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			r.Update(float64(i%50 + 1))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			_ = r.ConvertToProtoPingResult()
		}
	}()
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ConvertToProtoPingResult deadlocked with concurrent Update")
	}
}

func TestTcpPingerInfo_IPv6JoinHostPort(t *testing.T) {
	// Format check for IPv6 host (even if IPv6 loopback dial isn't available).
	piFmt := newTcpPingerInfo(&PingNodeInfo{
		Geo:  "jp",
		ISP:  "v6",
		Host: "2001:db8::1",
		Port: 443,
	}, "tcp_ping", time.Second, 50*time.Millisecond)
	resFmt := piFmt.doPing()
	if resFmt.PingIp != "[2001:db8::1]:443" {
		t.Fatalf("expected PingIp [2001:db8::1]:443, got %q", resFmt.PingIp)
	}

	// Live probe over [::1] if supported in the environment.
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	port := int32(ln.Addr().(*net.TCPAddr).Port)
	pi := newTcpPingerInfo(&PingNodeInfo{
		Geo:  "local",
		ISP:  "v6",
		Host: "::1",
		Port: port,
	}, "tcp_ping", time.Second, time.Second)
	res := pi.doPing()
	wantAddr := fmt.Sprintf("[::1]:%d", port)
	if res.PingIp != wantAddr {
		t.Fatalf("expected PingIp %q, got %q", wantAddr, res.PingIp)
	}
	if res.GetLatestDelay() < 0 {
		t.Fatalf("expected successful IPv6 TCP ping, got delay=%v", res.GetLatestDelay())
	}
}
