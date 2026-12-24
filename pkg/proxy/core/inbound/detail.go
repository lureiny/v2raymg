// Package inbound defines the generic inbound abstraction layer.
package inbound

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

const redactedPlaceholder = "[REDACTED]"

// TransportSecurityProvider is an optional interface implemented by Inbound
// implementations that expose transport and security modes directly.
type TransportSecurityProvider interface {
	Transport() contracts.Transport
	Security() contracts.Security
}

// ChainSummarizer extracts a credential-free (protocol, target) summary from
// a raw outbound chain URI.
type ChainSummarizer func(rawURI string) (protocol, target string)

// Detail is the unified, container-agnostic inspection representation of an
// inbound configuration, combining generic fields, chain/visibility metadata,
// cloned extensions, and raw container-native JSON.
type Detail struct {
	Container     contracts.ContainerType `json:"container"`
	Tag           string                  `json:"tag"`
	Protocol      contracts.Protocol      `json:"protocol"`
	Port          uint32                  `json:"port"`
	ListenAddr    string                  `json:"listen_addr"`
	Transport     contracts.Transport     `json:"transport,omitempty"`
	Security      contracts.Security      `json:"security,omitempty"`
	InboundType   contracts.InboundType   `json:"inbound_type"`
	Groups        []string                `json:"groups,omitempty"`
	Remark        string                  `json:"remark,omitempty"`
	OutboundTag   string                  `json:"outbound_tag,omitempty"`
	UploadBps     int64                   `json:"upload_bps,omitempty"`
	DownloadBps   int64                   `json:"download_bps,omitempty"`
	ChainProtocol string                  `json:"chain_protocol,omitempty"`
	ChainTarget   string                  `json:"chain_target,omitempty"`
	ChainRef      *contracts.ChainRef     `json:"chain_ref,omitempty"`
	Extensions    map[string]any          `json:"extensions,omitempty"`
	Native        json.RawMessage         `json:"native,omitempty"`
}

// BuildDetail builds a defensive Detail snapshot from containerType, inb, and
// optional InboundMeta. Raw chain URIs are never placed into Detail; when
// InboundType is InboundTypeChain, summarizeChain is used to populate only
// ChainProtocol and ChainTarget.
func BuildDetail(containerType contracts.ContainerType, inb Inbound, meta *contracts.InboundMeta, summarizeChain ChainSummarizer) (*Detail, error) {
	if isNilInbound(inb) {
		return nil, errors.New("inbound must not be nil")
	}

	rawNative, err := inb.ToNative()
	if err != nil {
		return nil, err
	}
	if !json.Valid(rawNative) {
		return nil, fmt.Errorf("inbound %q returned invalid native JSON", inb.Tag())
	}
	nativeCopy := make(json.RawMessage, len(rawNative))
	copy(nativeCopy, rawNative)

	cfg := inb.Config()
	tag := inb.Tag()
	if tag == "" && cfg != nil {
		tag = cfg.Tag
	}
	protocol := inb.Protocol()
	if protocol == "" && cfg != nil {
		protocol = cfg.Protocol
	}
	port := inb.Port()
	if port == 0 && cfg != nil {
		port = cfg.Port
	}
	listenAddr := inb.ListenAddr()
	if listenAddr == "" && cfg != nil {
		listenAddr = cfg.ListenAddr
	}

	var cfgExt map[string]any
	if cfg != nil {
		cfgExt = cfg.Extensions
	}
	extensions := cloneAndMergeExtensions(cfgExt, inb.Extra())

	var transport contracts.Transport
	var security contracts.Security
	if tsp, ok := inb.(TransportSecurityProvider); ok {
		transport = tsp.Transport()
		security = tsp.Security()
	}
	if transport == "" {
		if s := stringFromMap(extensions, "transport"); s != "" {
			transport = contracts.Transport(s)
		}
	}
	if security == "" {
		if s := stringFromMap(extensions, "security"); s != "" {
			security = contracts.Security(s)
		}
	}

	inboundType := contracts.InboundTypeDirect
	var groups []string
	var remark string
	var outboundTag string
	var chainProtocol, chainTarget string
	var chainRef *contracts.ChainRef
	if meta != nil {
		if normalized, normErr := contracts.NormalizeInboundType(string(meta.InboundType)); normErr == nil {
			inboundType = normalized
		} else if meta.InboundType != "" {
			inboundType = meta.InboundType
		}
		if len(meta.Groups) > 0 {
			groups = slices.Clone(meta.Groups)
		}
		remark = meta.Remark
		if inboundType == contracts.InboundTypeChain {
			outboundTag = meta.OutboundTag
			if summarizeChain != nil && meta.ChainOutboundURI != "" {
				chainProtocol, chainTarget = summarizeChain(meta.ChainOutboundURI)
			}
			if meta.ChainRef != nil && !meta.ChainRef.IsEmpty() {
				chainRef = meta.ChainRef.Clone()
			}
		}
	}

	return &Detail{
		Container:     containerType,
		Tag:           tag,
		Protocol:      protocol,
		Port:          port,
		ListenAddr:    listenAddr,
		Transport:     transport,
		Security:      security,
		InboundType:   inboundType,
		Groups:        groups,
		Remark:        remark,
		OutboundTag:   outboundTag,
		ChainProtocol: chainProtocol,
		ChainTarget:   chainTarget,
		ChainRef:      chainRef,
		Extensions:    extensions,
		Native:        nativeCopy,
	}, nil
}

// SanitizeDetailJSONForMCP parses a serialized Detail JSON object, []Detail JSON
// array, or legacy arbitrary JSON object, deep-copies its structure, and
// recursively redacts sensitive credential keys inside native, extensions, and
// top-level legacy objects. Empty input returns ""; malformed or non-container
// JSON fails safe without leaking raw secrets.
func SanitizeDetailJSONForMCP(rawJSON string) string {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		return ""
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()

	var root any
	if err := dec.Decode(&root); err != nil {
		return redactedPlaceholder
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return redactedPlaceholder
	}

	var sanitized any
	switch v := root.(type) {
	case nil:
		return "null"
	case map[string]any:
		sanitized = sanitizeMapForMCP(v, sanitizeContext{})
	case []any:
		sanitized = sanitizeSliceForMCP(v, sanitizeContext{}, false)
	default:
		return redactedPlaceholder
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(sanitized); err != nil {
		return redactedPlaceholder
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func isNilInbound(inb Inbound) bool {
	if inb == nil {
		return true
	}
	rv := reflect.ValueOf(inb)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
		return rv.IsNil()
	default:
		return false
	}
}

func cloneAndMergeExtensions(cfgExt, extra map[string]any) map[string]any {
	if len(cfgExt) == 0 && len(extra) == 0 {
		return nil
	}
	merged := make(map[string]any, len(cfgExt)+len(extra))
	for k, v := range cfgExt {
		merged[k] = deepCloneAny(v)
	}
	for k, v := range extra {
		merged[k] = deepCloneAny(v)
	}
	stripChainURIs(merged)
	if len(merged) == 0 {
		return nil
	}
	return merged
}

func stripChainURIs(v any) {
	switch typed := v.(type) {
	case map[string]any:
		for k, val := range typed {
			if isChainURIKey(k) {
				delete(typed, k)
				continue
			}
			stripChainURIs(val)
		}
	case map[string]string:
		for k := range typed {
			if isChainURIKey(k) {
				delete(typed, k)
			}
		}
	case []any:
		for _, item := range typed {
			stripChainURIs(item)
		}
	case []map[string]any:
		for _, item := range typed {
			stripChainURIs(item)
		}
	case []map[string]string:
		for _, item := range typed {
			stripChainURIs(item)
		}
	}
}

func isChainURIKey(k string) bool {
	return strings.EqualFold(k, "chain_uri") || strings.EqualFold(k, "chain_outbound_uri")
}

func deepCloneAny(v any) any {
	if v == nil {
		return nil
	}
	switch typed := v.(type) {
	case map[string]any:
		if typed == nil {
			return map[string]any(nil)
		}
		cp := make(map[string]any, len(typed))
		for k, val := range typed {
			cp[k] = deepCloneAny(val)
		}
		return cp
	case map[string]string:
		if typed == nil {
			return map[string]string(nil)
		}
		cp := make(map[string]string, len(typed))
		for k, val := range typed {
			cp[k] = val
		}
		return cp
	case []any:
		if typed == nil {
			return []any(nil)
		}
		cp := make([]any, len(typed))
		for i, item := range typed {
			cp[i] = deepCloneAny(item)
		}
		return cp
	case []string:
		return slices.Clone(typed)
	case []byte:
		return slices.Clone(typed)
	case []map[string]any:
		if typed == nil {
			return []map[string]any(nil)
		}
		cp := make([]map[string]any, len(typed))
		for i, item := range typed {
			if item == nil {
				cp[i] = nil
				continue
			}
			cp[i] = deepCloneAny(item).(map[string]any)
		}
		return cp
	default:
		return deepCloneReflect(v)
	}
}

func deepCloneReflect(v any) any {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			return v
		}
		cp := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			mk := cloneReflectElem(iter.Key(), rv.Type().Key())
			mv := cloneReflectElem(iter.Value(), rv.Type().Elem())
			cp.SetMapIndex(mk, mv)
		}
		return cp.Interface()
	case reflect.Slice:
		if rv.IsNil() {
			return v
		}
		cp := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
		elemType := rv.Type().Elem()
		for i := 0; i < rv.Len(); i++ {
			cp.Index(i).Set(cloneReflectElem(rv.Index(i), elemType))
		}
		return cp.Interface()
	default:
		return v
	}
}

func cloneReflectElem(src reflect.Value, targetType reflect.Type) reflect.Value {
	if !src.CanInterface() {
		return src
	}
	cloned := deepCloneAny(src.Interface())
	if cloned == nil {
		return reflect.Zero(targetType)
	}
	cv := reflect.ValueOf(cloned)
	if cv.Type().AssignableTo(targetType) {
		return cv
	}
	return src
}

func stringFromMap(m map[string]any, key string) string {
	if len(m) == 0 {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.String {
		return rv.String()
	}
	return ""
}

type sanitizeContext struct {
	inEntry        bool
	inCert         bool
	inECH          bool
	inQuicSettings bool
	inKcpSettings  bool
	inSettings     bool
	inAccount      bool
	inExtensions   bool
}

func sanitizeMapForMCP(m map[string]any, ctx sanitizeContext) map[string]any {
	var hasCertField, hasUserField, hasPassField bool
	for k := range m {
		switch normalizeSecretKey(k) {
		case "certificate", "certificatefile", "certificatepath":
			hasCertField = true
		case "user", "username":
			hasUserField = true
		case "pass":
			hasPassField = true
		}
	}

	certCtx := ctx.inCert || hasCertField
	accountCtx := ctx.inAccount || (hasUserField && hasPassField)

	out := make(map[string]any, len(m))
	for k, v := range m {
		norm := normalizeSecretKey(k)
		if isSensitiveCredentialKey(norm) ||
			(ctx.inEntry && norm == "id") ||
			((certCtx || ctx.inQuicSettings || ctx.inECH) && norm == "key") ||
			((ctx.inKcpSettings || ctx.inExtensions) && norm == "seed") ||
			(accountCtx && norm == "pass") {
			if isEmptyJSONValue(v) {
				out[k] = cloneJSONValue(v)
			} else {
				out[k] = redactedPlaceholder
			}
			continue
		}

		switch norm {
		case "clients":
			switch typed := v.(type) {
			case []any:
				out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inEntry: true, inExtensions: ctx.inExtensions}, false)
			case map[string]any:
				out[k] = sanitizeMapForMCP(typed, sanitizeContext{inExtensions: ctx.inExtensions})
			default:
				out[k] = cloneJSONValue(v)
			}
			continue
		case "users":
			switch typed := v.(type) {
			case map[string]any:
				out[k] = sanitizeUsersMapForMCP(typed, ctx.inExtensions)
			case []any:
				out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inEntry: true, inExtensions: ctx.inExtensions}, true)
			default:
				out[k] = cloneJSONValue(v)
			}
			continue
		case "certificates", "tls", "tlssettings":
			switch typed := v.(type) {
			case []any:
				out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inCert: true, inExtensions: ctx.inExtensions}, false)
			case map[string]any:
				out[k] = sanitizeMapForMCP(typed, sanitizeContext{inCert: true, inExtensions: ctx.inExtensions})
			default:
				out[k] = cloneJSONValue(v)
			}
			continue
		case "ech":
			switch typed := v.(type) {
			case map[string]any:
				out[k] = sanitizeMapForMCP(typed, sanitizeContext{inECH: true, inExtensions: ctx.inExtensions})
			case []any:
				out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inECH: true, inExtensions: ctx.inExtensions}, false)
			default:
				out[k] = cloneJSONValue(v)
			}
			continue
		case "quicsettings":
			switch typed := v.(type) {
			case map[string]any:
				out[k] = sanitizeMapForMCP(typed, sanitizeContext{inQuicSettings: true, inExtensions: ctx.inExtensions})
			case []any:
				out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inQuicSettings: true, inExtensions: ctx.inExtensions}, false)
			default:
				out[k] = cloneJSONValue(v)
			}
			continue
		case "kcpsettings":
			switch typed := v.(type) {
			case map[string]any:
				out[k] = sanitizeMapForMCP(typed, sanitizeContext{inKcpSettings: true, inExtensions: ctx.inExtensions})
			case []any:
				out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inKcpSettings: true, inExtensions: ctx.inExtensions}, false)
			default:
				out[k] = cloneJSONValue(v)
			}
			continue
		case "settings":
			switch typed := v.(type) {
			case map[string]any:
				out[k] = sanitizeMapForMCP(typed, sanitizeContext{inSettings: true, inExtensions: ctx.inExtensions})
			case []any:
				out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inSettings: true, inExtensions: ctx.inExtensions}, false)
			default:
				out[k] = cloneJSONValue(v)
			}
			continue
		case "accounts":
			if ctx.inSettings {
				switch typed := v.(type) {
				case []any:
					out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inAccount: true, inExtensions: ctx.inExtensions}, false)
				case map[string]any:
					out[k] = sanitizeMapForMCP(typed, sanitizeContext{inAccount: true, inExtensions: ctx.inExtensions})
				default:
					out[k] = cloneJSONValue(v)
				}
				continue
			}
		case "extensions":
			switch typed := v.(type) {
			case map[string]any:
				out[k] = sanitizeMapForMCP(typed, sanitizeContext{inExtensions: true})
			case []any:
				out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inExtensions: true}, false)
			default:
				out[k] = cloneJSONValue(v)
			}
			continue
		}

		childCtx := sanitizeContext{inExtensions: ctx.inExtensions}
		switch typed := v.(type) {
		case map[string]any:
			out[k] = sanitizeMapForMCP(typed, childCtx)
		case []any:
			out[k] = sanitizeSliceForMCP(typed, childCtx, false)
		default:
			out[k] = v
		}
	}
	return out
}

func sanitizeUsersMapForMCP(m map[string]any, inExtensions bool) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch typed := v.(type) {
		case map[string]any:
			out[k] = sanitizeMapForMCP(typed, sanitizeContext{inEntry: true, inExtensions: inExtensions})
		case []any:
			out[k] = sanitizeSliceForMCP(typed, sanitizeContext{inEntry: true, inExtensions: inExtensions}, true)
		default:
			if isEmptyJSONValue(v) {
				out[k] = v
			} else {
				out[k] = redactedPlaceholder
			}
		}
	}
	return out
}

func sanitizeSliceForMCP(s []any, ctx sanitizeContext, redactScalars bool) []any {
	out := make([]any, len(s))
	for i, item := range s {
		switch typed := item.(type) {
		case map[string]any:
			out[i] = sanitizeMapForMCP(typed, ctx)
		case []any:
			out[i] = sanitizeSliceForMCP(typed, ctx, redactScalars)
		default:
			if redactScalars && !isEmptyJSONValue(item) {
				out[i] = redactedPlaceholder
			} else {
				out[i] = item
			}
		}
	}
	return out
}

func cloneJSONValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(typed))
		for k, val := range typed {
			cp[k] = cloneJSONValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(typed))
		for i, item := range typed {
			cp[i] = cloneJSONValue(item)
		}
		return cp
	default:
		return v
	}
}

func normalizeSecretKey(key string) string {
	lower := strings.ToLower(key)
	if !strings.ContainsAny(lower, "_-") {
		return lower
	}
	var b strings.Builder
	b.Grow(len(lower))
	for i := 0; i < len(lower); i++ {
		c := lower[i]
		if c == '_' || c == '-' {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isSensitiveCredentialKey(normalizedKey string) bool {
	switch normalizedKey {
	case "password",
		"passwd",
		"psk",
		"privatekey",
		"realityprivatekey",
		"mldsa65seed",
		"realitymldsa65seed",
		"secretkey",
		"echserverkeys",
		"obfspassword",
		"trafficstatssecret",
		"authtoken",
		"chainuri",
		"chainoutbounduri",
		"uuid":
		return true
	default:
		return false
	}
}

func isEmptyJSONValue(v any) bool {
	switch val := v.(type) {
	case nil:
		return true
	case string:
		return val == ""
	case []any:
		return len(val) == 0
	case map[string]any:
		return len(val) == 0
	default:
		return false
	}
}
