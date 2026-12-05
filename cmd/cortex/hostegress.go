//go:build include_driver_moca

package main

import (
	_ "embed"
	"fmt"
	"log/slog"
	"net"
	"strings"
)

//go:embed hostegress.yaml
var hostEgressConfig []byte

// builtinConfig is the config for a start with no --config: hostegress.yaml when
// MOCA_EGRESS_CONTROL_SOCK is set, which is how moca starts its egress proxy. As
// moca's proxy does, it needs MOCA_EGRESS_ALLOW, and it needs the host's own
// addresses, which the egress guard refuses as destinations. It warns about the
// MOCA_EGRESS_ variables in environ it does not read.
func builtinConfig(getenv func(string) string, environ func() []string, interfaceAddrs func() ([]net.Addr, error)) ([]byte, bool, error) {
	if strings.TrimSpace(getenv(envControlSock)) == "" {
		return nil, false, nil
	}
	if len(resolveEgressAllow(nil, getenv)) == 0 {
		return nil, true, fmt.Errorf("%s is required with %s and no --config", envEgressAllow, envControlSock)
	}
	if _, err := interfaceAddrs(); err != nil {
		return nil, true, fmt.Errorf("the egress guard cannot read this host's addresses: %w", err)
	}
	if ignored := unreadMocaEnv(environ()); len(ignored) > 0 {
		slog.Warn("the built-in host-egress config reads none of these; set what they configure in a --config", "vars", ignored)
	}
	return hostEgressConfig, true, nil
}

// unreadMocaEnv names the MOCA_EGRESS_ variables set in environ that this build does not
// read, such as moca's resolver, permitted CIDRs and timeouts.
func unreadMocaEnv(environ []string) []string {
	read := map[string]bool{
		envControlSock: true, envControlUIDs: true, envEgressAllow: true,
		envMaxConnsPerVM: true, envMaxRequestsPerSession: true,
		envIdleTimeout: true, envRespHeaderTimeout: true,
		envResolver: true, envPermitCIDRs: true,
		// The credential settings are the driver's now (#2088); without
		// MOCA_EGRESS_CREDENTIALS_URL, resolveControlConfig fails the boot
		// over any of them, so none reaches this warning unread.
		envCredentialsURL: true, envCredentialsTokenFile: true, envCredentialsCA: true,
		envCredentialsTimeout: true, envNoneTTL: true, envCACertFile: true,
		envCAKeyFile: true, envUpstreamCA: true,
	}
	var names []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "MOCA_EGRESS_") && !read[name] {
			names = append(names, name)
		}
	}
	return names
}
