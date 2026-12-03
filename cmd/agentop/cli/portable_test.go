package cli

import (
	"strings"
	"testing"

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
	for _, name := range []string{"setup", "doctor", "uninstall", "service", "configure", "script", "import"} {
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
