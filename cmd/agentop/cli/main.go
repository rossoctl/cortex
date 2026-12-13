// Package cli is agentop: the commands that inspect and run Cortex — a terminal UI
// over AuthBridge's in-memory session store, plus subcommands for running Cortex as
// a service, pointing Claude Code at it, and costing tool definitions.
//
// A package rather than a `main`, so that one binary carries both halves of Cortex:
// `cortex <command>` calls [Main] directly, and the standalone `agentop` binary
// (../main.go) is a shim that execs `cortex`. Two binaries meant two version
// numbers that could disagree about each other and two things to keep current; one
// binary makes "is anything out of date?" a single question. See cmd/README.md.
//
// `cortex observe` opens the viewer — a Namespaces → Pods picker, then the
// session-events view for the pod it port-forwards. Pass --endpoint to skip the
// picker and connect directly.
//
// A bare `cortex` opens the viewer as well, and that is the documented path now rather
// than a tolerated leftover. Two cases take precedence over it: with no terminal on
// either end it writes the root usage to stderr and exits 2, so a container or a CI
// step gets something it can act on instead of a TUI error; and on a moca host, where
// MOCA_EGRESS_CONTROL_SOCK is set, it starts the egress proxy, because a viewer there
// would leave the host with no egress.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/rossoctl/cortex/cmd/agentop/cluster"
	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/cmd/agentop/internal/shimenv"
	"github.com/rossoctl/cortex/cmd/agentop/tui"
	"github.com/rossoctl/cortex/cmd/agentop/updatestatus"
	"github.com/rossoctl/cortex/core/observe/claude"
)

// version is the build version of the binary these commands are compiled into.
// Defaults to "dev"; the real value arrives through [SetVersion], which cmd/cortex
// calls with its own -ldflags "-X main.version=<tag>".
//
// Taken from the host binary rather than stamped separately, because one binary is
// the point: a second -X for this package would be a second number to keep current,
// and two numbers can disagree.
var version = "dev"

// revision is the commit a local build was made from, "+dirty" appended when its tree had
// uncommitted changes. It reaches here through [SetVersion]: `make cortex` stamps
// -ldflags "-X main.revision=..." into cmd/cortex's own main, from git run in the tree
// being built, and cmd/cortex hands it over. Empty for any other build.
//
// Not read from runtime/debug's VCS settings: Go recognises only a .git directory, so a build
// in an in-repo worktree, whose .git is a file, is stamped with the enclosing checkout's
// HEAD and dirty state.
var revision string

// MocaControlSockEnv starts the proxy from a bare `cortex`, with no arguments at all.
//
// moca runs its shared egress proxy exactly that way, with the socket in the
// environment and nothing on the command line (cmd/cortex/hostegress.go's
// builtinConfig). A bare `cortex` now opens the viewer, so without this check a moca
// host would get a TUI where it wanted a proxy. Exported so that cmd/cortex
// uses this constant instead of keeping a second copy of the same literal: there was
// no test pinning the two together, and a comment claiming one is worse than neither.
// legacyNamespaceWord is the word a pre-#2314 dev-channel shim inserts.
const legacyNamespaceWord = "agentop"

const MocaControlSockEnv = "MOCA_EGRESS_CONTROL_SOCK"

// serveCmd is the name of the command that starts the proxy.
//
// A command like any other from the dispatch's point of view, but it is not in
// dispatchableSubcommands: that list is the agentop commands, which live in this
// package, while serve is supplied by the host binary through [SetServe].
const serveCmd = "serve"

// serve starts the proxy. Registered by cmd/cortex through [SetServe]; nil in the
// shim's own tests and in any other host that links only the commands.
var serve func(args []string) int

// versionText is the line `--version` prints, supplied by the host because the host
// is what has a version: cmd/cortex builds "cortex <v>" or "cortex (cpex) <v>", and
// install.sh, setup, update and the release smoke tests read the last word of it and
// the " (cpex) " marker.
var versionText string

// SetServe registers the function that starts the proxy, which is what `cortex serve`
// and the legacy flags-only command line reach.
//
// Injected rather than imported, because the dependency only runs one way: cmd/cortex
// imports these commands, so these commands cannot import the proxy. One list of
// names then drives the dispatch, the usage text and the unknown-command message
// (approach A in #2313).
func SetServe(fn func(args []string) int) { serve = fn }

// SetVersion records the host binary's version, the line its `--version` prints, and
// its build revision, so that `cortex --version`, the service stamp and the viewer's
// title bar all name the binary actually running.
//
// Called once, before [Main], by whatever `main` links these commands in. A caller
// that does not call it leaves "dev", which is what a local build of the shim's own
// tests sees.
func SetVersion(v, versionLine, rev string) {
	if v != "" {
		version = v
	}
	versionText = versionLine
	revision = rev
}

// argvPrefix is the command words that reached a subcommand: {"<path>/cortex"}, or
// the shim's own path when it was reached that way. Set by [Main].
//
// Needed because setup quotes the command back at the user in its "re-run: …"
// remedy (setupEnv.rerun), and a user who typed `agentop setup` must not be told to
// re-run `cortex setup` when `agentop` is what they have on PATH.
//
// Not a bare "cortex" literal: core/audits keeps that name to proxy_names.go, so
// that a rename reaches every site.
var argvPrefix = []string{proxyBinary}

// displayVersion is version as the TUI's title bar shows it: the release tag, or for a
// local build the commit it was built from, since "dev" alone cannot tell two of those apart.
//
// Not a replacement for version itself, which the service unit records and compares
// against: a revision there would make every rebuild look like a different install.
func displayVersion() string {
	return displayVersionOf(version, revision)
}

func displayVersionOf(version, revision string) string {
	if version != "dev" || revision == "" {
		return version
	}
	return "dev-" + revision
}

// dispatchableSubcommands are the documented names main routes on, in the order
// the usage block lists them.
//
// One list rather than two: the unknown-subcommand error used to hardcode its own
// copy, so adding a subcommand meant editing both and forgetting one left a typo
// getting an incomplete list. A test holds the usage block to this slice.
//
// The deprecated "claude-code" alias still dispatches (its case stays in main)
// but is intentionally omitted here: it is no longer advertised in the usage
// block or the unknown-subcommand hint. Use "configure claude-code" instead.
var dispatchableSubcommands = []string{"observe", "setup", "doctor", "uninstall", "update", "service", "configure", "exec", "server", "script", "tools", "pipeline", "pricing", "cost", "report", "export", "export-content", "import", "norecord", "experimental"}

// unknownCommandMessage is the error for an unrecognised first argument.
//
// The list names serve as well, because serve is a command a user types even though
// it is not in dispatchableSubcommands — that list is the commands this package
// implements, and the proxy is injected by the host (see SetServe).
func unknownCommandMessage(name string) string {
	return fmt.Sprintf("%s: unknown command %q (known: %s)",
		proxyBinary, name, strings.Join(append([]string{serveCmd}, dispatchableSubcommands...), ", "))
}

// writeRootUsage prints the root usage block to fs's output.
//
// Takes the FlagSet so the flag list underneath comes from the same set that
// parsed the arguments, and so a test can render it into a buffer.
func writeRootUsage(fs *flag.FlagSet) {
	fmt.Fprint(fs.Output(), `cortex — run and inspect Cortex

Usage:
  cortex                     open the traffic viewer (TUI)
  cortex serve [flags]       run the proxy (--help for its flags)

  cortex observe             open the traffic viewer (TUI)
  cortex setup               install or repair Cortex on this machine (--help)
  cortex doctor              check this machine's Cortex install (--help)
  cortex uninstall           remove Cortex from this machine (--help)
  cortex update              install the newest Cortex release (--help)
  cortex service <action>    run Cortex as a service: install, uninstall,
                             status, stop, start, restart
  cortex configure <agent>   point a coding agent (claude-code, bob, codex,
                             opencode, pi) at Cortex: enable, disable, status
  cortex exec -- CMD [ARG...]
                             run CMD with Cortex's proxy and CA in its
                             environment, for tools with no settings file
  cortex server [<action>]   the inference server each agent's new sessions
                             use: add, remove, rename, use, reset, move;
                             alone, list them
  cortex script <action>     the script plugins Cortex ships: list, install,
                             remove
  cortex tools <action>      tool-definition costs: scan
  cortex pipeline <action>   the plugin pipeline in effect: get
  cortex pricing             show the model rates in effect (--host <gateway>)
  cortex cost                what your agents have spent (--window today|month|7d|1h)
  cortex report <action>     the viewer's panes as plain text: sessions, events
  cortex export              the archive as content-free NDJSON (--out, --session,
                             --since)
  cortex export-content      a session's model calls with their content, redacted
                             (--session, --out, --raw)
  cortex import              import agent transcripts into Cortex (--help)
  cortex norecord SESSION    stop recording a session and erase what Cortex
                             holds of it (--yes; --help)
  cortex experimental <action>
                             unstable helpers: read-claude-sessions

  cortex --version           print the version and exit

Run a command with no action, or with --help, for its own usage.

The agentop binary is a shim for this one: every "agentop <command>" runs
"cortex <command>".

Viewer colours: AGENTOP_THEME=light, dark or auto (or "theme:" in the settings
file). Auto reads COLORFGBG, then asks the terminal; one that cannot answer, as on
Windows, gets the dark palette, so set AGENTOP_THEME=light on a light terminal.
The stripe on every second table row is a shade of the terminal's background when
the terminal reports it. AGENTOP_ZEBRA=off (or "zebra: off") drops the stripe,
for a tinted terminal that does not report it (Windows, tmux, screen).

Viewer flags (cortex observe):
`)
	fs.PrintDefaults()
}

// Main runs an agentop command line and returns the process exit code.
//
// prefix is the command words that reached here: {os.Args[0]} from both hosts, since
// cmd/cortex passes os.Args[:1]. Nothing sends {os.Args[0], "agentop"} any more.
// Kept as a parameter rather than read from os.Args here, because setup quotes it back
// at the user and a test must be able to supply it.
//
// Returns the code rather than calling os.Exit, so that a host `main` owns the exit
// and the TestMain child in cmd_observe_test.go can drive this the same way.
func Main(prefix, args []string) int {
	if len(prefix) > 0 {
		argvPrefix = prefix
	}
	if typed, ok := os.LookupEnv(shimenv.InvokedAs); ok && typed != "" {
		// The shim's own path, not the cortex it exec'd into: `agentop setup` must
		// not end its advice on "re-run: …/cortex setup", which is what
		// argv[0] alone says. The shim sets argv[0] to the resolved cortex on
		// purpose — that is what `ps` should show — so the two differ.
		argvPrefix = []string{typed}
	}
	// The shim's loop guard and invocation hint, cleared before anything can hand an
	// environment on. `agentop exec -- claude` gives the agent this process's
	// environment, and an agent that then ran `agentop doctor` would inherit the mark
	// and be refused by the shim it reached. See cmd/agentop/internal/shimenv.
	//
	// Here rather than in the shim, which cannot do it: the mark has to survive the
	// exec for the guard to work at all, so this is the first moment it can go.
	shimenv.Clear()

	// A dev-channel install can still send the namespaced spelling. #2311 reached the dev
	// channel on 2026-12-02, so `install.sh --ref=main` and a dev-channel `agentop update`
	// put a shim on disk that execs `cortex agentop <sub>`. This cortex would answer
	// `unknown command "agentop"` and every command on those machines would stop working
	// until the next update - and no copy order helps, because the broken pair is a new
	// cortex beside an older shim. So drop the word and carry on.
	//
	// Transitional, and the notice says why: remove it once the dev channel has carried
	// this change for a release or two. No release ever shipped the spelling, so this is
	// the only population that needs it.
	if len(args) > 0 && args[0] == legacyNamespaceWord {
		fmt.Fprintf(os.Stderr, "%s: `%s %s <command>` is now `%s <command>`; "+
			"run `%s update` to replace the %s beside it\n",
			proxyBinary, proxyBinary, legacyNamespaceWord, proxyBinary, legacyNamespaceWord, legacyNamespaceWord)
		if len(args) == 1 {
			// What `cortex agentop` alone did before: usage, not the viewer.
			fs := usageFlagSet(os.Stderr)
			writeRootUsage(fs)
			return 2
		}
		return Main(prefix, args[1:])
	}

	// NOTE ON ORDER: the transitional block above comes FIRST because it recurses into
	// Main, and that recursion is what reaches the portable interception below. The two
	// spellings crossed -- `cortex --portable agentop <sub>` -- is not supported, and
	// needs no support: the namespaced word exists only on dev-channel machines
	// installed between #2311 and #2342, and --portable is newer than both.

	// --- portable mode ------------------------------------------------------
	// A leading --portable is taken off the command line here so that it can PREFIX a
	// command (`cortex --portable exec -- CMD`), which serve's flag set could not do:
	// it would parse the flag and then warn "ignoring arguments that are not flags" at
	// the command. `cortex --portable` with no command is NOT intercepted -- it reaches
	// serve through the flags-only path below, which registers the flag itself.
	//
	// With no --portable and no CORTEX_PORTABLE this returns its input and the zero
	// Request, so every line it adds is inert in an ordinary run.
	// TestPortableOff_InterceptIsIdentity is what holds that.
	{
		rest, req, err := interceptPortable(args)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", proxyBinary, err)
			return 2
		}
		args, portableReq = rest, req
	}
	if portableHelpRequested(args, portableReq.On) {
		fmt.Fprint(os.Stdout, portableSpell(portableUsage))
		return 0
	}
	if portableReq.On && len(args) > 0 {
		// The commands that exist only in portable mode, and the ones whose meaning
		// changes. Everything else falls through to the ordinary dispatch, where an
		// installed-Cortex command in portable mode is refused by name rather than
		// quietly acting on the install.
		if slices.Contains(portableClients, args[0]) {
			// These find the proxy through the descriptor; one that exists and cannot be
			// read must not quietly become the default block. Read once, here, and the
			// answer kept: a second read later could fail or see another start's rewrite.
			// A command that names its endpoint (--cortex-stats-url, --endpoint) or asks
			// for help is not sent looking for a Cortex elsewhere: what it found would
			// only be mistaken for the one the command named.
			ports, err := portableResolvePorts(!portableNeedsNoInstance(args[0], args[1:]))
			switch {
			case errors.Is(err, errNoPortableInstance) && portableNeedsNoInstance(args[0], args[1:]):
				// The command named its endpoint, asked for its help, or is an observe of a
				// cluster, which needs no local instance; nothing to discover.
			case err != nil:
				fmt.Fprintf(os.Stderr, portableSpellf("cortex --portable %s: %v\n"), args[0], err)
				return 1
			default:
				portableResolved = &ports
				if portableBorrowed != "" {
					fmt.Fprintf(os.Stderr, portableSpellf("cortex --portable %s: %s\n"), args[0], portableBorrowed)
				}
			}
		}
		switch args[0] {
		case "rm":
			return runPortableRM(args[1:], os.Stdout, os.Stderr)
		case "update":
			return runPortableUpdate(args[1:], os.Stdout, os.Stderr)
		case "doctor":
			// This directory's portable Cortex, not an install's setup (#2474).
			return runPortableDoctor(args[1:], os.Stdout, os.Stderr)
		case "env":
			// `exec --print` under the name the thing it prints has. Portable mode only:
			// an installed Cortex spells it `cortex exec --print`, and adding a second
			// spelling THERE would be a change to what works today for no reason. Here
			// it is the command somebody reaching for the variables will type, because
			// portable mode has no settings file to write them into.
			return runExec(append([]string{"--print"}, args[1:]...), os.Stdout, os.Stderr)
		default:
			if portableRefusesCommand(args[0]) {
				fmt.Fprintln(os.Stderr, portableUnsupported(args[0]))
				return 2
			}
		}
	}

	// --- no arguments -------------------------------------------------------
	if len(args) == 0 {
		// moca first: it starts its egress proxy with the socket in the
		// environment and nothing on the command line, so this is a proxy start
		// rather than a request for the viewer. See MocaControlSockEnv.
		if strings.TrimSpace(os.Getenv(MocaControlSockEnv)) != "" {
			return runServe(nil)
		}
		// Portable mode asked for with nothing on the command line is a PROXY START,
		// the same as `cortex --portable`, which is what makes CORTEX_PORTABLE an
		// equivalent way to request it rather than nearly one. The viewer is still
		// reachable as `cortex --portable observe`.
		//
		// This is the one place the environment variable changes WHICH command runs,
		// and it earns it: in portable mode there is no service, so a bare `cortex` in
		// a fresh directory would open a viewer with nothing to show and no way to
		// start the thing that would fill it.
		if portableReq.On {
			// No arguments: serve resolves CORTEX_PORTABLE from the environment itself,
			// so the run reports the environment variable as what asked for it rather
			// than a flag nobody typed. Handing it "--portable" here made the log line
			// say "--portable on the command line", which is a diagnostic that lies.
			return runServe(nil)
		}
		// A container, a CI step or a pipeline has no terminal, and a TUI there
		// fails with an error about the terminal rather than saying what to run.
		// Usage on stderr and exit 2 is the answer to "I ran it with nothing".
		if !stdinIsTerminal(os.Stdin) || !stdoutIsTerminal(os.Stdout) {
			fs := usageFlagSet(os.Stderr)
			writeRootUsage(fs)
			return 2
		}
		// The viewer, and no deprecation notice: this is what a bare `cortex` is
		// for now, not a tolerated leftover.
		return runObserve(nil)
	}

	// --- the information flags, alone ---------------------------------------
	// Alone, because anything else beside them is a proxy command line: the
	// legacy flags-only form below has to keep working, and `cortex --help
	// --config x` is a confused invocation that the proxy's own flag set reports
	// better than this dispatch could.
	if len(args) == 1 {
		switch args[0] {
		case "-h", "-help", "--help":
			fs := usageFlagSet(os.Stdout)
			writeRootUsage(fs)
			return 0
		case "-version", "--version":
			fmt.Println(hostVersionLine())
			return 0
		}
	}

	// --- the proxy ----------------------------------------------------------
	if args[0] == serveCmd {
		return runServe(args[1:])
	}
	// The legacy flags-only start, supported permanently and silently. Installed
	// service units, an old supervisor restarting its child, containers,
	// install.ps1 and setup's own calls all use it, and a released cortex reads
	// `serve` as a stray word — so the published installers cannot switch. A
	// warning here would appear on every normal install.
	if strings.HasPrefix(args[0], "-") {
		return runServe(args)
	}

	// --- a command ----------------------------------------------------------
	if refuseUnsupported(runtime.GOOS, args[0], os.Stderr) {
		return 1
	}
	switch args[0] {
	case "tools":
		return runTools(args[1:], os.Stdout, os.Stderr)
	case "pipeline":
		return runPipeline(args[1:], os.Stdout, os.Stderr)
	case "experimental":
		return runExperimental(args[1:], os.Stdout, os.Stderr)
	case "pricing":
		return runPricing(args[1:], os.Stdout, os.Stderr)
	case "cost":
		return runCost(args[1:], os.Stdout, os.Stderr)
	case "report":
		return runReport(args[1:], os.Stdout, os.Stderr)
	case "export":
		return runExport(args[1:], os.Stdout, os.Stderr)
	case "export-content":
		return runExportContent(args[1:], os.Stdout, os.Stderr)
	case "import":
		return runImport(args[1:], os.Stdout, os.Stderr)
	case "norecord":
		return runNoRecord(args[1:], os.Stdout, os.Stderr)
	case "configure":
		return runConfigure(args[1:], os.Stdout, os.Stderr)
	case "claude-code":
		// The old spelling, kept working and kept discoverable. Same spirit as the
		// bare-`agentop` notice below: on stderr and not fatal, because anyone with
		// this in a script or in muscle memory must not have it break under them —
		// v0.8.0's install.sh --claude-code runs it, for one.
		//
		// Printed HERE rather than inside runClaudeCode, which is what keeps the
		// notice in exactly one place: `agentop configure claude-code` reaches
		// the same function through runConfigure, and a notice inside it would
		// fire for the new spelling too — telling a user who already typed the right
		// thing to type something else.
		fmt.Fprintln(os.Stderr, "cortex: `cortex claude-code` is now "+
			"`cortex configure claude-code`; the old spelling still works. "+
			"See `cortex --help`.")
		return runConfigure(args, os.Stdout, os.Stderr)
	case "exec":
		return runExec(args[1:], os.Stdout, os.Stderr)
	case "server":
		return runServer(args[1:], os.Stdin, os.Stdout, os.Stderr)
	case "script":
		return runScript(args[1:], os.Stdout, os.Stderr)
	case "service":
		return runService(args[1:], os.Stdout, os.Stderr)
	case "observe":
		return runObserve(args[1:])
	case "setup":
		return runSetup(args[1:], os.Stdout, os.Stderr)
	case "doctor":
		return runDoctor(args[1:], os.Stdout, os.Stderr)
	case "uninstall":
		return runUninstall(args[1:], os.Stdout, os.Stderr)
	case "update":
		return runUpdate(args[1:], os.Stdout, os.Stderr)
	default:
		fmt.Fprintln(os.Stderr, unknownCommandMessage(args[0]))
		return 2
	}
}

// runServe starts the proxy, or says why it cannot.
//
// A nil serve means the host linked the commands without registering a proxy — the
// shim's own tests do that. Reported rather than panicked: the message names the
// binary that should have been run.
func runServe(args []string) int {
	if serve == nil {
		fmt.Fprintf(os.Stderr, "%s: this build has no proxy; run the %s binary\n",
			strings.Join(argvPrefix, " "), proxyBinary)
		return 2
	}
	return serve(args)
}

// hostVersionLine is what --version prints: the host's own line when it set one, and
// a bare fallback otherwise. install.sh, setup, update and the smoke tests read the
// last word of this and the " (cpex) " marker, so the host owns the format.
//
// Not named versionLine: setup_step_binaries.go already has one, which runs a binary
// and reads what IT printed. Two functions, opposite directions.
func hostVersionLine() string {
	if versionText != "" {
		return versionText
	}
	return proxyBinary + " " + version
}

// usageFlagSet is the flag set writeRootUsage renders the viewer's flags from.
//
// A set rather than a plain writer because PrintDefaults is what produces the flag
// list, and it has to come from the same registration production uses — a
// hand-written list drifts.
func usageFlagSet(out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(strings.Join(argvPrefix, " "), flag.ContinueOnError)
	fs.SetOutput(out)
	registerObserveFlags(fs)
	return fs
}

// isVersionFlag reports whether args are exactly a request for the version.
//
// Exactly, not merely containing one: `agentop --endpoint x --version` is a
// confused invocation, and printing a version while silently discarding the rest
// would hide that. Anything else falls through to the viewer, whose flag set
// rejects what it does not know.
func isVersionFlag(args []string) bool {
	if len(args) != 1 {
		return false
	}
	switch args[0] {
	case "-version", "--version":
		return true
	}
	return false
}

// wantsInfoFlagOnly reports whether args ask only for help or version output.
//
// Those two make the deprecation notice counterproductive: --help is where the
// replacement is documented, so printing a warning above it just pushes the
// answer further up the scrollback.
func wantsInfoFlagOnly(args []string) bool {
	if len(args) == 0 {
		return false
	}
	for _, a := range args {
		switch a {
		case "-h", "--help", "-help", "-version", "--version":
		default:
			return false
		}
	}
	return true
}

// observeHarvester is the harvester runObserve hands the viewer, or nil for none.
//
// One line of decision, in a function, so a test asserts the SAME code production runs rather
// than a copy of its condition. Inlined in runObserve it was untestable without a terminal, and
// a test that restated the `if` passed with the real wiring deleted — confirmed by mutation,
// which is why this exists at all.
func observeHarvester(f observeFlags, warn io.Writer) tui.HarvestFunc {
	// Nil under --skip-claude-metadata, which is what turns the harvest off: the viewer then
	// shows whatever titles the metadata file already held, from the last run — AND the titles
	// /v1/sessions serves, which this flag does not touch. It declines a filesystem scan, not
	// naming: a session the proxy has named still shows that name with the harvest off entirely.
	// The flag help one line below says the same; both are here because "harvest off" reads as
	// "no titles" and has stopped meaning that.
	if *f.skipClaudeMetadata {
		return nil
	}
	return claudeHarvester(warn)
}

// claudeHarvester returns the background harvest `agentop observe` runs, or nil when the user
// asked for none.
//
// Returns a closure rather than harvesting here, because WHEN it runs is the point. It used to
// run before tui.Run and block on it: a full read of a large ~/.claude is about 0.7s of an
// empty terminal before the first frame, which is most of what startup felt like. Handed to the
// TUI instead, it runs on bubbletea's own goroutine while the picker paints, and the titles
// arrive whenever the scan finishes — usually before anyone has picked a pod.
//
// What makes that safe is that the harvest is not on the critical path for anything the first
// frame shows. The viewer reads ~/.cortex/session-metadata.json while building its model, so it
// opens with every title the LAST run wrote; this pass only adds names for sessions that are
// new or renamed since. Nothing regresses if it lands late, and nothing breaks if it never
// lands.
//
// Warnings go to warn, which is stderr before the alt screen goes up — the harvest itself
// finishes after that, so a failure it discovers cannot be printed. Rather than pretend
// otherwise, the two failures that are knowable UP FRONT are checked here, before returning:
// an unresolvable home directory, and a metadata file that is already corrupt. Those are the
// ones a user can act on, and the corrupt one is the one that repeats every launch.
//
// THE COST OF NOT BLOCKING: a tea.Cmd is a goroutine and nothing waits for it, so a viewer
// quit before the scan finishes abandons it and writes no file — the next launch then scans
// again. Measured, that window is the ~0.7s of a full first scan and ~2ms once the file exists.
// Accepted rather than closed: someone who quits inside it never saw a title either way, and
// the alternatives are worse — blocking startup is the thing being fixed, and waiting on the
// goroutine at teardown would put that delay on EXIT, where it is more surprising, on a
// keystroke the user expects to be instant.
func claudeHarvester(warn io.Writer) tui.HarvestFunc {
	// Checked here so the repair can actually be printed. Harvest would hit the same error on
	// the background goroutine, where there is nowhere to say so.
	if path, err := claude.SessionMetadataPath(); err != nil {
		fmt.Fprintf(warn, "cortex: not naming sessions from Claude Code: %v\n", err)
		return nil
	} else if _, err := claude.ReadMetadata(path); err != nil {
		// A FILE THAT DOES NOT PARSE IS NO LONGER CHECKED FOR HERE, because Harvest rebuilds it
		// on the background goroutine and the titles arrive on their own. What is left is the
		// file Harvest still refuses: one that could not be READ. That one repeats every launch
		// and needs a human — a permission fixed, a disk looked at — so it is worth the one
		// thing this position can still do, which is print before the alt screen goes up.
		//
		// Read-and-discard rather than a stat: the failure being checked for is the read itself,
		// and Harvest's own read is the one that decides. Not a wasted read either way — it was
		// already here, and what changed is only which of its errors is fatal.
		if errors.Is(err, fs.ErrPermission) {
			fmt.Fprintf(warn, "cortex: not naming sessions from Claude Code: %v\n"+
				"  Fix the file's permissions, or move it aside:\n"+
				"    mv %s %s.bad\n", err, path, path)
			return nil
		}
		// Too large is the same shape of problem: Harvest refuses it, so it repeats every launch
		// and needs a human. Different remedy — the file is intact and readable, just over the
		// cap — so it gets its own line rather than the permission advice.
		if errors.Is(err, claude.ErrMetadataTooLarge) {
			fmt.Fprintf(warn, "cortex: not naming sessions from Claude Code: %v\n"+
				"  Move it aside to start a fresh file:\n"+
				"    mv %s %s.bak\n", err, path, path)
			return nil
		}
		// EVERY OTHER READ ERROR FALLS THROUGH SILENTLY rather than disabling titles or warning
		// here, because this position cannot tell which of them Harvest will recover from. The
		// sentinel that says "this one does not parse" is unexported, and exporting it would
		// widen core's API to let this pre-flight re-derive a decision Harvest makes a few
		// lines later anyway.
		//
		// So the split is by what a human can DO, not by what went wrong: the two cases above
		// name an action and repeat every launch, which is worth printing before the alt screen
		// goes up. Not warning about the rest is the deliberate half — the common case among them
		// is the file that does not parse, which heals itself moments later, so a line here would
		// tell the operator titles are in trouble and then hand them titles.
		//
		// WHAT THAT COSTS, stated plainly because there is no other record of it: the rarer
		// errors here — EIO, EISDIR, ELOOP — are ones Harvest also refuses, and nothing
		// downstream reports them. harvestCmd does `meta, _ := h()` (tui/session_metadata.go)
		// and drops the error on purpose, so those launch with no titles and no explanation,
		// every time, exactly the shape of bug this fix exists to remove. It is narrower than
		// what was fixed — a directory or a symlink loop where the metadata file belongs is not
		// a state a user reaches by accident, whereas a truncated write is — and closing it
		// properly means either exporting the parse sentinel or giving the TUI somewhere to put
		// a late error. Both are bigger than this change; #1110 is about the file that does not
		// parse and the wedged lock.
	}
	return func() (map[string]tui.SessionMetadata, error) {
		// Incremental, unlike `agentop experimental read-claude-sessions`: that command's subject
		// IS the harvest, so it re-reads everything. This one runs on every launch, and a full
		// scan measured 0.74s against 0.002s for an incremental pass over the same tree.
		res, err := claude.Harvest(claude.Options{Merge: true, Incremental: true})
		if err != nil {
			return nil, err
		}
		// res.Partial IS DISCARDED HERE, and that is a real gap rather than an oversight: a
		// transcript whose read ended early still yields whatever title was found before the stop,
		// so the affected session shows a confidently-wrong — possibly stale — name with nothing
		// marking it. `agentop experimental read-claude-sessions` prints a bounded summary of exactly
		// this; the background path cannot.
		//
		// Why not: by the time this returns, tea.NewProgram owns the screen, and there is no log
		// sink in agentop to divert to — anything written to the terminal corrupts the frame. Marking
		// the rows would be the right answer instead of reporting, but Partial carries formatted
		// "path: err" strings rather than session ids, so the ids are not recoverable here without
		// widening the type and threading a per-entry flag into SessionMetadata and the TITLE cell.
		// That is a bigger change than this pass is for; the honest interim is that the explicit
		// subcommand is where a truncated transcript is visible, and it re-reads everything.
		//
		// The MERGED map, not just what this pass parsed: an incremental pass parses only the
		// transcripts that changed, so its own harvest is nearly empty and would name almost
		// nothing. Result.Meta is the whole thing Harvest wrote, which is also why this no
		// longer re-reads the file — that was a third read of one file in a single launch.
		return res.Meta, nil
	}
}

// chooseEndpoint decides which session API agentop connects to, or "" for the
// Namespaces → Pods picker.
//
// Split out of runObserve as the one part of that function testable without a
// terminal: runObserve goes on to open the TUI, so the decision itself had no test
// until it was a function of its arguments.
//
// Precedence: an explicit --endpoint always wins — it names a specific proxy, and
// second-guessing that would make the flag advisory. Otherwise a local Cortex is
// taken only when it is ANSWERING and --kubernetes was not passed.
//
// kubernetes defaults false: a live local Cortex is taken, which keeps a bare
// `agentop observe` on a laptop working with no flag at all. Passing --kubernetes is
// how someone who runs one locally AND works against a cluster reaches the picker,
// which the probe would otherwise win every time — and which --endpoint could only
// substitute for by naming a namespace, a pod and a port-forward by hand.
//
// The picker is still reachable without the flag whenever no local Cortex answers,
// so this default costs a cluster user nothing on a machine that has no local
// install; it costs them one flag on a machine that does.
func chooseEndpoint(explicit, local string, localUp, kubernetes bool) string {
	if explicit != "" {
		return explicit
	}
	if localUp && !kubernetes {
		return local
	}
	return ""
}

// observeFlags are the viewer's flags, returned as one struct by
// registerObserveFlags.
type observeFlags struct {
	endpoint   *string
	prefs      *string
	kubernetes *bool
	// skipClaudeMetadata turns off the implicit harvest. See registerObserveFlags.
	skipClaudeMetadata *bool
}

// registerObserveFlags declares the viewer's flags on fs and returns the pointers.
//
// A function rather than inline registration in runObserve so a test can inspect
// what production actually registers — see TestKubernetesFlag_DefaultsToFalse,
// which reads --kubernetes's default from whatever this registers.
//
// fs is the caller's, so its error handling is too: runObserve uses ExitOnError
// (a bad flag has nothing useful to fall back to), while a test uses
// ContinueOnError so a parse failure is a failed assertion rather than a killed
// test binary.
func registerObserveFlags(fs *flag.FlagSet) observeFlags {
	return observeFlags{
		endpoint: fs.String("endpoint", "",
			"Cortex session API URL (e.g. http://localhost:9094). When omitted, cortex connects to the Cortex on this machine if one is running, otherwise it opens a Namespaces → Pods picker; --kubernetes forces the picker either way."),
		// Named --prefs rather than --config: `agentop service` and `agentop claude-code`
		// already spell the PROXY's config that way, and one flag name meaning two
		// different files in one binary is worse than a second word.
		//
		// No backticks in the usage string: flag.PrintDefaults reads the first
		// backquoted word as the value's NAME, so "`agentop service`" rendered the flag as
		// "-prefs agentop service" instead of "-prefs string".
		prefs: fs.String("prefs", "",
			"cortex's own settings file — events-table columns, sort and the usage view, saved as you change them (default ~/.cortex/agentop-config.yaml). Not the Cortex proxy config, which is --config on 'cortex service' and 'cortex configure claude-code'."),
		// --kubernetes exists because "is a local Cortex answering?" is a poor proxy for
		// "which Cortex did you mean". Someone who runs Cortex on their laptop AND works
		// against a cluster otherwise has no way to reach the picker: the local probe
		// wins, every time, and --endpoint demands a namespace, a pod and a port-forward
		// they were using agentop to avoid setting up by hand. --kubernetes is that way.
		//
		// Default FALSE, so the common case is unchanged: a laptop Cortex that is up is
		// what a bare `agentop observe` connects to, which is the whole quickstart and
		// wants no flag. Reaching a cluster is the deliberate act, so it is the one that
		// gets spelled out — and the cluster stays reachable without the flag too, since
		// a local Cortex that is down still falls through to the picker.
		kubernetes: fs.Bool("kubernetes", false,
			"open the Namespaces → Pods picker even when a Cortex is running on this machine. Without it, a running local Cortex is connected to directly and the picker appears only if none is answering. Ignored when --endpoint is given."),
		// Default FALSE, so a bare `agentop observe` names its sessions with no flag at
		// all: a viewer showing bare UUIDs is the problem the metadata file exists to
		// solve, and nobody will run a separate subcommand first to get titles.
		//
		// The harvest is also INCREMENTAL — it parses the transcripts that changed since
		// the last run, measured at 2 of 124 files and 5.1 of 207 MB on a real tree —
		// but that is no longer why the default is affordable: since the scan moved to a
		// background tea.Cmd it costs no startup time either way. What is left for this
		// flag to decline is narrower, and it is the reason to keep it: a machine where
		// ~/.claude should simply not be touched.
		skipClaudeMetadata: fs.Bool("skip-claude-metadata", false,
			"do not harvest session titles from Claude Code's transcripts. By default cortex observe scans CLAUDE_CONFIG_DIR / ~/.claude in the background once the viewer is up and records titles in ~/.cortex/session-metadata.json, so sessions show a name instead of a bare UUID. This skips the scan; titles already recorded by earlier runs are still shown, and a session the harvest has not named falls back to the title the proxy serves, so a bare id usually means neither source named it — except for a session the proxy has stopped listing, whose served title is not retained and so goes away with the listing."),
	}
}

// runObserve opens the traffic viewer: a direct connection when --endpoint names
// one, or when a local Cortex is answering and --kubernetes was not passed;
// otherwise the Namespaces → Pods picker. See chooseEndpoint for the precedence.
//
// This is the behaviour bare `agentop` has always had, extracted so the subcommand
// and the deprecated bare invocation cannot drift apart.
func runObserve(args []string) int {
	// Without this, `agentop --help` printed only -endpoint and -version, so the
	// subcommands were invisible to anyone who asked the tool what it could do — the
	// service commands most of all, since those are what you need when Cortex is down.
	fs := flag.NewFlagSet("agentop", flag.ExitOnError)
	fs.Usage = func() { writeRootUsage(fs) }
	f := registerObserveFlags(fs)
	endpoint, prefs, kubernetes := f.endpoint, f.prefs, f.kubernetes
	// ExitOnError, so Parse exits 2 itself (0 for -h) rather than returning — there
	// is no error branch to write here. Chosen over ContinueOnError because a bad
	// flag has nothing useful to fall back to: the alternative is printing usage and
	// then opening the viewer anyway.
	fs.Parse(args) //nolint:errcheck // ExitOnError never returns

	// AGENTOP_PPROF_ADDR, when set, serves Go's pprof endpoints for the
	// viewer's lifetime. Started and announced here, before tea.NewProgram
	// takes the alt screen and stderr stops reaching the user.
	if stop := maybeServePprof(); stop != nil {
		defer stop()
	}

	// Best-effort sweep of edit-tempfiles older than 24h. Tempfiles are
	// intentionally left in place on every exit path (success / abort /
	// crash) so a user can recover an in-progress edit; the sweep keeps
	// $TMPDIR bounded for users who edit often.
	_ = edit.SweepStaleTempfiles()

	// Load the user's settings — and print any complaint about a broken file — here,
	// well before tea.NewProgram takes the alt screen: after that, anything written to
	// the terminal corrupts the frame instead of reaching the user.
	//
	// A path we cannot resolve (no $HOME) means no load and no save rather than a
	// failure. The viewer's job does not depend on remembering column choices.
	prefsPath := *prefs
	if prefsPath == "" {
		var perr error
		if prefsPath, perr = userConfigPath(); perr != nil {
			fmt.Fprintf(os.Stderr, "cortex: not loading or saving settings: %v\n", perr)
			prefsPath = ""
		}
	}
	tui.Settings = loadUserConfig(prefsPath, os.Stderr)
	// The palette, before the first render and while stderr still reaches the user: a light
	// terminal lipgloss cannot query (Windows) otherwise gets the dark palette (tui/theme.go).
	theme, err := tui.ApplyTheme(os.Getenv(tui.ThemeEnv), tui.Settings.Theme, os.Getenv("COLORFGBG"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "cortex: %v\n", err)
	}
	if err := tui.ApplyZebra(os.Getenv(tui.ZebraEnv), tui.Settings.Zebra); err != nil {
		fmt.Fprintf(os.Stderr, "cortex: %v\n", err)
	}
	// The terminal's background, asked for once and here: the palette when ApplyTheme left it
	// to the terminal, and the table stripe, which is derived from it (tui/zebra.go).
	tui.ApplyBackground(theme == "", tui.QueryTerminalBackground)

	// Locate the Cortex on this machine, if any, and find out whether it is up.
	//
	// Probed rather than assumed from the config: a stale ~/.cortex/config.yaml left
	// by an install that is no longer running must not hijack agentop away from the
	// picker, and localUp is also what decides whether [l] gets the configured
	// address or the in-cluster 9094 default.
	//
	// Whether a live local Cortex is CHOSEN is chooseEndpoint's call, not this
	// block's: by default it is, which is why a laptop user does not have to type
	// `--endpoint http://localhost:47601`. Under --kubernetes it is offered on [l]
	// instead, which is how someone who also works against a cluster gets past a
	// probe that would otherwise win every time.
	//
	// One that is still starting — bound, not serving yet — is waited for rather than
	// read as down; see localStartupWait.
	local := localSessionEndpoint()
	if portableReq.On {
		// The PORTABLE instance's session API, not an install's. Without this
		// `cortex --portable observe` would show the install's traffic while the user
		// is looking at a directory they just created -- confidently wrong, and with
		// nothing on screen to say which Cortex it is reading.
		local = portableObserveLocal()
	}
	localUp := local != "" && waitForLocalSessionAPI(local, os.Stderr)
	*endpoint = chooseEndpoint(*endpoint, local, localUp, *kubernetes)

	// Friendly check: if picker mode and no kubectl, fail fast with a
	// clear message instead of a stack trace later.
	if *endpoint == "" {
		if _, err := exec.LookPath("kubectl"); err != nil {
			msg := "cortex: kubectl not found on PATH; install it or pass --endpoint http://..."
			// Name the more likely cause first when there is a local install that
			// simply is not running — "install kubectl" is unhelpful advice to
			// someone who has never wanted a cluster. Not under --kubernetes,
			// though: there the user asked for the cluster, and kubectl really is
			// what is missing.
			if local != "" && !dialable(local) && !*kubernetes {
				msg = "cortex: nothing is listening on " + local + " (from ~/.cortex/config.yaml).\n" +
					"  Start it:  cortex service start   (or: cortex service install)\n" +
					"  Or pass --endpoint http://... , or install kubectl to browse a cluster."
			}
			fmt.Fprintln(os.Stderr, msg)
			return 1
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigs
		cancel()
	}()

	// LocalEndpoint only when it answered. Passing an unresponsive configured
	// address would point [l] at it and take away the in-cluster default, so a
	// working `kubectl port-forward` on 9094 could not be reached with the one key
	// that exists for exactly that.
	opts := observeRunOptions(f, *endpoint, local, localUp, prefsPath, *prefs != "")
	if *endpoint == "" {
		opts.Lister = cluster.NewLister()
		opts.PortForwarder = cluster.NewPortForwarder()
	}
	if err := tui.Run(ctx, opts); err != nil {
		fmt.Fprintf(os.Stderr, "cortex: %v\n", err)
		return 1
	}
	return 0
}

// observeRunOptions is the viewer's options from what runObserve resolved, portable
// mode's restrictions applied. Separate from runObserve so a test can hold the options
// the TUI is actually given -- not only portableObserveOptions -- to the portable
// promise, without starting the TUI.
func observeRunOptions(f observeFlags, endpoint, local string, localUp bool, prefsPath string, prefsGiven bool) tui.RunOptions {
	opts := tui.RunOptions{Endpoint: endpoint, Version: displayVersion()}
	opts.Harvest = observeHarvester(f, os.Stderr)
	opts.UpdateFile, opts.ServiceInstall = updateNoticeInputs()
	if prefsPath != "" {
		opts.Save = func(s tui.UserSettings) error { return saveUserConfig(prefsPath, s) }
	}
	if localUp {
		opts.LocalEndpoint = local
		// Only when it answered, same reasoning as LocalEndpoint above: these
		// are what let `e` edit the local pipeline, and offering that against a
		// proxy that is not running would apply an edit nothing reloads.
		opts.LocalConfigPath, opts.LocalStatsURL = localEditTargets()
	}
	portableObserveOptions(&opts, prefsGiven)
	return opts
}

// portableObserveOptions takes out of the viewer everything that would act OUTSIDE the
// portable directory, and leaves every option alone with portable mode off.
//
//   - Save writes the viewer's settings to the user config under $HOME, unless --prefs
//     named a file: a path somebody typed is one they chose.
//   - Harvest merges Claude Code's session titles into ~/.cortex/session-metadata.json.
//     The titles the proxy serves still show; the filesystem scan, and its write, do not
//     happen.
//   - LocalConfigPath and LocalStatsURL are an INSTALL's config and stats server
//     (localEditTargets reads ~/.cortex/config.yaml), so `e` would edit and reload the
//     install's pipeline while the screen showed the portable instance's sessions.
//     Cleared; for this directory's own instance they are set again to ITS config and
//     stats server, once that answers, so `e` edits ./.cortex-portable/config.yaml.
//   - `y` writes the focused event to ~/.cortex/agentop-events, and `r` saves a session
//     nickname to ~/.cortex/session-metadata.json, both from inside the TUI. NoYank and
//     NoRename turn them off by name; for this directory's own instance they are turned
//     back on, and tui.SetStateDir makes them write inside ./.cortex-portable instead.
//     A Cortex borrowed from elsewhere has no directory here, so all three stay off.
func portableObserveOptions(opts *tui.RunOptions, prefsGiven bool) {
	if !portableReq.On {
		return
	}
	if !prefsGiven {
		opts.Save = nil
	}
	opts.Harvest = nil
	tui.SetServerCommand(serverCommandName()) // the viewer's hints name the portable command
	if portableBorrowedInstall {
		// Portable mode fell back to the INSTALLED Cortex: what changes its servers is the
		// install's `cortex server`, which edits ~/.cortex/config.yaml. The portable command
		// changes only some directory's ./.cortex-portable (clawgenti on #2477).
		tui.SetServerCommand("")
	}
	opts.LocalConfigPath, opts.LocalStatsURL = "", ""
	opts.NoYank = portableNoYank
	opts.NoRename = portableNoRename
	// This directory's own portable Cortex: `r`, `y` and the pipeline edit (`e`) work on
	// files inside ./.cortex-portable instead of ~/.cortex (#2474). A Cortex borrowed
	// from elsewhere has no directory here to write into, so they stay off for it.
	p, ok := portableOwnDir()
	tui.SetServerBorrowed(!ok && portableBorrowed != "" && !portableBorrowedInstall)
	if !ok {
		return
	}
	if err := portableOwnLinks(p); err != nil {
		// e would write the config through the link, and r and y the directory: all three stay
		// off, as for a borrowed Cortex (CodeRabbit on #2477).
		fmt.Fprintf(os.Stderr, portableSpellf("cortex --portable observe: e, r and y are off: %v\n"), err)
		return
	}
	tui.SetStateDir(p.Dir)
	edit.SetTempDir(p.Edits) // e's recovery copy stays inside ./.cortex-portable (CodeRabbit on #2478)
	opts.NoYank, opts.NoRename = "", ""
	if stats := portableStatsURL(); localStatsUp(strings.TrimSuffix(stats, "/")) {
		opts.LocalConfigPath, opts.LocalStatsURL = p.Config, strings.TrimSuffix(stats, "/")
	}
}

// updateNoticeInputs gives the update status file and whether the service unit
// exists, for the update notice on the title bar.
func updateNoticeInputs() (file string, service bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	file = filepath.Join(home, ".cortex", updatestatus.FileName)
	_, path, err := localCortexConfig()
	if err != nil {
		path = filepath.Join(home, ".cortex", "config.yaml")
	}
	if sp, err := resolveServicePaths(path, "", ""); err == nil {
		service = serviceInstalled(sp)
	}
	return file, service
}
