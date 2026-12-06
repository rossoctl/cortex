//go:build unix && include_driver_moca

package main

import (
	"log/slog"
	"os"

	"github.com/rossoctl/cortex/cmd/cortex/internal/vmcontrol"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
)

// startVMControl brings up the VM control channel: the control socket vmpool
// hands per-VM egress listeners over, and a Registry binding each to fp. The
// registry's per-VM wrapper attaches a pipeline.Binding to each connection's
// requests, which makes which-socket-accepted-the-connection the session identity
// for everything a VM sends.
func startVMControl(cfg controlConfig, fp *forwardproxy.Server) vmControlServer {
	// Auditing must never stall the proxy: the sink queues and a stalled
	// stdout (journald) drops with an audit_dropped count instead. Close
	// flushes, after the server's Close has unregistered every VM (#2089).
	sink := vmcontrol.NewAsyncSink(vmcontrol.NewJSONSink(os.Stdout), 0)
	reg := vmcontrol.NewRegistry(fp, sink, cfg.Limits)
	// Credentials (#2088): the token is read and the URL validated here, so
	// a broken setting fails the boot rather than the first lookup.
	if err := reg.SetCredentials(cfg.Creds); err != nil {
		fatalf("vm control: credentials: %v", err)
	}
	srv, err := vmcontrol.NewServer(cfg.Socket, cfg.AllowedUIDs, reg)
	if err != nil {
		fatalf("vm control: %v", err)
	}
	// The async sink's Close is on the wrapper, not the AuditSink interface,
	// so the flush rides the server's own close (moca's CloseAudit shape).
	if c, ok := sink.(interface{ Close() error }); ok {
		srv.SetSinkCloser(c)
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
