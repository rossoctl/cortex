package cli

// The names agentop uses to find, start and stop the Cortex proxy. install.sh's
// proxy_running and pre_rename_proxy_running check the same names, so change
// both together. A core/audits rule fails on a bare "cortex" or "proxy.pid"
// literal in agentop's other source files.
const (
	// proxyBinary is the file name of the proxy in the bin directory.
	proxyBinary = "cortex"
	// preRenameBinary is the file name of the proxy in v0.7.0.
	preRenameBinary = "authbridge-proxy"
	// proxyPIDFile is the pid file of the unsupervised proxy, in the Cortex directory.
	proxyPIDFile = "proxy.pid"

	// pgrepProxyPattern is the `pgrep -f` pattern that finds a Cortex PROXY and not an
	// agentop command, for the remedies that tell a user to look for one by hand.
	//
	// `pgrep -x cortex` used to be enough. It is not any more: agentop is a shim that
	// execs `cortex agentop <sub>`, so every agentop command — the viewer, `exec`,
	// `service status` — runs under the process name cortex, and the old pattern lists
	// (or, after `kill $(...)`, stops) the user's own viewer as though it were a stray
	// proxy.
	//
	// The pattern works on what follows the binary name: a proxy takes flags, so
	// "cortex" is followed by " -…" to the end of the line, while an agentop command is
	// followed by " agentop …". docs/troubleshooting.md and docs/laptop-service.md use
	// this same string; a change here has to reach them, which is why it is a constant
	// rather than four literals.
	pgrepProxyPattern = `'cortex( -.*)?$'`
)
