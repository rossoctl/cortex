package main

import (
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// bridgeDecisionOpts is the interception policy the tls_bridge block asks for: its ports
// (nil, NewDecision's {443, 8443}, when none are listed), passthrough_hosts,
// passthrough_hosts_extra and fail_closed. A test holds it to every field, so a key that
// decodes but never reaches the bridge fails there.
func bridgeDecisionOpts(b *config.TLSBridgeConfig) tlsbridge.DecisionOpts {
	var ports map[int]bool
	if len(b.Ports) > 0 {
		ports = make(map[int]bool, len(b.Ports))
		for _, p := range b.Ports {
			ports[p] = true
		}
	}
	return tlsbridge.DecisionOpts{
		Ports:          ports,
		SkipHosts:      b.PassthroughHosts,
		ExtraSkipHosts: b.PassthroughHostsExtra,
		FailClosed:     b.FailClosed,
	}
}
