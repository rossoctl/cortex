package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/rossoctl/cortex/cmd/agentop/toolscan"
)

const toolsUsage = `cortex tools — read agent logs to measure tool use

Usage:
  cortex tools scan [--days N | --all] [--keep Name,Name] [--dir [AGENT=]PATH] [--write CONFIG]

Actions:
  scan   consult local coding agent logs to determine agent tool use

Run "cortex tools scan --help" for the detail.
`

const toolsScanUsage = `cortex tools scan — consult local coding agent logs to determine agent tool use

Usage:
  cortex tools scan [--days N | --all] [--keep Name,Name] [--dir [AGENT=]PATH] [--write CONFIG]

scan reads the logs of each coding agent it knows, the same way for each:
  claude-code  Claude Code's transcripts, in $CLAUDE_CONFIG_DIR/projects
               (default ~/.claude/projects)
  codex        Codex's rollouts, in $CODEX_HOME/sessions and
               $CODEX_HOME/archived_sessions (default ~/.codex)

A coding agent resends its entire tool manifest on every turn, which can consume
many tokens, often describing tools the agent will never call. scan measures tool
use, producing a YAML fragment that can be applied to Cortex configuration
causing some tools to be redacted from inference, saving token cost.

Flags:
  --days N        window in days to consider a tool "used" (default 30)
  --all           no window: every tool call in every log counts
  --keep LIST     comma-separated tool names to withhold from the candidate list
  --dir [AGENT=]PATH
                  read AGENT's logs from PATH instead; repeat for each agent.
                  A bare PATH is Claude Code's transcript directory
  --write CONFIG  create or update the context-guru toolfilter remove: list (or
                  patch tool-prune's, when the config has no context-guru entry)
                  in CONFIG in place; under preset ultrahigh a new block also
                  gets defer: auto; without it, the YAML block is printed

One remove: list applies to every agent, so the list holds each agent's unused
tools, and a name any agent called is never proposed. An agent's logs record
the tools it called, so a name cortex does not recognise for that agent is
never proposed for removal.
`

// looksLikeAgentID reports whether s has the shape of an agent id: a letter, then
// letters, digits, "-" or "_". A path's first part before a "=" has a "/" or a "."
// in all but the rarest case, so it does not.
func looksLikeAgentID(s string) bool {
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '-' || c == '_'):
		default:
			return false
		}
	}
	return s != ""
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// runTools handles the `tools` subcommand. Returns the process exit code.
func runTools(args []string, stdout, stderr io.Writer) int {
	// `agentop tools --help` used to be read as an action name and answered with
	// "unknown subcommand", which sends someone asking what this command does to the
	// one place that refuses to say. Same fix, and the same stdout/exit-0 split, as
	// `agentop service --help`: an explicit request for help is a successful answer, so
	// it is pipeable; a missing or wrong action stays an error on stderr.
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			fmt.Fprint(stdout, portableUsageText(toolsUsage))
			return 0
		}
	}
	if len(args) == 0 || args[0] != "scan" {
		fmt.Fprint(stderr, portableUsageText(toolsUsage))
		return 2
	}

	fs := flag.NewFlagSet("tools scan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	// Silenced, and printed from the Parse result instead. Without either, `--help`
	// printed flag.PrintDefaults' bare "Usage of tools scan:" list — every flag
	// named, nothing saying what scan is for.
	//
	// Which STREAM it belongs on depends on why it is being printed, and only Parse
	// knows: it calls Usage for a bad flag as well as for -h. Deciding by scanning
	// argv for "--help" cannot tell the two apart, because a flag may consume it as
	// a VALUE — `--dir --help --nosuchflag` then put the whole help text on stdout
	// while the error went to stderr, splitting one failure across both streams.
	// ErrHelp is the flag package's own answer to which happened.
	fs.Usage = func() {}
	days := fs.Int("days", 30, "window in days")
	all := fs.Bool("all", false, "consider every transcript, with no recency window")
	keep := fs.String("keep", "", "comma-separated tool names to keep")
	dirs := map[string]string{}
	fs.Func("dir", "read `[AGENT=]PATH`: AGENT's logs from PATH; a bare PATH is Claude Code's", func(v string) error {
		id, path, ok := strings.Cut(v, "=")
		switch {
		case ok && slices.Contains(toolscan.AgentIDs(), id):
		case ok && looksLikeAgentID(id) && !pathExists(v):
			// A mistyped agent ("Codex=", "claude="). Read as Claude Code's directory, it
			// found nothing there, and the agent it meant read its default logs instead,
			// which --write then turned into a list.
			return fmt.Errorf("unknown agent %q (want %s)", id, strings.Join(toolscan.AgentIDs(), " or "))
		case !ok && slices.Contains(toolscan.AgentIDs(), v) && !pathExists(v):
			// "--dir codex ~/old": the same failure, with a space where "=" belongs.
			return fmt.Errorf("%s needs a path: --dir %s=PATH", v, v)
		default:
			// A bare PATH, or one whose own name holds a "=": Claude Code's directory, as
			// --dir meant before it named an agent.
			id, path = "claude-code", v
		}
		if path == "" {
			return fmt.Errorf("no path for %s", id)
		}
		if _, dup := dirs[id]; dup {
			return fmt.Errorf("%s given twice", id)
		}
		dirs[id] = path
		return nil
	})
	write := fs.String("write", "", "create or update the context-guru toolfilter remove: list (or patch tool-prune's, when the config has no context-guru entry) in CONFIG; under preset ultrahigh a new block also gets defer: auto")
	if err := fs.Parse(args[1:]); err != nil {
		// ErrHelp means Parse saw -h/--help, which is a successful answer and belongs
		// on stdout at exit 0. Every other parse failure is a usage error: Parse has
		// already written its own line to stderr, so the usage joins it there.
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, portableUsageText(toolsScanUsage))
			return 0
		}
		fmt.Fprint(stderr, portableUsageText(toolsScanUsage))
		return 2
	}
	// scan takes no arguments, so one left over is a flag value that lost its flag:
	// "--dir codex ~/old" leaves ~/old here, and the scan read the default logs.
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "cortex: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprint(stderr, portableUsageText(toolsScanUsage))
		return 2
	}
	// --days 0 is rejected rather than read as "everything": a zero-width window
	// finds nothing used, so it would propose removing every tool it knows —
	// the opposite of what someone reaching for 0 means. --all says it explicitly.
	if *days <= 0 {
		fmt.Fprintln(stderr, "cortex: --days must be positive (use --all for no window)")
		return 2
	}
	daysSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "days" {
			daysSet = true
		}
	})
	if *all && daysSet {
		fmt.Fprintln(stderr, "cortex: --all and --days are mutually exclusive")
		return 2
	}
	window := *days
	if *all {
		window = toolscan.AllTime
	}

	// A file that does not load keeps today's path: PatchConfig reports the error.
	if *write != "" {
		if cfg, path, statsURL, err := serverTarget(*write); err == nil {
			if err := praxisRefusal(cfg, path, statsURL); err != nil {
				fmt.Fprintf(stderr, "cortex: %v\n", err)
				return 1
			}
		}
	}

	res, err := toolscan.Scan(dirs, window, strings.Split(*keep, ","))
	if err != nil {
		fmt.Fprintf(stderr, "cortex: scanning agent logs: %v\n", err)
		return 1
	}
	if res.Files == 0 {
		var looked []string
		for _, a := range res.Agents {
			looked = append(looked, a.Dirs...)
		}
		fmt.Fprintf(stderr, "cortex: no agent logs found under %s — nothing to infer from\n", strings.Join(looked, ", "))
		return 1
	}

	fmt.Fprint(stdout, res.Summary(window))
	if *write == "" {
		fmt.Fprintln(stdout)
		fmt.Fprint(stdout, res.YAMLBlock())
		return 0
	}

	// Refuse to write a list inferred from no evidence. With zero observed tool
	// calls, "tools you have not called" degrades to "every tool I know about",
	// and the proposal above is that list — including ones a session genuinely
	// needs. This is not a rare edge: it is exactly a new install, where there is
	// little or no transcript history yet, which is also when someone is most
	// likely to accept the default. Printing the proposal is still useful; the
	// refusal is only about writing it unattended.
	if len(res.Called) == 0 {
		fmt.Fprintln(stdout)
		fmt.Fprint(stdout, res.YAMLBlock())
		// Describe the window that actually ran, and only suggest widening when
		// there is room to widen. Reporting "the last 30 day(s)" after --all was
		// both false and unactionable — it advised --days, which --all rejects.
		scope := fmt.Sprintf("the last %d day(s)", window)
		advice := "Use your agents for a while and re-run, widen the window with --days or --all,"
		if window <= toolscan.AllTime {
			scope = "any of your transcripts"
			advice = "Use your agents for a while and re-run,"
		}
		fmt.Fprintf(stderr, "\ncortex: not writing %s — the scan observed no tool calls in %s,\n"+
			"so it has no evidence for what you do not use. %s\n"+
			"or paste the block above yourself once you have checked it.\n",
			*write, scope, advice)
		return 1
	}

	// A single observed call clears the guard above and still proposes removing
	// nearly everything, because "not called" is measured against whatever little
	// was seen. The guard cannot be raised to an arbitrary N without blocking
	// legitimate light users, so warn instead and name the two ways out. Thin
	// evidence is a property of the input, not an error.
	for _, a := range res.Agents {
		if a.Thin {
			fmt.Fprintf(stderr, "\ncortex: thin evidence for %s — only %d distinct tool(s) seen in %d log file(s).\n"+
				"  A short history makes this list aggressive: anything unseen counts as unused.\n"+
				"  Consider --all, or check the list above before relying on it. Undo any name by\n"+
				"  deleting it from remove: in the config.\n", a.Agent, len(a.Called), a.Files)
		}
	}

	changed, err := toolscan.PatchConfig(*write, res.Candidates)
	if err != nil {
		fmt.Fprintf(stderr, "cortex: %v\n", err)
		return 1
	}
	if changed {
		fmt.Fprintf(stdout, "\nUpdated remove: list in %s (%d tool(s)).\n", *write, len(res.Candidates))
		fmt.Fprintln(stdout, "The config is hot-reloaded; no restart needed.")
	} else {
		fmt.Fprintf(stdout, "\n%s already up to date.\n", *write)
	}
	return 0
}
