package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/tui"
)

const reportUsage = `cortex report — the viewer's panes as plain text

Usage:
  cortex report sessions [--agent NAME] [--columns LIST] [--sort COLUMN[:asc|:desc]]
                         [--endpoint URL] [--skip-claude-metadata]
  cortex report events --session ID [--columns LIST] [--sort COLUMN[:asc|:desc]]
                       [--no-tools] [--skip-summary] [--endpoint URL] [--skip-claude-metadata]

"sessions" prints the sessions pane of ` + "`cortex observe`" + `: every session the proxy
holds, its archive's included, with the pane's columns. "events" prints one session's
events pane: every event the proxy holds for it, one row per exchange, with its tool
rows and its subagents' rows.

Nothing is cut to fit: ids, titles, hosts and model names print whole, and the columns
are as wide as they need to be. There is no colour and no terminal is needed, so the
output can go to a file, a diff or an issue. A time such as "2h ago" in the UPDATED
column is relative to when the report ran.

A sessions report carries each session's title, and a title comes from what was typed
into the agent: the same text the viewer shows. An events report shows no prompt or
completion.

Run an action with --help for its flags.
`

// reportTimeout bounds one report, every request included. An events report reads a long
// session 2,000 events a page.
const reportTimeout = 10 * time.Minute

// runReport is `agentop report`: the sessions pane and a session's events pane, as plain text.
func runReport(args []string, stdout, stderr io.Writer) int {
	action := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	switch action {
	case "help":
		fmt.Fprint(stdout, portableUsageText(reportUsage))
		return 0
	case "sessions":
		return reportSessions(args, stdout, stderr)
	case "events":
		return reportEvents(args, stdout, stderr)
	case "":
		if len(args) > 0 && isHelpFlag(args[0]) {
			fmt.Fprint(stdout, portableUsageText(reportUsage))
			return 0
		}
	default:
		fmt.Fprintf(stderr, "cortex report: unknown action %q\n\n", action)
	}
	fmt.Fprint(stderr, portableUsageText(reportUsage))
	return 2
}

// isHelpFlag reports whether arg asks for help.
func isHelpFlag(arg string) bool {
	switch arg {
	case "-h", "-help", "--help":
		return true
	}
	return false
}

// reportFlags are the flags both actions take.
type reportFlags struct {
	endpoint     *string
	skipMetadata *bool
}

func addReportFlags(fs *flag.FlagSet) reportFlags {
	return reportFlags{
		endpoint: fs.String("endpoint", "",
			clientEndpointUsage()),
		skipMetadata: fs.Bool("skip-claude-metadata", false,
			"do not read Claude Code's transcripts for session titles; titles already in "+
				"~/.cortex/session-metadata.json and the ones the proxy serves still show"),
	}
}

// options is the report's client and title harvest, or the exit code when there is no proxy to
// ask.
func (f reportFlags) options(name string, stderr io.Writer) (tui.ReportOptions, int) {
	target := *f.endpoint
	if target == "" {
		target = clientSessionEndpoint()
	}
	if target == "" {
		if why := clientConfigProblem(); why != "" {
			fmt.Fprintf(stderr, "%s: no --endpoint given, and %s\n", name, why)
			fmt.Fprintln(stderr, "  fix the file; `cortex service status` says whether Cortex is still serving")
			return tui.ReportOptions{}, 1
		}
		fmt.Fprintf(stderr, "%s: no --endpoint given and no local Cortex is configured\n", name)
		fmt.Fprintln(stderr, "  is Cortex installed and running? `cortex service status`")
		return tui.ReportOptions{}, 1
	}
	o := tui.ReportOptions{Client: apiclient.New(target)}
	// Not in portable mode: naming sessions from Claude Code's transcripts writes
	// ~/.cortex/session-metadata.json, outside the portable directory, which is why
	// portable observe turns it off too (portableObserveOptions).
	// This directory's own portable Cortex keeps the nicknames `r` saves in its own
	// directory (tui.SetStateDir), so its report reads them from there, as observe does
	// (CodeRabbit on #2478). Harvest stays off below.
	if own, ok := portableOwnDir(); portableReq.On && ok {
		tui.SetStateDir(own.Dir)
	}
	if !*f.skipMetadata && !portableReq.On {
		o.Harvest = claudeHarvester(stderr)
	}
	return o, 0
}

func reportSessions(args []string, stdout, stderr io.Writer) int {
	const name = "cortex report sessions"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addReportFlags(fs)
	agent := fs.String("agent", "",
		"only this agent's sessions, as the viewer's agent scope lists them (claude-code, codex, …; "+
			"Other for the sessions no agent is named for). Case does not matter, and a retired "+
			"spelling such as bob-shell names today's agent")
	columns := fs.String("columns", "",
		"comma-separated `list` of columns to print, in that order (default: the viewer's); "+
			"--columns list names them")
	sortBy := fs.String("sort", "",
		"order rows by this `column`, ascending, or COLUMN:desc (default: the viewer's order)")
	fs.Usage = func() {
		fmt.Fprint(portableUsageWriter(stderr), `cortex report sessions — the sessions pane as plain text

Usage:
  cortex report sessions [--agent NAME] [--columns LIST] [--sort COLUMN[:asc|:desc]]
                         [--endpoint URL] [--skip-claude-metadata]
  cortex report sessions --columns list

The report is the table alone. Its columns are the viewer's: SESSION, TITLE, AGENT,
SERVER, UPDATED, EVENTS, TOKENS, COST, SAVED~, UNITS, CTX(1M). AGENT, SERVER and UNITS
print when the viewer would show them: AGENT when the list holds two agents, SERVER when
the proxy routes between servers, UNITS when a session on a subscription saved
usage-limit units. --columns prints any of them. SESSION is the full id, a pending
bucket's too, so each works as --session.

Column names are case-insensitive. SAVED names SAVED~, and CTX names CTX(1M). --sort
orders numbers as numbers and UPDATED by time. Ties keep the viewer's order.

Flags:
`)
		fs.PrintDefaults()
	}
	if code, done := parseReportFlags(fs, args, name, stderr); done {
		return code
	}
	if *columns == "list" {
		if err := tui.WriteSessionColumns(stdout); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", name, err)
			return 1
		}
		return 0
	}
	report := tui.SessionsReport{Agent: *agent, Columns: splitColumns(*columns), Sort: *sortBy}
	// Before the endpoint, so a wrong column is a flag error on a machine with no Cortex too.
	if err := tui.CheckSessionsReport(report); err != nil {
		return reportExit(name, err, stderr)
	}
	opts, code := common.options(name, stderr)
	if code != 0 {
		return code
	}
	report.ReportOptions = opts
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	return reportExit(name, tui.WriteSessionsReport(ctx, stdout, report), stderr)
}

// splitColumns is a --columns value as names, nil for "".
func splitColumns(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func reportEvents(args []string, stdout, stderr io.Writer) int {
	const name = "cortex report events"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addReportFlags(fs)
	sessionID := fs.String("session", "",
		"the session: its full id, or the end of one, such as the 8 characters the viewer's SESSION column shows")
	columns := fs.String("columns", "",
		"comma-separated `list` of columns to print, in that order (default: the viewer's); "+
			"--columns list names them")
	sortBy := fs.String("sort", "",
		"order rows by this `column`, ascending, or COLUMN:desc (default: arrival order)")
	noTools := fs.Bool("no-tools", false,
		"print no tool rows, and do not ask the proxy for the session's timeline")
	skipSummary := fs.Bool("skip-summary", false,
		"print the table alone, without the first line that names the session, its cost and the read time")
	fs.Usage = func() {
		fmt.Fprint(portableUsageWriter(stderr), `cortex report events — a session's events pane as plain text

Usage:
  cortex report events --session ID [--columns LIST] [--sort COLUMN[:asc|:desc]]
                       [--no-tools] [--skip-summary] [--endpoint URL] [--skip-claude-metadata]
  cortex report events --columns list

One row per exchange, a request with its response, as the viewer shows them, and under
it the exchange's tool calls. The calls of the pending buckets linked into the session
print among its events, at their time, as in the viewer, which reads each bucket's
newest 500. A subagent's rows print together under a header row, as an opened block
does in the viewer. Under --sort the rows print flat, with no headers, and a tool row
stays under its exchange. Ties keep arrival order. # is the arrival order, so it
cannot be sorted on.

When the report cannot read back to the session's start, it prints what it read and
says why on stderr: how many events the proxy gave no page for, or that the session
restarted while the report read it.

The first line names the session, then its lifetime cost (the sessions pane's COST),
then when the report read its data. --skip-summary leaves it out.

The rows show no prompt, no completion and no tool command. Two lines can carry text
that came from what was typed into the agent: the first line names a session by its
title, and a subagent's header row names it by the task it was given.

Flags:
`)
		fs.PrintDefaults()
	}
	if code, done := parseReportFlags(fs, args, name, stderr); done {
		return code
	}
	if *columns == "list" {
		if err := tui.WriteEventColumns(stdout); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", name, err)
			return 1
		}
		return 0
	}
	if *sessionID == "" {
		fmt.Fprintf(stderr, "%s: --session is required; `cortex report sessions` lists them\n", name)
		return 2
	}
	report := tui.EventsReport{Session: *sessionID, Columns: splitColumns(*columns), Sort: *sortBy,
		NoTools: *noTools, SkipSummary: *skipSummary, Warn: stderr}
	// Before the endpoint, so a wrong column is a flag error on a machine with no Cortex too.
	if err := tui.CheckEventsReport(report); err != nil {
		return reportExit(name, err, stderr)
	}
	opts, code := common.options(name, stderr)
	if code != 0 {
		return code
	}
	report.ReportOptions = opts
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	return reportExit(name, tui.WriteEventsReport(ctx, stdout, report), stderr)
}

// parseReportFlags parses an action's flags, which take no argument. done is set when the action
// is over: help asked for (0) or a flag or argument wrong (2).
func parseReportFlags(fs *flag.FlagSet, args []string, name string, stderr io.Writer) (code int, done bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, true
		}
		return 2, true
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", name, fs.Arg(0))
		return 2, true
	}
	return 0, false
}

// reportExit is a report's exit code: 0 when it printed, 2 for a request that is wrong on its
// face, 1 for a request the proxy could not answer.
func reportExit(name string, err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	fmt.Fprintf(stderr, "%s: %v\n", name, err)
	var usage *tui.ReportUsageError
	if errors.As(err, &usage) {
		return 2
	}
	return 1
}
