package cli

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/observe"
	"github.com/rossoctl/cortex/core/peerproc"
	"github.com/rossoctl/cortex/core/portable"
	"github.com/rossoctl/cortex/core/portable/embedca"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// The CA files exec hands a child are paths the RUNNING proxy reported, in its own
// tls_bridge.ca_dir. A child that cannot open them trusts nothing the bridge signs, and
// that is the normal case for an agent in a sandbox confined to one directory: the
// proxy's ca_dir is outside it. macOS seatbelt answers "Operation not permitted", and
// Claude Code then fails its first handshake, the bridge stops reading it
// (program-refused) and Cortex records nothing, silently (#2377).
//
// Every way of trusting a CA names a FILE, but nothing says it has to be the proxy's.
// So execTrust checks each path from here, and for one it cannot read it finds the
// certificate another way:
//
//  1. The CA built into this binary (core/portable/embedca), when the proxy's
//     fingerprint (observe.TLSBridgeCAFingerprintPath) says it is the one in force: a
//     portable Cortex signs with it.
//  2. Otherwise the certificate itself, from the proxy (observe.TLSBridgeCAPath),
//     checked against that fingerprint.
//
// Neither asks: the child sends all its traffic through that proxy, so trusting the CA
// the proxy signs with adds no trust the child was not already giving it. What it does
// check is that the proxy is this user's (execProxyOwned): on a machine with other
// users, loopback is shared, and whoever binds the port first could answer.
//
// The copies are files a child or a shell can read: a private per-user directory under
// $TMPDIR, or, where that cannot be written (a sandbox confined to one directory),
// dotfiles in the working directory, the one place both exec and the child can reach.
// A copy for a command is deleted when the child exits. --print and `cortex --portable
// env` take the same sources in the same order, so a shell and a child are never told
// different things; their copies are kept, for a shell keeps the paths, and are named
// after their content so the next env reuses them (execTrustFiles.keep). Paths that can
// be read are left exactly as they are: the normal case writes nothing.

// execTrustOptions are what execTrust needs besides the environment.
type execTrustOptions struct {
	statsURL string
	// keep is --print and env: the paths outlive this process (execTrustFiles.keep).
	keep bool
}

// unreadable is why path cannot be opened for reading from this process, or nil.
// Opened, not stat'd: a sandbox can let a stat through and refuse the open, and the
// open is what the child will do.
func unreadable(path string) error {
	f, err := os.Open(path) //nolint:gosec // a path the running proxy reported, checked not trusted
	if err != nil {
		return err
	}
	_ = f.Close()
	return nil
}

// execTrustFiles are the copies a child or a shell was given.
type execTrustFiles struct {
	paths []string
	// keep is --print and env: the paths are for a shell to keep, so the copies are
	// not removed, and are named after their content so the next env reuses them.
	keep bool
}

// who is who the copies are for, and until, how long they last, for the notes.
func (f *execTrustFiles) who() string {
	if f.keep {
		return "the shell"
	}
	return "the child"
}

func (f *execTrustFiles) until() string {
	if f.keep {
		return "kept for the shell (run env again if the system removes it)"
	}
	return "deleted when it exits"
}

func (f *execTrustFiles) cleanup() {
	if f == nil || f.keep {
		return
	}
	for _, p := range f.paths {
		_ = os.Remove(p)
	}
}

// execTrustDirs are where the copies may go, in order: a private directory of this
// user's under $TMPDIR, which is created if it is missing, else the working directory,
// as dotfiles, when that cannot be written (a sandbox that denies $TMPDIR). A var so a
// test can point it at directories it watches.
var execTrustDirs = func() []execTrustDir {
	return []execTrustDir{
		{dir: filepath.Join(os.TempDir(), "cortex-"+strconv.Itoa(os.Getuid())), private: true, createParent: true},
		{dir: ".", prefix: "."},
	}
}

// execTrustDir is one place a copy may go.
type execTrustDir struct {
	dir string
	// private: the directory is made 0700 and must be this user's own, not a symlink,
	// and writable by nobody else -- in a shared $TMPDIR another user could otherwise
	// create it first, or plant the names inside it.
	private bool
	// prefix goes before a copy's name: "." in the working directory.
	prefix string
	// createParent: a missing parent ($TMPDIR) is created, 0700. A sandbox profile often
	// points TMPDIR at a directory of its own that nothing has made yet (nono's
	// "TMPDIR": "$WORKDIR/.tmp"), and the copies then went to the working directory as
	// dotfiles, beside the user's files. A parent that exists is left as it is: its mode
	// is not this code's to change, and the private directory inside it is checked anyway.
	createParent bool
}

// ready makes d usable for copies, or says why it is not.
func (d execTrustDir) ready() error {
	if !d.private {
		return nil
	}
	if d.createParent {
		if err := os.MkdirAll(filepath.Dir(d.dir), 0o700); err != nil {
			return err
		}
	}
	if err := os.Mkdir(d.dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := os.Lstat(d.dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is not a directory", d.dir)
	}
	if !ownedByMe(fi) || fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is not a private directory of this user's", d.dir)
	}
	return nil
}

// write puts data in a new file named pattern ("*" replaced) in the first usable
// directory, and returns its absolute path.
//
// A copy for a command gets a random name, created exclusively (os.CreateTemp), so
// nothing at that path existed before. A kept copy is named after the SHA-256 of its
// content, and an existing one is reused only when it is a regular file of this user's
// holding exactly that content; otherwise a new file is written beside it and renamed
// over the name. Rename replaces whatever was there, a symlink included, without
// following it, so a planted link cannot redirect the write.
func (f *execTrustFiles) write(pattern string, data []byte) (string, error) {
	var errs []error
	for _, d := range execTrustDirs() {
		if err := d.ready(); err != nil {
			errs = append(errs, err)
			continue
		}
		p, err := f.writeIn(d, d.prefix+pattern, data)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if abs, aerr := filepath.Abs(p); aerr == nil {
			p = abs
		}
		return p, nil
	}
	return "", fmt.Errorf("no directory to write a copy into: %w", errors.Join(errs...))
}

func (f *execTrustFiles) writeIn(d execTrustDir, pattern string, data []byte) (string, error) {
	if !f.keep {
		t, err := os.CreateTemp(d.dir, pattern)
		if err != nil {
			return "", err
		}
		f.paths = append(f.paths, t.Name()) // before the write, so a failed one is removed too
		_, werr := t.Write(data)
		if cerr := t.Close(); werr == nil {
			werr = cerr
		}
		return t.Name(), werr
	}
	sum := sha256.Sum256(data)
	name := filepath.Join(d.dir, strings.Replace(pattern, "*", hex.EncodeToString(sum[:8]), 1))
	if fi, err := os.Lstat(name); err == nil && fi.Mode().IsRegular() && ownedByMe(fi) {
		if old, rerr := os.ReadFile(name); rerr == nil && bytes.Equal(old, data) { //nolint:gosec // checked: our own regular file
			return name, nil
		}
	}
	t, err := os.CreateTemp(d.dir, ".cortex-tmp-*")
	if err != nil {
		return "", err
	}
	tmp := t.Name()
	_, werr := t.Write(data)
	if werr == nil {
		werr = t.Sync()
	}
	if cerr := t.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		// 0644, like ca.crt: public trust material.
		werr = os.Chmod(tmp, 0o644) //nolint:gosec // a public certificate
	}
	if werr == nil {
		werr = os.Rename(tmp, name)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return "", werr
	}
	return name, nil
}

// statsGet reads one small document from the running proxy's stats server.
func statsGet(statsURL, path string, limit int64) ([]byte, int, error) {
	u, err := url.Parse(statsURL)
	if err != nil || u.Host == "" {
		return nil, 0, fmt.Errorf("%q is not a URL", statsURL)
	}
	full := u.JoinPath(path).String()
	c := &http.Client{Timeout: runningConfigTimeout}
	resp, err := c.Get(full) //nolint:noctx // bounded by Timeout
	if err != nil {
		return nil, 0, fmt.Errorf("reading %s: %w", full, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, 0, fmt.Errorf("reading %s: %w", full, err)
	}
	return body, resp.StatusCode, nil
}

// errNoFingerprint is a proxy that publishes no CA fingerprint: one older than #2377,
// which answers the path with its index page. Kept apart from a fingerprint that could
// not be read, so a timeout is never mistaken for an old proxy.
var errNoFingerprint = errors.New("publishes no CA fingerprint (it may predate that; update it)")

// bridgeCAFingerprint is the running proxy's CA fingerprint; errNoFingerprint when it
// publishes none, and any other error when it could not be read.
func bridgeCAFingerprint(statsURL string) (string, error) {
	body, code, err := statsGet(statsURL, observe.TLSBridgeCAFingerprintPath, 256)
	if err != nil {
		return "", err
	}
	if code == http.StatusNotFound {
		return "", errNoFingerprint
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("answered %d for %s", code, observe.TLSBridgeCAFingerprintPath)
	}
	fp := strings.TrimSpace(string(body))
	if len(fp) != 64 || strings.Trim(fp, "0123456789abcdef") != "" {
		return "", errNoFingerprint
	}
	return fp, nil
}

// fetchBridgeCA reads the TLS bridge's CA certificate from the running proxy, and checks
// it against wantFP before it is trusted.
func fetchBridgeCA(statsURL, wantFP string) ([]byte, error) {
	body, code, err := statsGet(statsURL, observe.TLSBridgeCAPath, 1<<16)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK || !isCertificatePEM(body) {
		return nil, &fetchedCAError{
			reason: "did not return a CA certificate (it may predate that; update it)",
			code:   code, body: body, cert: firstCertificate(body), wantFP: wantFP,
		}
	}
	if got := observe.CAFingerprint(body); got != wantFP {
		return nil, &fetchedCAError{
			reason: "returned a CA that does not match the fingerprint it publishes",
			code:   code, body: body, cert: firstCertificate(body), gotFP: got, wantFP: wantFP,
		}
	}
	return body, nil
}

// fetchedCAError is a CA the proxy answered with that exec will not trust, with what it
// answered, so the error can show it (#2463): a mismatch with the published fingerprint is
// either a proxy restarted between the two reads or something other than that Cortex on
// its port, and which one is told by the certificate's subject and creation time.
type fetchedCAError struct {
	reason string
	code   int
	body   []byte
	// cert is the first certificate in body, CA or not; nil when body holds none.
	cert          *x509.Certificate
	gotFP, wantFP string
}

// Error is the reason alone, worded to follow "the Cortex on <addr>".
func (e *fetchedCAError) Error() string { return e.reason }

// details are the lines that describe what the proxy returned.
func (e *fetchedCAError) details() []string {
	if e.cert == nil {
		start := strings.TrimSpace(string(e.body[:min(len(e.body), 40)]))
		var b strings.Builder
		for _, r := range start {
			if r < 0x20 || r > 0x7e {
				r = '.'
			}
			b.WriteRune(r)
		}
		return []string{fmt.Sprintf("HTTP %d, %d bytes that are not a certificate, starting %q", e.code, len(e.body), b.String())}
	}
	c := e.cert
	lines := []string{
		"Subject:  " + c.Subject.String(),
		"Issuer:   " + c.Issuer.String(),
		fmt.Sprintf("Created:  %s (%s ago)", c.NotBefore.UTC().Format(time.RFC3339), time.Since(c.NotBefore).Round(time.Minute)),
		"Expires:  " + c.NotAfter.UTC().Format(time.RFC3339),
		fmt.Sprintf("Is a CA:  %t", c.IsCA),
	}
	if e.gotFP != "" {
		lines = append(lines, "SHA-256:  "+e.gotFP, "Expected: "+e.wantFP+" (the fingerprint that Cortex publishes)")
	}
	return lines
}

// firstCertificate is the first certificate in b, or nil.
func firstCertificate(b []byte) *x509.Certificate {
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return c
}

// isCertificatePEM reports whether b holds one CA certificate and nothing else.
func isCertificatePEM(b []byte) bool {
	block, rest := pem.Decode(b)
	if block == nil || block.Type != "CERTIFICATE" {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !cert.IsCA {
		return false
	}
	return strings.TrimSpace(string(rest)) == ""
}

// execProxyOwned is why the proxy at statsURL must not be trusted for a CA, or nil: its
// stats port must be held by a process of this user's.
//
// Loopback is shared by every user of the machine, so a port alone proves nothing:
// another user could bind 47802 first and answer with the built-in fingerprint, whose
// key is public. peerproc names the listening process and procOwnedByMe compares its uid
// with this one's. Both are needed: on macOS any process can read any other's process
// info, so peerproc names another user's listener as readily as one's own. A listener
// that cannot be named is refused. Where lookups are not implemented (ErrUnsupported:
// Windows), the check cannot be made and is skipped. A var so a test can stand in for it.
var execProxyOwned = func(statsURL string) error {
	ap, err := statsListenAddr(statsURL)
	if err != nil {
		return err
	}
	r, err := peerproc.New()
	if errors.Is(err, peerproc.ErrUnsupported) {
		return nil
	}
	if err != nil {
		return err
	}
	proc, err := r.ListenerOwner(ap)
	if err != nil {
		return fmt.Errorf("the process listening on %s cannot be named from here, so it is not known "+
			"to be one of this user's", ap)
	}
	if !procOwnedByMe(proc.PID) {
		return fmt.Errorf("the process listening on %s (pid %d) is not one of this user's", ap, proc.PID)
	}
	return nil
}

// statsListenAddr is the loopback address and port statsURL names, which is where the
// proxy's stats server listens.
func statsListenAddr(statsURL string) (netip.AddrPort, error) {
	u, err := url.Parse(statsURL)
	if err != nil || u.Host == "" {
		return netip.AddrPort{}, fmt.Errorf("%q is not a URL", statsURL)
	}
	host := u.Hostname()
	if host == "localhost" {
		host = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() {
		return netip.AddrPort{}, fmt.Errorf("%s is not a loopback address of this machine", u.Host)
	}
	// ParseUint with bitSize 16: a port out of range is an error here, not a value that
	// wraps when it is narrowed to uint16.
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return netip.AddrPort{}, fmt.Errorf("%s names no valid port", u.Host)
	}
	return netip.AddrPortFrom(ip, uint16(port)), nil
}

// execProxyProcess is the process listening on statsURL's port, for naming it in an
// error, and false when it cannot be named. A var so a test can stand in for it.
var execProxyProcess = func(statsURL string) (peerproc.Proc, bool) {
	ap, err := statsListenAddr(statsURL)
	if err != nil {
		return peerproc.Proc{}, false
	}
	r, err := peerproc.New()
	if err != nil {
		return peerproc.Proc{}, false
	}
	proc, err := r.ListenerOwner(ap)
	return proc, err == nil
}

// statsHostPort is statsURL as host:port, for messages. No scheme and no trailing "/":
// a sandbox's stderr scanner read "http://127.0.0.1:47602/ publishes ..." as the path
// "/ publishes ..." and offered to grant it (#2463).
func statsHostPort(statsURL string) string {
	if u, err := url.Parse(statsURL); err == nil && u.Host != "" {
		return u.Host
	}
	return statsURL
}

// execCAError is the error for a child exec will not start because it has no CA the
// child can trust (#2463): which Cortex it used and why, what the CA is, why it could
// not be had, and only the fixes that apply. caPath and caErr are the CA file that could
// not be read; cause is why the CA could not be taken from the proxy instead.
func execCAError(caPath string, caErr error, statsURL string, cause error) error {
	addr := statsHostPort(statsURL)
	cortex := "the Cortex on " + addr
	if portableBorrowedInstall {
		cortex = "the installed Cortex on " + addr
	}
	proc, named := execProxyProcess(statsURL)
	if named {
		cortex += fmt.Sprintf(", pid %d", proc.PID)
		if proc.Exe != "" {
			cortex += " (" + proc.Exe + ")"
		}
	}
	var b strings.Builder
	b.WriteString("exec did not start the command: it has no CA the command can trust for this Cortex.\n")
	fmt.Fprintf(&b, "  Cortex:  %s\n", cortex)
	if portableBorrowedInstall {
		fmt.Fprintf(&b, "           (used because no portable Cortex answers on %s)\n",
			portable.Addr(portable.DefaultPorts().Stats))
	}
	b.WriteString("  CA:      the certificate this Cortex signs its TLS bridge with. The command must trust it,\n" +
		"           or every HTTPS request it sends through Cortex fails.\n")
	fmt.Fprintf(&b, "  Why not: %s cannot be read from here (%s), and the Cortex on %s %v.\n",
		caPath, plainErr(caErr), addr, cause)
	var fe *fetchedCAError
	if errors.As(cause, &fe) {
		b.WriteString("  It returned:\n")
		for _, l := range fe.details() {
			b.WriteString("           " + l + "\n")
		}
	}
	var fixes []string
	if portableBorrowedInstall {
		fixes = append(fixes, portableSpellf("Start the portable Cortex you meant to use: run `cortex --portable` in its directory."))
	}
	if errors.Is(cause, errNoFingerprint) {
		fixes = append(fixes, "Update that Cortex, so exec can fetch its CA: `cortex update`.")
	}
	if errors.Is(caErr, fs.ErrPermission) {
		fixes = append(fixes, "Let this process read "+caPath+" (in a sandbox profile, a read grant for that file).")
	}
	if portableBorrowedInstall {
		stop := "Stop that Cortex if you no longer use it: `cortex service stop` if it runs as a service, " +
			"else Ctrl-C in the terminal it runs in"
		if named {
			stop += fmt.Sprintf(", or `kill %d`", proc.PID)
		}
		fixes = append(fixes, stop+".")
	}
	if len(fixes) > 0 {
		b.WriteString("  Fix, any one of:\n")
		for _, f := range fixes {
			b.WriteString("    - " + f + "\n")
		}
	}
	return errors.New(strings.TrimRight(b.String(), "\n"))
}

// execTrust makes every CA path in inject one this process can read, for a child (or,
// with o.keep, for a shell).
//
// The returned files must be cleaned up once the child exits; notes are what the user is
// told about it, one line each. A CA that cannot be found is an error: the child would
// trust nothing the bridge signs, and Cortex would silently read none of its traffic.
func execTrust(inject map[string]string, o execTrustOptions) (*execTrustFiles, []string, error) {
	files := &execTrustFiles{keep: o.keep}
	caPath := inject[envCACerts]
	bundlePath := inject[envSSLCert]
	caErr := unreadable(caPath)
	var bundleErr error
	if bundlePath != "" {
		bundleErr = unreadable(bundlePath)
	}
	if caErr == nil && bundleErr == nil {
		return files, nil, nil
	}

	var notes []string
	var caPEM []byte
	if caErr == nil {
		b, err := os.ReadFile(caPath) //nolint:gosec // checked readable above
		if err != nil {
			caErr = err
		} else {
			caPEM = b
		}
	}
	switch {
	case caErr != nil && errors.Is(caErr, fs.ErrNotExist):
		// A CA that does not exist, as before #2377: NODE_EXTRA_CA_CERTS is additive, so
		// Node warns and keeps its own roots, and the command runs. A proxy that is
		// running has written its ca.crt, so this is a view of the filesystem that is not
		// the proxy's; only the built-in CA, in force, is taken for it.
		b, where, note, ok := execBuiltInCA(caPath, caErr, o, files)
		if !ok {
			return files, []string{fmt.Sprintf("%s does not exist yet — Cortex writes it on first start. "+
				"Until then only hosts the bridge terminates fail verification.", caPath)}, nil
		}
		caPEM, inject[envCACerts] = b, where
		notes = append(notes, note)
	case caErr != nil:
		b, where, note, err := execFindCA(caPath, caErr, o, files)
		if err != nil {
			files.cleanup()
			return nil, nil, err
		}
		caPEM, inject[envCACerts] = b, where
		notes = append(notes, note)
	}

	if bundlePath != "" && (bundleErr != nil || caErr != nil) {
		bundle, berr := tlsbridge.TrustBundle(caPEM)
		var tmp string
		if berr == nil {
			tmp, berr = files.write("cortex-bundle-*.crt", bundle)
		}
		if berr != nil {
			// Unset, not pointed at a file that is not there: those four REPLACE the trust
			// store, and a missing file makes curl, git and Python fail every request.
			for _, k := range bundleKeys {
				delete(inject, k)
			}
			notes = append(notes, fmt.Sprintf("%s cannot be read from here, and no bundle could be "+
				"built (%v); %s keeps its own trusted roots, so only hosts the bridge "+
				"terminates fail verification for curl, git and Python.", bundlePath, berr, files.who()))
		} else {
			for _, k := range bundleKeys {
				if _, ok := inject[k]; ok {
					inject[k] = tmp
				}
			}
			if caErr == nil {
				notes = append(notes, fmt.Sprintf("%s cannot be read from here (%s); %s gets one "+
					"built from the same CA and this machine's roots, %s.",
					bundlePath, plainErr(bundleErr), files.who(), files.until()))
			}
		}
	}
	return files, notes, nil
}

// execBuiltInCA is the CA built into this binary, copied for the child, when the proxy
// says it signs with it. ok is false otherwise, and when the proxy is not this user's.
func execBuiltInCA(caPath string, caErr error, o execTrustOptions, files *execTrustFiles) (pemBytes []byte, where, note string, ok bool) {
	fp, err := bridgeCAFingerprint(o.statsURL)
	builtIn, berr := embedca.CertPEM()
	if err != nil || berr != nil || observe.CAFingerprint(builtIn) != fp || execProxyOwned(o.statsURL) != nil {
		return nil, "", "", false
	}
	tmp, werr := files.write("cortex-ca-*.crt", builtIn)
	if werr != nil {
		return nil, "", "", false
	}
	return builtIn, tmp, fmt.Sprintf("%s cannot be read from here (%s); %s trusts the CA built into "+
		"cortex, which that Cortex uses, in %s, %s.", caPath, plainErr(caErr), files.who(), tmp, files.until()), true
}

// execFindCA is the CA for a child that cannot read caPath, and where the child is to
// read it: the built-in CA when it is the one in force, else the proxy's own, fetched.
// The fingerprint is read once, so the two cannot disagree across a proxy restart.
func execFindCA(caPath string, caErr error, o execTrustOptions, files *execTrustFiles) (pemBytes []byte, where, note string, err error) {
	why := fmt.Sprintf("%s cannot be read from here (%s)", caPath, plainErr(caErr))
	if oerr := execProxyOwned(o.statsURL); oerr != nil {
		return nil, "", "", fmt.Errorf("%s, and its CA is not taken from %s instead: %v.\n"+
			"  Only a Cortex of this user's is trusted for a CA", why, o.statsURL, oerr)
	}
	fp, ferr := bridgeCAFingerprint(o.statsURL)
	if ferr != nil {
		return nil, "", "", execCAError(caPath, caErr, o.statsURL, ferr)
	}
	if builtIn, berr := embedca.CertPEM(); berr == nil && observe.CAFingerprint(builtIn) == fp {
		tmp, werr := files.write("cortex-ca-*.crt", builtIn)
		if werr != nil {
			return nil, "", "", fmt.Errorf("%s, and %v", why, werr)
		}
		return builtIn, tmp, why + "; " + files.who() + " trusts the CA built into cortex, which that " +
			"Cortex uses, in " + tmp + ", " + files.until() + ".", nil
	}
	b, err := fetchBridgeCA(o.statsURL, fp)
	if err != nil {
		return nil, "", "", execCAError(caPath, caErr, o.statsURL, err)
	}
	tmp, werr := files.write("cortex-ca-*.crt", b)
	if werr != nil {
		return nil, "", "", fmt.Errorf("%s, and %v", why, werr)
	}
	return b, tmp, why + "; " + files.who() + " trusts the CA of that Cortex, read from it, in " + tmp +
		", " + files.until() + ".", nil
}

// plainErr is err's last part, "permission denied" rather than the path again.
func plainErr(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}
