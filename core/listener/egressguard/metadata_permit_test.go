package egressguard

import (
	"context"
	"testing"
)

// TestCheckAddr_MocaMetadataNotPermittable: moca's always-refused cloud set —
// Alibaba 100.100.100.200, Azure 168.63.129.16, broadcast — must stay refused
// under a permit that covers it (clawgenti review of #2384).
func TestCheckAddr_MocaMetadataNotPermittable(t *testing.T) {
	for _, c := range []struct{ permit, addr string }{
		{"100.64.0.0/10", "100.100.100.200:80"}, // Alibaba IMDS sits in permit-able CGNAT
		{"100.100.100.200/32", "100.100.100.200:80"},
		{"168.63.129.16/32", "168.63.129.16:80"},
		{"fd00::/8", "[fd00:ec2::254]:80"},
		{"0.0.0.0/0", "255.255.255.255:80"},
	} {
		g, err := New([]string{c.permit})
		if err != nil {
			t.Fatalf("New(%s): %v", c.permit, err)
		}
		if _, err := g.CheckAddr(context.Background(), "tcp", c.addr); err == nil {
			t.Errorf("CheckAddr(%q) with permit %s = nil, want a Refusal", c.addr, c.permit)
		}
	}
}
