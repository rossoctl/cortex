//go:build !include_driver_moca

package main

import (
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/listener/egressallow"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
)

// A build without the moca driver has no VM control channel and ignores its
// settings, MOCA_EGRESS_CONTROL_* and MOCA_EGRESS_ALLOW among them. These
// stand in for what main.go calls.

// controlConfig is always zero here, so the channel is always off.
type controlConfig struct {
	Socket string
	// ResponseHeaderTimeout matches the moca driver's field so main.go reads
	// it in every build; it is always zero here.
	ResponseHeaderTimeout time.Duration
}

type vmControlServer interface{ Close() error }

// resolveControlConfig warns when the socket is set, which names the wrong
// binary on a MOCA host. It also warns when MOCA_EGRESS_ALLOW is set: earlier
// releases read it in every build, so ignoring it in silence would turn the
// deny-by-default list off with no sign.
func resolveControlConfig(getenv func(string) string) (controlConfig, error) {
	if getenv("MOCA_EGRESS_CONTROL_SOCK") != "" {
		slog.Warn("vm control: MOCA_EGRESS_CONTROL_SOCK is set but this build has no moca driver (build the hostegress profile); ignoring it")
	}
	if strings.TrimSpace(getenv("MOCA_EGRESS_ALLOW")) != "" {
		slog.Warn("vm control: MOCA_EGRESS_ALLOW is set but this build ignores it (set listener.egress_allow_hosts)")
	}
	return controlConfig{}, nil
}

// egressAllower is the config field: this build ignores MOCA_EGRESS_ALLOW.
func egressAllower(configured []string, _ controlConfig) (egressallow.Allower, int, error) {
	if len(configured) == 0 {
		return nil, 0, nil
	}
	m, err := egressallow.New(configured)
	if err != nil {
		return nil, 0, err
	}
	return m, len(configured), nil
}

// guardSettings, forwardOptions and checkGuard add nothing: this build has
// no driver settings.
func guardSettings(controlConfig, bool) ([]string, []egressguard.Option) { return nil, nil }

func forwardOptions(controlConfig) []forwardproxy.Option { return nil }

func checkGuard(controlConfig, bool) error { return nil }

// startVMControl is unreachable: main.go calls it only for a non-empty Socket.
func startVMControl(controlConfig, *forwardproxy.Server) vmControlServer { return nil }

func checkVMControlStarted(controlConfig, vmControlServer) {}

// builtinConfig has no config to offer, so --config stays required.
func builtinConfig(func(string) string, func() []string, func() ([]net.Addr, error)) ([]byte, bool, error) {
	return nil, false, nil
}
