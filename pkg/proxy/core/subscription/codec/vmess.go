package codec

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// VMessNode is the decoded form of a vmess:// URI.
//
// Security values: "tls" / "" (no TLS).
// Transport values: "tcp" / "ws" / "h2" / "grpc" / "xhttp".
// HeaderType is the VMess "type" field (TCP header obfuscation), distinct from
// Transport; Decode normalizes the default "none" to "".
//
// Host handling: VMess carries server address in the JSON "add" field and the
// transport-level Host (ws/h2/xhttp) in the JSON "host" field, so neither
// passes through the URL authority. The package-level hostPort helper (which
// brackets IPv6 literals per RFC 3986) is therefore NOT used for VMess —
// IPv6 addresses go into JSON as-is, without brackets.
type VMessNode struct {
	NodeName string
	Host     string
	Port     uint32
	UUID     string
	AlterId  int    // 0 for AEAD; non-zero for legacy mode
	Cipher   string // "scy" cipher field, e.g. "auto", "aes-128-gcm", "chacha20-poly1305"

	Security       string
	SNI            string
	ALPN           []string
	Fingerprint    string // uTLS fingerprint (not TLS cert pinning)
	SkipCertVerify bool

	HeaderType string

	Transport string

	WSPath string
	WSHost string

	H2Path string
	H2Host string

	GRPCServiceName string

	HTTPUpgradePath string
	HTTPUpgradeHost string

	XHTTPPath string
	XHTTPHost string
}

func (n *VMessNode) Protocol() contracts.Protocol { return contracts.ProtocolVMess }

type vmessEncodeBody struct {
	V             string `json:"v"`
	PS            string `json:"ps"`
	Add           string `json:"add"`
	Port          string `json:"port"`
	ID            string `json:"id"`
	Aid           string `json:"aid"`
	Scy           string `json:"scy,omitempty"`
	Net           string `json:"net"`
	Type          string `json:"type"`
	Host          string `json:"host,omitempty"`
	Path          string `json:"path,omitempty"`
	TLS           string `json:"tls,omitempty"`
	SNI           string `json:"sni,omitempty"`
	ALPN          string `json:"alpn,omitempty"`
	FP            string `json:"fp,omitempty"`
	AllowInsecure bool   `json:"allowInsecure,omitempty"`
}

func (n *VMessNode) Encode() string {
	// VMess JSON requires a "type" field; most clients default it to "none".
	// The field is only meaningful with net=tcp; other transports ignore it.
	headerType := n.HeaderType
	if headerType == "" {
		headerType = "none"
	}
	b := vmessEncodeBody{
		V:    "2",
		PS:   n.NodeName,
		Add:  n.Host,
		Port: strconv.FormatUint(uint64(n.Port), 10),
		ID:   n.UUID,
		Aid:  strconv.Itoa(n.AlterId),
		Scy:  n.Cipher,
		Type: headerType,
		SNI:  n.SNI,
		ALPN: strings.Join(n.ALPN, ","),
		FP:   n.Fingerprint,
	}
	if n.Security == "tls" {
		b.TLS = "tls"
		b.AllowInsecure = n.SkipCertVerify
	}

	// VMess wire format requires a non-empty `net`. We keep "" as the internal
	// canonical (so round-trip preserves it), but emit "tcp" on the wire so
	// clients like sing-box / shadowrocket that reject empty net still accept
	// the URI.
	if n.Transport == "" {
		b.Net = "tcp"
	} else {
		b.Net = n.Transport
	}

	switch n.Transport {
	case "ws":
		b.Path = n.WSPath
		b.Host = n.WSHost
	case "h2", "http":
		b.Net = "h2"
		b.Path = n.H2Path
		b.Host = n.H2Host
	case "grpc":
		b.Path = n.GRPCServiceName
	case "httpupgrade":
		b.Net = "httpupgrade"
		b.Path = n.HTTPUpgradePath
		b.Host = n.HTTPUpgradeHost
	case "xhttp", "splithttp":
		b.Net = "xhttp"
		b.Path = n.XHTTPPath
		b.Host = n.XHTTPHost
	}

	data, _ := json.Marshal(b)
	return "vmess://" + base64.StdEncoding.EncodeToString(data)
}

// vmessDecodeBody tolerates port/aid being either a JSON number or string,
// and allowInsecure being bool, number (1/0), or string ("1"/"true").
type vmessDecodeBody struct {
	PS            string `json:"ps"`
	Add           string `json:"add"`
	Port          any    `json:"port"`
	ID            string `json:"id"`
	Aid           any    `json:"aid"`
	Scy           string `json:"scy"`
	Net           string `json:"net"`
	Type          string `json:"type"`
	Host          string `json:"host"`
	Path          string `json:"path"`
	TLS           string `json:"tls"`
	SNI           string `json:"sni"`
	ALPN          any    `json:"alpn"`
	FP            string `json:"fp"`
	AllowInsecure any    `json:"allowInsecure"`
}

func DecodeVMess(uri string) (*VMessNode, error) {
	body := strings.TrimPrefix(uri, "vmess://")
	if strings.HasPrefix(strings.ToLower(uri), "vmess://") {
		body = uri[len("vmess://"):]
	}
	var raw []byte
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.RawURLEncoding,
	} {
		if d, err := enc.DecodeString(body); err == nil {
			raw = d
			break
		}
	}
	if raw == nil {
		return nil, fmt.Errorf("vmess: base64 decode failed")
	}

	var b vmessDecodeBody
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("vmess: invalid JSON: %w", err)
	}
	host, err := validateVMessHost(b.Add)
	if err != nil {
		return nil, err
	}
	if b.ID == "" {
		return nil, fmt.Errorf("vmess: empty UUID (id)")
	}
	port, err := parseAnyValidPort(b.Port)
	if err != nil {
		return nil, err
	}

	headerType := b.Type
	if headerType == "none" {
		// "none" is the canonical default; normalize to "" for a single form.
		headerType = ""
	}
	// Collapse wire-level "tcp" (VMess default) back to canonical empty, and
	// canonicalize "http" → "h2" here so Encode/Decode are symmetric when a
	// caller constructs VMessNode{Transport: "http"} directly.
	transport := strings.ToLower(strings.TrimSpace(b.Net))
	switch transport {
	case "tcp":
		transport = ""
	case "http":
		transport = "h2"
	case "splithttp":
		transport = "xhttp"
	}
	n := &VMessNode{
		NodeName:    b.PS,
		Host:        host,
		Port:        port,
		UUID:        b.ID,
		AlterId:     anyToInt(b.Aid),
		Cipher:      b.Scy,
		SNI:         b.SNI,
		ALPN:        anyToStringList(b.ALPN),
		Fingerprint: b.FP,
		HeaderType:  headerType,
		Transport:   transport,
	}
	if strings.EqualFold(strings.TrimSpace(b.TLS), "tls") {
		n.Security = "tls"
		n.SkipCertVerify = anyToBool(b.AllowInsecure)
	}

	switch transport {
	case "ws":
		n.WSPath = b.Path
		n.WSHost = b.Host
	case "h2":
		n.H2Path = b.Path
		n.H2Host = b.Host
	case "grpc":
		n.GRPCServiceName = b.Path
	case "httpupgrade":
		n.HTTPUpgradePath = b.Path
		n.HTTPUpgradeHost = b.Host
	case "xhttp":
		n.XHTTPPath = b.Path
		n.XHTTPHost = b.Host
	}

	return n, nil
}

func anyToBool(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case float64:
		return val != 0
	case int:
		return val != 0
	case int64:
		return val != 0
	case string:
		s := strings.TrimSpace(strings.ToLower(val))
		return s == "true" || s == "1" || s == "yes"
	}
	return false
}

// parseAnyValidPort validates VMess port values (JSON numbers or decimal strings)
// within the valid TCP/UDP port range [1, 65535].
func parseAnyValidPort(v any) (uint32, error) {
	switch val := v.(type) {
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) || val < 1 || val > 65535 || val != float64(uint32(val)) {
			return 0, fmt.Errorf("vmess: missing or invalid port")
		}
		return uint32(val), nil
	case int:
		if val < 1 || val > 65535 {
			return 0, fmt.Errorf("vmess: missing or invalid port")
		}
		return uint32(val), nil
	case int64:
		if val < 1 || val > 65535 {
			return 0, fmt.Errorf("vmess: missing or invalid port")
		}
		return uint32(val), nil
	case string:
		return parseValidPort("vmess", strings.TrimSpace(val))
	}
	return 0, fmt.Errorf("vmess: missing or invalid port")
}

func validateVMessHost(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("vmess: missing server address (add)")
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		inner := raw[1 : len(raw)-1]
		if err := validateAuthorityHost("vmess", raw, inner); err != nil {
			return "", err
		}
		return inner, nil
	}
	if err := validateAuthorityHost("vmess", raw, raw); err != nil {
		return "", err
	}
	return raw, nil
}

func anyToInt(v any) int {
	switch val := v.(type) {
	case float64:
		return int(val)
	case string:
		n, _ := strconv.Atoi(val)
		return n
	}
	return 0
}

func anyToStringList(v any) []string {
	switch val := v.(type) {
	case string:
		if strings.TrimSpace(val) == "" {
			return nil
		}
		var out []string
		for _, part := range strings.Split(val, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		var out []string
		for _, item := range val {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	case []string:
		var out []string
		for _, item := range val {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
	return nil
}
