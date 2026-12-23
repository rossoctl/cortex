package cli

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/checklist"
	"github.com/rossoctl/cortex/core/config"
)

const doctorUsage = `cortex doctor — check this machine's Cortex install, changing nothing

Usage:
  cortex doctor

Runs setup's checks without applying any, then checks of its own, such as the
TLS bridge CA and which programs the proxy is passing through unread. Each line
is ✓ fine, ! advice, or ✗ a problem with the command that fixes it.

Exit status: 0 nothing to fix, 1 something to fix, 2 usage.
`

// doctorNow is the clock the CA's expiry is read against. A var so tests can move it.
var doctorNow = time.Now

// caExpiryWarning is how near its NotAfter the CA reads as expiring: clients
// already running keep the old CA until they restart, so the warning comes early.
const caExpiryWarning = 30 * 24 * time.Hour

// runDoctor plans every setup step in repair mode and shows each plan as a check,
// applying none of them. Routing Claude Code is checked only when it is routed.
func runDoctor(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("doctor", stderr)
	fs.Usage = func() {} // printed below, on stdout for -h, as setup's is
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(stdout, doctorUsage)
			return 0
		}
		_, _ = fmt.Fprint(stderr, doctorUsage) // under Parse's own line
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "cortex: unexpected argument %q\n%s", fs.Arg(0), doctorUsage)
		return 2
	}
	env, err := newSetupEnv(setupOptions{})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "cortex: %v\n", err)
		return 1
	}
	var elsewhere, older []string
	env.opts.claudeCode, env.opts.noService, elsewhere, older = installShape(env)
	fix := "cortex setup"
	if env.opts.claudeCode {
		fix += " --claude-code" // so the re-run checks the routing too
	}
	if env.opts.noService {
		fix += " --no-service" // so the re-run does not put a service in its place
	}
	ui := checklist.New(stdout, isTerminal(stdout))
	defer ui.Close()
	ui.Header("rosso cortex · doctor", version+" · "+env.goos+"/"+runtime.GOARCH)
	ui.Blank()

	failed := false
	// In order, not through planSteps: a later plan reads what an earlier one set
	// on env, and planSteps sets problems apart from the plans.
	for _, s := range buildSetupSteps(env) {
		p, prob := s.plan(env)
		label := p.label
		if label == "" {
			label = s.name()
		}
		p, prob = doctorRefine(env, s, p, prob, fix)
		if doctorCheck(ui, label, p, prob, fix) {
			failed = true
		}
		if _, ok := s.(serviceStep); !ok {
			continue
		}
		for _, f := range elsewhere {
			if checkRoutedElsewhere(env, ui, f, fix) {
				failed = true
			}
		}
		for _, rel := range older {
			ui.Fail("routed", "the record's entry for "+rel+" is from an older cortex and has no directory")
			ui.Remedy("fix: ", olderEntryFix(env, rel))
			ui.Remedy("fix: ", "or, if that project no longer routes through Cortex, delete the entry from "+env.tilde(filepath.Join(env.home, stateRel)))
			failed = true
		}
		if len(elsewhere) == 0 && len(older) == 0 && !env.opts.claudeCode {
			hint := "cortex setup --claude-code"
			if env.opts.noService {
				hint += " --no-service"
			}
			ui.Already("routed", "Claude Code is not routed; "+hint+" routes it")
		}
	}
	checkEscape(env, ui)
	if checkCA(env, ui, doctorNow()) {
		failed = true
	}
	checkUnread(env, ui)
	checkPlugins(env, ui)
	checkPython(env, ui)
	if checkUpdates(env, ui) {
		failed = true
	}

	ui.Blank()
	if !failed {
		ui.Plain("Nothing to fix.")
		return 0
	}
	ui.Plain("Run the fix lines above, then cortex doctor again.")
	return 1
}

// doctorCheck draws one step's plan as a check and reports whether it failed. A
// change setup would make is a failure: the machine is not as setup leaves it.
// Every ✗ has a fix: the problem's own, or else fix.
func doctorCheck(ui *checklist.UI, label string, p stepPlan, prob *problem, fix string) (failed bool) {
	switch {
	case prob != nil:
		ui.Fail(label, prob.reason)
		fixes := prob.fix
		if len(fixes) == 0 {
			fixes = []string{fix}
		}
		for _, f := range fixes {
			ui.Remedy("fix: ", f)
		}
		return true
	case p.hidden:
		return false
	case p.done && p.advice != nil:
		ui.Advise(label, p.advice.reason, p.advice.fix...)
		return false
	case p.advice != nil:
		// A change setup makes that breaks nothing, such as removing a retired key.
		fixes := p.advice.fix
		if len(fixes) == 0 {
			fixes = []string{fix}
		}
		ui.Advise(label, p.advice.reason, fixes...)
		return false
	case p.done:
		ui.Done(label, p.doneMsg, 0)
		return false
	}
	ui.Fail(label, wouldChange(p))
	ui.Remedy("fix: ", fix)
	return true
}

// wouldChange is a plan with changes as doctor's ✗ reads it: what setup would do.
func wouldChange(p stepPlan) string {
	would := "setup would " + p.verb + " " + p.what
	if p.where != "" {
		would += " · " + p.where
	}
	return would
}

// installShape is how Cortex is set up here, which doctor checks and fixes and
// update keeps: a background proxy as one, and Claude Code's routing only where
// Cortex routed it. A file enable's record names other than ~/.claude/settings.json,
// a project's, is elsewhere and is checked on its own: setup's step writes only the
// default file, so its plan would read that file as unrouted, and its fix would
// route Claude Code globally. older is the record's older relative entries,
// which name a project's file too, so with any only the default file's own proxy
// says it is routed.
func installShape(env *setupEnv) (claudeCode, noService bool, elsewhere, older []string) {
	def := filepath.Join(env.home, settingsRel)
	recorded := false
	named, older := recordedFiles(env)
	for _, s := range named {
		if samePath(s, def) {
			recorded = true
			continue
		}
		elsewhere = append(elsewhere, s)
	}
	routed := claudeCodeRouted(env)
	if len(older) > 0 {
		routed = cortexProxyIn(env, def)
	}
	return recorded || (len(elsewhere) == 0 && routed), backgroundOnly(env), elsewhere, older
}

// claudeCodeRouted reports whether Cortex routed Claude Code: enable's state
// record is there, or settings.json's HTTPS_PROXY is the proxy enable would write
// from the current config. Enable writes its file's entry and every disable deletes
// it, the record going with its last entry, including a disable that left a key
// behind because its value changed since enable set it — the record's existence
// is read here as "Cortex routes this", so it must not outlive the values it
// describes, or doctor reports a routing that is gone and offers a fix that puts
// it back. Keeping it for a left key's sake would cost that key its edit too —
// applyClaudeCodeDisable says why.
//
// Any managed key being set is not enough: a corporate HTTPS_PROXY is the user's
// own, and disable, with no record, would remove it. A settings file that cannot be
// read, or a config that gives no proxy, leaves only the record to go by. It is the
// default file's answer: doctor asks it only when the record names no other file.
func claudeCodeRouted(env *setupEnv) bool {
	return fileExists(filepath.Join(env.home, stateRel)) || cortexProxyIn(env, filepath.Join(env.home, settingsRel))
}

// recordedFiles is each settings file enable's record names, which --settings
// may have made a project's: the files doctor checks and uninstall unroutes. rel
// is each relative path, as an older enable wrote it from where it ran: a
// project's file that doctor and uninstall cannot find, and name instead. Both
// are empty when there is no record or it cannot be read.
func recordedFiles(env *setupEnv) (abs, rel []string) {
	st, err := readState(filepath.Join(env.home, stateRel))
	if err != nil || st == nil {
		return nil, nil
	}
	for _, e := range append([]managedState{*st}, st.OtherFiles...) {
		if filepath.IsAbs(e.Settings) {
			abs = append(abs, e.Settings)
		} else {
			rel = append(rel, e.Settings)
		}
	}
	return abs, rel
}

// olderEntryFix is the commands, run in the project an older relative entry
// names, that record it under its absolute path.
func olderEntryFix(env *setupEnv, rel string) string {
	p := env.shellPath(rel)
	return "in that project: cortex configure claude-code disable --settings " + p +
		" && cortex configure claude-code enable --settings " + p
}

// cortexProxyIn reports whether the settings file's HTTPS_PROXY is the proxy
// enable would write from the current config. A file that cannot be read, or a
// config that gives no proxy, is not.
func cortexProxyIn(env *setupEnv, settings string) bool {
	doc, err := readSettings(settings)
	if err != nil {
		return false
	}
	cur, ok := envStrings(doc)[envProxy]
	if !ok {
		return false
	}
	want, err := wanted(env.configPath())
	return err == nil && cur == want[envProxy]
}

// bridgeCADir is the CA directory of the config's enabled TLS bridge, or "" when
// there is none: no config, one that will not load, or a bridge that is off and so
// mints no CA. Each of those is reported elsewhere, if at all.
func bridgeCADir(env *setupEnv) string {
	cfg, err := config.Load(env.configPath())
	if err != nil || !bridgeEnabled(cfg) {
		return ""
	}
	return cfg.TLSBridge.CADir
}

// checkCA checks the bridge CA Cortex mints as it starts, in the dir
// bridgeCANotBefore reads: both files there, ca.crt a certificate, and not near
// its expiry. An expiring CA is advice, as a restart mints a new one.
func checkCA(env *setupEnv, ui *checklist.UI, now time.Time) (failed bool) {
	dir := bridgeCADir(env)
	if dir == "" {
		return false
	}
	remint, restart := restartCommands(env) // Cortex mints a missing CA as it starts
	for _, name := range []string{"ca.crt", "bundle.crt"} {
		if !fileExists(filepath.Join(dir, name)) {
			ui.Fail("CA", "no "+name+" in "+env.tilde(dir))
			ui.Remedy("fix: ", remint)
			return true
		}
	}
	caFile := filepath.Join(dir, "ca.crt")
	crt := readCertificate(caFile)
	if crt == nil {
		ui.Fail("CA", env.tilde(caFile)+" is not a certificate")
		ui.Remedy("fix: ", remint)
		return true
	}
	expires := crt.NotAfter.Local().Format(time.DateOnly)
	if now.After(crt.NotAfter) {
		ui.Fail("CA", env.tilde(caFile)+" expired "+expires)
		ui.Remedy("fix: ", restart)
		ui.Faint("    Cortex mints a new CA as it restarts; restart the agents that use it afterwards") // at the fix's indent
		return true
	}
	if crt.NotAfter.Sub(now) <= caExpiryWarning {
		ui.Advise("CA", env.tilde(caFile)+" expires "+expires, restart)
		ui.Faint("    Cortex mints a new CA as it restarts; restart the agents that use it afterwards") // at the fix's indent
		return false
	}
	ui.Done("CA", env.tilde(caFile)+" · expires "+expires, 0)
	return false
}

// restartCommands are the commands that restart Cortex as it runs here: setup's,
// which mints a CA that is missing, and the plain restart. A background proxy has
// no service to restart, and setup without --no-service would put one in its place.
func restartCommands(env *setupEnv) (setup, restart string) {
	if env.opts.noService {
		return "cortex setup --no-service --restart", "cortex setup --no-service --restart"
	}
	return "cortex setup --restart", "cortex service restart"
}

// readCertificate is the first PEM certificate in the file at path, or nil.
func readCertificate(path string) *x509.Certificate {
	b, err := os.ReadFile(path) //nolint:gosec // the bridge CA the config names
	if err != nil {
		return nil
	}
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil
	}
	crt, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return nil
	}
	return crt
}
