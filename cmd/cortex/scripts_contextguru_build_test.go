//go:build include_plugin_script && include_plugin_contextguru && include_plugin_toolprune && include_plugin_inferenceparser && include_plugin_mcpparser && include_plugin_a2aparser

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/plugins"
)

// appendAfterContextGuru appends extra to the outbound chain right after its
// context-guru entry -- the shape `cortex script install <name>` actually
// produces when a rewriting catalog slot is not already present (slotChanges /
// firstRewritingSlot, cmd/agentop/cli/cmd_script.go, append at the end), and the
// shape an existing user config has when its own script entry was placed after
// context-guru before this plugin declared WritesResponseBody (cortex#2530 item 5).
func appendAfterContextGuru(cfg *config.Config, extra ...config.PluginEntry) {
	chain := cfg.Pipeline.Outbound.Plugins
	cfg.Pipeline.Outbound.Plugins = append(chain, extra...)
}

func newLocalConfig(t *testing.T) *config.Config {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "")
	p, err := writeBuiltinConfig(filepath.Join(home, ".cortex"), filepath.Join(home, ".cortex", "ca"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	config.ApplyPreset(cfg)
	return cfg
}

func writeScript(t *testing.T, root, relPath, handshake string) {
	t.Helper()
	path := filepath.Join(root, relPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho '" + handshake + "'\ncat >/dev/null\n"
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
}

func buildOutbound(t *testing.T, cfg *config.Config) error {
	t.Helper()
	pipe, err := plugins.BuildWithDeps(cfg.Pipeline.Outbound.Plugins,
		plugins.Deps{Listener: forwardproxy.Support(false), LocalInstall: true})
	if err != nil {
		return err
	}
	pipe.Stop(t.Context())
	return nil
}

// cortex#2530 item 5: context-guru now declares WritesResponseBody whenever
// marker_mode: full is active (true on the shipped local preset's default
// config -- see local.go's embedded template). `cortex script install
// thinking-fill` (and any existing config with a script entry positioned
// after context-guru) appends a response-reading, non-rewriting script slot
// AFTER context-guru in the chain. Before this fix, addScriptSlot only ever
// repositioned the IMPLICIT default slot relative to other NAMED slots, never
// relative to context-guru, and never touched a named slot at all -- so this
// shape refused to build with "reads body after mutator \"context-guru\"".
func TestLocalChain_NamedScriptSlotAfterContextGuru_Builds(t *testing.T) {
	cfg := newLocalConfig(t)
	home := os.Getenv("HOME")
	writeScript(t, filepath.Join(home, ".cortex", "plugins"), "thinking-fill/watch",
		`{"cortex":2,"hooks":["response"]}`)
	// The exact shape `cortex script install thinking-fill` writes when no rewriting
	// catalog slot is already in the chain: appended at the end, after context-guru.
	appendAfterContextGuru(cfg, config.PluginEntry{
		Name: "script", Config: []byte(`{"dir":"thinking-fill","fail_closed":true}`),
	})
	addScriptSlot(cfg, true)
	if err := buildOutbound(t, cfg); err != nil {
		t.Fatalf("a named, response-reading script slot after context-guru did not build: %v", err)
	}
	// And it must actually have been moved ahead of context-guru, not merely tolerated
	// by some other accident of the chain -- the fix is the reposition, not a relaxed check.
	cgIdx, slotIdx := -1, -1
	for i, e := range cfg.Pipeline.Outbound.Plugins {
		if e.Name == "context-guru" && cgIdx < 0 {
			cgIdx = i
		}
		if e.Name == "script" && entryDir(e) == "thinking-fill" {
			slotIdx = i
		}
	}
	if cgIdx < 0 || slotIdx < 0 || slotIdx > cgIdx {
		t.Errorf("thinking-fill slot (index %d) is not ahead of context-guru (index %d): %v",
			slotIdx, cgIdx, outboundNames(cfg))
	}
}

// The mirror of the case above with a rewriting catalog slot ALREADY in the chain
// (e.g. moca-sandbox, installed earlier) -- the "chain already names another slot"
// case the review flagged as uncovered: the existing partial fix only helped a
// chain that named NO other slot. Both the already-present rewriting slot and the
// newly appended reader must build, and the reader must end up ahead of context-guru.
func TestLocalChain_NamedScriptSlotAfterContextGuru_WithAnotherSlotAlready_Builds(t *testing.T) {
	cfg := newLocalConfig(t)
	home := os.Getenv("HOME")
	writeScript(t, filepath.Join(home, ".cortex", "plugins"), "moca-sandbox/guard",
		`{"cortex":2,"hooks":["request","response"],"enforce":true,"rewrite_response":true}`)
	writeScript(t, filepath.Join(home, ".cortex", "plugins"), "thinking-fill/watch",
		`{"cortex":2,"hooks":["response"]}`)
	// moca-sandbox already named in the chain, ahead of context-guru (a prior install).
	chain := cfg.Pipeline.Outbound.Plugins
	at := len(chain)
	for i, e := range chain {
		if e.Name == "context-guru" {
			at = i
			break
		}
	}
	cfg.Pipeline.Outbound.Plugins = append(chain[:at:at], append([]config.PluginEntry{
		{Name: "script", Config: []byte(`{"dir":"moca-sandbox","fail_closed":true}`)},
	}, chain[at:]...)...)
	// thinking-fill installed AFTER moca-sandbox already existed, landing after context-guru.
	appendAfterContextGuru(cfg, config.PluginEntry{
		Name: "script", Config: []byte(`{"dir":"thinking-fill","fail_closed":true}`),
	})
	addScriptSlot(cfg, true)
	if err := buildOutbound(t, cfg); err != nil {
		t.Fatalf("a named reader after context-guru, with another named slot already in the "+
			"chain, did not build: %v", err)
	}
	cgIdx, thinkingIdx := -1, -1
	for i, e := range cfg.Pipeline.Outbound.Plugins {
		if e.Name == "context-guru" && cgIdx < 0 {
			cgIdx = i
		}
		if e.Name == "script" && entryDir(e) == "thinking-fill" {
			thinkingIdx = i
		}
	}
	if cgIdx < 0 || thinkingIdx < 0 || thinkingIdx > cgIdx {
		t.Errorf("thinking-fill slot (index %d) is not ahead of context-guru (index %d): %v",
			thinkingIdx, cgIdx, outboundNames(cfg))
	}
}
