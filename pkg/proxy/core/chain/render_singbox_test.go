package chain

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func testSingboxRealityPubKey() string {
	raw := sha256.Sum256([]byte("v2raymg-singbox-test-reality-pubkey"))
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

func testSingboxSPKIPin() string {
	raw := sha256.Sum256([]byte("v2raymg-singbox-test-spki"))
	return base64.StdEncoding.EncodeToString(raw[:])
}

func testSingboxSS2022Key(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i + 1)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func findSingboxBinary(t *testing.T) string {
	t.Helper()
	candidates := []string{
		os.Getenv("SINGBOX_BIN"),
		"/workspace/v2raymg/tmp/singbox-bin/sing-box",
		filepath.Join("..", "..", "..", "..", "tmp", "singbox-bin", "sing-box"),
	}
	for _, p := range candidates {
		if p == "" {
			continue
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func TestRenderSingboxOutbounds_AllSupportedProtocols(t *testing.T) {
	t.Run("vless reality + vision + xudp + normalized std pbk", func(t *testing.T) {
		rawKey := sha256.Sum256([]byte("reality-key-std-encoding"))
		stdPBK := base64.StdEncoding.EncodeToString(rawKey[:])
		wantPBK := base64.RawURLEncoding.EncodeToString(rawKey[:])

		raw := "vless://11111111-1111-4111-8111-111111111111@home.ddns.example:443?security=reality&pbk=" +
			url.QueryEscape(stdPBK) + "&sid=ab12&spx=%2Fignore&flow=xtls-rprx-vision&sni=www.microsoft.com&encryption=none#VL"
		spec, err := ParseURI(raw)
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		obs, err := RenderSingboxOutbounds("__chain_out__:t1", spec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds: %v", err)
		}
		if len(obs) != 1 {
			t.Fatalf("len(obs) = %d, want 1", len(obs))
		}
		m := obs[0]
		if m["tag"] != "__chain_out__:t1" || m["type"] != "vless" || m["server"] != "home.ddns.example" ||
			m["server_port"] != 443 || m["uuid"] != "11111111-1111-4111-8111-111111111111" ||
			m["flow"] != "xtls-rprx-vision" || m["packet_encoding"] != "xudp" {
			t.Fatalf("unexpected vless fields: %+v", m)
		}
		if _, hasTransport := m["transport"]; hasTransport {
			t.Errorf("tcp transport must be omitted, got %+v", m["transport"])
		}
		tlsMap := m["tls"].(map[string]any)
		if tlsMap["enabled"] != true || tlsMap["server_name"] != "www.microsoft.com" {
			t.Errorf("unexpected tls map: %+v", tlsMap)
		}
		utlsMap := tlsMap["utls"].(map[string]any)
		if utlsMap["enabled"] != true || utlsMap["fingerprint"] != "chrome" {
			t.Errorf("unexpected utls map: %+v", utlsMap)
		}
		ro := tlsMap["reality"].(map[string]any)
		if ro["enabled"] != true || ro["public_key"] != wantPBK || ro["short_id"] != "ab12" {
			t.Errorf("unexpected reality map: %+v", ro)
		}
		if _, hasSpiderX := ro["spider_x"]; hasSpiderX {
			t.Errorf("sing-box reality must not emit spider_x: %+v", ro)
		}
	})

	t.Run("vless transports ws grpc h2 httpupgrade and plain tcp", func(t *testing.T) {
		wsSpec, err := ParseURI("vless://11111111-1111-4111-8111-111111111111@ws.example.com:443?security=tls&type=ws&path=%2Fws&host=cdn.example.com&sni=ws.example.com&fp=firefox&alpn=http/1.1&insecure=1")
		if err != nil {
			t.Fatalf("ParseURI ws: %v", err)
		}
		obsWS, err := RenderSingboxOutbounds("vl-ws", wsSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds ws: %v", err)
		}
		trWS := obsWS[0]["transport"].(map[string]any)
		if trWS["type"] != "ws" || trWS["path"] != "/ws" || trWS["headers"].(map[string]any)["Host"] != "cdn.example.com" {
			t.Errorf("unexpected ws transport: %+v", trWS)
		}
		tlsWS := obsWS[0]["tls"].(map[string]any)
		if tlsWS["insecure"] != true || !reflect.DeepEqual(tlsWS["alpn"], []string{"http/1.1"}) {
			t.Errorf("unexpected ws tls: %+v", tlsWS)
		}

		grpcSpec, err := ParseURI("vless://11111111-1111-4111-8111-111111111111@grpc.example.com:443?security=tls&type=grpc&serviceName=tun&sni=grpc.example.com")
		if err != nil {
			t.Fatalf("ParseURI grpc: %v", err)
		}
		obsGRPC, err := RenderSingboxOutbounds("vl-grpc", grpcSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds grpc: %v", err)
		}
		trGRPC := obsGRPC[0]["transport"].(map[string]any)
		if trGRPC["type"] != "grpc" || trGRPC["service_name"] != "tun" {
			t.Errorf("unexpected grpc transport: %+v", trGRPC)
		}

		h2Spec, err := ParseURI("vless://11111111-1111-4111-8111-111111111111@h2.example.com:443?security=tls&type=h2&path=%2Fh2&host=a.example.com,b.example.com&sni=h2.example.com")
		if err != nil {
			t.Fatalf("ParseURI h2: %v", err)
		}
		obsH2, err := RenderSingboxOutbounds("vl-h2", h2Spec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds h2: %v", err)
		}
		trH2 := obsH2[0]["transport"].(map[string]any)
		if trH2["type"] != "http" || trH2["path"] != "/h2" || !reflect.DeepEqual(trH2["host"], []string{"a.example.com", "b.example.com"}) {
			t.Errorf("unexpected h2->http transport: %+v", trH2)
		}

		huSpec, err := ParseURI("vless://11111111-1111-4111-8111-111111111111@hu.example.com:443?security=tls&type=httpupgrade&path=%2Fup&host=hu.example.com&sni=hu.example.com")
		if err != nil {
			t.Fatalf("ParseURI httpupgrade: %v", err)
		}
		obsHU, err := RenderSingboxOutbounds("vl-hu", huSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds httpupgrade: %v", err)
		}
		trHU := obsHU[0]["transport"].(map[string]any)
		if trHU["type"] != "httpupgrade" || trHU["path"] != "/up" || trHU["host"] != "hu.example.com" {
			t.Errorf("unexpected httpupgrade transport: %+v", trHU)
		}

		plainSpec, err := ParseURI("vless://11111111-1111-4111-8111-111111111111@plain.example.com:80?security=none&type=tcp")
		if err != nil {
			t.Fatalf("ParseURI plain: %v", err)
		}
		obsPlain, err := RenderSingboxOutbounds("vl-plain", plainSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds plain: %v", err)
		}
		if _, hasTLS := obsPlain[0]["tls"]; hasTLS {
			t.Errorf("plain vless must not emit tls: %+v", obsPlain[0]["tls"])
		}
		if _, hasTr := obsPlain[0]["transport"]; hasTr {
			t.Errorf("plain tcp vless must not emit transport: %+v", obsPlain[0]["transport"])
		}
		if obsPlain[0]["packet_encoding"] != "xudp" {
			t.Errorf("expected packet_encoding=xudp, got %v", obsPlain[0]["packet_encoding"])
		}
	})

	t.Run("vmess snake_case alter_id default security and transports", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"ps": "VM", "add": "vm.example.com", "port": 443,
			"id": "22222222-2222-4222-8222-222222222222", "aid": 0,
			"net": "ws", "path": "/vm", "host": "ws.example.com",
			"tls": "tls", "sni": "vm.example.com", "alpn": "h2,http/1.1", "allowInsecure": 1,
		})
		spec, err := ParseURI("vmess://" + base64.StdEncoding.EncodeToString(body))
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		obs, err := RenderSingboxOutbounds("vm-out", spec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds: %v", err)
		}
		m := obs[0]
		if m["type"] != "vmess" || m["security"] != "auto" || m["alter_id"] != 0 {
			t.Fatalf("unexpected vmess fields: %+v", m)
		}
		if _, camel := m["alterId"]; camel {
			t.Errorf("vmess outbound must use snake_case alter_id, not alterId")
		}
		tlsMap := m["tls"].(map[string]any)
		if tlsMap["enabled"] != true || tlsMap["insecure"] != true || !reflect.DeepEqual(tlsMap["alpn"], []string{"h2", "http/1.1"}) {
			t.Errorf("unexpected vmess tls: %+v", tlsMap)
		}
		trMap := m["transport"].(map[string]any)
		if trMap["type"] != "ws" || trMap["path"] != "/vm" {
			t.Errorf("unexpected vmess transport: %+v", trMap)
		}

		huBody, _ := json.Marshal(map[string]any{
			"ps": "VMHU", "add": "vmhu.example.com", "port": 443,
			"id": "22222222-2222-4222-8222-222222222222", "aid": 2, "scy": "aes-128-gcm",
			"net": "httpupgrade", "path": "/hu", "host": "hu.example.com",
		})
		huSpec, err := ParseURI("vmess://" + base64.StdEncoding.EncodeToString(huBody))
		if err != nil {
			t.Fatalf("ParseURI vm hu: %v", err)
		}
		obsHU, err := RenderSingboxOutbounds("vm-hu", huSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds vm hu: %v", err)
		}
		if obsHU[0]["security"] != "aes-128-gcm" || obsHU[0]["alter_id"] != 2 {
			t.Errorf("unexpected vmess hu security/alter_id: %+v", obsHU[0])
		}
		if obsHU[0]["transport"].(map[string]any)["type"] != "httpupgrade" {
			t.Errorf("unexpected vmess hu transport: %+v", obsHU[0]["transport"])
		}

		noneHeaderObs, err := RenderSingboxOutbounds("vm-none-hdr", &OutboundSpec{
			Protocol:   contracts.ProtocolVMess,
			Host:       "vm.example.com",
			Port:       443,
			UUID:       "22222222-2222-4222-8222-222222222222",
			HeaderType: "none",
		})
		if err != nil {
			t.Fatalf("vmess header_type=none should succeed: %v", err)
		}
		if noneHeaderObs[0]["security"] != "auto" {
			t.Errorf("unexpected vmess security: %+v", noneHeaderObs[0])
		}
	})

	t.Run("trojan default tls reality and transports", func(t *testing.T) {
		spec, err := ParseURI("trojan://tpw@tr.example.com:443?type=grpc&serviceName=svc&sni=tr.example.com&insecure=1")
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		obs, err := RenderSingboxOutbounds("tr-out", spec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds: %v", err)
		}
		m := obs[0]
		if m["type"] != "trojan" || m["password"] != "tpw" {
			t.Fatalf("unexpected trojan fields: %+v", m)
		}
		tlsMap := m["tls"].(map[string]any)
		if tlsMap["enabled"] != true || tlsMap["server_name"] != "tr.example.com" || tlsMap["insecure"] != true {
			t.Errorf("unexpected trojan tls: %+v", tlsMap)
		}
		if m["transport"].(map[string]any)["type"] != "grpc" {
			t.Errorf("unexpected trojan transport: %+v", m["transport"])
		}

		// Hand-built Trojan OutboundSpec with empty Security/TLS must still enable TLS by default.
		handSpec := &OutboundSpec{
			Protocol: contracts.ProtocolTrojan,
			Host:     "tr2.example.com",
			Port:     443,
			Password: "tpw",
		}
		obsHand, err := RenderSingboxOutbounds("tr-hand", handSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds hand: %v", err)
		}
		if obsHand[0]["tls"].(map[string]any)["enabled"] != true {
			t.Errorf("trojan must enable tls by default: %+v", obsHand[0])
		}

		// Trojan Reality.
		realSpec, err := ParseURI("trojan://tpw@tr-real.example.com:443?security=reality&pbk=" + testSingboxRealityPubKey() + "&sid=01ab&sni=www.microsoft.com")
		if err != nil {
			t.Fatalf("ParseURI trojan reality: %v", err)
		}
		obsReal, err := RenderSingboxOutbounds("tr-real", realSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds trojan reality: %v", err)
		}
		if obsReal[0]["tls"].(map[string]any)["reality"].(map[string]any)["enabled"] != true {
			t.Errorf("expected trojan reality enabled: %+v", obsReal[0]["tls"])
		}
	})

	t.Run("shadowsocks plain, obfs-local/simple-obfs/obfs, v2ray-plugin, and shadow-tls detour", func(t *testing.T) {
		plainSpec, err := ParseURI("ss://2022-blake3-aes-256-gcm:" + url.QueryEscape(testSingboxSS2022Key(32)) + "@1.2.3.4:8388")
		if err != nil {
			t.Fatalf("ParseURI ss 2022: %v", err)
		}
		obsPlain, err := RenderSingboxOutbounds("ss-plain", plainSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds ss 2022: %v", err)
		}
		if len(obsPlain) != 1 || obsPlain[0]["type"] != "shadowsocks" || obsPlain[0]["method"] != "2022-blake3-aes-256-gcm" {
			t.Fatalf("unexpected ss 2022: %+v", obsPlain)
		}

		ui := base64.RawURLEncoding.EncodeToString([]byte("aes-128-gcm:pwd"))
		for _, p := range []struct {
			plugin string
			opts   string
		}{
			{"obfs-local", "obfs=http;obfs-host=bing.com"},
			{"simple-obfs", "obfs=http;obfs-host=bing.com"},
			{"obfs", "mode=http;host=bing.com"},
		} {
			pVal := url.QueryEscape(p.plugin + ";" + p.opts)
			spec, err := ParseURI("ss://" + ui + "@1.2.3.4:8388?plugin=" + pVal)
			if err != nil {
				t.Fatalf("ParseURI(%s): %v", p.plugin, err)
			}
			obs, err := RenderSingboxOutbounds("ss-obfs", spec)
			if err != nil {
				t.Fatalf("RenderSingboxOutbounds(%s): %v", p.plugin, err)
			}
			if len(obs) != 1 || obs[0]["plugin"] != "obfs-local" || obs[0]["plugin_opts"] != "obfs=http;obfs-host=bing.com" {
				t.Errorf("%s: got %+v", p.plugin, obs)
			}
		}

		v2Val := url.QueryEscape("v2ray-plugin;mode=websocket;tls;host=cdn.example.com;path=/ws;skip-cert-verify=true;mux=4")
		specV2, err := ParseURI("ss://" + ui + "@1.2.3.4:443?plugin=" + v2Val)
		if err != nil {
			t.Fatalf("ParseURI v2ray-plugin: %v", err)
		}
		obsV2, err := RenderSingboxOutbounds("ss-v2", specV2)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds v2ray-plugin: %v", err)
		}
		if obsV2[0]["plugin"] != "v2ray-plugin" || obsV2[0]["plugin_opts"] != "mode=websocket;tls;host=cdn.example.com;path=/ws;insecure;mux=4" {
			t.Errorf("unexpected v2ray-plugin: %+v", obsV2[0])
		}

		stVal := url.QueryEscape("shadow-tls;host=www.microsoft.com;passwd=stls-pw;version=3")
		specST, err := ParseURI("ss://" + ui + "@1.2.3.4:443?plugin=" + stVal)
		if err != nil {
			t.Fatalf("ParseURI shadow-tls: %v", err)
		}
		obsST, err := RenderSingboxOutbounds("__chain_out__:ss-st", specST)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds shadow-tls: %v", err)
		}
		if len(obsST) != 2 {
			t.Fatalf("expected 2 outbounds [companionShadowTLS, primaryShadowsocks], got %d", len(obsST))
		}
		comp, prim := obsST[0], obsST[1]
		if comp["type"] != "shadowtls" || comp["version"] != 3 || comp["password"] != "stls-pw" ||
			comp["server"] != "1.2.3.4" || comp["server_port"] != 443 {
			t.Errorf("unexpected shadowtls companion: %+v", comp)
		}
		if comp["tls"].(map[string]any)["enabled"] != true || comp["tls"].(map[string]any)["server_name"] != "www.microsoft.com" {
			t.Errorf("unexpected shadowtls tls: %+v", comp["tls"])
		}
		if prim["tag"] != "__chain_out__:ss-st" || prim["type"] != "shadowsocks" ||
			prim["detour"] != comp["tag"] || prim["method"] != "aes-128-gcm" || prim["password"] != "pwd" {
			t.Errorf("unexpected primary shadowsocks: %+v", prim)
		}
		if _, hasServer := prim["server"]; hasServer {
			t.Errorf("detoured shadowsocks should omit server: %+v", prim)
		}

		// ShadowTLS host with :port strips :port cleanly so sing-box doesn't NXDOMAIN at dial time.
		for _, tc := range []struct {
			rawHost string
			wantSNI string
		}{
			{"www.microsoft.com:443", "www.microsoft.com"},
			{"127.0.0.1:443", "127.0.0.1"},
			{"[::1]:443", "::1"},
			{"bare.example.com", "bare.example.com"},
		} {
			stPortVal := url.QueryEscape("shadow-tls;host=" + tc.rawHost + ";passwd=stls-pw;version=3")
			specPort, err := ParseURI("ss://" + ui + "@1.2.3.4:443?plugin=" + stPortVal)
			if err != nil {
				t.Fatalf("ParseURI(%s): %v", tc.rawHost, err)
			}
			obsPort, err := RenderSingboxOutbounds("__chain_out__:ss-st-port", specPort)
			if err != nil {
				t.Fatalf("RenderSingboxOutbounds(%s): %v", tc.rawHost, err)
			}
			gotSNI := obsPort[0]["tls"].(map[string]any)["server_name"]
			if gotSNI != tc.wantSNI {
				t.Errorf("shadowtls server_name(%q) = %q, want %q", tc.rawHost, gotSNI, tc.wantSNI)
			}
		}
	})

	t.Run("hysteria2 mport conversion obfs and spki pin", func(t *testing.T) {
		pin := testSingboxSPKIPin()
		raw := "hy2://alice:secret@home.ddns.example:28443?sni=bing.com&insecure=1&alpn=h3&mport=443,20000-40000,50000:50010&obfs=salamander&obfs-password=opw&pinSHA256=" + url.QueryEscape("sha256/"+pin)
		spec, err := ParseURI(raw)
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		obs, err := RenderSingboxOutbounds("hy2-out", spec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds: %v", err)
		}
		m := obs[0]
		if m["type"] != "hysteria2" || m["password"] != "alice:secret" {
			t.Fatalf("unexpected hy2: %+v", m)
		}
		if _, hasSinglePort := m["server_port"]; hasSinglePort {
			t.Errorf("hysteria2 with server_ports should omit server_port: %+v", m)
		}
		if !reflect.DeepEqual(m["server_ports"], []string{"443:443", "20000:40000", "50000:50010"}) {
			t.Errorf("server_ports = %#v", m["server_ports"])
		}
		obfsMap := m["obfs"].(map[string]any)
		if obfsMap["type"] != "salamander" || obfsMap["password"] != "opw" {
			t.Errorf("unexpected obfs: %+v", obfsMap)
		}
		tlsMap := m["tls"].(map[string]any)
		if tlsMap["certificate_public_key_sha256"] != pin || tlsMap["insecure"] != true || tlsMap["server_name"] != "bing.com" {
			t.Errorf("unexpected hy2 tls: %+v", tlsMap)
		}

		// Hysteria2 gecko obfs (natively supported in sing-box v1.14.8).
		geckoSpec, err := ParseURI("hy2://alice:secret@home.ddns.example:443?sni=bing.com&obfs=gecko&obfs-password=gpw")
		if err != nil {
			t.Fatalf("ParseURI hy2 gecko: %v", err)
		}
		obsGecko, err := RenderSingboxOutbounds("hy2-gecko", geckoSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds hy2 gecko: %v", err)
		}
		geckoObfs := obsGecko[0]["obfs"].(map[string]any)
		if geckoObfs["type"] != "gecko" || geckoObfs["password"] != "gpw" {
			t.Errorf("unexpected gecko obfs: %+v", geckoObfs)
		}
	})

	t.Run("tuic", func(t *testing.T) {
		spec, err := ParseURI("tuic://00112233-4455-6677-8899-aabbccddeeff:pwd@100.64.0.1:443?sni=tuic.example.com&alpn=h3&congestion_control=bbr&udp_relay_mode=quic&disable_sni=1&allow_insecure=1")
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		obs, err := RenderSingboxOutbounds("tuic-out", spec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds: %v", err)
		}
		m := obs[0]
		if m["type"] != "tuic" || m["congestion_control"] != "bbr" || m["udp_relay_mode"] != "quic" {
			t.Fatalf("unexpected tuic fields: %+v", m)
		}
		tlsMap := m["tls"].(map[string]any)
		if tlsMap["enabled"] != true || tlsMap["disable_sni"] != true || tlsMap["insecure"] != true || tlsMap["server_name"] != "tuic.example.com" {
			t.Errorf("unexpected tuic tls: %+v", tlsMap)
		}
	})

	t.Run("anytls", func(t *testing.T) {
		pin := testSingboxSPKIPin()
		spec, err := ParseURI("anytls://apw@[2001:db8::1]:443?sni=any.example.com&insecure=1&fp=chrome&hpkp=" + url.QueryEscape("sha256/"+pin) + "&alpn=h2,http/1.1")
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		obs, err := RenderSingboxOutbounds("any-out", spec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds: %v", err)
		}
		m := obs[0]
		if m["type"] != "anytls" || m["server"] != "2001:db8::1" || m["password"] != "apw" {
			t.Fatalf("unexpected anytls fields: %+v", m)
		}
		tlsMap := m["tls"].(map[string]any)
		if tlsMap["enabled"] != true || tlsMap["insecure"] != true || tlsMap["server_name"] != "any.example.com" ||
			tlsMap["certificate_public_key_sha256"] != pin ||
			!reflect.DeepEqual(tlsMap["alpn"], []string{"h2", "http/1.1"}) {
			t.Errorf("unexpected anytls tls: %+v", tlsMap)
		}
		if tlsMap["utls"].(map[string]any)["fingerprint"] != "chrome" {
			t.Errorf("unexpected anytls utls: %+v", tlsMap["utls"])
		}

		// ?fingerprint= also populates uTLS without hpkp.
		specFP2, err := ParseURI("anytls://apw@any.example.com:443?fingerprint=firefox")
		if err != nil {
			t.Fatalf("ParseURI fingerprint=firefox: %v", err)
		}
		obsFP2, err := RenderSingboxOutbounds("any-fp2", specFP2)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds fingerprint=firefox: %v", err)
		}
		tlsFP2 := obsFP2[0]["tls"].(map[string]any)
		if tlsFP2["utls"].(map[string]any)["fingerprint"] != "firefox" {
			t.Errorf("expected utls fingerprint=firefox, got %+v", tlsFP2)
		}
		if _, hasPin := tlsFP2["certificate_public_key_sha256"]; hasPin {
			t.Errorf("must not emit certificate_public_key_sha256 without hpkp: %+v", tlsFP2)
		}

		// Confirm ?hpkp=chrome is NOT treated as uTLS and is rejected as invalid 32B SPKI pin.
		specHPKPChrome, err := ParseURI("anytls://apw@any.example.com:443?hpkp=chrome")
		if err != nil {
			t.Fatalf("ParseURI hpkp=chrome: %v", err)
		}
		if specHPKPChrome.Fingerprint != "" || specHPKPChrome.PinSHA256 != "chrome" {
			t.Fatalf("hpkp=chrome must map to PinSHA256 only, got %+v", specHPKPChrome)
		}
		if _, err := RenderSingboxOutbounds("any-hpkp-chrome", specHPKPChrome); err == nil {
			t.Fatal("expected hpkp=chrome rejected as invalid 32-byte SPKI SHA-256 pin")
		}
	})

	t.Run("socks5 and http/https", func(t *testing.T) {
		s5Spec, err := ParseURI("socks5://u:p@192.168.1.1:1080")
		if err != nil {
			t.Fatalf("ParseURI socks5: %v", err)
		}
		obsS5, err := RenderSingboxOutbounds("s5-out", s5Spec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds socks5: %v", err)
		}
		if obsS5[0]["type"] != "socks" || obsS5[0]["version"] != "5" || obsS5[0]["username"] != "u" || obsS5[0]["password"] != "p" {
			t.Errorf("unexpected socks5: %+v", obsS5[0])
		}

		httpSpec, err := ParseURI("http://192.168.1.2:8080")
		if err != nil {
			t.Fatalf("ParseURI http: %v", err)
		}
		obsHTTP, err := RenderSingboxOutbounds("http-out", httpSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds http: %v", err)
		}
		if _, hasTLS := obsHTTP[0]["tls"]; hasTLS {
			t.Errorf("plain http must not emit tls: %+v", obsHTTP[0])
		}

		httpsSpec, err := ParseURI("https://u:p@proxy.example.com:8443?sni=proxy.example.com&insecure=1")
		if err != nil {
			t.Fatalf("ParseURI https: %v", err)
		}
		obsHTTPS, err := RenderSingboxOutbounds("https-out", httpsSpec)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds https: %v", err)
		}
		tlsMap := obsHTTPS[0]["tls"].(map[string]any)
		if tlsMap["enabled"] != true || tlsMap["server_name"] != "proxy.example.com" || tlsMap["insecure"] != true {
			t.Errorf("unexpected https tls: %+v", tlsMap)
		}
	})

	t.Run("snell v4 with obfs and v6 without obfs", func(t *testing.T) {
		s4, err := ParseURI("snell://snell-psk-4@snell.example.com:4004?version=4&obfs=tls&obfs-host=bing.com")
		if err != nil {
			t.Fatalf("ParseURI snell4: %v", err)
		}
		obs4, err := RenderSingboxOutbounds("snell4-out", s4)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds snell4: %v", err)
		}
		want4 := map[string]any{
			"type":        "snell",
			"tag":         "snell4-out",
			"server":      "snell.example.com",
			"server_port": 4004,
			"psk":         "snell-psk-4",
			"version":     4,
			"obfs_mode":   "tls",
			"obfs_host":   "bing.com",
		}
		if !reflect.DeepEqual(obs4[0], want4) {
			t.Errorf("snell v4 mismatch:\n got  %#v\n want %#v", obs4[0], want4)
		}

		s6, err := ParseURI("snell://snell-psk-6@snell6.example.com:4006?version=6")
		if err != nil {
			t.Fatalf("ParseURI snell6: %v", err)
		}
		obs6, err := RenderSingboxOutbounds("snell6-out", s6)
		if err != nil {
			t.Fatalf("RenderSingboxOutbounds snell6: %v", err)
		}
		want6 := map[string]any{
			"type":        "snell",
			"tag":         "snell6-out",
			"server":      "snell6.example.com",
			"server_port": 4006,
			"psk":         "snell-psk-6",
			"version":     6,
		}
		if !reflect.DeepEqual(obs6[0], want6) {
			t.Errorf("snell v6 mismatch:\n got  %#v\n want %#v", obs6[0], want6)
		}
	})
}

func TestRenderSingboxOutbounds_RejectedCases(t *testing.T) {
	hex64 := strings.Repeat("ab", 32)
	cases := []struct {
		name      string
		tag       string
		spec      *OutboundSpec
		wantParts []string
	}{
		{"nil spec", "tag", nil, []string{"nil"}},
		{"empty tag", "   ", &OutboundSpec{Protocol: contracts.ProtocolSOCKS5, Host: "1.2.3.4", Port: 1080}, []string{"tag"}},
		{"empty host", "tag", &OutboundSpec{Protocol: contracts.ProtocolSOCKS5, Host: "", Port: 1080}, []string{"host"}},
		{"port 0", "tag", &OutboundSpec{Protocol: contracts.ProtocolSOCKS5, Host: "1.2.3.4", Port: 0}, []string{"port"}},
		{"port > 65535", "tag", &OutboundSpec{Protocol: contracts.ProtocolSOCKS5, Host: "1.2.3.4", Port: 70000}, []string{"port"}},
		{"unknown protocol", "tag", &OutboundSpec{Protocol: "wireguard", Host: "1.2.3.4", Port: 443}, []string{"wireguard"}},

		// VLESS rejections.
		{"vless missing uuid", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443}, []string{"uuid"}},
		{"vless xhttp", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Security: "tls", Transport: "xhttp"}, []string{"xhttp", "xray"}},
		{"vless splithttp", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Security: "tls", Transport: "splithttp"}, []string{"splithttp", "xray"}},
		{"vless non-none encryption", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Security: "tls", Encryption: "mlkem768x25519plus.native"}, []string{"encryption", "xray"}},
		{"vless xtls security", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Security: "XTLS"}, []string{"xtls"}},
		{"vless legacy flow", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Security: "tls", Flow: "xtls-rprx-direct"}, []string{"xtls-rprx-vision"}},
		{"vless vision over ws", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Security: "tls", Transport: "ws", Flow: "xtls-rprx-vision"}, []string{"tcp"}},
		{"vless vision without tls", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Flow: "xtls-rprx-vision"}, []string{"tls"}},
		{"vless reality missing pbk", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Security: "reality"}, []string{"public key"}},
		{"vless reality short_id too long", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Security: "reality", RealityPublicKey: "pk1", RealityShortID: "0123456789abcdef01"}, []string{"short_id"}},
		{"vless reality short_id odd hex", "tag", &OutboundSpec{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: "u", Security: "reality", RealityPublicKey: "pk1", RealityShortID: "abc"}, []string{"short_id"}},

		// VMess rejections (header_type=none allowed, header_type=http rejected).
		{"vmess missing uuid", "tag", &OutboundSpec{Protocol: contracts.ProtocolVMess, Host: "a.com", Port: 443}, []string{"uuid"}},
		{"vmess xtls", "tag", &OutboundSpec{Protocol: contracts.ProtocolVMess, Host: "a.com", Port: 443, UUID: "u", Security: "xtls"}, []string{"xtls"}},
		{"vmess xhttp", "tag", &OutboundSpec{Protocol: contracts.ProtocolVMess, Host: "a.com", Port: 443, UUID: "u", Transport: "xhttp"}, []string{"xhttp", "xray"}},
		{"vmess header_type http", "tag", &OutboundSpec{Protocol: contracts.ProtocolVMess, Host: "a.com", Port: 443, UUID: "u", HeaderType: "http"}, []string{"header_type", "http"}},
		{"vmess unsupported cipher", "tag", &OutboundSpec{Protocol: contracts.ProtocolVMess, Host: "a.com", Port: 443, UUID: "u", Method: "chacha20-ietf-poly1305"}, []string{"cipher"}},

		// Trojan rejections.
		{"trojan missing password", "tag", &OutboundSpec{Protocol: contracts.ProtocolTrojan, Host: "a.com", Port: 443}, []string{"password"}},
		{"trojan flow rejected", "tag", &OutboundSpec{Protocol: contracts.ProtocolTrojan, Host: "a.com", Port: 443, Password: "pw", Flow: "xtls-rprx-vision"}, []string{"flow"}},
		{"trojan xtls", "tag", &OutboundSpec{Protocol: contracts.ProtocolTrojan, Host: "a.com", Port: 443, Password: "pw", Security: "xtls"}, []string{"xtls"}},
		{"trojan xhttp", "tag", &OutboundSpec{Protocol: contracts.ProtocolTrojan, Host: "a.com", Port: 443, Password: "pw", Transport: "xhttp"}, []string{"xhttp", "xray"}},

		// Shadowsocks rejections.
		{"ss missing method", "tag", &OutboundSpec{Protocol: contracts.ProtocolShadowsocks, Host: "a.com", Port: 8388, Password: "pw"}, []string{"method"}},
		{"ss missing password", "tag", &OutboundSpec{Protocol: contracts.ProtocolShadowsocks, Host: "a.com", Port: 8388, Method: "aes-256-gcm"}, []string{"password"}},
		{"ss unsupported plugin", "tag", &OutboundSpec{Protocol: contracts.ProtocolShadowsocks, Host: "a.com", Port: 8388, Method: "aes-256-gcm", Password: "pw", Plugin: "kcptun"}, []string{"kcptun"}},
		{"ss obfs-local invalid mode", "tag", &OutboundSpec{Protocol: contracts.ProtocolShadowsocks, Host: "a.com", Port: 8388, Method: "aes-256-gcm", Password: "pw", Plugin: "obfs-local", PluginOpts: map[string]string{"obfs": "quic"}}, []string{"quic"}},
		{"ss v2ray-plugin quic no tls", "tag", &OutboundSpec{Protocol: contracts.ProtocolShadowsocks, Host: "a.com", Port: 443, Method: "aes-256-gcm", Password: "pw", Plugin: "v2ray-plugin", PluginOpts: map[string]string{"mode": "quic"}}, []string{"tls"}},
		{"ss v2ray-plugin invalid mux", "tag", &OutboundSpec{Protocol: contracts.ProtocolShadowsocks, Host: "a.com", Port: 443, Method: "aes-256-gcm", Password: "pw", Plugin: "v2ray-plugin", PluginOpts: map[string]string{"mux": "abc"}}, []string{"mux"}},
		{"ss shadow-tls invalid version", "tag", &OutboundSpec{Protocol: contracts.ProtocolShadowsocks, Host: "a.com", Port: 443, Method: "aes-256-gcm", Password: "pw", Plugin: "shadow-tls", PluginOpts: map[string]string{"version": "4"}}, []string{"shadow-tls"}},

		// Hysteria2 rejections.
		{"hy2 missing password", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443}, []string{"password"}},
		{"hy2 unsupported obfs", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: "pw", Obfs: "xor"}, []string{"salamander", "gecko"}},
		{"hy2 salamander empty pass", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: "pw", Obfs: "salamander"}, []string{"obfs password"}},
		{"hy2 gecko empty pass", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: "pw", Obfs: "gecko"}, []string{"obfs password"}},
		{"hy2 bad port range inverted", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: "pw", Ports: "40000-20000"}, []string{"port range"}},
		{"hy2 bad port range empty token", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: "pw", Ports: "443,,500"}, []string{"port range"}},
		{"hy2 pinSHA256 64-hex rejected", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: "pw", PinSHA256: hex64}, []string{"spki", "mihomo"}},
		{"hy2 pinSHA256 sha256:hex rejected", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: "pw", PinSHA256: "sha256:" + hex64}, []string{"spki", "mihomo"}},
		{"hy2 pinSHA256 colon-hex rejected", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: "pw", PinSHA256: "AB:CD:EF"}, []string{"spki", "mihomo"}},

		// TUIC rejections.
		{"tuic missing creds", "tag", &OutboundSpec{Protocol: contracts.ProtocolTUIC, Host: "a.com", Port: 443, UUID: "11111111-1111-4111-8111-111111111111"}, []string{"password"}},
		{"tuic invalid uuid", "tag", &OutboundSpec{Protocol: contracts.ProtocolTUIC, Host: "a.com", Port: 443, UUID: "not-a-uuid", Password: "pw"}, []string{"uuid"}},
		{"tuic bad cc", "tag", &OutboundSpec{Protocol: contracts.ProtocolTUIC, Host: "a.com", Port: 443, UUID: "11111111-1111-4111-8111-111111111111", Password: "pw", CongestionControl: "reno"}, []string{"congestion_control"}},
		{"tuic bad udp_relay_mode", "tag", &OutboundSpec{Protocol: contracts.ProtocolTUIC, Host: "a.com", Port: 443, UUID: "11111111-1111-4111-8111-111111111111", Password: "pw", UDPRelayMode: "tcp"}, []string{"udp_relay_mode"}},

		// AnyTLS & HTTP rejections.
		{"anytls missing password", "tag", &OutboundSpec{Protocol: contracts.ProtocolAnyTLS, Host: "a.com", Port: 443}, []string{"password"}},
		{"anytls invalid utls fp", "tag", &OutboundSpec{Protocol: contracts.ProtocolAnyTLS, Host: "a.com", Port: 443, Password: "pw", Fingerprint: "PIN"}, []string{"utls"}},
		{"anytls short base64 spki pin", "tag", &OutboundSpec{Protocol: contracts.ProtocolAnyTLS, Host: "a.com", Port: 443, Password: "pw", PinSHA256: "AAAA"}, []string{"32-byte", "spki"}},
		{"hy2 short base64 spki pin", "tag", &OutboundSpec{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: "pw", PinSHA256: "AAAA"}, []string{"32-byte", "spki"}},
		{"http reality unsupported", "tag", &OutboundSpec{Protocol: contracts.ProtocolHTTP, Host: "a.com", Port: 443, Security: "reality"}, []string{"security"}},

		// Snell rejections.
		{"snell missing psk", "tag", &OutboundSpec{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4004, SnellVersion: 4}, []string{"psk"}},
		{"snell omitted version 0", "tag", &OutboundSpec{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4004, Password: "psk", SnellVersion: 0}, []string{"mihomo"}},
		{"snell v1", "tag", &OutboundSpec{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4001, Password: "psk", SnellVersion: 1}, []string{"v1", "mihomo"}},
		{"snell v2", "tag", &OutboundSpec{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4002, Password: "psk", SnellVersion: 2}, []string{"v2", "mihomo"}},
		{"snell v3", "tag", &OutboundSpec{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4003, Password: "psk", SnellVersion: 3}, []string{"v3", "mihomo"}},
		{"snell v5", "tag", &OutboundSpec{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4005, Password: "psk", SnellVersion: 5}, []string{"v5", "mihomo"}},
		{"snell v7", "tag", &OutboundSpec{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4007, Password: "psk", SnellVersion: 7}, []string{"7"}},
		{"snell v4 bad obfs", "tag", &OutboundSpec{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4004, Password: "psk", SnellVersion: 4, Obfs: "ws"}, []string{"obfs_mode"}},
		{"snell v6 rejects obfs", "tag", &OutboundSpec{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4006, Password: "psk", SnellVersion: 6, Obfs: "tls", ObfsHost: "bing.com"}, []string{"obfs"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := RenderSingboxOutbounds(tc.tag, tc.spec)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			lower := strings.ToLower(err.Error())
			for _, part := range tc.wantParts {
				if !strings.Contains(lower, strings.ToLower(part)) {
					t.Errorf("error %q should contain %q", err.Error(), part)
				}
			}
		})
	}
}

func TestRenderSingboxOutbounds_ErrorsNeverLeakSecrets(t *testing.T) {
	const (
		secretPass = "SECRET_PASSWORD_9911"
		secretUUID = "11112222-3333-4444-5555-666677778888"
		secretPSK  = "SECRET_SNELL_PSK_7722"
		secretObfs = "SECRET_OBFS_PASS_8833"
		secretSTLS = "SECRET_STLS_PASS_4455"
		secretPBK  = "SECRET_REALITY_PBK_5566"
		secretSID  = "deadbeefdeadbeefaa" // invalid >16 hex chars
	)
	specs := []*OutboundSpec{
		{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: secretUUID, Security: "xtls"},
		{Protocol: contracts.ProtocolVLess, Host: "a.com", Port: 443, UUID: secretUUID, Security: "reality", RealityPublicKey: secretPBK, RealityShortID: secretSID},
		{Protocol: contracts.ProtocolVMess, Host: "a.com", Port: 443, UUID: secretUUID, Transport: "xhttp"},
		{Protocol: contracts.ProtocolTrojan, Host: "a.com", Port: 443, Password: secretPass, Flow: "xtls-rprx-vision"},
		{Protocol: contracts.ProtocolShadowsocks, Host: "a.com", Port: 443, Method: "aes-256-gcm", Password: secretPass, Plugin: "shadow-tls", PluginOpts: map[string]string{"password": secretSTLS, "version": "9"}},
		{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: secretPass, Obfs: "xor", ObfsPassword: secretObfs},
		{Protocol: contracts.ProtocolHysteria2, Host: "a.com", Port: 443, Password: secretPass, PinSHA256: "bad:" + secretPass},
		{Protocol: contracts.ProtocolTUIC, Host: "a.com", Port: 443, UUID: "bad-" + secretPass, Password: secretPass},
		{Protocol: contracts.ProtocolAnyTLS, Host: "a.com", Port: 443, Password: secretPass, Fingerprint: "invalid-fp"},
		{Protocol: contracts.ProtocolAnyTLS, Host: "a.com", Port: 443, Password: secretPass, PinSHA256: "bad:" + secretPass},
		{Protocol: contracts.ProtocolSnell, Host: "a.com", Port: 4005, Password: secretPSK, SnellVersion: 5},
	}

	secrets := []string{secretPass, secretUUID, secretPSK, secretObfs, secretSTLS, secretPBK, secretSID}
	for i, s := range specs {
		_, err := RenderSingboxOutbounds("sec-tag", s)
		if err == nil {
			t.Fatalf("case %d: expected error", i)
		}
		for _, sec := range secrets {
			if strings.Contains(err.Error(), sec) {
				t.Errorf("case %d leaked secret %q in error %q", i, sec, err.Error())
			}
		}
	}
}

func TestRenderSingboxOutbounds_SingboxCheckValidation(t *testing.T) {
	singboxBin := findSingboxBinary(t)
	if singboxBin == "" {
		t.Skip("sing-box binary not present; skipping schema check")
	}

	realityPub := testSingboxRealityPubKey()
	spkiPin := testSingboxSPKIPin()
	ss2022Key := testSingboxSS2022Key(32)
	uiAEAD := base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:ss-secret-pass"))

	cases := []struct {
		name      string
		uri       string
		wantCount int
	}{
		{
			name:      "vless-reality-vision",
			uri:       "vless://11111111-1111-4111-8111-111111111111@exit.example.com:443?security=reality&type=tcp&sni=www.microsoft.com&fp=chrome&pbk=" + realityPub + "&sid=ab12cd34&flow=xtls-rprx-vision#VL-Real",
			wantCount: 1,
		},
		{
			name:      "vless-ws-tls",
			uri:       "vless://11111111-1111-4111-8111-111111111111@exit.example.com:443?security=tls&type=ws&path=%2Fws&host=ws.example.com&sni=exit.example.com&fp=firefox&alpn=http/1.1&insecure=1#VL-WS",
			wantCount: 1,
		},
		{
			name:      "vless-grpc-tls",
			uri:       "vless://11111111-1111-4111-8111-111111111111@exit.example.com:443?security=tls&type=grpc&serviceName=tun&sni=exit.example.com#VL-gRPC",
			wantCount: 1,
		},
		{
			name:      "vless-h2-http-tls",
			uri:       "vless://11111111-1111-4111-8111-111111111111@exit.example.com:443?security=tls&type=h2&path=%2Fh2&host=a.example.com,b.example.com&sni=exit.example.com#VL-H2",
			wantCount: 1,
		},
		{
			name:      "vless-httpupgrade-tls",
			uri:       "vless://11111111-1111-4111-8111-111111111111@exit.example.com:443?security=tls&type=httpupgrade&path=%2Fup&host=hu.example.com&sni=exit.example.com#VL-HU",
			wantCount: 1,
		},
		{
			name:      "vless-plain-tcp",
			uri:       "vless://11111111-1111-4111-8111-111111111111@exit.example.com:80?security=none&type=tcp#VL-Plain",
			wantCount: 1,
		},
		{
			name:      "vmess-ws-tls",
			uri:       "vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"v":"2","ps":"VM-WS","add":"exit.example.com","port":443,"id":"22222222-2222-4222-8222-222222222222","aid":0,"scy":"auto","net":"ws","path":"/vmws","host":"ws.example.com","tls":"tls","sni":"exit.example.com","alpn":"h2,http/1.1","allowInsecure":1}`)),
			wantCount: 1,
		},
		{
			name:      "vmess-httpupgrade-tls",
			uri:       "vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"v":"2","ps":"VM-HU","add":"exit.example.com","port":443,"id":"22222222-2222-4222-8222-222222222222","aid":0,"scy":"chacha20-poly1305","net":"httpupgrade","path":"/vmhu","host":"hu.example.com","tls":"tls","sni":"exit.example.com"}`)),
			wantCount: 1,
		},
		{
			name:      "vmess-h2-grpc",
			uri:       "vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"v":"2","ps":"VM-H2","add":"exit.example.com","port":443,"id":"22222222-2222-4222-8222-222222222222","aid":0,"scy":"aes-128-gcm","net":"h2","path":"/vmh2","host":"h2.example.com","tls":"tls","sni":"exit.example.com"}`)),
			wantCount: 1,
		},
		{
			name:      "trojan-tls-grpc",
			uri:       "trojan://tr-secret@exit.example.com:443?type=grpc&serviceName=trsvc&sni=exit.example.com&insecure=1#TR-gRPC",
			wantCount: 1,
		},
		{
			name:      "trojan-reality",
			uri:       "trojan://tr-secret@exit.example.com:443?security=reality&sni=www.microsoft.com&pbk=" + realityPub + "&sid=ab12#TR-Real",
			wantCount: 1,
		},
		{
			name:      "shadowsocks-aead",
			uri:       "ss://" + uiAEAD + "@exit.example.com:8388#SS-AEAD",
			wantCount: 1,
		},
		{
			name:      "shadowsocks-2022",
			uri:       "ss://2022-blake3-aes-256-gcm:" + url.QueryEscape(ss2022Key) + "@exit.example.com:8389#SS-2022",
			wantCount: 1,
		},
		{
			name:      "shadowsocks-obfs-local",
			uri:       "ss://" + uiAEAD + "@exit.example.com:8388?plugin=" + url.QueryEscape("simple-obfs;obfs=http;obfs-host=bing.com") + "#SS-Obfs",
			wantCount: 1,
		},
		{
			name:      "shadowsocks-v2ray-plugin",
			uri:       "ss://" + uiAEAD + "@exit.example.com:443?plugin=" + url.QueryEscape("v2ray-plugin;mode=websocket;tls;host=ws.example.com;path=/v2;insecure;mux=2") + "#SS-V2P",
			wantCount: 1,
		},
		{
			name:      "shadowsocks-shadowtls-detour",
			uri:       "ss://" + uiAEAD + "@exit.example.com:443?plugin=" + url.QueryEscape("shadow-tls;host=www.microsoft.com;passwd=stlspw;version=3") + "#SS-STLS",
			wantCount: 2,
		},
		{
			name:      "shadowsocks-shadowtls-detour-hostport",
			uri:       "ss://" + uiAEAD + "@exit.example.com:443?plugin=" + url.QueryEscape("shadow-tls;host=www.microsoft.com:443;passwd=stlspw;version=3") + "#SS-STLSPort",
			wantCount: 2,
		},
		{
			name:      "hysteria2-single-port-salamander-spki",
			uri:       "hy2://hy2pass@exit.example.com:443?sni=exit.example.com&alpn=h3&obfs=salamander&obfs-password=opw&pinSHA256=" + url.QueryEscape("sha256/"+spkiPin) + "#HY2-SPKI",
			wantCount: 1,
		},
		{
			name:      "hysteria2-gecko-obfs",
			uri:       "hy2://hy2pass@exit.example.com:443?sni=exit.example.com&obfs=gecko&obfs-password=opw#HY2-Gecko",
			wantCount: 1,
		},
		{
			name:      "hysteria2-mport-insecure",
			uri:       "hy2://hy2pass@exit.example.com:443?sni=exit.example.com&mport=443,20000-40000&insecure=1#HY2-MPort",
			wantCount: 1,
		},
		{
			name:      "tuic-full",
			uri:       "tuic://11111111-1111-4111-8111-111111111111:tuicpass@exit.example.com:443?sni=exit.example.com&alpn=h3&congestion_control=bbr&udp_relay_mode=quic&disable_sni=1&allow_insecure=1#TUIC",
			wantCount: 1,
		},
		{
			name:      "anytls-full",
			uri:       "anytls://anypass@exit.example.com:443?sni=exit.example.com&insecure=1&fp=chrome&hpkp=" + url.QueryEscape(spkiPin) + "&alpn=h2#AnyTLS",
			wantCount: 1,
		},
		{
			name:      "socks5-auth",
			uri:       "socks5://user1:pass1@exit.example.com:1080#S5-Auth",
			wantCount: 1,
		},
		{
			name:      "http-plain",
			uri:       "http://user1:pass1@exit.example.com:8080#HTTP",
			wantCount: 1,
		},
		{
			name:      "https-tls",
			uri:       "https://user1:pass1@exit.example.com:8443?sni=exit.example.com&insecure=1#HTTPS",
			wantCount: 1,
		},
		{
			name:      "snell-v4-obfs",
			uri:       "snell://snell-psk@exit.example.com:4004?version=4&obfs=tls&obfs-host=bing.com#Snell4",
			wantCount: 1,
		},
		{
			name:      "snell-v6",
			uri:       "snell://snell-psk@exit.example.com:4006?version=6#Snell6",
			wantCount: 1,
		},
	}

	tmpDir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := ParseURI(tc.uri)
			if err != nil {
				t.Fatalf("ParseURI(%s): %v", tc.name, err)
			}
			outTag := "__chain_out__:" + tc.name
			obs, err := RenderSingboxOutbounds(outTag, spec)
			if err != nil {
				t.Fatalf("RenderSingboxOutbounds(%s): %v", tc.name, err)
			}
			if len(obs) != tc.wantCount {
				t.Fatalf("len(obs) = %d, want %d", len(obs), tc.wantCount)
			}

			outbounds := append([]map[string]any{}, obs...)
			outbounds = append(outbounds, map[string]any{"type": "direct", "tag": "direct"})

			cfg := map[string]any{
				"log": map[string]any{"level": "error"},
				"dns": map[string]any{
					"servers": []map[string]any{{"type": "local", "tag": "local"}},
				},
				"inbounds": []map[string]any{
					{
						"type":        "socks",
						"tag":         "in-test",
						"listen":      "127.0.0.1",
						"listen_port": 18080,
					},
				},
				"outbounds": outbounds,
				"route": map[string]any{
					"default_domain_resolver": "local",
					"final":                   "direct",
					"rules": []map[string]any{
						{"inbound": []string{"in-test"}, "action": "route", "outbound": outTag},
					},
				},
			}
			data, err := json.MarshalIndent(cfg, "", "  ")
			if err != nil {
				t.Fatalf("json.MarshalIndent: %v", err)
			}
			cfgDir := filepath.Join(tmpDir, tc.name)
			if err := os.MkdirAll(cfgDir, 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			cfgPath := filepath.Join(cfgDir, "config.json")
			if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			out, runErr := exec.Command(singboxBin, "check", "-c", cfgPath, "-D", cfgDir).CombinedOutput()
			if runErr != nil {
				t.Fatalf("sing-box check failed for %s: %v\nconfig:\n%s\noutput:\n%s", tc.name, runErr, string(data), string(out))
			}
		})
	}
}
