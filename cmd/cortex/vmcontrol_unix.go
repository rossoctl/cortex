//go:build unix && include_driver_moca

package main

import (
	"log/slog"
	"os"

	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/listener/vmcontrol"
)

// startVMControl brings up the VM control channel: the control socket vmpool
// hands per-VM egress listeners over, and a Registry binding each to fp. The
// registry's per-VM wrapper attaches a pipeline.Binding to each connection's
// requests, which makes which-socket-accepted-the-connection the session identity
// for everything a VM sends.
func startVMControl(cfg controlConfig, fp *forwardproxy.Server) vmControlServer {
	// A bridged tunnel holds its VM's conn slot as long as it is open. This
	// applies to every bridged tunnel the proxy serves.
	fp.BridgedIdleTimeout = vmcontrol.IdleTimeout
	reg := vmcontrol.NewRegistry(fp, vmcontrol.NewJSONSink(os.Stdout), cfg.Limits)
	srv, err := vmcontrol.NewServer(cfg.Socket, cfg.AllowedUIDs, reg)
	if err != nil {
		fatalf("vm control: %v", err)
	}
	go func() {
		if err := srv.Serve(); err != nil {
			fatalf("vm control: %v", err)
		}
	}()
	slog.Info("vm control listening — MOCA SBX per-VM egress sockets",
		"socket", cfg.Socket, "allowed_uids", cfg.AllowedUIDs,
		"max_conns_per_vm", reg.Limits().MaxConnsPerVM,
		"max_requests_per_session", reg.Limits().MaxRequestsPerSession)
	return srv
}
