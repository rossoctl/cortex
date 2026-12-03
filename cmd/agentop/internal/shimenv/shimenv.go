// Package shimenv holds what the agentop shim and the agentop commands have to
// agree about: the subcommand name that routes between them, and the two
// environment variables the shim uses to tell the commands how it was reached.
//
// Its own package because the two halves cannot otherwise share a constant: the shim
// (cmd/agentop) deliberately does not import the commands (cmd/agentop/cli), since
// linking every command into it would defeat the point of a shim, and two copies of
// a name is exactly the kind of thing that drifts. A few string constants cost
// nothing to link.
package shimenv

import (
	"os"
	"strings"
)

// Namespace is the subcommand that routes into the agentop commands: the shim execs
// `cortex agentop …`, and cmd/cortex dispatches on os.Args[1] == Namespace.
//
// Here rather than in each half, because a drift between them is silent and nasty:
// cortex would not recognise the word, parse it as a positional argument, and start
// the proxy instead of running the command. cmd/cortex cannot import this package —
// it is internal to cmd/agentop — so cli re-exports the value as cli.Namespace and
// cortex's agentopSubcommand is defined from that. One definition, two readers.
const Namespace = "agentop"

// Mark names a process the shim has exec'd, so that a "cortex" which is really
// another copy of the shim exits instead of exec'ing forever — a `cp agentop cortex`,
// or a PATH where something named cortex is the shim, would otherwise spin a laptop's
// CPU in an unbounded exec loop.
//
// Set by the shim in the environment it execs with (cmd/agentop/main.go), read by the
// shim at startup, and then removed by the commands before they do anything
// (cmd/agentop/cli.Main). The removal is the load-bearing half: `agentop exec --
// claude` hands its environment to the agent, and an agent that went on to run
// `agentop doctor` would otherwise inherit the mark and be refused.
const Mark = "CORTEX_AGENTOP_SHIM"

// InvokedAs carries the path the user actually ran, so a remedy the commands print
// names a command that exists.
//
// Without it, `agentop setup` ends its advice on "re-run:
// /Users/x/.local/bin/cortex agentop setup", because the shim sets argv[0] to the
// cortex it resolved — which is correct for `ps` and for what cortex reports about
// itself, and wrong for quoting back at a human. Removed with Mark, for the same
// reason.
const InvokedAs = "CORTEX_AGENTOP_INVOKED_AS"

// Marked is Mark's value when the shim sets it. Presence is what the guard tests,
// not this value: a stale or hand-set CORTEX_AGENTOP_SHIM=0 in someone's environment
// used to survive into every generation of the exec — Go returns the FIRST occurrence
// of a key and drops the duplicates, so appending "=1" to it changed nothing and the
// loop never terminated. Presence cannot be defeated that way.
const Marked = "1"

// IsMarked reports whether the shim has already exec'd this process.
//
// Presence, not value — see Marked. A caller that compared against Marked would
// reintroduce the loop.
func IsMarked(getenv func(string) (string, bool)) bool {
	_, ok := getenv(Mark)
	return ok
}

// ChildEnv is env with Mark and InvokedAs set to the given values, replacing any
// entry already there rather than appending one.
//
// Replacing is the point: os.Environ keeps the first occurrence of a duplicated key
// and syscall.Getenv reads the first, so an appended entry is silently discarded when
// the variable is already set. That is how the exec loop escaped the guard.
func ChildEnv(env []string, invokedAs string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && (k == Mark || k == InvokedAs) {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, Mark+"="+Marked)
	if invokedAs != "" {
		out = append(out, InvokedAs+"="+invokedAs)
	}
	return out
}

// Clear removes both variables from this process's environment, so nothing it starts
// inherits them. Called once by cli.Main.
func Clear() {
	_ = os.Unsetenv(Mark)
	_ = os.Unsetenv(InvokedAs)
}
