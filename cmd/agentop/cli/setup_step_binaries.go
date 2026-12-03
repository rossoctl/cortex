package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rossoctl/cortex/cmd/agentop/checklist"
	"github.com/rossoctl/cortex/cmd/agentop/updatestatus"
	"github.com/rossoctl/cortex/core/config"
	"gopkg.in/yaml.v3"
)

// installerOneLiner is the fix for "nothing is installed": the documented install.
const installerOneLiner = "curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh"

// setupBinaryNames are what the binaries step installs; cortex-session-dump and
// cortex-gateway only when the installer staged them (the dump's fetch is never
// fatal, and no release has a gateway yet).
// proxyBinary FIRST, and that order is load-bearing: the agentop binary is a shim
// that execs cortex, so a new shim beside an old cortex cannot run any command. With
// cortex copied first, the brief window in the middle has a NEW cortex and the OLD
// agentop — and the old agentop is a full binary that needs nothing from cortex.
// Reversing these two makes `agentop <command>` fail for the length of one file copy.
// Undo restores in reverse order, which is still correct for the same reason.
var setupBinaryNames = []string{proxyBinary, "agentop", "cortex-session-dump", "cortex-gateway"}

// uninstallBinaryNames is setupBinaryNames with the shim moved ahead of the binary it
// execs. It is derived rather than written out a second time, so adding a binary to the
// install list cannot leave it out of the removal list.
//
// Why the order mirrors setup's instead of copying it: setup puts cortex first so the
// middle of an upgrade holds a NEW cortex beside the OLD, self-sufficient agentop.
// Removal needs the opposite. Delete cortex first and the middle state is a dead shim -
// `agentop` finds no cortex and exits 127 - so a removal that fails partway (a
// read-only bin dir, a signal) leaves the user no working command to retry with.
// Taking agentop first leaves `cortex uninstall` usable throughout.
func uninstallBinaryNames() []string {
	out := slices.Clone(setupBinaryNames)
	shim, proxy := slices.Index(out, "agentop"), slices.Index(out, proxyBinary)
	if shim >= 0 && proxy >= 0 && proxy < shim {
		out[shim], out[proxy] = out[proxy], out[shim]
	}
	return out
}

type binariesStep struct{}

func (binariesStep) name() string { return "installed" }

func (binariesStep) plan(env *setupEnv) (stepPlan, *problem) {
	p := stepPlan{label: "installed"}
	installed := filepath.Join(env.binDir, "agentop")
	env.freshInstall = !isExecutable(installed)
	env.readVersions()
	pair := "agentop, cortex " + env.installedVersion + " · " + env.tilde(env.binDir)
	if env.fromDir == "" {
		for _, n := range []string{"agentop", proxyBinary} {
			if !isExecutable(filepath.Join(env.binDir, n)) {
				return p, &problem{reason: n + " is not installed in " + env.tilde(env.binDir),
					fix: []string{installerOneLiner}}
			}
		}
		p.done, p.doneMsg = true, pair
		return p, nil
	}
	for _, n := range []string{"agentop", proxyBinary} {
		if !isExecutable(filepath.Join(env.fromDir, n)) {
			return p, &problem{reason: n + " is missing from " + env.tilde(env.fromDir)}
		}
	}
	// Here, not only in agentop update: an agentop from before the cpex removal, and
	// install.sh, hand the default cortex to this setup with no check of their own.
	if err := cpexConfigBlocks(env); err != nil && !installedIsCpex(filepath.Join(env.fromDir, proxyBinary)) {
		return p, &problem{reason: err.Error()}
	}
	// Only binDir is asked: a ~/.cortex/previous that cannot be written fails
	// apply, which rolls back, so it fails safe.
	if prob := checkWritable(env, env.binDir); prob != nil {
		return p, prob
	}
	env.binaryChanges = nil
	for _, n := range stagedBinaries(env) {
		// binarySHA256 is "" for a file it cannot read, so an unreadable staged
		// binary over a missing installed one reads as unchanged, and plans done.
		if binarySHA256(filepath.Join(env.fromDir, n)) != binarySHA256(filepath.Join(env.binDir, n)) {
			env.binaryChanges = append(env.binaryChanges, n)
		}
	}
	if len(env.binaryChanges) == 0 {
		p.done, p.doneMsg = true, pair
		return p, nil
	}
	p.verb, p.what, p.where = "install", strings.Join(stagedBinariesForDisplay(env), ", "), env.tilde(env.binDir)
	if !env.freshInstall {
		p.verb = "replace"
		p.where = env.tilde(env.binDir) + " (previous kept until healthy)"
	}
	return p, nil
}

func (binariesStep) apply(env *setupEnv, _ *checklist.Running) (string, undo, error) {
	prevExisted := dirExists(env.previousDir())
	var restores []func() error
	u := undo{label: "binaries", manual: "copy the files in " + env.tilde(env.previousDir()) + "/ back into " + env.tilde(env.binDir) +
		" (or delete agentop and cortex there, on a fresh install)"}
	for _, name := range env.binaryChanges {
		r, err := installBinary(env, filepath.Join(env.fromDir, name), filepath.Join(env.binDir, name))
		if r != nil {
			restores = append(restores, r)
		}
		if err != nil {
			u.fn = undoMoves(restores, env.previousDir(), prevExisted)
			return "", u, err
		}
	}
	u.fn = undoMoves(restores, env.previousDir(), prevExisted)
	env.onSuccess = append(env.onSuccess, func() {
		_ = os.RemoveAll(env.previousDir())
		// The result names the binaries just replaced. agentop update writes it again
		// after setup; an install by other means leaves it out until the next check.
		_ = os.Remove(filepath.Join(env.cortexDir, updatestatus.FileName))
	})
	names := strings.Join(stagedBinariesForDisplay(env), ", ")
	if env.freshInstall {
		return names + " → " + env.tilde(env.binDir), u, nil
	}
	return names + " " + env.installedVersion + " → " + env.newVersion(), u, nil
}

// stagedBinariesForDisplay is the same set NAMED for a reader, not ORDERED for the
// machine. The copy order is load-bearing - cortex first, so the middle of an upgrade
// never holds a new shim beside an old cortex - while the printed row is a list of
// files, where the order carries no meaning at all. Keeping the two apart means a
// change to the copy order cannot move text a user has learned to read, which is what
// it did the first time: six golden tests failed and the only thing that had actually
// changed for the user was the order of two words.
func stagedBinariesForDisplay(env *setupEnv) []string {
	staged := stagedBinaries(env)
	out := make([]string, 0, len(staged))
	for _, n := range uninstallBinaryNames() {
		if slices.Contains(staged, n) {
			out = append(out, n)
		}
	}
	return out
}

// stagedBinaries are the setupBinaryNames present in the staging dir.
func stagedBinaries(env *setupEnv) []string {
	var out []string
	for _, n := range setupBinaryNames {
		if fileExists(filepath.Join(env.fromDir, n)) {
			out = append(out, n)
		}
	}
	return out
}

// undoMoves is the undo of a step that moved binaries through previous/: it runs
// restores newest first, then removes previous/ when this step made it. It is nil
// when nothing was moved. A previous/ an earlier, interrupted run left behind is
// kept: only a run that applies a change clears it, on success.
func undoMoves(restores []func() error, prevDir string, prevExisted bool) func() error {
	if len(restores) == 0 {
		return nil
	}
	return func() error {
		var errs []error
		for i := len(restores) - 1; i >= 0; i-- {
			errs = append(errs, restores[i]())
		}
		if !prevExisted {
			_ = os.Remove(prevDir) // only succeeds when empty, which is the point
		}
		return errors.Join(errs...)
	}
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// installBinary writes src over dst. An existing dst is copied into previous/
// first — copied, so dst stays runnable until the rename replaces it — and the
// returned func puts it back and removes the copy. What it puts back is the
// content, as a 0755 file: a dst that was a symlink, or had another mode, is not
// recreated as such.
func installBinary(env *setupEnv, src, dst string) (func() error, error) {
	prev := filepath.Join(env.previousDir(), filepath.Base(dst))
	hadOld := fileExists(dst)
	if hadOld {
		if err := os.MkdirAll(env.previousDir(), 0o700); err != nil {
			return nil, err
		}
		if err := copyFile(dst, prev, 0o755); err != nil {
			return nil, err
		}
	}
	restore := func() error {
		if !hadOld {
			return removeIfExists(dst)
		}
		if err := copyFile(prev, dst, 0o755); err != nil {
			return err
		}
		return removeIfExists(prev)
	}
	return restore, copyFile(src, dst, 0o755)
}

// installedVersion is the last word of `path --version`'s first line, or ""
// when there is no such binary. install.sh reads only the "(cpex)" text of that line.
func installedVersion(path string) string {
	f := strings.Fields(versionLine(path))
	if len(f) == 0 {
		return ""
	}
	return f[len(f)-1]
}

// installedIsCpex reports whether the cortex at path is the cpex build, whose
// `--version` reads "cortex (cpex) <version>" — the check install.sh makes.
func installedIsCpex(path string) bool {
	return strings.Contains(versionLine(path), " (cpex) ")
}

// configNamesCpex reports whether the config at path puts the cpex plugin in a
// pipeline. The default cortex has no cpex plugin and does not start on such a config.
func configNamesCpex(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var c struct {
		Pipeline config.PipelineConfig `yaml:"pipeline"`
	}
	if yaml.Unmarshal(b, &c) != nil {
		return false
	}
	return slices.ContainsFunc(slices.Concat(c.Pipeline.Inbound.Plugins, c.Pipeline.Outbound.Plugins),
		func(e config.PluginEntry) bool { return e.Name == "cpex" })
}

// cpexConfigBlocks is the error for a cpex cortex whose config names the cpex plugin:
// the default build that replaces it would not start. Setup's binaries plan refuses
// on it. agentop update also asks first, so that it stops before the download.
func cpexConfigBlocks(env *setupEnv) error {
	// The config first: it is a file read, and the version is a process start.
	if !configNamesCpex(env.configPath()) || !installedIsCpex(filepath.Join(env.binDir, proxyBinary)) {
		return nil
	}
	return fmt.Errorf("the laptop cpex build is removed, and %s names the cpex plugin, which the default cortex does not have: "+
		"remove the cpex entry from pipeline (docs/praxis-policy.md#move-from-the-cpex-plugin), then update again", env.configPath())
}

// versionLine is the first line of `path --version`; "" when there is no such
// binary or it does not answer.
func versionLine(path string) string {
	if !isExecutable(path) {
		return ""
	}
	out, err := exec.Command(path, "--version").Output() //nolint:gosec // our own binary
	if err != nil {
		return ""
	}
	return strings.SplitN(string(out), "\n", 2)[0]
}

func isExecutable(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}

// checkWritable asks whether setup could write at path — the path itself if it
// exists, else its nearest existing parent — without writing anything.
func checkWritable(env *setupEnv, path string) *problem {
	p := path
	for {
		if _, err := os.Stat(p); err == nil {
			break
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	if err := writable(p); err != nil {
		return &problem{reason: env.tilde(p) + " is not writable (" + err.Error() + ")"}
	}
	return nil
}
