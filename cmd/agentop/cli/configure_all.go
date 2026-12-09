package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// EscapeCommand routes every wired agent around Cortex. Every message that
	// tells the user Cortex is down names it.
	EscapeCommand = "cortex configure all disable"
	// EscapeHint is the escape text that the 502 body and the notification use.
	EscapeHint = "run: " + EscapeCommand + " (then restart your agent)"
	// AgentsDisabledFile, in ~/.cortex/, records the agents that
	// "cortex configure all disable" unwired. While it exists, the supervisor
	// sends no notification.
	AgentsDisabledFile = "agents-disabled.json"
	// ProxyDownFile, in ~/.cortex/, holds the cause of the last failed start.
	ProxyDownFile = "proxy-down.txt"
)

const configureAllUsage = `Usage: cortex configure all enable | disable

disable runs "cortex configure <agent> disable --yes" for each agent that is wired
to Cortex, and records those agents in ~/.cortex/` + AgentsDisabledFile + `.
enable runs "cortex configure <agent> enable --yes" for each recorded agent.
Both work while Cortex is down. Restart running agent sessions after each one.
`

// configureAgentRun is each agent's own configure command. A var so that tests
// can stub it.
var configureAgentRun = map[string]func(args []string, stdout, stderr io.Writer) int{
	"claude-code": runClaudeCode,
	"bob":         runBob,
	"opencode":    runOpenCode,
	"codex":       runCodex,
	"pi":          runPi,
}

// configureWired is wiredAgents. A var so that tests can stub it.
var configureWired = wiredAgents

// wiredAgents returns the agents that Cortex routes, in configureStatusFuncs
// order, each with configureOn (fully wired) or configurePartial.
func wiredAgents(home string) []configureStatus {
	var out []configureStatus
	for _, fn := range configureStatusFuncs() {
		r := fn(home)
		if r.Agent == "bob" {
			r.State = bobWiredState(home)
		}
		if r.Agent == "claude-code" && !claudeCodeWiredByCortex(home) {
			r.State = configureOff
		}
		if r.State == configureUnknown {
			r.State = wiredByOwnValues(home, r.Agent)
		}
		if r.State == configureOn || r.State == configurePartial {
			out = append(out, r)
		}
	}
	return out
}

// bobWiredState is Bob's state from its files only: the editor settings and the
// bob shell block in the rc file. Bob's status row also counts CORTEX_BOBSHELL,
// which a parent shell can pass down with no block in the rc file. Bob is fully
// wired when the rc file holds the block and the editor half is on or unknown (for
// example, no editor settings file). An unknown editor half with Cortex's default
// address in http.proxy is partly wired.
func bobWiredState(home string) configureState {
	ide, inRC := bobEditorState(home).State, bobShellInRC(home)
	switch {
	case inRC && (ide == configureOn || ide == configureUnknown):
		return configureOn
	case inRC || ide == configureOn || ide == configurePartial:
		return configurePartial
	case ide == configureUnknown && bobEditorHasDefaultProxy(home):
		return configurePartial
	}
	return configureOff
}

// bobEditorHasDefaultProxy reports whether Bob's editor settings set http.proxy
// to Cortex's default address, which bobEditorState cannot compare when the
// config does not load.
func bobEditorHasDefaultProxy(home string) bool {
	path, err := bobSettingsPath(home)
	if err != nil {
		return false
	}
	doc, err := readSettings(path)
	if err != nil {
		return false
	}
	s, ok := doc[bobProxyKey].(string)
	return ok && bobIsDefaultProxy(s)
}

// wiredByOwnValues decides Codex and OpenCode from their own values when their
// status row cannot, for example when Cortex's config does not load.
func wiredByOwnValues(home, agent string) configureState {
	var env map[string]string
	var keys []string
	var ours func(k, v string) bool
	switch agent {
	case "codex":
		f, err := parseCodexEnv(defaultCodexEnvPath(home))
		if err != nil {
			return configureOff
		}
		env, keys = map[string]string{}, codexKeys
		for _, k := range keys {
			env[k], _ = f.get(k)
		}
		ours = func(k, v string) bool { return codexIsOurs(k, v, nil) }
	case "opencode":
		bin, err := configureFindOpenCode()
		if err != nil {
			return configureOff
		}
		if env, err = openCodeServiceEnv(bin); err != nil {
			return configureOff
		}
		keys = openCodeKeys
		ours = func(k, v string) bool { return openCodeIsOurs(k, v, nil) }
	default:
		return configureOff
	}
	for _, k := range keys {
		if v := env[k]; v != "" && ours(k, v) {
			return configurePartial
		}
	}
	return configureOff
}

// claudeCodeWiredByCortex reports whether Cortex wrote some of Claude Code's
// settings: the ownership record has an entry for the settings file, or a managed
// key holds a Cortex value. Claude Code's status row counts the keys only.
func claudeCodeWiredByCortex(home string) bool {
	settings := filepath.Join(home, settingsRel)
	if st, err := readState(filepath.Join(home, stateRel)); err == nil && recordFor(st, settings) != nil {
		return true
	}
	doc, err := readSettings(settings)
	if err != nil {
		return false
	}
	env := envStrings(doc)
	return slices.ContainsFunc(managedKeys, func(k string) bool {
		v, ok := env[k]
		return ok && isCortexValue(k, v)
	})
}

// fullyWired reports whether wiredAgents gives agent as configureOn.
func fullyWired(home, agent string) bool {
	return slices.ContainsFunc(configureWired(home), func(r configureStatus) bool {
		return r.Agent == agent && r.State == configureOn
	})
}

func agentNames(rows []configureStatus) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Agent)
	}
	return out
}

func bobShellInRC(home string) bool {
	path, advise, readErr := rcResolve(home, os.Getenv("SHELL"))
	if advise != nil || readErr != nil {
		return false
	}
	b, err := os.ReadFile(path) //nolint:gosec // the user's own rc file
	return err == nil && strings.Contains(string(b), bobShellMarkerStart)
}

// wiredAgentsNote tells the user which agents fail while Cortex is down, and
// how to route them around it. It is "" when no agent is wired.
func wiredAgentsNote(home string) string {
	agents := agentNames(configureWired(home))
	if len(agents) == 0 {
		return ""
	}
	return "These agents are wired to Cortex and fail while it is down: " + strings.Join(agents, ", ") + ".\n" +
		"  To route them around Cortex: " + EscapeCommand + " (then restart them)\n"
}

type agentsRecord struct {
	Agents []string `json:"agents"`
}

func readAgentsRecord(path string) ([]string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // ~/.cortex/agents-disabled.json
	if err != nil {
		return nil, err
	}
	var r agentsRecord
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return r.Agents, nil
}

func writeAgentsRecord(path string, agents []string) error {
	b, err := json.Marshal(agentsRecord{Agents: agents})
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'), 0o600)
}

// forgetDisabledAgent removes agent from the record that "all disable" wrote,
// when the agent is fully wired again. The supervisor sends no notification
// while the record exists. The record goes when it is empty. A record that does
// not parse stays as it is.
func forgetDisabledAgent(home, agent string, stderr io.Writer) {
	if home == "" {
		return
	}
	path := filepath.Join(home, ".cortex", AgentsDisabledFile)
	record, err := readAgentsRecord(path)
	if err != nil || !slices.Contains(record, agent) || !fullyWired(home, agent) {
		return
	}
	record = slices.DeleteFunc(record, func(a string) bool { return a == agent })
	if len(record) == 0 {
		err = os.Remove(path)
	} else {
		err = writeAgentsRecord(path, record)
	}
	if err != nil {
		fmt.Fprintf(stderr, "cortex: cannot update %s: %v\n", path, err)
	}
}

// runConfigureAll is "cortex configure all enable|disable" (#1738).
func runConfigureAll(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 {
		switch args[0] {
		case "-h", "--help", "help":
			fmt.Fprint(stdout, configureAllUsage)
			return 0
		case "enable", "disable":
		default:
			args = nil
		}
	}
	if len(args) != 1 {
		fmt.Fprint(stderr, configureAllUsage)
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		fmt.Fprintf(stderr, "cortex: cannot determine your home directory: %v\n", err)
		return 1
	}
	recordPath := filepath.Join(home, ".cortex", AgentsDisabledFile)
	old, err := readAgentsRecord(recordPath)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		if args[0] == "enable" {
			fmt.Fprintf(stderr, "cortex: no record of agents that \"%s\" unwired.\n"+
				"  To wire one agent: cortex configure <agent> enable\n", EscapeCommand)
			return 1
		}
	default:
		// Do not write over a record that cannot be read: it holds agents to wire again.
		fmt.Fprintf(stderr, "cortex: cannot read the record: %v\n  Fix or remove that file, then run this again.\n", err)
		return 1
	}

	if args[0] == "disable" {
		return configureAllDisable(home, recordPath, old, stdout, stderr)
	}
	return configureAllEnable(home, recordPath, old, stdout, stderr)
}

func configureAllDisable(home, recordPath string, old []string, stdout, stderr io.Writer) int {
	wired := agentNames(configureWired(home))
	if len(wired) == 0 {
		fmt.Fprintln(stdout, "No agent is wired to Cortex.")
		return 0
	}
	code := 0
	record := slices.Clone(old)
	for _, a := range wired {
		if configureAgentRun[a]([]string{"disable", "--yes"}, stdout, stderr) != 0 {
			code = 1
			continue
		}
		record = append(record, a)
	}
	slices.Sort(record)
	record = slices.Compact(record)
	if len(record) > 0 {
		if err := writeAgentsRecord(recordPath, record); err != nil {
			fmt.Fprintf(stderr, "cortex: cannot write %s: %v\n", recordPath, err)
			code = 1
		}
	}
	fmt.Fprintln(stdout, "Running agent sessions keep the old proxy setting: restart them.")
	fmt.Fprintln(stdout, "To wire them again: cortex configure all enable")
	return code
}

func configureAllEnable(home, recordPath string, record []string, stdout, stderr io.Writer) int {
	var failed []string
	code := 0
	for _, a := range record {
		run := configureAgentRun[a]
		if run == nil {
			fmt.Fprintf(stderr, "cortex: the record names an unknown agent %q\n", a)
			failed = append(failed, a)
			continue
		}
		if run([]string{"enable", "--yes"}, stdout, stderr) != 0 {
			code = 1
			// A shell-only Bob fails on its editor half but writes its shell half.
			// An agent that wiredAgents gives as configureOn leaves the record.
			if !fullyWired(home, a) {
				failed = append(failed, a)
			}
		}
	}
	if len(failed) == 0 {
		if err := os.Remove(recordPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "cortex: cannot remove %s: %v\n", recordPath, err)
			return 1
		}
		fmt.Fprintln(stdout, "Running agent sessions keep the old proxy setting: restart them.")
		return code
	}
	if err := writeAgentsRecord(recordPath, failed); err != nil {
		fmt.Fprintf(stderr, "cortex: cannot write %s: %v\n", recordPath, err)
	}
	fmt.Fprintf(stderr, "cortex: these agents are not wired again: %s\n", strings.Join(failed, ", "))
	return 1
}
