package singbox

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
)

func requirePort(params map[string]any, key string) (uint32, error) {
	v, ok := params[key]
	if !ok {
		return 0, fmt.Errorf("singbox: param %q required", key)
	}
	switch vv := v.(type) {
	case uint32:
		if vv > 65535 {
			return 0, fmt.Errorf("singbox: param %q out of range [0,65535]: %d", key, vv)
		}
		return vv, nil
	case uint16:
		return uint32(vv), nil
	case uint:
		if vv > 65535 {
			return 0, fmt.Errorf("singbox: param %q out of range [0,65535]: %d", key, vv)
		}
		return uint32(vv), nil
	case int:
		if vv < 0 || vv > 65535 {
			return 0, fmt.Errorf("singbox: param %q out of range [0,65535]: %d", key, vv)
		}
		return uint32(vv), nil
	case int32:
		if vv < 0 || vv > 65535 {
			return 0, fmt.Errorf("singbox: param %q out of range [0,65535]: %d", key, vv)
		}
		return uint32(vv), nil
	case int64:
		if vv < 0 || vv > 65535 {
			return 0, fmt.Errorf("singbox: param %q out of range [0,65535]: %d", key, vv)
		}
		return uint32(vv), nil
	case float64:
		if vv != float64(uint32(vv)) || vv < 0 || vv > 65535 {
			return 0, fmt.Errorf("singbox: param %q must be integer in [0,65535]: %v", key, vv)
		}
		return uint32(vv), nil
	default:
		return 0, fmt.Errorf("singbox: param %q must be numeric, got %T", key, v)
	}
}

func isLoopbackListen(addr string) bool {
	trimmed := strings.Trim(strings.TrimSpace(addr), "[]")
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}

func wrapProtocolParamsError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, protocolparams.ErrProtocolNotSupported),
		errors.Is(err, protocolparams.ErrInvalidCombination):
		return fmt.Errorf("%w: %w", ErrProtocolNotSupported, err)
	case errors.Is(err, protocolparams.ErrMissingRequired):
		return fmt.Errorf("%w: %w", ErrMissingCredential, err)
	default:
		return err
	}
}

func fastAddBuildInbound(tag string, params map[string]any) (*SingboxInbound, error) {
	pp, err := protocolparams.Parse(params)
	if err != nil {
		return nil, wrapProtocolParamsError(err)
	}
	pp.Tag = tag
	return FromProtocolParams(pp)
}

// FromProtocolParams constructs and validates a SingboxInbound from parsed ProtocolParams.
func FromProtocolParams(pp *protocolparams.ProtocolParams) (*SingboxInbound, error) {
	if pp == nil {
		return nil, fmt.Errorf("singbox: nil ProtocolParams")
	}
	if pp.Tag == "" {
		return nil, fmt.Errorf("singbox: tag required")
	}
	inb := NewSingboxInboundFromProtocolParams(pp)

	if pp.ListenAddr != "" && !isLoopbackListen(pp.ListenAddr) {
		log.Warnf("singbox: inbound %q listen_addr=%q is non-loopback; forward layer is the sanctioned external ingress path", pp.Tag, pp.ListenAddr)
	}

	if err := inb.Validate(); err != nil {
		return nil, err
	}
	return inb, nil
}
