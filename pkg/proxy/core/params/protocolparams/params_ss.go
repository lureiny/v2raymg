package protocolparams

import (
	"encoding/base64"
	"fmt"
)

// SS2022CipherKeySize returns the exact raw PSK byte length required for an
// SS-2022 cipher name, and reports whether cipher is one of the supported
// SS-2022 inbound ciphers.
func SS2022CipherKeySize(cipher string) (int, bool) {
	switch cipher {
	case "2022-blake3-aes-128-gcm":
		return 16, true
	case "2022-blake3-aes-256-gcm", "2022-blake3-chacha20-poly1305":
		return 32, true
	default:
		return 0, false
	}
}

// ValidateSS2022Cipher verifies that cipher is an exact match for one of the
// three SS-2022 inbound ciphers. Classic AEAD/stream ciphers are rejected.
func ValidateSS2022Cipher(cipher string) error {
	if _, ok := SS2022CipherKeySize(cipher); !ok {
		return fmt.Errorf("%w: shadowsocks inbound is SS-2022-only (supported: 2022-blake3-aes-128-gcm, 2022-blake3-aes-256-gcm, 2022-blake3-chacha20-poly1305), got %q",
			ErrProtocolNotSupported, cipher)
	}
	return nil
}

// ValidateSS2022Password verifies that password is valid standard base64
// decoding to the exact byte length required by the SS-2022 cipher.
func ValidateSS2022Password(cipher, password string) error {
	keyLen, ok := SS2022CipherKeySize(cipher)
	if !ok {
		return ValidateSS2022Cipher(cipher)
	}
	decoded, err := base64.StdEncoding.DecodeString(password)
	if err != nil {
		return fmt.Errorf("%w: shadowsocks %s requires a standard base64-encoded %d-byte key (invalid base64)",
			ErrInvalidCombination, cipher, keyLen)
	}
	if len(decoded) != keyLen {
		return fmt.Errorf("%w: shadowsocks %s requires a %d-byte base64 key, got %d bytes",
			ErrInvalidCombination, cipher, keyLen, len(decoded))
	}
	return nil
}

// parseSS fills the SS slot of a ProtocolParams from the raw request map.
//
// Contract:
//
//   - KeyPassword and KeyCipher (or alias KeyMethod) are required — FillDefaults
//     fills both if the caller omitted them (default cipher is
//     "2022-blake3-aes-256-gcm"). Only SS-2022 ciphers and matching 16B/32B
//     standard base64 keys are accepted.
//   - KeyUDP defaults to true. Shadowsocks is almost always used with UDP;
//     callers that want TCP-only must explicitly pass udp=false.
//   - KeyPlugin is optional. When present, the individual plugin-opts keys
//     (KeyPluginMode, KeyPluginHost, KeyPluginPath, KeyPluginTLS,
//     KeyPluginPassword, KeyPluginVersion) are read and stored in
//     SSParams.PluginOpts using their canonical short names ("mode", "host",
//     "path", "tls", "password", "version").
//   - Shadowsocks has no pluggable transport or TLS layer at the ProtocolParams
//     level; pp.Transport and pp.Security are left nil.
//
// Plugin notes:
//   - obfs-local: uses "mode" (http|tls) and optionally "host".
//   - v2ray-plugin: uses "mode" (websocket|quic), "path", "host", "tls".
//   - shadow-tls: uses "host" (target), "password", "version" (2 or 3).
//     shadow-tls is a separate proxy layer; the plugin info is for subscription
//     (client-side config) only — the mihomo listener itself runs plain SS.
//   - kcp-tun is out of scope (separate task).
func parseSS(raw map[string]any, pp *ProtocolParams) error {
	password, err := requireString(raw, KeyPassword)
	if err != nil {
		return fmt.Errorf("shadowsocks: %w", err)
	}

	cipher, err := requireAliasString(raw, KeyCipher, KeyMethod)
	if err != nil {
		return fmt.Errorf("shadowsocks: %w", err)
	}
	if err := ValidateSS2022Cipher(cipher); err != nil {
		return err
	}
	if err := ValidateSS2022Password(cipher, password); err != nil {
		return err
	}

	udp := true
	if v, ok := raw[KeyUDP]; ok {
		switch vv := v.(type) {
		case bool:
			udp = vv
		case string:
			switch vv {
			case "false", "0":
				udp = false
			case "true", "1":
				udp = true
				// empty string or unrecognised value: leave default (true)
			}
		}
	}

	ss := &SSParams{
		Password: password,
		Cipher:   cipher,
		UDP:      udp,
	}

	if plugin := optionalString(raw, KeyPlugin); plugin != "" {
		ss.Plugin = plugin
		ss.PluginOpts = parseSSPluginOpts(raw)
	}

	pp.SS = ss
	return nil
}

// parseSSPluginOpts collects the flat plugin-opt keys from the raw map into a
// canonical map[string]string keyed by mihomo plugin-opts names.
func parseSSPluginOpts(raw map[string]any) map[string]string {
	opts := make(map[string]string)
	if mode := optionalString(raw, KeyPluginMode); mode != "" {
		opts["mode"] = mode
	}
	if host := optionalString(raw, KeyPluginHost); host != "" {
		opts["host"] = host
	}
	if path := optionalString(raw, KeyPluginPath); path != "" {
		opts["path"] = path
	}
	switch v := raw[KeyPluginTLS].(type) {
	case bool:
		if v {
			opts["tls"] = "true"
		}
	case string:
		if v == "true" || v == "1" {
			opts["tls"] = "true"
		}
	}
	if pwd := optionalString(raw, KeyPluginPassword); pwd != "" {
		opts["password"] = pwd
	}
	if ver := optionalString(raw, KeyPluginVersion); ver != "" {
		opts["version"] = ver
	}
	if len(opts) == 0 {
		return nil
	}
	return opts
}

// requireAliasString reads a required string value from primaryKey or aliasKey
// without mutating raw, rejecting conflicting non-empty values.
func requireAliasString(raw map[string]any, primaryKey, aliasKey string) (string, error) {
	if v, ok := raw[primaryKey]; ok && v != nil {
		if _, isStr := v.(string); !isStr {
			return "", fmt.Errorf("%w: %q must be string, got %T", ErrMissingRequired, primaryKey, v)
		}
	}
	if v, ok := raw[aliasKey]; ok && v != nil {
		if _, isStr := v.(string); !isStr {
			return "", fmt.Errorf("%w: %q must be string, got %T", ErrMissingRequired, aliasKey, v)
		}
	}
	val, err := optionalAliasString(raw, primaryKey, aliasKey)
	if err != nil {
		return "", err
	}
	if val == "" {
		return "", fmt.Errorf("%w: %q", ErrMissingRequired, primaryKey)
	}
	return val, nil
}
