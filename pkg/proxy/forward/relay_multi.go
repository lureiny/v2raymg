package forward

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
)

// relayChild is one member of a multiRelay together with its criticality.
type relayChild struct {
	relay    Relay
	optional bool // best-effort: a Start failure is logged and skipped, not fatal
}

// multiRelay fans a single logical forward rule across multiple bound sockets
// (e.g. an IPv4 wildcard plus an IPv6 wildcard for dual-stack listening). All
// child relays share the rule's TrafficCounter and user-level limiters, so
// counting and client limits behave as one rule regardless of which socket a
// connection arrived on.
//
// It satisfies the Relay interface so DefaultForwardManager can store it in the
// same single-relay slot as a plain TCP/UDP relay.
type multiRelay struct {
	children []relayChild
	started  []Relay // children that started successfully (populated by Start)
}

func newMultiRelay(children []relayChild) *multiRelay {
	return &multiRelay{children: children}
}

// Start starts each child in order. A required child failing (or any child
// failing with EADDRINUSE, even if optional) rolls back every already-started
// child and returns the error so AddRule can retry on another port instead of
// leaving a half-bound dual-stack listener. An optional child failing for any
// other reason is logged and skipped (e.g. binding [::] on an IPv6-disabled
// host). Start succeeds as long as at least one child came up.
//
// When every child is optional and every one fails, the returned error WRAPS all
// of them. That matters beyond diagnostics: AddRule decides whether to retry on a
// different port by testing the chain for EADDRINUSE, so discarding the children's
// errors here would silently disable the retry for every dual-stack rule. It also
// made a real CI failure undiagnosable — a bare "no listener could be started"
// cannot distinguish a port conflict from a host with no IPv6 stack.
func (m *multiRelay) Start() error {
	var optionalErrs []error
	for _, c := range m.children {
		if err := c.relay.Start(); err != nil {
			if c.optional && !isAddrInUse(err) {
				log.Warn("[ForwardManager] optional listener unavailable, skipping",
					"addr", c.relay.ListenAddr(), "err", err)
				optionalErrs = append(optionalErrs, fmt.Errorf("%s: %w", c.relay.ListenAddr(), err))
				continue
			}
			for _, s := range m.started {
				s.Stop()
			}
			m.started = nil
			return err
		}
		m.started = append(m.started, c.relay)
	}
	if len(m.started) == 0 {
		return fmt.Errorf("no listener could be started: %w", errors.Join(optionalErrs...))
	}
	return nil
}

// Stop stops every successfully-started child. Idempotent per child.
func (m *multiRelay) Stop() {
	for _, s := range m.started {
		s.Stop()
	}
}

// ListenAddr returns the comma-joined bound addresses of the started children.
func (m *multiRelay) ListenAddr() string {
	addrs := make([]string, 0, len(m.started))
	for _, s := range m.started {
		addrs = append(addrs, s.ListenAddr())
	}
	return strings.Join(addrs, ",")
}

// Compile-time interface conformance check.
var _ Relay = (*multiRelay)(nil)
