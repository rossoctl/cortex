package cli

import (
	"encoding/json"
	"errors"
	"os"
	"slices"

	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins"
	"gopkg.in/yaml.v3"
)

// ibacHandFix is the fix when enableIBACText cannot edit the config.
const ibacHandFix = "add an ibac entry to pipeline.outbound by hand (see docs/ibac-plugin.md)"

// ibacJudgeEndpoint and ibacJudgeModel are what setup --ibac writes.
const (
	ibacJudgeEndpoint = "http://127.0.0.1:11434"
	ibacJudgeModel    = "granite4.2:8b"
)

// ibacConsent names IBAC in the consent row: it sends typed prompts and tool calls to the judge.
const ibacConsent = "IBAC (it sends typed prompts and tool calls to " + ibacJudgeEndpoint + ")"

// ibacPullLine goes under the row when setup turns IBAC on.
const ibacPullLine = "IBAC judges requests and tool calls against the typed prompts with " + ibacJudgeModel + " at " + ibacJudgeEndpoint +
	". Pull the model first: ollama pull " + ibacJudgeModel

// ibacLinked reports whether this cortex has the ibac plugin. Setup runs inside the cortex that
// serves the config: the agentop shim execs the cortex beside it. A var, so tests can set it.
// shortcut: an installed agentop run with --from checks itself, not the staged cortex; install.sh
// runs the staged agentop, so the two are one binary there.
var ibacLinked = func() bool { return slices.Contains(plugins.RegisteredPlugins(), "ibac") }

// enableIBACText adds the ibac entry to src. changed is false when pipeline.outbound already
// has an entry named ibac, whatever its on_error: the user's entry is kept.
func enableIBACText(src string) (out string, changed bool, err error) {
	var doc struct {
		Pipeline struct {
			Outbound struct {
				Plugins []yaml.Node `yaml:"plugins"`
			} `yaml:"outbound"`
		} `yaml:"pipeline"`
	}
	after := 0
	// A src that does not decode is left to SetPluginConfig, which says why.
	if yaml.Unmarshal([]byte(src), &doc) == nil {
		// A body reader: it goes directly after the last parser, ahead of every body writer.
		// Names only: the raw text is not expanded, so a ${VAR} value elsewhere must not stop this.
		for i, p := range doc.Pipeline.Outbound.Plugins {
			name := p.Value // a bare name, `- ibac`
			if p.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(p.Content); j += 2 {
					if p.Content[j].Value == "name" {
						name = p.Content[j+1].Value
					}
				}
			}
			if name == "ibac" {
				return src, false, nil
			}
			if slices.Contains(contextGuruParsers, name) {
				after = i + 1
			}
		}
		if after == 0 {
			return "", false, errors.New("pipeline.outbound has no protocol parser for ibac to follow")
		}
	}
	changes := []edit.ConfigChange{
		{Path: []string{"judge_endpoint"}, Value: edit.ScalarValue(ibacJudgeEndpoint),
			CreatePlugin: true, AfterEntries: after, OnError: "observe"},
		{Path: []string{"judge_model"}, Value: edit.ScalarValue(ibacJudgeModel)},
		{Path: []string{"judge_tool_calls"}, Value: edit.BoolValue(true)},
	}
	b := []byte(src)
	for _, ch := range changes {
		ch.Chain, ch.Plugin = "outbound", "ibac"
		if b, err = edit.SetPluginConfig(b, ch); err != nil {
			return "", false, err
		}
	}
	return string(b), true, nil
}

// enableIBAC applies enableIBACText to the config at path, keeps the previous file, and writes
// only a result that config.Load accepts and that holds an ibac entry.
func enableIBAC(path string) (changed bool, err error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the user's config
	if err != nil {
		return false, err
	}
	out, changed, err := enableIBACText(string(raw))
	if err != nil || !changed {
		return false, err
	}
	if _, err := keepPreviousConfig(path, raw); err != nil {
		return false, err
	}
	err = replaceConfig(path, out, func(cfg *config.Config) error {
		if keptIBAC(cfg) == nil {
			return errors.New("the edit did not add an ibac entry")
		}
		return nil
	})
	return err == nil, err
}

// keptIBAC is the outbound ibac entry of cfg, or nil.
func keptIBAC(cfg *config.Config) *config.PluginEntry {
	for i, e := range cfg.Pipeline.Outbound.Plugins {
		if e.Name == "ibac" {
			return &cfg.Pipeline.Outbound.Plugins[i]
		}
	}
	return nil
}

// keptIBACNote says what an ibac entry that setup kept does not do, or "" when it is on and
// judges tool calls.
func keptIBACNote(cfg *config.Config) string {
	e := keptIBAC(cfg)
	if e == nil {
		return ""
	}
	if e.OnError.Resolved() == pipeline.ErrorPolicyOff {
		return "ibac entry kept, and it is off (on_error: off)"
	}
	var c struct {
		JudgeToolCalls bool `json:"judge_tool_calls"`
	}
	if len(e.Config) > 0 {
		_ = json.Unmarshal(e.Config, &c) // config.Load decoded it already
	}
	if !c.JudgeToolCalls {
		return "ibac entry kept, and it does not judge tool calls (judge_tool_calls is not true)"
	}
	return ""
}
