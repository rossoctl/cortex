package contextguru

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/rossoctl/context-guru/compactionpoint"

	"github.com/rossoctl/cortex/core/pipeline"
)

const claudeUA = "claude-cli/2.1.334 (external, cli)"

// learnTurn runs one request and its finish on p, as the pipeline does. The request is the
// client's own compaction when compaction is true. The usage bills `billed` tokens of input.
func learnTurn(t *testing.T, p *ContextGuru, compaction bool, billed int) {
	t.Helper()
	pctx := modelPctx("claude-sonnet-5")
	pctx.Headers = http.Header{"User-Agent": {claudeUA}, "Anthropic-Version": {"2023-06-01"}}
	if compaction {
		pctx.Headers.Set("x-context-guru-request-kind", "compaction")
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
	return p.compactionPointFor(context.Background(), pctx, 1_000_000)
}

// The plugin writes the billed input of the turn before each client compaction. After
// compactionpoint.MinLearned of them, compactionPointFor reads that point back (context-guru#1629).
func TestLearn_AClientCompactionIsWrittenThenUsed(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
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
	p := configured(t, `{`+offline+`}}`)
	for i := 0; i < compactionpoint.MinLearned+1; i++ {
		learnTurn(t, p, false, 870_000)
	}
	if _, src := pointNow(p); src == string(compactionpoint.Learned) {
		t.Fatalf("source = %q with no compaction seen, want a point that is not learned", src)
	}
}

// claudeSettingsHome gives a home with a Claude Code settings file that pins a 1M window, and
// keeps the test's env free of the client's own overrides.
func claudeSettingsHome(t *testing.T) {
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
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_AUTO_COMPACT_WINDOW", "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE", "DISABLE_AUTO_COMPACT", "DISABLE_COMPACT"} {
		t.Setenv(k, "")
	}
}

func configuredInstall(t *testing.T, local bool) *ContextGuru {
	t.Helper()
	p := New()
	p.SetLocalInstall(local)
	if err := p.Configure([]byte(`{` + offline + `}}`)); err != nil {
		t.Fatalf("configure: %v", err)
	}
	return p
}

// A local install reads the user's Claude Code settings: a 1M pin puts C near 967k.
func TestSettings_ALocalInstallReadsTheClaudeSettings(t *testing.T) {
	claudeSettingsHome(t)
	point, src := pointNow(configuredInstall(t, true))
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
