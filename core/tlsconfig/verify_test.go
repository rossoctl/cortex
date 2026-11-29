package tlsconfig_test

import (
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	authtls "github.com/rossoctl/cortex/core/tlsconfig"
)

const verifyTestID = "spiffe://example.org/ns/test/sa/peer"

// derForTest returns the DER bytes of the first PEM block.
func derForTest(t *testing.T, p []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(p)
	if block == nil {
		t.Fatalf("pem.Decode: nil block")
	}
	return block.Bytes
}

// trustedLeafForTest returns a source whose bundle holds one CA, and
// the DER of a valid leaf that the CA signed.
func trustedLeafForTest(t *testing.T) (*fakeSource, []byte) {
	t.Helper()
	certPEM, keyPEM, bundlePEM := generateSVIDForTest(t, verifyTestID)
	return sourceFromSVID(t, certPEM, keyPEM, bundlePEM), derForTest(t, certPEM)
}

func wantErrContains(t *testing.T, err error, sub string) {
	t.Helper()
	if err == nil {
		t.Fatalf("verifyPeerChain = nil, want an error that contains %q", sub)
	}
	if !strings.Contains(err.Error(), sub) {
		t.Fatalf("verifyPeerChain = %q, want an error that contains %q", err, sub)
	}
}

func TestVerifyPeerChain_RejectsNoPeerCert(t *testing.T) {
	src, _ := trustedLeafForTest(t)
	err := authtls.VerifyPeerChain(src, nil)
	if !errors.Is(err, authtls.ErrNoPeerCert) {
		t.Fatalf("verifyPeerChain = %v, want ErrNoPeerCert", err)
	}
}

func TestVerifyPeerChain_RejectsTrustBundleError(t *testing.T) {
	_, leaf := trustedLeafForTest(t)
	err := authtls.VerifyPeerChain(&fakeSource{bundleErr: errSourceUnready{}}, [][]byte{leaf})
	wantErrContains(t, err, "trust bundle")
	var target errSourceUnready
	if !errors.As(err, &target) {
		t.Fatalf("verifyPeerChain = %v, want it to wrap errSourceUnready", err)
	}
}

func TestVerifyPeerChain_RejectsUnparsableLeaf(t *testing.T) {
	src, _ := trustedLeafForTest(t)
	err := authtls.VerifyPeerChain(src, [][]byte{[]byte("not der")})
	wantErrContains(t, err, "parse leaf")
}

func TestVerifyPeerChain_RejectsUnparsableIntermediate(t *testing.T) {
	src, leaf := trustedLeafForTest(t)
	err := authtls.VerifyPeerChain(src, [][]byte{leaf, []byte("not der")})
	wantErrContains(t, err, "parse intermediate")
}

func TestVerifyPeerChain_RejectsUntrustedChain(t *testing.T) {
	_, leafFromA := trustedLeafForTest(t)
	srcB, _ := trustedLeafForTest(t) // a different CA
	err := authtls.VerifyPeerChain(srcB, [][]byte{leafFromA})
	wantErrContains(t, err, "chain")
}

func TestVerifyPeerChain_RejectsLeafSignedByUntrustedIntermediate(t *testing.T) {
	src, _ := trustedLeafForTest(t) // bundle holds root R only
	// I is a self-signed CA that R did not sign.
	iKey, iCert, iPEM := generateCAForTest(t)
	leafPEM, _ := signLeafForTest(t, iKey, iCert, verifyTestID)
	err := authtls.VerifyPeerChain(src, [][]byte{derForTest(t, leafPEM), derForTest(t, iPEM)})
	wantErrContains(t, err, "chain")
}

func TestVerifyPeerChain_AcceptsTrustedLeaf(t *testing.T) {
	src, leaf := trustedLeafForTest(t)
	if err := authtls.VerifyPeerChain(src, [][]byte{leaf}); err != nil {
		t.Fatalf("verifyPeerChain = %v, want nil", err)
	}
}
