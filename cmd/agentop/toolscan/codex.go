package toolscan

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// codex reads Codex's rollouts: <codex home>/sessions/YYYY/MM/DD/rollout-*.jsonl, and the
// ones `codex archive` moved to <codex home>/archived_sessions/. The codex home is
// $CODEX_HOME, else ~/.codex. Codex may compress a rollout (rollout-*.jsonl.zst).
var codex = agent{
	id:      "codex",
	name:    "Codex",
	logDirs: codexLogDirs,
	isLog: func(name string) bool {
		return strings.HasPrefix(name, "rollout-") &&
			(strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst"))
	},
	open:    openRollout,
	parse:   parseCodexLine,
	known:   codexKnownTools,
	implies: codexImplies,
	// Codex does its work with a handful of tools — the shell, apply_patch, update_plan —
	// so a real user can call as few as two. Fewer than that is barely any history.
	thin: 2,
}

func codexLogDirs() ([]string, error) {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		home = filepath.Join(h, ".codex")
	}
	return []string{filepath.Join(home, "sessions"), filepath.Join(home, "archived_sessions")}, nil
}

// openRollout opens a rollout, through zstd when its name ends with .zst.
func openRollout(path string) (io.ReadCloser, error) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied rollout dir
	if err != nil || !strings.HasSuffix(path, ".zst") {
		return f, err
	}
	d, err := zstd.NewReader(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return zstdFile{d, f}, nil
}

type zstdFile struct {
	*zstd.Decoder
	f *os.File
}

func (z zstdFile) Close() error {
	z.Decoder.Close()
	return z.f.Close()
}

// rolloutLine is the minimum of one rollout line that a tool call needs.
type rolloutLine struct {
	Timestamp time.Time `json:"timestamp"`
	Type      string    `json:"type"`
	Payload   struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		CallID    string `json:"call_id"`
		ID        string `json:"id"`
	} `json:"payload"`
}

// codexHosted names a call of a tool that OpenAI runs, which has no name, by the type the
// tool is declared with. That type is the name toolfilter matches the declaration by.
var codexHosted = map[string]string{
	"web_search_call":       "web_search",
	"image_generation_call": "image_generation",
	"tool_search_call":      "tool_search",
	"local_shell_call":      "local_shell",
}

// parseCodexLine reads the tool call of one rollout line, a response_item. A call to a
// tool in a namespace counts as a call of the namespace: Codex declares the namespace as
// one entry, so toolfilter removes it whole, by its name.
func parseCodexLine(line []byte) (time.Time, []call, bool) {
	// Every call type ends in _call; their results end in _output. A cheap prefilter, as
	// for Claude Code: most lines are not calls.
	if !bytes.Contains(line, []byte(`"response_item"`)) || !bytes.Contains(line, []byte(`_call"`)) {
		return time.Time{}, nil, false
	}
	var l rolloutLine
	if err := json.Unmarshal(line, &l); err != nil || l.Type != "response_item" {
		return time.Time{}, nil, false
	}
	p := l.Payload
	name := ""
	switch p.Type {
	case "function_call", "custom_tool_call":
		name = p.Name
		if p.Namespace != "" {
			name = p.Namespace
		}
	default:
		if name = codexHosted[p.Type]; name == "" {
			return time.Time{}, nil, false
		}
	}
	if name == "" {
		return l.Timestamp, nil, true
	}
	id := p.CallID
	if id == "" {
		id = p.ID
	}
	return l.Timestamp, []call{{id: id, name: name}}, true
}

// codexKnownTools is the set of Codex built-in tool names the scanner is willing to
// propose for removal, by the name toolfilter removes them by: a namespace by its own
// name. Membership is a claim that the tool is bundled and that its absence is safe when
// it is never called.
//
// Each name was seen as a top-level entry of a real request: `clock` and `collaboration` in
// Codex 0.179's default manifest (code mode), and `goals` in 0.177's through a LiteLLM
// gateway (core/plugins/inferenceparser/testdata/codex). A tool Codex describes inside
// another tool's description, as code mode describes apply_patch inside `exec`, has no
// entry to remove, so it is not here.
//
// Deliberately conservative, as for Claude Code. The shell (exec_command, write_stdin,
// shell, code mode's `functions` namespace), apply_patch, update_plan and
// request_user_input are omitted entirely, and so is tool_search, which reaches the
// deferred tools. So are the tools OpenAI runs (web_search, image_generation): their
// declarations are a few bytes, and web_search is also the name of Anthropic's server tool.
var codexKnownTools = []string{
	"clock",
	"collaboration",
	"goals",
}

// codexImplies maps a tool to the namespace it is in, for a log line that names the tool
// without its namespace, as Codex 0.165 logs code mode's `exec`.
var codexImplies = map[string][]string{
	"create_goal":     {"goals"},
	"get_goal":        {"goals"},
	"update_goal":     {"goals"},
	"sleep":           {"clock"},
	"followup_task":   {"collaboration"},
	"interrupt_agent": {"collaboration"},
	"list_agents":     {"collaboration"},
	"send_message":    {"collaboration"},
	"spawn_agent":     {"collaboration"},
	"wait_agent":      {"collaboration"},
}
