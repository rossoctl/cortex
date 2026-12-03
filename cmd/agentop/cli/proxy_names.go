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
	// execs `cortex <command>`, so every agentop command — the viewer, `exec`,
	// `service status` — runs under the process name cortex, and the old pattern lists
	// (or, after `kill $(...)`, stops) the user's own viewer as though it were a stray
	// proxy.
	//
	// Two halves, and both are load-bearing.
	//
	// ^([^ ]*/)? anchors on the PROGRAM word: cortex, optionally behind a path, at the
	// start of the command line. Without the anchor the pattern matched any command
	// line ENDING in "cortex" — `tmux new -s cortex`, `nvim ~/src/cortex`,
	// `tail -f /var/log/cortex`, even `/usr/bin/notcortex --config` — and
	// docs/troubleshooting.md pipes this into `kill`, so a user with a checkout or a
	// tmux session of that name would have lost their editor or their tmux server.
	// `pgrep -x cortex` matched on the process NAME and so never had this problem;
	// dropping to -f is what opened it.
	//
	// The second half separates a proxy from any other command. A proxy is reached
	// two ways, and both must match: `cortex serve …` (what units and docs use now)
	// and the legacy flags-only `cortex -…` (what every released version accepts, and
	// what install.ps1 and setup's own calls still use). Everything else — the bare
	// viewer, `cortex observe`, `cortex doctor`, `cortex service status` — must not.
	//
	// It misses a proxy whose own path contains a space. Accepted: this is a remedy a
	// human runs and reads, not a programmatic probe.
	//
	// docs/troubleshooting.md and docs/laptop-service.md embed this same string, and
	// TestDocsUseTheProxyPgrepPattern fails if they drift.
	pgrepProxyPattern = `'^([^ ]*/)?cortex( serve( .*)?| -.*)$'`
)
