package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/internal/shimenv"
)

// TestMainClearsTheShimVariables is why shimenv.Clear exists, not a restatement of it.
//
// The shim marks the environment it execs cortex with, so that a "cortex" which is
// really another copy of the shim stops instead of exec'ing without bound. That mark
// must not outlive startup: `agentop exec -- claude` hands this process's environment
// to the agent, so an agent that went on to run `agentop doctor` would inherit the
// mark and be refused by the shim it reached — Cortex breaking the very agent it is
// watching.
//
// --version is the argv here because it is the one command that touches nothing: it
// prints and returns, so the test asserts on the clearing rather than on a side
// effect of whatever else ran.
func TestMainClearsTheShimVariables(t *testing.T) {
	t.Setenv(shimenv.Mark, shimenv.Marked)
	t.Setenv(shimenv.InvokedAs, "/somewhere/agentop")
	if code := Main([]string{"agentop"}, []string{"--version"}); code != 0 {
		t.Fatalf("Main --version returned %d, want 0", code)
	}
	for _, v := range []string{shimenv.Mark, shimenv.InvokedAs} {
		if got, ok := os.LookupEnv(v); ok {
			t.Errorf("%s is still set to %q after Main; `agentop exec` would pass it to the agent", v, got)
		}
	}
}

// TestMainTakesTheInvokedPathForRemedies pins what argvPrefix is for.
//
// setup ends a remedy on "re-run: <the command>" (setupEnv.rerun). Under the shim
// argv[0] is the cortex the shim resolved — deliberately, because that is what `ps`
// should show — so quoting argv[0] back would tell someone who typed `agentop setup`
// to run `…/cortex agentop setup`. shimenv.InvokedAs carries what they typed.
//
// Asserted on argvPrefix rather than on setup's output: running setup here would
// touch the machine, and the prefix is the whole of what the shim contributes.
func TestMainTakesTheInvokedPathForRemedies(t *testing.T) {
	const typed = "/opt/bin/agentop"
	t.Setenv(shimenv.Mark, shimenv.Marked)
	t.Setenv(shimenv.InvokedAs, typed)
	// The prefix cortex passes: its own path plus the namespace. Without InvokedAs
	// this is what a remedy would name.
	if code := Main([]string{"/usr/local/bin/cortex", "agentop"}, []string{"--version"}); code != 0 {
		t.Fatalf("Main --version returned %d, want 0", code)
	}
	if got := strings.Join(argvPrefix, " "); got != typed {
		t.Errorf("argvPrefix = %q, want %q — a remedy would name a command the user did not type", got, typed)
	}
}

// TestMainKeepsTheHostPrefixWithoutTheShim is the other half: reached as
// `cortex agentop`, with no shim involved, the prefix is the host's own words.
func TestMainKeepsTheHostPrefixWithoutTheShim(t *testing.T) {
	// Explicitly absent rather than merely unset in the parent, so the test states
	// the condition it depends on.
	t.Setenv(shimenv.Mark, "")
	os.Unsetenv(shimenv.Mark)
	t.Setenv(shimenv.InvokedAs, "")
	os.Unsetenv(shimenv.InvokedAs)

	want := []string{"/usr/local/bin/cortex", "agentop"}
	if code := Main(want, []string{"--version"}); code != 0 {
		t.Fatalf("Main --version returned %d, want 0", code)
	}
	if got := strings.Join(argvPrefix, " "); got != strings.Join(want, " ") {
		t.Errorf("argvPrefix = %q, want %q", got, strings.Join(want, " "))
	}
}

// TestBareCortexAgentopPrintsUsage: `cortex agentop` with nothing after it is a new
// spelling that has never opened the viewer, so it has nothing to keep working and no
// muscle memory to protect. It gets usage and exit 2.
//
// The bare `agentop` it would otherwise inherit prints "bare agentop will stop doing
// this in a future release" and opens a TUI — a deprecation notice for something the
// caller has never done, and under `cortex agentop` on a machine with no terminal it
// would try to take the screen.
func TestBareCortexAgentopPrintsUsage(t *testing.T) {
	t.Setenv(shimenv.Mark, "")
	os.Unsetenv(shimenv.Mark)

	// Main writes usage to stderr; capture it.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// READ WHILE MAIN WRITES. A pipe holds only its buffer until someone reads it: 4 KiB
	// on Windows, which the usage block outgrew, so a read started after Main returned
	// left Main blocked in its write for good. Linux's 64 KiB hid it.
	got := make(chan []byte, 1)
	go func() { got <- readAll(t, r) }()
	saved := os.Stderr
	os.Stderr = w
	code := Main([]string{"/usr/local/bin/cortex", "agentop"}, nil)
	os.Stderr = saved
	w.Close()
	out := string(<-got)

	if code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
	if !strings.Contains(out, "agentop observe") {
		t.Errorf("want the usage block, got:\n%s", out)
	}
	if strings.Contains(out, "will stop doing this") {
		t.Errorf("printed bare agentop's deprecation notice for a spelling that was never deprecated:\n%s", out)
	}
}

func readAll(t *testing.T, r *os.File) []byte {
	t.Helper()
	defer r.Close()
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		n, err := r.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			return buf
		}
	}
}

// TestShimEnvChildEnvReplacesRatherThanAppends is the unit-level statement of the bug
// that defeated the loop guard: os.Environ keeps the first occurrence of a key and
// syscall.Getenv reads the first, so an appended duplicate is discarded.
func TestShimEnvChildEnvReplacesRatherThanAppends(t *testing.T) {
	env := shimenv.ChildEnv([]string{"PATH=/bin", shimenv.Mark + "=0", shimenv.InvokedAs + "=/old"}, "/new/agentop")
	var marks, invoked []string
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, shimenv.Mark+"="):
			marks = append(marks, kv)
		case strings.HasPrefix(kv, shimenv.InvokedAs+"="):
			invoked = append(invoked, kv)
		}
	}
	if len(marks) != 1 || marks[0] != shimenv.Mark+"="+shimenv.Marked {
		t.Errorf("%s entries = %v, want exactly one set to %q", shimenv.Mark, marks, shimenv.Marked)
	}
	if len(invoked) != 1 || invoked[0] != shimenv.InvokedAs+"=/new/agentop" {
		t.Errorf("%s entries = %v, want exactly one set to /new/agentop", shimenv.InvokedAs, invoked)
	}
	if !strings.Contains(strings.Join(env, "\n"), "PATH=/bin") {
		t.Error("ChildEnv dropped an unrelated variable")
	}
}
