package cli

import (
	"os"
	"strings"
	"testing"
)

// TestCheckToolDeferConfig is the reproduction for rossoctl/cortex#2302: the
// built-in config's context-guru entry carries a components.toolfilter block
// with only `remove: []`, no `defer` key. At preset ultrahigh that block
// replaces the preset's whole toolfilter block (not a merge), so deferral is
// silently off. doctor should say so, not only context-guru's log WARN.
func TestCheckToolDeferConfig_UltrahighWithRemoveOnlyBlockAdvises(t *testing.T) {
	env := newTestSetupEnv(t)
	writeTestConfig(t, env, `
pipeline:
  outbound:
    plugins:
      - name: inference-parser
      - name: context-guru
        on_error: enforce
        config:
          engine:
            preset: ultrahigh
            components:
              toolfilter:
                remove: []
`)
	prob := checkToolDeferConfig(env)
	if prob == nil {
		t.Fatal("expected a problem advising defer: auto, got nil")
	}
	if !strings.Contains(prob.reason, "ultrahigh") || !strings.Contains(prob.reason, "turns deferral off") {
		t.Fatalf("reason = %q, want it to name the preset and the deferral-off state", prob.reason)
	}
	if len(prob.fix) == 0 || !strings.Contains(prob.fix[0], "defer: auto") {
		t.Fatalf("fix = %v, want it to mention defer: auto", prob.fix)
	}
}

// TestCheckToolDeferConfig_UltrahighWithDeferAutoIsClean is the same shape
// with `defer: auto` added, as docs/context-guru-plugin.md tells an operator
// to add: no advisory.
func TestCheckToolDeferConfig_UltrahighWithDeferAutoIsClean(t *testing.T) {
	env := newTestSetupEnv(t)
	writeTestConfig(t, env, `
pipeline:
  outbound:
    plugins:
      - name: inference-parser
      - name: context-guru
        on_error: enforce
        config:
          engine:
            preset: ultrahigh
            components:
              toolfilter:
                defer: auto
                remove: []
`)
	if prob := checkToolDeferConfig(env); prob != nil {
		t.Fatalf("expected no problem, got %+v", prob)
	}
}

// TestCheckToolDeferConfig_UltrahighWithNoToolfilterBlockIsClean is the
// reviewer's must-fix case: an operator who switches only `preset` to
// ultrahigh and writes no components.toolfilter block at all gets the
// preset's own toolfilter, defer: auto included, so deferral is already on.
func TestCheckToolDeferConfig_UltrahighWithNoToolfilterBlockIsClean(t *testing.T) {
	env := newTestSetupEnv(t)
	writeTestConfig(t, env, `
pipeline:
  outbound:
    plugins:
      - name: inference-parser
      - name: context-guru
        on_error: enforce
        config:
          engine:
            preset: ultrahigh
`)
	if prob := checkToolDeferConfig(env); prob != nil {
		t.Fatalf("expected no problem with no toolfilter block, got %+v", prob)
	}
}

// TestCheckToolDeferConfig_XhighWithRemoveOnlyIsClean is the built-in
// template's own default (cmd/cortex/local.go): preset xhigh never defers, so
// the same remove-only block is correct as written, not a bug.
func TestCheckToolDeferConfig_XhighWithRemoveOnlyIsClean(t *testing.T) {
	env := newTestSetupEnv(t)
	writeTestConfig(t, env, `
pipeline:
  outbound:
    plugins:
      - name: inference-parser
      - name: context-guru
        on_error: enforce
        config:
          engine:
            preset: xhigh
            components:
              toolfilter:
                remove: []
`)
	if prob := checkToolDeferConfig(env); prob != nil {
		t.Fatalf("expected no problem for preset xhigh, got %+v", prob)
	}
}

// TestCheckToolDeferConfig_NoContextGuruEntryIsClean covers a pipeline with no
// context-guru plugin at all.
func TestCheckToolDeferConfig_NoContextGuruEntryIsClean(t *testing.T) {
	env := newTestSetupEnv(t)
	writeTestConfig(t, env, `
pipeline:
  outbound:
    plugins:
      - name: inference-parser
`)
	if prob := checkToolDeferConfig(env); prob != nil {
		t.Fatalf("expected no problem with no context-guru entry, got %+v", prob)
	}
}

// writeTestConfig writes a minimal but loadable cortex config at env's config
// path, under a listener block config.Load does not reject.
func writeTestConfig(t *testing.T, env *setupEnv, pipelineYAML string) {
	t.Helper()
	if err := os.MkdirAll(env.cortexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "mode: proxy-sidecar\n" + strings.TrimLeft(pipelineYAML, "\n")
	if err := os.WriteFile(env.configPath(), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
