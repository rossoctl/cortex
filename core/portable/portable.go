// Package portable holds the write-free half of Cortex's portable mode: the flag and
// environment resolution, the names and ports, the rules about which directory may be
// used, the generated config, and the list of files that directory is allowed to hold.
//
// WRITE-FREE ON PURPOSE. Nothing here creates, opens for writing, renames or removes a
// file, and nothing here imports a package that does. TestPortableIsWriteFree in
// core/audits walks this package's import graph (go list -deps) and fails the build if
// that ever stops being true. The reason is the guarantee portable mode makes: the
// client paths (`cortex --portable exec`, `--portable env`) write nothing anywhere, and
// they reach only this package. A writer migrated in here would pass a source scan --
// a call to a helper contains no os.Create of its own -- while the guarantee quietly
// died, so the import graph is what holds it.
//
// The writing half lives in cmd/cortex (the directory, the config, the descriptor) and
// is what the approval prompt is about.
package portable

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// EnvVar requests portable mode from the environment, as an alternative to --portable.
//
// Spelled CORTEX_PORTABLE rather than AUTHBRIDGE_PORTABLE: the AUTHBRIDGE_* names are
// frozen because users may already have them set (CLAUDE.md), and this is a new one.
const EnvVar = "CORTEX_PORTABLE"

// FlagName is --portable, on cortex serve's flag set and accepted as the first word
// before a command (cortex --portable exec -- ...).
const FlagName = "portable"

// DirName is the directory a portable run creates in the working directory.
//
// NOT ".cortex", which issue #2304's Phase 3 checkbox says. A portable run in the home
// directory would then resolve to ~/.cortex -- an installed Cortex's own directory,
// holding its config, its CA private key and its session history -- and `--portable rm`
// would offer to delete it. Refusals catch that case (RefuseDir), but a name that needs
// a refusal to be safe is the wrong name. The prototype on cortex-live-distribution
// reached the same conclusion independently.
const DirName = ".cortex-portable"

// The ports a portable run binds, 200 clear of an install's 47600-47604 so that an
// install and a portable run can both be up at once and a port in lsof names which one
// it belongs to. Within one block, in the same order as the install's.
//
// TransparentProxyPort is PINNED AND NEVER BOUND. Omitting listener.transparent_proxy_addr
// does not remove that listener: config.ApplyPreset refills an empty value with ":8082",
// on every interface, on a port real dev servers use. The address is pinned here and the
// listener plan is told not to put a redirect in front (noRedirectInFront in
// cmd/cortex/main.go), and it is the plan argument -- not this constant -- that stops the
// bind. Both halves are needed; see TestPortableConfig_PlansNoTransparentListener.
const (
	ForwardProxyPort     = DefaultPortBase + 0
	SessionAPIPort       = DefaultPortBase + 1
	StatsPort            = DefaultPortBase + 2
	TransparentProxyPort = DefaultPortBase + 3
	HealthPort           = DefaultPortBase + 4
)

// DefaultPortBase is the first of the five ports. The block is 47800-47804.
const DefaultPortBase = 47800

// PortBlockSize is how many consecutive ports a portable run needs.
const PortBlockSize = 5

// Ports are the five ports one portable run uses, derived from a base.
//
// A STRUCT RATHER THAN THE CONSTANTS ALONE, because pinned ports mean exactly one
// portable run per machine -- and that is not only a test problem. Two project
// directories, or a portable run beside the prototype on cortex-live-distribution (which
// pinned this same block), cannot both start: the second one fails to bind and the ports
// are the reason. --portable-port-base moves the whole block at once, so the five stay
// adjacent and a port in lsof still names which run it belongs to.
type Ports struct {
	Base        int
	Forward     int
	SessionAPI  int
	Stats       int
	Transparent int
	Health      int
}

// DefaultPorts is the block a portable run uses when it is not told otherwise.
func DefaultPorts() Ports { return PortsFrom(DefaultPortBase) }

// PortsFrom derives the block from its first port.
func PortsFrom(base int) Ports {
	return Ports{
		Base: base, Forward: base, SessionAPI: base + 1, Stats: base + 2,
		Transparent: base + 3, Health: base + 4,
	}
}

// ValidPortBase reports why base cannot start the block, or "".
//
// The high end is checked as well as the low: a base of 65534 would derive ports past
// 65535, and net.Listen's error for that names the port rather than the base, which sends
// the reader looking for a config key they did not set.
func ValidPortBase(base int) string {
	switch {
	case base <= 0:
		return "a port base must be positive"
	case base < 1024:
		return "a port base below 1024 needs root on Unix, which portable mode never asks for"
	case base > 65535-(PortBlockSize-1): // not base+4 > 65535, which overflows for a huge base
		return "the base is too high: portable mode needs " + strconv.Itoa(PortBlockSize) +
			" consecutive ports and this one would run past 65535"
	}
	return ""
}

// Loopback is the only interface a portable run binds. Every address in the generated
// config carries it, listener.bind_loopback_only backs that up for any listener the
// config does not name, and the listener plan is the third place (design 5.5 of the
// prototype: three independent places, because any one of them can be edited out).
const Loopback = "127.0.0.1"

// Addr is host:port for one of the ports above.
func Addr(port int) string { return Loopback + ":" + strconv.Itoa(port) }

// Request is the resolved answer to "was portable mode asked for?", and by what.
type Request struct {
	// On is whether portable mode runs.
	On bool
	// Why names what decided it, for a log line and for the notice an override prints.
	// Empty when nothing asked for portable mode at all.
	Why string
	// Override is set when the flag and the environment disagreed and the flag won.
	// The caller prints it once, on stderr: a CORTEX_PORTABLE left in a shell rc is
	// invisible, so a run that ignores it has to say so.
	Override string
}

// Resolve answers whether portable mode was requested.
//
// flagGiven is whether --portable appeared ON THE COMMAND LINE, which is not the same as
// flagValue being false: it is measured with flag.FlagSet.Visit, the same way serve
// already measures --metrics-push, and it is what makes --portable=false distinguishable
// from the flag being absent. env is the raw CORTEX_PORTABLE value and envSet whether it
// was present at all.
//
// PRECEDENCE: AN EXPLICIT --portable DECIDES, IN BOTH DIRECTIONS. The environment decides
// only when the flag was not given. Two reasons, and the second is the one that matters:
//
//   - A flag is what the person typed just now; the environment is ambient state. The
//     config file's own rule (metrics_push) is env-over-FILE, which is the same ordering
//     seen from the other end -- the more immediate signal wins.
//   - The failure modes are not symmetric. With CORTEX_PORTABLE=true exported in a shell
//     rc, `cortex --portable=false serve` has to be able to run the real install, or the
//     variable is a trap that cannot be escaped without editing the environment. The
//     reverse -- an explicit --portable overridden by the environment -- has no
//     legitimate use at all.
//
// An unparseable CORTEX_PORTABLE is an ERROR, not a silent false. CORTEX_PORTABLE=yes is
// a typo somebody will make, and silently running the INSTALLING path on it is exactly
// the surprise this mode exists to remove.
func Resolve(flagGiven, flagValue bool, env string, envSet bool) (Request, error) {
	envOn := false
	if envSet {
		raw := strings.TrimSpace(env)
		if raw == "" {
			// An exported-but-empty variable is "not set" rather than an error: that is
			// what `CORTEX_PORTABLE=` on a command line means, and how every other
			// environment switch in this repo reads one.
			envSet = false
		} else {
			v, err := strconv.ParseBool(raw)
			if err != nil {
				return Request{}, fmt.Errorf("%s=%q is not a true/false value: use %s=true to run "+
					"portable mode, or unset it; a value that cannot be read is refused rather than "+
					"treated as false, because that would silently run the installing path", EnvVar, env, EnvVar)
			}
			envOn = v
		}
	}
	switch {
	case flagGiven && envSet && flagValue != envOn:
		r := Request{On: flagValue, Why: "--portable on the command line"}
		r.Override = fmt.Sprintf("--portable=%t on the command line wins over %s=%s in the environment; "+
			"portable mode is %s for this run", flagValue, EnvVar, env, onOff(flagValue))
		if !flagValue {
			r.Why = "--portable=false on the command line"
		}
		return r, nil
	case flagGiven:
		if !flagValue {
			return Request{}, nil
		}
		return Request{On: true, Why: "--portable on the command line"}, nil
	case envSet && envOn:
		return Request{On: true, Why: EnvVar + " in the environment"}, nil
	default:
		// Nothing asked for it. The zero value, so that every `if req.On` downstream is
		// dead code in the off case and TestPortableOff_ResolutionIsIdentity can assert
		// equality against Request{} rather than sampling fields.
		return Request{}, nil
	}
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// ExecutableName is the name that makes a cortex binary portable by itself: a copy,
// hard link or symlink of cortex called cortex-portable runs portable mode on every
// invocation, as if --portable were always given. It is a third way to ask, beside the
// flag and EnvVar, for someone who keeps one binary for portable use and wants every
// command it runs -- `cortex-portable exec -- claude`, `cortex-portable rm` -- to be the
// portable one without having to remember the flag in front of each.
const ExecutableName = "cortex-portable"

// IsPortableExecutable reports whether argv0 names ExecutableName.
//
// argv0 is os.Args[0], NOT os.Executable(): a symlink called cortex-portable pointing at
// an ordinary cortex has to count, and os.Executable resolves symlinks on Linux, where it
// would answer "cortex" and the link would do nothing.
//
// Two suffixes are tolerated, and no others. ".exe", because that is the Windows spelling
// of the same name. "-old", because a portable update keeps the replaced binary beside
// itself as <self>-old (portableReplaceSelf in cmd/agentop/cli), and running that file is
// the documented way back from an update that does not start: a rollback that silently
// stopped being portable would act on an installed Cortex instead. Anything else --
// cortex-portable-dev, my-cortex-portable -- is not the name, so this cannot claim a
// binary by accident.
func IsPortableExecutable(argv0 string) bool {
	name := filepath.Base(argv0)
	name = strings.TrimSuffix(name, "-old")
	if ext := filepath.Ext(name); strings.EqualFold(ext, ".exe") {
		name = strings.TrimSuffix(name, ext)
	}
	return name == ExecutableName
}

// FlagCommand is how a portable command is spelled from an ordinary cortex binary, and
// the spelling every message is written in: Spell rewrites it for a binary that is
// called ExecutableName.
const FlagCommand = "cortex --" + FlagName

// Command is how to tell the person who ran this binary to run a portable command: the
// path they typed when the binary is called ExecutableName (`./cortex-portable rm`), or
// FlagCommand otherwise. As TYPED, not filepath.Base: someone who ran ./cortex-portable
// from a download directory has no cortex-portable on PATH, so advice spelled with the
// bare name would fail as copied. The shell hands argv[0] over exactly as typed, which is
// also why a binary found through PATH gets the bare name and nothing longer.
//
// Shell-quoted when it needs to be: the spelling goes into copy-paste advice such as
// eval "$(cortex --portable env)", and a typed path with a space in it
// (/Users/Jane Doe/Downloads/cortex-portable) would break when pasted.
func Command(argv0 string) string {
	if IsPortableExecutable(argv0) {
		return shellQuote(argv0)
	}
	return FlagCommand
}

// ShellWord is s quoted as one shell word for copy-paste advice (see shellQuote).
func ShellWord(s string) string { return shellQuote(s) }

// shellQuote is s as a POSIX shell word: unchanged when every byte is one the shell takes
// literally, and otherwise single-quoted, each embedded single quote closed, escaped and
// reopened. On Windows a path is full of backslashes and neither cmd nor PowerShell reads
// single quotes the same way, so there it is double-quoted, and only when it holds
// whitespace or a character cmd.exe splits on. NOT covered: a % (cmd.exe expands %VAR%
// inside double quotes too), and a $ or a backtick (PowerShell, where rm and cp are
// aliases and where this advice most likely lands, expands $name and treats ` as an
// escape inside double quotes). No quoting keeps such a path intact in both shells.
func shellQuote(s string) string { return shellQuoteFor(runtime.GOOS, s) }

func shellQuoteFor(goos, s string) string {
	if goos == "windows" {
		// cmd.exe splits on these as well as on whitespace: & | < > ^ ( ) and , ; =.
		// Not %: it is expanded inside double quotes as well, so quoting cannot help.
		if strings.ContainsAny(s, " \t&|<>^(),;=") {
			return `"` + s + `"`
		}
		return s
	}
	safe := s != ""
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("_-./~@%+=:,", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Spell is s with every FlagCommand in it spelled the way Command(argv0) spells it.
//
// Text-level rather than a parameter at each call site so that a message written later
// cannot forget it: every portable message, usage text and refusal is written once, in
// FlagCommand's spelling, and passes through here on its way out. FlagCommand never
// means anything but the command, so the rewrite cannot change a message's sense.
func Spell(argv0, s string) string {
	c := Command(argv0)
	if c == FlagCommand {
		return s
	}
	return strings.ReplaceAll(s, FlagCommand, c)
}

// SpellFormat is Spell for a fmt format string: the spelling it substitutes is a path
// the user typed, and a % in it must reach the output as a % rather than be read as a
// verb that consumes the next argument.
func SpellFormat(argv0, format string) string {
	c := Command(argv0)
	if c == FlagCommand {
		return format
	}
	return strings.ReplaceAll(format, FlagCommand, strings.ReplaceAll(c, "%", "%%"))
}

// ResolveNamed is Resolve for a binary that may be called ExecutableName.
//
// Under that name portable mode is ALWAYS ON. The name is a choice made once, on disk, by
// whoever named the file, so it outranks both the environment and the flag:
//
//   - An explicit --portable=false is REFUSED, not obeyed and not ignored. Obeyed, a
//     binary whose name promises portable mode would run the installing path; ignored,
//     the person who typed it would believe they had reached an install. The error says
//     to run cortex instead, which is the binary that can do it.
//   - CORTEX_PORTABLE=false is overridden and the override is reported, exactly as the
//     flag's override of the variable is: an exported variable is invisible, so a run
//     that ignores it says so.
//   - An unreadable CORTEX_PORTABLE is still an error, for the reason
//     TestPortableResolve_RefusesAnUnreadableEnvValue gives: the typo would survive into
//     every run that does not happen to be under this name.
//
// For any other name this is Resolve, unchanged.
func ResolveNamed(argv0 string, flagGiven, flagValue bool, env string, envSet bool) (Request, error) {
	if !IsPortableExecutable(argv0) {
		return Resolve(flagGiven, flagValue, env, envSet)
	}
	// Resolve with no flag is the environment's answer alone, and the validation of it.
	envReq, err := Resolve(false, false, env, envSet)
	if err != nil {
		return Request{}, err
	}
	name := filepath.Base(argv0)
	if flagGiven && !flagValue {
		return Request{}, fmt.Errorf("--portable=false: this binary is named %s, which always runs "+
			"portable mode; run cortex instead to reach an installed Cortex", name)
	}
	r := Request{On: true, Why: "the executable is named " + name}
	if envSet && strings.TrimSpace(env) != "" && !envReq.On {
		r.Override = fmt.Sprintf("this binary is named %s, which wins over %s=%s in the environment; "+
			"portable mode is on for this run", name, EnvVar, env)
	}
	return r, nil
}

// ResolveFromEnv is ResolveNamed reading the process's own name and environment, for the
// ordinary call. Both callers -- cli.Main's interception and serve's own flag set -- come
// through here, which is what makes the name reach every command.
func ResolveFromEnv(flagGiven, flagValue bool) (Request, error) {
	v, ok := os.LookupEnv(EnvVar)
	return ResolveNamed(os.Args[0], flagGiven, flagValue, v, ok)
}

// FlagTokens are the exact first-word spellings cli.Main recognises as a portable
// request before a command, so that `cortex --portable exec -- CMD` reaches exec rather
// than being handed to serve's flag set (which would parse the flag and then warn
// "ignoring arguments that are not flags" at the command).
//
// A fixed list rather than a prefix match: the interception runs before any dispatch, so
// it has to be impossible for it to claim a word it was not meant to. --portable-ish and
// --portableX are not portable requests.
var FlagTokens = []string{"--" + FlagName, "-" + FlagName}

// ParseFlagToken reads one argument as a portable request. ok is false for anything that
// is not one of FlagTokens, with or without a =VALUE, in which case the argument means
// nothing to portable mode and the caller leaves it alone.
func ParseFlagToken(arg string) (value bool, ok bool, err error) {
	name, val, hasVal := strings.Cut(arg, "=")
	matched := false
	for _, t := range FlagTokens {
		if name == t {
			matched = true
			break
		}
	}
	if !matched {
		return false, false, nil
	}
	if !hasVal {
		return true, true, nil
	}
	v, perr := strconv.ParseBool(val)
	if perr != nil {
		return false, true, fmt.Errorf("%s: %q is not a true/false value", name, val)
	}
	return v, true, nil
}
