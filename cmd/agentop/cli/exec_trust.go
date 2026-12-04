package cli

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/rossoctl/cortex/core/observe"
	"github.com/rossoctl/cortex/core/portable/embedca"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// The CA files exec hands a child are paths the RUNNING proxy reported, in its own
// tls_bridge.ca_dir. A child that cannot open them trusts nothing the bridge signs, and
// that is the normal case for an agent in a sandbox confined to one directory: the
// proxy's ca_dir is outside it. macOS seatbelt answers "Operation not permitted", and
// Claude Code then fails every request with SELF_SIGNED_CERT_IN_CHAIN (#2377).
//
// Every way of trusting a CA names a FILE, but nothing says it has to be the proxy's.
// So execTrust checks each path from here, and for one it cannot read it finds the
// certificate another way, in this order:
//
//  1. Portable mode: the CA built into this binary (core/portable/embedca), which a
//     portable Cortex signs with. The proxy's fingerprint (observe.TLSBridgeCAFingerprintPath)
//     says whether it is the one in force; a fingerprint is not the CA, so no question.
//  2. Outside portable mode: ./cortex-ca.crt, a copy saved by an earlier run in this
//     directory, if its fingerprint is still the proxy's.
//  3. Only after the user says yes: the certificate itself, from the proxy
//     (observe.TLSBridgeCAPath). In portable mode for this command only; outside it,
//     saved as ./cortex-ca.crt for the next run.
//
// A copy for this command only is a 0600 temporary file in $TMPDIR, deleted when the
// child exits; the bundle always is one, rebuilt from the certificate and this machine's
// roots (tlsbridge.TrustBundle). Paths that can be read are left exactly as they are:
// the normal case writes nothing.
//
// Only for a command. --print emits paths for a shell to keep, so there a path that
// cannot be read is reported with the way round it (execPrintTrust).

// savedCAName is the copy of the proxy's CA that exec saves, when asked, outside
// portable mode. In the working directory: the one place a sandboxed agent can read.
const savedCAName = "cortex-ca.crt"

// execTrustOptions are what execTrust needs besides the environment.
type execTrustOptions struct {
	statsURL string
	portable bool
	// fetch is --fetch-ca: the answer yes to the question, for a script.
	fetch bool
	// ask puts a yes/no question; asked is false when there was nobody to ask.
	ask func(prompt string) (ok, asked bool)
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

// execTrustFiles are the temporary copies a child was given, removed by cleanup.
type execTrustFiles struct {
	paths []string
}

func (f *execTrustFiles) cleanup() {
	if f == nil {
		return
	}
	for _, p := range f.paths {
		_ = os.Remove(p)
	}
}

// execTrustTempDirs are where the copies may go, in order: $TMPDIR, else the working
// directory when the temp dir cannot be written (a sandbox that denies /tmp). A var so a
// test can point it at a directory it watches.
var execTrustTempDirs = func() []string { return []string{os.TempDir(), "."} }

func (f *execTrustFiles) write(pattern string, data []byte) (string, error) {
	var errs []error
	for _, dir := range execTrustTempDirs() {
		t, err := os.CreateTemp(dir, pattern)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		name := t.Name()
		f.paths = append(f.paths, name) // before the write, so a failed one is removed too
		if _, werr := t.Write(data); werr != nil {
			_ = t.Close()
			return "", werr
		}
		if cerr := t.Close(); cerr != nil {
			return "", cerr
		}
		if abs, aerr := filepath.Abs(name); aerr == nil {
			name = abs
		}
		return name, nil
	}
	return "", fmt.Errorf("no directory to write a temporary copy into: %w", errors.Join(errs...))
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

// bridgeCAFingerprint is the running proxy's CA fingerprint, or "" when it does not
// publish one (a proxy older than #2377, which answers the path with its index page).
func bridgeCAFingerprint(statsURL string) string {
	body, code, err := statsGet(statsURL, observe.TLSBridgeCAFingerprintPath, 256)
	if err != nil || code != http.StatusOK {
		return ""
	}
	fp := strings.TrimSpace(string(body))
	if len(fp) != 64 || strings.Trim(fp, "0123456789abcdef") != "" {
		return ""
	}
	return fp
}

// fetchBridgeCA reads the TLS bridge's CA certificate from the running proxy. What comes
// back is parsed, and checked against the fingerprint when there is one, before it is
// trusted: a proxy older than observe.TLSBridgeCAPath answers that path with its index
// page, and a 200 carrying HTML must not become a trust store.
func fetchBridgeCA(statsURL, wantFP string) ([]byte, error) {
	body, code, err := statsGet(statsURL, observe.TLSBridgeCAPath, 1<<16)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK || !isCertificatePEM(body) {
		return nil, fmt.Errorf("the Cortex at %s did not return a CA certificate (it may predate "+
			"that; update it)", statsURL)
	}
	if wantFP != "" && observe.CAFingerprint(body) != wantFP {
		return nil, fmt.Errorf("the CA the Cortex at %s returned does not match the fingerprint it "+
			"publishes", statsURL)
	}
	return body, nil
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

// errCANotFetched is the user saying no, or nobody there to say yes.
var errCANotFetched = errors.New("not fetched")

// execTrust makes every CA path in inject one this process can read, for a child.
//
// The returned files must be cleaned up once the child exits; notes are what the user is
// told about it, one line each. A CA that cannot be found by any of the three ways is an
// error: the child would trust nothing the bridge signs.
func execTrust(inject map[string]string, o execTrustOptions) (*execTrustFiles, []string, error) {
	files := &execTrustFiles{}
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
	if caErr != nil && errors.Is(caErr, fs.ErrNotExist) && !execBuiltInCAInForce(o) {
		// A CA that does not exist, as before #2377: NODE_EXTRA_CA_CERTS is additive, so
		// Node warns and keeps its own roots, and the command runs. A proxy that is
		// running has written its ca.crt, so this is a view of the filesystem that is not
		// the proxy's; only the free answer (the CA built in, in force) is taken without
		// asking, and the question is kept for a file that exists and cannot be read.
		return files, []string{fmt.Sprintf("%s does not exist yet — Cortex writes it on first start. "+
			"Until then only hosts the bridge terminates fail verification.", caPath)}, nil
	}
	if caErr != nil {
		b, where, note, err := execFindCA(caPath, caErr, o, files)
		if err != nil {
			files.cleanup()
			return nil, nil, err
		}
		caPEM = b
		inject[envCACerts] = where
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
				"built (%v); the child keeps its own trusted roots, so only hosts the bridge "+
				"terminates fail verification for curl, git and Python.", bundlePath, berr))
		} else {
			for _, k := range bundleKeys {
				if _, ok := inject[k]; ok {
					inject[k] = tmp
				}
			}
			if caErr == nil {
				notes = append(notes, fmt.Sprintf("%s cannot be read from here (%s); the child gets one "+
					"built from the same CA and this machine's roots, deleted when it exits.",
					bundlePath, plainErr(bundleErr)))
			}
		}
	}
	return files, notes, nil
}

// execBuiltInCAInForce reports whether o is portable and the proxy says it signs with the
// CA built into this binary.
func execBuiltInCAInForce(o execTrustOptions) bool {
	if !o.portable {
		return false
	}
	builtIn, err := embedca.CertPEM()
	fp := bridgeCAFingerprint(o.statsURL)
	return err == nil && fp != "" && observe.CAFingerprint(builtIn) == fp
}

// execFindCA is the CA for a child that cannot read caPath, by the three ways in order,
// and where the child is to read it.
func execFindCA(caPath string, caErr error, o execTrustOptions, files *execTrustFiles) (pemBytes []byte, where, note string, err error) {
	why := fmt.Sprintf("%s cannot be read from here (%s)", caPath, plainErr(caErr))
	serverFP := bridgeCAFingerprint(o.statsURL)

	if o.portable {
		builtIn, berr := embedca.CertPEM()
		if berr == nil && serverFP != "" && observe.CAFingerprint(builtIn) == serverFP {
			tmp, werr := files.write("cortex-ca-*.crt", builtIn)
			if werr != nil {
				return nil, "", "", fmt.Errorf("%s, and %v", why, werr)
			}
			return builtIn, tmp, why + "; the child trusts the CA built into cortex, which that " +
				"Cortex uses, deleted when it exits.", nil
		}
		reason := "does not use the CA built into this cortex"
		if serverFP == "" {
			reason = "does not say which CA it uses (it may predate that)"
		}
		if aerr := execAskFetch(o, fmt.Sprintf("The Cortex at %s %s, and %s.\n"+
			"Fetch its CA certificate from it, for this command only? [y/N] ", o.statsURL, reason, why)); aerr != nil {
			return nil, "", "", fmt.Errorf("%s; that Cortex %s, and its CA was %v.\n"+
				"  Answer yes to fetch it, or pass --fetch-ca", why, reason, aerr)
		}
		b, ferr := fetchBridgeCA(o.statsURL, serverFP)
		if ferr != nil {
			return nil, "", "", fmt.Errorf("%s, and %v", why, ferr)
		}
		tmp, werr := files.write("cortex-ca-*.crt", b)
		if werr != nil {
			return nil, "", "", fmt.Errorf("%s, and %v", why, werr)
		}
		return b, tmp, why + "; the child trusts the CA fetched from that Cortex, deleted when it exits.", nil
	}

	saved, _ := filepath.Abs(savedCAName)
	if b, rerr := os.ReadFile(saved); rerr == nil && isCertificatePEM(b) { //nolint:gosec // our own file in cwd
		if serverFP != "" && observe.CAFingerprint(b) == serverFP {
			return b, saved, why + "; the child trusts " + saved + ", saved here earlier.", nil
		}
		if serverFP == "" {
			return b, saved, why + "; the child trusts " + saved + ", saved here earlier (that " +
				"Cortex does not say which CA it uses, so it could not be checked).", nil
		}
		why += "; and " + saved + " is not that Cortex's CA any more"
	}
	if aerr := execAskFetch(o, fmt.Sprintf("%s.\nSave the CA certificate of the Cortex at %s as %s "+
		"and use it from now on? [y/N] ", why, o.statsURL, saved)); aerr != nil {
		return nil, "", "", fmt.Errorf("%s, and its CA was %v.\n"+
			"  Answer yes to save it as %s, or pass --fetch-ca", why, aerr, saved)
	}
	b, ferr := fetchBridgeCA(o.statsURL, serverFP)
	if ferr != nil {
		return nil, "", "", fmt.Errorf("%s, and %v", why, ferr)
	}
	// 0644, like ca.crt: a public certificate. Atomic, so a later run never reads half
	// of one.
	if werr := writeFileAtomic(saved, b, 0o644); werr != nil {
		return nil, "", "", fmt.Errorf("%s, and saving it failed: %v", why, werr)
	}
	return b, saved, "saved the CA of the Cortex at " + o.statsURL + " as " + saved + "; later runs here use it.", nil
}

// execAskFetch is the user's answer to prompt, or --fetch-ca's. nil means yes.
func execAskFetch(o execTrustOptions, prompt string) error {
	if o.fetch {
		return nil
	}
	if o.ask == nil {
		return fmt.Errorf("%w: there is nobody to ask", errCANotFetched)
	}
	ok, asked := o.ask(prompt)
	switch {
	case !asked:
		return fmt.Errorf("%w: there is nobody to ask", errCANotFetched)
	case !ok:
		return fmt.Errorf("%w: you said no", errCANotFetched)
	}
	return nil
}

// plainErr is err's last part, "permission denied" rather than the path again.
func plainErr(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// execPrintTrust is execTrust for --print, whose paths are for a shell to keep: nothing
// temporary can stand in for them, so a path that cannot be read is reported, with the
// way round it. Nothing is fetched or saved.
//
// The bundle keys are unset when the bundle cannot be read. Those four REPLACE the trust
// store rather than extend it, so pointing them at a file that is not there, or not
// readable, does not fall back to the platform roots: git, curl and Python refuse
// outright ("error setting certificate verify locations") and EVERY https request fails,
// bridged or not. Unset costs only the bridged hosts. NODE_EXTRA_CA_CERTS stays: it is
// additive, so Node warns and keeps its own roots.
func execPrintTrust(inject map[string]string, statsURL string) []string {
	var notes []string
	fix := func(path string, err error) string {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Sprintf("%s does not exist yet: Cortex writes it on first start.", path)
		}
		return fmt.Sprintf("%s cannot be read from here (%s). %s gives a child a CA it can read "+
			"for its lifetime; to keep one for a shell, save it where you can read it:\n"+
			"    curl -fsS %s -o %s",
			path, plainErr(err), execSpell("`cortex exec -- COMMAND`"),
			strings.TrimSuffix(statsURL, "/")+observe.TLSBridgeCAPath, savedCAName)
	}
	if p := inject[envCACerts]; p != "" {
		if err := unreadable(p); err != nil {
			notes = append(notes, fix(p, err))
		}
	}
	if p := inject[envSSLCert]; p != "" {
		if err := unreadable(p); err != nil {
			for _, k := range bundleKeys {
				delete(inject, k)
			}
			notes = append(notes, fix(p, err)+"\n  Until then the child keeps its own trusted roots, "+
				"and only hosts the bridge terminates fail verification.")
		}
	}
	return notes
}
