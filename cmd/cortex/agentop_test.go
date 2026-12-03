package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestRunAgentop_OnlyClaimsTheFirstArgument(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"the namespace", []string{"cortex", "agentop", "doctor"}, true},
		{"the namespace alone", []string{"cortex", "agentop"}, true},
		{"the proxy", []string{"cortex", "--config", "/etc/authbridge/config.yaml"}, false},
		{"no arguments", []string{"cortex"}, false},
		// A config file called "agentop" is a config file, not a subcommand. The
		// dispatch looks at os.Args[1] only, so a scan of the whole argv — the
		// obvious way to write this — cannot hijack it.
		{"a flag value that says agentop", []string{"cortex", "--config", "agentop"}, false},
		{"a flag that says agentop", []string{"cortex", "-agentop"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The predicate runAgentop itself calls, not a copy of its condition:
			// running runAgentop here would run the command. TestCortexAgentopRuns
			// below drives the whole path through a built binary.
			if got := isAgentopInvocation(tc.args); got != tc.want {
				t.Errorf("isAgentopInvocation(%q) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

// TestCortexAgentopRuns builds cortex and checks that the agentop commands are in it:
// that `cortex agentop --version` answers with cortex's own version, and that an
// unknown subcommand there reaches agentop's error rather than the proxy's flag set.
//
// A built binary, because the thing under test is the wiring in main: whether the
// dispatch happens before flag.Parse, and whether the version reaches the commands.
// Neither is observable from inside the test process, which has already parsed flags.
func TestCortexAgentopRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("no go toolchain: %v", err)
	}
	bin := t.TempDir() + "/cortex"
	build := exec.Command("go", "build", "-ldflags", "-X main.version=v9.9.9-test", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	t.Run("version comes from this binary", func(t *testing.T) {
		out, err := exec.Command(bin, "agentop", "--version").CombinedOutput()
		if err != nil {
			t.Fatalf("cortex agentop --version: %v\n%s", err, out)
		}
		// One version number for both halves is the point of the merge: a second
		// -X for the commands would be a second number that could drift.
		if !strings.Contains(string(out), "v9.9.9-test") {
			t.Errorf("want this build's version in the output:\n%s", out)
		}
	})

	t.Run("an unknown subcommand is agentop's error", func(t *testing.T) {
		cmd := exec.Command(bin, "agentop", "frobnicate")
		out, _ := cmd.CombinedOutput()
		if !strings.Contains(string(out), "unknown subcommand") {
			t.Errorf("want agentop's unknown-subcommand error, got:\n%s", out)
		}
		if code := cmd.ProcessState.ExitCode(); code != 2 {
			t.Errorf("exit code %d, want 2 — what agentop exits with, and what install.sh reads", code)
		}
	})

	t.Run("a subcommand's own flags are not the proxy's", func(t *testing.T) {
		// --config is a flag of BOTH halves, which is why the dispatch has to come
		// before flag.Parse. Reaching doctor's usage proves it did.
		out, err := exec.Command(bin, "agentop", "doctor", "--help").CombinedOutput()
		if err != nil {
			t.Fatalf("cortex agentop doctor --help: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "agentop doctor") {
			t.Errorf("want doctor's own usage, got:\n%s", out)
		}
	})

	t.Run("the proxy still parses its own flags", func(t *testing.T) {
		out, err := exec.Command(bin, "--version").CombinedOutput()
		if err != nil {
			t.Fatalf("cortex --version: %v\n%s", err, out)
		}
		if got := strings.TrimSpace(string(out)); !strings.HasPrefix(got, "cortex ") {
			t.Errorf("cortex --version printed %q, want the proxy's own version line", got)
		}
	})
}
