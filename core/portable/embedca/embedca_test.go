package embedca

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestEmbeddedFilesCarryTheMarker: the marking is the whole reason this material can
// sit in a source tree without being mistaken for a leak, and the loader requires it so
// that it cannot be deleted while the material stays.
func TestEmbeddedFilesCarryTheMarker(t *testing.T) {
	for name, src := range map[string][]byte{"ca.crt.b64": certB64, "ca.key.b64": keyB64} {
		if !strings.Contains(string(src), RequiredMarker) {
			t.Errorf("%s does not carry %q", name, RequiredMarker)
		}
		// Each file prints its own decode command, because the encoding is not
		// concealment and must not look like it.
		if !strings.Contains(string(src), "base64 -d") {
			t.Errorf("%s does not say how to decode it, which makes the encoding look like "+
				"concealment rather than labelling", name)
		}
	}
}

// TestCertificateCommonNameWarns: a public CA has to be identifiable on sight in a
// trust store listing, and impossible to confuse with a machine's own generated CA.
func TestCertificateCommonNameWarns(t *testing.T) {
	crt, err := Certificate()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(crt.Subject.CommonName, CommonNameMarker) {
		t.Errorf("the CA's CommonName is %q and does not contain %q", crt.Subject.CommonName, CommonNameMarker)
	}
	if strings.Contains(crt.Subject.CommonName, "authbridge-tls-bridge-ca") {
		t.Error("the CA uses the name cortex generates for a per-machine CA; the two must never be " +
			"confusable in a trust store")
	}
	if !crt.IsCA || crt.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Error("the embedded certificate is not usable as a signing CA")
	}
}

// TestCheckValid_RefusesAnExpiredCA. tlsbridge validates IsCA, key usage and the key
// match but NOT the dates, so without this check an expired CA loads silently and
// mints leaves every client rejects -- which reaches a user as "my agent cannot verify
// anything" with nothing pointing at the cause.
func TestCheckValid_RefusesAnExpiredCA(t *testing.T) {
	crt, err := Certificate()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckValid(crt.NotAfter.Add(time.Hour)); err == nil {
		t.Fatal("CheckValid accepted a time after the CA expires")
	} else if !strings.Contains(err.Error(), "Update cortex:") {
		t.Errorf("the refusal does not say what to do about it: %v", err)
	}
	if err := CheckValid(crt.NotBefore.Add(-time.Hour)); err == nil {
		t.Error("CheckValid accepted a time before the CA is valid (a clock that is badly wrong)")
	}
	if err := CheckValid(time.Now()); err != nil {
		t.Errorf("the embedded CA is not valid now: %v", err)
	}
}

// TestCAHasYearsLeft fails a year before expiry, so rotation happens on somebody's
// schedule rather than in a handshake.
func TestCAHasYearsLeft(t *testing.T) {
	crt, err := Certificate()
	if err != nil {
		t.Fatal(err)
	}
	// timing: a calendar check on a 20-year certificate, a year ahead; no runner's speed moves it.
	if left := time.Until(crt.NotAfter); left < 365*24*time.Hour {
		t.Errorf("the embedded CA expires in %s. Rotate it with scripts/dev/gen-portable-ca.sh and say so in the "+
			"release notes: every already-downloaded binary carries the old one", left)
	}
}

// TestDecodeMarked_RefusesAFileWithTheMarkerRemoved: the words cannot be stripped off
// and the key left behind.
func TestDecodeMarked_RefusesAFileWithTheMarkerRemoved(t *testing.T) {
	stripped := strings.ReplaceAll(string(keyB64), RequiredMarker, "something else")
	if _, err := decodeMarked([]byte(stripped), "ca.key.b64", "PRIVATE KEY"); err == nil {
		t.Fatal("decodeMarked accepted a file with the marker removed")
	} else if !strings.Contains(err.Error(), RequiredMarker) {
		t.Errorf("the refusal does not name the marker: %v", err)
	}
}

// TestDecodeMarked_RefusesTheWrongPEMType is the guard against the two files being
// swapped, which would otherwise surface as an unexplained TLS failure much later.
func TestDecodeMarked_RefusesTheWrongPEMType(t *testing.T) {
	if _, err := decodeMarked(certB64, "ca.crt.b64", "PRIVATE KEY"); err == nil {
		t.Fatal("decodeMarked accepted a certificate where a key was expected")
	} else if !strings.Contains(err.Error(), "swapped") {
		t.Errorf("the refusal does not suggest the files are swapped: %v", err)
	}
}

// TestDecodeMarked_RefusesNonBase64Body
func TestDecodeMarked_RefusesNonBase64Body(t *testing.T) {
	broken := "# " + RequiredMarker + "\nnot base64 at all !!!\n"
	if _, err := decodeMarked([]byte(broken), "x.b64", "CERTIFICATE"); err == nil {
		t.Fatal("decodeMarked accepted a body that is not base64")
	}
}

// TestSourceIsInMemory: the signing key must never reach a filesystem. This is what
// makes a copied config fail closed instead of coming up and serving real traffic with
// a published private key.
func TestSourceIsInMemory(t *testing.T) {
	src, err := Source()
	if err != nil {
		t.Fatal(err)
	}
	crt, key := src.Issuer()
	if crt == nil || key == nil {
		t.Fatal("Source() returned an incomplete CA source")
	}
	if len(src.CACertPEM()) == 0 {
		t.Error("CACertPEM is empty, so nothing could be published for a client to trust")
	}
	// And the package directory holds no raw key: only the marked base64 files.
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		switch filepath.Ext(e.Name()) {
		case ".key", ".pem", ".crt":
			t.Errorf("%s is a raw certificate or key file; this package stores the CA as marked "+
				"base64 so that nobody has to judge whether a PEM key here is a leak", e.Name())
		}
	}
}
