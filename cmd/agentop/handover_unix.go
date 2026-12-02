//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

// handOver replaces this process with cortex.
//
// syscall.Exec, not a child process: there is then one PID from the shell's point of
// view, so Ctrl-C reaches the TUI, a SIGTERM from launchd or systemd reaches the
// proxy supervisor, `wait` in a script returns cortex's own status, and nothing has
// to forward signals or copy exit codes. It returns only when the exec itself failed.
// The exit code on failure is 126, the shell's "found but not executable": install.sh
// reads it as a staging directory mounted noexec and restages before asking again,
// and the common way for this exec to fail is exactly that.
func handOver(bin string, argv, env []string) int {
	err := syscall.Exec(bin, argv, env)
	fmt.Fprintf(os.Stderr, "agentop: cannot run %s: %v\n", bin, err)
	return exitCannotExecute
}
