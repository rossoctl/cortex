// Package toolscan derives a tool-prune candidate list from the local logs of
// coding agents: Claude Code's transcripts and Codex's rollouts.
//
// Each agent is self-contained (see agent): where its logs are, how one line is
// read, and which of its tool names may be proposed. Scan runs the same steps for
// every agent, so adding one is a new agent value in its own file.
//
// The central limitation is structural: the scan counts the tools an agent
// *called*. A configured-but-never-invoked tool leaves no call at all. So the
// scan cannot enumerate the manifest — it can only intersect "tools we know the
// agent ships" with "tools this user never called".
//
// That shapes the safety rule: a name the scan has never heard of is always
// kept. Removing a tool the model needs is the harmful direction of failure;
// carrying a few extra definitions is merely expensive. Drift in an agent's
// table therefore costs savings, never correctness.
package toolscan

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// agent is one coding agent whose logs the scan reads.
type agent struct {
	id   string // the --dir key, as `cortex import --agent` names it
	name string // as the summary names it
	// logDirs are where the agent writes its logs, found the way the agent finds them.
	logDirs func() ([]string, error)
	// isLog reports, by file name, whether a file under those directories is a log.
	isLog func(name string) bool
	open  func(path string) (io.ReadCloser, error)
	// parse reads one log line. ok is false for a line that records no tool call; the
	// calls may still be empty when ok is true.
	parse func(line []byte) (at time.Time, calls []call, ok bool)
	// known is the table of names the scan may propose: each is a tool the agent
	// ships whose absence is safe when it is never called.
	known []string
	// implies keeps, when the key was called, the tools it uses without naming them.
	implies map[string][]string
	// thin is the number of distinct called tools below which the scan warns that
	// its proposal for this agent is aggressive.
	thin int
}

// agents are the agents the scan reads, in the order the summary lists them.
var agents = []agent{claudeCode, codex}

// call is one tool call in a log. name is the name toolfilter removes the tool by.
// id is the call's own id, or "" when the log gives none.
type call struct{ id, name string }

// AgentIDs are the agent names --dir accepts.
func AgentIDs() []string {
	ids := make([]string, len(agents))
	for i, a := range agents {
		ids[i] = a.id
	}
	return ids
}

// AgentResult is what the scan found in one agent's logs.
type AgentResult struct {
	Agent      string   // its name, as the summary prints it
	Dirs       []string // where the scan looked
	Files      int
	Lines      int      // tool-call lines inside the window
	Called     []string // tool names actually invoked in the window, sorted
	CallCounts map[string]int
	Candidates []string // known, called by no agent, not kept, not implied — sorted
	Kept       []string // names withheld by --keep or the implies table
	// Thin is true when the agent has calls, but fewer distinct ones than its
	// threshold: anything unseen counts as unused, so its list is aggressive.
	Thin bool
}

// Result is what a scan found, over every agent.
type Result struct {
	Since  time.Time
	Agents []AgentResult
	Files  int      // over every agent
	Called []string // called by any agent in the window, sorted
	// Candidates is the remove list: the union of the candidates of each agent
	// with at least one call in the window, sorted. An agent with logs but no
	// calls gives no evidence of what it does not use, so it adds none. When no
	// agent has a call, it is the union of every agent with logs, for display;
	// `--write` refuses to write it.
	Candidates []string
}

// AllTime, passed as days, disables the recency window: every tool call in every
// log counts as used. For one agent it is the safe direction to err in — a wider
// window can only find MORE of its tools in use, so it proposes fewer of them.
// Across agents it can add candidates: an agent whose only calls fall outside a
// narrower window adds none there, and adds its unused tools once they are inside.
const AllTime = 0

// Scan reads every agent's logs and derives the candidate list. dirs replaces an
// agent's own log directory, by agent id.
//
// There is one remove list for every agent behind the proxy, so a name any agent
// called is never proposed, whichever agent's table holds it.
func Scan(dirs map[string]string, days int, keep []string) (*Result, error) {
	// A zero Since means unbounded: no real timestamp is Before it.
	var since time.Time
	if days > 0 {
		since = time.Now().AddDate(0, 0, -days)
	}
	res := &Result{Since: since}

	called := map[string]struct{}{}
	for _, a := range agents {
		r := AgentResult{Agent: a.name, CallCounts: map[string]int{}}
		if d, ok := dirs[a.id]; ok {
			r.Dirs = []string{d}
		} else {
			d, err := a.logDirs()
			if err != nil {
				return nil, fmt.Errorf("locating %s's logs: %w", a.name, err)
			}
			r.Dirs = d
		}
		// One set across the agent's directories: Codex moves a rollout to
		// archived_sessions, and a fork there still copies its parent's calls.
		seenIDs := make(map[string]struct{})
		for _, dir := range r.Dirs {
			if err := scanDir(a, dir, since, seenIDs, &r); err != nil {
				return nil, err
			}
		}
		for name := range r.CallCounts {
			r.Called = append(r.Called, name)
			called[name] = struct{}{}
		}
		sort.Strings(r.Called)
		r.Thin = len(r.Called) > 0 && len(r.Called) < a.thin
		res.Files += r.Files
		res.Agents = append(res.Agents, r)
	}
	for name := range called {
		res.Called = append(res.Called, name)
	}
	sort.Strings(res.Called)

	keepSet := make(map[string]struct{}, len(keep))
	for _, k := range keep {
		if k = strings.TrimSpace(k); k != "" {
			keepSet[k] = struct{}{}
		}
	}
	evidence, shown := map[string]struct{}{}, map[string]struct{}{}
	for i, a := range agents {
		r := &res.Agents[i]
		// Expand the keep set with anything implied by a tool that WAS called.
		kept := make(map[string]struct{}, len(keepSet))
		for k := range keepSet {
			kept[k] = struct{}{}
		}
		for name := range r.CallCounts {
			for _, dep := range a.implies[name] {
				kept[dep] = struct{}{}
			}
		}
		for _, known := range a.known {
			if _, ok := called[known]; ok {
				continue
			}
			if _, ok := kept[known]; ok {
				r.Kept = append(r.Kept, known)
				continue
			}
			r.Candidates = append(r.Candidates, known)
		}
		sort.Strings(r.Candidates)
		sort.Strings(r.Kept)
		for _, c := range r.Candidates {
			if len(r.Called) > 0 {
				evidence[c] = struct{}{}
			}
			if r.Files > 0 {
				shown[c] = struct{}{}
			}
		}
	}
	if len(res.Called) == 0 {
		evidence = shown
	}
	for c := range evidence {
		res.Candidates = append(res.Candidates, c)
	}
	sort.Strings(res.Candidates)
	return res, nil
}

// scanDir adds the calls in every log under dir to r. A missing dir is no logs.
//
// Calls are deduplicated by their id, in seenIDs: a resumed or forked session writes
// earlier calls again, so counting raw occurrences would inflate heavily-resumed sessions.
func scanDir(a agent, dir string, since time.Time, seenIDs map[string]struct{}, r *AgentResult) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			// An agent that never ran, or a rollout Codex archived mid-walk.
			return nil
		}
		if err != nil {
			// Unreadable is not empty: skipping it hides calls, which proposes their tools.
			return fmt.Errorf("%w (the tool list would be incomplete, so refusing to guess)", err)
		}
		if d.IsDir() || !a.isLog(d.Name()) {
			return nil
		}
		r.Files++
		// Propagate: a partial scan silently proposes more tools.
		return scanFile(a, path, since, seenIDs, r)
	})
}

func scanFile(a agent, path string, since time.Time, seenIDs map[string]struct{}, r *AgentResult) error {
	f, err := a.open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w (the tool list would be incomplete, so refusing to guess)", err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	// Log lines routinely exceed the default 64KB (a single tool result can be
	// hundreds of KB), so give the scanner room before it errors.
	sc.Buffer(make([]byte, 0, 256*1024), 16*1024*1024)

	for sc.Scan() {
		at, calls, ok := a.parse(sc.Bytes())
		if !ok {
			continue
		}
		if !at.IsZero() && at.Before(since) {
			continue
		}
		// Counted AFTER the window filter. Counting before it meant the summary
		// reported the same figure for --days 1 and --days 36500 while printing
		// "window N day(s)" beside it, which reads as a broken window.
		r.Lines++

		for _, c := range calls {
			if c.id != "" {
				if _, dup := seenIDs[c.id]; dup {
					continue
				}
				seenIDs[c.id] = struct{}{}
			}
			r.CallCounts[c.name]++
		}
	}
	// A scanner error (a line past the 16MB cap, a read fault) silently stops
	// iteration. Swallowing it under-reports which tools were CALLED, which
	// makes the scan propose MORE for removal — failing toward removing a tool
	// the agent needs, the one direction this must not fail in.
	if err := sc.Err(); err != nil {
		return fmt.Errorf("%s: %w (the tool list would be incomplete, so refusing to guess)", path, err)
	}
	return nil
}

// YAMLBlock renders the candidate list as the config fragment an operator
// pastes (or --write patches) into the context-guru entry.
func (r *Result) YAMLBlock() string {
	var b strings.Builder
	// on_error is omitted: it defaults to enforce, and the remove list below
	// is what gates the tool filter.
	b.WriteString("      - name: context-guru\n")
	b.WriteString("        config:\n")
	b.WriteString("          engine:\n")
	// An engine with components but no preset runs no preset, which turns
	// every compaction off. So the block names the built-in preset.
	b.WriteString("            preset: xhigh\n")
	if len(r.Candidates) == 0 {
		// An empty toolfilter block would replace the preset's own block.
		return b.String()
	}
	b.WriteString("            components:\n")
	b.WriteString("              toolfilter:\n")
	fmt.Fprintf(&b, "                remove: [%s]\n", strings.Join(r.Candidates, ", "))
	return b.String()
}

// Summary is the human-readable preamble printed above the YAML block.
func (r *Result) Summary(days int) string {
	var b strings.Builder
	if days <= AllTime {
		b.WriteString("Scanned agent logs, all history (no window).\n")
	} else {
		fmt.Fprintf(&b, "Scanned agent logs, window %d day(s) since %s.\n", days, r.Since.Format("2006-01-02"))
	}
	for _, a := range r.Agents {
		b.WriteString("\n")
		if a.Files == 0 {
			fmt.Fprintf(&b, "%s: no logs in %s.\n", a.Agent, strings.Join(a.Dirs, ", "))
			continue
		}
		fmt.Fprintf(&b, "%s: %d log file(s), %d tool-call line(s).\n", a.Agent, a.Files, a.Lines)
		fmt.Fprintf(&b, "  Called in window (%d): %s\n", len(a.Called), joinOrNone(a.Called))
		if len(a.Called) == 0 && len(r.Called) > 0 {
			b.WriteString("  None of its tools are proposed: with no calls, nothing says which it does not use.\n")
		} else {
			fmt.Fprintf(&b, "  Proposed (%d): %s\n", len(a.Candidates), joinOrNone(a.Candidates))
		}
		if len(a.Kept) > 0 {
			fmt.Fprintf(&b, "  Withheld by --keep / implied-by-usage (%d): %s\n", len(a.Kept), joinOrNone(a.Kept))
		}
	}
	fmt.Fprintf(&b, "\nRemoval candidates (%d): %s\n", len(r.Candidates), joinOrNone(r.Candidates))
	b.WriteString("\nNames not in cortex's table for an agent are never proposed: removing a tool\n")
	b.WriteString("the model needs is the harmful failure, carrying extra definitions is not.\n")
	return b.String()
}

func joinOrNone(v []string) string {
	if len(v) == 0 {
		return "(none)"
	}
	return strings.Join(v, ", ")
}
