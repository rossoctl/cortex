package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/internal/testhome"
)

// allScene sets a temp HOME, stubs configureWired to return wired, and replaces
// every agent's run function with a stub. The stub records its args and returns
// the exit code in codes (0 when absent). It returns HOME and the calls.
func allScene(t *testing.T, wired []string, codes map[string]int) (string, map[string][]string) {
	t.Helper()
	home := t.TempDir()
	testhome.Set(t, home)
	savedWired, savedRun := configureWired, configureAgentRun
	t.Cleanup(func() { configureWired, configureAgentRun = savedWired, savedRun })
	configureWired = func(string) []configureStatus { return wiredRows(configureOn, wired...) }
	calls := map[string][]string{}
	configureAgentRun = map[string]func([]string, io.Writer, io.Writer) int{}
	for name := range savedRun {
		configureAgentRun[name] = func(args []string, _, _ io.Writer) int {
			calls[name] = args
			return codes[name]
		}
	}
	return home, calls
}

// wiredRows is the stub answer of configureWired: each agent in state s.
func wiredRows(s configureState, agents ...string) []configureStatus {
	var out []configureStatus
	for _, a := range agents {
		out = append(out, configureStatus{Agent: a, State: s})
	}
	return out
}

func writeAllRecord(t *testing.T, home string, agents ...string) {
	t.Helper()
	b, err := json.Marshal(map[string][]string{"agents": agents})
	if err != nil {
		t.Fatal(err)
	}
	writeHomeFile(t, filepath.Join(home, ".cortex", AgentsDisabledFile), string(b))
}

func readAllRecord(t *testing.T, home string) ([]string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, ".cortex", AgentsDisabledFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	var r struct{ Agents []string }
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("record %q: %v", b, err)
	}
	return r.Agents, true
}

func runAll(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runConfigure(append([]string{"all"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

func TestConfigureAll_DisableRunsEachWiredAgent(t *testing.T) {
	home, calls := allScene(t, []string{"claude-code", "codex"}, nil)
	code, out, errs := runAll("disable")
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	for _, a := range []string{"claude-code", "codex"} {
		if !slices.Equal(calls[a], []string{"disable", "--yes"}) {
			t.Errorf("%s got %v, want [disable --yes]", a, calls[a])
		}
	}
	if len(calls) != 2 {
		t.Errorf("ran %v, want only the wired agents", calls)
	}
	if got, _ := readAllRecord(t, home); !slices.Equal(got, []string{"claude-code", "codex"}) {
		t.Errorf("record = %v", got)
	}
	for _, want := range []string{"cortex configure all enable", "restart"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout has no %q:\n%s", want, out)
		}
	}
	fi, err := os.Stat(filepath.Join(home, ".cortex", AgentsDisabledFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("record mode = %v (%v), want 0600", fi, err)
	}
}

func TestConfigureAll_NothingWired(t *testing.T) {
	home, calls := allScene(t, nil, nil)
	code, out, errs := runAll("disable")
	if code != 0 || !strings.Contains(out, "No agent is wired to Cortex.") {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	if len(calls) != 0 {
		t.Errorf("ran %v", calls)
	}
	if _, ok := readAllRecord(t, home); ok {
		t.Error("wrote a record with nothing to record")
	}
}

func TestConfigureAll_OneFailureDoesNotStopTheRest(t *testing.T) {
	home, calls := allScene(t, []string{"claude-code", "codex"}, map[string]int{"claude-code": 1})
	code, out, errs := runAll("disable")
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s%s", code, out, errs)
	}
	if calls["claude-code"] == nil || calls["codex"] == nil {
		t.Errorf("ran %v, want both", calls)
	}
	if got, _ := readAllRecord(t, home); !slices.Equal(got, []string{"codex"}) {
		t.Errorf("record = %v, want [codex]", got)
	}
}

func TestConfigureAll_DisableTwiceKeepsRecord(t *testing.T) {
	home, _ := allScene(t, []string{"codex"}, nil)
	writeAllRecord(t, home, "pi")
	if code, out, errs := runAll("disable"); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	if got, _ := readAllRecord(t, home); !slices.Equal(got, []string{"codex", "pi"}) {
		t.Errorf("record = %v, want [codex pi]", got)
	}
}

func TestConfigureAll_EnableFromRecord(t *testing.T) {
	home, calls := allScene(t, nil, nil)
	writeAllRecord(t, home, "codex", "pi")
	if code, out, errs := runAll("enable"); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	for _, a := range []string{"codex", "pi"} {
		if !slices.Equal(calls[a], []string{"enable", "--yes"}) {
			t.Errorf("%s got %v, want [enable --yes]", a, calls[a])
		}
	}
	if len(calls) != 2 {
		t.Errorf("ran %v, want only the recorded agents", calls)
	}
	if _, ok := readAllRecord(t, home); ok {
		t.Error("record is still there")
	}
}

func TestConfigureAll_EnableKeepsFailures(t *testing.T) {
	home, _ := allScene(t, nil, map[string]int{"codex": 1})
	writeAllRecord(t, home, "codex", "pi")
	if code, out, errs := runAll("enable"); code != 1 {
		t.Fatalf("exit %d, want 1\n%s%s", code, out, errs)
	}
	if got, _ := readAllRecord(t, home); !slices.Equal(got, []string{"codex"}) {
		t.Errorf("record = %v, want [codex]", got)
	}
}

// A shell-only Bob user: "configure bob enable" writes the bob() block back but
// exits 1, because the IBM Bob editor directory does not exist. Bob is wired
// again by the rule that disable used, so the record must not keep it.
func TestConfigureAll_EnableDropsAgentWiredAgainAfterFailure(t *testing.T) {
	home, _ := allScene(t, []string{"bob"}, map[string]int{"bob": 1, "codex": 1})
	writeAllRecord(t, home, "bob", "codex")
	code, out, errs := runAll("enable")
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s%s", code, out, errs)
	}
	if got, _ := readAllRecord(t, home); !slices.Equal(got, []string{"codex"}) {
		t.Errorf("record = %v, want [codex]", got)
	}
	if strings.Contains(errs, "not wired again: bob") {
		t.Errorf("stderr names bob as not wired again:\n%s", errs)
	}

	writeAllRecord(t, home, "bob")
	if code, out, errs := runAll("enable"); code != 1 {
		t.Fatalf("bob only: exit %d, want 1\n%s%s", code, out, errs)
	}
	if got, ok := readAllRecord(t, home); ok {
		t.Errorf("bob only: record = %v, want it removed", got)
	}
}

// An enable that fails after it wrote half an agent's keys leaves the agent
// partly wired. It stays in the record, so that a second "all enable" retries it,
// and stderr names it.
func TestConfigureAll_EnableKeepsPartlyWiredFailure(t *testing.T) {
	home, _ := allScene(t, nil, map[string]int{"claude-code": 1})
	configureWired = func(string) []configureStatus { return wiredRows(configurePartial, "claude-code") }
	writeAllRecord(t, home, "claude-code")
	code, out, errs := runAll("enable")
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s%s", code, out, errs)
	}
	if got, _ := readAllRecord(t, home); !slices.Equal(got, []string{"claude-code"}) {
		t.Errorf("record = %v, want [claude-code]", got)
	}
	if !strings.Contains(errs, "not wired again: claude-code") {
		t.Errorf("stderr does not name claude-code:\n%s", errs)
	}
}

// A per-agent enable takes that agent out of the record when it leaves the agent
// fully wired, so that the supervisor notifies again. The exit code does not
// decide: a shell-only Bob exits 1 but is wired again, and "enable --help" exits
// 0 but wires nothing. A disable leaves the record as it is. The record goes
// with its last agent.
func TestConfigure_AgentEnableForgetsItInRecord(t *testing.T) {
	home, _ := allScene(t, []string{"codex", "bob", "opencode"}, map[string]int{"bob": 1, "pi": 1})
	writeAllRecord(t, home, "bob", "codex", "opencode", "pi")
	for _, c := range []struct {
		agent, action string
		code          int
	}{{"codex", "enable", 0}, {"bob", "enable", 1}, {"pi", "enable", 1}, {"opencode", "disable", 0}} {
		if code, out, errs := runConfigureArgs(c.agent, c.action, "--yes"); code != c.code {
			t.Fatalf("%s %s: exit %d, want %d\n%s%s", c.agent, c.action, code, c.code, out, errs)
		}
	}
	if got, _ := readAllRecord(t, home); !slices.Equal(got, []string{"opencode", "pi"}) {
		t.Errorf("record = %v, want [opencode pi]", got)
	}

	// pi exits 0 here but is not wired, as for "enable --help".
	configureAgentRun["pi"] = func([]string, io.Writer, io.Writer) int { return 0 }
	runConfigureArgs("pi", "enable", "--help")
	if got, _ := readAllRecord(t, home); !slices.Equal(got, []string{"opencode", "pi"}) {
		t.Errorf("after pi enable --help: record = %v, want [opencode pi]", got)
	}

	writeAllRecord(t, home, "codex")
	runConfigureArgs("codex", "enable")
	if got, ok := readAllRecord(t, home); ok {
		t.Errorf("record = %v, want it removed", got)
	}
}

func runConfigureArgs(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runConfigure(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestConfigureAll_EnableWithoutRecord(t *testing.T) {
	_, calls := allScene(t, []string{"codex"}, nil)
	code, out, errs := runAll("enable")
	if code != 1 || !strings.Contains(errs, "cortex configure <agent> enable") {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	if len(calls) != 0 {
		t.Errorf("ran %v", calls)
	}
}

func TestConfigureAll_BadAction(t *testing.T) {
	allScene(t, nil, nil)
	for _, args := range [][]string{{"status"}, {}} {
		code, out, errs := runAll(args...)
		if code != 2 || !strings.Contains(errs, "cortex configure all enable | disable") || out != "" {
			t.Errorf("all %v: exit %d\nstdout %q\nstderr %q", args, code, out, errs)
		}
	}
	code, out, errs := runAll("--help")
	if code != 0 || !strings.Contains(out, "cortex configure all enable | disable") || errs != "" {
		t.Errorf("all --help: exit %d\nstdout %q\nstderr %q", code, out, errs)
	}
}

// The escape must work at the moment it is needed: nothing listens on Cortex's
// forward address, and the real agents' disable and enable run against the scene.
func TestConfigureAll_WorksWhileCortexIsDown(t *testing.T) {
	if testing.Short() {
		t.Skip("scene test: skipped under -short")
	}
	sc := newUninstallScene(t)
	sc.setUp(t, "--claude-code")
	t.Setenv(piAgentDirEnv, "")
	for _, v := range []string{bobShellEnvVar, piShellEnvVar} {
		t.Setenv(v, "")
		if err := os.Unsetenv(v); err != nil {
			t.Fatal(err)
		}
	}
	saved := configureFindOpenCode
	configureFindOpenCode = func() (string, error) { return "", errors.New("no opencode in this scene") }
	t.Cleanup(func() { configureFindOpenCode = saved })
	// A real Cortex can hold 47600 on this machine, so the scene moves to a port
	// that nothing holds, and wires claude-code again for that port.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	l.Close()
	cfgPath := filepath.Join(sc.home, cortexCfgRel)
	cfg := readFile(t, cfgPath)
	moved := strings.Replace(cfg, "forward_proxy_addr: 127.0.0.1:47600", "forward_proxy_addr: "+closed, 1)
	if moved == cfg {
		t.Fatal("the config names no forward_proxy_addr to move")
	}
	if err := os.WriteFile(cfgPath, []byte(moved), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := runClaudeCode([]string{"enable", "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("fixture: claude-code enable = %d\n%s%s", code, out.String(), errb.String())
	}
	codexEnabledIn(t, sc, &fakeCodexDaemon{})

	want, _, err := wantedFromConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	u := parseProxyURL(want[envProxy])
	if u == nil {
		t.Fatalf("no proxy URL in the scene's config: %q", want[envProxy])
	}
	if c, err := net.DialTimeout("tcp", u.Host, time.Second); err == nil {
		c.Close()
		t.Fatalf("something listens on %s: this test needs Cortex down", u.Host)
	}

	states := func() map[string]configureState {
		got := map[string]configureState{}
		for _, fn := range configureStatusFuncs() {
			r := fn(sc.home)
			got[r.Agent] = r.State
		}
		return got
	}
	check := func(step string, wantState configureState) {
		t.Helper()
		s := states()
		for _, a := range []string{"claude-code", "codex"} {
			if s[a] != wantState {
				t.Errorf("after %s: %s is %v, want %v", step, a, s[a], wantState)
			}
		}
	}
	check("setup", configureOn)
	if code, out, errs := runAll("disable"); code != 0 {
		t.Fatalf("all disable exit %d\n%s%s", code, out, errs)
	}
	check("all disable", configureOff)
	if code, out, errs := runAll("enable"); code != 0 {
		t.Fatalf("all enable exit %d\n%s%s", code, out, errs)
	}
	check("all enable", configureOn)
}

func TestWiredAgentsNote(t *testing.T) {
	saved := configureWired
	t.Cleanup(func() { configureWired = saved })
	configureWired = func(string) []configureStatus { return nil }
	if got := wiredAgentsNote(t.TempDir()); got != "" {
		t.Errorf("none wired: %q", got)
	}
	configureWired = func(string) []configureStatus { return wiredRows(configureOn, "claude-code") }
	want := "These agents are wired to Cortex and fail while it is down: claude-code.\n" +
		"  To route them around Cortex: cortex configure all disable (then restart them)\n"
	if got := wiredAgentsNote(t.TempDir()); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

// Bob's status row cannot see the bob shell block, so wiredAgents also reads the
// rc file that $SHELL picks.
func TestWiredAgents_BobShellBlockInRC(t *testing.T) {
	saved := configureFindOpenCode
	configureFindOpenCode = func() (string, error) { return "", errors.New("no opencode in this test") }
	t.Cleanup(func() { configureFindOpenCode = saved })
	for _, v := range []string{bobShellEnvVar, piShellEnvVar} {
		t.Setenv(v, "")
		if err := os.Unsetenv(v); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(piAgentDirEnv, "")
	for _, tc := range []struct {
		name, rc string
		envSet   bool // CORTEX_BOBSHELL inherited from a parent shell
		want     configureState
	}{
		// No editor settings file: a shell-only Bob, fully wired by the rc block.
		{"marker", "export A=1\n" + bobShellMarkerStart + "\nexport B=2\n", false, configureOn},
		{"no marker", "export A=1\n", false, configureOff},
		{"inherited variable, no marker", "export A=1\n", true, configureOff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			testhome.Set(t, home)
			t.Setenv("SHELL", "/bin/zsh")
			if tc.envSet {
				t.Setenv(bobShellEnvVar, "1")
			}
			writeHomeFile(t, filepath.Join(home, ".zshrc"), tc.rc)
			if r := bobEditorState(home); r.State == configureOn || r.State == configurePartial {
				t.Fatalf("fixture: bob's editor half is %v, want not enabled", r.State)
			}
			got := configureOff
			for _, r := range wiredAgents(home) {
				if r.Agent == "bob" {
					got = r.State
				}
			}
			if got != tc.want {
				t.Errorf("wiredAgents gives bob %v, want %v", got, tc.want)
			}
		})
	}
}

// A record that does not parse holds agents to wire again: neither action may
// run an agent or write over it.
func TestConfigureAll_CorruptRecord(t *testing.T) {
	for _, action := range []string{"disable", "enable"} {
		t.Run(action, func(t *testing.T) {
			home, calls := allScene(t, []string{"claude-code", "codex"}, nil)
			path := filepath.Join(home, ".cortex", AgentsDisabledFile)
			const bad = `{"agents": ["claude-code",`
			writeHomeFile(t, path, bad)
			code, out, errs := runAll(action)
			if code != 1 {
				t.Errorf("exit %d, want 1\n%s%s", code, out, errs)
			}
			if len(calls) != 0 {
				t.Errorf("agents ran: %v", calls)
			}
			if b := readFile(t, path); b != bad {
				t.Errorf("record changed to %q", b)
			}
		})
	}
}

// A config that does not load is the most common way Cortex stays down, and its 502
// sends the user to "all disable". Codex's status row cannot compare with that config,
// so wiredAgents decides Codex from the values in its own .env.
func TestConfigureAll_DisableWithAConfigThatDoesNotLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("scene test: skipped under -short")
	}
	sc := newUninstallScene(t)
	sc.setUp(t, "--claude-code")
	t.Setenv(piAgentDirEnv, "")
	for _, v := range []string{bobShellEnvVar, piShellEnvVar} {
		t.Setenv(v, "")
		if err := os.Unsetenv(v); err != nil {
			t.Fatal(err)
		}
	}
	saved := configureFindOpenCode
	configureFindOpenCode = func() (string, error) { return "", errors.New("no opencode in this scene") }
	t.Cleanup(func() { configureFindOpenCode = saved })
	envPath := codexEnabledIn(t, sc, &fakeCodexDaemon{})

	cfgPath := filepath.Join(sc.home, cortexCfgRel)
	if err := os.WriteFile(cfgPath, []byte(readFile(t, cfgPath)+"  bad: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := wantedFromConfig(cfgPath); err == nil {
		t.Fatal("fixture: the config still loads")
	}
	if code, out, errs := runAll("disable"); code != 0 {
		t.Fatalf("all disable exit %d\n%s%s", code, out, errs)
	}
	if got := readCodexEnv(t, envPath); len(got) != 0 {
		t.Errorf("Codex's .env still holds %v", got)
	}
	agents, err := readAgentsRecord(filepath.Join(sc.home, ".cortex", AgentsDisabledFile))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(agents, "codex") {
		t.Errorf("record = %v, want codex in it", agents)
	}
}

func TestWiredByOwnValues_NoCortexValues(t *testing.T) {
	home := t.TempDir()
	t.Setenv(codexHomeEnv, "")
	writeHomeFile(t, filepath.Join(home, codexEnvRel), "RUST_LOG=info\nHTTPS_PROXY=http://corp.example:3128\n")
	if got := wiredByOwnValues(home, "codex"); got != configureOff {
		t.Errorf("codex with the user's own proxy = %v, want off", got)
	}
}

// With a config that does not load, Bob's editor half cannot be compared with
// the config. A proxy on Cortex's default address is still wired, and
// "all disable" removes it.
func TestConfigureAll_BobEditorWithAConfigThatDoesNotLoad(t *testing.T) {
	saved := configureFindOpenCode
	configureFindOpenCode = func() (string, error) { return "", errors.New("no opencode in this test") }
	t.Cleanup(func() { configureFindOpenCode = saved })
	for _, v := range []string{bobShellEnvVar, piShellEnvVar} {
		t.Setenv(v, "")
		if err := os.Unsetenv(v); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(piAgentDirEnv, "")
	t.Setenv(codexHomeEnv, "")
	for _, tc := range []struct {
		name, proxy string
		inRC        bool
		wantWired   configureState
	}{
		{"editor only", "http://127.0.0.1:47600", false, configurePartial},
		{"editor and shell", "http://127.0.0.1:47600", true, configureOn},
		{"editor only, localhost", "http://localhost:47600", false, configurePartial},
		{"another loopback proxy", "http://127.0.0.1:3128", false, configureOff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			testhome.Set(t, home)
			t.Setenv("SHELL", "/bin/zsh")
			settings := filepath.Join(home, "bob-settings.json")
			savedPath := bobSettingsPath
			bobSettingsPath = func(string) (string, error) { return settings, nil }
			t.Cleanup(func() { bobSettingsPath = savedPath })
			writeHomeFile(t, filepath.Join(home, cortexCfgRel), "listener: [\n")
			writeHomeFile(t, settings, `{"http.proxy": "`+tc.proxy+`", "editor.fontSize": 13}`)
			rc := "export A=1\n"
			if tc.inRC {
				rc += bobShellMarkerStart + "\nexport B=2\n" + bobShellMarkerEnd + "\n"
			}
			writeHomeFile(t, filepath.Join(home, ".zshrc"), rc)
			if r := bobEditorState(home); r.State != configureUnknown {
				t.Fatalf("fixture: bob's editor half is %v, want uncertain", r.State)
			}

			got := configureOff
			for _, r := range wiredAgents(home) {
				if r.Agent == "bob" {
					got = r.State
				}
			}
			if got != tc.wantWired {
				t.Fatalf("wiredAgents gives bob %v, want %v", got, tc.wantWired)
			}
			if tc.wantWired == configureOff {
				return
			}

			recordPath := filepath.Join(home, ".cortex", AgentsDisabledFile)
			var out, errs bytes.Buffer
			if code := configureAllDisable(home, recordPath, nil, &out, &errs); code != 0 {
				t.Fatalf("all disable exit %d\n%s%s", code, out.String(), errs.String())
			}
			if _, set := bobDoc(t, settings)[bobProxyKey]; set {
				t.Errorf("%q is still set in %s", bobProxyKey, settings)
			}
			agents, err := readAgentsRecord(recordPath)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(agents, "bob") {
				t.Errorf("record = %v, want bob in it", agents)
			}
		})
	}
}

// "all disable" picks Claude Code only when Cortex wrote some of its settings:
// the ownership record names the file, or a managed value is Cortex's.
func TestWiredAgents_ClaudeCodeOnlyWhenCortexWroteIt(t *testing.T) {
	saved := configureFindOpenCode
	configureFindOpenCode = func() (string, error) { return "", errors.New("no opencode in this test") }
	t.Cleanup(func() { configureFindOpenCode = saved })
	for _, v := range []string{bobShellEnvVar, piShellEnvVar} {
		t.Setenv(v, "")
		if err := os.Unsetenv(v); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(piAgentDirEnv, "")
	t.Setenv(codexHomeEnv, "")
	const foreign = `{"env": {"NODE_EXTRA_CA_CERTS": "/etc/ssl/corp-root.pem", "HTTPS_PROXY": "http://proxy.corp.example:3128"}}`
	for _, tc := range []struct {
		name, settings string
		record         bool
		want           bool
	}{
		{"foreign values, no record", foreign, false, false},
		{"foreign values, a record for this file", foreign, true, true},
		{"a Cortex proxy, no record", `{"env": {"HTTPS_PROXY": "http://127.0.0.1:47600"}}`, false, true},
		{"a Cortex CA, no record", `{"env": {"NODE_EXTRA_CA_CERTS": "/u/.cortex/ca/ca.crt"}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			testhome.Set(t, home)
			t.Setenv("SHELL", "/bin/zsh")
			settings := filepath.Join(home, settingsRel)
			writeHomeFile(t, settings, tc.settings)
			if tc.record {
				if err := writeState(filepath.Join(home, stateRel), managedState{Settings: settings, Prior: map[string]*string{}}); err != nil {
					t.Fatal(err)
				}
			}
			got := slices.Contains(agentNames(wiredAgents(home)), "claude-code")
			if got != tc.want {
				t.Fatalf("wiredAgents has claude-code = %v, want %v", got, tc.want)
			}
			if tc.want {
				return
			}
			recordPath := filepath.Join(home, ".cortex", AgentsDisabledFile)
			var out, errs bytes.Buffer
			if code := configureAllDisable(home, recordPath, nil, &out, &errs); code != 0 {
				t.Fatalf("all disable exit %d\n%s%s", code, out.String(), errs.String())
			}
			if b := readFile(t, settings); b != tc.settings {
				t.Errorf("settings changed to %q", b)
			}
			if _, err := os.Stat(recordPath); err == nil {
				t.Errorf("%s was written", recordPath)
			}
		})
	}
}
