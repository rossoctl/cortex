package toolscan

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// rolloutCall renders one rollout line holding a function_call. namespace "" leaves it out.
func rolloutCall(ts time.Time, callID, namespace, name string) string {
	ns := ""
	if namespace != "" {
		ns = fmt.Sprintf(`"namespace":%q,`, namespace)
	}
	return fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call",%s"name":%q,"call_id":%q,"arguments":"{}"}}`,
		ts.Format(time.RFC3339Nano), ns, name, callID)
}

func rolloutMeta(ts time.Time) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"t1","cli_version":"0.179.0"}}`, ts.Format(time.RFC3339Nano))
}

// codexAt points the scan's Codex source at dir, and Claude Code's at an empty directory.
func codexAt(t *testing.T, dir string) map[string]string {
	return map[string]string{codex.id: dir, claudeCode.id: t.TempDir()}
}

func codexOf(res *Result) AgentResult { return agentOf(res, codex) }

// A call to a tool in a namespace is a call of the namespace: Codex declares the namespace as
// one entry, and toolfilter removes it whole, by its name. Counting the tool's own name would
// leave the namespace looking unused, and propose removing the tools the agent just called.
func TestCodex_NamespacedCallCountsAsItsNamespace(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeTranscript(t, dir, "rollout-a.jsonl", rolloutMeta(now), rolloutCall(now, "call_1", "collaboration", "spawn_agent"))
	res, err := Scan(codexAt(t, dir), 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := codexOf(res)
	if !contains(r.Called, "collaboration") || contains(r.Called, "spawn_agent") {
		t.Errorf("Called = %v, want the namespace collaboration, not spawn_agent", r.Called)
	}
	if contains(res.Candidates, "collaboration") {
		t.Errorf("collaboration was called; proposed anyway: %v", res.Candidates)
	}
	if !contains(res.Candidates, "clock") {
		t.Errorf("clock was not called and has evidence beside it; want it proposed: %v", res.Candidates)
	}
}

// Codex can log a call without the namespace its tool is declared in (0.165 logs code mode's
// exec so). implies maps such a tool to its namespace, so the namespace is withheld.
func TestCodex_ToolLoggedWithoutItsNamespaceKeepsTheNamespace(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeTranscript(t, dir, "rollout-a.jsonl", rolloutCall(now, "call_1", "", "sleep"))
	res, err := Scan(codexAt(t, dir), 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	if contains(res.Candidates, "clock") {
		t.Errorf("sleep is clock's tool; clock proposed anyway: %v", res.Candidates)
	}
	if !contains(codexOf(res).Kept, "clock") {
		t.Errorf("clock should be reported as withheld: %v", codexOf(res).Kept)
	}
}

// A forked thread starts with a copy of its parent's lines, so one call appears in two
// rollouts. It is one call.
func TestCodex_DeduplicatesByCallIDAcrossRollouts(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeTranscript(t, filepath.Join(dir, "2026", "12", "01"), "rollout-parent.jsonl", rolloutCall(now, "call_1", "goals", "create_goal"))
	writeTranscript(t, filepath.Join(dir, "2026", "12", "02"), "rollout-fork.jsonl",
		rolloutCall(now, "call_1", "goals", "create_goal"), // the copy
		rolloutCall(now, "call_2", "goals", "get_goal"))
	res, err := Scan(codexAt(t, dir), 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := codexOf(res); r.Files != 2 || r.CallCounts["goals"] != 2 {
		t.Errorf("Files = %d, goals counted %d times; want 2 files and 2 calls (call_1 once)", r.Files, r.CallCounts["goals"])
	}
}

// The same holds when the fork is archived: sessions/ and archived_sessions/ are one history.
func TestCodex_DeduplicatesByCallIDAcrossItsDirectories(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	now := time.Now()
	writeTranscript(t, filepath.Join(home, "sessions"), "rollout-parent.jsonl", rolloutCall(now, "call_1", "goals", "create_goal"))
	writeTranscript(t, filepath.Join(home, "archived_sessions"), "rollout-fork.jsonl",
		rolloutCall(now, "call_1", "goals", "create_goal"), // the copy
		rolloutCall(now, "call_2", "goals", "get_goal"))
	res, err := Scan(map[string]string{claudeCode.id: t.TempDir()}, 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := codexOf(res); r.CallCounts["goals"] != 2 {
		t.Errorf("goals counted %d times; want 2 (call_1 once)", r.CallCounts["goals"])
	}
}

func TestCodex_WindowsByTimestamp(t *testing.T) {
	dir := t.TempDir()
	writeTranscript(t, dir, "rollout-a.jsonl",
		rolloutCall(time.Now().AddDate(0, 0, -90), "call_old", "goals", "create_goal"),
		rolloutCall(time.Now(), "call_new", "collaboration", "spawn_agent"))
	res, err := Scan(codexAt(t, dir), 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	if contains(codexOf(res).Called, "goals") || !contains(res.Candidates, "goals") {
		t.Errorf("goals was called 90 days ago; want it a candidate in a 30-day window: called %v, candidates %v",
			codexOf(res).Called, res.Candidates)
	}
}

// A tool OpenAI runs has no name in its call; it is named by the type it is declared with,
// which is what toolfilter matches. Results (…_output) are not calls.
func TestCodex_NamesHostedCallsByTheirToolType(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().Format(time.RFC3339Nano)
	writeTranscript(t, dir, "rollout-a.jsonl",
		`{"timestamp":"`+now+`","type":"response_item","payload":{"type":"web_search_call","id":"ws_1","status":"completed"}}`,
		`{"timestamp":"`+now+`","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"call_1","input":"x"}}`,
		`{"timestamp":"`+now+`","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_1","output":"x"}}`,
		// Passes the prefilter, but is not a response_item.
		`{"timestamp":"`+now+`","type":"event_msg","payload":{"type":"function_call","name":"not_a_call","item":"response_item"}}`)
	res, err := Scan(codexAt(t, dir), 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := codexOf(res)
	if want := []string{"apply_patch", "web_search"}; strings.Join(r.Called, ",") != strings.Join(want, ",") {
		t.Errorf("Called = %v, want %v", r.Called, want)
	}
	if r.Lines != 2 {
		t.Errorf("Lines = %d, want 2 tool-call lines", r.Lines)
	}
}

// With no --dir, Codex's logs are found as Codex finds them: under $CODEX_HOME, in sessions/
// and in archived_sessions/, compressed or not. Any other file there is not a rollout.
func TestCodex_ReadsCodexHomeArchivedAndCompressed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	now := time.Now()
	writeTranscript(t, filepath.Join(home, "sessions", "2026", "12", "30"), "rollout-a.jsonl", rolloutCall(now, "call_1", "goals", "get_goal"))
	writeTranscript(t, filepath.Join(home, "sessions"), "notes.jsonl", rolloutCall(now, "call_2", "clock", "sleep"))
	archived := filepath.Join(home, "archived_sessions")
	if err := os.MkdirAll(archived, 0o755); err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	zipped := enc.EncodeAll([]byte(rolloutCall(now, "call_3", "collaboration", "wait_agent")+"\n"), nil)
	if err := os.WriteFile(filepath.Join(archived, "rollout-b.jsonl.zst"), zipped, 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Scan(map[string]string{claudeCode.id: t.TempDir()}, 30, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := codexOf(res)
	if r.Files != 2 {
		t.Errorf("Files = %d, want the two rollouts and not notes.jsonl", r.Files)
	}
	if want := "collaboration,goals"; strings.Join(r.Called, ",") != want {
		t.Errorf("Called = %v, want %s", r.Called, want)
	}
}

// A rollout that cannot be read to its end fails the scan: the calls after the fault would go
// uncounted, which proposes MORE for removal.
func TestCodex_UnreadableRolloutFailsTheScan(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rollout-a.jsonl.zst"), []byte("not zstd at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Scan(codexAt(t, dir), 30, nil); err == nil || !strings.Contains(err.Error(), "refusing to guess") {
		t.Fatalf("err = %v, want the scan refused", err)
	}
}

// The tools that do Codex's work are not in its table, so no window can propose them.
func TestCodex_PrimaryToolsAreNeverKnown(t *testing.T) {
	for _, never := range []string{"exec_command", "write_stdin", "shell", "functions", "exec", "apply_patch",
		"update_plan", "request_user_input", "tool_search", "web_search", "image_generation"} {
		if contains(codexKnownTools, never) {
			t.Errorf("%q must never be a removal candidate", never)
		}
	}
}
