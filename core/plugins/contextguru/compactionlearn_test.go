package contextguru

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/compactionpoint"

	"github.com/rossoctl/cortex/core/pipeline"
)

const claudeUA = "claude-cli/2.1.334 (external, cli)"

// learnTurn runs one request and its finish on p, as the pipeline does. The request is the
// client's own compaction when compaction is true. The usage bills `billed` tokens of input.
func learnTurn(t *testing.T, p *ContextGuru, compaction bool, billed int) {
	t.Helper()
	learnTurnWith(t, p, compaction, billed, true)
}

// learnTurnWith marks the compaction with the header when marked is true. Else the request carries
// only Claude Code's compaction prompt, as a text block of the last user message.
func learnTurnWith(t *testing.T, p *ContextGuru, compaction bool, billed int, marked bool) {
	t.Helper()
	pctx := modelPctx("claude-sonnet-5")
	pctx.Headers = http.Header{"User-Agent": {claudeUA}, "Anthropic-Version": {"2023-06-01"}}
	if compaction && marked {
		pctx.Headers.Set("x-context-guru-request-kind", "compaction")
	}
	if !marked {
		// The same conversation on both turns, so the engine keeps one session and thread.
		last := `"continue"`
		if compaction {
			last = `[{"type":"text","text":"Your task is to create a detailed summary of the conversation so far"}]`
		}
		pctx.Body = []byte(`{"model":"claude-sonnet-5","system":"you are a coding agent","messages":[` +
			`{"role":"user","content":"fix the parser"},{"role":"assistant","content":"ok"},` +
			`{"role":"user","content":` + last + `}]}`)
	}
	invokeReq(p, pctx)
	if pipeline.GetState[cgThread](pctx, cgThreadStateKey) == nil {
		t.Fatal("OnRequest did not record the engine's session and thread")
	}
	pctx.StatusCode = 200
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-5", InputTokens: 3, CacheReadTokens: billed - 3}
	p.OnFinish(context.Background(), pctx)
}

// pointNow is what compactionPointFor answers for a fresh Claude Code request.
func pointNow(p *ContextGuru) (int, string) {
	pctx := modelPctx("claude-sonnet-5")
	pctx.Headers = http.Header{"User-Agent": {claudeUA}}
	point, src, _ := p.compactionPointFor(context.Background(), pctx, 1_000_000)
	return point, src
}

// The plugin writes the billed input of the turn before each client compaction. After
// compactionpoint.MinLearned of them, compactionPointFor reads that point back (context-guru#1629).
func TestLearn_AClientCompactionIsWrittenThenUsed(t *testing.T) {
	p := configuredInstall(t, true)
	const billed = 870_000
	for i := 0; i < compactionpoint.MinLearned; i++ {
		if _, src := pointNow(p); src == string(compactionpoint.Learned) {
			t.Fatalf("after %d compactions the point is already learned", i)
		}
		learnTurn(t, p, false, billed)
		learnTurn(t, p, true, 5_000)
	}
	point, src := pointNow(p)
	if src != string(compactionpoint.Learned) || point != billed {
		t.Fatalf("compactionPointFor = (%d, %q), want (%d, %q)", point, src, billed, compactionpoint.Learned)
	}
}

// An ordinary turn is not an observation: only the turn before a client compaction counts.
func TestLearn_NoCompactionLearnsNothing(t *testing.T) {
	p := configuredInstall(t, true)
	for i := 0; i < compactionpoint.MinLearned+1; i++ {
		learnTurn(t, p, false, 870_000)
	}
	if _, src := pointNow(p); src == string(compactionpoint.Learned) {
		t.Fatalf("source = %q with no compaction seen, want a point that is not learned", src)
	}
}

// claudeSettingsHome gives a home with a Claude Code settings file that pins a 1M window, and
// keeps the test's env free of the client's own overrides.
func claudeSettingsHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, ".claude", "settings.json")
	if err := os.WriteFile(file, []byte(`{"autoCompactWindow": 1000000}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for _, k := range []string{compactionpoint.OffEnv, "CLAUDE_CONFIG_DIR", "CLAUDE_CODE_AUTO_COMPACT_WINDOW", "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE", "DISABLE_AUTO_COMPACT", "DISABLE_COMPACT"} {
		t.Setenv(k, "")
	}
	return home
}

func configuredInstall(t *testing.T, local bool) *ContextGuru {
	t.Helper()
	p := New()
	p.SetLocalInstall(local)
	if err := p.Configure([]byte(`{` + offline + `}}`)); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if local {
		// Configure builds the production reader: the real home, the real env and the managed
		// settings of the machine. Swap it for one that sees only an empty temp home.
		p.claudeReader = hermeticReader(t.TempDir())
	}
	return p
}

// hermeticReader reads no env and only the files under home.
func hermeticReader(home string) *compactionpoint.ClaudeReader {
	return &compactionpoint.ClaudeReader{Getenv: func(string) string { return "" }, Home: home, Open: homeOnly(home)}
}

// A local install reads the user's Claude Code settings: a 1M pin puts C near 967k.
func TestSettings_ALocalInstallReadsTheClaudeSettings(t *testing.T) {
	home := claudeSettingsHome(t)
	p := configuredInstall(t, true)
	p.claudeReader = hermeticReader(home)
	point, src := pointNow(p)
	if src != string(compactionpoint.Configured) || point < 900_000 {
		t.Fatalf("local: compactionPointFor = (%d, %q), want a configured point near 967000", point, src)
	}
}

// A hosted install has no access to the user's file, so the same file changes nothing.
func TestSettings_AHostedInstallDoesNotReadThem(t *testing.T) {
	claudeSettingsHome(t)
	p := configuredInstall(t, false)
	if p.claudeReader != nil {
		t.Fatal("a hosted install built a settings reader")
	}
	point, src := pointNow(p)
	if src == string(compactionpoint.Configured) || point > 500_000 {
		t.Fatalf("hosted: compactionPointFor = (%d, %q), want the assumed point near 367000", point, src)
	}
}

// Claude Code may send its compaction with no x-context-guru-request-kind header. The prompt in
// the last user message is the mark then.
func TestLearn_ACompactionMarkedOnlyByItsPromptIsLearned(t *testing.T) {
	p := configuredInstall(t, true)
	const billed = 870_000
	for i := 0; i < compactionpoint.MinLearned; i++ {
		learnTurnWith(t, p, false, billed, false)
		learnTurnWith(t, p, true, 5_000, false)
	}
	point, src := pointNow(p)
	if src != string(compactionpoint.Learned) || point != billed {
		t.Fatalf("compactionPointFor = (%d, %q), want (%d, %q)", point, src, billed, compactionpoint.Learned)
	}
}

// A hosted install keeps one store for every user, so it learns nothing, however many
// compactions it sees.
func TestLearn_AHostedInstallLearnsNothing(t *testing.T) {
	p := configuredInstall(t, false)
	for i := 0; i < compactionpoint.MinLearned+2; i++ {
		learnTurn(t, p, false, 870_000)
		learnTurn(t, p, true, 5_000)
	}
	if point, src := pointNow(p); src == string(compactionpoint.Learned) {
		t.Fatalf("hosted: compactionPointFor = (%d, %q), want a point that is not learned", point, src)
	}
}

// homeOnly opens only the files under home, so the managed settings of the machine that runs the
// test are not read.
func homeOnly(home string) compactionpoint.Open {
	return func(path string) (fs.File, error) {
		if rel, err := filepath.Rel(home, path); err != nil || strings.HasPrefix(rel, "..") {
			return nil, fs.ErrNotExist
		}
		return osOpen(path)
	}
}
