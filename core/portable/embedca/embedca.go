// Package embedca holds the TLS-bridge CA that portable mode (`cortex --portable`) embeds
// in the binary, and exposes it as a core/tlsbridge.CASource that lives only in memory.
//
// Carried over unchanged from the portable prototype (aslom/cortex,
// cortex-live-distribution, cortex-portable/docs/design.md section 4), byte for byte
// including the CA, so a prototype client and this build trust the same CA. #2377.
//
// # Why embedded
//
// The bridge terminates and re-signs agent TLS, so it needs a CA private key before
// the first request, and the agent process must trust it. Generating one per run means
// re-pointing the agent after every restart; generating one per machine means a
// machine-specific path in every instruction. A fixed CA means identical bytes
// everywhere: a command pasted into a README works on a colleague's laptop, a restart
// changes nothing for an agent that is already running, and this binary can state an
// agent's whole environment without discovering anything at runtime.
//
// # Why that is safe enough, and exactly how far
//
// The key ships inside a published binary, so it is PUBLIC. Anyone holding the binary
// can mint a certificate for any host that a process trusting this CA will accept.
// That is not a leak to rotate; it is the mechanism. Four bounds:
//
//  1. The Common Name says so — "cortex-portable PUBLIC TEST CA - DO NOT TRUST" —
//     never a generated CA's name, so the two can never be confused in a trust store.
//  2. Only a process that opted in trusts it, for that process's lifetime. Nothing is
//     added to any system trust store and the proxy binds loopback only.
//  3. The key is never written to disk. Source() builds the CASource in memory; there
//     is no file for a later cp, tar or backup to carry into a real deployment.
//  4. CheckValid refuses at startup rather than at a handshake. tlsbridge validates
//     IsCA, key usage and the key match but NOT the validity dates, so an expired CA
//     would otherwise load without complaint and mint leaves every client rejects.
//
// # What the bounds do NOT cover: connections that skip the proxy
//
// Bound 2 limits WHO trusts the CA, not WHICH connections of theirs. A process given it
// (NODE_EXTRA_CA_CERTS, or a bundle in SSL_CERT_FILE and the like) trusts it for every
// TLS connection it makes, and some skip the proxy: Node's built-in fetch (undici)
// ignores HTTPS_PROXY unless NODE_USE_ENV_PROXY is set, and a host in NO_PROXY goes
// direct. For such a connection, anyone on the network path (public Wi-Fi, say) can mint
// a certificate the process accepts, because the key is public. Measured by huang195 on
// #2377 with Node 24. A per-directory generated CA does not have this exposure, because
// its key stays in a 0700 directory. Portable mode accepts it on purpose, for an agent
// run through `cortex --portable exec`, and the README says so; do not hand this CA to
// a process that talks to the network directly about anything that matters.
//
// # Why the files are base64, and marked
//
// A PEM private key in a source tree means one thing to every reader and every scanner
// that meets it: a credential that escaped. This one is published on purpose, and a
// file that announces that is cheaper for everyone than a finding triaged at each
// clone. Nothing is concealed — each file prints its own "base64 -d" command.
//
// The marking is load-bearing rather than decorative: RequiredMarker must appear in
// each file or the loader refuses it, so an edit that strips the explanation cannot
// leave a bare key behind.
package embedca

import (
	_ "embed" // for go:embed below

	"bytes"
	"crypto"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

//go:embed ca.crt.b64
var certB64 []byte

//go:embed ca.key.b64
var keyB64 []byte

// RequiredMarker must appear in both embedded files. The loader enforces it, so the
// sentence that explains the material cannot be deleted while the material stays.
const RequiredMarker = "PUBLIC TEST MATERIAL - NOT A SECRET"

// CommonNameMarker is the part of the CA's subject that warns a reader of a trust
// store. A test asserts the embedded certificate carries it.
const CommonNameMarker = "DO NOT TRUST"

// CertPEM and KeyPEM decode the embedded assets once.
//
// They return errors rather than panicking at init: a damaged asset should fail the
// one path that needs the CA, with a message naming the file, instead of preventing
// the binary from starting at all.
var (
	CertPEM = sync.OnceValues(func() ([]byte, error) {
		return decodeMarked(certB64, "ca.crt.b64", "CERTIFICATE")
	})
	KeyPEM = sync.OnceValues(func() ([]byte, error) {
		return decodeMarked(keyB64, "ca.key.b64", "PRIVATE KEY")
	})
)

// decodeMarked checks the marker, strips the comment header, base64-decodes the rest
// and verifies the PEM block is the type the caller expected. The type check is the
// guard against the two files being swapped, which would otherwise surface as an
// unexplained TLS failure much later.
func decodeMarked(src []byte, name, wantType string) ([]byte, error) {
	if !bytes.Contains(src, []byte(RequiredMarker)) {
		return nil, fmt.Errorf("embedca: %s does not carry the marker %q; it says in words that this "+
			"material is public test material and not a secret, and it is required precisely so that "+
			"it cannot be removed while the material stays", name, RequiredMarker)
	}
	var body strings.Builder
	for line := range strings.SplitSeq(string(src), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		body.WriteString(line)
	}
	der, err := base64.StdEncoding.DecodeString(body.String())
	if err != nil {
		return nil, fmt.Errorf("embedca: %s is not base64 under its header: %w", name, err)
	}
	blk, _ := pem.Decode(der)
	if blk == nil {
		return nil, fmt.Errorf("embedca: %s decodes to no PEM block", name)
	}
	if blk.Type != wantType {
		return nil, fmt.Errorf("embedca: %s holds a %q block, want %q — the certificate and the key "+
			"files look swapped", name, blk.Type, wantType)
	}
	return der, nil
}

// Certificate parses the embedded CA certificate.
func Certificate() (*x509.Certificate, error) {
	pemBytes, err := CertPEM()
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return nil, errors.New("embedca: no PEM block in the embedded certificate")
	}
	crt, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("embedca: parsing the embedded certificate: %w", err)
	}
	return crt, nil
}

// PrivateKey parses the embedded CA signing key.
func PrivateKey() (crypto.Signer, error) {
	pemBytes, err := KeyPEM()
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return nil, errors.New("embedca: no PEM block in the embedded key")
	}
	key, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("embedca: parsing the embedded key: %w", err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("embedca: the embedded key is %T, which cannot sign", key)
	}
	return signer, nil
}

// CheckValid reports whether the embedded CA is usable at now.
//
// The message says "update cortex" because that is the only fix: the CA is
// in the binary, so a new binary is the new CA. Without this check an expired CA loads
// without complaint — tlsbridge does not look at dates — and every agent then fails to
// verify anything, with nothing pointing at the cause.
func CheckValid(now time.Time) error {
	crt, err := Certificate()
	if err != nil {
		return err
	}
	switch {
	case now.Before(crt.NotBefore):
		return fmt.Errorf("embedca: the embedded CA is not valid until %s; this machine's clock reads %s",
			crt.NotBefore.Format(time.RFC3339), now.Format(time.RFC3339))
	case now.After(crt.NotAfter):
		return fmt.Errorf("embedca: the embedded CA expired on %s. Update cortex: the CA is "+
			"inside the binary, so a newer binary is the only way to get a valid one",
			crt.NotAfter.Format(time.RFC3339))
	}
	return nil
}

// source is an in-memory tlsbridge.CASource over the embedded material.
//
// tlsbridge.CASource is an exported INTERFACE with two methods, so the signing CA can
// live in this process's read-only data and never touch a filesystem, where
// tlsbridge.EnsureFileSource would read (and generate) a key under ca_dir.
//
// The practical consequence is the one worth keeping in mind: a config file copied out
// of a portable directory CANNOT be made to work elsewhere, because there is no key
// on any path it names. With a key on disk, such a copy comes up happily and serves
// real traffic with a published private key.
type source struct {
	cert *x509.Certificate
	key  crypto.Signer
	pem  []byte
}

func (s source) Issuer() (*x509.Certificate, crypto.Signer) { return s.cert, s.key }
func (s source) CACertPEM() []byte                          { return s.pem }

// Source returns the embedded CA as an in-memory CASource.
//
// The return type is deliberately the concrete struct rather than tlsbridge.CASource:
// this package does not import core/tlsbridge, so the CA material stays a leaf with no
// dependencies of its own. The value satisfies
// that interface structurally, which is all Go requires at the call site.
func Source() (source, error) {
	crt, err := Certificate()
	if err != nil {
		return source{}, err
	}
	key, err := PrivateKey()
	if err != nil {
		return source{}, err
	}
	certPEM, err := CertPEM()
	if err != nil {
		return source{}, err
	}
	return source{cert: crt, key: key, pem: certPEM}, nil
}
