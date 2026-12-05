package main

import (
	"context"
	"net"
	"time"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/tlsbridge"
	"github.com/rossoctl/cortex/core/upstreamproxy"
)

// upstreamParent builds the parent proxy of listener.upstream_proxy. It
// returns nil, nil when the field is empty, and then it does not call getenv:
// a laptop never reads the proxy environment.
func upstreamParent(cfg *config.Config, getenv func(string) string) (*upstreamproxy.Parent, error) {
	if cfg.Listener.UpstreamProxy == "" {
		return nil, nil
	}
	return upstreamproxy.New(cfg.Listener.UpstreamProxy, getenv)
}

// bridgeUpstreamOptions are the options of the TLS bridge's re-origination
// client and of the praxis egress client. The dial goes through the egress
// guard when one is armed. With a parent, the client uses it as its proxy,
// and the dial to the parent itself skips the guard. With neither, there is
// no option for the guard: a nil DialContext is the transport's default dialer.
// Every dial then goes through the own-listener check (self).
func bridgeUpstreamOptions(egress *egressguard.Guard, parent *upstreamproxy.Parent, self *egressguard.Self, headerTimeout time.Duration) []tlsbridge.UpstreamOption {
	var guarded func(ctx context.Context, network, addr string) (net.Conn, error)
	if egress != nil {
		guarded = egress.DialContext
	}
	timeout := tlsbridge.WithResponseHeaderTimeout(headerTimeout)
	if parent == nil {
		return []tlsbridge.UpstreamOption{tlsbridge.WithDialContext(self.WrapDialContext(guarded)), timeout}
	}
	return []tlsbridge.UpstreamOption{tlsbridge.WithProxy(parent.Proxy), tlsbridge.WithDialContext(self.WrapDialContext(parent.DialContext(guarded))), timeout}
}
