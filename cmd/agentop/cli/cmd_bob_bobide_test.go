package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The bobide block rides beside the frozen CA-trust and bobshell blocks, found by
// Contains on the markers. No marker may contain another, or one block's check
// would see the other's.
func TestBobideBlock_MarkersAreDistinct(t *testing.T) {
	markers := []string{
		bobLaunchMarkerStart, bobLaunchMarkerEnd,
		bobShellMarkerStart, bobShellMarkerEnd,
		bobideMarkerStart, bobideMarkerEnd,
	}
	for i, a := range markers {
		for j, b := range markers {
			if i != j && strings.Contains(a, b) {
				t.Errorf("%q contains %q", a, b)
			}
		}
	}
	block := bobideBlock("/ca.crt")
	for _, other := range []string{bobLaunchMarkerStart, bobShellMarkerStart} {
		if strings.Contains(block, other) {
			t.Errorf("the bobide block contains %q", other)
		}
	}
	for _, other := range []string{bobLaunchBlock("/ca.crt"), bobShellBlock} {
		if strings.Contains(other, bobideMarkerStart) {
			t.Errorf("another block contains the bobide marker:\n%s", other)
		}
	}
}

// A fresh enable on macOS writes the bobide block once, beside the CA-trust block,
// and says so in the preview and in the restart advice.
func TestBobEnable_MacOSWritesTheBobideBlock(t *testing.T) {
	settings, cfg := fixture(t, "{}")
	l := macLaunch(t)
	_, ca := bobWanted(cfg, t.TempDir())
	stubProbe(t, ca, nil)
	var out, errb bytes.Buffer
	if code := bobHalf(t, l, settings, cfg, true, &out, &errb).enable(); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	rc := mustRead(t, l.rcPath)
	if got := strings.Count(rc, bobideBlock(ca)); got != 1 {
		t.Errorf("rc file holds %d copies of the bobide block, want 1:\n%s", got, rc)
	}
	if got := strings.Count(rc, bobLaunchBlock(ca)); got != 1 {
		t.Errorf("rc file holds %d copies of the CA-trust block, want 1:\n%s", got, rc)
	}
	for _, want := range []string{`bobide() — typing "bobide" opens IBM Bob trusting Cortex's CA`, `or with "bobide"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output omits %q:\n%s", want, out.String())
		}
	}
}

// Off macOS the CA-trust route is the system store, and there is no block for a
// bobide function to sit beside: nothing is written.
func TestBobEnable_OffMacOSWritesNoBobideBlock(t *testing.T) {
	settings, cfg := fixture(t, "{}")
	l := macLaunch(t)
	l.macOS = false
	var out, errb bytes.Buffer
	c := bobHalf(t, l, settings, cfg, true, &out, &errb)
	c.enable()
	for _, path := range []string{l.rcPath, c.shellRC} {
		if b, _ := os.ReadFile(path); strings.Contains(string(b), bobideMarkerStart) {
			t.Errorf("%s holds the bobide block off macOS:\n%s", path, b)
		}
	}
	if strings.Contains(out.String(), "bobide()") {
		t.Errorf("the preview lists the bobide block off macOS:\n%s", out.String())
	}
}

// The upgrade path: a user whose enable predates the bobide block has everything
// else in place. enable must plan that one block — not report "already enabled" —
// and leave every other byte where it was.
func TestBobEnable_UpgradeAddsOnlyTheBobideBlock(t *testing.T) {
	const wired = `{"http.proxy": "http://127.0.0.1:47600", "http.systemCertificates": false}`
	settings, cfg := fixture(t, wired)
	l := macLaunch(t)
	_, ca := bobWanted(cfg, t.TempDir())
	stubProbe(t, ca, nil)
	before := "export EDITOR=vim\n" + bobLaunchBlock(ca) + bobShellBlock
	if err := os.WriteFile(l.rcPath, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	c := bobHalf(t, l, settings, cfg, true, &out, &errb)
	c.shellRC = l.rcPath // the one file both halves write, as on macOS
	if code := c.enable(); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	if strings.Contains(out.String(), "Already enabled") {
		t.Errorf("reports already enabled with the bobide block missing:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "1 change:") || !strings.Contains(out.String(), "bobide()") {
		t.Errorf("the preview is not the one bobide change:\n%s", out.String())
	}
	if got := mustRead(t, l.rcPath); got != before+bobideBlock(ca) {
		t.Errorf("rc after upgrade:\n%q\nwant:\n%q", got, before+bobideBlock(ca))
	}
	if got := mustRead(t, settings); got != wired {
		t.Errorf("settings changed: %s", got)
	}
}

// disable takes the bobide block out exactly, with the CA-trust block or without
// it, and leaves the user's own lines.
func TestBobDisable_RemovesTheBobideBlock(t *testing.T) {
	for name, rc := range map[string]func(ca string) string{
		"with the CA-trust block": func(ca string) string { return "export EDITOR=vim\n" + bobLaunchBlock(ca) + bobideBlock(ca) },
		"alone":                   func(ca string) string { return "export EDITOR=vim\n" + bobideBlock(ca) },
	} {
		t.Run(name, func(t *testing.T) {
			settings, cfg := fixture(t, "")
			_, ca := bobWanted(cfg, t.TempDir())
			l := macLaunch(t)
			if err := os.WriteFile(l.rcPath, []byte(rc(ca)), 0o644); err != nil {
				t.Fatal(err)
			}
			var out, errb bytes.Buffer
			if code := bobHalf(t, l, settings, cfg, true, &out, &errb).disable(); code != 0 {
				t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
			}
			if got := mustRead(t, l.rcPath); got != "export EDITOR=vim\n" {
				t.Errorf("rc after disable = %q", got)
			}
			if !strings.Contains(out.String(), "remove the bobide() function") {
				t.Errorf("the preview does not list the bobide block:\n%s", out.String())
			}
		})
	}
}

// bobshell's rules, for the bobide block: one that is not exactly what agentop
// writes, edited or there twice, is the user's. Neither enable nor disable touches
// it, and both say so.
func TestBobideBlock_EditedOrDuplicatedIsLeftAlone(t *testing.T) {
	edited := "\n" + bobideMarkerStart + "\nbobide() { command bobide \"$@\"; }\n" + bobideMarkerEnd + "\n"
	for name, tc := range map[string]struct {
		odd                     func(ca string) string
		enableSays, disableSays string
	}{
		"edited": {func(string) string { return edited },
			"already has a cortex bobide block", "cortex bobide block that is not the one"},
		"duplicated": {func(ca string) string { return bobideBlock(ca) + bobideBlock(ca) },
			"", "2 copies of the cortex bobide block"},
	} {
		t.Run(name, func(t *testing.T) {
			settings, cfg := fixture(t, "{}")
			_, ca := bobWanted(cfg, t.TempDir())
			odd := tc.odd(ca)
			l := macLaunch(t)
			if err := os.WriteFile(l.rcPath, []byte(bobLaunchBlock(ca)+odd), 0o644); err != nil {
				t.Fatal(err)
			}
			stubProbe(t, ca, nil)
			var out, errb bytes.Buffer
			c := bobHalf(t, l, settings, cfg, true, &out, &errb)
			if code := c.enable(); code != 0 {
				t.Fatalf("enable exit %d: %s", code, errb.String())
			}
			if got := mustRead(t, l.rcPath); got != bobLaunchBlock(ca)+odd {
				t.Errorf("enable changed the rc file:\n%s", got)
			}
			if tc.enableSays != "" && !strings.Contains(out.String(), tc.enableSays) {
				t.Errorf("enable does not say %q:\n%s", tc.enableSays, out.String())
			}
			out.Reset()
			if code := c.disable(); code != 0 {
				t.Fatalf("disable exit %d: %s", code, errb.String())
			}
			// The CA-trust block is agentop's and comes out; the odd one stays.
			if got := mustRead(t, l.rcPath); got != odd {
				t.Errorf("rc after disable:\n%q\nwant:\n%q", got, odd)
			}
			if !strings.Contains(out.String(), tc.disableSays) || !strings.Contains(out.String(), "Left alone") {
				t.Errorf("disable does not say it left the block (%q):\n%s", tc.disableSays, out.String())
			}
		})
	}
}

// status reports the bobide block, and a missing or edited one is a finding with
// its remedy, never a change of verdict: the table row, configure all and
// uninstall decide on that verdict, and a Bob from the Dock is read without the
// block.
func TestBobStatus_BobideIsAFindingNotAVerdict(t *testing.T) {
	edited := "\n" + bobideMarkerStart + "\nbobide() { :; }\n" + bobideMarkerEnd + "\n"
	for _, tc := range []struct {
		name          string
		rc            func(ca string) string
		want, notWant string
	}{
		{"both blocks", func(ca string) string { return bobLaunchBlock(ca) + bobideBlock(ca) },
			"CA-trust block and bobide() in", "bobide() function is not in"},
		{"no bobide block", func(ca string) string { return bobLaunchBlock(ca) },
			"the bobide() function is not in", "CA-trust block and bobide()"},
		{"edited bobide block", func(ca string) string { return bobLaunchBlock(ca) + edited },
			"cortex bobide block that is not the one cortex writes", "CA-trust block and bobide()"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, cfg := fixture(t, `{"http.proxy": "http://127.0.0.1:47600", "http.systemCertificates": false}`)
			l := macLaunch(t)
			want, ca := bobWanted(cfg, t.TempDir())
			if err := os.WriteFile(l.rcPath, []byte(tc.rc(ca)), 0o644); err != nil {
				t.Fatal(err)
			}
			var out, errb bytes.Buffer
			if code := bobHalf(t, l, settings, cfg, false, &out, &errb).status(); code != 0 {
				t.Fatalf("exit %d", code)
			}
			if !strings.HasPrefix(out.String(), bobStatusYes+"\n") {
				t.Errorf("verdict is not %q:\n%s", bobStatusYes, out.String())
			}
			if got := bobState(settings, cfg, want, l, ca); got.State != configureOn {
				t.Errorf("table state = %s, want %s (%s)", got.State, configureOn, got.Detail)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("status omits %q:\n%s", tc.want, out.String())
			}
			if strings.Contains(out.String(), tc.notWant) {
				t.Errorf("status says %q:\n%s", tc.notWant, out.String())
			}
			if tc.name == "no bobide block" && !strings.Contains(out.String(), "cortex configure bob enable") {
				t.Errorf("the finding names no remedy:\n%s", out.String())
			}
		})
	}
}

// uninstall takes out everything enable wrote: a bobide block alone is enough for
// it to plan Bob's row, and the row removes the block. macOS only, because only
// there does uninstall know where Bob's settings are.
func TestUninstall_RemovesTheBobideBlock(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("IBM Bob's settings path, and the bobide block, are macOS only")
	}
	home := t.TempDir()
	_, cfg := fixture(t, "")
	env := &setupEnv{home: home, shell: "/bin/zsh", cortexDir: filepath.Join(home, ".cortex")}
	if err := os.MkdirAll(env.cortexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.configPath(), []byte(mustRead(t, cfg)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, ca := bobWanted(env.configPath(), home)
	rc := filepath.Join(home, ".zshrc")
	if err := os.WriteFile(rc, []byte("export EDITOR=vim\n"+bobideBlock(ca)), 0o644); err != nil {
		t.Fatal(err)
	}
	r, ok := planUnrouteBob(env)
	if !ok {
		t.Fatal("uninstall does not plan Bob's row for a bobide block alone")
	}
	if _, _, err := r.run(nil); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := mustRead(t, rc); got != "export EDITOR=vim\n" {
		t.Errorf("~/.zshrc after uninstall = %q", got)
	}
}

// The function itself, in the two shells enable writes it for: a bobide on PATH
// gets the CA path and the arguments, and the calling shell does not keep the
// variable — the scope the CA-trust block's guard keeps for a terminal.
func TestBobideBlock_RealShells(t *testing.T) {
	ca := "/tmp/cortex test/ca.crt"
	for _, tc := range []struct {
		shell string
		flags []string
	}{
		{"bash", []string{"--noprofile", "--norc", "-c"}},
		{"zsh", []string{"-f", "-c"}},
	} {
		t.Run(tc.shell, func(t *testing.T) {
			sh, err := exec.LookPath(tc.shell)
			if err != nil {
				t.Skipf("no %s on PATH", tc.shell)
			}
			bin := t.TempDir()
			fake := "#!/bin/sh\nprintf '%s|%s|' \"$NODE_EXTRA_CA_CERTS\" \"$*\"\n"
			if err := os.WriteFile(filepath.Join(bin, "bobide"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			script := bobideBlock(ca) + `bobide . --new-window
printf 'after=%s' "$NODE_EXTRA_CA_CERTS"`
			cmd := exec.Command(sh, append(tc.flags, script)...)
			cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", tc.shell, err, out)
			}
			if want := ca + "|. --new-window|after="; string(out) != want {
				t.Errorf("%s printed %q, want %q", tc.shell, out, want)
			}
		})
	}
}
