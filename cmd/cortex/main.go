// Package main is the proxy-sidecar authbridge binary: HTTP forward
// proxy + reverse proxy, no Envoy / gRPC dependencies. It links only the
// plugins its build tags name — nothing is compiled in by default. Every
// plugin has its own core/plugins/all/plugins_<name>.go file gated by
// `//go:build include_plugin_<name>`, so a binary contains exactly the
// set it was built with. main.go imports no plugin package directly.
//
// Tag sets are generated per profile by scripts/profile-tags:
// `local` for the desktop artifact (the three parsers + tool-prune),
// `full` for the Kubernetes image. A build with no tags registers no
// plugins and will reject any config that names one.
//
// Mode is hardcoded to proxy-sidecar; YAML configs that specify a
// different mode are rejected at boot. For envoy-sidecar mode, use
// cmd/cortex-envoy.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	events "github.com/rossoctl/accountant/events"
	cli "github.com/rossoctl/cortex/cmd/agentop/cli"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/accounting/reqstats"
	"github.com/rossoctl/cortex/core/auth"
	"github.com/rossoctl/cortex/core/bootstrap"
	"github.com/rossoctl/cortex/core/clientstate"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/cost/ledger"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/memstore"
	"github.com/rossoctl/cortex/core/observe"
	"github.com/rossoctl/cortex/core/peerproc"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins"
	"github.com/rossoctl/cortex/core/portable"
	"github.com/rossoctl/cortex/core/project"
	"github.com/rossoctl/cortex/core/reloader"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
	"github.com/rossoctl/cortex/core/session/importer"
	bobimport "github.com/rossoctl/cortex/core/session/importer/bob"
	claudeimport "github.com/rossoctl/cortex/core/session/importer/claude"
	codeximport "github.com/rossoctl/cortex/core/session/importer/codex"
	opencodeimport "github.com/rossoctl/cortex/core/session/importer/opencode"
	piimport "github.com/rossoctl/cortex/core/session/importer/pi"
	"github.com/rossoctl/cortex/core/sessionapi"
	"github.com/rossoctl/cortex/core/spiffe"
	"github.com/rossoctl/cortex/core/tlsbridge"
	authtls "github.com/rossoctl/cortex/core/tlsconfig"
	"go.opentelemetry.io/otel/metric"

	// Only HTTP listeners are compiled in: no extproc
	// (no gRPC, no envoy types).
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/listener/reverseproxy"
	"github.com/rossoctl/cortex/core/listener/skiphost"
	"github.com/rossoctl/cortex/core/listener/transparentproxy"

	// Plugins are wired via core/plugins/all: one plugins_<name>.go file per
	// plugin, each gated by `//go:build include_plugin_<name>`. main.go imports
	// no plugin package directly, so a binary links exactly the set its profile
	// names (see scripts/profile-tags).
	_ "github.com/rossoctl/cortex/core/plugins/all"
)

// version is the cortex build version, overridden at release time
// via -ldflags "-X main.version=<tag>". Defaults to "dev" for local builds.
//
// The one version number for the whole binary: runAgentop hands it to the agentop
// commands, which used to be stamped separately in a binary of their own.
var version = "dev"

// revision is the commit a local build was made from, "+dirty" appended when its tree
// had uncommitted changes. Set by `make cortex` via -ldflags "-X main.revision=...",
// from git run in the tree being built; empty for any other build.
//
// Read only by the agentop commands, whose viewer shows it in the title bar so that
// two local builds can be told apart — "dev" alone cannot. Not in versionLine: the
// service unit records that string and compares against it, and a revision there
// would make every rebuild look like a different install.
//
// Not taken from runtime/debug's VCS settings: Go recognises only a .git directory,
// so a build in an in-repo worktree, whose .git is a file, is stamped with the
// enclosing checkout's HEAD and dirty state.
var revision string

// versionLine is what --version prints: "cortex <version>", or
// "cortex (cpex) <version>" for a cpex build. agentop and install.sh read the
// last word as the version, so the variant goes before it.
func versionLine() string {
	if variant == "" {
		return "cortex " + version
	}
	return "cortex " + variant + " " + version
}

// localInstall is set when this process was started from a local install's config
// (startedFromLocalInstall). It suppresses listeners that only make sense with
// iptables enforce-redirect: a laptop uses cooperative HTTPS_PROXY, so nothing
// is ever REDIRECTed to the transparent listener and opening it would just be
// an idle port. The forward-role preset defaults transparent_proxy_addr to
// :8082, and config can't unset it (the preset refills an empty value), so this
// gate is the only way to keep a laptop to the listeners it actually uses.
//
// NOT --local alone, which is what it used to be: every service install runs
// --config, so the supervised proxy bound the transparent listener on a port the
// installer never probed, and an occupied one crash-looped it (#1254).
var localInstall bool

// localStatePath is agentop's state file for this --local install, resolved while
// --local sets up and consumed later, once the bridge CA has been loaded, to warn
// about a client pointed at a different CA. Empty when not in --local: outside it
// there is no agentop-managed client to compare against.
var localStatePath string

// spiffeProviderNeeded reports whether any configured feature actually consumes
// the SPIFFE Provider: top-level mTLS (needs the X509Source on both listeners)
// or a plugin that needs the JWT-SVID source (token-exchange with
// identity.type=spiffe, cpex with a workload.audience). When nothing consumes
// it, the provider — and its blocking SPIRE Workload API dial in NewProvider —
// is skipped, so the binary boots even on clusters without SPIRE.
func spiffeProviderNeeded(c *config.Config) bool {
	if c.MTLS != nil {
		return true
	}
	for _, p := range c.Pipeline.Inbound.Plugins {
		if pluginUsesSPIFFEIdentity(p) {
			return true
		}
	}
	for _, p := range c.Pipeline.Outbound.Plugins {
		if pluginUsesSPIFFEIdentity(p) {
			return true
		}
	}
	return false
}

// spiffeIdentityType is the `identity.type` config value that selects the
// SPIFFE identity scheme. It is a shared config convention (token-exchange is
// the only consumer today); kept as a local constant so main.go stays
// decoupled from any specific plugin package — every plugin is build-tag
// excludable via core/plugins/all/plugins_<name>.go.
const spiffeIdentityType = "spiffe"

// pluginUsesSPIFFEIdentity reports whether a plugin's config consumes the
// Provider: identity.type=spiffe (token-exchange) or a workload.audience (cpex,
// which presents the pod's JWT-SVID as the calling workload). A new
// SPIFFE-consuming plugin must either follow one of these conventions or extend
// this predicate.
func pluginUsesSPIFFEIdentity(p config.PluginEntry) bool {
	if len(p.Config) == 0 {
		return false
	}
	var probe struct {
		Identity struct {
			Type string `json:"type"`
		} `json:"identity"`
		Workload struct {
			Audience string `json:"audience"`
		} `json:"workload"`
	}
	if err := json.Unmarshal(p.Config, &probe); err != nil {
		// Unparseable here just means the plugin's own typed decode will fail
		// later with a precise error; don't force the provider on for it.
		return false
	}
	return probe.Identity.Type == spiffeIdentityType || probe.Workload.Audience != ""
}

// warnCostLedgerNeedsSessions says out loud that the cost ledger will not run
// because session tracking is off. Safe to call unconditionally — it checks both
// settings itself, and stays silent when there is nothing to report.
//
// The ledger records by being registered as a Recorder on the session store, and the
// whole block that constructs it is nested inside `if cfg.Session.SessionEnabled()`.
// With sessions off it is therefore unreachable rather than merely idle — and it used
// to be unreachable in complete silence: no error, no warning, not one log line
// naming the ledger, so an operator whose cost history was empty had to read main.go
// to find out why.
//
// The explicit contradiction (`cost_ledger.enabled: true` with `session.enabled:
// false`) is refused at load by config.Validate, so it never reaches here. What
// reaches here is the DEFAULT-ON case: a local install has the ledger on without
// anyone writing it down, and turning sessions off there is a legitimate choice that
// still silently costs the cost history. Only this binary knows which default
// applies, which is why the line is emitted here rather than in the config package.
//
// Names both settings, because the fix is a decision between them and a message that
// named only one would send the reader to the wrong file.
// ledgerDefaultOn decides whether an unset cost_ledger.enabled means ON, and says why.
//
// ON WHEREVER THE LEDGER CAN ACTUALLY DELIVER, rather than wherever a particular flag was passed. The
// old default was true under --local and false otherwise, so it described which FLAG started
// the process rather than whether durable cost history was achievable — and since every
// service install runs --config, the documented default was false on every installed laptop.
//
// Two ways to be durable, either sufficient:
//
//	an explicit cost_ledger.dir   an operator named a path, which in Kubernetes means a
//	                              volume is mounted there. Nothing else in this process can
//	                              see a volume, so this is the signal.
//	a config inside ~/.cortex     the laptop case: this process was started from a local
//	                              install's own config, so ~/.cortex/cost sits beside it and
//	                              persists the same way. Covers both shapes — the installed
//	                              service passes --config ~/.cortex/config.yaml, and --local
//	                              writes that file and points --config at it (see the flag
//	                              parsing below).
//
// A RESOLVABLE $HOME IS NOT ONE OF THEM, though it was: os.UserHomeDir succeeds in almost every
// container (HOME=/root), so that rule turned the ledger ON in precisely the place the paragraph
// below says it must be OFF.
//
// NOR IS AN EXISTING ~/.cortex, which was the first fix and is still too weak — a leftover
// directory is not a decision, and a k8s image with one baked in would turn on disk writes at
// 30-day retention. NOR --local ALONE, which sounds right and would reintroduce the regression
// this rule replaced: --local and --config are mutually exclusive, and every service install
// runs --config, so an installed laptop never sees --local.
//
// The config's LOCATION is the one signal that is a decision rather than a side effect: somebody
// installed this proxy into their home directory and started it from there.
//
// And the way to be neither: no dir, no --local, no ~/.cortex. That is a container with no
// volume, where the only writable place is the image layer — wiped on every restart, so the
// ledger would pay its whole cost and keep nothing, and counted against ephemeral-storage, where
// exceeding the limit EVICTS the pod. Measured growth is 36 MB to 1.2 GB per 30 days depending on
// label cardinality, so that is not a hypothetical limit. Off, with the reason said out loud.
//
// The reason is returned rather than logged here so the caller can log it once, next to the
// other ledger lines, instead of this being a function with a side effect.
func ledgerDefaultOn(cfg *config.Config, configPath string) (bool, string) {
	if cfg.CostLedger.DirSet() {
		return true, "cost_ledger.dir names a durable location"
	}
	dir, err := defaultCortexDir()
	if err != nil {
		return false, "no cost_ledger.dir and no resolvable home directory, so the only writable " +
			"location is a container layer that is discarded on restart"
	}
	if under, abs := pathUnder(dir, configPath); under {
		return true, "started from " + abs + ", inside a local install's " + dir
	}
	return false, "no cost_ledger.dir and the config is not inside " + dir + ", so this is not a " +
		"local install and the only writable location may be a container layer discarded on restart"
}

// pathUnder reports whether p is inside dir, and returns p absolute for the log line.
//
// filepath.Rel rather than a string prefix, so /home/u/.cortex-old cannot pass for /home/u/.cortex
// and a relative --config is judged the same way an absolute one is. A path that cannot be made
// absolute is treated as outside: the question is whether this is demonstrably a local install, so
// anything unresolvable answers no.
func pathUnder(dir, p string) (bool, string) {
	if p == "" {
		return false, ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return false, p
	}
	rel, err := filepath.Rel(dir, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, abs
	}
	return true, abs
}

// startedFromLocalInstall reports whether configPath is inside ~/.cortex: a laptop install,
// whichever flag started it. --local writes its config there and points --config at it, and
// `agentop service install` runs --config on that same file, so this is the one signal the two
// start paths share — the same one ledgerDefaultOn reads, and for the same reason.
//
// Accepted: a service installed with `agentop service install --config <elsewhere>` does not
// count, so it still binds the redirect-only listeners — on the loopback addresses agentop's
// migration pins.
func startedFromLocalInstall(configPath string) bool {
	dir, err := defaultCortexDir()
	if err != nil {
		return false
	}
	under, _ := pathUnder(dir, configPath)
	return under
}

// ledgerDefaultOnValue is ledgerDefaultOn without the reason, for call sites that only need
// the decision. Kept separate rather than making the reason optional, so no caller can pass a
// default that disagrees with the one the ledger was built from.
func ledgerDefaultOnValue(cfg *config.Config, configPath string) bool {
	on, _ := ledgerDefaultOn(cfg, configPath)
	return on
}

// closeLedgerOnFatal hands the ledger's open minute back before a fatal exit. Set once, when the
// ledger opens; nil whenever there is no ledger to flush.
//
// PACKAGE LEVEL BECAUSE THE FATAL SITES ARE, and a defer cannot do this job at all: log.Fatalf ends
// in os.Exit, which runs no deferred functions. startTransparentProxy fails from its own function
// and from a goroutine inside it, so a closure in main would not reach either.
var closeLedgerOnFatal func()

// fatalf is log.Fatalf plus that flush. Every startup failure after the ledger opens happens with a
// minute of cost in memory, and exiting through log.Fatalf directly threw it away — the same loss the
// shutdown comment at the bottom of main says an orderly stop does not have. Close is guarded by a
// sync.Once, so flushing here and again on the normal path is free, and safe from a goroutine.
func fatalf(format string, args ...any) {
	if closeLedgerOnFatal != nil {
		closeLedgerOnFatal()
	}
	if closeArchiveOnFatal != nil {
		closeArchiveOnFatal()
	}
	if closePluginStoreOnFatal != nil {
		closePluginStoreOnFatal()
	}
	log.Fatalf(format, args...)
}

func warnCostLedgerNeedsSessions(cfg *config.Config, defaultOn bool, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Session.SessionEnabled() || !cfg.CostLedger.LedgerEnabled(defaultOn) {
		return
	}
	// NOT `"cost_ledger.enabled", true` — this line is reachable only when the key is ABSENT,
	// because an explicit true with sessions off is refused at load (config.Validate). Printing the
	// key as though the operator had set it sends them to grep a config they never wrote; what is
	// true is that the default resolved to on.
	logger.Warn("cost ledger will NOT run — session tracking is disabled",
		"cost_ledger.enabled", "unset, defaulted to on",
		"session.enabled", false,
		"reason", "the ledger records through the session store (registered as a Recorder on it), so with the store off nothing reaches it",
		"effect", "no durable cost history; window=today, window=month and window=7d have nothing to read",
		"fix", "set session.enabled: true, or cost_ledger.enabled: false to say the ledger is not wanted")
}

// main gives the whole command line to the agentop commands, with the proxy
// registered as `serve`.
//
// One dispatch, in one place (approach A of #2313): cli owns the list of command
// names, so the usage text and the unknown-command message cannot disagree with what
// actually runs. The proxy is injected rather than imported because the dependency
// only goes one way — cmd/cortex imports cli, so cli cannot import the proxy.
func main() {
	cli.SetVersion(version, versionLine(), revision)
	cli.SetServe(serve)
	os.Exit(cli.Main(os.Args[:1], os.Args[1:]))
}

// serveCmd is the word that selects the proxy. Spelled once here and read by the
// supervisor, which has to put it back on its child's command line.
const serveCmd = "serve"

// serve runs the proxy. Reached by `cortex serve [flags]`, by the legacy flags-only
// command line that every released version accepts, and by a bare `cortex` on a moca
// host (see cli's dispatch).
//
// Its own flag set, not the global one: the global set belongs to no command now, and
// `cortex serve --help` has to print the proxy's flags rather than the root usage.
// ExitOnError keeps the previous behaviour of a bad flag — exit 2 with the usage.
func serve(args []string) int {
	fs := flag.NewFlagSet("cortex serve", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config YAML file")
	showVersion := fs.Bool("version", false, "print version and exit")
	local := fs.Bool("local", false,
		"run with a built-in local config (forward-only TLS bridge + protocol parsers) that decrypts and parses an agent's egress; no --config, cluster, Keycloak, or SPIRE needed")
	// --demo is what this flag used to be called. Kept working so a command
	// already in someone's shell history or notes does not start failing, and
	// listed as a deprecated alias rather than hidden: an empty usage string
	// still prints the flag, just with a blank description that reads like a bug.
	demoDeprecated := fs.Bool("demo", false, "deprecated alias for -local")
	supervise := fs.Bool("supervise", false,
		"restart the proxy if it exits (launchd cannot be relied on for this; see supervise.go)")
	writeConfigOnly := fs.Bool("write-config", false,
		"with -local: create the built-in config (and its directory) if absent, then exit")
	caDir := fs.String("ca-dir", "",
		"CA directory for --local (auto-generated); defaults to ~/"+cortexDirName+"/"+caDirName)
	metricsPush := fs.String("metrics-push", "",
		"with -local, for a config it writes new: on (the built-in default) or off. An existing config is kept as it is")
	// Portable mode. Registered HERE, on serve's flag set, which is what makes a bare
	// `cortex --portable` work with no new dispatch: cli.Main already routes a first
	// argument starting with "-" to the proxy (the legacy flags-only start, supported
	// permanently and silently), so `cortex --portable` IS `cortex serve --portable`.
	// cli intercepts the same spellings when a command follows them.
	portableFlag := fs.Bool(portable.FlagName, false,
		"run from one directory in the working directory ("+portable.DirName+") and write nothing "+
			"anywhere else: no $HOME, no service, no agent settings file, loopback only, foreground. "+
			"Prints every path it will create and asks first. Or set "+portable.EnvVar+"=true")
	portableYes := fs.Bool("yes", false,
		"with -portable: approve the directory listing without being asked. The listing still prints, "+
			"and an update is still never installed unattended")
	portableScripts := fs.Bool("portable-scripts", false,
		"with -portable: run the scripts in "+portable.DirName+"/plugins without asking. Without it "+
			"a start that finds scripts lists them and asks, and with nobody to ask runs none. "+
			"-yes does not imply it")
	portablePortBase := fs.Int("portable-port-base", portable.DefaultPortBase,
		"with -portable: the first of the five consecutive loopback ports to use. Move the block to "+
			"run a second portable Cortex in another directory, or beside something that already "+
			"holds the default block")
	fs.Parse(args) //nolint:errcheck // ExitOnError never returns
	// Positional words reach here only by mistake, and one of those mistakes is
	// specific enough to name: a post-merge `agentop` shim handing `agentop <sub>`
	// to a cortex from BEFORE the merge, which has no such namespace. runAgentop
	// never saw it, flag.Parse stopped at it, and the proxy would otherwise start
	// silently on the default config — so `agentop doctor` would START a Cortex
	// instead of reporting on one.
	//
	// A warning rather than fatal, deliberately: entrypoint.sh forwards the
	// container's args verbatim ("$@"), and those come from the operator's CRD, so
	// refusing an unexpected word here could stop a pod that starts today. The
	// warning is what this binary can say; an older cortex says nothing at all,
	// which is why the shim's doc comment names the mixed pair as unresolvable from
	// its side and install.sh and setup always install both together.
	if fs.NArg() > 0 {
		slog.Warn("ignoring arguments that are not flags",
			"args", fs.Args())
	}
	// Whether --metrics-push was given at all, so an empty --metrics-push= is refused
	// rather than read as the default.
	metricsPushGiven := false
	// Whether --portable appeared ON THE COMMAND LINE, which is not the same as its
	// value being false. flag.Visit reports only flags actually given, so
	// `--portable=false` is distinguishable from the flag being absent -- and that is
	// what makes "the flag decides, in both directions" implementable at all. Same
	// mechanism, and the same reason, as metricsPushGiven on the line above.
	portableGiven, portablePortBaseGiven := false, false
	fs.Visit(func(f *flag.Flag) {
		metricsPushGiven = metricsPushGiven || f.Name == "metrics-push"
		portableGiven = portableGiven || f.Name == portable.FlagName
		portablePortBaseGiven = portablePortBaseGiven || f.Name == "portable-port-base"
	})
	if *supervise {
		// Before anything binds: this process starts a child that does the real work.
		if err := runSupervisor("supervise"); err != nil {
			log.Fatalf("supervise: %v", err)
		}
		return 0
	}

	if *showVersion {
		fmt.Println(versionLine())
		return 0
	}

	bootstrap.InitLogging("cortex")
	bootstrap.StartSignalToggle()

	if *demoDeprecated && !*local {
		slog.Warn("--demo has been renamed to --local; it still works but will be removed",
			"use", "--local")
	}
	// Portable mode is RESOLVED before --local's block, which writes the installed config
	// under $HOME (and, with --write-config, returns success having done so): refusing
	// `--portable --local` after that block would refuse it having already broken the
	// promise. An explicit --portable=false still wins over CORTEX_PORTABLE here, so an
	// install stays reachable from a shell that exports it.
	portableReq, perr := portable.ResolveFromEnv(portableGiven, *portableFlag)
	if perr != nil {
		log.Fatalf("%v", perr)
	}
	if portableReq.Override != "" {
		// An exported CORTEX_PORTABLE is invisible, so a run that ignores it says so.
		slog.Warn("portable mode: " + portableReq.Override)
	}
	// Refused on EVERY path that is not portable, and before --local's block: its
	// --write-config returns success early, and --local has no --yes of its own. Given,
	// not compared with the default: an explicit `--portable-port-base 47800` is as much
	// a flag that does nothing here as any other value.
	if !portableReq.On {
		if *portableYes {
			log.Fatal("--yes only applies with --portable")
		}
		if *portableScripts {
			log.Fatal("--portable-scripts only applies with --portable")
		}
		if portablePortBaseGiven {
			log.Fatal("--portable-port-base only applies with --portable")
		}
	}
	if portableReq.On && (*local || *demoDeprecated) {
		log.Fatal("--portable and --local are mutually exclusive: --local installs its config " +
			"and CA under $HOME, which is the one thing portable mode exists not to do")
	}
	if *local || *demoDeprecated {
		if *configPath != "" {
			log.Fatal("--local and --config are mutually exclusive")
		}
		cortexDir, derr := defaultCortexDir()
		if derr != nil {
			log.Fatalf("--local: %v", derr)
		}
		// The default moved here from ./cortex-ca. Someone who still has that
		// directory almost certainly has a client trusting the CA inside it,
		// and pointing at a stale CA fails silently — every request tunnels
		// through opaquely and no plugin sees a body. Name both paths.
		if st, serr := os.Stat(localDirFallback); serr == nil && st.IsDir() && *caDir == "" {
			slog.Warn("local mode — the CA now lives under $HOME; the ./"+localDirFallback+" here is no longer used",
				"now_using", filepath.Join(cortexDir, caDirName),
				"ignored", localDirFallback,
				"hint", "update the client's CA path (e.g. NODE_EXTRA_CA_CERTS), or pass --ca-dir ./"+localDirFallback+" to keep the old location")
		}
		// --ca-dir moves only the CA. The config stays at one known path, so a
		// client's trust anchor can be relocated without the config going
		// somewhere a later command can't find.
		dir := *caDir
		if dir == "" {
			dir = filepath.Join(cortexDir, caDirName)
		}
		absCA, aerr := filepath.Abs(dir)
		if aerr != nil {
			log.Fatalf("--local: resolving --ca-dir %q: %v", dir, aerr)
		}
		absCortex, cerr := filepath.Abs(cortexDir)
		if cerr != nil {
			log.Fatalf("--local: resolving %q: %v", cortexDir, cerr)
		}
		// The CA a client was configured against is compared once the CA in force has
		// actually been loaded — see the tls_bridge setup below. It cannot happen here:
		// the comparison is on certificates, and ours does not exist yet.
		localStatePath = filepath.Join(absCortex, clientstate.RelPath)
		// Drive the normal file-based load + hot-reload path, so editing the
		// config reloads live.
		// Every fresh config says what its metrics push sends and how to stop it, on
		// every OS and with --write-config too: agentop setup ignores the output of a
		// --write-config that succeeds and prints the same lines under its own row.
		p, werr := prepareLocalConfig(os.Stdout, absCortex, absCA, *metricsPush, metricsPushGiven, os.Getenv, runtime.GOOS)
		if werr != nil {
			log.Fatalf("--local: %v", werr)
		}
		*configPath = p
		// install.sh needs the config materialised without starting anything: it hands
		// the proxy to the OS supervisor, which then starts it. Writing the config was
		// previously a side effect of starting --local, so removing that start removed
		// the only thing that ever created the file — a fresh install then had nothing
		// for `agentop service install` to load. Exiting here keeps one source of truth
		// for the built-in config instead of teaching agentop to write it too.
		if *writeConfigOnly {
			// No log line on success. This runs from installers, which report progress
			// themselves; a structured INFO line with timestamps and key=value pairs in
			// the middle of that output reads like something went wrong. The plain
			// notice above is the one exception. Failures still surface:
			// writeLocalConfig's error is fatal above.
			return 0
		}
		slog.Info("local mode — using the built-in config; edit it to hot-reload",
			"config", p, "ca_dir", absCA)
	} else if *caDir != "" {
		log.Fatal("--ca-dir only applies with --local")
	} else if *writeConfigOnly {
		log.Fatal("--write-config only applies with --local")
	} else if metricsPushGiven {
		log.Fatal("--metrics-push only applies with --local")
	}

	// --- portable mode ------------------------------------------------------
	// After --local's block, so the two can be told apart and refused together, and
	// BEFORE the builtin-config fallback below: portable mode supplies a --config, so
	// everything after this point is the ordinary file-based load-and-watch path. That
	// is deliberate -- the fewer paths portable mode has of its own, the less there is
	// that only it can break.
	if portableReq.On {
		switch {
		case *configPath != "":
			log.Fatal("--portable and --config are mutually exclusive: portable mode generates its " +
				"own config inside the directory it asks you to approve, so that every path in it " +
				"is one it can promise to delete")
		case *writeConfigOnly:
			log.Fatal("--write-config only applies with --local")
		}
		if why := portable.ValidPortBase(*portablePortBase); why != "" {
			log.Fatalf("--portable-port-base %d: %s", *portablePortBase, why)
		}
		// ONE reader for every question this run asks, so piped answers are read one line
		// per question rather than the first question's buffer swallowing the rest.
		portableStdin := bufio.NewReader(os.Stdin)
		res, serr := setupPortable(os.Stdout, portableStdin, *portableYes,
			portable.PortsFrom(*portablePortBase), portablePortBaseGiven, portableReq)
		if serr != nil {
			log.Fatalf("%v", serr)
		}
		if !res.Approved {
			return 0 // asked, and answered no. The user decided; that is success.
		}
		// Between setup and serve, BEFORE ANY PORT IS BOUND. That ordering is what lets
		// an accepted update be a plain syscall.Exec with nothing to unwind: one PID
		// throughout, so the terminal, the signals and the shell's job all carry over.
		// Replacing the binary under an already-serving instance holds five pinned
		// ports and is a different problem.
		if code, done := portableUpdateCheck(os.Stdout, portableStdin, res.Paths, *portableYes); done {
			return code
		}
		portableMode = true
		*configPath = res.ConfigPath
		portablePaths = res.Paths
		// Script plugins live in the portable directory, not ~/.cortex/plugins (#2474).
		scriptSetRoot(res.Paths.Plugins)
		portableScriptsOn = portableScriptConsent(os.Stdout, portableStdin, res.Paths.Plugins, *portableScripts)
		slog.Info("portable mode — one directory, nothing outside it",
			"dir", res.Paths.Dir, "config", res.ConfigPath, "requested_by", portableReq.Why)
	}

	// builtin is the config of a start from the environment alone (builtinConfig), with no
	// file to load, watch or reload.
	var builtin []byte
	configName := *configPath
	if *configPath == "" {
		b, ok, err := builtinConfig(os.Getenv, os.Environ, net.InterfaceAddrs)
		if !ok {
			log.Fatal("--config is required (or use --local for a built-in local config)")
		}
		if err != nil {
			log.Fatal(err)
		}
		builtin, configName = b, "built-in host-egress"
		builtinStart = true
		slog.Info("no --config: using the built-in host-egress config")
	}
	loadConfig := func() (*config.Config, error) {
		if builtin != nil {
			return config.Parse(builtin)
		}
		return config.Load(*configPath)
	}
	localInstall = startedFromLocalInstall(*configPath)

	// Opened before the first pipeline build and kept for the process's life: every
	// build, the initial one and each reload's, injects this same store, so what a
	// plugin saves survives a reload as well as a restart. Nil off a local install.
	pluginStore := openPluginStore(*configPath)
	history := &archiveHistory{}

	// Build the SPIFFE Provider when the spiffe block is configured. The
	// Provider drives both mTLS (via X509Source) and token-exchange's
	// spiffe identity (via JWTSource). Construction blocks until the first
	// X.509-SVID arrives (cold-start gate); kubelet restarts on failure.
	//
	// We need cfg first to read the spiffe block, so do a one-shot Load
	// before buildPipelines runs (buildPipelines re-Loads internally for
	// hot-reload). The Provider is captured by buildPipelines via closure
	// so reload-time pipeline rebuilds inject the same Provider into
	// freshly constructed plugin instances.
	bootCfg, err := loadConfig()
	if err != nil {
		log.Fatalf("failed to load config %q: %v", configName, err)
	}
	slog.Debug("config loaded", "configPath", configName)

	// Build the SPIFFE Provider only when something actually consumes it —
	// top-level mTLS (X509Source for the listeners) or a plugin whose identity
	// is spiffe-based (JWT-SVID for token-exchange). The platform's base config
	// ships an empty `spiffe: {}` for every agent, and NewProvider blocks until
	// the SPIRE Workload API returns the first SVID; constructing it on mere
	// presence of the block would hang any agent on a cluster without SPIRE —
	// e.g. a proxy-sidecar agent that only runs the TLS bridge, which mints
	// leaves from a cert-manager CA and never touches an SVID. Need-driven
	// construction keeps such agents decoupled from SPIRE. See spiffeProviderNeeded.
	var provider *spiffe.Provider
	if bootCfg.SPIFFE != nil && spiffeProviderNeeded(bootCfg) {
		mirrorFiles := true
		if bootCfg.SPIFFE.MirrorFiles != nil {
			mirrorFiles = *bootCfg.SPIFFE.MirrorFiles
		}
		slog.Debug("About to create SPIFFE Provider", "bootCfg.SPIFFE.Socket", bootCfg.SPIFFE.Socket)
		provider, err = spiffe.NewProvider(context.Background(), spiffe.ProviderConfig{
			SocketPath:  bootCfg.SPIFFE.Socket,
			MirrorFiles: mirrorFiles,
			MirrorDir:   bootCfg.SPIFFE.MirrorDir,
		})
		if err != nil {
			log.Fatalf("spiffe provider: %v", err)
		}
		defer provider.Close()
		slog.Debug("SPIFFE provider created", "bootCfg.SPIFFE.Socket", bootCfg.SPIFFE.Socket)
	} else if bootCfg.SPIFFE != nil {
		slog.Info("spiffe block present but unused (no mTLS, no spiffe-identity plugin) — " +
			"skipping SPIRE provider; no Workload API connection will be attempted")
	} else {
		slog.Debug("Config does not use SPIFFE")
	}

	// The pricing registry is built ONCE, here, deliberately outside
	// buildPipelines, and starts EMPTY: buildPipelines loads the config and swaps
	// the real table in before anything reads it. The reloader re-invokes that closure on every config change,
	// but the usage aggregator that shares these rates is created further down and
	// outlives every rebuild — so a registry reconstructed per pipeline would leave
	// the aggregator holding a stale table forever, and /v1/usage would silently
	// disagree with the plugins about what a request cost. The table is swapped in
	// place instead; the pointer never changes. See pricing.Registry.
	pricingRegistry := pricing.NewRegistry(nil)
	// Every table goes into the registry through live, which also applies a downloaded price
	// list on a local install (runPriceList) without undoing a config reload, or the reverse.
	live := &livePricing{reg: pricingRegistry}

	// This binary is hardcoded to proxy-sidecar. Rejecting other modes
	// early gives operators a clear boot-time error instead of silently
	// misbehaving (e.g., YAML says envoy-sidecar but binary can't
	// serve ext_proc).
	// pendingPricing carries a rate table from a build to the commit that accepts it. See
	// buildPipelines and applyPricing.
	var pendingPricing *pricing.Table
	// acctHost is the process's accountant host (core/accounting), nil when accounting is off.
	// ONE per process, made by the first build and handed to every later one, so a reload keeps
	// its Tracker state. The reloader refuses only a reload that would turn accounting on when
	// the process booted with it off (reloader.validateAccounting); turning it off is accepted,
	// so no later build ever needs to make acctHost, only drop it by leaving outDeps.Accounting
	// nil.
	var acctHost *accounting.Host
	// eventsEmitter is the process's structural-events Emitter (accountant#85), nil when nothing is
	// exported. ONE per process, same lifetime rule as acctHost: made by the first build that turns
	// accounting on, held here so every later build can hand it to outDeps.Events again.
	var eventsEmitter *events.Emitter
	acctDecided := false
	// stopMetricsPush flushes and stops the metrics push (core/accounting/push), started with
	// the host: its counters are the accountant's. A no-op when nothing is pushed.
	stopMetricsPush := func(context.Context) error { return nil }
	// pushMP is the raw MeterProvider startMetricsPush builds, shared by acctHost's Sink and by
	// reqStats below (core/accounting/reqstats) so both tiers push through the same provider. Nil
	// on every no-push path, same as stopMetricsPush being a no-op on those paths.
	var pushMP metric.MeterProvider
	// stopEventsExport flushes and stops the structural-events export (core/accounting/eventsexport),
	// started with the host beside the metrics push. A no-op when nothing is exported.
	stopEventsExport := func(context.Context) error { return nil }
	buildPipelines := func() (*pipeline.Pipeline, *pipeline.Pipeline, *config.Config, error) {
		c, err := loadConfig()
		if err != nil {
			return nil, nil, nil, err
		}
		if c.Mode != "" && c.Mode != config.ModeProxySidecar {
			return nil, nil, nil, fmt.Errorf(
				"cortex supports only mode=%q (got %q); use cmd/cortex-envoy for envoy-sidecar mode",
				config.ModeProxySidecar, c.Mode)
		}
		c.Mode = config.ModeProxySidecar
		config.ApplyPreset(c)
		addScriptSlot(c, localInstall || (portableMode && portableScriptsOn))
		if err := config.Validate(c); err != nil {
			return nil, nil, nil, err
		}
		if err := checkScriptSlots(c); err != nil {
			return nil, nil, nil, err
		}
		// The built-in config's empty pipelines and unpinned rates are by design.
		if builtin == nil {
			config.WarnEmptyPipelines(c, slog.Default())
		}
		// Rates reload with the rest of the config. Swapped BEFORE the pipelines are
		// built so a plugin's Configure sees the new table, and swapped in place so
		// the usage aggregator — which holds this same registry from before the
		// reload — sees it too.
		tab, err := live.build(c.Pricing)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("pricing: %w", err)
		}

		// The registry still holds the PREVIOUS table while the pipelines build, and
		// is swapped only once both have. Swapping first made a reload
		// non-transactional: a plugin-build failure makes the reloader reject the
		// change and keep the running pipelines, but the rates had already moved — so
		// live traffic priced from a config that was refused. Plugins only store the
		// resolver during Configure and never resolve through it, so building against
		// the old table is safe.
		// Each chain is built for the listener that runs it, so a plugin the listener
		// cannot honor fails here — on startup and on every reload — instead of
		// running to no effect. The reverse proxy honors no redirect, which is what
		// keeps a WritesDestination plugin off the inbound chain.
		if !acctDecided {
			acctDecided = true
			if c.AccountingOn() {
				var sink *accounting.Sink
				sink, pushMP, stopMetricsPush = startMetricsPush(c, pricingRegistry)
				acctHost = newAccountingHost(c, pricingRegistry, sink)
				// The structural-events export runs beside the metrics push: both describe the
				// accountant's work. The Emitter is handed to outDeps.Events below (Sub-plan C),
				// which the inference parser and the context-guru plugin inject into their
				// request- and ping-completion paths.
				eventsEmitter, stopEventsExport = startEventsExport(c)
			} else if c.MetricsPush.Resolve(metricsPushEnv).On() {
				slog.Info("metrics push off — accounting is off, so there are no savings counters to push")
			}
		}
		inDeps := plugins.Deps{SPIFFE: provider, Pricing: pricingRegistry, Store: pluginStore, History: history, Listener: reverseproxy.Support(), LocalInstall: localInstall, Portable: portableMode && portableScriptsOn}
		// The accountant on the outbound chain only: inference requests leave through it.
		outDeps := plugins.Deps{SPIFFE: provider, Pricing: pricingRegistry, Store: pluginStore, History: history, Listener: forwardproxy.Support(c.MTLS != nil), LocalInstall: localInstall, Portable: portableMode && portableScriptsOn}
		// Only while this config resolves accounting on: a reload may turn it off (the only
		// context operator set to on_error: off), and the host then stays idle until a later
		// reload turns it back on (reloader.validateAccounting).
		if c.AccountingOn() {
			outDeps.Accounting = acctHost
		}
		// eventsEmitter is nil when nothing is exported (events off, or no code ever turned
		// accounting on for this process); a nil dependency is not injected (plugins.BuildWithDeps).
		if eventsEmitter != nil {
			outDeps.Events = eventsEmitter
		}
		in, err := plugins.BuildWithDeps(c.Pipeline.Inbound.Plugins, inDeps)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("inbound: %w", err)
		}
		out, err := plugins.BuildWithDeps(outboundEntries(c, slog.Default()), outDeps)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("outbound: %w", err)
		}
		// PREPARED, NOT APPLIED. Swapping here applied a rate table that the reload might still
		// REFUSE: build runs before the reloader's unreloadable-field check, so a save touching both
		// pricing.* and cost_ledger.* was rejected — pipelines untouched, /config still serving the old
		// rates — while live traffic was already priced from the rejected file. A failed pipeline Start
		// had the same shape. applyPricing below is called from the reloader's commit hook, and from
		// the initial build, so the table only ever takes effect on a config that was accepted.
		pendingPricing = tab
		return in, out, c, nil
	}

	// applyPricing puts a prepared table into effect. Called on the reload goroutine, which is
	// serialised, so the single pending slot needs no lock.
	applyPricing := func(c *config.Config) {
		if pendingPricing != nil && c != nil {
			live.Swap(c.Pricing, pendingPricing)
		}
		pendingPricing = nil
		if c != nil && builtin == nil {
			c.Pricing.WarnIfUnpinned(slog.Default())
		}
	}

	inboundPipeline, outboundPipeline, cfg, err := buildPipelines()
	if err != nil {
		log.Fatalf("initial pipeline build: %v", err)
	}
	// The startup build has no reload to accept it, so it applies its own table. Without this the
	// process would run with an empty registry until the first successful reload.
	applyPricing(cfg)

	// Every port, before the plugins start and before the ledger and the session archive open:
	// a port another proxy holds then stops this one before it has touched their files. See
	// listeners.go. log.Fatalf rather than fatalf is right here and only here — nothing is open
	// yet for fatalf to flush.
	// noRedirectInFront(), not localInstall: a portable run has no iptables in front of
	// it either, and leaving this false BINDS transparent_proxy_addr. With portable mode
	// off the expression IS localInstall -- see portable.go, and
	// TestPortableOff_ListenerPlanIsUnchanged, which asserts that equality.
	plan, plerr := config.ListenerPlan(cfg, noRedirectInFront())
	if plerr != nil {
		log.Fatalf("%v", plerr)
	}
	listeners, lerr := reserveListeners(plan)
	if lerr != nil {
		// Names the process holding the address and exits with exitPortInUse, which the
		// supervisor tells apart from a crash. See portconflict.go; it does not return.
		reportListenFailure(lerr)
	}

	initCtx, initCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer initCancel()
	if err := inboundPipeline.Start(initCtx); err != nil {
		log.Fatalf("inbound pipeline Start: %v", err)
	}
	if err := outboundPipeline.Start(initCtx); err != nil {
		log.Fatalf("outbound pipeline Start: %v", err)
	}

	inboundH := pipeline.NewHolder(inboundPipeline)
	outboundH := pipeline.NewHolder(outboundPipeline)

	// The Go runtime's soft memory limit, applied once at boot — memory.* is
	// refused on reload, so this is the only place it can take effect. The
	// local-install default is COMPUTED (MemoryLimitBytes), never written into
	// cfg: the reloader below compares cfg against a fresh disk load on every
	// reload, so a materialized default would refuse every reload on a local
	// install. The limit is SOFT: near it the GC trades CPU for memory, and a
	// live heap that genuinely exceeds it still grows rather than failing
	// anything. See MemoryConfig for why it exists (#1541: ~1.4GB live carried
	// 2.9GB of RSS).
	if limit := cfg.MemoryLimitBytes(localInstall); limit > 0 {
		debug.SetMemoryLimit(limit)
		slog.Info("cortex: soft memory limit set",
			"limitMB", limit>>20,
			"note", "soft — the GC works harder near it; a live heap over it still grows")
	}

	ctx, cancelCtx := context.WithCancel(context.Background())
	defer cancelCtx()
	// The script plugin's folders are watched as well as the config, so adding or
	// editing a script reloads as a config edit does. The reloader asks each config
	// it puts into effect for its folders, so a slot a config edit adds is watched
	// from that reload on.
	rld := reloader.New(*configPath, inboundH, outboundH, buildPipelines, cfg,
		reloader.WithOnCommit(applyPricing),
		reloader.WithExtraWatch(scriptFolders, scriptFingerprint))
	// A built-in config has no file to watch.
	if builtin == nil {
		if err := rld.Start(ctx); err != nil {
			log.Fatalf("reloader: %v", err)
		}
	}
	// After the first config is applied, so the list is combined with it from the start.
	if localInstall && cfg.Pricing.BundledEnabled() {
		go runPriceList(ctx, live)
	}
	// Not behind update.auto: agentop update --auto reads it itself.
	if localInstall {
		if dir, err := defaultCortexDir(); err == nil {
			_, every, _ := cfg.Update.Times() // Validate refused a bad value
			go runUpdateTrigger(ctx, &updateTrigger{file: filepath.Join(dir, updateStatusFile), every: every, now: time.Now, start: startUpdaterUnit})
		}
	}

	var sessions *session.Store
	var usageAgg *usage.Aggregator
	var costLedger *ledger.Writer
	var sessArchive *archive.Archive
	if cfg.Session.SessionEnabled() {
		// Store parameters come from config.SessionConfig.Limits, which is where the
		// defaults and the reasoning behind them live — one home for what used to be
		// this same block in three main packages.
		lim, err := cfg.Session.Limits()
		if err != nil {
			slog.Warn("invalid session.ttl, using default", "value", cfg.Session.TTL, "error", err)
		}
		sessions = session.New(lim.TTL, lim.MaxEvents, lim.MaxSessions)

		// Usage aggregation feeds GET /v1/usage. Registered as a store Recorder
		// so it sees every appended event, and deliberately independent of the
		// event store's own retention: session.max_events trims the per-session
		// event list, but a bucket counter must keep counting after the events
		// it counted have aged out, or a chart would appear to lose history an
		// operator could still see a minute ago.
		//
		// No Pricer is passed, so cost fields stay absent and the response
		// reports priced:false — see the TODO on usage.Pricer for where real
		// rates would come from.
		// Same session cap as the store, so the two agree on how many sessions
		// are worth remembering. The aggregator reclaims its coldest ring at the
		// cap rather than refusing new sessions, which matters because the store
		// evicts and expires sessions without telling it.
		// WithPricing closes the gap that made cost depend on which plugins were
		// configured: without it, only litellm-budget-track could produce a figure,
		// so a pipeline running just inference-parser reported every request
		// unpriced however many tokens it burned. The registry is the same
		// long-lived one the plugins hold, so a config reload moves both together.
		usageAgg = usage.New(usage.WithMaxSessions(lim.MaxSessions), usage.WithPricing(pricingRegistry))
		sessions.AddRecorder(usageAgg)
		// Every Recorder that keeps cost is also the accountant's, for spend it makes outside a
		// request (the keep-alive ping), which never passes through the session store.
		acctHost.AddCostRecorder(usageAgg)
		// reqStats pushes the Tier 2 transport metrics (llm.inference.requests/duration_seconds/
		// ttfb_seconds/added_seconds/request_bytes/response_bytes) through the same MeterProvider
		// acctHost's Sink uses. Unconditional: reqstats.New(nil) is a safe no-op when nothing is
		// pushed.
		reqStats := reqstats.New(pushMP)
		sessions.AddRecorder(reqStats)
		// The session's own figures too: a ping is not an event of the session, so the store would
		// never see one, and a session's cost would leave out what keeping its cache warm cost.
		// AddKeepAlive adds the spend and nothing else; it does not make the session active.
		acctHost.AddPingListener(func(p accounting.PingSpend) { sessions.AddKeepAlive(p.Session, p.Figures) })
		// A detached model call (a summarizer that finished after its request) is not an event
		// either, for the same reason (cortex#2140).
		acctHost.AddDetachedSpendListener(func(d accounting.DetachedSpend) { sessions.AddDetachedSpend(d.Session, d.Figures) })

		// The durable cost ledger is a SECOND Recorder alongside the aggregator, not a
		// reader of it: the aggregator keeps independent marginals (by-model,
		// by-endpoint, by-provenance) rather than the joint distribution a ledger row
		// needs, so summing them would double-count. See core/cost/ledger.
		//
		// ON WHEREVER IT CAN DELIVER, which is not the same as "on for --local". The
		// default used to be localMode, so it described which flag started the binary
		// rather than whether durable history was achievable — and every service install
		// runs --config, which made the documented default false on every installed
		// laptop. ledgerDefaultOn asks the question that actually decides it: is there a
		// location that survives a restart? An explicit cost_ledger.dir (a mounted volume
		// in Kubernetes) qualifies, and so does being started from a config inside
		// ~/.cortex, which is what a local install is. A container with neither does not,
		// because its only writable place is discarded on restart and counted against
		// ephemeral-storage, where the limit evicts the pod rather than dropping a figure.
		// cost_ledger.enabled still overrides in either direction.
		defaultOn, whyDefault := ledgerDefaultOn(cfg, *configPath)
		if cfg.CostLedger.LedgerEnabled(defaultOn) {
			dir, derr := costLedgerDir(cfg)
			if derr != nil {
				// Not fatal. The ledger is observability, and refusing to start the proxy
				// because cost history has nowhere to live would trade a nicety for an outage.
				slog.Warn("cost ledger disabled — cannot determine where to write it",
					"error", derr, "effect", "cost history will not survive a restart")
			} else {
				retention := 0
				if cfg.CostLedger != nil {
					retention = cfg.CostLedger.RetentionDays
				}
				// THE SAME REGISTRY THE AGGREGATOR AND THE PLUGINS HOLD, for the reason its own
				// construction above states: the pointer never changes and the table is swapped
				// in place, so the ledger cannot end up reading a stale table while /v1/usage
				// reads a fresh one. It is used only to rebuild the per-tier split on rows
				// written before that split was persisted — no total is priced from it here.
				led, lerr := ledger.New(dir, ledger.WithRetentionDays(retention),
					ledger.WithPricing(pricingRegistry))
				if lerr != nil {
					slog.Warn("cost ledger disabled — could not open it",
						"dir", dir, "error", lerr, "effect", "cost history will not survive a restart")
				} else {
					costLedger = led
					closeLedgerOnFatal = func() {
						if cerr := costLedger.Close(); cerr != nil {
							slog.Warn("cost ledger: final flush failed during a fatal startup error",
								"error", cerr)
						}
					}
					sessions.AddRecorder(costLedger)
					acctHost.AddCostRecorder(costLedger)
					slog.Info("cost ledger enabled — durable cost history for window=today, window=month and window=7d",
						// THE RESOLVED VALUE, not the configured one: `retention` is 0 on a
						// default install and the store turns that into its default, so logging
						// the request told an operator "retentionDays=0" for a ledger keeping 31.
						"dir", dir, "retentionDays", costLedger.RetentionDays(),
						// WHY it is on, because the default is now derived rather than
						// keyed on a flag: an operator reading this line can tell an
						// explicit choice from a resolved one without reading main.go.
						"default", whyDefault,
						"note", "closed minutes only, written off the request path; an unclean stop loses up to 60s of cost")
				}
			}
		} else {
			// Said out loud, at the same level as "session tracking disabled", because the
			// absence is what makes window=today degrade to the ring's 6 hours — and a
			// degraded answer with no log line behind it reads as a bug in agentop.
			slog.Info("cost ledger disabled — window=today, window=month and window=7d will be served from the 6h in-memory ring",
				// The DERIVED reason, not a guess about the deployment. It used to say
				// "not a local install", which was the old localMode default describing
				// itself — and it was wrong on the machine where it mattered most, since an
				// installed laptop service is not a local install by that definition either.
				"reason", whyDefault,
				"fix", "set cost_ledger.dir to a path on a mounted volume, or cost_ledger.enabled: true if this filesystem does persist")
		}

		// The session archive is the store's third Recorder: it persists every event so
		// sessions survive a restart and the store's eviction. See core/session/archive.
		ledgerDays := 0
		if costLedger != nil {
			ledgerDays = costLedger.RetentionDays()
		}
		sessArchive = openSessionArchive(cfg, *configPath, sessions, ledgerDays)
		if sessArchive != nil {
			history.open(sessArchive)
			// Started before any listener, finished beside them: see replayUsage.
			startUsageReplay(sessArchive, usageAgg)
		}

		// Through lim.LogAttrs, not a hand-rolled attribute list. #999 gave the session
		// store's limits one home, and the local "ttl=0s would read like a
		// misconfiguration" formatting this branch had here moved with them — so the
		// zero-value wording now lives beside the limits it describes instead of at this
		// call site.
		slog.Info("session tracking enabled", lim.LogAttrs()...)
	} else {
		slog.Info("session tracking disabled")
	}
	// Outside the branch on purpose: the ledger block above is nested inside
	// `if cfg.Session.SessionEnabled()`, so with sessions off it is not merely
	// disabled but unreachable, and this is the only place that knows which
	// deployment default applied. The helper decides for itself whether there is
	// anything to say, so this call is unconditional rather than branch-local —
	// a warning that only exists down one arm of an if is the shape that produced
	// the silence in the first place.
	warnCostLedgerNeedsSessions(cfg, ledgerDefaultOnValue(cfg, *configPath), slog.Default())

	var httpServers []*http.Server

	// mTLS: a single global mode applies symmetrically to both the
	// inbound (reverse-proxy) and outbound (forward-proxy) listeners.
	// When cfg.MTLS is nil, today's plaintext behavior is preserved
	// throughout. The X509Source is shared by both listeners so they
	// see the same SVID + trust bundle even across spiffe-helper
	// rotations.
	var (
		rpMTLS      *reverseproxy.MTLSOptions
		fpMTLS      *forwardproxy.MTLSOptions
		mtlsMetrics *authtls.Metrics
	)
	if cfg.MTLS != nil {
		if provider == nil {
			fatalf("mtls requires the spiffe block to be configured")
		}
		strict := cfg.MTLS.ResolvedMode() == config.MTLSModeStrict
		src := provider.X509Source()
		mtlsMetrics = authtls.NewMetrics()
		// Inbound (reverse proxy): permissive peeks-and-routes, strict
		// rejects non-TLS. Strict bool toggles between the two.
		rpMTLS = &reverseproxy.MTLSOptions{Source: src, Strict: strict, Metrics: mtlsMetrics}
		// Outbound (forward proxy): only attempt TLS in strict mode.
		// Permissive is plaintext outbound — matches envoy-sidecar's
		// permissive (Envoy has no native primitive for "try TLS, fall
		// back on handshake failure", and Istio's PeerAuthentication
		// permissive is inbound-only). A permissive caller can no
		// longer reach a strict peer regardless of mode; mixed-mode
		// deployments need both ends compatible. See
		// docs/framework-architecture.md §8a.
		if strict {
			fpMTLS = &forwardproxy.MTLSOptions{Source: src, Metrics: mtlsMetrics}
		}
		slog.Info("mTLS enabled", "mode", cfg.MTLS.ResolvedMode())
	} else {
		slog.Info("mTLS disabled (no mtls block in config)")
	}

	// The MOCA SBX VM control channel (env-only, #1477): read here, before the
	// egress guard below, because the driver's settings add to the guard —
	// its resolver, its permit list — and a start-up error from them stops
	// the boot before any listener binds.
	ctrlCfg, ctrlErr := resolveControlConfig(os.Getenv)
	if ctrlErr != nil {
		fatalf("vm control: %v", ctrlErr)
	}
	// Egress guard (#1484): when listener.egress_guard arms it, every outbound
	// dial the forward proxy makes — CONNECT tunnels, plain and bridged
	// requests, transparent redirects, skip_hosts traffic included, because a
	// bypass must not become an SSRF bypass — resolves once, refuses loopback,
	// link-local, private and host-local destinations with 403
	// destination_private, and dials the checked address. Built before the TLS
	// bridge below so the re-origination client's dialer is guarded too: the
	// bridge must not become the path around the guard. Off unless configured
	// (a sidecar's ordinary upstreams live in exactly the refused space).
	var egress *egressguard.Guard
	guardPermit, guardOpts := guardSettings(ctrlCfg, len(cfg.Listener.EgressAllowHosts) > 0)
	guardOn := cfg.Listener.EgressGuard != nil && cfg.Listener.EgressGuard.Enabled
	if guardOn {
		g, gerr := egressguard.New(append(slices.Clone(cfg.Listener.EgressGuard.PermitCIDRs), guardPermit...), guardOpts...)
		if gerr != nil {
			fatalf("listener.egress_guard: %v", gerr)
		}
		egress = g
		// The "on" announcement is logged down in the forward-role block, not
		// here: the guard is only ever enforced through the forward proxy, and
		// a reverse-only deployment must not boot announcing an enforcement no
		// listener applies.
	} else if err := checkGuard(ctrlCfg, guardOn); err != nil {
		// The driver has guard settings, so the guard must be on for them.
		fatalf("vm control: %v", err)
	}

	// TLS bridge: when enabled, the forward proxy terminates agent outbound
	// TLS so the outbound pipeline sees decrypted HTTPS. Constructed
	// here and set on fpSrv below (mirroring fpSrv.SkipHosts / fpSrv.Shared).
	// A nil *Engine leaves today's blind-tunnel behavior intact.
	// The bridge's re-origination client, and the praxis egress listener's, dial
	// through the egress guard when one is armed, so a bridged request is checked
	// exactly like a plaintext one. With listener.upstream_proxy they, and the
	// forward proxy, send their egress through that parent. See
	// bridgeUpstreamOptions.
	//
	// And always through the own-listener check (egressguard.Self), guard or no guard: the
	// forward proxy, its bridge and the praxis egress listener never relay a client to this
	// process's own listeners: its API, health and stats ports are not upstreams. The ports are
	// the reserved sockets', as bound (an ephemeral
	// port included), read before any server takes its socket.
	self := egressguard.NewSelf(listeners.ports())
	parent, perr := upstreamParent(cfg, os.Getenv)
	if perr != nil {
		fatalf("listener.upstream_proxy: %v", perr)
	}
	upOpts := bridgeUpstreamOptions(egress, parent, self, ctrlCfg.ResponseHeaderTimeout)
	var bridge *tlsbridge.Engine
	if cfg.TLSBridge != nil && cfg.TLSBridge.Mode == "enabled" {
		// CA is normally the operator-mounted cert-manager Secret (tls.crt/tls.key
		// under ca_dir). For standalone/demo use, generate_ca mints and persists a
		// self-signed CA into ca_dir when those files are absent (default false, so
		// in-cluster a missing Secret still fails loudly).
		//
		// Portable mode instead signs with the CA built into the binary (#2377): see
		// portableCASource.
		src, generated, cerr := bridgeCASource(cfg.TLSBridge.CADir, cfg.TLSBridge.GenerateCA)
		if cerr != nil {
			fatalf("tls-bridge CA init failed: %v", cerr)
		}
		if generated {
			// "already running" is the half people miss. A client reads its CA file
			// ONCE, at process start, so every agent that was already up is holding
			// the previous CA — or none — and will reject the leaves this new one
			// signs. It does not fail loudly: the bridge falls back to tunnelling,
			// so the traffic still flows and every body-reading plugin goes blind
			// with nothing on the client side to notice.
			//
			// Reached on a first install, after ~/.cortex is deleted and recreated —
			// which the uninstall instructions tell people to do — and when the CA is
			// RENEWED near its 365-day expiry (EnsureFileSource). The renewal case is
			// the one nobody expects: a proxy that has been working for a year
			// suddenly needs every client restarted, on a boot where nothing else
			// changed. A plain upgrade preserves the CA and is unaffected.
			slog.Warn("tls-bridge: generated self-signed CA (generate_ca=true; standalone/demo)",
				"ca_dir", cfg.TLSBridge.CADir,
				"hint", "clients must trust it, e.g. NODE_EXTRA_CA_CERTS="+cfg.TLSBridge.CADir+"/ca.crt",
				"restart_clients", "agents already running trust a different CA (or none) and cannot be observed until restarted")
		}
		// Now that the CA in force is loaded, compare it against the one a client was
		// configured with. This has to happen here rather than during --local setup:
		// the comparison is on certificates, so ours must exist first. Skipped outside
		// --local, where there is no agentop-managed client to reason about.
		if localStatePath != "" {
			for _, ca := range clientCAsFromState(localStatePath) {
				if args := staleClientCAWarning(cfg.TLSBridge.CADir, ca, src.CACertPEM()); args != nil {
					slog.Warn("a client is configured against a different bridge CA than the one now in force", args...)
				}
			}
		}
		// Assemble the CA + platform-roots bundle for tools whose CA setting
		// REPLACES their trust store rather than extending it (Go's SSL_CERT_FILE,
		// GIT_SSL_CAINFO, REQUESTS_CA_BUNDLE, CURL_CA_BUNDLE). Pointing those at
		// ca.crt alone leaves the process trusting this CA and nothing else, which
		// breaks every unproxied TLS connection it makes.
		//
		// This runs per boot and is a snapshot, not a subscription — see
		// EnsureTrustBundle's doc for what that costs, notably that a root the OS
		// distrusts after this point keeps being trusted until the next restart.
		//
		// Renewal gives one of those costs teeth it did not have before. When
		// findSystemRootsFrom cannot locate a host root store, EnsureTrustBundle
		// deliberately keeps the existing bundle rather than writing a CA-only one
		// (bundle.go:126-140) — a tradeoff reasoned about stale platform ROOTS. On a
		// renewal boot that same path also pins the stale bridge CA, and these four
		// variables REPLACE a client's trust store, so such a client would verify
		// against a CA the proxy no longer signs with. Narrow (the root store has to
		// be unfindable) and it still warns below, but it is no longer only about roots.
		//
		// Non-fatal in every case: the bridge works without the bundle, only a
		// client's ability to verify it is affected.
		bundlePath, berr := tlsbridge.EnsureTrustBundle(cfg.TLSBridge.CADir)
		switch {
		case berr == nil:
			slog.Info("tls-bridge: CA trust bundle ready", "path", bundlePath)
		case errors.Is(berr, tlsbridge.ErrCADirNotWritable):
			// The in-cluster norm: ca_dir is a read-only cert-manager Secret mount,
			// and a sidecar has no use for the bundle anyway — it exists so a
			// developer's git/curl/Python can verify a laptop bridge. Warning here
			// would name four laptop-only variables on every production boot.
			slog.Debug("tls-bridge: no CA trust bundle (ca_dir is read-only, normal for a "+
				"mounted Secret); in-cluster clients trust the CA through their own config",
				"ca_dir", cfg.TLSBridge.CADir)
		default:
			slog.Warn("tls-bridge: no CA trust bundle written; tools whose CA setting replaces the "+
				"trust store (SSL_CERT_FILE, GIT_SSL_CAINFO, REQUESTS_CA_BUNDLE, CURL_CA_BUNDLE) "+
				"have no safe file to point at",
				"ca_dir", cfg.TLSBridge.CADir, "error", berr)
		}
		var extra []byte
		if cfg.TLSBridge.UpstreamCABundle != "" {
			if extra, err = os.ReadFile(cfg.TLSBridge.UpstreamCABundle); err != nil {
				fatalf("tls-bridge upstream_ca_bundle read failed: %v", err)
			}
		}
		up, uerr := tlsbridge.NewUpstreamClient(extra, cfg.TLSBridge.UpstreamInsecure, upOpts...)
		if uerr != nil {
			fatalf("tls-bridge upstream client failed: %v", uerr)
		}
		if cfg.TLSBridge.UpstreamInsecure {
			slog.Warn("tls-bridge: re-origination does NOT verify the upstream TLS cert", "upstream_insecure", true)
		}
		minter := tlsbridge.NewMinter(src, tlsbridge.MinterOpts{})
		// A bad passthrough pattern is fatal rather than ignored: silently not
		// matching presents as "the bridge broke my tool", with nothing tying the
		// symptom back to the typo.
		decision, derr := tlsbridge.NewDecision(bridgeDecisionOpts(cfg.TLSBridge))
		if derr != nil {
			fatalf("tls-bridge: %v", derr)
		}
		bridge = &tlsbridge.Engine{
			Decision: decision,
			Term:     tlsbridge.NewTerminator(minter),
			Skip:     tlsbridge.NewSkipSet(),
			Programs: tlsbridge.NewProgramSkipSet(),
			Trust:    tlsbridge.NewClientTrust(minter),
			Unread:   tlsbridge.NewUnreadLog(),
			Upstream: up,
			CAPEM:    src.CACertPEM(),
			CAFile:   caTrustPath(cfg.TLSBridge.CADir),

			FailClosed: cfg.TLSBridge.FailClosed,
		}
		slog.Info("tls-bridge enabled", "ca_dir", cfg.TLSBridge.CADir, "fail_closed", cfg.TLSBridge.FailClosed)
	}

	// Before any server starts, so a process that serves takes SIGTERM through the
	// shutdown below, which flushes the cost ledger and the session archive.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	// Proxy-sidecar: reverse proxy (inbound) and/or forward proxy (outbound),
	// selected by listener.roles (empty => both). sharedStore is created up
	// front so whichever proxies run share one session store.
	roles := cfg.Listener.ActiveRoles()
	sharedStore := memstore.New()
	defer sharedStore.Close() // stop the TTL janitor on normal main return

	if roles[config.RoleReverse] {
		// Two inbound shapes, selected by listener.inbound_interception:
		//   transparent   — iptables PREROUTING REDIRECTs here; the forwarding
		//                   target is per-connection, from SO_ORIGINAL_DST.
		//   reverse-proxy — the default; one fixed reverse_proxy_backend, reached
		//                   because the operator stole the agent's port.
		if cfg.Listener.InboundTransparent() {
			rpSrv, rerr := reverseproxy.NewTransparentServer(inboundH, sessions, rpMTLS)
			if rerr != nil {
				fatalf("creating transparent inbound proxy: %v", rerr)
			}
			rpSrv.Shared = sharedStore
			// Never forwarded to this process's own listeners (egressguard.Self).
			rpSrv.RefuseOwnListeners(self)
			// Skipped for a local install: there is no iptables there, so nothing would
			// ever be REDIRECTed to the listener and every request would fail closed.
			if localInstall {
				slog.Warn("local install: transparent inbound listener not started (no iptables to REDIRECT to it)")
			} else {
				httpServers = append(httpServers, bootstrap.ServeTransparentInboundServer(
					"transparent-inbound", rpSrv, listeners.takeTCP("transparent-inbound")))
			}
		} else {
			rpSrv, rerr := reverseproxy.NewServer(inboundH, sessions, cfg.Listener.ReverseProxyBackend, rpMTLS)
			if rerr != nil {
				fatalf("creating reverse proxy: %v", rerr)
			}
			rpSrv.Shared = sharedStore
			rpSrv.RefuseOwnListeners(self)
			httpServers = append(httpServers, bootstrap.ServeReverseProxyServer(
				"reverse-proxy", rpSrv, listeners.take("reverse-proxy")))
		}
	}

	// The transparent (enforce-redirect) listener rides with the forward proxy;
	// declared here so shutdown can close it whether or not the forward role ran.
	var transparentLn *net.TCPListener
	// The MOCA SBX VM control channel (env-only, #1477): nil unless this is the
	// hostegress build and MOCA_EGRESS_CONTROL_SOCK is set. Like transparentLn,
	// closed on shutdown. ctrlCfg was read above the egress guard.
	var vmCtrl vmControlServer
	// Praxis mode: one read of the gateway token, for the hop, the egress listener and
	// POST /v1/ingest. hopJoins stays nil when no forward proxy runs.
	var gatewayToken string
	var hopJoins sessionapi.HopJoins
	if cfg.PraxisEnabled() {
		t, terr := readGatewayToken(os.Getenv, os.ReadFile)
		if terr != nil {
			fatalf("praxis: %v", terr)
		}
		gatewayToken = t
	}
	if roles[config.RoleForward] {
		fpSrv, ferr := forwardproxy.NewServer(outboundH, sessions, fpMTLS, append([]forwardproxy.Option{
			forwardproxy.WithEgressGuard(egress), forwardproxy.WithSelf(self),
			forwardproxy.WithStampAttribution(cfg.Listener.StampAttribution), forwardproxy.WithUpstreamProxy(parent),
		}, forwardOptions(ctrlCfg)...)...)
		if ferr != nil {
			fatalf("creating forward proxy: %v", ferr)
		}
		if parent != nil {
			slog.Info("upstream proxy on: Cortex's own egress goes through the parent proxy",
				"upstream_proxy", parent.Addr())
		}
		if egress != nil {
			slog.Info("egress guard on: refusing loopback, link-local, private and host-local destinations",
				"permit_cidrs", cfg.Listener.EgressGuard.PermitCIDRs)
		}
		// SkipHosts: outbound destinations that bypass the pipeline AND
		// session recording entirely. See ListenerConfig.SkipHosts for the
		// motivating case (chatty observability sidecars evicting the
		// inbound A2A user intent from the session FIFO).
		skipHosts, serr := skiphost.New(cfg.Listener.SkipHosts)
		if serr != nil {
			fatalf("listener.skip_hosts: %v", serr)
		}
		fpSrv.SkipHosts = skipHosts
		// Egress allow list (#1483): deny-by-default destinations for the
		// forward proxy — off-list CONNECT targets and absolute-form hosts
		// are refused with 403 destination_denied before any resolve or
		// dial. General code reads no environment for it: the moca driver
		// supplies its list through ctrlCfg, and the config field wins.
		// Both empty keeps egress exactly as it was.
		allow, allowN, aerr := egressAllower(cfg.Listener.EgressAllowHosts, ctrlCfg)
		if aerr != nil {
			fatalf("listener.egress_allow_hosts: %v", aerr)
		}
		if allow != nil {
			fpSrv.EgressAllow = allow
			slog.Info("egress allow list on: off-list destinations refused with 403 destination_denied",
				"entries", allowN)
		}
		fpSrv.TLSBridge = bridge
		fpSrv.Shared = sharedStore
		// A Responses API WebSocket — Codex's transport — is carried and parsed turn by
		// turn by default; listener.responses_websockets: decline answers it 426 so Codex
		// uses HTTPS at once, and forward restores the stripped GET.
		fpSrv.ResponsesWebSockets = cfg.Listener.ResponsesWebSocketsMode()
		// Per-session bucketing. Without it every coding-agent session on the
		// machine records into one shared bucket: two Claude Code windows
		// interleave and per-session cost cannot be computed at all. Defaults to
		// the supported agents' session headers, plus X-Session-Id on a loopback-only
		// install (config.SessionIDHeadersFor); session.id_headers: [] turns it off.
		fpSrv.SessionIDHeaders = cfg.Session.SessionIDHeadersFor(cfg.Listener.BindLoopbackOnly)
		fpSrv.ClientAffinity = cfg.Session.ClientAffinityEnabled()
		// Process attribution: header-less requests filed by the process that sent them.
		// On by default only for a loopback-bound install (session.process_attribution:
		// auto), only with header bucketing on — a process's session is the one its header
		// named — and only behind a lookup whose self-test passed: a failure costs one
		// warning and leaves resolution as it was.
		if sessions != nil && len(fpSrv.SessionIDHeaders) > 0 && cfg.Session.ProcessAttributionEnabled(cfg.Listener.BindLoopbackOnly) {
			procs, perr := peerproc.New()
			if perr != nil {
				// Once more: the self-test checks this process's parent, which a supervisor
				// can change under it at startup.
				procs, perr = peerproc.New()
			}
			if perr != nil {
				slog.Warn("process attribution off: this host's process lookup is unavailable", "error", perr)
			} else {
				fpSrv.Processes = procs
				// The kernel gives a resolved cwd (/private/tmp for /tmp), so resolve home too,
				// or its prefix never matches. No home: no "~" and no home rule (#1815).
				home, herr := os.UserHomeDir()
				if herr != nil {
					home = ""
				} else if resolved, rerr := filepath.EvalSymlinks(home); rerr == nil {
					home = resolved
				}
				fpSrv.ProjectOf = func(pid int32) string {
					dir, err := peerproc.Cwd(pid)
					if err != nil {
						return ""
					}
					return project.Label(project.Root(dir, home), home)
				}
				if bridge != nil {
					// The unread report lists a process's own entry only while that process
					// runs. A pid alone could be reused, so the start time must match too;
					// both come from this resolver, whose start times compare with each other.
					// Nothing locks the field, so it is set before any listener that reaches the
					// bridge serves: the forward proxy below, and the stats server, its reader.
					bridge.ProcessAlive = func(pid int32, start int64) bool {
						ps, err := procs.Ancestry(pid, 1)
						return err == nil && len(ps) > 0 && ps[0].Start.UnixNano() == start
					}
				}
				// This process names its clients' programs, so a refused lookup is worth a
				// warning here, unlike in the CLI commands that share peerproc.
				peerproc.WarnExeRefusals()
				if bridge != nil {
					// A sandbox can let the self-test pass and still refuse every client's
					// executable path, since the self-test looks up only this process (#2448).
					// The unread report and doctor say so instead of only the log.
					bridge.ProcessNaming = func() []tlsbridge.NamingProblem {
						r, ok := peerproc.ExeRefused()
						if !ok {
							return nil
						}
						return []tlsbridge.NamingProblem{{Kind: tlsbridge.NamingExeRefused,
							Detail: fmt.Sprintf("pid %d: %v", r.PID, r.Err), Advice: r.Advice, At: r.At}}
					}
				}
				slog.Info("process attribution on: header-less requests are filed by the process that sent them")
				// Look up the parent too: it is another process, which the self-test is not,
				// so a sandbox that refuses other processes' executables is reported at
				// startup rather than at the first client. Ancestry stops before PID 1, and a
				// parent of another user's is not counted as refused, so a proxy run by
				// launchd or a service manager reports nothing here.
				_, _ = procs.Ancestry(int32(os.Getpid()), 2)
				// The claims live in memory only. Without the archive's copy, a process that
				// keeps running across a restart sends its header-less calls to default until
				// it names its session again (Bob's plugin host: hours).
				if sessArchive != nil {
					fpSrv.RestoreClaims(sessArchive.Summaries())
				}
			}
		}
		// The VM control channel serves each handed-over listener through this
		// same forward proxy — one pipeline, one session store, identity from
		// the connection — so it starts only where the forward role does.
		//
		// BEFORE the listeners below start serving. startVMControl sets
		// fpSrv.RequireBinding, which nothing locks; ServeHTTPServer hands its
		// already-bound listener to a serving goroutine at once, so registering
		// first would leave a window where a request reads that field while this
		// writes it — a data race. The field is set before any request can reach it.
		if ctrlCfg.Socket != "" {
			vmCtrl = startVMControl(ctrlCfg, fpSrv)
		}
		// Praxis mode, also before the forward proxy serves: startPraxis sets fpSrv.Hop
		// and fpSrv.ResponsesWebSockets. The egress listener uses the bridge's upstream
		// options (Decision 11).
		var egressSrv *http.Server
		if cfg.PraxisEnabled() {
			var upstream http.RoundTripper
			if bridge != nil {
				upstream = bridge.Upstream.Transport
			} else {
				up, uerr := tlsbridge.NewUpstreamClient(nil, false, upOpts...)
				if uerr != nil {
					fatalf("praxis egress upstream client failed: %v", uerr)
				}
				upstream = up.Transport
			}
			var hop *forwardproxy.Hop
			hop, egressSrv = startPraxis(ctx, cfg, fpSrv, gatewayToken, upstream, listeners.take("praxis-egress"))
			hopJoins = hop
		}

		httpServers = append(httpServers, bootstrap.ServeHTTPServer("forward-proxy", fpSrv.Handler(),
			listeners.take("forward-proxy"), bootstrap.WithConnContext(fpSrv.ConnContext)))
		// After the forward proxy: the drain shuts servers down in slice order, and a
		// request still on the forward proxy reaches the gateway, which dials this listener.
		if egressSrv != nil {
			httpServers = append(httpServers, egressSrv)
		}

		// Outbound transparent listener (enforce-redirect mode). It shares the
		// forward proxy's outbound pipeline via HandleTransparentConn, so explicit
		// HTTP_PROXY egress and iptables-REDIRECTed bypass egress are gated and
		// tunnelled identically. Closed explicitly on shutdown (not an *http.Server).
		// Skipped for a local install, --local or not: no iptables there, so nothing
		// is ever REDIRECTed to it.
		// The same condition as the plan above, through the same function: reserveListeners
		// binds exactly what ListenerPlan named, and `take` makes a disagreement between
		// the two fatal at boot. Two spellings of one rule is how they come to disagree.
		if !noRedirectInFront() && cfg.Listener.TransparentProxyAddr != "" {
			transparentLn = startTransparentProxy(fpSrv, listeners.takeTCP("transparent-proxy"))
		}
	}
	checkVMControlStarted(ctrlCfg, vmCtrl)

	_ = mtlsMetrics // TODO Phase 2: surface metrics through /stats

	statsProvider := func() *auth.Stats {
		sources := plugins.CollectStats(inboundH.Load())
		sources = append(sources, plugins.CollectStats(outboundH.Load())...)
		return auth.MergeStats(sources...)
	}
	var statOpts []observe.Option
	if bridge != nil {
		statOpts = append(statOpts, observe.WithTLSBridgeUnread(bridge.UnreadHandler()),
			observe.WithTLSBridgeCA(bridge.CAPEM))
	}
	// pprof exposes the process's internals (allocation stack traces, argv,
	// caller-started CPU/trace profiling), so it rides the same loopback-only
	// gate as the session API's clear.
	statOpts = append(statOpts, observe.WithPprof(cfg.Listener.BindLoopbackOnly),
		observe.WithLoopbackOnly(cfg.Listener.BindLoopbackOnly))
	statSrv := bootstrap.ServeStatServer(rld.ConfigProvider(), statsProvider, rld.Handler(), pricingRegistry.Handler(),
		listeners.take("stats"), statOpts...)

	// Warm the plugin catalog at boot so any factory that violates the
	// constructor contract surfaces here rather than on the first
	// /v1/plugins request.
	plugins.WarmCatalog()

	var sessionAPISrv *sessionapi.Server
	if cfg.Listener.SessionAPIAddr != "" && sessions != nil {
		// POST /v1/ingest, in praxis mode only: nil options in direct mode.
		ingestOpts := ingestOptions(cfg, pricingRegistry, gatewayToken, hopJoins)
		sessionAPISrv = sessionapi.New(
			cfg.Listener.SessionAPIAddr,
			sessions,
			append([]sessionapi.Option{
				sessionapi.WithPipelines(inboundH, outboundH),
				sessionapi.WithCatalog(sessionapi.PluginsCatalog),
				sessionapi.WithUsage(usageAgg),
				// nil when the ledger is off, which handleUsage reads as "serve the ring's
				// maximum window and say which window that was".
				sessionapi.WithCostLedger(costLedger),
				// nil unless the archive runs; pages and ?archived=true then read history from disk.
				sessionapi.WithArchive(sessArchive),
				// DELETE /v1/sessions and DELETE /v1/sessions/{id} only where the API is this
				// machine's alone: a laptop install binds loopback-only, and its one user owns the
				// history. See sessionapi.clearRefusal.
				sessionapi.WithClearAllowed(cfg.Listener.BindLoopbackOnly),
				// Reads hold raw prompts: the same browser defenses as the erase, on every route.
				sessionapi.WithLoopbackOnly(cfg.Listener.BindLoopbackOnly),
				// POST /v1/import, only with the archive on and loopback-only; else no route.
				sessionapi.WithImport(sessionapi.Import{Rates: pricingRegistry,
					Sources: []importer.Source{claudeimport.New(""), bobimport.New(""), codeximport.New(""), opencodeimport.New(""), piimport.New("")}}),
			}, append(ingestOpts, portableSessionAPIOptions(portableMode, portablePaths)...)...)...,
		)
		sessionLn := listeners.take("session-api")
		go func() {
			slog.Warn("session API listening — UNAUTHENTICATED; contains raw user content; never expose via ingress",
				"addr", sessionLn.Addr().String())
			if err := sessionAPISrv.Server().Serve(sessionLn); err != nil && err != http.ErrServerClosed {
				fatalf("session API: %v", err)
			}
		}()
	}

	slog.Info("cortex starting", "version", version, "mode", cfg.Mode, "logLevel", bootstrap.LogLevel().String())

	healthSrv := bootstrap.ServeHealthServer(inboundH, outboundH, listeners.take("health"))
	if err := listeners.claimed(); err != nil {
		fatalf("%v", err)
	}
	// Every server serves and the VM control socket is bound: a systemd Type=notify unit,
	// and whatever is ordered After= it, starts now.
	if err := bootstrap.NotifyReady(); err != nil {
		slog.Warn("could not tell systemd the proxy is ready", "error", err)
	}

	sig := <-sigCh
	stopping := time.Now()
	// The pid file goes first, before the drain: a file naming a dead process -- or
	// worse, a pid the OS has since reused -- misleads more than no file does, and the
	// shutdown below can take up to fifteen seconds. A no-op when not portable.
	if portableMode {
		removePortablePIDFile(portablePaths)
	}
	// A pod drains: endpoint removal propagates after SIGTERM, so callers are still routed
	// here while it runs. A local install does not, because what it is stopping for is a
	// restart and its clients retry. Draining there made every restart wait out the longest
	// open request — and one stream that never ends held it to the 15s deadline, past
	// launchd's 5s exit timeout, which orphaned this process on its ports. It never covered
	// the traffic that matters either: a bridged HTTPS tunnel is hijacked, and Shutdown does
	// not track hijacked connections, so only plain-HTTP requests were ever waited for. A
	// start from the built-in config stops at once too, as moca's own egress proxy does.
	drain := !localInstall && builtin == nil
	slog.Info("shutting down", "signal", sig, "drain", drain)

	// Without a drain only the plugins' Stop is left to bound, and the whole stop has to fit
	// inside the supervisor's superviseStopGrace.
	shutdownBudget := 15 * time.Second
	if !drain {
		shutdownBudget = time.Second
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer shutdownCancel()

	if drain {
		for _, srv := range httpServers {
			srv.Shutdown(shutdownCtx)
		}
		if transparentLn != nil {
			_ = transparentLn.Close()
		}
		// Before the pipelines stop: closing unregisters every VM, closing its
		// connections and emitting their aborted audit lines, and the requests
		// it wakes still need a running pipeline to finish against.
		if vmCtrl != nil {
			_ = vmCtrl.Close()
		}
		statSrv.Shutdown(shutdownCtx)
		healthSrv.Shutdown(shutdownCtx)
		if sessionAPISrv != nil {
			sessionAPISrv.Shutdown(shutdownCtx)
		}
	} else {
		// Every port first, so the proxy replacing this one can bind the moment it starts;
		// the requests in flight are dropped with their connections.
		for _, srv := range httpServers {
			_ = srv.Close()
		}
		if transparentLn != nil {
			_ = transparentLn.Close()
		}
		if vmCtrl != nil {
			_ = vmCtrl.Close()
		}
		_ = statSrv.Close()
		_ = healthSrv.Close()
		if sessionAPISrv != nil {
			_ = sessionAPISrv.Server().Close()
		}
	}
	rld.Close(shutdownCtx)

	// The accountant once no pipeline can still end a request record, and before the ledger,
	// which its spend records reach. Close writes the final Tracker snapshot on a local install.
	if err := acctHost.Close(); err != nil {
		slog.Warn("accounting: final snapshot failed; the next start prices from a fresh state", "error", err)
	}

	// Flushed AFTER rld.Close (every pipeline stopped, or the shutdown budget spent)
	// and before the store closes, so the final minute includes every event a
	// draining request still produced. Any earlier
	// and a request finishing during the pipeline drain would land in a minute already
	// written; any later and the store is gone.
	//
	// This is what turns "a restart loses up to 60 seconds of cost" into "an orderly
	// stop loses nothing" — the ledger holds only closed minutes on disk precisely so
	// that the minute still accumulating has exactly one owner, and Close is what hands
	// it over. Close also stops the ledger's writer goroutine, so it must come after
	// anything that can still record. A SIGKILL still loses the open minute, and
	// nothing can change that.
	if costLedger != nil {
		if err := costLedger.Close(); err != nil {
			slog.Warn("cost ledger: final flush failed; the last minute of cost is lost", "error", err)
		}
	}

	// The session archive after the ledger and for the same reason: after everything that can
	// still append, before the store goes. Close drains its queue and finishes every frame, so an
	// orderly stop loses nothing; a SIGKILL loses at most the last second.
	if sessArchive != nil {
		if err := sessArchive.Close(); err != nil {
			slog.Warn("session archive: final flush failed", "error", err)
		}
	}

	// The plugin store once no pipeline can still write to it: both have stopped. Close saves
	// what the last interval held, so an orderly stop loses nothing; a SIGKILL loses at most
	// that interval.
	if pluginStore != nil {
		if err := pluginStore.Close(); err != nil {
			slog.Warn("plugin store: final save failed; changes since the last save are lost", "error", err)
		}
	}

	if sessions != nil {
		sessions.Close()
	}

	// The metrics push last: the accountant has stopped observing (acctHost.Close), so this
	// flush carries every counter, and a collector that does not answer delays nothing above.
	// 5s in a pod; 1s on a local install, whose whole stop must fit the supervisor's
	// superviseStopGrace.
	metricsBudget := 5 * time.Second
	if !drain {
		metricsBudget = time.Second
	}
	metricsCtx, metricsCancel := context.WithTimeout(context.Background(), metricsBudget)
	// The events export shares the metrics budget: its final flush (Emitter.Close, then the
	// LoggerProvider's Shutdown) carries the last stats snapshot, and a collector that does not
	// answer delays nothing above, the same as the metrics push.
	if err := stopEventsExport(metricsCtx); err != nil {
		slog.Warn("events export: the final flush failed", "error", err)
	}
	if err := stopMetricsPush(metricsCtx); err != nil {
		slog.Warn("metrics push: the final push failed", "error", err)
	}
	metricsCancel()
	slog.Info("stopped", "took", time.Since(stopping).Round(time.Millisecond))
	return 0
}

// startTransparentProxy serves the outbound transparent listener in a goroutine,
// dispatching each REDIRECTed connection through the forward proxy's outbound
// pipeline. Returns the listener (for shutdown). The bind is reserveListeners',
// and its failure is fatal there — enforce-redirect iptables would otherwise
// REDIRECT to a dead port and break all egress silently.
func startTransparentProxy(fp *forwardproxy.Server, ln *net.TCPListener) *net.TCPListener {
	srv := transparentproxy.NewServer(fp.HandleTransparentConn)
	go func() {
		slog.Info("transparent proxy listening", "addr", ln.Addr().String())
		if err := srv.Serve(ln); err != nil {
			fatalf("transparent-proxy serve: %v", err)
		}
	}()
	return ln
}

// caTrustPath returns the absolute path of the CA clients must trust.
//
// Absolute because a client is configured with this path (NODE_EXTRA_CA_CERTS
// and friends) and a mismatched trust anchor fails silently — every request
// tunnels through opaquely and no plugin sees a body. --local now resolves under
// $HOME rather than the launch directory, which removes most of the ways that
// happened, but --ca-dir still accepts a relative path.
func caTrustPath(caDir string) string {
	p := filepath.Join(caDir, "ca.crt")
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}
