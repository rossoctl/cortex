package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins"
)

// scriptPlugin is the script plugin's registered name. Repeated here rather than
// imported so that this file builds with or without the plugin's tag.
const scriptPlugin = "script"

// addScriptSlot puts the default slot, ~/.cortex/plugins itself, into the outbound
// chain of a local install, so a user who drops a file there has it running without
// editing YAML. It then repositions every script slot, the one it just inserted
// included, ahead of context-guru (moveScriptSlotsBeforeContextGuru) — see that
// function's doc comment for why this is a separate, unconditional pass rather than
// something insertDefaultScriptSlot alone could do.
//
// A binary built without the plugin adds nothing, since the entry could only fail
// to load.
func addScriptSlot(c *config.Config, local bool) {
	if !local || !slices.Contains(plugins.RegisteredPlugins(), scriptPlugin) {
		return
	}
	// cortex-gateway runs no outbound plugin (#1768), so a slot here could only fail open.
	if c.PraxisEnabled() {
		if dir, err := scriptSlotDir(""); err == nil && scriptFingerprint([]string{dir}) != "" {
			slog.Warn("script plugin: praxis mode runs no outbound plugin; the scripts in this folder are off", "dir", dir)
		}
		return
	}
	insertDefaultScriptSlot(c)
	moveScriptSlotsBeforeContextGuru(c)
}

// insertDefaultScriptSlot puts the default slot, ~/.cortex/plugins itself, into the
// outbound chain if it is not there already.
//
// A chain that names no script entry gets it appended just before context-guru, if
// the chain has one — context-guru may write the response body (marker_mode: full),
// and the response pass runs the chain in reverse, so a default-slot script placed
// after it in the forward order would run its own OnResponse BEFORE context-guru's
// own, reading the response exactly as it came from upstream, not what context-guru
// rewrote it into. (moveScriptSlotsBeforeContextGuru,
// called right after this by addScriptSlot, also covers this case on its own; the
// check here stays, since it is also what decides whether a slot that rewrites
// responses — such as the moca-sandbox example — pushes the default slot ahead of it
// instead of ahead of context-guru.) A chain with no context-guru entry gets it
// appended at the very end, as before. A chain whose script entries all name a dir —
// a slot another tool added, such as the moca-sandbox example's — gets it just
// before the first built one, so adding a slot does not switch the user's own
// scripts off. Before, not after: a slot that rewrites responses must come after
// every response reader, and the default slot's scripts may read them. A chain that
// already has an entry for the default slot, under any on_error, including off, is
// the user's own arrangement and is left alone.
func insertDefaultScriptSlot(c *config.Config) {
	chain := c.Pipeline.Outbound.Plugins
	first := -1
	for i, e := range chain {
		if e.Name != scriptPlugin {
			continue
		}
		if entryDir(e) == "" {
			return
		}
		if first < 0 && e.OnError.Resolved() != pipeline.ErrorPolicyOff {
			first = i
		}
	}
	slot := config.PluginEntry{Name: scriptPlugin}
	if first < 0 {
		first = len(chain)
		for i, e := range chain {
			if e.Name == "context-guru" {
				first = i
				break
			}
		}
	}
	c.Pipeline.Outbound.Plugins = slices.Insert(chain, first, slot)
}

// moveScriptSlotsBeforeContextGuru moves every non-off `script` entry that sits
// after the chain's first `context-guru` entry to just before it, preserving their
// relative order among themselves. A no-op when the chain has no context-guru entry,
// or no script entry is after it.
//
// context-guru may write the response body (marker_mode: full, true on the shipped
// local preset's default config) — a plugin.Capabilities ceiling that holds for
// every instance built from that config, not only ones whose scripts happen to read
// responses. validateCapabilities then refuses any OTHER plugin later in the chain
// that reads response bodies without rewriting them (cortex#2530 item 5): a catalog
// install (`cortex script install thinking-fill`) appends its new slot at the chain's
// end, landing after context-guru, and an existing user config with a script slot
// already positioned after context-guru hits the same refusal on upgrade.
//
// This moves every script entry unconditionally, not only the ones whose own scripts
// turn out to read-without-rewriting responses: whether a slot's scripts declare
// rewrite_response is known only once Configure starts their worker processes and
// reads the handshake (Script.Capabilities, after Configure) — this function runs
// before the pipeline is built at all, on config.PluginEntry values alone, with no
// access to that answer. Moving every entry is always safe regardless of it:
// validateCapabilities never rejects a body MUTATOR for running before another
// mutator (any number of response mutators may share a chain in either order) — it
// only rejects a READER for running after one. A slot that turns out to rewrite
// responses loses nothing by also moving ahead of context-guru.
func moveScriptSlotsBeforeContextGuru(c *config.Config) {
	chain := c.Pipeline.Outbound.Plugins
	cgIdx := -1
	for i, e := range chain {
		if e.Name == "context-guru" {
			cgIdx = i
			break
		}
	}
	if cgIdx < 0 {
		return
	}
	var moved []config.PluginEntry
	out := make([]config.PluginEntry, 0, len(chain))
	for i, e := range chain {
		if i > cgIdx && e.Name == scriptPlugin && e.OnError.Resolved() != pipeline.ErrorPolicyOff {
			moved = append(moved, e)
			continue
		}
		out = append(out, e)
	}
	if len(moved) == 0 {
		return
	}
	// Insert before the first context-guru OR script entry already in out, not simply
	// at cgIdx: a script entry still ahead of context-guru (the moca-sandbox shape —
	// insertDefaultScriptSlot already keeps a rewriting named slot ahead of context-guru
	// too) is, by the same unknowable-without-Configure reasoning above, treated as a
	// possible response mutator the moved entries must also precede. Landing a moved
	// entry between it and context-guru would just trade one "reads body after mutator"
	// refusal for another.
	insertAt := len(out)
	for i, e := range out {
		if e.Name == "context-guru" || (e.Name == scriptPlugin && e.OnError.Resolved() != pipeline.ErrorPolicyOff) {
			insertAt = i
			break
		}
	}
	c.Pipeline.Outbound.Plugins = slices.Insert(out, insertAt, moved...)
}

// checkScriptSlots refuses a chain with two built `script` entries on one folder:
// each script would run twice, and the two slots would share one copy of a
// streamed response. An entry whose folder does not resolve is left to the
// plugin's own Configure error.
func checkScriptSlots(c *config.Config) error {
	for _, chain := range [][]config.PluginEntry{c.Pipeline.Inbound.Plugins, c.Pipeline.Outbound.Plugins} {
		seen := map[string]bool{}
		for _, e := range chain {
			if e.Name != scriptPlugin || e.OnError.Resolved() == pipeline.ErrorPolicyOff {
				continue
			}
			dir, err := scriptSlotDir(entryDir(e))
			if err != nil {
				continue
			}
			if seen[dir] {
				return fmt.Errorf("two script entries in one chain read %s; give each its own dir", dir)
			}
			seen[dir] = true
		}
	}
	return nil
}

func entryDir(e config.PluginEntry) string {
	var cfg struct {
		Dir string `json:"dir"`
	}
	if len(e.Config) > 0 {
		_ = json.Unmarshal(e.Config, &cfg)
	}
	return cfg.Dir
}

// scriptFolders is every folder a `script` entry of c reads, for the reloader to
// watch. Empty when the binary has no script plugin or c names no entry.
func scriptFolders(c *config.Config) []string {
	if c == nil {
		return nil
	}
	var out []string
	for _, chain := range [][]config.PluginEntry{c.Pipeline.Inbound.Plugins, c.Pipeline.Outbound.Plugins} {
		for _, e := range chain {
			if e.Name != scriptPlugin {
				continue
			}
			dir, err := scriptSlotDir(entryDir(e))
			if err != nil {
				slog.Warn("script plugin: cannot resolve a slot's folder; it is not watched", "dir", entryDir(e), "error", err)
				continue
			}
			if !slices.Contains(out, dir) {
				out = append(out, dir)
			}
		}
	}
	return out
}
