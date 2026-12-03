package main

import (
	"errors"
	"os"

	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/core/config"
	"gopkg.in/yaml.v3"
)

// ibacHandFix is the fix when enableIBACText cannot edit the config.
const ibacHandFix = "add an ibac entry to pipeline.outbound by hand (see docs/ibac-plugin.md)"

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
	// A src that does not decode is left to SetPluginConfig, which says why.
	if yaml.Unmarshal([]byte(src), &doc) == nil {
		for _, p := range doc.Pipeline.Outbound.Plugins {
			// A bare name, `- ibac`, counts too: it is the user's entry.
			var e struct {
				Name string `yaml:"name"`
			}
			if p.Kind == yaml.ScalarNode && p.Value == "ibac" || p.Decode(&e) == nil && e.Name == "ibac" {
				return src, false, nil
			}
		}
	}
	// A body reader: it goes ahead of context-guru, which rewrites the body.
	changes := []edit.ConfigChange{
		{Path: []string{"judge_endpoint"}, Value: edit.ScalarValue("http://127.0.0.1:11434"),
			CreatePlugin: true, BeforePlugin: "context-guru", OnError: "observe"},
		{Path: []string{"judge_model"}, Value: edit.ScalarValue("granite4.2:8b")},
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
// only a result that config.Load accepts and whose outbound chain holds ibac before context-guru.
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
		ibac, guru := -1, -1
		for i, e := range cfg.Pipeline.Outbound.Plugins {
			switch e.Name {
			case "ibac":
				ibac = i
			case "context-guru":
				guru = i
			}
		}
		if ibac < 0 {
			return errors.New("the edit did not add an ibac entry")
		}
		if guru >= 0 && guru < ibac {
			return errors.New("the edit put ibac after context-guru")
		}
		return nil
	})
	return err == nil, err
}
