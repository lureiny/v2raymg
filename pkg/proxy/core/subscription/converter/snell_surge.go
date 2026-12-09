package converter

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func resolveSnellVersion(ext map[string]any) int {
	version := extInt(ext, "version")
	if version <= 0 {
		return 5
	}
	return version
}

// normalizeSnellSurgeObfs validates Snell obfuscation against protocol version
// per Surge client docs: ""/"off"/"none" omits obfs; "http" is allowed on v1-v5;
// "tls" is allowed on v1-v3; v6+ and unknown modes are rejected.
func normalizeSnellSurgeObfs(version int, rawObfs string) (string, bool) {
	obfs := strings.ToLower(strings.TrimSpace(rawObfs))
	switch obfs {
	case "", "off", "none":
		return "", true
	case "http":
		if version >= 6 {
			return "", false
		}
		return "http", true
	case "tls":
		if version >= 4 {
			return "", false
		}
		return "tls", true
	default:
		return "", false
	}
}

func (c *SurgeConverter) convertSnell(spec contracts.SubscriptionSpec) string {
	return c.convertSnellWithName(spec, c.nodeName(spec, "SNELL"))
}

func (c *SurgeConverter) convertSnellWithName(spec contracts.SubscriptionSpec, name string) string {
	version := resolveSnellVersion(spec.Extensions)
	obfs, ok := normalizeSnellSurgeObfs(version, extString(spec.Extensions, "obfs"))
	if !ok {
		return ""
	}
	parts := []string{
		fmt.Sprintf("%s = snell", name),
		spec.Host,
		strconv.FormatUint(uint64(spec.Port), 10),
		fmt.Sprintf("psk=%s", spec.Password),
		fmt.Sprintf("version=%d", version),
	}
	if obfs != "" {
		parts = append(parts, fmt.Sprintf("obfs=%s", obfs))
		if obfsHost := strings.TrimSpace(extString(spec.Extensions, "obfs_host")); obfsHost != "" {
			parts = append(parts, fmt.Sprintf("obfs-host=%s", obfsHost))
		}
	}
	return strings.Join(parts, ", ")
}
