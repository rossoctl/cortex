package main

// fixturehome is what a fixture keeps in the scratch HOME besides the session titles:
// a session archive, and agent transcripts for cortex import to find. Both are written
// under the scratch HOME only, and the importers are given explicit paths in it, so a
// capture never reads or writes the operator's own history.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/session/archive"
	"github.com/rossoctl/cortex/core/session/importer"
	bobimport "github.com/rossoctl/cortex/core/session/importer/bob"
	claudeimport "github.com/rossoctl/cortex/core/session/importer/claude"
	codeximport "github.com/rossoctl/cortex/core/session/importer/codex"
	opencodeimport "github.com/rossoctl/cortex/core/session/importer/opencode"
	piimport "github.com/rossoctl/cortex/core/session/importer/pi"
	"github.com/rossoctl/cortex/core/sessionapi"
)

// Transcript is one invented session in an agent's own transcript files, for cortex
// import to count.
type Transcript struct {
	// Agent is claude-code or codex.
	Agent string `yaml:"agent"`
	// ID is the session's id: a UUID, or the id of a fixture session, which an import
	// skips because Cortex recorded it live.
	ID string `yaml:"id"`
	// Project is the repository the session ran in, as /home/dev/<project>.
	Project string `yaml:"project"`
	Prompt  string `yaml:"prompt"`
	Model   string `yaml:"model"`
	// AgoStr is how long before now the session's last turn was, such as "400h".
	AgoStr string        `yaml:"ago"`
	Ago    time.Duration `yaml:"-"`
	Turns  int           `yaml:"turns"`
}

// scratchHome is the HOME a fixture may write in. It must be under the temp dir, where
// inScratch makes it: a capture run with the operator's own HOME would add invented
// transcripts to their agents' history.
func scratchHome() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(real, tmp+string(filepath.Separator)) {
		return "", fmt.Errorf("HOME %s is not a scratch directory: an archive or transcripts would land in your own history", home)
	}
	return home, nil
}

// importPaths are where the importers read, in the scratch HOME. Explicit, so no
// importer falls back to an environment variable such as CODEX_HOME.
func importPaths(home string) (claude, codex, bob, opencode, pi string) {
	return filepath.Join(home, ".claude"), filepath.Join(home, ".codex"),
		filepath.Join(home, ".bob", "bob.db"), filepath.Join(home, ".local", "share", "opencode", "opencode.db"),
		filepath.Join(home, ".pi", "agent")
}

// importOption serves POST /v1/import with the five importers that cortex runs.
func importOption(home string) sessionapi.Option {
	claude, codex, bob, opencode, pi := importPaths(home)
	return sessionapi.WithImport(sessionapi.Import{Rates: pricing.NewRegistry(nil),
		Sources: []importer.Source{claudeimport.New(claude), bobimport.New(bob), codeximport.New(codex),
			opencodeimport.New(opencode), piimport.New(pi)}})
}

// openArchive opens a session archive in the scratch HOME.
func openArchive(home string) (*archive.Archive, error) {
	return archive.Open(filepath.Join(home, ".cortex", "sessions"))
}

// writeTranscripts writes each transcript in its agent's format, dated back from now.
//
// THE REAL CLOCK'S NOW, NOT THE DEMO'S: an import skips a transcript older than the
// archive's retention by time.Now (importer.Run), and the demo's clock is months behind
// it. The screens show an import's counts only, so the dates do not reach them.
func writeTranscripts(home string, now time.Time, ts []Transcript) error {
	claude, codex, _, _, _ := importPaths(home)
	for _, t := range ts {
		last := now.Add(-t.Ago).UTC()
		first := last.Add(-time.Duration(max(t.Turns-1, 0)) * 40 * time.Second)
		var (
			path  string
			lines []any
		)
		switch t.Agent {
		case "claude-code":
			path = filepath.Join(claude, "projects", "-home-dev-"+t.Project, t.ID+".jsonl")
			lines = claudeLines(t, first)
		case "codex":
			path = filepath.Join(codex, "sessions", first.Format("2006/01/02"),
				"rollout-"+first.Format("2006-01-02T15-04-05")+"-"+t.ID+".jsonl")
			lines = codexLines(t, first)
		default:
			return fmt.Errorf("transcript %s: agent %q is not claude-code or codex", t.ID, t.Agent)
		}
		var b strings.Builder
		for _, l := range lines {
			blob, err := json.Marshal(l)
			if err != nil {
				return err
			}
			b.Write(blob)
			b.WriteByte('\n')
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			return err
		}
		// An importer reads a transcript's age from its modification time too.
		if err := os.Chtimes(path, last, last); err != nil {
			return err
		}
	}
	return nil
}

// transcriptTurn is the tokens of one invented turn: the context grows as it goes.
func transcriptTurn(i int) (input, cacheRead, cacheWrite, output int) {
	return 6, 24000 + 3500*i, 1800, 420 + 30*(i%5)
}

func claudeLines(t Transcript, first time.Time) []any {
	cwd := "/home/dev/" + t.Project
	stamp := func(at time.Time) string { return at.Format("2006-01-02T15:04:05.000Z") }
	uuid := func(n int) string { return fmt.Sprintf("c0000000-0000-4000-8000-%012d", n) }
	base := func(n int, at time.Time) map[string]any {
		m := map[string]any{"isSidechain": false, "userType": "external", "cwd": cwd, "sessionId": t.ID,
			"version": "2.1.323", "gitBranch": "main", "uuid": uuid(n), "timestamp": stamp(at)}
		if n > 1 {
			m["parentUuid"] = uuid(n - 1)
		} else {
			m["parentUuid"] = nil
		}
		return m
	}
	var out []any
	n := 1
	user := base(n, first)
	user["type"] = "user"
	user["message"] = map[string]any{"role": "user", "content": t.Prompt}
	out = append(out, user)
	for i := 0; i < t.Turns; i++ {
		n++
		in, rd, wr, o := transcriptTurn(i)
		a := base(n, first.Add(time.Duration(i)*40*time.Second+3*time.Second))
		a["type"] = "assistant"
		a["requestId"] = fmt.Sprintf("req_%s_%03d", strings.ReplaceAll(t.ID, "-", ""), i)
		a["message"] = map[string]any{"id": fmt.Sprintf("msg_%s_%03d", strings.ReplaceAll(t.ID, "-", ""), i),
			"type": "message", "role": "assistant", "model": t.Model,
			"content":     []any{map[string]any{"type": "text", "text": "Done."}},
			"stop_reason": "end_turn",
			"usage": map[string]any{"input_tokens": in, "cache_creation_input_tokens": wr,
				"cache_read_input_tokens": rd, "output_tokens": o, "service_tier": "standard"}}
		out = append(out, a)
	}
	return out
}

func codexLines(t Transcript, first time.Time) []any {
	stamp := func(at time.Time) string { return at.Format("2006-01-02T15:04:05Z") }
	cwd := "/home/dev/" + t.Project
	out := []any{
		map[string]any{"timestamp": stamp(first), "type": "session_meta", "payload": map[string]any{
			"id": t.ID, "timestamp": stamp(first), "cwd": cwd, "originator": "codex_cli_rs",
			"cli_version": "0.172.0", "model_provider": "openai"}},
	}
	var total struct{ in, cached, out int }
	for i := 0; i < t.Turns; i++ {
		at := first.Add(time.Duration(i) * 40 * time.Second)
		in, rd, _, o := transcriptTurn(i)
		in += rd
		total.in += in
		total.cached += rd
		total.out += o
		text := "keep going"
		if i == 0 {
			text = t.Prompt
		}
		out = append(out,
			map[string]any{"timestamp": stamp(at), "type": "turn_context", "payload": map[string]any{
				"cwd": cwd, "model": t.Model, "turn_id": fmt.Sprintf("t%d", i+1), "effort": "medium"}},
			map[string]any{"timestamp": stamp(at.Add(time.Second)), "type": "response_item", "payload": map[string]any{
				"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": text}}}},
			map[string]any{"timestamp": stamp(at.Add(3 * time.Second)), "type": "response_item", "payload": map[string]any{
				"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Done."}}}},
			map[string]any{"timestamp": stamp(at.Add(4 * time.Second)), "type": "event_msg", "payload": map[string]any{
				"type": "token_count", "rate_limits": nil, "info": map[string]any{
					"total_token_usage": map[string]any{"input_tokens": total.in, "cached_input_tokens": total.cached,
						"output_tokens": total.out, "reasoning_output_tokens": 0, "total_tokens": total.in + total.out},
					"last_token_usage": map[string]any{"input_tokens": in, "cached_input_tokens": rd,
						"output_tokens": o, "reasoning_output_tokens": 0, "total_tokens": in + o},
					"model_context_window": 272000}}},
		)
	}
	return out
}
