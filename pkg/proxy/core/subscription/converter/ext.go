package converter

import (
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
)

// Helpers for reading values out of SubscriptionSpec.Extensions (map[string]any).
// Shared by all converters (clash, surge, ...).

func extString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func extInt(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	if v, ok := m[key]; ok {
		switch val := v.(type) {
		case int:
			return val
		case int32:
			return int(val)
		case int64:
			return int(val)
		case uint:
			return int(val)
		case uint32:
			return int(val)
		case uint64:
			return int(val)
		case float32:
			return int(val)
		case float64:
			return int(val)
		case json.Number:
			if n, err := val.Int64(); err == nil {
				return int(n)
			}
			if f, err := val.Float64(); err == nil {
				return int(f)
			}
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil {
				return n
			}
		}
	}
	return 0
}

func extBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, ok := m[key]
	if !ok {
		return false
	}
	return anyToBool(v)
}

func anyToBool(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case string:
		s := strings.TrimSpace(strings.ToLower(val))
		return s == "true" || s == "1"
	case int:
		return val != 0
	case int32:
		return val != 0
	case int64:
		return val != 0
	case float32:
		return val != 0
	case float64:
		return val != 0
	case json.Number:
		if f, err := val.Float64(); err == nil {
			return f != 0
		}
	}
	return false
}

// extStringOrJoinSlice returns the value for key as a string: either the raw
// string value, or a comma-joined form if the underlying value is []string /
// []any. The []any branch covers values that arrive via YAML/JSON unmarshal into
// a generic map.
func extStringOrJoinSlice(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case []string:
		return strings.Join(val, ",")
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			parts = append(parts, fmt.Sprint(item))
		}
		return strings.Join(parts, ",")
	}
	return ""
}

func extStringSlice(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	switch val := v.(type) {
	case []string:
		var out []string
		for _, s := range val {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	case []any:
		var out []string
		for _, item := range val {
			if item == nil {
				continue
			}
			if trimmed := strings.TrimSpace(fmt.Sprint(item)); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	case string:
		if strings.TrimSpace(val) == "" {
			return nil
		}
		var out []string
		for _, part := range strings.Split(val, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
	return nil
}

func stripHostPort(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

type ssPluginInfo struct {
	Name           string
	Mode           string
	Host           string
	Path           string
	TLS            bool
	SkipCertVerify bool
	MUX            bool
	Password       string
	Version        int
}

func extractSSPlugin(ext map[string]any) ssPluginInfo {
	if ext == nil {
		return ssPluginInfo{}
	}
	var info ssPluginInfo
	rawPlugin := extString(ext, "plugin")
	if rawPlugin == "" {
		rawPlugin = extString(ext, "ss_plugin")
	}
	if idx := strings.IndexByte(rawPlugin, ';'); idx >= 0 {
		info.Name = strings.TrimSpace(rawPlugin[:idx])
		applySSPluginOptString(&info, rawPlugin[idx+1:])
	} else {
		info.Name = strings.TrimSpace(rawPlugin)
	}

	for _, optKey := range []string{"plugin_opts", "ss_plugin_opts"} {
		rawOpts, ok := ext[optKey]
		if !ok || rawOpts == nil {
			continue
		}
		switch m := rawOpts.(type) {
		case map[string]string:
			keys := sortedMapKeys(m)
			for _, k := range keys {
				applySSPluginKV(&info, k, m[k])
			}
		case map[string]any:
			keys := sortedMapKeys(m)
			for _, k := range keys {
				applySSPluginKV(&info, k, m[k])
			}
		case string:
			applySSPluginOptString(&info, m)
		}
	}

	if v := extString(ext, "plugin_mode"); v != "" {
		info.Mode = v
	}
	if v := extString(ext, "plugin_host"); v != "" {
		info.Host = v
	}
	if v := extString(ext, "plugin_path"); v != "" {
		info.Path = v
	}
	if extBool(ext, "plugin_tls") {
		info.TLS = true
	}
	if extBool(ext, "plugin_skip_cert_verify") {
		info.SkipCertVerify = true
	}
	if extBool(ext, "plugin_mux") {
		info.MUX = true
	}
	if v := extString(ext, "plugin_password"); v != "" {
		info.Password = v
	}
	if v := extInt(ext, "plugin_version"); v > 0 {
		info.Version = v
	}
	return info
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		pi := ssPluginKeyPriority(keys[i])
		pj := ssPluginKeyPriority(keys[j])
		if pi != pj {
			return pi < pj
		}
		return keys[i] < keys[j]
	})
	return keys
}

func ssPluginKeyPriority(k string) int {
	switch strings.TrimSpace(strings.ToLower(k)) {
	case "mode", "host", "password":
		return 0
	default:
		return 1
	}
}

func applySSPluginOptString(info *ssPluginInfo, raw string) {
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if eqIdx := strings.IndexByte(part, '='); eqIdx >= 0 {
			applySSPluginKV(info, part[:eqIdx], part[eqIdx+1:])
		} else {
			applySSPluginKV(info, part, "true")
		}
	}
}

func applySSPluginKV(info *ssPluginInfo, rawKey string, rawVal any) {
	if rawVal == nil {
		return
	}
	key := strings.TrimSpace(strings.ToLower(rawKey))
	switch key {
	case "mode", "obfs":
		if s := strings.TrimSpace(fmt.Sprint(rawVal)); s != "" && info.Mode == "" {
			info.Mode = s
		}
	case "host", "obfs-host":
		if s := strings.TrimSpace(fmt.Sprint(rawVal)); s != "" && info.Host == "" {
			info.Host = s
		}
	case "path":
		if s := strings.TrimSpace(fmt.Sprint(rawVal)); s != "" && info.Path == "" {
			info.Path = s
		}
	case "tls":
		if s, ok := rawVal.(string); ok && s == "" {
			info.TLS = true
		} else if anyToBool(rawVal) {
			info.TLS = true
		}
	case "skip-cert-verify", "skip_cert_verify":
		if anyToBool(rawVal) {
			info.SkipCertVerify = true
		}
	case "mux":
		if s, ok := rawVal.(string); ok && s == "" {
			info.MUX = true
		} else if anyToBool(rawVal) {
			info.MUX = true
		}
	case "password", "passwd":
		if s := fmt.Sprint(rawVal); s != "" && info.Password == "" {
			info.Password = s
		}
	case "version":
		if info.Version == 0 {
			info.Version = extInt(map[string]any{"v": rawVal}, "v")
		}
	}
}
