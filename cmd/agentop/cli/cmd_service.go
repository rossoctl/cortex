package cli

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/config"
)

// Once Claude Code's settings point at the proxy, every request goes there — so a
// proxy that is not running means Claude Code does not work. `nohup … &` survives
// neither a crash nor a logout, which makes "it worked yesterday" the normal
// experience after a reboot. These commands hand the process to the OS supervisor
// instead.
//
// User-scoped only, never a system daemon: this process holds the bridge CA's
// private key, and running it as root to gain "robustness" would be a bad trade.
const (
	launchdLabel = "io.rossoctl.cortex"
	systemdUnit  = "cortex.service"
	// The updater runs `agentop update --yes --auto` when the proxy starts it.
	updaterLabel = "io.rossoctl.cortex.update"
	updaterUnit  = "cortex-update.service"
	// maxLogBytes bounds one generation of proxy.log; rotateLog keeps one previous
	// file, so the pair tops out near twice this.
	maxLogBytes = 8 << 20
	// exitNoSupervisor means this environment cannot manage services at all — a
	// restricted sandbox, or a shell without a usable launchd session. Distinct from a
	// failure, so install.sh can offer the unsupervised path instead of a dead end.
	exitNoSupervisor = 4
	serviceUsage     = `agentop service — keep Cortex running across crashes and logins

Usage:
  agentop service install   [--yes] [--restart] [--config PATH]
  agentop service uninstall [--yes]
  agentop service status
  agentop service stop | start | restart

install hands the proxy to the OS supervisor — a launchd user agent on macOS, a
systemd user unit on Linux — so it restarts on failure and comes back at login.
Claude Code and OpenCode depend on the proxy being up once "agentop configure
claude-code enable" or "agentop configure opencode enable" has run, and nothing
else keeps it up.

stop/start/restart exist so there is never a reason to reach for launchctl,
systemctl, kill or pkill: under a supervisor a plain kill is undone within seconds,
which looks like the process refusing to die.

install is free to re-run: with nothing to change it reports "Already current" and
leaves the proxy alone, so it never cuts attached sessions for no reason. --restart
overrides that and restarts regardless, which is what a source rebuild wants — see
"make dev-install".

If a proxy you started by hand is already running, install stops it first and
supervises a fresh one: two copies cannot share the ports, and the supervised one
would otherwise crash-loop while the old one kept serving — broken in a way that
only shows up at your next reboot.

Never installed as root. The proxy holds a CA private key; this stays a user
service.
`
)

// serviceReadyTimeout bounds the post-start health probe. The supervisor reports
// "loaded", not "serving", and the difference is where a bad config hides. A var
// so a test of a start that never answers need not wait it out.
var serviceReadyTimeout = 15 * time.Second

// serviceBootoutTimeout bounds the wait for a previous job to leave the domain.
// Far longer than a teardown takes — the supervisor insists after 3s, and launchd
// removes the job within its 5s exit timeout either way — because what it waits on
// may be a previous release's job, and a launchctl slow to report the removal is
// not a failed one. A var so a test of a teardown that never ends need not wait it
// out.
var serviceBootoutTimeout = 30 * time.Second

// bootstrapRetryDelay is the pause before a retried launchctl bootstrap, times the
// attempt. A var so a test of a bootstrap that always fails need not wait it out.
var bootstrapRetryDelay = time.Second

// servicePaths is everything the platform-specific bits need, gathered so tests
// can point all of it at a temp dir instead of the real ~/Library/LaunchAgents.
type servicePaths struct {
	unitFile string // plist or .service
	// updaterFile is the updater's plist or .service, beside unitFile.
	updaterFile string
	binary      string // absolute path to cortex
	configFile  string // ~/.cortex/config.yaml
	logFile     string
	pidFile     string
	// stampFile records the SHA-256 of the proxy binary the supervisor last launched.
	//
	// A sidecar beside proxy.pid rather than a field in the unit, and for the same
	// reason: it is LAUNCH state, not unit content. The unit's AgentopVersion says which
	// agentop wrote it, which is a fact about the file; this says which bytes are running,
	// which changes without the file changing. Writing it into the unit also meant
	// touching the unit on every restart, and systemd reports a unit whose mtime moved
	// as "changed on disk, run daemon-reload" — a message this whole command exists so
	// nobody has to see.
	stampFile string
	healthURL string
	// forwardAddr is the proxy port clients point at, used only to count attached
	// sessions before a stop.
	forwardAddr string
	// configErr is why the config would not load, if it would not. Carried rather
	// than returned so uninstall and status still work on a broken config.
	configErr error
	home      string // set explicitly: a supervisor's environment is minimal
}

func runService(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, serviceUsage)
		return 2
	}
	action := args[0]
	// `agentop service --help` used to fail with "unknown service action", which sends
	// someone looking for the command list to the one place that refuses to print it.
	switch action {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, serviceUsage)
		return 0
	}

	fs := newFlagSet("service "+action, stderr)
	yes := fs.Bool("yes", false, "do not prompt for confirmation")
	cortexCfg := fs.String("config", "", "Cortex config file")
	unitOverride := fs.String("unit-file", "", "unit file path (testing)")
	proxyPath := fs.String("proxy", "", "cortex binary to supervise (default: the one installed beside agentop)")
	printUnit := fs.Bool("print-unit", false, "print the unit file and exit, installing nothing")
	forceRestart := fs.Bool("restart", false, "with install: restart even when nothing changed")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}

	p, err := resolveServicePaths(*cortexCfg, *unitOverride, *proxyPath)
	if err != nil {
		fmt.Fprintf(stderr, "agentop: %v\n", err)
		return 1
	}

	if *printUnit {
		// Inspect before installing. Also the only way to exercise rendering without
		// registering a real agent in the caller's session.
		fmt.Fprint(stdout, renderUnit(p))
		return 0
	}

	switch action {
	case "install":
		return serviceInstall(p, *yes, *forceRestart, stdout, stderr)
	case "uninstall":
		return serviceUninstall(p, *yes, stdout, stderr)
	case "status":
		return serviceStatus(p, stdout)
	case "stop", "start", "restart":
		return serviceControl(action, p, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "agentop: unknown service action %q "+
			"(install, uninstall, status, stop, start, restart)\n", action)
		return 2
	}
}

// resolveServicePaths refuses early on an unsupported platform rather than
// writing a unit file that will never be honoured.
func resolveServicePaths(cortexCfg, unitOverride, proxyOverride string) (servicePaths, error) {
	var p servicePaths
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p, fmt.Errorf("cannot determine your home directory (is $HOME set?)")
	}
	if cortexCfg == "" {
		cortexCfg = filepath.Join(home, ".cortex", "config.yaml")
	}
	p.home = home
	p.configFile = cortexCfg
	p.logFile = filepath.Join(filepath.Dir(cortexCfg), "proxy.log")
	p.pidFile = filepath.Join(filepath.Dir(cortexCfg), proxyPIDFile)
	p.stampFile = filepath.Join(filepath.Dir(cortexCfg), "proxy.sha256")

	// An absolute binary path: a supervisor has no shell PATH to search.
	//
	// Resolution order matters. PATH first was wrong: an end-to-end run found the
	// plist pointing at an OLDER cortex that happened to sit earlier on
	// PATH, which then rejected --supervise and exited, so the service never came up.
	// agentop and the proxy are installed together, so the sibling of the running agentop
	// is the one that matches it; PATH is only a fallback. An explicit --proxy wins
	// over both, which is what install.sh passes so the service uses the binary it
	// just installed.
	bin := proxyOverride
	if bin == "" {
		if self, serr := os.Executable(); serr == nil {
			if sib := filepath.Join(filepath.Dir(self), proxyBinary); fileExists(sib) {
				bin = sib
			}
		}
	}
	if bin == "" {
		if found, lerr := exec.LookPath(proxyBinary); lerr == nil {
			bin = found
		} else {
			bin = filepath.Join(home, ".local", "bin", proxyBinary)
		}
	}
	if abs, aerr := filepath.Abs(bin); aerr == nil {
		bin = abs
	}
	// Deliberately NOT an error here. resolveServicePaths runs for every action, and
	// uninstall/status are exactly what you reach for when the binary is gone or
	// renamed — refusing them at that point leaves a loaded unit with no way to
	// remove or diagnose it. serviceInstall validates the binary itself, since it is
	// the only action that needs one.
	p.binary = bin

	switch unitOverride {
	case "":
		switch runtime.GOOS {
		case "darwin":
			p.unitFile = filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
		case "linux":
			p.unitFile = filepath.Join(home, ".config", "systemd", "user", systemdUnit)
		default:
			return p, fmt.Errorf("no supervisor integration for %s; start the proxy yourself:\n"+
				"  cortex --config %s &", runtime.GOOS, cortexCfg)
		}
	default:
		p.unitFile = unitOverride
	}
	updaterBase := updaterLabel + ".plist"
	if runtime.GOOS == "linux" {
		updaterBase = updaterUnit
	}
	p.updaterFile = filepath.Join(filepath.Dir(p.unitFile), updaterBase)

	p.healthURL = resolveHealthURL(cortexCfg)
	// Kept, not discarded: install must refuse a config that cannot load, or it
	// writes the unit, gets an empty healthURL, skips the probe and calls a proxy
	// that cannot start "running". uninstall and status stay usable regardless,
	// which is the whole point of not returning it as an error here.
	if cfg, cerr := config.Load(cortexCfg); cerr != nil {
		p.configErr = cerr
	} else {
		config.ApplyPreset(cfg)
		p.forwardAddr = cfg.Listener.ForwardProxyAddr
	}
	return p, nil
}

// resolveHealthURL reads the health endpoint out of the config.
//
// ApplyPreset is applied because the binaries do: without it an unpinned
// health_addr reads as empty, so a config that never received the health pin
// produced no URL at all — and install then reported "Running under launchd" having
// probed nothing, for exactly the older configs that most need checking.
func resolveHealthURL(cortexCfg string) string {
	cfg, err := config.Load(cortexCfg)
	if err != nil {
		return ""
	}
	config.ApplyPreset(cfg)
	if cfg.Listener.HealthAddr == "" {
		return ""
	}
	return "http://" + dialableAddr(cfg.Listener.HealthAddr) + "/healthz"
}

func serviceInstalled(p servicePaths) bool {
	_, err := os.Stat(p.unitFile)
	return err == nil
}

// serviceConfirm prompts before install or uninstall changes the supervisor. A var
// for the reasons claudeCodeConfirm gives.
var serviceConfirm = confirm

func serviceInstall(p servicePaths, yes, forceRestart bool, stdout, stderr io.Writer) int {
	if _, err := os.Stat(p.configFile); err != nil {
		// Not "run the installer first": the installer is what calls this, so that
		// advice sent people in a circle. Name the command that creates the file.
		fmt.Fprintf(stderr, "agentop: no config at %s. Create it with:\n"+
			"  cortex --local --write-config\n", p.configFile)
		return 1
	}

	// Only when there is actually a decision to make. With --yes this text explained a
	// choice nobody was being offered, and it said "restarts on failure and starts at
	// login" a second time right after the caller had already said it — three sentences
	// of the installer's output for one fact.
	if !yes {
		fmt.Fprintf(stdout, "This will install a %s that runs:\n  %s --config %s\n\n",
			supervisorName(runtime.GOOS), p.binary, p.configFile)
		fmt.Fprintf(stdout, "It restarts on failure and starts at login, so Claude Code and OpenCode keep\n"+
			"working after a crash or a reboot. Unit file: %s\n\n", p.unitFile)
	}

	// Adopt rather than collide. Two copies cannot share the ports, and the
	// supervised one would lose the race and crash-loop while the hand-started one
	// kept serving — a break that only surfaces at the next reboot.
	adopt := adoptablePID(p)
	if adopt > 0 && !yes {
		// Preview only. The connection count is printed once, at the point of action
		// below, so it cannot be announced for a run that turns out to change nothing.
		fmt.Fprintf(stdout, "A Cortex you started by hand is running (pid %d). It will be stopped\n"+
			"so the supervised one can take the ports.\n\n", adopt)
	}
	if !yes {
		fmt.Fprintf(stdout, "Undo with: agentop service uninstall\n\n")
	}
	if !yes && !serviceConfirm(stdout) {
		fmt.Fprintln(stdout, "Not changed.")
		return exitDeclined
	}

	return runServiceInstall(p, adopt, forceRestart, !yes, stdout, stderr).exit
}

// installResult is what runServiceInstall did. exit is what `agentop service install`
// returns for it; the other two let a caller that reports in its own words (`agentop
// setup`) tell the outcomes apart without parsing text.
type installResult struct {
	exit           int  // what `agentop service install` returns
	alreadyCurrent bool // nothing needed changing, so nothing was touched
	healthy        bool // the health endpoint answered after the start
	// replaced: it went on to load the new job, which first unloads or restarts a
	// loaded one, so a previous Cortex under the supervisor may be down.
	replaced bool
}

// runServiceInstall is serviceInstall from the moment the user has agreed: every check
// that needs the supervisor, the config migration, and the start itself.
//
// adopt is the hand-started proxy to stop first (0 for none). The caller finds it
// before asking, so the preview and the action agree on which process that is.
// announceUnit prints the unit path, which the interactive install does and --yes
// does not.
//
// It writes exactly what serviceInstall always wrote, to the same streams. A caller
// that wants its own presentation passes buffers.
func runServiceInstall(p servicePaths, adopt int, forceRestart, announceUnit bool, stdout, stderr io.Writer) installResult {
	// Probed before anything is written. Without this the first sign of trouble was
	// launchctl's "Bootstrap failed: 5: Input/output error" after the unit was already on
	// disk — a message that names neither the cause nor a way forward. Reported from a
	// restricted sandbox environment.
	if ok, why := serviceManagerUsable(runtime.GOOS); !ok {
		fmt.Fprintf(stderr, "agentop: this environment cannot manage %ss (%s).\n\n"+
			"  Cortex still runs, just not supervised — start it yourself:\n"+
			"    %s --local\n\n"+
			"  It will not restart after a crash or come back at login while running that\n"+
			"  way. To stop it: kill that process.\n", supervisorName(runtime.GOOS), why, p.binary)
		return installResult{exit: exitNoSupervisor}
	}

	if _, serr := os.Stat(p.binary); serr != nil {
		fmt.Fprintf(stderr, "agentop: cortex not found at %s; install it first\n", p.binary)
		return installResult{exit: 1}
	}
	// launchd loads the LOGIN home's ~/Library/LaunchAgents, taken from the user
	// record — not $HOME. With $HOME pointed at a project directory (sandboxes do this)
	// the unit is written somewhere launchd will never scan, so bootstrap succeeds and
	// "comes back at login" is quietly false. Warn rather than refuse: it is a real way
	// to run, just not a persistent one.
	if lh := loginHome(); lh != "" && lh != p.home {
		fmt.Fprintf(stderr, "agentop: $HOME is %s but your login home is %s.\n"+
			"  The unit goes to $HOME/Library/LaunchAgents, which launchd does not scan at\n"+
			"  login, so Cortex will NOT come back after a logout. Crash recovery still\n"+
			"  works while you are logged in.\n\n", p.home, lh)
	}

	if p.configErr != nil {
		fmt.Fprintf(stderr, "agentop: %s will not load, so a supervised proxy could not start:\n  %v\n"+
			"  Fix it (or delete it and run: cortex --local --write-config), then re-run.\n",
			p.configFile, p.configErr)
		return installResult{exit: 1}
	}

	// Taking ownership of how the proxy runs is the natural moment to bring an
	// older config up to date: the service starts it with --config, which honours
	// listeners that --local skipped, so an unpinned transparent_proxy_addr would
	// start binding every interface precisely now.
	configChanged := false
	if changed, mErr := migrateConfig(p.configFile, stdout); mErr != nil {
		// Refuse only if continuing would actually expose something. A migration that
		// fails on a config already bound to loopback costs nothing to skip; one that
		// fails on a config with wildcard listeners would supervise a proxy publishing
		// on every interface, which is not a thing to do quietly.
		if exposed := wildcardListeners(p.configFile); len(exposed) > 0 {
			fmt.Fprintf(stderr, "agentop: could not update %s (%v),\n"+
				"  and as it stands it binds %s on every interface.\n"+
				"  Refusing to supervise that. Add `bind_loopback_only: true` under listener:,\n"+
				"  or delete the file and run: cortex --local --write-config\n",
				p.configFile, mErr, strings.Join(exposed, ", "))
			return installResult{exit: 1}
		}
		fmt.Fprintf(stderr, "agentop: could not update %s (%v); it already binds loopback only, continuing\n",
			p.configFile, mErr)
	} else if changed {
		configChanged = true
		// The paths were resolved from the pre-migration config, so anything the
		// migration added — health_addr above all — is not in them yet. Without this
		// the probe below is skipped for precisely the configs that were just fixed.
		p.healthURL = resolveHealthURL(p.configFile)
	}

	// Deliberately NOT configChanged: a running proxy hot-reloads pricing from the
	// file, so restarting for it would cut every attached session to apply an edit
	// that applies itself. And a failure only warns — a config without Bob's rate
	// exposes nothing, it just leaves Bob's requests unpriced.
	if _, bErr := migrateBobPricing(p.configFile, stdout); bErr != nil {
		fmt.Fprintf(stderr, "agentop: could not add IBM Bob's rate to %s (%v);\n"+
			"  Bob requests stay unpriced until it is added by hand — see docs/pricing.md, \"Billing units\"\n",
			p.configFile, bErr)
	}

	// A context-guru change needs a restart only when it turns accounting on (no
	// context operator was there); a running proxy reloads the rest from the file.
	// The metrics push always needs one. A failure only warns: the proxy runs as
	// it did before.
	if cgChanged, cgRestart, cgErr := migrateContextGuru(p.configFile, stdout); cgErr != nil {
		fmt.Fprintf(stderr, "agentop: could not add context-guru to %s (%v); continuing without it\n",
			p.configFile, cgErr)
	} else if cgChanged && cgRestart {
		configChanged = true
	}
	if mChanged, mErr := migrateMetricsPush(p.configFile, stdout); mErr != nil {
		fmt.Fprintf(stderr, "agentop: could not add metrics push to %s (%v); continuing without it\n",
			p.configFile, mErr)
	} else if mChanged {
		configChanged = true
	}

	// Nothing to do is a valid outcome, and the common one: this command is what the
	// one-liner runs every time, including when everything is already current. Without
	// this it went ahead with bootout + bootstrap, which restarts the proxy and cuts every
	// attached connection — costing each client the request it had in flight — for no
	// change at all. Re-running an installer should be free.
	//
	// Deliberately AFTER the migration: a config that still needs pins is a change, so
	// it must not be short-circuited. `changed` above is false only when the config was
	// already up to date.
	//
	// --restart opts out. `make dev-install` wants one command that ends with the built
	// bytes serving, and it must not have to reason about whether they differ from the
	// running ones — a rebuild that happens to be reproducible would otherwise silently
	// skip the restart, making the target's effect depend on whether the compiler was
	// deterministic that day.
	if installCanSkip(configChanged, forceRestart, func() bool { return serviceIsCurrent(runtime.GOOS, p) }) {
		fmt.Fprintf(stdout, "Already current: %s is running under %s and healthy.\n"+
			"  Nothing to change. Use `agentop service restart` to restart it anyway.\n",
			filepath.Base(p.binary), supervisorName(runtime.GOOS))
		return installResult{alreadyCurrent: true}
	}

	// Warned HERE, not earlier: past the no-op check we know a restart is really going
	// to happen. Announcing "connections will be cut" and then changing nothing would be
	// its own small lie, and it printed on every re-run.
	//
	// Replacing a running Cortex cuts whatever is talking to it. What that costs is one
	// in-flight request per connection, not the session: HTTPS_PROXY is fixed in each
	// client's environment so it cannot fall back to a direct connection, but it does
	// reconnect through the proxy on its next request. The measurements are in
	// docs/laptop-service.md, "Re-running the installer is safe" — kept in one place so a
	// re-measurement does not leave stale copies in three others.
	//
	// This used to read "cannot reconnect on its own — restart any session that starts
	// failing", which is what it looked like to me when a mid-stream request died and I
	// restarted the session that reported it. The session had not needed restarting.
	reportSessionInterruption(p, stdout)
	// Whether anything is SERVING, captured before the replacement and reported after it
	// succeeds — see reportHistoryCleared for why neither half of that is optional.
	wasServing := adopt > 0 || proxyServing(p)
	wasArchiving := wasServing && proxyArchives(p)

	if adopt > 0 {
		fmt.Fprintf(stdout, "Stopping pid %d...\n", adopt)
		if err := stopPID(adopt); err != nil {
			fmt.Fprintf(stderr, "agentop: could not stop pid %d (%v); stop it yourself and re-run\n", adopt, err)
			return installResult{exit: 1}
		}
		_ = os.Remove(p.pidFile)
	}

	rotateLog(p.logFile, maxLogBytes)
	tightenLog(p.logFile, stderr)

	if err := os.MkdirAll(filepath.Dir(p.unitFile), 0o755); err != nil {
		fmt.Fprintf(stderr, "agentop: %v\n", err)
		return installResult{exit: 1}
	}
	if err := writeFileAtomic(p.unitFile, []byte(renderUnit(p)), 0o644); err != nil {
		fmt.Fprintf(stderr, "agentop: writing %s: %v\n", p.unitFile, err)
		return installResult{exit: 1}
	}
	// Recorded here as well as on start/restart. loadService below may fail after this
	// point, and a stamp naming the binary we are about to launch is still the right
	// answer for the next install: it reflects the unit that was just written.
	writeProxyStamp(p)
	// A warning only: the proxy serves without automatic updates.
	updaterWritten := true
	if err := writeFileAtomic(p.updaterFile, []byte(renderUpdaterUnitFor(runtime.GOOS, p)), 0o644); err != nil {
		updaterWritten = false
		fmt.Fprintf(stderr, "agentop: writing %s: %v; automatic updates stay off until the next install\n", p.updaterFile, err)
	}
	// The path is not printed on the happy path: it is one more line of output on an
	// install that already says what happened, and `agentop service status` reports it
	// whenever someone actually needs it.
	if announceUnit {
		fmt.Fprintf(stdout, "Wrote %s\n", p.unitFile)
	}

	if err := loadService(runtime.GOOS, p, stdout); errors.Is(err, errLingerUnavailable) {
		// The unit IS loaded, so this is a caveat rather than a failure: keep going,
		// but never claim it survives a logout.
		fmt.Fprintf(stderr, "agentop: %v\n", err)
	} else if err != nil {
		// Leaving the unit behind would make serviceInstalled() true for something
		// that never loaded, so `service status` would report it installed and
		// `service stop` would act on a job the supervisor does not have.
		if rmErr := os.Remove(p.unitFile); rmErr != nil && !os.IsNotExist(rmErr) {
			fmt.Fprintf(stderr, "agentop: also could not remove %s: %v\n", p.unitFile, rmErr)
		}
		// Without the unit, uninstall says "Nothing to do" and leaves this file behind.
		if rmErr := os.Remove(p.updaterFile); rmErr != nil && !os.IsNotExist(rmErr) {
			fmt.Fprintf(stderr, "agentop: also could not remove %s: %v\n", p.updaterFile, rmErr)
		}
		fmt.Fprintf(stderr, "agentop: %v\n", err)
		return installResult{exit: 1, replaced: true}
	}
	if updaterWritten {
		if err := loadUpdater(runtime.GOOS, p); err != nil {
			fmt.Fprintf(stderr, "agentop: %v; automatic updates stay off until the next install\n", err)
		}
	}

	// "Loaded" is not "serving". A bad config is fatal at startup and a supervisor
	// turns that into a restart loop, so probe the health endpoint before claiming
	// success.
	// Health alone is not proof: an unadopted proxy (started by hand, no pidfile)
	// keeps the ports, the supervised copy loses the bind race and crash-loops, and
	// the probe cheerfully succeeds against the survivor. Ask the supervisor whether
	// OUR job is actually up before believing the probe.
	if running, why := supervisorRunning(runtime.GOOS, p); !running {
		fmt.Fprintf(stderr, "agentop: the unit loaded but the supervisor does not report it running (%s).\n"+
			"  Something else may hold the ports — check for a Cortex you started by hand:\n"+
			"    pgrep -lf "+pgrepProxyPattern+"\n"+
			"  Last log lines:\n", why)
		for _, line := range lastLines(p.logFile, 5) {
			fmt.Fprintf(stderr, "    %s\n", line)
		}
		return installResult{exit: 1, replaced: true}
	}

	if p.healthURL != "" {
		if waitHealthy(p.healthURL, serviceReadyTimeout) {
			reportInstallSuccess(runtime.GOOS, true, stdout)
			reportHistoryCleared(wasServing, wasArchiving, stdout)
			return installResult{healthy: true, replaced: true}
		}
		fmt.Fprintf(stderr, "\nagentop: installed, but nothing answered %s within %s.\n"+
			"  Check %s — a config error is fatal at startup and the supervisor will keep retrying.\n"+
			"  agentop service status shows the current state.\n", p.healthURL, serviceReadyTimeout, p.logFile)
		return installResult{exit: 1, replaced: true}
	}
	reportInstallSuccess(runtime.GOOS, false, stdout)
	reportHistoryCleared(wasServing, wasArchiving, stdout)
	return installResult{replaced: true}
}

// crashRecoveryNote explains why there are two cortex processes on macOS.
//
// launchd does not restart these agents — see renderUnitFor and
// cmd/cortex/supervise.go — so crash recovery belongs to the supervisor, not
// to KeepAlive. A package-level const so its content can be asserted on any platform,
// not only when the test happens to run on darwin.
const crashRecoveryNote = "A supervisor process handles crashes (launchd will not restart these agents)."

// reportInstallSuccess prints the outcome of an install that worked.
//
// ONE function for both outcomes, deliberately. This was previously two call sites
// that each had to remember to print the crash-recovery note, and one of them did not
// — so the note appeared only when the install could verify least, never on a normal
// healthy install. A test could have caught that; not being able to express it is
// better. There is now no "which path prints what" to get wrong.
//
// goos is a parameter for the reason loadService/controlService/supervisorRunning/
// unloadService take one (#1080): the darwin-only crash-recovery note and the two
// supervisor names are the whole output, and read off runtime.GOOS they can only
// ever be asserted on the host the test happens to run on — so one of the two
// platforms' output was always unverified, and the note's absence from the healthy
// branch was exactly the kind of bug that hid there. Callers pass runtime.GOOS.
func reportInstallSuccess(goos string, healthy bool, stdout io.Writer) {
	if healthy {
		fmt.Fprintf(stdout, "Running as a %s, healthy.\n", supervisorName(goos))
	} else {
		fmt.Fprintf(stdout, "Running as a %s.\n", supervisorName(goos))
	}
	if goos == "darwin" {
		fmt.Fprintln(stdout, crashRecoveryNote)
	}
}

func serviceUninstall(p servicePaths, yes bool, stdout, stderr io.Writer) int {
	if !serviceInstalled(p) {
		fmt.Fprintf(stdout, "Nothing to do: no unit at %s\n", p.unitFile)
		return 0
	}
	fmt.Fprintf(stdout, "This will stop and remove the %s at:\n  %s\n\n", supervisorName(runtime.GOOS), p.unitFile)
	fmt.Fprintf(stdout, "Cortex will no longer start at login. Claude Code and OpenCode stop working\n"+
		"whenever the proxy is not running — `agentop configure claude-code disable` and\n"+
		"`agentop configure opencode disable` remove that dependency.\n\n")
	if !yes && !serviceConfirm(stdout) {
		fmt.Fprintln(stdout, "Not changed.")
		return exitDeclined
	}
	removed, stopped := removeServiceStopped(p, stderr)
	if !removed {
		return 1
	}
	// launchd still had the job when the wait ran out: removed, but not yet stopped,
	// so not "Cortex is stopped" (the error above says why).
	if !stopped {
		fmt.Fprintf(stdout, "\nRemoved, but Cortex was still shutting down when uninstall stopped waiting, so it may still be running.\n"+
			"  launchd should finish stopping it. To check:  launchctl print gui/%d/%s\n"+
			"  The config and CA are untouched in %s\n", os.Getuid(), launchdLabel, filepath.Dir(p.configFile))
		return 1
	}
	// Not "start it yourself with a backgrounded proxy": running unsupervised is no
	// longer a mode this tool offers, and on macOS a hand-started proxy gets no crash
	// recovery at all. Point back at the supported path.
	fmt.Fprintf(stdout, "\nRemoved. Cortex is stopped; Claude Code and OpenCode will fail until it runs again.\n"+
		"  Set it up again with:  agentop service install\n"+
		"  Or unwire Claude Code: agentop configure claude-code disable\n"+
		"  Or unwire OpenCode:    agentop configure opencode disable\n"+
		"  The config and CA are untouched in %s\n", filepath.Dir(p.configFile))
	return 0
}

// removeService unloads the service and deletes its unit and launch stamp, reporting
// failures to stderr as serviceUninstall always has. It returns false only when the
// unit file could not be removed: the one failure that leaves the service looking
// installed.
func removeService(p servicePaths, stderr io.Writer) bool {
	removed, _ := removeServiceStopped(p, stderr)
	return removed
}

// removeServiceStopped is removeService that also says whether the job was seen to
// stop. stopped is false when launchd still had it when the wait after its bootout
// ran out, so a caller must not say Cortex is stopped.
func removeServiceStopped(p servicePaths, stderr io.Writer) (removed, stopped bool) {
	unloadErr, unitErr, stampErr := removeServiceReport(p)
	stopped = !errors.Is(unloadErr, errStillShuttingDown)
	if unloadErr != nil {
		_, _ = fmt.Fprintf(stderr, "agentop: %v\n", unloadErr)
	}
	if unitErr != nil {
		_, _ = fmt.Fprintf(stderr, "agentop: removing %s: %v\n", p.unitFile, unitErr)
		return false, stopped
	}
	if stampErr != nil {
		_, _ = fmt.Fprintf(stderr, "agentop: could not remove %s: %v\n", p.stampFile, stampErr)
	}
	return true, stopped
}

// removeServiceReport is removeService without the printing. uninstall needs the
// unload failure as well as the unit's, so it can say a job is still loaded.
func removeServiceReport(p servicePaths) (unloadErr, unitErr, stampErr error) {
	// A failed unload does not stop the removal: leaving the unit file behind would
	// make a reinstall look installed-but-dead.
	unloadErr = unloadService(runtime.GOOS, p)
	updaterErr := removeUpdater(runtime.GOOS, p)
	if err := os.Remove(p.unitFile); err != nil {
		return unloadErr, err, updaterErr
	}
	// Launch state, so it goes with the unit rather than surviving in ~/.cortex beside
	// the config and CA the message serviceUninstall prints promises are untouched.
	// Left behind, it would describe a service that no longer exists.
	if err := os.Remove(p.stampFile); err != nil && !os.IsNotExist(err) {
		stampErr = err
	}
	return unloadErr, nil, errors.Join(stampErr, updaterErr)
}

func serviceStatus(p servicePaths, stdout io.Writer) int {
	if !serviceInstalled(p) {
		fmt.Fprintf(stdout, "not installed (%s)\n", p.unitFile)
		if pid := adoptablePID(p); pid > 0 {
			fmt.Fprintf(stdout, "  a hand-started Cortex is running (pid %d); nothing restarts it\n", pid)
		}
		return 0
	}
	fmt.Fprintf(stdout, "installed: %s\n", p.unitFile)
	// Skew is worth naming before anything else: if the unit was written by a
	// different agentop, the rest of this output describes a job this binary may not be
	// able to manage.
	if w := unitWriterVersion(p.unitFile); w != "" && w != version {
		fmt.Fprintf(stdout, "WARNING: this unit was written by agentop %s; you are running %s.\n"+
			"  The unit also pins a fixed cortex path, which that agentop chose.\n"+
			"  Reinstall with this build to bring them back in step:  agentop service install\n",
			w, version)
	}

	// The CA cutoff, because "installed and healthy" is not the same as "seeing
	// anything". A client reads its CA file once at startup, so an agent older than
	// this CA is being tunnelled rather than observed — and nothing on its side says
	// so, because tunnelling is not an error. This is the only place that fact is
	// discoverable without reading the proxy log.
	if nb, caFile := bridgeCANotBefore(p.configFile); nb != "" {
		fmt.Fprintf(stdout, "TLS bridge CA: %s (minted %s)\n", caFile, nb)
		fmt.Fprintf(stdout, "  Agents started before that cannot be observed until restarted.\n")
		if p.forwardAddr != "" {
			// Filtered to the CLIENT side and paired with start times, because the
			// bare `lsof -nP -iTCP:<port>` this used to print does not answer the
			// question: it lists the proxy's own listening socket and its server-side
			// half of every connection, and shows no start times at all — so nothing
			// in it can be compared against the cutoff printed one line above.
			//
			// Matching the destination suffix rather than an IP literal keeps it
			// correct whichever loopback address the listener is on.
			fmt.Fprintf(stdout, "  Find them:  lsof -nP -iTCP -sTCP:ESTABLISHED"+
				" | awk '$9 ~ /->.*:%s$/ {print $2}' | sort -u"+
				" | xargs ps -o pid,lstart,comm -p\n", portOfAddr(p.forwardAddr))
		}
	}

	// A config that will not load names no health address, and status used to end here
	// on that: "installed:" alone, exit 0, whether or not anything was serving (#1282).
	// Both halves are worth saying, because both can be true at once: a running proxy
	// rejects the bad edit and keeps serving the config it last loaded, and nothing can
	// start from the file until it is fixed.
	if p.configErr != nil {
		what, fix := p.configProblem()
		fmt.Fprintf(stdout, "config: %s\n"+
			"  %s. A running Cortex keeps the config it last loaded, but none can start until then.\n", what, fix)
		if waitHealthy(p.probeURL(), 2*time.Second) {
			fmt.Fprintf(stdout, "Cortex is healthy according to %s, serving the config it last loaded\n", p.probeURL())
			return 1
		}
		// Not "NOT answering": silence at the built-in address says nothing about a
		// Cortex the file had moved to another health_addr, and claiming agents will
		// fail would be the misleading status this branch exists to replace.
		fmt.Fprintf(stdout, "Nothing answers %s, the built-in health address.\n"+
			"  The config is what names the address Cortex serves on, so this does not say whether it is running.\n"+
			"  Last log lines:\n", p.probeURL())
		for _, line := range lastLines(p.logFile, 5) {
			fmt.Fprintf(stdout, "    %s\n", line)
		}
		return 1
	}
	if p.healthURL == "" {
		return 0
	}
	if waitHealthy(p.healthURL, 2*time.Second) {
		fmt.Fprintf(stdout, "Cortex is healthy according to %s\n", p.healthURL)
		return 0
	}
	switch runtime.GOOS {
	case "linux":
		return reportUnitNotAnswering(p, unitStateOf(), stdout)
	case "darwin":
		return reportJobNotAnswering(p, jobStateOf(), stdout)
	}
	reportNotAnswering(p, stdout)
	return 1
}

// unitStateOf is how status reads systemd. A var so a test can hand it a state
// without a systemd to stop.
var unitStateOf = systemdUnitState

// jobStateOf is how status reads launchd, a var for the same reason.
var jobStateOf = launchdJobState

// reportJobNotAnswering is status's verdict on macOS when the health probe got no
// answer: reportUnitNotAnswering's, with launchd asked instead of systemd. Before it,
// a `service stop` read as "NOT answering … will fail", exit 1, exactly like a crash.
//
// As there, a stopped, disabled job is the one case that is not a failure, and the
// only one that exits 0, and each case names what launchd reports rather than how the
// job got there.
func reportJobNotAnswering(p servicePaths, s launchdState, stdout io.Writer) int {
	switch {
	case !s.known:
		reportNotAnswering(p, stdout)
		return 1
	case !s.session:
		// "you", not "nobody": the console may be another user's. And no promise that it
		// starts at the next login, since a `service stop` disabled it, and whether it
		// did cannot be asked without the session.
		fmt.Fprintf(stdout, "Cortex is not running: you are not logged in to this Mac's desktop, and it runs only in your desktop session.\n"+
			"  It starts at your next login at the screen, or at boot with automatic login, unless `agentop service stop` stopped it.\n"+
			"  An SSH login does not start it.\n")
		return 1
	case !s.loaded && s.disabled:
		fmt.Fprintf(stdout, "Cortex is stopped, and stays stopped across logins and reboots until you start it.\n"+
			"  Claude Code and OpenCode fail until it runs again:  agentop service start\n")
		return 0
	case !s.loaded:
		// Booted out but not disabled, so the next login loads it again: `launchctl
		// bootout` by hand, since `service stop` disables it too.
		fmt.Fprintf(stdout, "Cortex is stopped, but not disabled, so it starts again at the next login.\n"+
			"  Claude Code and OpenCode fail until it runs again:  agentop service start\n")
		return 1
	case s.state != "" && s.state != "running":
		// Loaded, and launchd is not running it. It restarts a job on its own, after
		// ThrottleInterval, unless it is holding starts back: "pending spawn, domain in
		// on-demand-only mode", for a while after every login, and sometimes for hours.
		fmt.Fprintf(stdout, "Cortex is NOT running: launchd has its job loaded but not running (state = %s).\n", s.state)
		printHolderLines(p, stdout)
		fmt.Fprintf(stdout, "  launchd may be holding its start back, as it does for a while after login. To start it now:\n"+
			"    agentop service restart\n"+
			"  Claude Code and OpenCode will fail meanwhile. Last log lines:\n")
		for _, line := range lastLines(p.logFile, 5) {
			fmt.Fprintf(stdout, "    %s\n", line)
		}
		return 1
	}
	// Running but silent: the supervisor is up and the proxy under it is not
	// answering, crashing or still starting.
	reportNotAnswering(p, stdout)
	return 1
}

// reportUnitNotAnswering is status's verdict on Linux when the health probe got no
// answer. Without asking systemd why, every case read as "NOT answering … Claude
// Code and OpenCode will fail", exit 1: a `service stop` looked exactly like a
// crash, and its log tail, the old proxy shutting down cleanly, made that worse.
//
// A stopped, disabled unit is the one case that is not a failure, so it alone exits
// 0. The agents that depend on Cortex fail all the same, so it says so, but as a
// consequence of the stop rather than as an alarm.
//
// Each case names only what systemd reports, never how the unit got there. Stopped
// and disabled is what `service stop` leaves, but so is a unit file that was never
// enabled, and systemd cannot tell the two apart. Anything outside these cases (a
// unit systemd has not loaded, a masked one) gets the general message, rather than
// a guess.
func reportUnitNotAnswering(p servicePaths, s unitState, stdout io.Writer) int {
	switch {
	case !s.known || s.load != "loaded":
		reportNotAnswering(p, stdout)
		return 1
	case s.active == "inactive" && s.enabled == "disabled":
		fmt.Fprintf(stdout, "Cortex is stopped, and stays stopped across logins and reboots until you start it.\n"+
			"  Claude Code and OpenCode fail until it runs again:  agentop service start\n")
		return 0
	case s.active == "inactive" && (s.enabled == "enabled" || s.enabled == "enabled-runtime"):
		// Stopped but still enabled, so it comes back at the next login or boot:
		// `systemctl --user stop` by hand, or a unit that exited cleanly, which the
		// proxy does not do on its own.
		fmt.Fprintf(stdout, "Cortex is stopped, but still enabled, so it starts again at the next login or boot.\n"+
			"  Claude Code and OpenCode fail until it runs again:  agentop service start\n")
		return 1
	// The two crash states name a foreign process holding the forward port, as
	// reportNotAnswering does, and before the consequence (#1122). On Linux this
	// is where that case lands: cortex exits 3 when it cannot bind, and
	// Restart=on-failure loops it through auto-restart into failed. It never
	// stays active long enough to reach the default branch below.
	case s.active == "failed":
		fmt.Fprintf(stdout, "Cortex is NOT running: systemd stopped restarting it (%s) after %d restart(s).\n",
			s.result, s.restarts)
		printHolderLines(p, stdout)
		fmt.Fprintf(stdout, "  Claude Code and OpenCode will fail while this is true. Fix the cause in the log, then:\n"+
			"    agentop service restart\n"+
			"  Last log lines:\n")
		for _, line := range lastLines(p.logFile, 5) {
			fmt.Fprintf(stdout, "    %s\n", line)
		}
		return 1
	case s.active == "activating" && s.sub == "auto-restart":
		fmt.Fprintf(stdout, "Cortex is NOT running: it exited (%s) and systemd is restarting it (restart %d).\n",
			s.result, s.restarts+1)
		printHolderLines(p, stdout)
		fmt.Fprintf(stdout, "  If this repeats, the log says why. Claude Code and OpenCode will fail meanwhile. Last log lines:\n")
		for _, line := range lastLines(p.logFile, 5) {
			fmt.Fprintf(stdout, "    %s\n", line)
		}
		return 1
	}
	// Active but silent, or still starting. A foreign holder can show here too,
	// but only in the moment between cortex starting and its bind failing.
	reportNotAnswering(p, stdout)
	return 1
}

// builtinHealthURL is where the built-in config (cortex --local --write-config) serves
// /healthz. It stands in for the configured address when the config will not load, as
// defaultCortexStatsURL stands in for the stats address: the file that names the real
// one cannot be read. A var so a test probes its own server rather than the Cortex on
// the machine running it.
var builtinHealthURL = "http://127.0.0.1:47604/healthz"

// configProblem is what is wrong with a config that will not load, and what fixes
// it. A missing file is its own case, worded as install words it: "will not load:
// reading config: open …: no such file or directory … Fix the file" names a fix for
// a file that is not there, and setup's own remedy for a broken one is to move it
// aside.
func (p servicePaths) configProblem() (what, fix string) {
	if errors.Is(p.configErr, fs.ErrNotExist) {
		return "no config at " + p.configFile, "Create it with `cortex --local --write-config`"
	}
	return p.configFile + " will not load: " + p.configErr.Error(), "Fix the file"
}

// probeURL is the health endpoint to ask whether a Cortex is serving: the configured
// one, or builtinHealthURL when the config will not load.
func (p servicePaths) probeURL() string {
	if p.configErr != nil {
		return builtinHealthURL
	}
	return p.healthURL
}

// proxyServing reports whether a Cortex answers its health check now, in the short
// probe install takes before replacing one. A no is only sure when the config loads:
// otherwise the probe went to builtinHealthURL, and a Cortex on a health_addr the file
// moved does not answer there.
func proxyServing(p servicePaths) bool {
	u := p.probeURL()
	return u != "" && waitHealthy(u, historyProbeBudget)
}

// reportNotAnswering names the state worth naming loudly: installed but not serving,
// so a configured Claude Code or OpenCode is pointed at a proxy that is not answering.
// When something else holds the forward port, that is named first — it is the one
// cause of this silence that no amount of restarting fixes (#1122).
func reportNotAnswering(p servicePaths, stdout io.Writer) {
	fmt.Fprintf(stdout, "Cortex is NOT answering %s\n", p.healthURL)
	printHolderLines(p, stdout)
	fmt.Fprintf(stdout, "  Claude Code and OpenCode will fail while this is true. Last log lines:\n")
	for _, line := range lastLines(p.logFile, 5) {
		fmt.Fprintf(stdout, "    %s\n", line)
	}
}

// printHolderLines writes foreignHolderLines under a status headline, indented as
// its detail. Every verdict that can follow a bind failure calls it, so none of
// them drops the holder.
func printHolderLines(p servicePaths, stdout io.Writer) {
	for _, line := range foreignHolderLines(p) {
		fmt.Fprintf(stdout, "  %s\n", line)
	}
}

// foreignHolderLines names a process that holds the forward port and is not this
// install's proxy, in the sentence setup's own preflight uses — it is the same
// condition met at a different time, and `service install` cannot catch it because the
// other install may be started long afterwards. The proxy's log says it too, on every
// restart attempt, but the log tail below is five lines of a supervisor's output and
// the one line that explains them should not have to be found in it.
//
// Empty when the port is free, when our own proxy holds it (the pidfile is stale, or
// it is starting), or when the holder cannot be named: "something holds it" would add
// noise rather than an answer.
func foreignHolderLines(p servicePaths) []string {
	if p.forwardAddr == "" {
		return nil
	}
	pid, exe, ok := portHolder(portOfAddr(p.forwardAddr))
	if !ok || ourProxy(filepath.Dir(p.binary), p.pidFile, pid, exe) {
		return nil
	}
	lines := []string{fmt.Sprintf("%s is held by %s (pid %d), not this Cortex", p.forwardAddr, tildePath(p.home, exe), pid)}
	// A foreign Cortex also explains the OTHER symptom, which does not look related:
	// requests do reach the port, and are bridged with that install's CA, so agents
	// report a self-signed certificate rather than a connection failure.
	if b := filepath.Base(exe); b == proxyBinary || b == preRenameBinary {
		lines = append(lines, "That is another Cortex, so requests reaching it are bridged with ITS CA — which is the self-signed-certificate error agents report.")
	}
	switch job := holderJob(runtime.GOOS, pid); {
	case job != "": // a kill would only have its supervisor start it again
		lines = append(lines, "Stop the job that runs it: "+job)
	case runtime.GOOS == "darwin":
		lines = append(lines, fmt.Sprintf("Stop it:  kill %d  — or, if it is an older Cortex service:  %s", pid, launchdBootout(launchdLabel)))
	default:
		lines = append(lines, fmt.Sprintf("Stop it:  kill %d  — or, if it is an older Cortex service:  systemctl --user disable --now %s", pid, systemdUnit))
	}
	return lines
}

// serviceControl is the whole reason users never need launchctl or systemctl: a
// plain kill against a supervised process is undone in seconds, which reads as the
// process refusing to die.
func serviceControl(action string, p servicePaths, stdout, stderr io.Writer) int {
	if !serviceInstalled(p) {
		fmt.Fprintf(stderr, "agentop: no service installed (%s). Install it with:\n"+
			"  agentop service install\n", p.unitFile)
		return 1
	}
	// Refused before anything is stopped, as install refuses it. A running proxy that
	// rejected the edit is still serving the config it last loaded; what a start brings
	// up exits at once. On macOS the --supervise parent hides that, as launchd reports
	// the parent running, and the config names no health URL to probe, so a restart
	// onto a broken file would kill a serving proxy and report it restarted (#1282). A
	// stop needs no config.
	if action != "stop" && p.configErr != nil {
		what, fix := p.configProblem()
		fmt.Fprintf(stderr, "agentop: %s, so Cortex could not start.\n"+
			"  Nothing was stopped or started: a running Cortex keeps the config it last loaded.\n"+
			"  %s, then run: agentop service %s\n", what, fix, action)
		return 1
	}
	// Both BEFORE the action: the connections still exist, and whether a proxy was
	// serving decides what the action did to it. Only a stop can get here with a
	// config that will not load, and for it a probe that found nothing is not a no.
	n := -1
	if action == "stop" {
		n = establishedConns(p.forwardAddr)
	}
	wasServing := proxyServing(p)
	known := wasServing || p.configErr == nil
	verb := controlVerb(runtime.GOOS, action, wasServing)
	if action == "start" || action == "restart" {
		rotateLog(p.logFile, maxLogBytes)
		// tightenLog must follow every rotation, not just the install. Rotation renames
		// the old file away, so the supervisor creates a fresh one under its own
		// umask — measured at 0644, which silently undid the 0600 this sets.
		tightenLog(p.logFile, stderr)
	}
	if err := controlService(runtime.GOOS, action, p, stdout); err != nil {
		fmt.Fprintf(stderr, "agentop: %v\n", err)
		return 1
	}
	if action == "start" || action == "restart" {
		// The supervisor has just launched whatever p.binary holds now, so this is the
		// moment to record those bytes. Without it, replacing the binary and restarting
		// would leave the stamp naming something neither on disk nor running, and the
		// next install would restart a service that was already serving the right code.
		writeProxyStamp(p)
	}
	switch action {
	case "stop":
		switch {
		case !known:
			fmt.Fprintln(stdout, "Cortex proxy is stopped, and it will stay stopped across logins.")
		case verb == "stopped":
			fmt.Fprintln(stdout, "Cortex proxy stopped, and it will stay stopped across logins.")
		default:
			fmt.Fprintln(stdout, "Cortex proxy was not running; it will stay stopped across logins.")
		}
		fmt.Fprintln(stdout, "  agentop service start")
		if n > 0 {
			fmt.Fprintf(stdout, "\n  %d connection(s) were attached to %s and have just been cut.\n",
				n, p.forwardAddr)
			fmt.Fprintln(stdout, "  Clients cannot fall back to a direct connection — HTTPS_PROXY is fixed")
			fmt.Fprintln(stdout, "  in their environment at startup — so they will keep failing until you run")
			fmt.Fprintln(stdout, "  agentop service start. They reconnect on their own once it is back;")
			fmt.Fprintln(stdout, "  restarting the sessions themselves is not necessary.")
		}
		return 0
	default:
		// Same gate install uses: an unadopted proxy holding the ports answers the
		// probe while OUR job crash-loops on the bind, so health alone would report a
		// restart that did not happen.
		did := verb
		if did == "" {
			did = "started"
		}
		if running, why := supervisorRunning(runtime.GOOS, p); !running {
			fmt.Fprintf(stderr, "agentop: Cortex proxy %s, but the supervisor does not report it running (%s).\n"+
				"  Check for a Cortex started by hand holding the ports: pgrep -lf "+pgrepProxyPattern+"\n", did, why)
			for _, line := range lastLines(p.logFile, 5) {
				fmt.Fprintf(stderr, "    %s\n", line)
			}
			return 1
		}
		if p.healthURL != "" && !waitHealthy(p.healthURL, serviceReadyTimeout) {
			fmt.Fprintf(stderr, "agentop: Cortex proxy %s, but nothing answered %s. Last log lines:\n", did, p.healthURL)
			for _, line := range lastLines(p.logFile, 5) {
				fmt.Fprintf(stderr, "    %s\n", line)
			}
			return 1
		}
		if verb == "" {
			fmt.Fprintln(stdout, "Cortex proxy was already running.")
		} else {
			fmt.Fprintf(stdout, "Cortex proxy %s.\n", verb)
		}
		return 0
	}
}

// controlVerb is what start, restart or stop did to the proxy, given whether one was
// serving before: named for what happened, not for the command that asked, because a
// bare "Restarted." says neither what restarted nor whether anything had been running
// (#1282). A restart with nothing serving started one, and a start over one that was
// serving restarted it on macOS, where loadService boots out the running job first.
// "" is an action that changed nothing: a stop with nothing serving, or a start that
// systemd's enable --now answers by leaving an active unit alone.
func controlVerb(goos, action string, wasServing bool) string {
	switch {
	case action == "stop" && wasServing:
		return "stopped"
	case action == "stop":
		return "" // there was nothing serving to stop
	case !wasServing:
		return "started"
	case action == "start" && goos != "darwin":
		return ""
	}
	return "restarted"
}

// tightenLog makes the proxy log owner-only before the supervisor opens it.
//
// The supervisor creates it with its own umask — 0644 in practice — and it records
// every host the proxy talks to. Creating it first means the supervisor appends to a
// file that is already tight; the chmod also catches one an earlier install left
// loose. Best-effort throughout: a log mode is not worth failing an install over.
func tightenLog(path string, stderr io.Writer) {
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		_ = f.Close()
	}
	if err := os.Chmod(path, 0o600); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(stderr, "agentop: could not tighten %s (%v); continuing\n", path, err)
	}
}

// wildcardListeners names the listener addresses that are not bound to loopback,
// so a refusal can say what is actually exposed.
func wildcardListeners(cortexCfg string) []string {
	cfg, err := config.Load(cortexCfg)
	if err != nil {
		return nil // unreadable: the caller's own error already covers it
	}
	config.ApplyPreset(cfg)
	var out []string
	for name, addr := range map[string]string{
		"forward_proxy_addr":     cfg.Listener.ForwardProxyAddr,
		"session_api_addr":       cfg.Listener.SessionAPIAddr,
		"health_addr":            cfg.Listener.HealthAddr,
		"transparent_proxy_addr": cfg.Listener.TransparentProxyAddr,
		"stats address":          cfg.Stats.StatsAddress,
	} {
		if addr == "" {
			continue
		}
		if host, _, serr := net.SplitHostPort(addr); serr == nil && !isLoopbackHost(host) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// isLoopbackHost treats an empty host as a wildcard, which is exactly what ":9091"
// means.
func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return host == "localhost"
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// loginHome returns the home directory from the user record, or "" if it cannot be
// determined. Deliberately not os.UserHomeDir, which returns $HOME — the value whose
// trustworthiness is the question.
func loginHome() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	u := os.Getenv("USER")
	if u == "" {
		out, err := exec.Command("id", "-un").Output()
		if err != nil {
			return ""
		}
		u = strings.TrimSpace(string(out))
	}
	out, err := exec.Command("dscl", ".", "-read", "/Users/"+u, "NFSHomeDirectory").Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return ""
	}
	return fields[len(fields)-1]
}

// reportSessionInterruption names how many clients a restart will disconnect.
//
// HTTPS_PROXY is baked into each client's environment when it starts, so none of them can
// fall back to a direct connection — but they do reconnect through the proxy on their next
// request, in well under a second (docs/laptop-service.md has the measurements). So the
// cost is the requests in flight, one per connection, and naming the count turns that into
// a five-second diagnosis instead of a bug report.
//
// Silent when there is nothing attached, or when we cannot tell — a confident "0" would be
// worse than no number.
func reportSessionInterruption(p servicePaths, stdout io.Writer) {
	if n := establishedConns(p.forwardAddr); n > 0 {
		fmt.Fprintf(stdout, "  %d connection(s) will be cut. Clients reconnect on their next\n"+
			"  request — a request in flight right now fails.\n", n)
	}
}

// historyProbeBudget is how long the pre-replacement liveness check may take.
//
// Short deliberately: on loopback a live proxy answers on the first attempt and a dead
// port refuses immediately, so this costs nothing in either direction. It is not
// supervisorRunning, which polls to serviceReadyTimeout and would therefore make every
// FIRST install — the case with nothing to find — wait out the whole budget.
const historyProbeBudget = 250 * time.Millisecond

// reportHistoryCleared names the one consequence of a restart that nothing else reports.
//
// wasServing must mean SERVING, and must have been sampled before the replacement:
//
//   - not "installed". That was the first version of this, and serviceInstalled is
//     os.Stat on the unit file. A service that is installed and stopped — which `service
//     stop` makes persist across logouts, deliberately — has a unit on disk and no store,
//     so it got told a timeline it was not reading had been cleared. Precisely the false
//     line this commit removed from the Makefile, one path over.
//   - not sampled after. The probe cannot run once the replacement has started, because
//     by then the answer is about the new process.
//
// And it is emitted only on a success path, because it asserts an accomplished fact where
// its neighbour reportSessionInterruption makes a prediction ("will be cut"). A prediction
// is safe to print early; this is not — printed before the replacement, an install that
// then failed had already claimed the history was gone.
//
// Extracted rather than inlined so the gate is assertable: serviceInstall reaches these
// lines only after writing a unit file and calling launchctl, which a unit test cannot.
//
// archived is whether the replaced proxy ran a session archive; see proxyArchives. There the
// restart clears memory and not the history, so saying it was cleared would be false.
func reportHistoryCleared(wasServing, archived bool, stdout io.Writer) {
	if !wasServing {
		return
	}
	if archived {
		fmt.Fprintln(stdout, "  The proxy's memory is cleared, but its session archive is not: agentop")
		fmt.Fprintln(stdout, "  still lists every session it holds.")
		return
	}
	fmt.Fprintln(stdout, "  Captured session history is cleared: the store is in memory, so any")
	fmt.Fprintln(stdout, "  timeline you were reading in agentop starts over.")
}

// proxyArchives reports whether the proxy now answering on p's session API runs a session
// archive: its ?archived=true list carries an archive object only then. Asked of the running
// proxy, before it is replaced, because the history a restart keeps or loses is that proxy's —
// the first restart onto an archiving release replaces one that never wrote any.
func proxyArchives(p servicePaths) bool {
	cfg, err := config.Load(p.configFile)
	if err != nil {
		return false
	}
	base := dialURL(cfg.Listener.SessionAPIAddr)
	if base == "" {
		return false
	}
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(base + "/v1/sessions?archived=true") //nolint:noctx // bounded by Timeout
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var body struct {
		Archive json.RawMessage `json:"archive"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&body); err != nil {
		return false
	}
	return len(body.Archive) > 0 && string(body.Archive) != "null"
}

// serviceIsCurrent reports whether the installed service already matches what
// serviceInstall would write, and is actually serving.
//
// Every clause is necessary, because each one is a way for "installed" to be a lie:
// a unit written by a different agentop pins whatever binary THAT one chose; a unit naming
// a different binary or config is stale; a job the supervisor does not report running is
// the installed-but-dead state; and "loaded" is not "serving", which is where a bad
// config hides.
//
// goos is a parameter for the reason the four functions #1080 refactored take one: the
// --supervise clause below is darwin-only, and read off runtime.GOOS it could be
// exercised on a Mac and nowhere else — so on Linux nothing proved that clause stays
// out of the way, and on Linux CI nothing proved it fires. Callers pass runtime.GOOS.
func serviceIsCurrent(goos string, p servicePaths) bool {
	if !serviceInstalled(p) {
		return false
	}
	if unitWriterVersion(p.unitFile) != version {
		return false
	}
	if !updaterUnitCurrent(goos, p) {
		return false
	}
	// A unit written before the proxy moved behind `serve` starts the viewer on a
	// restart, not the proxy. The version check alone does not catch it: every
	// `make dev-install` build has the version "dev", so a dev install would keep a
	// stale unit forever. Checked on the text, which is what launchd and systemd
	// actually run.
	if body, err := os.ReadFile(p.unitFile); err == nil && !unitStartsServe(string(body)) { //nolint:gosec // path we wrote
		return false
	}
	unit, err := os.ReadFile(p.unitFile) //nolint:gosec // path we wrote
	if err != nil {
		return false
	}
	body := string(unit)
	if !strings.Contains(body, p.binary) || !strings.Contains(body, p.configFile) {
		return false
	}
	if !proxyBinaryUnchanged(p) {
		return false
	}
	// On macOS the proxy must be supervised; a unit that lost --supervise would leave
	// crashes unrecovered, which is the whole point of the feature.
	if goos == "darwin" && !strings.Contains(body, "--supervise") {
		return false
	}
	// On Linux the unit supervises only in praxis mode. A unit that does not agree
	// with the config file must be written again.
	if goos == "linux" && strings.Contains(body, "--supervise") != configPraxisEnabled(p.configFile) {
		return false
	}
	if running, _ := supervisorRunning(goos, p); !running {
		return false
	}
	if p.healthURL == "" {
		return false // cannot confirm it is serving, so do not claim it is
	}
	return waitHealthy(p.healthURL, 2*time.Second)
}

// configPraxisEnabled reports whether the config file at path sets praxis.enabled.
// It is false when the file does not load.
func configPraxisEnabled(path string) bool {
	cfg, err := config.Load(path)
	return err == nil && cfg.PraxisEnabled()
}

// proxyBinaryUnchanged reports whether the binary on disk is still the one the unit
// was written for.
//
// Separate from serviceIsCurrent because it is the one clause there that can be
// checked without a live supervisor and a serving port, and because it is the clause
// that was missing: the unit naming the right binary PATH is not the same as that
// path holding the bytes we installed, and every OTHER clause is satisfied when it
// does not. Replacing the binary in place — a source rebuild, or an installer
// overwriting it — left install reporting "Already current: cortex is
// running under launchd and healthy" while the running process was the previous
// build. True of the unit, false of the service, and silent either way.
//
// A missing stamp counts as changed, which costs exactly one restart on the upgrade
// that introduces it and then never again. The opposite default would make the first
// dev install after upgrading silently skip its restart.
func proxyBinaryUnchanged(p servicePaths) bool {
	want := readProxyStamp(p)
	return want != "" && want == binarySHA256(p.binary)
}

// installCanSkip decides whether install may return having touched nothing.
//
// current is a FUNC, not a bool, and that is the point: serviceIsCurrent probes the
// health endpoint with a 2s budget, so evaluating it eagerly would spend that wait on
// every run that had already decided to restart. Both early exits must stay lazy.
func installCanSkip(configChanged, forceRestart bool, current func() bool) bool {
	if configChanged || forceRestart {
		return false
	}
	return current()
}

// bridgeCANotBefore returns the bridge CA's NotBefore in RFC3339 and the file it
// came from, or empty strings when there is no bridge, no CA yet, or the config
// will not load. Every failure is silent: this is one advisory line in `status`,
// and a broken config must still let status report the things it can.
func bridgeCANotBefore(cortexCfg string) (notBefore, caFile string) {
	cfg, err := config.Load(cortexCfg)
	if err != nil || cfg.TLSBridge == nil || cfg.TLSBridge.CADir == "" {
		return "", ""
	}
	caFile = filepath.Join(cfg.TLSBridge.CADir, "ca.crt")
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		return "", ""
	}
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return "", ""
	}
	crt, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return "", ""
	}
	return crt.NotBefore.Local().Format(time.RFC3339), caFile
}

// portOfAddr is the port of a host:port, or the input unchanged when it has no
// colon — so the suggested lsof command is still recognisable rather than empty.
func portOfAddr(addr string) string {
	if _, port, err := net.SplitHostPort(addr); err == nil && port != "" {
		return port
	}
	return addr
}

// unitStartsServe reports whether a service unit's body starts the proxy with the
// `serve` command.
//
// The proxy used to be a flags-only start, so a unit from before that change reads
// `<cortex> --supervise --config X`. Handing that command line to a current cortex
// still starts the proxy — the legacy form is supported permanently — but the unit is
// not what setup writes now, and `serviceIsCurrent` has to say so or a dev install
// (version "dev" on every build) would never be rewritten.
//
// Matched on the word with its surrounding spaces, in either the launchd XML
// (`<string>serve</string>`) or the systemd ExecStart (`… serve --config …`), so that
// a path containing "serve" does not count.
func unitStartsServe(body string) bool {
	// launchd: ProgramArguments is one <string> per argument, so an exact element is
	// already position-exact and an executable path holding the word cannot match.
	if strings.Contains(body, "<string>"+serveCmd+"</string>") {
		return true
	}
	// systemd: only the argument straight after the executable counts. The first
	// version of this tested strings.Contains(body, " serve "), which is true of a unit
	// whose ExecStart path merely contains the word - /home/me/my serve dir/cortex -
	// and the fixture beside it used a path without spaces, so it could not fail.
	for _, line := range strings.Split(body, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart=")
		if !ok {
			continue
		}
		if args := execStartArgs(rest); len(args) > 1 && args[1] == serveCmd {
			return true
		}
	}
	return false
}

// execStartArgs splits a systemd ExecStart value into its arguments, honouring the
// double quotes systemd wants around a path that has spaces in it. Splitting on
// whitespace first is what misreads such a path, so the quoted executable comes off
// before anything else does.
func execStartArgs(v string) []string {
	v = strings.TrimSpace(v)
	v = strings.TrimLeft(v, "-@:+!") // systemd's ExecStart prefix characters
	if strings.HasPrefix(v, `"`) {
		if end := strings.Index(v[1:], `"`); end >= 0 {
			return append([]string{v[1 : end+1]}, strings.Fields(v[end+2:])...)
		}
	}
	return strings.Fields(v)
}
