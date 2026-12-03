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
// to run `…/cortex setup`. shimenv.InvokedAs carries what they typed.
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
// `cortex`, with no shim involved, the prefix is the host's own words.
func TestMainKeepsTheHostPrefixWithoutTheShim(t *testing.T) {
	// Explicitly absent rather than merely unset in the parent, so the test states
	// the condition it depends on.
	t.Setenv(shimenv.Mark, "")
	os.Unsetenv(shimenv.Mark)
	t.Setenv(shimenv.InvokedAs, "")
	os.Unsetenv(shimenv.InvokedAs)

	want := []string{"/usr/local/bin/cortex"}
	if code := Main(want, []string{"--version"}); code != 0 {
		t.Fatalf("Main --version returned %d, want 0", code)
	}
	if got := strings.Join(argvPrefix, " "); got != strings.Join(want, " ") {
		t.Errorf("argvPrefix = %q, want %q", got, strings.Join(want, " "))
	}
}

// TestBareInvocationWithNoTerminalPrintsUsage is the no-terminal row of the dispatch
// table.
//
// A bare `cortex` opens the viewer, which is right at a prompt and wrong in a
// container, a CI step or a pipeline: a TUI there fails with an error about the
// terminal instead of saying what to run. Usage on stderr and exit 2 is the answer.
//
// A test process never has a terminal, so this is the path a plain `Main(nil)` takes
// here — which is also why the viewer row cannot be tested in-process.
func TestBareInvocationWithNoTerminalPrintsUsage(t *testing.T) {
	t.Setenv(shimenv.Mark, "")
	os.Unsetenv(shimenv.Mark)
	// Not moca: that row starts the proxy instead, and it is tested separately.
	t.Setenv("MOCA_EGRESS_CONTROL_SOCK", "")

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
	code := Main([]string{"/usr/local/bin/cortex"}, nil)
	os.Stderr = saved
	w.Close()
	out := string(<-got)

	if code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
	if !strings.Contains(out, "cortex serve") || !strings.Contains(out, "cortex observe") {
		t.Errorf("want the root usage naming serve and observe, got:\n%s", out)
	}
}

// TestBareInvocationOnAMocaHostServes is the moca row.
//
// moca starts its shared egress proxy with the control socket in the environment and
// nothing on the command line. A bare `cortex` opening a viewer there would leave the
// host with no egress proxy, so the socket has to win over both the viewer and the
// no-terminal usage.
func TestBareInvocationOnAMocaHostServes(t *testing.T) {
	t.Setenv("MOCA_EGRESS_CONTROL_SOCK", "/run/moca/egress.sock")
	var got []string
	called := false
	SetServe(func(args []string) int { called = true; got = args; return 0 })
	defer SetServe(nil)

	if code := Main([]string{"/usr/local/bin/cortex"}, nil); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if !called {
		t.Fatal("a bare cortex with the moca socket set did not start the proxy")
	}
	if len(got) != 0 {
		t.Errorf("serve got %q, want no arguments", got)
	}
}

// TestLegacyFlagsOnlyStartsTheProxySilently is the row that keeps every released
// install working.
//
// Service units, an old supervisor restarting its child, containers, install.ps1 and
// setup's own calls all run `cortex --config X` with no `serve`. A released cortex
// reads `serve` as a stray word, so the published installers cannot switch — which is
// why this form is permanent and prints nothing. A warning here would appear on every
// normal install.
func TestLegacyFlagsOnlyStartsTheProxySilently(t *testing.T) {
	t.Setenv("MOCA_EGRESS_CONTROL_SOCK", "")
	var got []string
	SetServe(func(args []string) int { got = args; return 0 })
	defer SetServe(nil)

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	code := Main([]string{"/usr/local/bin/cortex"}, []string{"--supervise", "--config", "/x/config.yaml"})
	os.Stderr = saved
	w.Close()
	out := string(readAll(t, r))

	if code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if want := "--supervise --config /x/config.yaml"; strings.Join(got, " ") != want {
		t.Errorf("serve got %q, want %q — every argument must reach the proxy", got, want)
	}
	if out != "" {
		t.Errorf("the legacy form must print nothing, got:\n%s", out)
	}
}

// TestServeCommandPassesTheRest is the `serve` row: the word is consumed, the flags
// are not.
func TestServeCommandPassesTheRest(t *testing.T) {
	var got []string
	SetServe(func(args []string) int { got = args; return 0 })
	defer SetServe(nil)

	if code := Main([]string{"/usr/local/bin/cortex"}, []string{"serve", "--config", "/x.yaml"}); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if want := "--config /x.yaml"; strings.Join(got, " ") != want {
		t.Errorf("serve got %q, want %q", got, want)
	}
}

// TestUnknownCommandExitsTwo: a first word that is neither a flag nor a command is a
// typo, and the message has to list what is available — install.sh reads exit 2 from
// `setup --help` on an agentop that predates setup, so the code matters too.
func TestUnknownCommandExitsTwo(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	code := Main([]string{"/usr/local/bin/cortex"}, []string{"frobnicate"})
	os.Stderr = saved
	w.Close()
	out := string(readAll(t, r))

	if code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
	for _, want := range []string{`unknown command "frobnicate"`, "serve", "doctor"} {
		if !strings.Contains(out, want) {
			t.Errorf("message omits %q:\n%s", want, out)
		}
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

// TestNamespacedSpellingFromADevChannelShimStillRuns is the dev-channel row.
//
// #2311 reached the dev channel on 2026-12-02, so `install.sh --ref=main` and a
// dev-channel `agentop update` put a shim on disk that execs `cortex agentop <sub>`.
// Without the drop in Main, every command on those machines answers
// `unknown command "agentop"` until the next update, and no install order helps: the
// broken pair is a new cortex beside an older shim.
func TestNamespacedSpellingFromADevChannelShimStillRuns(t *testing.T) {
	t.Setenv(shimenv.Mark, "")
	os.Unsetenv(shimenv.Mark)
	t.Setenv("MOCA_EGRESS_CONTROL_SOCK", "")

	run := func(t *testing.T, args []string) (int, string) {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		// Read while Main writes: the root usage is larger than a Windows pipe buffer,
		// so a read started afterwards leaves Main blocked in its write for good.
		got := make(chan []byte, 1)
		go func() { got <- readAll(t, r) }()
		saved := os.Stderr
		os.Stderr = w
		code := Main([]string{"/usr/local/bin/cortex"}, args)
		os.Stderr = saved
		w.Close()
		return code, string(<-got)
	}

	t.Run("the word is dropped and the rest dispatches", func(t *testing.T) {
		code, out := run(t, []string{"agentop", "frobnicate"})
		if code != 2 {
			t.Errorf("exit code %d, want 2", code)
		}
		// The error must name what the user's shim actually asked for, not the word
		// this code removed: a test asserting only exit 2 would pass with no drop.
		if !strings.Contains(out, `unknown command "frobnicate"`) {
			t.Errorf("want the error to name frobnicate, got:\n%s", out)
		}
		if strings.Contains(out, `unknown command "agentop"`) {
			t.Errorf("the agentop word was not dropped:\n%s", out)
		}
		if !strings.Contains(out, "is now") {
			t.Errorf("want a notice telling the user to update, got:\n%s", out)
		}
	})

	t.Run("the word alone prints usage, as it did before", func(t *testing.T) {
		code, out := run(t, []string{"agentop"})
		if code != 2 {
			t.Errorf("exit code %d, want 2", code)
		}
		if !strings.Contains(out, "cortex serve") {
			t.Errorf("want the root usage, got:\n%s", out)
		}
	})
}
