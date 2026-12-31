package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/core/pipeline"
)

// pipelineFetchTimeout bounds the one request this command makes. /v1/pipeline
// describes the composition the proxy already holds in memory — no storage read, no
// aggregation — so this is generous rather than tuned, and shorter than cost's budget
// for that reason. Held under apiclient.HeaderTimeout by
// TestCallerBudgets_FitUnderTheHeaderBackstop.
const pipelineFetchTimeout = 10 * time.Second

const pipelineUsage = `cortex pipeline — the plugin pipeline this proxy is running

Usage:
  cortex pipeline get             the active pipeline, as a table
  cortex pipeline get --json      the same, as JSON for a script
  cortex pipeline get --endpoint URL
                                   ask a specific proxy rather than the local one
  cortex pipeline enable <plugin> [--config PATH]
                                   turn a plugin on
  cortex pipeline disable <plugin> [--config PATH]
                                   turn a plugin off, keeping its settings

enable and disable change the config Cortex runs with, and Cortex loads the
change with no restart. disable sets on_error: off on the plugin's entry and
keeps its settings, and enable takes it out again. enable on a plugin with no
entry adds one with its default settings; a plugin that cannot start with them
is refused, and its entry is yours to write.

Shows the same composition as the viewer's Pipeline pane: every plugin in order,
inbound chain then outbound, with the application between them.

DESCRIPTION is last and unpadded, because descriptions are long enough that a
padded column pushes the table past any normal terminal width. A plugin that
declares none simply ends its row early.

Two columns the pane has are deliberately absent here. EVENTS counts invocations
seen in cached session events, which a one-shot command has none of, and DEPS is a
✓/✗ derived from the chain rather than something the proxy states. --json carries
requires/requiresAny for anything that wants to compute the latter.

Flags:
`

// runPipeline implements `agentop pipeline <action>`.
func runPipeline(args []string, stdout, stderr io.Writer) int {
	// An explicit request for help is a successful answer, so it goes to stdout and
	// exits 0; a missing or wrong action is an error on stderr. Same split as
	// `agentop tools` and `agentop service`.
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			fmt.Fprint(stdout, portableUsageText(pipelineUsage))
			return 0
		}
	}
	if len(args) > 0 && (args[0] == "enable" || args[0] == "disable") {
		return runPipelineToggle(args[0], args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "get" {
		fmt.Fprint(stderr, portableUsageText(pipelineUsage))
		return 2
	}

	fs := flag.NewFlagSet("pipeline get", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false,
		"emit the pipeline as JSON, in /v1/pipeline's own shape and field names")
	endpoint := fs.String("endpoint", "",
		clientEndpointUsage())
	// SILENCED, and printed from the Parse result instead — the shape cmd_tools.go uses and
	// the reason it uses it. Left to write the usage itself, fs.Usage fires on BOTH a help
	// request and a parse error, and it has only one stream to write to: pointing it at
	// stderr put `pipeline get --help` entirely on stderr with nothing on stdout, which is
	// the opposite of what the comment above this function claims. ErrHelp is the flag
	// package's own answer to which of the two happened, so the branch below can send help
	// to stdout and a usage error to stderr.
	fs.Usage = func() {}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeGetUsage(stdout, fs)
			return 0
		}
		// Parse has already written its own line to stderr; the usage joins it there.
		writeGetUsage(stderr, fs)
		return 2
	}
	// REFUSED, not ignored, and the consequence is worse than a stray word. flag.Parse
	// stops at the first non-flag argument, so `pipeline get typo --endpoint URL --json`
	// parsed NEITHER flag: it fell back to the local proxy and answered about a different
	// one than the operator named, as a human table for a caller that asked for JSON, and
	// exited 0 with nothing on stderr. Silently reporting the wrong proxy's pipeline is
	// not a thing to do quietly.
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "cortex pipeline get: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprintln(stderr, "  flags must come before any other argument; see `cortex pipeline --help`")
		return 2
	}

	target := *endpoint
	if target == "" {
		target = clientSessionEndpoint()
	}
	if target == "" {
		if why := clientConfigProblem(); why != "" {
			fmt.Fprintf(stderr, "cortex pipeline get: no --endpoint given, and %s\n", why)
			fmt.Fprintln(stderr, "  fix the file; `cortex service status` says whether Cortex is still serving")
			return 1
		}
		fmt.Fprintln(stderr, "cortex pipeline get: no --endpoint given and no local Cortex is configured")
		fmt.Fprintln(stderr, "  is Cortex installed and running? `cortex service status`")
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), pipelineFetchTimeout)
	defer cancel()
	view, err := apiclient.New(target).GetPipeline(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "cortex pipeline get: %v\n", err)
		switch {
		case errors.Is(err, apiclient.ErrNotFound):
			// A reachable proxy whose session API was built without the pipeline
			// endpoint. Different problem from a proxy that is down, so a different
			// hint — telling this user to check whether Cortex is running sends them
			// to the one thing that is working.
			fmt.Fprintln(stderr, "  this proxy does not serve /v1/pipeline — it may predate the endpoint")
		default:
			fmt.Fprintln(stderr, "  is Cortex running? `cortex service status`")
		}
		return 1
	}

	if *asJSON {
		return writePipelineJSON(view, stdout, stderr)
	}
	writePipelineTable(view, stdout)
	return 0
}

// writeGetUsage prints `pipeline get`'s usage plus its flag list to w.
//
// The flag list comes from the FlagSet that parsed the arguments, so it cannot drift from
// the flags actually accepted.
func writeGetUsage(w io.Writer, fs *flag.FlagSet) {
	fmt.Fprint(w, portableUsageText(pipelineUsage))
	out := fs.Output()
	fs.SetOutput(w)
	fs.PrintDefaults()
	fs.SetOutput(out)
}

// writePipelineJSON emits the view in /v1/pipeline's own shape.
//
// The server's struct re-encoded, NOT a spelling of its own: a script reading this and
// a script reading the endpoint should not have to learn two vocabularies for one
// answer. PipelinePlugin.Config is json.RawMessage, so a plugin's config passes through
// byte-for-byte as the proxy redacted it.
func writePipelineJSON(view *apiclient.PipelineView, stdout, stderr io.Writer) int {
	// An absent chain is [] on the wire, never null. The server treats that as a contract
	// — sessionapi/server_test.go pins "Empty slices, not null — the UI expects []" — but
	// this re-encodes a decoded struct whose slices carry no omitempty, so a response that
	// OMITS a key decodes to a nil slice and marshals back as null. A compliant proxy never
	// omits one; an older or non-compliant one does, and that is the same population the
	// 404 branch above already handles separately. Normalising here keeps --json's promise
	// to speak the endpoint's shape true for both.
	out := *view
	if out.Inbound == nil {
		out.Inbound = []apiclient.PipelinePlugin{}
	}
	if out.Outbound == nil {
		out.Outbound = []apiclient.PipelinePlugin{}
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(&out); err != nil {
		fmt.Fprintf(stderr, "cortex pipeline get: writing JSON: %v\n", err)
		return 1
	}
	return 0
}

// writePipelineTable renders the human view: one row per plugin, inbound chain then the
// application divider then outbound, with each plugin's config indented beneath its row.
//
// PLAIN TEXT, with no lipgloss styling, unlike the pane this mirrors. The pane knows it
// is drawing to a terminal; this writes to whatever stdout is, which is a pipe often
// enough that colour escapes would land in a file or a diff as noise. The columns are
// padded to a measured width instead, which is the part that survives redirection.
func writePipelineTable(view *apiclient.PipelineView, stdout io.Writer) {
	if len(view.Inbound) == 0 && len(view.Outbound) == 0 {
		// Stated rather than printing a bare header. An empty pipeline is a real and
		// legal configuration — a proxy passing traffic through with no plugins — and a
		// blank table cannot be told from a failed decode.
		fmt.Fprintln(stdout, "  (no plugins configured in either direction)")
		return
	}

	// One width for both chains, so the inbound and outbound halves line up under one
	// header rather than reading as two unrelated tables.
	//
	// lipgloss.Width, never len() and never a rune count — the convention
	// tui/spend_strip.go:513 states and the bug footer.go records: a width counted in
	// bytes and then padded as display columns overflows on any wide character. Measured
	// here before the fix, a CJK plugin name drifted every column to its right by 8.
	//
	// Two sequential loops rather than concatenating the chains into a third slice: the scan
	// reads two fields and copying every plugin to iterate them was work for nothing.
	//
	// The SANITISED value is measured, because that is the string the row will print — a
	// name whose control characters become U+FFFD is a different width from the raw one.
	nameW, directionW := lipgloss.Width("PLUGIN"), lipgloss.Width("DIRECTION")
	for _, chain := range [][]apiclient.PipelinePlugin{view.Inbound, view.Outbound} {
		for _, p := range chain {
			if n := lipgloss.Width(sanitizeCell(p.Name)); n > nameW {
				nameW = n
			}
			if d := lipgloss.Width(sanitizeCell(p.Direction)); d > directionW {
				directionW = d
			}
		}
	}

	// DESCRIPTION is headed only when something will fill it: a pipeline whose plugins all
	// declare none would otherwise carry a labelled column with nothing under it.
	anyDescription := false
	for _, chain := range [][]apiclient.PipelinePlugin{view.Inbound, view.Outbound} {
		for _, p := range chain {
			if p.Description != "" {
				anyDescription = true
			}
		}
	}
	if anyDescription {
		fmt.Fprintf(stdout, "  %-2s  %s  %s  %-4s  %s\n",
			"#", padCells("DIRECTION", directionW), padCells("PLUGIN", nameW), "BODY", "DESCRIPTION")
	} else {
		fmt.Fprintf(stdout, "  %-2s  %s  %s  %s\n",
			"#", padCells("DIRECTION", directionW), padCells("PLUGIN", nameW), "BODY")
	}
	for _, p := range view.Inbound {
		writePipelineRow(p, nameW, directionW, stdout)
	}
	// The application sits BETWEEN the two chains, which is what makes the ordering
	// readable: inbound plugins run before it, outbound ones after. The pane draws the
	// same divider.
	//
	// Only when there is something on both sides of it. A pipeline with one chain empty is
	// ordinary — cortex-demos/context-guru/k8s/authbridge-config.yaml ships `inbound.plugins: []`
	// — and printing the divider there put it first or last, asserting that plugins run
	// before or after the application when none do. The whole-table guard above catches
	// only the case where BOTH chains are empty.
	if len(view.Inbound) > 0 && len(view.Outbound) > 0 {
		// Indent derived, not a literal: it lands under PLUGIN, whose column starts at
		// 2 + 2 + 2 + directionW + 2. The literal 17 was right only while directionW stayed
		// at len("DIRECTION"), and Direction is server-supplied — a wider one widened the
		// column and left the divider short of it.
		fmt.Fprintln(stdout, strings.Repeat(" ", 8+directionW)+"── (app) ──")
	}
	for _, p := range view.Outbound {
		writePipelineRow(p, nameW, directionW, stdout)
	}
}

// sanitizeCell replaces control characters in a server-supplied string so one row stays one
// row.
//
// NAME AND DIRECTION AS WELL AS DESCRIPTION. All three arrive in the same unauthenticated
// /v1/* response and land in the same Fprintf, so sanitising only the description proved
// less than its own comment claimed: a newline in a NAME split the row and left a fragment
// reading "BODY-FAKE  no", which looks like a legitimate row rather than like damage. A
// name also feeds the column-width scan, so one hostile value perturbs every other row.
//
// A newline splits the row and the continuation lands unindented, carrying whatever
// trailing whitespace preceded it — which defeats the no-trailing-whitespace property the
// unpadded-BODY branch below exists to hold. An ESC sequence is worse: it repositions the
// cursor or recolours the pane from a string the proxy never vouched for.
//
// U+FFFD rather than dropping the rune, so a mangled value reads as mangled instead of as a
// shorter string that means something else. The rule is pipeline.SanitizeControlRunes, the
// same one tui.sanitizeLabel applies.
//
// LATENT against an honest proxy, which sends neither: plugin names come from a registry
// and plugins/deps.go rejects an unknown one at startup. It is reachable from a hostile or
// impersonating endpoint, which --endpoint accepts by name and which the session API's own
// trust model admits — no authentication, and a wildcard bind unless bind_loopback_only is
// set. This is about what the wire permits, not what the plugins currently send.
func sanitizeCell(s string) string {
	return pipeline.SanitizeControlRunes(s)
}

// padCells right-pads s to w DISPLAY COLUMNS.
//
// Not "%-*s", which pads to a byte count: a CJK name is three bytes per two columns, so
// the verb stops padding long before the column is filled and every column to its right
// shifts. lipgloss.Width is the module's own answer for this — see the comment on nameW.
func padCells(s string, w int) string {
	if pad := w - lipgloss.Width(s); pad > 0 {
		return s + strings.Repeat(" ", pad)
	}
	return s
}

// writePipelineRow prints one plugin's row, and its config beneath when it has one.
func writePipelineRow(p apiclient.PipelinePlugin, nameW, directionW int, stdout io.Writer) {
	body := "no"
	if p.ReadsBody {
		body = "yes"
	}
	// DESCRIPTION runs LAST and is NOT padded, which is the whole reason the table stays
	// readable. Measured across the shipped plugins, descriptions run 14 to 110 characters
	// with a median of 67: pad a column to the longest and every row is 150 columns wide,
	// so the columns that fit in 80 stop fitting in order to accommodate the one that
	// never will. Truncating is the other option and it is worse — a description cut at 30
	// characters is a sentence with its verb removed.
	//
	// What this does NOT do is keep every line inside 80 columns. A long description still
	// runs past it and wraps. The difference is that it wraps ALONE, on the row it belongs
	// to, while #/DIRECTION/PLUGIN/BODY stay aligned down the page and a row without a
	// description stays short.
	//
	// BODY is padded only when a description follows it. Padding unconditionally left a
	// trailing run of spaces on every plugin that declares none — invisible on screen,
	// but it lands in a redirected file and in a diff, and nothing in the repo's hooks
	// inspects a program's output for it.
	// Every server-supplied cell goes through sanitizeCell, and every one that is padded
	// goes through padCells: "%-9s" on Direction was the same byte-counting mistake the
	// comment on nameW rejects, measured at 2 columns of drift on a wide value.
	fmt.Fprintf(stdout, "  %-2d  %s  %s  ",
		p.Position, padCells(sanitizeCell(p.Direction), directionW), padCells(sanitizeCell(p.Name), nameW))
	if p.Description == "" {
		fmt.Fprintln(stdout, body)
	} else {
		fmt.Fprintf(stdout, "%-4s  %s\n", body, sanitizeCell(p.Description))
	}
	if len(p.Config) == 0 {
		return
	}
	// Re-indented rather than printed raw: the proxy sends compact JSON, and one long
	// line per plugin is the shape this command exists to improve on. Failure to indent
	// falls back to the bytes as they arrived — a config is worth showing even when it
	// is not worth reformatting.
	// NOT routed through sanitizeCell, and that is safe rather than an omission. This path
	// re-indents JSON, which cannot carry a raw control byte — one inside a string literal
	// makes the document invalid and the decode fails upstream, long before here — and an
	// ESCAPED control character stays escaped through json.Indent, so "\u001b" reaches the
	// terminal as those six characters and not as an ESC. The row fields above have no such
	// encoding protecting them, which is why they need the sanitiser and this does not.
	var buf bytes.Buffer
	if err := json.Indent(&buf, p.Config, "        ", "  "); err != nil {
		fmt.Fprintf(stdout, "        %s\n", strings.TrimSpace(string(p.Config)))
		return
	}
	fmt.Fprintf(stdout, "        %s\n", buf.String())
}
