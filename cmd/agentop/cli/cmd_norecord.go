package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/core/session"
)

// norecordTimeout bounds the two requests this command makes: the list, and the erase, which
// waits up to 10s for the archive on the server.
const norecordTimeout = 30 * time.Second

// runNoRecord stops recording one session and erases what Cortex holds of it (#1923,
// mid-session): DELETE /v1/sessions/{id}?norecord=1, the erase route with its guards.
//
// TWO STEPS, the second with --yes: the first says what would be erased and changes nothing. An
// erase cannot be undone, and inside Claude Code (`! agentop norecord <id>`) there is no prompt to
// answer, so --yes is the confirmation.
func runNoRecord(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("agentop norecord", flag.ContinueOnError)
	fs.SetOutput(stderr)
	yes := fs.Bool("yes", false, "stop the recording and erase; without it, only say what would be erased")
	endpoint := fs.String("endpoint", "",
		"session API URL of the proxy (default: the Cortex installed on this machine)")
	fs.Usage = func() {
		fmt.Fprint(stderr, `agentop norecord — stop recording a session, and erase what Cortex holds of it

Usage:
  agentop norecord SESSION          say what would be erased; changes nothing
  agentop norecord --yes SESSION    stop recording SESSION and erase it

SESSION is the session's id, as agentop's Sessions pane and "agentop export" show it. For
Claude Code it is Claude Code's own session id. Inside Claude Code:
  ! agentop norecord --yes <id>

Cortex erases the session, in memory and on disk, as the Sessions pane's x does, and keeps
none of its later calls in the session archive: the session's next requests are still
answered, and shown live, but not recorded. That lasts, also across a restart and however
long the session waits, until the session is erased again (x) or all sessions are cleared
(X), and an "agentop import" refuses the session meanwhile. The cost ledger and usage totals are kept: they hold no content.

Not erased: the agent's own transcript (Claude Code's ~/.claude/projects/.../<id>.jsonl)
is the agent's file, not Cortex's.

Only on a Cortex bound to loopback only (a laptop install), as every erase.
`)
		fmt.Fprintln(stderr, "\nFlags:")
		fs.PrintDefaults()
	}
	// Flags before or after the session: `agentop norecord <id> --yes` is how it reads aloud.
	var ids []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		ids, rest = append(ids, fs.Arg(0)), fs.Args()[1:]
	}
	if len(ids) != 1 || ids[0] == "" {
		fmt.Fprintln(stderr, "agentop norecord: name one session: agentop norecord [--yes] SESSION")
		return 2
	}
	id := ids[0]
	target := *endpoint
	if target == "" {
		target = localSessionEndpoint()
	}
	if target == "" {
		fmt.Fprintln(stderr, "agentop norecord: no --endpoint given and no local Cortex is configured")
		fmt.Fprintln(stderr, "  is Cortex installed and running? `agentop service status`")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), norecordTimeout)
	defer cancel()
	client := apiclient.New(target)
	conversation := session.IsConversation(id)
	if !conversation {
		fmt.Fprintf(stderr, "agentop norecord: %q is a shared bucket, not one conversation: Cortex never stops recording it.\n"+
			"  Erase it with the Sessions pane's x instead.\n", id)
		return 2
	}

	if !*yes {
		list, err := client.ListSessionsArchived(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "agentop norecord: %v\n", err)
			return 1
		}
		for _, s := range list.Sessions {
			if s.ID == id {
				fmt.Fprintf(stdout, "Would stop recording session %s%s and erase it, in memory and on disk.\n",
					id, describeSession(s))
				fmt.Fprintln(stdout, "Run again with --yes to do it. This cannot be undone.")
				return 0
			}
		}
		fmt.Fprintf(stdout, "Cortex holds nothing of session %s yet. With --yes it keeps the session's calls out of the archive from now on.\n", id)
		return 0
	}

	res, err := client.StopRecording(ctx, id, true)
	switch {
	case errors.Is(err, apiclient.ErrNoRecordUnsupported):
		fmt.Fprintf(stderr, "agentop norecord: %v\n", err)
		return 1
	case err != nil:
		fmt.Fprintf(stderr, "agentop norecord: nothing changed: %v\n", err)
		return 1
	case res.ArchiveError != "":
		fmt.Fprintf(stderr, "agentop norecord: stopped recording session %s and erased it from memory, but not from disk: %s\n",
			id, res.ArchiveError)
		return 1
	}
	if res.Sessions == 0 && res.ArchivedSessions == 0 {
		// Nothing was held under the id: most often a mistyped id, and then the real session is
		// still recorded. Said so, on stderr, though the mark is set.
		fmt.Fprintf(stdout, "Cortex held nothing of session %s; its calls will not be recorded from now on.\n", id)
		fmt.Fprintln(stderr, "agentop norecord: no session by that id was recorded yet. If the id is mistyped, the session you meant is still recorded:")
		fmt.Fprintln(stderr, "  check the id on agentop's Sessions pane, or run `agentop norecord ID` without --yes to see what it would erase")
		return 0
	}
	disk := ""
	if res.Bytes > 0 {
		disk = fmt.Sprintf(" (%d bytes from disk)", res.Bytes)
	}
	fmt.Fprintf(stdout, "Stopped recording session %s and erased it%s. Its next calls are not recorded; the cost ledger is kept.\n", id, disk)
	return 0
}

// describeSession is " (claude-code, 412 events, \"fix the test\")" as far as s says.
func describeSession(s session.SessionSummary) string {
	out := fmt.Sprintf("%d events", s.EventCount)
	if s.Agent != "" {
		out = s.Agent + ", " + out
	}
	if s.Title != "" {
		out += fmt.Sprintf(", %q", s.Title)
	}
	return " (" + out + ")"
}
