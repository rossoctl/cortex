package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/config"
)

// ibacChainHead is the outbound chain of the built-in config (cmd/cortex/local.go)
// up to the context-guru comment block.
const ibacChainHead = praxisBase + `pipeline:
  outbound:
    plugins:
      - name: inference-parser
      - name: mcp-parser
      - name: a2a-parser
`

const ibacGuru = `      # context-guru compacts the request context before it reaches the LLM.
      # It rewrites the request body, so it stays after every body reader.
      - name: context-guru
        on_error: enforce
        config:
          engine:
            preset: xhigh
`

const ibacEntry = `      - name: ibac
        on_error: observe
        config:
          judge_endpoint: http://127.0.0.1:11434
          judge_model: granite4.2:8b
          judge_tool_calls: true
`

func TestEnableIBACText_InsertsBeforeContextGuru(t *testing.T) {
	out, changed, err := enableIBACText(ibacChainHead + ibacGuru)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if want := ibacChainHead + ibacEntry + ibacGuru; out != want {
		t.Errorf("out =\n%s\nwant =\n%s", out, want)
	}
	loadText(t, out)
}

func TestEnableIBACText_KeepsAnExistingEntry(t *testing.T) {
	src := ibacChainHead + "      - name: ibac\n        on_error: off\n" + ibacGuru
	out, changed, err := enableIBACText(src)
	if err != nil || changed || out != src {
		t.Errorf("changed=%v err=%v out =\n%s", changed, err, out)
	}
}

func TestEnableIBACText_NoContextGuru(t *testing.T) {
	out, changed, err := enableIBACText(ibacChainHead)
	if err != nil || !changed || out != ibacChainHead+ibacEntry {
		t.Errorf("changed=%v err=%v out =\n%s", changed, err, out)
	}
}

func TestEnableIBAC_WritesAConfigThatLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	src := ibacChainHead + ibacGuru
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := enableIBAC(path); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if _, err := config.Load(path); err != nil {
		t.Errorf("config.Load: %v", err)
	}
	if got, err := os.ReadFile(path + ".before-agentop-migrate"); err != nil || string(got) != src {
		t.Errorf("previous config not kept (err %v):\n%s", err, got)
	}
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), "- name: ibac\n") {
		t.Errorf("no ibac entry:\n%s", got)
	}
	if changed, err := enableIBAC(path); err != nil || changed {
		t.Errorf("second run: changed=%v err=%v", changed, err)
	}
}

func TestParseSetupFlags_IBAC(t *testing.T) {
	o, err := parseSetupFlags([]string{"--ibac"}, os.Stderr)
	if err != nil || !o.ibac {
		t.Errorf("err %v, ibac %v", err, o.ibac)
	}
}

// A body writer ahead of ibac fails pipeline.New, so ibac goes directly after the last parser.
func TestEnableIBACText_GoesAfterTheLastParser(t *testing.T) {
	const prune = "      - name: tool-prune\n        config:\n          remove: [WebSearch]\n"
	out, changed, err := enableIBACText(ibacChainHead + prune)
	if err != nil || !changed || out != ibacChainHead+ibacEntry+prune {
		t.Errorf("changed=%v err=%v out =\n%s", changed, err, out)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(ibacChainHead+prune+ibacGuru), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := enableIBAC(path); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if got, _ := os.ReadFile(path); string(got) != ibacChainHead+ibacEntry+prune+ibacGuru {
		t.Errorf("file =\n%s", got)
	}
}

// The entry after the last parser is found by its place: two entries that share its name, or a
// bare name, do not stop the edit. A plugin ahead of the parsers is not setup's to judge.
func TestEnableIBACText_PlacesByPosition(t *testing.T) {
	const scripts = "      - name: script\n        config:\n          dir: a\n      - name: script\n        config:\n          dir: b\n"
	for _, tail := range []string{scripts, "      - tool-prune\n"} {
		out, changed, err := enableIBACText(ibacChainHead + tail)
		if err != nil || !changed || out != ibacChainHead+ibacEntry+tail {
			t.Errorf("changed=%v err=%v out =\n%s", changed, err, out)
		}
	}
	head := praxisBase + "pipeline:\n  outbound:\n    plugins:\n      - name: token-exchange\n      - name: inference-parser\n"
	if out, changed, err := enableIBACText(head); err != nil || !changed || out != head+ibacEntry {
		t.Errorf("token-exchange ahead of the parsers: changed=%v err=%v out =\n%s", changed, err, out)
	}
}

// config.Load expands ${VAR}, and the raw text that enableIBACText reads is not expanded.
func TestEnableIBACText_ReadsAChainWithAVarValue(t *testing.T) {
	t.Setenv("IBAC_TEST_POL", "observe")
	guru := strings.Replace(ibacGuru, "on_error: enforce", "on_error: ${IBAC_TEST_POL}", 1)
	out, changed, err := enableIBACText(ibacChainHead + guru)
	if err != nil || !changed || out != ibacChainHead+ibacEntry+guru {
		t.Errorf("changed=%v err=%v out =\n%s", changed, err, out)
	}
	kept := ibacChainHead + "      - name: ibac\n        on_error: ${IBAC_TEST_POL}\n" + guru
	loadText(t, kept)
	if out, changed, err := enableIBACText(kept); err != nil || changed || out != kept {
		t.Errorf("kept entry: changed=%v err=%v out =\n%s", changed, err, out)
	}
}

func TestEnableIBACText_RefusesAChainWithNoParser(t *testing.T) {
	if _, _, err := enableIBACText(praxisBase + "pipeline:\n  outbound:\n    plugins:\n      - name: tool-prune\n"); err == nil {
		t.Error("no error for a chain with no parser")
	}
}

func TestKeptIBACNote(t *testing.T) {
	for _, tc := range []struct{ entry, want string }{
		{ibacEntry, ""},
		{"      - name: ibac\n        on_error: off\n", "ibac entry kept, and it is off (on_error: off)"},
		{"      - ibac\n", "ibac entry kept, and it does not judge tool calls (judge_tool_calls is not true)"},
		{"      - name: ibac\n        config:\n          judge_tool_calls: false\n",
			"ibac entry kept, and it does not judge tool calls (judge_tool_calls is not true)"},
	} {
		if got := keptIBACNote(loadText(t, ibacChainHead+tc.entry)); got != tc.want {
			t.Errorf("%q: note %q, want %q", tc.entry, got, tc.want)
		}
	}
	if got := keptIBACNote(loadText(t, ibacChainHead)); got != "" {
		t.Errorf("no ibac entry: note %q", got)
	}
}

// ibacStepEnv is a setup env for --ibac whose config has no other pending change.
func ibacStepEnv(t *testing.T, chain string) *setupEnv {
	t.Helper()
	env := configEnv(t)
	env.opts.ibac = true
	linked := ibacLinked
	ibacLinked = func() bool { return true }
	t.Cleanup(func() { ibacLinked = linked })
	writeExe(t, env.configPath(), ibacChainHead+chain)
	for _, m := range []func(string, io.Writer) (bool, error){migrateConfig, migrateBobPricing, migrateMetricsPush, migrateEvents} {
		if _, err := m(env.configPath(), io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := migrateContextGuru(env.configPath(), io.Discard); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestConfigStepTurnsOnIBAC(t *testing.T) {
	env := ibacStepEnv(t, ibacGuru)
	old, _ := os.ReadFile(env.configPath())
	p, prob := configStep{}.plan(env)
	if prob != nil || p.verb != "update" || p.what != "the cortex config and turn on "+ibacConsent || env.configPinsPending {
		t.Fatalf("plan = %+v %v pinsPending=%v", p, prob, env.configPinsPending)
	}
	detail, u, err := configStep{}.apply(env, nil)
	if want := "~/.cortex/config.yaml · updated · IBAC on (observe)\n" + ibacPullLine; err != nil || detail != want {
		t.Fatalf("apply = %q %v, want %q", detail, err, want)
	}
	if b, _ := os.ReadFile(env.configPath()); keptIBAC(loadText(t, string(b))) == nil {
		t.Error("no ibac entry after apply")
	}
	if p, prob := (configStep{}).plan(env); prob != nil || !p.done || p.doneMsg != "~/.cortex/config.yaml (kept)" {
		t.Errorf("a second run = %+v %v", p, prob)
	}
	if err := u.fn(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(env.configPath()); !bytes.Equal(b, old) {
		t.Errorf("undo left %q, want %q", b, old)
	}
}

func TestConfigStepSaysWhatAKeptIBACEntryDoesNot(t *testing.T) {
	env := ibacStepEnv(t, "      - name: ibac\n        on_error: off\n"+ibacGuru)
	if p, prob := (configStep{}).plan(env); prob != nil || !p.done ||
		p.doneMsg != "~/.cortex/config.yaml (kept) · ibac entry kept, and it is off (on_error: off)" {
		t.Errorf("plan = %+v %v", p, prob)
	}
	// With another change pending, the apply row says it.
	b, _ := os.ReadFile(env.configPath())
	writeExe(t, env.configPath(), strings.Replace(string(b), pushOff, "", 1))
	if _, prob := (configStep{}).plan(env); prob != nil {
		t.Fatal(prob)
	}
	detail, _, err := configStep{}.apply(env, nil)
	if row, _, _ := strings.Cut(detail, "\n"); err != nil || !strings.Contains(row, " · ibac entry kept, and it is off (on_error: off) · ") {
		t.Errorf("apply = %q %v", detail, err)
	}
}

func TestConfigStepReportsAnIBACEditThatFails(t *testing.T) {
	env := ibacStepEnv(t, ibacGuru)
	if _, prob := (configStep{}).plan(env); prob != nil {
		t.Fatal(prob)
	}
	// The chain loses its parsers between the plan and the apply.
	writeExe(t, env.configPath(), praxisBase+"pipeline:\n  outbound:\n    plugins:\n      - name: tool-prune\n")
	_, _, err := configStep{}.apply(env, nil)
	var se stepError
	if !asStepError(err, &se) || se.reason != "IBAC could not be turned on in ~/.cortex/config.yaml" {
		t.Errorf("apply err = %v", err)
	}
}

func TestConfigStepRefusesIBACWithoutThePlugin(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		env := ibacStepEnv(t, ibacGuru)
		ibacLinked = func() bool { return false }
		if fresh {
			_ = os.Remove(env.configPath())
		}
		if _, prob := (configStep{}).plan(env); prob == nil || !strings.Contains(prob.reason, "no ibac plugin") {
			t.Errorf("fresh=%v: problem = %+v", fresh, prob)
		}
	}
}

func TestConfigStepNamesIBACOnAFreshConfig(t *testing.T) {
	env := ibacStepEnv(t, ibacGuru)
	_ = os.Remove(env.configPath())
	p, prob := configStep{}.plan(env)
	if prob != nil || p.what != "the cortex config (metrics push on, events export on, "+ibacConsent+")" {
		t.Errorf("plan = %+v %v", p, prob)
	}
}
