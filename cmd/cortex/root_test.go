package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestCortexRootCommandLine builds cortex and drives the four things a user meets
// first. A built binary, because what is under test is main's dispatch: whether the
// commands are reachable at the top level, and whether the proxy still is.
//
// Replaces agentop_test.go, which tested `cortex agentop <sub>`. No release contains
// that spelling, so it has no compatibility path and no test.
func TestCortexRootCommandLine(t *testing.T) {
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
	// A moca socket in the ambient environment would turn every bare run below into
	// a proxy start; clear it so the rows mean what they say.
	clean := append(os.Environ(), "MOCA_EGRESS_CONTROL_SOCK=")

	run := func(t *testing.T, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = clean
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}

	t.Run("version is the host's line", func(t *testing.T) {
		out, code := run(t, "--version")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		// install.sh, setup, update and the smoke tests read the last word of this
		// line and the " (cpex) " marker, so the shape is a contract.
		if !strings.HasPrefix(strings.TrimSpace(out), "cortex ") {
			t.Errorf("want a line starting %q, got %q", "cortex ", out)
		}
		if !strings.Contains(out, "v9.9.9-test") {
			t.Errorf("want this build's version:\n%s", out)
		}
	})

	t.Run("an unknown command exits 2 and lists the commands", func(t *testing.T) {
		out, code := run(t, "frobnicate")
		if code != 2 {
			t.Errorf("exit %d, want 2:\n%s", code, out)
		}
		for _, want := range []string{`unknown command "frobnicate"`, "serve", "doctor"} {
			if !strings.Contains(out, want) {
				t.Errorf("output omits %q:\n%s", want, out)
			}
		}
	})

	t.Run("a command is reachable at the top level", func(t *testing.T) {
		// doctor --help, because it answers without looking at the machine. Reaching
		// it at all proves the dispatch runs before the proxy's flag set, which would
		// otherwise claim --help.
		out, code := run(t, "doctor", "--help")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		if !strings.Contains(out, "doctor") {
			t.Errorf("want doctor's own usage:\n%s", out)
		}
	})

	t.Run("root help lists serve and every command", func(t *testing.T) {
		out, code := run(t, "--help")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		for _, want := range []string{"cortex serve", "cortex observe", "cortex doctor", "cortex import"} {
			if !strings.Contains(out, want) {
				t.Errorf("root usage omits %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "cortex agentop") {
			t.Errorf("root usage still says `cortex agentop`:\n%s", out)
		}
	})

	t.Run("the proxy is still reachable, both ways", func(t *testing.T) {
		// Neither form can start without a config, and that refusal is the proof
		// that the proxy ran rather than the viewer or the usage text.
		for _, args := range [][]string{{"serve"}, {"--config", "/nonexistent/cortex.yaml"}} {
			out, code := run(t, args...)
			if code == 0 {
				t.Errorf("%q succeeded with no usable config:\n%s", args, out)
			}
			if strings.Contains(out, "unknown command") {
				t.Errorf("%q did not reach the proxy:\n%s", args, out)
			}
		}
	})
}
