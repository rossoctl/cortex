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

// scriptFilesUnder are the scripts a portable proxy would run from root: those directly in
// it (the root slot) and in each folder directly inside it (a `script install` slot), as the
// script plugin's own scan finds them.
func scriptFilesUnder(root string) []string {
	files := script.Scripts(root)
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && !strings.HasPrefix(e.Name(), "_") {
			files = append(files, script.Scripts(filepath.Join(root, e.Name()))...)
		}
	}
	return files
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
