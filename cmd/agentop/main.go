// Command agentop is a shim. It execs `cortex "$@"` and nothing else.
//
// The commands themselves are in [github.com/rossoctl/cortex/cmd/agentop/cli], which
// the cortex binary links: one binary, one version number, one thing to keep current.
// This file exists so that every `agentop …` already in a script, a doc, a service
// unit or someone's shell history keeps working unchanged.
//
// It is a shim rather than a second copy of the commands on purpose. A copy would be
// a second binary again — the thing merging them removed — and a wrapper that
// re-implemented any part of the CLI would be a second place for the behaviour to
// drift. So this one resolves a cortex, hands it the argv, and gets out of the way:
// on Unix with [syscall.Exec], so there is one PID throughout and the terminal, the
// signals and the shell's job all carry over untouched.
//
// WHAT IT CANNOT CHECK: whether the cortex it found understands `agentop` at all. A
// cortex from before the merge has no such namespace — flag.Parse stops at the word
// and the proxy starts on its default config, so `agentop doctor` would start a
// Cortex instead of reporting on one. Detecting that from here would cost a probe
// process on every invocation, and the pre-merge binary cannot be taught to complain.
// What holds instead is that nothing installs the two halves apart: install.sh
// extracts both tarballs into one stage, `agentop setup` copies both to ~/.local/bin,
// and `agentop update` replaces both. A post-merge cortex handed a stray word warns
// (cmd/cortex/main.go); a hand-mixed pair is the one case with no signal.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/rossoctl/cortex/cmd/agentop/internal/shimenv"
)

// cortexBinary is the name of the binary this shim hands over to.
//
// Spelled here and nowhere else in this package. cli/proxy_names.go holds the same
// name for the commands, and a core/audits rule keeps both to one site each — the
// shim does not import cli, because reading one constant from it would link every
// command into the binary this one exists to be smaller than.
func cortexBinary() string {
	if runtime.GOOS == "windows" {
		return "cortex.exe"
	}
	return "cortex"
}

// The shell's own conventions for a command that could not be run, because callers
// already branch on them: install.sh reads 126 as "this stage is mounted noexec,
// restage it and ask again", and anything else non-zero from `agentop setup --help`
// as "this agentop predates setup". Returning 1 for an exec that failed would send a
// noexec TMPDIR down the second path and die with the wrong remedy.
const (
	exitCannotExecute = 126
	exitNotFound      = 127
)

// installHint is the one-liner that installs both halves, named by every failure here:
// each of them means this machine has an agentop without the cortex it needs.
const installHint = "    curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh"

func main() {
	// The loop guard, on PRESENCE of the mark rather than its value: a
	// CORTEX_AGENTOP_SHIM already in the environment with any other value used to win
	// in every generation, because Go reads the first occurrence of a key and drops
	// the duplicate the shim appended — so the guard never fired and the exec looped
	// without bound. shimenv owns both halves of that; see shimenv.ChildEnv.
	//
	// cli.Main clears the mark before running anything, so it does not reach an agent
	// started by `agentop exec`.
	if shimenv.IsMarked(os.LookupEnv) {
		fmt.Fprintf(os.Stderr, "agentop: the %s this shim found is the agentop shim itself, "+
			"so there is nothing to hand over to.\n"+
			"  (If you set %s yourself, unset it: this shim uses it to stop an exec loop.)\n"+
			"  Reinstall Cortex, which installs both:\n%s\n",
			cortexBinary(), shimenv.Mark, installHint)
		os.Exit(exitCannotExecute)
	}
	bin, err := resolveCortex(os.Executable, exec.LookPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentop: %v\n", err)
		os.Exit(exitNotFound)
	}
	// argv[0] is the resolved path, not "agentop": it is what cortex reports about
	// itself and what `ps` shows, and a lie there is the kind of thing that costs an
	// hour when a service will not start. What the user TYPED travels separately, in
	// shimenv.InvokedAs, so that a remedy agentop prints quotes back a command that
	// exists rather than this argv.
	argv := append([]string{bin}, translate(os.Args[1:])...)
	os.Exit(handOver(bin, argv, shimenv.ChildEnv(os.Environ(), invokedAs())))
}

// translate turns an `agentop …` command line into a `cortex …` one.
//
// Commands are top-level in cortex now, so most of this is the identity: `agentop
// doctor` is `cortex doctor`. The one case that needs work is the old viewer flags.
// Bare `agentop --endpoint X` opened the viewer with that flag; bare `cortex
// --endpoint X` would be read as a PROXY command line, because the legacy flags-only
// form has to keep starting the proxy. So a leading flag gets an explicit `observe`.
//
// The information flags are the exception to the exception: `agentop --help` and
// `agentop --version` want cortex's root help and version, not the viewer's.
func translate(args []string) []string {
	if len(args) == 0 || !strings.HasPrefix(args[0], "-") || infoFlagsOnly(args) {
		return args
	}
	return append([]string{"observe"}, args...)
}

// infoFlagsOnly reports whether args ask only for help or version output.
//
// A copy of cli's wantsInfoFlagOnly (cmd/agentop/cli/main.go), on purpose: the shim
// must not import cli, because that links every command into a binary whose whole
// value is being small. Keep the two lists the same.
func infoFlagsOnly(args []string) bool {
	if len(args) == 0 {
		return false
	}
	for _, a := range args {
		switch a {
		case "-h", "--help", "-help", "-version", "--version":
		default:
			return false
		}
	}
	return true
}

// invokedAs is the path this shim was run as, for shimenv.InvokedAs.
//
// os.Executable rather than os.Args[0], and resolved: a user who typed a bare
// `agentop` gets a path they can paste, and one who reached a symlink gets the real
// binary — which is also the one beside the cortex that will serve them. Empty when
// it cannot be determined, which shimenv.ChildEnv reads as "do not set it" and
// cli.Main falls back to "agentop" for.
func invokedAs() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, rerr := filepath.EvalSymlinks(self); rerr == nil {
		return resolved
	}
	return self
}

// resolveCortex finds the cortex to hand over to: the one beside this binary first,
// then PATH.
//
// Beside first, because that is the copy that belongs to this agentop. The installer
// downloads both into one staging directory and runs `agentop setup --from <stage>`
// from inside it, before anything is on PATH at all — so a PATH-first shim would miss
// the staged cortex entirely on a first install, or, worse, find an older installed
// one and hand a new install to it. `agentop setup` then copies both to the same
// ~/.local/bin, so beside-first keeps agreeing with it afterwards.
//
// executable and lookPath are parameters so a test can drive both halves without
// moving binaries around.
func resolveCortex(executable func() (string, error), lookPath func(string) (string, error)) (string, error) {
	name := cortexBinary()
	if self, err := executable(); err == nil {
		// The resolved path, so an agentop reached through a symlink — a
		// /usr/local/bin/agentop pointing into ~/.local/bin, say — looks for cortex
		// where the real binary lives rather than where the link does.
		if resolved, rerr := filepath.EvalSymlinks(self); rerr == nil {
			self = resolved
		}
		beside := filepath.Join(filepath.Dir(self), name)
		if executableFile(beside) {
			return beside, nil
		}
	}
	// PATH second, for anything that moved only agentop: a shell alias, a copy into
	// a directory of personal scripts, a packaged agentop beside a system cortex.
	if p, err := lookPath(name); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("no %s found beside this binary or on PATH, and agentop's commands "+
		"now live in it.\n"+
		"  Install Cortex, which installs both:\n%s", name, installHint)
}

// executableFile reports whether p is a regular file with an execute bit.
//
// Checked rather than left to exec, because a "no" here means "keep looking on PATH":
// syscall.Exec on failure has nothing left to fall back to, and a staging directory
// mounted noexec is a case install.sh already handles by restaging.
func executableFile(p string) bool {
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	// No execute bit on Windows: the extension is the contract, and cortexBinary
	// already named it.
	return runtime.GOOS == "windows" || st.Mode().Perm()&0o111 != 0
}
