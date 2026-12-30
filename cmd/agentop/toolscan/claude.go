package toolscan

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/observe/claude"
)

// claudeCode reads Claude Code's transcripts: <config dir>/projects/<project>/<session>.jsonl,
// where the config dir is $CLAUDE_CONFIG_DIR, else ~/.claude.
var claudeCode = agent{
	id:      "claude-code",
	name:    "Claude Code",
	logDirs: claudeLogDirs,
	isLog:   func(name string) bool { return strings.HasSuffix(name, ".jsonl") },
	open:    openPlain,
	parse:   parseClaudeLine,
	known:   knownTools,
	implies: implies,
	// A real session touches Read/Edit/Bash and more within minutes, so fewer than this says
	// "barely any history" rather than "these are the tools I use". A smell test, not a
	// threshold with meaning.
	thin: 5,
}

func claudeLogDirs() ([]string, error) {
	dir, err := claude.DefaultConfigDir()
	if err != nil {
		return nil, err
	}
	return []string{filepath.Join(dir, "projects")}, nil
}

// transcriptEntry is the minimum shape needed. Decoding only these fields keeps
// the parse cheap on 40MB+ transcripts.
type transcriptEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Message   struct {
		Content []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content"`
	} `json:"message"`
}

// parseClaudeLine reads the tool_use blocks of one transcript line. The id is the tool_use
// block's: the same assistant turn is rewritten into the transcript on every resume.
func parseClaudeLine(line []byte) (time.Time, []call, bool) {
	// Hot path: the overwhelming majority of lines carry no tool call.
	// A literal substring check is far cheaper than parsing them.
	// bytes.Contains, not strings.Contains(string(line), …): converting would
	// copy every candidate line, and this is the hot path the prefilter exists
	// to keep cheap.
	if !bytes.Contains(line, []byte(`"tool_use"`)) {
		return time.Time{}, nil, false
	}
	var e transcriptEntry
	if err := json.Unmarshal(line, &e); err != nil {
		return time.Time{}, nil, false
	}
	var calls []call
	for _, c := range e.Message.Content {
		if c.Type == "tool_use" && c.Name != "" {
			calls = append(calls, call{id: c.ID, name: c.Name})
		}
	}
	return e.Timestamp, calls, true
}

func openPlain(path string) (io.ReadCloser, error) {
	return os.Open(path) //nolint:gosec // operator-supplied transcript dir
}

// knownTools is the set of Claude Code built-in tool names the scanner is
// willing to propose for removal. Membership is a claim that the tool is
// bundled and that its absence is safe when it is never called.
//
// Deliberately conservative. Tools that gate control flow (ExitPlanMode),
// carry state the model relies on (TodoWrite), or are the primary means of
// doing work (Bash, Read, Edit, Write, Glob, Grep) are omitted entirely, so
// they can never be proposed however long they sit unused in a window.
var knownTools = []string{
	"Artifact",
	"AskUserQuestion",
	"BashOutput",
	"CronCreate",
	"CronDelete",
	"CronList",
	"DesignSync",
	"EndConversation",
	"EnterWorktree",
	"ExitWorktree",
	"KillShell",
	"LSP",
	"ListAgents",
	"Monitor",
	"NotebookEdit",
	"PushNotification",
	"ReportFindings",
	"ScheduleWakeup",
	"SendFeedback",
	"SendMessage",
	"SlashCommand",
	"TaskOutput",
	"TaskStop",
	"WebFetch",
	"WebSearch",
	"Workflow",
}

// implies covers tools whose use is indirect: the transcript shows the driver
// being called, not the tool it depends on. Keeping the right-hand side
// whenever the left-hand side was called prevents the scan from proposing a
// tool that is reachable but never appears by name.
var implies = map[string][]string{
	"Agent":    {"SendMessage", "ListAgents", "TaskOutput", "TaskStop"},
	"Task":     {"SendMessage", "ListAgents", "TaskOutput", "TaskStop"},
	"Monitor":  {"TaskOutput", "TaskStop"},
	"Bash":     {"BashOutput", "KillShell"},
	"Workflow": {"TaskOutput", "TaskStop"},
	"Artifact": {"DesignSync"},
}
