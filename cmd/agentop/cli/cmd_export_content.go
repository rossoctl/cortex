package cli

import (
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/term"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/exportpick"
	"github.com/rossoctl/cortex/core/portable"
)

// contentExportTimeout bounds the one request runExportContent makes, body read included:
// the whole export of every session it was asked for, redaction and writing on the way.
//
// Twice exportTimeout, for the work that content adds: the server walks every model call's
// content and redacts it, and the client writes it out, where the content-free export copies
// compact records. One session of 2288 calls (~5.2 GB of content) fills the ten minutes by
// itself — the same budget held for `--choose`, whose picked sessions export in ONE request,
// so its timeout is overall, never per session.
//
// Still generous against a healthy export rather than tight against a slow one, in
// exportTimeout's shape: HeaderTimeout (2 minutes) bounds the wait for the first byte, and a
// line is flushed per model call, so silence on a live connection means no calls, not no
// progress. A bigger budget is not a resumable one: an export that outlives this still dies
// part-way, its complete lines kept. --timeout replaces this budget for one export request,
// for a session (or a --choose selection) known to be bigger than it; the flag is the escape
// hatch this constant lacks, not a reason to raise it again.
const contentExportTimeout = 2 * exportTimeout

// runExportContent is `cortex export-content`: one session's model calls WITH THEIR CONTENT, as
// Inference-Perf wire JSONL, redacted by default (#1925). Its own command, beside the content-free
// `cortex export`, which never gains a content flag (C4); the proxy serves it only to this
// machine.
func runExportContent(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cortex export-content", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "write the export to this `file` (default: stdout)")
	force := fs.Bool("force", false, "overwrite --out when the file already exists")
	gzipOut := fs.Bool("gzip", false, "write the file gzip-compressed; requires --out ending in .gz")
	timeout := fs.Duration("timeout", 0, fmt.Sprintf("give the export request this `budget`, such as 45m or 2h, instead of the built-in %s", contentExportTimeout))
	sessions := &sessionIDs{}
	fs.Var(sessions, "session", "export this `session`: required, repeatable and comma-separated")
	since := fs.String("since", "", "export only calls newer than this far back, such as 168h or 7d")
	raw := fs.Bool("raw", false, "export the content UNREDACTED (only this machine can ask for it)")
	endpoint := fs.String("endpoint", "", clientEndpointUsage())
	list := fs.Bool("list", false, "list the sessions you can export, with their project, calls, tokens and labels, and exit")
	choose := fs.Bool("choose", false, "choose the sessions on a screen, then export them to --out")
	projectName := fs.String("project", "", "export every session of this `project`, as --list prints it, its subagents' sessions included")
	requestBody := fs.String("request-body", "forwarded", "which request `body` each line carries: forwarded (as Cortex sent it), original (as the client sent it) or both")
	fs.Usage = func() {
		fmt.Fprint(portableUsageWriter(stderr), `cortex export-content — a session's model calls with their content

Usage:
  cortex export-content --session ID              one wire line per model call, to stdout
  cortex export-content --session ID --out F      write to a file; --force overwrites
  cortex export-content --session ID --gzip --out F.gz
  cortex export-content --session ID --raw        unredacted (see below)
  cortex export-content --choose --out F          choose the sessions on a screen, then export
  cortex export-content --list                    the sessions you can export, one per line
  cortex export-content --session ID --timeout 45m
                                                  more than the built-in budget, for a big export
  cortex export-content --project ~/src/app --out F --timeout 2h
                                                  every session of a project, subagents' too
  cortex export-content --session ID --request-body original
                                                  the requests as the client sent them

--choose lists the sessions the archive holds, grouped by the folder they ran in, each with
its date, length, model calls, tokens and labels (! marks a labelled one). Nothing is chosen
at first: space chooses a session, or every session of a project; enter shows what will be
exported, and y exports it. A subagent's session goes with the session that started it. --list
prints the same rows as tab-separated text, for choosing the ids by hand.

--project takes the name a project is shown by — --list's PROJECT column, the home folder as ~,
or - for the sessions with no project; the full path as recorded matches too, trailing
separator and all — and exports every session of it, its subagents' sessions included, as space
on that project's row in --choose would. A row that cannot be exported (no model calls) is left
out and said so. The export is one request under one budget — the one --timeout sets, not the
labels check before it — and a big project needs --timeout.

Each line is one model call as Inference-Perf's wire format reads it: the forwarded
request, the response as the upstream sent it (a stream stays a stream, event by event),
its status, start time and duration, and a "cortex" object with the token split and the
tool calls the response asked for.

A plugin that rewrites requests (context-guru, tool-prune) makes the forwarded request
differ from the one the client sent. --request-body original writes the client's instead,
and --request-body both writes the forwarded one in "request" and the client's in
"cortex.originalRequest", only for a call a plugin rewrote. Both mark such a call with
"cortex.requestRewritten" and name the plugins in "cortex.requestRewrittenBy". Every body
written is redacted, and labelled, the same way. The default, forwarded, writes the export
as before. A call whose capture lacks the client's body is withheld under original, marked
"cortex.capture": "missing-original". Under both, its forwarded body is written, and
"cortex.originalRequestCapture" says "missing", or "undecodable" for a client's body in an
encoding Cortex does not read.

"cortex.seq" is the seq of the call's request record and "cortex.responseSeq" that of its
response record, which the content-free export ("cortex export --with-tool-calls") gives
the call's tool calls as callSeq: where that export has a tool call, it has the same session
id, seq and callIndex as here. (It leaves out calls still open, and a session's calls past
its limit.) A call with no response record (aborted, or failed before one was recorded) has
no responseSeq.

THE CONTENT IS REDACTED BY DEFAULT: API keys, private keys, tokens, passwords and other
secrets are replaced with markers, and "cortex.redactions" counts them. Redaction is best
effort: it finds secrets by format and by name, not every secret in free text. Images,
audio and documents are not read. Treat an export as sensitive: it holds the prompts and
the answers.

The ids a client puts in its requests to name the person or the machine (the device id in
Claude Code's metadata.user_id, whose account and email are emptied; OpenAI's user field)
are replaced with pseudonyms drawn for this export: the same within it, different in the
next one. So are the
user's name in home paths (any user), the local user and host names, and internal host
names (IBM domains by default); email addresses become markers, except an agent's own
vendor and no-reply ones. Your own display name is removed where it is written as a name
(a first name that is also a word, such as Will or Mark, only beside your surname or in a
path), in any script; in Chinese or Japanese text, only where it stands apart from the
characters around it. The local user, host and display name are those of the account Cortex runs as: you,
for "cortex service" and a Cortex you start yourself. If Cortex runs under another account
(a container, sudo, a shared server), your user and host names are not matched; put your
login in that account's redact-terms.txt and your name in its redact-names.txt. Cloud
project and account ids in a call's path and model id (Vertex, Bedrock) become markers too.
Owners and repositories on code forges (GitHub, GitLab, Bitbucket, and a GitHub Enterprise
host under an internal domain) become markers in URLs, git remotes and gh commands, except
GitHub's own pages and an agent vendor's repositories. Other people's names, more internal
domains, extra terms and more forge hosts come from four lists in the ~/.cortex folder of
the account Cortex runs under, one entry per line, UTF-8 (or UTF-16 with a byte-order
mark): redact-names.txt ("Dana Levi", "Levi, Dana", a login such as "jdoe"),
redact-hosts.txt ("corp.example.com"), redact-terms.txt (a GitHub login, a codename, a
customer; each line is a term, "#" only at a line's start is a comment) and
redact-forges.txt ("ghe.corp.example"). Cortex reads them, not this command, so edit the
lists, not this command's environment. A list that cannot be read stops the export.

Nothing is left out but what the redaction replaces: every requested session is exported.
A call is labelled instead, when its content holds a confidentiality marking or a client's
name; when it was imported from a transcript on disk ("cortex import"), not seen by Cortex
("imported"); or when its session is longer than the export reads, so the oldest calls are
not in it ("truncated"). "cortex.labels" says which, never what matched. The lists are
export-markers.txt and export-clients.txt, in the same ~/.cortex folder of the account Cortex
runs under. Neither has a default: with no entry a check is off, and the command says so when
it ends, with the labelled sessions. Each line also records the host its call went to
("cortex.host", not redacted); which gateways to accept is for whoever reads the export.

Personal instruction files that Claude Code attaches to a request itself (CLAUDE.md,
MEMORY.md and memory files, in its system reminders) keep their header lines, but their
content is replaced with filler of the same length. A file the agent reads or writes with a
tool is part of the work and is kept.

--raw exports the content as it was recorded, secrets included. It is for a file that
never leaves this machine.

A thinking block a redaction changed no longer matches its signature: such a call is marked
in "cortex.redactedThinking", and a replay must drop those blocks before resending it.

A session that asked not to be recorded exports nothing after its opt-out. A call recorded
without its content is a line marked "cortex.capture": "missing".

Every key of a line, what the redaction covers, and how to join this export with
"cortex export" are in Cortex's docs/content-export.md.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "cortex export-content: unexpected argument %q — write the export to a file with --out\n", fs.Arg(0))
		return 2
	}
	// Checked before the proxy or the picker is touched, as the output flags are: --choose never
	// opens a screen whose export a bad budget would cut short. 0 is "not given": flag.Duration's
	// zero, standing for the built-in contentExportTimeout rather than an unbounded export.
	if *timeout < 0 {
		fmt.Fprintln(stderr, "cortex export-content: --timeout is a length of time, such as 45m or 2h; it cannot be negative")
		return 2
	}
	budget := contentExportTimeout
	if *timeout > 0 {
		budget = *timeout
	}
	// Checked here with the other flags, so --choose never opens a screen for an export it
	// would refuse. The empty value counts as the default, as the proxy reads it.
	switch *requestBody {
	case "", "forwarded", "original", "both":
	default:
		fmt.Fprintln(stderr, "cortex export-content: --request-body is forwarded, original or both")
		return 2
	}
	// The output flags are checked first, so --choose never asks for a choice it cannot write.
	if *force && *out == "" {
		fmt.Fprintln(stderr, "cortex export-content: --force is for --out")
		return 2
	}
	gzNamed := *out != "" && strings.EqualFold(filepath.Ext(*out), ".gz")
	if *gzipOut && (*out == "" || !gzNamed) {
		fmt.Fprintln(stderr, "cortex export-content: --gzip writes a file ending in .gz, given with --out")
		return 2
	}
	if !*gzipOut && gzNamed {
		fmt.Fprintf(stderr, "cortex export-content: %s ends in .gz; add --gzip, or drop the suffix\n", *out)
		return 2
	}
	byProject := *projectName != ""
	if *list || *choose || byProject {
		switch {
		case *list && *choose:
			fmt.Fprintln(stderr, "cortex export-content: --list and --choose are two ways to pick; use one")
			return 2
		case byProject && (*list || *choose):
			fmt.Fprintln(stderr, "cortex export-content: --project picks its sessions as --list and --choose do; use one")
			return 2
		case len(sessions.ids) > 0:
			fmt.Fprintln(stderr, "cortex export-content: --list, --choose and --project pick the sessions themselves; drop --session")
			return 2
		case *list && (*out != "" || *gzipOut || *force || *raw || *timeout != 0):
			fmt.Fprintln(stderr, "cortex export-content: --list writes no export; drop --out, --gzip, --force, --raw and --timeout")
			return 2
		case *choose && *out == "":
			fmt.Fprintln(stderr, "cortex export-content: --choose writes to a file; give it with --out")
			return 2
		case *choose && !chooseOnTerminal():
			fmt.Fprintln(stderr, "cortex export-content: --choose needs a terminal; use --list, then --session")
			return 2
		}
		if (*choose || byProject) && *out != "" && !*force {
			// Only a file that is not there is free: one that cannot be looked at (no permission,
			// an I/O error, a name the system refuses) would fail after the person has chosen —
			// or, for --project, after minutes of checking labels.
			if _, err := os.Lstat(*out); err == nil {
				fmt.Fprintf(stderr, "cortex export-content: %s already exists; --force overwrites it\n", *out)
				return 1
			} else if !os.IsNotExist(err) {
				fmt.Fprintf(stderr, "cortex export-content: %v\n", err)
				return 1
			}
		}
	}
	// The proxy is found once: the sessions chosen from one proxy's list are exported from that
	// proxy, even if the configuration changes while the picker is open.
	target := *endpoint
	exportNamedEndpoint = target != ""
	if target == "" && (*list || *choose || byProject) {
		target = exportEndpoint()
	}
	if *list || *choose || byProject {
		if target == "" {
			fmt.Fprintln(stderr, "cortex export-content: no --endpoint given and no local Cortex is configured")
			return 1
		}
		groups, checksOff, clientHint, err := exportGroups(apiclient.New(target), *since, *requestBody, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "cortex export-content: %v\n", err)
			if errors.Is(err, apiclient.ErrNotFound) {
				fmt.Fprintln(stderr, "  this proxy has no session archive, or predates /v1/content-labels (`cortex update`)")
			}
			return 1
		}
		if *list {
			if err := exportpick.WriteList(stdout, groups); err != nil {
				fmt.Fprintf(stderr, "cortex export-content: %v\n", err)
				return 1
			}
			if checksOff != "" {
				fmt.Fprintln(stderr, "  "+checksOff)
			}
			if clientHint != "" {
				fmt.Fprintln(stderr, "  "+clientHint)
			}
			return 0
		}
		if byProject {
			// The picker replaced by a name: the same groups, the same folded subagents, the
			// same refusal of rows that cannot be exported — said here, where the picker would
			// have said it on its screen.
			ids, blocked := exportpick.PickProject(groups, *projectName)
			if len(ids) == 0 {
				if len(blocked) > 0 {
					fmt.Fprintf(stderr, "cortex export-content: every session of %s is not exportable (%s)\n",
						*projectName, strings.Join(blockedWhy(blocked, *since), ", "))
				} else {
					// The names the archive holds, so the right spelling is on the screen to
					// copy; "-" is how --list prints a session with no project.
					fmt.Fprintf(stderr, "cortex export-content: no project matches %q; the archive holds:\n", *projectName)
					var seen []string
					for _, g := range groups {
						if name := cmp.Or(g.Project, "-"); !slices.Contains(seen, name) {
							seen = append(seen, name)
							fmt.Fprintf(stderr, "  %s\n", name)
						}
					}
				}
				return 1
			}
			if len(blocked) > 0 {
				fmt.Fprintf(stderr, "  %d of the project's sessions left out, not exportable (%s)\n",
					len(blocked), strings.Join(blockedWhy(blocked, *since), ", "))
			}
			sessions.ids = ids
			// What the picker would have shown on its header, and --list at its end: which
			// checks were off, and where this Cortex reads the client-name list from — which a
			// portable Cortex is not ~/.cortex.
			if checksOff != "" {
				fmt.Fprintln(stderr, "  "+checksOff)
			}
			if clientHint != "" {
				fmt.Fprintln(stderr, "  "+clientHint)
			}
		} else {
			pm := exportpick.New(groups, checksOff, *out).WithHint(clientHint)
			if *since != "" {
				pm = pm.WithWarnings(exportpick.SinceWarning(*since))
			}
			if *raw {
				pm = pm.WithWarnings("UNREDACTED (--raw): the file holds every secret these sessions saw. Keep it on this machine.")
			}
			picked, err := runPicker(pm)
			if err != nil {
				fmt.Fprintf(stderr, "cortex export-content: %v\n", err)
				return 1
			}
			if !picked.Confirmed() {
				fmt.Fprintln(stderr, "  nothing exported")
				return 0
			}
			sessions.ids = picked.Chosen()
		}
	}
	if len(sessions.ids) == 0 {
		fmt.Fprintln(stderr, "cortex export-content: name a session with --session, or pick them with --choose or --list")
		return 2
	}
	if *raw {
		fmt.Fprintln(stderr, "cortex export-content: --raw: the export is NOT redacted and holds every secret the session saw")
	}
	if target == "" {
		target = exportEndpoint()
	}
	if target == "" {
		fmt.Fprintln(stderr, "cortex export-content: no --endpoint given and no local Cortex is configured")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	client := apiclient.New(target)
	body, err := client.ContentExport(ctx, sessions.ids, *since, *raw, *requestBody)
	if err != nil {
		fmt.Fprintf(stderr, "cortex export-content: %v\n", err)
		if errors.Is(err, apiclient.ErrNotFound) {
			fmt.Fprintln(stderr, "  this proxy has no session archive, or predates /v1/content-export (`cortex update`)")
		}
		return 1
	}
	defer body.Close()
	var dest io.Writer = stdout
	where := "(stdout)"
	if *out != "" {
		if *force {
			// Replaced, not truncated: a truncated file keeps its old mode (0644, say) and a
			// symlink would be followed. Removed and created fresh, it is 0600 and the link's own.
			if rerr := os.Remove(*out); rerr != nil && !os.IsNotExist(rerr) {
				fmt.Fprintf(stderr, "cortex export-content: %v\n", rerr)
				return 1
			}
		}
		f, ferr := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // content: its owner's only
		if ferr != nil {
			if os.IsExist(ferr) {
				fmt.Fprintf(stderr, "cortex export-content: %s already exists; --force overwrites it\n", *out)
			} else {
				fmt.Fprintf(stderr, "cortex export-content: %v\n", ferr)
			}
			return 1
		}
		defer f.Close()
		dest, where = f, *out
	}
	var gz *gzip.Writer
	if *gzipOut {
		gz = gzip.NewWriter(dest)
		dest = gz
	}
	// body → wholeLines → lineCounter → gzip → file: only whole lines reach the file, and the
	// counter, and the progress line it feeds, count only what did.
	counted := &lineCounter{w: dest, progress: newProgressPrinter(stderr).report}
	lines := &wholeLines{w: counted}
	if _, err := io.Copy(lines, body); err != nil {
		fmt.Fprintf(stderr, "cortex export-content: %v\n", err)
		if counted.err != nil {
			// The disk failed, not the export: what is on it may end anywhere.
			fmt.Fprintf(stderr, "  writing %s failed; it is incomplete and may end in a part line\n", where)
			return 1
		}
		// The part of a line still arriving is dropped, so the file ends on a whole line.
		if gz != nil {
			// FLUSHED, NEVER CLOSED, as `cortex export` does: Close writes the trailer that makes
			// the stream pass its CRC check, and a short export that passes gzip -t cannot be told
			// from a whole one once the exit code is gone. Flushed, every tool reports it
			// incomplete, and gzip -dc still recovers the lines before the failure.
			if ferr := gz.Flush(); ferr != nil {
				fmt.Fprintf(stderr, "cortex export-content: %v\n  writing %s failed; it is incomplete\n", ferr, where)
				return 1
			}
			// The count is what the file holds; a reader that drops the stream's tail (macOS's
			// gzip, by up to 64kB) gets fewer, so the count is not promised for gzip -dc.
			fmt.Fprintf(stderr, "  the export stopped part-way; %s is incomplete: it holds the %s complete lines before that point; gzip -dc %s recovers them (on macOS its gzip may drop the last 64kB)\n",
				where, plainCount(counted.lines), shellArg(*out))
			return 1
		}
		fmt.Fprintf(stderr, "  the export stopped part-way; %s holds the %s complete lines before it\n", where, plainCount(counted.lines))
		return 1
	}
	// A last line without its newline, on a stream that ended cleanly, is whole, and counted:
	// lineCounter counts newlines, so it would leave that line out of the summary.
	tail, err := lines.Close()
	if err != nil {
		fmt.Fprintf(stderr, "cortex export-content: %v\n  writing %s failed; it is incomplete and may end in a part line\n", err, where)
		return 1
	}
	if tail {
		counted.lines++
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			fmt.Fprintf(stderr, "cortex export-content: %v\n  writing %s failed; it is incomplete\n", err, where)
			return 1
		}
	}
	if counted.lines == 0 {
		fmt.Fprintf(stderr, "  no model calls to export for %s: none in the archive (within --since, if given), or the session asked not to be recorded\n",
			strings.Join(sessions.ids, ", "))
	}
	fmt.Fprintf(stderr, "  %s lines, %s → %s\n", plainCount(counted.lines), byteSize(counted.bytes), where)
	if labels, ok := apiclient.ContentExportLabels(body); ok {
		printExportLabels(stderr, labels)
	} else {
		fmt.Fprintln(stderr, "  label summary unavailable (an older Cortex, or something on the way dropped it); each line's labels are in cortex.labels")
	}
	return 0
}

// progressEvery is how often a streaming export says where it is. Without it a big one — a
// project, hours of content — is silent between "checking each session's labels…" and the
// summary, and a walk that takes twenty minutes looks hung. 30s is past the nerves and nothing
// at all for an export that finishes inside it.
const progressEvery = 30 * time.Second

// progressPrinter says an export's progress on stderr while it streams — "  2417 lines, 1100MB
// so far" — at most once per interval, and only once new lines have arrived since the last
// report. So a fast export says nothing (the summary line is its report), and a live but
// stalled connection repeats nothing: silence still means no records, which the timeouts catch,
// not no progress. now is the clock, a field so a test moves it.
type progressPrinter struct {
	w     io.Writer
	now   func() time.Time
	last  time.Time
	lines int64 // the lines counted when something was last said; 0 until then, so a first record still incomplete says nothing
}

// newProgressPrinter watches an export starting now.
func newProgressPrinter(w io.Writer) *progressPrinter {
	now := time.Now
	return &progressPrinter{w: w, now: now, last: now()}
}

// report is lineCounter's progress hook.
func (p *progressPrinter) report(lines, bytes int64) {
	if lines == p.lines { // nothing new to say
		return
	}
	if now := p.now(); now.Sub(p.last) < progressEvery {
		return
	} else {
		p.last = now
	}
	p.lines = lines
	fmt.Fprintf(p.w, "  %s lines, %s so far\n", plainCount(lines), byteSize(bytes))
}

// blockedWhy is the reasons the given rows are blocked, each once, in first-seen order: what
// --project says when it leaves rows out, in the picker's wording ("no model calls"). A window
// (--since) that left a session's calls uncounted says so: the calls are older than it, not
// absent.
func blockedWhy(rows []exportpick.Session, since string) []string {
	var why []string
	for _, r := range rows {
		reason := r.Blocked
		if since != "" && reason == "no model calls" {
			reason = "no model calls within --since"
		}
		if !slices.Contains(why, reason) {
			why = append(why, reason)
		}
	}
	return why
}

// exportGroups fetches the sessions the archive holds and their labels, for --list and --choose.
// The labels are read from the content, which takes a while on a large archive, so it says so.
// They are the labels of the request bodies requestBody writes, as the export will be.
//
// clientHint is "" when client names are set, and otherwise where to add them: each person keeps
// their own list, on their own machine.
func exportGroups(c *apiclient.Client, since, requestBody string, stderr io.Writer) (groups []exportpick.Group, checksOff, clientHint string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), exportTimeout)
	defer cancel()
	list, err := c.ListSessionsArchived(ctx)
	if err != nil {
		return nil, "", "", err
	}
	fmt.Fprintln(stderr, "  checking each session's labels…")
	labels, err := c.ContentLabels(ctx, nil, since, requestBody)
	if err != nil {
		return nil, "", "", err
	}
	home, _ := os.UserHomeDir()
	if !labels.ClientCheck {
		// Cortex reads the list, from the ~/.cortex of the account it runs as, which need not be
		// this command's: a path from this account's home would name a file Cortex never reads.
		clientHint = exportpick.ClientHint()
		if folder, ok := portableExportListFolder(); ok {
			clientHint = exportpick.ClientHintIn(folder)
		}
	}
	checksOff = exportpick.ChecksOff(labels.MarkerCheck, labels.ClientCheck)
	if folder, ok := portableExportListFolder(); ok {
		checksOff = exportpick.ChecksOffIn(labels.MarkerCheck, labels.ClientCheck, folder)
	}
	return exportpick.Build(list.Sessions, labels, home), checksOff, clientHint, nil
}

// portableExportListFolder is where the Cortex in use reads the export lists from, when that
// is not ~/.cortex: a portable Cortex reads them from its own directory (#2474). ok is false
// with portable mode off, and for an installed Cortex borrowed in portable mode, which still
// reads ~/.cortex.
func portableExportListFolder() (string, bool) {
	// With --endpoint the proxy named may be an install's or a cluster's, which reads
	// ~/.cortex, so its wording stays (clawgenti on #2477). Main can still have resolved this
	// directory's descriptor then, so the flag itself is what decides (CodeRabbit on #2478).
	if !portableReq.On || portableBorrowedInstall || portableResolved == nil || exportNamedEndpoint {
		return "", false
	}
	if _, own := portableOwnDir(); own {
		return "./" + portable.DirName, true
	}
	return "the " + portable.DirName + " folder of the portable Cortex in use", true
}

// exportNamedEndpoint is whether this export-content run was given --endpoint.
var exportNamedEndpoint bool

// exportEndpoint finds the local proxy when --endpoint is not given. A var so tests can watch
// how often it is asked.
var exportEndpoint = clientSessionEndpoint

// chooseOnTerminal reports whether --choose can draw its screen: stdin and stderr are terminals.
// A var so tests can say yes.
var chooseOnTerminal = func() bool {
	return term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stderr.Fd())
}

// runPicker runs the picker on the terminal, drawn on stderr, and returns it as it ended. A var
// so tests can drive it without a terminal.
var runPicker = func(m exportpick.Model) (exportpick.Model, error) {
	final, err := tea.NewProgram(m, tea.WithOutput(os.Stderr), tea.WithAltScreen()).Run()
	if err != nil {
		return m, err
	}
	return final.(exportpick.Model), nil
}

// printExportLabels says which exported sessions are labelled, and by what, and which content
// checks were off. The labels are in the file too, on each line (cortex.labels).
func printExportLabels(w io.Writer, l apiclient.ExportLabels) {
	for _, c := range []struct {
		on         bool
		what, file string
	}{
		{l.MarkerCheck, "marking check off: no confidentiality marking is listed", "export-markers.txt"},
		{l.ClientCheck, "client check off: no client is listed", "export-clients.txt"},
	} {
		if !c.on {
			fmt.Fprintf(w, "  %s (%s in Cortex's ~/.cortex)\n", c.what, c.file)
		}
	}
	switch {
	case l.TruncatedSessions == 1:
		fmt.Fprintln(w, "  1 session is longer than the export reads: its oldest calls are not in it (its lines are labelled truncated)")
	case l.TruncatedSessions > 1:
		fmt.Fprintf(w, "  %d sessions are longer than the export reads: their oldest calls are not in it (their lines are labelled truncated)\n", l.TruncatedSessions)
	}
	n := max(l.Labelled, len(l.Sessions))
	if n == 0 {
		if l.MarkerCheck || l.ClientCheck {
			fmt.Fprintln(w, "  no session is labelled")
		}
		return
	}
	if n == 1 {
		fmt.Fprintln(w, "  1 labelled session:")
	} else {
		fmt.Fprintf(w, "  %d labelled sessions:\n", n)
	}
	ids := slices.Sorted(maps.Keys(l.Sessions))
	for _, id := range ids {
		// A session id is the client's text, and an import takes it from a transcript as written:
		// a control character in it is shown as U+FFFD here, never sent to the terminal. The file
		// keeps it as it is.
		fmt.Fprintf(w, "    %s  %s\n", sanitizeCell(id), strings.Join(l.Sessions[id], ", "))
	}
	if l.Truncated || n > len(ids) {
		fmt.Fprintf(w, "    and %d more; every line's labels are in the file (cortex.labels)\n", n-len(ids))
	}
}
