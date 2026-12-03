package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/internal/shimenv"
)

// realTempDir is t.TempDir() with every symlink resolved.
//
// Needed because resolveCortex and invokedAs resolve symlinks — correctly, so that an
// agentop reached through a link looks for cortex where the real binary lives — while
// t.TempDir() hands back the UNRESOLVED path. On macOS those differ: TMPDIR is under
// /var, and /var is a symlink to /private/var, so every path comparison in this file
// failed on a real macOS runner while passing in a sandbox whose TMPDIR is a plain
// directory. Windows can do the same with a short 8.3 TEMP path.
//
// So the fixture resolves, and production is left alone. Reproduce the original failure
// with any symlinked TMPDIR:
//
//	mkdir /tmp/real && ln -s /tmp/real /tmp/link && TMPDIR=/tmp/link go test .
func realTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// writeExecutable makes a file at dir/name with mode and returns its path.
func writeExecutable(t *testing.T, dir, name string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// notOnPath is a lookPath that finds nothing, for the cases that must not fall
// through to whatever cortex the machine running the tests happens to have.
func notOnPath(string) (string, error) { return "", exec.ErrNotFound }

func TestResolveCortex_PrefersTheOneBesideTheShim(t *testing.T) {
	stage := realTempDir(t)
	beside := writeExecutable(t, stage, cortexBinary(), 0o755)
	self := filepath.Join(stage, "agentop")

	// A cortex on PATH too, so this asserts the ORDER rather than merely that one
	// of the two branches works. install.sh stages both binaries in one directory
	// and runs the staged agentop from inside it while an older install may still
	// be on PATH: taking the PATH one there would hand a new install to an old
	// proxy.
	onPath := writeExecutable(t, realTempDir(t), cortexBinary(), 0o755)
	got, err := resolveCortex(
		func() (string, error) { return self, nil },
		func(string) (string, error) { return onPath, nil },
	)
	if err != nil {
		t.Fatalf("resolveCortex: %v", err)
	}
	if got != beside {
		t.Errorf("resolved %q, want the one beside the shim, %q", got, beside)
	}
}

func TestResolveCortex_FallsBackToPATH(t *testing.T) {
	stage := realTempDir(t) // no cortex beside
	onPath := writeExecutable(t, realTempDir(t), cortexBinary(), 0o755)

	got, err := resolveCortex(
		func() (string, error) { return filepath.Join(stage, "agentop"), nil },
		func(name string) (string, error) {
			if name != cortexBinary() {
				t.Errorf("looked up %q on PATH, want %q", name, cortexBinary())
			}
			return onPath, nil
		},
	)
	if err != nil {
		t.Fatalf("resolveCortex: %v", err)
	}
	if got != onPath {
		t.Errorf("resolved %q, want the one on PATH, %q", got, onPath)
	}
}

func TestResolveCortex_FollowsASymlinkToTheRealBinary(t *testing.T) {
	// /usr/local/bin/agentop -> ~/.local/bin/agentop is a shape people really
	// create. Without EvalSymlinks the shim would look for cortex in
	// /usr/local/bin, where setup never put one, and fall through to PATH.
	real := realTempDir(t)
	beside := writeExecutable(t, real, cortexBinary(), 0o755)
	realShim := writeExecutable(t, real, "agentop", 0o755)

	linkDir := realTempDir(t)
	link := filepath.Join(linkDir, "agentop")
	if err := os.Symlink(realShim, link); err != nil {
		t.Skipf("cannot make a symlink here: %v", err)
	}

	got, err := resolveCortex(func() (string, error) { return link, nil }, notOnPath)
	if err != nil {
		t.Fatalf("resolveCortex: %v", err)
	}
	if got != beside {
		t.Errorf("resolved %q, want %q", got, beside)
	}
}

func TestResolveCortex_SkipsANonExecutableNeighbour(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no execute bit on Windows: the extension is the contract")
	}
	stage := realTempDir(t)
	writeExecutable(t, stage, cortexBinary(), 0o644) // there, but not runnable
	onPath := writeExecutable(t, realTempDir(t), cortexBinary(), 0o755)

	got, err := resolveCortex(
		func() (string, error) { return filepath.Join(stage, "agentop"), nil },
		func(string) (string, error) { return onPath, nil },
	)
	if err != nil {
		t.Fatalf("resolveCortex: %v", err)
	}
	if got != onPath {
		t.Errorf("resolved %q, want to have skipped the unrunnable neighbour for %q", got, onPath)
	}
}

func TestResolveCortex_SkipsADirectoryNamedCortex(t *testing.T) {
	stage := realTempDir(t)
	if err := os.Mkdir(filepath.Join(stage, cortexBinary()), 0o755); err != nil {
		t.Fatal(err)
	}
	onPath := writeExecutable(t, realTempDir(t), cortexBinary(), 0o755)

	got, err := resolveCortex(
		func() (string, error) { return filepath.Join(stage, "agentop"), nil },
		func(string) (string, error) { return onPath, nil },
	)
	if err != nil {
		t.Fatalf("resolveCortex: %v", err)
	}
	if got != onPath {
		t.Errorf("resolved %q, want %q", got, onPath)
	}
}

func TestResolveCortex_NamesTheInstallerWhenThereIsNoCortex(t *testing.T) {
	_, err := resolveCortex(
		func() (string, error) { return filepath.Join(realTempDir(t), "agentop"), nil },
		notOnPath,
	)
	if err == nil {
		t.Fatal("resolveCortex found a cortex where there is none")
	}
	// The message has to say what to run: someone whose agentop lost its cortex has
	// a binary that does nothing and no way to tell why from the name of it.
	for _, want := range []string{cortexBinary(), "install.sh"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %s", want, err)
		}
	}
}

func TestResolveCortex_StillUsesPATHWhenTheExecutableIsUnknown(t *testing.T) {
	// os.Executable fails on some systems (a deleted binary, an exotic /proc).
	// PATH is then the only answer left, and it is a good one.
	onPath := writeExecutable(t, realTempDir(t), cortexBinary(), 0o755)
	got, err := resolveCortex(
		func() (string, error) { return "", errors.New("no") },
		func(string) (string, error) { return onPath, nil },
	)
	if err != nil {
		t.Fatalf("resolveCortex: %v", err)
	}
	if got != onPath {
		t.Errorf("resolved %q, want %q", got, onPath)
	}
}

// ---------------------------------------------------------------- the real shim
//
// These drive the built binary, because what they test is what `main` does before
// and during the hand-over, which no in-process call can reach. The stand-in cortex
// is a Go program rather than a shell script so that every one of them runs on
// Windows too — where handover_windows.go is the only genuinely different code path
// and used to have no coverage at all.

// stubSource is the stand-in cortex: it reports the argv and the shim's mark, and
// exits with STUB_EXIT so a test can check the status survives the hand-over.
const stubSource = `package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func main() {
	fmt.Println("argv0=" + os.Args[0])
	fmt.Println("args=" + strings.Join(os.Args[1:], " "))
	v, ok := os.LookupEnv("` + shimenv.Mark + `")
	if !ok {
		v = "unset"
	}
	fmt.Println("mark=" + v)
	fmt.Println("invokedas=" + os.Getenv("` + shimenv.InvokedAs + `"))
	code, _ := strconv.Atoi(os.Getenv("STUB_EXIT"))
	os.Exit(code)
}
`

// goBuild runs `go build -o out` in dir, failing the test on error.
func goBuild(t *testing.T, dir, out string) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("no go toolchain: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", out, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build in %s: %v\n%s", dir, err, b)
	}
}

// buildShim builds this package into dir as the agentop binary and returns its path.
func buildShim(t *testing.T, dir string) string {
	t.Helper()
	name := "agentop"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	shim := filepath.Join(dir, name)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	goBuild(t, wd, shim)
	return shim
}

// buildStubCortex builds the stand-in cortex into dir, beside the shim, and returns
// its path.
func buildStubCortex(t *testing.T, dir string) string {
	t.Helper()
	src := realTempDir(t)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module stubcortex\n\ngo 1.26\n")
	write("main.go", stubSource)
	stub := filepath.Join(dir, cortexBinary())
	goBuild(t, src, stub)
	return stub
}

// TestShimTranslatesTheCommandLine is the shim's contract: every `agentop …` form
// becomes the `cortex …` that runs the same thing.
//
// The interesting row is the last one. Commands are top-level in cortex now, so most
// of this is the identity — but a bare `agentop --endpoint X` opened the VIEWER,
// while a bare `cortex --endpoint X` is read as a proxy command line, because the
// legacy flags-only form has to keep starting the proxy. So a leading flag needs an
// explicit `observe`, and the information flags are the exception to that.
func TestShimTranslatesTheCommandLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []string
		want string
		why  string
	}{
		{"no arguments", nil, "", "a bare cortex opens the viewer, same as a bare agentop"},
		{"a command", []string{"service", "status", "--json"}, "service status --json", "commands are top-level"},
		{"a command with flags", []string{"doctor", "--json"}, "doctor --json", "the flags belong to the command"},
		{"help alone", []string{"--help"}, "--help", "cortex's root help, not the viewer's"},
		{"version alone", []string{"--version"}, "--version", "cortex's version line"},
		{"help, short", []string{"-h"}, "-h", "same"},
		{"viewer flags", []string{"--endpoint", "http://x"}, "observe --endpoint http://x",
			"a leading flag would otherwise be read as a proxy command line"},
		{"viewer flag and info flag", []string{"--endpoint", "x", "--help"},
			"observe --endpoint x --help", "not info-only, so the viewer gets it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(translate(tc.in), " "); got != tc.want {
				t.Errorf("translate(%q) = %q, want %q (%s)", tc.in, got, tc.want, tc.why)
			}
		})
	}
}

// TestShimHandsTheArgvToCortex drives the built binary: the translated argv reaches
// cortex, argv[0] is the resolved cortex, and the exit code comes back unchanged.
func TestShimHandsTheArgvToCortex(t *testing.T) {
	dir := realTempDir(t)
	shim := buildShim(t, dir)
	stub := buildStubCortex(t, dir)

	cmd := exec.Command(shim, "service", "status", "--json")
	// 7, not 0 or 1: a shim that swallowed the status would still pass against
	// those. On Windows this is the only test of the exit-code copy in
	// handover_windows.go.
	cmd.Env = append(os.Environ(), "STUB_EXIT=7")
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 7 {
		t.Fatalf("exit status %v, want 7 passed through\n%s", err, out)
	}
	if want := "argv0=" + stub; !strings.Contains(string(out), want) {
		t.Errorf("want %q in the output:\n%s", want, out)
	}
	// No "agentop" word any more: the command goes through at the top level.
	if want := "args=service status --json"; !strings.Contains(string(out), want) {
		t.Errorf("want %q in the output:\n%s", want, out)
	}
}

// TestShimMarksTheEnvironmentItExecsWith pins the other half of the loop guard: the
// mark has to reach cortex, or the guard never fires and a shim that found itself
// would exec forever. cli.Main then clears it — see TestMainClearsTheShimMark there.
//
// It also pins shimenv.InvokedAs, which is what lets a remedy agentop prints name the
// command the user typed rather than the cortex the shim resolved.
func TestShimMarksTheEnvironmentItExecsWith(t *testing.T) {
	dir := realTempDir(t)
	shim := buildShim(t, dir)
	buildStubCortex(t, dir)

	out, err := exec.Command(shim, "doctor").CombinedOutput()
	if err != nil {
		t.Fatalf("running the shim: %v\n%s", err, out)
	}
	if want := "mark=" + shimenv.Marked; !strings.Contains(string(out), want) {
		t.Errorf("want %q in the output:\n%s", want, out)
	}
	if want := "invokedas=" + shim; !strings.Contains(string(out), want) {
		t.Errorf("want %q in the output:\n%s", want, out)
	}
}

// TestShimRefusesToExecItself covers the loop guard: a cortex that is really another
// copy of this shim would otherwise exec without bound.
//
// A copy, not a link, so it works on Windows too — and because a copy is the mistake
// people actually make (`cp agentop cortex`).
func TestShimRefusesToExecItself(t *testing.T) {
	dir := realTempDir(t)
	shim := buildShim(t, dir)
	b, err := os.ReadFile(shim)
	if err != nil {
		t.Fatal(err)
	}
	// The cortex it will find IS the shim. Without the guard this never terminates.
	if err := os.WriteFile(filepath.Join(dir, cortexBinary()), b, 0o755); err != nil {
		t.Fatal(err)
	}

	out, err := exec.Command(shim, "--version").CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("the shim did not exit non-zero: err=%v\n%s", err, out)
	}
	if ee.ExitCode() != exitCannotExecute {
		t.Errorf("exit code %d, want %d\n%s", ee.ExitCode(), exitCannotExecute, out)
	}
	if !strings.Contains(string(out), "shim itself") {
		t.Errorf("the output does not say what is wrong:\n%s", out)
	}
}

// TestShimRefusesWhenTheMarkIsAlreadySetToSomethingElse is the loop guard against the
// environment that defeated its first version.
//
// The guard used to compare the mark against "1". Go returns the FIRST occurrence of
// an environment key and os.Environ drops the duplicates, so a CORTEX_AGENTOP_SHIM
// already set to anything else won in every generation of the exec — the appended
// "=1" was discarded, the guard never fired, and the shim spun at 100% CPU with no
// output and no bound. The environment never grew either, so there was not even an
// E2BIG to end it.
//
// Hence presence, not value, and an environment built by replacing rather than
// appending (shimenv.IsMarked, shimenv.ChildEnv). Put the comparison back and this
// test HANGS rather than fails, which is this repo's convention for a wait that
// should not happen — go test's timeout ends it.
func TestShimRefusesWhenTheMarkIsAlreadySetToSomethingElse(t *testing.T) {
	dir := realTempDir(t)
	shim := buildShim(t, dir)
	b, err := os.ReadFile(shim)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, cortexBinary()), b, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(shim, "--version")
	// "0", the value most likely to be typed by someone who meant to turn this off,
	// and the one that used to be read as "not marked".
	cmd.Env = append(os.Environ(), shimenv.Mark+"=0")
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("the shim did not exit non-zero: err=%v\n%s", err, out)
	}
	if ee.ExitCode() != exitCannotExecute {
		t.Errorf("exit code %d, want %d\n%s", ee.ExitCode(), exitCannotExecute, out)
	}
	// And it says what to do about a mark the user set themselves, since that is the
	// only way to reach this with a working install.
	if !strings.Contains(string(out), shimenv.Mark) {
		t.Errorf("the output does not name %s, so a user who set it cannot tell:\n%s", shimenv.Mark, out)
	}
}
