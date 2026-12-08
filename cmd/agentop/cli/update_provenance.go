package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"
)

// provenanceAsset is the release asset that holds the one attestation bundle for every
// tarball of the release. It comes from the release download host, as the tarballs do:
// the attestation API allowed 60 requests an hour per IP address without a token (#2442).
const provenanceAsset = "provenance.sigstore.json"

// maxProvenanceBytes limits the bundle download. A release's bundle is about 15 KB.
const maxProvenanceBytes = 1 << 20

// provenanceTrustedMaterial loads the Sigstore public-good trusted root (TUF, cached under
// ~/.sigstore).
var provenanceTrustedMaterial = func() (root.TrustedMaterial, error) {
	return root.FetchTrustedRootWithOptions(provenanceTUFOptions(false))
}

// provenanceTrustedMaterialInMemory is provenanceTrustedMaterial with the TUF cache kept in
// memory: nothing is written under ~/.sigstore. Portable mode's update uses it.
var provenanceTrustedMaterialInMemory = func() (root.TrustedMaterial, error) {
	return root.FetchTrustedRootWithOptions(provenanceTUFOptions(true))
}

// provenanceInMemoryKey marks a context whose provenance check must not cache to disk.
type provenanceInMemoryKey struct{}

// withProvenanceInMemory is ctx, marked so checkProvenance keeps the TUF root in memory.
//
// CARRIED BY THE CALL, NOT READ FROM portableReq. That package variable is set only by
// Main's interceptPortable, which acts only when a command follows --portable -- so the
// documented first run, `cortex --portable`, reaches the daily update offer through
// serve with it still false, and an accepted offer cached the root under ~/.sigstore.
// portableInstall is reached only in portable mode, so it marks its own context.
func withProvenanceInMemory(ctx context.Context) context.Context {
	return context.WithValue(ctx, provenanceInMemoryKey{}, true)
}

// provenanceInMemory reports whether ctx was marked by withProvenanceInMemory.
func provenanceInMemory(ctx context.Context) bool {
	on, _ := ctx.Value(provenanceInMemoryKey{}).(bool)
	return on
}

// provenanceTUFOptions is the TUF client's configuration.
//
// The TUF fetch takes no context, its default client has no timeout, and installRelease
// catches Ctrl-C: without the timeout a stalled connection hangs the update.
//
// inMemory TURNS THE CACHE OFF, for portable mode. tuf.DefaultOptions caches the root under
// ~/.sigstore, which is a write outside the one directory portable mode promised to
// write -- and skipping the provenance check to avoid that write would leave a
// self-update that replaces the executable on a same-origin checksums.txt match alone.
// DisableLocalCache keeps the metadata in memory, so every portable update fetches the
// root afresh and verifies it the same way an installed Cortex does.
func provenanceTUFOptions(inMemory bool) *tuf.Options {
	opts := tuf.DefaultOptions()
	opts.RepositoryBaseURL = tufMirror
	f := fetcher.NewDefaultFetcher()
	f.SetHTTPClient(&http.Client{Timeout: tufFetchTimeout})
	opts.Fetcher = f
	opts.DisableLocalCache = inMemory
	return opts
}

// tufMirror and tufFetchTimeout are the TUF repository and the limit on each of its
// requests; a test points them at a stalled server.
var (
	tufMirror       = tuf.DefaultMirror
	tufFetchTimeout = 30 * time.Second
)

// slsaProvenanceV1 is the predicate type actions/attest-build-provenance writes.
var slsaProvenanceV1 = "https://slsa.dev/provenance/v1"

// provenanceWant is the certificate identity that a release attestation must have.
type provenanceWant struct{ issuer, san string }

// releaseProvenance is the identity of the release workflow run for tag.
func releaseProvenance(tag string) provenanceWant {
	return provenanceWant{
		issuer: "https://token.actions.githubusercontent.com",
		san:    "https://github.com/rossoctl/cortex/.github/workflows/release-binaries.yaml@refs/tags/" + tag,
	}
}

// verifyBundles is nil when at least one bundle passes the policy for digest.
func verifyBundles(name string, bundles []json.RawMessage, digest []byte, want provenanceWant, tm root.TrustedMaterial) error {
	if len(bundles) == 0 {
		return fmt.Errorf("no attestation for %s", name)
	}
	v, err := verify.NewVerifier(tm, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	if err != nil {
		return fmt.Errorf("provenance of %s: %w", name, err)
	}
	id, err := verify.NewShortCertificateIdentity(want.issuer, "", want.san, "")
	if err != nil {
		return fmt.Errorf("provenance of %s: %w", name, err)
	}
	policy := verify.NewPolicy(verify.WithArtifactDigest("sha256", digest), verify.WithCertificateIdentity(id))
	var errs []error
	for _, raw := range bundles {
		var b bundle.Bundle
		if err := b.UnmarshalJSON(raw); err != nil {
			errs = append(errs, err)
			continue
		}
		res, err := v.Verify(&b, policy)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// The workflow identity and digest alone also accept an SBOM or other statement.
		if res.Statement == nil || res.Statement.PredicateType != slsaProvenanceV1 {
			errs = append(errs, errors.New("attestation is not SLSA build provenance v1"))
			continue
		}
		return nil
	}
	return fmt.Errorf("provenance of %s: %w", name, errors.Join(errs...))
}

// checkProvenance accepts the release tarball name with this sha256 digest only when
// the release's provenance asset attests it from the release workflow run of tag. A
// release without the asset fails: there is no fallback to the attestation API.
func checkProvenance(ctx context.Context, name string, digest []byte, tag string) error {
	var b bytes.Buffer
	if _, err := download(ctx, tag, provenanceAsset, maxProvenanceBytes, &b); err != nil {
		// The hint is conditional: download's error does not say if the asset is missing or the network failed.
		return fmt.Errorf("%w (a release built before #2442 has no %s: install it with the install.sh one-liner and --ref=%s)", err, provenanceAsset, tag)
	}
	load := provenanceTrustedMaterial
	if provenanceInMemory(ctx) {
		load = provenanceTrustedMaterialInMemory
	}
	tm, err := load()
	if err != nil {
		return fmt.Errorf("could not load the Sigstore trusted root: %w", err)
	}
	return verifyBundles(name, []json.RawMessage{b.Bytes()}, digest, releaseProvenance(tag), tm)
}
