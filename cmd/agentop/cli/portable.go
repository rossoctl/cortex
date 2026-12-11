package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/updatestatus"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/portable"
)

// portableReq is this process's resolved portable request, set once by Main.
//
// A package var rather than a parameter threaded through twenty command functions,
// deliberately: every one of those signatures is covered by existing tests, and changing
// them all to carry a value that is false in every ordinary run is exactly the kind of
// wide diff that makes "nothing changes when the flag is off" hard to believe. The zero
// value is "not requested", so a test that does not set it sees today's behaviour.
var portableReq portable.Request

// portableCommands are the commands that only exist in portable mode. Each one acts on
// the portable DIRECTORY, which an installed Cortex does not have.
var portableCommands = []string{"rm"}

// portableNoYank is what the viewer says when `y` is pressed in portable mode.
const portableNoYank = "yank is off in portable mode: it writes ~/.cortex/agentop-events, outside ./" +
	portable.DirName

// portableNoRename is what the viewer says when `r` is pressed in portable mode.
const portableNoRename = "rename is off in portable mode: it writes ~/.cortex/session-metadata.json, " +
	"outside ./" + portable.DirName

// portableWorks are the ordinary commands that know about portable mode: each reads the
// portable instance's addresses from the descriptor and writes nothing outside the
// directory. serve is not here because it is dispatched before this list is consulted.
//
// A command is added here only once it reads the portable instance and writes nothing
// outside the directory; TestPortableWorks_ClientsReachThePortableCortexNotTheInstall
// fails for one that is added without a case proving it (#2474).
var portableWorks = []string{"exec", "observe", "update", "cost", "report", "export", "norecord", "pricing",
	"pipeline", "import", "server", "export-content", "tools", "script", "doctor"}

// portableClients are the commands that talk to a running Cortex, so Main resolves the
// portable instance for them before dispatching (portableResolvePorts) -- this
// directory's, or one it borrows and names -- and they read it through
// clientSessionEndpoint or portableOrDefaultStatsURL. env is `exec --print`.
var portableClients = []string{"exec", "env", "observe", "cost", "report", "export", "norecord", "pricing",
	"pipeline", "import", "server", "export-content", "script"}

// portableRefusesCommand reports whether portable mode refuses a command by name.
//
// AN ALLOWLIST, NOT A LIST OF THE DANGEROUS ONES. A refusal list missed the deprecated
// `claude-code` alias, which edits the installed Claude Code settings file, and every
// command it did not name -- pipeline, cost, pricing, tools, server, norecord, export,
// experimental -- read or changed the INSTALL's Cortex while the user stood in a portable
// directory. A command added later is refused here until somebody makes it portable and
// adds it above. A name that is no command at all is left to the unknown-command message.
func portableRefusesCommand(name string) bool {
	for _, ok := range portableWorks {
		if name == ok {
			return false
		}
	}
	if name == "claude-code" {
		return true
	}
	for _, c := range dispatchableSubcommands {
		if name == c {
			return true
		}
	}
	return false
}

// interceptPortable reads a leading --portable off the command line and resolves the
// request, returning the arguments with it removed.
//
// IT INTERCEPTS ONLY WHEN A COMMAND WORD FOLLOWS. `cortex --portable` and
// `cortex --portable --yes` need no interception at all: Main already routes a first
// argument starting with "-" to the proxy (the legacy flags-only start), so those reach
// serve's own flag set, which registers --portable itself. Leaving them alone keeps ONE
// parser for the serve case instead of two that can disagree -- and it is why
// `--portable=false` works there without this function knowing anything about precedence.
//
// With no leading --portable this function's only effect is to resolve CORTEX_PORTABLE,
// and with that unset it returns its input and the zero Request. That is what
// TestPortableOff_InterceptIsIdentity asserts.
func interceptPortable(args []string) (rest []string, req portable.Request, err error) {
	flagGiven, flagValue := false, false
	rest = args
	if len(args) >= 2 && !strings.HasPrefix(args[1], "-") {
		if v, ok, perr := portable.ParseFlagToken(args[0]); ok {
			if perr != nil {
				return nil, portable.Request{}, perr
			}
			flagGiven, flagValue = true, v
			rest = args[1:]
			if args[1] == serveCmd {
				// serve resolves portable mode again from ITS OWN flag set, so the token
				// moves behind the word rather than being dropped: dropped, `cortex
				// --portable serve` started an ordinary proxy, and `--portable=false
				// serve` with CORTEX_PORTABLE set started a portable one.
				rest = append([]string{serveCmd, args[0]}, args[2:]...)
			}
		}
	}
	req, err = portable.ResolveFromEnv(flagGiven, flagValue)
	return rest, req, err
}

// portablePorts is the block the portable directory HERE records, or the default block
// when there is no directory yet.
//
// Read from the descriptor rather than assumed, because --portable-port-base can move
// the block: a client that assumed the default would silently read an installed Cortex's
// stats port, or nothing at all, and `exec` would then hand a child the wrong proxy. The
// descriptor is written before the proxy boots, so it is there to be read.
//
// Once Main has resolved the block for a command (portableResolvePorts), that answer is
// used and the descriptor is NOT read again: a second read could fail, or see another
// start's rewrite, after the check that refused an unreadable one.
func portablePorts() portable.Ports {
	if portableResolved != nil {
		return *portableResolved
	}
	p, err := portableDir()
	if err != nil {
		return portable.DefaultPorts()
	}
	d, err := portable.ReadDescriptor(p.Descriptor)
	if err != nil {
		return portable.DefaultPorts()
	}
	return d.PortsOf()
}

// errNoPortableInstance is portableResolvePorts' answer for a directory where no portable
// Cortex has run: a refusal, unless the command named its endpoint explicitly.
var errNoPortableInstance = errors.New("no portable Cortex has run in this directory")

// portableExplicitEndpoint reports whether exec's args need no discovered endpoint: they
// name the proxy's endpoint themselves (--cortex-stats-url), or they ask for the
// command's help, which must print in a directory with no instance too. observe's args
// are parsed instead (portableNeedsNoInstance).
//
// An endpoint flag counts only with a NON-EMPTY value: `--endpoint=` is parsed as absent,
// and the command would then go looking on the default block after all.
func portableExplicitEndpoint(args []string) bool {
	// The LAST occurrence of each endpoint flag decides, as the flag parser's does:
	// `--endpoint=http://x --endpoint=` parses as empty.
	last := map[string]string{}
	for i, a := range args {
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		parts := strings.SplitN(a, "=", 2)
		n := strings.TrimLeft(parts[0], "-")
		switch n {
		case "h", "help":
			return true
		case "cortex-stats-url", "endpoint", "stats-url": // stats-url: pricing's
			v := ""
			if len(parts) == 2 {
				v = parts[1]
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				v = args[i+1]
			}
			last[n] = v
		}
	}
	for _, v := range last {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// portableNeedsNoInstance reports whether cmd's args let it run with no portable instance
// in this directory.
//
// observe's are PARSED, with observe's own flags (registerObserveFlags), so the answer is
// the parser's: flag.Parse stops at the first positional argument, and an --endpoint or
// --kubernetes after one is not a flag at all. A token scan counted it, and `observe x
// --endpoint=URL` reached the cluster picker with no instance. A parse error is let
// through: observe parses the same flags and exits 2 on the same error before it looks
// for anything.
//
// exec and env keep portableExplicitEndpoint: exec cuts at -- and refuses any positional
// argument before it, so a flag after a positional never runs there.
func portableNeedsNoInstance(cmd string, args []string) bool {
	if cmd != "observe" {
		return portableExplicitEndpoint(args) || portableLocalAction(cmd, args)
	}
	fs := flag.NewFlagSet("observe", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	f := registerObserveFlags(fs)
	if err := fs.Parse(args); err != nil {
		return true // --help, or an error observe itself reports
	}
	return strings.TrimSpace(*f.endpoint) != "" || *f.kubernetes
}

// portableLocalAction reports whether args ask a command for output that is local only and
// needs no Cortex: pipeline's help and usage (any action but get), and report's help, usage
// or column list (--columns list). Main then does not go looking for a Cortex, so
// these print in a directory with no portable instance, as -h already did. pipeline get,
// report sessions and report events otherwise fetch from the proxy and still resolve one.
func portableLocalAction(cmd string, args []string) bool {
	action := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = args[0]
	}
	// Only pipeline and report read a positional `help` as help (clawgenti on #2475): cost
	// ignores it, norecord takes it for a session id, export and import refuse it. For those,
	// skipping the lookup would only trade "no portable Cortex has run here" for a worse error.
	switch cmd {
	case "server", "script":
		// --config names the file to read or change, so no Cortex is needed to find it
		// (clawgenti on #2477): a change with no proxy running still applies at its next start.
		// `server help` prints the usage, as `server --help` does (CodeRabbit on #2477).
		return action == "help" || portableNamesConfig(args)
	case "pipeline":
		return action != "get" // help, or pipeline's usage
	case "report":
		if action != "sessions" && action != "events" {
			return true // help, the usage, or report's own error for an unknown action
		}
		// The LAST --columns decides, as the flag parser's does (CodeRabbit on #2478):
		// `--columns=list --columns=TOKENS` fetches, so it needs a Cortex.
		columns := ""
		for i, a := range args {
			if a == "--" {
				break
			}
			switch {
			case strings.HasPrefix(a, "--columns=") || strings.HasPrefix(a, "-columns="):
				_, columns, _ = strings.Cut(a, "=")
			case (a == "--columns" || a == "-columns") && i+1 < len(args):
				columns = args[i+1]
			}
		}
		if columns == "list" {
			return true
		}
	}
	return false
}

// portableNamesConfig reports whether args give server a non-empty --config.
func portableNamesConfig(args []string) bool {
	for i, a := range args {
		if a == "--" {
			break
		}
		switch {
		case strings.HasPrefix(a, "--config=") || strings.HasPrefix(a, "-config="):
			if _, v, _ := strings.Cut(a, "="); strings.TrimSpace(v) != "" {
				return true
			}
		case (a == "--config" || a == "-config") && i+1 < len(args) && strings.TrimSpace(args[i+1]) != "":
			return true
		}
	}
	return false
}

// portableRMAsk is the question rm puts, a var so a test can act while it waits -- which
// is exactly the window the identity check before RemoveAll covers.
var portableRMAsk = portableAsk

// portableObserveLocal is the session API `cortex --portable observe` probes on its own:
// this directory's instance when Main resolved one, and NOTHING when it let the command
// through without one (an explicit --endpoint, or --help). Probing the default block then
// could show another directory's portable Cortex.
func portableObserveLocal() string {
	if portableResolved == nil {
		return ""
	}
	return portableSessionAPIURL()
}

// portableClientSessionAPI is the session API a portable client command reads when it is
// given no --endpoint: the instance Main resolved for it, with no trailing slash (the
// commands append /v1/...), or "" when Main resolved none -- never the default block,
// for portableObserveLocal's reason.
func portableClientSessionAPI() string {
	return strings.TrimSuffix(portableObserveLocal(), "/")
}

// portableOwnDir is this directory's portable directory, when the instance Main resolved
// for the command is this directory's own: its files may then be written, the config
// edited. ok is false when Main resolved none, or borrowed a Cortex that runs elsewhere
// (portableBorrowed), whose directory is not this one.
var portableOwnDir = func() (portable.Paths, bool) {
	if portableResolved == nil || portableBorrowed != "" {
		return portable.Paths{}, false
	}
	p, err := portableDir()
	if err != nil {
		return portable.Paths{}, false
	}
	if _, err := portable.ReadDescriptor(p.Descriptor); err != nil {
		return portable.Paths{}, false
	}
	return p, true
}

// portableOwnLinks refuses a portable directory, or its config, that is a symlink. A
// descriptor proves the directory is ours, not that its config is in it: a config.yaml
// linked to an installed Cortex's would let a default portable command rewrite that file,
// since the editor writes through the link (CodeRabbit on #2477). An explicit --config may
// still be a link: a path the user typed is one they chose. A missing config is fine; the
// next start writes one.
//
// plugins/ too: script install copies into it and the proxy writes its SDK there, so a link
// in its place sent both outside (clawgenti on #2478). A missing folder is fine, as for the
// config.
func portableOwnLinks(p portable.Paths) error {
	for _, path := range []string{p.Dir, p.Config, p.Plugins} {
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) && path != p.Dir {
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf(portableSpellf("%s is a symlink; portable mode changes only files inside "+
				"./%s, so it will not write through it. Replace the link with what it points at"),
				path, portable.DirName)
		}
	}
	return nil
}

// portableResolved is the block portableResolvePorts settled on for this command, or nil
// before it has run. Set once, by Main, before a client command is dispatched.
var portableResolved *portable.Ports

// portableResolvePorts reads the descriptor ONCE and answers which block the client
// commands use, or why they may not. No descriptor at all is fine -- there is no instance
// here yet, and the default block is the only answer -- but one that exists and cannot
// be read is NOT "no instance": the directory may run on a moved block, and the default
// block could then be another portable Cortex's, whose proxy `exec` would hand the child
// and whose sessions `observe` would show.
//
// discover is whether a directory with no descriptor may use a Cortex running elsewhere
// (portableDiscover); false for a command that named its endpoint.
func portableResolvePorts(discover bool) (portable.Ports, error) {
	p, err := portableDir()
	if err != nil {
		return portable.Ports{}, err
	}
	d, derr := portable.ReadDescriptor(p.Descriptor)
	if derr == nil {
		return d.PortsOf(), nil
	}
	if _, serr := os.Lstat(p.Descriptor); errors.Is(serr, os.ErrNotExist) {
		// No portable Cortex was started here: use one that runs elsewhere, a portable
		// one on the default block first, then an installed one (#2377). This is how an
		// agent in another directory, or in a sandbox, uses a running Cortex. Its history
		// is recorded where THAT Cortex keeps its files, not here, so Main says which
		// Cortex it is every time (portableBorrowed).
		if !discover {
			return portable.Ports{}, fmt.Errorf("%w: %s has no %s", errNoPortableInstance, p.Dir, portable.DescriptorFile)
		}
		ports, note, ok, refused := portableDiscover()
		if ok {
			portableBorrowed = note
			portableBorrowedInstall = ports.Stats != portable.DefaultPorts().Stats
			return ports, nil
		}
		if refused != "" {
			return portable.Ports{}, fmt.Errorf(portableSpellf("%w: %s has no %s, and %s. Only a "+
				"Cortex of this user's is used. Start one, here or in any directory, with "+
				"`cortex --portable`"), errNoPortableInstance, p.Dir, portable.DescriptorFile, refused)
		}
		return portable.Ports{}, fmt.Errorf(portableSpellf("%w: %s has no %s, and no Cortex answers on "+
			"the portable ports (%s) or an installed Cortex's. Start one, here or in any directory, "+
			"with `cortex --portable`"), errNoPortableInstance, p.Dir, portable.DescriptorFile,
			portable.Addr(portable.DefaultPorts().Stats))
	}
	// The fix named is the one that works: `cortex --portable` will not adopt a directory
	// whose descriptor it cannot read, and `rm` will not delete one, so "start it again"
	// would send the user to a second refusal.
	return portable.Ports{}, fmt.Errorf(portableSpellf("%s cannot be read (%v), so which ports this "+
		"directory's Cortex uses is unknown. Neither `cortex --portable` nor `cortex --portable rm` "+
		"will use a directory whose descriptor they cannot read: move or remove %s yourself "+
		"(its session history and cost ledger are inside it), then run `cortex --portable` again"),
		p.Descriptor, derr, p.Dir)
}

// portableBorrowed is what Main tells the user when portableResolvePorts found a Cortex
// running elsewhere because none was started here, or "".
var portableBorrowed string

// portableBorrowedInstall is whether the Cortex portableResolvePorts found is an
// installed one, because no portable Cortex answered on the default ports. An error about
// that Cortex says so: it is the Cortex the user may not have meant to use (#2463).
var portableBorrowedInstall bool

// portableProbe reports whether a Cortex answers /config at statsURL, and that config.
// A var so a test can stand in for one.
var portableProbe = func(statsURL string) (*config.Config, bool) {
	cfg, err := runningConfigWithin(statsURL, localProbeTimeout)
	return cfg, err == nil
}

// portableOwned is why a Cortex found at statsURL must not be borrowed, or nil: it must be
// this user's (execProxyOwned). A var so a test can stand in for it.
var portableOwned = func(statsURL string) error { return execProxyOwned(statsURL) }

// portableDiscover is the Cortex a directory with no portable Cortex of its own uses: a
// portable one on the default block, else an installed one. ok is false when neither
// answers; refused then says why one that answered was not used.
//
// Only a Cortex of this user's is used. Loopback is shared by every user of the machine,
// and whoever binds 47802 first would otherwise get this user's agent, credentials in
// its headers included.
func portableDiscover() (ports portable.Ports, note string, ok bool, refused string) {
	def := portable.DefaultPorts()
	defURL := "http://" + portable.Addr(def.Stats) + "/"
	if cfg, up := portableProbe(defURL); up {
		if err := portableOwned(defURL); err != nil {
			refused = fmt.Sprintf("a Cortex answers on %s, but it is not used: %v", portable.Addr(def.Stats), err)
		} else {
			return def, fmt.Sprintf("no portable Cortex was started in this directory; using the one on %s%s",
				portable.Addr(def.Stats), filesWhere(cfg)), true, ""
		}
	}
	inst := installedPorts()
	instURL := "http://" + portable.Addr(inst.Stats) + "/"
	if cfg, up := portableProbe(instURL); up {
		if err := portableOwned(instURL); err != nil {
			if refused == "" {
				refused = fmt.Sprintf("a Cortex answers on %s, but it is not used: %v", portable.Addr(inst.Stats), err)
			}
			return portable.Ports{}, "", false, refused
		}
		// The running Cortex's own addresses win over the file's and the defaults: a
		// config that did not load, or names other ports than the proxy serves on.
		if cfg != nil {
			inst.SessionAPI = portOf(cfg.Listener.SessionAPIAddr, inst.SessionAPI)
			inst.Forward = portOf(cfg.Listener.ForwardProxyAddr, inst.Forward)
		}
		return inst, fmt.Sprintf("no portable Cortex runs here or on %s; using the installed Cortex on %s%s",
			portable.Addr(def.Stats), portable.Addr(inst.Stats), filesWhere(cfg)), true, ""
	}
	return portable.Ports{}, "", false, refused
}

// filesWhere is ", whose files are in DIR" for a running Cortex's config: the directory
// its tls_bridge.ca_dir is in, which is where its session history and cost ledger are
// (./.cortex-portable for a portable one, ~/.cortex for an install). "" when unknown.
func filesWhere(cfg *config.Config) string {
	if cfg == nil || cfg.TLSBridge == nil || cfg.TLSBridge.CADir == "" {
		return ""
	}
	return ", whose files, the session history included, are in " + filepath.Dir(filepath.Clean(cfg.TLSBridge.CADir))
}

// portOf is addr's port, or def when addr is empty or names none.
func portOf(addr string, def int) int {
	_, s, err := net.SplitHostPort(addr)
	if err != nil {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || n > 65535 {
		return def
	}
	return n
}

// installedPorts are an installed Cortex's stats, session API and proxy ports: from
// ~/.cortex/config.yaml when it loads and names them, else the install defaults
// (47600-47602).
func installedPorts() portable.Ports {
	p := portable.Ports{Forward: 47600, SessionAPI: 47601, Stats: 47602}
	cfg, _, err := localCortexConfig()
	if err != nil {
		return p
	}
	p.Forward = portOf(cfg.Listener.ForwardProxyAddr, p.Forward)
	p.SessionAPI = portOf(cfg.Listener.SessionAPIAddr, p.SessionAPI)
	p.Stats = portOf(cfg.Stats.StatsAddress, p.Stats)
	return p
}

// portableStatsURL is the stats endpoint of the portable proxy, which is where the
// client commands read the running configuration from.
func portableStatsURL() string {
	return "http://" + portable.Addr(portablePorts().Stats) + "/"
}

// portableSessionAPIURL is the portable proxy's session API, for the viewer.
func portableSessionAPIURL() string {
	return "http://" + portable.Addr(portablePorts().SessionAPI) + "/"
}

// portableDir is the portable directory for the working directory, with the refusals
// applied. It resolves and reads; it creates nothing.
func portableDir() (portable.Paths, error) {
	pwd, err := os.Getwd()
	if err != nil {
		return portable.Paths{}, err
	}
	dir, err := filepath.Abs(filepath.Join(pwd, portable.DirName))
	if err != nil {
		return portable.Paths{}, err
	}
	home, _ := os.UserHomeDir()
	cortexDir := ""
	if home != "" {
		cortexDir = filepath.Join(home, ".cortex")
	}
	if why := portable.RefuseDir(dir, pwd, home, cortexDir); why != "" {
		return portable.Paths{}, errors.New(why)
	}
	return portable.PathsFor(dir), nil
}

const portableRMUsage = `cortex --portable rm - delete this directory's portable Cortex

Usage:
  cortex --portable rm [--yes]

Deletes ./` + portable.DirName + ` and nothing else: the config, the CA certificate, the
session history, the cost ledger and the descriptor all live in there, and nothing
outside it was ever written. Your home directory, your shell profile and every agent's
settings file are untouched because portable mode never wrote to them.

It refuses a directory it cannot prove it created: the descriptor (` + portable.DescriptorFile + `)
is that proof, and without one this deletes nothing. It also refuses while the
` + "`cortex --portable`" + ` serving the directory is running (` + portable.PIDFile + ` names it): that
server would write session history straight back. Stop it first.

  --yes, -y   do not ask

Exit status: 0 deleted, or nothing was there; 1 refused or failed; 2 a usage error.
`

// runPortableRM deletes the portable directory. Portable mode's "one command removes
// every trace".
//
// An os.RemoveAll of a path derived from $PWD is only defensible because of two guards
// that run first: portable.RefuseDir, which refuses $HOME, the working directory itself,
// the root and an install's own ~/.cortex; and the DESCRIPTOR, which is the proof that
// Cortex created this directory. A directory without a readable descriptor is refused
// however much it looks like ours.
func runPortableRM(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("rm", stderr)
	fs.Usage = func() {}
	var yes bool
	fs.BoolVar(&yes, "yes", false, "")
	fs.BoolVar(&yes, "y", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(stdout, portableSpell(portableRMUsage))
			return 0
		}
		_, _ = fmt.Fprint(stderr, portableSpell(portableRMUsage))
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "cortex: unexpected argument %q\n%s", fs.Arg(0), portableSpell(portableRMUsage))
		return 2
	}
	p, err := portableDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable rm: %v\n"), err)
		return 1
	}
	if _, serr := os.Stat(p.Dir); errors.Is(serr, os.ErrNotExist) {
		_, _ = fmt.Fprintf(stdout, "Nothing to remove: %s does not exist.\n", p.Dir)
		return 0
	}
	// READ, not stat'd: an empty file or a directory by that name proves nothing, and this
	// is the check that stands between a $PWD-derived path and os.RemoveAll.
	// The directory the descriptor was read from, so the removal below can confirm it is
	// still the same filesystem object after the question: a rename and a new directory at
	// this path while the prompt waits must not inherit the approval.
	approved, aerr := os.Lstat(p.Dir)
	if aerr != nil || !approved.IsDir() {
		_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable rm: %s is not a directory; nothing was deleted\n"), p.Dir)
		return 1
	}
	if _, derr := portable.ReadDescriptor(p.Descriptor); derr != nil {
		_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable rm: %s has no %s that this version can ")+
			"read, so Cortex cannot tell that it created it. Nothing was deleted; remove it "+
			"yourself if it is yours.\n", p.Dir, portable.DescriptorFile)
		return 1
	}
	if why := portableRMServing(p); why != "" {
		_, _ = fmt.Fprintln(stderr, portableSpell("cortex --portable rm: ")+why)
		return 1
	}
	if !yes {
		_, _ = fmt.Fprintf(stdout, "This deletes %s and everything in it, including the session\n"+
			"history (raw prompts and completions) and the cost ledger.\n", p.Dir)
		ok, asked := portableRMAsk(stdout, os.Stdin, "Delete it? [y/N] ")
		if !asked {
			_, _ = fmt.Fprintln(stderr, portableSpell("cortex --portable rm: there is nobody to ask; pass --yes"))
			return 1
		}
		if !ok {
			_, _ = fmt.Fprintln(stdout, "Not deleted.")
			return 0
		}
	}
	if now, nerr := os.Lstat(p.Dir); nerr != nil || !os.SameFile(approved, now) {
		_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable rm: %s changed while the question "+
			"waited (it is not the directory whose descriptor was read). Nothing was deleted.\n"), p.Dir)
		return 1
	}
	// Again after the question: a server started while it waited would write the
	// directory straight back.
	if why := portableRMServing(p); why != "" {
		_, _ = fmt.Fprintln(stderr, portableSpell("cortex --portable rm: ")+why)
		return 1
	}
	if err := os.RemoveAll(p.Dir); err != nil {
		_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable rm: %v\n"), err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Deleted %s. Nothing of this Cortex is left on the machine.\n", p.Dir)
	return 0
}

// portableRMServing is why rm must not delete p's directory now, or "": a server that is
// still running writes it straight back. Session history goes into a directory each new
// session creates, so the first request after the delete would bring back a directory
// with raw prompts in it and no descriptor -- one that rm and the start both refuse,
// after rm had said nothing was left.
//
// The pid file is the record, as the start's own check uses. A pid that cannot be
// probed counts as alive (portable.PIDAlive), and after an unclean exit the pid may have
// been reused: the refusal names the file to delete for that case rather than a process
// to kill.
func portableRMServing(p portable.Paths) string {
	pid, err := portable.RecordedPID(p.PID)
	if err != nil {
		return fmt.Sprintf("%s cannot be read (%v), so whether a Cortex is serving this "+
			"directory is unknown. Nothing was deleted. If none is running, delete %s and run "+
			"this again", p.PID, err, p.PID)
	}
	if pid <= 0 || pid == os.Getpid() || !portableRMPIDAlive(pid) {
		return ""
	}
	return fmt.Sprintf(portableSpellf("%s records pid %d, and a process with that pid is "+
		"running (or cannot be checked from here). If it is the `cortex --portable` serving "+
		"this directory, stop it first (Ctrl-C in its terminal): it would write session "+
		"history straight back. Nothing was deleted. If no Cortex is running here, the pid "+
		"has been reused; delete %s and run this again"), p.PID, pid, p.PID)
}

// portableRMPIDAlive is portableRMServing's liveness probe, a var so a test can answer
// for a pid it does not own.
var portableRMPIDAlive = portable.PIDAlive

var portableUpdateUsage = `cortex --portable update - replace this binary with a published release

Usage:
  cortex --portable update [--check] [--list] [--to VERSION] [--force]

Downloads the release tarball, checks its SHA-256 against the release's checksums.txt
and its build provenance against the release workflow (the same Sigstore check
` + "`cortex update`" + ` runs, with the trusted root kept in memory rather than ~/.sigstore),
and replaces the running binary, keeping the previous one as <binary>-old. It stages the
download INSIDE the portable directory, so this command writes nothing outside it except
the binary it replaces - which it names before it does. Run before the first
` + "`cortex --portable`" + `, it removes the directory it staged in again.

It refuses to replace an installed cortex (the cortex on PATH, or ~/.local/bin/cortex):
that is the binary an install's service runs, and ` + "`cortex update`" + ` updates it.

A portable binary has no package manager behind it, so a run also looks for a newer
release about once a day (every 20h, stamped in ` + portable.UpdateStampFile + ` inside the
directory) and OFFERS it. It never installs one unattended: --yes approves the directory
listing, not a replacement of your executable.

A release is only offered once it is 6h old, measured from when its checksums.txt was
uploaded, so nothing takes a release in the window where it might still be withdrawn. A
publication time that cannot be established is NOT treated as old enough.

  --check     do not install; exit 0 if current, ` + "10" + ` if a newer release is
              available, 1 if the check failed. For scripts
  --list      list the published releases, newest first
  --to VER    install that exact release, including an older one or a release candidate
  --force     waive both windows and install without asking. For CI and for a retry

--yes is NOT accepted here. Everywhere else in portable mode it approves the directory
listing; here it would have meant --force, which also waives the 6-hour window that keeps
a release that may still be withdrawn off your machine. Say --force when you mean it.

Exit status: 0 done or already current, ` + "10" + ` with --check when one is available,
1 on failure, 2 on a usage error.
`

// runPortableUpdate is `cortex --portable update`: the deliberate path to the same code
// the daily offer runs, so there is one implementation of every decision and two ways in.
func runPortableUpdate(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("update", stderr)
	fs.Usage = func() {}
	check := fs.Bool("check", false, "")
	list := fs.Bool("list", false, "")
	to := fs.String("to", "", "")
	force := fs.Bool("force", false, "")
	for _, a := range args {
		if a == "--" {
			break
		}
		if n := strings.TrimLeft(strings.SplitN(a, "=", 2)[0], "-"); (n == "yes" || n == "y") && strings.HasPrefix(a, "-") {
			_, _ = fmt.Fprintf(stderr, "cortex: --portable update takes --force, not %s: --yes "+
				"approves the directory listing, and an update that installs without asking also "+
				"waives the 6-hour window, so it is spelled --force\n", a)
			return 2
		}
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(stdout, portableSpell(portableUpdateUsage))
			return 0
		}
		_, _ = fmt.Fprint(stderr, portableSpell(portableUpdateUsage))
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "cortex: unexpected argument %q\n%s", fs.Arg(0), portableSpell(portableUpdateUsage))
		return 2
	}
	if *to != "" && !releaseTag.MatchString(*to) {
		// Checked here, not left to the download: the tag goes into a file name in the
		// stage and a URL path, and a typo such as "0.10.4" is a usage error rather than
		// a 404 from the release server.
		_, _ = fmt.Fprintf(stderr, "cortex: --to %q is not a release tag (want vX.Y.Z, such as "+
			"v0.10.4)\n%s", *to, portableSpell(portableUpdateUsage))
		return 2
	}
	if *check && *force {
		_, _ = fmt.Fprintf(stderr, "cortex: --check does not install anything, so --force means "+
			"nothing with it\n%s", portableSpell(portableUpdateUsage))
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if *list {
		return portableListReleases(ctx, stdout, stderr)
	}
	refusal := portableUpdateRefusal()
	if refusal != "" && !*check {
		_, _ = fmt.Fprintln(stderr, portableSpell("cortex --portable update: ")+refusal)
		return 1
	}
	if *check {
		// A check still runs through a link: it installs nothing. It must not advise the
		// `update --to` that is refused, though, and it says why this binary cannot update.
		tag, why := portableOfferable(ctx, version, refusal == "")
		if why == portableNoReleaseList {
			// A check that could not look is a failed check, exit 1 as the usage says --
			// not "current", which a script would read as nothing to do.
			_, _ = fmt.Fprintln(stderr, portableSpell("cortex --portable update --check: ")+why)
			return 1
		}
		code := 0
		if tag == "" {
			_, _ = fmt.Fprintln(stdout, why)
		} else {
			_, _ = fmt.Fprintf(stdout, "%s is available (this is %s).\n", tag, displayVersion())
			code = portableUpdateExitAvailable
		}
		if refusal != "" {
			_, _ = fmt.Fprintln(stderr, portableSpell("cortex --portable update: ")+refusal)
		}
		return code
	}

	p, err := portableDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable update: %v\n"), err)
		return 1
	}
	// The directory may not exist yet: somebody can update before their first run. The
	// stage needs somewhere to live, and it must still be inside the directory rather
	// than in the system temp area -- so a directory this command creates is one it
	// REMOVES again, and it writes no stamp there. Left behind, it would hold a stamp and
	// no descriptor, which is a directory `cortex --portable` refuses to adopt and
	// `cortex --portable rm` refuses to delete, because neither can prove Cortex made it.
	// An existing directory without a descriptor is refused for the same reason.
	created, err := portableUpdateDir(p)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable update: %v\n"), err)
		return 1
	}
	if created {
		defer func() { _ = os.Remove(p.Dir) }()
	}

	tag := *to
	switch {
	case tag != "":
		// An explicit --to waives both windows by construction: the user named a
		// release, including an older one or a release candidate. That is the deliberate
		// case the daily offer must not do on its own.
	case *force:
		// --force waives the 6-hour window and the 20-hour stamp. It still has to find
		// a release to install.
		tag = portableLatestRelease()
		if tag == "" {
			_, _ = fmt.Fprintln(stderr, portableSpell("cortex --portable update: could not reach the release list"))
			return 1
		}
		if tag == version {
			_, _ = fmt.Fprintf(stdout, "Already at %s. --force reinstalls it anyway.\n", tag)
		}
	default:
		var why string
		tag, why = portableOfferableRelease(ctx, version)
		if tag == "" {
			_, _ = fmt.Fprintln(stdout, why)
			return 0
		}
		_, _ = fmt.Fprintf(stdout, "%s is available (this is %s).\nInstalling it replaces %s, "+
			"keeping the old one beside it.\n", tag, displayVersion(), portableSelfPath())
		ok, asked := portableAsk(stdout, os.Stdin, "Install it? [y/N] ")
		if !asked {
			_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable update: there is nobody to ask; pass ")+
				"--force to install %s without being asked\n", tag)
			return 1
		}
		if !ok {
			_, _ = fmt.Fprintln(stdout, "Not installed.")
			return 0
		}
	}
	if *to != "" || *force {
		// Asked nothing, so said here: the usage promises the binary it replaces is named
		// before it is replaced.
		_, _ = fmt.Fprintf(stdout, "Installing %s replaces %s, keeping the old one beside it.\n",
			tag, portableSelfPath())
	}
	// The stamp is written here too, so a successful deliberate update does not leave the
	// next start asking about a release it has just installed -- but only into a
	// directory that outlives this command.
	if !created {
		portableWriteStamp(p.Stamp)
	}
	if err := portableInstall(ctx, stdout, p, tag); err != nil {
		_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable update: %v\n"), err)
		return 1
	}
	return 0
}

// portableUpdateDir makes sure the portable directory exists for an update's stage, and
// reports whether it had to create it. An existing directory must carry a descriptor this
// version can read: anything else is a directory Cortex cannot prove it made, and an
// update must not write into it.
func portableUpdateDir(p portable.Paths) (created bool, err error) {
	// Lstat, as setup does: a .cortex-portable that is a link would put the stage --
	// the tarball and the extracted binary -- wherever the link points.
	if fi, lerr := os.Lstat(p.Dir); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%s is a symbolic link, so the update would stage the "+
			"download wherever it points rather than in this directory. Remove the link, or run "+
			"from another directory", p.Dir)
	}
	if _, serr := os.Stat(p.Dir); errors.Is(serr, os.ErrNotExist) {
		if err := os.MkdirAll(p.Dir, 0o700); err != nil {
			return false, err
		}
		return true, nil
	} else if serr != nil {
		return false, serr
	}
	if _, derr := portable.ReadDescriptor(p.Descriptor); derr != nil {
		return false, fmt.Errorf("%s exists and has no %s that this version can read, so Cortex "+
			"cannot tell that it created it, and will not stage an update inside it. Move or "+
			"remove that directory, or run from another one", p.Dir, portable.DescriptorFile)
	}
	return false, nil
}

// portableListReleases prints the published releases, newest first.
func portableListReleases(ctx context.Context, stdout, stderr io.Writer) int {
	tags, err := portableReleaseTags(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, portableSpellf("cortex --portable update --list: %v\n"), err)
		return 1
	}
	latest := portableLatestRelease()
	for _, t := range tags {
		marks := []string{}
		if t == latest {
			marks = append(marks, "latest")
		}
		if t == version {
			marks = append(marks, "this build")
		}
		if updatestatus.IsRC(t) {
			marks = append(marks, "release candidate")
		}
		if len(marks) > 0 {
			_, _ = fmt.Fprintf(stdout, "%s  (%s)\n", t, strings.Join(marks, ", "))
			continue
		}
		_, _ = fmt.Fprintln(stdout, t)
	}
	return 0
}

// portableReleaseTags lists the repository's release tags, newest first.
//
// The GitHub API rather than the git tags: this binary has no checkout. Unauthenticated,
// which is rate-limited per IP -- acceptable for a command somebody types, and the reason
// the daily check does NOT use it (it reads the Latest redirect instead, which is one
// request and no rate limit worth worrying about).
func portableReleaseTags(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, portableReleasesAPI, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := releaseClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listing releases: %s", resp.Status)
	}
	var rels []struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	// 16 MiB, not 1: each release carries its notes and its asset list, and a page of 100
	// was 1.7 MB by v0.11.0-rc.1. Cut at 1 MiB the JSON ended mid-document, and --list
	// failed with a bare "unexpected EOF".
	if err := json.NewDecoder(io.LimitReader(resp.Body, portableReleasesLimit)).Decode(&rels); err != nil {
		return nil, fmt.Errorf("reading the release list: %w", err)
	}
	var out []string
	for _, r := range rels {
		// A draft is not published and a prerelease is deliberately not installable yet
		// (release-binaries.yaml creates a stable release AS a prerelease, and
		// release-promote.yaml clears the flag once both smoke workflows pass). Listing
		// one would be offering a release the project has not finished testing.
		if r.Draft || r.Prerelease || r.TagName == "" {
			continue
		}
		out = append(out, r.TagName)
	}
	if len(out) == 0 {
		return nil, errors.New("no published releases were returned")
	}
	return out, nil
}

// portableReleasesLimit bounds the release list's JSON (see portableReleaseTags).
const portableReleasesLimit = 16 << 20

// portableReleasesAPI lists the repository's releases. A var so a test can serve them.
var portableReleasesAPI = "https://api.github.com/repos/rossoctl/cortex/releases?per_page=100"

// portableUnsupported is the refusal for a command that manages an INSTALL, typed in
// portable mode.
//
// Refused by name rather than allowed through, because every one of these would act on
// ~/.cortex: `--portable setup` would install a service and edit agent settings files,
// `--portable uninstall` would remove somebody's real install, and `--portable doctor`
// would report on a Cortex that is not the one running. A portable run that silently
// touched the install would break the one promise the mode makes, and the quiet version
// of that failure is worse than an error.
func portableUnsupported(name string) string {
	// The refused command is named in full (`cortex --portable doctor`, or under the
	// portable name `cortex-portable doctor`) and the install's alternative as a plain
	// `cortex doctor`: "without --portable" would mean nothing to someone who never typed
	// the flag because their binary is called cortex-portable.
	return fmt.Sprintf(portableSpellf("cortex: `cortex --portable %s` does not exist: %s acts on an "+
		"installed Cortex under ~/.cortex, and portable mode writes only ./%s. Run `cortex %s` "+
		"to act on an install, or `cortex --portable rm` to remove this directory."),
		name, name, portable.DirName, name)
}

// portableOrDefaultStatsURL is the stats endpoint the client commands read by default:
// the portable proxy's in portable mode, an install's otherwise.
//
// WITH PORTABLE MODE OFF THIS IS defaultCortexStatsURL, unchanged. That is the shape
// every portable hook in this package takes, and it is what makes the off case a
// one-line equality assertion rather than a behavioural test.
func portableOrDefaultStatsURL() string {
	if portableReq.On {
		return portableStatsURL()
	}
	return defaultCortexStatsURL
}

// portableSpell and portableSpellf are portable.Spell and portable.SpellFormat for this
// process: every portable message is written as `cortex --portable ...` and passes
// through one of these on its way out, so a binary named cortex-portable tells its user to
// run `cortex-portable ...` -- the command they actually have.
func portableSpell(s string) string { return portable.Spell(os.Args[0], s) }

// portableUsageWords are the commands a usage text may name that portable mode runs, so in
// portable mode it names them as the portable command: portableClients, doctor, tools, rm and
// update. Commands portable mode refuses (setup, service, ...) keep their install spelling.
var portableUsageWords = regexp.MustCompile(`\bcortex (` + strings.Join(append(append([]string{},
	portableClients...), "doctor", "tools", "rm", "update"), "|") + `)\b`)

// portableUsageWriter is w with portableUsageText applied to each write: for a flag set's
// Usage func, which prints its text, and its flag defaults, in whole writes.
func portableUsageWriter(w io.Writer) io.Writer {
	if !portableReq.On {
		return w
	}
	return usageSpellWriter{w}
}

type usageSpellWriter struct{ w io.Writer }

func (u usageSpellWriter) Write(b []byte) (int, error) {
	if _, err := io.WriteString(u.w, portableUsageText(string(b))); err != nil {
		return 0, err
	}
	return len(b), nil
}

// portableUsageText is a command's usage or hint text as the portable user should read it: every
// `cortex <command>` that portable mode runs spelled `cortex --portable <command>`, or with the
// binary's own name when it is called cortex-portable. Unchanged with portable mode off. The
// texts are written once, in the install's spelling; run as printed from a portable directory
// they would act on an install (#2478's bingo run found report, cost and the rest doing it).
func portableUsageText(s string) string {
	if !portableReq.On {
		return s
	}
	return portableSpell(portableUsageWords.ReplaceAllString(s, "cortex --portable $1"))
}

func portableSpellf(format string) string { return portable.SpellFormat(os.Args[0], format) }

// portableUsage is `--help` in portable mode: the commands that work there, in place of
// the root usage, which lists setup, doctor, service and the other install commands that
// portable mode refuses by name (portableRefusesCommand). Written in FlagCommand's
// spelling and shown through portableSpell, so a binary named cortex-portable lists
// `cortex-portable exec`, not a command its user does not have.
const portableUsage = `cortex --portable - run Cortex from this directory, writing nothing outside it

Usage:
  cortex --portable                  serve from ./` + portable.DirName + ` (lists what it
                                     creates and asks first; Ctrl-C stops it)
  cortex --portable exec -- CMD ...  run CMD through this directory's Cortex, e.g.
                                     cortex --portable exec -- claude
  cortex --portable env              print the proxy and CA variables for a shell:
                                     eval "$(cortex --portable env)"
  cortex --portable observe          open the traffic viewer on this directory's Cortex
  cortex --portable cost             what it spent: --window 7d, --by model (--help)
  cortex --portable report sessions  the sessions table as text (--help)
  cortex --portable export           its sessions as JSONL, without their content (--help)
  cortex --portable norecord ID      erase one session; --yes to do it (--help)
  cortex --portable pricing          the rates it charges with (--help)
  cortex --portable pipeline get     the plugins it runs, in order (--help)
  cortex --portable import           import agent transcripts into it (--help)
  cortex --portable export-content   a session with its content, redacted (--help)
  cortex --portable server           its inference servers: add, use, remove (--help)
  cortex --portable tools scan       which tools agents use; --write CONFIG trims them
  cortex --portable script list      script plugins: install, remove (--help)
  cortex --portable doctor           check this directory's portable Cortex
  cortex --portable update           replace this binary with a newer release (--help)
  cortex --portable rm               delete ./` + portable.DirName + ` and nothing else (--help)

Serving flags (cortex --portable serve --help lists the rest):
  --yes                    create the directory without asking
  --portable-port-base N   use ports N..N+4 instead of 47800-47804 (first run only)
  --portable-scripts       run the scripts in ./` + portable.DirName + `/plugins without asking;
                           without it a start that finds scripts lists them and asks

In a directory where no portable Cortex was started (an agent's sandbox, say), exec, env,
observe and the read commands (cost to export-content) use the portable Cortex running on
47800-47804, or else an installed one, and say which; only a Cortex of this user's is
used. server, script and doctor need the directory the portable Cortex was started in
(server can name a config with --config PATH instead).
When the agent cannot read that Cortex's CA file, exec hands it a copy for its lifetime
(the CA built into cortex, or else that Cortex's own), and env prints one the shell can
keep.

server, script, observe's e, r and y, and the content export's redaction lists use files in
./` + portable.DirName + `, not ~/.cortex.

Commands that manage an installed Cortex under ~/.cortex (setup, service, uninstall,
configure, ...) are refused here; run them with cortex.
`

// portableHelpRequested reports whether args, as Main received them, ask for help in
// portable mode: `cortex --portable --help` (which no interception sees, because no
// command word follows the flag), or a bare `--help` once portable mode is on.
func portableHelpRequested(args []string, on bool) bool {
	isHelp := func(a string) bool { return a == "-h" || a == "-help" || a == "--help" }
	if len(args) == 2 && isHelp(args[1]) {
		if v, ok, err := portable.ParseFlagToken(args[0]); ok && err == nil && v {
			return true
		}
	}
	return on && len(args) == 1 && isHelp(args[0])
}
