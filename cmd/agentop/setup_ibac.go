package main

import (
	"errors"
	"fmt"
	"os"
	"slices"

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
	before := ""
	// A src that does not decode is left to SetPluginConfig, which says why.
	if yaml.Unmarshal([]byte(src), &doc) == nil {
		names := make([]string, 0, len(doc.Pipeline.Outbound.Plugins))
		for _, p := range doc.Pipeline.Outbound.Plugins {
			// A bare name, `- ibac`, counts too: it is the user's entry.
			var e struct {
				Name string `yaml:"name"`
			}
			if p.Kind == yaml.ScalarNode {
				e.Name = p.Value
			} else {
				_ = p.Decode(&e)
			}
			if e.Name == "ibac" {
				return src, false, nil
			}
			names = append(names, e.Name)
		}
		// A body reader: it goes directly after the last parser, ahead of every body writer.
		last := -1
		for i, n := range names {
			if slices.Contains(contextGuruParsers, n) {
				last = i
			}
		}
		if last < 0 {
			return "", false, errors.New("pipeline.outbound has no protocol parser for ibac to follow")
		}
		if err := ibacOrder(names[:last+1]); err != nil {
			return "", false, err
		}
		if last+1 < len(names) {
			before = names[last+1]
		}
	}
	changes := []edit.ConfigChange{
		{Path: []string{"judge_endpoint"}, Value: edit.ScalarValue("http://127.0.0.1:11434"),
			CreatePlugin: true, BeforePlugin: before, OnError: "observe"},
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
// only a result that config.Load accepts and that ibacVerify accepts.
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
	err = replaceConfig(path, out, ibacVerify)
	return err == nil, err
}

// ibacVerify checks a candidate before the swap: the outbound chain holds ibac, and only
// body readers come ahead of it (the reader-after-mutator rule that pipeline.New applies).
func ibacVerify(cfg *config.Config) error {
	names := make([]string, 0, len(cfg.Pipeline.Outbound.Plugins))
	for _, e := range cfg.Pipeline.Outbound.Plugins {
		if e.Name == "ibac" {
			return ibacOrder(names)
		}
		names = append(names, e.Name)
	}
	return errors.New("the edit did not add an ibac entry")
}

// ibacOrder returns an error when an entry in ahead, the entries before ibac, is not a body
// reader. shortcut: it also refuses a plugin that does not touch the body, because agentop
// has no body-writer list; add one when such a plugin goes ahead of the parsers.
func ibacOrder(ahead []string) error {
	readers := config.BodyReaderPlugins()
	for _, n := range ahead {
		if !slices.Contains(readers, n) {
			return fmt.Errorf("%s comes ahead of the protocol parsers, and ibac must come before every body writer", n)
		}
	}
	return nil
}
