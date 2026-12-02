//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
)

// handOver runs cortex as a child and returns its exit code.
//
// Windows has no exec that replaces the calling process, so this is the one place the
// shim is not transparent: there are two PIDs, and the shim stays alive as the parent
// for the whole command.
//
// A console Ctrl-C is delivered by Windows to every process in the console group, so
// the child already has it and nothing needs forwarding. But the shim is in that group
// too, and Go's default disposition for an unhandled interrupt is to exit — which
// would return the shell's prompt while cortex still owns the console and keeps
// painting, and would replace the child's exit code with the shim's. So the interrupt
// is CAUGHT AND DROPPED: notified, never acted on. The runtime absorbs it, Wait keeps
// running, and the child's own status is what comes back.
//
// Not signal.Ignore: that would set the disposition at the OS level, and the child
// would inherit it, so Ctrl-C would stop reaching cortex at all. The same reasoning,
// and the same distinction, as `agentop exec` makes for its child — see the long
// comment in cli/cmd_exec.go.
//
// Notify BEFORE Start, so an interrupt landing between them cannot hit the default
// disposition and kill the shim with the child already running.
//
// Stdio is inherited rather than piped, so the TUI gets the real console and nothing
// buffers output on the way through.
func handOver(bin string, argv, env []string) int {
	cmd := exec.Command(bin, argv[1:]...) //nolint:gosec // bin is resolved from PATH or beside this binary
	cmd.Args = argv
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	// Buffered, so one arriving before Wait is held rather than dropped. Nothing
	// reads the channel: being notified is the whole point, since that is what stops
	// the runtime from killing this process.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	defer signal.Stop(sigs)

	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			// The child's own status, including the 2 that an unknown flag exits
			// with and the codes `agentop setup` documents. Losing these would
			// make the shim visible to every script that branches on them.
			return ee.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "agentop: cannot run %s: %v\n", bin, err)
		return exitCannotExecute
	}
	return 0
}
