package egressguard

import (
	"context"
	"net"
	"net/netip"
	"time"
)

// Self refuses a connection that reached this process's own listeners: this host (a loopback
// address, the unspecified address, or one of its interface addresses) on one of the ports
// this process listens on. A proxy relays clients to upstreams, and this process's own
// listeners are not upstreams.
//
// ALWAYS ON, unlike Guard: it costs one check per dial, and no deployment relays a client to
// the proxy's own API, health or stats ports. And no permit opens it: a permit of
// 127.0.0.1/32 for a local model covers that model, not this process's own ports on 127.0.0.1.
//
// CHECKED ON THE CONNECTION, after the dial: the peer address the kernel connected to, not a
// name or a resolution. So no spelling of the destination gets past it (a name that resolves to
// loopback, a DNS answer that changes between two lookups, 0.0.0.0, an IPv4-mapped or NAT64
// form, a decimal or octal IPv4 that a resolver accepts), and the dial itself is unchanged:
// the dialer's own resolution and its fallback across a name's addresses. A refused
// connection is closed before a byte is written to it.
//
// A nil *Self refuses nothing.
type Self struct {
	ports map[int]bool
	// ifaceAddrs enumerates this host's interface addresses; a field so a test can supply them.
	ifaceAddrs func() ([]net.Addr, error)
}

// NewSelf builds a Self for the ports this process listens on. A port of 0 is ignored.
func NewSelf(ports []int) *Self {
	s := &Self{ports: map[int]bool{}, ifaceAddrs: net.InterfaceAddrs}
	for _, p := range ports {
		if p > 0 {
			s.ports[p] = true
		}
	}
	return s
}

// Refused reports the Refusal for a connection whose peer is remote, or nil when the proxy may
// use it. host names the destination as the request named it, for the error.
func (s *Self) Refused(host string, remote net.Addr) *Refusal {
	if s == nil || len(s.ports) == 0 {
		return nil
	}
	tcp, ok := remote.(*net.TCPAddr)
	if !ok || !s.ports[tcp.Port] {
		return nil
	}
	ip, ok := netip.AddrFromSlice(tcp.IP)
	if !ok {
		return nil
	}
	ip = ip.Unmap().WithZone("")
	if embedded, ok := nat64Embedded(ip); ok {
		ip = embedded
	}
	if ip.IsLoopback() || ip.IsUnspecified() {
		return &Refusal{Host: host, Addr: ip}
	}
	enumerate := s.ifaceAddrs
	if enumerate == nil {
		enumerate = net.InterfaceAddrs
	}
	ifaces, err := enumerate()
	if err != nil || hostOwns(ip, ifaces) {
		// Fail closed: a port of this process's, at an address the host may own.
		return &Refusal{Host: host, Addr: ip}
	}
	return nil
}

// check closes conn and returns the Refusal when conn reached this process's listeners.
func (s *Self) check(host string, conn net.Conn) (net.Conn, error) {
	if ref := s.Refused(host, conn.RemoteAddr()); ref != nil {
		_ = conn.Close()
		return nil, ref
	}
	return conn, nil
}

// WrapDialContext returns dial with the check after it: dialer-shaped, for http.Transport and
// the TLS bridge's re-origination client. A nil dial is a plain net.Dialer's. A nil *Self
// returns dial as it is.
func (s *Self) WrapDialContext(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	if s == nil {
		return dial
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return s.check(addr, conn)
	}
}

// WrapDialTimeout is WrapDialContext for a net.DialTimeout-shaped dial (the CONNECT tunnel's).
func (s *Self) WrapDialTimeout(dial func(network, addr string, timeout time.Duration) (net.Conn, error)) func(network, addr string, timeout time.Duration) (net.Conn, error) {
	if s == nil {
		return dial
	}
	return func(network, addr string, timeout time.Duration) (net.Conn, error) {
		conn, err := dial(network, addr, timeout)
		if err != nil {
			return nil, err
		}
		return s.check(addr, conn)
	}
}
