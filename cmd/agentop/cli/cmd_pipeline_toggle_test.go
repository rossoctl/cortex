package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
)

func stubPluginCatalog(t *testing.T) {
	t.Helper()
	prev := pluginCatalog
	pluginCatalog = func(string) []apiclient.PluginCatalogEntry {
		return []apiclient.PluginCatalogEntry{
			{Name: "inference-parser"}, {Name: "tool-prune"},
			{Name: "evolve", RequiresAny: []string{"inference-parser"}},
			{Name: "ibac", Fields: []apiclient.PluginFieldEntry{{Name: "judge_endpoint", Required: true}}},
		}
	}
	t.Cleanup(func() { pluginCatalog = prev })
}

func runPipelineCmd(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = runPipeline(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestPipelineEnableDisable_TurnsAPluginOnAndOff(t *testing.T) {
	stubPluginCatalog(t)
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	original := readConfig(t, path)

	steps := []struct {
		action, wantOut string
		wantConfigEnd   string
	}{
		{"enable", "evolve is on.", "      - name: evolve\n"},
		{"disable", "evolve is off.", "      - name: evolve\n        on_error: off\n"},
		{"disable", "evolve is already off.", "      - name: evolve\n        on_error: off\n"},
		{"enable", "evolve is on.", "      - name: evolve\n"},
	}
	for _, s := range steps {
		code, out, errOut := runPipelineCmd(s.action, "evolve", "--config", path)
		if code != 0 || strings.TrimSpace(out) != s.wantOut {
			t.Fatalf("%s: exit %d, stdout %q, stderr %q; want %q", s.action, code, out, errOut, s.wantOut)
		}
		if got := readConfig(t, path); got != original+s.wantConfigEnd {
			t.Fatalf("after %s, config:\n%s", s.action, got)
		}
	}
}

func TestPipelineToggle_ReadsItsArguments(t *testing.T) {
	if code, out, _ := runPipelineCmd("enable", "--help"); code != 0 || !strings.Contains(out, "cortex pipeline enable <plugin>") {
		t.Errorf("--help: exit %d, stdout %q", code, out)
	}
	if code, _, errOut := runPipelineCmd("disable", "--config", "c.yaml", "evolve", "typo"); code != 2 || !strings.Contains(errOut, `unexpected argument "typo"`) {
		t.Errorf("an extra argument: exit %d, stderr %q", code, errOut)
	}
}

func TestPipelineEnable_RefusesAndSaysWhy(t *testing.T) {
	stubPluginCatalog(t)
	prev := checkPlugin
	checkPlugin = func(config.PluginEntry, pipeline.ListenerSupport) error { return errors.New("bundle_url is required") }
	t.Cleanup(func() { checkPlugin = prev })
	tests := []struct {
		name, plugin string
		failAfter    int32 // the poll the reload fails from: 1 is the probe, 2 the baseline; -1 is no Cortex
		wantErr      string
	}{
		{"a setting with no default", "ibac", 0, "cortex pipeline enable: ibac needs judge_endpoint, which has no default"},
		{"the proxy refuses it", "evolve", 3, "cortex pipeline enable: the change was not applied"},
		{"it cannot start, with no Cortex to try it", "evolve", -1, "evolve cannot start with these settings (bundle_url is required)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stats := closedAddr(t)
			if tc.failAfter >= 0 {
				stats = newFakeStats(t, tc.failAfter).addr()
			}
			path := serverEnv(t, stats, "")
			before := readConfig(t, path)
			code, _, errOut := runPipelineCmd("enable", tc.plugin, "--config", path)
			if code != 1 || !strings.Contains(errOut, tc.wantErr) {
				t.Fatalf("exit %d, stderr %q; want %q", code, errOut, tc.wantErr)
			}
			if readConfig(t, path) != before {
				t.Error("the config changed")
			}
		})
	}
}
