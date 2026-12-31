package cli

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/checklist"
)

const uninstallUsage = `cortex uninstall — remove Cortex from this machine, after one question

Usage:
  cortex uninstall [--yes] [--purge]

Unroutes Claude Code, OpenCode, Codex, IBM Bob, and the bob and pi shell functions and
Pi's session extension where Cortex routed them; stops and removes the service, or the background proxy; removes the PATH
lines setup added, unless other tools in ~/.local/bin still need them; and
removes agentop, cortex, cortex-session-dump and cortex-gateway from
~/.local/bin. ~/.cortex stays unless --purge. What to remove is read from disk, not from a record of
the install. A removal that fails is reported with its fix and the rest still
run, but ~/.cortex then stays; the end lists what was left behind. ~/.cortex also
stays when a setting still points into it afterwards — one left in place, or one
restored to a value of your own under there — because deleting it would leave that
tool trusting a file that is gone.

Run it in a terminal of your own. Run by an agent (Claude Code, Codex, OpenCode, Bob
Shell, or an editor's extension such as IBM Bob's), or with a proxy variable naming
Cortex's proxy, as under cortex exec, it removes nothing: it would stop the proxy that
program sends its requests through. It names the command to run.

  --yes, -y   do not ask; needed when there is no terminal
  --purge     delete ~/.cortex too: config, CA, logs, usage and session history

Exit status: 0 removed, or nothing to remove; 1 something was left behind, or an
agent runs it; 2 usage; 3 declined, or no terminal to ask on.
`

type uninstallOptions struct{ yes, purge bool }

// removal is one thing uninstall takes away. run returns its ✓ detail, and
// anything it could not remove as the line the ending lists under "Left behind".
// A non-nil err marks the row ✗, with a fix: line for each of its remedies: the
// ones the error carries, from withFixes, or else fix. The run still carries on
// to the next removal.
type removal struct {
	label        string         // checklist label: "unrouted", "stopped", "PATH", "removed", "purged", "bob shell"
	item         checklist.Item // the consent row
	run          func(act *checklist.Running) (detail string, left []string, err error)
	fix          remedy // for a failure whose error carries no remedy of its own
	dropsAgentop bool   // it removes agentop, so a fix before it cannot use agentop
	unlessFailed bool   // skipped, and left behind, once a removal before it has failed
	keep         *kept  // set on a row that removes nothing: it has no consent row and no run
	// needsCortexDir is why --purge must keep ~/.cortex: what this removal leaves
	// behind still points into it, as a phrase for the kept row's "why". Empty when
	// nothing does. Decided at plan time, with the rest of this list, so the consent
	// row never offers to delete a directory the run then keeps.
	needsCortexDir string
}

// kept is a thing uninstall leaves on purpose, and why, as it leaves ~/.cortex
// without --purge: it is not left behind, and does not change the exit status.
// why is the whole clause after "Kept: <what>: ", so a row can give its own
// reason rather than one phrasing having to fit every keeper.
//
// left marks one uninstall cannot finish: the row is ! with a fix: line for each
// of fix, and left is its line under "Left behind", so the run exits 1.
type kept struct {
	what, why string
	left      string
	fix       []string
}

// remedy finishes by hand what a removal could not: with agentop, which puts
// back what Cortex recorded, while agentop stays installed; and without it, as
// uninstall removes agentop near the end. byHand is never empty; a fix done in
// steps has a line for each, each drawn as a fix: row.
type remedy struct{ agentop, byHand string }

// manual is a remedy that needs no agentop.
func manual(cmd string) remedy { return remedy{byHand: cmd} }

// line is the remedy as its fix: line prints it, given whether agentop will still
// be there to run it.
func (r remedy) line(agentop bool) string {
	if agentop && r.agentop != "" {
		return r.agentop
	}
	return r.byHand
}

// unfinished is a removal's error with the remedies for what it left.
type unfinished struct {
	err   error
	fixes []remedy
}

func (u *unfinished) Error() string { return u.err.Error() }
func (u *unfinished) Unwrap() error { return u.err }

// withFixes is err carrying fixes, the remedies for what it left: nil when err is.
func withFixes(err error, fixes ...remedy) error {
	if err == nil {
		return nil
	}
	return &unfinished{err: err, fixes: fixes}
}

// fixesFor are the remedies for err, the failure of r's run.
func (r removal) fixesFor(err error) []remedy {
	var u *unfinished
	if errors.As(err, &u) && len(u.fixes) > 0 {
		return u.fixes
	}
	return []remedy{r.fix}
}

// uninstallRemovalsHook lets tests inject a failure into the real removal list.
var uninstallRemovalsHook = func(r []removal) []removal { return r }

// uninstallFindOpenCode finds the opencode CLI the OpenCode row changes OpenCode
// with. A var so a test names a fake one, or none: no test may run the real one.
var uninstallFindOpenCode = findOpenCode

// uninstallSignals is the channel Ctrl-C and SIGTERM arrive on, and the func that
// stops them arriving: setupSignals' seam, for uninstall's tests.
var uninstallSignals = func() (<-chan os.Signal, func()) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	return c, func() { signal.Stop(c) }
}

// uninstallAnimate reports whether the screen animates on w: on a terminal. A var
// so a test can see the cursor the spinner hides come back.
var uninstallAnimate = isTerminal

// uninstallConfirm asks uninstall's one question, on /dev/tty as setup asks
// its own. A var for the reason claudeCodeConfirm gives.
var uninstallConfirm = func(w io.Writer) bool {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return false
	}
	defer func() { _ = tty.Close() }()
	return uninstallConfirmFrom(tty, w)
}

// uninstallConfirmFrom reads the answer. Only y or yes goes ahead: unlike setup's
// question, this one deletes, so Enter and EOF are no.
func uninstallConfirmFrom(r io.Reader, w io.Writer) bool {
	return askYesNo(r, w, "  Continue? [y/N] ", false)
}

// parseUninstallFlags parses uninstall's flags. -h or --help is flag.ErrHelp; any
// other error has been written to stderr with the usage.
func parseUninstallFlags(args []string, stderr io.Writer) (uninstallOptions, error) {
	var o uninstallOptions
	fs := newFlagSet("uninstall", stderr)
	fs.Usage = func() {} // printed from Parse's result, on stdout for -h, as setup's is
	fs.BoolVar(&o.yes, "yes", false, "")
	fs.BoolVar(&o.yes, "y", false, "")
	fs.BoolVar(&o.purge, "purge", false, "")
	if err := fs.Parse(args); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(stderr, uninstallUsage) // under Parse's own line
		}
		return o, err
	}
	if fs.NArg() > 0 {
		err := fmt.Errorf("unexpected argument %q", fs.Arg(0))
		_, _ = fmt.Fprintf(stderr, "cortex: %v\n%s", err, uninstallUsage)
		return o, err
	}
	return o, nil
}

// uninstallRunner is what runs this uninstall, from uninstallRunBy.
type uninstallRunner struct {
	agent    string   // the agent's name, as it reads mid-sentence; "" when only vars say so
	inEditor bool     // agent is an editor, whose own terminals do not have its variable
	vars     []string // the proxy variables naming Cortex's proxy, when agent is ""
}

func (r uninstallRunner) found() bool { return r.agent != "" || len(r.vars) > 0 }

// uninstallRunBy says what runs this uninstall when uninstall would cut it off. Uninstall
// stops Cortex's proxy, so a program whose requests go through it loses its connection
// partway through, before it can see what uninstall did.
//
// An agent is known by a variable it sets for the commands it runs, whether or not
// Cortex routes it. Bob Shell sets BOBSHELL_CLI only for the commands typed after its
// "!", not for those its agent runs, which the proxy check below finds. Every editor
// built on VS Code sets VSCODE_CRASH_REPORTER_PROCESS_TYPE=extensionHost, on every
// platform, for the process that runs its extensions, and so for each command an
// extension runs, as IBM Bob's agent runs every command. The editor's own terminals do
// not have it. Which editor it is shows only on macOS, in __CFBundleIdentifier.
//
// With no agent's variable, vars are the proxy variables naming Cortex's proxy, which
// the commands of every program started with cortex exec inherit, as Bob Shell's and
// Pi's do. Cortex's proxy is the forward proxy the config at cfgPath names, and also the
// default address, which the proxy serves when no config loads and which a proxy started
// before the config moved it still has. Each is compared by host and port, with the
// loopback spellings as one host (sameProxy): the port can be anything a user set.
func uninstallRunBy(cfgPath string) uninstallRunner {
	switch {
	case os.Getenv("CLAUDECODE") != "":
		return uninstallRunner{agent: "Claude Code"}
	case codexRunsThis():
		return uninstallRunner{agent: "Codex"}
	case openCodeRunsThis():
		return uninstallRunner{agent: "OpenCode"}
	case os.Getenv("BOBSHELL_CLI") != "":
		return uninstallRunner{agent: "Bob Shell"}
	case os.Getenv("VSCODE_CRASH_REPORTER_PROCESS_TYPE") == "extensionHost":
		if os.Getenv("__CFBundleIdentifier") == "com.ibm.software.bob" {
			return uninstallRunner{agent: "IBM Bob", inEditor: true}
		}
		return uninstallRunner{agent: "your editor", inEditor: true}
	}
	cortexProxies := []string{"http://" + defaultForwardAddr}
	if w, _, err := wantedFromConfig(cfgPath); err == nil && w[envProxy] != "" {
		cortexProxies = append(cortexProxies, w[envProxy])
	}
	var r uninstallRunner
	for _, k := range execProxyVars {
		v := os.Getenv(k)
		if slices.ContainsFunc(cortexProxies, func(p string) bool { return sameProxy(v, p) }) {
			r.vars = append(r.vars, k)
		}
	}
	return r
}

// refuseUninstallFromInside refuses, before anything but the config is read and before
// anything is changed, an uninstall that uninstallRunBy says would cut off what runs it,
// and names the command to run from a terminal instead. There is no flag to go ahead: the
// run would stop the proxy midway.
func refuseUninstallFromInside(opts uninstallOptions, cfgPath string, stderr io.Writer) bool {
	r := uninstallRunBy(cfgPath)
	if !r.found() {
		return false
	}
	cmd := "cortex uninstall"
	if opts.purge {
		cmd += " --purge"
	}
	switch {
	case r.inEditor:
		// An editor re-reads its proxy setting, which uninstall removes first, so only a
		// request open as the proxy stops is lost: "may", not "loses its connection".
		_, _ = fmt.Fprintf(stderr, "cortex: Nothing was removed.\n"+
			"  %[1]s itself is running this command, and uninstalling stops Cortex's proxy,\n"+
			"  which %[2]s may send its requests through.\n"+
			"  To finish, run this in a terminal, which can be one in %[2]s:\n"+
			"    %[3]s\n", upperFirst(r.agent), r.agent, cmd)
	case r.agent != "":
		_, _ = fmt.Fprintf(stderr, "cortex: Nothing was removed.\n"+
			"  %[1]s itself is running this command, and uninstalling stops Cortex's proxy,\n"+
			"  so %[1]s loses its connection if its requests go through Cortex.\n"+
			"  To finish, run this in a terminal outside %[1]s:\n"+
			"    %[2]s\n", r.agent, cmd)
	default:
		_, _ = fmt.Fprintf(stderr, "cortex: Nothing was removed.\n"+
			"  This command runs with %[1]s=%[2]s, which is Cortex's proxy,\n"+
			"  so a program that sends its requests through Cortex runs it, such as Bob Shell or Pi\n"+
			"  started with cortex exec, and uninstalling stops that proxy.\n"+
			"  To finish, run this in a terminal outside that program:\n"+
			"    %[3]s\n"+
			"  If you set %[1]s in this shell yourself, run this first: unset %[4]s\n",
			r.vars[0], os.Getenv(r.vars[0]), cmd, strings.Join(r.vars, " "))
	}
	return true
}

// upperFirst is s with its first letter upper case, for a name that starts a sentence.
func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// runUninstall plans every removal from what is on disk, asks once, then runs
// each, carrying on past a failure.
//
// Ctrl-C and SIGTERM are caught, as setup catches them, rather than killing
// uninstall: dying of one would skip the deferred Close and leave the cursor the
// spinner hid hidden. Before the removals a signal is a decline, as at setup's
// prompt. During them, the removal running finishes, as there is nothing to roll
// back, and the rest are skipped and listed as left behind.
func runUninstall(args []string, stdout, stderr io.Writer) int {
	opts, err := parseUninstallFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprint(stdout, uninstallUsage)
		return 0
	}
	if err != nil {
		return 2
	}
	sigs, stopSignals := uninstallSignals()
	defer stopSignals()
	env, err := newSetupEnv(setupOptions{})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "cortex: %v\n", err)
		return 1
	}
	if refuseUninstallFromInside(opts, env.configPath(), stderr) {
		return 1
	}
	ui := checklist.New(stdout, uninstallAnimate(stdout))
	defer ui.Close()
	ui.Header("rosso cortex · uninstall", version+" · "+env.goos+"/"+runtime.GOARCH)
	ui.Blank()

	dir := env.tilde(env.cortexDir)
	_, statErr := os.Lstat(env.cortexDir)
	keeps := statErr == nil && !opts.purge // ~/.cortex is there, and stays
	removals := uninstallRemovalsHook(planUninstall(env, opts))
	var items []checklist.Item
	var kepts []*kept
	for _, r := range removals {
		if r.keep != nil {
			kepts = append(kepts, r.keep)
		} else {
			items = append(items, r.item)
		}
	}
	if len(items) == 0 {
		ui.Plain("Nothing to uninstall.")
		code := 0
		for _, k := range kepts {
			ui.Plain("Kept " + k.what + ": " + k.why)
			for _, f := range k.fix {
				ui.Remedy("fix: ", f)
			}
			if k.left != "" {
				code = 1
			}
		}
		if keeps {
			ui.Plain(dir + " is still here (config, CA, logs, usage and session history): rm -rf " + dir)
		}
		return code
	}
	ui.Consent(items)
	ui.Blank()
	for _, k := range kepts {
		ui.Faint("Kept: " + k.what + ": " + k.why)
	}
	if keeps {
		ui.Faint("Kept: " + dir + " (config, CA, logs, usage and session history) — add --purge to delete it")
	}
	if keeps || len(kepts) > 0 {
		ui.Blank()
	}
	if !opts.yes {
		if !setupHasTerminal() {
			ui.Plain("Not changed: no terminal to ask on. Re-run with --yes.")
			return exitDeclined
		}
		// Read aside, so a Ctrl-C at the prompt declines rather than waiting on the
		// terminal. The reader is left blocked: uninstall exits soon after.
		answer := make(chan bool, 1)
		go func() { answer <- uninstallConfirm(stdout) }()
		select {
		case yes := <-answer:
			if !yes {
				ui.Plain("Not changed.")
				return exitDeclined
			}
		case <-sigs:
			ui.Blank() // ends the prompt's line
			ui.Plain("Not changed.")
			return exitDeclined
		}
		ui.Blank()
	}
	select {
	case <-sigs: // one while planning, under --yes; the prompt reads its own
		ui.Plain("Not changed.")
		return exitDeclined
	default:
	}

	left, failed, interrupted := applyRemovals(env, ui, removals, sigs)
	ui.Blank()
	if interrupted {
		ui.Plain("Interrupted.")
	}
	if failed || len(left) > 0 {
		if len(left) > 0 {
			ui.Plain("Left behind:")
			for _, l := range left {
				ui.Plain("  " + l)
			}
		}
		return 1
	}
	ui.Plain("Uninstalled.")
	if keeps {
		// agentop is gone by now, so the line names a shell command, not one of its own.
		ui.Plain("Kept " + dir + ". Delete it with: rm -rf " + dir)
	}
	return 0
}

// applyRemovals runs each removal in order, never stopping at a failure, and
// draws its row: running while it runs, on a terminal; then ✓ with its detail, !
// when it left something behind without failing, ✗ with its error and a fix:
// line for each remedy. A detail's lines after the first are faint rows under it.
// A signal stops it once the removal running has finished: the ones after it are
// left, and listed as such.
//
// A fix uses agentop only when agentop is in the bin dir and no removal still to
// run takes it away: the user reads the fix once uninstall has finished.
func applyRemovals(env *setupEnv, ui *checklist.UI, removals []removal, sigs <-chan os.Signal) (left []string, failed, interrupted bool) {
	for i, r := range removals {
		if i > 0 {
			select {
			case <-sigs:
				for _, s := range removals[i:] {
					if s.keep == nil {
						left = append(left, "not removed (interrupted): "+s.label+" "+s.item.What)
					} else if s.keep.left != "" {
						left = append(left, s.keep.left)
					}
				}
				return left, failed, true
			default:
			}
		}
		if r.keep != nil && r.keep.left != "" {
			ui.Advise(r.label, "kept "+r.keep.what+": "+r.keep.why, r.keep.fix...)
			left = append(left, r.keep.left)
			continue
		}
		if r.keep != nil {
			ui.Already(r.label, "kept "+r.keep.what+": "+r.keep.why)
			continue
		}
		if r.unlessFailed && failed {
			ui.Advise(r.label, "kept "+r.item.What+", as a removal above failed")
			left = append(left, r.item.What+" — once the fixes above are done: "+r.fix.byHand)
			continue
		}
		act := ui.Start(r.label)
		detail, l, err := r.run(act)
		left = append(left, l...)
		if err != nil {
			failed = true
			reason, rest := errorLines(err)
			for j := range rest {
				rest[j] = env.tildeText(rest[j])
			}
			act.Fail(env.tildeText(reason), rest...)
			agentop := isExecutable(filepath.Join(env.binDir, "agentop")) &&
				!slices.ContainsFunc(removals[i+1:], func(later removal) bool { return later.dropsAgentop })
			for _, f := range r.fixesFor(err) {
				for _, l := range strings.Split(f.line(agentop), "\n") { // one fix, in steps
					ui.Remedy("fix: ", l)
				}
			}
			continue
		}
		first, notes, _ := strings.Cut(detail, "\n")
		if len(l) > 0 {
			act.Advise(first)
		} else {
			act.Done(first)
		}
		for _, n := range strings.Split(notes, "\n") {
			if n != "" {
				ui.Faint("    " + n)
			}
		}
	}
	return left, failed, false
}

// planUninstall is every removal whose thing is on disk, in the spec's order.
// Each one's inputs are read now, before anything runs: --purge deletes
// ~/.cortex last, and the Claude Code plan and bobWanted read its state record
// and config, as the service paths read the config. A run uses what its plan read.
func planUninstall(env *setupEnv, opts uninstallOptions) []removal {
	rs := planUnrouteClaudeCode(env)
	if r, ok := planUnrouteOpenCode(env); ok {
		rs = append(rs, r)
	}
	rs = append(rs, planUnrouteCodex(env)...)
	for _, plan := range []func(*setupEnv) (removal, bool){planUnrouteBob, planRemoveBobShell, planRemovePiShell, planRemovePiExtension, planStopService} {
		if r, ok := plan(env); ok {
			rs = append(rs, r)
		}
	}
	rs = append(rs, planRemovePATH(env)...)
	if r, ok := planRemoveBinaries(env); ok {
		rs = append(rs, r)
	}
	if opts.purge {
		if r, ok := planPurge(env, cortexDirNeededBy(rs)); ok {
			rs = append(rs, r)
		}
	}
	return rs
}

// cortexDirNeededBy is why --purge must keep ~/.cortex, from the removals planned
// before it: the reasons each one gives for what it leaves pointing into the
// directory, in their order. Empty when none does, which is the usual answer.
func cortexDirNeededBy(rs []removal) []string {
	var why []string
	for _, r := range rs {
		if r.needsCortexDir != "" {
			why = append(why, r.needsCortexDir)
		}
	}
	return why
}

// planUnrouteClaudeCode is a removal for each settings file Cortex routed: each
// one enable's record names, which --settings may have made a project's, and
// ~/.claude/settings.json when its own HTTPS_PROXY is Cortex's. The record is read
// now. A file the record does not name is unrouted only when its proxy is
// Cortex's: disable without the record deletes every managed key, a corporate
// proxy and CA included. An older relative entry names a file uninstall cannot
// find, so its row names it, keeps it and the earlier values it holds, and is
// left behind. A record that is there but cannot be read is kept, and so is
// ~/.cortex under --purge: see keepUnreadableRecord.
func planUnrouteClaudeCode(env *setupEnv) []removal {
	state, def := filepath.Join(env.home, stateRel), filepath.Join(env.home, settingsRel)
	named, older := recordedFiles(env)
	var rs []removal
	_, recErr := readState(state)
	if recErr != nil {
		rs = append(rs, keepUnreadableRecord(env, state, recErr))
	}
	for _, s := range named {
		rs = append(rs, unrouteClaudeCode(env, s, state))
	}
	if !slices.ContainsFunc(named, func(s string) bool { return samePath(s, def) }) && cortexProxyIn(env, def) {
		// Without a record of its own: it restores nothing, and leaves the record
		// alone unless the record names no file. An unreadable record stays too.
		record := ""
		if len(named) == 0 && recErr == nil {
			record = state
		}
		rs = append(rs, unrouteClaudeCode(env, def, record))
	}
	for _, rel := range older {
		rs = append(rs, keepOlderEntry(env, rel, state))
	}
	return rs
}

// keepOlderEntry is the row for an older relative entry. agentop is gone by the
// time the user reads it, so its fix is by hand. Uninstall cannot read that
// file, so the fix reads the entry: "written" names each key and the value Cortex
// set, so a key holding another value is kept. An entry from before v0.9.0 has no
// "written", and its keys are Cortex's while they point at Cortex or hold the value
// an older enable wrote for a retired key, as disable reads it.
func keepOlderEntry(env *setupEnv, rel, state string) removal {
	entry := "the record's entry for " + rel
	remove := `remove each "env" key whose value is still the one under "written" in that entry, and keep any that differ`
	st, _ := readState(state)
	if e := recordFor(st, rel); e != nil && e.Written == nil {
		remove = `remove each "env" key whose "prior" in that entry is null, if it still points at Cortex's proxy or at ` +
			env.tilde(filepath.Join(env.cortexDir, "ca"))
		for _, k := range slices.Sorted(maps.Keys(retiredKeys)) {
			remove += ", or is " + k + "=" + retiredKeys[k]
		}
	}
	fix := []string{
		"in " + rel + ", " + remove,
		`and restore each key whose "prior" in that entry is not null`,
		"then delete " + entry + " from " + env.tilde(state),
	}
	return removal{
		label: "unrouted",
		keep: &kept{
			what: entry,
			why:  "an older cortex recorded it without its directory, so uninstall cannot find that project's file",
			left: rel + " in the project an older cortex enabled it in",
			fix:  fix,
		},
		needsCortexDir: entry + " holds that file's earlier values",
	}
}

// keepUnreadableRecord is the row for an ownership record that is there and cannot
// be read. Uninstall then cannot find the project files the record names, which
// can still point into ~/.cortex, and the record is the only copy of what each file
// held before enable. So the record stays, and --purge keeps ~/.cortex for it (#1955).
func keepUnreadableRecord(env *setupEnv, state string, err error) removal {
	rec := env.tilde(state)
	return removal{
		label: "unrouted",
		keep: &kept{
			what: "Cortex's Claude Code record " + rec,
			why:  "uninstall cannot read it, so it cannot find every settings file Cortex changed or put back what they held (" + err.Error() + ")",
			left: rec,
			fix: []string{
				`in each settings file ` + rec + ` names, restore each "env" key whose "prior" is not null, and remove each other key that still points at Cortex`,
				"then delete " + rec,
			},
		},
		needsCortexDir: rec + " cannot be read and holds what Claude Code's settings files had before enable",
	}
}

// unrouteClaudeCode is disable for one settings file, planned now. state is the
// record disable restores from and then deletes, or "" for none. The record is
// read as the removal runs, which is first, before --purge could delete it.
func unrouteClaudeCode(env *setupEnv, settings, state string) removal {
	pl, planErr := planClaudeCodeDisable(settings, state)
	where := ""
	if settings != filepath.Join(env.home, settingsRel) {
		where = " · " + env.tilde(settings)
	}
	keys := managedKeys // which are set is unknown when the file cannot be read
	if planErr == nil && len(pl.present)+len(pl.left) > 0 {
		// Only the keys disable itself would change: a left key goes in its own
		// line below, as removing it is the user's call and not part of the fix.
		keys = pl.present
	}
	disable := remedy{
		agentop: "cortex configure claude-code disable --settings " + env.shellPath(settings),
		byHand:  unrouteByHand(env, settings, state, keys, pl.left),
	}
	// Keys whose value is no longer the one enable wrote are the user's edit, so
	// disable leaves them: they are this row's "Left behind" rather than its ✗.
	leftNote := claudeCodeLeftNote(env, settings, pl.left)
	return removal{
		label:          "unrouted",
		item:           checklist.Item{Verb: "unroute", What: "Claude Code", Where: env.tilde(settings)},
		fix:            disable,
		needsCortexDir: claudeCodeNeedsCortexDir(env, settings, pl),
		run: func(*checklist.Running) (string, []string, error) {
			if planErr != nil {
				return "", []string{env.tilde(settings)}, planErr
			}
			if len(pl.present) == 0 {
				// Nothing of ours to take out: every managed key the file holds was
				// changed after enable, or it holds none — the file deleted, say.
				// applyClaudeCodeDisable touches nothing then, so the record it would
				// have deleted goes here. Left, doctor reads Claude Code as routed for
				// good, a left key or not: it answers from the record's existence.
				if state != "" {
					// This file's entry, or a record that names no file whole.
					drop, fix := removeIfExists, manual("rm "+env.shellPath(state))
					if pl.st != nil {
						drop = func(state string) error { return dropRecord(state, settings) }
					}
					if st, _ := readState(state); st != nil && len(st.OtherFiles) > 0 {
						// rm would take the other files' entries, which their own rows' fixes need.
						fix = remedy{agentop: disable.agentop, byHand: "in " + env.tilde(state) + ", delete the entry for " + env.tilde(settings)}
					}
					if err := drop(state); err != nil {
						return "", []string{env.tilde(state)}, withFixes(err, fix)
					}
				}
				if len(pl.left) > 0 {
					return "left " + someKeys(pl.left) + " as they are" + where, leftNote, nil
				}
				if state == "" {
					return "nothing routed in " + env.tilde(settings), nil, nil
				}
				return "removed Cortex's record (settings had nothing routed)", nil, nil
			}
			var errb bytes.Buffer
			restored, err := applyClaudeCodeDisable(pl, state, &errb)
			if err != nil {
				return "", []string{env.tilde(settings)}, err
			}
			// Not "no longer goes through Cortex" when a key was left: a left
			// HTTPS_PROXY still points somewhere, and the row would be claiming the
			// opposite of the note beside it. Disable's wording, for the same reason
			// it uses it — see claudeCodeDisable2's closing line.
			detail := "Claude Code no longer goes through Cortex" + where
			if len(pl.left) > 0 {
				detail = "removed what Cortex set" + where
			}
			if len(restored) > 0 {
				detail += " · restored your " + strings.Join(restored, ", ")
			}
			// Its warning, a record it could not read, as rows below.
			return detail + stderrNotes(env, errb.String()), leftNote, nil
		},
	}
}

// claudeCodeNeedsCortexDir is why --purge must keep ~/.cortex: the managed keys
// that will still name something inside it once disable has run. Empty when none
// will — a left HTTPS_PROXY is a port, not a path, and holds the directory back on
// its own account not at all.
//
// Five of the six managed keys point at a file under ~/.cortex, and --purge
// deletes that directory. Pointing at a file that is gone is quiet exactly where it
// is worst: NODE_EXTRA_CA_CERTS with a missing file is ignored silently — every
// request tunnels through unparsed and nothing looks wrong — while the four
// variables that REPLACE the trust store make every TLS call fail, from tools that
// never meant to talk to Cortex at all. So the directory stays, and the row names
// what is holding it.
//
// Two kinds of key end up there, and the second is the one that is easy to miss. A
// key disable LEAVES is one the user edited, so it keeps the edited value. A key
// disable RESTORES keeps whatever enable recorded as its prior — and that can be
// the user's own path under ~/.cortex, because isCortexValue accepts any such path
// as one of ours, so an enable over an edit like ~/.cortex/ca/mine.crt adopts the
// key and records the edit as the prior to hand back.
//
// Decided from the plan, which is read before any removal runs, so the consent row
// for --purge is never offered and then declined.
func claudeCodeNeedsCortexDir(env *setupEnv, settings string, pl claudeCodeDisablePlan) string {
	// What each managed key will be set to once disable has run. Absent means
	// disable removes it, which points nowhere and holds nothing back.
	after := map[string]string{}
	for _, k := range pl.left {
		after[k] = pl.env[k]
	}
	if pl.st != nil {
		for _, k := range pl.present {
			if p := pl.st.Prior[k]; p != nil {
				after[k] = *p
			}
		}
	}
	var keys []string
	for _, k := range managedKeys { // in managedKeys order, as the rest of the output is
		if pathUnder(env.cortexDir, after[k]) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	return someKeys(keys) + " in " + env.tilde(settings) + " still points into it"
}

// pathUnder reports whether p names dir or something inside it. Lexical, on cleaned
// paths, and absolute-only: enable writes absolute paths, so a relative value is
// somebody's edit in a form we cannot resolve from here and is not claimed to be
// under anything.
func pathUnder(dir, p string) bool {
	if dir == "" || p == "" || !filepath.IsAbs(p) || !filepath.IsAbs(dir) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(p))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// claudeCodeLeftNote is uninstall's "Left behind" line for the keys disable did not
// touch. Keys and the file, no values, as unrouteByHand names none: this text is
// printed at the end of a run and gets pasted.
func claudeCodeLeftNote(env *setupEnv, settings string, left []string) []string {
	if len(left) == 0 {
		return nil
	}
	return []string{someKeys(left) + " in " + env.tilde(settings) +
		", changed since Cortex set them — remove them by hand if you want them gone"}
}

// unrouteByHand is disable's edit to settings as fix lines, for when agentop is
// gone: the keys Cortex set, to remove; and, when the record holds an earlier
// value for some, those keys, to restore, and where the record is. It names no
// value, the record's least of all: a proxy URL can carry a password, and what a
// terminal shows gets pasted and logged. Each list names three keys, then "…", so
// a line stays near 120 columns. The record is read now, while it is there:
// --purge deletes it.
//
// left are the keys changed since enable, which disable does not touch and this
// does not tell the user to remove either — the value there is theirs, and the
// point of leaving it was not to decide for them. They get a line of their own
// instead, so a by-hand unroute does not quietly stop short of those keys.
func unrouteByHand(env *setupEnv, settings, state string, keys, left []string) string {
	var st *managedState
	if state != "" {
		st, _ = readState(state)
	}
	var remove, restore []string
	for _, k := range keys {
		if e := recordFor(st, settings); e != nil && e.Prior[k] != nil {
			restore = append(restore, k)
		} else {
			remove = append(remove, k)
		}
	}
	file := "in " + env.tilde(settings) + ", "
	var lines []string
	if len(remove) > 0 {
		lines = append(lines, file+`remove the "env" keys `+someKeys(remove))
		file = "and "
	}
	if len(restore) > 0 {
		lines = append(lines, file+"restore "+someKeys(restore)+" — your earlier values are in "+env.tilde(state))
		file = "and "
	}
	if len(left) > 0 {
		lines = append(lines, file+"decide about "+someKeys(left)+" — changed since Cortex set them, so they are yours")
	}
	return strings.Join(lines, "\n")
}

// someKeys names up to three of keys, then "…".
func someKeys(keys []string) string {
	if len(keys) > 3 {
		return strings.Join(keys[:3], ", ") + ", …"
	}
	return strings.Join(keys, ", ")
}

// planUnrouteOpenCode takes Cortex's values out of OpenCode's service environment,
// as configure opencode disable does, when it holds any. It is read now, through
// the opencode CLI, as is enable's record, which --purge deletes. With no CLI there
// is nothing to change it with; one that cannot read it fails the row only when
// that record says Cortex routed OpenCode. A service that runs is restarted after
// the change, as disable restarts it, so it drops the proxy that is about to stop.
func planUnrouteOpenCode(env *setupEnv) (removal, bool) {
	bin, err := uninstallFindOpenCode()
	if err != nil {
		return removal{}, false
	}
	state := filepath.Join(env.home, opencodeStateRel)
	want := map[string]string{}
	if w, _, err := wantedFromConfig(env.configPath()); err == nil {
		want = openCodeValues(w)
	}
	// The CLI is judged by Cortex's values, as runOpenCode has it judged.
	openCodeCLIWant = want
	defer func() { openCodeCLIWant = nil }()
	pl, planErr := planOpenCodeDisable(bin, state, want)
	if (planErr != nil && !fileExists(state)) || (planErr == nil && len(pl.present) == 0) {
		return removal{}, false
	}
	cli := env.shellPath(bin)
	where := "OpenCode's service environment"
	if svc, err := probeOpenCodeService(bin); err != nil {
		where += " · stops the service if it runs, interrupting its sessions"
	} else if svc.Running {
		where += " · restarts the service, interrupting its sessions"
	}
	return removal{
		label: "unrouted",
		item:  checklist.Item{Verb: "unroute", What: "OpenCode", Where: where},
		fix:   remedy{agentop: "cortex configure opencode disable", byHand: openCodeByHand(env, cli, pl, planErr == nil, state)},
		run: func(*checklist.Running) (string, []string, error) {
			openCodeCLIWant = want
			defer func() { openCodeCLIWant = nil }()
			left := []string{"Cortex's values in OpenCode's service environment"}
			if planErr != nil {
				return "", left, planErr
			}
			svc, err := probeOpenCodeService(bin)
			running := err == nil && svc.Running
			var errb bytes.Buffer
			restored, _, err := applyOpenCodeDisable(pl, state, &errb)
			if err != nil {
				if cause := errors.Unwrap(err); cause != nil {
					err = cause // not disable's "run agentop configure opencode disable again": agentop goes
				}
				return "", left, err
			}
			detail := "OpenCode's service environment no longer routes it through Cortex"
			if len(restored) > 0 {
				detail += " · restored your " + strings.Join(restored, ", ")
			}
			notes := stderrNotes(env, errb.String())
			if running {
				if _, err := openCodeRun(bin, "service", "restart"); err != nil {
					return detail + notes, []string{"OpenCode's service, which may still run with Cortex's proxy — restart it: " + cli + " service restart"}, nil
				}
				detail += " · restarted its service"
			}
			return detail + notes, nil, nil
		},
	}, true
}

// openCodeByHand is the OpenCode row's change as fix lines, for when agentop is
// gone: a line per key to unset, or to set back where enable's record holds an
// earlier value, then the restart. It names no value, as unrouteByHand names none.
// Without a plan, from an environment the CLI could not read, which keys hold
// Cortex's values is for the user to see.
func openCodeByHand(env *setupEnv, cli string, pl openCodeDisablePlan, planned bool, state string) string {
	restart := "then, if OpenCode's service runs: " + cli + " service restart"
	if !planned {
		return "see which of " + strings.Join(openCodeKeys, ", ") + " hold Cortex's values: " + cli + " service get env\n" +
			"and unset each of those: " + cli + " service unset env <name>\n" + restart
	}
	var lines []string
	for _, k := range pl.present {
		if openCodePrior(pl.st, k) != nil {
			lines = append(lines, "set "+k+" back to your earlier value, in "+env.tilde(state)+": "+cli+" service set env "+k+" <value>")
		} else {
			lines = append(lines, cli+" service unset env "+k)
		}
	}
	return strings.Join(append(lines, restart), "\n")
}

// planUnrouteCodex is a removal for each dotenv file Cortex routed Codex through, as
// planUnrouteClaudeCode is for Claude Code's settings files: the one enable's record
// names, which --env or a CODEX_HOME may have put anywhere, and the default file
// ($CODEX_HOME/.env, else ~/.codex/.env) when one of its proxy lines is the proxy enable
// would write now. A file the record does not name is unrouted only then: disable
// without the record removes every managed key, a corporate proxy and CA included. The
// record is read now, before --purge can delete it.
func planUnrouteCodex(env *setupEnv) []removal {
	state, def := filepath.Join(env.home, codexStateRel), defaultCodexEnvPath(env.home)
	// Absolute, as enable now records it: a relative CODEX_HOME names a file relative to
	// the directory uninstall runs from, which is not the one Codex runs in.
	if abs, err := filepath.Abs(def); err == nil {
		def = abs
	}
	// Read without enable's refusals: a bridge turned off since enable changes nothing
	// about what enable wrote (codexValues).
	want := codexValues(env.configPath())
	named := ""
	st, recErr := readState(state)
	if st != nil {
		named = st.Settings
	}
	var rs []removal
	if recErr != nil {
		rs = append(rs, keepUnreadableCodexRecord(env, state, recErr))
	}
	switch {
	case named == "":
	case !filepath.IsAbs(named):
		rs = append(rs, keepRelativeCodexEntry(env, named, state))
	default:
		rs = append(rs, unrouteCodex(env, named, state, want))
	}
	if (named == "" || !filepath.IsAbs(named) || !samePath(named, def)) && codexProxyIn(def, want) {
		// Without a record of its own: it restores nothing, and leaves the record alone
		// unless the record names no file.
		record := ""
		if named == "" && recErr == nil {
			record = state
		}
		rs = append(rs, unrouteCodex(env, def, record, want))
	}
	return rs
}

// keepUnreadableCodexRecord is the row for Codex's record when it is there and cannot be
// read, as keepUnreadableRecord is for Claude Code's (#1955).
func keepUnreadableCodexRecord(env *setupEnv, state string, err error) removal {
	rec := env.tilde(state)
	return removal{
		label: "unrouted",
		keep: &kept{
			what: "Codex's record " + rec,
			why:  "uninstall cannot read it, so it cannot find the file Cortex changed (" + err.Error() + ")",
			left: rec,
			fix: []string{
				`in the file ` + rec + ` names under "settings", restore each key whose "prior" is not null, and remove each other line of ` +
					strings.Join(codexKeys, ", ") + " that still points at Cortex",
				"then stop Codex's auto-updater and wait for it to exit: " + codexUpdaterStopByHand + "; " + codexUpdaterWaitByHand,
				"then, if Codex's app-server runs: " + codexHomeEnv + "=<that file's directory> " + codexDaemonRestartCmd,
				"then delete " + rec,
			},
		},
		needsCortexDir: rec + " cannot be read and names a file that may still point into it",
	}
}

// keepRelativeCodexEntry is the row for a record that names its dotenv file by a relative
// path, as an agentop before this one recorded `enable --env .env` or a relative
// CODEX_HOME. The path is relative to the directory enable ran in, which the record does
// not keep, so uninstall cannot find the file, and opening the path from its own directory
// would change some other project's file of that name (#1781 review). It is kept, with
// the fix by hand, as keepOlderEntry keeps Claude Code's relative entries; so is ~/.cortex,
// since that file's SSL_CERT_FILE may name the CA bundle there.
func keepRelativeCodexEntry(env *setupEnv, rel, state string) removal {
	fix := strings.Split(codexByHand(env, rel, nil), "\n")
	fix[0] = "in the directory you enabled Codex in, " + fix[0]
	// The restart names that file's Codex home relatively too, so it holds only from there
	// (#1781 review). The updater's stop matches by command line, from anywhere.
	fix[2] = strings.Replace(fix[2], "then, if", "then, from that directory, if", 1)
	return removal{
		label: "unrouted",
		keep: &kept{
			what: "Codex's record of " + rel,
			why:  "an older cortex recorded it without its directory, so uninstall cannot find that file",
			left: rel + " in the directory an older cortex enabled Codex in",
			fix:  append(fix, "then delete "+env.tilde(state)),
		},
		needsCortexDir: rel + ", which uninstall cannot find, may still point into it",
	}
}

// codexProxyIn reports whether any of envPath's proxy lines is the proxy enable would
// write from the current config, as cortexProxyIn asks of a Claude Code settings file.
// Every line of a duplicated key counts, since Codex uses the last and get gives the
// first. A file that cannot be read, or a config that gives no proxy, is not.
func codexProxyIn(envPath string, want map[string]string) bool {
	proxy := want["HTTPS_PROXY"]
	if proxy == "" {
		return false
	}
	f, err := parseCodexEnv(envPath)
	if err != nil {
		return false
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		for _, v := range f.all(k) {
			// As Codex reads it: a quoted copy of the proxy is still the proxy.
			if d, ok := codexEnvValue(v); ok && d == proxy {
				return true
			}
		}
	}
	return false
}

// unrouteCodex is configure codex disable for one dotenv file, planned now: it removes
// Cortex's values and enable's marker comment, restores what the record holds when the
// record is this file's, and deletes the record. state is that record, or "" for none. A
// key changed since enable is the user's: disable leaves it, so it is this row's "Left
// behind", as it is the Claude Code row's.
//
// Codex's processes are settled as disable settles them (settleCodexProcs), so neither
// keeps the proxy that is about to stop. That is so also when the file had nothing of
// Cortex's left: a process started before the user's own edits may still have Cortex's
// proxy, and uninstall is the last time agentop can stop it.
func unrouteCodex(env *setupEnv, envPath, state string, want map[string]string) removal {
	codexHome := filepath.Dir(envPath)
	restartCmd := codexRestartCmdFor(env.home, codexHome)
	pl, planErr := planCodexDisable(envPath, state)
	// Read here as well as by the plan: a file disable refuses, one defining a key twice,
	// still names the keys to remove by hand and what may point into ~/.cortex.
	f, _ := parseCodexEnv(envPath)
	keys := pl.present
	if planErr != nil && f != nil {
		for _, k := range codexKeys {
			if len(f.all(k)) > 0 {
				keys = append(keys, k)
			}
		}
	}
	// The proxy the restarted processes are compared with: the one the row removes from
	// this file, read now, else the config's. A proxy left in place is not Cortex's.
	cortexProxy := want["HTTPS_PROXY"]
	if planErr == nil {
		if v := codexCortexProxy(pl); v != "" {
			cortexProxy = v
		}
	}
	leftNote := codexLeftNote(env, envPath, pl.left)
	where, suffix := env.tilde(envPath), ""
	if !samePath(envPath, defaultCodexEnvPath(env.home)) {
		suffix = " · " + env.tilde(envPath)
	}
	changed := len(pl.present) > 0
	if _, restart := codexSettles(checkCodexProcs(codexHome, cortexProxy, false), changed); planErr == nil && restart {
		where += " · restarts its app-server, interrupting running turns"
	}
	fix := remedy{byHand: codexByHand(env, envPath, keys)}
	if planErr == nil {
		fix.agentop = "cortex configure codex disable --env " + env.shellPath(envPath)
	}
	return removal{
		label:          "unrouted",
		item:           checklist.Item{Verb: "unroute", What: "Codex", Where: where},
		fix:            fix,
		needsCortexDir: codexNeedsCortexDir(env, envPath, state, f, planErr == nil, keys),
		run: func(*checklist.Running) (string, []string, error) {
			unchanged := []string{env.tilde(envPath)}
			if planErr != nil {
				return "", unchanged, planErr
			}
			var detail, notes string
			if !changed {
				// Nothing of Cortex's left in the file: every managed key it holds was
				// changed after enable, or it holds none, removed by hand say. The record
				// would otherwise outlive it.
				detail = "nothing routed in " + env.tilde(envPath)
				if state != "" {
					if err := removeIfExists(state); err != nil {
						return "", []string{env.tilde(state)}, withFixes(err, manual("rm "+env.shellPath(state)))
					}
					detail = "removed Cortex's record (" + env.tilde(envPath) + " had nothing routed)"
				}
				if len(pl.left) > 0 {
					detail = "left " + someKeys(pl.left) + " as they are" + suffix
				}
			} else {
				var errb bytes.Buffer
				restored, err := applyCodexDisable(pl, state, &errb)
				if err != nil {
					return "", unchanged, err
				}
				// Not "no longer goes through Cortex" when a key was left: a left HTTPS_PROXY
				// still points somewhere, and the row would contradict the note below it.
				detail = "Codex no longer goes through Cortex" + suffix
				if len(pl.left) > 0 {
					detail = "removed what Cortex set" + suffix
				}
				if len(restored) > 0 {
					detail += " · restored your " + strings.Join(restored, ", ")
				}
				notes = stderrNotes(env, errb.String())
			}
			// A failed stop or restart is not the row's ✗, as it is not disable's: the file
			// holds the change, and what still has Cortex's proxy is named under Left behind.
			// cortexProxy is enable's record of it when the file no longer holds it.
			procs := settleCodexProcs(codexHome, cortexProxy, want, false, changed, nil)
			if procs.restarted {
				detail += " · restarted its app-server"
			}
			return detail + notes, append(leftNote, codexProcsLeft(procs, restartCmd)...), nil
		},
	}
}

// codexLeftNote is the Codex row's "Left behind" line for the keys disable did not touch
// because they changed since enable, in the Claude Code row's words (claudeCodeLeftNote).
// Keys and the file, no values: this text is printed at the end of a run and gets pasted.
func codexLeftNote(env *setupEnv, envPath string, left []string) []string {
	if len(left) == 0 {
		return nil
	}
	return []string{someKeys(left) + " in " + env.tilde(envPath) +
		", changed since Cortex set them — remove them by hand if you want them gone"}
}

// codexUpdaterStopByHand stops Codex's auto-updater without agentop. Codex's restart keeps
// a running updater (codexUpdaterPIDRel) and Codex has no command that stops one, so it is
// matched by its command line: never by the pid in its record, which may name another
// process by then (#1736). The brackets keep the pattern from matching the shell that
// runs it, as `sh -c "…"` would show the pattern's own text in its command line.
const codexUpdaterStopByHand = "pkill -f 'app-server daemon pid-update-loo[p]'"

// codexUpdaterWaitByHand waits for that updater to exit. pkill only signals it, and
// Codex's restart starts a fresh updater only once the record names no live process, so
// a restart run straight after could keep the old one, proxy and all.
const codexUpdaterWaitByHand = "while pgrep -f 'app-server daemon pid-update-loo[p]' >/dev/null; do sleep 1; done"

// codexByHand is the Codex row's change as fix lines, for when agentop is gone: the lines
// to delete from the dotenv file, then the auto-updater, stopped and waited for, and the
// app-server, which read the file only when they start. Every key is named, not
// someKeys' first three: with agentop gone, the user has nothing else to ask. It names no
// value, as unrouteByHand names none. With no keys, from a file that could not be read, it
// names all five. The `;` runs the wait when no updater was running, for which pkill
// exits 1.
func codexByHand(env *setupEnv, envPath string, keys []string) string {
	if len(keys) == 0 {
		keys = codexKeys
	}
	return "in " + env.tilde(envPath) + ", remove the lines that set " + strings.Join(keys, ", ") + "\n" +
		"then stop Codex's auto-updater and wait for it to exit: " + codexUpdaterStopByHand + "; " + codexUpdaterWaitByHand + "\n" +
		"then, if Codex's app-server runs: " + codexRestartCmdFor(env.home, filepath.Dir(envPath))
}

// codexNeedsCortexDir is why --purge must keep ~/.cortex: the managed keys of envPath that
// will still name something inside it once the row has run, as claudeCodeNeedsCortexDir
// gives them for Claude Code. Codex's SSL_CERT_FILE is Cortex's CA bundle, so this is what
// keeps the directory when the row cannot change the file (planned false: a key defined
// twice), and when it leaves or restores a value under it. A file that could not be read
// may point anywhere, so it keeps the directory too.
func codexNeedsCortexDir(env *setupEnv, envPath, state string, f *codexEnvFile, planned bool, ours []string) string {
	if f == nil {
		return env.tilde(envPath) + ", which could not be read, may still point into it"
	}
	removed := map[string]bool{}
	if planned {
		for _, k := range ours {
			removed[k] = true
		}
	}
	// What each key holds once the row has run: every definition it does not remove, a
	// duplicate's included, and what applyCodexDisable restores from enable's record when
	// the record is this file's.
	after := map[string][]string{}
	for _, k := range codexKeys {
		if !removed[k] {
			after[k] = f.all(k)
		}
	}
	if planned {
		if st, _ := readState(state); st != nil && st.Settings == envPath {
			for _, k := range ours {
				if p := st.Prior[k]; p != nil {
					after[k] = []string{*p}
				}
			}
		}
	}
	// Each value as Codex reads it, quotes stripped: raw, a quoted path is not absolute
	// and never counted, and --purge would delete the file it names. A CA path that
	// cannot be read with confidence keeps the directory, the safe side.
	var keys []string
	for _, k := range codexKeys {
		for _, v := range after[k] {
			d, ok := codexEnvValue(v)
			if (ok && pathUnder(env.cortexDir, d)) || (!ok && k == envSSLCert) {
				keys = append(keys, k)
				break
			}
		}
	}
	if len(keys) == 0 {
		return ""
	}
	return someKeys(keys) + " in " + env.tilde(envPath) + " still points into it"
}

// codexProcsLeft is the Codex row's Left behind lines for what still has Cortex's proxy
// after settleCodexProcs, each with a command that works without agentop, which uninstall
// removes. An updater gets a pid and a kill only when codexIsRecorded confirmed it, so a
// reused pid is never given a kill command.
func codexProcsLeft(p codexProcs, restartCmd string) []string {
	var left []string
	switch {
	case p.daemonState == codexNotRestarted:
		left = append(left, "Codex's app-server, which may still use Cortex's proxy — restart it: "+restartCmd)
	case p.daemonState == codexDisagrees:
		// Restarted, or left alone in a file nothing changed in, and still on Cortex's
		// proxy, which then reached it from somewhere other than the dotenv file.
		left = append(left, fmt.Sprintf("Codex's app-server (pid %d), which still has Cortex's proxy from the environment it started in — "+
			"restart it from a shell without one: %s", p.daemon.PID, restartCmd))
	}
	u := p.updater
	switch p.updaterState {
	case codexUnconfirmed:
		left = append(left, "Codex's auto-updater, which cortex could not confirm picked up the change — "+
			"if Codex cannot connect after its next update, restart your computer")
	case codexNotStopped:
		left = append(left, fmt.Sprintf("Codex's auto-updater (pid %d), which cortex could not stop, so it may still have Cortex's proxy — "+
			"stop it, then restart the app-server: %s", u.PID, codexKillThenRestart(u.PID, restartCmd)))
	case codexDisagrees:
		left = append(left, fmt.Sprintf("Codex's auto-updater (pid %d), which still has Cortex's proxy — "+
			"stop it, then restart the app-server: %s", u.PID, codexKillThenRestart(u.PID, restartCmd)))
	}
	return left
}

// planUnrouteBob removes IBM Bob's proxy setting when it may be Cortex's: one
// bobOwns does not call someone else's. It also runs when only enable's shell block
// is left, so uninstall takes out everything enable wrote. Bob's disable makes the
// edit — the proxy, the http.systemCertificates it recorded adding, the block — and
// its refusals are this row's ✗.
func planUnrouteBob(env *setupEnv) (removal, bool) {
	settings, err := bobSettingsPath(env.home)
	if err != nil {
		return removal{}, false
	}
	wantProxy, caPath := bobWanted(env.configPath(), env.home)
	launch := resolveBobLaunch(env.home, env.shell)
	proxyOurs := false
	if fileExists(settings) {
		doc, err := readSettings(settings)
		if err != nil {
			return removal{}, false
		}
		val, isString := doc[bobProxyKey].(string)
		proxyOurs = isString && bobOwns(val, wantProxy) != bobNotOurs
	}
	blockThere := false
	if launch.macOS && launch.rcPath != "" {
		b, err := os.ReadFile(launch.rcPath) //nolint:gosec // the user's own shell rc file
		blockThere = err == nil && (strings.Contains(string(b), bobLaunchMarkerStart) ||
			strings.Contains(string(b), bobideMarkerStart))
	}
	if !proxyOurs && !blockThere {
		return removal{}, false
	}
	cfg := env.configPath()
	return removal{
		label: "unrouted",
		item:  checklist.Item{Verb: "unroute", What: "IBM Bob", Where: env.tilde(settings)},
		fix:   remedy{agentop: "cortex configure bob disable", byHand: "remove \"" + bobProxyKey + "\" from " + env.tilde(settings)},
		run: func(*checklist.Running) (string, []string, error) {
			var out, errb bytes.Buffer
			if bobDisableEditor(settings, cfg, wantProxy, caPath, launch, &out, &errb) != 0 {
				return "", []string{env.tilde(settings)}, errors.New(lastLineOf(errb.String(), out.String()))
			}
			return "IBM Bob no longer goes through Cortex · restart Bob", nil, nil
		},
	}, true
}

// planRemoveBobShell removes the bob shell function when the rc file holds the
// block enable writes exactly once. A block that is not that, edited or there
// twice, is the user's: `configure bob disable` leaves it, so this only says so, with a
// ! row and the lines to delete by hand. The file is followed through one link,
// as configure bob's shell half follows it, so the edit lands in a dotfiles repo's copy
// rather than replacing the link.
func planRemoveBobShell(env *setupEnv) (removal, bool) {
	return planRemoveRCBlock(env, bobShellRC, "bob shell", "the bob shell function", "cortex configure bob disable")
}

// planRemovePiShell is planRemoveBobShell for the pi shell function.
func planRemovePiShell(env *setupEnv) (removal, bool) {
	return planRemoveRCBlock(env, piShellRC, "pi shell", "the pi shell function", "cortex configure pi disable")
}

// planRemovePiExtension removes Pi's session extension when it is the file enable
// writes. A file at that path with other bytes is the user's, so it is not planned.
func planRemovePiExtension(env *setupEnv) (removal, bool) {
	path := piExtensionPath(env.home)
	if st, err := readPiExt(path); err != nil || st != piExtOurs {
		return removal{}, false
	}
	return removal{
		label: "removed",
		item:  checklist.Item{Verb: "remove", What: "Pi's session extension", Where: env.tilde(path)},
		fix:   remedy{agentop: "cortex configure pi disable", byHand: "rm " + env.tilde(path)},
		run: func(*checklist.Running) (string, []string, error) {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", []string{env.tilde(path)}, err
			}
			return "Pi's session extension from " + env.tilde(path), nil, nil
		},
	}, true
}

// planRemoveRCBlock is planRemoveBobShell's rule for any agentop rc block.
func planRemoveRCBlock(env *setupEnv, blk rcBlock, label, what, agentopFix string) (removal, bool) {
	rc, err := rcPathForShell(env.shell, env.home)
	if err != nil {
		return removal{}, false
	}
	target, hops, err := rcTarget(rc)
	if err != nil || hops > maxRCSymlinkHops {
		return removal{}, false
	}
	b, err := os.ReadFile(target) //nolint:gosec // the user's own shell rc file
	if err != nil || !strings.Contains(string(b), blk.start) {
		return removal{}, false
	}
	byHand := "delete the lines from \"" + blk.start + "\" to \"" + blk.end + "\""
	if strings.Count(string(b), blk.text) != 1 {
		return removal{
			label: label,
			item:  checklist.Item{Verb: "leave", What: what, Where: env.tilde(rc) + " (not as enable wrote it)"},
			run: func(*checklist.Running) (string, []string, error) {
				return what + " in " + env.tilde(rc) + " is not as enable wrote it; left as it is",
					[]string{what + " in " + env.tilde(rc) + " — " + byHand}, nil
			},
		}, true
	}
	return removal{
		label: "removed",
		item:  checklist.Item{Verb: "remove", What: what, Where: env.tilde(rc)},
		fix:   remedy{agentop: agentopFix, byHand: byHand + " in " + env.tilde(rc)},
		run: func(*checklist.Running) (string, []string, error) {
			var out, errb bytes.Buffer
			if rcDisable(blk, target, true, &out, &errb) != 0 {
				return "", []string{env.tilde(rc)}, errors.New(lastLineOf(errb.String(), out.String()))
			}
			return what + " from " + env.tilde(rc), nil, nil
		},
	}, true
}

// lastLineOf is the last non-empty line of stderr, or of stdout when stderr has
// none, without the commands' "cortex: " prefix.
func lastLineOf(stderr, stdout string) string {
	for _, s := range []string{stderr, stdout} {
		if lines := trimAll(strings.Split(s, "\n")); len(lines) > 0 {
			return strings.TrimPrefix(lines[len(lines)-1], "cortex: ")
		}
	}
	return "it did not say why"
}

// planStopService stops and removes the service when its unit is installed, and
// the background proxy proxy.pid records when one runs: both, when both are
// there. The service paths and the proxy's pid are read now, from the config
// --purge deletes.
func planStopService(env *setupEnv) (removal, bool) {
	pidFile := filepath.Join(env.cortexDir, proxyPIDFile)
	sp, spErr := resolveServicePaths(env.configPath(), "", filepath.Join(env.binDir, proxyBinary))
	installed := spErr == nil && serviceInstalled(sp)
	pid, background := preRenameProxyRunning(env.binDir, pidFile)
	if !background {
		pid, background = proxyRunning(pidFile)
	}
	if !installed && !background {
		return removal{}, false
	}
	item := checklist.Item{Verb: "stop and remove", What: "the Cortex service", Where: env.tilde(sp.unitFile)}
	if !installed {
		item.What, item.Where = "the background Cortex", env.tilde(pidFile)
	}
	sup := supervisorName(env.goos)
	unload := unloadByHand(env, sp.unitFile) // it removes the unit too
	stillLoaded := "the " + sup + " job is still loaded — stop it with: " + unload
	kill := "kill " + strconv.Itoa(pid)
	fix := manual(unload)
	if !installed {
		fix = manual(kill)
	}
	return removal{label: "stopped", item: item, fix: fix, run: func(act *checklist.Running) (string, []string, error) {
		var done, left []string
		var errs []error
		var fixes []remedy
		if installed {
			act.Wait(strings.Fields(sup)[0]+" to unload Cortex", serviceBootoutTimeout)
			unloadErr, unitErr, stampErr := removeServiceReport(sp)
			loadedErr := unloadErr
			switch {
			case unloadErr == nil:
				// Before the next row: bootout returns while launchd is still tearing
				// the job down.
				loadedErr = waitUnloaded(env.goos)
			case !serviceLoaded(env.goos):
				loadedErr = nil // nothing was loaded to unload: a stopped service, say
			}
			if loadedErr != nil {
				left, errs, fixes = append(left, stillLoaded), append(errs, loadedErr), append(fixes, manual(unload))
			}
			if unitErr != nil {
				left = append(left, env.tilde(sp.unitFile))
				errs = append(errs, fmt.Errorf("could not remove %s: %w", sp.unitFile, unitErr))
				if loadedErr == nil {
					fixes = append(fixes, manual("rm "+env.shellPath(sp.unitFile)))
				}
			}
			if stampErr != nil {
				left = append(left, env.tilde(sp.stampFile))
				errs = append(errs, fmt.Errorf("could not remove %s: %w", sp.stampFile, stampErr))
				fixes = append(fixes, manual("rm "+env.shellPath(sp.stampFile)))
			}
			done = append(done, sup+" job removed")
		}
		if background {
			act.Wait("the background Cortex to stop", stopPIDTimeout)
			if err := stopIfAlive(pid); err != nil {
				left, fixes = append(left, kill), append(fixes, manual(kill))
				errs = append(errs, fmt.Errorf("could not stop the background Cortex (pid %d): %w", pid, err))
			} else if err := removeIfExists(pidFile); err != nil {
				left, fixes = append(left, env.tilde(pidFile)), append(fixes, manual("rm "+env.shellPath(pidFile)))
				errs = append(errs, err)
			} else {
				done = append(done, "background Cortex stopped")
			}
		}
		return strings.Join(done, " · "), left, withFixes(errors.Join(errs...), fixes...)
	}}, true
}

// stopPIDTimeout is how long stopPID waits for a proxy to go: 90 polls 200ms apart.
const stopPIDTimeout = 18 * time.Second

// stopIfAlive stops pid. One that is gone by the time it is signalled, or as
// stopPID fails, is stopped too. Never 0 or less: kill(2) reads those as a
// process group.
func stopIfAlive(pid int) error {
	if pid <= 0 {
		return nil
	}
	if err := stopPID(pid); err != nil && processAlive(pid) {
		return err
	}
	return nil
}

// pathProfiles are the profiles install.sh and setup's PATH step may have edited.
var pathProfiles = []string{".zshrc", ".bash_profile", ".bashrc", ".profile"}

// planRemovePATH removes the PATH lines from each profile that holds the marker,
// once per file: profiles linked to one another are one file. While the bin dir
// holds another tool's executable, Claude Code's native installer's claude say,
// it keeps them instead: without them that tool is off PATH too.
func planRemovePATH(env *setupEnv) []removal {
	var rs []removal
	seen := map[string]bool{}
	block := pathBlock(env.binDir)
	others := othersInBinDir(env)
	if len(others) > 3 {
		others = append(others[:3], "…")
	}
	for _, name := range pathProfiles {
		prof := filepath.Join(env.home, name)
		if !hasPathMarker(prof) {
			continue
		}
		// Through its links, as the PATH step writes: the lines are in the target.
		target, err := filepath.EvalSymlinks(prof)
		if err != nil || seen[target] {
			continue
		}
		seen[target] = true
		if len(others) > 0 {
			rs = append(rs, removal{label: "PATH", keep: &kept{
				what: "the PATH lines in " + env.tilde(prof),
				why: "other tools need them, as " + env.tilde(env.binDir) + " also holds " +
					strings.Join(others, ", "),
			}})
			continue
		}
		rs = append(rs, removal{
			label: "PATH",
			item:  checklist.Item{Verb: "remove", What: "the PATH lines", Where: env.tilde(prof)},
			fix:   manual("delete the two lines marked \"added by Cortex\" from " + env.tilde(prof)),
			run:   func(*checklist.Running) (string, []string, error) { return removePathBlock(env, prof, target, block) },
		})
	}
	return rs
}

// othersInBinDir are the executables in the bin dir that are not Cortex's, by
// name. A link is followed, as Claude Code's native installer links claude to the
// version it keeps elsewhere.
func othersInBinDir(env *setupEnv) []string {
	entries, err := os.ReadDir(env.binDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if n := e.Name(); !cortexsOwn(env, n) && isExecutable(filepath.Join(env.binDir, n)) {
			out = append(out, n)
		}
	}
	return out
}

// cortexsOwn reports whether name in the bin dir is Cortex's: a binary setup
// installs, a pre-rename one by the cleanup step's ownership rule, or a leftover
// of installing one, which no one runs from PATH: make dev-install's <name>.new, a
// <name>.bak, or writeFileAtomic's temp file. A stranger's abctl is not.
func cortexsOwn(env *setupEnv, name string) bool {
	if strings.HasPrefix(name, ".agentop-setup-") {
		return true
	}
	base := strings.TrimSuffix(strings.TrimSuffix(name, ".new"), ".bak")
	switch {
	case slices.Contains(setupBinaryNames, base):
		return true
	case !slices.Contains(staleBinaries, base):
		return false
	}
	return base != name || isOurStaleBinary(filepath.Join(env.binDir, name), name)
}

// removePathBlock takes one copy of block out of target, keeping its mode. A
// marker without the block is lines the user has edited since: theirs now, so
// the file is left alone and the row advises rather than fails.
func removePathBlock(env *setupEnv, prof, target, block string) (string, []string, error) {
	fi, err := os.Stat(target)
	if err != nil {
		return "", []string{env.tilde(prof)}, err
	}
	b, err := os.ReadFile(target) //nolint:gosec // the user's own shell profile
	if err != nil {
		return "", []string{env.tilde(prof)}, err
	}
	if !strings.Contains(string(b), block) {
		return "the PATH lines in " + env.tilde(prof) + " were edited; left as they are",
			[]string{"the PATH lines in " + env.tilde(prof) + " — delete the two lines under \"" + pathMarker + "\""}, nil
	}
	out := strings.Replace(string(b), block, "", 1)
	if err := writeFileAtomic(target, []byte(out), fi.Mode().Perm()); err != nil {
		return "", []string{env.tilde(prof)}, err
	}
	return env.tilde(prof), nil, nil
}

// planRemoveBinaries removes the binaries setup installs that are there, and
// Cortex's own pre-rename ones.
func planRemoveBinaries(env *setupEnv) (removal, bool) {
	var names []string
	for _, n := range uninstallBinaryNames() {
		if _, err := os.Lstat(filepath.Join(env.binDir, n)); err == nil {
			names = append(names, n)
		}
	}
	// The pre-rename ones, by the cleanup step's ownership rule: setup keeps one
	// while a service or background proxy still runs it, and this row runs after
	// the service row has stopped both.
	for _, n := range staleBinaries {
		if isOurStaleBinary(filepath.Join(env.binDir, n), n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return removal{}, false
	}
	list := strings.Join(names, ", ")
	rm := func(names []string) remedy {
		args := make([]string, 0, len(names))
		for _, n := range names {
			args = append(args, env.shellPath(filepath.Join(env.binDir, n)))
		}
		return manual("rm " + strings.Join(args, " "))
	}
	return removal{
		label:        "removed",
		item:         checklist.Item{Verb: "remove", What: list, Where: env.tilde(env.binDir)},
		fix:          rm(names),
		dropsAgentop: slices.Contains(names, "agentop"),
		run: func(*checklist.Running) (string, []string, error) {
			var left, kept []string
			var errs []error
			for _, n := range names {
				p := filepath.Join(env.binDir, n)
				if err := removeIfExists(p); err != nil {
					left, kept, errs = append(left, env.tilde(p)), append(kept, n), append(errs, err)
				}
			}
			return list + " from " + env.tilde(env.binDir), left, withFixes(errors.Join(errs...), rm(kept))
		},
	}, true
}

// planPurge deletes ~/.cortex, under --purge only, and last: the removals before
// it were planned from what it held.
//
// needed is why it must not: a setting a removal before it ends up leaving set —
// left in place, or restored to a value of the user's — names a file under the
// directory. Then the row keeps the directory and says which. It is not "left
// behind", since nothing failed and deleting it is the thing that would do harm, so
// the row sets no exit status of its own; a left key sets 1 on its own account, and
// a restored one leaves 0. A failed removal keeps the directory the same way,
// through unlessFailed, but that is a different signal: an error, not a plan, so it
// cannot be known this early. See claudeCodeNeedsCortexDir.
func planPurge(env *setupEnv, needed []string) (removal, bool) {
	if _, err := os.Lstat(env.cortexDir); err != nil {
		return removal{}, false
	}
	dir := env.tilde(env.cortexDir)
	if len(needed) > 0 {
		return removal{label: "purged", keep: &kept{
			what: dir,
			why: strings.Join(needed, ", and ") + " — delete it once nothing points into it: rm -rf " +
				env.shellPath(env.cortexDir),
		}}, true
	}
	return removal{
		label:        "purged",
		item:         checklist.Item{Verb: "delete", What: dir, Where: "config, CA, logs, usage and session history"},
		fix:          manual("rm -rf " + env.shellPath(env.cortexDir)),
		unlessFailed: true,
		run: func(*checklist.Running) (string, []string, error) {
			if err := os.RemoveAll(env.cortexDir); err != nil {
				return "", []string{dir}, err
			}
			return dir, nil, nil
		},
	}, true
}
