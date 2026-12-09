package cli

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/internal/testhome"
	"github.com/rossoctl/cortex/cmd/agentop/tui"
	"github.com/rossoctl/cortex/core/portable"
)

// usageText renders the root usage block the way --help does, so the assertions
// below read the same text a user does.
func usageText(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	fs := flag.NewFlagSet("agentop", flag.ContinueOnError)
	fs.SetOutput(&buf)
	// Mirror the flags runObserve registers, so PrintDefaults has something to
	// print and the block is shaped as it is in practice.
	fs.String("endpoint", "", "endpoint")
	writeRootUsage(fs)
	return buf.String()
}

// The viewer must be reachable by name as well as by a bare `cortex`, so someone
// reading --help can see what the no-argument form does.
func TestRootUsage_ListsObserveAndServe(t *testing.T) {
	out := usageText(t)
	for _, want := range []string{"cortex observe", "cortex serve"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage does not mention %q:\n%s", want, out)
		}
	}
	// The bare form is the first line: it is what a user gets by typing the
	// binary's name, so it should not be buried under the command list.
	if bare := strings.Index(out, "cortex  "); bare < 0 || bare > strings.Index(out, "cortex observe") {
		t.Errorf("the bare form should be listed before the named commands:\n%s", out)
	}
}

// A bare `cortex` opens the viewer and is NOT deprecated — that was the shape of
// bare `agentop`, which this replaced. A usage text still calling it deprecated
// would tell users to stop doing the thing the design now wants them to do.
func TestRootUsage_DoesNotDeprecateTheBareForm(t *testing.T) {
	out := usageText(t)
	// "cortex" was in this list before the commands moved to the top level: back then
	// the usage must not have pushed a reader towards `cortex agentop ...`. Now every
	// line of the usage is a cortex line, so that element contradicted the change it
	// was meant to guard. The deprecation guard is what this test is actually for.
	for _, stale := range []string{"deprecated", "future release"} {
		if strings.Contains(out, stale) {
			t.Errorf("usage still says %q:\n%s", stale, out)
		}
	}
}

// Every command main dispatches must appear in the usage, or the discovery problem
// this design fixes reappears for the next one added.
func TestRootUsage_ListsEveryCommand(t *testing.T) {
	out := usageText(t)
	for _, name := range append([]string{serveCmd}, dispatchableSubcommands...) {
		if !strings.Contains(out, "cortex "+name) {
			t.Errorf("usage omits the %q command:\n%s", name, out)
		}
	}
}

// The unknown-command error must name the same set main dispatches, so a typo gets
// a complete list rather than a stale one — serve included, since a user types it
// even though the host supplies it.
func TestUnknownCommandMessage_NamesEveryCommand(t *testing.T) {
	msg := unknownCommandMessage("bogus")
	if !strings.Contains(msg, `"bogus"`) {
		t.Errorf("message does not quote the input: %q", msg)
	}
	if !strings.HasPrefix(msg, proxyBinary+": ") {
		t.Errorf("message should be prefixed with the binary name: %q", msg)
	}
	for _, name := range append([]string{serveCmd}, dispatchableSubcommands...) {
		if !strings.Contains(msg, name) {
			t.Errorf("message omits %q: %q", name, msg)
		}
	}
}

// --help and --version must not carry the deprecation notice: --help is where the
// replacement is documented, so a warning above it pushes the answer further up
// the scrollback.
func TestWantsInfoFlagOnly(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"--help"}, true},
		{[]string{"-h"}, true},
		{[]string{"-help"}, true},
		{[]string{"--version"}, true},
		{[]string{"-version"}, true},
		{[]string{"--help", "--version"}, true},
		{nil, false},                                // bare agentop does warn
		{[]string{"--endpoint", "http://x"}, false}, // real work does warn
		{[]string{"--help", "--endpoint"}, false},   // mixed: opens the viewer
	} {
		if got := wantsInfoFlagOnly(tc.args); got != tc.want {
			t.Errorf("wantsInfoFlagOnly(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// --version describes the binary, not the viewer, so it is answered at the root
// and is not a flag on the subcommand. `agentop observe --version` is now the
// unknown flag it should be.
func TestIsVersionFlag(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"--version"}, true},
		{[]string{"-version"}, true},
		{nil, false},
		{[]string{"observe"}, false},
		// Exactly a version request, not merely containing one: printing a version
		// while silently discarding the rest would hide a confused invocation.
		{[]string{"--endpoint", "http://x", "--version"}, false},
		{[]string{"--version", "--endpoint"}, false},
	} {
		if got := isVersionFlag(tc.args); got != tc.want {
			t.Errorf("isVersionFlag(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// The root usage must document --version, since it is a root flag with no
// FlagSet entry to print it — removing it from the viewer's flag set took it out
// of PrintDefaults, so the usage text is now its only home.
func TestRootUsage_DocumentsVersion(t *testing.T) {
	out := usageText(t)
	if !strings.Contains(out, "--version") {
		t.Errorf("usage does not document --version:\n%s", out)
	}
	// And the flag list is labelled as the viewer's, not the binary's, so a
	// reader does not expect --version to appear among them.
	if !strings.Contains(out, "cortex observe") || !strings.Contains(out, "Viewer flags") {
		t.Errorf("usage does not scope the flag list to the viewer:\n%s", out)
	}
}

// TestObserveFlags_DocumentThePrefsFile renders the flag set runObserve actually
// builds, rather than usageText's hand-mirrored copy — the point is to catch the
// real flag drifting, which a mirror cannot do.
//
// Also asserts the value renders as "string": flag.PrintDefaults reads the first
// backquoted word in a usage string as the value's NAME, so a stray `agentop service`
// in the description silently rendered the flag as "-prefs agentop service".
func TestObserveFlags_DocumentThePrefsFile(t *testing.T) {
	// runObserve's flag set is built inline and it opens the TUI, so it cannot be
	// rendered directly here without extracting a helper this PR has no other reason
	// to add. `--help` on the real binary is the honest substitute: it exercises the
	// registration exactly as a user meets it.
	out := runObserveHelp(t)

	if !strings.Contains(out, "-prefs string") {
		t.Errorf("--prefs is missing or mis-rendered:\n%s", out)
	}
	if !strings.Contains(out, "agentop-config.yaml") {
		t.Errorf("--prefs does not name the default file:\n%s", out)
	}
	// The whole reason the flag is not called --config. Matched as a flag-list entry
	// ("  -config") rather than as a bare substring, because --prefs's own description
	// mentions --config in order to point at the proxy config.
	if strings.Contains(out, "  -config") {
		t.Errorf("the viewer grew a -config flag; --config already means the proxy config "+
			"on 'agentop service' and 'agentop configure claude-code':\n%s", out)
	}
}

// runObserveHelp runs `agentop observe --help` in a subprocess and returns its
// output. A subprocess because the flag set is ExitOnError, so -h exits the
// process — which is fine for a child and fatal for a test binary.
func runObserveHelp(t *testing.T) string {
	t.Helper()
	out, err := runAgentopChild(t, "observe", "--help")
	// -h exits 0 through ExitOnError, but the test binary wrapping it may report
	// otherwise; the output is what matters.
	if len(out) == 0 && err != nil {
		t.Fatalf("child produced no output: %v", err)
	}
	return out
}

// --skip-claude-metadata must default to false, so a bare `agentop observe` names its
// sessions with no flag at all.
//
// Read off registerObserveFlags rather than a flag set of this test's own, for the reason
// TestKubernetesFlag_DefaultsToFalse spells out: declaring the flag here with a default of
// this test's choosing would assert that false equals false, and go on passing with
// production flipped to true — the one thing this test exists to catch.
func TestSkipClaudeMetadataFlag_DefaultsToFalse(t *testing.T) {
	fs := flag.NewFlagSet("agentop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := registerObserveFlags(fs)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if *f.skipClaudeMetadata {
		t.Error("--skip-claude-metadata must default to false, so `agentop observe` names sessions without a flag")
	}
	// The flag package's own record of the default, which is what --help prints.
	if got := fs.Lookup("skip-claude-metadata").DefValue; got != "false" {
		t.Errorf("registered default = %q, want \"false\"", got)
	}
}

// The background harvester writes the metadata file and returns the merged map, saying nothing
// on the way through.
//
// The silence matters more now than it did: the harvest runs while the viewer is up, so anything
// printed from it would land on the alt screen and corrupt the frame. Only failures knowable
// BEFORE the TUI starts get a word, and claudeHarvester checks those itself.
func TestClaudeHarvester_WritesTheFileQuietly(t *testing.T) {
	home := prefsHome(t)
	cfg := filepath.Join(t.TempDir(), "claude")
	writeSessionTranscript(t, filepath.Join(cfg, "projects", "-p"), "s1.jsonl",
		`{"type":"ai-title","aiTitle":"named by the harvest"}`)
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)

	var warn bytes.Buffer
	h := claudeHarvester(&warn)
	if h == nil {
		t.Fatal("claudeHarvester returned nil on a healthy tree")
	}
	if warn.Len() != 0 {
		t.Errorf("claudeHarvester complained before running: %q", warn.String())
	}

	meta, err := h()
	if err != nil {
		t.Fatal(err)
	}
	// The map it RETURNS is what names sessions in the running viewer, so the title has to be
	// in there and not only in the file.
	if meta["s1"].Title != "named by the harvest" {
		t.Errorf("returned title = %q, want %q", meta["s1"].Title, "named by the harvest")
	}
	if got := readMetadataFile(t, filepath.Join(home, tui.SessionMetadataRel)); got["s1"].Title != "named by the harvest" {
		t.Errorf("file title = %q, want %q", got["s1"].Title, "named by the harvest")
	}
}

// An incremental pass still returns every title, not just the ones it re-read.
//
// The harvest parses only changed transcripts, so its own result map is nearly empty on a warm
// tree — returning that would have blanked the TITLE column for every session it skipped, which
// is most of them. It returns the merged file instead. This is the regression that would have
// made the whole async change look like it broke titles.
func TestClaudeHarvester_ReturnsEveryTitleNotJustTheReparsedOnes(t *testing.T) {
	prefsHome(t)
	cfg := filepath.Join(t.TempDir(), "claude")
	proj := filepath.Join(cfg, "projects", "-p")
	writeSessionTranscript(t, proj, "old.jsonl", `{"type":"ai-title","aiTitle":"harvested earlier"}`)
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)

	// First pass records it.
	if _, err := claudeHarvester(io.Discard)(); err != nil {
		t.Fatal(err)
	}
	// Second pass skips it as unchanged, and must still name it.
	meta, err := claudeHarvester(io.Discard)()
	if err != nil {
		t.Fatal(err)
	}
	if meta["old"].Title != "harvested earlier" {
		t.Errorf("a skipped session lost its title: got %q", meta["old"].Title)
	}
}

// A harvest that cannot work must not stop the viewer: no panic, no exit, and an empty result
// rather than a refusal.
//
// The viewer is the tool you reach for when everything else is broken, so a missing ~/.claude
// costs a TITLE column and nothing more.
func TestClaudeHarvester_SurvivesAnUnreadableConfigDir(t *testing.T) {
	prefsHome(t)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "nonexistent"))

	var warn bytes.Buffer
	h := claudeHarvester(&warn)
	if h == nil {
		t.Fatal("a missing config dir must not disable the harvest outright")
	}
	if _, err := h(); err != nil {
		t.Errorf("a missing config dir was reported as an error: %v", err)
	}
	// Not worth a word: a machine that has never run Claude Code legitimately has none.
	if warn.Len() != 0 {
		t.Errorf("a missing config dir was reported as a problem: %q", warn.String())
	}
}

// A file that does not parse no longer disables the harvest: Harvest rebuilds it, and the
// titles arrive on their own.
//
// This is the reported bug at the level the user sees it. The pre-flight used to return nil
// here, so `agentop observe` showed no titles at all for the whole run, and every later launch
// read the same bad file — the state never cleared itself without a hand-run subcommand.
func TestClaudeHarvester_CorruptFileIsRebuiltNotFatal(t *testing.T) {
	home := prefsHome(t)
	cfg := filepath.Join(t.TempDir(), "claude")
	writeSessionTranscript(t, filepath.Join(cfg, "projects", "-p"), "s1.jsonl",
		`{"type":"ai-title","aiTitle":"t"}`)
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)

	path := filepath.Join(home, tui.SessionMetadataRel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	var warn bytes.Buffer
	h := claudeHarvester(&warn)
	if h == nil {
		t.Fatal("a file that does not parse must not disable the harvest: Harvest rebuilds it")
	}
	// Asserted through the harvester rather than the file, because a harvester that runs but
	// yields nothing would leave the TITLE column exactly as empty as no harvester at all.
	got, err := h()
	if err != nil {
		t.Fatalf("harvest: %v", err)
	}
	if got["s1"].Title != "t" {
		t.Errorf("Title = %q, want %q: the rebuild did not reach the transcripts", got["s1"].Title, "t")
	}
}

// A file that cannot be READ still disables the harvest, and still names a repair. Harvest
// refuses that one — a permission failure says nothing about the contents — so the pre-flight
// is the only place it can be said before the alt screen goes up.
func TestClaudeHarvester_UnreadableFileNamesTheRepair(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the mode bits this test relies on")
	}
	home := prefsHome(t)
	cfg := filepath.Join(t.TempDir(), "claude")
	writeSessionTranscript(t, filepath.Join(cfg, "projects", "-p"), "s1.jsonl",
		`{"type":"ai-title","aiTitle":"t"}`)
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)

	path := filepath.Join(home, tui.SessionMetadataRel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"old":{"title":"keep me"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	var warn bytes.Buffer
	if h := claudeHarvester(&warn); h != nil {
		t.Error("an unreadable file must disable the harvest, not be rebuilt over")
	}
	got := warn.String()
	if !strings.Contains(got, "mv ") {
		t.Errorf("the warning does not name the repair:\n%s", got)
	}
	// The command it names must be runnable as printed, on its own line.
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "mv ") && !strings.HasPrefix(strings.TrimSpace(line), "mv ") {
			t.Errorf("the repair command is not on a line of its own: %q", line)
		}
	}
}

// An oversized-but-valid file also disables the harvest — Harvest refuses it, so running the
// harvester anyway would fail on every launch with nothing said before the alt screen. The
// remedy printed must be its own, not the permission advice: this file is readable and intact.
func TestClaudeHarvester_OversizedFileNamesItsOwnRepair(t *testing.T) {
	home := prefsHome(t)
	cfg := filepath.Join(t.TempDir(), "claude")
	writeSessionTranscript(t, filepath.Join(cfg, "projects", "-p"), "s1.jsonl",
		`{"type":"ai-title","aiTitle":"t"}`)
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)

	path := filepath.Join(home, tui.SessionMetadataRel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, oversizedMetadata(t), 0o600); err != nil {
		t.Fatal(err)
	}

	var warn bytes.Buffer
	if h := claudeHarvester(&warn); h != nil {
		t.Error("a file Harvest refuses must disable the harvest rather than fail every launch")
	}
	got := warn.String()
	if !strings.Contains(got, "too large") {
		t.Errorf("the warning does not say what is wrong:\n%s", got)
	}
	if strings.Contains(got, "permission") {
		t.Errorf("the warning gives the permission remedy for an intact file:\n%s", got)
	}
	if !strings.Contains(got, "mv ") {
		t.Errorf("the warning does not name the repair:\n%s", got)
	}
}

// `agentop observe` wires the harvest to the flag: on by default, off with
// --skip-claude-metadata.
//
// Asserted through observeHarvester, the function runObserve actually calls, rather than by watching
// a child process write a file. That used to work, when the harvest blocked startup. It cannot
// now: the harvest is a tea.Cmd, so it runs on bubbletea's goroutine after the program starts,
// and a headless child dies on "could not open a new TTY" before the scan finishes. Waiting on a
// race in a subprocess would be a flaky test of the wrong thing; the decision this test exists
// to pin is whether a harvester is HANDED OVER, and that is synchronous and local.
//
// The harvester's own behaviour is covered by the TestClaudeHarvester_* tests above, and that
// the TUI runs what it is handed by TestHarvestedMsg_* in the tui package.
func TestObserve_WiresTheHarvestToTheFlag(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		wantHarvest bool
	}{
		{"implicit by default", nil, true},
		{"suppressed by the flag", []string{"--skip-claude-metadata"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefsHome(t)
			cfg := filepath.Join(t.TempDir(), "claude")
			writeSessionTranscript(t, filepath.Join(cfg, "projects", "-p"), "s1.jsonl",
				`{"type":"ai-title","aiTitle":"from the observe path"}`)
			t.Setenv("CLAUDE_CONFIG_DIR", cfg)

			fs := flag.NewFlagSet("agentop", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			f := registerObserveFlags(fs)
			if err := fs.Parse(tc.args); err != nil {
				t.Fatal(err)
			}

			// The SAME function runObserve calls, not a copy of its condition: a test that
			// restated the `if` passed with the real wiring deleted.
			h := observeHarvester(f, io.Discard)

			if tc.wantHarvest {
				if h == nil {
					t.Fatal("observe handed the viewer no harvester, so sessions would never be named")
				}
				// And what it hands over really does name sessions.
				meta, err := h()
				if err != nil {
					t.Fatal(err)
				}
				if meta["s1"].Title != "from the observe path" {
					t.Errorf("title = %q, want %q", meta["s1"].Title, "from the observe path")
				}
				return
			}
			if h != nil {
				t.Error("--skip-claude-metadata still handed over a harvester")
			}
		})
	}
}

// childSentinel marks a re-exec of this test binary that should behave as agentop instead of
// running tests, and childArgs carries the argv to hand it.
//
// ONE sentinel for every subprocess test here, checked in one place. There used to be two at
// different layers — runObserveHelp's own, read inside the test, and this one, read in
// TestMain — and TestMain runs BEFORE any test-name filtering, so whichever is checked there
// wins for every test in the package. Two of them is a trap: the outer one silently decides
// what the inner one was trying to control.
const (
	childSentinel = "AGENTOP_TEST_CHILD"
	childArgs     = "AGENTOP_TEST_CHILD_ARGS"
	// childEcho makes the child print the argv it decoded and exit, instead of being agentop.
	//
	// Exists so the argv encoding can be tested across the REAL process boundary. Asserting
	// strings.Split(strings.Join(x)) in-process is a property of the standard library and holds
	// with runAgentopChild and TestMain both deleted, which is what the review caught.
	childEcho = "AGENTOP_TEST_CHILD_ECHO"
	// echoSep delimits the echoed argv. A record separator, distinct from argSep, so a round trip
	// cannot pass by accident just because both sides split on the same byte.
	echoSep = "\x1e"
	// childArgv0 makes this binary print the argv[0] it was started with and exit, so a
	// test can use it as a compiled argv probe without a go build.
	childArgv0 = "AGENTOP_TEST_ARGV0"
)

// argSep separates argv entries in childArgs.
//
// A unit separator (0x1F), not a space: splitting on whitespace could not carry an argument
// that CONTAINS one — a --prefs path with a space in it, say — and would have silently torn it
// into two. Nothing here passes such an argument today, which is exactly why the limit was
// worth removing rather than documenting.
//
// Not NUL, which would be the obvious choice and is rejected outright: exec refuses an
// environment variable containing one ("environment variable contains NUL"). 0x1F is legal in
// an env var, is what it means, and cannot appear in a flag or path anyone would type.
const argSep = "\x1f"

// runAgentopChild re-execs this test binary as agentop with the given argv, returning its combined
// output.
//
// The child runs no tests: TestMain hands control to main() before the test framework starts,
// so no -test.run filter is passed. Passing one would be inert — and looked meaningful, which
// is worse.
//
// Takes no extra environment: callers that need one set it with t.Setenv, which the child
// inherits through os.Environ() below. An extraEnv parameter existed and every caller passed nil.
func runAgentopChild(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		childSentinel+"=1",
		childArgs+"="+strings.Join(args, argSep),
	)
	// Not every argv exits on its own: one that reaches tui.Run opens the terminal. In
	// a session of its own the child has no controlling terminal, so that open fails
	// and the child exits.
	cmd.SysProcAttr = sessionAttr()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestMain lets runAgentopChild re-enter this binary as agentop.
//
// Keyed on an env var rather than on an argument, so the child's argv is agentop's own and
// carries no test-framework flags.
func TestMain(m *testing.M) {
	if os.Getenv(childArgv0) == "1" {
		fmt.Printf("argv0=%s\n", os.Args[0])
		return
	}
	if os.Getenv(childSentinel) == "1" {
		argv := []string{"agentop"}
		if raw := os.Getenv(childArgs); raw != "" {
			argv = append(argv, strings.Split(raw, argSep)...)
		}
		os.Args = argv
		// Echo mode: report what the decode produced and stop. Checked BEFORE Main so the
		// argv under test is the one agentop would have received, not one Main has consumed.
		if os.Getenv(childEcho) == "1" {
			fmt.Print(strings.Join(os.Args[1:], echoSep))
			return
		}
		// os.Exit, so the child's status is the exit code Main returns — what the
		// standalone binary's own main does, and what the callers here assert on.
		os.Exit(Main(os.Args[:1], os.Args[1:]))
	}
	// Poll a stub's health 10 times as often. A test that calls readyOnFirstAnswer
	// takes the first answer; the rest keep real windows, because a shorter window
	// made tests fail on a loaded machine, where a stub can need more than 1s to
	// answer or to exit.
	//
	// Tests set package variables like this one, so tests in this package run
	// sequentially: none calls t.Parallel.
	healthPollDivisor = 10
	// The home directory is a temporary one for the whole run, so no test can read or write
	// the real profile, even one that sets no home of its own (see testhome). The children
	// above inherit it.
	cleanup := testhome.Isolate()
	// And no exported CORTEX_PORTABLE: it turns portable mode on for every command, so a
	// developer's own `export CORTEX_PORTABLE=true` would fail tests that are about an
	// install. A test that wants it sets it itself. The children above inherit this too.
	_ = os.Unsetenv(portable.EnvVar)
	// No wired-agents note on stop and uninstall: it probes the real agents. A test
	// that wants the note sets serviceWiredNote itself.
	serviceWiredNote = func(string) string { return "" }
	code := m.Run()
	cleanup()
	removeStubCache()
	os.Exit(code)
}

// The child argv round-trips an argument containing a space, ACROSS the process boundary.
//
// The scheme this replaced joined on spaces and split with strings.Fields, so a --prefs path with
// a space in it arrived as two arguments and the flag took the first half.
//
// Driven through a real child, because the obvious in-process version — asserting
// strings.Split(strings.Join(x, argSep), argSep) == x — is a property of the standard library and
// passes with runAgentopChild and TestMain both deleted. That was the earlier version of this test
// and it pinned nothing; the review was right about it. This one fails if either side of the
// encoding breaks.
//
// Also not driven through agentop's own behaviour: a torn --prefs is observably silent, since
// `observe` ignores stray positionals and an unreadable prefs path degrades to defaults by design.
// The child echoes its decoded argv instead.
func TestChildArgs_RoundTripsAnArgumentWithASpace(t *testing.T) {
	t.Setenv(childEcho, "1")
	want := []string{"observe", "--prefs", "/tmp/a directory with spaces/agentop-config.yaml"}

	out, err := runAgentopChild(t, want...)
	if err != nil {
		t.Fatalf("child failed: %v\noutput:\n%s", err, out)
	}

	got := strings.Split(out, echoSep)
	if len(got) != len(want) {
		t.Fatalf("child decoded %d args, want %d: %q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("arg %d = %q, want %q", i, got[i], want[i])
		}
	}
	// And the separator has to be legal in an environment variable, which NUL is not: exec
	// rejects it outright ("environment variable contains NUL"). A real constraint on the
	// constant, worth keeping whatever shape the rest of this test takes.
	if strings.Contains(argSep, "\x00") {
		t.Error("argSep contains NUL, which exec rejects outright")
	}
}
