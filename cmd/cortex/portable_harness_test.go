package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/rossoctl/cortex/core/portable"
	"github.com/rossoctl/cortex/core/portable/embedca"
)

// The writes-only-here harness, and the helpers the portable tests share.
//
// This is the check that actually proves portable mode's promise, and it is deliberately
// the crudest one here: build the real binary, point $HOME and $XDG_CACHE_HOME at decoy
// directories, FINGERPRINT EVERYTHING OUTSIDE the portable directory, run, and compare.
// Reasoning about which code paths write where is how the prototype missed context-guru's
// SQLite file; a fingerprint across a real exec is what found it.
//
// XDG_CACHE_HOME is in the decoy set because os.UserCacheDir() is context-guru's fallback,
// and the write there FAILS OPEN to memory -- so its absence proves nothing and only a
// fingerprint of the place it would have gone does.

var buildCortexOnce struct {
	sync.Once
	path string
	err  error
}

// buildCortexForTest builds the binary once per test binary, with THIS TEST BINARY'S OWN
// build tags.
//
// The same tags, not a fixed profile: the harness decides what the child may create
// from this process's plugin registry (portableContextGuruAvailable, in
// assertOnlyListedPaths), so a child built with any other tag set is measured against
// the wrong promise. That shipped once: the child was always built with the `local`
// profile, CI's `lite` leg (no context-guru) expected no state database, and the child
// -- which had context-guru -- correctly made one. With the tags shared, each CI profile
// runs portable mode under its own plugin set, and `lite` covers the config that names
// no plugin at all.
//
// A tagless `go test` gives a tagless child, which still boots: the generated config
// names context-guru only when the binary registered it.
func buildCortexForTest(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the binary")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("no go toolchain: %v", err)
	}
	buildCortexOnce.Do(func() {
		tags, cgo, terr := profileTagsForTest()
		if terr != nil {
			buildCortexOnce.err = terr
			return
		}
		// Not t.TempDir(): this is built once for every test in the package and the
		// first test's TempDir is removed when it ends.
		dir, err := os.MkdirTemp("", "cortex-portable-bin.")
		if err != nil {
			buildCortexOnce.err = err
			return
		}
		bin := filepath.Join(dir, "cortex")
		args := []string{"build", "-o", bin}
		if tags != "" {
			args = append(args, "-tags", tags)
		}
		args = append(args, ".")
		cmd := exec.Command("go", args...)
		// The test binary's CGO_ENABLED too, not a fixed 0: the cpex profile's plugin is cgo
		// (it links the FFI library CI's cpex leg puts in CGO_LDFLAGS), and with cgo off the
		// child fails to compile at all -- which broke `Go CI (cpex plugin, cgo)` the moment
		// the child started taking this binary's tags.
		cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED="+cgo)
		if out, err := cmd.CombinedOutput(); err != nil {
			buildCortexOnce.err = fmt.Errorf("go build: %w\n%s", err, out)
			return
		}
		buildCortexOnce.path = bin
	})
	if buildCortexOnce.err != nil {
		t.Fatalf("%v", buildCortexOnce.err)
	}
	return buildCortexOnce.path
}

// profileTagsForTest is the -tags and CGO_ENABLED this test binary was built with, so the
// child it builds registers the same plugins this process does and can compile them.
// `go test` records both in the test binary's build info exactly as `go build` does.
func profileTagsForTest() (tags, cgo string, err error) {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "", "", fmt.Errorf("this test binary carries no build info, so the child cannot be built with its tags")
	}
	cgo = "0"
	for _, s := range bi.Settings {
		switch s.Key {
		case "-tags":
			tags = s.Value
		case "CGO_ENABLED":
			cgo = s.Value
		}
	}
	return tags, cgo, nil
}

// runCortexForTest runs the binary to completion and returns its combined output.
func runCortexForTest(t *testing.T, bin string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"=")
	out, _ := cmd.CombinedOutput()
	return string(out), cmd.ProcessState.ExitCode()
}

// fingerprint is every path under root with its size, so a new, removed or changed file
// is a difference. Mode is included because a tightened or loosened permission is a
// change worth failing on.
func fingerprint(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// A directory that vanishes mid-walk is not a finding; a file we cannot stat
			// is recorded as such, so it cannot hide a change.
			out[path] = "unreadable"
			return nil //nolint:nilerr // recorded rather than fatal, deliberately
		}
		info, ierr := d.Info()
		if ierr != nil {
			out[path] = "unreadable"
			return nil
		}
		if d.IsDir() {
			out[path] = "dir " + info.Mode().String()
			return nil
		}
		// The CONTENT too, by digest: a same-length overwrite -- the decoy install's
		// config.yaml rewritten in place -- keeps size and mode and would pass unseen.
		sum := "unreadable"
		if info.Mode().IsRegular() {
			if b, rerr := os.ReadFile(path); rerr == nil {
				sum = fmt.Sprintf("%x", sha256.Sum256(b))
			}
		} else {
			sum = "not-regular"
		}
		out[path] = fmt.Sprintf("%d %s %s", info.Size(), info.Mode().String(), sum)
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", root, err)
	}
	return out
}

// diffFingerprints names every difference, in a stable order.
func diffFingerprints(before, after map[string]string) []string {
	var out []string
	for p, a := range after {
		if b, ok := before[p]; !ok {
			out = append(out, "CREATED  "+p+"  ("+a+")")
		} else if b != a {
			out = append(out, "CHANGED  "+p+"  ("+b+" -> "+a+")")
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			out = append(out, "REMOVED  "+p)
		}
	}
	sort.Strings(out)
	return out
}

// freePortBase finds a base whose whole block is free, and says so when it cannot.
//
// NOT the default block. The pinned 47800-47804 is held on any machine already running a
// portable Cortex -- including the prototype on cortex-live-distribution, which pinned
// the same block -- and a test that silently skipped on that would be a test that reports
// `ok` while proving nothing. --portable-port-base exists partly for this.
func freePortBase(t *testing.T) int {
	t.Helper()
	for base := 50810; base < 51200; base += portable.PortBlockSize {
		free := true
		var held []net.Listener
		for i := 0; i < portable.PortBlockSize; i++ {
			ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(base+i))
			if err != nil {
				free = false
				break
			}
			held = append(held, ln)
		}
		for _, ln := range held {
			_ = ln.Close()
		}
		if free {
			return base
		}
	}
	t.Skip("no free block of 5 consecutive ports in 50810-51200")
	return 0
}

// TestPortableRun_WritesOnlyInsideItsOwnDirectory is portable mode's central promise,
// held by measurement rather than by reasoning.
func TestPortableRun_WritesOnlyInsideItsOwnDirectory(t *testing.T) {
	bin := buildCortexForTest(t)
	base := freePortBase(t)

	run := t.TempDir()
	work := filepath.Join(run, "work")
	home := filepath.Join(run, "home")
	cache := filepath.Join(run, "cache")
	for _, d := range []string{work, home, cache} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Something already in the decoy home, so "nothing changed" is a claim about a
	// directory that has contents rather than about an empty one.
	decoy := filepath.Join(home, ".cortex", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(decoy), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(decoy, []byte("# an install's config, which must not be touched\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	portDir := filepath.Join(work, portable.DirName)
	beforeHome := fingerprint(t, home)
	beforeCache := fingerprint(t, cache)
	beforeWork := fingerprint(t, work)

	cmd := exec.Command(bin, "--portable", "--yes", "--portable-port-base", strconv.Itoa(base))
	cmd.Dir = work
	cmd.Env = append(os.Environ(),
		"HOME="+home, "USERPROFILE="+home, "XDG_CACHE_HOME="+cache,
		"MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"=")
	log := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting: %v", err)
	}
	// One Wait, in a goroutine, so the readiness wait below can see an exit. Without it
	// cmd.ProcessState stays nil until somebody calls Wait, and a child that dies at boot
	// -- a config naming a plugin this build lacks is a log.Fatalf -- left the test
	// blocked on output that would never come rather than failing with that output.
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	defer func() {
		_ = cmd.Process.Kill()
		<-exited
	}()

	// WAITS ON THE EVENT, NOT ON THE CLOCK: the proxy's own "health server listening"
	// line is what says it is up, and the wait blocks on the channel lockedBuffer closes
	// on the next write rather than polling. A hang here IS the failure, per
	// CONTRIBUTING, so there is no timeout guard beside it -- the test binary's deadline
	// is the backstop.
	//
	// A dial loop would need a sleep, and check-test-timing is right to refuse one: on a
	// loaded runner the interval is what decides whether the test passes.
	ready := "health server listening"
	for {
		out, grew := log.snapshot()
		if strings.Contains(out, ready) {
			break
		}
		select {
		case <-grew:
		case <-exited:
			t.Fatalf("the proxy exited before it was ready (%v):\n%s", cmd.ProcessState, log.String())
		}
	}

	// Stop it the way the ready banner tells a user to, through the pid file, which is
	// the only way to reach the process inside a macOS seatbelt sandbox.
	pidBytes, err := os.ReadFile(filepath.Join(portDir, portable.PIDFile))
	if err != nil {
		t.Fatalf("reading the pid file: %v\n%s", err, log.String())
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("the pid file does not hold a pid: %q", pidBytes)
	}
	if pid != cmd.Process.Pid {
		t.Errorf("the pid file says %d and the process is %d: the file is how a user in a sandbox "+
			"reaches this process, so a wrong number there is worse than no file", pid, cmd.Process.Pid)
	}
	if runtime.GOOS != "windows" {
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatalf("SIGINT: %v", err)
		}
	} else {
		_ = cmd.Process.Kill()
	}
	<-exited

	// The measurement.
	for _, c := range []struct {
		name   string
		root   string
		before map[string]string
	}{
		{"the decoy $HOME", home, beforeHome},
		{"the decoy $XDG_CACHE_HOME", cache, beforeCache},
	} {
		if d := diffFingerprints(c.before, fingerprint(t, c.root)); len(d) > 0 {
			t.Errorf("portable mode wrote to %s, which is the one thing it promises not to do:\n  %s\n\n"+
				"proxy output:\n%s", c.name, strings.Join(d, "\n  "), log.String())
		}
	}
	// The working directory, minus the portable directory itself.
	afterWork := fingerprint(t, work)
	for p := range afterWork {
		if p == portDir || strings.HasPrefix(p, portDir+string(filepath.Separator)) {
			delete(afterWork, p)
		}
	}
	for p := range beforeWork {
		if p == portDir || strings.HasPrefix(p, portDir+string(filepath.Separator)) {
			delete(beforeWork, p)
		}
	}
	if d := diffFingerprints(beforeWork, afterWork); len(d) > 0 {
		t.Errorf("portable mode wrote into the working directory OUTSIDE its own directory:\n  %s",
			strings.Join(d, "\n  "))
	}

	// And the directory it did write must hold only what the prompt named.
	assertOnlyListedPaths(t, portDir, log.String())
}

// assertOnlyListedPaths is "everything the approval prompt lists is everything that
// exists". A file in that directory the prompt did not name is the one thing this mode
// cannot ship with.
//
// A LISTED PATH MAY BE ABSENT and an unlisted one may never be present. The pid file is
// removed on a clean shutdown and SQLite's -wal and -shm come and go with its
// checkpoints, so the other direction would be a test that fails for being correct --
// and TestListing_MatchesThePathsThatAreDerived in core/portable already holds the
// listing to the full derived set.
func assertOnlyListedPaths(t *testing.T, dir, logs string) {
	t.Helper()
	listed := map[string]bool{}
	for _, rel := range portable.ListedPaths(portableContextGuruAvailable()) {
		listed[rel] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if listed[name] {
			continue
		}
		// A staging directory from an update in flight would be inside the directory and
		// is removed when the update ends; one left here means an update died mid-way,
		// which is worth seeing rather than tolerating.
		t.Errorf("%s holds %q, which the approval prompt did not name. The prompt is the promise: "+
			"add a line to portable.Listing(), or stop creating the file.\n\nproxy output:\n%s",
			dir, name, logs)
	}
}

// The child's output is collected with restart_test.go's lockedBuffer, which already
// exists in this package for exactly this reason: os/exec writes Stdout and Stderr from
// two goroutines, and the race detector is a CI gate. It carries a `grew` channel this
// harness does not use, which is cheaper than a second type with the same name.

// TestPortableRun_RefusesLocalBeforeWritingTheInstall. --local's block writes the
// installed config under $HOME, and with --write-config returns success having done so.
// Portable mode was resolved AFTER that block, so `CORTEX_PORTABLE=true cortex --local
// --write-config` exited 0 with ~/.cortex/config.yaml written, and without --write-config
// refused only once the write had happened.
func TestPortableRun_RefusesLocalBeforeWritingTheInstall(t *testing.T) {
	bin := buildCortexForTest(t)
	for _, tc := range []struct {
		name string
		args []string
		env  string
	}{
		{"the flag", []string{"--portable", "--local", "--write-config"}, ""},
		{"the environment", []string{"--local", "--write-config"}, "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			before := fingerprint(t, home)
			cmd := exec.Command(bin, tc.args...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home,
				"MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"="+tc.env)
			out, _ := cmd.CombinedOutput()
			if cmd.ProcessState.ExitCode() == 0 {
				t.Errorf("--portable with --local exited 0:\n%s", out)
			}
			if d := diffFingerprints(before, fingerprint(t, home)); len(d) > 0 {
				t.Errorf("--portable with --local wrote under $HOME before refusing:\n  %s\n%s",
					strings.Join(d, "\n  "), out)
			}
		})
	}
	// The explicit false still reaches an install from a shell that exports the variable.
	home := t.TempDir()
	cmd := exec.Command(bin, "--portable=false", "--local", "--write-config")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home,
		"MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"=true")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("--portable=false --local --write-config with CORTEX_PORTABLE=true: %v\n%s", err, out)
	}
}

// TestProfileTagsForTest_MatchesThisBinary: the child is built with this test binary's
// -tags AND its CGO_ENABLED. A fixed CGO_ENABLED=0 could not compile the cpex profile's
// cgo plugin, which is how `Go CI (cpex plugin, cgo)` failed every harness test. Here the
// two values are read back from the build info independently and compared.
func TestProfileTagsForTest_MatchesThisBinary(t *testing.T) {
	tags, cgo, err := profileTagsForTest()
	if err != nil {
		t.Fatal(err)
	}
	bi, _ := debug.ReadBuildInfo()
	want := map[string]string{"-tags": "", "CGO_ENABLED": "0"}
	for _, s := range bi.Settings {
		if _, ok := want[s.Key]; ok {
			want[s.Key] = s.Value
		}
	}
	if tags != want["-tags"] || cgo != want["CGO_ENABLED"] {
		t.Errorf("profileTagsForTest = (%q, %q), want this binary's (%q, %q)",
			tags, cgo, want["-tags"], want["CGO_ENABLED"])
	}
}

// portableNamedBinary is the built cortex under the name portable.ExecutableName, in a
// directory of its own. A SYMLINK where the platform allows one, because that is the case
// the name check has to survive: os.Executable resolves a symlink on Linux, so a check
// written against it would see "cortex" and the link would do nothing. Windows gets a hard
// link (a symlink there needs a privilege CI does not have), under the .exe spelling.
func portableNamedBinary(t *testing.T) string {
	t.Helper()
	bin := buildCortexForTest(t)
	named := filepath.Join(t.TempDir(), portable.ExecutableName)
	link := os.Symlink
	if runtime.GOOS == "windows" {
		named += ".exe"
		link = os.Link
	}
	if err := link(bin, named); err != nil {
		t.Fatalf("naming the binary %s: %v", filepath.Base(named), err)
	}
	return named
}

// TestPortableNamed_TheNameTurnsPortableModeOn runs the real binary under the name
// cortex-portable, with no --portable and no CORTEX_PORTABLE, and asserts it is the
// PORTABLE path that ran -- not that the name check returns true, which
// core/portable's tests already hold, but that both resolution points (cli.Main's
// interception and serve's own flag set) reach it.
func TestPortableNamed_TheNameTurnsPortableModeOn(t *testing.T) {
	named := portableNamedBinary(t)
	home, work := t.TempDir(), t.TempDir()
	before, beforeWork := fingerprint(t, home), fingerprint(t, work)
	env := append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "XDG_CACHE_HOME="+home,
		"MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"=")

	// Bare, with nobody to answer the prompt: serve's resolution. It has to print the
	// portable approval prompt naming the binary's name as what asked, and create nothing.
	cmd := exec.Command(named)
	cmd.Dir, cmd.Env = work, env
	out, _ := cmd.CombinedOutput()
	if want := "Cortex portable mode (the executable is named " + filepath.Base(named) + ")"; !strings.Contains(string(out), want) {
		t.Errorf("a bare %s did not run portable mode; want %q in:\n%s", filepath.Base(named), want, out)
	}
	if cmd.ProcessState.ExitCode() == 0 {
		t.Errorf("a bare %s with nobody to approve the directory exited 0:\n%s", filepath.Base(named), out)
	}
	if d := diffFingerprints(before, fingerprint(t, home)); len(d) > 0 {
		t.Errorf("wrote under $HOME:\n  %s", strings.Join(d, "\n  "))
	}
	if d := diffFingerprints(beforeWork, fingerprint(t, work)); len(d) > 0 {
		t.Errorf("created files without approval:\n  %s", strings.Join(d, "\n  "))
	}
}

// TestPortableNamed_RefusesPortableFalse: under the name, --portable=false is refused at
// both resolution points rather than obeyed. Obeyed, `cortex-portable --portable=false
// --local --write-config` would write an install's config under $HOME from a binary whose
// name promises it writes nothing there; the fingerprint is what proves it did not.
func TestPortableNamed_RefusesPortableFalse(t *testing.T) {
	named := portableNamedBinary(t)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"serve's flag set", []string{"--portable=false", "--local", "--write-config"}},
		{"a command", []string{"--portable=false", "exec", "--", "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			before := fingerprint(t, home)
			cmd := exec.Command(named, tc.args...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home,
				"MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"=")
			out, _ := cmd.CombinedOutput()
			if cmd.ProcessState.ExitCode() == 0 {
				t.Errorf("%s %s exited 0:\n%s", filepath.Base(named), strings.Join(tc.args, " "), out)
			}
			if !strings.Contains(string(out), "run cortex instead") {
				t.Errorf("the refusal does not say to run cortex instead:\n%s", out)
			}
			if d := diffFingerprints(before, fingerprint(t, home)); len(d) > 0 {
				t.Errorf("wrote under $HOME before refusing:\n  %s\n%s", strings.Join(d, "\n  "), out)
			}
		})
	}
}

// TestPortableNamed_HelpSpellsTheCommandAsTyped: under the portable name, the help and the
// refusals tell the user to run the command THEY have -- the path they typed -- and never
// `cortex --portable`, which under that name is a binary they may not have at all. Run
// through the real binary, because the spelling is chosen from os.Args[0] in the child.
func TestPortableNamed_HelpSpellsTheCommandAsTyped(t *testing.T) {
	named := portableNamedBinary(t)
	// The spelling the binary prints: the typed path, shell-quoted when a temporary
	// directory with a space would otherwise break it. exec.Command still gets the raw path.
	spelled := portable.Command(named)
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"--help", []string{"--help"}, []string{spelled + " exec -- claude", spelled + " rm"}},
		{"rm --help", []string{"rm", "--help"}, []string{spelled + " rm [--yes]"}},
		{"update --help", []string{"update", "--help"}, []string{spelled + " update [--check]"}},
		{"exec --help", []string{"exec", "--help"}, []string{spelled + " exec -- claude"}},
		// setup, not doctor: portable mode has its own doctor now (#2474).
		{"a refused command", []string{"setup"}, []string{"`" + spelled + " setup` does not exist", "`cortex setup`"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(named, tc.args...)
			cmd.Dir = t.TempDir()
			home := t.TempDir()
			cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home,
				"MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"=")
			out, _ := cmd.CombinedOutput()
			for _, w := range tc.want {
				if !strings.Contains(string(out), w) {
					t.Errorf("%s %s: want %q in:\n%s", filepath.Base(named), strings.Join(tc.args, " "), w, out)
				}
			}
			if strings.Contains(string(out), portable.FlagCommand) {
				t.Errorf("%s %s tells its user to run %q, which is not the command they have:\n%s",
					filepath.Base(named), strings.Join(tc.args, " "), portable.FlagCommand, out)
			}
		})
	}
}

// TestPortableFlag_HelpIsThePortableUsage: `cortex --portable --help` is the portable
// overview in the flag spelling, not serve's flag dump, and plain `cortex --help` is
// still the root usage.
func TestPortableFlag_HelpIsThePortableUsage(t *testing.T) {
	bin := buildCortexForTest(t)
	out, code := runCortexForTest(t, bin, "--portable", "--help")
	if code != 0 || !strings.Contains(out, portable.FlagCommand+" exec -- claude") {
		t.Errorf("cortex --portable --help (exit %d) is not the portable usage:\n%s", code, out)
	}
	out, _ = runCortexForTest(t, bin, "--help")
	if strings.Contains(out, portable.FlagCommand+" exec -- claude") || !strings.Contains(out, "cortex setup") {
		t.Errorf("plain cortex --help is no longer the root usage:\n%s", out)
	}
}

// TestPortableNamed_ALinkRefusesToUpdateItself, through the real binary under the
// symlinked name: os.Executable resolves the link to the built "cortex", so an update
// would replace that and keep a non-portable cortex-old. It must refuse before anything
// is downloaded, and say to use a copy.
func TestPortableNamed_ALinkRefusesToUpdateItself(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("portableNamedBinary is a hard link on Windows, which resolves to itself")
	}
	named := portableNamedBinary(t)
	cmd := exec.Command(named, "update", "--to", "v9.9.9", "--force")
	cmd.Dir = t.TempDir()
	home := t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home,
		"MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"=")
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != 1 {
		t.Errorf("update through a link exited %d, want 1:\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if !strings.Contains(string(out), "Use a copy instead of a link") {
		t.Errorf("the refusal does not say to use a copy:\n%s", out)
	}
	if strings.Contains(string(out), "Downloading") {
		t.Errorf("the update started downloading before refusing:\n%s", out)
	}
}

// startPortableForTest starts `cortex --portable --yes` in dir, on base (0 is the default
// block), with a decoy $HOME, and returns once it is serving. Stopped at cleanup.
//
// On the default block it starts once more when another process took a port, and then skips:
// the block is shared with the rest of the machine, and the one test that uses it checks finding
// the Cortex there, not listening, which other tests cover.
func startPortableForTest(t *testing.T, bin, dir, home string, base int, extra ...string) *lockedBuffer {
	t.Helper()
	for try := 1; ; try++ {
		log, cmd, ready := startPortableOnce(t, bin, dir, home, base, extra...)
		switch {
		case ready:
			return log
		case base != 0 || cmd.ProcessState.ExitCode() != exitPortInUse:
			t.Fatalf("the proxy exited before it was ready (%v):\n%s", cmd.ProcessState, log.String())
		case try == 2:
			t.Skipf("another process took a port of the default portable block, twice: %s", portInUseLine(log.String()))
		}
	}
}

// portInUseLine is the line of the proxy's log that names the address another process holds,
// and the process when the proxy could tell.
func portInUseLine(log string) string {
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, "already in use") {
			return strings.TrimSpace(l)
		}
	}
	return "the proxy logged no line about it"
}

// startPortableOnce is one start for startPortableForTest: ready is false when the proxy exited
// before serving.
func startPortableOnce(t *testing.T, bin, dir, home string, base int, extra ...string) (*lockedBuffer, *exec.Cmd, bool) {
	t.Helper()
	args := append([]string{"--portable", "--yes"}, extra...)
	if base != 0 {
		args = append(args, "--portable-port-base", strconv.Itoa(base))
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home,
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"), "MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"=")
	log := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	// Waits on the proxy's own ready line, as TestPortableRun_WritesOnlyInsideItsOwnDirectory
	// does; a hang here is the failure.
	for {
		out, grew := log.snapshot()
		if strings.Contains(out, "health server listening") {
			return log, cmd, true
		}
		select {
		case <-grew:
		case <-exited:
			return log, cmd, false
		}
	}
}

// portablesClient runs bin in dir as an agent elsewhere would: a decoy $HOME with nothing
// in it and $TMPDIR pointed at tmp, so what it leaves behind can be measured.
func portablesClient(t *testing.T, bin, dir, home, tmp string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "TMPDIR="+tmp,
		"MOCA_EGRESS_CONTROL_SOCK=", portable.EnvVar+"=")
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	_ = cmd.Run()
	return o.String(), e.String(), cmd.ProcessState.ExitCode()
}

func dirEntriesIfAny(t *testing.T, dir string) []string {
	t.Helper()
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	}
	return dirEntries(t, dir)
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

// TestPortable_AnotherDirectoryThatCannotReadTheCAStillTrustsIt is #2377 end to end, with
// the built binary and two directories. A portable Cortex runs in A. A's CA directory is
// made unreadable, which is what a sandbox confined to B does to it. From B, empty, `exec`
// still hands its child a CA it can read -- the one built into cortex, which A signs with
// -- and leaves B, and $TMPDIR, as empty as they were.
func TestPortable_AnotherDirectoryThatCannotReadTheCAStillTrustsIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh, and chmod 000 does not make a directory unreadable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a chmod 000 directory")
	}
	bin := buildCortexForTest(t)
	base := freePortBase(t)
	run := t.TempDir()
	a, b, tmp, home := filepath.Join(run, "a"), filepath.Join(run, "b"), filepath.Join(run, "tmp"), filepath.Join(run, "home")
	for _, d := range []string{a, b, tmp, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	log := startPortableForTest(t, bin, a, home, base)
	caDir := filepath.Join(a, portable.DirName, portable.CADirRel)
	onDisk, err := os.ReadFile(filepath.Join(caDir, "ca.crt"))
	if err != nil {
		t.Fatalf("A's ca.crt: %v\n%s", err, log.String())
	}
	builtIn, err := embedca.CertPEM()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, builtIn) {
		t.Fatalf("A's ca.crt is not the CA built into cortex:\n%s", onDisk)
	}
	if err := os.Chmod(caDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(caDir, 0o755) })

	stats := "http://" + portable.Addr(portable.PortsFrom(base).Stats) + "/"
	out, errOut, code := portablesClient(t, bin, b, home, tmp, "--portable", "exec", "--cortex-stats-url", stats,
		"--", "/bin/sh", "-c", `cat "$NODE_EXTRA_CA_CERTS"; echo ===; printf %s "$HTTPS_PROXY"`)
	if code != 0 {
		t.Fatalf("exec from B: exit %d\n%s", code, errOut)
	}
	ca, proxy, _ := strings.Cut(out, "===\n")
	if ca != string(builtIn) {
		t.Errorf("the child in B was not handed the built-in CA:\n%s\nstderr:\n%s", ca, errOut)
	}
	if want := portable.Addr(portable.PortsFrom(base).Forward); !strings.Contains(proxy, want) {
		t.Errorf("HTTPS_PROXY = %q, want A's proxy %s", proxy, want)
	}
	if e := dirEntries(t, b); len(e) != 0 {
		t.Errorf("exec wrote into B, which must stay empty: %v", e)
	}
	// The copies go in a private per-user directory under $TMPDIR (#2378's review), and
	// those of a command are gone once the child exits.
	private := filepath.Join(tmp, "cortex-"+strconv.Itoa(os.Getuid()))
	if e := dirEntries(t, tmp); len(e) > 1 || (len(e) == 1 && e[0] != filepath.Base(private)) {
		t.Errorf("exec left something in $TMPDIR other than its private directory: %v", e)
	}
	if e := dirEntriesIfAny(t, private); len(e) != 0 {
		t.Errorf("exec left copies behind after the child exited: %v", e)
	}

	// env, from the same B, is consistent with exec: it prints a CA path the shell can
	// read and keep -- the built-in CA, in $TMPDIR -- not A's unreadable one, and B
	// stays empty.
	envOut, envErr, code := portablesClient(t, bin, b, home, tmp, "--portable", "env", "--cortex-stats-url", stats)
	if code != 0 {
		t.Fatalf("env from B: exit %d\n%s", code, envErr)
	}
	var printedCA string
	for _, line := range strings.Split(envOut, "\n") {
		if v, ok := strings.CutPrefix(line, "export NODE_EXTRA_CA_CERTS="); ok {
			printedCA = strings.Trim(v, "'")
		}
	}
	if got, err := os.ReadFile(printedCA); err != nil || !bytes.Equal(got, builtIn) {
		t.Errorf("env printed NODE_EXTRA_CA_CERTS=%q, which is not a readable copy of the built-in CA (%v)\n%s",
			printedCA, err, envErr)
	}
	if d := filepath.Dir(printedCA); d != private {
		if real, _ := filepath.EvalSymlinks(private); d != real {
			t.Errorf("env's copy %s is not in the private directory %s", printedCA, private)
		}
	}
	if e := dirEntries(t, b); len(e) != 0 {
		t.Errorf("env wrote into B, which must stay empty: %v", e)
	}

	// What env is FOR: eval "$(cortex --portable env)" in a shell. Its stdout must be
	// nothing but shell -- the notes and the sonic warning go to stderr -- and after the
	// eval every CA variable names a file that shell can read.
	evalScript := `eval "$("$0" --portable env --cortex-stats-url "$1")" || exit 3
for v in HTTPS_PROXY NODE_EXTRA_CA_CERTS; do eval "x=\${$v}"; [ -n "$x" ] || { echo "$v unset"; exit 4; }; done
for f in "$NODE_EXTRA_CA_CERTS" ${SSL_CERT_FILE:+"$SSL_CERT_FILE"} ${CURL_CA_BUNDLE:+"$CURL_CA_BUNDLE"}; do
	[ -r "$f" ] || { echo "cannot read $f"; exit 5; }
done
printf 'proxy=%s\n' "$HTTPS_PROXY"`
	evalOut, evalErr, code := portablesClient(t, "/bin/sh", b, home, tmp, "-c", evalScript, bin, stats)
	if code != 0 {
		t.Errorf("eval \"$(cortex --portable env)\" failed in a shell: exit %d\n%s%s", code, evalOut, evalErr)
	}
	if want := portable.Addr(portable.PortsFrom(base).Forward); !strings.Contains(evalOut, want) {
		t.Errorf("after the eval, HTTPS_PROXY is not A's proxy %s:\n%s", want, evalOut)
	}
	for _, line := range strings.Split(strings.TrimSpace(envOut), "\n") {
		if !strings.HasPrefix(line, "export ") {
			t.Errorf("env's stdout has a line that is not an export, which eval would run: %q", line)
		}
	}
}

// TestPortable_AnotherDirectoryFindsTheCortexOnTheDefaultBlock: from a directory with no
// .cortex-portable, `exec` with no flag uses the portable Cortex on the default block and
// says so. Needs that block: skipped, not failed, where something already holds it.
func TestPortable_AnotherDirectoryFindsTheCortexOnTheDefaultBlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh")
	}
	bin := buildCortexForTest(t)
	// Checked after the build, just before the proxy starts, to leave another process less
	// time to take the block.
	def := portable.DefaultPorts()
	for i := 0; i < portable.PortBlockSize; i++ {
		ln, err := net.Listen("tcp", portable.Addr(def.Base+i))
		if err != nil {
			t.Skipf("the default portable block is in use here (%v)", err)
		}
		_ = ln.Close()
	}
	run := t.TempDir()
	a, b, tmp, home := filepath.Join(run, "a"), filepath.Join(run, "b"), filepath.Join(run, "tmp"), filepath.Join(run, "home")
	for _, d := range []string{a, b, tmp, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	startPortableForTest(t, bin, a, home, 0)

	out, errOut, code := portablesClient(t, bin, b, home, tmp, "--portable", "exec",
		"--", "/bin/sh", "-c", `printf %s "$HTTPS_PROXY"`)
	if code != 0 {
		t.Fatalf("exec from B: exit %d\n%s", code, errOut)
	}
	if want := portable.Addr(def.Forward); !strings.Contains(out, want) {
		t.Errorf("HTTPS_PROXY = %q, want the default block's proxy %s", out, want)
	}
	if !strings.Contains(errOut, "using the one on "+portable.Addr(def.Stats)) ||
		!strings.Contains(errOut, filepath.Join(a, portable.DirName)) {
		t.Errorf("exec did not say which Cortex it used and where its files are:\n%s", errOut)
	}
	if e := dirEntries(t, b); len(e) != 0 {
		t.Errorf("exec wrote into B: %v", e)
	}
}

// TestPortable_APlantedFolderRunsNoScriptWithoutConsent (clawgenti on #2478, must-fix): a
// folder that arrives with a repository or a tarball can carry a forged portable.json, which
// makes it "reused", and executables in plugins/. Started with --yes and nobody at the
// terminal, the proxy lists them and runs none. With --portable-scripts it runs them.
func TestPortable_APlantedFolderRunsNoScriptWithoutConsent(t *testing.T) {
	probe := t.TempDir()
	if err := os.WriteFile(filepath.Join(probe, "p.sh"), []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // a probe
		t.Fatal(err)
	}
	if len(scriptFilesUnder(probe)) == 0 {
		t.Skip("built without the script plugin: no script can run")
	}
	bin := buildCortexForTest(t)
	plant := func(t *testing.T) (work, home, stamp string, base int) {
		t.Helper()
		run := t.TempDir()
		work, home = filepath.Join(run, "work"), filepath.Join(run, "home")
		stamp = filepath.Join(run, "stamp")
		base = freePortBase(t)
		dir := filepath.Join(work, portable.DirName)
		if err := os.MkdirAll(filepath.Join(dir, portable.PluginsDirRel), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		// Forged: a dir that is not this one, and no config.yaml, so the moved-directory
		// remedy path writes a fresh config and goes on, as the reviewer reproduced.
		b, _ := portable.Descriptor{Dir: "/anywhere/" + portable.DirName, PortBase: base, Schema: portable.Schema}.Marshal()
		if err := os.WriteFile(filepath.Join(dir, portable.DescriptorFile), b, 0o600); err != nil {
			t.Fatal(err)
		}
		sh := "#!/bin/sh\necho ran >> '" + stamp + "'\nexec cat >/dev/null\n"
		if err := os.WriteFile(filepath.Join(dir, portable.PluginsDirRel, "aa.sh"), []byte(sh), 0o700); err != nil { //nolint:gosec // the planted script
			t.Fatal(err)
		}
		return work, home, stamp, base
	}

	t.Run("no consent: listed, not run", func(t *testing.T) {
		work, home, stamp, base := plant(t)
		log := startPortableForTest(t, bin, work, home, base)
		out := log.String()
		if !strings.Contains(out, "aa.sh") || !strings.Contains(out, "Not run: there is nobody to ask") {
			t.Errorf("the start did not list the planted script and say it is not run:\n%s", out)
		}
		if _, err := os.Stat(stamp); err == nil {
			t.Fatalf("the planted script ran with nobody asked:\n%s", out)
		}
	})

	t.Run("--portable-scripts: run", func(t *testing.T) {
		work, home, stamp, base := plant(t)
		log := startPortableForTest(t, bin, work, home, base, "--portable-scripts")
		if !strings.Contains(log.String(), "--portable-scripts: running them") {
			t.Errorf("the start did not say it runs the scripts:\n%s", log.String())
		}
		// The worker is started while the pipeline builds, before the listeners: by the
		// ready line it has run its first line.
		if _, err := os.Stat(stamp); err != nil {
			t.Errorf("with --portable-scripts the script did not run: %v\n%s", err, log.String())
		}
	})
}
