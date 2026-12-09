package cli

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"

	"github.com/rossoctl/cortex/cmd/agentop/internal/testhome"
)

const provenanceFixtureName = "agentop_v0.9.5_darwin_arm64.tar.gz"
const provenanceFixtureDigest = "6c6205e6ec0869a4c8291d7d9a0f0cca7c054d494619721085f9416595787461"

func provenanceFixture(t *testing.T) ([]json.RawMessage, root.TrustedMaterial, []byte) {
	t.Helper()
	raw, err := os.ReadFile("testdata/provenance/agentop_v0.9.5_darwin_arm64.attestations.json")
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Attestations []struct{ Bundle json.RawMessage } `json:"attestations"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	var bundles []json.RawMessage
	for _, a := range resp.Attestations {
		bundles = append(bundles, a.Bundle)
	}
	rootJSON, err := os.ReadFile("testdata/provenance/trusted_root.json")
	if err != nil {
		t.Fatal(err)
	}
	tm, err := root.NewTrustedRootFromJSON(rootJSON)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := hex.DecodeString(provenanceFixtureDigest)
	return bundles, tm, digest
}

func wantErrContains(t *testing.T, err error, sub string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), sub) {
		t.Fatalf("error = %v, want one that contains %q", err, sub)
	}
}

func TestProvenanceAccepted(t *testing.T) {
	bundles, tm, digest := provenanceFixture(t)
	if err := verifyBundles(provenanceFixtureName, bundles, digest, releaseProvenance("v0.9.5"), tm); err != nil {
		t.Fatal(err)
	}
}

func TestProvenanceWrongDigest(t *testing.T) {
	bundles, tm, digest := provenanceFixture(t)
	digest[len(digest)-1] ^= 1
	wantErrContains(t, verifyBundles(provenanceFixtureName, bundles, digest, releaseProvenance("v0.9.5"), tm), "provenance of "+provenanceFixtureName)
}

func TestProvenanceWrongSANRepository(t *testing.T) {
	bundles, tm, digest := provenanceFixture(t)
	want := releaseProvenance("v0.9.5")
	want.san = strings.Replace(want.san, "rossoctl/cortex", "rossoctl/other", 1)
	wantErrContains(t, verifyBundles(provenanceFixtureName, bundles, digest, want, tm), "SAN")
}

func TestProvenanceWrongSANTag(t *testing.T) {
	bundles, tm, digest := provenanceFixture(t)
	wantErrContains(t, verifyBundles(provenanceFixtureName, bundles, digest, releaseProvenance("v0.9.6"), tm), "refs/tags/v0.9.6")
}

func TestProvenanceWrongIssuer(t *testing.T) {
	bundles, tm, digest := provenanceFixture(t)
	want := releaseProvenance("v0.9.5")
	want.issuer = "https://accounts.google.com"
	wantErrContains(t, verifyBundles(provenanceFixtureName, bundles, digest, want, tm), "provenance of ")
}

// changedSignature returns b with one bit of the DSSE signature flipped.
func changedSignature(t *testing.T, b json.RawMessage) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	s := m["dsseEnvelope"].(map[string]any)["signatures"].([]any)[0].(map[string]any)
	sig, err := base64.StdEncoding.DecodeString(s["sig"].(string))
	if err != nil {
		t.Fatal(err)
	}
	sig[10] ^= 1
	s["sig"] = base64.StdEncoding.EncodeToString(sig)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestProvenanceChangedSignature(t *testing.T) {
	bundles, tm, digest := provenanceFixture(t)
	bad := []json.RawMessage{changedSignature(t, bundles[0])}
	wantErrContains(t, verifyBundles(provenanceFixtureName, bad, digest, releaseProvenance("v0.9.5"), tm), "provenance of ")
}

func TestProvenanceSecondBundlePasses(t *testing.T) {
	bundles, tm, digest := provenanceFixture(t)
	two := []json.RawMessage{changedSignature(t, bundles[0]), bundles[0]}
	if err := verifyBundles(provenanceFixtureName, two, digest, releaseProvenance("v0.9.5"), tm); err != nil {
		t.Fatal(err)
	}
}

// The bundle comes from the release's provenance asset, on the release download host.
func TestCheckProvenanceEndToEnd(t *testing.T) {
	bundles, tm, digest := provenanceFixture(t)
	// The action writes the bundle as one JSON line; keep its newline.
	releaseServer(t, "v0.9.5", map[string][]byte{provenanceAsset: append(bundles[0], '\n')})
	old := provenanceTrustedMaterial
	t.Cleanup(func() { provenanceTrustedMaterial = old })
	provenanceTrustedMaterial = func() (root.TrustedMaterial, error) { return tm, nil }
	ctx := context.Background()

	if err := checkProvenance(ctx, provenanceFixtureName, digest, "v0.9.5"); err != nil {
		t.Fatal(err)
	}
	wrong := append([]byte(nil), digest...)
	wrong[0] ^= 1
	wantErrContains(t, checkProvenance(ctx, provenanceFixtureName, wrong, "v0.9.5"), "provenance of "+provenanceFixtureName)

	provenanceTrustedMaterial = func() (root.TrustedMaterial, error) { return nil, errors.New("tuf down") }
	wantErrContains(t, checkProvenance(ctx, provenanceFixtureName, digest, "v0.9.5"), "Sigstore trusted root")
}

// A release without the provenance asset fails, with no fallback to the attestation API.
func TestCheckProvenanceMissingAsset(t *testing.T) {
	_, _, digest := provenanceFixture(t)
	releaseServer(t, "v0.9.5", map[string][]byte{})
	old := provenanceTrustedMaterial
	t.Cleanup(func() { provenanceTrustedMaterial = old })
	provenanceTrustedMaterial = func() (root.TrustedMaterial, error) {
		t.Error("trusted root loaded with no bundle to check")
		return nil, errors.New("not here")
	}
	err := checkProvenance(context.Background(), provenanceFixtureName, digest, "v0.9.5")
	wantErrContains(t, err, "download failed: "+provenanceAsset+": 404")
	wantErrContains(t, err, "install.sh one-liner and --ref=v0.9.5")
}

// The bundle download has a size limit of 1 MiB. A fixed size, so a changed limit fails.
func TestCheckProvenanceOversizedAsset(t *testing.T) {
	_, _, digest := provenanceFixture(t)
	releaseServer(t, "v0.9.5", map[string][]byte{provenanceAsset: make([]byte, 1<<20+1)})
	wantErrContains(t, checkProvenance(context.Background(), provenanceFixtureName, digest, "v0.9.5"), "larger than")
}

// A TUF server that accepts the connection and never answers must not hang the update.
func TestProvenanceTrustedMaterialTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); srv.Close() })
	testhome.Set(t, t.TempDir()) // an empty TUF cache, so the client must fetch
	oldMirror, oldTimeout := tufMirror, tufFetchTimeout
	t.Cleanup(func() { tufMirror, tufFetchTimeout = oldMirror, oldTimeout })
	tufMirror, tufFetchTimeout = srv.URL, time.Nanosecond

	_, err := provenanceTrustedMaterial()
	if err == nil {
		t.Fatal("trusted root loaded from a server that never answers")
	}
	if !strings.Contains(err.Error(), "Client.Timeout exceeded") {
		t.Errorf("err = %v, want the fetch's timeout", err)
	}
}

// A statement of another predicate type (an SBOM, for example) from the same workflow is refused.
func TestProvenanceWrongPredicateType(t *testing.T) {
	bundles, tm, digest := provenanceFixture(t)
	old := slsaProvenanceV1
	t.Cleanup(func() { slsaProvenanceV1 = old })
	slsaProvenanceV1 = "https://spdx.dev/Document/v2.3"
	wantErrContains(t, verifyBundles(provenanceFixtureName, bundles, digest, releaseProvenance("v0.9.5"), tm), "attestation is not SLSA build provenance v1")
}
