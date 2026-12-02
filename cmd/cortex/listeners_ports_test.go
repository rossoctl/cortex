package main

import (
	"net"
	"slices"
	"testing"

	"github.com/rossoctl/cortex/core/config"
)

// ports reports every reserved socket's port as bound, so the own-listener check covers a
// listener configured on port 0 too.
func TestReservedListeners_PortsAreTheBoundOnes(t *testing.T) {
	r, err := reserveListeners([]config.PlannedListener{{Name: "session-api", Addr: "127.0.0.1:0"}, {Name: "health", Addr: "127.0.0.1:0"}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.closeAll()
	var want []int
	for _, ln := range r {
		want = append(want, ln.Addr().(*net.TCPAddr).Port)
	}
	got := r.ports()
	slices.Sort(got)
	slices.Sort(want)
	if len(got) != 2 || !slices.Equal(got, want) || got[0] == 0 {
		t.Fatalf("ports = %v, want the bound ports %v", got, want)
	}
}
