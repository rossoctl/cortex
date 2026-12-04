package main

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/portable"
)

// The off-is-unchanged suite. Requirement 2 of Phase 3 of #2304 ranks ABOVE feature
// completeness: nothing that works today may change when portable mode is off. These
// tests are how that is held, rather than by review.
//
// Each one asserts EQUALITY against a recorded value, not a property. A property test
// ("the config still parses", "the plan still has listeners") passes through most of the
// ways this could go wrong.

// --local's GENERATED CONFIG is already held byte-for-byte by
// TestLocalConfig_WriteConfigGolden in local_golden_test.go, against
// testdata/local-config.yaml.golden recorded at a base commit, and its rendered /config
// by TestLocalConfig_ConfigDocGolden. Portable mode adds a SECOND config template
// (core/portable.ConfigYAML) and those two tests are what prove it did not edit the
// first, so there is deliberately no third golden here: one more copy of the same
// assertion is one more thing to regenerate, and the existing pair already fails on any
// change to builtinConfigYAML.

// TestPortableOff_ListenerPlanIsUnchanged. Portable mode changed the ARGUMENT main
// passes to config.ListenerPlan, from localInstall to noRedirectInFront(). This asserts
// that with portable mode off the two are the same value, for both values of
// localInstall -- which is the whole content of "nothing changed" at that call site.
func TestPortableOff_ListenerPlanIsUnchanged(t *testing.T) {
	prevLocal, prevPortable := localInstall, portableMode
	t.Cleanup(func() { localInstall, portableMode = prevLocal, prevPortable })

	portableMode = false
	for _, local := range []bool{false, true} {
		localInstall = local
		if got := noRedirectInFront(); got != local {
			t.Errorf("with portable mode off and localInstall=%v, noRedirectInFront() = %v; it "+
				"must BE localInstall, or the listener plan of every install changed", local, got)
		}
	}

	// And the companion, so the argument cannot be dropped without a failure: in portable
	// mode it is true even though localInstall is false, and that is what keeps
	// transparent_proxy_addr from being bound.
	localInstall, portableMode = false, true
	if !noRedirectInFront() {
		t.Error("in portable mode noRedirectInFront() is false: the forward-role preset refills an " +
			"empty transparent_proxy_addr with \":8082\" on every interface, so a portable run would " +
			"bind a listener on every interface that nothing redirects to")
	}
}

// TestPortableOff_TransparentListenerPlanning drives config.ListenerPlan itself, so the
// test does not merely restate noRedirectInFront's definition.
//
// The companion assertion is the point: it checks that the FALSE case WOULD plan the
// extra listener. Without it the test would still pass if ListenerPlan stopped planning a
// transparent listener altogether, and then nothing here would notice.
func TestPortableOff_TransparentListenerPlanning(t *testing.T) {
	cfg, err := config.Parse([]byte("mode: proxy-sidecar\n" +
		"listener:\n  roles: [forward]\n  bind_loopback_only: true\n" +
		"  forward_proxy_addr: 127.0.0.1:47800\n  session_api_addr: 127.0.0.1:47801\n" +
		"  transparent_proxy_addr: 127.0.0.1:47803\n  health_addr: 127.0.0.1:47804\n" +
		"stats:\n  address: 127.0.0.1:47802\n"))
	if err != nil {
		t.Fatalf("parsing the fixture: %v", err)
	}
	names := func(local bool) []string {
		plan, perr := config.ListenerPlan(cfg, local)
		if perr != nil {
			t.Fatalf("ListenerPlan(local=%v): %v", local, perr)
		}
		var out []string
		for _, l := range plan {
			out = append(out, l.Name)
		}
		return out
	}
	withRedirect, without := names(false), names(true)
	if len(withRedirect) != len(without)+1 {
		t.Fatalf("ListenerPlan(false) planned %v and ListenerPlan(true) planned %v: the first must "+
			"plan exactly one listener more. If it does not, this config no longer exercises the "+
			"transparent listener and the assertion below proves nothing", withRedirect, without)
	}
	for _, n := range without {
		if n == "transparent-proxy" {
			t.Error("the transparent listener is planned even with no redirect in front")
		}
	}
	found := false
	for _, n := range withRedirect {
		found = found || n == "transparent-proxy"
	}
	if !found {
		t.Error("ListenerPlan(local=false) does not plan a transparent listener, so the pinned " +
			"address in the portable config is guarding nothing and this test has rotted")
	}
}

// TestPortableOff_DefaultPathsAreUnchanged. Every path an installed Cortex derives,
// against its recorded shape, with no portable request anywhere in scope. Portable mode
// touches none of these functions; this is what says so.
func TestPortableOff_DefaultPathsAreUnchanged(t *testing.T) {
	prev := portableMode
	t.Cleanup(func() { portableMode = prev })
	portableMode = false

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows

	cortexDir, err := defaultCortexDir()
	if err != nil {
		t.Fatalf("defaultCortexDir: %v", err)
	}
	if want := filepath.Join(home, ".cortex"); cortexDir != want {
		t.Errorf("defaultCortexDir() = %q, want %q", cortexDir, want)
	}
	ledger, err := costLedgerDir(&config.Config{})
	if err != nil {
		t.Fatalf("costLedgerDir: %v", err)
	}
	if want := filepath.Join(cortexDir, "cost"); ledger != want {
		t.Errorf("costLedgerDir(no dir set) = %q, want %q", ledger, want)
	}
	arch, err := sessionArchiveDir(&config.Config{})
	if err != nil {
		t.Fatalf("sessionArchiveDir: %v", err)
	}
	if want := filepath.Join(cortexDir, "sessions"); arch != want {
		t.Errorf("sessionArchiveDir(no dir set) = %q, want %q", arch, want)
	}
	if !startedFromLocalInstall(filepath.Join(cortexDir, "config.yaml")) {
		t.Error("startedFromLocalInstall said no for a config inside ~/.cortex")
	}
	if startedFromLocalInstall(filepath.Join(t.TempDir(), "config.yaml")) {
		t.Error("startedFromLocalInstall said yes for a config outside ~/.cortex")
	}
	if on, _ := ledgerDefaultOn(&config.Config{}, filepath.Join(cortexDir, "config.yaml")); !on {
		t.Error("the cost ledger's default is off for a config inside ~/.cortex")
	}
	if on, _ := ledgerDefaultOn(&config.Config{}, filepath.Join(t.TempDir(), "config.yaml")); on {
		t.Error("the cost ledger's default is on for a config outside ~/.cortex")
	}
}

// TestPortableOff_ServeFlagSetStillParsesEveryReleasedCommandLine. Portable mode added
// three flags to serve's flag set. A flag set that stopped accepting a command line an
// installed service, a container or install.ps1 already uses would break installs that
// work today -- and the legacy flags-only start is "supported permanently and silently".
func TestPortableOff_ServeFlagSetStillParsesEveryReleasedCommandLine(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"--config", "/etc/authbridge/config.yaml"},
		{"-config", "/etc/authbridge/config.yaml"},
		{"--local"},
		{"--demo"},
		{"--local", "--write-config"},
		{"--local", "--ca-dir", "/x/ca"},
		{"--local", "--metrics-push", "off"},
		{"--supervise", "--config", "/x/config.yaml"},
		{"--version"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			// The same registrations serve makes, in the same order, on a ContinueOnError
			// set so a bad flag is an error rather than an os.Exit.
			fs := flag.NewFlagSet("cortex serve", flag.ContinueOnError)
			fs.SetOutput(&strings.Builder{})
			fs.String("config", "", "")
			fs.Bool("version", false, "")
			fs.Bool("local", false, "")
			fs.Bool("demo", false, "")
			fs.Bool("supervise", false, "")
			fs.Bool("write-config", false, "")
			fs.String("ca-dir", "", "")
			fs.String("metrics-push", "", "")
			fs.Bool(portable.FlagName, false, "")
			fs.Bool("yes", false, "")
			fs.Int("portable-port-base", portable.DefaultPortBase, "")
			if err := fs.Parse(args); err != nil {
				t.Fatalf("serve's flag set no longer parses %v: %v", args, err)
			}
			if fs.NArg() > 0 {
				t.Errorf("left %v unparsed", fs.Args())
			}
		})
	}
}

// TestPortableOff_NewFlagsAreRefusedWithoutPortable. The other half: --yes and
// --portable-port-base mean nothing on their own, and a flag that is silently ignored is
// a flag somebody will believe took effect.
//
// Driven through the real binary, because the refusal is a log.Fatal in serve and that is
// not reachable in-process.
func TestPortableOff_NewFlagsAreRefusedWithoutPortable(t *testing.T) {
	bin := buildCortexForTest(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--yes"}, "--yes only applies with --portable"},
		{[]string{"--portable-port-base", "50000"}, "--portable-port-base only applies with --portable"},
		// --local has no --yes of its own, and --write-config returns before any later check.
		{[]string{"--local", "--yes", "--write-config"}, "--yes only applies with --portable"},
		{[]string{"--local", "--portable-port-base", "47900", "--write-config"}, "--portable-port-base only applies with --portable"},
		// The default value, given explicitly, is still a flag that does nothing here.
		{[]string{"--portable-port-base", strconv.Itoa(portable.DefaultPortBase), "--config", "/x/y.yaml"}, "--portable-port-base only applies with --portable"},
		{[]string{"--portable", "--local"}, "mutually exclusive"},
		{[]string{"--portable", "--config", "/x/y.yaml"}, "mutually exclusive"},
		{[]string{"--portable", "--portable-port-base", "80"}, "needs root"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			// --local --write-config writes under $HOME when it is not refused.
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			out, code := runCortexForTest(t, bin, tc.args...)
			if code == 0 {
				t.Errorf("exit 0 for %v; want a refusal\n%s", tc.args, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("the refusal does not say %q:\n%s", tc.want, out)
			}
		})
	}
}

// TestPortable_EnvVarAloneIsEquivalentToTheFlag, driven through the real binary because
// the no-argument path is in cli.Main and the setup it reaches is in serve.
//
// A bare `cortex` with CORTEX_PORTABLE=true SERVES, as `cortex --portable` does. The
// first implementation kept the viewer here, reasoning that the variable requests
// portable mode and should not change which command runs. Running the quick start showed
// that to be wrong twice: the variable was then not equivalent to the flag, and in a pipe
// the no-argument path prints the root usage and exits 2 -- so the documented first
// command failed. The viewer is still `cortex --portable observe`.
func TestPortable_EnvVarAloneIsEquivalentToTheFlag(t *testing.T) {
	bin := buildCortexForTest(t)
	work := t.TempDir()
	home := t.TempDir()

	run := func(t *testing.T, env []string, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = work
		cmd.Stdin = strings.NewReader("n\n") // decline, so nothing is created
		cmd.Env = append(append(os.Environ(),
			"HOME="+home, "USERPROFILE="+home, "MOCA_EGRESS_CONTROL_SOCK="), env...)
		out, _ := cmd.CombinedOutput()
		return string(out)
	}

	withEnv := run(t, []string{portable.EnvVar + "=true"})
	if !strings.Contains(withEnv, "portable mode") {
		t.Errorf("a bare cortex with %s=true did not reach portable mode. The variable has to be "+
			"an equivalent way to request it, and in portable mode there is no service, so a "+
			"viewer here has nothing to show and no way to start what would fill it.\n%s",
			portable.EnvVar, withEnv)
	}
	// And it names the environment as what asked, not a flag nobody typed: handing serve
	// a synthetic "--portable" made the run report "--portable on the command line".
	if !strings.Contains(withEnv, portable.EnvVar+" in the environment") {
		t.Errorf("the run does not report %s as what requested portable mode:\n%s",
			portable.EnvVar, withEnv)
	}
	// Nothing was created: the answer was no.
	if _, err := os.Stat(filepath.Join(work, portable.DirName)); err == nil {
		t.Error("a declined run created the directory anyway")
	}

	// The off case, through the same path: no variable, no flag, and a non-terminal
	// stdin gets the root usage, exactly as today.
	without := run(t, []string{portable.EnvVar + "="})
	if strings.Contains(without, "portable mode") {
		t.Errorf("a bare cortex with no portable request reached portable mode:\n%s", without)
	}
	if !strings.Contains(without, "open the traffic viewer") {
		t.Errorf("a bare cortex with no portable request no longer prints the root usage, which "+
			"is what it does today in a pipe:\n%s", without)
	}

	// An unreadable value is refused rather than read as false: a typo that silently ran
	// the INSTALLING path is the surprise this mode exists to remove.
	bad := run(t, []string{portable.EnvVar + "=yes"})
	if !strings.Contains(bad, portable.EnvVar) || !strings.Contains(bad, "true/false") {
		t.Errorf("%s=yes was not refused with a message naming it:\n%s", portable.EnvVar, bad)
	}
}
