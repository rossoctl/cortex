//go:build include_plugin_script

package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/rossoctl/cortex/core/plugins/script"
)

func scriptSlotDir(dir string) (string, error) { return script.SlotDir(dir) }

// scriptSetRoot moves the script plugins' folder (and the SDK) to dir; see script.SetRoot.
func scriptSetRoot(dir string) { script.SetRoot(dir) }

// scriptFilesUnder are the scripts a portable proxy could run from root: those directly in
// it (the root slot) and in EVERY folder directly inside it, whatever its name and whether or
// not it is a link, since a config.yaml entry can name any of them as a slot (SlotDir takes
// any single name). Narrower than that, the list the user agrees to could leave out a script
// that then runs (clawgenti on #2478).
func scriptFilesUnder(root string) []string {
	files := script.Scripts(root)
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		sub := filepath.Join(root, e.Name())
		if fi, err := os.Stat(sub); err == nil && fi.IsDir() { // Stat: a linked folder counts
			files = append(files, script.Scripts(sub)...)
		}
	}
	return files
}

// scriptLinksUnder are the folders directly inside root that are symbolic links. A portable
// Cortex refuses to run scripts through one (script.SlotDir), so their presence alone keeps
// the scripts off.
func scriptLinksUnder(root string) []string {
	var links []string
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		sub := filepath.Join(root, e.Name())
		if fi, err := os.Lstat(sub); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			links = append(links, sub)
		}
	}
	return links
}

// scriptFingerprint digests every script in dirs, so the reloader rebuilds when one
// is added, removed, renamed or edited. Empty when no slot holds a script, so a
// local install without scripts publishes the config file's own sha256 on
// /reload/status, as every other install does.
func scriptFingerprint(dirs []string) string {
	var parts []string
	for _, d := range dirs {
		if fp := script.Fingerprint(d); fp != "" {
			parts = append(parts, d+"="+fp)
		}
	}
	return strings.Join(parts, "\x00")
}
