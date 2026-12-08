package singbox

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func TestSingboxChainRelayEndpointProvider(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := generateTestCertFiles(t, dir)
	var sc SingboxConfig
	if err := sc.Decode(map[string]any{
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	c, err := NewSingboxContainer(sc)
	if err != nil {
		t.Fatalf("NewSingboxContainer: %v", err)
	}
	defer c.Close()

	// Add direct vless + direct tuic + chain vmess
	inbVLESS, err := fastAddBuildInbound("relay-vless", map[string]any{
		"protocol":  "vless",
		"port":      uint32(17001),
		"uuid":      "11111111-1111-1111-1111-111111111111",
		"transport": "ws",
		"ws_path":   "/relay",
		"security":  "tls",
		"sni":       "relay.example.com",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err != nil {
		t.Fatalf("build vless: %v", err)
	}
	if err := c.addInboundLocked("relay-vless", inbVLESS); err != nil {
		t.Fatalf("addInboundLocked vless: %v", err)
	}

	inbTUIC, err := fastAddBuildInbound("relay-tuic", map[string]any{
		"protocol":  "tuic",
		"port":      uint32(17002),
		"uuid":      "33333333-3333-3333-3333-333333333333",
		"password":  "tuic-secret",
		"cert_file": certFile,
		"key_file":  keyFile,
		"sni":       "tuic.example.com",
	})
	if err != nil {
		t.Fatalf("build tuic: %v", err)
	}
	if err := c.addInboundLocked("relay-tuic", inbTUIC); err != nil {
		t.Fatalf("addInboundLocked tuic: %v", err)
	}

	inbChain, err := fastAddBuildInbound("chain-inb", map[string]any{
		"protocol": "vmess",
		"port":     uint32(17003),
		"uuid":     "22222222-2222-2222-2222-222222222222",
	})
	if err != nil {
		t.Fatalf("build chain: %v", err)
	}
	inbChain.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://198.51.100.1:1080#exit",
	})
	if err := c.addInboundLocked("chain-inb", inbChain); err != nil {
		t.Fatalf("addInboundLocked chain: %v", err)
	}

	// ResolveRelayTarget on TCP inbound (vless)
	targetVLESS, err := c.ResolveRelayTarget("relay-vless")
	if err != nil {
		t.Fatalf("ResolveRelayTarget(relay-vless): %v", err)
	}
	if targetVLESS.ContainerType != contracts.ContainerSingbox || targetVLESS.TargetPort != 17001 || targetVLESS.Network != "tcp" || targetVLESS.NeedsAuthToken {
		t.Fatalf("unexpected targetVLESS: %+v", targetVLESS)
	}

	// ResolveRelayTarget on UDP inbound (tuic)
	targetTUIC, err := c.ResolveRelayTarget("relay-tuic")
	if err != nil {
		t.Fatalf("ResolveRelayTarget(relay-tuic): %v", err)
	}
	if targetTUIC.Network != "udp" || targetTUIC.TargetPort != 17002 {
		t.Fatalf("unexpected targetTUIC: %+v", targetTUIC)
	}

	// BuildRelayURI round-trip through chain.ParseURI + chain.RenderSingboxOutbounds
	uri, err := c.BuildRelayURI("relay-vless", "[2001:db8::1]", 25001, "", "Node B")
	if err != nil {
		t.Fatalf("BuildRelayURI: %v", err)
	}
	spec, err := chain.ParseURI(uri)
	if err != nil {
		t.Fatalf("chain.ParseURI(%q): %v", uri, err)
	}
	if spec.Host != "2001:db8::1" || spec.Port != 25001 {
		t.Fatalf("parsed spec host/port = %s:%d, want 2001:db8::1:25001", spec.Host, spec.Port)
	}
	if obs, err := chain.RenderSingboxOutbounds("__chain_out__:upstream", spec); err != nil || len(obs) == 0 {
		t.Fatalf("RenderSingboxOutbounds failed: obs=%+v err=%v", obs, err)
	}

	// Reject chain inbound as relay downstream target.
	if _, err := c.ResolveRelayTarget("chain-inb"); err == nil {
		t.Fatal("expected error resolving chain inbound as relay target")
	}
	if _, err := c.BuildRelayURI("chain-inb", "1.2.3.4", 25002, "", "bad"); err == nil {
		t.Fatal("expected error building relay URI for chain inbound")
	}

	// Reject empty/invalid arguments & missing inbound.
	if _, err := c.ResolveRelayTarget(""); err == nil {
		t.Fatal("expected error for empty tag")
	}
	if _, err := c.ResolveRelayTarget("missing"); err == nil {
		t.Fatal("expected error for missing inbound")
	}
	if _, err := c.BuildRelayURI("relay-vless", "", 25002, "", ""); err == nil || !strings.Contains(err.Error(), "host") {
		t.Fatalf("expected host error, got %v", err)
	}
	if _, err := c.BuildRelayURI("relay-vless", "1.2.3.4", 0, "", ""); err == nil {
		t.Fatal("expected invalid bind port error")
	}

	// Reject when container is closed.
	c.Close()
	if _, err := c.ResolveRelayTarget("relay-vless"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed error, got %v", err)
	}
}
