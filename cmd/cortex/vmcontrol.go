//go:build include_driver_moca

package main

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/rossoctl/cortex/cmd/agentop/cli"
	"github.com/rossoctl/cortex/core/listener/vmcontrol"
)

// The MOCA SBX VM control channel (#1477), configured env-only: the conformance
// harness drives it through MOCA_EGRESS_CONTROL_SOCK / _UIDS, and operator-facing
// YAML fields follow once there is an operator to configure them. Linked only
// into the hostegress build (include_driver_moca), and off there unless
// MOCA_EGRESS_CONTROL_SOCK names a path. vmcontrol_off.go stands in elsewhere.

const (
	envTenancy = "MOCA_TENANCY"
	// Taken from cli, not spelled again: cli.Main reads the same variable to decide
	// that a bare `cortex` on a moca host serves instead of opening the viewer, and two
	// copies of the literal can drift apart with nothing to catch it.
	envControlSock = cli.MocaControlSockEnv
	envControlUIDs = "MOCA_EGRESS_CONTROL_UIDS"
	// envEgressAllow is the MOCA egress contract's delivery channel: the
	// conformance harness arms the target's allow list by setting it, with no
	// config file involved. The name is that contract's, used verbatim.
	envEgressAllow = "MOCA_EGRESS_ALLOW"
	// The cap variables keep moca-egress's names, so one deployment
	// configures either proxy.
	envMaxConnsPerVM         = "MOCA_EGRESS_MAX_CONNS_PER_VM"
	envMaxRequestsPerSession = "MOCA_EGRESS_MAX_REQUESTS_PER_SESSION"
)

// controlConfig is the resolved VM control channel; a zero Socket means off.
type controlConfig struct {
	Socket      string
	AllowedUIDs []int
	Limits      vmcontrol.Limits // a zero field takes vmcontrol's default
	EgressAllow []string         // MOCA_EGRESS_ALLOW, split; never empty when Socket is set
}

// egressAllowEntries is the forward proxy's egress allow list: the config
// field when it names entries, else MOCA_EGRESS_ALLOW from cc.
func egressAllowEntries(configured []string, cc controlConfig) []string {
	if len(configured) > 0 {
		return configured
	}
	return cc.EgressAllow
}

// vmControlServer is the subset of the control server main needs — closing on
// shutdown, which unregisters every VM and waits for their aborted audit lines.
// An interface so the non-unix stub can exist without the package.
type vmControlServer interface{ Close() error }

// checkVMControlStarted fails the boot when the channel is configured but
// nothing started it, because the forward proxy role is off.
func checkVMControlStarted(cc controlConfig, srv vmControlServer) {
	if cc.Socket != "" && srv == nil {
		fatalf("vm control: %s is set but the forward proxy role is not enabled", envControlSock)
	}
}

// resolveControlConfig reads the VM control channel's environment through
// getenv. Every error names its variable; an unset MOCA_EGRESS_CONTROL_SOCK
// turns the whole channel off without looking at anything else, so the
// tenancy check only fires where MOCA actually deployed this proxy.
func resolveControlConfig(getenv func(string) string) (controlConfig, error) {
	var cc controlConfig
	cc.Socket = strings.TrimSpace(getenv(envControlSock))
	if cc.Socket == "" {
		// Earlier releases read MOCA_EGRESS_ALLOW without the socket. Say so, or
		// the deny-by-default list turns off in silence.
		if strings.TrimSpace(getenv(envEgressAllow)) != "" {
			slog.Warn("vm control: " + envEgressAllow + " is set but " + envControlSock + " is not; ignoring it (set listener.egress_allow_hosts)")
		}
		return cc, nil // feature off
	}
	// Tenancy is decided once, here, not per request: a Register carrying a
	// grant is refused by the registry with the same answer (MI1 S2).
	switch t := getenv(envTenancy); t {
	case "", "single":
	case "multi":
		return cc, fmt.Errorf("%s=multi: single-tenant only (MI1 S2)", envTenancy)
	default:
		return cc, fmt.Errorf("%s=%q: want unset or \"single\" (MI1 S2)", envTenancy, t)
	}
	// No default uid list: a control socket that admits nobody is a
	// misconfiguration, and one that admits everybody would be worse.
	raw := strings.TrimSpace(getenv(envControlUIDs))
	if raw == "" {
		return cc, fmt.Errorf("%s is required when %s is set", envControlUIDs, envControlSock)
	}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		uid, err := strconv.Atoi(item)
		if err != nil || uid < 0 {
			return cc, fmt.Errorf("%s: %q is not a non-negative integer", envControlUIDs, item)
		}
		cc.AllowedUIDs = append(cc.AllowedUIDs, uid)
	}
	// moca requires the allow list with the control socket; so does this driver.
	if cc.EgressAllow = resolveEgressAllow(nil, getenv); len(cc.EgressAllow) == 0 {
		return cc, fmt.Errorf("%s is required when %s is set", envEgressAllow, envControlSock)
	}
	var err error
	if cc.Limits.MaxConnsPerVM, err = positiveInt(getenv, envMaxConnsPerVM); err != nil {
		return cc, err
	}
	if cc.Limits.MaxRequestsPerSession, err = positiveInt(getenv, envMaxRequestsPerSession); err != nil {
		return cc, err
	}
	return cc, nil
}

// resolveEgressAllow picks the egress allow list's source: the config
// field when it names entries, else MOCA_EGRESS_ALLOW (comma-separated
// host:port) when that is set, else nothing — the feature off. Config
// wins over the env var so an operator who sets both gets one answer,
// and getenv is a parameter so tests drive it without touching the
// process environment.
func resolveEgressAllow(configured []string, getenv func(string) string) []string {
	if len(configured) > 0 {
		return configured
	}
	raw := strings.TrimSpace(getenv(envEgressAllow))
	if raw == "" {
		return nil
	}
	var entries []string
	for _, e := range strings.Split(raw, ",") {
		if e = strings.TrimSpace(e); e != "" {
			entries = append(entries, e)
		}
	}
	return entries
}

// positiveInt reads name as a positive integer; unset is 0.
func positiveInt(getenv func(string) string, name string) (int, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s=%q: want a positive integer", name, raw)
	}
	return n, nil
}
