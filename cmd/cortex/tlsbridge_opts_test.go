package main

import (
	"reflect"
	"testing"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// Every interception key in the tls_bridge block reaches the Decision (#2149): a key that
// decodes and is then dropped here looks configured and does nothing.
func TestBridgeDecisionOpts_CarriesEveryKey(t *testing.T) {
	got := bridgeDecisionOpts(&config.TLSBridgeConfig{
		Ports:                 []int{443, 9443},
		PassthroughHosts:      []string{"pinned.example.com"},
		PassthroughHostsExtra: []string{"github.example.com"},
		FailClosed:            true,
	})
	want := tlsbridge.DecisionOpts{
		Ports:          map[int]bool{443: true, 9443: true},
		SkipHosts:      []string{"pinned.example.com"},
		ExtraSkipHosts: []string{"github.example.com"},
		FailClosed:     true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bridgeDecisionOpts = %+v, want %+v", got, want)
	}
	// The ports and the two lists keep nil as nil: NewDecision reads nil as "unset".
	if got := bridgeDecisionOpts(&config.TLSBridgeConfig{}); got.Ports != nil || got.SkipHosts != nil || got.ExtraSkipHosts != nil {
		t.Errorf("an empty block gave %+v, want every field unset", got)
	}
}
