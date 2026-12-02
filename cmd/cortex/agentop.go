package main

import agentopcli "github.com/rossoctl/cortex/cmd/agentop/cli"

// agentopSubcommand is the first argument that routes into agentop's commands.
//
// Taken from the commands themselves, not spelled again here: the shim builds its argv
// from the same constant (cmd/agentop/internal/shimenv.Namespace, which cli re-exports
// because cmd/cortex cannot import an internal package). Two copies would be a silent
// failure — cortex would not recognise the word, read it as a positional argument, and
// start the proxy instead of running the command.
const agentopSubcommand = agentopcli.Namespace

// isAgentopInvocation reports whether args — os.Args — names the agentop namespace.
//
// A function, so that the test asserts the condition production runs rather than a
// copy of it: a restated `if` in a test passes with the dispatch deleted.
func isAgentopInvocation(args []string) bool {
	return len(args) >= 2 && args[1] == agentopSubcommand
}

// runAgentop runs `cortex agentop <sub> …` when args names it, and reports whether it
// did. args is os.Args.
//
// Called before flag.Parse, because the flag package stops at the first non-flag
// argument and would otherwise leave "agentop" in flag.Args() with the subcommand's
// own flags unparsed — and because several agentop subcommands take flags that
// cortex also defines (--config most of all), which the proxy's flag set would
// either claim or refuse.
//
// The namespace is matched on os.Args[1] only, not anywhere in the argv: `cortex
// --config agentop` is a config file called "agentop", and a positional scan would
// hijack it.
//
// Returns a code and true rather than exiting here, so main owns the one os.Exit and
// the decision stays testable.
func runAgentop(args []string) (int, bool) {
	if !isAgentopInvocation(args) {
		return 0, false
	}
	// One version number for both halves of the binary, which is the point of
	// merging them: agentop's service stamp, its update check and the viewer's
	// title bar now read the version of the binary that is actually running,
	// instead of a separately-stamped second binary that could disagree.
	agentopcli.SetVersion(version, revision)
	// args[:2] is the prefix — the cortex path and "agentop" — so that a remedy
	// agentop prints names the command the user actually typed.
	return agentopcli.Main(args[:2], args[2:]), true
}
