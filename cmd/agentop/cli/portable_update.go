package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/updatestatus"
	"github.com/rossoctl/cortex/core/portable"
)

// Portable mode's self-update. A portable binary has no package manager behind it, so it
// has to be able to offer its own replacement -- otherwise "download and run" becomes
// "download, run, and remember to come back for a newer one".
//
// IT LIVES HERE, in cli, rather than in cmd/cortex, because everything it needs already
// does: stageRelease downloads checksums.txt, verifies each tarball's SHA-256 and
// extracts under a path-traversal rule, latestRelease reads the Latest redirect, and
// updatestatus owns the version ordering. cmd/cortex imports this package already. The
// alternative was a second copy of the download-and-verify code, which is the mistake the
// prototype made in reverse (a whole second binary) and paid for.
//
// WHAT IT DELIBERATELY DOES NOT REUSE is installRelease, the ordinary update path: that
// pipes install.sh to sh, which writes ~/.local/bin, edits a shell profile and installs a
// service. Every one of those is a thing portable mode exists not to do.

// The two windows, and they are easy to confuse.
const (
	// portableCheckEvery is how often to LOOK. Not 24 hours: a daily user starting work
	// a little later each day skips a day every time, so a sub-daily window is what
	// actually gives "about once a day".
	portableCheckEvery = 20 * time.Hour
	// portableReleaseWait is how old a release must be before it is OFFERED, so nothing
	// takes a release in the window where it might still be withdrawn. The same number
	// and the same reason as cortex's own update.wait.
	portableReleaseWait = 6 * time.Hour
)

// portableUpdateExitAvailable is `update --check`'s exit code when a newer release
// exists, so a script can branch on the code rather than parse the output.
const portableUpdateExitAvailable = 10

// portableNow is time.Now, a var so the window tests do not sleep.
var portableNow = time.Now

// portableReleaseTime answers when tag became COMPLETE -- the upload time of its
// checksums.txt, not the tag's creation time, because the tarballs land one at a time and
// checksums.txt is written over all of them.
//
// ok is false when the publication time cannot be established. AN UNKNOWN TIME IS NOT
// "OLD ENOUGH": that reading turns a missing header into an instant offer of a release
// minutes old, which is the one thing the 6-hour window exists to prevent.
var portableReleaseTime = func(ctx context.Context, tag string) (time.Time, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead,
		releaseDownloadBase+tag+"/checksums.txt", nil)
	if err != nil {
		return time.Time{}, false
	}
	resp, err := releaseClient.Do(req)
	if err != nil {
		return time.Time{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, false
	}
	t, err := http.ParseTime(resp.Header.Get("Last-Modified"))
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// portableLatestRelease is latestRelease, a var so a test can serve one.
var portableLatestRelease = latestRelease

// PortableUpdateCheck is the daily offer, run between setup and serve.
//
// It returns replaced=true only when it has already exec'd... which it cannot, because
// syscall.Exec does not return on success. So replaced is reachable only on Windows,
// where the swap needs a restart the caller performs; see portableReplaceSelf.
//
// THREE ORDERINGS IN HERE ARE LOAD-BEARING, each paid for in the prototype:
//
//  1. THE STAMP IS WRITTEN BEFORE THE NETWORK REQUEST, not after a successful one. The
//     install re-executes this binary, so the new process runs this same check; a stamp
//     written only on success would be absent there and a DECLINED update would loop --
//     offer, decline, restart, offer. It also stops a machine with no network from making
//     the request on every start.
//  2. IT NEVER INSTALLS UNATTENDED. --yes approves the DIRECTORY LISTING; a CI job that
//     agreed to a directory did not agree to have its executable replaced. An unattended
//     run prints one line and installs nothing. (The prototype names "--yes answers two
//     different questions" as a known wart; here they are two questions.)
//  3. IT RUNS BEFORE ANY PORT IS BOUND, so an accepted update is a plain syscall.Exec
//     with nothing to unwind.
func PortableUpdateCheck(stdout io.Writer, stdin io.Reader, p portable.Paths, unattended bool) (exit int, done bool) {
	if !portableStampIsDue(p.Stamp) {
		return 0, false
	}
	if portableInstalledBinary(portableSelfPath()) != "" {
		// An installed cortex run with --portable: `cortex update` updates that binary,
		// so the offer is not this mode's to make, and saying why on every start would be
		// a paragraph about an update nobody asked for. Nothing to say, and no stamp.
		return 0, false
	}
	if why := portableUpdateRefusal(); why != "" {
		// No offer at all: accepting it would do the harm the refusal describes. Stamped,
		// so it is said once per check window rather than on every start.
		portableWriteStamp(p.Stamp)
		_, _ = fmt.Fprintf(stdout, "Update check skipped: %s\n", why)
		return 0, false
	}
	// (1) BEFORE the request.
	portableWriteStamp(p.Stamp)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tag, why := portableOfferableRelease(ctx, version)
	if tag == "" {
		if why != "" {
			// Not a warning: "no newer release" is the ordinary answer, and a run that
			// says nothing about it looks like a run that did not check.
			_, _ = fmt.Fprintf(stdout, "Update check: %s\n", why)
		}
		return 0, false
	}
	if unattended {
		// (2)
		_, _ = fmt.Fprintf(stdout, portableSpellf("A newer Cortex release is available: %s (this is %s). "+
			"Not installed: this run is unattended. Run `cortex --portable update` to install it.\n"),
			tag, displayVersion())
		return 0, false
	}
	_, _ = fmt.Fprintf(stdout, "\nA newer Cortex release is available: %s (this is %s).\n"+
		"Installing it replaces this binary at %s, keeping the old one beside it.\n",
		tag, displayVersion(), portableSelfPath())
	ok, asked := portableAsk(stdout, stdin, "Install it now? [y/N] ")
	if !asked || !ok {
		_, _ = fmt.Fprintf(stdout, "Not installed. Starting %s.\n\n", displayVersion())
		return 0, false
	}
	// Resolved BEFORE the install. The install renames the running executable to
	// <self>-old, and on Linux os.Executable reads /proc/self/exe, which follows the
	// rename: resolved afterwards, the restart would exec the PREVIOUS version.
	self := portableSelfPath()
	if err := portableInstall(ctx, stdout, p, tag); err != nil {
		// A failed update must not stop a run that was going to work. The user asked to
		// try; it did not work; the proxy they asked for still starts.
		_, _ = fmt.Fprintf(stdout, "Update failed, continuing with %s: %v\n\n", displayVersion(), err)
		return 0, false
	}
	return portableRestartSelf(stdout, self)
}

// portableStampIsDue reports whether it is time to look again. A missing or unreadable
// stamp means yes: a first run should check.
func portableStampIsDue(path string) bool {
	b, err := os.ReadFile(path) //nolint:gosec // a path this process derived from $PWD
	if err != nil {
		return true
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	if err != nil {
		return true
	}
	return portableNow().Sub(t) >= portableCheckEvery
}

// portableWriteStamp records that a check happened. A failure is ignored on purpose: a
// read-only directory must not stop the proxy from starting, and the only cost is one
// extra request on the next start.
func portableWriteStamp(path string) {
	_ = os.WriteFile(path, []byte(portableNow().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// portableNoReleaseList is portableOfferableRelease's answer when it could not look at
// all, which `update --check` reports as a failure rather than as "current".
const portableNoReleaseList = "could not reach the release list; keeping this build"

// portableOfferableRelease is the newest release worth offering over self, or "" and the
// reason there is none.
func portableOfferableRelease(ctx context.Context, self string) (tag, why string) {
	return portableOfferable(ctx, self, true)
}

// portableOfferable is portableOfferableRelease, with the advice to run `update --to` left
// out of the reason when advise is false: through a link that command is refused, and
// `update --check` must not recommend it two lines after saying so.
func portableOfferable(ctx context.Context, self string, advise bool) (tag, why string) {
	latest := portableLatestRelease()
	if latest == "" {
		return "", portableNoReleaseList
	}
	if !updatestatus.IsRelease(self) {
		// A dev build, or a main-channel build, can be AHEAD of every release. Offering
		// to replace it with an older one is a downgrade dressed as an update.
		why := fmt.Sprintf("this is %s, not a release build, so it can be newer than %s",
			displayVersion(), latest)
		if advise {
			why += fmt.Sprintf(portableSpellf("; run `cortex --portable update --to %s` to install that one deliberately"), latest)
		}
		return "", why
	}
	if !updatestatus.Newer(latest, self) {
		return "", fmt.Sprintf("%s is the newest release", self)
	}
	t, ok := portableReleaseTime(ctx, latest)
	if !ok {
		return "", fmt.Sprintf("%s exists but its publication time could not be established, so "+
			"it is not offered yet (a release is offered once it is %s old, in case it is withdrawn)",
			latest, portableReleaseWait)
	}
	if age := portableNow().Sub(t); age < portableReleaseWait {
		return "", fmt.Sprintf("%s was published %s ago; it is offered once it is %s old, in case "+
			"it is withdrawn", latest, age.Round(time.Minute), portableReleaseWait)
	}
	return latest, ""
}

// portableUpdateRefusal is why this binary must not update itself, or "".
//
// A binary RUN AS cortex-portable but resolving to something else is a LINK. The update
// replaces what the link resolves to and keeps it as <target>-old, and neither carries the
// portable name: the "-old" rollback the update names would be an ordinary cortex, whose
// exec, viewer and update all act on an install. And a link to an INSTALLED cortex
// (ln -s "$(command -v cortex)" ~/bin/cortex-portable) would replace the installed binary
// under its running service. A copy has neither problem, so that is what this asks for.
//
// AN INSTALLED cortex is refused too, whatever it is called. `cortex --portable` from the
// cortex on PATH -- the README's own spelling once cortex is installed -- resolves to the
// binary the install's service runs. The update would replace it without install.sh,
// leave the service running the old one from memory, and write <install>-old outside the
// portable directory. The install's binary is the one the service resolves
// (resolveServicePaths): the cortex on PATH, else ~/.local/bin/cortex. A downloaded
// cortex that is on neither, the README's first example, updates as before.
func portableUpdateRefusal() string {
	self := portableSelfPath()
	if install := portableInstalledBinary(self); install != "" {
		return fmt.Sprintf("%s is the installed cortex (%s), the binary an install's service "+
			"runs: an update here would replace it outside the portable directory, leave %s-old "+
			"beside it, and leave a running service on the old binary. Run `%s` to "+
			"update the install, or use a separate copy for portable mode (%s) and update that",
			self, install, self, portableInstallUpdateCommand(), "cp "+portable.ShellWord(self)+" cortex-portable")
	}
	if !portable.IsPortableExecutable(os.Args[0]) {
		return ""
	}
	if portable.IsPortableExecutable(self) {
		return ""
	}
	link, found := portableInvokedPath(os.Args[0])
	if !found {
		// No path for the link that is known to be the one that ran, so no `rm`: a guess
		// could name a different file of that name, and the advice would delete it.
		return fmt.Sprintf("%s is a link to %s, and an update replaces the link's target: it would "+
			"leave %s-old, which is not a portable binary, and if %s is an installed cortex it would "+
			"replace that one. Use a copy instead of a link: remove the %s link you ran, copy %s "+
			"in its place, and update the copy",
			os.Args[0], self, self, self, filepath.Base(os.Args[0]), self)
	}
	return fmt.Sprintf("%s is a link to %s, and an update replaces the link's target: it would "+
		"leave %s-old, which is not a portable binary, and if %s is an installed cortex it would "+
		"replace that one. Use a copy instead of a link (%s), and update the copy",
		link, self, self, self, portableLinkToCopy(link, self))
}

// portableInstallUpdateCommand is the command that updates the install. With the
// environment turning portable mode on (CORTEX_PORTABLE=true), a bare `cortex update`
// would be a portable update again and reach this same refusal; --portable=false wins
// over the variable.
func portableInstallUpdateCommand() string {
	v, set := os.LookupEnv(portable.EnvVar)
	if r, err := portable.Resolve(false, false, v, set); err != nil || r.On {
		return "cortex --" + portable.FlagName + "=false update"
	}
	return "cortex update"
}

// portableInstalledBinary says why self is the installed cortex -- "the cortex on your
// PATH", or "where install.sh puts it" for ~/.local/bin/cortex -- or "" when it is
// neither. A description rather than the path: the refusal already prints self, and the
// path would repeat it. Compared with os.SameFile, so a link on PATH to self, or a
// different spelling of the same path, is still the same file.
func portableInstalledBinary(self string) string {
	fi, err := os.Stat(self)
	if err != nil {
		return ""
	}
	if found, lerr := exec.LookPath(proxyBinary); lerr == nil {
		if ofi, serr := os.Stat(found); serr == nil && os.SameFile(fi, ofi) {
			return "the cortex on your PATH"
		}
	}
	if home, herr := os.UserHomeDir(); herr == nil {
		for _, name := range []string{proxyBinary, proxyBinary + ".exe"} {
			at := filepath.Join(home, ".local", "bin", name)
			if ofi, serr := os.Stat(at); serr == nil && os.SameFile(fi, ofi) {
				return "where install.sh puts it"
			}
		}
	}
	return ""
}

// portableInvokedPath is the absolute path of the file argv0 names -- the LINK itself,
// not what it resolves to -- and whether it is known. A bare name (`cortex-portable`) is
// looked up in PATH: the advice built from it runs `rm`, and a relative name would act on
// a file of that name in the current directory instead.
//
// A RELATIVE PATH entry (PATH=bin) is still the file that ran: LookPath returns it with
// exec.ErrDot, which is a refusal to RUN a binary found through the current directory,
// not a doubt about where it is. It is made absolute like any other. When the lookup
// finds nothing, the path is not known, and the caller prints no command that deletes.
func portableInvokedPath(argv0 string) (string, bool) {
	p := argv0
	if !strings.ContainsRune(argv0, filepath.Separator) && !strings.ContainsRune(argv0, '/') {
		found, err := exec.LookPath(argv0)
		if found == "" || (err != nil && !errors.Is(err, exec.ErrDot)) {
			return argv0, false
		}
		p = found
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p, false
	}
	return abs, true
}

// portableLinkToCopy is the command that turns the link at link into a copy of target.
//
// The link is REMOVED FIRST. cp writes through a symlink to its target, so `cp target
// link` onto an existing link copies the file onto itself ("are identical (not copied)")
// and leaves the link in place.
func portableLinkToCopy(link, target string) string {
	return "rm " + portable.ShellWord(link) + " && cp " + portable.ShellWord(target) + " " +
		portable.ShellWord(link)
}

// portableSelfPath is this executable, resolved. The binary is usually NOT on PATH in
// portable mode -- it was downloaded into a directory -- so every path printed and every
// path written is absolute.
func portableSelfPath() string { return portableSelfPathFn() }

// portableSelfPathFn is portableSelfPath's implementation, a var so the swap tests can
// point it at a stand-in: replacing the running test binary would replace the thing
// reporting the result.
var portableSelfPathFn = func() string {
	exe, err := os.Executable()
	if err != nil {
		return "the running binary"
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		return resolved
	}
	return exe
}

// portableInstall downloads tag, verifies it, and replaces this executable with it.
//
// The stage is INSIDE the portable directory, not os.TempDir(): a download into the
// system temp area is a write outside the one directory portable mode promised to write.
// It is removed whether the install succeeds or fails, so the directory still holds
// exactly what the approval listing named.
//
// THE PROVENANCE CHECK IS THE SAME ONE `cortex update` RUNS, and fails closed the same
// way. A SHA-256 match against checksums.txt proves the download is intact, not who built
// it: anyone who can upload a release asset can replace both files. provenanceTUFOptions
// keeps the check's trusted-root cache off disk in portable mode.
func portableInstall(ctx context.Context, stdout io.Writer, p portable.Paths, tag string) error {
	if !releaseTag.MatchString(tag) {
		return fmt.Errorf("%q is not a release tag (want vX.Y.Z, such as v0.10.4)", tag)
	}
	name := proxyBinary + "_" + tag + "_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	_, _ = fmt.Fprintf(stdout, "Downloading %s, checking its SHA-256 against checksums.txt and "+
		"its build provenance against the release workflow...\n", name)
	// Marked here, on the call, because this function is reached only in portable mode and
	// the package's portableReq is not set on every path that reaches it (see
	// withProvenanceInMemory).
	pctx := withProvenanceInMemory(ctx)
	check := func(n string, d []byte) error { return provenanceCheckFn(pctx, n, d, tag) }
	stage, _, err := stageRelease(ctx, tag, []string{name}, p.Dir, check)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	return portableReplaceSelf(stdout, filepath.Join(stage, proxyBinary))
}

// portableReplaceSelf puts newBin where this executable is, keeping the old one as
// <self>-old.
//
// os.Rename, not a copy: a rename within one filesystem is atomic, so there is no moment
// at which the path holds half a binary. The staging directory is inside the portable
// directory, which is inside the working directory, so the two are on the same filesystem
// by construction -- which is a second reason not to stage in os.TempDir(), where they
// routinely are not.
//
// The old binary is KEPT rather than deleted: it is the only way back if the new one does
// not start, and on a portable install there is no package manager to reinstall from.
func portableReplaceSelf(stdout io.Writer, newBin string) error {
	self := portableSelfPath()
	if !filepath.IsAbs(self) {
		return errors.New("cannot locate the running binary to replace")
	}
	old := self + "-old"
	// Removed first: a rename onto an existing file is fine, but a <self>-old left from a
	// previous update is a file whose mode and owner we did not set.
	_ = os.Remove(old)
	if err := os.Rename(self, old); err != nil {
		return fmt.Errorf("moving %s aside: %w", self, err)
	}
	if err := os.Rename(newBin, self); err != nil {
		// Put it back. A failure here leaves no cortex at all, which is worse than a
		// failed update.
		if rerr := os.Rename(old, self); rerr != nil {
			return fmt.Errorf("installing %s failed (%v) AND restoring %s failed (%v); the previous "+
				"binary is at %s", self, err, self, rerr, old)
		}
		return fmt.Errorf("installing %s: %w", self, err)
	}
	if err := os.Chmod(self, 0o755); err != nil { //nolint:gosec // an executable
		return fmt.Errorf("making %s executable: %w", self, err)
	}
	_, _ = fmt.Fprintf(stdout, "Installed. The previous binary is at %s.\n", old)
	return nil
}

// portableRestartSelf replaces this process with the new binary, same arguments.
//
// syscall.Exec, so there is ONE PID throughout: the terminal, the signals and the shell's
// job all carry over, and the user's Ctrl-C still reaches the thing they started. It does
// not return on success.
//
// Windows has no exec, so there the caller is told to restart and this returns an exit
// code instead. Said rather than silently skipped: a Windows user who was told "restarting"
// and got nothing would reasonably conclude the update failed.
//
// self is the path the new binary was installed at, resolved before the install renamed
// the running one aside.
func portableRestartSelf(stdout io.Writer, self string) (int, bool) {
	if runtime.GOOS == "windows" {
		_, _ = fmt.Fprintf(stdout, "Installed. Run %s again to start the new version.\n", self)
		return 0, true
	}
	_, _ = fmt.Fprintf(stdout, "Restarting %s...\n\n", self)
	err := portableExecFn(self, os.Args, os.Environ())
	// Only reachable on failure.
	_, _ = fmt.Fprintf(stdout, "The new binary was installed but could not be started: %v\n"+
		"Run %s again.\n", err, self)
	return 1, true
}

// portableExecFn is syscall.Exec, a var so a test can see what would be exec'd without
// replacing the test binary.
var portableExecFn = func(path string, argv, env []string) error {
	return syscall.Exec(path, argv, env) //nolint:gosec // our own path, our own argv
}

// portableAsk puts a question and OBSERVES WHETHER AN ANSWER ARRIVED, rather than
// detecting a terminal: os.Stdin.Stat() cannot tell a terminal from /dev/null, since both
// are character devices, so a ModeCharDevice test says yes to `cortex --portable
// < /dev/null` and prints the prompt to nobody.
//
// It READS ONE LINE AND NOTHING MORE when given a *bufio.Reader, which is how one run
// asks twice (create the directory, then install an update) from one piped stdin: a
// bufio.Scanner per question reads ahead a whole buffer, so on a pipe the first question
// swallowed the second answer and `printf 'y\ny\n' | cortex --portable` saw EOF at the
// update prompt. A terminal hides that, because each read there returns one line.
func portableAsk(stdout io.Writer, stdin io.Reader, prompt string) (ok, asked bool) {
	_, _ = fmt.Fprint(stdout, prompt)
	r, shared := stdin.(*bufio.Reader)
	if !shared {
		r = bufio.NewReader(stdin)
	}
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		_, _ = fmt.Fprintln(stdout)
		return false, false
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes", true
}

// PortableAsk is portableAsk for cmd/cortex, so the approval question and the update
// offer read one stdin the same way. Pass the same *bufio.Reader to every question in a
// run.
func PortableAsk(stdout io.Writer, stdin io.Reader, prompt string) (ok, asked bool) {
	return portableAsk(stdout, stdin, prompt)
}
