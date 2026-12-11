package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	cli "github.com/rossoctl/cortex/cmd/agentop/cli"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/plugins"
	"github.com/rossoctl/cortex/core/portable"
	"github.com/rossoctl/cortex/core/portable/embedca"
	"github.com/rossoctl/cortex/core/sessionapi"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// portableMode is set when this process was started in portable mode (--portable, or
// CORTEX_PORTABLE in the environment). It is the writing half of core/portable: that
// package decides whether the mode was asked for and what the directory must look like,
// and this file is what creates it.
//
// NOT localInstall, and the difference is load-bearing in both directions.
//
// localInstall stays FALSE in portable mode, and that is what keeps nine $HOME writers
// off with no new code: the accountant's snapshot, the machine id, the plugin store, the
// bundled price-list cache, the update trigger and the script plugin's slot directory are
// each already gated on it, and the cost ledger and session archive fall back to
// ~/.cortex only when their dir is unset (the generated config sets both).
//
// But the LISTENER PLAN needs the value localInstall would have given it. A portable run
// has no iptables REDIRECTing anything, so the transparent listener must not be bound --
// and omitting transparent_proxy_addr does not remove it, it relocates it to ":8082" on
// every interface. Hence noRedirectInFront(), which is the only expression either call
// site reads.
var portableMode bool

// portableScriptsOn is whether this portable run may run the scripts in its plugins folder:
// set once at start, by portableScriptConsent, and read by every pipeline build.
var portableScriptsOn bool

// builtinStart is set when this process was started from the built-in
// host-egress config (no --config): a moca host, which has no iptables
// REDIRECT in front of it either.
var builtinStart bool

// noRedirectInFront reports whether nothing REDIRECTs traffic to this process, so the
// transparent (enforce-redirect) listeners are not bound.
//
// Three reasons it can be true, and they are different facts about the deployment:
// a local install (~/.cortex, whichever flag started it), a portable run, and a
// start from the built-in host-egress config. None has iptables in front of it.
//
// WITH PORTABLE MODE AND builtinStart OFF THIS IS EXACTLY localInstall, which is
// what lets TestPortableOff_ListenerPlanIsUnchanged assert equality rather than
// sample.
func noRedirectInFront() bool { return localInstall || portableMode || builtinStart }

// portableSetupResult is what setting up a portable directory produced.
type portableSetupResult struct {
	// ConfigPath is the generated config, for --config's normal load-and-watch path.
	ConfigPath string
	// Paths is every path inside the directory, for the descriptor and the update check.
	Paths portable.Paths
	// Ports is the block this run uses, for the descriptor and the ready banner.
	Ports portable.Ports
	// Approved is false when the user was asked and said no. Not an error: they were
	// asked and they answered, which is success.
	Approved bool
}

// setupPortable resolves the portable directory, prints every path it will create, asks,
// and then creates them. It returns the generated config's path for *configPath.
//
// ORDER: resolve, refuse, PRINT, ask, create. Nothing is created before the question is
// answered, which is the property the whole mode is for -- and the listing prints under
// --yes too, so a CI log shows what was made.
//
// stdin is a parameter so a test can answer; yes skips the question but not the listing.
//
// ports is the block --portable-port-base asked for, and portsGiven whether it was given
// at all. A REUSED DIRECTORY KEEPS ITS CONFIG, and the config holds the addresses, so the
// block a reused directory binds is the one it was created with -- not the flag's. The
// listing, the descriptor and therefore every client (`exec`, `env`, `observe`) take that
// block too, and a flag naming a different one is refused rather than silently ignored.
func setupPortable(stdout io.Writer, stdin io.Reader, yes bool, ports portable.Ports, portsGiven bool, req portable.Request) (portableSetupResult, error) {
	pwd, err := os.Getwd()
	if err != nil {
		return portableSetupResult{}, fmt.Errorf("portable mode: cannot determine the working directory: %w", err)
	}
	dir, err := filepath.Abs(filepath.Join(pwd, portable.DirName))
	if err != nil {
		return portableSetupResult{}, fmt.Errorf("portable mode: %w", err)
	}
	// Both are allowed to be unresolvable: a bare `env -i`, a scratch container. That is
	// exactly the case portable mode is for, so it drops the refusals that need them
	// rather than refusing the run.
	home, _ := os.UserHomeDir()
	cortexDir, _ := defaultCortexDir()
	if why := portable.RefuseDir(dir, pwd, home, cortexDir); why != "" {
		return portableSetupResult{}, fmt.Errorf("portable mode refuses this directory: %s", why)
	}

	p := portable.PathsFor(dir)
	// A directory that already exists is reused, but only when it is one of ours. A
	// non-empty directory with no descriptor is refused: whatever is in there, it is not
	// something `--portable rm` may later delete.
	existing, err := portableDirState(p)
	if err != nil {
		return portableSetupResult{}, err
	}
	if existing.ours {
		if _, cerr := os.Stat(p.Config); cerr == nil {
			// From the CONFIG, which is what the proxy binds, not from the descriptor: a
			// hand-edited listener, or a descriptor an older build wrote with the wrong
			// block, would otherwise send every client to the wrong place.
			kept, kerr := portableConfigPorts(p.Config)
			if kerr != nil {
				return portableSetupResult{}, kerr
			}
			if portsGiven && ports.Base != kept.Base {
				return portableSetupResult{}, fmt.Errorf("portable mode: --portable-port-base %d, but "+
					"%s binds ports %d-%d and a reused directory keeps its config, so the flag would "+
					"be ignored and every client would look for the proxy in the wrong place. Run "+
					"without the flag to use %d-%d, or delete %s to regenerate it for %d",
					ports.Base, p.Config, kept.Base, kept.Health, kept.Base, kept.Health, p.Config, ports.Base)
			}
			ports = kept
		} else if !portsGiven && existing.portBase != 0 && portable.ValidPortBase(existing.portBase) == "" {
			// NO CONFIG, BUT OURS: the remedy for a moved directory ("delete config.yaml and
			// run again") left here, or the user deleted it to regenerate it. The descriptor
			// still records the block this directory used, so a fresh config keeps it rather
			// than fall back to 47800, which another portable directory may hold (clawgenti on
			// #2478). --portable-port-base still decides when it is given: that is how a
			// directory is moved to a new block.
			ports = portable.PortsFrom(existing.portBase)
		}
	}

	printPortableListing(stdout, p, ports, req, existing)
	if !existing.ours {
		if !yes {
			ok, asked := askPortable(stdout, stdin)
			if !asked {
				return portableSetupResult{}, errors.New("portable mode: there is nobody to ask " +
					"(stdin is not a terminal, and nothing was piped in). Pass --yes to approve the " +
					"listing above without being asked; nothing has been created")
			}
			if !ok {
				fmt.Fprintln(stdout, "Not approved. Nothing was created.")
				return portableSetupResult{Approved: false}, nil
			}
		} else {
			fmt.Fprintln(stdout, "--yes: creating the above without asking.")
		}
	}

	if err := createPortableDir(p, ports, existing); err != nil {
		return portableSetupResult{}, err
	}
	return portableSetupResult{ConfigPath: p.Config, Paths: p, Ports: ports, Approved: true}, nil
}

// portableDirStateResult says what is already at the portable path.
type portableDirStateResult struct {
	// ours is true when a descriptor this version understands is there, so the directory
	// is a portable directory from an earlier run and is reused without a new question.
	ours bool
	// configWrittenFor is the directory the existing config's paths point at, from the
	// descriptor. Different from Paths.Dir means the directory was copied or moved.
	configWrittenFor string
	// portBase is the block the descriptor records, 0 when there is none.
	portBase int
}

// portableDirState reads what is already at the portable path, and refuses a directory
// that is not ours.
//
// A NON-EMPTY DIRECTORY WITH NO USABLE DESCRIPTOR IS REFUSED. The descriptor is the proof
// of authorship that makes `--portable rm`'s os.RemoveAll of a $PWD-derived path
// defensible, so a directory without one must not become one that has one.
func portableDirState(p portable.Paths) (portableDirStateResult, error) {
	// THE ROOT ITSELF, NOT FOLLOWED. RefuseDir judges the path string; a .cortex-portable
	// that is a symlink to an empty directory elsewhere passed it, and setup then chmod'd
	// the target and wrote the config, CA and history there -- outside the directory the
	// listing names.
	if fi, lerr := os.Lstat(p.Dir); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return portableDirStateResult{}, fmt.Errorf("portable mode refuses this directory: %s is "+
			"a symbolic link, so what it writes would land wherever the link points rather than "+
			"in the directory the listing names. Remove the link, or run from another directory", p.Dir)
	}
	entries, err := os.ReadDir(p.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return portableDirStateResult{}, nil
	}
	if err != nil {
		return portableDirStateResult{}, fmt.Errorf("portable mode: %s: %w", p.Dir, err)
	}
	d, derr := portable.ReadDescriptor(p.Descriptor)
	if derr == nil {
		return portableDirStateResult{ours: true, configWrittenFor: d.Dir, portBase: d.PortBase}, nil
	}
	if len(entries) == 0 {
		return portableDirStateResult{}, nil // an empty directory is as good as none
	}
	return portableDirStateResult{}, fmt.Errorf("portable mode refuses this directory: %s exists, "+
		"holds %d entries and has no %s that this version can read, so Cortex cannot tell that it "+
		"created it. `--portable rm` deletes what it is pointed at, and it will not be pointed at "+
		"a directory it cannot prove it owns. Move or remove that directory, or run from another one",
		p.Dir, len(entries), portable.DescriptorFile)
}

// printPortableListing prints every path portable mode will create, before anything is.
func printPortableListing(w io.Writer, p portable.Paths, ports portable.Ports, req portable.Request, st portableDirStateResult) {
	fmt.Fprintf(w, "\nCortex portable mode (%s).\n\n", req.Why)
	if st.ours {
		fmt.Fprintf(w, "Reusing the portable directory that is already here:\n\n    %s\n\n", p.Dir)
	} else {
		fmt.Fprintf(w, "This will create ONE directory, and write nothing anywhere else:\n\n    %s\n\n", p.Dir)
	}
	width := 0
	cg := portableContextGuruAvailable()
	for _, e := range portable.Listing(cg) {
		if len(e.Rel) > width {
			width = len(e.Rel)
		}
	}
	for _, e := range portable.Listing(cg) {
		fmt.Fprintf(w, "    %-*s  %s  %s\n", width, e.Rel, e.Mode, e.What)
	}
	fmt.Fprintf(w, portable.SpellFormat(os.Args[0], `
Nothing outside that directory is written or changed: not your home directory, not
an installed Cortex's ~/%s, not your shell profile, not any agent's settings file,
and no service is installed. Loopback only, on ports %d-%d. Stop it with Ctrl-C.

To remove every trace afterwards:

    cortex --portable rm

`), cortexDirName, ports.Forward, ports.Health)
}

// askPortable puts the question. asked is false when no answer arrived at all.
//
// It OBSERVES WHETHER AN ANSWER ARRIVED rather than detecting a terminal, because
// os.Stdin.Stat() cannot tell a terminal from /dev/null -- both are character devices,
// so ModeCharDevice says yes to `cortex --portable < /dev/null` and the prompt is
// printed to nobody. Distinguishing them needs an ioctl, which means a dependency this
// repo's `go mod tidy -diff` gate would have to carry for one question.
//
// portableScriptConsent decides whether this portable run may run the scripts in its plugins
// folder, and says which ones. The answer holds for the whole run, reloads included.
//
// NOTHING IN THE DIRECTORY CAN GRANT IT. A folder that arrives with a repository or a tarball
// can carry a forged portable.json, so "reused" proves nothing, and anything else kept in
// there (install records, hashes) can be forged along with the scripts. Each of them runs as
// the user. So consent is asked of the person at the terminal, every start that has scripts:
// --portable-scripts, or y to the question below. --yes does NOT imply it -- it approves the
// directory listing, and a planted folder is exactly where someone would pass it out of
// habit. With nobody to ask, and no flag, the scripts stay off (clawgenti on #2478).
//
// Off also covers a script that appears later: with no slot and the plugin told it is not
// portable, a file dropped into plugins/ while the proxy runs is not run either.
func portableScriptConsent(stdout io.Writer, stdin io.Reader, root string, flag bool) bool {
	files := scriptFilesUnder(root)
	if len(files) == 0 {
		if flag {
			fmt.Fprintln(stdout, "--portable-scripts: "+root+" holds no scripts yet; ones added "+
				"there during this run are run.")
		}
		return flag
	}
	fmt.Fprintf(stdout, "\n%s holds %d script(s) that would run as you, on every request:\n", root, len(files))
	for _, f := range files {
		fmt.Fprintln(stdout, "  "+f)
	}
	// A linked folder would run scripts from outside the directory; the plugin refuses it, so
	// the answer is no before anyone is asked (clawgenti on #2478).
	if links := scriptLinksUnder(root); len(links) > 0 {
		fmt.Fprintf(stdout, "Not run: %s is a symbolic link, and a portable Cortex runs no scripts "+
			"through one. Replace it with a folder.\n", strings.Join(links, ", "))
		return false
	}
	if flag {
		fmt.Fprintln(stdout, "--portable-scripts: running them.")
		return true
	}
	ok, asked := cli.PortableAsk(stdout, stdin, "Run them? Only if you put them there yourself. [y/N] ")
	switch {
	case !asked:
		fmt.Fprintln(stdout, "Not run: there is nobody to ask. Start with --portable-scripts to run them.")
	case !ok:
		fmt.Fprintln(stdout, "Not run. Cortex starts without its script plugins.")
	}
	return ok
}

// cli.PortableAsk is the same reader as the update offer's, so one *bufio.Reader passed to
// both answers both from a pipe.
func askPortable(stdout io.Writer, stdin io.Reader) (ok, asked bool) {
	return cli.PortableAsk(stdout, stdin, "Create it? [y/N] ")
}

// createPortableDir writes the directory. Every path it touches is inside p.Dir, and
// portable.Listing() names every one of them.
//
// The config is written only when absent, as --local's is: the file's own header invites
// editing it, and a second run must not destroy those edits. The descriptor and the
// .gitignore are rewritten, because they are Cortex's own records rather than the user's.
func createPortableDir(p portable.Paths, ports portable.Ports, st portableDirStateResult) error {
	// ONLY WHILE THE OLD CONFIG IS THERE. The descriptor still names the old place after
	// config.yaml is deleted, and refusing on it then made this error's own remedy ("delete
	// config.yaml and run again") refuse again (CodeRabbit on #2478). With no config there are
	// no old absolute paths to write through: a fresh one is written for this place below,
	// and the descriptor is rewritten too.
	if st.ours && st.configWrittenFor != "" && filepath.Clean(st.configWrittenFor) != filepath.Clean(p.Dir) &&
		portableConfigExists(p.Config) {
		// A copied or moved directory. Its config holds ABSOLUTE paths naming the old
		// place -- core refuses a relative cost ledger, archive or CA dir -- so a run
		// here would write its sessions and cost somewhere else entirely, silently, and
		// outside the directory the user is standing in. Refused with the fix rather
		// than rewritten: rewriting is a feature of its own and this is the safe half.
		return fmt.Errorf("portable mode: this directory records that its config was written for "+
			"%s, and it is now at %s, so it was copied or moved. Every path in %s is absolute (core "+
			"refuses a relative cost ledger, session archive or CA directory), so running here would "+
			"write to the old location instead of this one. Delete %s and run again to regenerate it "+
			"for this directory; the other directory is not affected",
			st.configWrittenFor, p.Dir, portable.ConfigFile, p.Config)
	}
	// A COPY CARRIES THE ORIGINAL'S PID FILE. With the config deleted, as the remedy says, the
	// pid it records is the process serving the directory this was copied from, so
	// writePortableDescriptor refused this one as "being served" -- after the new config was
	// written, leaving the next attempt to report a moved directory again (CodeRabbit on
	// #2478). Removed here, first: it is a record about another directory. The live-pid
	// refusal still holds for a directory that was not copied.
	if st.ours && st.configWrittenFor != "" && filepath.Clean(st.configWrittenFor) != filepath.Clean(p.Dir) &&
		!sameDirAt(st.configWrittenFor, p.Dir) {
		if err := os.Remove(p.PID); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("portable mode: %w", err)
		}
	}
	// 0700 throughout: the CA's private key and raw prompts are in here.
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return fmt.Errorf("portable mode: %w", err)
	}
	// MkdirAll leaves an existing directory's mode alone, so a directory created by
	// something else (or by an older build) would stay 0755 while holding a CA key.
	if err := os.Chmod(p.Dir, 0o700); err != nil {
		return fmt.Errorf("portable mode: %w", err)
	}
	// NOT THROUGH A LINK. MkdirAll accepts a symlink to a directory, so a ca/, sessions/,
	// cost/ or plugins/ replaced by one would send the CA key, the history, the ledger or the
	// script SDK the proxy writes outside this directory (clawgenti on #2478, for plugins/).
	for _, d := range []string{p.CADir, p.Sessions, p.Cost, p.Plugins} {
		if fi, err := os.Lstat(d); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("portable mode refuses this directory: %s is a symbolic link, so what "+
				"it holds would land wherever the link points rather than in %s. Replace the link "+
				"with a folder", d, p.Dir)
		}
	}
	for _, d := range []string{p.CADir, p.Sessions, p.Cost} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("portable mode: %w", err)
		}
	}
	// "*" ignores every file in this directory INCLUDING ITSELF, so `git status` says
	// nothing and `git add -A` in a checkout cannot commit the session history. The
	// repository's own .gitignore is never touched: that would be a write outside the
	// approved directory.
	if err := os.WriteFile(p.GitIgnore, []byte(portable.GitIgnoreBody), 0o644); err != nil { //nolint:gosec // one "*" line, meant to be readable
		return fmt.Errorf("portable mode: %w", err)
	}
	if _, err := os.Stat(p.Config); errors.Is(err, os.ErrNotExist) {
		body := portable.ConfigYAML(p, ports, portablePluginRegistered)
		if err := os.WriteFile(p.Config, []byte(body), 0o600); err != nil {
			return fmt.Errorf("portable mode: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("portable mode: %s: %w", p.Config, err)
	}
	// Written BEFORE boot, so a start that then fails on a port still leaves a directory
	// `--portable rm` can prove it owns.
	return writePortableDescriptor(p, ports)
}

// sameDirAt reports whether a and b are one directory on disk, though spelled differently (a
// symlinked parent): then a "copy" is the serving directory itself, and its pid file is the
// live proxy's, not a stale record to discard (CodeRabbit on #2478).
func sameDirAt(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// portableConfigPorts is the block an existing portable config binds.
//
// The descriptor records a BLOCK (one base, five consecutive ports), and every client
// derives its addresses from that base, so a config whose listeners are not one block --
// one of them hand-edited -- is refused rather than recorded as something it is not.
func portableConfigPorts(path string) (portable.Ports, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return portable.Ports{}, fmt.Errorf("portable mode: %w", err)
	}
	_, fwd, err := net.SplitHostPort(cfg.Listener.ForwardProxyAddr)
	base, aerr := strconv.Atoi(fwd)
	if err != nil || aerr != nil {
		return portable.Ports{}, fmt.Errorf("portable mode: %s: listener.forward_proxy_addr %q is "+
			"not a host:port", path, cfg.Listener.ForwardProxyAddr)
	}
	// LOOPBACK, BY ADDRESS AND BY THE SWITCH. The descriptor advertises 127.0.0.1 for every
	// listener, so a forward host of 127.0.0.2 would send every client somewhere the proxy
	// is not, and 0.0.0.0 or ":port" would put it on every interface -- for a mode whose
	// listing says "loopback only". bind_loopback_only is the generated config's second
	// guard, covering a listener a later version adds; turning it off is refused too.
	if !cfg.Listener.BindLoopbackOnly {
		return portable.Ports{}, fmt.Errorf("portable mode: %s: listener.bind_loopback_only is "+
			"off. Portable mode binds loopback only; set it back to true, or delete %s to "+
			"regenerate it", path, path)
	}
	want := portable.PortsFrom(base)
	for _, c := range []struct{ key, got, want string }{
		{"listener.forward_proxy_addr", cfg.Listener.ForwardProxyAddr, portable.Addr(want.Forward)},
		{"listener.session_api_addr", cfg.Listener.SessionAPIAddr, portable.Addr(want.SessionAPI)},
		{"stats.address", cfg.Stats.StatsAddress, portable.Addr(want.Stats)},
		{"listener.health_addr", cfg.Listener.HealthAddr, portable.Addr(want.Health)},
		{"listener.transparent_proxy_addr", cfg.Listener.TransparentProxyAddr, portable.Addr(want.Transparent)},
	} {
		if c.got != c.want {
			return portable.Ports{}, fmt.Errorf("portable mode: %s: %s is %q, but with "+
				"forward_proxy_addr on port %d it must be %q. Portable mode binds loopback only and "+
				"records one block of five consecutive ports, which is how `exec`, `env` and "+
				"`observe` find this proxy; to move the block, delete %s and start with "+
				"--portable-port-base",
				path, c.key, c.got, base, c.want, path)
		}
	}
	return want, nil
}

// portableContextGuruAvailable reports whether this build registered context-guru, so the
// generated config names it only when the binary can load it.
//
// A config naming an unregistered plugin is REJECTED AT BOOT ("a build with no -tags
// registers no plugins and will reject any config that names one"), so this cannot be a
// constant: the release `cortex` carries context-guru and a plain `go build ./cmd/cortex`
// carries nothing.
func portableContextGuruAvailable() bool {
	return portablePluginRegistered(portable.ContextGuruPlugin)
}

// portablePluginRegistered reports whether this build registered the named plugin. The
// generated config names a plugin only when this says yes, for the reason above.
func portablePluginRegistered(name string) bool {
	for _, n := range plugins.RegisteredPlugins() {
		if n == name {
			return true
		}
	}
	return false
}

// bridgeCASource is the TLS bridge's signing CA: the one built into the binary in
// portable mode, and tlsbridge.EnsureFileSource's otherwise, unchanged.
func bridgeCASource(caDir string, generate bool) (tlsbridge.CASource, bool, error) {
	if !portableMode {
		return tlsbridge.EnsureFileSource(caDir, generate)
	}
	src, err := portableCASource(caDir, time.Now())
	return src, false, err
}

// portableCASource is the CA built into the binary (core/portable/embedca), and writes
// its CERTIFICATE as ca.crt in caDir. #2377.
//
// One fixed CA, identical in every copy of the binary, is what lets an agent in another
// directory, or in a sandbox that cannot read this directory, trust this Cortex with no
// file of its own: the client has the same certificate built in, and `cortex --portable
// exec` hands its child a temporary copy of it. A CA generated per directory, as before,
// can only be trusted by reading that directory.
//
// The key is public by construction (embedca's package doc gives the four bounds) and
// never written: the signing key is in this process's memory only. ca.crt is written for
// the clients that CAN read this directory, and because tlsbridge.EnsureTrustBundle
// builds bundle.crt from it. A tls.key an earlier release generated here is left alone
// and no longer used; `cortex --portable rm` removes it with the rest.
func portableCASource(caDir string, now time.Time) (tlsbridge.CASource, error) {
	if err := embedca.CheckValid(now); err != nil {
		return nil, err
	}
	src, err := embedca.Source()
	if err != nil {
		return nil, err
	}
	certPath := filepath.Join(caDir, "ca.crt")
	if old, rerr := os.ReadFile(certPath); rerr == nil && bytes.Equal(old, src.CACertPEM()) { //nolint:gosec // our own ca_dir
		return src, nil
	} else if rerr == nil {
		// An earlier release generated a CA for this directory. An agent started
		// against that one still trusts it, and only it.
		slog.Warn("portable mode: this directory's CA is now the one built into cortex; "+
			"restart any agent started against the CA it had before", "ca_dir", caDir)
	}
	if err := os.MkdirAll(caDir, 0o700); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(certPath, src.CACertPEM()); err != nil {
		return nil, err
	}
	// 0644: a public certificate, which is what clients are handed to trust.
	if err := os.Chmod(certPath, 0o644); err != nil { //nolint:gosec // public certificate
		return nil, err
	}
	return src, nil
}

// portableSessionAPIOptions are the session API's options for a portable proxy: the content
// export reads its lists (redact-names.txt and the rest) from the portable directory, not from
// ~/.cortex, so a portable run reads nothing of an install's (#2474). None when portable mode
// is off: an installed or in-cluster proxy keeps the default, ~/.cortex.
func portableSessionAPIOptions(on bool, p portable.Paths) []sessionapi.Option {
	if !on || p.Dir == "" {
		return nil
	}
	return []sessionapi.Option{sessionapi.WithExportListDir(p.Dir)}
}

// portableConfigExists reports whether path names something, a config or anything else: only
// "not there at all" lets a copied directory write a fresh config.
func portableConfigExists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, os.ErrNotExist)
}
