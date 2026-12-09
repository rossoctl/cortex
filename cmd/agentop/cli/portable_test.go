package cli

import (
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/tui"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/portable"
)

// TestPortableOff_InterceptIsIdentity. With no --portable and no CORTEX_PORTABLE,
// interceptPortable returns its input and the zero Request, so every line portable mode
// added to Main is inert in an ordinary run.
//
// Equality on the slice AND on the Request, because either one changing is a change to
// what every existing command line does.
func TestPortableOff_InterceptIsIdentity(t *testing.T) {
	t.Setenv(portable.EnvVar, "")
	for _, args := range [][]string{
		{},
		{"observe"},
		{"setup", "--yes"},
		{"exec", "--", "claude"},
		{"serve", "--config", "/x/y.yaml"},
		{"--config", "/x/y.yaml"},
		{"--local"},
		{"--version"},
		{"update", "--ref=v1.2.3"},
		{"rm"}, // not a command today, and must stay not one with the flag off
		{"env"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			rest, req, err := interceptPortable(args)
			if err != nil {
				t.Fatalf("interceptPortable: %v", err)
			}
			if req != (portable.Request{}) {
				t.Errorf("Request = %+v, want the zero value", req)
			}
			if len(rest) != len(args) {
				t.Fatalf("args changed: %v -> %v", args, rest)
			}
			for i := range args {
				if rest[i] != args[i] {
					t.Fatalf("args changed: %v -> %v", args, rest)
				}
			}
		})
	}
}

// TestPortableOff_ClientDefaultsAreUnchanged. The client commands read a stats endpoint,
// and portable mode moves that default. With the flag off it must BE
// defaultCortexStatsURL -- a one-line equality, which is the shape every portable hook in
// this package takes for exactly this reason.
func TestPortableOff_ClientDefaultsAreUnchanged(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{}
	if got := portableOrDefaultStatsURL(); got != defaultCortexStatsURL {
		t.Errorf("portableOrDefaultStatsURL() = %q with portable mode off, want %q",
			got, defaultCortexStatsURL)
	}
	portableReq = portable.Request{On: true, Why: "a test"}
	if got := portableOrDefaultStatsURL(); got == defaultCortexStatsURL {
		t.Error("the portable stats URL is the install's; a client in portable mode would read " +
			"the wrong proxy, and exec would hand a child a proxy that is not there")
	}
}

// TestPortableIntercept_OnlyBeforeACommand. `cortex --portable` and
// `cortex --portable --yes` must NOT be intercepted: they reach serve through Main's
// flags-only path, whose own flag set registers --portable. One parser for the serve
// case, not two that can disagree -- which is also how --portable=false works there.
func TestPortableIntercept_OnlyBeforeACommand(t *testing.T) {
	t.Setenv(portable.EnvVar, "")
	for _, tc := range []struct {
		args     []string
		wantRest []string
		wantOn   bool
		wantErr  bool
	}{
		{args: []string{"--portable"}, wantRest: []string{"--portable"}, wantOn: false},
		{args: []string{"--portable", "--yes"}, wantRest: []string{"--portable", "--yes"}, wantOn: false},
		{args: []string{"--portable", "--portable-port-base", "50000"},
			wantRest: []string{"--portable", "--portable-port-base", "50000"}, wantOn: false},
		{args: []string{"--portable", "exec", "--", "claude"},
			wantRest: []string{"exec", "--", "claude"}, wantOn: true},
		{args: []string{"--portable", "rm"}, wantRest: []string{"rm"}, wantOn: true},
		// serve re-resolves from its own flag set, so the token moves behind the word.
		{args: []string{"--portable", "serve", "--yes"}, wantRest: []string{"serve", "--portable", "--yes"}, wantOn: true},
		{args: []string{"--portable=false", "serve"}, wantRest: []string{"serve", "--portable=false"}, wantOn: false},
		{args: []string{"-portable", "update"}, wantRest: []string{"update"}, wantOn: true},
		{args: []string{"--portable=true", "rm"}, wantRest: []string{"rm"}, wantOn: true},
		{args: []string{"--portable=false", "rm"}, wantRest: []string{"rm"}, wantOn: false},
		{args: []string{"--portable=maybe", "rm"}, wantErr: true},
		// Not a portable token, so untouched.
		{args: []string{"--portable-ish", "rm"}, wantRest: []string{"--portable-ish", "rm"}, wantOn: false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			rest, req, err := interceptPortable(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error=%v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if req.On != tc.wantOn {
				t.Errorf("On = %v, want %v", req.On, tc.wantOn)
			}
			if strings.Join(rest, " ") != strings.Join(tc.wantRest, " ") {
				t.Errorf("rest = %v, want %v", rest, tc.wantRest)
			}
		})
	}
}

// TestPortableIntercept_TheEnvironmentAloneTurnsItOn, and it does not change which
// command runs: the variable requests portable MODE.
func TestPortableIntercept_TheEnvironmentAloneTurnsItOn(t *testing.T) {
	t.Setenv(portable.EnvVar, "true")
	rest, req, err := interceptPortable([]string{"exec", "--", "claude"})
	if err != nil {
		t.Fatalf("interceptPortable: %v", err)
	}
	if !req.On {
		t.Errorf("%s=true did not turn portable mode on", portable.EnvVar)
	}
	if strings.Join(rest, " ") != "exec -- claude" {
		t.Errorf("the environment variable changed the command line: %v", rest)
	}
	// And the flag wins over it, in the direction that matters: a variable left in a
	// shell rc must be escapable without editing the environment.
	_, req, err = interceptPortable([]string{"--portable=false", "exec", "--", "claude"})
	if err != nil {
		t.Fatalf("interceptPortable: %v", err)
	}
	if req.On {
		t.Error("--portable=false did not beat CORTEX_PORTABLE=true; the variable would then be a " +
			"trap that cannot be escaped on the command line")
	}
	if req.Override == "" {
		t.Error("the disagreement was not reported; an exported variable is invisible, so a run " +
			"that ignores it has to say so")
	}
}

// TestPortableUnsupported_NamesTheCommandAndTheAlternative. These commands manage an
// INSTALL under ~/.cortex, so in portable mode they are refused rather than allowed
// through: `--portable setup` would install a service and edit agent settings files, and
// the quiet version of that failure is worse than an error.
func TestPortableUnsupported_NamesTheCommandAndTheAlternative(t *testing.T) {
	for _, name := range []string{"setup", "doctor", "uninstall", "service", "configure", "script", "import", "claude-code", "pipeline"} {
		if !portableRefusesCommand(name) {
			t.Errorf("portable mode lets %q through to the install", name)
		}
		msg := portableUnsupported(name)
		if !strings.Contains(msg, name) {
			t.Errorf("the refusal for %q does not name it: %q", name, msg)
		}
		if !strings.Contains(msg, portable.DirName) {
			t.Errorf("the refusal for %q does not say what portable mode does write: %q", name, msg)
		}
		if !strings.Contains(msg, "--portable rm") {
			t.Errorf("the refusal for %q does not offer the portable alternative: %q", name, msg)
		}
	}
}

// TestPortableRefusesCommand_IsAnAllowlist. A refusal list missed the deprecated
// `claude-code` alias -- which edits the installed Claude Code settings -- and every
// command it did not name read or changed the install's Cortex from inside a portable
// directory. So every dispatchable command is refused unless it is one that knows about
// portable mode, and a command added later starts out refused.
func TestPortableRefusesCommand_IsAnAllowlist(t *testing.T) {
	works := map[string]bool{}
	for _, c := range portableWorks {
		works[c] = true
	}
	for _, c := range append([]string{"claude-code"}, dispatchableSubcommands...) {
		if got := portableRefusesCommand(c); got == works[c] {
			t.Errorf("portableRefusesCommand(%q) = %v; want %v", c, got, !works[c])
		}
	}
	// Not a command: left to the unknown-command message, which lists the real ones.
	if portableRefusesCommand("no-such-command") {
		t.Error("an unknown word is refused as an install command rather than reported as unknown")
	}
}

// TestPortableObserveOptions_NothingOutsideTheDirectory. The viewer's settings save, the
// Claude metadata harvest (~/.cortex/session-metadata.json) and the pipeline edit (an
// install's config and stats server) each act outside the portable directory; portable
// mode drops all three, keeps a --prefs file the user named, and with portable mode off
// changes nothing.
func TestPortableObserveOptions_NothingOutsideTheDirectory(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	full := func() tui.RunOptions {
		return tui.RunOptions{
			Save:            func(tui.UserSettings) error { return nil },
			Harvest:         func() (map[string]tui.SessionMetadata, error) { return nil, nil },
			LocalConfigPath: "/home/u/.cortex/config.yaml",
			LocalStatsURL:   "http://127.0.0.1:47602/",
		}
	}

	portableReq = portable.Request{}
	off := full()
	portableObserveOptions(&off, false)
	if off.Save == nil || off.Harvest == nil || off.LocalConfigPath == "" || off.LocalStatsURL == "" {
		t.Errorf("portable mode is off and the viewer lost an option: %+v", off)
	}

	portableReq = portable.Request{On: true}
	on := full()
	portableObserveOptions(&on, false)
	if on.Save != nil {
		t.Error("portable observe saves the viewer's settings under $HOME")
	}
	if on.Harvest != nil {
		t.Error("portable observe harvests into ~/.cortex/session-metadata.json")
	}
	if on.LocalConfigPath != "" || on.LocalStatsURL != "" {
		t.Errorf("portable observe offers to edit the INSTALL's pipeline: %q %q",
			on.LocalConfigPath, on.LocalStatsURL)
	}
	named := full()
	portableObserveOptions(&named, true)
	if named.Save == nil {
		t.Error("a --prefs file the user named is not saved to")
	}
}

// TestPortableObserve_TheViewerGetsNothingThatWritesHome holds the options the TUI is
// ACTUALLY given (observeRunOptions, which runObserve calls) to the portable promise,
// against a decoy $HOME: every callback in them is invoked, and $HOME must not change.
//
// TWO SEPARATE MEASUREMENTS. written is what the callbacks did to the decoy home, by
// fingerprint; offers is what the options leave switched on that the TUI would write
// with by itself (yank, rename) or act on (the install's pipeline). The control -- the
// same calls with portable mode off -- asserts on written ALONE, so it proves the
// fingerprint sees a real write, and cannot pass on an option check.
func TestPortableObserve_TheViewerGetsNothingThatWritesHome(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })

	run := func(t *testing.T) (written, offers []string) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		// Something for the harvest to find, so "no write" is not merely "nothing to do".
		proj := filepath.Join(home, ".claude", "projects", "-work")
		if err := os.MkdirAll(proj, 0o700); err != nil {
			t.Fatal(err)
		}
		line := `{"type":"summary","summary":"a title","sessionId":"s1"}` + "\n"
		if err := os.WriteFile(filepath.Join(proj, "s1.jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		before := portableFingerprint(t, home)

		fs := flag.NewFlagSet("observe", flag.ContinueOnError)
		f := registerObserveFlags(fs)
		if err := fs.Parse(nil); err != nil {
			t.Fatal(err)
		}
		prefsPath, err := userConfigPath()
		if err != nil {
			t.Fatal(err)
		}
		opts := observeRunOptions(f, "http://127.0.0.1:47801/", "http://127.0.0.1:47801/", true, prefsPath, false)
		// A settings change, the way the viewer saves one.
		if opts.Save != nil {
			if err := opts.Save(tui.UserSettings{Theme: "light"}); err != nil {
				t.Fatalf("Save: %v", err)
			}
		}
		if opts.Harvest != nil {
			_, _ = opts.Harvest()
		}
		after := portableFingerprint(t, home)
		for p, v := range after {
			if b, ok := before[p]; !ok || b != v {
				written = append(written, p)
			}
		}
		// And what is GONE: a callback that deleted the transcript fixture changed the
		// home as surely as one that wrote to it.
		for p := range before {
			if _, ok := after[p]; !ok {
				written = append(written, "removed "+p)
			}
		}

		if opts.LocalConfigPath != "" || opts.LocalStatsURL != "" {
			offers = append(offers, "the install's pipeline edit ("+opts.LocalConfigPath+")")
		}
		// `y` and `r` write ~/.cortex from inside the TUI rather than through a callback
		// here; NoYank and NoRename are what turn them off (TestDetail_NoYankRefusesAndWritesNothing
		// and TestRename_NoRenameRefusesAndSavesNothing hold the TUI to them).
		if opts.NoYank == "" {
			offers = append(offers, "y, which writes ~/.cortex/agentop-events")
		}
		if opts.NoRename == "" {
			offers = append(offers, "r, which writes ~/.cortex/session-metadata.json")
		}
		return written, offers
	}

	portableReq = portable.Request{On: true}
	written, offers := run(t)
	if len(written) > 0 {
		t.Errorf("`cortex --portable observe` wrote the decoy $HOME: %v", written)
	}
	if len(offers) > 0 {
		t.Errorf("`cortex --portable observe` leaves on: %v", offers)
	}

	portableReq = portable.Request{}
	if written, _ := run(t); len(written) == 0 {
		t.Error("control: with portable mode off, Save and Harvest wrote nothing to the decoy " +
			"$HOME, so the measurement above cannot see a write")
	}
}

// portableFingerprint is every path under root with its size, mode and content digest.
func portableFingerprint(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(root, func(path string, d iofs.DirEntry, err error) error {
		if err != nil {
			out[path] = "unreadable"
			return nil //nolint:nilerr // recorded, so it cannot hide a change
		}
		info, ierr := d.Info()
		if ierr != nil {
			out[path] = "unreadable"
			return nil //nolint:nilerr // recorded, so it cannot hide a change
		}
		sum := "unreadable"
		if info.Mode().IsRegular() {
			if b, rerr := os.ReadFile(path); rerr == nil {
				sum = fmt.Sprintf("%x", sha256.Sum256(b))
			}
		} else {
			sum = "not-regular"
		}
		out[path] = fmt.Sprintf("%d %s %s", info.Size(), info.Mode(), sum)
		return nil
	})
	return out
}

// TestPortableRM_RequiresAReadableDescriptor. os.Stat accepted an empty file or a
// directory named portable.json as proof of authorship, and this is the check between a
// $PWD-derived path and os.RemoveAll.
func TestPortableRM_RequiresAReadableDescriptor(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(path string) error
	}{
		{"an empty file", func(p string) error { return os.WriteFile(p, nil, 0o600) }},
		{"a directory", func(p string) error { return os.Mkdir(p, 0o700) }},
		{"not JSON", func(p string) error { return os.WriteFile(p, []byte("hello"), 0o600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := t.TempDir()
			t.Chdir(run)
			p := portable.PathsFor(filepath.Join(run, portable.DirName))
			if err := os.MkdirAll(p.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			keep := filepath.Join(p.Dir, "somebody-elses-file")
			if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := tc.make(p.Descriptor); err != nil {
				t.Fatal(err)
			}
			var out, errOut strings.Builder
			if code := runPortableRM([]string{"--yes"}, &out, &errOut); code != 1 {
				t.Errorf("exit %d, want 1\n%s%s", code, out.String(), errOut.String())
			}
			if _, err := os.Stat(keep); err != nil {
				t.Errorf("rm deleted a directory whose descriptor is %s: %v", tc.name, err)
			}
		})
	}
}

// TestPortableUpdate_YesIsNotForce. Everywhere else in portable mode --yes approves the
// directory listing; on update it meant --force, which also waives the 6-hour window.
func TestPortableUpdate_YesIsNotForce(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"--yes"}, {"-y"}, {"--yes=true"}, {"--to", "v1.2.3", "-yes"}} {
		var out, errOut strings.Builder
		if code := runPortableUpdate(args, &out, &errOut); code != 2 {
			t.Errorf("%v: exit %d, want 2 (a usage error)", args, code)
		}
		// The refusal's own words, not the usage text, which also mentions --force.
		if !strings.Contains(errOut.String(), "so it is spelled --force") {
			t.Errorf("%v: no refusal saying why --yes is not --force:\n%s", args, errOut.String())
		}
		if _, err := os.Stat(portable.DirName); err == nil {
			t.Fatalf("%v created %s before refusing", args, portable.DirName)
		}
	}
}

// TestPortableResolvePorts_AnUnreadableDescriptorIsNotNoInstance. No descriptor is "no
// instance yet" and the default block is right; one that exists and cannot be read may
// belong to a directory on a moved block, and the default block could be another
// portable Cortex's. Once resolved, the answer is kept: a later rewrite or corruption of
// the descriptor does not move the block under a running command.
func TestPortableResolvePorts_AnUnreadableDescriptorIsNotNoInstance(t *testing.T) {
	prev := portableResolved
	t.Cleanup(func() { portableResolved = prev })
	portableResolved = nil
	noCortexAnswers(t)
	run := t.TempDir()
	t.Chdir(run)
	// No instance here, and none running anywhere to discover (#2377): refused.
	if _, err := portableResolvePorts(true); !errors.Is(err, errNoPortableInstance) {
		t.Errorf("no directory at all: err = %v, want errNoPortableInstance", err)
	}
	p := portable.PathsFor(filepath.Join(run, portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := portableResolvePorts(true); !errors.Is(err, errNoPortableInstance) {
		t.Errorf("a directory with no descriptor: err = %v, want errNoPortableInstance", err)
	}
	d := portable.Descriptor{Dir: p.Dir, PortBase: 49200, Schema: portable.Schema}
	b, err := d.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := portableResolvePorts(true)
	if err != nil || got.Base != 49200 {
		t.Fatalf("a readable descriptor on 49200: %+v, %v", got, err)
	}
	portableResolved = &got
	// The descriptor goes bad AFTER the check: the resolved block stands.
	if err := os.WriteFile(p.Descriptor, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b := portablePorts().Base; b != 49200 {
		t.Errorf("portablePorts read the descriptor again after it was resolved: base %d, want 49200", b)
	}
	portableResolved = nil
	_, err = portableResolvePorts(true)
	if err == nil || !strings.Contains(err.Error(), p.Descriptor) {
		t.Errorf("an unreadable descriptor: err = %v, want one naming %s", err, p.Descriptor)
	}
	// The advice must be one that works: serve and rm both refuse such a directory, so
	// "start it again" was a dead end.
	if err != nil && (!strings.Contains(err.Error(), "move or remove") || strings.Contains(err.Error(), "to rewrite it")) {
		t.Errorf("the refusal does not say to move or remove the directory: %v", err)
	}
}

// TestPortableExplicitEndpoint: a command that names its endpoint needs no discovery, so
// the no-instance refusal does not apply to it.
func TestPortableExplicitEndpoint(t *testing.T) {
	for args, want := range map[string]bool{
		"--cortex-stats-url http://127.0.0.1:47902/ -- claude": true,
		"--cortex-stats-url=http://x/":                         true,
		"-endpoint http://127.0.0.1:47901/":                    true,
		"-- claude --endpoint x":                               false,
		"--print":                                              false,
		"--endpoint=http://127.0.0.1:12345 --endpoint=":        false,
		"--endpoint= --endpoint=http://127.0.0.1:12345":        true,
		"--endpoint=":                                          false,
		"--endpoint= ":                                         false,
		"--cortex-stats-url --print":                           false,
		"--endpoint":                                           false,
		"--help":                                               true,
		"-h":                                                   true,
	} {
		if got := portableExplicitEndpoint(strings.Fields(args)); got != want {
			t.Errorf("portableExplicitEndpoint(%q) = %v, want %v", args, got, want)
		}
	}
}

// TestPortableNeedsNoInstance: observe's args are read as its flag parser reads them.
// Parsing stops at the first positional argument, so an --endpoint or --kubernetes after
// one is not a flag, and the no-instance refusal applies. The last occurrence decides,
// `=false` is off, and help prints anywhere.
func TestPortableNeedsNoInstance(t *testing.T) {
	for args, want := range map[string]bool{
		"--endpoint=http://127.0.0.1:12345":             true,
		"--endpoint http://127.0.0.1:12345":             true,
		"unexpected --endpoint=http://127.0.0.1:12345":  false,
		"--endpoint=http://127.0.0.1:12345 unexpected":  true,
		"--endpoint=http://127.0.0.1:12345 --endpoint=": false,
		"--endpoint=":                     false,
		"--kubernetes":                    true,
		"-kubernetes":                     true,
		"--kubernetes=true":               true,
		"--kubernetes=false":              false,
		"--kubernetes --kubernetes=false": false,
		"--kubernetes=false --kubernetes": true,
		"unexpected --kubernetes":         false,
		"-- --kubernetes":                 false,
		"--prefs x":                       false,
		"":                                false,
		"-h":                              true,
		"--help":                          true,
	} {
		if got := portableNeedsNoInstance("observe", strings.Fields(args)); got != want {
			t.Errorf("portableNeedsNoInstance(observe, %q) = %v, want %v", args, got, want)
		}
	}
	// exec and env keep the token scan: exec refuses a positional argument before --.
	for args, want := range map[string]bool{
		"--cortex-stats-url http://127.0.0.1:47902/ -- claude": true,
		"-- claude --cortex-stats-url x":                       false,
		"--kubernetes -- claude":                               false,
	} {
		if got := portableNeedsNoInstance("exec", strings.Fields(args)); got != want {
			t.Errorf("portableNeedsNoInstance(exec, %q) = %v, want %v", args, got, want)
		}
	}
}

// TestPortableRM_RefusesASymlinkedDirectory: rm compares the directory it approved with
// the one it deletes, and a link at that path is not a directory it may delete.
func TestPortableRM_RefusesASymlinkedDirectory(t *testing.T) {
	run := t.TempDir()
	t.Chdir(run)
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(run, portable.DirName)); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	keep := filepath.Join(elsewhere, "keep")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if code := runPortableRM([]string{"--yes"}, &out, &errOut); code != 1 {
		t.Errorf("exit %d, want 1\n%s", code, errOut.String())
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("rm followed the link and deleted %s: %v", keep, err)
	}
}

// TestPortableRM_DeletesOnlyTheDirectoryItApproved. The descriptor is read, then the
// question waits; a rename of the approved directory and a new directory at the same path
// during that wait must not inherit the approval. RemoveAll would have deleted the new one.
func TestPortableRM_DeletesOnlyTheDirectoryItApproved(t *testing.T) {
	run := t.TempDir()
	t.Chdir(run)
	p := portable.PathsFor(filepath.Join(run, portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := portable.Descriptor{Dir: p.Dir, Schema: portable.Schema}.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
		t.Fatal(err)
	}
	prev := portableRMAsk
	t.Cleanup(func() { portableRMAsk = prev })
	portableRMAsk = func(io.Writer, io.Reader, string) (bool, bool) {
		// While the question waits: the approved directory moves away, another takes its path.
		if err := os.Rename(p.Dir, p.Dir+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(p.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.Dir, "somebody-elses"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return true, true
	}
	var out, errOut strings.Builder
	if code := runPortableRM(nil, &out, &errOut); code != 1 {
		t.Errorf("exit %d, want 1\n%s%s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(filepath.Join(p.Dir, "somebody-elses")); err != nil {
		t.Errorf("rm deleted the directory that took the approved one's path: %v", err)
	}
}

// TestPortableRM_RefusesWhileTheServerRuns. A running server writes session history back
// into the directory on its next request, leaving one with no descriptor that rm and the
// start both refuse. So rm refuses while cortex.pid names a live process -- checked before
// the question and again after it, since a server can start while the question waits --
// and deletes once that process is gone.
func TestPortableRM_RefusesWhileTheServerRuns(t *testing.T) {
	run := t.TempDir()
	t.Chdir(run)
	p := portable.PathsFor(filepath.Join(run, portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := portable.Descriptor{Dir: p.Dir, Schema: portable.Schema}.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
		t.Fatal(err)
	}
	server := os.Getpid() + 1
	writePID := func() {
		if err := os.WriteFile(p.PID, []byte(fmt.Sprintf("%d\n", server)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prevAlive, prevAsk := portableRMPIDAlive, portableRMAsk
	t.Cleanup(func() { portableRMPIDAlive, portableRMAsk = prevAlive, prevAsk })
	alive := true
	portableRMPIDAlive = func(pid int) bool { return pid == server && alive }

	writePID()
	// Refused BEFORE the question: nobody is asked to approve a delete that cannot happen.
	portableRMAsk = func(io.Writer, io.Reader, string) (bool, bool) {
		t.Error("rm asked to delete the directory of a running server")
		return true, true
	}
	var out, errOut strings.Builder
	if code := runPortableRM(nil, &out, &errOut); code != 1 {
		t.Errorf("rm while pid %d serves: exit %d, want 1\n%s%s", server, code, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "stop it first") || !strings.Contains(errOut.String(), p.PID) {
		t.Errorf("the refusal does not say to stop the server and name %s:\n%s", p.PID, errOut.String())
	}
	if _, err := os.Stat(p.Descriptor); err != nil {
		t.Fatalf("rm deleted the directory of a running server: %v", err)
	}

	// A server that starts while the question waits.
	if err := os.Remove(p.PID); err != nil {
		t.Fatal(err)
	}
	portableRMAsk = func(io.Writer, io.Reader, string) (bool, bool) {
		writePID()
		return true, true
	}
	out.Reset()
	errOut.Reset()
	if code := runPortableRM(nil, &out, &errOut); code != 1 {
		t.Errorf("rm with a server started during the question: exit %d, want 1\n%s%s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(p.Descriptor); err != nil {
		t.Fatalf("rm deleted the directory of a server that started during the question: %v", err)
	}

	// Once that process has exited, the pid file is a stale record and rm deletes.
	alive = false
	out.Reset()
	errOut.Reset()
	if code := runPortableRM([]string{"--yes"}, &out, &errOut); code != 0 {
		t.Errorf("rm after the server exited: exit %d, want 0\n%s%s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(p.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("rm after the server exited left %s: %v", p.Dir, err)
	}
}

// TestPortableObserveLocal_NoInstanceProbesNothing. When Main let `observe` through with
// no instance here (an explicit --endpoint), the viewer must not probe the default block on
// its own: another directory's portable Cortex may be serving there.
func TestPortableObserveLocal_NoInstanceProbesNothing(t *testing.T) {
	prev := portableResolved
	t.Cleanup(func() { portableResolved = prev })
	portableResolved = nil
	if got := portableObserveLocal(); got != "" {
		t.Errorf("with no resolved instance observe would probe %q", got)
	}
	ports := portable.PortsFrom(49200)
	portableResolved = &ports
	if got, want := portableObserveLocal(), "http://"+portable.Addr(49201)+"/"; got != want {
		t.Errorf("with an instance on 49200 observe probes %q, want %q", got, want)
	}
}

// TestPortableUpdate_RefusesASymlinkedRoot: the update stages its download inside the
// portable directory, so a .cortex-portable that links elsewhere -- even to a directory
// with a readable descriptor -- would put the tarball and the binary there.
func TestPortableUpdate_RefusesASymlinkedRoot(t *testing.T) {
	run := t.TempDir()
	t.Chdir(run)
	elsewhere := t.TempDir()
	b, err := portable.Descriptor{Dir: elsewhere, Schema: portable.Schema}.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, portable.DescriptorFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(run, portable.DirName)); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	created, err := portableUpdateDir(portable.PathsFor(filepath.Join(run, portable.DirName)))
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("a symlinked root: created=%v err=%v, want a refusal naming the link", created, err)
	}
}

// noCortexAnswers stands in for a machine where no Cortex runs, for a test that must not
// discover the one that happens to run on the developer's own machine.
func noCortexAnswers(t *testing.T) {
	t.Helper()
	prev, prevB, prevO := portableProbe, portableBorrowed, portableOwned
	t.Cleanup(func() { portableProbe, portableBorrowed, portableOwned = prev, prevB, prevO })
	portableOwned = func(string) error { return nil }
	portableProbe = func(string) (*config.Config, bool) { return nil, false }
	portableBorrowed = ""
}

// cortexAnswersOn stands in for a machine where a Cortex answers /config at the given
// stats ports only, with caDir as its tls_bridge.ca_dir.
func cortexAnswersOn(t *testing.T, caDir string, stats ...int) {
	t.Helper()
	noCortexAnswers(t)
	portableProbe = func(u string) (*config.Config, bool) {
		for _, p := range stats {
			if u == "http://"+portable.Addr(p)+"/" {
				return &config.Config{TLSBridge: &config.TLSBridgeConfig{Mode: "enabled", CADir: caDir}}, true
			}
		}
		return nil, false
	}
}

// TestPortableResolvePorts_DiscoversARunningCortex is #2377: a directory where no portable
// Cortex was started uses one running elsewhere, a portable one on the default block
// first, then an installed one, and says which. A descriptor here still wins.
func TestPortableResolvePorts_DiscoversARunningCortex(t *testing.T) {
	prev := portableResolved
	t.Cleanup(func() { portableResolved = prev })
	t.Setenv("HOME", t.TempDir()) // no ~/.cortex/config.yaml: the install defaults
	def := portable.DefaultPorts()

	t.Run("a portable Cortex on the default block", func(t *testing.T) {
		portableResolved = nil
		cortexAnswersOn(t, "/work/a/.cortex-portable/ca", def.Stats, 47602)
		t.Chdir(t.TempDir())
		got, err := portableResolvePorts(true)
		if err != nil || got != def {
			t.Fatalf("portableResolvePorts = %+v, %v; want the default block", got, err)
		}
		if !strings.Contains(portableBorrowed, portable.Addr(def.Stats)) ||
			!strings.Contains(portableBorrowed, "/work/a/.cortex-portable") {
			t.Errorf("the note does not say which Cortex and where its files are: %q", portableBorrowed)
		}
		if strings.Contains(portableBorrowed, "installed") {
			t.Error("a portable Cortex was taken for an installed one")
		}
		// observe reads the same answer: the discovered Cortex's session API.
		portableResolved = &got
		if want := "http://" + portable.Addr(def.SessionAPI) + "/"; portableObserveLocal() != want {
			t.Errorf("observe would read %q, want %q", portableObserveLocal(), want)
		}
	})
	t.Run("only an installed Cortex", func(t *testing.T) {
		portableResolved = nil
		cortexAnswersOn(t, "/home/u/.cortex/ca", 47602)
		t.Chdir(t.TempDir())
		got, err := portableResolvePorts(true)
		if err != nil || got.Stats != 47602 || got.SessionAPI != 47601 || got.Forward != 47600 {
			t.Fatalf("portableResolvePorts = %+v, %v; want the installed ports", got, err)
		}
		if !strings.Contains(portableBorrowed, "installed Cortex") || !strings.Contains(portableBorrowed, "/home/u/.cortex") {
			t.Errorf("not reported as the installed Cortex: %q", portableBorrowed)
		}
		portableResolved = &got
		if want := "http://" + portable.Addr(47601) + "/"; portableObserveLocal() != want {
			t.Errorf("observe would read %q, want the installed session API %q", portableObserveLocal(), want)
		}
	})
	t.Run("a descriptor here wins, and nothing is probed", func(t *testing.T) {
		portableResolved = nil
		noCortexAnswers(t)
		portableProbe = func(string) (*config.Config, bool) {
			t.Error("probed for a Cortex elsewhere although this directory has its own")
			return nil, false
		}
		run := t.TempDir()
		t.Chdir(run)
		p := portable.PathsFor(filepath.Join(run, portable.DirName))
		if err := os.MkdirAll(p.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		b, _ := portable.Descriptor{Dir: p.Dir, PortBase: 49200, Schema: portable.Schema}.Marshal()
		if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := portableResolvePorts(true); err != nil || got.Base != 49200 {
			t.Fatalf("portableResolvePorts = %+v, %v; want this directory's block", got, err)
		}
	})
}

// A command that names its endpoint is not sent looking for a Cortex elsewhere: one found
// on another port would be mistaken for the one it named (an installed Cortex taken for
// the portable one at --cortex-stats-url, which then had its CA treated as an install's).
func TestPortableResolvePorts_AnExplicitEndpointDiscoversNothing(t *testing.T) {
	prev := portableResolved
	t.Cleanup(func() { portableResolved = prev })
	portableResolved = nil
	noCortexAnswers(t)
	portableProbe = func(string) (*config.Config, bool) {
		t.Error("probed for a Cortex although the command named its endpoint")
		return nil, false
	}
	t.Chdir(t.TempDir())
	if _, err := portableResolvePorts(false); !errors.Is(err, errNoPortableInstance) {
		t.Errorf("err = %v, want errNoPortableInstance for Main to let the named endpoint through", err)
	}
	if portableBorrowed != "" {
		t.Errorf("recorded a borrowed Cortex (%q) for a command that named its own", portableBorrowed)
	}
}

// clawgenti on #2378: loopback is shared by every user of the machine, so a Cortex that
// answers on the default block but is not this user's is not borrowed: whoever binds
// 47802 first would otherwise get the agent, credentials included. The refusal says why.
func TestPortableResolvePorts_ACortexOfAnotherUserIsNotBorrowed(t *testing.T) {
	prev := portableResolved
	t.Cleanup(func() { portableResolved = prev })
	portableResolved = nil
	t.Setenv("HOME", t.TempDir())
	cortexAnswersOn(t, "/work/a/.cortex-portable/ca", portable.DefaultPorts().Stats)
	portableOwned = func(string) error { return errors.New("the process listening is not one of this user's") }
	t.Chdir(t.TempDir())
	_, err := portableResolvePorts(true)
	if !errors.Is(err, errNoPortableInstance) || !strings.Contains(err.Error(), "not one of this user's") {
		t.Errorf("err = %v, want the other user's Cortex refused, saying why", err)
	}
	if portableBorrowed != "" {
		t.Errorf("borrowed it anyway: %q", portableBorrowed)
	}
}

// CodeRabbit on #2378: an installed Cortex found by discovery is used on the ports its
// running /config reports, not on defaults when ~/.cortex/config.yaml does not say.
func TestPortableResolvePorts_AnInstalledCortexUsesItsRunningPorts(t *testing.T) {
	prev := portableResolved
	t.Cleanup(func() { portableResolved = prev })
	portableResolved = nil
	t.Setenv("HOME", t.TempDir())
	noCortexAnswers(t)
	portableProbe = func(u string) (*config.Config, bool) {
		if u != "http://"+portable.Addr(47602)+"/" {
			return nil, false
		}
		return &config.Config{
			Listener:  config.ListenerConfig{ForwardProxyAddr: "127.0.0.1:49000", SessionAPIAddr: "127.0.0.1:49001"},
			TLSBridge: &config.TLSBridgeConfig{Mode: "enabled", CADir: "/home/u/.cortex/ca"},
		}, true
	}
	t.Chdir(t.TempDir())
	prevInstall := portableBorrowedInstall
	t.Cleanup(func() { portableBorrowedInstall = prevInstall })
	portableBorrowedInstall = false
	got, err := portableResolvePorts(true)
	if err != nil || got.SessionAPI != 49001 || got.Forward != 49000 || got.Stats != 47602 {
		t.Errorf("portableResolvePorts = %+v, %v; want the running Cortex's own ports", got, err)
	}
	// An error about this Cortex must say it is an installed one, used in place of a
	// portable one (#2463).
	if !portableBorrowedInstall {
		t.Error("a fallback to an installed Cortex was not recorded")
	}
}

// A portable Cortex found on the default ports is the one meant, not a fallback.
func TestPortableResolvePorts_APortableCortexElsewhereIsNotAnInstall(t *testing.T) {
	prev := portableResolved
	t.Cleanup(func() { portableResolved = prev })
	portableResolved = nil
	t.Setenv("HOME", t.TempDir())
	noCortexAnswers(t)
	portableProbe = func(u string) (*config.Config, bool) {
		return nil, u == "http://"+portable.Addr(portable.DefaultPorts().Stats)+"/"
	}
	t.Chdir(t.TempDir())
	prevInstall := portableBorrowedInstall
	t.Cleanup(func() { portableBorrowedInstall = prevInstall })
	portableBorrowedInstall = true
	got, err := portableResolvePorts(true)
	if err != nil || got.Stats != portable.DefaultPorts().Stats {
		t.Fatalf("portableResolvePorts = %+v, %v; want the portable Cortex on the default ports", got, err)
	}
	if portableBorrowedInstall {
		t.Error("a portable Cortex on the default ports was recorded as an installed one")
	}
}
