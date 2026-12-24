//go:build integration

package systemtest

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/proxy"

	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/mihomo"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/xray"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

const (
	bwKiB            = int64(1024)
	bwTolLow         = 0.65
	bwTolHigh        = 1.35
	bwWarmup         = 1000 * time.Millisecond
	bwMeasureWindow  = 2000 * time.Millisecond
	bwSS2022Method   = "2022-blake3-aes-256-gcm"
	bwChunkSizeBytes = 4 * 1024
)

type bwLimitRow struct {
	Scope       string
	TargetKey   string
	UploadBps   int64
	DownloadBps int64
}

// readBandwidthLimitsSQLite reads all rows from the bandwidth_limits table keyed by "<scope>:<target_key>".
func readBandwidthLimitsSQLite(t *testing.T, dbPath string) map[string]bwLimitRow {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	defer db.Close()

	rows, err := db.Query(`SELECT scope, target_key, upload_bps, download_bps FROM bandwidth_limits`)
	if err != nil {
		t.Fatalf("query bandwidth_limits in %s: %v", dbPath, err)
	}
	defer rows.Close()

	out := map[string]bwLimitRow{}
	for rows.Next() {
		var r bwLimitRow
		if err := rows.Scan(&r.Scope, &r.TargetKey, &r.UploadBps, &r.DownloadBps); err != nil {
			t.Fatalf("scan bandwidth_limits: %v", err)
		}
		out[r.Scope+":"+r.TargetKey] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate bandwidth_limits: %v", err)
	}
	return out
}

// bwTrafficServer is a local loopback HTTP server providing:
//   - GET /download: streams infinite 32 KiB chunks until client disconnects.
//   - POST /upload/<label>: drains request body and counts received bytes globally and per label.
type bwTrafficServer struct {
	srv         *httptest.Server
	chunk       []byte
	totalUpload atomic.Int64

	mu       sync.Mutex
	byLabel  map[string]*atomic.Int64
	lastErrs atomic.Int64
}

func newBWTrafficServer(t *testing.T) *bwTrafficServer {
	t.Helper()
	s := &bwTrafficServer{
		chunk:   make([]byte, bwChunkSizeBytes),
		byLabel: map[string]*atomic.Int64{},
	}
	for i := range s.chunk {
		s.chunk[i] = byte('A' + (i % 26))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/download", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		flusher, hasFlusher := w.(http.Flusher)
		if hasFlusher {
			flusher.Flush()
		}
		for {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			if _, err := w.Write(s.chunk); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/upload/", func(w http.ResponseWriter, r *http.Request) {
		label := strings.TrimPrefix(r.URL.Path, "/upload/")
		cnt := s.uploadCounter(label)
		buf := make([]byte, bwChunkSizeBytes)
		for {
			n, err := r.Body.Read(buf)
			if n > 0 {
				cnt.Add(int64(n))
				s.totalUpload.Add(int64(n))
			}
			if err != nil {
				if err != io.EOF {
					s.lastErrs.Add(1)
				}
				break
			}
		}
		w.WriteHeader(http.StatusOK)
	})

	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *bwTrafficServer) uploadCounter(label string) *atomic.Int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.byLabel[label]
	if !ok {
		c = &atomic.Int64{}
		s.byLabel[label] = c
	}
	return c
}

func (s *bwTrafficServer) DownloadURL() string {
	return s.srv.URL + "/download"
}

func (s *bwTrafficServer) UploadURL(label string) string {
	return s.srv.URL + "/upload/" + url.PathEscape(label)
}

func bwHTTPClientViaSocks5(t *testing.T, socksAddr string) *http.Client {
	t.Helper()
	dialer, err := proxy.SOCKS5("tcp", socksAddr, nil, proxy.Direct)
	require.NoError(t, err)
	tr := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.Dial(network, addr)
		},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func makeSS2022URI(host string, port uint32, method, password, tag string) string {
	userinfo := base64.RawURLEncoding.EncodeToString([]byte(method + ":" + password))
	return fmt.Sprintf("ss://%s@%s:%d#%s", userinfo, host, port, url.QueryEscape(tag))
}

type bwDownloadStream struct {
	cancel context.CancelFunc
	bytes  atomic.Int64
	done   chan struct{}
	errMu  sync.Mutex
	err    error
}

func startBWDownloadStream(t *testing.T, client *http.Client, targetURL string) *bwDownloadStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	require.NoError(t, err)
	req.Close = true

	st := &bwDownloadStream{
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go func() {
		defer close(st.done)
		resp, err := client.Do(req)
		if err != nil {
			st.errMu.Lock()
			st.err = err
			st.errMu.Unlock()
			return
		}
		defer resp.Body.Close()
		buf := make([]byte, bwChunkSizeBytes)
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				st.bytes.Add(int64(n))
			}
			if err != nil {
				st.errMu.Lock()
				st.err = err
				st.errMu.Unlock()
				return
			}
		}
	}()
	t.Cleanup(st.Close)

	// Wait until first bytes flow so handshake latency does not skew warmup/window.
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if st.bytes.Load() > 0 {
			return st
		}
		select {
		case <-st.done:
			st.errMu.Lock()
			err := st.err
			st.errMu.Unlock()
			t.Fatalf("download stream ended before first byte: %v", err)
		default:
			time.Sleep(15 * time.Millisecond)
		}
	}
	t.Fatalf("download stream timed out waiting for first byte from %s", targetURL)
	return nil
}

func (s *bwDownloadStream) Close() {
	s.cancel()
	<-s.done
}

type bwInfiniteReader struct {
	chunk    []byte
	stop     chan struct{}
	sent     atomic.Int64
	srvCnt   *atomic.Int64
	srvBase  int64
	inFlight int64
}

func (r *bwInfiniteReader) Read(p []byte) (int, error) {
	for {
		select {
		case <-r.stop:
			return 0, io.EOF
		default:
		}
		if r.inFlight > 0 && r.srvCnt != nil {
			acked := r.srvCnt.Load() - r.srvBase
			if r.sent.Load()-acked >= r.inFlight {
				time.Sleep(5 * time.Millisecond)
				continue
			}
		}
		break
	}
	n := len(p)
	if n > len(r.chunk) {
		n = len(r.chunk)
	}
	copy(p[:n], r.chunk[:n])
	r.sent.Add(int64(n))
	return n, nil
}

type bwUploadStream struct {
	label  string
	srvCnt *atomic.Int64
	stop   chan struct{}
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	errMu  sync.Mutex
	err    error
}

func startBWUploadStream(t *testing.T, client *http.Client, srv *bwTrafficServer, label string) *bwUploadStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stop := make(chan struct{})
	cnt := srv.uploadCounter(label)
	before := cnt.Load()
	reader := &bwInfiniteReader{
		chunk:    srv.chunk,
		stop:     stop,
		srvCnt:   cnt,
		srvBase:  before,
		inFlight: 64 * 1024,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.UploadURL(label), reader)
	require.NoError(t, err)
	req.ContentLength = -1
	req.Close = true
	st := &bwUploadStream{
		label:  label,
		srvCnt: cnt,
		stop:   stop,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go func() {
		defer close(st.done)
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			st.errMu.Lock()
			st.err = err
			st.errMu.Unlock()
		}
	}()
	t.Cleanup(st.Close)

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if cnt.Load() > before {
			return st
		}
		select {
		case <-st.done:
			st.errMu.Lock()
			err := st.err
			st.errMu.Unlock()
			t.Fatalf("upload stream %q ended before server received first byte: %v", label, err)
		default:
			time.Sleep(15 * time.Millisecond)
		}
	}
	t.Fatalf("upload stream %q timed out waiting for server to receive first byte", label)
	return nil
}

func (s *bwUploadStream) Close() {
	s.once.Do(func() {
		close(s.stop)
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			s.cancel()
			<-s.done
		}
	})
}

func measureCountersBps(warmup, window time.Duration, counters ...*atomic.Int64) ([]float64, float64) {
	time.Sleep(warmup)
	starts := make([]int64, len(counters))
	for i, c := range counters {
		starts[i] = c.Load()
	}
	t0 := time.Now()
	time.Sleep(window)
	elapsed := time.Since(t0).Seconds()

	rates := make([]float64, len(counters))
	var sum float64
	for i, c := range counters {
		rate := float64(c.Load()-starts[i]) / elapsed
		rates[i] = rate
		sum += rate
	}
	return rates, sum
}

func assertRateInBand(t *testing.T, label string, gotBps float64, capBps int64) {
	t.Helper()
	lo := float64(capBps) * bwTolLow
	hi := float64(capBps) * bwTolHigh
	t.Logf("[bw] %s: measured=%.1f KiB/s (%.0f B/s), cap=%.1f KiB/s (ratio=%.2fx, band=[%.2fx, %.2fx])",
		label, gotBps/1024, gotBps, float64(capBps)/1024, gotBps/float64(capBps), bwTolLow, bwTolHigh)
	if gotBps < lo || gotBps > hi {
		t.Fatalf("%s throughput %.1f KiB/s outside [%.1f, %.1f] KiB/s (cap %.1f KiB/s, ratio %.2fx)",
			label, gotBps/1024, lo/1024, hi/1024, float64(capBps)/1024, gotBps/float64(capBps))
	}
}

func clearAllLimits(t *testing.T, fm *forward.DefaultForwardManager, users []string, inbounds []struct {
	ct  contracts.ContainerType
	tag string
}) {
	t.Helper()
	require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthUpload, 0))
	require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthDownload, 0))
	for _, u := range users {
		require.NoError(t, fm.SetUserBandwidthLimit(u, forward.BandwidthUpload, 0))
		require.NoError(t, fm.SetUserBandwidthLimit(u, forward.BandwidthDownload, 0))
	}
	for _, ib := range inbounds {
		require.NoError(t, fm.SetInboundBandwidthLimit(ib.ct, ib.tag, forward.BandwidthUpload, 0))
		require.NoError(t, fm.SetInboundBandwidthLimit(ib.ct, ib.tag, forward.BandwidthDownload, 0))
	}
}

func replayPersistedBandwidthLimits(t *testing.T, bwStore store.BandwidthLimitStore, ctrl forward.ScopeBandwidthController) {
	t.Helper()
	records, err := bwStore.List("")
	require.NoError(t, err)
	for _, rec := range records {
		switch rec.Scope {
		case store.BandwidthScopeNode:
			require.NoError(t, ctrl.SetNodeBandwidthLimit(forward.BandwidthUpload, rec.UploadBps))
			require.NoError(t, ctrl.SetNodeBandwidthLimit(forward.BandwidthDownload, rec.DownloadBps))
		case store.BandwidthScopeInbound:
			rawCT, rawTag, ok := strings.Cut(rec.TargetKey, ":")
			require.True(t, ok, "malformed inbound key %q", rec.TargetKey)
			ct := contracts.NormalizeContainerType(rawCT)
			require.NoError(t, ctrl.SetInboundBandwidthLimit(ct, rawTag, forward.BandwidthUpload, rec.UploadBps))
			require.NoError(t, ctrl.SetInboundBandwidthLimit(ct, rawTag, forward.BandwidthDownload, rec.DownloadBps))
		}
	}
}

func bwMkdir(t *testing.T, dir string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	return dir
}

func waitFMIdle(t *testing.T, fm *forward.DefaultForwardManager, ruleKeys ...string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		busy := false
		for _, k := range ruleKeys {
			tr, err := fm.GetTraffic(k, false)
			if err == nil && tr != nil && tr.ActiveConnections > 0 {
				busy = true
				break
			}
		}
		if !busy {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, k := range ruleKeys {
		if tr, err := fm.GetTraffic(k, false); err == nil && tr != nil && tr.ActiveConnections > 0 {
			t.Fatalf("forward rule %q still has %d active connection(s) after stream close", k, tr.ActiveConnections)
		}
	}
}

func waitUserFwdPort(t *testing.T, um *usermanager.UserManager, user string, backendPort uint32) uint32 {
	t.Helper()
	var fwdPort uint32
	eventually(t, fmt.Sprintf("forward port for %s->%d", user, backendPort), 10*time.Second, func() bool {
		var ok bool
		fwdPort, ok = um.GetUserPortByDst(user, backendPort)
		return ok && fwdPort != 0
	})
	return fwdPort
}

func TestBandwidthLimit_Xray_ThreeTierCombo(t *testing.T) {
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	ctx := context.Background()
	tmpDir := t.TempDir()
	srv := newBWTrafficServer(t)

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   26000,
		MaxPort:   26299,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	sm, err := store.NewStoreManager(filepath.Join(tmpDir, "xray-bw.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "xray-bw-node")
	require.NoError(t, err)

	grpcPort, err := freeTCPPort()
	require.NoError(t, err)
	cfgPath := filepath.Join(tmpDir, "xray.json")
	writeChainXrayInitConfig(t, cfgPath, grpcPort)

	cm := container.NewContainerMgr(sm, container.BuildOptions{
		UserManager: um,
		PortClaimer: fm,
	})
	require.NoError(t, cm.LoadFromConfig(container.ContainerMgrConfig{
		Containers: []container.ContainerEntry{
			{
				Type:    contracts.ContainerXray,
				Enabled: true,
				Config: map[string]any{
					"binary_path":   xrayBin,
					"config_file":   cfgPath,
					"grpc_port":     grpcPort,
					"auto_download": false,
				},
			},
		},
	}))
	require.NoError(t, cm.StartAll(ctx))
	t.Cleanup(func() { _ = cm.StopAll() })
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", grpcPort), 10*time.Second))

	xrayCont, ok := cm.Get(contracts.ContainerXray)
	require.True(t, ok)

	const (
		inb1Tag = "bw-xray-inb-1"
		inb2Tag = "bw-xray-inb-2"
	)
	inb1Port, err := freeTCPPort()
	require.NoError(t, err)
	inb2Port, err := freeTCPPort()
	require.NoError(t, err)
	inb1Key := randBase64Key(32)
	inb2Key := randBase64Key(32)

	require.NoError(t, xrayCont.FastAddInbound(inb1Tag, map[string]any{
		"protocol": "shadowsocks",
		"method":   bwSS2022Method,
		"password": inb1Key,
		"port":     inb1Port,
		"security": "none",
	}))
	require.NoError(t, xrayCont.FastAddInbound(inb2Tag, map[string]any{
		"protocol": "shadowsocks",
		"method":   bwSS2022Method,
		"password": inb2Key,
		"port":     inb2Port,
		"security": "none",
	}))
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", inb1Port), 10*time.Second))
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", inb2Port), 10*time.Second))

	require.NoError(t, um.AddUser(usermanager.AddUserRequest{Username: "bw-u1", Password: "bw-u1-password"}))
	require.NoError(t, um.AddUser(usermanager.AddUserRequest{Username: "bw-u2", Password: "bw-u2-password"}))

	u1Inb1Fwd := waitUserFwdPort(t, um, "bw-u1", uint32(inb1Port))
	u2Inb1Fwd := waitUserFwdPort(t, um, "bw-u2", uint32(inb1Port))
	u2Inb2Fwd := waitUserFwdPort(t, um, "bw-u2", uint32(inb2Port))

	cU1Inb1 := bwHTTPClientViaSocks5(t, spawnXraySSClient(t, bwMkdir(t, filepath.Join(tmpDir, "c-u1-1")), xrayBin, makeSS2022URI("127.0.0.1", u1Inb1Fwd, bwSS2022Method, inb1Key, "u1-1")))
	cU2Inb1 := bwHTTPClientViaSocks5(t, spawnXraySSClient(t, bwMkdir(t, filepath.Join(tmpDir, "c-u2-1")), xrayBin, makeSS2022URI("127.0.0.1", u2Inb1Fwd, bwSS2022Method, inb1Key, "u2-1")))
	cU2Inb2 := bwHTTPClientViaSocks5(t, spawnXraySSClient(t, bwMkdir(t, filepath.Join(tmpDir, "c-u2-2")), xrayBin, makeSS2022URI("127.0.0.1", u2Inb2Fwd, bwSS2022Method, inb2Key, "u2-2")))

	allUsers := []string{"bw-u1", "bw-u2"}
	allInbs := []struct {
		ct  contracts.ContainerType
		tag string
	}{
		{contracts.ContainerXray, inb1Tag},
		{contracts.ContainerXray, inb2Tag},
	}
	allRuleKeys := []string{
		fmt.Sprintf("xray:%s:bw-u1", inb1Tag),
		fmt.Sprintf("xray:%s:bw-u2", inb1Tag),
		fmt.Sprintf("xray:%s:bw-u2", inb2Tag),
	}

	t.Run("user_lt_inbound_lt_node", func(t *testing.T) {
		clearAllLimits(t, fm, allUsers, allInbs)
		require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthUpload, 1024*bwKiB))
		require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthDownload, 1024*bwKiB))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthUpload, 512*bwKiB))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload, 512*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u1", forward.BandwidthUpload, 128*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u1", forward.BandwidthDownload, 128*bwKiB))

		dl := startBWDownloadStream(t, cU1Inb1, srv.DownloadURL())
		_, dlSum := measureCountersBps(bwWarmup, bwMeasureWindow, &dl.bytes)
		dl.Close()
		waitFMIdle(t, fm, allRuleKeys...)
		assertRateInBand(t, "u<inb<node download", dlSum, 128*bwKiB)

		ul := startBWUploadStream(t, cU1Inb1, srv, "xray-u-lt-i-lt-n")
		_, ulSum := measureCountersBps(bwWarmup, bwMeasureWindow, ul.srvCnt)
		ul.Close()
		waitFMIdle(t, fm, allRuleKeys...)
		assertRateInBand(t, "u<inb<node upload", ulSum, 128*bwKiB)
	})

	t.Run("inbound_lt_user_lt_node", func(t *testing.T) {
		clearAllLimits(t, fm, allUsers, allInbs)
		require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthUpload, 1024*bwKiB))
		require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthDownload, 1024*bwKiB))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthUpload, 256*bwKiB))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload, 256*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u1", forward.BandwidthUpload, 768*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u1", forward.BandwidthDownload, 768*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u2", forward.BandwidthUpload, 768*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u2", forward.BandwidthDownload, 768*bwKiB))

		dl1 := startBWDownloadStream(t, cU1Inb1, srv.DownloadURL())
		dl2 := startBWDownloadStream(t, cU2Inb1, srv.DownloadURL())
		dlRates, dlSum := measureCountersBps(bwWarmup, bwMeasureWindow, &dl1.bytes, &dl2.bytes)
		dl1.Close()
		dl2.Close()
		waitFMIdle(t, fm, allRuleKeys...)
		t.Logf("[bw] inb<u<node split download: u1=%.1f KiB/s, u2=%.1f KiB/s", dlRates[0]/1024, dlRates[1]/1024)
		assertRateInBand(t, "inb<u<node agg download", dlSum, 256*bwKiB)
		require.Greater(t, dlRates[0], float64(24*bwKiB), "u1 starved on shared inbound download")
		require.Greater(t, dlRates[1], float64(24*bwKiB), "u2 starved on shared inbound download")

		ul1 := startBWUploadStream(t, cU1Inb1, srv, "xray-i-lt-u-lt-n-u1")
		ul2 := startBWUploadStream(t, cU2Inb1, srv, "xray-i-lt-u-lt-n-u2")
		ulRates, ulSum := measureCountersBps(bwWarmup, bwMeasureWindow, ul1.srvCnt, ul2.srvCnt)
		ul1.Close()
		ul2.Close()
		waitFMIdle(t, fm, allRuleKeys...)
		t.Logf("[bw] inb<u<node split upload: u1=%.1f KiB/s, u2=%.1f KiB/s", ulRates[0]/1024, ulRates[1]/1024)
		assertRateInBand(t, "inb<u<node agg upload", ulSum, 256*bwKiB)
		require.Greater(t, ulRates[0], float64(24*bwKiB), "u1 starved on shared inbound upload")
		require.Greater(t, ulRates[1], float64(24*bwKiB), "u2 starved on shared inbound upload")
	})

	t.Run("node_lt_inbound_lt_user", func(t *testing.T) {
		clearAllLimits(t, fm, allUsers, allInbs)
		require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthUpload, 256*bwKiB))
		require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthDownload, 256*bwKiB))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthUpload, 768*bwKiB))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload, 768*bwKiB))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb2Tag, forward.BandwidthUpload, 768*bwKiB))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb2Tag, forward.BandwidthDownload, 768*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u1", forward.BandwidthUpload, 1024*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u1", forward.BandwidthDownload, 1024*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u2", forward.BandwidthUpload, 1024*bwKiB))
		require.NoError(t, fm.SetUserBandwidthLimit("bw-u2", forward.BandwidthDownload, 1024*bwKiB))

		dl1 := startBWDownloadStream(t, cU1Inb1, srv.DownloadURL())
		dl2 := startBWDownloadStream(t, cU2Inb2, srv.DownloadURL())
		dlRates, dlSum := measureCountersBps(bwWarmup, bwMeasureWindow, &dl1.bytes, &dl2.bytes)
		dl1.Close()
		dl2.Close()
		waitFMIdle(t, fm, allRuleKeys...)
		t.Logf("[bw] node<inb<u split download: inb1=%.1f KiB/s, inb2=%.1f KiB/s", dlRates[0]/1024, dlRates[1]/1024)
		assertRateInBand(t, "node<inb<u agg download", dlSum, 256*bwKiB)
		require.Greater(t, dlRates[0], float64(24*bwKiB), "inb1 starved on shared node download")
		require.Greater(t, dlRates[1], float64(24*bwKiB), "inb2 starved on shared node download")

		ul1 := startBWUploadStream(t, cU1Inb1, srv, "xray-n-lt-i-lt-u-1")
		ul2 := startBWUploadStream(t, cU2Inb2, srv, "xray-n-lt-i-lt-u-2")
		ulRates, ulSum := measureCountersBps(bwWarmup, bwMeasureWindow, ul1.srvCnt, ul2.srvCnt)
		ul1.Close()
		ul2.Close()
		waitFMIdle(t, fm, allRuleKeys...)
		t.Logf("[bw] node<inb<u split upload: inb1=%.1f KiB/s, inb2=%.1f KiB/s", ulRates[0]/1024, ulRates[1]/1024)
		assertRateInBand(t, "node<inb<u agg upload", ulSum, 256*bwKiB)
		require.Greater(t, ulRates[0], float64(24*bwKiB), "inb1 starved on shared node upload")
		require.Greater(t, ulRates[1], float64(24*bwKiB), "inb2 starved on shared node upload")
	})

	t.Run("directional_independence", func(t *testing.T) {
		clearAllLimits(t, fm, allUsers, allInbs)
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthUpload, 128*bwKiB))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload, 512*bwKiB))

		dl := startBWDownloadStream(t, cU1Inb1, srv.DownloadURL())
		ul := startBWUploadStream(t, cU1Inb1, srv, "xray-asymmetric-ul")
		rates, _ := measureCountersBps(bwWarmup, bwMeasureWindow, &dl.bytes, ul.srvCnt)
		dl.Close()
		ul.Close()
		waitFMIdle(t, fm, allRuleKeys...)
		assertRateInBand(t, "asymmetric download", rates[0], 512*bwKiB)
		assertRateInBand(t, "asymmetric upload", rates[1], 128*bwKiB)
	})

	t.Run("hot_update_live_connection", func(t *testing.T) {
		clearAllLimits(t, fm, allUsers, allInbs)
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload, 512*bwKiB))

		dl := startBWDownloadStream(t, cU1Inb1, srv.DownloadURL())
		defer func() {
			dl.Close()
			waitFMIdle(t, fm, allRuleKeys...)
		}()

		_, r1 := measureCountersBps(bwWarmup, bwMeasureWindow, &dl.bytes)
		assertRateInBand(t, "live stage1 512KiB/s", r1, 512*bwKiB)

		// Tighten mid-stream without reconnecting.
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload, 128*bwKiB))
		_, r2 := measureCountersBps(bwWarmup, bwMeasureWindow, &dl.bytes)
		assertRateInBand(t, "live stage2 tightened 128KiB/s", r2, 128*bwKiB)

		// Release mid-stream without reconnecting.
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload, 0))
		_, r3 := measureCountersBps(300*time.Millisecond, 1000*time.Millisecond, &dl.bytes)
		t.Logf("[bw] live stage3 released: measured=%.1f KiB/s", r3/1024)
		require.Greater(t, r3, float64(3*128*bwKiB), "expected released live stream > 384 KiB/s")
	})

	t.Run("disable_enable_preserves_limits", func(t *testing.T) {
		clearAllLimits(t, fm, allUsers, allInbs)
		const (
			persistUp   = 256 * bwKiB
			persistDown = 128 * bwKiB
		)
		key := forward.InboundBandwidthKey(contracts.ContainerXray, inb1Tag)
		require.NoError(t, sm.BandwidthLimitStore().Upsert(&store.BandwidthLimitRecord{
			Scope:       store.BandwidthScopeInbound,
			TargetKey:   key,
			UploadBps:   persistUp,
			DownloadBps: persistDown,
		}))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthUpload, persistUp))
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload, persistDown))

		_, err := cm.DisableContainer(ctx, string(contracts.ContainerXray))
		require.NoError(t, err)
		require.Nil(t, fm.GetRule(fmt.Sprintf("xray:%s:bw-u1", inb1Tag)), "active forward rule must be suspended on disable")

		rec, err := sm.BandwidthLimitStore().Get(store.BandwidthScopeInbound, key)
		require.NoError(t, err)
		require.NotNil(t, rec)
		require.Equal(t, persistUp, rec.UploadBps)
		require.Equal(t, persistDown, rec.DownloadBps)

		if gotDown, set := fm.GetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload); !set || gotDown != persistDown {
			t.Fatalf("live controller lost inbound limit during DisableContainer: (%d, %v)", gotDown, set)
		}

		// Re-enable container and verify persisted limit still throttles traffic without re-calling SetInboundBandwidthLimit.
		_, err = cm.EnableContainer(ctx, string(contracts.ContainerXray), nil)
		require.NoError(t, err)
		require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", grpcPort), 10*time.Second))
		require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", inb1Port), 10*time.Second))

		restoredFwd := waitUserFwdPort(t, um, "bw-u1", uint32(inb1Port))
		cRestored := bwHTTPClientViaSocks5(t, spawnXraySSClient(t, bwMkdir(t, filepath.Join(tmpDir, "c-restored")), xrayBin, makeSS2022URI("127.0.0.1", restoredFwd, bwSS2022Method, inb1Key, "restored")))
		dl := startBWDownloadStream(t, cRestored, srv.DownloadURL())
		_, rate := measureCountersBps(bwWarmup, bwMeasureWindow, &dl.bytes)
		dl.Close()
		assertRateInBand(t, "post disable/enable download", rate, persistDown)

		// Fresh ForwardManager boot replay check against SQLite bandwidth_limits.
		fmBoot, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{MinPort: 27000, MaxPort: 27099})
		require.NoError(t, err)
		t.Cleanup(func() { _ = fmBoot.Close() })
		replayPersistedBandwidthLimits(t, sm.BandwidthLimitStore(), fmBoot)
		gotUp, okUp := fmBoot.GetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthUpload)
		gotDown, okDown := fmBoot.GetInboundBandwidthLimit(contracts.ContainerXray, inb1Tag, forward.BandwidthDownload)
		require.True(t, okUp && okDown)
		require.Equal(t, persistUp, gotUp)
		require.Equal(t, persistDown, gotDown)
	})

	t.Run("delete_inbound_cleans_sqlite_row", func(t *testing.T) {
		e2eDir := t.TempDir()
		c := startE2ECluster(t, e2eDir, clusterOpts{
			HeartbeatIntervalSec: 1,
			XrayBin:              xrayBin,
			MihomoBin:            resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo"),
			HystBin:              createStubContainerBin(t, e2eDir, "stub-hysteria"),
			SnellBin:             createStubContainerBin(t, e2eDir, "stub-snell"),
		})
		node := c.addEndNode(t)
		const delTag = "bw-del-clean"
		// Wait until xray gRPC API is listening; retry during startup connection refused.
		var code int
		var body []byte
		var reqErr error
		eventually(t, "POST /api/inbound/fast bw-del-clean (wait for xray gRPC ready)", 15*time.Second, func() bool {
			code, body, reqErr = node.apiPost("/api/inbound/fast", map[string]any{
				"target":       node.name,
				"container":    "xray",
				"tag":          delTag,
				"protocol":     "ss",
				"method":       bwSS2022Method,
				"security":     "none",
				"upload_bps":   300000,
				"download_bps": 500000,
			})
			return reqErr == nil && code == http.StatusOK
		})
		requireOK(t, "POST /api/inbound/fast bw-del-clean", code, body, reqErr)

		rows := readBandwidthLimitsSQLite(t, crNodeDBPath(node))
		row, exists := rows["inbound:xray:"+delTag]
		require.True(t, exists, "expected SQLite bandwidth_limits row after fast_add")
		require.Equal(t, int64(300000), row.UploadBps)
		require.Equal(t, int64(500000), row.DownloadBps)

		code, body, err = node.apiDelete("/api/inbounds", map[string]any{
			"target":    node.name,
			"container": "xray",
			"name":      delTag,
		})
		requireOK(t, "DELETE /api/inbounds bw-del-clean", code, body, err)

		rowsAfter := readBandwidthLimitsSQLite(t, crNodeDBPath(node))
		_, stillExists := rowsAfter["inbound:xray:"+delTag]
		require.False(t, stillExists, "expected SQLite bandwidth_limits row removed on inbound deletion")
	})
}

func TestBandwidthLimit_CrossContainer_XrayAndMihomo_NodeCap(t *testing.T) {
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")
	tmpDir := t.TempDir()
	srv := newBWTrafficServer(t)

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   26300,
		MaxPort:   26599,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	sm, err := store.NewStoreManager(filepath.Join(tmpDir, "cross-bw.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "cross-bw-node")
	require.NoError(t, err)

	xrayGRPC, err := freeTCPPort()
	require.NoError(t, err)
	xrayCfg := filepath.Join(tmpDir, "xray.json")
	writeChainXrayInitConfig(t, xrayCfg, xrayGRPC)
	xrayCont, err := xray.NewExecutor(xray.ExecutorConfig{
		BinaryPath:        xrayBin,
		ConfigFilePath:    xrayCfg,
		GRPCAPIAddress:    fmt.Sprintf("127.0.0.1:%d", xrayGRPC),
		PortClaimer:       fm,
		StoreMgr:          sm,
		UserManager:       um,
		ReconcileInterval: 30 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, xrayCont.Start())
	t.Cleanup(func() { _ = xrayCont.Stop() })
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", xrayGRPC), 10*time.Second))

	mihomoAPI, err := freeTCPPort()
	require.NoError(t, err)
	mihomoDir := filepath.Join(tmpDir, "mihomo-data")
	require.NoError(t, os.MkdirAll(mihomoDir, 0o755))
	mihomoCont, err := mihomo.NewMihomoContainer(mihomo.MihomoConfig{
		BinaryPath:         mihomoBin,
		ConfigFilePath:     filepath.Join(tmpDir, "mihomo.yaml"),
		DataDir:            mihomoDir,
		ExternalController: fmt.Sprintf("127.0.0.1:%d", mihomoAPI),
		ReleaseTag:         "Prerelease-Alpha",
		AutoDownload:       false,
	}, mihomo.WithStoreMgr(sm), mihomo.WithPortClaimer(fm), mihomo.WithUserManager(um))
	require.NoError(t, err)
	require.NoError(t, mihomoCont.Start())
	t.Cleanup(func() { _ = mihomoCont.Stop(); mihomoCont.Close() })
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", mihomoAPI), 10*time.Second))

	const (
		xrayTag   = "bw-cross-xray"
		mihomoTag = "bw-cross-mihomo"
	)
	xrayPort, err := freeTCPPort()
	require.NoError(t, err)
	mihomoPort, err := freeTCPPort()
	require.NoError(t, err)
	xrayKey := randBase64Key(32)
	mihomoKey := randBase64Key(32)

	require.NoError(t, xrayCont.FastAddInbound(xrayTag, map[string]any{
		"protocol": "shadowsocks",
		"method":   bwSS2022Method,
		"password": xrayKey,
		"port":     xrayPort,
		"security": "none",
	}))
	require.NoError(t, mihomoCont.FastAddInbound(mihomoTag, map[string]any{
		"protocol": "shadowsocks",
		"cipher":   bwSS2022Method,
		"password": mihomoKey,
		"port":     mihomoPort,
	}))
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", xrayPort), 10*time.Second))
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", mihomoPort), 10*time.Second))

	require.NoError(t, um.AddUser(usermanager.AddUserRequest{Username: "cross-u1", Password: "cross-u1-password"}))
	xrayFwd := waitUserFwdPort(t, um, "cross-u1", uint32(xrayPort))
	mihomoFwd := waitUserFwdPort(t, um, "cross-u1", uint32(mihomoPort))

	cXray := bwHTTPClientViaSocks5(t, spawnXraySSClient(t, bwMkdir(t, filepath.Join(tmpDir, "cx")), xrayBin, makeSS2022URI("127.0.0.1", xrayFwd, bwSS2022Method, xrayKey, "cx")))
	cMihomo := bwHTTPClientViaSocks5(t, spawnMihomoSSClient(t, bwMkdir(t, filepath.Join(tmpDir, "cm")), mihomoBin, makeSS2022URI("127.0.0.1", mihomoFwd, bwSS2022Method, mihomoKey, "cm")))

	allInbs := []struct {
		ct  contracts.ContainerType
		tag string
	}{
		{contracts.ContainerXray, xrayTag},
		{contracts.ContainerMihomo, mihomoTag},
	}

	t.Run("aggregate_node_cap_across_xray_and_mihomo", func(t *testing.T) {
		clearAllLimits(t, fm, []string{"cross-u1"}, allInbs)
		require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthDownload, 384*bwKiB))
		require.NoError(t, fm.SetNodeBandwidthLimit(forward.BandwidthUpload, 384*bwKiB))

		dlX := startBWDownloadStream(t, cXray, srv.DownloadURL())
		dlM := startBWDownloadStream(t, cMihomo, srv.DownloadURL())
		dlRates, dlSum := measureCountersBps(bwWarmup, bwMeasureWindow, &dlX.bytes, &dlM.bytes)
		dlX.Close()
		dlM.Close()
		waitFMIdle(t, fm, fmt.Sprintf("xray:%s:cross-u1", xrayTag), fmt.Sprintf("mihomo:%s:cross-u1", mihomoTag))
		t.Logf("[bw] xray+mihomo split download: xray=%.1f KiB/s, mihomo=%.1f KiB/s", dlRates[0]/1024, dlRates[1]/1024)
		assertRateInBand(t, "xray+mihomo node agg download", dlSum, 384*bwKiB)
		require.Greater(t, dlRates[0], float64(24*bwKiB), "xray starved under shared node download cap")
		require.Greater(t, dlRates[1], float64(24*bwKiB), "mihomo starved under shared node download cap")

		ulX := startBWUploadStream(t, cXray, srv, "cross-ul-xray")
		ulM := startBWUploadStream(t, cMihomo, srv, "cross-ul-mihomo")
		ulRates, ulSum := measureCountersBps(bwWarmup, bwMeasureWindow, ulX.srvCnt, ulM.srvCnt)
		ulX.Close()
		ulM.Close()
		waitFMIdle(t, fm, fmt.Sprintf("xray:%s:cross-u1", xrayTag), fmt.Sprintf("mihomo:%s:cross-u1", mihomoTag))
		t.Logf("[bw] xray+mihomo split upload: xray=%.1f KiB/s, mihomo=%.1f KiB/s", ulRates[0]/1024, ulRates[1]/1024)
		assertRateInBand(t, "xray+mihomo node agg upload", ulSum, 384*bwKiB)
		require.Greater(t, ulRates[0], float64(24*bwKiB), "xray starved under shared node upload cap")
		require.Greater(t, ulRates[1], float64(24*bwKiB), "mihomo starved under shared node upload cap")
	})

	t.Run("xray_inbound_cap_does_not_throttle_mihomo", func(t *testing.T) {
		clearAllLimits(t, fm, []string{"cross-u1"}, allInbs)
		require.NoError(t, fm.SetInboundBandwidthLimit(contracts.ContainerXray, xrayTag, forward.BandwidthDownload, 128*bwKiB))

		dlX := startBWDownloadStream(t, cXray, srv.DownloadURL())
		dlM := startBWDownloadStream(t, cMihomo, srv.DownloadURL())
		rates, _ := measureCountersBps(bwWarmup, bwMeasureWindow, &dlX.bytes, &dlM.bytes)
		dlX.Close()
		dlM.Close()
		waitFMIdle(t, fm, fmt.Sprintf("xray:%s:cross-u1", xrayTag), fmt.Sprintf("mihomo:%s:cross-u1", mihomoTag))
		assertRateInBand(t, "xray capped download", rates[0], 128*bwKiB)
		t.Logf("[bw] mihomo uncapped concurrent download: %.1f KiB/s", rates[1]/1024)
		require.Greater(t, rates[1], float64(3*128*bwKiB), "mihomo download must not be throttled by xray inbound cap")
	})
}

func TestBandwidthLimit_ChainRelay_InboundAndNodeCap(t *testing.T) {
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")
	tmpDir := t.TempDir()
	srv := newBWTrafficServer(t)

	// Exit node stack (owns exit inbound, chain relay, human user limit, inbound & node limits).
	fmExit, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   26600,
		MaxPort:   26799,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fmExit.Close() })

	smExit, err := store.NewStoreManager(filepath.Join(tmpDir, "exit-bw.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = smExit.Close() })

	umExit, err := usermanager.NewUserManagerWithStore(fmExit, smExit, "exit-bw-node")
	require.NoError(t, err)

	exitGRPC, err := freeTCPPort()
	require.NoError(t, err)
	exitCfg := filepath.Join(tmpDir, "xray-exit.json")
	writeChainXrayInitConfig(t, exitCfg, exitGRPC)
	exitCont, err := xray.NewExecutor(xray.ExecutorConfig{
		BinaryPath:        xrayBin,
		ConfigFilePath:    exitCfg,
		GRPCAPIAddress:    fmt.Sprintf("127.0.0.1:%d", exitGRPC),
		PortClaimer:       fmExit,
		StoreMgr:          smExit,
		UserManager:       umExit,
		ReconcileInterval: 30 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, exitCont.Start())
	t.Cleanup(func() { _ = exitCont.Stop() })
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", exitGRPC), 10*time.Second))

	const exitTag = "bw-relay-exit-xray"
	exitPort, err := freeTCPPort()
	require.NoError(t, err)
	exitKey := randBase64Key(32)
	require.NoError(t, exitCont.FastAddInbound(exitTag, map[string]any{
		"protocol": "shadowsocks",
		"method":   bwSS2022Method,
		"password": exitKey,
		"port":     exitPort,
		"security": "none",
	}))
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", exitPort), 10*time.Second))

	cmExit := container.NewContainerMgr(smExit, container.BuildOptions{UserManager: umExit, PortClaimer: fmExit})
	cmExit.SetForTest(contracts.ContainerXray, exitCont)
	crm := chainrelay.NewManager(smExit.ChainRelayStore(), fmExit, cmExit, fmExit)
	cmExit.SetRelayLifecycleHook(crm)
	t.Cleanup(func() { _ = crm.RevokeByInbound(contracts.ContainerXray, exitTag) })

	// Provision __relay:<id> on the real Xray exit inbound.
	provRes, err := crm.Provision(chainrelay.ProvisionRequest{
		ContainerType:    string(contracts.ContainerXray),
		InboundTag:       exitTag,
		Host:             "127.0.0.1",
		SourceNodeID:     "entry-id",
		SourceNodeName:   "entry-bw-node",
		SourceInboundTag: "bw-relay-entry-mihomo",
	})
	require.NoError(t, err)
	require.True(t, isPortOpen(fmt.Sprintf("127.0.0.1:%d", provRes.BindPort)))

	// Add a human user on the exit node too, to confirm its limit never leaks onto __relay:<id>.
	require.NoError(t, umExit.AddUser(usermanager.AddUserRequest{Username: "human-exit", Password: "human-exit-password"}))
	humanExitFwd := waitUserFwdPort(t, umExit, "human-exit", uint32(exitPort))
	cHumanExit := bwHTTPClientViaSocks5(t, spawnXraySSClient(t, bwMkdir(t, filepath.Join(tmpDir, "c-human-exit")), xrayBin, makeSS2022URI("127.0.0.1", humanExitFwd, bwSS2022Method, exitKey, "human")))

	// Upstream entry stack (separate ForwardManager so only exit caps govern relay throughput).
	fmEntry, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   26800,
		MaxPort:   26999,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fmEntry.Close() })

	smEntry, err := store.NewStoreManager(filepath.Join(tmpDir, "entry-bw.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = smEntry.Close() })

	umEntry, err := usermanager.NewUserManagerWithStore(fmEntry, smEntry, "entry-bw-node")
	require.NoError(t, err)

	entryAPI, err := freeTCPPort()
	require.NoError(t, err)
	entryDir := filepath.Join(tmpDir, "mihomo-entry-data")
	require.NoError(t, os.MkdirAll(entryDir, 0o755))
	entryCont, err := mihomo.NewMihomoContainer(mihomo.MihomoConfig{
		BinaryPath:         mihomoBin,
		ConfigFilePath:     filepath.Join(tmpDir, "mihomo-entry.yaml"),
		DataDir:            entryDir,
		ExternalController: fmt.Sprintf("127.0.0.1:%d", entryAPI),
		ReleaseTag:         "Prerelease-Alpha",
		AutoDownload:       false,
	}, mihomo.WithStoreMgr(smEntry), mihomo.WithPortClaimer(fmEntry), mihomo.WithUserManager(umEntry))
	require.NoError(t, err)
	require.NoError(t, entryCont.Start())
	t.Cleanup(func() { _ = entryCont.Stop(); entryCont.Close() })
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", entryAPI), 10*time.Second))

	const entryTag = "bw-relay-entry-mihomo"
	entryPort, err := freeTCPPort()
	require.NoError(t, err)
	entryKey := randBase64Key(32)
	require.NoError(t, entryCont.FastAddInbound(entryTag, map[string]any{
		"protocol":     "shadowsocks",
		"cipher":       bwSS2022Method,
		"password":     entryKey,
		"port":         entryPort,
		"inbound_type": string(contracts.InboundTypeChain),
		"chain_uri":    provRes.OutboundURI,
	}))
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", entryPort), 10*time.Second))

	require.NoError(t, umEntry.AddUser(usermanager.AddUserRequest{Username: "chain-client", Password: "chain-client-password"}))
	entryFwd := waitUserFwdPort(t, umEntry, "chain-client", uint32(entryPort))
	cChained := bwHTTPClientViaSocks5(t, spawnMihomoSSClient(t, bwMkdir(t, filepath.Join(tmpDir, "c-chained")), mihomoBin, makeSS2022URI("127.0.0.1", entryFwd, bwSS2022Method, entryKey, "chained")))

	exitInbs := []struct {
		ct  contracts.ContainerType
		tag string
	}{{contracts.ContainerXray, exitTag}}
	exitRuleKeys := []string{
		fmt.Sprintf("xray:%s:human-exit", exitTag),
		fmt.Sprintf("xray:%s:__relay:%s", exitTag, provRes.RelayID),
	}

	t.Run("human_user_limit_does_not_affect_relay", func(t *testing.T) {
		clearAllLimits(t, fmExit, []string{"human-exit"}, exitInbs)
		require.NoError(t, fmExit.SetUserBandwidthLimit("human-exit", forward.BandwidthDownload, 128*bwKiB))
		require.NoError(t, fmExit.SetUserBandwidthLimit("human-exit", forward.BandwidthUpload, 128*bwKiB))

		dlHuman := startBWDownloadStream(t, cHumanExit, srv.DownloadURL())
		dlRelay := startBWDownloadStream(t, cChained, srv.DownloadURL())
		rates, _ := measureCountersBps(bwWarmup, bwMeasureWindow, &dlHuman.bytes, &dlRelay.bytes)
		dlHuman.Close()
		dlRelay.Close()
		waitFMIdle(t, fmExit, exitRuleKeys...)
		assertRateInBand(t, "human-exit capped download", rates[0], 128*bwKiB)
		t.Logf("[bw] chained __relay download (human capped 128KiB/s): %.1f KiB/s", rates[1]/1024)
		require.Greater(t, rates[1], float64(4*128*bwKiB), "human user cap must not throttle __relay")
	})

	t.Run("exit_inbound_cap_constrains_chained_proxy", func(t *testing.T) {
		clearAllLimits(t, fmExit, []string{"human-exit"}, exitInbs)
		require.NoError(t, fmExit.SetInboundBandwidthLimit(contracts.ContainerXray, exitTag, forward.BandwidthDownload, 256*bwKiB))
		require.NoError(t, fmExit.SetInboundBandwidthLimit(contracts.ContainerXray, exitTag, forward.BandwidthUpload, 256*bwKiB))

		dl := startBWDownloadStream(t, cChained, srv.DownloadURL())
		_, dlRate := measureCountersBps(bwWarmup, bwMeasureWindow, &dl.bytes)
		dl.Close()
		waitFMIdle(t, fmExit, exitRuleKeys...)
		assertRateInBand(t, "relay exit inbound download", dlRate, 256*bwKiB)

		ul := startBWUploadStream(t, cChained, srv, "relay-exit-inb-ul")
		_, ulRate := measureCountersBps(bwWarmup, bwMeasureWindow, ul.srvCnt)
		ul.Close()
		waitFMIdle(t, fmExit, exitRuleKeys...)
		assertRateInBand(t, "relay exit inbound upload", ulRate, 256*bwKiB)
	})

	t.Run("exit_node_cap_constrains_chained_proxy", func(t *testing.T) {
		clearAllLimits(t, fmExit, []string{"human-exit"}, exitInbs)
		require.NoError(t, fmExit.SetInboundBandwidthLimit(contracts.ContainerXray, exitTag, forward.BandwidthDownload, 512*bwKiB))
		require.NoError(t, fmExit.SetInboundBandwidthLimit(contracts.ContainerXray, exitTag, forward.BandwidthUpload, 512*bwKiB))
		require.NoError(t, fmExit.SetNodeBandwidthLimit(forward.BandwidthDownload, 128*bwKiB))
		require.NoError(t, fmExit.SetNodeBandwidthLimit(forward.BandwidthUpload, 128*bwKiB))

		dl := startBWDownloadStream(t, cChained, srv.DownloadURL())
		_, dlRate := measureCountersBps(bwWarmup, bwMeasureWindow, &dl.bytes)
		dl.Close()
		waitFMIdle(t, fmExit, exitRuleKeys...)
		assertRateInBand(t, "relay exit node download", dlRate, 128*bwKiB)

		ul := startBWUploadStream(t, cChained, srv, "relay-exit-node-ul")
		_, ulRate := measureCountersBps(bwWarmup, bwMeasureWindow, ul.srvCnt)
		ul.Close()
		waitFMIdle(t, fmExit, exitRuleKeys...)
		assertRateInBand(t, "relay exit node upload", ulRate, 128*bwKiB)
	})
}
