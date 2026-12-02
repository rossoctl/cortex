package egressguard

import (
	"errors"
	"net"
	"testing"
)

// Self refuses this host, in every form an address can take, on one of its own ports, and
// nothing else: another port on loopback (a local model) and an address the host does not own
// stay dialable.
func TestSelf_RefusesThisHostOnItsOwnPorts(t *testing.T) {
	s := NewSelf([]int{47601, 0})
	s.ifaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	for _, tc := range []struct {
		ip     string
		port   int
		refuse bool
	}{
		{"127.0.0.1", 47601, true},
		{"127.3.4.5", 47601, true},
		{"::1", 47601, true},
		{"::ffff:127.0.0.1", 47601, true},
		{"64:ff9b::7f00:1", 47601, true}, // NAT64's form of 127.0.0.1
		{"0.0.0.0", 47601, true},
		{"::", 47601, true},
		{"192.0.2.10", 47601, true},  // one of this host's interface addresses
		{"192.0.2.11", 47601, false}, // a neighbour on the same subnet
		{"127.0.0.1", 11434, false},  // a local model on another port
		{"203.0.113.5", 47601, false},
		{"127.0.0.1", 0, false},
	} {
		ref := s.Refused("h", &net.TCPAddr{IP: net.ParseIP(tc.ip), Port: tc.port})
		if (ref != nil) != tc.refuse {
			t.Errorf("%s:%d: refused %v, want %v", tc.ip, tc.port, ref != nil, tc.refuse)
		}
	}
}

// A host whose addresses cannot be listed is taken to own the address, on its own ports only.
// A nil Self, and one with no ports, refuse nothing.
func TestSelf_FailsClosedAndNilRefusesNothing(t *testing.T) {
	s := NewSelf([]int{47601})
	s.ifaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("no table") }
	if s.Refused("h", &net.TCPAddr{IP: net.ParseIP("198.51.100.7"), Port: 47601}) == nil {
		t.Error("an unlistable host did not fail closed")
	}
	if s.Refused("h", &net.TCPAddr{IP: net.ParseIP("198.51.100.7"), Port: 443}) != nil {
		t.Error("another port was refused")
	}
	var none *Self
	if none.Refused("h", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 47601}) != nil {
		t.Error("a nil Self refused")
	}
	if NewSelf(nil).Refused("h", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 47601}) != nil {
		t.Error("a Self with no ports refused")
	}
}
