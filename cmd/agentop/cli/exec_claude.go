package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/tlsbridge"
)

// #2377, from huang195's measurements: two ways an exec'd agent goes unread with nothing
// said about it.

// execCAKeys are the variables a Claude Code settings file can set that decide which CA
// the child trusts.
func execCAKeys() []string { return append([]string{envCACerts}, bundleKeys...) }

// caSettingsOverride is the first Claude Code settings file whose "env" block sets a CA
// variable to something other than what inject gives the child, and those keys.
//
// `cortex configure claude-code enable` writes the CA paths into ~/.claude/settings.json,
// and Claude Code applies that block over its environment ("Applied NODE_EXTRA_CA_CERTS
// from config to process.env"). So in a sandbox that cannot read ~/.cortex/ca, the copy
// exec handed the child is replaced by the path it cannot read, the first handshake
// fails, and the bridge stops reading the agent. Same files as customHeadersOverride.
func caSettingsOverride(inject map[string]string, home, configDir, dir string) (string, []string, error) {
	var paths []string
	if home != "" {
		paths = append(paths, filepath.Join(home, settingsRel))
	}
	if configDir != "" {
		paths = append(paths, filepath.Join(configDir, "settings.json"))
	}
	if dir != "" {
		paths = append(paths, filepath.Join(dir, ".claude", "settings.json"), filepath.Join(dir, ".claude", "settings.local.json"))
	}
	for _, p := range paths {
		doc, err := readSettings(p)
		if err != nil {
			return "", nil, err
		}
		env, ok := doc["env"].(map[string]any)
		if !ok {
			continue
		}
		var keys []string
		for _, k := range execCAKeys() {
			if v, set := env[k]; set {
				if s, _ := v.(string); s != inject[k] {
					keys = append(keys, k)
				}
			}
		}
		if len(keys) > 0 {
			return p, keys, nil
		}
	}
	return "", nil, nil
}

// withCASettings returns argv for a Claude Code child with `--settings` carrying the CA
// variables inject gives it, so a settings file that names other paths cannot replace
// them: Claude Code applies --settings over the user's and the project's settings. The
// rest of argv is unchanged. A command line that already has its own --settings is left
// alone, and ok is false: two would be ambiguous, and the user's must not be dropped.
func withCASettings(argv []string, inject map[string]string) (out []string, ok bool) {
	for _, a := range argv[1:] {
		if a == "--" {
			break
		}
		if a == "--settings" || strings.HasPrefix(a, "--settings=") {
			return argv, false
		}
	}
	env := map[string]string{}
	for _, k := range execCAKeys() {
		if v, set := inject[k]; set {
			env[k] = v
		}
	}
	b, _ := json.Marshal(map[string]any{"env": env})
	return append([]string{argv[0], "--settings", string(b)}, argv[1:]...), true
}

// execClaudeSettings is withCASettings applied when a settings file would override the
// CA exec gives a Claude Code child, with the note that says so; argv unchanged otherwise.
func execClaudeSettings(argv []string, inject map[string]string, getenv func(string) string, stderr io.Writer) []string {
	if len(argv) == 0 || !isClaudeCode(argv[0]) {
		return argv
	}
	home, dir := launchDirs()
	file, keys, err := caSettingsOverride(inject, home, getenv("CLAUDE_CONFIG_DIR"), dir)
	if err != nil || file == "" {
		return argv
	}
	out, ok := withCASettings(argv, inject)
	if !ok {
		fmt.Fprintf(stderr, "cortex: note: %s sets %s in its \"env\" block, which Claude Code applies over\n"+
			"  the environment, and this command line has its own --settings, so exec cannot\n"+
			"  override it. Claude Code may not trust Cortex's CA, and then Cortex reads none of its\n"+
			"  traffic. Put the values from `cortex exec --print` in that --settings.\n", file, strings.Join(keys, ", "))
		return argv
	}
	fmt.Fprintf(stderr, "cortex: note: %s sets %s in its \"env\" block, which Claude Code applies over the\n"+
		"  environment; exec passes the CA it gives the child with --settings, which wins over it.\n",
		file, strings.Join(keys, ", "))
	return out
}

// execUnreadNote is what to tell the user after the child exits when the bridge passed
// its traffic through unread, because it refused the bridge's certificate
// (program-refused): Cortex then recorded nothing of it, and nothing else says so. "" when
// the report cannot be read or names no such program seen since started.
//
// The bridge remembers a refusal against the program, not the process, so while it lasts
// every process of that program is passed through, other sessions included; the note says
// until when.
func execUnreadNote(statsURL string, argv []string, started time.Time) string {
	rep, ok := fetchUnreadReport(strings.TrimSuffix(statsURL, "/"))
	if !ok {
		return ""
	}
	resolved, _ := exec.LookPath(argv[0])
	for _, p := range rep.Programs {
		if p.Reason != tlsbridge.UnreadProgramRefused || p.LastSeen == nil || p.LastSeen.Before(started) {
			continue
		}
		base := filepath.Base(p.Program)
		if !slices.Contains([]string{filepath.Base(argv[0]), filepath.Base(resolved)}, base) &&
			p.Program != resolved && !(isClaudeCode(argv[0]) && strings.Contains(p.Agent, "claude")) {
			continue
		}
		until := ""
		if p.Until != nil {
			until = ", and passes every " + base + " through until " + p.Until.Local().Format(time.Kitchen)
		} else if p.Stopped {
			until = ", and has stopped trying " + base + " until Cortex restarts"
		}
		return fmt.Sprintf("Cortex did not read %s's traffic: %s refused the bridge's certificate, so the bridge "+
			"passed %d connection(s) through unread%s. Nothing of it was recorded. The usual cause is a CA "+
			"file the agent cannot read: see the notes above, or run `%s`.",
			base, base, p.Connections, until, portableUsageText("cortex doctor"))
	}
	return ""
}
