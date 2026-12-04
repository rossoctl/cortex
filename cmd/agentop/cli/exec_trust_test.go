package cli

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/observe"
	"github.com/rossoctl/cortex/core/portable"
	"github.com/rossoctl/cortex/core/portable/embedca"
	"github.com/rossoctl/cortex/core/redact"
)

// #2377: an agent in a sandbox reaches the proxy but cannot read the CA files the proxy
// names. These tests stand the sandbox in with a ca_dir this process cannot open
// (chmod 000) and check the child still gets a CA it can read, from the right source,
// asked for when it must be.

// genTestCA is a real CA certificate, PEM: the fingerprint and the bundle builder parse it.
func genTestCA(t *testing.T, name string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// sandboxedCA is a started Cortex's ca_dir holding caPEM and a bundle, made unreadable
// from this process the way a sandbox makes it: the directory cannot be opened.
func sandboxedCA(t *testing.T, caPEM []byte) (cfgPath, caPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("chmod 000 does not make a directory unreadable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a chmod 000 directory")
	}
	dir := t.TempDir()
	caDir := filepath.Join(dir, "ca")
	cfgPath = filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(strings.Replace(cortexCfg, "CADIR", caDir, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(caDir, 0o755); err != nil {
		t.Fatal(err)
	}
	caPath = filepath.Join(caDir, "ca.crt")
	if err := os.WriteFile(caPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caDir, "bundle.crt"), caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(caDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(caDir, 0o755) })
	return cfgPath, caPath
}

// trustStats is a running Cortex's stats server: /config from cfgPath, and its CA and
// fingerprint unless serveCA is false (a proxy older than #2377, whose index page answers
// every unknown path with 200).
func trustStats(t *testing.T, cfgPath string, caPEM []byte, serveCA bool) (url string, fetched *int) {
	t.Helper()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/config":
			raw, _ := json.Marshal(cfg)
			_, _ = w.Write(redact.JSON(raw))
		case serveCA && r.URL.Path == observe.TLSBridgeCAPath:
			n++
			_, _ = w.Write(caPEM)
		case serveCA && r.URL.Path == observe.TLSBridgeCAFingerprintPath:
			_, _ = w.Write([]byte(observe.CAFingerprint(caPEM) + "\n"))
		default:
			_, _ = w.Write([]byte("<!doctype html><title>stats</title>"))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/", &n
}

// trustScene pins what the copies are measured against: an empty working directory, a
// watched temp dir, and platform roots, so the bundle can be built.
func trustScene(t *testing.T) (work, tmp string) {
	t.Helper()
	work, tmp = t.TempDir(), t.TempDir()
	t.Chdir(work)
	prev := execTrustTempDirs
	t.Cleanup(func() { execTrustTempDirs = prev })
	execTrustTempDirs = func() []string { return []string{tmp} }
	roots := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(roots, genTestCA(t, "a platform root"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", roots)
	return work, tmp
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func withPortable(t *testing.T, on bool) {
	t.Helper()
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{On: on}
}

// The case #2377 was filed for. A portable Cortex signs with the CA built into cortex, so
// from a sandbox that cannot read its directory the child trusts the built-in CA, asked
// nothing, and the working directory and temp dir are left as they were.
func TestRunExec_SandboxedPortableUsesTheBuiltInCA(t *testing.T) {
	builtIn, err := embedca.CertPEM()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath, caPath := sandboxedCA(t, builtIn)
	stats, fetched := trustStats(t, cfgPath, builtIn, true)
	work, tmp := trustScene(t)
	withPortable(t, true)

	var stdout, stderr bytes.Buffer
	code := runExec([]string{"--cortex-stats-url", stats, "--", "/bin/sh", "-c",
		`cat "$NODE_EXTRA_CA_CERTS"; echo ===; cat "$SSL_CERT_FILE"`}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	ca, bundle, _ := strings.Cut(stdout.String(), "===\n")
	if ca != string(builtIn) {
		t.Errorf("the child's NODE_EXTRA_CA_CERTS is not the built-in CA:\n%s", ca)
	}
	if !strings.HasPrefix(bundle, string(builtIn)) || !strings.Contains(bundle, "platform roots") {
		t.Errorf("the child's bundle is not the built-in CA followed by this machine's roots:\n%s", bundle)
	}
	if *fetched != 0 {
		t.Error("fetched the CA from the proxy although the built-in one is in force")
	}
	if !strings.Contains(stderr.String(), caPath) || !strings.Contains(stderr.String(), "built into cortex") {
		t.Errorf("the note does not say what was unreadable and what the child trusts instead:\n%s", stderr.String())
	}
	if e := entries(t, work); len(e) != 0 {
		t.Errorf("wrote into the working directory: %v", e)
	}
	if e := entries(t, tmp); len(e) != 0 {
		t.Errorf("left temporary copies behind after the child exited: %v", e)
	}
}

// A portable Cortex whose CA is NOT the built-in one (a directory an earlier release
// made): the CA is fetched only after a yes, for this command only, and a no refuses.
func TestExecTrust_PortableWithAnotherCAAsksFirst(t *testing.T) {
	other := genTestCA(t, "a generated CA")
	cfgPath, _ := sandboxedCA(t, other)
	stats, fetched := trustStats(t, cfgPath, other, true)
	work, _ := trustScene(t)

	for _, tc := range []struct {
		name     string
		answer   bool
		asked    bool
		wantErr  string
		wantRead int
	}{
		{"no", false, true, "you said no", 0},
		{"nobody to ask", false, false, "--fetch-ca", 0},
		{"yes", true, true, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*fetched = 0
			inject, _, err := execEnv(stats)
			if err != nil {
				t.Fatal(err)
			}
			var prompts []string
			files, _, err := execTrust(inject, execTrustOptions{statsURL: stats, portable: true,
				ask: func(p string) (bool, bool) { prompts = append(prompts, p); return tc.answer, tc.asked }})
			defer files.cleanup()
			if len(prompts) != 1 || !strings.Contains(prompts[0], "for this command only") {
				t.Errorf("asked %q, want one question about fetching for this command", prompts)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("err = %v, want one saying %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if got, _ := os.ReadFile(inject[envCACerts]); !bytes.Equal(got, other) {
				t.Errorf("the child's CA is not the one fetched: %s", got)
			}
			if *fetched != tc.wantRead {
				t.Errorf("fetched the CA %d times, want %d", *fetched, tc.wantRead)
			}
		})
	}
	if e := entries(t, work); len(e) != 0 {
		t.Errorf("portable mode saved something in the working directory: %v", e)
	}
}

// --fetch-ca answers yes for a script, with nothing to ask.
func TestExecTrust_FetchCAFlagIsTheYes(t *testing.T) {
	other := genTestCA(t, "a generated CA")
	cfgPath, _ := sandboxedCA(t, other)
	stats, _ := trustStats(t, cfgPath, other, true)
	trustScene(t)
	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := execTrust(inject, execTrustOptions{statsURL: stats, portable: true, fetch: true,
		ask: func(string) (bool, bool) { t.Error("asked despite --fetch-ca"); return false, false }})
	defer files.cleanup()
	if err != nil {
		t.Fatal(err)
	}
}

// Outside portable mode the CA is saved as ./cortex-ca.crt after a yes, the next run uses
// it without asking, and a proxy that has since changed its CA is noticed and asked about
// again rather than trusted on the old copy.
func TestExecTrust_InstalledSavesTheCAHereAndChecksItLater(t *testing.T) {
	first := genTestCA(t, "an installed Cortex's CA")
	cfgPath, _ := sandboxedCA(t, first)
	stats, fetched := trustStats(t, cfgPath, first, true)
	work, _ := trustScene(t)
	saved := filepath.Join(work, savedCAName)

	run := func(answer bool) (map[string]string, []string, error) {
		inject, _, err := execEnv(stats)
		if err != nil {
			t.Fatal(err)
		}
		var prompts []string
		files, _, err := execTrust(inject, execTrustOptions{statsURL: stats,
			ask: func(p string) (bool, bool) { prompts = append(prompts, p); return answer, true }})
		t.Cleanup(files.cleanup)
		return inject, prompts, err
	}

	inject, prompts, err := run(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0], savedCAName) {
		t.Errorf("asked %q, want one question naming %s", prompts, savedCAName)
	}
	if got, _ := os.ReadFile(saved); !bytes.Equal(got, first) {
		t.Fatalf("%s is not the proxy's CA: %q", savedCAName, got)
	}
	if real, _ := filepath.EvalSymlinks(inject[envCACerts]); real != mustEval(t, saved) {
		t.Errorf("the child's CA is %s, want the saved %s", inject[envCACerts], saved)
	}

	// The next run in this directory: no question, no fetch.
	*fetched = 0
	if _, prompts, err = run(false); err != nil || len(prompts) != 0 || *fetched != 0 {
		t.Errorf("second run: err %v, asked %q, fetched %d; want the saved copy, silently", err, prompts, *fetched)
	}

	// The proxy's CA changes (a renewal). The saved copy no longer matches its fingerprint.
	second := genTestCA(t, "the renewed CA")
	cfgPath2, _ := sandboxedCA(t, second)
	stats2, _ := trustStats(t, cfgPath2, second, true)
	stats = stats2
	if _, prompts, err = run(true); err != nil {
		t.Fatal(err)
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0], "not that Cortex's CA any more") {
		t.Errorf("asked %q, want the question saying the saved copy is stale", prompts)
	}
	if got, _ := os.ReadFile(saved); !bytes.Equal(got, second) {
		t.Error("the stale copy was not replaced by the renewed CA")
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A proxy older than #2377 answers the CA path with its index page and a 200. That is not
// a CA, and must not become the child's trust store.
func TestExecTrust_AnIndexPageIsNotACA(t *testing.T) {
	other := genTestCA(t, "a CA")
	cfgPath, _ := sandboxedCA(t, other)
	stats, _ := trustStats(t, cfgPath, other, false)
	trustScene(t)
	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := execTrust(inject, execTrustOptions{statsURL: stats, portable: true, fetch: true})
	defer files.cleanup()
	if err == nil || !strings.Contains(err.Error(), "did not return a CA certificate") {
		t.Errorf("err = %v, want the index page refused as a CA", err)
	}
}

// A path that can be read is left exactly as it is: the normal case writes nothing,
// fetches nothing and asks nothing.
func TestExecTrust_ReadableFilesAreUntouched(t *testing.T) {
	cfgPath, caPath := execCfg(t)
	stats, fetched := trustStats(t, cfgPath, []byte(testCAPEM), true)
	_, tmp := trustScene(t)
	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, notes, err := execTrust(inject, execTrustOptions{statsURL: stats, portable: true,
		ask: func(string) (bool, bool) { t.Error("asked"); return false, false }})
	defer files.cleanup()
	if err != nil || len(notes) != 0 || inject[envCACerts] != caPath || *fetched != 0 {
		t.Errorf("err %v, notes %q, CA %s, fetched %d; want nothing changed", err, notes, inject[envCACerts], *fetched)
	}
	if e := entries(t, tmp); len(e) != 0 {
		t.Errorf("wrote temporary copies: %v", e)
	}
}

// env (exec --print) takes the CA from the same sources as exec, consistently: in a
// sandbox it prints a path to the built-in CA that the shell can read and keep. The copy
// outlives the command, is not in the working directory, and a second env gets the same
// path rather than another file.
func TestRunExec_SandboxedPortablePrintGivesTheShellAReadableCA(t *testing.T) {
	builtIn, err := embedca.CertPEM()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath, caPath := sandboxedCA(t, builtIn)
	stats, fetched := trustStats(t, cfgPath, builtIn, true)
	work, tmp := trustScene(t)
	withPortable(t, true)

	printed := func() map[string]string {
		var stdout, stderr bytes.Buffer
		if code := runExec([]string{"--cortex-stats-url", stats, "--print"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		if strings.Contains(stderr.String(), "does not exist yet") {
			t.Errorf("an unreadable file was reported as missing:\n%s", stderr.String())
		}
		got := map[string]string{}
		for _, line := range strings.Split(stdout.String(), "\n") {
			k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
			if ok {
				got[k] = strings.Trim(v, "'")
			}
		}
		return got
	}
	first := printed()
	ca := first[envCACerts]
	if ca == caPath || ca == "" {
		t.Fatalf("%s = %q: still the path the shell cannot read", envCACerts, ca)
	}
	if b, err := os.ReadFile(ca); err != nil || !bytes.Equal(b, builtIn) {
		t.Errorf("%s does not hold the built-in CA after env exited: %v", ca, err)
	}
	for _, k := range bundleKeys {
		if v, ok := first[k]; ok {
			if b, err := os.ReadFile(v); err != nil || !bytes.HasPrefix(b, builtIn) {
				t.Errorf("%s = %q is not a readable bundle starting with the built-in CA: %v", k, v, err)
			}
		}
	}
	if filepath.Dir(ca) != mustEval(t, tmp) && filepath.Dir(ca) != tmp {
		t.Errorf("the copy %s is not in $TMPDIR (%s)", ca, tmp)
	}
	if e := entries(t, work); len(e) != 0 {
		t.Errorf("env wrote into the working directory: %v", e)
	}
	if second := printed(); second[envCACerts] != ca {
		t.Errorf("a second env printed %s, want the same %s", second[envCACerts], ca)
	}
	if n := len(entries(t, tmp)); n > 2 {
		t.Errorf("$TMPDIR holds %d files after two runs, want the one CA and one bundle: %v", n, entries(t, tmp))
	}
	if *fetched != 0 {
		t.Error("fetched the CA although the built-in one is in force")
	}
}
