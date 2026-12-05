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
	reg := vmcontrol.NewRegistry(fp, vmcontrol.NewJSONSink(os.Stdout), cfg.Limits)
	// Credentials (#2088): the token is read and the URL validated here, so
	// a broken setting fails the boot rather than the first lookup.
	if err := reg.SetCredentials(cfg.Creds); err != nil {
		fatalf("vm control: credentials: %v", err)
	}
	srv, err := vmcontrol.NewServer(cfg.Socket, cfg.AllowedUIDs, reg)
	if err != nil {
		fatalf("vm control: %v", err)
	}
	go func() {
		if err := srv.Serve(); err != nil {
			fatalf("vm control: %v", err)
		}
	}()
	// A request no VM sent is refused (403 no_binding): the control channel
	// is the only path into this proxy on a moca host.
	fp.RequireBinding = true
	slog.Info("vm control listening — MOCA SBX per-VM egress sockets",
		"socket", cfg.Socket, "allowed_uids", cfg.AllowedUIDs,
		"max_conns_per_vm", reg.Limits().MaxConnsPerVM,
		"max_requests_per_session", reg.Limits().MaxRequestsPerSession,
		"idle_timeout", cfg.Limits.IdleTimeout,
		"response_header_timeout", cfg.ResponseHeaderTimeout)
	return srv
}
